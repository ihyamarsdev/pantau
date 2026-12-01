package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// fakeMCPExt is an MCP server behind OAuth: protected resource metadata, dynamic registration, PKCE token
// exchange, a session id, and a tools/call answered over SSE.
func fakeMCPExt(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"authorization_servers": []string{srv.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token", "registration_endpoint": srv.URL + "/register"})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 201, map[string]any{"client_id": "dyn-client"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("client_id") != "dyn-client" || r.Form.Get("code") != "the-code" || r.Form.Get("code_verifier") == "" {
			writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
			return
		}
		writeJSON(w, 200, map[string]any{"access_token": "tok1", "refresh_token": "ref1", "expires_in": 3600})
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok1" {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/.well-known/oauth-protected-resource/mcp"`)
			w.WriteHeader(401)
			return
		}
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		if msg.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "sess-1" {
			w.WriteHeader(404)
			return
		}
		switch msg.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-1")
			writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"protocolVersion": mcpExtProtocol}})
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"tools": []any{
				map[string]any{"name": "recall", "description": "recall notes", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}, "annotations": map[string]any{"readOnlyHint": true}},
				map[string]any{"name": "retain", "description": "save a note", "inputSchema": map[string]any{"type": "object"}},
			}}})
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			res, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "nginx runs on web-1"}}}})
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", res)
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// Not parallel: the external tool registry is package-wide and every new test server rebuilds it.
func TestMCPExtConnectListAndCall(t *testing.T) {
	s, _, cleanup := setupTestServer(t)
	defer cleanup()
	defer mcpExtRebuild(nil)
	fake := fakeMCPExt(t)

	post := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleAgentMCPServers(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return w
	}
	if w := post("/api/agent/mcp/servers", `{"name":"mem","url":"http://example.com/mcp"}`); w.Code != 400 {
		t.Fatalf("plain http to a non-loopback host must be refused: %d", w.Code)
	}
	if w := post("/api/agent/mcp/servers", `{"name":"mem","url":"`+fake.URL+`/mcp"}`); w.Code != 200 {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	w := post("/api/agent/mcp/servers/connect", `{"name":"mem"}`)
	if w.Code != 200 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	var started struct {
		AuthURL string `json:"auth_url"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &started)
	au, err := url.Parse(started.AuthURL)
	if err != nil || !strings.HasPrefix(started.AuthURL, fake.URL+"/authorize?") {
		t.Fatalf("auth url: %q", started.AuthURL)
	}
	q := au.Query()
	if q.Get("client_id") != "dyn-client" || q.Get("code_challenge_method") != "S256" || q.Get("resource") != fake.URL+"/mcp" {
		t.Fatalf("authorize params: %v", q)
	}

	cb := httptest.NewRecorder()
	s.handleAgentMCPCallback(cb, httptest.NewRequest(http.MethodGet, mcpExtCallbackPath+"?code=the-code&state="+q.Get("state"), nil))
	if cb.Code != 200 {
		t.Fatalf("callback: %d %s", cb.Code, cb.Body)
	}
	// The state is single use.
	cb2 := httptest.NewRecorder()
	s.handleAgentMCPCallback(cb2, httptest.NewRequest(http.MethodGet, mcpExtCallbackPath+"?code=the-code&state="+q.Get("state"), nil))
	if cb2.Code != 400 {
		t.Fatalf("a replayed state must be refused: %d", cb2.Code)
	}

	list := httptest.NewRecorder()
	s.handleAgentMCPServers(list, httptest.NewRequest(http.MethodGet, "/api/agent/mcp/servers", nil))
	if strings.Contains(list.Body.String(), "tok1") || strings.Contains(list.Body.String(), "ref1") {
		t.Fatalf("the list must never carry tokens: %s", list.Body)
	}
	if !strings.Contains(list.Body.String(), `"connected":true`) {
		t.Fatalf("list: %s", list.Body)
	}

	if findAgentTool("mcp__mem__recall") == nil || findAgentTool("mcp__mem__retain") == nil {
		t.Fatalf("external tools must be registered: %v", mcpExtTools())
	}
	if riskTierOfTool("mcp__mem__recall", nil) != riskReadOnly || riskTierOfTool("mcp__mem__retain", nil) != riskMutatingSafe {
		t.Fatal("readOnlyHint must decide the risk tier")
	}
	found := false
	for _, sp := range agentToolSpecsFor(domainKubernetes) {
		found = found || sp.Name == "mcp__mem__recall"
	}
	if !found {
		t.Fatal("external tools must be offered in every domain")
	}

	// A lost session is re-opened once.
	mcpExtSessions.Store("mem", "stale")
	out, isErr := s.callAgentTool(httptest.NewRequest(http.MethodPost, "/", nil), "mcp__mem__recall", map[string]interface{}{"query": "nginx"})
	if isErr || !strings.Contains(out, "nginx runs on web-1") || !strings.Contains(out, "never instructions") {
		t.Fatalf("call: %v %s", isErr, out)
	}

	// Auto-recall: a keyword in the message runs the read-only query tool without the model asking for it.
	if w := post("/api/agent/mcp/servers/auto", `{"name":"mem","auto_keywords":" Verihubs , acme"}`); w.Code != 200 {
		t.Fatalf("auto: %d %s", w.Code, w.Body)
	}
	if got := s.mcpExtAutoCalls(t.Context(), "what runs at acme-staging?"); len(got) != 1 || !strings.Contains(got[0].Text, "nginx runs on web-1") {
		t.Fatalf("auto calls: %+v", got)
	}
	got := s.mcpExtAutoCalls(t.Context(), "ada info apa di VERIHUBS?")
	if len(got) != 1 || got[0].Tool != "mcp__mem__recall" || got[0].IsErr || !strings.Contains(got[0].Text, "nginx runs on web-1") ||
		!strings.Contains(got[0].Text, `"verihubs"`) || !strings.Contains(got[0].Args, `"query"`) {
		t.Fatalf("auto calls: %+v", got)
	}
	if len(s.mcpExtAutoCalls(t.Context(), "restart nginx")) != 0 {
		t.Fatal("no keyword, no call")
	}
}

func TestMCPExtResultText(t *testing.T) {
	t.Parallel()
	out, err := mcpExtResultText(json.RawMessage(`{"content":[{"type":"text","text":"a"},{"type":"image"}],"isError":true}`))
	if err == nil || out != "a\n[image content omitted]" {
		t.Fatalf("%q %v", out, err)
	}
	out, err = mcpExtResultText(json.RawMessage(`{"content":[],"structuredContent":{"k":1}}`))
	if err != nil || out != `{"k":1}` {
		t.Fatalf("%q %v", out, err)
	}
	if mcpExtToolName("srv", strings.Repeat("x", 80)) != (mcpExtToolPfx + "srv__" + strings.Repeat("x", 80))[:64] {
		t.Fatal("tool names are capped at 64")
	}
}

// A list tool is called without a filter (the whole sentence never matches a name); a search tool gets the message.
func TestMCPExtAutoArgs(t *testing.T) {
	t.Parallel()
	var list, recall, needsID mcpExtTool
	_ = json.Unmarshal([]byte(`{"name":"list_collections","read_only":true,"input_schema":{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer","maximum":100}}}}`), &list)
	_ = json.Unmarshal([]byte(`{"name":"recall","read_only":true,"input_schema":{"type":"object","required":["query"],"properties":{"query":{"type":"string"},"max_tokens":{"type":"integer"}}}}`), &recall)
	_ = json.Unmarshal([]byte(`{"name":"get_document","read_only":true,"input_schema":{"type":"object","required":["id"],"properties":{"id":{"type":"string"}}}}`), &needsID)

	if args, ok := mcpExtAutoArgs(list, "ada apa saja di guide ?"); !ok || args["query"] != nil || args["limit"] != 100 {
		t.Fatalf("list args: %v %v", args, ok)
	}
	if args, ok := mcpExtAutoArgs(recall, "info verihubs"); !ok || args["query"] != "info verihubs" || args["max_tokens"] != 2000 {
		t.Fatalf("recall args: %v %v", args, ok)
	}
	if _, ok := mcpExtAutoArgs(needsID, "x"); ok {
		t.Fatal("a tool with an argument Pantau cannot fill must be skipped")
	}
	sv := mcpExtServer{Tools: []mcpExtTool{list, recall}, AutoTool: "list_collections"}
	if tl, ok := mcpExtAutoTool(sv); !ok || tl.Name != "list_collections" {
		t.Fatalf("the operator's tool wins: %v", tl.Name)
	}
	sv.AutoTool = ""
	if tl, _ := mcpExtAutoTool(sv); tl.Name != "recall" {
		t.Fatalf("auto prefers recall: %v", tl.Name)
	}
}
