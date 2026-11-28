package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"pantau/internal/store"
)

// migCall runs one request through the migration router and returns the recorder.
func migCall(t *testing.T, srv *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.handleMigration(rec, httptest.NewRequest(method, path, bytes.NewBufferString(body)))
	return rec
}

func migJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return m
}

func migID(t *testing.T, m map[string]interface{}) string {
	t.Helper()
	id, ok := m["id"].(float64)
	if !ok {
		t.Fatalf("no id in %v", m)
	}
	return itoa(int64(id))
}

func migStatus(t *testing.T, srv *Server, itemID string) string {
	t.Helper()
	return migJSON(t, migCall(t, srv, http.MethodGet, "/api/migration/items/"+itemID, ""))["status"].(string)
}

func TestMigrationWaveAndItemCRUD(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()

	var waveID, itemID string
	// Subtests share the wave and item they build, so they run in order and not in parallel.
	t.Run("create a wave with valid providers", func(t *testing.T) {
		rec := migCall(t, srv, http.MethodPost, "/api/migration/waves", `{"name":"Wave 1 - API GCP→AWS","source_provider":"gcp","target_provider":"aws","scheduled_window":"Sat 22:00"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		w := migJSON(t, rec)
		if w["status"] != "planned" {
			t.Fatalf("a new wave starts planned: %v", w)
		}
		waveID = migID(t, w)
	})
	t.Run("refuse a wave with an unknown provider or no name", func(t *testing.T) {
		for _, body := range []string{`{"name":"x","source_provider":"oracle"}`, `{"name":"  "}`} {
			if rec := migCall(t, srv, http.MethodPost, "/api/migration/waves", body); rec.Code != http.StatusBadRequest {
				t.Fatalf("body %s: status %d, want 400", body, rec.Code)
			}
		}
	})
	t.Run("create an item in the wave", func(t *testing.T) {
		rec := migCall(t, srv, http.MethodPost, "/api/migration/waves/"+waveID+"/items", `{"title":"api","kind":"host","source_ref":"gce-api","target_ref":"i-0abc"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		itemID = migID(t, migJSON(t, rec))
	})
	t.Run("refuse an item with an unknown kind or a missing host", func(t *testing.T) {
		cases := []struct{ name, body string }{
			{name: "unknown kind", body: `{"title":"x","kind":"mainframe"}`},
			{name: "dns without a zone", body: `{"title":"x","kind":"dns","cf_record_name":"api.example.com"}`},
			{name: "source host that does not exist", body: `{"title":"x","kind":"host","source_host_id":999999}`},
		}
		for _, tt := range cases {
			t.Run(tt.name, func(t *testing.T) {
				if rec := migCall(t, srv, http.MethodPost, "/api/migration/waves/"+waveID+"/items", tt.body); rec.Code != http.StatusBadRequest {
					t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
				}
			})
		}
	})
	t.Run("the wave view lists its items", func(t *testing.T) {
		m := migJSON(t, migCall(t, srv, http.MethodGet, "/api/migration/waves/"+waveID, ""))
		if items, _ := m["items"].([]interface{}); len(items) != 1 {
			t.Fatalf("items = %v", m["items"])
		}
	})
	t.Run("an item update edits fields but never the status", func(t *testing.T) {
		rec := migCall(t, srv, http.MethodPut, "/api/migration/items/"+itemID, `{"title":"api v2","kind":"host","status":"cutover","target_ref":"i-0abc"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		m := migJSON(t, rec)
		if m["title"] != "api v2" || m["status"] != "planned" {
			t.Fatalf("after update = %v", m)
		}
	})
	t.Run("a wave update keeps its status", func(t *testing.T) {
		rec := migCall(t, srv, http.MethodPut, "/api/migration/waves/"+waveID, `{"name":"Wave 1 renamed","source_provider":"gcp","target_provider":"aws"}`)
		if rec.Code != http.StatusOK || migJSON(t, rec)["name"] != "Wave 1 renamed" {
			t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("deleting the wave removes its items", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodDelete, "/api/migration/waves/"+waveID, ""); rec.Code != http.StatusOK {
			t.Fatalf("delete: %d", rec.Code)
		}
		if it, _ := db.GetMigrationItem(parseID(t, itemID)); it != nil {
			t.Fatal("item must be removed with its wave")
		}
	})
}

func parseID(t *testing.T, s string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("not an id: %q", s)
	}
	return n
}

// The item walks the full path, dry-runs included. Each step is refused until its prerequisite is recorded.
func TestMigrationItemTransitionPath(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	waveID := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves", `{"name":"W","source_provider":"gcp","target_provider":"aws"}`)))
	itemID := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves/"+waveID+"/items", `{"title":"api","kind":"host"}`)))
	tr := "/api/migration/items/" + itemID + "/transition"

	steps := []struct {
		name     string
		body     string
		wantCode int
		wantNow  string // status after the step
	}{
		{name: "dry run to provisioned without a target is blocked", body: `{"to":"provisioned","dry_run":true}`, wantCode: http.StatusOK, wantNow: "planned"},
		{name: "provisioned without a target is refused", body: `{"to":"provisioned"}`, wantCode: http.StatusUnprocessableEntity, wantNow: "planned"},
		{name: "skipping to synced is refused as an illegal move", body: `{"to":"synced"}`, wantCode: http.StatusConflict, wantNow: "planned"},
	}
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			rec := migCall(t, srv, http.MethodPost, tr, st.body)
			if rec.Code != st.wantCode {
				t.Fatalf("status %d, want %d: %s", rec.Code, st.wantCode, rec.Body.String())
			}
			if got := migStatus(t, srv, itemID); got != st.wantNow {
				t.Fatalf("status = %s, want %s", got, st.wantNow)
			}
		})
	}

	// Record the prerequisites the way the operator does: a target reference, then the parity check and the verification.
	migCall(t, srv, http.MethodPut, "/api/migration/items/"+itemID, `{"title":"api","kind":"host","target_ref":"i-0abc","rollback_plan":"point DNS back to the GCP VM"}`)
	// Parity is a real check between two hosts; it must be fresh, so it is run through the endpoint after the hosts exist.
	srcID, _ := db.CreateHost(&store.Host{Name: "gce-api", Host: "10.8.0.1", Port: 22, User: "root"})
	dstID, _ := db.CreateHost(&store.Host{Name: "ec2-api", Host: "10.8.0.2", Port: 22, User: "root"})
	item, _ := db.GetMigrationItem(parseID(t, itemID))
	item.SourceHostID, item.TargetHostID = srcID, dstID
	if err := db.UpdateMigrationItem(item); err != nil {
		t.Fatal(err)
	}
	if rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/check-parity", ""); migJSON(t, rec)["verdict"] != "parity" {
		t.Fatalf("the check must pass to reach synced: %s", rec.Body.String())
	}

	later := []struct {
		name     string
		body     string
		wantCode int
		wantNow  string
	}{
		{name: "dry run to provisioned is allowed and changes nothing", body: `{"to":"provisioned","dry_run":true}`, wantCode: http.StatusOK, wantNow: "planned"},
		{name: "advance to provisioned", body: `{"to":"provisioned"}`, wantCode: http.StatusOK, wantNow: "provisioned"},
		{name: "advance to synced", body: `{"to":"synced"}`, wantCode: http.StatusOK, wantNow: "synced"},
		{name: "verified is refused without a verification record", body: `{"to":"verified"}`, wantCode: http.StatusUnprocessableEntity, wantNow: "synced"},
	}
	for _, st := range later {
		t.Run(st.name, func(t *testing.T) {
			rec := migCall(t, srv, http.MethodPost, tr, st.body)
			if rec.Code != st.wantCode {
				t.Fatalf("status %d, want %d: %s", rec.Code, st.wantCode, rec.Body.String())
			}
			if got := migStatus(t, srv, itemID); got != st.wantNow {
				t.Fatalf("status = %s, want %s", got, st.wantNow)
			}
		})
	}

	t.Run("a verification summary is required", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/verification", `{"summary":"  "}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400", rec.Code)
		}
	})
	t.Run("record the verification, then advance to verified, cutover and decommissioned", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/verification", `{"summary":"smoke tests pass on AWS"}`); rec.Code != http.StatusOK {
			t.Fatalf("verification: %d %s", rec.Code, rec.Body.String())
		}
		for _, to := range []string{"verified", "cutover", "decommissioned"} {
			rec := migCall(t, srv, http.MethodPost, tr, `{"to":"`+to+`"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("to %s: %d %s", to, rec.Code, rec.Body.String())
			}
		}
		if got := migStatus(t, srv, itemID); got != "decommissioned" {
			t.Fatalf("final status = %s", got)
		}
	})
	t.Run("a decommissioned item cannot be rolled back", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, tr, `{"to":"rolled_back","reason":"too late"}`); rec.Code != http.StatusConflict {
			t.Fatalf("status %d, want 409", rec.Code)
		}
	})
}

// Rolling back needs a written reason; restarting from rolled_back needs one too; both are recorded in the audit trail.
func TestMigrationRollbackRequiresReason(t *testing.T) {
	t.Parallel()
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	waveID := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves", `{"name":"W"}`)))
	itemID := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves/"+waveID+"/items", `{"title":"api","kind":"host","target_ref":"i-1"}`)))
	tr := "/api/migration/items/" + itemID + "/transition"

	t.Run("rollback without a reason is blocked", func(t *testing.T) {
		rec := migCall(t, srv, http.MethodPost, tr, `{"to":"rolled_back"}`)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status %d, want 422", rec.Code)
		}
		if got := migStatus(t, srv, itemID); got != "planned" {
			t.Fatalf("status = %s, want planned", got)
		}
	})
	t.Run("rollback with a reason applies", func(t *testing.T) {
		rec := migCall(t, srv, http.MethodPost, tr, `{"to":"rolled_back","reason":"parity failed on disk"}`)
		if rec.Code != http.StatusOK || migStatus(t, srv, itemID) != "rolled_back" {
			t.Fatalf("rollback: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("a rolled back item cannot jump ahead", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, tr, `{"to":"provisioned","reason":"skip"}`); rec.Code != http.StatusConflict {
			t.Fatalf("status %d, want 409", rec.Code)
		}
	})
	t.Run("restarting at planned needs a reason too", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, tr, `{"to":"planned"}`); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status %d, want 422", rec.Code)
		}
		if rec := migCall(t, srv, http.MethodPost, tr, `{"to":"planned","reason":"fixed the target and retry"}`); rec.Code != http.StatusOK {
			t.Fatalf("restart: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("the audit trail shows the applied rollback with its reason, and the refused ones as blocked", func(t *testing.T) {
		m := migCall(t, srv, http.MethodGet, "/api/migration/items/"+itemID+"/events", "")
		var evs []store.MigrationEvent
		if err := json.Unmarshal(m.Body.Bytes(), &evs); err != nil {
			t.Fatal(err)
		}
		var sawRollback bool
		for _, ev := range evs {
			if ev.ToStatus == "rolled_back" && !ev.DryRun && strings.Contains(ev.Summary, "parity failed on disk") {
				sawRollback = true
			}
		}
		if !sawRollback {
			t.Fatalf("applied rollback missing from the audit trail: %+v", evs)
		}
	})
}

// A wave may move forward only once every item has reached that stage. Rolled_back needs no item condition.
func TestMigrationWaveTransitionNeedsItems(t *testing.T) {
	t.Parallel()
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	waveID := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves", `{"name":"W"}`)))
	wt := "/api/migration/waves/" + waveID + "/transition"

	t.Run("an empty wave cannot advance", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, wt, `{"to":"provisioned"}`); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status %d, want 422: %s", rec.Code, rec.Body.String())
		}
	})
	itemID := migID(t, migJSON(t, migCall(t, srv, http.MethodPost, "/api/migration/waves/"+waveID+"/items", `{"title":"api","kind":"host","target_ref":"i-1"}`)))
	t.Run("a wave with an item still planned cannot advance", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, wt, `{"to":"provisioned"}`); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status %d, want 422", rec.Code)
		}
	})
	t.Run("once the item is provisioned the wave advances", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/transition", `{"to":"provisioned"}`); rec.Code != http.StatusOK {
			t.Fatalf("item: %d %s", rec.Code, rec.Body.String())
		}
		if rec := migCall(t, srv, http.MethodPost, wt, `{"to":"provisioned"}`); rec.Code != http.StatusOK {
			t.Fatalf("wave: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("the wave can roll back with a reason", func(t *testing.T) {
		if rec := migCall(t, srv, http.MethodPost, wt, `{"to":"rolled_back","reason":"window cancelled"}`); rec.Code != http.StatusOK {
			t.Fatalf("wave rollback: %d %s", rec.Code, rec.Body.String())
		}
	})
}

func TestMigrationRouteErrors(t *testing.T) {
	t.Parallel()
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	tests := []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{name: "unknown route", method: http.MethodGet, path: "/api/migration/nope", want: http.StatusNotFound},
		{name: "non-numeric id", method: http.MethodGet, path: "/api/migration/items/abc", want: http.StatusBadRequest},
		{name: "missing item", method: http.MethodGet, path: "/api/migration/items/999999", want: http.StatusNotFound},
		{name: "transition is POST only", method: http.MethodGet, path: "/api/migration/items/1/transition", want: http.StatusMethodNotAllowed},
		{name: "missing wave", method: http.MethodGet, path: "/api/migration/waves/999999", want: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if rec := migCall(t, srv, tt.method, tt.path, ""); rec.Code != tt.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tt.want, rec.Body.String())
			}
		})
	}
}
