package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Agent tools for remote Git forge Issues and Pull Requests (GitHub, GitLab, Gitea) on cloned repositories.
// Calls the /api/repos/{id}/issues and /api/repos/{id}/pulls handlers in-process via loopJSON.

func init() { agentTools = append(agentTools, repoForgeTools...) }

var (
	pForgeHint = map[string]interface{}{"type": "string", "enum": []string{"github", "gitlab", "gitea"}, "description": "optional forge override when the hostname is custom"}
	pIssueNum  = map[string]interface{}{"type": "integer", "description": "Issue number (or IID on GitLab)"}
	pPRNum     = map[string]interface{}{"type": "integer", "description": "Pull Request number (or Merge Request IID on GitLab)"}
	pStateFilt = map[string]interface{}{"type": "string", "enum": []string{"open", "closed", "all"}, "description": "filter by state (default open)"}
)

var repoForgeTools = []agentTool{
	{Name: "repo_issue_list", Description: "List remote issues of a cloned repository (GitHub, GitLab, or Gitea).",
		InputSchema: schema([]string{"repo_id"}, map[string]interface{}{
			"repo_id": pRepo, "state": pStateFilt, "query": str, "forge": pForgeHint,
		}), run: toolRepoIssueList},
	{Name: "repo_issue_get", Description: "Get one remote issue's full details and comments.",
		InputSchema: schema([]string{"repo_id", "number"}, map[string]interface{}{
			"repo_id": pRepo, "number": pIssueNum, "forge": pForgeHint,
		}), run: toolRepoIssueGet},
	{Name: "repo_issue_create", Description: "Create a new remote issue on the repository's forge. Requires HTTPS token auth. May wait for operator approval.", gate: gateRoutine,
		InputSchema: schema([]string{"repo_id", "title"}, map[string]interface{}{
			"repo_id": pRepo, "title": str, "body": str,
			"labels": map[string]interface{}{"type": "array", "items": str}, "forge": pForgeHint,
		}), run: toolRepoIssueCreate},
	{Name: "repo_issue_update", Description: "Update a remote issue (title, body, labels, or state open/closed). Closing an issue always waits for operator approval.", gate: gateHigh,
		InputSchema: schema([]string{"repo_id", "number"}, map[string]interface{}{
			"repo_id": pRepo, "number": pIssueNum, "title": str, "body": str,
			"state":  map[string]interface{}{"type": "string", "enum": []string{"open", "closed"}},
			"labels": map[string]interface{}{"type": "array", "items": str}, "forge": pForgeHint,
		}), run: toolRepoIssueUpdate},
	{Name: "repo_issue_comment", Description: "Add a comment to a remote issue. May wait for operator approval.", gate: gateRoutine,
		InputSchema: schema([]string{"repo_id", "number", "body"}, map[string]interface{}{
			"repo_id": pRepo, "number": pIssueNum, "body": str, "forge": pForgeHint,
		}), run: toolRepoIssueComment},
	{Name: "repo_pr_list", Description: "List remote pull requests (or GitLab merge requests) of a cloned repository.",
		InputSchema: schema([]string{"repo_id"}, map[string]interface{}{
			"repo_id": pRepo, "state": pStateFilt, "forge": pForgeHint,
		}), run: toolRepoPRList},
	{Name: "repo_pr_get", Description: "Get one remote pull request's details, comments, and changed files/diffs.",
		InputSchema: schema([]string{"repo_id", "number"}, map[string]interface{}{
			"repo_id": pRepo, "number": pPRNum, "forge": pForgeHint,
		}), run: toolRepoPRGet},
	{Name: "repo_pr_create", Description: "Create a remote pull request (or GitLab merge request) from head branch into base branch. May wait for operator approval.", gate: gateRoutine,
		InputSchema: schema([]string{"repo_id", "title", "head", "base"}, map[string]interface{}{
			"repo_id": pRepo, "title": str, "body": str, "head": str, "base": str,
			"draft": map[string]interface{}{"type": "boolean"}, "forge": pForgeHint,
		}), run: toolRepoPRCreate},
	{Name: "repo_pr_update", Description: "Update a remote pull request (title, body, or state open/closed). Closing a PR always waits for operator approval.", gate: gateHigh,
		InputSchema: schema([]string{"repo_id", "number"}, map[string]interface{}{
			"repo_id": pRepo, "number": pPRNum, "title": str, "body": str,
			"state": map[string]interface{}{"type": "string", "enum": []string{"open", "closed"}}, "forge": pForgeHint,
		}), run: toolRepoPRUpdate},
	{Name: "repo_pr_comment", Description: "Add a comment to a remote pull request. May wait for operator approval.", gate: gateRoutine,
		InputSchema: schema([]string{"repo_id", "number", "body"}, map[string]interface{}{
			"repo_id": pRepo, "number": pPRNum, "body": str, "forge": pForgeHint,
		}), run: toolRepoPRComment},
	{Name: "repo_pr_review", Description: "Submit a review on a remote pull request (APPROVE, REQUEST_CHANGES, or COMMENT). May wait for operator approval.", gate: gateRoutine,
		InputSchema: schema([]string{"repo_id", "number", "event"}, map[string]interface{}{
			"repo_id": pRepo, "number": pPRNum,
			"event": map[string]interface{}{"type": "string", "enum": []string{"APPROVE", "REQUEST_CHANGES", "COMMENT"}},
			"body":  str, "forge": pForgeHint,
		}), run: toolRepoPRReview},
	{Name: "repo_pr_merge", Description: "Merge a remote pull request using merge, squash, or rebase. Always waits for operator approval.", gate: gateHigh,
		InputSchema: schema([]string{"repo_id", "number"}, map[string]interface{}{
			"repo_id": pRepo, "number": pPRNum,
			"method":       map[string]interface{}{"type": "string", "enum": []string{"merge", "squash", "rebase"}},
			"commit_title": str, "forge": pForgeHint,
		}), run: toolRepoPRMerge},
}

func forgeQuerySuffix(args map[string]interface{}, extra url.Values) string {
	if extra == nil {
		extra = url.Values{}
	}
	if f := argStr(args, "forge"); f != "" {
		extra.Set("forge", f)
	}
	enc := extra.Encode()
	if enc == "" {
		return ""
	}
	return "?" + enc
}

func toolRepoIssueList(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	_, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	q := url.Values{}
	if st := argStr(args, "state"); st != "" {
		q.Set("state", st)
	}
	if query := argStr(args, "query"); query != "" {
		q.Set("q", query)
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, base+"/issues"+forgeQuerySuffix(args, q), nil)
	if err != nil {
		return "", err
	}
	out, err := jsonText(pick(m, "provider", "path", "issues"))
	return redactSecrets(out), err
}

func toolRepoIssueGet(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	_, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	num := argInt(args, "number")
	if num < 1 {
		return "", fmt.Errorf("number (integer) is required")
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("%s/issues/%d%s", base, num, forgeQuerySuffix(args, nil)), nil)
	if err != nil {
		return "", err
	}
	out, err := jsonText(pick(m, "provider", "issue", "comments"))
	return redactSecrets(out), err
}

func toolRepoIssueCreate(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	repo, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	title := argStr(args, "title")
	if title == "" {
		return "", fmt.Errorf("title is required")
	}
	body := argStr(args, "body")
	labels := strSliceArg(args["labels"])
	summary := fmt.Sprintf("create issue in repository %s: %s", repoLabel(repo), title)
	if err := s.agentGateAs(r, 0, repoLabel(repo), "repo_issue_create", summary, gateRoutine); err != nil {
		return "", err
	}
	payload := map[string]interface{}{"title": title, "body": body}
	if len(labels) > 0 {
		payload["labels"] = labels
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, base+"/issues"+forgeQuerySuffix(args, nil), payload)
	if err != nil {
		return "", err
	}
	return jsonText(m["issue"])
}

func toolRepoIssueUpdate(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	repo, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	num := argInt(args, "number")
	if num < 1 {
		return "", fmt.Errorf("number (integer) is required")
	}
	payload := map[string]interface{}{}
	if _, ok := args["title"]; ok {
		payload["title"] = argStr(args, "title")
	}
	if _, ok := args["body"]; ok {
		payload["body"] = argStr(args, "body")
	}
	gate := gateRoutine
	actionDesc := fmt.Sprintf("update issue #%d in repository %s", num, repoLabel(repo))
	if st := argStr(args, "state"); st != "" {
		payload["state"] = st
		if st == "closed" {
			gate = gateHigh
			actionDesc = fmt.Sprintf("close issue #%d in repository %s", num, repoLabel(repo))
		} else if st == "open" {
			actionDesc = fmt.Sprintf("reopen issue #%d in repository %s", num, repoLabel(repo))
		}
	}
	if _, ok := args["labels"]; ok {
		payload["labels"] = strSliceArg(args["labels"])
	}
	if len(payload) == 0 {
		return "", fmt.Errorf("at least one field (title, body, state, labels) is required")
	}
	if err := s.agentGateAs(r, 0, repoLabel(repo), "repo_issue_update", actionDesc, gate); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPatch, fmt.Sprintf("%s/issues/%d%s", base, num, forgeQuerySuffix(args, nil)), payload)
	if err != nil {
		return "", err
	}
	return jsonText(m["issue"])
}

func toolRepoIssueComment(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	repo, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	num := argInt(args, "number")
	body := argStr(args, "body")
	if num < 1 || body == "" {
		return "", fmt.Errorf("number and body are required")
	}
	summary := fmt.Sprintf("comment on issue #%d in repository %s:\n%s", num, repoLabel(repo), body)
	if err := s.agentGateAs(r, 0, repoLabel(repo), "repo_issue_comment", summary, gateRoutine); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, fmt.Sprintf("%s/issues/%d/comments%s", base, num, forgeQuerySuffix(args, nil)), map[string]string{"body": body})
	if err != nil {
		return "", err
	}
	return jsonText(m["comment"])
}

func toolRepoPRList(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	_, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	q := url.Values{}
	if st := argStr(args, "state"); st != "" {
		q.Set("state", st)
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, base+"/pulls"+forgeQuerySuffix(args, q), nil)
	if err != nil {
		return "", err
	}
	out, err := jsonText(pick(m, "provider", "path", "pull_requests"))
	return redactSecrets(out), err
}

func toolRepoPRGet(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	_, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	num := argInt(args, "number")
	if num < 1 {
		return "", fmt.Errorf("number (integer) is required")
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("%s/pulls/%d%s", base, num, forgeQuerySuffix(args, nil)), nil)
	if err != nil {
		return "", err
	}
	out, err := jsonText(pick(m, "provider", "pull_request", "comments", "files"))
	return redactSecrets(out), err
}

func toolRepoPRCreate(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	repo, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	title := argStr(args, "title")
	head := argStr(args, "head")
	baseBranch := argStr(args, "base")
	if title == "" || head == "" || baseBranch == "" {
		return "", fmt.Errorf("title, head, and base are required")
	}
	body := argStr(args, "body")
	draft, _ := args["draft"].(bool)
	summary := fmt.Sprintf("create pull request in repository %s (%s -> %s): %s", repoLabel(repo), head, baseBranch, title)
	if err := s.agentGateAs(r, 0, repoLabel(repo), "repo_pr_create", summary, gateRoutine); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, base+"/pulls"+forgeQuerySuffix(args, nil), map[string]interface{}{
		"title": title, "body": body, "head": head, "base": baseBranch, "draft": draft,
	})
	if err != nil {
		return "", err
	}
	return jsonText(m["pull_request"])
}

func toolRepoPRUpdate(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	repo, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	num := argInt(args, "number")
	if num < 1 {
		return "", fmt.Errorf("number (integer) is required")
	}
	payload := map[string]interface{}{}
	if _, ok := args["title"]; ok {
		payload["title"] = argStr(args, "title")
	}
	if _, ok := args["body"]; ok {
		payload["body"] = argStr(args, "body")
	}
	gate := gateRoutine
	actionDesc := fmt.Sprintf("update pull request #%d in repository %s", num, repoLabel(repo))
	if st := argStr(args, "state"); st != "" {
		payload["state"] = st
		if st == "closed" {
			gate = gateHigh
			actionDesc = fmt.Sprintf("close pull request #%d in repository %s", num, repoLabel(repo))
		} else if st == "open" {
			actionDesc = fmt.Sprintf("reopen pull request #%d in repository %s", num, repoLabel(repo))
		}
	}
	if len(payload) == 0 {
		return "", fmt.Errorf("at least one field (title, body, state) is required")
	}
	if err := s.agentGateAs(r, 0, repoLabel(repo), "repo_pr_update", actionDesc, gate); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPatch, fmt.Sprintf("%s/pulls/%d%s", base, num, forgeQuerySuffix(args, nil)), payload)
	if err != nil {
		return "", err
	}
	return jsonText(m["pull_request"])
}

func toolRepoPRComment(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	repo, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	num := argInt(args, "number")
	body := argStr(args, "body")
	if num < 1 || body == "" {
		return "", fmt.Errorf("number and body are required")
	}
	summary := fmt.Sprintf("comment on pull request #%d in repository %s:\n%s", num, repoLabel(repo), body)
	if err := s.agentGateAs(r, 0, repoLabel(repo), "repo_pr_comment", summary, gateRoutine); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, fmt.Sprintf("%s/pulls/%d/comments%s", base, num, forgeQuerySuffix(args, nil)), map[string]string{"body": body})
	if err != nil {
		return "", err
	}
	return jsonText(m["comment"])
}

func toolRepoPRReview(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	repo, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	num := argInt(args, "number")
	ev := strings.ToUpper(argStr(args, "event"))
	body := argStr(args, "body")
	if num < 1 || ev == "" {
		return "", fmt.Errorf("number and event are required")
	}
	summary := fmt.Sprintf("review pull request #%d in repository %s (%s)", num, repoLabel(repo), ev)
	if body != "" {
		summary += ":\n" + body
	}
	if err := s.agentGateAs(r, 0, repoLabel(repo), "repo_pr_review", summary, gateRoutine); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, fmt.Sprintf("%s/pulls/%d/review%s", base, num, forgeQuerySuffix(args, nil)), map[string]string{
		"event": ev, "body": body,
	})
	if err != nil {
		return "", err
	}
	return jsonText(m["review"])
}

func toolRepoPRMerge(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	repo, base, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	num := argInt(args, "number")
	if num < 1 {
		return "", fmt.Errorf("number (integer) is required")
	}
	method := argStr(args, "method")
	if method == "" {
		method = "merge"
	}
	commitTitle := argStr(args, "commit_title")
	summary := fmt.Sprintf("merge pull request #%d in repository %s (method: %s)", num, repoLabel(repo), method)
	if err := s.agentGateAs(r, 0, repoLabel(repo), "repo_pr_merge", summary, gateHigh); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, fmt.Sprintf("%s/pulls/%d/merge%s", base, num, forgeQuerySuffix(args, nil)), map[string]string{
		"method": method, "commit_title": commitTitle,
	})
	if err != nil {
		return "", err
	}
	return jsonText(m["merge"])
}

func strSliceArg(v interface{}) []string {
	raw, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, it := range raw {
		if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}
