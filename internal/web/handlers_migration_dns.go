package web

// Cloudflare DNS cutover and one-click rollback (Milestone 3.2). The DNS record of an item is shifted from the source to
// the target only after a dry run that checks the target answers. Before the record changes, its previous values are
// written to the audit trail, so a rollback can restore them exactly. Nothing here runs without approve=true.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"pantau/internal/cloudflare"
	"pantau/internal/migration"
	"pantau/internal/migrationdata"
	"pantau/internal/store"
)

var healthPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~/%?=&+-]{0,256}$`)

// dnsState is a DNS record's content as it matters for a cutover.
type dnsState struct {
	Type    string `json:"type"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied *bool  `json:"proxied,omitempty"`
}

// dnsEvidence names the record and both states, and is what the audit trail keeps.
type dnsEvidence struct {
	ZoneID   string   `json:"zone_id"`
	RecordID string   `json:"record_id"`
	Name     string   `json:"name"`
	Previous dnsState `json:"previous"`
	Next     dnsState `json:"next"`
}

type healthReport struct {
	Address    string `json:"address"`
	Port       int    `json:"port"`
	TCPOK      bool   `json:"tcp_ok"`
	HTTPStatus int    `json:"http_status"`
	HTTPOK     bool   `json:"http_ok"`
	Error      string `json:"error,omitempty"`
}

type cutoverRequest struct {
	CloudflareAccountID int64    `json:"cloudflare_account_id"`
	NewContent          string   `json:"new_content"` // default: the target host's address
	NewTTL              int      `json:"new_ttl"`     // 1 = automatic; default keeps the current TTL
	Proxied             *bool    `json:"proxied"`     // nil keeps the current proxy status
	PurgeURLs           []string `json:"purge_urls"`
	HealthPort          int      `json:"health_port"` // default 80
	HealthPath          string   `json:"health_path"` // default /
	DryRun              bool     `json:"dry_run"`
	Approve             bool     `json:"approve"`
}

type cutoverPlan struct {
	Current  dnsState     `json:"current"`
	Next     dnsState     `json:"next"`
	ZoneID   string       `json:"zone_id"`
	RecordID string       `json:"record_id"`
	Name     string       `json:"name"`
	Health   healthReport `json:"health"`
	Blockers []string     `json:"blockers"`
	Allowed  bool         `json:"allowed"`
}

// cfClient returns a Cloudflare client for a registered account. Tests point its BaseURL at a mock.
func (s *Server) migrationCloudflare(accountID int64) (*cloudflare.Client, error) {
	acct, err := s.db.GetCloudflareAccount(accountID)
	if err != nil {
		return nil, err
	}
	if acct == nil {
		return nil, errors.New("cloudflare account not found")
	}
	c := cloudflare.New(acct.APIToken)
	if s.migrationSeam.CFBase != "" {
		c.BaseURL = s.migrationSeam.CFBase
	}
	return c, nil
}

// healthCheck proves the address answers on TCP and over HTTP before any record points at it. A 5xx answer fails it.
func healthCheck(ctx context.Context, addr string, port int, path string) healthReport {
	h := healthReport{Address: addr, Port: port}
	// The address must be a bare host name or IP and the path a plain URL path: nothing that could change the URL's host.
	if err := migrationdata.ValidHost(addr); err != nil {
		h.Error = "invalid target address"
		return h
	}
	if err := migrationdata.ValidPort(port); err != nil {
		h.Error = "invalid health port"
		return h
	}
	if path == "" {
		path = "/"
	}
	if !healthPathRe.MatchString(path) || strings.Contains(path, "..") {
		h.Error = "invalid health path"
		return h
	}
	hostPort := net.JoinHostPort(addr, strconv.Itoa(port))
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", hostPort)
	if err != nil {
		h.Error = "TCP connection failed"
		return h
	}
	conn.Close()
	h.TCPOK = true

	scheme := "http"
	if port == 443 {
		scheme = "https"
	}
	// #nosec G704 -- the address and path are validated above; the scheme is fixed here. This connects to the target the
	// operator chose so the cutover can prove it answers before any record points at it.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+hostPort+path, nil)
	if err != nil {
		h.Error = "invalid health path"
		return h
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req) // #nosec G704 -- same request as above; see the validation at the top of healthCheck
	if err != nil {
		h.Error = "HTTP request failed"
		return h
	}
	resp.Body.Close()
	h.HTTPStatus = resp.StatusCode
	h.HTTPOK = resp.StatusCode < 500
	return h
}

// planCutover reads the live record and the target and decides whether the cutover may go ahead.
func (s *Server) planCutover(ctx context.Context, item *store.MigrationItem, req cutoverRequest) (cutoverPlan, error) {
	var p cutoverPlan
	p.Blockers = []string{}
	if item.Status != migration.Verified {
		p.Blockers = append(p.Blockers, "the item must be verified before its DNS is cut over (it is "+item.Status+")")
	}
	if !cloudflare.ValidID(item.CFZoneID) || item.CFRecordName == "" {
		p.Blockers = append(p.Blockers, "the item has no Cloudflare zone and record")
		p.Allowed = false
		return p, nil
	}
	if req.CloudflareAccountID == 0 {
		p.Blockers = append(p.Blockers, "choose the Cloudflare account that owns the zone")
		return p, nil
	}
	cf, err := s.migrationCloudflare(req.CloudflareAccountID)
	if err != nil {
		return p, err
	}
	records, err := cf.ListDNSRecords(ctx, item.CFZoneID)
	if err != nil {
		return p, fmt.Errorf("list DNS records: %w", err)
	}
	var matches []cloudflare.DNSRecord
	for _, r := range records {
		if strings.EqualFold(r.Name, item.CFRecordName) && (r.Type == "A" || r.Type == "AAAA" || r.Type == "CNAME") {
			matches = append(matches, r)
		}
	}
	switch len(matches) {
	case 0:
		p.Blockers = append(p.Blockers, "no A, AAAA or CNAME record named "+item.CFRecordName+" in the zone")
		return p, nil
	case 1:
	default:
		p.Blockers = append(p.Blockers, "more than one record is named "+item.CFRecordName+": cannot choose one safely")
		return p, nil
	}
	rec := matches[0]
	p.ZoneID, p.RecordID, p.Name = item.CFZoneID, rec.ID, rec.Name
	p.Current = dnsState{Type: rec.Type, Content: rec.Content, TTL: rec.TTL, Proxied: rec.Proxied}

	target, err := s.targetAddress(item, req.NewContent)
	if err != nil {
		p.Blockers = append(p.Blockers, err.Error())
		return p, nil
	}
	ttl := req.NewTTL
	if ttl == 0 {
		ttl = rec.TTL
	}
	proxied := rec.Proxied
	if req.Proxied != nil {
		proxied = req.Proxied
	}
	p.Next = dnsState{Type: rec.Type, Content: target, TTL: ttl, Proxied: proxied}

	port := req.HealthPort
	if port == 0 {
		port = 80
	}
	p.Health = healthCheck(ctx, target, port, req.HealthPath)
	if !p.Health.TCPOK {
		p.Blockers = append(p.Blockers, "the target does not accept TCP on port "+strconv.Itoa(port))
	} else if !p.Health.HTTPOK {
		p.Blockers = append(p.Blockers, "the target does not answer healthily over HTTP (status "+strconv.Itoa(p.Health.HTTPStatus)+")")
	}
	p.Allowed = len(p.Blockers) == 0
	return p, nil
}

// cutoverTargets are the only addresses a cutover may point at: the item's target reference and its target host's
// address. Anything else is refused, so a request cannot steer DNS or the health probe to an arbitrary host.
func (s *Server) cutoverTargets(item *store.MigrationItem) []string {
	var out []string
	if item.TargetHostID != 0 {
		if h, err := s.db.GetHost(item.TargetHostID); err == nil && h != nil && h.Host != "" {
			out = append(out, h.Host)
		}
	}
	if item.TargetRef != "" && !containsString(out, item.TargetRef) {
		out = append(out, item.TargetRef)
	}
	return out
}

// targetAddress is the explicit new content when it is one of the item's targets, or the first target when none is given.
func (s *Server) targetAddress(item *store.MigrationItem, explicit string) (string, error) {
	allowed := s.cutoverTargets(item)
	if len(allowed) == 0 {
		return "", errors.New("the item has no target reference or target host to cut over to")
	}
	explicit = strings.TrimSpace(explicit)
	if explicit == "" {
		return allowed[0], nil
	}
	if containsString(allowed, explicit) {
		return explicit, nil
	}
	return "", fmt.Errorf("new_content %q is not one of the item's targets (%s)", explicit, strings.Join(allowed, ", "))
}

func (s *Server) handleMigrationDNSCutover(w http.ResponseWriter, r *http.Request, seg string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := migrationID(w, seg)
	if !ok {
		return
	}
	var req cutoverRequest
	if !decodeMigrationBody(w, r, &req) {
		return
	}
	item, err := s.db.GetMigrationItem(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if item == nil {
		writeMigrationError(w, http.StatusNotFound, errors.New("item not found"))
		return
	}
	if ip := net.ParseIP(strings.TrimSpace(req.NewContent)); ip != nil && ip.IsLinkLocalUnicast() {
		writeMigrationError(w, http.StatusBadRequest, errors.New("link-local addresses (169.254.0.0/16) are never valid cutover targets"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	plan, err := s.planCutover(ctx, item, req)
	if err != nil {
		writeMigrationError(w, http.StatusBadGateway, errors.New(scrubRunError(err)))
		return
	}
	if req.DryRun {
		s.recordDNSEvent(item, true, "dns cutover dry run: "+verdictOfPlan(plan), plan)
		writeJSON(w, http.StatusOK, map[string]interface{}{"dry_run": true, "plan": plan})
		return
	}
	if !plan.Allowed {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{"error": "the cutover is blocked", "plan": plan})
		return
	}
	if !req.Approve {
		writeMigrationError(w, http.StatusUnprocessableEntity, errors.New("approval required: confirm the DNS change, then send approve: true"))
		return
	}
	s.applyCutover(ctx, w, item, req, plan)
}

func verdictOfPlan(p cutoverPlan) string {
	if p.Allowed {
		return "allowed"
	}
	return "blocked: " + strings.Join(p.Blockers, "; ")
}

// applyCutover writes the snapshot first, then changes the record, then moves the item to cutover. Every rule of that move
// is checked before Cloudflare is called, and a move that fails after the record changed restores the record at once.
// Purge, inspection and parity run after the move and cannot undo it.
func (s *Server) applyCutover(ctx context.Context, w http.ResponseWriter, item *store.MigrationItem, req cutoverRequest, plan cutoverPlan) {
	if !s.migrationRuns.claim(item.ID) {
		writeMigrationError(w, http.StatusConflict, errors.New("a sync or cutover is already running for this item"))
		return
	}
	defer s.migrationRuns.release(item.ID)

	fresh, err := s.db.GetMigrationItem(item.ID)
	if err != nil || fresh == nil {
		writeMigrationError(w, http.StatusConflict, errors.New("the item could not be reloaded before the cutover"))
		return
	}
	if fresh.Status != migration.Verified {
		writeMigrationError(w, http.StatusConflict, fmt.Errorf("the item is %s: only a verified item is cut over", fresh.Status))
		return
	}
	if missing := migration.MissingFor(migration.Cutover, migration.ItemFacts{HasRollbackPlan: strings.TrimSpace(fresh.RollbackPlan) != ""}); len(missing) > 0 {
		writeMigrationError(w, http.StatusUnprocessableEntity, errors.New("blocked: "+strings.Join(missing, "; ")))
		return
	}
	cf, err := s.migrationCloudflare(req.CloudflareAccountID)
	if err != nil {
		writeMigrationError(w, http.StatusBadGateway, err)
		return
	}
	ev := dnsEvidence{ZoneID: plan.ZoneID, RecordID: plan.RecordID, Name: plan.Name, Previous: plan.Current, Next: plan.Next}
	// The previous values are durable before the record is touched; a rollback depends on them.
	s.recordDNSEvent(item, false, "dns snapshot before cutover", ev)

	if _, err := cf.UpdateDNSRecord(ctx, plan.ZoneID, plan.RecordID, cloudflare.DNSRecordInput{
		Type: plan.Next.Type, Name: plan.Name, Content: plan.Next.Content, TTL: plan.Next.TTL, Proxied: plan.Next.Proxied,
	}); err != nil {
		s.recordDNSEvent(item, false, "dns cutover failed: the record was not changed", ev)
		writeMigrationError(w, http.StatusBadGateway, errors.New(scrubRunError(err)))
		return
	}
	if s.migrationSeam.AfterDNSChange != nil {
		s.migrationSeam.AfterDNSChange()
	}

	moveEv := store.MigrationEvent{WaveID: item.WaveID, ItemID: item.ID, FromStatus: migration.Verified, ToStatus: migration.Cutover,
		Actor: migrationActor, Summary: "dns cutover: " + plan.Current.Content + " → " + plan.Next.Content}
	if err := s.db.TransitionMigrationItem(item.ID, migration.Verified, migration.Cutover, moveEv); err != nil {
		// The record already points at the target but the item did not move: put the record back before answering.
		comp := restoreRecord(ctx, cf, plan)
		s.recordDNSEvent(item, false, "dns cutover reverted: "+comp, ev)
		writeMigrationError(w, http.StatusConflict, errors.New("the item did not move to cutover ("+err.Error()+"); "+comp))
		return
	}
	s.recordDNSEvent(item, false, "dns cutover applied", ev, true)

	purged := ""
	if len(req.PurgeURLs) > 0 {
		if err := cf.PurgeCache(ctx, plan.ZoneID, cloudflare.PurgeRequest{Files: req.PurgeURLs}); err != nil {
			purged = "cache purge failed: " + scrubRunError(err)
		} else {
			purged = "cache purged for " + strconv.Itoa(len(req.PurgeURLs)) + " URL(s)"
		}
	}
	inspection := "not run"
	if s.inspector != nil && item.TargetHostID != 0 {
		if err := s.inspector.InspectHostWithTimeout(item.TargetHostID, 60*time.Second); err != nil {
			inspection = "failed: " + scrubRunError(err)
		} else {
			inspection = "completed"
		}
	}
	current, _ := s.db.GetMigrationItem(item.ID)
	result := map[string]interface{}{"status": migration.Cutover, "purge": purged, "inspection": inspection}
	if parity, perr := s.parityFor(current); perr == nil {
		if raw, err := json.Marshal(parity); err == nil {
			_ = s.db.SetMigrationItemParity(item.ID, string(raw))
		}
		result["parity"] = parity
	} else {
		result["parity_error"] = perr.Error()
	}
	writeJSON(w, http.StatusOK, result)
}

// restoreRecord puts the record back to the content it had before the cutover. It reports what happened, for the audit
// trail and the operator.
func restoreRecord(ctx context.Context, cf *cloudflare.Client, plan cutoverPlan) string {
	_, err := cf.UpdateDNSRecord(ctx, plan.ZoneID, plan.RecordID, cloudflare.DNSRecordInput{
		Type: plan.Current.Type, Name: plan.Name, Content: plan.Current.Content, TTL: plan.Current.TTL, Proxied: plan.Current.Proxied,
	})
	if err != nil {
		return "restoring the record failed (" + scrubRunError(err) + "): restore it from the audit trail"
	}
	return "the record was restored to its previous content"
}

// Previous returns the state the record had before the cutover.
func (p cutoverPlan) Previous() dnsState { return p.Current }

// recordDNSEvent appends an audit row. The optional flag marks the row as the one a rollback looks for.
func (s *Server) recordDNSEvent(item *store.MigrationItem, dry bool, summary string, payload any, applied ...bool) {
	details := map[string]interface{}{"dns": payload}
	if len(applied) > 0 && applied[0] {
		details["dns_applied"] = true
	}
	if summary == "dns snapshot before cutover" {
		details["dns_previous"] = true
	}
	b, _ := json.Marshal(details)
	_ = s.db.RecordMigrationEvent(store.MigrationEvent{WaveID: item.WaveID, ItemID: item.ID, FromStatus: item.Status, ToStatus: item.Status,
		DryRun: dry, Actor: migrationActor, Summary: summary, DetailsJSON: string(b)})
}

// ---- rollback

type rollbackRequest struct {
	CloudflareAccountID int64  `json:"cloudflare_account_id"`
	Reason              string `json:"reason"`
	SourceStopped       bool   `json:"source_stopped"` // the operator stopped the source service during the cutover
	DryRun              bool   `json:"dry_run"`
	Approve             bool   `json:"approve"`
}

// dnsRestorePoint finds the cutover the DNS is still on: the newest applied one, unless a later rollback already undid it.
func (s *Server) dnsRestorePoint(itemID int64) (dnsEvidence, bool, error) {
	evs, err := s.db.ListMigrationEvents(itemID)
	if err != nil {
		return dnsEvidence{}, false, err
	}
	for _, ev := range evs { // newest first
		var d struct {
			DNS         dnsEvidence `json:"dns"`
			DNSApplied  bool        `json:"dns_applied"`
			DNSReverted bool        `json:"dns_reverted"`
		}
		if json.Unmarshal([]byte(ev.DetailsJSON), &d) != nil {
			continue
		}
		if d.DNSReverted {
			return dnsEvidence{}, false, nil
		}
		if d.DNSApplied {
			return d.DNS, true, nil
		}
	}
	return dnsEvidence{}, false, nil
}

// rollbackChecklist lists the steps that bring the service back on the source. Only the source-side steps need the operator.
func rollbackChecklist(item *store.MigrationItem, dnsReverted bool, sourceStopped bool) []string {
	var out []string
	if dnsReverted {
		out = append(out, "DNS record restored to its previous value: traffic returns to the source")
	}
	if sourceStopped {
		out = append(out, "start the service on the source host again", "confirm the source answers on its usual port",
			"check the health of the source before closing the incident")
	} else {
		out = append(out, "the source service was not stopped: nothing to start again")
	}
	out = append(out, "keep the target running until the source is confirmed healthy, then decide the next step")
	return out
}

func (s *Server) handleMigrationRollback(w http.ResponseWriter, r *http.Request, seg string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := migrationID(w, seg)
	if !ok {
		return
	}
	var req rollbackRequest
	if !decodeMigrationBody(w, r, &req) {
		return
	}
	item, err := s.db.GetMigrationItem(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if item == nil {
		writeMigrationError(w, http.StatusNotFound, errors.New("item not found"))
		return
	}
	if _, err := migration.CheckTransition(item.Status, migration.RolledBack); err != nil {
		writeMigrationError(w, http.StatusConflict, err)
		return
	}
	if err := migration.ValidateReason(req.Reason); err != nil {
		writeMigrationError(w, http.StatusUnprocessableEntity, err)
		return
	}
	restore, hasDNS, err := s.dnsRestorePoint(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if hasDNS && req.CloudflareAccountID == 0 {
		writeMigrationError(w, http.StatusUnprocessableEntity, errors.New("choose the Cloudflare account to restore the DNS record"))
		return
	}

	if req.DryRun {
		preview := map[string]interface{}{"dry_run": true, "dns_restored": hasDNS, "checklist": rollbackChecklist(item, hasDNS, req.SourceStopped)}
		if hasDNS {
			preview["restore_to"] = restore.Previous
			preview["record"] = map[string]string{"zone_id": restore.ZoneID, "record_id": restore.RecordID, "name": restore.Name}
		}
		s.recordDNSEvent(item, true, "rollback dry run", preview)
		writeJSON(w, http.StatusOK, preview)
		return
	}
	if !req.Approve {
		writeMigrationError(w, http.StatusUnprocessableEntity, errors.New("approval required: confirm the rollback, then send approve: true"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if hasDNS {
		cf, err := s.migrationCloudflare(req.CloudflareAccountID)
		if err != nil {
			writeMigrationError(w, http.StatusBadGateway, err)
			return
		}
		if _, err := cf.UpdateDNSRecord(ctx, restore.ZoneID, restore.RecordID, cloudflare.DNSRecordInput{
			Type: restore.Previous.Type, Name: restore.Name, Content: restore.Previous.Content, TTL: restore.Previous.TTL, Proxied: restore.Previous.Proxied,
		}); err != nil {
			// Nothing has moved yet: the item keeps its status and the DNS keeps the target, so the attempt can be repeated.
			writeMigrationError(w, http.StatusBadGateway, errors.New("restoring the DNS failed: "+scrubRunError(err)))
			return
		}
		s.recordDNSEvent(item, false, "dns restored to its previous value", restore)
		// The reverted marker closes the applied cutover, so a second rollback does not restore it again.
		b, _ := json.Marshal(map[string]interface{}{"dns": restore, "dns_reverted": true})
		_ = s.db.RecordMigrationEvent(store.MigrationEvent{WaveID: item.WaveID, ItemID: item.ID, FromStatus: item.Status, ToStatus: item.Status,
			Actor: migrationActor, Summary: "dns reverted", DetailsJSON: string(b)})
	}

	ev := store.MigrationEvent{WaveID: item.WaveID, ItemID: item.ID, FromStatus: item.Status, ToStatus: migration.RolledBack,
		Actor: migrationActor, Summary: fmt.Sprintf("%s → %s: %s", item.Status, migration.RolledBack, strings.TrimSpace(req.Reason))}
	if err := s.db.TransitionMigrationItem(id, item.Status, migration.RolledBack, ev); err != nil {
		writeMigrationError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"status": migration.RolledBack, "dns_restored": hasDNS,
		"checklist": rollbackChecklist(item, hasDNS, req.SourceStopped)})
}
