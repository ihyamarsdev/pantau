package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Notes are plain Markdown files in vault folders registered in Pantau (ADR 0092). Pantau itself
// lists, searches and links them by scanning the folder on request: no index, no external app.
// The format stays the common one ([[wikilinks]], #tags, YAML frontmatter), so the same folder
// can still be opened by any other Markdown notes app.

type noteVault struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

const notesVaultsKey = "notes_vaults"

// SetNotesDataDir sets Pantau's data directory: the default vault lives in its notes/ subfolder,
// and a vault may never be the data directory itself or a folder that contains it.
func (s *Server) SetNotesDataDir(dir string) { s.notesDir = dir }

// notesVaults returns the registered vaults, first one is the default. An empty list gets the
// built-in "notes" vault so the feature works without setup.
func (s *Server) notesVaults() ([]noteVault, error) {
	s.notesMu.Lock()
	defer s.notesMu.Unlock()
	return s.notesVaultsLocked()
}

func (s *Server) notesVaultsLocked() ([]noteVault, error) {
	raw, err := s.db.GetSetting(notesVaultsKey)
	if err != nil {
		return nil, err
	}
	var vs []noteVault
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &vs); err != nil {
			return nil, fmt.Errorf("stored vault list is invalid: %v", err)
		}
	}
	if len(vs) > 0 {
		return vs, nil
	}
	if s.notesDir == "" {
		return nil, fmt.Errorf("notes data directory is not set")
	}
	def := filepath.Join(s.notesDir, "notes")
	if err := os.MkdirAll(def, 0o755); err != nil {
		return nil, err
	}
	if def, err = filepath.EvalSymlinks(def); err != nil {
		return nil, err
	}
	vs = []noteVault{{Name: "notes", Path: def}}
	return vs, s.notesSaveVaults(vs)
}

func (s *Server) notesSaveVaults(vs []noteVault) error {
	b, err := json.Marshal(vs)
	if err != nil {
		return err
	}
	return s.db.SetSetting(notesVaultsKey, string(b))
}

// notesVault resolves a vault by name; empty picks the default (first) vault.
func (s *Server) notesVault(name string) (noteVault, error) {
	vs, err := s.notesVaults()
	if err != nil {
		return noteVault{}, err
	}
	if name == "" {
		return vs[0], nil
	}
	for _, v := range vs {
		if v.Name == name {
			return v, nil
		}
	}
	return noteVault{}, fmt.Errorf("unknown vault %q", name)
}

// notesAddVault registers an existing, writable folder. Anyone signed in to Pantau can then read
// and write it, so the folders that would expose Pantau's own database and secrets are refused.
func (s *Server) notesAddVault(name, dir string) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 || strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("vault name must be 1 to 64 characters without slashes")
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("vault path must be absolute")
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(dir))
	if err != nil {
		return fmt.Errorf("folder %s does not exist", dir)
	}
	if fi, err := os.Stat(real); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if h, err := filepath.EvalSymlinks(home); err == nil && h == real {
			return fmt.Errorf("the home folder itself cannot be a vault: pick a subfolder")
		}
	}
	if real == string(filepath.Separator) {
		return fmt.Errorf("the filesystem root cannot be a vault")
	}
	if s.notesDir != "" {
		if data, err := filepath.EvalSymlinks(s.notesDir); err == nil {
			if rel, err := filepath.Rel(real, data); err == nil && (rel == "." || filepath.IsLocal(rel)) {
				return fmt.Errorf("%s holds Pantau's own data and cannot be a vault", dir)
			}
		}
	}
	probe, err := os.CreateTemp(real, ".pantau-*")
	if err != nil {
		return fmt.Errorf("folder %s is not writable by Pantau", dir)
	}
	probe.Close()
	os.Remove(probe.Name())

	s.notesMu.Lock()
	defer s.notesMu.Unlock()
	vs, err := s.notesVaultsLocked()
	if err != nil {
		return err
	}
	for _, v := range vs {
		if v.Name == name {
			return fmt.Errorf("a vault named %q already exists", name)
		}
		if v.Path == real {
			return fmt.Errorf("that folder is already vault %q", v.Name)
		}
	}
	return s.notesSaveVaults(append(vs, noteVault{Name: name, Path: real}))
}

// notesEditVault unregisters a vault (its files stay on disk) or moves it first to make it the default.
func (s *Server) notesEditVault(name string, makeDefault bool) error {
	s.notesMu.Lock()
	defer s.notesMu.Unlock()
	vs, err := s.notesVaultsLocked()
	if err != nil {
		return err
	}
	for i, v := range vs {
		if v.Name != name {
			continue
		}
		rest := append(append([]noteVault{}, vs[:i]...), vs[i+1:]...)
		if makeDefault {
			rest = append([]noteVault{v}, rest...)
		}
		return s.notesSaveVaults(rest)
	}
	return fmt.Errorf("unknown vault %q", name)
}

// vaultWalk lists the vault: slash paths, sorted, without hidden (dot) entries and without
// symlinks, so nothing outside the vault folder is ever listed.
func vaultWalk(v noteVault) (files, folders []string, err error) {
	err = filepath.WalkDir(v.Path, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if p == v.Path {
				return werr
			}
			return nil // an unreadable subfolder is left out
		}
		if p == v.Path {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(v.Path, p)
		if rerr != nil {
			return nil
		}
		if d.IsDir() {
			folders = append(folders, filepath.ToSlash(rel))
		} else if d.Type().IsRegular() {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(files)
	sort.Strings(folders)
	return files, folders, err
}

func isNoteMD(p string) bool { return strings.EqualFold(filepath.Ext(p), ".md") }

func noteBase(p string) string { return p[strings.LastIndexByte(p, '/')+1:] }

func noteDir(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// vaultNote reads one listed Markdown note for a scan; ok is false for anything a scan skips.
func vaultNote(v noteVault, rel string) (string, bool) {
	if !isNoteMD(rel) {
		return "", false
	}
	abs := filepath.Join(v.Path, filepath.FromSlash(rel))
	if fi, err := os.Stat(abs); err != nil || fi.Size() > noteMaxBytes {
		return "", false
	}
	b, err := os.ReadFile(abs)
	return string(b), err == nil
}

/* ---------- parsing ---------- */

var (
	noteWikiRe    = regexp.MustCompile(`!?\[\[([^\[\]\n]+?)\]\]`)
	noteCodeRe    = regexp.MustCompile("`[^`]*`")
	noteHeadingRe = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.*?)(?:[ \t]+#+)?[ \t]*$`)
	// Same shape as the reading view's tag pattern in 00-notes.js.
	noteTagRe = regexp.MustCompile(`(?:^|\s)#([\p{L}\p{N}_\-/]*[\p{L}_\-/][\p{L}\p{N}_\-/]*)`)
)

const (
	lineText  = iota // ordinary Markdown
	lineFront        // YAML frontmatter, between the leading --- pair
	lineCode         // fenced code block, including its fences
)

// noteLineKinds classifies every line so links, tags and headings inside code are ignored.
func noteLineKinds(lines []string) []int {
	kinds := make([]int, len(lines))
	i := 0
	if len(lines) > 0 && strings.TrimRight(lines[0], " \t\r") == "---" {
		for j := 1; j < len(lines); j++ {
			if l := strings.TrimRight(lines[j], " \t\r"); l == "---" || l == "..." {
				for k := 0; k <= j; k++ {
					kinds[k] = lineFront
				}
				i = j + 1
				break
			}
		}
	}
	fence := ""
	for ; i < len(lines); i++ {
		l := strings.TrimLeft(lines[i], " \t")
		switch {
		case fence != "":
			kinds[i] = lineCode
			if strings.HasPrefix(l, fence) {
				fence = ""
			}
		case strings.HasPrefix(l, "```"), strings.HasPrefix(l, "~~~"):
			kinds[i] = lineCode
			fence = l[:3]
		}
	}
	return kinds
}

// maskCode blanks inline code spans, keeping byte offsets.
func maskCode(line string) string {
	return noteCodeRe.ReplaceAllStringFunc(line, func(m string) string { return strings.Repeat(" ", len(m)) })
}

// noteLink is one [[target]], [[target|alias]], [[target#heading]] or ![[embed]]. start/end are
// the byte range of the target part inside lines[line], which is all a rename has to replace.
type noteLink struct {
	line, start, end int
	target           string
}

func noteLinks(lines []string, kinds []int) []noteLink {
	var out []noteLink
	for i, line := range lines {
		if kinds[i] == lineCode {
			continue
		}
		for _, m := range noteWikiRe.FindAllStringSubmatchIndex(maskCode(line), -1) {
			inner := line[m[2]:m[3]]
			n := len(inner)
			if j := strings.IndexAny(inner, "|#^"); j >= 0 {
				n = j
			}
			if n > 0 && inner[n-1] == '\\' { // [[a\|alias]] inside a table
				n--
			}
			out = append(out, noteLink{line: i, start: m[2], end: m[2] + n, target: strings.TrimSpace(inner[:n])})
		}
	}
	return out
}

func splitNote(content string) ([]string, []int) {
	lines := strings.Split(content, "\n")
	return lines, noteLineKinds(lines)
}

type noteHeading struct {
	Level   int    `json:"level"`
	Heading string `json:"heading"`
	Line    int    `json:"line"`
}

// noteOutline lists ATX headings (# to ######); Setext underlines are not headings here.
func noteOutline(lines []string, kinds []int) []noteHeading {
	out := []noteHeading{}
	for i, line := range lines {
		if kinds[i] != lineText {
			continue
		}
		if m := noteHeadingRe.FindStringSubmatch(strings.TrimRight(line, "\r")); m != nil && m[2] != "" {
			out = append(out, noteHeading{Level: len(m[1]), Heading: m[2], Line: i + 1})
		}
	}
	return out
}

// noteTags returns the note's tags as "#name": frontmatter tags/tag (list or string) and inline
// #tags, nested ones included, each once in order of appearance.
func noteTags(lines []string, kinds []int) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(t string) {
		t = strings.TrimPrefix(strings.TrimSpace(t), "#")
		if t != "" && !seen[strings.ToLower(t)] {
			seen[strings.ToLower(t)] = true
			out = append(out, "#"+t)
		}
	}
	var front []string
	for i, line := range lines {
		switch kinds[i] {
		case lineFront:
			front = append(front, line)
		case lineText:
			for _, m := range noteTagRe.FindAllStringSubmatch(maskCode(line), -1) {
				add(m[1])
			}
		}
	}
	if len(front) > 2 {
		var fm map[string]interface{}
		if yaml.Unmarshal([]byte(strings.Join(front[1:len(front)-1], "\n")), &fm) == nil {
			for _, key := range []string{"tags", "tag"} {
				switch x := fm[key].(type) {
				case string:
					for _, t := range strings.FieldsFunc(x, func(r rune) bool { return r == ',' || r == ' ' }) {
						add(t)
					}
				case []interface{}:
					for _, t := range x {
						add(fmt.Sprint(t))
					}
				}
			}
		}
	}
	return out
}

/* ---------- link resolution ---------- */

// noteIndex resolves link targets the way resolve() in 00-notes.js does: a path from the vault
// root, a path relative to the linking note, then the file name alone (first in path order).
type noteIndex struct{ byPath, byBase map[string]string }

func newNoteIndex(files []string) noteIndex {
	ix := noteIndex{byPath: make(map[string]string, len(files)), byBase: make(map[string]string, len(files))}
	for _, f := range files {
		low := strings.ToLower(f)
		ix.byPath[low] = f
		if b := noteBase(low); ix.byBase[b] == "" {
			ix.byBase[b] = f
		}
	}
	return ix
}

func (ix noteIndex) resolve(target, from string) string {
	if f := ix.exact(target, from); f != "" {
		return f
	}
	b := noteBase(strings.ToLower(target))
	if f := ix.byBase[b]; f != "" {
		return f
	}
	return ix.byBase[b+".md"]
}

// exact is resolve without the file-name fallback: the target read as a path.
func (ix noteIndex) exact(target, from string) string {
	if target == "" {
		return from // [[#heading]] points at the note itself
	}
	low := strings.ToLower(target)
	cands := []string{low, low + ".md"}
	if d := noteDir(from); d != "" {
		rel := strings.ToLower(d) + "/" + low
		cands = append(cands, rel, rel+".md")
	}
	for _, c := range cands {
		if f := ix.byPath[c]; f != "" {
			return f
		}
	}
	return ""
}

// linkText is what a link to file should say after a move: the bare name when that still
// resolves to it and the author did not write a path, else the path from the vault root.
func (ix noteIndex) linkText(file, orig, from string) string {
	name := file
	if isNoteMD(file) && !strings.HasSuffix(strings.ToLower(orig), ".md") {
		name = file[:len(file)-3]
	}
	if short := noteBase(name); !strings.Contains(orig, "/") && ix.resolve(short, from) == file {
		return short
	}
	return name
}

type noteBacklink struct {
	File  string `json:"file"`
	Count int    `json:"count"`
}

// noteBacklinks scans every note of the vault for links that resolve to p.
func noteBacklinks(v noteVault, files []string, ix noteIndex, p string) []noteBacklink {
	out := []noteBacklink{}
	for _, f := range files {
		content, ok := vaultNote(v, f)
		if !ok || f == p {
			continue
		}
		n := 0
		for _, l := range noteLinks(splitNote(content)) {
			if ix.resolve(l.target, f) == p {
				n++
			}
		}
		if n > 0 {
			out = append(out, noteBacklink{File: f, Count: n})
		}
	}
	return out
}

// noteOutgoing lists what a note links to, each once: the file it resolves to, or the target as
// written when no such file exists yet.
func noteOutgoing(lines []string, kinds []int, ix noteIndex, p string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, l := range noteLinks(lines, kinds) {
		t := ix.resolve(l.target, p)
		if t == p {
			continue
		}
		if t == "" {
			t = l.target
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

/* ---------- search ---------- */

type noteMatch struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

type noteSearchHit struct {
	File    string      `json:"file"`
	Matches []noteMatch `json:"matches"`
}

var noteQueryRe = regexp.MustCompile(`(?:(tag|path|file):)?(?:"([^"]*)"|(\S+))`)

// noteSearch scans the vault's Markdown notes. Terms are ANDed and case-insensitive: plain words
// and "exact phrases" (in the text or the path), tag:#name (nested tags included), path:folder
// and file:name. Other search operators are not supported and are read as plain words.
func noteSearch(v noteVault, q, folder string, limit int) ([]noteSearchHit, error) {
	var words, tags, paths, names []string
	for _, m := range noteQueryRe.FindAllStringSubmatch(strings.ToLower(q), -1) {
		val := m[2] + m[3]
		switch {
		case val == "":
		case m[1] == "tag":
			if val = strings.TrimPrefix(val, "#"); val != "" {
				tags = append(tags, val)
			}
		case m[1] == "path":
			paths = append(paths, val)
		case m[1] == "file":
			names = append(names, val)
		default:
			words = append(words, val)
		}
	}
	hits := []noteSearchHit{}
	if len(words)+len(tags)+len(paths)+len(names) == 0 {
		return hits, nil
	}
	files, _, err := vaultWalk(v)
	if err != nil {
		return nil, err
	}
	all := func(needles []string, hay string) bool {
		for _, n := range needles {
			if !strings.Contains(hay, n) {
				return false
			}
		}
		return true
	}
file:
	for _, f := range files {
		low := strings.ToLower(f)
		if (folder != "" && !strings.HasPrefix(f, folder+"/")) || !all(paths, low) || !all(names, noteBase(low)) {
			continue
		}
		content, ok := vaultNote(v, f)
		if !ok {
			continue
		}
		lines, kinds := splitNote(content)
		show := words
		if len(tags) > 0 {
			have := noteTags(lines, kinds)
			for _, t := range tags {
				found := false
				for _, h := range have {
					h = strings.ToLower(h[1:])
					found = found || h == t || strings.HasPrefix(h, t+"/")
				}
				if !found {
					continue file
				}
				show = append(show[:len(show):len(show)], "#"+t)
			}
		}
		lowContent := strings.ToLower(content)
		for _, w := range words {
			if !strings.Contains(lowContent, w) && !strings.Contains(low, w) {
				continue file
			}
		}
		hit := noteSearchHit{File: f, Matches: []noteMatch{}}
		for i, line := range lines {
			if len(hit.Matches) == 50 {
				break
			}
			ll := strings.ToLower(line)
			for _, w := range show {
				if strings.Contains(ll, w) {
					hit.Matches = append(hit.Matches, noteMatch{Line: i + 1, Text: clipRunes(strings.TrimSpace(line), 400)})
					break
				}
			}
		}
		hits = append(hits, hit)
		if len(hits) == limit {
			break
		}
	}
	return hits, nil
}

/* ---------- move and trash ---------- */

// noteMove renames a note or a folder and then rewrites the [[wikilinks]] of every note so each
// one still reaches the file it reached before. Plain Markdown links [text](path.md) are left
// alone. Links are resolved before the rename, so only links that worked are touched, and a
// link is rewritten only when it would no longer reach the same file.
func noteMove(v noteVault, from, fromAbs, to, toAbs string) error {
	files, _, err := vaultWalk(v)
	if err != nil {
		return err
	}
	remap := func(p string) string {
		if p == from {
			return to
		}
		if strings.HasPrefix(p, from+"/") {
			return to + p[len(from):]
		}
		return p
	}
	type doc struct {
		lines []string
		links []noteLink
		want  []string // per link: the file it must reach after the move, "" when unresolved
	}
	old := newNoteIndex(files)
	docs := map[string]*doc{}
	for _, f := range files {
		content, ok := vaultNote(v, f)
		if !ok {
			continue
		}
		lines, kinds := splitNote(content)
		d := &doc{lines: lines, links: noteLinks(lines, kinds)}
		for _, l := range d.links {
			t := old.resolve(l.target, f)
			if t != "" {
				t = remap(t)
				docs[f] = d
			}
			d.want = append(d.want, t)
		}
	}
	if err := os.MkdirAll(filepath.Dir(toAbs), 0o755); err != nil {
		return err
	}
	if err := os.Rename(fromAbs, toAbs); err != nil {
		return err
	}
	moved := make([]string, len(files))
	for i, f := range files {
		moved[i] = remap(f)
	}
	sort.Strings(moved)
	ix := newNoteIndex(moved)
	var failed []string
	for f, d := range docs {
		nf := remap(f)
		changed := false
		for i := len(d.links) - 1; i >= 0; i-- { // right to left keeps earlier offsets valid
			l, want := d.links[i], d.want[i]
			// A link written as a path must stay a correct path, not survive on its file name.
			if want == "" || ix.exact(l.target, nf) == want || (!strings.Contains(l.target, "/") && ix.resolve(l.target, nf) == want) {
				continue
			}
			line := d.lines[l.line]
			d.lines[l.line] = line[:l.start] + ix.linkText(want, l.target, nf) + line[l.end:]
			changed = true
		}
		if changed {
			if err := writeFileAtomic(filepath.Join(v.Path, filepath.FromSlash(nf)), strings.Join(d.lines, "\n")); err != nil {
				failed = append(failed, nf)
			}
		}
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return fmt.Errorf("moved, but the links in these notes could not be updated: %s", strings.Join(failed, ", "))
	}
	return nil
}

// writeFileAtomic replaces a file through a temp file in the same folder, so a crash in the
// middle of a link rewrite never leaves a half-written note.
func writeFileAtomic(abs, content string) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(abs); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), ".pantau-*")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(content)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), mode)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), abs)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// noteTrash moves a note or folder into the vault's .trash folder instead of destroying it. A
// taken name gets a number: "name 1.md".
func noteTrash(v noteVault, abs string, isDir bool) error {
	trash := filepath.Join(v.Path, ".trash")
	if err := os.MkdirAll(trash, 0o755); err != nil {
		return err
	}
	name := filepath.Base(abs)
	ext := ""
	if !isDir {
		ext = filepath.Ext(name)
	}
	dst := filepath.Join(trash, name)
	for i := 1; ; i++ {
		if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
			break
		}
		dst = filepath.Join(trash, strings.TrimSuffix(name, ext)+" "+strconv.Itoa(i)+ext)
	}
	return os.Rename(abs, dst)
}

// noteMtime identifies a version of a file on disk, so a save can tell that another app changed it.
func noteMtime(abs string) string {
	fi, err := os.Stat(abs)
	if err != nil {
		return ""
	}
	return strconv.FormatInt(fi.ModTime().UnixNano(), 10)
}

// notePath turns a vault-relative path from a client into a clean slash path and its absolute
// location inside the vault. It refuses escapes and hidden (dot) entries.
func notePath(v noteVault, rel string, allowRoot bool) (string, string, error) {
	rel = strings.Trim(strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/")), "/")
	if rel == "" {
		if allowRoot {
			return "", v.Path, nil
		}
		return "", "", fmt.Errorf("path is required")
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if !filepath.IsLocal(clean) {
		return "", "", fmt.Errorf("invalid path %q", rel)
	}
	// Dot entries are hidden: .trash, .git, another app's config folder.
	if strings.HasPrefix(clean, ".") || strings.Contains(clean, "/.") {
		return "", "", fmt.Errorf("path %q is reserved", rel)
	}
	abs := filepath.Join(v.Path, filepath.FromSlash(clean))
	// A symlinked ancestor could point outside the vault: check the nearest one that exists.
	dir := filepath.Dir(abs)
	for len(dir) > len(v.Path) {
		if _, err := os.Lstat(dir); err == nil {
			break
		}
		dir = filepath.Dir(dir)
	}
	root, err1 := filepath.EvalSymlinks(v.Path)
	real, err2 := filepath.EvalSymlinks(dir)
	if err1 != nil || err2 != nil {
		return "", "", fmt.Errorf("vault folder %s is not readable", v.Path)
	}
	if r, err := filepath.Rel(root, real); err != nil || !filepath.IsLocal(r) {
		return "", "", fmt.Errorf("path %q leaves the vault", rel)
	}
	return clean, abs, nil
}

// noteMDPath adds .md when the name has no extension, so a new note is Markdown.
func noteMDPath(p string) string {
	if filepath.Ext(p) == "" {
		return p + ".md"
	}
	return p
}

const noteMaxBytes = 8 << 20

func noteRead(v noteVault, rel string) (string, string, error) {
	clean, abs, err := notePath(v, rel, false)
	if err != nil {
		return "", "", err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", "", fmt.Errorf("note %q not found", clean)
	}
	if fi.IsDir() || fi.Size() > noteMaxBytes {
		return "", "", fmt.Errorf("%q is not a readable note", clean)
	}
	b, err := os.ReadFile(abs)
	return clean, string(b), err
}

// noteWrite writes the full body. mode: "overwrite" (default), "create" (fails when present), "append".
func noteWrite(v noteVault, rel, content, mode string) (string, error) {
	clean, abs, err := notePath(v, noteMDPath(rel), false)
	if err != nil {
		return "", err
	}
	if len(content) > noteMaxBytes {
		return "", fmt.Errorf("note too large (max %d bytes)", noteMaxBytes)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", err
	}
	flag := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	switch mode {
	case "create":
		flag = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	case "append":
		flag = os.O_WRONLY | os.O_CREATE | os.O_APPEND
		if fi, err := os.Stat(abs); err == nil && fi.Size() > 0 && !strings.HasPrefix(content, "\n") {
			content = "\n" + content
		}
	}
	f, err := os.OpenFile(abs, flag, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("note %q already exists", clean)
		}
		return "", err
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return "", err
	}
	return clean, f.Close()
}
