package web

// VM discovery for Cloud Accounts (Milestone 1.2). A GCP or AWS account lists its VMs and each one is flagged as
// registered (Pantau already manages it) or unregistered. Import turns chosen VMs into Hosts. The provider is only
// ever read; the one write is the local Host insert when an import is not a dry run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"pantau/internal/cloudinv"
	"pantau/internal/store"
)

const cloudVMCacheTTL = 30 * time.Second

// cloudVMCache holds one discovery result per account and region. Failed lookups are never cached.
type cloudVMCache struct {
	mu      sync.Mutex
	entries map[string]cloudVMEntry
}

type cloudVMEntry struct {
	at  time.Time
	vms []cloudinv.Instance
}

func (c *cloudVMCache) get(key string, now time.Time) ([]cloudinv.Instance, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || now.Sub(e.at) > cloudVMCacheTTL {
		return nil, time.Time{}, false
	}
	return e.vms, e.at, true
}

func (c *cloudVMCache) put(key string, vms []cloudinv.Instance, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]cloudVMEntry{}
	}
	c.entries[key] = cloudVMEntry{at: now, vms: vms}
}

// discoveredVM is one VM with its registration status. HostID is set only when registered.
type discoveredVM struct {
	cloudinv.Instance
	Status string `json:"status"` // registered | unregistered
	HostID int64  `json:"host_id,omitempty"`
}

// listCloudVMs returns the account's VMs. refresh bypasses the 30s cache; the result is then cached again.
func (s *Server) listCloudVMs(ctx context.Context, acct *store.TFCloudAccount, region string, refresh bool) ([]cloudinv.Instance, time.Time, bool, error) {
	key := fmt.Sprintf("%d|%s", acct.ID, region)
	now := time.Now()
	if !refresh {
		if vms, at, ok := s.cloudVMs.get(key, now); ok {
			return vms, at, true, nil
		}
	}
	client := cloudinv.DefaultClient(nil)
	if s.cloudVMClient != nil {
		client = *s.cloudVMClient
	}
	vms, err := client.Discover(ctx, acct.Provider, acct.Fields, region)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	now = time.Now()
	s.cloudVMs.put(key, vms, now)
	return vms, now, false, nil
}

// matchCloudVMs flags each VM as registered when a Host already points at it. A Host matches by provider and
// instance ID, or by an address that is the VM's public IP, or its private IP within the same provider.
func matchCloudVMs(vms []cloudinv.Instance, hosts []store.Host) []discoveredVM {
	out := make([]discoveredVM, 0, len(vms))
	for _, vm := range vms {
		d := discoveredVM{Instance: vm, Status: "unregistered"}
		for i := range hosts {
			if hostManagesVM(&hosts[i], vm) {
				d.Status = "registered"
				d.HostID = hosts[i].ID
				break
			}
		}
		out = append(out, d)
	}
	return out
}

func hostManagesVM(h *store.Host, vm cloudinv.Instance) bool {
	if vm.InstanceID != "" && h.Provider == vm.Provider && h.InstanceID == vm.InstanceID {
		return true
	}
	if vm.PublicIP != "" && h.Host == vm.PublicIP {
		return true
	}
	return vm.PrivateIP != "" && h.Provider == vm.Provider && h.Host == vm.PrivateIP
}

// handleCloudAccountDiscovery routes /api/cloud-accounts/{id}/discover-hosts and /api/cloud-accounts/{id}/import-hosts.
func (s *Server) handleCloudAccountDiscovery(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/cloud-accounts/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid cloud account id"})
		return
	}
	acct, err := s.db.GetTFCloudAccount(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if acct == nil {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "cloud account not found"})
		return
	}
	switch {
	case parts[1] == "discover-hosts" && r.Method == http.MethodGet:
		s.handleCloudDiscover(w, r, acct)
	case parts[1] == "import-hosts" && r.Method == http.MethodPost:
		s.handleCloudImport(w, r, acct)
	case parts[1] == "discover-hosts" || parts[1] == "import-hosts":
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleCloudDiscover(w http.ResponseWriter, r *http.Request, acct *store.TFCloudAccount) {
	region := strings.TrimSpace(r.URL.Query().Get("region"))
	refresh := r.URL.Query().Get("refresh") == "true"
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	vms, fetched, cached, err := s.listCloudVMs(ctx, acct, region, refresh)
	if err != nil {
		writeCloudDiscoveryError(w, err)
		return
	}
	hosts, err := s.db.ListHosts()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	matched := matchCloudVMs(vms, hosts)
	registered := 0
	for _, d := range matched {
		if d.Status == "registered" {
			registered++
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"account":      map[string]interface{}{"id": acct.ID, "name": acct.Name, "provider": acct.Provider},
		"region":       region,
		"cached":       cached,
		"fetched_at":   fetched,
		"vms":          matched,
		"registered":   registered,
		"unregistered": len(matched) - registered,
	})
}

// writeCloudDiscoveryError maps a provider failure to 400 (unsupported account type) or 502 (the provider said no).
func writeCloudDiscoveryError(w http.ResponseWriter, err error) {
	code := http.StatusBadGateway
	if errors.Is(err, cloudinv.ErrUnsupported) {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, map[string]interface{}{"error": err.Error()})
}

type cloudImportRequest struct {
	InstanceIDs []string `json:"instance_ids"`
	Region      string   `json:"region"`
	Address     string   `json:"address"` // public | private; empty prefers public when the VM has one
	User        string   `json:"user"`
	Port        int      `json:"port"`
	KeyID       int64    `json:"key_id"` // SSH Key Library entry; 0 uses the global key
	Environment string   `json:"environment"`
	DryRun      bool     `json:"dry_run"`
}

// cloudImportResult reports one VM of an import. Status is would_import, imported, skipped, not_found or error.
type cloudImportResult struct {
	InstanceID string `json:"instance_id"`
	Name       string `json:"name,omitempty"`
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	Host       string `json:"host,omitempty"`
	HostID     int64  `json:"host_id,omitempty"`
}

const maxCloudImportVMs = 200

func (s *Server) handleCloudImport(w http.ResponseWriter, r *http.Request, acct *store.TFCloudAccount) {
	var req cloudImportRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "bad request"})
		return
	}
	if len(req.InstanceIDs) == 0 || len(req.InstanceIDs) > maxCloudImportVMs {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": fmt.Sprintf("choose 1 to %d VMs", maxCloudImportVMs)})
		return
	}
	switch req.Address {
	case "", "public", "private":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "address must be public or private"})
		return
	}
	if req.Port <= 0 {
		req.Port = 22
	}
	req.User = strings.TrimSpace(req.User)
	if req.User == "" {
		req.User = "root"
	}
	if req.KeyID < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid key_id"})
		return
	}
	if req.KeyID > 0 {
		key, err := s.db.GetSSHKey(req.KeyID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if key == nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": fmt.Sprintf("ssh key %d not found", req.KeyID)})
			return
		}
	}

	// Import always reads the provider afresh, so an address that changed since the last list is not used.
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	vms, _, _, err := s.listCloudVMs(ctx, acct, strings.TrimSpace(req.Region), true)
	if err != nil {
		writeCloudDiscoveryError(w, err)
		return
	}
	hosts, err := s.db.ListHosts()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	byID := map[string]discoveredVM{}
	for _, d := range matchCloudVMs(vms, hosts) {
		byID[d.InstanceID] = d
	}

	env := strings.TrimSpace(req.Environment)
	results := make([]cloudImportResult, 0, len(req.InstanceIDs))
	seen := map[string]bool{}
	imported := 0
	for _, id := range req.InstanceIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		d, ok := byID[id]
		if !ok {
			results = append(results, cloudImportResult{InstanceID: id, Status: "not_found", Reason: "no such VM in this account and region"})
			continue
		}
		res := cloudImportResult{InstanceID: id, Name: d.Name}
		if d.Status == "registered" {
			res.Status, res.Reason, res.HostID = "skipped", "already registered", d.HostID
			results = append(results, res)
			continue
		}
		addr := chooseVMAddress(d.Instance, req.Address)
		if addr == "" {
			res.Status, res.Reason = "error", "the VM has no IP address to connect to"
			results = append(results, res)
			continue
		}
		h := store.Host{
			Name: d.Name, Host: addr, Port: req.Port, User: req.User, KeyID: req.KeyID,
			Provider: d.Provider, Region: d.Region, CloudAccountID: acct.ID, InstanceID: d.InstanceID, Environment: env,
		}
		h.NormalizeLocation()
		if err := s.validHostLocation(&h); err != nil {
			res.Status, res.Reason, res.Host = "error", err.Error(), addr
			results = append(results, res)
			continue
		}
		res.Host = addr
		if req.DryRun {
			res.Status = "would_import"
			results = append(results, res)
			continue
		}
		hostID, err := s.db.CreateHost(&h)
		if err != nil {
			res.Status, res.Reason = "error", "could not save the host"
			results = append(results, res)
			continue
		}
		res.Status, res.HostID = "imported", hostID
		imported++
		results = append(results, res)
	}
	if imported > 0 {
		s.invalidateGlobe()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"dry_run":  req.DryRun,
		"imported": imported,
		"results":  results,
	})
}

// chooseVMAddress picks the SSH address: the requested kind when the VM has it, otherwise the other kind.
func chooseVMAddress(vm cloudinv.Instance, prefer string) string {
	if prefer == "private" {
		if vm.PrivateIP != "" {
			return vm.PrivateIP
		}
		return vm.PublicIP
	}
	if vm.PublicIP != "" {
		return vm.PublicIP
	}
	return vm.PrivateIP
}
