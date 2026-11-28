package web

// Migration waves and items (Milestone 2.1): CRUD, the status transitions with dry-run, the verification record and the
// audit trail. Nothing here touches a host. A transition only records where an item stands, so no approval gate applies
// yet; the steps that do act on hosts will need one when they are added.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"pantau/internal/migration"
	"pantau/internal/store"
)

// migrationActor is the operator identity recorded on audit rows. Pantau has a single operator login, so it is fixed.
const migrationActor = "operator"

const maxMigrationRequestBytes = 64 << 10

func (s *Server) handleMigration(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/migration/"), "/"), "/")
	switch {
	case len(parts) == 1 && parts[0] == "waves":
		s.handleMigrationWaves(w, r)
	case len(parts) == 2 && parts[0] == "waves":
		s.handleMigrationWave(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "waves" && parts[2] == "items":
		s.handleMigrationWaveItems(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "waves" && parts[2] == "transition":
		s.handleMigrationWaveTransition(w, r, parts[1])
	case len(parts) == 2 && parts[0] == "items":
		s.handleMigrationItem(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "items" && parts[2] == "transition":
		s.handleMigrationItemTransition(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "items" && parts[2] == "events":
		s.handleMigrationItemEvents(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "items" && parts[2] == "verification":
		s.handleMigrationVerification(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "items" && parts[2] == "check-parity":
		s.handleMigrationCheckParity(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "items" && parts[2] == "sync-data":
		s.handleMigrationSyncData(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "items" && parts[2] == "cutover-dns":
		s.handleMigrationDNSCutover(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "items" && parts[2] == "rollback":
		s.handleMigrationRollback(w, r, parts[1])
	default:
		http.NotFound(w, r)
	}
}

// migrationID parses a path segment and answers 400 itself when it is not a positive integer.
func migrationID(w http.ResponseWriter, seg string) (int64, bool) {
	id, err := strconv.ParseInt(seg, 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid id"})
		return 0, false
	}
	return id, true
}

func writeMigrationError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]interface{}{"error": err.Error()})
}

func decodeMigrationBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMigrationRequestBytes)).Decode(v); err != nil {
		writeMigrationError(w, http.StatusBadRequest, errors.New("bad request"))
		return false
	}
	return true
}

// ---- waves

func (s *Server) handleMigrationWaves(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		waves, err := s.db.ListMigrationWaves()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, waves)
	case http.MethodPost:
		var in store.MigrationWave
		if !decodeMigrationBody(w, r, &in) {
			return
		}
		if err := validateMigrationWave(&in); err != nil {
			writeMigrationError(w, http.StatusBadRequest, err)
			return
		}
		id, err := s.db.CreateMigrationWave(&in)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		wave, _ := s.db.GetMigrationWave(id)
		writeJSON(w, http.StatusCreated, wave)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleMigrationWave(w http.ResponseWriter, r *http.Request, seg string) {
	id, ok := migrationID(w, seg)
	if !ok {
		return
	}
	wave, err := s.db.GetMigrationWave(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if wave == nil {
		writeMigrationError(w, http.StatusNotFound, errors.New("wave not found"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		items, err := s.db.ListMigrationItems(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		views := make([]map[string]interface{}, 0, len(items))
		for i := range items {
			views = append(views, s.itemView(&items[i]))
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"wave": wave, "items": views})
	case http.MethodPut:
		var in store.MigrationWave
		if !decodeMigrationBody(w, r, &in) {
			return
		}
		in.ID = id
		if err := validateMigrationWave(&in); err != nil {
			writeMigrationError(w, http.StatusBadRequest, err)
			return
		}
		if err := s.db.UpdateMigrationWave(&in); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		updated, _ := s.db.GetMigrationWave(id)
		writeJSON(w, http.StatusOK, updated)
	case http.MethodDelete:
		if err := s.db.DeleteMigrationWave(id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func validateMigrationWave(w *store.MigrationWave) error {
	w.Name = strings.TrimSpace(w.Name)
	w.Description = strings.TrimSpace(w.Description)
	w.ScheduledWindow = strings.TrimSpace(w.ScheduledWindow)
	if w.SourceProvider == "" {
		w.SourceProvider = "on-prem"
	}
	if w.TargetProvider == "" {
		w.TargetProvider = "on-prem"
	}
	switch {
	case w.Name == "" || len(w.Name) > 120:
		return errors.New("name is required (at most 120 characters)")
	case len(w.Description) > 2000:
		return errors.New("description must be at most 2000 characters")
	case len(w.ScheduledWindow) > 120:
		return errors.New("scheduled_window must be at most 120 characters")
	case !containsString(store.HostProviders, w.SourceProvider):
		return fmt.Errorf("invalid source_provider %q", w.SourceProvider)
	case !containsString(store.HostProviders, w.TargetProvider):
		return fmt.Errorf("invalid target_provider %q", w.TargetProvider)
	}
	return nil
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ---- items

func (s *Server) handleMigrationWaveItems(w http.ResponseWriter, r *http.Request, seg string) {
	waveID, ok := migrationID(w, seg)
	if !ok {
		return
	}
	wave, err := s.db.GetMigrationWave(waveID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if wave == nil {
		writeMigrationError(w, http.StatusNotFound, errors.New("wave not found"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		items, err := s.db.ListMigrationItems(waveID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		views := make([]map[string]interface{}, 0, len(items))
		for i := range items {
			views = append(views, s.itemView(&items[i]))
		}
		writeJSON(w, http.StatusOK, views)
	case http.MethodPost:
		var in store.MigrationItem
		if !decodeMigrationBody(w, r, &in) {
			return
		}
		in.WaveID = waveID
		if err := s.validateMigrationItem(&in); err != nil {
			writeMigrationError(w, http.StatusBadRequest, err)
			return
		}
		id, err := s.db.CreateMigrationItem(&in)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		item, _ := s.db.GetMigrationItem(id)
		writeJSON(w, http.StatusCreated, item)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleMigrationItem(w http.ResponseWriter, r *http.Request, seg string) {
	id, ok := migrationID(w, seg)
	if !ok {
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
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.itemView(item))
	case http.MethodPut:
		var in store.MigrationItem
		if !decodeMigrationBody(w, r, &in) {
			return
		}
		in.ID, in.WaveID = id, item.WaveID
		if err := s.validateMigrationItem(&in); err != nil {
			writeMigrationError(w, http.StatusBadRequest, err)
			return
		}
		if err := s.db.UpdateMigrationItem(&in); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		updated, _ := s.db.GetMigrationItem(id)
		writeJSON(w, http.StatusOK, updated)
	case http.MethodDelete:
		if err := s.db.DeleteMigrationItem(id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// validateMigrationItem checks the fields and that every reference it names exists. Optional references are 0 when unset.
func (s *Server) validateMigrationItem(it *store.MigrationItem) error {
	it.Title = strings.TrimSpace(it.Title)
	it.Kind = strings.TrimSpace(it.Kind)
	it.SourceRef = strings.TrimSpace(it.SourceRef)
	it.TargetRef = strings.TrimSpace(it.TargetRef)
	it.CFZoneID = strings.TrimSpace(it.CFZoneID)
	it.CFRecordName = strings.TrimSpace(it.CFRecordName)
	it.RollbackPlan = strings.TrimSpace(it.RollbackPlan)
	switch {
	case it.Title == "" || len(it.Title) > 200:
		return errors.New("title is required (at most 200 characters)")
	case !containsString(migration.Kinds, it.Kind):
		return fmt.Errorf("invalid kind %q: must be one of %s", it.Kind, strings.Join(migration.Kinds, ", "))
	case len(it.SourceRef) > 300 || len(it.TargetRef) > 300:
		return errors.New("source_ref and target_ref must be at most 300 characters")
	case len(it.RollbackPlan) > 4000:
		return errors.New("rollback_plan must be at most 4000 characters")
	case it.SourceHostID < 0 || it.TargetHostID < 0 || it.TerraformWorkspaceID < 0 || it.AnsiblePlaybookID < 0:
		return errors.New("references must not be negative")
	case it.Kind == "dns" && (it.CFZoneID == "" || it.CFRecordName == ""):
		return errors.New("a dns item needs cf_zone_id and cf_record_name")
	}
	for _, ref := range []struct {
		id    int64
		label string
		find  func(int64) (bool, error)
	}{
		{it.SourceHostID, "source_host_id", func(id int64) (bool, error) { h, err := s.db.GetHost(id); return h != nil, err }},
		{it.TargetHostID, "target_host_id", func(id int64) (bool, error) { h, err := s.db.GetHost(id); return h != nil, err }},
		{it.TerraformWorkspaceID, "terraform_workspace_id", func(id int64) (bool, error) { ws, err := s.db.GetTFWorkspace(id); return ws != nil, err }},
		{it.AnsiblePlaybookID, "ansible_playbook_id", func(id int64) (bool, error) { p, err := s.db.GetAnsiblePlaybook(id); return p != nil, err }},
	} {
		if ref.id == 0 {
			continue
		}
		found, err := ref.find(ref.id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%s %d does not exist", ref.label, ref.id)
		}
	}
	return nil
}

// ---- transitions

// transitionRequest is the body of both transition endpoints.
type transitionRequest struct {
	To     string `json:"to"`
	Reason string `json:"reason"`
	DryRun bool   `json:"dry_run"`
}

// transitionOutcome is the answer to a transition. Blockers lists everything that stops the move, dry run or not.
type transitionOutcome struct {
	From           string   `json:"from"`
	To             string   `json:"to"`
	ReasonRequired bool     `json:"reason_required"`
	Allowed        bool     `json:"allowed"`
	DryRun         bool     `json:"dry_run"`
	Blockers       []string `json:"blockers"`
}

// evaluateTransition applies the state machine, the reason rule and the prerequisites. blockers is empty when the move may go.
func evaluateTransition(from, to, reason string, prereq []string) (transitionOutcome, error) {
	out := transitionOutcome{From: from, To: to, Blockers: []string{}}
	reasonRequired, err := migration.CheckTransition(from, to)
	if err != nil {
		return out, err
	}
	out.ReasonRequired = reasonRequired
	if reasonRequired {
		if err := migration.ValidateReason(reason); err != nil {
			out.Blockers = append(out.Blockers, err.Error())
		}
	}
	out.Blockers = append(out.Blockers, prereq...)
	out.Allowed = len(out.Blockers) == 0
	return out, nil
}

// applyTransition answers a transition request. Dry runs only record an audit row; real moves apply through the
// compare-and-set in the store and answer 409 when the status changed since the read.
func (s *Server) applyTransition(w http.ResponseWriter, req transitionRequest, from, to string, prereq []string, waveID, itemID int64,
	apply func(ev store.MigrationEvent) error) {
	out, err := evaluateTransition(from, to, req.Reason, prereq)
	if err != nil { // not a legal move (skipped stage, terminal item, unknown status): nothing to record
		writeMigrationError(w, http.StatusConflict, err)
		return
	}
	out.DryRun = req.DryRun
	details, _ := json.Marshal(map[string]interface{}{"reason": strings.TrimSpace(req.Reason), "blockers": out.Blockers})
	ev := store.MigrationEvent{WaveID: waveID, ItemID: itemID, FromStatus: from, ToStatus: to, DryRun: req.DryRun,
		Actor: migrationActor, DetailsJSON: string(details)}
	if req.DryRun {
		ev.Summary = "dry run: " + verdict(out)
		if err := s.db.RecordMigrationEvent(ev); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	if !out.Allowed {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{"error": "the transition is blocked", "transition": out})
		return
	}
	ev.Summary = fmt.Sprintf("%s → %s", from, to)
	if strings.TrimSpace(req.Reason) != "" {
		ev.Summary += ": " + strings.TrimSpace(req.Reason)
	}
	if err := apply(ev); err != nil {
		if errors.Is(err, store.ErrMigrationConflict) {
			writeMigrationError(w, http.StatusConflict, err)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out.DryRun = false
	writeJSON(w, http.StatusOK, out)
}

func verdict(o transitionOutcome) string {
	if o.Allowed {
		return "allowed"
	}
	return "blocked: " + strings.Join(o.Blockers, "; ")
}

func (s *Server) handleMigrationItemTransition(w http.ResponseWriter, r *http.Request, seg string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := migrationID(w, seg)
	if !ok {
		return
	}
	var req transitionRequest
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
	// A forward move needs every reference the item names to still exist; a deleted host or workspace stops it.
	prereq := []string{}
	if migration.IsForward(item.Status, req.To) {
		prereq = append(prereq, s.itemMissingReferences(item)...)
	}
	parityOK := parityPassed(item.LastParityJSON) && s.parityFresh(item)
	if parityPassed(item.LastParityJSON) && !parityOK && req.To == migration.Synced {
		prereq = append(prereq, "the parity check is out of date: a host was inspected after it, run check-parity again")
	}
	facts := migration.ItemFacts{
		HasTarget:       item.TargetHostID > 0 || item.TargetRef != "" || item.TerraformWorkspaceID > 0,
		HasParity:       parityOK, // synced needs a recorded parity check with verdict parity, made after the last inspection
		HasVerification: item.LastVerifyJSON != "",
		HasRollbackPlan: strings.TrimSpace(item.RollbackPlan) != "",
	}
	if _, err := migration.CheckTransition(item.Status, req.To); err == nil {
		prereq = append(prereq, migration.MissingFor(req.To, facts)...)
	}
	s.applyTransition(w, req, item.Status, req.To, prereq, item.WaveID, id, func(ev store.MigrationEvent) error {
		return s.db.TransitionMigrationItem(id, item.Status, req.To, ev)
	})
}

func (s *Server) handleMigrationWaveTransition(w http.ResponseWriter, r *http.Request, seg string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := migrationID(w, seg)
	if !ok {
		return
	}
	var req transitionRequest
	if !decodeMigrationBody(w, r, &req) {
		return
	}
	wave, err := s.db.GetMigrationWave(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if wave == nil {
		writeMigrationError(w, http.StatusNotFound, errors.New("wave not found"))
		return
	}
	items, err := s.db.ListMigrationItems(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	statuses := make([]string, 0, len(items))
	for _, it := range items {
		statuses = append(statuses, it.Status)
	}
	prereq := []string{}
	if _, err := migration.CheckTransition(wave.Status, req.To); err == nil {
		prereq = append(prereq, migration.MissingForWave(req.To, statuses)...)
	}
	s.applyTransition(w, req, wave.Status, req.To, prereq, id, 0, func(ev store.MigrationEvent) error {
		return s.db.TransitionMigrationWave(id, wave.Status, req.To, ev)
	})
}

// ---- verification and audit

func (s *Server) handleMigrationVerification(w http.ResponseWriter, r *http.Request, seg string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := migrationID(w, seg)
	if !ok {
		return
	}
	var in struct {
		Summary string `json:"summary"`
	}
	if !decodeMigrationBody(w, r, &in) {
		return
	}
	summary := strings.TrimSpace(in.Summary)
	if summary == "" || len(summary) > 2000 {
		writeMigrationError(w, http.StatusBadRequest, errors.New("summary is required (at most 2000 characters)"))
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
	record, _ := json.Marshal(map[string]string{"summary": summary, "recorded_at": time.Now().UTC().Format(time.RFC3339), "actor": migrationActor})
	if err := s.db.SetMigrationItemVerification(id, string(record)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	updated, _ := s.db.GetMigrationItem(id)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleMigrationItemEvents(w http.ResponseWriter, r *http.Request, seg string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := migrationID(w, seg)
	if !ok {
		return
	}
	evs, err := s.db.ListMigrationEvents(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, evs)
}
