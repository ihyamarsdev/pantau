package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseForgeTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		url      string
		hint     string
		provider string
		apiBase  string
		path     string
		wantErr  bool
	}{
		{"https://github.com/acme/infra.git", "", "github", "https://api.github.com", "acme/infra", false},
		{"git@github.com:acme/infra.git", "", "github", "https://api.github.com", "acme/infra", false},
		{"https://gitlab.com/group/sub/repo.git", "", "gitlab", "https://gitlab.com/api/v4", "group/sub/repo", false},
		{"ssh://git@gitlab.example.com:2222/ops/k8s.git", "", "gitlab", "https://gitlab.example.com/api/v4", "ops/k8s", false},
		{"https://codeberg.org/team/app", "", "gitea", "https://codeberg.org/api/v1", "team/app", false},
		{"https://git.internal.local/team/app.git", "gitea", "gitea", "https://git.internal.local/api/v1", "team/app", false},
		{"https://git.internal.local/team/app.git", "", "", "", "", true},
	}
	for _, tc := range cases {
		got, err := parseForgeTarget(tc.url, tc.hint)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseForgeTarget(%q, %q) expected error, got %+v", tc.url, tc.hint, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseForgeTarget(%q, %q) unexpected error: %v", tc.url, tc.hint, err)
			continue
		}
		if got.Provider != tc.provider || got.APIBase != tc.apiBase || got.Path != tc.path {
			t.Errorf("parseForgeTarget(%q, %q) = %+v, want provider=%s api=%s path=%s", tc.url, tc.hint, got, tc.provider, tc.apiBase, tc.path)
		}
	}
}

func TestRepoForgeGitHubHandlers(t *testing.T) {
	t.Parallel()
	var lastAuth, lastMethod, lastPath string
	fg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		lastMethod = r.Method
		lastPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/infra/issues":
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"number": 1, "title": "Fix nginx", "body": "502 on edge", "state": "open", "user": map[string]string{"login": "alice"}, "comments": 2},
				{"number": 2, "title": "PR disguised as issue", "state": "open", "pull_request": map[string]string{"url": "x"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/infra/issues":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"number": 3, "title": "New bug", "state": "open", "user": map[string]string{"login": "bot"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/infra/issues/1":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"number": 1, "title": "Fix nginx", "state": "open", "user": map[string]string{"login": "alice"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/infra/issues/1/comments":
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{{"id": 10, "body": "checking", "user": map[string]string{"login": "bob"}}})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/infra/issues/1":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"number": 1, "title": "Fix nginx", "state": "closed"})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/infra/issues/1/comments":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": 11, "body": "done", "user": map[string]string{"login": "bot"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/infra/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"number": 7, "title": "Upgrade k3s", "state": "open", "head": map[string]string{"ref": "feat/k3s"}, "base": map[string]string{"ref": "main"}, "user": map[string]string{"login": "alice"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/infra/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"number": 7, "title": "Upgrade k3s", "state": "open", "head": map[string]string{"ref": "feat/k3s"}, "base": map[string]string{"ref": "main"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/infra/issues/7/comments":
			_ = json.NewEncoder(w).Encode([]interface{}{})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/infra/pulls/7/files":
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{{"filename": "k3s.yml", "status": "modified", "additions": 3, "deletions": 1, "patch": "+version: 1.30"}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/infra/pulls":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"number": 8, "title": "Add swap", "state": "open", "head": map[string]string{"ref": "feat/swap"}, "base": map[string]string{"ref": "main"}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/infra/pulls/7/reviews":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": 99, "state": "APPROVED"})
		case r.Method == http.MethodPut && r.URL.Path == "/repos/acme/infra/pulls/7/merge":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"merged": true, "sha": "abc123"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fg.Close()

	srv, call, _ := newReposServer(t)
	srv.forgeAPIBase = fg.URL

	code, repo := cloneRepo(t, call, map[string]interface{}{"url": "https://github.com/acme/infra.git", "auth": "token", "token": "ghp_secret123"})
	if code != http.StatusCreated {
		t.Fatalf("clone: %d %v", code, repo)
	}
	base := fmt.Sprintf("/api/repos/%d", int64(repo["id"].(float64)))

	// List issues filters out pull_request items
	code, m := call(http.MethodGet, base+"/issues?state=open", nil)
	if code != http.StatusOK || m["provider"] != "github" {
		t.Fatalf("list issues: %d %v", code, m)
	}
	if items := m["issues"].([]interface{}); len(items) != 1 {
		t.Fatalf("expected 1 issue (PR filtered), got %d", len(items))
	}
	if lastAuth != "Bearer ghp_secret123" {
		t.Fatalf("auth header: %q", lastAuth)
	}

	// Get issue + comments
	code, m = call(http.MethodGet, base+"/issues/1", nil)
	if code != http.StatusOK || len(m["comments"].([]interface{})) != 1 {
		t.Fatalf("get issue: %d %v", code, m)
	}

	// Create issue, comment, close
	code, m = call(http.MethodPost, base+"/issues", map[string]interface{}{"title": "New bug", "body": "details"})
	if code != http.StatusCreated {
		t.Fatalf("create issue: %d %v", code, m)
	}
	code, _ = call(http.MethodPost, base+"/issues/1/comments", map[string]string{"body": "done"})
	if code != http.StatusCreated {
		t.Fatalf("comment issue: %d", code)
	}
	code, m = call(http.MethodPatch, base+"/issues/1", map[string]string{"state": "closed"})
	if code != http.StatusOK || m["issue"].(map[string]interface{})["state"] != "closed" {
		t.Fatalf("close issue: %d %v", code, m)
	}

	// List, get, create, review, merge PR
	code, m = call(http.MethodGet, base+"/pulls?state=open", nil)
	if code != http.StatusOK || len(m["pull_requests"].([]interface{})) != 1 {
		t.Fatalf("list prs: %d %v", code, m)
	}
	code, m = call(http.MethodGet, base+"/pulls/7", nil)
	if code != http.StatusOK || len(m["files"].([]interface{})) != 1 {
		t.Fatalf("get pr: %d %v", code, m)
	}
	code, _ = call(http.MethodPost, base+"/pulls", map[string]interface{}{"title": "Add swap", "head": "feat/swap", "base": "main"})
	if code != http.StatusCreated {
		t.Fatalf("create pr: %d", code)
	}
	code, _ = call(http.MethodPost, base+"/pulls/7/review", map[string]string{"event": "APPROVE", "body": "LGTM"})
	if code != http.StatusOK {
		t.Fatalf("review pr: %d", code)
	}
	code, m = call(http.MethodPost, base+"/pulls/7/merge", map[string]string{"method": "squash"})
	if code != http.StatusOK || lastMethod != http.MethodPut || !strings.HasSuffix(lastPath, "/pulls/7/merge") {
		t.Fatalf("merge pr: %d %v (%s %s)", code, m, lastMethod, lastPath)
	}
}

func TestRepoForgeGitLabAndGitea(t *testing.T) {
	t.Parallel()
	var gotHeader string
	fg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("PRIVATE-TOKEN") != "" {
			gotHeader = "gitlab:" + r.Header.Get("PRIVATE-TOKEN")
		} else if r.Header.Get("Authorization") != "" {
			gotHeader = "gitea:" + r.Header.Get("Authorization")
		}
		switch {
		case r.URL.Path == "/projects/group/infra/issues" || r.URL.EscapedPath() == "/projects/group%2Finfra/issues":
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"iid": 4, "title": "GitLab issue", "state": "opened", "author": map[string]string{"username": "gluser"}},
			})
		case r.URL.Path == "/repos/team/app/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"number": 2, "title": "Gitea PR", "state": "open", "head": map[string]string{"ref": "dev"}, "base": map[string]string{"ref": "main"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fg.Close()

	srv, call, _ := newReposServer(t)
	srv.forgeAPIBase = fg.URL

	code, glRepo := cloneRepo(t, call, map[string]interface{}{"url": "https://gitlab.com/group/infra.git", "auth": "token", "token": "glpat-xyz"})
	if code != http.StatusCreated {
		t.Fatalf("clone gl: %d %v", code, glRepo)
	}
	code, m := call(http.MethodGet, fmt.Sprintf("/api/repos/%d/issues", int64(glRepo["id"].(float64))), nil)
	if code != http.StatusOK || m["provider"] != "gitlab" || gotHeader != "gitlab:glpat-xyz" {
		t.Fatalf("gitlab issues: %d %v header=%q", code, m, gotHeader)
	}

	code, gtRepo := cloneRepo(t, call, map[string]interface{}{"url": "https://codeberg.org/team/app.git", "auth": "token", "token": "gt_tok"})
	if code != http.StatusCreated {
		t.Fatalf("clone gt: %d %v", code, gtRepo)
	}
	code, m = call(http.MethodGet, fmt.Sprintf("/api/repos/%d/pulls", int64(gtRepo["id"].(float64))), nil)
	if code != http.StatusOK || m["provider"] != "gitea" || gotHeader != "gitea:token gt_tok" {
		t.Fatalf("gitea pulls: %d %v header=%q", code, m, gotHeader)
	}
}
