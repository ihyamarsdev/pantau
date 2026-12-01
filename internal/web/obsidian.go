package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Notes are an Obsidian vault driven by the official `obsidian` CLI (Obsidian 1.12+ with the CLI
// enabled and the desktop app running). The CLI owns everything Obsidian is good at: the file
// index, search, backlinks, outline, tags, link-updating moves and trash. Note bodies are written
// straight to the vault folder (the CLI's content= argument cannot carry arbitrary bytes) and
// Obsidian picks the change up through its file watcher.

var obsidianBin = "obsidian" // tests point this at a fake script

type obsidianVault struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// obsidianRun runs one CLI command. The CLI exits 0 even on failure and reports "Error: ..." on
// stdout, so that line is turned into an error. Stderr carries GTK noise and is dropped.
func obsidianRun(ctx context.Context, vault string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if vault != "" {
		args = append(args, "vault="+vault)
	}
	cmd := exec.CommandContext(ctx, obsidianBin, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("obsidian CLI not found: install Obsidian 1.12+ and enable Settings > General > Command line interface")
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("obsidian CLI timed out: is the Obsidian app running?")
		}
		return "", fmt.Errorf("obsidian %s: %v", args[0], err)
	}
	s := strings.TrimSpace(out.String())
	if strings.HasPrefix(s, "Error:") {
		return "", errors.New(strings.TrimSpace(strings.TrimPrefix(firstLine(s), "Error:")))
	}
	return s, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// obsidianJSON runs a format=json command. The CLI prints a plain sentence such as
// "No backlinks found." instead of [] when there is nothing, so non-JSON output means empty.
func obsidianJSON(ctx context.Context, vault string, dst interface{}, args ...string) error {
	out, err := obsidianRun(ctx, vault, args...)
	if err != nil {
		return err
	}
	if out == "" || (out[0] != '[' && out[0] != '{') {
		return nil
	}
	return json.Unmarshal([]byte(out), dst)
}

func obsidianLines(ctx context.Context, vault string, args ...string) ([]string, error) {
	out, err := obsidianRun(ctx, vault, args...)
	if err != nil {
		return nil, err
	}
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			lines = append(lines, l)
		}
	}
	return lines, sc.Err()
}

func obsidianVaults(ctx context.Context) ([]obsidianVault, error) {
	lines, err := obsidianLines(ctx, "", "vaults", "verbose")
	if err != nil {
		return nil, err
	}
	var vs []obsidianVault
	for _, l := range lines {
		if name, path, ok := strings.Cut(l, "\t"); ok && filepath.IsAbs(path) {
			vs = append(vs, obsidianVault{Name: name, Path: path})
		}
	}
	if len(vs) == 0 {
		return nil, fmt.Errorf("no Obsidian vault found: open or create one in the Obsidian app first")
	}
	return vs, nil
}

// obsidianResolveVault validates the name against the CLI's list: an unknown vault= makes the CLI
// silently act on the active vault instead. Empty picks the first vault.
func obsidianResolveVault(ctx context.Context, name string) (obsidianVault, error) {
	vs, err := obsidianVaults(ctx)
	if err != nil {
		return obsidianVault{}, err
	}
	if name == "" {
		return vs[0], nil
	}
	for _, v := range vs {
		if v.Name == name {
			return v, nil
		}
	}
	return obsidianVault{}, fmt.Errorf("unknown vault %q", name)
}

// notePath turns a vault-relative path from a client into a clean slash path and its absolute
// location inside the vault. It refuses escapes and Obsidian's own config/trash folders.
func notePath(v obsidianVault, rel string, allowRoot bool) (string, string, error) {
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
	first, _, _ := strings.Cut(clean, "/")
	if first == ".obsidian" || first == ".trash" || first == ".git" {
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

// noteMDPath adds .md when the name has no extension, like Obsidian's "New note".
func noteMDPath(p string) string {
	if filepath.Ext(p) == "" {
		return p + ".md"
	}
	return p
}

const noteMaxBytes = 8 << 20

func noteRead(v obsidianVault, rel string) (string, string, error) {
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
func noteWrite(v obsidianVault, rel, content, mode string) (string, error) {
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
