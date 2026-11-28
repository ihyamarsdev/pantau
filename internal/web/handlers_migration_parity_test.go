package web

import (
	"net/http"
	"strings"
	"testing"

	"pantau/internal/store"
)

// parityHost stores one host with the inspection data parity reads.
func parityHost(t *testing.T, db *store.DB, name string, cpu int, ports string, pkgs []*store.HostPackage, containers []store.HostContainer) int64 {
	t.Helper()
	id, err := db.CreateHost(&store.Host{Name: name, Host: name + ".internal", Port: 22, User: "root"})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := db.GetHost(id)
	h.CPUCores, h.RAMTotalBytes, h.DiskTotalBytes = cpu, 8<<30, 50<<30
	h.ListeningPorts = ports
	if err := db.UpdateHostInspection(h); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceHostPackages(id, pkgs); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceHostContainers(id, containers); err != nil {
		t.Fatal(err)
	}
	return id
}

// The source runs nginx and postgres, listens on 443, and runs a worker container. The target starts out short of CPU.
func paritySeed(t *testing.T, db *store.DB) (src, dst int64) {
	t.Helper()
	pkgs := []*store.HostPackage{
		{Name: "nginx", Version: "1.24.0", IsManual: true, ServiceName: "nginx.service", ServiceStatus: "active"},
		{Name: "postgresql", Version: "16", IsManual: true, ServiceName: "postgresql.service", ServiceStatus: "active"},
	}
	ctrs := []store.HostContainer{{Name: "worker", Image: "app:1", State: "running"}}
	src = parityHost(t, db, "gce-api", 4, `[{"proto":"tcp","port":"443"}]`, pkgs, ctrs)
	dst = parityHost(t, db, "ec2-api", 2, `[{"proto":"tcp","port":"443"}]`, pkgs, ctrs)
	return src, dst
}

func parityItem(t *testing.T, srv *Server, db *store.DB, src, dst int64) string {
	t.Helper()
	waveID := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves", `{"name":"W"}`)))
	return migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves/"+waveID+"/items",
		`{"title":"api","kind":"host","source_host_id":`+itoa(src)+`,"target_host_id":`+itoa(dst)+`}`)))
}

func TestMigrationCheckParityStoresTheVerdict(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	src, dst := paritySeed(t, db)
	itemID := parityItem(t, srv, db, src, dst)

	rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/check-parity", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	m := migJSON(t, rec)
	if m["verdict"] != "gaps" {
		t.Fatalf("verdict = %v, want gaps (target has 2 cores, source 4)", m["verdict"])
	}
	found := false
	for _, f := range m["findings"].([]interface{}) {
		fm := f.(map[string]interface{})
		if fm["area"] == "capacity" && fm["subject"] == "cpu" && fm["severity"] == "underprovisioned" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the underprovisioned cpu finding is missing: %v", m["findings"])
	}
	it, _ := db.GetMigrationItem(parseID(t, itemID))
	if !strings.Contains(it.LastParityJSON, `"verdict":"gaps"`) {
		t.Fatalf("the verdict must be stored on the item: %q", it.LastParityJSON)
	}
}

func TestMigrationCheckParityRefusesItemsThatAreNotHostPairs(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	src, dst := paritySeed(t, db)
	waveID := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves", `{"name":"W"}`)))
	noTarget := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves/"+waveID+"/items", `{"title":"api","kind":"host","source_host_id":`+itoa(src)+`}`)))
	dnsItem := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves/"+waveID+"/items",
		`{"title":"dns","kind":"dns","cf_zone_id":"z","cf_record_name":"api.example.com","source_host_id":`+itoa(src)+`,"target_host_id":`+itoa(dst)+`}`)))

	tests := []struct {
		name string
		id   string
		want string
	}{
		{name: "an item with no target host", id: noTarget, want: "target_host_id"},
		{name: "a dns item is not a host pair", id: dnsItem, want: "the item kind must be host"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+tt.id+"/check-parity", "")
			if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), tt.want) {
				t.Fatalf("status %d body %s, want 422 mentioning %q", rec.Code, rec.Body.String(), tt.want)
			}
		})
	}
}

// synced needs the recorded verdict to be parity. Fixing the target and checking again opens the move.
func TestMigrationSyncedNeedsPassingParity(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	src, dst := paritySeed(t, db)
	itemID := parityItem(t, srv, db, src, dst)
	tr := "/api/migration/items/" + itemID + "/transition"

	if rec := migCall(t, srv, http.MethodPost, tr, `{"to":"provisioned"}`); rec.Code != http.StatusOK {
		t.Fatalf("provisioned: %d %s", rec.Code, rec.Body.String())
	}
	migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/check-parity", "")

	t.Run("synced is refused while the target is short of CPU", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, tr, `{"to":"synced"}`); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status %d, want 422: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("after the target is sized up, a new parity check passes and synced opens", func(t *testing.T) {
		h, _ := db.GetHost(dst)
		h.CPUCores = 4
		if err := db.UpdateHostInspection(h); err != nil {
			t.Fatal(err)
		}
		if rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/check-parity", ""); migJSON(t, rec)["verdict"] != "parity" {
			t.Fatalf("parity after fix: %s", rec.Body.String())
		}
		if rec := migCall(t, srv, http.MethodPost, tr, `{"to":"synced"}`); rec.Code != http.StatusOK {
			t.Fatalf("synced: %d %s", rec.Code, rec.Body.String())
		}
	})
}

// The agent's parity tool answers with the same comparison and leaves the stored result alone.
func TestMigrationCheckParityTool(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	_ = db.SetSetting("agent_enabled", "1")
	src, dst := paritySeed(t, db)
	itemID := parityItem(t, srv, db, src, dst)
	before, _ := db.GetMigrationItem(parseID(t, itemID))

	out, isErr := callTool(t, srv, "migration_check_parity", `{"item_id":`+itemID+`}`)
	if isErr {
		t.Fatalf("tool error: %s", out)
	}
	if !strings.Contains(out, `"verdict":"gaps"`) {
		t.Fatalf("tool output = %s", out)
	}
	after, _ := db.GetMigrationItem(parseID(t, itemID))
	if after.LastParityJSON != before.LastParityJSON {
		t.Fatal("the read-only tool must not change the stored parity result")
	}
}
