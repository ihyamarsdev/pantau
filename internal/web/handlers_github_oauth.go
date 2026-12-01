package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const ghOAuthTTL = 10 * time.Minute

func (s *Server) githubOAuthBase() string {
	if s.ghOAuthBase != "" {
		return strings.TrimRight(s.ghOAuthBase, "/")
	}
	return "https://github.com"
}

func (s *Server) githubAPIBase() string {
	if s.ghAPIBase != "" {
		return strings.TrimRight(s.ghAPIBase, "/")
	}
	return "https://api.github.com"
}

func githubOAuthRedirectURI(r *http.Request) string {
	return oauthRedirectURI(r, "/api/settings/github/oauth/callback")
}

// oauthRedirectURI is the absolute URL of a Pantau OAuth callback path, as the browser reaches Pantau.
func oauthRedirectURI(r *http.Request, path string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); proto == "http" || proto == "https" {
		scheme = proto
	}
	return scheme + "://" + r.Host + path
}

func newOAuthState() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// handleGitHubOAuthStart initiates the GitHub OAuth Web Application Flow.
// GET /api/settings/github/oauth/start?json=1
func (s *Server) handleGitHubOAuthStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	clientID, _ := s.db.GetSetting("github_oauth_client_id")
	clientSecret, _ := s.db.GetSetting("github_oauth_client_secret")
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" || clientSecret == "" {
		badRequest(w, "GitHub OAuth Client ID and Client Secret must be saved first")
		return
	}
	state, err := newOAuthState()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to generate state"})
		return
	}
	s.ghOAuthStates.Store(state, time.Now().Add(ghOAuthTTL))

	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("redirect_uri", githubOAuthRedirectURI(r))
	q.Set("scope", "repo")
	q.Set("state", state)
	authURL := s.githubOAuthBase() + "/login/oauth/authorize?" + q.Encode()

	if r.URL.Query().Get("json") == "1" {
		writeJSON(w, http.StatusOK, map[string]string{"url": authURL})
		return
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

// handleGitHubOAuthCallback handles the GitHub OAuth redirect, exchanges the code for an access token,
// fetches the authenticated GitHub username, and persists both in SQLite settings.
func (s *Server) handleGitHubOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if errMsg := strings.TrimSpace(r.URL.Query().Get("error")); errMsg != "" {
		desc := strings.TrimSpace(r.URL.Query().Get("error_description"))
		if desc != "" {
			errMsg += ": " + desc
		}
		writeOAuthCallbackHTML(w, http.StatusBadRequest, false, "", errMsg)
		return
	}

	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	if state == "" || code == "" {
		writeOAuthCallbackHTML(w, http.StatusBadRequest, false, "", "missing state or authorization code")
		return
	}

	rawExp, ok := s.ghOAuthStates.LoadAndDelete(state)
	if !ok {
		writeOAuthCallbackHTML(w, http.StatusBadRequest, false, "", "invalid or expired OAuth state")
		return
	}
	if exp, ok := rawExp.(time.Time); !ok || time.Now().After(exp) {
		writeOAuthCallbackHTML(w, http.StatusBadRequest, false, "", "OAuth state expired; please try again")
		return
	}

	clientID, _ := s.db.GetSetting("github_oauth_client_id")
	clientSecret, _ := s.db.GetSetting("github_oauth_client_secret")
	if strings.TrimSpace(clientID) == "" || strings.TrimSpace(clientSecret) == "" {
		writeOAuthCallbackHTML(w, http.StatusBadRequest, false, "", "GitHub OAuth credentials are not configured")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), repoForgeTimeout)
	defer cancel()

	form := url.Values{}
	form.Set("client_id", strings.TrimSpace(clientID))
	form.Set("client_secret", strings.TrimSpace(clientSecret))
	form.Set("code", code)
	form.Set("redirect_uri", githubOAuthRedirectURI(r))

	httpClient := &http.Client{Timeout: repoForgeTimeout}
	tokReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.githubOAuthBase()+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		writeOAuthCallbackHTML(w, http.StatusInternalServerError, false, "", err.Error())
		return
	}
	tokReq.Header.Set("Accept", "application/json")
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokReq.Header.Set("User-Agent", "Pantau")

	tokResp, err := httpClient.Do(tokReq)
	if err != nil {
		writeOAuthCallbackHTML(w, http.StatusBadGateway, false, "", "failed to contact GitHub OAuth: "+err.Error())
		return
	}
	defer tokResp.Body.Close()

	tokRaw, _ := io.ReadAll(io.LimitReader(tokResp.Body, 1<<20))
	var tokData struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := json.Unmarshal(tokRaw, &tokData); err != nil || tokData.AccessToken == "" {
		msg := tokData.ErrorDesc
		if msg == "" {
			msg = tokData.Error
		}
		if msg == "" {
			msg = fmt.Sprintf("failed to exchange code for token (HTTP %d)", tokResp.StatusCode)
		}
		writeOAuthCallbackHTML(w, http.StatusBadGateway, false, "", msg)
		return
	}

	// Fetch authenticated GitHub user login.
	userLogin := ""
	uReq, err := http.NewRequestWithContext(ctx, http.MethodGet, s.githubAPIBase()+"/user", nil)
	if err == nil {
		uReq.Header.Set("Authorization", "Bearer "+tokData.AccessToken)
		uReq.Header.Set("Accept", "application/vnd.github+json")
		uReq.Header.Set("User-Agent", "Pantau")
		if uResp, err := httpClient.Do(uReq); err == nil {
			defer uResp.Body.Close()
			uRaw, _ := io.ReadAll(io.LimitReader(uResp.Body, 1<<20))
			var u struct {
				Login string `json:"login"`
			}
			if json.Unmarshal(uRaw, &u) == nil {
				userLogin = u.Login
			}
		}
	}

	_ = s.db.SetSetting("github_token", tokData.AccessToken)
	_ = s.db.SetSetting("github_oauth_user", userLogin)

	writeOAuthCallbackHTML(w, http.StatusOK, true, userLogin, "")
}

// handleGitHubOAuthDisconnect clears the stored GitHub OAuth token and user.
// POST /api/settings/github/oauth/disconnect
func (s *Server) handleGitHubOAuthDisconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	_ = s.db.SetSetting("github_token", "")
	_ = s.db.SetSetting("github_oauth_user", "")
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func writeOAuthCallbackHTML(w http.ResponseWriter, status int, ok bool, user, errMsg string) {
	payload, _ := json.Marshal(map[string]interface{}{
		"type":  "pantau_github_oauth",
		"ok":    ok,
		"user":  user,
		"error": errMsg,
	})
	title := "GitHub Connected"
	bodyText := "Connected to GitHub"
	if user != "" {
		bodyText += " as @" + html.EscapeString(user)
	}
	bodyText += ". You can close this window."
	if !ok {
		title = "GitHub OAuth Error"
		bodyText = "Failed to connect: " + html.EscapeString(errMsg)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><title>%s</title></head><body style="font-family:sans-serif;padding:24px;background:#0f172a;color:#e2e8f0;"><p>%s</p><script>
try { if (window.opener) { window.opener.postMessage(%s, window.location.origin); } } catch (e) {}
if (%t) { setTimeout(function(){ window.close(); }, 600); }
</script></body></html>`, title, bodyText, string(payload), ok)
}
