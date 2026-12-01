package web

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeObsidian installs a stand-in `obsidian` CLI serving one vault at a temp dir. It answers the
// commands the handlers use, printing "Error:" with exit 0 the way the real CLI does.
func fakeObsidian(t *testing.T) string {
	t.Helper()
	vault := t.TempDir()
	bin := filepath.Join(t.TempDir(), "obsidian")
	script := `#!/bin/sh
V="` + vault + `"
cmd="$1"; shift
for a in "$@"; do case "$a" in path=*) P="${a#path=}";; to=*) T="${a#to=}";; query=*) Q="${a#query=}";; esac; done
case "$cmd" in
vaults) printf 'test\t%s\n' "$V" ;;
files) cd "$V" && find . -type f -not -path './.*' | sed 's#^\./##' ;;
folders) echo /; cd "$V" && find . -mindepth 1 -type d -not -path './.*' | sed 's#^\./##' ;;
move) [ -d "$(dirname "$V/$T")" ] || { echo "Error: ENOENT"; exit 0; }; mv "$V/$P" "$V/$T" ;;
delete) rm -f "$V/$P" ;;
backlinks) echo "No backlinks found." ;;
links) echo "No links found." ;;
outline) echo '[{"level":1,"heading":"Title","line":1}]' ;;
tags) echo '[]' ;;
search:context) printf '[{"file":"a.md","matches":[{"line":1,"text":"%s"},{"line":1,"text":"%s"}]}]' "$Q" "$Q" ;;
*) echo "Error: unknown $cmd" ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := obsidianBin
	obsidianBin = bin
	t.Cleanup(func() { obsidianBin = old })
	return vault
}

func TestNotePathRefusesEscapes(t *testing.T) {
	vault := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(vault, "link")); err != nil {
		t.Fatal(err)
	}
	v := obsidianVault{Name: "t", Path: vault}
	for _, bad := range []string{"../x.md", "a/../../x.md", ".obsidian/app.json", ".trash/x.md", "link/x.md", "link/new/deep.md", ""} {
		if _, _, err := notePath(v, bad, false); err == nil {
			t.Errorf("notePath(%q) accepted", bad)
		}
	}
	for _, good := range []string{"a.md", "dir/sub/b.md", "./c.md", "x\\y.md", "/etc/passwd"} {
		if _, abs, err := notePath(v, good, false); err != nil || !strings.HasPrefix(abs, vault+"/") {
			t.Errorf("notePath(%q) = %q, %v", good, abs, err)
		}
	}
}

func TestNoteWriteModes(t *testing.T) {
	v := obsidianVault{Name: "t", Path: t.TempDir()}
	if p, err := noteWrite(v, "dir/new", "one", "create"); err != nil || p != "dir/new.md" {
		t.Fatalf("create: %q %v", p, err)
	}
	if _, err := noteWrite(v, "dir/new.md", "x", "create"); err == nil {
		t.Fatal("create over an existing note must fail")
	}
	if _, err := noteWrite(v, "dir/new.md", "two", "append"); err != nil {
		t.Fatal(err)
	}
	if _, body, _ := noteRead(v, "dir/new.md"); body != "one\ntwo" {
		t.Fatalf("append: %q", body)
	}
	if _, err := noteWrite(v, "dir/new.md", "three", ""); err != nil {
		t.Fatal(err)
	}
	if _, body, _ := noteRead(v, "dir/new.md"); body != "three" {
		t.Fatalf("overwrite: %q", body)
	}
}

func TestObsidianCLIErrorAndUnknownVault(t *testing.T) {
	fakeObsidian(t)
	if _, err := obsidianRun(t.Context(), "test", "bogus"); err == nil || !strings.Contains(err.Error(), "unknown bogus") {
		t.Fatalf("an Error: line must become an error, got %v", err)
	}
	// The real CLI silently falls back to the active vault for an unknown name: we must refuse it.
	if _, err := obsidianResolveVault(t.Context(), "other"); err == nil {
		t.Fatal("unknown vault accepted")
	}
}

func TestObsidianHandlers(t *testing.T) {
	vault := fakeObsidian(t)
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	do := func(h http.HandlerFunc, method, target string, body interface{}) (int, map[string]interface{}) {
		var rd *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		} else {
			rd = bytes.NewReader(nil)
		}
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(method, target, rd))
		var out map[string]interface{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	if code, out := do(srv.handleObsidianNote, http.MethodPut, "/", map[string]string{"path": "Inbox/Idea", "content": "# Idea\n", "mode": "create"}); code != 200 || out["path"] != "Inbox/Idea.md" {
		t.Fatalf("write: %d %v", code, out)
	}
	if code, out := do(srv.handleObsidianNote, http.MethodGet, "/?path=Inbox/Idea.md", nil); code != 200 || out["content"] != "# Idea\n" {
		t.Fatalf("read: %d %v", code, out)
	}
	if code, _ := do(srv.handleObsidianFolder, http.MethodPost, "/", map[string]string{"path": "Projects/Empty"}); code != 200 {
		t.Fatal("mkdir failed")
	}
	if code, out := do(srv.handleObsidianTree, http.MethodGet, "/", nil); code != 200 || !strings.Contains(jsonOf(out), "Projects/Empty") || !strings.Contains(jsonOf(out), "Inbox/Idea.md") {
		t.Fatalf("tree: %d %v", code, out)
	}
	if code, out := do(srv.handleObsidianMove, http.MethodPost, "/", map[string]string{"path": "Inbox/Idea.md", "to": "Projects/Idea.md"}); code != 200 {
		t.Fatalf("move file: %d %v", code, out)
	}
	if code, _ := do(srv.handleObsidianMove, http.MethodPost, "/", map[string]string{"path": "Projects", "to": "Projects/Sub/X"}); code != 400 {
		t.Fatal("moving a folder into itself must be refused")
	}
	if code, _ := do(srv.handleObsidianMove, http.MethodPost, "/", map[string]string{"path": "Projects", "to": "Archive/Projects"}); code != 200 {
		t.Fatal("move folder failed")
	}
	if _, err := os.Stat(filepath.Join(vault, "Archive/Projects/Idea.md")); err != nil {
		t.Fatal(err)
	}
	if code, _ := do(srv.handleObsidianDelete, http.MethodPost, "/", map[string]string{"path": "Archive"}); code != 200 {
		t.Fatal("delete folder failed")
	}
	trash, _ := os.ReadDir(filepath.Join(vault, ".trash"))
	if len(trash) != 1 || !strings.HasPrefix(trash[0].Name(), "Archive-") {
		t.Fatalf("a deleted folder must land in .trash, got %v", trash)
	}
	if code, out := do(srv.handleObsidianMeta, http.MethodGet, "/?path=x.md", nil); code != 200 || len(out["backlinks"].([]interface{})) != 0 || len(out["outline"].([]interface{})) != 1 {
		t.Fatalf("meta: %d %v", code, out)
	}
	w := httptest.NewRecorder()
	srv.handleObsidianSearch(w, httptest.NewRequest(http.MethodGet, "/?q=disk", nil))
	var hits []obsSearchHit
	if err := json.Unmarshal(w.Body.Bytes(), &hits); err != nil || len(hits) != 1 || len(hits[0].Matches) != 1 {
		t.Fatalf("search must dedupe repeated lines: %s", w.Body.String())
	}
}

func jsonOf(v interface{}) string { b, _ := json.Marshal(v); return string(b) }

func TestObsidianImport(t *testing.T) {
	vault := fakeObsidian(t)
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	if err := os.WriteFile(filepath.Join(vault, "keep.md"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	for name, body := range map[string]string{"Old/a.md": "A", "Old/.obsidian/app.json": "{}", "../evil.md": "x"} {
		f, _ := zw.Create(name)
		f.Write([]byte(body))
	}
	zw.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("folder", "Imported")
	add := func(rel, content string) {
		fw, _ := mw.CreateFormFile("files", filepath.Base(rel))
		fw.Write([]byte(content))
		mw.WriteField("paths", rel)
	}
	add("MyVault/sub/n.md", "N")
	add("MyVault/.obsidian/workspace.json", "{}")
	add("export.zip", zbuf.String())
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	srv.handleObsidianImport(w, req)
	if w.Code != 200 {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	for _, want := range []string{"Imported/MyVault/sub/n.md", "Imported/export/Old/a.md"} {
		if _, err := os.Stat(filepath.Join(vault, want)); err != nil {
			t.Errorf("missing %s: %v", want, err)
		}
	}
	for _, never := range []string{"Imported/MyVault/.obsidian", "Imported/export/Old/.obsidian", "Imported/evil.md", "evil.md"} {
		if _, err := os.Stat(filepath.Join(vault, never)); err == nil {
			t.Errorf("%s must not be imported", never)
		}
	}

	// An import never overwrites an existing note.
	body.Reset()
	mw = multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("files", "keep.md")
	fw.Write([]byte("clobbered"))
	mw.Close()
	req = httptest.NewRequest(http.MethodPost, "/", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	srv.handleObsidianImport(httptest.NewRecorder(), req)
	if b, _ := os.ReadFile(filepath.Join(vault, "keep.md")); string(b) != "original" {
		t.Fatalf("import overwrote a note: %q", b)
	}
}

func TestAgentNotesTools(t *testing.T) {
	vault := fakeObsidian(t)
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	if out, isErr := callTool(t, srv, "notes_write", `{"path":"runbooks/disk","content":"# Disk\nclean /var/log"}`); isErr || !strings.Contains(out, "runbooks/disk.md") {
		t.Fatalf("notes_write: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_write", `{"path":"runbooks/disk.md","content":"again"}`); !isErr || !strings.Contains(out, "exists") {
		t.Fatalf("create over an existing note must fail: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_write", `{"path":"../escape","content":"x"}`); !isErr {
		t.Fatalf("path escape accepted: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_read", `{"path":"runbooks/disk.md"}`); isErr || !strings.Contains(out, "clean /var/log") || !strings.Contains(out, "backlinks: none") {
		t.Fatalf("notes_read: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_list", `{}`); isErr || !strings.Contains(out, "runbooks/") {
		t.Fatalf("notes_list root: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_list", `{"folder":"runbooks"}`); isErr || !strings.Contains(out, "runbooks/disk.md") {
		t.Fatalf("notes_list folder: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_search", `{"query":"disk"}`); isErr || !strings.Contains(out, "## a.md") {
		t.Fatalf("notes_search: %s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(vault, "runbooks/disk.md")); !strings.HasPrefix(string(b), "# Disk") {
		t.Fatalf("note body: %q", b)
	}
}
