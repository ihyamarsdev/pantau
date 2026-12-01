package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAgentRepoForgeTools(t *testing.T) {
	t.Parallel()
	fg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/infra/issues":
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"number": 12, "title": "Disk full", "body": "password=supersecret", "state": "open", "user": map[string]string{"login": "ops"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/infra/issues":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"number": 13, "title": "Agent issue", "state": "open"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/infra/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"number": 5, "title": "Fix disk", "state": "open", "head": map[string]string{"ref": "fix/disk"}, "base": map[string]string{"ref": "main"}},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/repos/acme/infra/pulls/5/merge":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"merged": true, "sha": "deadbeef"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fg.Close()

	srv, call, _ := newReposServer(t)
	srv.forgeAPIBase = fg.URL
	_ = srv.db.SetSetting("agent_enabled", "1")
	_ = srv.db.SetSetting("agent_approval", "auto")

	code, repo := cloneRepo(t, call, map[string]interface{}{"url": "https://github.com/acme/infra.git", "auth": "token", "token": "ghp_tok"})
	if code != http.StatusCreated {
		t.Fatalf("clone: %d %v", code, repo)
	}
	id := itoa(int64(repo["id"].(float64)))
	r := `{"repo_id":` + id

	// Read-only issue list + secret redaction
	out, isErr := callTool(t, srv, "repo_issue_list", r+`}`)
	if isErr || !strings.Contains(out, "Disk full") || strings.Contains(out, "supersecret") {
		t.Fatalf("repo_issue_list: isErr=%v out=%s", isErr, out)
	}

	// gateRoutine passes in auto mode
	out, isErr = callTool(t, srv, "repo_issue_create", r+`,"title":"Agent issue","body":"created by agent"}`)
	if isErr || !strings.Contains(out, "Agent issue") {
		t.Fatalf("repo_issue_create: isErr=%v out=%s", isErr, out)
	}

	// Read-only PR list
	out, isErr = callTool(t, srv, "repo_pr_list", r+`}`)
	if isErr || !strings.Contains(out, "Fix disk") {
		t.Fatalf("repo_pr_list: isErr=%v out=%s", isErr, out)
	}

	// repo_pr_merge is gateHigh: must wait for operator approval even in auto mode
	done := make(chan string, 1)
	go func() { o, _ := callTool(t, srv, "repo_pr_merge", r+`,"number":5,"method":"squash"}`); done <- o }()
	var ap *agentApproval
	for ap == nil {
		srv.agent.mu.Lock()
		for _, p := range srv.agent.pending {
			ap = p
		}
		srv.agent.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	if ap.Tool != "repo_pr_merge" || ap.Gate != gateHigh || !strings.Contains(ap.Summary, "#5") {
		t.Fatalf("unexpected approval card: %+v", ap)
	}
	ap.done <- true
	if out := <-done; !strings.Contains(out, "deadbeef") {
		t.Fatalf("repo_pr_merge: %s", out)
	}
}
