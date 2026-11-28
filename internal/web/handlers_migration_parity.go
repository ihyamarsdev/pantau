package web

// Direct source-vs-target parity (Milestone 2.2). The two host snapshots come from the latest stored inspection of each
// host. The comparison is pure (internal/migration), and nothing here contacts a host or applies a change.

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

// storedParity is the parity result kept on the item (last_parity_json) and returned to the caller.
type storedParity struct {
	migration.Report
	CheckedAt         string `json:"checked_at"`
	SourceHostID      int64  `json:"source_host_id"`
	TargetHostID      int64  `json:"target_host_id"`
	SourceInspectedAt string `json:"source_inspected_at,omitempty"` // the host's last inspection when parity was checked
	TargetInspectedAt string `json:"target_inspected_at,omitempty"`
}

// parityFresh reports whether the stored verdict still describes the hosts: neither host was inspected after the check.
// A result without inspection times (written before this check existed) is not fresh, so it must be run again.
func (s *Server) parityFresh(item *store.MigrationItem) bool {
	var p storedParity
	if json.Unmarshal([]byte(item.LastParityJSON), &p) != nil || p.SourceInspectedAt == "" || p.TargetInspectedAt == "" {
		return false
	}
	sides := []struct {
		id int64
		at string
	}{{item.SourceHostID, p.SourceInspectedAt}, {item.TargetHostID, p.TargetInspectedAt}}
	for _, side := range sides {
		h, err := s.db.GetHost(side.id)
		if err != nil || h == nil {
			return false
		}
		if side.at == inspectionNever {
			// Checked before the host had any inspection: still fresh only while it has none.
			if h.LastInspected != nil {
				return false
			}
			continue
		}
		checked, err := time.Parse(time.RFC3339Nano, side.at)
		if err != nil {
			return false
		}
		if h.LastInspected != nil && h.LastInspected.After(checked) {
			return false
		}
	}
	return true
}

// inspectionNever marks a host that had no inspection when the parity was checked.
const inspectionNever = "none"

func formatInspected(t *time.Time) string {
	if t == nil {
		return inspectionNever
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// hostSnapshot reads one host's latest inspection into the shape the comparison uses.
func (s *Server) hostSnapshot(hostID int64) (migration.HostSnapshot, error) {
	h, err := s.db.GetHost(hostID)
	if err != nil {
		return migration.HostSnapshot{}, err
	}
	if h == nil {
		return migration.HostSnapshot{}, fmt.Errorf("host %d does not exist", hostID)
	}
	snap := migration.HostSnapshot{Name: h.Name, CPUCores: h.CPUCores, RAMBytes: h.RAMTotalBytes, DiskBytes: h.DiskTotalBytes}

	var ports []store.ListeningPort
	if strings.TrimSpace(h.ListeningPorts) != "" {
		_ = json.Unmarshal([]byte(h.ListeningPorts), &ports) // a malformed list reads as no ports, which parity then reports
	}
	for _, p := range ports {
		snap.ListenPorts = append(snap.ListenPorts, p.Proto+"/"+p.Port)
	}

	containers, err := s.db.ListHostContainers(hostID)
	if err != nil {
		return snap, err
	}
	for _, c := range containers {
		snap.Containers = append(snap.Containers, migration.ContainerInfo{Name: c.Name, Image: c.Image, State: c.State})
	}

	pkgs, err := s.db.GetHostPackages(hostID)
	if err != nil {
		return snap, err
	}
	for _, p := range pkgs {
		snap.Packages = append(snap.Packages, migration.PackageInfo{Name: p.Name, Version: p.Version, Manual: p.IsManual})
		if p.ServiceName != "" && p.ServiceStatus == "active" {
			snap.ActiveServices = append(snap.ActiveServices, strings.TrimSuffix(p.ServiceName, ".service"))
		}
	}

	targets, err := s.db.ListVaultTargets()
	if err != nil {
		return snap, err
	}
	ref := strconv.FormatInt(hostID, 10)
	for _, t := range targets {
		if t.Kind == "host" && t.TargetRef == ref && t.DriftStatus == "drift" {
			snap.VaultDrift = append(snap.VaultDrift, t.Path)
		}
	}
	return snap, nil
}

// parityFor compares the item's source and target hosts. It stores nothing; callers decide whether to keep the result.
func (s *Server) parityFor(item *store.MigrationItem) (storedParity, error) {
	if item.Kind != "host" {
		return storedParity{}, errors.New("parity compares two hosts: the item kind must be host")
	}
	if item.SourceHostID == 0 || item.TargetHostID == 0 {
		return storedParity{}, errors.New("set source_host_id and target_host_id before checking parity")
	}
	src, err := s.hostSnapshot(item.SourceHostID)
	if err != nil {
		return storedParity{}, fmt.Errorf("source: %w", err)
	}
	dst, err := s.hostSnapshot(item.TargetHostID)
	if err != nil {
		return storedParity{}, fmt.Errorf("target: %w", err)
	}
	srcHost, err := s.db.GetHost(item.SourceHostID)
	if err != nil || srcHost == nil {
		return storedParity{}, errors.New("source host does not exist")
	}
	dstHost, err := s.db.GetHost(item.TargetHostID)
	if err != nil || dstHost == nil {
		return storedParity{}, errors.New("target host does not exist")
	}
	return storedParity{
		Report:            migration.CompareHostParity(src, dst),
		CheckedAt:         time.Now().UTC().Format(time.RFC3339),
		SourceHostID:      item.SourceHostID,
		TargetHostID:      item.TargetHostID,
		SourceInspectedAt: formatInspected(srcHost.LastInspected),
		TargetInspectedAt: formatInspected(dstHost.LastInspected),
	}, nil
}

// parityPassed reports whether a stored parity result has the verdict that lets an item enter synced.
func parityPassed(raw string) bool {
	var p struct {
		Verdict string `json:"verdict"`
	}
	return json.Unmarshal([]byte(raw), &p) == nil && p.Verdict == migration.VerdictParity
}

func (s *Server) handleMigrationCheckParity(w http.ResponseWriter, r *http.Request, seg string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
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
	res, err := s.parityFor(item)
	if err != nil {
		writeMigrationError(w, http.StatusUnprocessableEntity, err)
		return
	}
	raw, err := json.Marshal(res)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.db.SetMigrationItemParity(id, string(raw)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
