package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"pantau/internal/store"
)

const (
	testZone   = "0123456789abcdef0123456789abcdef"
	testRecord = "fedcba9876543210fedcba9876543210"
)

// cfMock is a Cloudflare API v4 stand-in: one zone with the records it is given, and a log of every write.
type cfMock struct {
	mu      sync.Mutex
	records map[string]map[string]interface{} // record id -> record
	writes  []string                          // "PUT <id>" or "PURGE"
	purgeOK bool
}

func (m *cfMock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/zones/"+testZone+"/dns_records":
			var list []map[string]interface{}
			for _, rec := range m.records {
				list = append(list, rec)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "result": list,
				"result_info": map[string]int{"page": 1, "total_pages": 1, "count": len(list), "total_count": len(list)}})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/zones/"+testZone+"/dns_records/"):
			id := strings.TrimPrefix(r.URL.Path, "/zones/"+testZone+"/dns_records/")
			var in map[string]interface{}
			if json.NewDecoder(r.Body).Decode(&in) != nil {
				http.Error(w, `{"success":false}`, http.StatusBadRequest)
				return
			}
			rec, ok := m.records[id]
			if !ok {
				http.Error(w, `{"success":false}`, http.StatusNotFound)
				return
			}
			for _, k := range []string{"type", "name", "content", "ttl", "proxied"} {
				if v, has := in[k]; has {
					rec[k] = v
				}
			}
			m.writes = append(m.writes, "PUT "+id)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "result": rec})
		case r.Method == http.MethodPost && r.URL.Path == "/zones/"+testZone+"/purge_cache":
			m.writes = append(m.writes, "PURGE")
			_, _ = io.WriteString(w, `{"success":true,"result":{"id":"`+testZone+`"}}`)
		default:
			http.Error(w, `{"success":false,"errors":[{"code":1,"message":"unexpected"}]}`, http.StatusNotFound)
		}
	})
}

// record and writeLog read the mock's state under its lock; the server goroutine writes it.
func (m *cfMock) record(id string) map[string]interface{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]interface{}{}
	for k, v := range m.records[id] {
		out[k] = v
	}
	return out
}

func (m *cfMock) writeLog() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.writes...)
}

// dnsFixture is a server with one Cloudflare account pointed at a mock zone that holds one record for the item.
type dnsFixture struct {
	srv    *Server
	db     *store.DB
	mock   *cfMock
	acctID int64
	itemID string
	port   int // a port that answers HTTP: the target stands in for the new address
}

func newDNSFixture(t *testing.T, status string, records map[string]map[string]interface{}) *dnsFixture {
	t.Helper()
	srv, db, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	mock := &cfMock{records: records}
	// The real API lives under /client/v4, so the mock answers there too.
	mux := http.NewServeMux()
	mux.Handle("/client/v4/", http.StripPrefix("/client/v4", mock.handler()))
	cfSrv := httptest.NewServer(mux)
	t.Cleanup(cfSrv.Close)
	srv.migrationSeam.CFBase = cfSrv.URL + "/client/v4"

	acct, err := db.CreateCloudflareAccount(&store.CloudflareAccount{Name: "cf-main", APIToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(target.Close)
	port := target.Listener.Addr().(*net.TCPAddr).Port

	waveID, _ := db.CreateMigrationWave(&store.MigrationWave{Name: "W", SourceProvider: "gcp", TargetProvider: "aws"})
	itemID, err := db.CreateMigrationItem(&store.MigrationItem{WaveID: waveID, Title: "api", Kind: "host", TargetRef: "127.0.0.1",
		RollbackPlan: "point DNS back", CFZoneID: testZone, CFRecordName: "api.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if status != "planned" {
		// Walk the item to the status the test needs, through the store's own transition.
		path := []string{"provisioned", "synced", "verified"}
		cur := "planned"
		for _, to := range path {
			if err := db.TransitionMigrationItem(itemID, cur, to, store.MigrationEvent{WaveID: waveID, ItemID: itemID, FromStatus: cur, ToStatus: to}); err != nil {
				t.Fatal(err)
			}
			cur = to
			if cur == status {
				break
			}
		}
	}
	return &dnsFixture{srv: srv, db: db, mock: mock, acctID: acct, itemID: strconv.FormatInt(itemID, 10), port: port}
}

func oldRecord() map[string]map[string]interface{} {
	return map[string]map[string]interface{}{
		testRecord: {"id": testRecord, "type": "A", "name": "api.example.com", "content": "10.1.1.1", "ttl": 300, "proxied": true},
	}
}

func cutBody(f *dnsFixture, extra string) string {
	return fmt.Sprintf(`{"cloudflare_account_id":%d,"new_content":"127.0.0.1","health_port":%d%s}`, f.acctID, f.port, extra)
}

func cutover(t *testing.T, f *dnsFixture, body string) *httptestRecorder {
	t.Helper()
	rec := newRecorder()
	f.srv.handleMigrationDNSCutover(rec, newJSONRequest(http.MethodPost, "/api/migration/items/"+f.itemID+"/cutover-dns", body), f.itemID)
	return rec
}

// A dry run shows the exact change and the target's health, and writes nothing to Cloudflare.
func TestDNSCutoverDryRunShowsDiffAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newDNSFixture(t, "verified", oldRecord())
	rec := cutover(t, f, cutBody(f, `,"dry_run":true`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	plan := decodeCloudResp(t, rec)["plan"].(map[string]interface{})
	if plan["allowed"] != true {
		t.Fatalf("plan = %v", plan)
	}
	cur := plan["current"].(map[string]interface{})
	next := plan["next"].(map[string]interface{})
	if cur["content"] != "10.1.1.1" || next["content"] != "127.0.0.1" || cur["proxied"] != true {
		t.Fatalf("diff = current %v next %v", cur, next)
	}
	if len(f.mock.writeLog()) != 0 {
		t.Fatalf("a dry run wrote to Cloudflare: %v", f.mock.writeLog())
	}
}

func TestDNSCutoverBlockers(t *testing.T) {
	t.Parallel()
	closed := newClosedPort(t)
	tests := []struct {
		name    string
		status  string
		records map[string]map[string]interface{}
		body    func(f *dnsFixture) string
		want    string
	}{
		{name: "an item that is not verified is blocked", status: "synced", records: oldRecord(), body: func(f *dnsFixture) string { return cutBody(f, `,"dry_run":true`) }, want: "must be verified"},
		{name: "two records with the same name cannot be chosen safely", status: "verified", records: map[string]map[string]interface{}{
			testRecord:                         {"id": testRecord, "type": "A", "name": "api.example.com", "content": "10.1.1.1", "ttl": 300},
			"aaaa0123456789abcdef0123456789ab": {"id": "aaaa0123456789abcdef0123456789ab", "type": "AAAA", "name": "api.example.com", "content": "::1", "ttl": 300},
		}, body: func(f *dnsFixture) string { return cutBody(f, `,"dry_run":true`) }, want: "more than one record"},
		{name: "a target that is not listening blocks the cutover", status: "verified", records: oldRecord(), body: func(f *dnsFixture) string {
			return fmt.Sprintf(`{"cloudflare_account_id":%d,"new_content":"127.0.0.1","health_port":%d,"dry_run":true}`, f.acctID, closed)
		}, want: "does not accept TCP"},
	}
	for _, tt := range tests {
		// Not parallel: each subtest builds its own fixture; the helpers are not shared across subtests.
		t.Run(tt.name, func(t *testing.T) {
			f := newDNSFixture(t, tt.status, tt.records)
			rec := cutover(t, f, tt.body(f))
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			plan := decodeCloudResp(t, rec)["plan"].(map[string]interface{})
			if plan["allowed"] != false || !strings.Contains(rec.Body.String(), tt.want) {
				t.Fatalf("want a blocker containing %q: %s", tt.want, rec.Body.String())
			}
		})
	}
}

func newClosedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

// The apply needs approval, then saves the previous values before it touches the record and moves the item to cutover.
func TestDNSCutoverApplyRecordsPreviousAndMoves(t *testing.T) {
	t.Parallel()
	f := newDNSFixture(t, "verified", oldRecord())
	if rec := cutover(t, f, cutBody(f, "")); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("an unapproved cutover must be refused: %d %s", rec.Code, rec.Body.String())
	}
	if len(f.mock.writeLog()) != 0 {
		t.Fatal("an unapproved cutover must not touch Cloudflare")
	}

	rec := cutover(t, f, cutBody(f, `,"approve":true,"purge_urls":["https://api.example.com/"]`))
	if rec.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.mock.record(testRecord)["content"]; got != "127.0.0.1" {
		t.Fatalf("record content = %v, want the target", got)
	}
	if strings.Join(f.mock.writeLog(), ",") != "PUT "+testRecord+",PURGE" {
		t.Fatalf("writes = %v", f.mock.writeLog())
	}
	item, _ := f.db.GetMigrationItem(parseID(t, f.itemID))
	if item.Status != "cutover" {
		t.Fatalf("status = %s, want cutover", item.Status)
	}
	evs, _ := f.db.ListMigrationEvents(parseID(t, f.itemID))
	var sawSnapshot, sawApplied bool
	for _, ev := range evs {
		if strings.Contains(ev.Summary, "dns snapshot before cutover") && strings.Contains(ev.DetailsJSON, `"previous":{"type":"A","content":"10.1.1.1","ttl":300,"proxied":true}`) {
			sawSnapshot = true
		}
		if strings.Contains(ev.Summary, "dns cutover applied") && strings.Contains(ev.DetailsJSON, `"dns_applied":true`) {
			sawApplied = true
		}
	}
	if !sawSnapshot || !sawApplied {
		t.Fatalf("audit must hold the previous values and the applied marker: %+v", evs)
	}
}

// A rollback puts the record back exactly as it was: content, TTL and proxy status.
func TestDNSRollbackRestoresExactly(t *testing.T) {
	t.Parallel()
	f := newDNSFixture(t, "verified", oldRecord())
	if rec := cutover(t, f, cutBody(f, `,"approve":true`)); rec.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body.String())
	}
	rb := f.itemID
	call := func(body string) *httptestRecorder {
		r := newRecorder()
		f.srv.handleMigrationRollback(r, newJSONRequest(http.MethodPost, "/api/migration/items/"+rb+"/rollback", body), rb)
		return r
	}

	if r := call(fmt.Sprintf(`{"cloudflare_account_id":%d,"approve":true}`, f.acctID)); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a rollback without a reason must be refused: %d %s", r.Code, r.Body.String())
	}

	dry := call(fmt.Sprintf(`{"cloudflare_account_id":%d,"reason":"health failed","dry_run":true,"source_stopped":true}`, f.acctID))
	if dry.Code != http.StatusOK || !strings.Contains(dry.Body.String(), `"restore_to"`) {
		t.Fatalf("dry run: %d %s", dry.Code, dry.Body.String())
	}
	if f.mock.record(testRecord)["content"] != "127.0.0.1" {
		t.Fatal("a dry run must not restore anything")
	}

	r := call(fmt.Sprintf(`{"cloudflare_account_id":%d,"reason":"health failed on the target","approve":true,"source_stopped":true}`, f.acctID))
	if r.Code != http.StatusOK {
		t.Fatalf("rollback: %d %s", r.Code, r.Body.String())
	}
	got := f.mock.record(testRecord)
	if got["content"] != "10.1.1.1" || got["ttl"] != float64(300) || got["proxied"] != true {
		t.Fatalf("record after rollback = %v, want the exact previous values", got)
	}
	item, _ := f.db.GetMigrationItem(parseID(t, f.itemID))
	if item.Status != "rolled_back" {
		t.Fatalf("status = %s, want rolled_back", item.Status)
	}
	if !strings.Contains(r.Body.String(), "start the service on the source host again") {
		t.Fatalf("the checklist must name the source steps: %s", r.Body.String())
	}
}

// Once a rollback has run, the same cutover is not restored a second time.
func TestDNSRollbackWithoutCutoverOnlyChangesStatus(t *testing.T) {
	t.Parallel()
	f := newDNSFixture(t, "verified", oldRecord())
	r := newRecorder()
	f.srv.handleMigrationRollback(r, newJSONRequest(http.MethodPost, "/api/migration/items/"+f.itemID+"/rollback",
		`{"reason":"abandoned before cutover","approve":true}`), f.itemID)
	if r.Code != http.StatusOK || len(f.mock.writeLog()) != 0 {
		t.Fatalf("rollback without a DNS change: %d writes=%v body=%s", r.Code, f.mock.writeLog(), r.Body.String())
	}
}

// httptestRecorder and the request helpers keep the cutover tests readable without a live server.
type httptestRecorder = httptest.ResponseRecorder

func newRecorder() *httptestRecorder { return httptest.NewRecorder() }

func newJSONRequest(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}
