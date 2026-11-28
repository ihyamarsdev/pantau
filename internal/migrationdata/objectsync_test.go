package migrationdata

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"pantau/internal/s3"
)

// fakeGCS serves the JSON list (two items per page) and the media download for a set of objects.
func fakeGCS(t *testing.T, objects map[string][]byte, failGet string) (*httptest.Server, GCSClient) {
	t.Helper()
	names := make([]string, 0, len(objects))
	for n := range objects {
		names = append(names, n)
	}
	sort.Strings(names)
	mux := http.NewServeMux()
	mux.HandleFunc("/storage/v1/b/gcs-src/o", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, `{"error":{"status":"UNAUTHENTICATED"}}`, http.StatusUnauthorized)
			return
		}
		start := 0
		if tok := r.URL.Query().Get("pageToken"); tok != "" {
			start, _ = strconv.Atoi(tok)
		}
		end := start + 2
		next := ""
		if end < len(names) {
			next = strconv.Itoa(end)
		} else {
			end = len(names)
		}
		var items []map[string]string
		for _, n := range names[start:end] {
			sum := md5.Sum(objects[n])
			items = append(items, map[string]string{"name": n, "size": strconv.Itoa(len(objects[n])), "md5Hash": base64.StdEncoding.EncodeToString(sum[:])})
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": items, "nextPageToken": next})
	})
	mux.HandleFunc("/storage/v1/b/gcs-src/o/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/storage/v1/b/gcs-src/o/")
		if name == failGet {
			http.Error(w, `{"error":{"status":"INTERNAL"}}`, http.StatusInternalServerError)
			return
		}
		body, ok := objects[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, GCSClient{HTTP: srv.Client(), Base: srv.URL, Token: "tok"}
}

// fakeS3 is a path-style bucket: list, HEAD and single PUT. It counts writes so dry runs can be proven write-free.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    int
}

func (f *fakeS3) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/pantau-dst/")
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			prefix := r.URL.Query().Get("prefix")
			var b strings.Builder
			b.WriteString(`<?xml version="1.0"?><ListBucketResult><IsTruncated>false</IsTruncated>`)
			keys := make([]string, 0)
			for k := range f.objects {
				if strings.HasPrefix(k, prefix) {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			for _, k := range keys {
				sum := md5.Sum(f.objects[k])
				fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>%d</Size><ETag>&quot;%s&quot;</ETag></Contents>`, k, len(f.objects[k]), hex.EncodeToString(sum[:]))
			}
			b.WriteString(`</ListBucketResult>`)
			_, _ = io.WriteString(w, b.String())
		case r.Method == http.MethodHead:
			body, ok := f.objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			sum := md5.Sum(body)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
		case r.Method == http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			f.puts++
			f.objects[key] = body
			sum := md5.Sum(body)
			w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	})
}

func newFakeS3(t *testing.T, objects map[string][]byte) (*fakeS3, *s3.Client) {
	t.Helper()
	fs := &fakeS3{objects: objects}
	srv := httptest.NewServer(fs.handler(t))
	t.Cleanup(srv.Close)
	cfg := s3.NewConfig(srv.URL, "ap-southeast-3", "pantau-dst", "AKIATEST", "s3cr3t", "1")
	return fs, s3.New(cfg)
}

func spec() ObjectSpec {
	return ObjectSpec{SourceBucket: "gcs-src", SourcePrefix: "exports/", TargetBucket: "pantau-dst", TargetPrefix: "backup/"}
}

func TestPlanClassifiesNewChangedAndSame(t *testing.T) {
	t.Parallel()
	src, gcs := fakeGCS(t, map[string][]byte{
		"exports/a.csv": []byte("same"),
		"exports/b.csv": []byte("new size!"),
		"exports/c.csv": []byte("missing"),
	}, "")
	_, dst := newFakeS3(t, map[string][]byte{
		"backup/a.csv": []byte("same"),
		"backup/b.csv": []byte("old"),
	})
	_ = src
	p, err := Plan(context.Background(), gcs, dst, spec())
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(p.New) != "[exports/c.csv]" || fmt.Sprint(p.Changed) != "[exports/b.csv]" || p.Same != 1 || p.NewBytes != int64(len("missing")) {
		t.Fatalf("plan = %+v", p)
	}
}

// A dry run lists both sides and never writes: the fake S3 must see no PUT at all.
func TestPlanNeverWritesToTarget(t *testing.T) {
	t.Parallel()
	_, gcs := fakeGCS(t, map[string][]byte{"exports/a.csv": []byte("x")}, "")
	fs, dst := newFakeS3(t, map[string][]byte{})
	if _, err := Plan(context.Background(), gcs, dst, spec()); err != nil {
		t.Fatal(err)
	}
	if fs.puts != 0 {
		t.Fatalf("a dry run wrote %d objects", fs.puts)
	}
}

func TestSyncCopiesAndVerifies(t *testing.T) {
	t.Parallel()
	objs := map[string][]byte{
		"exports/a.csv": []byte("alpha"),
		"exports/b.csv": []byte("bravo-bravo"),
		"exports/c.csv": []byte("charlie"),
	}
	_, gcs := fakeGCS(t, objs, "")
	fs, dst := newFakeS3(t, map[string][]byte{"backup/b.csv": []byte("stale")})
	res, err := Sync(context.Background(), gcs, dst, spec(), 4, nil)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if res.Copied != 3 || res.Verified != 3 || len(res.Failed) != 0 {
		t.Fatalf("result = %+v", res)
	}
	for k, want := range map[string]string{"backup/a.csv": "alpha", "backup/b.csv": "bravo-bravo", "backup/c.csv": "charlie"} {
		if got := string(fs.objects[k]); got != want {
			t.Fatalf("%s = %q, want %q", k, got, want)
		}
	}
}

// One object that cannot be read does not stop the others, and the failure names the object.
func TestSyncIsolatesFailures(t *testing.T) {
	t.Parallel()
	objs := map[string][]byte{"exports/a.csv": []byte("alpha"), "exports/broken.csv": []byte("x"), "exports/z.csv": []byte("zulu")}
	_, gcs := fakeGCS(t, objs, "exports/broken.csv")
	fs, dst := newFakeS3(t, map[string][]byte{})
	res, err := Sync(context.Background(), gcs, dst, spec(), 4, nil)
	if err != nil {
		t.Fatalf("a per-object failure must not fail the run: %v", err)
	}
	if res.Copied != 2 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0], "exports/broken.csv") {
		t.Fatalf("result = %+v", res)
	}
	if _, ok := fs.objects["backup/z.csv"]; !ok {
		t.Fatal("the healthy objects must still be copied")
	}
}

func TestSyncSkipsUnchangedObjects(t *testing.T) {
	t.Parallel()
	_, gcs := fakeGCS(t, map[string][]byte{"exports/a.csv": []byte("same")}, "")
	fs, dst := newFakeS3(t, map[string][]byte{"backup/a.csv": []byte("same")})
	res, err := Sync(context.Background(), gcs, dst, spec(), 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Copied != 0 || fs.puts != 0 {
		t.Fatalf("an identical object must not be copied: %+v puts=%d", res, fs.puts)
	}
}

func TestObjectSpecRefusesHostileNames(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		s    ObjectSpec
	}{
		{name: "bucket with a space", s: ObjectSpec{SourceBucket: "gcs src", TargetBucket: "pantau-dst"}},
		{name: "source prefix with dot segments", s: ObjectSpec{SourceBucket: "gcs-src", SourcePrefix: "../etc", TargetBucket: "pantau-dst"}},
		{name: "target prefix that starts with a dash", s: ObjectSpec{SourceBucket: "gcs-src", TargetBucket: "pantau-dst", TargetPrefix: "-rf"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := tt.s.Validate(); err == nil {
				t.Fatal("hostile spec accepted")
			}
		})
	}
}
