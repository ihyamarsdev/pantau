package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"pantau/internal/inspector"
	"pantau/internal/logger"
	"pantau/internal/store"
)

// Pantau's tools for the AI agent: the model calls them by their plain names (list_hosts, systemd_action, ...).
//
// Tool gates: 0 never asks, 1 routine change with a dedicated validated tool (auto-approvable), 2 high impact or
// arbitrary shell (always needs the operator), 3 infrastructure change (agent_tools_infra.go).

const (
	agentMaxResultBytes = 24 << 10
	agentExecTimeout    = 120 * time.Second
	agentReadChunk      = 20 << 10 // read_file bytes per call; below agentMaxResultBytes so a chunk is never clipped
	agentSummaryMax     = 64 << 10 // an approval card shows the whole action: a larger one is refused, never cut
)

type agentTool struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	InputSchema map[string]interface{} `json:"inputSchema"`
	gate        int                    // highest gate the tool can ask for; run calls agentGate with the gate of the concrete action
	keywords    []string               // extra find_tools terms that are not in the name or description
	run         func(s *Server, r *http.Request, args map[string]interface{}) (string, error)
}

func schema(required []string, props map[string]interface{}) map[string]interface{} {
	if required == nil {
		required = []string{} // JSON Schema: "required" is an array, never null (LLM APIs reject null)
	}
	return map[string]interface{}{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

var (
	pHost   = map[string]interface{}{"type": "integer", "description": "Host id from list_hosts"}
	pUnit   = map[string]interface{}{"type": "string", "description": "systemd unit name ending in .service"}
	pName   = map[string]interface{}{"type": "string", "description": "Docker container name or id"}
	hostReq = []string{"host_id"}
)

var agentTools = []agentTool{
	{Name: "list_hosts", Description: "List managed hosts with status, OS, load and resource use: tab-separated rows under a header line.", InputSchema: schema(nil, map[string]interface{}{}), run: toolListHosts},
	{Name: "get_host_state", Description: "Host overview: Desired State rules, current Drift items and recent incidents with root-cause excerpts.", InputSchema: schema(hostReq, map[string]interface{}{"host_id": pHost}), run: toolHostState},
	{Name: "list_alerts", Description: "Active (unacknowledged) alerts across all hosts, with root-cause excerpts.", InputSchema: schema(nil, map[string]interface{}{}), run: toolListAlerts},
	{Name: "systemd_list", Description: "List systemd service units on a host: tab-separated rows under a header line. Narrow it with filter (part of a unit name or description) or only_problems (just failed units) instead of reading the whole list.", InputSchema: schema(hostReq, map[string]interface{}{"host_id": pHost, "only_problems": map[string]interface{}{"type": "boolean"}, "filter": map[string]interface{}{"type": "string", "description": "case-insensitive substring of the unit name or description"}}), run: toolSystemdList},
	{Name: "systemd_detail", Description: "systemctl status, properties, recent journal and Pantau's automatic diagnosis for one unit.", InputSchema: schema([]string{"host_id", "unit"}, map[string]interface{}{"host_id": pHost, "unit": pUnit, "errors_only": map[string]interface{}{"type": "boolean", "description": "journal lines of priority error and worse"}}), run: toolSystemdDetail},
	{Name: "docker_list", Description: "List all Docker containers on a host with state and status.", InputSchema: schema(hostReq, map[string]interface{}{"host_id": pHost}), run: toolDockerList},
	{Name: "docker_logs", Description: "Last lines of a container's logs.", InputSchema: schema([]string{"host_id", "container"}, map[string]interface{}{"host_id": pHost, "container": pName, "tail": map[string]interface{}{"type": "integer", "description": "lines, 1-1000, default 100"}}), run: toolDockerLogs},
	{Name: "security_status", Description: "Latest security scan: pending security updates by severity, reboot required, failing hardening checks.", InputSchema: schema(hostReq, map[string]interface{}{"host_id": pHost}), run: toolSecurityStatus},
	{Name: "read_file", Description: "Read a text file on a host (absolute path), 20 KiB per call starting at byte offset (default 0); the result says when more follows. Secret-looking values are masked; private keys, /etc/shadow, kubeconfigs and similar secret files are refused.", InputSchema: schema([]string{"host_id", "path"}, map[string]interface{}{"host_id": pHost, "path": map[string]interface{}{"type": "string"}, "offset": map[string]interface{}{"type": "integer", "description": "byte offset, default 0"}}), run: toolReadFile},
	{Name: "fleet_search", Description: "Search every infrastructure entity Pantau has stored across ALL hosts at once (no SSH, so data may be stale: see data_age). Categories: folder (host groups), host (name/IP/OS/hardware/notes), package, container, port (listening ports and process owners), service, domain, kube (clusters), vpn (networks), cf (Cloudflare accounts), git (cloned repos), ansible (playbooks), tf (workspaces), pkg (pending updates), cve (Docker image findings), sshkey (SSH Key Library), account (audited accounts/keys). A query prefix like 'port:8080' or 'kube:prod' narrows to one category. Returns grouped matches with deep-link metadata (category, entity_id, target_tab). systemd units, Cloudflare zones/tunnels/DNS, git branches and OSV findings are not persisted and cannot be searched.", InputSchema: schema([]string{"query"}, map[string]interface{}{"query": map[string]interface{}{"type": "string", "description": "2-100 characters, case-insensitive substring; optional prefix folder:|host:|port:|domain:|container:|service:|kube:|vpn:|cf:|git:|ansible:|tf:|pkg:|cve:|sshkey:|account:"}, "kind": map[string]interface{}{"type": "string", "enum": append([]string{"all"}, store.FleetKinds()...), "description": "default all"}, "limit": map[string]interface{}{"type": "integer", "description": "max matched items per category, 1-200, default 50"}}), run: toolFleetSearch},

	{Name: "systemd_action", Description: "Run a systemctl action (start, stop, restart, reload, enable, disable, mask, unmask, reset-failed) on one unit, or on up to 20 units of the host in one call with units (one approval for all, run in order), or daemon-reload (no unit). May wait for operator approval. Stopping or disabling the SSH daemon is refused.", gate: 1,
		InputSchema: schema([]string{"host_id", "action"}, map[string]interface{}{"host_id": pHost, "unit": pUnit, "units": map[string]interface{}{"type": "array", "items": pUnit, "description": "several units for the same action, instead of one call per unit"}, "action": map[string]interface{}{"type": "string", "enum": []string{"start", "stop", "restart", "reload", "enable", "disable", "mask", "unmask", "reset-failed", "daemon-reload"}}}), run: toolSystemdAction},
	{Name: "docker_action", Description: "start, stop or restart a container. May wait for operator approval.", gate: 1,
		InputSchema: schema([]string{"host_id", "container", "action"}, map[string]interface{}{"host_id": pHost, "container": pName, "action": map[string]interface{}{"type": "string", "enum": []string{"start", "stop", "restart"}}}), run: toolDockerAction},
	{Name: "inspect_host", Description: "Re-run Pantau's inspection now so Desired State/Drift and host status are fresh. Use it to verify a fix.", gate: 1, InputSchema: schema(hostReq, map[string]interface{}{"host_id": pHost}), run: toolInspect},
	{Name: "security_scan", Description: "Run a security scan now (pending updates, hardening checks); read the result with security_status.", gate: 1, InputSchema: schema(hostReq, map[string]interface{}{"host_id": pHost}), run: toolSecurityScan},
	{Name: "exec_command", Description: "Run a shell command on a host as the SSH user (use `sudo -n` for root). Needed for editing config, package changes, etc. ALWAYS waits for explicit operator approval. Prefer the dedicated tools.", gate: 2,
		InputSchema: schema([]string{"host_id", "command"}, map[string]interface{}{"host_id": pHost, "command": map[string]interface{}{"type": "string"}}), run: toolExec},
	{Name: "ssh_batch_inspect", Description: "Run several read-only diagnostic commands on a host in ONE SSH round-trip, each under a labeled section with its exit code. Use it to gather related probes (uptime, disk, service status) in one call instead of many exec_command turns. Interactive TUI/pager commands are refused. Read-only: never mutates. ALWAYS waits for explicit operator approval.", gate: 2,
		InputSchema: schema([]string{"host_id", "commands"}, map[string]interface{}{"host_id": pHost, "commands": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}, "description": "read-only shell commands, max 20"}, "labels": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}, "description": "optional short label per command"}}), run: toolBatchInspect},
}

// Meta-tools stay in every domain: they are how the model reaches a tool outside the active domain.
func init() { agentTools = append(agentTools, metaTools...) }

var metaTools = []agentTool{
	{Name: "find_tools", Description: "Find a Pantau tool by keyword across ALL domains when the tool you need is not in your current tool list. Returns name, domain and description. Then call set_tool_domain to load that domain's tools, or call the tool by name directly.", InputSchema: schema([]string{"query"}, map[string]interface{}{"query": map[string]interface{}{"type": "string", "description": "word or phrase from a tool name or description"}}), run: toolFindTools},
	{Name: "set_tool_domain", Description: "Switch the active tool domain for the rest of this chat (and later turns) so the relevant tool definitions are loaded. Use find_tools first if you do not know which domain a tool belongs to. Domains: host, infra, network, automation, security, repo.", InputSchema: schema([]string{"domain"}, map[string]interface{}{"domain": map[string]interface{}{"type": "string", "enum": agentDomainNames}}), run: toolSetDomain},
}

// Tool domains. The UI sends the active page as the chat context; only that domain's tools (plus the
// always-on core and the two meta-tools) are advertised to the model. An empty context means all tools,
// which keeps direct/API callers and the existing tests working. A meta-tool can widen the domain mid-chat.
type toolDomain string

const (
	domainAll        toolDomain = ""           // no context: advertise everything
	domainCore       toolDomain = "core"       // always available, never filtered out
	domainHost       toolDomain = "host"       // host, systemd, files, packages
	domainKubernetes toolDomain = "kubernetes" // Kubernetes clusters, pods, workloads
	domainDocker     toolDomain = "docker"     // Docker containers, stacks, images, volumes, networks
	domainAnsible    toolDomain = "ansible"    // Ansible playbooks, runs, schedules, resources
	domainTerraform  toolDomain = "terraform"  // Terraform workspaces, runs, state, catalog
	domainSecurity   toolDomain = "security"   // security scans, CVEs, hardening, FIM, audits
	domainInfra      toolDomain = "infra"      // composite alias: docker + kubernetes
	domainNetwork    toolDomain = "network"    // cloudflare, VPN, firewall, net_diag
	domainAutomation toolDomain = "automation" // composite alias: ansible + terraform + gateway/vault
	domainRepo       toolDomain = "repo"       // cloned git repositories
)

var agentDomainNames = []string{
	"core", "host", "kubernetes", "docker", "ansible", "terraform", "security",
	"infra", "network", "automation", "repo", // short/composite names kept for existing callers
	"compute_systemd", "docker_kubernetes", "network_vpn_cloudflare", "automation_git_iac", "security_audit",
}

// canonicalDomain maps a requested domain name (short or descriptive) to the internal domain. The
// descriptive names are the ADR 0082 domain modules; the short names are kept for existing callers.
func canonicalDomain(name string) toolDomain {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "core":
		return domainCore
	case "compute_systemd", "host":
		return domainHost
	case "kubernetes", "kube", "k8s":
		return domainKubernetes
	case "docker":
		return domainDocker
	case "ansible":
		return domainAnsible
	case "terraform", "tf":
		return domainTerraform
	case "docker_kubernetes", "infra":
		return domainInfra
	case "network_vpn_cloudflare", "network":
		return domainNetwork
	case "automation_git_iac", "automation":
		return domainAutomation
	case "security_audit", "security":
		return domainSecurity
	case "repo":
		return domainRepo
	}
	return ""
}

// agentToolDomain classifies a tool by name. Kept in one place so a new tool gets a domain without
// touching the ten registration files; unclassified tools fall into core and stay always available.
func agentToolDomain(name string) toolDomain {
	switch {
	case name == "find_tools", name == "set_tool_domain",
		name == "list_hosts", name == "get_host_state", name == "list_alerts", name == "inspect_host",
		name == "read_file", name == "fleet_search", name == "exec_command", name == "ssh_batch_inspect",
		// The two cluster summaries answer aggregate questions in one call, so they stay loaded in every domain.
		name == "kube_workload_summary", name == "kube_cluster_summary",
		strings.HasPrefix(name, "memory_"):
		return domainCore
	case strings.HasPrefix(name, "systemd_"), name == "host_info", name == "list_dir", name == "disk_usage",
		name == "inventory_scan", name == "alert_ack", strings.HasPrefix(name, "pkg_"),
		strings.HasPrefix(name, "file_"), strings.HasPrefix(name, "transfer_"), name == "ssh_keys":
		return domainHost
	case strings.HasPrefix(name, "docker_security"), strings.HasPrefix(name, "security_"),
		name == "vuln_status", name == "get_exposed_cves", strings.HasPrefix(name, "account_audit"), name == "fleet_keys",
		strings.HasPrefix(name, "iac_"), name == "fim_diff":
		return domainSecurity
	case strings.HasPrefix(name, "kube_"), strings.HasPrefix(name, "k8s_"):
		return domainKubernetes
	case strings.HasPrefix(name, "docker_"), name == "dockerhub_search":
		return domainDocker
	case strings.HasPrefix(name, "cf_"), name == "vpn_networks", name == "vpn_network_action", name == "vpn_host_status", name == "net_diag",
		name == "firewall_action", name == "domain_config_remove", name == "fleet_forwards":
		return domainNetwork
	case strings.HasPrefix(name, "ansible_"):
		return domainAnsible
	case strings.HasPrefix(name, "tf_"), strings.HasPrefix(name, "terraform_"):
		return domainTerraform
	case name == "gateway_cli", name == "gateway_cli_install", name == "list_vault_keys", name == "trigger_env_sync":
		return domainAutomation
	case strings.HasPrefix(name, "repo_"):
		return domainRepo
	default:
		return domainCore
	}
}

// agentDomainForContext maps the active side-nav page to a tool domain. An empty context means no page
// information (API callers, older clients): advertise everything. Unknown pages stay on the hosts domain.
func agentDomainForContext(page string) toolDomain {
	switch strings.ToLower(strings.TrimSpace(page)) {
	case "":
		return domainAll
	case "kube", "kubernetes":
		return domainKubernetes
	case "docker":
		return domainDocker
	case "ansible":
		return domainAnsible
	case "terraform":
		return domainTerraform
	case "cloudflare":
		return domainNetwork
	case "security":
		return domainSecurity
	case "repos":
		return domainRepo
	case "secrets":
		return domainAutomation
	case "notes":
		return domainCore // notes_* tools are core
	default:
		return domainHost
	}
}

// domainIncludes reports whether a tool belonging to toolDom should be offered when active is activeDom.
func domainIncludes(active, toolDom toolDomain) bool {
	if active == domainAll || toolDom == domainCore || toolDom == active {
		return true
	}
	switch active {
	case domainInfra:
		return toolDom == domainDocker || toolDom == domainKubernetes
	case domainAutomation:
		return toolDom == domainAnsible || toolDom == domainTerraform
	case domainAnsible, domainTerraform:
		return toolDom == domainAutomation
	}
	return false
}

// agentToolSpecsFor returns the tool definitions advertised to the model. domainAll keeps the full list
// (backward compatible); a concrete domain offers only core tools plus that domain's tools.
func agentToolSpecsFor(domain toolDomain) []llmToolSpec {
	specs := make([]llmToolSpec, 0, len(agentTools))
	for _, t := range agentTools {
		if !domainIncludes(domain, agentToolDomain(t.Name)) {
			continue
		}
		specs = append(specs, llmToolSpec{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	// External MCP tools are few and chosen by the operator, so they are offered in every domain.
	for _, t := range mcpExtTools() {
		specs = append(specs, llmToolSpec{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	return specs
}

// toolFindTools and toolSetDomain are the cross-domain fallback: the model can discover a tool outside
// the active domain by keyword, then load that domain for the next model call.
func toolFindTools(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	q, _ := args["query"].(string)
	q = strings.TrimSpace(q)
	terms := strings.Fields(strings.ToLower(q))
	if len(terms) == 0 {
		return "", fmt.Errorf("query is required")
	}
	type hit struct {
		tool  agentTool
		score int
	}
	var hits []hit
	for _, t := range agentTools {
		if t.Name == "find_tools" || t.Name == "set_tool_domain" {
			continue
		}
		if score := agentToolScore(t, terms); score > 0 {
			hits = append(hits, hit{t, score})
		}
	}
	if len(hits) == 0 {
		return "no tool matches " + q, nil
	}
	slices.SortStableFunc(hits, func(a, b hit) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return strings.Compare(a.tool.Name, b.tool.Name)
	})
	var b strings.Builder
	b.WriteString("name\tdomain\tdescription\n")
	for _, h := range hits {
		b.WriteString(h.tool.Name + "\t" + string(agentToolDomain(h.tool.Name)) + "\t" + clipTo(h.tool.Description, 160) + "\n")
	}
	return b.String(), nil
}

// agentToolScore ranks a tool for find_tools. A query term found in the name or keywords is worth 3, one found only
// in the description is worth 1. Terms that match nothing add nothing, so a multi-word query still finds its tools.
func agentToolScore(t agentTool, terms []string) int {
	name := strings.ToLower(t.Name)
	index := strings.ToLower(strings.Join(t.keywords, " "))
	desc := strings.ToLower(t.Description)
	score := 0
	for _, term := range terms {
		switch {
		case strings.Contains(name, term), strings.Contains(index, term):
			score += 3
		case strings.Contains(desc, term):
			score++
		}
	}
	return score
}

// agentDomainKey carries a pointer to the conversation's active domain through the request, so the
// set_tool_domain meta-tool can widen it for the next model call in the same turn.
type agentDomainKey struct{}

func toolSetDomain(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	d, _ := args["domain"].(string)
	td := canonicalDomain(d)
	if td == "" {
		return "", fmt.Errorf("unknown domain %q", d)
	}
	if p, ok := r.Context().Value(agentDomainKey{}).(*toolDomain); ok && p != nil {
		*p = td
	}
	names := make([]string, 0, len(agentTools))
	for _, t := range agentTools {
		if domainIncludes(td, agentToolDomain(t.Name)) {
			names = append(names, t.Name)
		}
	}
	return "active domain: " + string(td) + "\navailable tools: " + strings.Join(names, ", "), nil
}

// callAgentTool runs one tool and returns its result text. A failure is reported as an error result.
// Every call emits a telemetry event (start, then duration/status) to the ADR-0030 Activity Console.
func (s *Server) callAgentTool(r *http.Request, name string, args map[string]interface{}) (string, bool) {
	tool := findAgentTool(name)
	if tool == nil {
		logger.Warn("agent", name, "tool call failed", "tool", name, "status", "error", "error", "unknown tool")
		return "unknown tool: " + name, true
	}
	raw, _ := json.Marshal(args)
	params := clipTo(string(raw), 300)
	started := time.Now()
	tier := riskTierOfTool(name, args)
	gate := tool.gate
	logger.Info("agent", name, "tool call started", "tool", name, "event", "start", "params", params,
		"domain", string(agentToolDomain(name)), "risk_tier", string(tier), "gate", gate)
	// The gate mark lets loopback refuse a change that skipped agentGate. Every call is audited, reads included.
	ctx := context.WithValue(r.Context(), gateKey{}, new(bool))
	if p, ok := r.Context().Value(agentDomainKey{}).(*toolDomain); ok && p != nil {
		ctx = context.WithValue(ctx, agentDomainKey{}, p)
	}
	out, err := "", checkArgs(tool.InputSchema, args)
	if err == nil {
		out, err = tool.run(s, r.WithContext(ctx), args)
	}
	attrs := []any{"tool", name, "params", params, "duration_ms", time.Since(started).Milliseconds(),
		"domain", string(agentToolDomain(name)), "risk_tier", string(tier), "gate", gate}
	if err == nil {
		attrs = append(attrs, "status", "success")
		logger.Info("agent", name, "tool call finished", attrs...)
		// Every tool output passes through the redaction filter before reaching the LLM.
		return agentRedactText(out), false
	}
	attrs = append(attrs, "status", "error", "error", err.Error())
	logger.Warn("agent", name, "tool call failed", attrs...)
	return agentRedactText(strings.TrimSpace(out + "\nERROR: " + err.Error())), true
}

// agentToolSpecs exposes the tools to the in-process agent.
func agentToolSpecs() []llmToolSpec {
	specs := make([]llmToolSpec, 0, len(agentTools))
	for _, t := range agentTools {
		specs = append(specs, llmToolSpec{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	return specs
}

// findAgentTool returns the tool with that name, or nil.
func findAgentTool(name string) *agentTool {
	for i := range agentTools {
		if agentTools[i].Name == name {
			return &agentTools[i]
		}
	}
	for _, t := range mcpExtTools() {
		if t.Name == name {
			return &t
		}
	}
	return nil
}

// ---------------------------------------------------------------- argument helpers

// checkArgs enforces the advertised schema (required, unknown names, basic types, enum), so a wrong call gets a
// clear error instead of a silently ignored or zero-valued argument. null counts as omitted.
func checkArgs(sc, args map[string]interface{}) error {
	req, _ := sc["required"].([]string)
	for _, k := range req {
		if args[k] == nil {
			return fmt.Errorf("%s is required", k)
		}
	}
	props, _ := sc["properties"].(map[string]interface{})
	for k, v := range args {
		p, known := props[k].(map[string]interface{})
		if !known {
			return fmt.Errorf("unknown argument %q", k)
		}
		if v == nil {
			continue
		}
		ok := true
		switch p["type"] {
		case "string":
			_, ok = v.(string)
		case "boolean":
			_, ok = v.(bool)
		case "integer":
			f, isNum := v.(float64)
			ok = isNum && f == float64(int64(f))
		case "array":
			_, ok = v.([]interface{})
		case "object":
			_, ok = v.(map[string]interface{})
		}
		if !ok {
			return fmt.Errorf("%s must be of type %s", k, p["type"])
		}
		if enum, isEnum := p["enum"].([]string); isEnum && !slices.Contains(enum, v.(string)) {
			return fmt.Errorf("%s must be one of: %s", k, strings.Join(enum, ", "))
		}
	}
	return nil
}

func argHost(args map[string]interface{}) (int64, error) {
	f, ok := args["host_id"].(float64)
	if !ok || f < 1 || f != float64(int64(f)) {
		return 0, fmt.Errorf("host_id (integer) is required")
	}
	return int64(f), nil
}

func argStr(args map[string]interface{}, k string) string {
	v, _ := args[k].(string)
	return strings.TrimSpace(v)
}

// jsonText is compact: indentation only cost tokens, and every result stays in the conversation.
func jsonText(v interface{}) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

var tsvClean = strings.NewReplacer("\t", " ", "\n", " ", "\r", " ")

// tsvLine writes one tab-separated row. Tabs and line breaks inside a value become spaces, so a value read from a
// host cannot forge a row.
func tsvLine(b *strings.Builder, cols ...interface{}) {
	for i, c := range cols {
		if i > 0 {
			b.WriteByte('\t')
		}
		b.WriteString(tsvClean.Replace(fmt.Sprint(c)))
	}
	b.WriteByte('\n')
}

// ---------------------------------------------------------------- read tools

func toolListHosts(s *Server, _ *http.Request, _ map[string]interface{}) (string, error) {
	hosts, err := s.db.ListHosts()
	if err != nil {
		return "", err
	}
	var b strings.Builder // 40% of the indented JSON size, and this list is read in nearly every conversation
	tsvLine(&b, "id", "name", "address", "status", "os", "uptime", "cpu_load", "ram_used_bytes", "ram_total_bytes", "disk_used_bytes", "disk_total_bytes", "provider", "region", "environment")
	for _, h := range hosts {
		tsvLine(&b, h.ID, h.Name, fmt.Sprintf("%s@%s:%d", h.User, h.Host, h.Port), h.Status, h.OSInfo, h.Uptime, h.CPULoad, h.RAMUsedBytes, h.RAMTotalBytes, h.DiskUsedBytes, h.DiskTotalBytes, h.Provider, h.Region, h.Environment)
	}
	return b.String(), nil
}

func toolHostState(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	h, err := s.db.GetHost(id)
	if err != nil || h == nil {
		return "", fmt.Errorf("host not found")
	}
	rules, _ := s.db.ListDesiredRules(id)
	actual, _ := s.db.ListActualItems(id)
	incidents, _ := s.db.ListIncidents(id, 10)
	return jsonText(map[string]interface{}{
		"host":             map[string]interface{}{"id": h.ID, "name": h.Name, "status": h.Status, "os": h.OSInfo, "kernel": h.Kernel, "uptime": h.Uptime, "cpu_load": h.CPULoad, "failed_logins": h.FailedLoginsCount, "last_inspected": h.LastInspected},
		"rules":            rules,
		"actual":           actual,
		"recent_incidents": incidents,
	})
}

func toolListAlerts(s *Server, _ *http.Request, _ map[string]interface{}) (string, error) {
	a, err := s.db.ListActiveAlerts()
	if err != nil {
		return "", err
	}
	if len(a) > 50 {
		a = a[:50]
	}
	return jsonText(a)
}

// toolFleetSearch answers from stored inventory only (no SSH), the same data as GET /api/search.
func toolFleetSearch(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	q := argStr(args, "query")
	if n := utf8.RuneCountInString(q); n < 2 || n > 100 {
		return "", fmt.Errorf("query must be 2 to 100 characters")
	}
	kind := argStr(args, "kind")
	if kind == "" {
		kind = store.FleetSearchAll
	}
	if !store.FleetKindValid(kind) {
		return "", fmt.Errorf("unknown search kind: %s", kind)
	}
	limit := 50
	if f, ok := args["limit"].(float64); ok {
		if f < 1 {
			return "", fmt.Errorf("limit must be a positive number")
		}
		limit = int(min(f, 200))
	}
	res, err := s.db.SearchFleet(q, kind, limit)
	if err != nil {
		return "", err
	}
	return jsonText(res)
}

func toolSystemdList(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	svcs, supported, err := s.inspector.ListSystemdServices(id)
	if err != nil {
		return "", err
	}
	if !supported {
		return "systemd is not the init system on this host", nil
	}
	only, _ := args["only_problems"].(bool)
	return systemdRows(svcs, only, argStr(args, "filter")), nil
}

// systemdRows renders the units that pass only (failed or in load error) and filter (name or description).
func systemdRows(svcs []inspector.SystemdService, only bool, filter string) string {
	filter = strings.ToLower(filter)
	var b strings.Builder
	tsvLine(&b, "unit", "load", "active", "sub", "enabled", "description")
	n := 0
	for _, v := range svcs {
		if only && v.Active != "failed" && v.Load != "error" {
			continue
		}
		if !strings.Contains(strings.ToLower(v.Name), filter) && !strings.Contains(strings.ToLower(v.Description), filter) {
			continue
		}
		tsvLine(&b, v.Name, v.Load, v.Active, v.Sub, v.Enabled, v.Description)
		n++
	}
	if n == 0 {
		return "no matching units"
	}
	return b.String()
}

func toolSystemdDetail(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	eo, _ := args["errors_only"].(bool)
	d, err := s.inspector.SystemdDetail(id, argStr(args, "unit"), eo, false)
	if err != nil {
		return "", err
	}
	return jsonText(d)
}

func toolDockerList(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	c, err := s.inspector.ListDockerContainers(id)
	if err != nil {
		return "", err
	}
	return jsonText(c)
}

func toolDockerLogs(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	tail, _ := args["tail"].(float64)
	out, err := s.inspector.DockerLogs(id, argStr(args, "container"), int(tail))
	return tailOf(out, agentMaxResultBytes-8), err // the newest lines matter
}

func toolSecurityStatus(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	scan, err := s.db.GetSecurityScan(id)
	if err != nil {
		return "", err
	}
	if scan == nil {
		return "no security scan yet; run security_scan", nil
	}
	findings := scan.Findings
	if len(findings) > 25 {
		findings = findings[:25]
	}
	var bad []interface{}
	for _, c := range scan.Hardening {
		if c.Status != "pass" {
			bad = append(bad, c)
		}
	}
	return jsonText(map[string]interface{}{
		"scanned_at": scan.ScannedAt, "status": scan.Status, "package_manager": scan.PackageManager,
		"pending_security": scan.PendingSecurity, "pending_total": scan.PendingTotal, "severity": scan.Severity,
		"reboot_required": scan.RebootRequired, "findings_first_25": findings, "hardening_not_passing": bad, "notes": scan.Notes, "error": scan.Error,
	})
}

// agentSecretPathRe matches files whose content is a credential. shortcut: name based, so a secret stored under
// an unremarkable name can still be read; exec_command is gated by the operator for anything beyond this.
var agentSecretPathRe = regexp.MustCompile(`(?i)(^/etc/(shadow|gshadow|sudoers)(\.|$|/)|/\.ssh/|/id_(rsa|dsa|ecdsa|ed25519)|\.(pem|key|p12|pfx|kdbx)$|/\.env(\.(local|prod|production|dev|development|staging|stage|test))?$|/\.(netrc|pgpass|git-credentials|my\.cnf|htpasswd|vault-token)$|/\.aws/|/\.docker/config\.json$|/\.gnupg/|/\.kube/|^/etc/rancher/[^/]+/[^/]+\.yaml$|^/etc/kubernetes/[^/]+\.conf$|^/proc/[^/]+/environ$|^/etc/wireguard/)`)

func toolReadFile(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	p := argStr(args, "path")
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\n") {
		return "", fmt.Errorf("path must be absolute")
	}
	off := argInt(args, "offset")
	if off < 0 {
		return "", fmt.Errorf("offset must be 0 or more")
	}
	if agentSecretPathRe.MatchString(path.Clean(p)) {
		return "", fmt.Errorf("refusing to read a secret file")
	}
	// Resolve symlinks first so a link cannot point past the check.
	stdout, stderr, code, err := s.inspector.ExecShell(id, "readlink -f -- "+shq(p), 15*time.Second)
	real := strings.TrimSpace(stdout)
	if err != nil || code != 0 || real == "" {
		return "", fmt.Errorf("cannot resolve %s: %s", p, strings.TrimSpace(stderr))
	}
	if agentSecretPathRe.MatchString(real) {
		return "", fmt.Errorf("refusing to read a secret file")
	}
	stdout, stderr, code, err = s.inspector.ExecShell(id, fmt.Sprintf("tail -c +%d -- %s | head -c %d", off+1, shq(real), agentReadChunk), 20*time.Second)
	if err != nil {
		return "", err
	}
	// The pipe's status is head's, so a tail that could not read shows only as empty output plus stderr.
	if code != 0 || (stdout == "" && strings.TrimSpace(stderr) != "") {
		return "", fmt.Errorf("%s", strings.TrimSpace(stderr))
	}
	out := redactSecrets(stdout)
	if len(stdout) == agentReadChunk {
		out += fmt.Sprintf("\n…[more: call again with offset=%d]", off+agentReadChunk)
	}
	return out, nil
}

func shq(s string) string { return shellQuote(s) }

// ---------------------------------------------------------------- mutating tools

// gateKey marks, per tool call, that agentGate let a change through. loopback refuses every non-GET request
// without it, so a tool that forgets its gate cannot change anything through the UI handlers.
type gateKey struct{}

func gatePassed(ctx context.Context) bool {
	p, _ := ctx.Value(gateKey{}).(*bool)
	return p != nil && *p
}

func (s *Server) agentGate(r *http.Request, hostID int64, tool, summary string, gate int) error {
	h, err := s.db.GetHost(hostID)
	if err != nil || h == nil {
		return fmt.Errorf("host not found")
	}
	return s.agentGateAs(r, hostID, h.Name, tool, summary, gate)
}

// agentGateAs asks (or skips, per mode and grants) for one action. hostID 0 means a scope without a host
// (Terraform, Ansible); label is what the approval card shows.
func (s *Server) agentGateAs(r *http.Request, hostID int64, label, tool, summary string, gate int) error {
	if len(summary) > agentSummaryMax {
		return fmt.Errorf("this action is too large to show the operator in full (%d bytes, max %d): split it", len(summary), agentSummaryMax)
	}
	// A step of an approved plan passes its one tool here: the operator approved the whole plan on its card.
	if g, ok := planGrantFor(r, tool); ok {
		logger.Info("agent", label, fmt.Sprintf("%s covered by approved plan %s: %s", tool, g.PlanID, summary))
		if p, _ := r.Context().Value(gateKey{}).(*bool); p != nil {
			*p = true
		}
		return nil
	}
	ap := &agentApproval{HostID: hostID, HostName: label, Tool: tool, Summary: summary}
	ok, why := s.agentApprove(r, ap, gate)
	if !ok {
		logger.Warn("agent", label, fmt.Sprintf("%s not run (%s): %s", tool, why, summary))
		return fmt.Errorf("%s", why)
	}
	logger.Info("agent", label, fmt.Sprintf("running %s: %s", tool, summary))
	if p, _ := r.Context().Value(gateKey{}).(*bool); p != nil {
		*p = true
	}
	return nil
}

func toolSystemdAction(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	action := argStr(args, "action")
	var units []string
	if u := argStr(args, "unit"); u != "" {
		units = append(units, u)
	}
	list, _ := args["units"].([]interface{})
	for _, v := range list {
		u, _ := v.(string)
		units = append(units, strings.TrimSpace(u))
	}
	if action == "daemon-reload" {
		units = []string{""}
	}
	if len(units) == 0 {
		return "", inspector.ErrSystemdInvalidUnit
	}
	if len(units) > agentSystemdBatchMax {
		return "", fmt.Errorf("at most %d units per call", agentSystemdBatchMax)
	}
	for _, u := range units {
		if action != "daemon-reload" && !inspector.ValidSystemdUnit(u) {
			return "", fmt.Errorf("%q: %w", u, inspector.ErrSystemdInvalidUnit)
		}
	}
	summary := strings.TrimSpace("systemctl " + action + " " + strings.Join(units, " "))
	if err := s.agentGate(r, id, "systemd_action", summary, 1); err != nil {
		return "", err
	}
	// One call per unit, as in the UI. The deadline keeps a slow batch inside the tool timeout: a call that
	// times out there would look failed to the agent while its actions still ran.
	results, failed, deadline := []*inspector.SystemdActionResult{}, []string{}, time.Now().Add(agentExecTimeout)
	for i, u := range units {
		if time.Now().After(deadline) {
			err = fmt.Errorf("time limit reached, not run: %s", strings.Join(units[i:], " "))
			break
		}
		res, e := s.inspector.SystemdAction(id, u, action)
		if e != nil { // SSH or a refused unit: the rest would fail the same way, or must not run unseen
			err = fmt.Errorf("%s %s: %v; not run: %s", action, u, e, strings.Join(units[i+1:], " "))
			break
		}
		results = append(results, res)
		if !res.Succeeded() {
			failed = append(failed, u)
		}
	}
	out := ""
	if len(results) > 0 {
		out, _ = jsonText(results)
	}
	if err == nil && len(failed) > 0 {
		err = fmt.Errorf("%s failed for: %s", action, strings.TrimSpace(strings.Join(failed, " ")))
	}
	return out, err
}

const agentSystemdBatchMax = 20

func toolDockerAction(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	name, action := argStr(args, "container"), argStr(args, "action")
	if action != "start" && action != "stop" && action != "restart" {
		return "", fmt.Errorf("action must be start, stop or restart")
	}
	if !inspector.ValidDockerName(name) {
		return "", fmt.Errorf("invalid container name")
	}
	if err := s.agentGate(r, id, "docker_action", "docker "+action+" "+name, 1); err != nil {
		return "", err
	}
	return s.inspector.DockerContainerOp(id, name, action, inspector.DockerContainerOpts{})
}

func toolInspect(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	if err := s.agentGate(r, id, "inspect_host", "re-run inspection", 1); err != nil {
		return "", err
	}
	if err := s.inspector.InspectHost(id); err != nil {
		return "", err
	}
	return toolHostState(s, r, args)
}

func toolSecurityScan(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	if err := s.agentGate(r, id, "security_scan", "run security scan", 1); err != nil {
		return "", err
	}
	if err := s.inspector.ScanSecurity(id); err != nil {
		return "", err
	}
	return toolSecurityStatus(s, r, args)
}

func toolExec(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	cmd := strings.TrimSpace(argStr(args, "command"))
	if cmd == "" || len(cmd) > 8192 {
		return "", fmt.Errorf("command is required (max 8192 bytes)")
	}
	// The operator card is the human-in-the-loop decision. A destructive command cannot reach the
	// inspector without the approval token that this gate grants.
	if err := s.agentGate(r, id, "exec_command", cmd, 2); err != nil {
		return "", err
	}
	ctx, cancel := contextTimeout(r, agentExecTimeout)
	defer cancel()
	if inspector.ClassifyAgentCommand(cmd) == riskDestructive {
		ctx = withDestructiveApproval(ctx, cmd)
	}
	stdout, stderr, code, err := s.inspector.ExecShellContext(ctx, id, cmd, agentExecTimeout, inspector.DefaultAgentExecLimits())
	if err != nil {
		return "", err
	}
	inspector.TrackSessionCD(ctx, id, cmd, code)
	// The inspector already compresses both streams (dedupe + redact + head/tail cap with metadata);
	// keep its output whole here so the announced truncation marker survives.
	out := fmt.Sprintf("exit code: %d\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	if code != 0 {
		return out, fmt.Errorf("command exited %d", code)
	}
	return out, nil
}

// toolBatchInspect runs several probes in one SSH round-trip. It is gate 2: the operator approves the
// whole batch, because the commands are model-written shell and the read-only classifier is a denylist.
func toolBatchInspect(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	raw, _ := args["commands"].([]interface{})
	if len(raw) == 0 {
		return "", fmt.Errorf("commands is required (a non-empty array of read-only shell commands)")
	}
	commands := make([]string, 0, len(raw))
	for _, v := range raw {
		c, _ := v.(string)
		c = strings.TrimSpace(c)
		if c == "" {
			return "", fmt.Errorf("commands must not contain empty strings")
		}
		commands = append(commands, c)
	}
	var labels []string
	if rawLabels, ok := args["labels"].([]interface{}); ok {
		for _, v := range rawLabels {
			l, _ := v.(string)
			labels = append(labels, l)
		}
	}
	if err := s.agentGate(r, id, "ssh_batch_inspect", strings.Join(commands, "\n"), 2); err != nil {
		return "", err
	}
	ctx, cancel := contextTimeout(r, agentExecTimeout)
	defer cancel()
	out, err := s.inspector.BatchInspect(ctx, id, commands, labels, agentExecTimeout, inspector.DefaultAgentExecLimits())
	if err != nil {
		return "", err
	}
	return out, nil
}

func contextTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}
