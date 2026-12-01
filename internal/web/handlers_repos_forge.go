package web

import (
	"context"
	"net/http"
	"strings"

	"pantau/internal/store"
)

func (s *Server) repoForgeClient(w http.ResponseWriter, r *http.Request, repo *store.GitRepo) (*forgeClient, bool) {
	ghFallback, _ := s.db.GetSetting("github_token")
	c, err := newForgeClient(repo, r.URL.Query().Get("forge"), s.forgeAPIBase, ghFallback)
	if err != nil {
		badRequest(w, err.Error())
		return nil, false
	}
	return c, true
}

func writeForgeError(w http.ResponseWriter, err error) {
	if fe, ok := err.(*ForgeError); ok {
		status := fe.Status
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		writeJSON(w, status, map[string]string{"error": fe.Message})
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
}

// handleRepoIssues serves:
//
//	GET  /api/repos/{id}/issues?state=open&q=...
//	POST /api/repos/{id}/issues
//	GET  /api/repos/{id}/issues/{num}
//	PATCH /api/repos/{id}/issues/{num}
//	POST /api/repos/{id}/issues/{num}/comments
func (s *Server) handleRepoIssues(w http.ResponseWriter, r *http.Request, repo *store.GitRepo, tail []string) {
	c, ok := s.repoForgeClient(w, r, repo)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), repoForgeTimeout)
	defer cancel()

	if len(tail) == 0 {
		switch r.Method {
		case http.MethodGet:
			items, err := c.ListIssues(ctx, r.URL.Query().Get("state"), r.URL.Query().Get("q"))
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"provider": c.target.Provider,
				"path":     c.target.Path,
				"issues":   items,
			})
		case http.MethodPost:
			var req struct {
				Title  string   `json:"title"`
				Body   string   `json:"body"`
				Labels []string `json:"labels"`
			}
			if !decodeRepoBody(w, r, &req) {
				return
			}
			req.Title = strings.TrimSpace(req.Title)
			if req.Title == "" {
				badRequest(w, "title is required")
				return
			}
			issue, err := c.CreateIssue(ctx, req.Title, req.Body, req.Labels)
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]interface{}{"issue": issue})
		default:
			methodNotAllowed(w)
		}
		return
	}

	num, valid := parsePositiveInt(tail[0])
	if !valid {
		http.NotFound(w, r)
		return
	}

	if len(tail) == 1 {
		switch r.Method {
		case http.MethodGet:
			issue, comments, err := c.GetIssue(ctx, num)
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"provider": c.target.Provider,
				"issue":    issue,
				"comments": comments,
			})
		case http.MethodPatch:
			var req struct {
				Title  *string  `json:"title"`
				Body   *string  `json:"body"`
				State  *string  `json:"state"`
				Labels []string `json:"labels"`
			}
			if !decodeRepoBody(w, r, &req) {
				return
			}
			if req.State != nil {
				st := strings.ToLower(strings.TrimSpace(*req.State))
				if st != "open" && st != "closed" {
					badRequest(w, "state must be open or closed")
					return
				}
				req.State = &st
			}
			issue, err := c.UpdateIssue(ctx, num, req.Title, req.Body, req.State, req.Labels)
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"issue": issue})
		default:
			methodNotAllowed(w)
		}
		return
	}

	if len(tail) == 2 && tail[1] == "comments" {
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		var req struct {
			Body string `json:"body"`
		}
		if !decodeRepoBody(w, r, &req) {
			return
		}
		if strings.TrimSpace(req.Body) == "" {
			badRequest(w, "comment body is required")
			return
		}
		comment, err := c.AddIssueComment(ctx, num, req.Body)
		if err != nil {
			writeForgeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]interface{}{"comment": comment})
		return
	}

	http.NotFound(w, r)
}

// handleRepoPulls serves:
//
//	GET  /api/repos/{id}/pulls?state=open
//	POST /api/repos/{id}/pulls
//	GET  /api/repos/{id}/pulls/{num}
//	PATCH /api/repos/{id}/pulls/{num}
//	POST /api/repos/{id}/pulls/{num}/comments
//	POST /api/repos/{id}/pulls/{num}/review
//	POST /api/repos/{id}/pulls/{num}/merge
func (s *Server) handleRepoPulls(w http.ResponseWriter, r *http.Request, repo *store.GitRepo, tail []string) {
	c, ok := s.repoForgeClient(w, r, repo)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), repoForgeTimeout)
	defer cancel()

	if len(tail) == 0 {
		switch r.Method {
		case http.MethodGet:
			items, err := c.ListPullRequests(ctx, r.URL.Query().Get("state"))
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"provider":      c.target.Provider,
				"path":          c.target.Path,
				"pull_requests": items,
			})
		case http.MethodPost:
			var req struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Head  string `json:"head"`
				Base  string `json:"base"`
				Draft bool   `json:"draft"`
			}
			if !decodeRepoBody(w, r, &req) {
				return
			}
			req.Title = strings.TrimSpace(req.Title)
			req.Head = strings.TrimSpace(req.Head)
			req.Base = strings.TrimSpace(req.Base)
			if req.Title == "" || req.Head == "" || req.Base == "" {
				badRequest(w, "title, head, and base branches are required")
				return
			}
			pr, err := c.CreatePullRequest(ctx, req.Title, req.Body, req.Head, req.Base, req.Draft)
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]interface{}{"pull_request": pr})
		default:
			methodNotAllowed(w)
		}
		return
	}

	num, valid := parsePositiveInt(tail[0])
	if !valid {
		http.NotFound(w, r)
		return
	}

	if len(tail) == 1 {
		switch r.Method {
		case http.MethodGet:
			pr, comments, files, err := c.GetPullRequest(ctx, num)
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"provider":     c.target.Provider,
				"pull_request": pr,
				"comments":     comments,
				"files":        files,
			})
		case http.MethodPatch:
			var req struct {
				Title *string `json:"title"`
				Body  *string `json:"body"`
				State *string `json:"state"`
			}
			if !decodeRepoBody(w, r, &req) {
				return
			}
			if req.State != nil {
				st := strings.ToLower(strings.TrimSpace(*req.State))
				if st != "open" && st != "closed" {
					badRequest(w, "state must be open or closed")
					return
				}
				req.State = &st
			}
			pr, err := c.UpdatePullRequest(ctx, num, req.Title, req.Body, req.State)
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"pull_request": pr})
		default:
			methodNotAllowed(w)
		}
		return
	}

	if len(tail) == 2 {
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		switch tail[1] {
		case "comments":
			var req struct {
				Body string `json:"body"`
			}
			if !decodeRepoBody(w, r, &req) {
				return
			}
			if strings.TrimSpace(req.Body) == "" {
				badRequest(w, "comment body is required")
				return
			}
			comment, err := c.AddPRComment(ctx, num, req.Body)
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]interface{}{"comment": comment})
		case "review":
			var req struct {
				Event string `json:"event"`
				Body  string `json:"body"`
			}
			if !decodeRepoBody(w, r, &req) {
				return
			}
			res, err := c.ReviewPullRequest(ctx, num, req.Event, req.Body)
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"review": res})
		case "merge":
			var req struct {
				Method      string `json:"method"`
				CommitTitle string `json:"commit_title"`
			}
			if !decodeRepoBody(w, r, &req) {
				return
			}
			res, err := c.MergePullRequest(ctx, num, req.Method, req.CommitTitle)
			if err != nil {
				writeForgeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"merge": res})
		default:
			http.NotFound(w, r)
		}
		return
	}

	http.NotFound(w, r)
}
