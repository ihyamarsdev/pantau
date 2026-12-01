package web

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (s *Server) registerObsidianRoutes() {
	s.mux.HandleFunc("/api/obsidian/vaults", s.authMiddleware(s.handleObsidianVaults))
	s.mux.HandleFunc("/api/obsidian/tree", s.authMiddleware(s.handleObsidianTree))
	s.mux.HandleFunc("/api/obsidian/note", s.authMiddleware(s.handleObsidianNote))
	s.mux.HandleFunc("/api/obsidian/meta", s.authMiddleware(s.handleObsidianMeta))
	s.mux.HandleFunc("/api/obsidian/raw", s.authMiddleware(s.handleObsidianRaw))
	s.mux.HandleFunc("/api/obsidian/folder", s.authMiddleware(s.handleObsidianFolder))
	s.mux.HandleFunc("/api/obsidian/move", s.authMiddleware(s.handleObsidianMove))
	s.mux.HandleFunc("/api/obsidian/delete", s.authMiddleware(s.handleObsidianDelete))
	s.mux.HandleFunc("/api/obsidian/search", s.authMiddleware(s.handleObsidianSearch))
	s.mux.HandleFunc("/api/obsidian/daily", s.authMiddleware(s.handleObsidianDaily))
	s.mux.HandleFunc("/api/obsidian/import", s.authMiddleware(s.handleObsidianImport))
}

func obsErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

type obsReq struct {
	Vault   string `json:"vault"`
	Path    string `json:"path"`
	To      string `json:"to"`
	Content string `json:"content"`
	Mode    string `json:"mode"`
}

// obsBody decodes a JSON body and resolves its vault. ok=false means a response was written.
func obsBody(w http.ResponseWriter, r *http.Request) (obsReq, obsidianVault, bool) {
	var req obsReq
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		obsErr(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return req, obsidianVault{}, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, noteMaxBytes+64*1024)).Decode(&req); err != nil {
		obsErr(w, http.StatusBadRequest, fmt.Errorf("invalid JSON: %v", err))
		return req, obsidianVault{}, false
	}
	v, err := obsidianResolveVault(r.Context(), req.Vault)
	if err != nil {
		obsErr(w, http.StatusBadGateway, err)
		return req, v, false
	}
	return req, v, true
}

func obsQueryVault(w http.ResponseWriter, r *http.Request) (obsidianVault, bool) {
	v, err := obsidianResolveVault(r.Context(), r.URL.Query().Get("vault"))
	if err != nil {
		obsErr(w, http.StatusBadGateway, err)
		return v, false
	}
	return v, true
}

func (s *Server) handleObsidianVaults(w http.ResponseWriter, r *http.Request) {
	vs, err := obsidianVaults(r.Context())
	if err != nil {
		obsErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, vs)
}

func (s *Server) handleObsidianTree(w http.ResponseWriter, r *http.Request) {
	v, ok := obsQueryVault(w, r)
	if !ok {
		return
	}
	var files, folders []string
	var ferr, derr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); files, ferr = obsidianLines(r.Context(), v.Name, "files") }()
	go func() { defer wg.Done(); folders, derr = obsidianLines(r.Context(), v.Name, "folders") }()
	wg.Wait()
	if ferr != nil || derr != nil {
		obsErr(w, http.StatusBadGateway, fmt.Errorf("%v", firstErr(ferr, derr)))
		return
	}
	out := folders[:0]
	for _, f := range folders {
		if f != "/" {
			out = append(out, f)
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"vault": v, "files": nonNil(files), "folders": nonNil(out)})
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (s *Server) handleObsidianNote(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		v, ok := obsQueryVault(w, r)
		if !ok {
			return
		}
		p, content, err := noteRead(v, r.URL.Query().Get("path"))
		if err != nil {
			obsErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"path": p, "content": content})
		return
	}
	req, v, ok := obsBody(w, r)
	if !ok {
		return
	}
	p, err := noteWrite(v, req.Path, req.Content, req.Mode)
	if err != nil {
		obsErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": p})
}

// handleObsidianMeta returns the side-pane data Obsidian shows for a note, each from the CLI.
func (s *Server) handleObsidianMeta(w http.ResponseWriter, r *http.Request) {
	v, ok := obsQueryVault(w, r)
	if !ok {
		return
	}
	p, _, err := notePath(v, r.URL.Query().Get("path"), false)
	if err != nil {
		obsErr(w, http.StatusBadRequest, err)
		return
	}
	meta := map[string]interface{}{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	run := func(key string, args ...string) {
		defer wg.Done()
		var out interface{}
		if err := obsidianJSON(r.Context(), v.Name, &out, args...); err != nil {
			out = nil
		}
		if out == nil {
			out = []interface{}{}
		}
		mu.Lock()
		meta[key] = out
		mu.Unlock()
	}
	wg.Add(3)
	go run("backlinks", "backlinks", "path="+p, "counts", "format=json")
	go run("outline", "outline", "path="+p, "format=json")
	go run("tags", "tags", "path="+p, "format=json")
	wg.Wait()
	links, _ := obsidianLines(r.Context(), v.Name, "links", "path="+p)
	if len(links) == 1 && strings.HasPrefix(links[0], "No ") {
		links = nil
	}
	meta["links"] = nonNil(links)
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleObsidianRaw(w http.ResponseWriter, r *http.Request) {
	v, ok := obsQueryVault(w, r)
	if !ok {
		return
	}
	_, abs, err := notePath(v, r.URL.Query().Get("path"), false)
	if err != nil {
		obsErr(w, http.StatusBadRequest, err)
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		obsErr(w, http.StatusNotFound, err)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		obsErr(w, http.StatusNotFound, fmt.Errorf("not a file"))
		return
	}
	// Vault attachments are user content: never let an .html/.svg run script in Pantau's origin.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

func (s *Server) handleObsidianFolder(w http.ResponseWriter, r *http.Request) {
	req, v, ok := obsBody(w, r)
	if !ok {
		return
	}
	p, abs, err := notePath(v, req.Path, false)
	if err == nil {
		err = os.MkdirAll(abs, 0o755)
	}
	if err != nil {
		obsErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": p})
}

// handleObsidianMove renames or moves. Files go through the CLI so Obsidian rewrites the links
// that point at them; folders are renamed on disk (the CLI moves files only).
func (s *Server) handleObsidianMove(w http.ResponseWriter, r *http.Request) {
	req, v, ok := obsBody(w, r)
	if !ok {
		return
	}
	from, fromAbs, err := notePath(v, req.Path, false)
	if err != nil {
		obsErr(w, http.StatusBadRequest, err)
		return
	}
	to, toAbs, err := notePath(v, req.To, false)
	if err != nil {
		obsErr(w, http.StatusBadRequest, err)
		return
	}
	fi, err := os.Stat(fromAbs)
	if err != nil {
		obsErr(w, http.StatusNotFound, fmt.Errorf("%q not found", from))
		return
	}
	if _, err := os.Stat(toAbs); err == nil {
		obsErr(w, http.StatusConflict, fmt.Errorf("%q already exists", to))
		return
	}
	if fi.IsDir() {
		if strings.HasPrefix(to+"/", from+"/") {
			obsErr(w, http.StatusBadRequest, fmt.Errorf("cannot move a folder into itself"))
			return
		}
	}
	// The CLI does not create the destination folder.
	if err = os.MkdirAll(filepath.Dir(toAbs), 0o755); err == nil {
		if fi.IsDir() {
			err = os.Rename(fromAbs, toAbs)
		} else {
			_, err = obsidianRun(r.Context(), v.Name, "move", "path="+from, "to="+to)
		}
	}
	if err != nil {
		obsErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": to})
}

// handleObsidianDelete never destroys data: files go to Obsidian's trash through the CLI and
// folders are moved into the vault's .trash folder, which is what Obsidian does by default.
func (s *Server) handleObsidianDelete(w http.ResponseWriter, r *http.Request) {
	req, v, ok := obsBody(w, r)
	if !ok {
		return
	}
	p, abs, err := notePath(v, req.Path, false)
	if err != nil {
		obsErr(w, http.StatusBadRequest, err)
		return
	}
	fi, err := os.Stat(abs)
	if err != nil {
		obsErr(w, http.StatusNotFound, fmt.Errorf("%q not found", p))
		return
	}
	if fi.IsDir() {
		trash := filepath.Join(v.Path, ".trash")
		if err = os.MkdirAll(trash, 0o755); err == nil {
			err = os.Rename(abs, filepath.Join(trash, fi.Name()+"-"+strconv.FormatInt(time.Now().Unix(), 10)))
		}
	} else {
		_, err = obsidianRun(r.Context(), v.Name, "delete", "path="+p)
	}
	if err != nil {
		obsErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": p})
}

type obsSearchHit struct {
	File    string `json:"file"`
	Matches []struct {
		Line int    `json:"line"`
		Text string `json:"text"`
	} `json:"matches"`
}

// obsidianSearch uses Obsidian's own search engine, so its operators work (tag:, path:, "phrase").
func obsidianSearch(r *http.Request, vault, q, folder string, limit int) ([]obsSearchHit, error) {
	args := []string{"search:context", "query=" + q, "format=json", "limit=" + strconv.Itoa(limit)}
	if folder != "" {
		args = append(args, "path="+folder)
	}
	var hits []obsSearchHit
	err := obsidianJSON(r.Context(), vault, &hits, args...)
	for i := range hits { // the CLI repeats a line once per match on it
		seen := map[int]bool{}
		m := hits[i].Matches[:0]
		for _, x := range hits[i].Matches {
			if !seen[x.Line] {
				seen[x.Line] = true
				m = append(m, x)
			}
		}
		hits[i].Matches = m
	}
	return hits, err
}

func (s *Server) handleObsidianSearch(w http.ResponseWriter, r *http.Request) {
	v, ok := obsQueryVault(w, r)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, []obsSearchHit{})
		return
	}
	hits, err := obsidianSearch(r, v.Name, q, "", 100)
	if err != nil {
		obsErr(w, http.StatusBadGateway, err)
		return
	}
	if hits == nil {
		hits = []obsSearchHit{}
	}
	writeJSON(w, http.StatusOK, hits)
}

// handleObsidianDaily returns today's daily note path (Daily notes core plugin settings), creating
// the file when it does not exist yet.
func (s *Server) handleObsidianDaily(w http.ResponseWriter, r *http.Request) {
	_, v, ok := obsBody(w, r)
	if !ok {
		return
	}
	p, err := obsidianRun(r.Context(), v.Name, "daily:path")
	p = firstLine(p)
	if err != nil || p == "" {
		obsErr(w, http.StatusBadGateway, fmt.Errorf("daily note path unavailable (enable the Daily notes core plugin): %v", err))
		return
	}
	if _, err := noteWrite(v, p, "", "create"); err != nil && !strings.Contains(err.Error(), "already exists") {
		obsErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": p})
}

const obsImportMax = 200 << 20

// handleObsidianImport copies uploaded files into a vault folder. Each file part has a matching
// "paths" field holding its relative path (multipart drops directories from file names), so a
// dropped folder keeps its structure. A .zip (e.g. an exported vault) is extracted in place.
// Existing files are never overwritten.
func (s *Server) handleObsidianImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		obsErr(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, obsImportMax)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		obsErr(w, http.StatusBadRequest, fmt.Errorf("upload too large or invalid: %v", err))
		return
	}
	defer r.MultipartForm.RemoveAll()
	v, err := obsidianResolveVault(r.Context(), r.FormValue("vault"))
	if err != nil {
		obsErr(w, http.StatusBadGateway, err)
		return
	}
	folder := strings.Trim(r.FormValue("folder"), "/")
	files := r.MultipartForm.File["files"]
	paths := r.MultipartForm.Value["paths"]
	var imported, skipped []string
	put := func(rel string, src io.Reader) {
		if !filepath.IsLocal(rel) { // zip-slip: refuse rather than silently re-root
			skipped = append(skipped, rel+": invalid path")
			return
		}
		// Skip hidden paths (an imported vault's .obsidian config, .trash, .git) and macOS forks.
		if strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.") || strings.HasPrefix(rel, "__MACOSX/") || strings.Contains(rel, "/__MACOSX/") {
			return
		}
		_, abs, err := notePath(v, path.Join(folder, rel), false)
		if err != nil {
			skipped = append(skipped, rel+": "+err.Error())
			return
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			skipped = append(skipped, rel+": "+err.Error())
			return
		}
		f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			skipped = append(skipped, rel+": already exists")
			return
		}
		_, err = io.Copy(f, src)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(abs)
			skipped = append(skipped, rel+": "+err.Error())
			return
		}
		imported = append(imported, rel)
	}
	for i, fh := range files {
		rel := fh.Filename
		if i < len(paths) && paths[i] != "" {
			rel = paths[i]
		}
		f, err := fh.Open()
		if err != nil {
			skipped = append(skipped, rel+": "+err.Error())
			continue
		}
		if strings.EqualFold(path.Ext(rel), ".zip") {
			zr, err := zip.NewReader(f.(io.ReaderAt), fh.Size)
			if err != nil {
				skipped = append(skipped, rel+": "+err.Error())
			} else {
				base := strings.TrimSuffix(rel, path.Ext(rel))
				for _, zf := range zr.File {
					if zf.FileInfo().IsDir() {
						continue
					}
					rc, err := zf.Open()
					if err != nil {
						skipped = append(skipped, zf.Name+": "+err.Error())
						continue
					}
					if filepath.IsLocal(zf.Name) {
						put(path.Join(base, zf.Name), io.LimitReader(rc, obsImportMax))
					} else {
						skipped = append(skipped, zf.Name+": invalid path")
					}
					rc.Close()
				}
			}
		} else {
			put(rel, f)
		}
		f.Close()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"imported": nonNil(imported), "skipped": nonNil(skipped)})
}
