package web

import (
	"fmt"
	"net/http"
	"strings"
)

// Notes tools give the agent the operator's Obsidian vault as a knowledge base: search it, read a
// note with its links and backlinks, list a folder, and write runbooks or findings back. Writes
// that change an existing note wait for approval; creating a new note does not.

func init() { agentTools = append(agentTools, notesTools...) }

var pVault = map[string]interface{}{"type": "string", "description": "Obsidian vault name; default the first vault"}

var notesTools = []agentTool{
	{Name: "notes_search", Description: "Search the operator's Obsidian notes (runbooks, incident notes, docs) with Obsidian's own search: plain words, \"exact phrase\", tag:#name, path:folder, file:name. Returns matching notes with the matching lines. Check notes before asking the operator something they may have written down.",
		InputSchema: schema([]string{"query"}, map[string]interface{}{"query": map[string]interface{}{"type": "string"}, "folder": map[string]interface{}{"type": "string", "description": "limit to this vault folder"}, "vault": pVault}), run: toolNotesSearch},
	{Name: "notes_read", Description: "Read one Obsidian note (vault-relative path, e.g. runbooks/nginx.md) with its outgoing links and backlinks so you can follow [[wikilinks]].",
		InputSchema: schema([]string{"path"}, map[string]interface{}{"path": map[string]interface{}{"type": "string"}, "vault": pVault}), run: toolNotesRead},
	{Name: "notes_list", Description: "List the notes and subfolders of an Obsidian vault folder (empty folder = vault root).",
		InputSchema: schema(nil, map[string]interface{}{"folder": map[string]interface{}{"type": "string"}, "vault": pVault}), run: toolNotesList},
	{Name: "notes_write", Description: "Write an Obsidian note in Markdown (use [[wikilinks]], #tags and YAML frontmatter like Obsidian). mode create (default; fails if it exists), append (adds to the end) or overwrite (replaces the whole note). append and overwrite of an existing note may wait for operator approval. Folders are created as needed; .md is added when missing.", gate: 1,
		InputSchema: schema([]string{"path", "content"}, map[string]interface{}{"path": map[string]interface{}{"type": "string"}, "content": map[string]interface{}{"type": "string"}, "mode": map[string]interface{}{"type": "string", "enum": []string{"create", "append", "overwrite"}}, "vault": pVault}), run: toolNotesWrite},
}

func toolNotesSearch(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	v, err := obsidianResolveVault(r.Context(), argStr(args, "vault"))
	if err != nil {
		return "", err
	}
	q := strings.TrimSpace(argStr(args, "query"))
	if q == "" {
		return "", fmt.Errorf("query is required")
	}
	hits, err := obsidianSearch(r, v.Name, q, strings.Trim(argStr(args, "folder"), "/"), 20)
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "no notes match " + q, nil
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "## %s\n", h.File)
		for i, m := range h.Matches {
			if i == 5 {
				fmt.Fprintf(&b, "  … %d more\n", len(h.Matches)-5)
				break
			}
			fmt.Fprintf(&b, "  %d: %s\n", m.Line, clipRunes(m.Text, 300))
		}
	}
	return b.String(), nil
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func toolNotesRead(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	v, err := obsidianResolveVault(r.Context(), argStr(args, "vault"))
	if err != nil {
		return "", err
	}
	p, content, err := noteRead(v, argStr(args, "path"))
	if err != nil {
		return "", err
	}
	const max = 40 << 10
	if len(content) > max {
		content = content[:max] + "\n… (truncated)"
	}
	var links, back []string
	links, _ = obsidianLines(r.Context(), v.Name, "links", "path="+p)
	back, _ = obsidianLines(r.Context(), v.Name, "backlinks", "path="+p)
	var b strings.Builder
	fmt.Fprintf(&b, "# %s (vault %s)\n\n%s\n\n", p, v.Name, content)
	fmt.Fprintf(&b, "outgoing links: %s\nbacklinks: %s\n", joinOrNone(links), joinOrNone(back))
	return b.String(), nil
}

func joinOrNone(l []string) string {
	if len(l) == 0 || (len(l) == 1 && strings.HasPrefix(l[0], "No ")) {
		return "none"
	}
	return strings.Join(l, ", ")
}

func toolNotesList(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	v, err := obsidianResolveVault(r.Context(), argStr(args, "vault"))
	if err != nil {
		return "", err
	}
	folder := strings.Trim(argStr(args, "folder"), "/")
	fargs, dargs := []string{"files"}, []string{"folders"}
	if folder != "" {
		fargs = append(fargs, "folder="+folder)
		dargs = append(dargs, "folder="+folder)
	}
	files, err := obsidianLines(r.Context(), v.Name, fargs...)
	if err != nil {
		return "", err
	}
	folders, _ := obsidianLines(r.Context(), v.Name, dargs...)
	prefix := ""
	if folder != "" {
		prefix = folder + "/"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "vault %s, folder /%s\n", v.Name, folder)
	n := 0
	for _, d := range folders { // direct children only
		if rest := strings.TrimPrefix(d, prefix); d != "/" && d != folder && strings.HasPrefix(d, prefix) && !strings.Contains(rest, "/") {
			fmt.Fprintf(&b, "%s/\n", d)
		}
	}
	for _, f := range files {
		if rest := strings.TrimPrefix(f, prefix); strings.HasPrefix(f, prefix) && !strings.Contains(rest, "/") {
			if n++; n > 300 {
				b.WriteString("… more files; list a subfolder\n")
				break
			}
			b.WriteString(f + "\n")
		}
	}
	return b.String(), nil
}

func toolNotesWrite(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	v, err := obsidianResolveVault(r.Context(), argStr(args, "vault"))
	if err != nil {
		return "", err
	}
	mode := argStr(args, "mode")
	if mode == "" {
		mode = "create"
	}
	if mode != "create" && mode != "append" && mode != "overwrite" {
		return "", fmt.Errorf("mode must be create, append or overwrite")
	}
	content := argStr(args, "content")
	p, _, err := notePath(v, noteMDPath(argStr(args, "path")), false)
	if err != nil {
		return "", err
	}
	if mode != "create" {
		if _, _, err := noteRead(v, p); err == nil {
			summary := fmt.Sprintf("%s note %s in vault %s (%d bytes):\n%s", mode, p, v.Name, len(content), clipRunes(content, 1500))
			if err := s.agentGateAs(r, 0, "notes", "notes_write", summary, 1); err != nil {
				return "", err
			}
		}
	}
	if _, err := noteWrite(v, p, content, mode); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %s (%s, %d bytes) in vault %s", p, mode, len(content), v.Name), nil
}
