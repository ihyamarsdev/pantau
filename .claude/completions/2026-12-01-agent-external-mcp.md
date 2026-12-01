# Agent: external MCP servers (Pantau as MCP client)

- `agent_mcp_ext.go`: stored list (setting `agent_mcp_servers`, tokens included, never returned by the API), Streamable HTTP JSON-RPC client (session id, SSE answers, one retry on 401/404/400), token refresh, tools → agent tools `mcp__<server>__<tool>` offered in every domain.
- `agent_mcp_ext_oauth.go`: OAuth discovery (protected resource metadata → RFC 8414 / OIDC), dynamic client registration when no client ID, PKCE S256, `resource` param; routes `/api/agent/mcp/servers[/connect|refresh|disconnect|delete]`, callback `/api/agent/mcp/oauth/callback`.
- Approval: readOnlyHint → runs at once (risk read_only); anything else → gate 2 every call (risk mutating_safe).
- UI: Settings → AI Agent → External MCP servers (`AG.loadMcp`). Soul: section "External MCP tools".
- `oauthRedirectURI` extracted from the GitHub OAuth helper.
- Test: TestMCPExtConnectListAndCall (fake OAuth + MCP server), TestMCPExtResultText.
- Values for the operator: handbook = https://handbook.internal.verihubs.com/mcp (DCR, no client ID); team-memory = https://eks-memory.agent.aws-staging.setoranku.com/mcp/team-sre/, client ID hindsight-mcp, scopes "openid profile email groups offline_access" (Dex: redirect must be localhost).

## Auto-recall (same day)
- Soul-only rule was ignored by the model ("ada info apa di verihubs?" → kube tools). Now deterministic: per-server `auto_keywords`; when the message contains one, `mcpExtAutoContext` runs the server's read-only tool with a `query` prop (recall > search) and puts the result in the turn context (`llmMessage.Context`), shown in chat as a tool row labelled "auto".
- API `POST /api/agent/mcp/servers/auto {name, auto_keywords}`; UI input per server. Operator must set `verihubs` on team-memory after redeploy.
