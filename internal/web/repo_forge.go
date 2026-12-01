package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"pantau/internal/store"
)

const (
	repoForgeTimeout   = 20 * time.Second
	repoForgeBodyLimit = 4 << 20 // 4 MiB max response from remote forge API
)

// ForgeTarget describes the remote Git forge (GitHub, GitLab, Gitea) derived from a repository URL.
type ForgeTarget struct {
	Provider string // "github" | "gitlab" | "gitea"
	APIBase  string // e.g. "https://api.github.com", "https://gitlab.com/api/v4", "https://gitea.example.com/api/v1"
	Owner    string // owner or top-level namespace
	Repo     string // repository name
	Path     string // full project path (owner/repo or group/subgroup/repo)
}

type ForgeIssue struct {
	Number        int      `json:"number"`
	Title         string   `json:"title"`
	Body          string   `json:"body"`
	State         string   `json:"state"` // "open" | "closed"
	Author        string   `json:"author"`
	Labels        []string `json:"labels"`
	CommentsCount int      `json:"comments_count"`
	URL           string   `json:"url"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
}

type ForgePullRequest struct {
	Number        int      `json:"number"`
	Title         string   `json:"title"`
	Body          string   `json:"body"`
	State         string   `json:"state"` // "open" | "closed" | "merged"
	Draft         bool     `json:"draft"`
	Author        string   `json:"author"`
	HeadBranch    string   `json:"head_branch"`
	BaseBranch    string   `json:"base_branch"`
	Mergeable     *bool    `json:"mergeable,omitempty"`
	Merged        bool     `json:"merged"`
	Labels        []string `json:"labels"`
	CommentsCount int      `json:"comments_count"`
	URL           string   `json:"url"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
}

type ForgeComment struct {
	ID        int64  `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type ForgePRFile struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch,omitempty"`
}

type ForgeError struct {
	Status  int
	Message string
}

func (e *ForgeError) Error() string { return e.Message }

// parseForgeTarget extracts the forge provider, API base URL, and project path from a Git remote URL.
func parseForgeTarget(rawURL, forgeHint string) (*ForgeTarget, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return nil, errors.New("repository URL is empty")
	}

	var host, repoPath string
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "ssh://") {
		parsed, err := url.Parse(u)
		if err != nil {
			return nil, fmt.Errorf("invalid repository URL: %w", err)
		}
		host = strings.ToLower(parsed.Hostname())
		repoPath = strings.Trim(parsed.Path, "/")
	} else if idx := strings.Index(u, ":"); idx > 0 && !strings.Contains(u[:idx], "/") {
		// SCP-like SSH syntax: git@github.com:owner/repo.git
		left := u[:idx]
		if at := strings.LastIndex(left, "@"); at >= 0 {
			host = strings.ToLower(left[at+1:])
		} else {
			host = strings.ToLower(left)
		}
		repoPath = strings.Trim(u[idx+1:], "/")
	} else {
		return nil, errors.New("unsupported repository URL format for remote forge integration")
	}

	repoPath = strings.TrimSuffix(repoPath, ".git")
	parts := strings.Split(repoPath, "/")
	if host == "" || len(parts) < 2 || parts[0] == "" || parts[len(parts)-1] == "" {
		return nil, errors.New("repository URL must include host and owner/repo path")
	}

	provider := strings.ToLower(strings.TrimSpace(forgeHint))
	if provider == "" {
		switch {
		case host == "github.com" || strings.HasSuffix(host, ".github.com") || strings.Contains(host, "github"):
			provider = "github"
		case host == "gitlab.com" || strings.Contains(host, "gitlab"):
			provider = "gitlab"
		case host == "codeberg.org" || strings.Contains(host, "gitea") || strings.Contains(host, "forgejo"):
			provider = "gitea"
		default:
			return nil, fmt.Errorf("cannot auto-detect forge provider from host %q; specify forge=github|gitlab|gitea", host)
		}
	}

	var apiBase string
	switch provider {
	case "github":
		if host == "github.com" {
			apiBase = "https://api.github.com"
		} else {
			apiBase = "https://" + host + "/api/v3"
		}
	case "gitlab":
		apiBase = "https://" + host + "/api/v4"
	case "gitea":
		apiBase = "https://" + host + "/api/v1"
	default:
		return nil, fmt.Errorf("unsupported forge provider %q (supported: github, gitlab, gitea)", provider)
	}

	return &ForgeTarget{
		Provider: provider,
		APIBase:  apiBase,
		Owner:    parts[0],
		Repo:     parts[len(parts)-1],
		Path:     strings.Join(parts, "/"),
	}, nil
}

type forgeClient struct {
	target *ForgeTarget
	token  string
	http   *http.Client
}

func newForgeClient(repo *store.GitRepo, forgeHint, overrideAPIBase, fallbackToken string) (*forgeClient, error) {
	target, err := parseForgeTarget(repo.URL, forgeHint)
	if err != nil {
		return nil, err
	}
	if overrideAPIBase != "" {
		target.APIBase = strings.TrimRight(overrideAPIBase, "/")
	}
	var token string
	if repo.Auth == "token" {
		token = strings.TrimSpace(repo.Token)
	}
	if token == "" && target.Provider == "github" {
		token = strings.TrimSpace(fallbackToken)
	}
	return &forgeClient{
		target: target,
		token:  token,
		http:   &http.Client{Timeout: repoForgeTimeout},
	}, nil
}

func (c *forgeClient) requireToken() error {
	if c.token == "" {
		return &ForgeError{
			Status:  http.StatusBadRequest,
			Message: "an access token is required for remote write operations: for GitHub connect it in Settings (GitHub OAuth), otherwise set an HTTPS token in repository Credentials",
		}
	}
	return nil
}

func (c *forgeClient) doJSON(ctx context.Context, method, path string, reqBody, out interface{}) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.target.APIBase+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Pantau")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	switch c.target.Provider {
	case "github":
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
	case "gitlab":
		req.Header.Set("Accept", "application/json")
		if c.token != "" {
			req.Header.Set("PRIVATE-TOKEN", c.token)
		}
	case "gitea":
		req.Header.Set("Accept", "application/json")
		if c.token != "" {
			req.Header.Set("Authorization", "token "+c.token)
		}
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return &ForgeError{Status: http.StatusBadGateway, Message: fmt.Sprintf("remote forge request failed: %v", err)}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, repoForgeBodyLimit))
	if err != nil {
		return &ForgeError{Status: http.StatusBadGateway, Message: fmt.Sprintf("read forge response: %v", err)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractForgeErrMsg(raw, resp.Status)
		if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized) && c.token == "" {
			msg += " (no access token configured; private repositories require an HTTPS token in Repository Credentials or Settings)"
		}
		return &ForgeError{Status: resp.StatusCode, Message: fmt.Sprintf("%s API error (%d): %s", c.target.Provider, resp.StatusCode, msg)}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return &ForgeError{Status: http.StatusBadGateway, Message: fmt.Sprintf("decode forge response: %v", err)}
		}
	}
	return nil
}

func extractForgeErrMsg(raw []byte, fallback string) string {
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) == nil {
		if s, ok := m["message"].(string); ok && s != "" {
			return s
		}
		if s, ok := m["error"].(string); ok && s != "" {
			return s
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	if s != "" {
		return s
	}
	return fallback
}

func (c *forgeClient) ghBase() string {
	return fmt.Sprintf("/repos/%s/%s", url.PathEscape(c.target.Owner), url.PathEscape(c.target.Repo))
}

func (c *forgeClient) glProject() string {
	return "/projects/" + url.PathEscape(c.target.Path)
}

func normState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "closed":
		return "closed"
	case "all":
		return "all"
	default:
		return "open"
	}
}

// ---------- Issues ----------

func (c *forgeClient) ListIssues(ctx context.Context, state, query string) ([]ForgeIssue, error) {
	st := normState(state)
	q := strings.ToLower(strings.TrimSpace(query))

	switch c.target.Provider {
	case "github", "gitea":
		path := fmt.Sprintf("%s/issues?state=%s&per_page=30", c.ghBase(), url.QueryEscape(st))
		if c.target.Provider == "gitea" {
			path = fmt.Sprintf("%s/issues?type=issues&state=%s&limit=30", c.ghBase(), url.QueryEscape(st))
		}
		var raw []ghIssue
		if err := c.doJSON(ctx, http.MethodGet, path, nil, &raw); err != nil {
			return nil, err
		}
		out := make([]ForgeIssue, 0, len(raw))
		for _, it := range raw {
			if it.PullRequest != nil {
				continue // GitHub /issues includes PRs
			}
			fi := it.toForge()
			if q != "" && !strings.Contains(strings.ToLower(fi.Title), q) && !strings.Contains(strings.ToLower(fi.Body), q) {
				continue
			}
			out = append(out, fi)
		}
		return out, nil

	case "gitlab":
		glState := st
		if glState == "open" {
			glState = "opened"
		}
		path := fmt.Sprintf("%s/issues?state=%s&per_page=30", c.glProject(), url.QueryEscape(glState))
		if q != "" {
			path += "&search=" + url.QueryEscape(query)
		}
		var raw []glIssue
		if err := c.doJSON(ctx, http.MethodGet, path, nil, &raw); err != nil {
			return nil, err
		}
		out := make([]ForgeIssue, 0, len(raw))
		for _, it := range raw {
			out = append(out, it.toForge())
		}
		return out, nil
	}
	return nil, errors.New("unsupported provider")
}

func (c *forgeClient) GetIssue(ctx context.Context, number int) (*ForgeIssue, []ForgeComment, error) {
	switch c.target.Provider {
	case "github", "gitea":
		var raw ghIssue
		if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d", c.ghBase(), number), nil, &raw); err != nil {
			return nil, nil, err
		}
		var rawC []ghComment
		if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d/comments?per_page=50", c.ghBase(), number), nil, &rawC); err != nil {
			return nil, nil, err
		}
		fi := raw.toForge()
		comments := make([]ForgeComment, 0, len(rawC))
		for _, cm := range rawC {
			comments = append(comments, cm.toForge())
		}
		return &fi, comments, nil

	case "gitlab":
		var raw glIssue
		if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d", c.glProject(), number), nil, &raw); err != nil {
			return nil, nil, err
		}
		var rawC []glNote
		if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d/notes?per_page=50&sort=asc", c.glProject(), number), nil, &rawC); err != nil {
			return nil, nil, err
		}
		fi := raw.toForge()
		comments := make([]ForgeComment, 0, len(rawC))
		for _, cm := range rawC {
			if cm.System {
				continue
			}
			comments = append(comments, cm.toForge())
		}
		return &fi, comments, nil
	}
	return nil, nil, errors.New("unsupported provider")
}

func (c *forgeClient) CreateIssue(ctx context.Context, title, body string, labels []string) (*ForgeIssue, error) {
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	switch c.target.Provider {
	case "github", "gitea":
		payload := map[string]interface{}{"title": title, "body": body}
		if len(labels) > 0 && c.target.Provider == "github" {
			payload["labels"] = labels
		}
		var raw ghIssue
		if err := c.doJSON(ctx, http.MethodPost, c.ghBase()+"/issues", payload, &raw); err != nil {
			return nil, err
		}
		fi := raw.toForge()
		return &fi, nil

	case "gitlab":
		payload := map[string]interface{}{"title": title, "description": body}
		if len(labels) > 0 {
			payload["labels"] = strings.Join(labels, ",")
		}
		var raw glIssue
		if err := c.doJSON(ctx, http.MethodPost, c.glProject()+"/issues", payload, &raw); err != nil {
			return nil, err
		}
		fi := raw.toForge()
		return &fi, nil
	}
	return nil, errors.New("unsupported provider")
}

func (c *forgeClient) UpdateIssue(ctx context.Context, number int, title, body, state *string, labels []string) (*ForgeIssue, error) {
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	switch c.target.Provider {
	case "github", "gitea":
		payload := map[string]interface{}{}
		if title != nil {
			payload["title"] = *title
		}
		if body != nil {
			payload["body"] = *body
		}
		if state != nil {
			payload["state"] = *state
		}
		if labels != nil && c.target.Provider == "github" {
			payload["labels"] = labels
		}
		var raw ghIssue
		if err := c.doJSON(ctx, http.MethodPatch, fmt.Sprintf("%s/issues/%d", c.ghBase(), number), payload, &raw); err != nil {
			return nil, err
		}
		fi := raw.toForge()
		return &fi, nil

	case "gitlab":
		payload := map[string]interface{}{}
		if title != nil {
			payload["title"] = *title
		}
		if body != nil {
			payload["description"] = *body
		}
		if state != nil {
			if *state == "closed" {
				payload["state_event"] = "close"
			} else if *state == "open" {
				payload["state_event"] = "reopen"
			}
		}
		if labels != nil {
			payload["labels"] = strings.Join(labels, ",")
		}
		var raw glIssue
		if err := c.doJSON(ctx, http.MethodPut, fmt.Sprintf("%s/issues/%d", c.glProject(), number), payload, &raw); err != nil {
			return nil, err
		}
		fi := raw.toForge()
		return &fi, nil
	}
	return nil, errors.New("unsupported provider")
}

func (c *forgeClient) AddIssueComment(ctx context.Context, number int, body string) (*ForgeComment, error) {
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	switch c.target.Provider {
	case "github", "gitea":
		var raw ghComment
		if err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", c.ghBase(), number), map[string]string{"body": body}, &raw); err != nil {
			return nil, err
		}
		fc := raw.toForge()
		return &fc, nil

	case "gitlab":
		var raw glNote
		if err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/notes", c.glProject(), number), map[string]string{"body": body}, &raw); err != nil {
			return nil, err
		}
		fc := raw.toForge()
		return &fc, nil
	}
	return nil, errors.New("unsupported provider")
}

// ---------- Pull Requests ----------

func (c *forgeClient) ListPullRequests(ctx context.Context, state string) ([]ForgePullRequest, error) {
	st := normState(state)
	switch c.target.Provider {
	case "github", "gitea":
		path := fmt.Sprintf("%s/pulls?state=%s&per_page=30", c.ghBase(), url.QueryEscape(st))
		if c.target.Provider == "gitea" {
			path = fmt.Sprintf("%s/pulls?state=%s&limit=30", c.ghBase(), url.QueryEscape(st))
		}
		var raw []ghPR
		if err := c.doJSON(ctx, http.MethodGet, path, nil, &raw); err != nil {
			return nil, err
		}
		out := make([]ForgePullRequest, 0, len(raw))
		for _, pr := range raw {
			out = append(out, pr.toForge())
		}
		return out, nil

	case "gitlab":
		glState := st
		if glState == "open" {
			glState = "opened"
		}
		var raw []glMR
		if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/merge_requests?state=%s&per_page=30", c.glProject(), url.QueryEscape(glState)), nil, &raw); err != nil {
			return nil, err
		}
		out := make([]ForgePullRequest, 0, len(raw))
		for _, mr := range raw {
			out = append(out, mr.toForge())
		}
		return out, nil
	}
	return nil, errors.New("unsupported provider")
}

func (c *forgeClient) GetPullRequest(ctx context.Context, number int) (*ForgePullRequest, []ForgeComment, []ForgePRFile, error) {
	switch c.target.Provider {
	case "github", "gitea":
		var raw ghPR
		if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", c.ghBase(), number), nil, &raw); err != nil {
			return nil, nil, nil, err
		}
		var rawC []ghComment
		_ = c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d/comments?per_page=50", c.ghBase(), number), nil, &rawC)
		var rawF []ghPRFile
		_ = c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d/files?per_page=50", c.ghBase(), number), nil, &rawF)

		pr := raw.toForge()
		comments := make([]ForgeComment, 0, len(rawC))
		for _, cm := range rawC {
			comments = append(comments, cm.toForge())
		}
		files := make([]ForgePRFile, 0, len(rawF))
		for _, f := range rawF {
			files = append(files, ForgePRFile{
				Filename: f.Filename, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions, Patch: f.Patch,
			})
		}
		return &pr, comments, files, nil

	case "gitlab":
		var raw glMR
		if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/merge_requests/%d", c.glProject(), number), nil, &raw); err != nil {
			return nil, nil, nil, err
		}
		var rawC []glNote
		_ = c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/merge_requests/%d/notes?per_page=50&sort=asc", c.glProject(), number), nil, &rawC)
		var rawCh struct {
			Changes []glMRChange `json:"changes"`
		}
		_ = c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/merge_requests/%d/changes", c.glProject(), number), nil, &rawCh)

		pr := raw.toForge()
		comments := make([]ForgeComment, 0, len(rawC))
		for _, cm := range rawC {
			if cm.System {
				continue
			}
			comments = append(comments, cm.toForge())
		}
		files := make([]ForgePRFile, 0, len(rawCh.Changes))
		for _, ch := range rawCh.Changes {
			status := "modified"
			if ch.NewFile {
				status = "added"
			} else if ch.DeletedFile {
				status = "removed"
			} else if ch.RenamedFile {
				status = "renamed"
			}
			files = append(files, ForgePRFile{
				Filename: ch.NewPath, Status: status, Patch: ch.Diff,
			})
		}
		return &pr, comments, files, nil
	}
	return nil, nil, nil, errors.New("unsupported provider")
}

func (c *forgeClient) CreatePullRequest(ctx context.Context, title, body, head, base string, draft bool) (*ForgePullRequest, error) {
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	switch c.target.Provider {
	case "github", "gitea":
		payload := map[string]interface{}{"title": title, "body": body, "head": head, "base": base}
		if c.target.Provider == "github" && draft {
			payload["draft"] = true
		}
		var raw ghPR
		if err := c.doJSON(ctx, http.MethodPost, c.ghBase()+"/pulls", payload, &raw); err != nil {
			return nil, err
		}
		pr := raw.toForge()
		return &pr, nil

	case "gitlab":
		if draft && !strings.HasPrefix(strings.ToLower(title), "draft:") {
			title = "Draft: " + title
		}
		payload := map[string]interface{}{
			"title": title, "description": body, "source_branch": head, "target_branch": base,
		}
		var raw glMR
		if err := c.doJSON(ctx, http.MethodPost, c.glProject()+"/merge_requests", payload, &raw); err != nil {
			return nil, err
		}
		pr := raw.toForge()
		return &pr, nil
	}
	return nil, errors.New("unsupported provider")
}

func (c *forgeClient) UpdatePullRequest(ctx context.Context, number int, title, body, state *string) (*ForgePullRequest, error) {
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	switch c.target.Provider {
	case "github", "gitea":
		payload := map[string]interface{}{}
		if title != nil {
			payload["title"] = *title
		}
		if body != nil {
			payload["body"] = *body
		}
		if state != nil {
			payload["state"] = *state
		}
		var raw ghPR
		if err := c.doJSON(ctx, http.MethodPatch, fmt.Sprintf("%s/pulls/%d", c.ghBase(), number), payload, &raw); err != nil {
			return nil, err
		}
		pr := raw.toForge()
		return &pr, nil

	case "gitlab":
		payload := map[string]interface{}{}
		if title != nil {
			payload["title"] = *title
		}
		if body != nil {
			payload["description"] = *body
		}
		if state != nil {
			if *state == "closed" {
				payload["state_event"] = "close"
			} else if *state == "open" {
				payload["state_event"] = "reopen"
			}
		}
		var raw glMR
		if err := c.doJSON(ctx, http.MethodPut, fmt.Sprintf("%s/merge_requests/%d", c.glProject(), number), payload, &raw); err != nil {
			return nil, err
		}
		pr := raw.toForge()
		return &pr, nil
	}
	return nil, errors.New("unsupported provider")
}

func (c *forgeClient) AddPRComment(ctx context.Context, number int, body string) (*ForgeComment, error) {
	return c.AddIssueComment(ctx, number, body)
}

func (c *forgeClient) ReviewPullRequest(ctx context.Context, number int, event, body string) (map[string]interface{}, error) {
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	ev := strings.ToUpper(strings.TrimSpace(event))
	if ev != "APPROVE" && ev != "REQUEST_CHANGES" && ev != "COMMENT" {
		return nil, &ForgeError{Status: http.StatusBadRequest, Message: "review event must be APPROVE, REQUEST_CHANGES, or COMMENT"}
	}
	switch c.target.Provider {
	case "github":
		var out map[string]interface{}
		err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("%s/pulls/%d/reviews", c.ghBase(), number), map[string]string{
			"event": ev, "body": body,
		}, &out)
		return out, err

	case "gitea":
		giteaEv := ev
		if giteaEv == "APPROVE" {
			giteaEv = "APPROVED"
		}
		var out map[string]interface{}
		err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("%s/pulls/%d/reviews", c.ghBase(), number), map[string]string{
			"event": giteaEv, "body": body,
		}, &out)
		return out, err

	case "gitlab":
		if ev == "APPROVE" {
			if err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("%s/merge_requests/%d/approve", c.glProject(), number), map[string]interface{}{}, nil); err != nil {
				return nil, err
			}
		}
		if strings.TrimSpace(body) != "" {
			prefix := ""
			if ev == "REQUEST_CHANGES" {
				prefix = "[Changes Requested] "
			}
			if _, err := c.AddIssueComment(ctx, number, prefix+body); err != nil {
				return nil, err
			}
		}
		return map[string]interface{}{"status": ev}, nil
	}
	return nil, errors.New("unsupported provider")
}

func (c *forgeClient) MergePullRequest(ctx context.Context, number int, method, commitTitle string) (map[string]interface{}, error) {
	if err := c.requireToken(); err != nil {
		return nil, err
	}
	m := strings.ToLower(strings.TrimSpace(method))
	if m == "" {
		m = "merge"
	}
	if m != "merge" && m != "squash" && m != "rebase" {
		return nil, &ForgeError{Status: http.StatusBadRequest, Message: "merge method must be merge, squash, or rebase"}
	}
	switch c.target.Provider {
	case "github":
		payload := map[string]interface{}{"merge_method": m}
		if commitTitle != "" {
			payload["commit_title"] = commitTitle
		}
		var out map[string]interface{}
		err := c.doJSON(ctx, http.MethodPut, fmt.Sprintf("%s/pulls/%d/merge", c.ghBase(), number), payload, &out)
		return out, err

	case "gitea":
		payload := map[string]interface{}{"Do": m}
		if commitTitle != "" {
			payload["MergeTitleField"] = commitTitle
		}
		var out map[string]interface{}
		err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("%s/pulls/%d/merge", c.ghBase(), number), payload, &out)
		return out, err

	case "gitlab":
		payload := map[string]interface{}{"squash": m == "squash"}
		if commitTitle != "" {
			payload["merge_commit_message"] = commitTitle
		}
		var out map[string]interface{}
		err := c.doJSON(ctx, http.MethodPut, fmt.Sprintf("%s/merge_requests/%d/merge", c.glProject(), number), payload, &out)
		return out, err
	}
	return nil, errors.New("unsupported provider")
}

// ---------- Wire structs for GitHub / Gitea / GitLab ----------

type ghUser struct {
	Login string `json:"login"`
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghIssue struct {
	Number      int          `json:"number"`
	Title       string       `json:"title"`
	Body        string       `json:"body"`
	State       string       `json:"state"`
	User        ghUser       `json:"user"`
	Labels      []ghLabel    `json:"labels"`
	Comments    int          `json:"comments"`
	HTMLURL     string       `json:"html_url"`
	CreatedAt   string       `json:"created_at"`
	UpdatedAt   string       `json:"updated_at"`
	PullRequest *interface{} `json:"pull_request,omitempty"`
}

func (i ghIssue) toForge() ForgeIssue {
	labels := make([]string, 0, len(i.Labels))
	for _, l := range i.Labels {
		labels = append(labels, l.Name)
	}
	return ForgeIssue{
		Number: i.Number, Title: i.Title, Body: i.Body, State: i.State,
		Author: i.User.Login, Labels: labels, CommentsCount: i.Comments,
		URL: i.HTMLURL, CreatedAt: i.CreatedAt, UpdatedAt: i.UpdatedAt,
	}
}

type ghComment struct {
	ID        int64  `json:"id"`
	User      ghUser `json:"user"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

func (c ghComment) toForge() ForgeComment {
	return ForgeComment{ID: c.ID, Author: c.User.Login, Body: c.Body, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
}

type ghPRRef struct {
	Ref string `json:"ref"`
}

type ghPR struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	State     string    `json:"state"`
	Draft     bool      `json:"draft"`
	User      ghUser    `json:"user"`
	Head      ghPRRef   `json:"head"`
	Base      ghPRRef   `json:"base"`
	Mergeable *bool     `json:"mergeable"`
	Merged    bool      `json:"merged"`
	MergedAt  *string   `json:"merged_at"`
	Labels    []ghLabel `json:"labels"`
	Comments  int       `json:"comments"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt string    `json:"created_at"`
	UpdatedAt string    `json:"updated_at"`
}

func (p ghPR) toForge() ForgePullRequest {
	merged := p.Merged || (p.MergedAt != nil && *p.MergedAt != "")
	state := p.State
	if merged {
		state = "merged"
	}
	labels := make([]string, 0, len(p.Labels))
	for _, l := range p.Labels {
		labels = append(labels, l.Name)
	}
	return ForgePullRequest{
		Number: p.Number, Title: p.Title, Body: p.Body, State: state, Draft: p.Draft,
		Author: p.User.Login, HeadBranch: p.Head.Ref, BaseBranch: p.Base.Ref,
		Mergeable: p.Mergeable, Merged: merged, Labels: labels, CommentsCount: p.Comments,
		URL: p.HTMLURL, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
}

type ghPRFile struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch"`
}

type glUser struct {
	Username string `json:"username"`
}

type glIssue struct {
	IID       int      `json:"iid"`
	Title     string   `json:"title"`
	Desc      string   `json:"description"`
	State     string   `json:"state"`
	Author    glUser   `json:"author"`
	Labels    []string `json:"labels"`
	Notes     int      `json:"user_notes_count"`
	WebURL    string   `json:"web_url"`
	CreatedAt string   `json:"created_at"`
	UpdatedAt string   `json:"updated_at"`
}

func (i glIssue) toForge() ForgeIssue {
	st := i.State
	if st == "opened" {
		st = "open"
	}
	labels := i.Labels
	if labels == nil {
		labels = []string{}
	}
	return ForgeIssue{
		Number: i.IID, Title: i.Title, Body: i.Desc, State: st,
		Author: i.Author.Username, Labels: labels, CommentsCount: i.Notes,
		URL: i.WebURL, CreatedAt: i.CreatedAt, UpdatedAt: i.UpdatedAt,
	}
}

type glNote struct {
	ID        int64  `json:"id"`
	Author    glUser `json:"author"`
	Body      string `json:"body"`
	System    bool   `json:"system"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

func (n glNote) toForge() ForgeComment {
	return ForgeComment{ID: n.ID, Author: n.Author.Username, Body: n.Body, CreatedAt: n.CreatedAt, UpdatedAt: n.UpdatedAt}
}

type glMR struct {
	IID          int      `json:"iid"`
	Title        string   `json:"title"`
	Desc         string   `json:"description"`
	State        string   `json:"state"`
	Draft        bool     `json:"draft"`
	WorkInProg   bool     `json:"work_in_progress"`
	Author       glUser   `json:"author"`
	SourceBranch string   `json:"source_branch"`
	TargetBranch string   `json:"target_branch"`
	MergeStatus  string   `json:"merge_status"`
	Labels       []string `json:"labels"`
	Notes        int      `json:"user_notes_count"`
	WebURL       string   `json:"web_url"`
	CreatedAt    string   `json:"created_at"`
	UpdatedAt    string   `json:"updated_at"`
}

func (m glMR) toForge() ForgePullRequest {
	st := m.State
	if st == "opened" {
		st = "open"
	}
	merged := st == "merged"
	var mergeable *bool
	if m.MergeStatus == "can_be_merged" {
		t := true
		mergeable = &t
	} else if m.MergeStatus == "cannot_be_merged" {
		f := false
		mergeable = &f
	}
	labels := m.Labels
	if labels == nil {
		labels = []string{}
	}
	return ForgePullRequest{
		Number: m.IID, Title: m.Title, Body: m.Desc, State: st, Draft: m.Draft || m.WorkInProg,
		Author: m.Author.Username, HeadBranch: m.SourceBranch, BaseBranch: m.TargetBranch,
		Mergeable: mergeable, Merged: merged, Labels: labels, CommentsCount: m.Notes,
		URL: m.WebURL, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
	}
}

type glMRChange struct {
	NewPath     string `json:"new_path"`
	NewFile     bool   `json:"new_file"`
	DeletedFile bool   `json:"deleted_file"`
	RenamedFile bool   `json:"renamed_file"`
	Diff        string `json:"diff"`
}

func parsePositiveInt(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n > 0
}
