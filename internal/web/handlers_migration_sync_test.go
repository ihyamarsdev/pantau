package web

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"pantau/internal/migrationdata"
	"pantau/internal/store"
)

// syncHost is a fake SSH host: Exec answers from respond, PipeCommand writes pipeOut or records what it was given.
type syncHost struct {
	mu      sync.Mutex
	respond func(cmd string) (string, int)
	pipeOut string
	cmds    []string
	creds   []string // credential file contents written through stdin
	got     bytes.Buffer
}

func (f *syncHost) Exec(cmd string) (string, string, int, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	f.mu.Unlock()
	if f.respond == nil {
		return "", "", 0, nil
	}
	out, code := f.respond(cmd)
	return out, "", code, nil
}

func (f *syncHost) PipeCommand(cmd string, in io.Reader, out io.Writer) error {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	f.mu.Unlock()
	if out != nil {
		_, err := io.WriteString(out, f.pipeOut)
		return err
	}
	if in != nil {
		b, err := io.ReadAll(in)
		f.mu.Lock()
		defer f.mu.Unlock()
		// A credential write is stdin to "cat > file"; it is kept apart from the data the restore receives.
		if strings.HasPrefix(cmd, "umask 077; cat >") {
			f.creds = append(f.creds, string(b))
		} else {
			f.got.Write(b)
		}
		return err
	}
	return nil
}

// pgReady answers the probes of a healthy PostgreSQL host with the given CLI and size.
func pgReady(cli, size string) func(string) (string, int) {
	return func(cmd string) (string, int) {
		switch {
		case strings.Contains(cmd, "mktemp"):
			return "/dev/shm/pantau-cred.test01\n", 0
		case strings.Contains(cmd, "command -v "):
			if strings.Contains(cmd, cli) {
				return "yes", 0
			}
			return "no", 0
		case strings.Contains(cmd, "select 1"):
			return "1", 0
		case strings.Contains(cmd, "pg_database_size"):
			return size, 0
		}
		return "", 0
	}
}

// syncFixture is a server with a wave, two fake hosts and an item of the given kind.
type syncFixture struct {
	srv    *Server
	db     *store.DB
	src    *syncHost
	dst    *syncHost
	itemID string
	itemN  int64
}

func newSyncFixture(t *testing.T, kind string) *syncFixture {
	t.Helper()
	srv, db, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	srcID, _ := db.CreateHost(&store.Host{Name: "gce-db", Host: "10.1.0.5", Port: 22, User: "root"})
	dstID, _ := db.CreateHost(&store.Host{Name: "ec2-db", Host: "10.2.0.5", Port: 22, User: "root"})
	waveID, _ := db.CreateMigrationWave(&store.MigrationWave{Name: "W", SourceProvider: "gcp", TargetProvider: "aws"})
	itemID, err := db.CreateMigrationItem(&store.MigrationItem{WaveID: waveID, Title: "orders", Kind: kind, SourceHostID: srcID, TargetHostID: dstID})
	if err != nil {
		t.Fatal(err)
	}
	f := &syncFixture{srv: srv, db: db, src: &syncHost{}, dst: &syncHost{}, itemN: itemID, itemID: itoa(itemID)}
	hosts := map[int64]*syncHost{srcID: f.src, dstID: f.dst}
	srv.migrationSeam.Dial = func(h *store.Host) (migrationdata.Execer, func(), error) {
		return hosts[h.ID], func() {}, nil
	}
	return f
}

func syncCall(t *testing.T, f *syncFixture, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	f.srv.handleMigrationSyncData(rec, httptest.NewRequest(http.MethodPost, "/api/migration/items/"+f.itemID+"/sync-data", bytes.NewBufferString(body)), f.itemID)
	return rec
}

func dbBody(dry bool, approve bool, srcPw string) string {
	return fmt.Sprintf(`{"mode":"db_stream","dry_run":%t,"approve":%t,"db":{"engine":"postgres","database":"orders",
		"source":{"host":"127.0.0.1","port":5432,"user":"app","password":%q},
		"target":{"host":"127.0.0.1","port":5432,"user":"app","password":"target-pw"}}}`, dry, approve, srcPw)
}

// An execution needs the operator's approval. Without it nothing runs on any host.
func TestSyncExecutionRequiresApproval(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, "database")
	f.src.respond = pgReady("pg_dump", "1")
	rec := syncCall(t, f, dbBody(false, false, "src-pw"))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "approval required") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if len(f.src.cmds) != 0 || len(f.dst.cmds) != 0 {
		t.Fatalf("an unapproved run must not touch a host: %v %v", f.src.cmds, f.dst.cmds)
	}
}

func TestSyncModeMustMatchItemKind(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, "host")
	rec := syncCall(t, f, dbBody(true, false, "src-pw"))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "does not apply to a host item") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSyncDBDryRunReportsReadiness(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, "database")
	f.src.respond = pgReady("pg_dump", "2048")
	f.dst.respond = pgReady("pg_restore", "0")
	rec := syncCall(t, f, dbBody(true, false, "src-pw"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	report := decodeCloudResp(t, rec)["report"].(map[string]interface{})
	if report["ready"] != true || report["source_bytes"] != float64(2048) || report["replaces_target"] != true {
		t.Fatalf("report = %v", report)
	}
	if len(f.src.got.Bytes()) != 0 || f.dst.got.Len() != 0 {
		t.Fatal("a dry run must not stream any data")
	}
}

// The execution streams progress and a result, moves the dump, and never echoes a password.
func TestSyncDBExecutionStreamsAndKeepsPasswordsOut(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, "database")
	f.src.respond = pgReady("pg_dump", "9")
	f.dst.respond = pgReady("pg_restore", "9")
	f.src.pipeOut = "PGDUMP-BYTES"
	rec := syncCall(t, f, dbBody(false, true, "src-secret-pw"))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d type %q: %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: result") {
		t.Fatalf("no result event: %s", body)
	}
	if f.dst.got.String() != "PGDUMP-BYTES" {
		t.Fatalf("target received %q", f.dst.got.String())
	}
	for _, leak := range []string{"src-secret-pw", "target-pw"} {
		if strings.Contains(body, leak) {
			t.Fatalf("the stream leaks a password: %s", body)
		}
		evs, _ := f.db.ListMigrationEvents(f.itemN)
		for _, ev := range evs {
			if strings.Contains(ev.DetailsJSON, leak) || strings.Contains(ev.Summary, leak) {
				t.Fatalf("the audit trail leaks a password: %+v", ev)
			}
		}
	}
	evs, _ := f.db.ListMigrationEvents(f.itemN)
	if len(evs) != 1 || evs[0].DryRun || !strings.Contains(evs[0].Summary, "sync db_stream completed") {
		t.Fatalf("audit = %+v", evs)
	}
}

func TestSyncVolumeDryRunBlockedByWriters(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, "storage")
	f.src.respond = func(cmd string) (string, int) {
		switch {
		case strings.Contains(cmd, "volume inspect"):
			return "yes", 0
		case strings.Contains(cmd, "docker ps --filter volume=pg_data"):
			return "postgres-1", 0
		case strings.Contains(cmd, "wc -l"):
			return "10\n2048", 0
		}
		return "", 0
	}
	body := `{"mode":"docker_volume","dry_run":true,"volume":{"source_volume":"pg_data","target_volume":"pg_copy"}}`
	rec := syncCall(t, f, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	report := decodeCloudResp(t, rec)["report"].(map[string]interface{})
	if report["ready"] != false || len(report["source_writers"].([]interface{})) != 1 {
		t.Fatalf("a writing container must block the volume copy: %v", report)
	}
}

func TestSyncRefusesHostileVolumeNames(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, "storage")
	body := `{"mode":"docker_volume","dry_run":true,"volume":{"source_volume":"x; reboot","target_volume":"y"}}`
	if rec := syncCall(t, f, body); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422: %s", rec.Code, rec.Body.String())
	}
	if len(f.src.cmds) != 0 {
		t.Fatal("a hostile name must not reach a host")
	}
}

// A second sync for the same item while one is running is refused, so two copies never race on one item.
func TestSyncOnePerItem(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, "database")
	f.src.respond = pgReady("pg_dump", "1")
	f.dst.respond = pgReady("pg_restore", "1")
	if !f.srv.migrationRuns.claim(f.itemN) {
		t.Fatal("the first claim must succeed")
	}
	defer f.srv.migrationRuns.release(f.itemN)
	rec := syncCall(t, f, dbBody(true, false, "src-pw"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409: %s", rec.Code, rec.Body.String())
	}
}

// ---- object storage through the endpoint: a GCP account's bucket into an AWS account's bucket

func rsaCredentialsJSON(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	b, _ := json.Marshal(map[string]string{"client_email": "pantau@p.iam.gserviceaccount.com",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	return string(b)
}

// objectMocks serves a GCP token, a GCS listing and downloads, and an S3 bucket that records PUTs.
func objectMocks(t *testing.T, objs map[string][]byte) (gcsBase, tokenURL, s3URL string, s3Objs map[string][]byte) {
	t.Helper()
	s3Objs = map[string][]byte{}
	var mu sync.Mutex
	names := make([]string, 0, len(objs))
	for n := range objs {
		names = append(names, n)
	}
	sort.Strings(names)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok-obj"}`)
	}))
	t.Cleanup(tok.Close)
	gcs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-obj" {
			http.Error(w, "{}", http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/o") {
			var items []map[string]string
			for _, n := range names {
				sum := md5.Sum(objs[n])
				items = append(items, map[string]string{"name": n, "size": strconv.Itoa(len(objs[n])), "md5Hash": base64.StdEncoding.EncodeToString(sum[:])})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": items})
			return
		}
		// r.URL.Path is already decoded, so an object name with slashes arrives intact after "/o/".
		name := r.URL.Path[strings.Index(r.URL.Path, "/o/")+3:]
		_, _ = w.Write(objs[name])
	}))
	t.Cleanup(gcs.Close)
	s3srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/pantau-dst/")
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			var b strings.Builder
			b.WriteString(`<ListBucketResult><IsTruncated>false</IsTruncated>`)
			for k, v := range s3Objs {
				if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
					sum := md5.Sum(v)
					fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>%d</Size><ETag>%s</ETag></Contents>`, k, len(v), hex.EncodeToString(sum[:]))
				}
			}
			b.WriteString(`</ListBucketResult>`)
			_, _ = io.WriteString(w, b.String())
		case r.Method == http.MethodHead:
			v, ok := s3Objs[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			sum := md5.Sum(v)
			w.Header().Set("Content-Length", strconv.Itoa(len(v)))
			w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
		case r.Method == http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			s3Objs[key] = body
			sum := md5.Sum(body)
			w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	t.Cleanup(s3srv.Close)
	return gcs.URL, tok.URL, s3srv.URL, s3Objs
}

func TestSyncObjectStorageDryRunThenCopy(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, "storage")
	gcsBase, tokenURL, s3URL, s3Objs := objectMocks(t, map[string][]byte{
		"exports/a.csv": []byte("alpha"),
		"exports/b.csv": []byte("bravo"),
	})
	f.srv.migrationSeam.GCSBase = gcsBase
	f.srv.migrationSeam.GCPTokenURL = tokenURL
	f.srv.migrationSeam.S3Endpoint = s3URL
	gcpID, _ := f.db.CreateTFCloudAccount(&store.TFCloudAccount{Name: "gcp", Provider: "gcp",
		Fields: map[string]string{"project_id": "p", "credentials_json": rsaCredentialsJSON(t)}})
	awsID, _ := f.db.CreateTFCloudAccount(&store.TFCloudAccount{Name: "aws", Provider: "aws",
		Fields: map[string]string{"access_key_id": "AKIATEST", "secret_access_key": "s3cr3t", "region": "ap-southeast-3"}})
	body := func(dry, approve bool) string {
		return fmt.Sprintf(`{"mode":"object_storage","dry_run":%t,"approve":%t,"objects":{"source_account_id":%d,"target_account_id":%d,
			"source_bucket":"gcs-src","source_prefix":"exports/","target_bucket":"pantau-dst","target_prefix":"backup/"}}`, dry, approve, gcpID, awsID)
	}

	dry := syncCall(t, f, body(true, false))
	if dry.Code != http.StatusOK {
		t.Fatalf("dry run: %d %s", dry.Code, dry.Body.String())
	}
	if plan := decodeCloudResp(t, dry)["report"].(map[string]interface{}); plan["total"] != float64(2) || len(plan["new"].([]interface{})) != 2 {
		t.Fatalf("plan = %v", plan)
	}
	if len(s3Objs) != 0 {
		t.Fatal("the dry run must not write to S3")
	}

	run := syncCall(t, f, body(false, true))
	if run.Code != http.StatusOK || !strings.Contains(run.Body.String(), "event: result") {
		t.Fatalf("execution: %d %s", run.Code, run.Body.String())
	}
	if string(s3Objs["backup/a.csv"]) != "alpha" || string(s3Objs["backup/b.csv"]) != "bravo" {
		t.Fatalf("copied objects = %v", s3Objs)
	}
}
