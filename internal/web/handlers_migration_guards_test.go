package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pantau/internal/store"
)

// Each guard is refused with a clear reason, and none of them reaches Cloudflare or moves the item.
func TestCutoverGuards(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		body    func(f *dnsFixture) string
		want    int
		wantMsg string
	}{
		{
			name: "a link-local address is refused before any planning",
			body: func(f *dnsFixture) string {
				return fmt.Sprintf(`{"cloudflare_account_id":%d,"new_content":"169.254.169.254","dry_run":true}`, f.acctID)
			},
			want:    http.StatusBadRequest,
			wantMsg: "link-local",
		},
		{
			name: "an address that is not the item's target is blocked, not probed",
			body: func(f *dnsFixture) string {
				return fmt.Sprintf(`{"cloudflare_account_id":%d,"new_content":"10.99.0.7","health_port":%d,"dry_run":true}`, f.acctID, f.port)
			},
			want:    http.StatusOK,
			wantMsg: "is not one of the item's targets",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDNSFixture(t, "verified", oldRecord())
			rec := cutover(t, f, tt.body(f))
			if rec.Code != tt.want || !strings.Contains(rec.Body.String(), tt.wantMsg) {
				t.Fatalf("status %d, want %d with %q: %s", rec.Code, tt.want, tt.wantMsg, rec.Body.String())
			}
			if len(f.mock.writeLog()) != 0 {
				t.Fatalf("a refused cutover must not write to Cloudflare: %v", f.mock.writeLog())
			}
		})
	}
}

// The status is checked before Cloudflare is called: an item that is not verified never changes its DNS.
func TestCutoverDoesNotTouchDNSForInvalidState(t *testing.T) {
	t.Parallel()
	f := newDNSFixture(t, "synced", oldRecord())
	body := fmt.Sprintf(`{"cloudflare_account_id":%d,"new_content":"127.0.0.1","health_port":%d,"approve":true}`, f.acctID, f.port)
	if rec := cutover(t, f, body); rec.Code == http.StatusOK {
		t.Fatalf("a synced item must not be cut over: %s", rec.Body.String())
	}
	if len(f.mock.writeLog()) != 0 {
		t.Fatalf("Cloudflare was called for an invalid state: %v", f.mock.writeLog())
	}
}

// If the move to cutover fails after the record changed, the record is put back and the answer says so.
func TestCutoverCompensatesWhenTheMoveFails(t *testing.T) {
	t.Parallel()
	f := newDNSFixture(t, "verified", oldRecord())
	f.srv.migrationSeam.AfterDNSChange = func() {
		// Another request moves the item away between the record update and the status move.
		_ = f.db.TransitionMigrationItem(parseID(t, f.itemID), "verified", "synced", store.MigrationEvent{ItemID: parseID(t, f.itemID), FromStatus: "verified", ToStatus: "synced"})
	}
	rec := cutover(t, f, cutBody(f, `,"approve":true`))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "restored to its previous content") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if got := f.mock.record(testRecord)["content"]; got != "10.1.1.1" {
		t.Fatalf("the record must be back on its previous content, got %v", got)
	}
	if n := len(f.mock.writeLog()); n != 2 {
		t.Fatalf("writes = %v, want the update and the restore", f.mock.writeLog())
	}
}

// Parity recorded before a host was inspected again is out of date: synced is refused until the check is run again.
func TestParityGoesStaleAfterAnInspection(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	src, dst := paritySeed(t, db)
	itemID := parityItem(t, srv, db, src, dst)
	id := parseID(t, itemID)
	if err := db.TransitionMigrationItem(id, "planned", "provisioned", store.MigrationEvent{ItemID: id, FromStatus: "planned", ToStatus: "provisioned"}); err != nil {
		t.Fatal(err)
	}
	// Size the target up first, so the recorded verdict is parity and only the staleness can block the move.
	h, _ := db.GetHost(dst)
	h.CPUCores = 4
	if err := db.UpdateHostInspection(h); err != nil {
		t.Fatal(err)
	}
	if rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/check-parity", ""); migJSON(t, rec)["verdict"] != "parity" {
		t.Fatalf("the check must pass before it can go stale: %s", rec.Body.String())
	}
	// A later inspection stamps a newer last_inspected, so the verdict no longer describes the host.
	h, _ = db.GetHost(dst)
	if err := db.UpdateHostInspection(h); err != nil {
		t.Fatal(err)
	}
	rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/transition", `{"to":"synced"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "out of date") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if view := migJSON(t, migCall(t, srv, http.MethodGet, "/api/migration/items/"+itemID, "")); view["parity_stale"] != true {
		t.Fatalf("the item view must flag the stale parity: %v", view)
	}
}

// A referenced host that was deleted blocks forward moves and is flagged on the item.
func TestDanglingReferenceBlocksForwardMove(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	src, dst := paritySeed(t, db)
	itemID := parityItem(t, srv, db, src, dst)
	if err := db.DeleteHost(dst); err != nil {
		t.Fatal(err)
	}
	rec := migCall(t, srv, http.MethodPost, "/api/migration/items/"+itemID+"/transition", `{"to":"provisioned"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "target host") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	view := migJSON(t, migCall(t, srv, http.MethodGet, "/api/migration/items/"+itemID, ""))
	if view["missing_reference"] != true {
		t.Fatalf("the item must be flagged: %v", view)
	}
}

// A host whose linked cloud account was deleted keeps the link and says so in the list.
func TestHostsFlagMissingCloudAccount(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	acct, _ := db.CreateTFCloudAccount(&store.TFCloudAccount{Name: "aws", Provider: "aws", Fields: map[string]string{}})
	linked, _ := db.CreateHost(&store.Host{Name: "linked", Host: "10.0.0.1", Port: 22, User: "root", Provider: "aws", CloudAccountID: acct})
	orphan, _ := db.CreateHost(&store.Host{Name: "orphan", Host: "10.0.0.2", Port: 22, User: "root", Provider: "aws", CloudAccountID: acct})
	if err := db.DeleteTFCloudAccount(acct); err != nil {
		t.Fatal(err)
	}
	_ = linked
	_ = orphan
	rec := httptest.NewRecorder()
	srv.handleHosts(rec, httptest.NewRequest(http.MethodGet, "/api/hosts", nil))
	var hosts []map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &hosts); err != nil {
		t.Fatal(err)
	}
	for _, h := range hosts {
		if h["missing_cloud_account"] != true {
			t.Fatalf("host %v must be flagged after its cloud account was deleted", h["name"])
		}
	}
	if len(hosts) != 2 {
		t.Fatalf("hosts = %d", len(hosts))
	}
}

// A target that the item does not own is refused even for the default address.
func TestCutoverTargetsAreTheItemsOwn(t *testing.T) {
	t.Parallel()
	f := newDNSFixture(t, "verified", oldRecord())
	item, _ := f.db.GetMigrationItem(parseID(t, f.itemID))
	targets := f.srv.cutoverTargets(item)
	if len(targets) != 1 || targets[0] != "127.0.0.1" {
		t.Fatalf("targets = %v, want the item's target reference only", targets)
	}
	if _, err := f.srv.targetAddress(item, "8.8.8.8"); err == nil {
		t.Fatal("an address outside the item's targets must be refused")
	}
}
