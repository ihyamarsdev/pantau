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
	"strings"
	"time"
)

func (s *Server) registerNotesRoutes() {
	s.mux.HandleFunc("/api/notes/vaults", s.authMiddleware(s.handleNotesVaults))
	s.mux.HandleFunc("/api/notes/tree", s.authMiddleware(s.handleNotesTree))
	s.mux.HandleFunc("/api/notes/note", s.authMiddleware(s.handleNotesNote))
	s.mux.HandleFunc("/api/notes/meta", s.authMiddleware(s.handleNotesMeta))
	s.mux.HandleFunc("/api/notes/raw", s.authMiddleware(s.handleNotesRaw))
	s.mux.HandleFunc("/api/notes/folder", s.authMiddleware(s.handleNotesFolder))
	s.mux.HandleFunc("/api/notes/move", s.authMiddleware(s.handleNotesMove))
	s.mux.HandleFunc("/api/notes/delete", s.authMiddleware(s.handleNotesDelete))
	s.mux.HandleFunc("/api/notes/search", s.authMiddleware(s.handleNotesSearch))
	s.mux.HandleFunc("/api/notes/daily", s.authMiddleware(s.handleNotesDaily))
	s.mux.HandleFunc("/api/notes/import", s.authMiddleware(s.handleNotesImport))
}

func notesErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

type notesReq struct {
	Vault   string `json:"vault"`
	Path    string `json:"path"`
	To      string `json:"to"`
	Content string `json:"content"`
	Mode    string `json:"mode"`
	Base    string `json:"base"` // mtime the editor loaded; a save is refused when the file changed since
}

// notesBody decodes a JSON body and resolves its vault. ok=false means a response was written.
func (s *Server) notesBody(w http.ResponseWriter, r *http.Request) (notesReq, noteVault, bool) {
	var req notesReq
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		notesErr(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return req, noteVault{}, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, noteMaxBytes+64*1024)).Decode(&req); err != nil {
		notesErr(w, http.StatusBadRequest, fmt.Errorf("invalid JSON: %v", err))
		return req, noteVault{}, false
	}
	v, err := s.notesVault(req.Vault)
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
		return req, v, false
	}
	return req, v, true
}

func (s *Server) notesQueryVault(w http.ResponseWriter, r *http.Request) (noteVault, bool) {
	v, err := s.notesVault(r.URL.Query().Get("vault"))
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
		return v, false
	}
	return v, true
}

// handleNotesVaults lists the vaults (GET), registers a folder (POST name, path), makes one the
// default (PUT name) or unregisters one (DELETE ?name=; its files stay on disk).
func (s *Server) handleNotesVaults(w http.ResponseWriter, r *http.Request) {
	var err error
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost, http.MethodPut:
		var req struct{ Name, Path string }
		if err = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
			err = fmt.Errorf("invalid JSON: %v", err)
		} else if r.Method == http.MethodPost {
			err = s.notesAddVault(req.Name, req.Path)
		} else {
			err = s.notesEditVault(req.Name, true)
		}
	case http.MethodDelete:
		err = s.notesEditVault(r.URL.Query().Get("name"), false)
	default:
		notesErr(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
		return
	}
	vs, err := s.notesVaults()
	if err != nil {
		notesErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, vs)
}

func (s *Server) handleNotesTree(w http.ResponseWriter, r *http.Request) {
	v, ok := s.notesQueryVault(w, r)
	if !ok {
		return
	}
	files, folders, err := vaultWalk(v)
	if err != nil {
		notesErr(w, http.StatusBadGateway, fmt.Errorf("vault folder %s is not readable: %v", v.Path, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"vault": v, "files": nonNil(files), "folders": nonNil(folders)})
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (s *Server) handleNotesNote(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		v, ok := s.notesQueryVault(w, r)
		if !ok {
			return
		}
		p, content, err := noteRead(v, r.URL.Query().Get("path"))
		if err != nil {
			notesErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"path": p, "content": content, "mtime": noteMtime(filepath.Join(v.Path, filepath.FromSlash(p)))})
		return
	}
	req, v, ok := s.notesBody(w, r)
	if !ok {
		return
	}
	// Another app may edit the same folder: never overwrite a version the editor has not seen.
	if req.Base != "" {
		if _, abs, err := notePath(v, noteMDPath(req.Path), false); err == nil && noteMtime(abs) != req.Base {
			writeJSON(w, http.StatusConflict, map[string]interface{}{"error": "the note changed on disk since it was opened", "conflict": true})
			return
		}
	}
	p, err := noteWrite(v, req.Path, req.Content, req.Mode)
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": p, "mtime": noteMtime(filepath.Join(v.Path, filepath.FromSlash(p)))})
}

// handleNotesMeta returns the side-pane data of a note: backlinks, outgoing links, outline, tags.
func (s *Server) handleNotesMeta(w http.ResponseWriter, r *http.Request) {
	v, ok := s.notesQueryVault(w, r)
	if !ok {
		return
	}
	p, content, err := noteRead(v, r.URL.Query().Get("path"))
	if err != nil {
		notesErr(w, http.StatusNotFound, err)
		return
	}
	files, _, err := vaultWalk(v)
	if err != nil {
		notesErr(w, http.StatusBadGateway, err)
		return
	}
	ix := newNoteIndex(files)
	lines, kinds := splitNote(content)
	tags := []map[string]string{}
	for _, t := range noteTags(lines, kinds) {
		tags = append(tags, map[string]string{"tag": t})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"backlinks": noteBacklinks(v, files, ix, p),
		"links":     noteOutgoing(lines, kinds, ix, p),
		"outline":   noteOutline(lines, kinds),
		"tags":      tags,
	})
}

func (s *Server) handleNotesRaw(w http.ResponseWriter, r *http.Request) {
	v, ok := s.notesQueryVault(w, r)
	if !ok {
		return
	}
	_, abs, err := notePath(v, r.URL.Query().Get("path"), false)
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		notesErr(w, http.StatusNotFound, err)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		notesErr(w, http.StatusNotFound, fmt.Errorf("not a file"))
		return
	}
	// Vault attachments are user content: never let an .html/.svg run script in Pantau's origin.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

func (s *Server) handleNotesFolder(w http.ResponseWriter, r *http.Request) {
	req, v, ok := s.notesBody(w, r)
	if !ok {
		return
	}
	p, abs, err := notePath(v, req.Path, false)
	if err == nil {
		err = os.MkdirAll(abs, 0o755)
	}
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": p})
}

// handleNotesMove renames or moves a note or a folder and updates the links that point at it.
func (s *Server) handleNotesMove(w http.ResponseWriter, r *http.Request) {
	req, v, ok := s.notesBody(w, r)
	if !ok {
		return
	}
	from, fromAbs, err := notePath(v, req.Path, false)
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
		return
	}
	to, toAbs, err := notePath(v, req.To, false)
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
		return
	}
	fi, err := os.Stat(fromAbs)
	if err != nil {
		notesErr(w, http.StatusNotFound, fmt.Errorf("%q not found", from))
		return
	}
	if _, err := os.Stat(toAbs); err == nil {
		notesErr(w, http.StatusConflict, fmt.Errorf("%q already exists", to))
		return
	}
	if fi.IsDir() && strings.HasPrefix(to+"/", from+"/") {
		notesErr(w, http.StatusBadRequest, fmt.Errorf("cannot move a folder into itself"))
		return
	}
	if err := noteMove(v, from, fromAbs, to, toAbs); err != nil {
		notesErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": to})
}

// handleNotesDelete never destroys data: the note or folder moves into the vault's .trash folder.
func (s *Server) handleNotesDelete(w http.ResponseWriter, r *http.Request) {
	req, v, ok := s.notesBody(w, r)
	if !ok {
		return
	}
	p, abs, err := notePath(v, req.Path, false)
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
		return
	}
	fi, err := os.Stat(abs)
	if err != nil {
		notesErr(w, http.StatusNotFound, fmt.Errorf("%q not found", p))
		return
	}
	if err := noteTrash(v, abs, fi.IsDir()); err != nil {
		notesErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": p})
}

func (s *Server) handleNotesSearch(w http.ResponseWriter, r *http.Request) {
	v, ok := s.notesQueryVault(w, r)
	if !ok {
		return
	}
	hits, err := noteSearch(v, r.URL.Query().Get("q"), "", 100)
	if err != nil {
		notesErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, hits)
}

// handleNotesDaily returns today's daily note (YYYY-MM-DD.md in the vault root, server local
// date), creating the file when it does not exist yet.
func (s *Server) handleNotesDaily(w http.ResponseWriter, r *http.Request) {
	_, v, ok := s.notesBody(w, r)
	if !ok {
		return
	}
	p := time.Now().Format("2006-01-02") + ".md"
	if _, err := noteWrite(v, p, "", "create"); err != nil && !strings.Contains(err.Error(), "already exists") {
		notesErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": p})
}

const notesImportMax = 200 << 20

// handleNotesImport copies uploaded files into a vault folder. Each file part has a matching
// "paths" field holding its relative path (multipart drops directories from file names), so a
// dropped folder keeps its structure. A .zip (e.g. an exported vault) is extracted in place.
// Existing files are never overwritten.
func (s *Server) handleNotesImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		notesErr(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, notesImportMax)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		notesErr(w, http.StatusBadRequest, fmt.Errorf("upload too large or invalid: %v", err))
		return
	}
	defer r.MultipartForm.RemoveAll()
	v, err := s.notesVault(r.FormValue("vault"))
	if err != nil {
		notesErr(w, http.StatusBadRequest, err)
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
		// Skip hidden paths (an imported vault's app config, .trash, .git) and macOS forks.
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
						put(path.Join(base, zf.Name), io.LimitReader(rc, notesImportMax))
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
