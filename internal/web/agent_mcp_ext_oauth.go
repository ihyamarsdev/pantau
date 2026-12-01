package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// OAuth for external MCP servers (the MCP authorization spec): protected resource metadata, authorization server
// metadata, dynamic client registration when no client ID is configured, authorization code with PKCE (S256).

const mcpExtCallbackPath = "/api/agent/mcp/oauth/callback"

type mcpExtPending struct {
	server, verifier, redirect, clientID, secret, tokenURL string
	expires                                                time.Time
}

var mcpExtPendings sync.Map // state -> mcpExtPending

var mcpExtResourceMetaRe = regexp.MustCompile(`resource_metadata="([^"]+)"`)

type mcpExtOAuthMeta struct {
	AuthURL  string `json:"authorization_endpoint"`
	TokenURL string `json:"token_endpoint"`
	RegURL   string `json:"registration_endpoint"`
}

func mcpExtGetJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := mcpExtHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

// mcpExtDiscover finds the authorization server of an MCP endpoint.
func mcpExtDiscover(ctx context.Context, endpoint string) (mcpExtOAuthMeta, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return mcpExtOAuthMeta{}, err
	}
	origin := u.Scheme + "://" + u.Host
	path := strings.TrimRight(u.Path, "/")
	// 1. Protected resource metadata: the 401 names it, else the well-known paths.
	var candidates []string
	if req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte("{}"))); err == nil {
		req.Header.Set("Content-Type", "application/json")
		if resp, err := mcpExtHTTP.Do(req); err == nil {
			resp.Body.Close()
			if m := mcpExtResourceMetaRe.FindStringSubmatch(resp.Header.Get("WWW-Authenticate")); m != nil {
				candidates = append(candidates, m[1])
			}
		}
	}
	candidates = append(candidates, origin+"/.well-known/oauth-protected-resource"+path, origin+"/.well-known/oauth-protected-resource")
	authServer := origin
	for _, c := range candidates {
		var prm struct {
			AuthorizationServers []string `json:"authorization_servers"`
		}
		if mcpExtGetJSON(ctx, c, &prm) == nil && len(prm.AuthorizationServers) > 0 {
			authServer = strings.TrimRight(prm.AuthorizationServers[0], "/")
			break
		}
	}
	// 2. Authorization server metadata (RFC 8414, then OpenID Connect discovery).
	as, err := url.Parse(authServer)
	if err != nil || as.Host == "" {
		return mcpExtOAuthMeta{}, fmt.Errorf("the MCP server names an invalid authorization server %q", authServer)
	}
	asOrigin, asPath := as.Scheme+"://"+as.Host, strings.TrimRight(as.Path, "/")
	metas := []string{asOrigin + "/.well-known/oauth-authorization-server" + asPath, asOrigin + "/.well-known/openid-configuration" + asPath}
	if asPath != "" {
		metas = append(metas, authServer+"/.well-known/openid-configuration")
	}
	for _, m := range metas {
		var meta mcpExtOAuthMeta
		if mcpExtGetJSON(ctx, m, &meta) == nil && meta.AuthURL != "" && meta.TokenURL != "" {
			return meta, nil
		}
	}
	return mcpExtOAuthMeta{}, fmt.Errorf("no OAuth authorization server metadata found for %s", endpoint)
}

// mcpExtRegister registers Pantau as a public OAuth client (RFC 7591).
func mcpExtRegister(ctx context.Context, regURL, redirect string) (string, string, error) {
	body, _ := json.Marshal(map[string]any{
		"client_name":                "Pantau",
		"redirect_uris":              []string{redirect},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, regURL, bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := mcpExtHTTP.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	var reg struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reg); err != nil || reg.ClientID == "" {
		return "", "", fmt.Errorf("client registration failed (HTTP %d)", resp.StatusCode)
	}
	return reg.ClientID, reg.ClientSecret, nil
}

func mcpExtPKCE(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// mcpExtValidURL accepts https, or http only for a loopback host.
func mcpExtValidURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return "", errors.New("the MCP URL must be an absolute http(s) URL")
	}
	if u.Scheme == "https" {
		return raw, nil
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); u.Scheme == "http" && (host == "localhost" || (ip != nil && ip.IsLoopback())) {
		return raw, nil
	}
	return "", errors.New("the MCP URL must use https (http only for localhost)")
}

// ---------------------------------------------------------------- HTTP handlers

// handleAgentMCPServers serves /api/agent/mcp/servers[/<action>].
func (s *Server) handleAgentMCPServers(w http.ResponseWriter, r *http.Request) {
	action := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/agent/mcp/servers"), "/")
	if r.Method == http.MethodGet && action == "" {
		s.mcpExtWriteList(w)
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var in struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		ClientID string `json:"client_id"`
		Scopes   string `json:"scopes"`
		Enabled  *bool  `json:"enabled"`
		Keywords string `json:"auto_keywords"`
		AutoTool string `json:"auto_tool"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		badRequest(w, "invalid JSON")
		return
	}
	in.Name = strings.ToLower(strings.TrimSpace(in.Name))
	if !mcpExtNameRe.MatchString(in.Name) {
		badRequest(w, "name: 1-24 of a-z, 0-9 and -, starting with a letter or digit")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*mcpExtTimeout)
	defer cancel()
	var err error
	switch action {
	case "":
		err = s.mcpExtUpsert(in.Name, in.URL, strings.TrimSpace(in.ClientID), strings.TrimSpace(in.Scopes), in.Enabled)
	case "delete":
		mcpExtSessions.Delete(in.Name)
		mcpExtMu.Lock()
		list := s.mcpExtLoad()
		out := list[:0]
		for _, sv := range list {
			if sv.Name != in.Name {
				out = append(out, sv)
			}
		}
		err = s.mcpExtSave(out)
		mcpExtMu.Unlock()
	case "connect":
		var authURL string
		if authURL, err = s.mcpExtStartOAuth(ctx, r, in.Name); err == nil {
			writeJSON(w, http.StatusOK, map[string]string{"auth_url": authURL})
			return
		}
	case "refresh":
		mcpExtSessions.Delete(in.Name)
		err = s.mcpExtListTools(ctx, in.Name)
	case "auto":
		err = s.mcpExtUpdate(in.Name, func(sv *mcpExtServer) error {
			sv.AutoKeywords = clipTo(strings.TrimSpace(in.Keywords), 500)
			sv.AutoTool = strings.TrimSpace(in.AutoTool)
			if _, ok := mcpExtAutoTool(*sv); sv.AutoTool != "" && !ok {
				return fmt.Errorf("%q is not a read-only tool of %s", sv.AutoTool, sv.Name)
			}
			return nil
		})
	case "disconnect":
		mcpExtSessions.Delete(in.Name)
		err = s.mcpExtUpdate(in.Name, func(sv *mcpExtServer) error { sv.Token = nil; return nil })
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	s.mcpExtWriteList(w)
}

// mcpExtWriteList answers the configured servers; tokens never leave the server.
func (s *Server) mcpExtWriteList(w http.ResponseWriter) {
	type toolView struct {
		Name     string `json:"name"`
		ReadOnly bool   `json:"read_only"`
	}
	type view struct {
		Name      string     `json:"name"`
		URL       string     `json:"url"`
		ClientID  string     `json:"client_id"`
		Scopes    string     `json:"scopes"`
		Enabled   bool       `json:"enabled"`
		Keywords  string     `json:"auto_keywords"`
		AutoTool  string     `json:"auto_tool"`
		Connected bool       `json:"connected"`
		Expiry    time.Time  `json:"expiry,omitzero"`
		Tools     []toolView `json:"tools"`
		ToolsAt   time.Time  `json:"tools_at,omitzero"`
		LastError string     `json:"last_error,omitempty"`
	}
	out := []view{}
	for _, sv := range s.mcpExtLoad() {
		v := view{Name: sv.Name, URL: sv.URL, ClientID: sv.ClientID, Scopes: sv.Scopes, Enabled: sv.Enabled, Keywords: sv.AutoKeywords, AutoTool: sv.AutoTool,
			Connected: sv.Token != nil, ToolsAt: sv.ToolsAt, LastError: sv.LastError, Tools: []toolView{}}
		if sv.Token != nil {
			v.Expiry = sv.Token.Expiry
		}
		for _, t := range sv.Tools {
			v.Tools = append(v.Tools, toolView{Name: t.Name, ReadOnly: t.ReadOnly})
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": out})
}

func (s *Server) mcpExtUpsert(name, rawURL, clientID, scopes string, enabled *bool) error {
	endpoint, err := mcpExtValidURL(rawURL)
	if err != nil {
		return err
	}
	mcpExtMu.Lock()
	defer mcpExtMu.Unlock()
	list := s.mcpExtLoad()
	for i := range list {
		if list[i].Name != name {
			continue
		}
		// Another endpoint or client is another login: the old token and tool list do not apply to it.
		if list[i].URL != endpoint || list[i].ClientID != clientID {
			list[i].Token, list[i].Tools = nil, nil
			mcpExtSessions.Delete(name)
		}
		list[i].URL, list[i].ClientID, list[i].Scopes = endpoint, clientID, scopes
		if enabled != nil {
			list[i].Enabled = *enabled
		}
		return s.mcpExtSave(list)
	}
	list = append(list, mcpExtServer{Name: name, URL: endpoint, ClientID: clientID, Scopes: scopes, Enabled: enabled == nil || *enabled})
	return s.mcpExtSave(list)
}

func (s *Server) mcpExtStartOAuth(ctx context.Context, r *http.Request, name string) (string, error) {
	sv, ok := s.mcpExtGet(name)
	if !ok {
		return "", fmt.Errorf("MCP server %q is not configured", name)
	}
	meta, err := mcpExtDiscover(ctx, sv.URL)
	if err != nil {
		return "", err
	}
	redirect := oauthRedirectURI(r, mcpExtCallbackPath)
	clientID, secret := sv.ClientID, ""
	if clientID == "" {
		if meta.RegURL == "" {
			return "", errors.New("this server does not support dynamic client registration: set its OAuth client ID")
		}
		if clientID, secret, err = mcpExtRegister(ctx, meta.RegURL, redirect); err != nil {
			return "", err
		}
	}
	state, err := newOAuthState()
	if err != nil {
		return "", err
	}
	verifier := randHex(32)
	mcpExtPendings.Store(state, mcpExtPending{server: name, verifier: verifier, redirect: redirect, clientID: clientID,
		secret: secret, tokenURL: meta.TokenURL, expires: time.Now().Add(ghOAuthTTL)})
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"state":                 {state},
		"code_challenge":        {mcpExtPKCE(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {sv.URL},
	}
	if sv.Scopes != "" {
		q.Set("scope", sv.Scopes)
	}
	sep := "?"
	if strings.Contains(meta.AuthURL, "?") {
		sep = "&"
	}
	return meta.AuthURL + sep + q.Encode(), nil
}

// handleAgentMCPCallback finishes the login: it exchanges the code, stores the token and reads the tool list.
func (s *Server) handleAgentMCPCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		mcpExtCallbackHTML(w, false, strings.TrimSpace(e+": "+q.Get("error_description")))
		return
	}
	raw, ok := mcpExtPendings.LoadAndDelete(q.Get("state"))
	p, _ := raw.(mcpExtPending)
	if !ok || time.Now().After(p.expires) || q.Get("code") == "" {
		mcpExtCallbackHTML(w, false, "invalid or expired login state: start Connect again")
		return
	}
	sv, ok := s.mcpExtGet(p.server)
	if !ok {
		mcpExtCallbackHTML(w, false, "the MCP server was removed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*mcpExtTimeout)
	defer cancel()
	form := url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "redirect_uri": {p.redirect},
		"client_id": {p.clientID}, "code_verifier": {p.verifier}, "resource": {sv.URL}}
	if p.secret != "" {
		form.Set("client_secret", p.secret)
	}
	tok, err := mcpExtTokenRequest(ctx, p.tokenURL, form)
	if err != nil {
		mcpExtCallbackHTML(w, false, "token exchange failed: "+err.Error())
		return
	}
	tok.TokenURL, tok.ClientID, tok.ClientSecret = p.tokenURL, p.clientID, p.secret
	mcpExtSessions.Delete(p.server)
	if err := s.mcpExtUpdate(p.server, func(sv *mcpExtServer) error { sv.Token, sv.Enabled = tok, true; return nil }); err != nil {
		mcpExtCallbackHTML(w, false, err.Error())
		return
	}
	if err := s.mcpExtListTools(ctx, p.server); err != nil {
		mcpExtCallbackHTML(w, false, "logged in, but reading the tool list failed: "+err.Error())
		return
	}
	mcpExtCallbackHTML(w, true, p.server)
}

func mcpExtCallbackHTML(w http.ResponseWriter, ok bool, msg string) {
	text := "MCP server " + html.EscapeString(msg) + " connected. You can close this window."
	status := http.StatusOK
	if !ok {
		text, status = "MCP login failed: "+html.EscapeString(msg), http.StatusBadRequest
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><title>Pantau MCP</title></head><body style="font-family:sans-serif;padding:24px;background:#0f172a;color:#e2e8f0;"><p>%s</p><script>
try { if (window.opener) { window.opener.postMessage({type: 'pantau_mcp_oauth', ok: %t}, window.location.origin); } } catch (e) {}
if (%t) { setTimeout(function(){ window.close(); }, 600); }
</script></body></html>`, text, ok, ok)
}
