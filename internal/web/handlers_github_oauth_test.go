package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestGitHubOAuthFlow(t *testing.T) {
	t.Parallel()
	ghMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/login/oauth/access_token":
			_ = r.ParseForm()
			if r.FormValue("client_id") != "cid_123" || r.FormValue("client_secret") != "csec_456" || r.FormValue("code") != "code_ok" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "gho_oauth_token_999"})
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			if r.Header.Get("Authorization") != "Bearer gho_oauth_token_999" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"login": "octocat"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghMock.Close()

	srv, call, _ := newReposServer(t)
	srv.ghOAuthBase = ghMock.URL
	srv.ghAPIBase = ghMock.URL

	// 1. Start without credentials -> 400
	if code, _ := call(http.MethodGet, "/api/settings/github/oauth/start?json=1", nil); code != http.StatusBadRequest {
		t.Fatalf("expected 400 without client_id/secret, got %d", code)
	}

	// 2. Save Client ID & Secret via POST /api/settings
	if code, _ := call(http.MethodPost, "/api/settings", map[string]string{
		"github_oauth_client_id":     "cid_123",
		"github_oauth_client_secret": "csec_456",
	}); code != http.StatusOK {
		t.Fatalf("save settings failed: %d", code)
	}

	// Empty secret must not overwrite saved secret; GET must not leak secret
	if code, _ := call(http.MethodPost, "/api/settings", map[string]string{
		"github_oauth_client_id":     "cid_123",
		"github_oauth_client_secret": "",
	}); code != http.StatusOK {
		t.Fatalf("save empty secret failed: %d", code)
	}
	code, st := call(http.MethodGet, "/api/settings", nil)
	if code != http.StatusOK || st["github_oauth_client_id"] != "cid_123" || st["github_oauth_secret_set"] != true {
		t.Fatalf("settings get: %d %v", code, st)
	}

	// 3. Start OAuth -> get authorize URL with state
	code, start := call(http.MethodGet, "/api/settings/github/oauth/start?json=1", nil)
	if code != http.StatusOK {
		t.Fatalf("oauth start: %d %v", code, start)
	}
	authURL, _ := start["url"].(string)
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse auth url: %v", err)
	}
	state := parsed.Query().Get("state")
	if state == "" || parsed.Query().Get("client_id") != "cid_123" {
		t.Fatalf("unexpected auth url: %s", authURL)
	}

	// 4. Callback with invalid state -> 400
	req := httptest.NewRequest(http.MethodGet, "/api/settings/github/oauth/callback?state=wrong&code=code_ok", nil)
	rec := httptest.NewRecorder()
	srv.handleGitHubOAuthCallback(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid state expected 400, got %d", rec.Code)
	}

	// 5. Valid callback -> saves github_token & github_oauth_user
	req = httptest.NewRequest(http.MethodGet, "/api/settings/github/oauth/callback?state="+url.QueryEscape(state)+"&code=code_ok", nil)
	rec = httptest.NewRecorder()
	srv.handleGitHubOAuthCallback(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "octocat") {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body.String())
	}

	tok, _ := srv.db.GetSetting("github_token")
	usr, _ := srv.db.GetSetting("github_oauth_user")
	if tok != "gho_oauth_token_999" || usr != "octocat" {
		t.Fatalf("saved oauth settings: tok=%q usr=%q", tok, usr)
	}

	// 6. Disconnect clears token and user
	code, _ = call(http.MethodPost, "/api/settings/github/oauth/disconnect", nil)
	if code != http.StatusOK {
		t.Fatalf("disconnect: %d", code)
	}
	tok, _ = srv.db.GetSetting("github_token")
	usr, _ = srv.db.GetSetting("github_oauth_user")
	if tok != "" || usr != "" {
		t.Fatalf("expected cleared after disconnect, got tok=%q usr=%q", tok, usr)
	}
}
