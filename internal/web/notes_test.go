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
	"reflect"
	"strings"
	"testing"
	"time"
)

// testVault registers a temp folder as the default vault "test" and returns its path.
func testVault(t *testing.T, srv *Server) string {
	t.Helper()
	srv.notesDir = t.TempDir()
	if err := srv.notesAddVault("test", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := srv.notesEditVault("test", true); err != nil {
		t.Fatal(err)
	}
	v, err := srv.notesVault("")
	if err != nil || v.Name != "test" {
		t.Fatalf("default vault: %+v %v", v, err)
	}
	return v.Path
}

func putNotes(t *testing.T, dir string, notes map[string]string) {
	t.Helper()
	for rel, body := range notes {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func readNote(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestNotePathRefusesEscapes(t *testing.T) {
	vault := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(vault, "link")); err != nil {
		t.Fatal(err)
	}
	v := noteVault{Name: "t", Path: vault}
	for _, bad := range []string{"../x.md", "a/../../x.md", ".obsidian/app.json", ".trash/x.md", "dir/.git/config", ".hidden.md", "link/x.md", "link/new/deep.md", ""} {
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
	v := noteVault{Name: "t", Path: t.TempDir()}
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

func TestNotesVaultRegistry(t *testing.T) {
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	data := t.TempDir()
	srv.notesDir = filepath.Join(data, "pantau")
	if err := os.MkdirAll(srv.notesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	vs, err := srv.notesVaults()
	if err != nil || len(vs) != 1 || vs[0].Name != "notes" || vs[0].Path != filepath.Join(srv.notesDir, "notes") {
		t.Fatalf("a built-in vault must appear when none is registered: %+v %v", vs, err)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	os.WriteFile(file, nil, 0o644)
	home, _ := os.UserHomeDir()
	for name, bad := range map[string][2]string{
		"relative path":       {"x", "relative/dir"},
		"missing folder":      {"x", filepath.Join(dir, "nope")},
		"a file":              {"x", file},
		"filesystem root":     {"x", "/"},
		"home folder":         {"x", home},
		"data directory":      {"x", srv.notesDir},
		"parent of data dir":  {"x", data},
		"name with a slash":   {"a/b", dir},
		"empty name":          {" ", dir},
		"name already in use": {"notes", dir},
		"folder already used": {"x", vs[0].Path},
	} {
		if err := srv.notesAddVault(bad[0], bad[1]); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := srv.notesAddVault("work", dir); err != nil {
		t.Fatal(err)
	}
	if v, _ := srv.notesVault(""); v.Name != "notes" {
		t.Fatalf("a new vault must not become the default: %+v", v)
	}
	if err := srv.notesEditVault("work", true); err != nil {
		t.Fatal(err)
	}
	if v, _ := srv.notesVault(""); v.Name != "work" {
		t.Fatalf("make default: %+v", v)
	}
	if _, err := srv.notesVault("other"); err == nil {
		t.Fatal("unknown vault accepted")
	}
	// Removing a vault only unregisters it; with none left the built-in one comes back.
	for _, n := range []string{"work", "notes"} {
		if err := srv.notesEditVault(n, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("removing a vault must keep its folder")
	}
	if vs, _ := srv.notesVaults(); len(vs) != 1 || vs[0].Name != "notes" {
		t.Fatalf("built-in vault not restored: %+v", vs)
	}
}

const parseSample = "---\ntags: [ops, Infra/Net]\ntitle: x # not-a-tag\n---\n# Title #\nBody #inline and #ops again, `#code` [[A]] `[[InCode]]`\n\n```sh\n# not a heading #nope [[Fenced]]\n```\n## Sub C#\nSetext\n===\n![[img.png]] [[dir/B#Head|alias]] [[#local]] [[A|again]]\n"

func TestNoteParsing(t *testing.T) {
	lines, kinds := splitNote(parseSample)
	if got, want := noteTags(lines, kinds), []string{"#inline", "#ops", "#Infra/Net"}; !reflect.DeepEqual(got, want) {
		t.Errorf("tags = %v, want %v", got, want)
	}
	if got, want := noteOutline(lines, kinds), []noteHeading{{1, "Title", 5}, {2, "Sub C#", 11}}; !reflect.DeepEqual(got, want) {
		t.Errorf("outline = %+v, want %+v", got, want)
	}
	var targets []string
	for _, l := range noteLinks(lines, kinds) {
		targets = append(targets, l.target)
		if got := strings.TrimSpace(lines[l.line][l.start:l.end]); got != l.target {
			t.Errorf("link range %q does not cover target %q", got, l.target)
		}
	}
	if want := []string{"A", "img.png", "dir/B", "", "A"}; !reflect.DeepEqual(targets, want) {
		t.Errorf("links = %q, want %q", targets, want)
	}
	// A list in block form and a single string are both accepted.
	for _, fm := range []string{"---\ntags:\n  - a\n  - '#b'\n---\n", "---\ntags: a, b\n---\n", "---\ntag: a b\n---\n"} {
		if got := noteTags(splitNote(fm)); !reflect.DeepEqual(got, []string{"#a", "#b"}) {
			t.Errorf("frontmatter %q tags = %v", fm, got)
		}
	}
}

func TestNoteResolveAndBacklinks(t *testing.T) {
	v := noteVault{Name: "t", Path: t.TempDir()}
	putNotes(t, v.Path, map[string]string{
		"Home.md":           "[[Disk]] [[runbooks/Disk|rb]] [[Missing]] [[pic.png]]",
		"runbooks/Disk.md":  "[[Nginx]] and [[Home]]",
		"runbooks/Nginx.md": "[[Disk]] `[[Home]]`",
		"zz/Disk.md":        "other",
		"assets/pic.png":    "png",
		".obsidian/x.md":    "[[Home]]",
		".trash/old.md":     "[[Home]]",
	})
	files, folders, err := vaultWalk(v)
	if err != nil || !reflect.DeepEqual(files, []string{"Home.md", "assets/pic.png", "runbooks/Disk.md", "runbooks/Nginx.md", "zz/Disk.md"}) || !reflect.DeepEqual(folders, []string{"assets", "runbooks", "zz"}) {
		t.Fatalf("walk must hide dot entries: %v %v %v", files, folders, err)
	}
	ix := newNoteIndex(files)
	for _, c := range [][3]string{
		{"Disk", "Home.md", "runbooks/Disk.md"},            // bare name: first in path order
		{"disk.MD", "Home.md", "runbooks/Disk.md"},         // case-insensitive, extension optional
		{"zz/Disk", "Home.md", "zz/Disk.md"},               // path from the root
		{"Nginx", "runbooks/Disk.md", "runbooks/Nginx.md"}, // relative to the linking note
		{"pic.png", "Home.md", "assets/pic.png"},
		{"Missing", "Home.md", ""},
		{"", "Home.md", "Home.md"},
	} {
		if got := ix.resolve(c[0], c[1]); got != c[2] {
			t.Errorf("resolve(%q from %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
	if got, want := noteBacklinks(v, files, ix, "runbooks/Disk.md"), []noteBacklink{{"Home.md", 2}, {"runbooks/Nginx.md", 1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("backlinks = %+v, want %+v", got, want)
	}
	if got := noteBacklinks(v, files, ix, "Home.md"); !reflect.DeepEqual(got, []noteBacklink{{"runbooks/Disk.md", 1}}) {
		t.Errorf("a link in inline code or a hidden folder is not a backlink: %+v", got)
	}
	lines, kinds := splitNote(readNote(t, v.Path, "Home.md"))
	if got, want := noteOutgoing(lines, kinds, ix, "Home.md"), []string{"runbooks/Disk.md", "Missing", "assets/pic.png"}; !reflect.DeepEqual(got, want) {
		t.Errorf("outgoing = %v, want %v", got, want)
	}
}

func TestNoteSearch(t *testing.T) {
	v := noteVault{Name: "t", Path: t.TempDir()}
	putNotes(t, v.Path, map[string]string{
		"runbooks/disk.md": "---\ntags: [ops/storage]\n---\n# Disk Full\nclean /var/log first\nthen clean docker",
		"runbooks/net.md":  "# Network\nno clean here #ops",
		"journal/day.md":   "disk was full today",
		"big.txt":          "disk",
		".trash/gone.md":   "disk",
	})
	search := func(q, folder string) string {
		hits, err := noteSearch(v, q, folder, 100)
		if err != nil {
			t.Fatal(err)
		}
		var fs []string
		for _, h := range hits {
			fs = append(fs, h.File)
		}
		return strings.Join(fs, ",")
	}
	for _, c := range [][3]string{
		{"DISK", "", "journal/day.md,runbooks/disk.md"}, // text or path, any case, Markdown only
		{"disk clean", "", "runbooks/disk.md"},          // all terms
		{`"disk full"`, "", "runbooks/disk.md"},         // exact phrase
		{`"full disk"`, "", ""},
		{"tag:#ops", "", "runbooks/disk.md,runbooks/net.md"}, // nested tag matches its parent
		{"tag:ops/storage", "", "runbooks/disk.md"},
		{"tag:#op", "", ""},
		{"path:runbooks clean", "", "runbooks/disk.md,runbooks/net.md"},
		{"file:day", "", "journal/day.md"},
		{"disk", "journal", "journal/day.md"},
		{"   ", "", ""},
	} {
		if got := search(c[0], c[1]); got != c[2] {
			t.Errorf("search(%q in %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
	hits, _ := noteSearch(v, "clean", "", 1)
	if len(hits) != 1 || !reflect.DeepEqual(hits[0].Matches, []noteMatch{{5, "clean /var/log first"}, {6, "then clean docker"}}) {
		t.Errorf("limit and matching lines: %+v", hits)
	}
}

func TestNoteMoveRewritesLinks(t *testing.T) {
	v := noteVault{Name: "t", Path: t.TempDir()}
	putNotes(t, v.Path, map[string]string{
		"Home.md":            "[[Disk]] [[Disk|the disk]] ![[Disk#Steps]] [[disk.md]] [[rb/Disk]] [md](rb/Disk.md) `[[Disk]]` [[Ghost]]\r\n```\n[[Disk]]\n```\n| [[Disk\\|t]] |",
		"rb/Disk.md":         "[[Nginx]] [[#Steps]] [[Home]]",
		"rb/Nginx.md":        "[[Disk]]",
		"other/Nginx.md":     "unrelated",
		"other/Untouched.md": "[[Ghost]] no links to moved notes",
	})
	mv := func(from, to string) {
		t.Helper()
		_, fa, _ := notePath(v, from, false)
		_, ta, _ := notePath(v, to, false)
		if err := noteMove(v, from, fa, to, ta); err != nil {
			t.Fatalf("move %s -> %s: %v", from, to, err)
		}
	}
	before, _ := os.Stat(filepath.Join(v.Path, "other/Untouched.md"))

	// Rename a note: every link form follows, text that is not a wikilink does not.
	mv("rb/Disk.md", "rb/Storage.md")
	if got, want := readNote(t, v.Path, "Home.md"), "[[Storage]] [[Storage|the disk]] ![[Storage#Steps]] [[Storage.md]] [[rb/Storage]] [md](rb/Disk.md) `[[Disk]]` [[Ghost]]\r\n```\n[[Disk]]\n```\n| [[Storage\\|t]] |"; got != want {
		t.Errorf("Home.md after rename:\n got %q\nwant %q", got, want)
	}
	if got := readNote(t, v.Path, "rb/Nginx.md"); got != "[[Storage]]" {
		t.Errorf("rb/Nginx.md = %q", got)
	}
	if after, _ := os.Stat(filepath.Join(v.Path, "other/Untouched.md")); !after.ModTime().Equal(before.ModTime()) {
		t.Error("a note without affected links must not be rewritten")
	}

	// Move a note out of its folder: its own relative link [[Nginx]] would now reach other/Nginx.md,
	// so it becomes a path; links to it stay as they are while the bare name still resolves.
	mv("rb/Storage.md", "Storage.md")
	if got := readNote(t, v.Path, "Storage.md"); got != "[[rb/Nginx]] [[#Steps]] [[Home]]" {
		t.Errorf("moved note's own links = %q", got)
	}
	if got := readNote(t, v.Path, "rb/Nginx.md"); got != "[[Storage]]" {
		t.Errorf("rb/Nginx.md after move = %q", got)
	}
	if got := readNote(t, v.Path, "Home.md"); !strings.Contains(got, "[[Storage]]") || !strings.Contains(got, " [[Storage]] [md]") {
		t.Errorf("a path link to a moved note must be rewritten: %q", got)
	}

	// Move a folder: links into it follow, by path when the name alone would reach another note.
	mv("rb", "archive/rb")
	if got := readNote(t, v.Path, "Storage.md"); got != "[[archive/rb/Nginx]] [[#Steps]] [[Home]]" {
		t.Errorf("link into a moved folder = %q", got)
	}
	if _, err := os.Stat(filepath.Join(v.Path, "archive/rb/Nginx.md")); err != nil {
		t.Fatal(err)
	}
	// Nothing left behind by the atomic writes.
	left, _ := filepath.Glob(filepath.Join(v.Path, ".pantau-*"))
	if len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

func TestNoteTrash(t *testing.T) {
	v := noteVault{Name: "t", Path: t.TempDir()}
	for i := 0; i < 3; i++ {
		putNotes(t, v.Path, map[string]string{"a.md": "x", "dir/b.md": "y"})
		if err := noteTrash(v, filepath.Join(v.Path, "a.md"), false); err != nil {
			t.Fatal(err)
		}
		if err := noteTrash(v, filepath.Join(v.Path, "dir"), true); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	es, _ := os.ReadDir(filepath.Join(v.Path, ".trash"))
	for _, e := range es {
		names = append(names, e.Name())
	}
	if want := []string{"a 1.md", "a 2.md", "a.md", "dir", "dir 1", "dir 2"}; !reflect.DeepEqual(names, want) {
		t.Errorf("trash = %v, want %v", names, want)
	}
}

func TestNotesHandlers(t *testing.T) {
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	vault := testVault(t, srv)
	do := func(h http.HandlerFunc, method, target string, body interface{}) (int, map[string]interface{}) {
		b, _ := json.Marshal(body)
		if body == nil {
			b = nil
		}
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(method, target, bytes.NewReader(b)))
		var out map[string]interface{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	if code, out := do(srv.handleNotesNote, http.MethodPut, "/", map[string]string{"path": "Inbox/Idea", "content": "# Idea\n#todo [[Plan]]\n", "mode": "create"}); code != 200 || out["path"] != "Inbox/Idea.md" {
		t.Fatalf("write: %d %v", code, out)
	}
	code, out := do(srv.handleNotesNote, http.MethodGet, "/?path=Inbox/Idea.md", nil)
	mtime, _ := out["mtime"].(string)
	if code != 200 || out["content"] != "# Idea\n#todo [[Plan]]\n" || mtime == "" {
		t.Fatalf("read: %d %v", code, out)
	}

	// Another app edits the note: a save based on the old version is refused, a forced one is not.
	later := time.Now().Add(2 * time.Second)
	putNotes(t, vault, map[string]string{"Inbox/Idea.md": "# Idea\nedited elsewhere [[Plan]]\n"})
	os.Chtimes(filepath.Join(vault, "Inbox/Idea.md"), later, later)
	if code, out := do(srv.handleNotesNote, http.MethodPut, "/", map[string]string{"path": "Inbox/Idea.md", "content": "mine", "base": mtime}); code != http.StatusConflict || out["conflict"] != true {
		t.Fatalf("stale save: %d %v", code, out)
	}
	if got := readNote(t, vault, "Inbox/Idea.md"); !strings.Contains(got, "edited elsewhere") {
		t.Fatalf("a refused save must not touch the file: %q", got)
	}
	_, out = do(srv.handleNotesNote, http.MethodGet, "/?path=Inbox/Idea.md", nil)
	if code, out := do(srv.handleNotesNote, http.MethodPut, "/", map[string]string{"path": "Inbox/Idea.md", "content": "# Idea\n#todo [[Plan]]\n", "base": out["mtime"].(string)}); code != 200 || out["mtime"] == "" {
		t.Fatalf("save on the current version: %d %v", code, out)
	}

	if code, _ := do(srv.handleNotesFolder, http.MethodPost, "/", map[string]string{"path": "Projects/Empty"}); code != 200 {
		t.Fatal("mkdir failed")
	}
	do(srv.handleNotesNote, http.MethodPut, "/", map[string]string{"path": "Plan", "content": "see [[Idea]]", "mode": "create"})
	if code, out := do(srv.handleNotesTree, http.MethodGet, "/", nil); code != 200 || !strings.Contains(jsonOf(out), "Projects/Empty") || !strings.Contains(jsonOf(out), "Inbox/Idea.md") {
		t.Fatalf("tree: %d %v", code, out)
	}
	if code, out := do(srv.handleNotesMeta, http.MethodGet, "/?path=Inbox/Idea.md", nil); code != 200 ||
		jsonOf(out["backlinks"]) != `[{"count":1,"file":"Plan.md"}]` || jsonOf(out["links"]) != `["Plan.md"]` ||
		jsonOf(out["outline"]) != `[{"heading":"Idea","level":1,"line":1}]` || jsonOf(out["tags"]) != `[{"tag":"#todo"}]` {
		t.Fatalf("meta: %d %s", code, jsonOf(out))
	}
	if code, out := do(srv.handleNotesMove, http.MethodPost, "/", map[string]string{"path": "Inbox/Idea.md", "to": "Projects/Concept.md"}); code != 200 {
		t.Fatalf("move file: %d %v", code, out)
	}
	if got := readNote(t, vault, "Plan.md"); got != "see [[Concept]]" {
		t.Fatalf("a rename must update links: %q", got)
	}
	if code, _ := do(srv.handleNotesMove, http.MethodPost, "/", map[string]string{"path": "Projects/Concept.md", "to": "Plan.md"}); code != http.StatusConflict {
		t.Fatal("moving onto an existing note must be refused")
	}
	if code, _ := do(srv.handleNotesMove, http.MethodPost, "/", map[string]string{"path": "Projects", "to": "Projects/Sub/X"}); code != 400 {
		t.Fatal("moving a folder into itself must be refused")
	}
	if code, _ := do(srv.handleNotesMove, http.MethodPost, "/", map[string]string{"path": "Projects", "to": "Archive/Projects"}); code != 200 {
		t.Fatal("move folder failed")
	}
	if _, err := os.Stat(filepath.Join(vault, "Archive/Projects/Concept.md")); err != nil {
		t.Fatal(err)
	}
	if code, _ := do(srv.handleNotesDelete, http.MethodPost, "/", map[string]string{"path": "Archive"}); code != 200 {
		t.Fatal("delete folder failed")
	}
	if _, err := os.Stat(filepath.Join(vault, ".trash/Archive/Projects/Concept.md")); err != nil {
		t.Fatalf("a deleted folder must land in .trash: %v", err)
	}
	w := httptest.NewRecorder()
	srv.handleNotesSearch(w, httptest.NewRequest(http.MethodGet, "/?q=concept", nil))
	var hits []noteSearchHit
	if err := json.Unmarshal(w.Body.Bytes(), &hits); err != nil || len(hits) != 1 || hits[0].File != "Plan.md" {
		t.Fatalf("search must skip the trash: %s", w.Body.String())
	}
	today := time.Now().Format("2006-01-02") + ".md"
	for i := 0; i < 2; i++ { // the second call opens the existing note
		if code, out := do(srv.handleNotesDaily, http.MethodPost, "/", map[string]string{}); code != 200 || out["path"] != today {
			t.Fatalf("daily: %d %v", code, out)
		}
	}
	if code, _ := do(srv.handleNotesTree, http.MethodGet, "/?vault=nope", nil); code != 400 {
		t.Fatal("unknown vault accepted")
	}

	// The vault list is managed over the same API.
	extra := t.TempDir()
	if code, out := do(srv.handleNotesVaults, http.MethodPost, "/", map[string]string{"name": "extra", "path": "relative"}); code != 400 {
		t.Fatalf("bad vault path: %d %v", code, out)
	}
	for _, step := range []struct {
		method, target string
		body           interface{}
		want           string
	}{
		{http.MethodPost, "/", map[string]string{"name": "extra", "path": extra}, "test,notes,extra"},
		{http.MethodPut, "/", map[string]string{"name": "extra"}, "extra,test,notes"},
		{http.MethodDelete, "/?name=extra", nil, "test,notes"},
	} {
		w := httptest.NewRecorder()
		b, _ := json.Marshal(step.body)
		srv.handleNotesVaults(w, httptest.NewRequest(step.method, step.target, bytes.NewReader(b)))
		var vs []noteVault
		json.Unmarshal(w.Body.Bytes(), &vs)
		var names []string
		for _, v := range vs {
			names = append(names, v.Name)
		}
		if got := strings.Join(names, ","); w.Code != 200 || got != step.want {
			t.Fatalf("%s vaults: %d %q, want %q", step.method, w.Code, got, step.want)
		}
	}
}

func jsonOf(v interface{}) string { b, _ := json.Marshal(v); return string(b) }

func TestNotesImport(t *testing.T) {
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	vault := testVault(t, srv)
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
	srv.handleNotesImport(w, req)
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
	srv.handleNotesImport(httptest.NewRecorder(), req)
	if b, _ := os.ReadFile(filepath.Join(vault, "keep.md")); string(b) != "original" {
		t.Fatalf("import overwrote a note: %q", b)
	}
}

func TestAgentNotesTools(t *testing.T) {
	srv, _, cleanup := setupTestServer(t)
	defer cleanup()
	vault := testVault(t, srv)
	if out, isErr := callTool(t, srv, "notes_write", `{"path":"runbooks/disk","content":"# Disk\nclean /var/log, see [[nginx]]"}`); isErr || !strings.Contains(out, "runbooks/disk.md") {
		t.Fatalf("notes_write: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_write", `{"path":"runbooks/disk.md","content":"again"}`); !isErr || !strings.Contains(out, "exists") {
		t.Fatalf("create over an existing note must fail: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_write", `{"path":"../escape","content":"x"}`); !isErr {
		t.Fatalf("path escape accepted: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_write", `{"path":"runbooks/nginx","content":"restart, then check [[disk]]"}`); isErr {
		t.Fatalf("notes_write: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_read", `{"path":"runbooks/disk.md"}`); isErr || !strings.Contains(out, "clean /var/log") ||
		!strings.Contains(out, "outgoing links: runbooks/nginx.md") || !strings.Contains(out, "backlinks: runbooks/nginx.md") {
		t.Fatalf("notes_read: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_list", `{}`); isErr || !strings.Contains(out, "runbooks/") || strings.Contains(out, "disk.md") {
		t.Fatalf("notes_list root: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_list", `{"folder":"runbooks"}`); isErr || !strings.Contains(out, "runbooks/disk.md") {
		t.Fatalf("notes_list folder: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_search", `{"query":"clean file:disk"}`); isErr || !strings.Contains(out, "## runbooks/disk.md") || !strings.Contains(out, "2: clean /var/log") {
		t.Fatalf("notes_search: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_search", `{"query":"nothinglikethis"}`); isErr || !strings.Contains(out, "no notes match") {
		t.Fatalf("notes_search empty: %s", out)
	}
	if out, isErr := callTool(t, srv, "notes_read", `{"path":"runbooks/disk.md","vault":"nope"}`); !isErr {
		t.Fatalf("unknown vault accepted: %s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(vault, "runbooks/disk.md")); !strings.HasPrefix(string(b), "# Disk") {
		t.Fatalf("note body: %q", b)
	}
}
