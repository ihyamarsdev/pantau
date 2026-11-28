package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"pantau/internal/inspector"
	"pantau/internal/terraform"
)

// Agent tools for Docker, Kubernetes, Ansible and Terraform (ADR-0066).
//
// Docker goes straight to the inspector, like the host tools. Kubernetes, Ansible and Terraform call the same HTTP
// handlers the UI uses, in-process (loopback below), so their rules apply unchanged: Kubernetes read-only mode,
// Ansible/Terraform gates, workspace locks, plan policy checks, approval comments.
//
// Gates: 1 routine, 2 high impact (drain, compose down), 3 infrastructure change (terraform apply, ansible real run,
// kubectl apply): gate 3 is never auto-approved and never covered by a session grant.

func init() { agentTools = append(agentTools, infraTools...) }

const (
	gateRoutine = 1
	gateHigh    = 2
	gateInfra   = 3
	logTail     = 12 << 10
)

var (
	pTarget  = map[string]interface{}{"type": "integer", "description": "Fallback to cluster: target_id from kube_targets, or a host id from list_hosts that runs kubectl"}
	pCluster = map[string]interface{}{"type": "string", "description": "Cluster name exactly as listed by kube_targets (case-insensitive)"}
	pNS      = map[string]interface{}{"type": "string", "description": "Kubernetes namespace"}
	pRunID   = map[string]interface{}{"type": "integer"}
	pWS      = map[string]interface{}{"type": "integer", "description": "Terraform workspace id from tf_workspaces"}
	pPB      = map[string]interface{}{"type": "integer", "description": "Ansible playbook id from ansible_playbooks"}
	str      = map[string]interface{}{"type": "string"}
)

var infraTools = []agentTool{
	// ---- Docker
	{Name: "docker_inspect", Description: "Detailed state of one container: exit code, OOM, restarts, health, ports, mounts, networks. Secret-looking env values are masked.",
		InputSchema: schema([]string{"host_id", "container"}, map[string]interface{}{"host_id": pHost, "container": pName}), run: toolDockerInspect},
	{Name: "docker_info", Description: "Docker overview of a host: what = stats (CPU/memory per container), images, stacks (Compose projects with status), volumes or networks.",
		InputSchema: schema([]string{"host_id", "what"}, map[string]interface{}{"host_id": pHost, "what": map[string]interface{}{"type": "string", "enum": []string{"stats", "images", "stacks", "volumes", "networks"}}}), run: toolDockerInfo},
	{Name: "docker_stack_file", Description: "The compose file of a Compose stack (from docker_info stacks). Secret-looking values are masked.",
		InputSchema: schema([]string{"host_id", "stack"}, map[string]interface{}{"host_id": pHost, "stack": str}), run: toolDockerStackFile},
	{Name: "docker_stack_action", Description: "Compose action on a stack: up, start, stop, restart, pull (routine) or down, recreate, update (high impact). May wait for operator approval.", gate: gateHigh,
		InputSchema: schema([]string{"host_id", "stack", "action"}, map[string]interface{}{"host_id": pHost, "stack": str, "action": map[string]interface{}{"type": "string", "enum": []string{"up", "start", "stop", "restart", "pull", "down", "recreate", "update"}}}), run: toolDockerStackAction},

	// ---- Kubernetes
	{Name: "kube_targets", Description: "Kubernetes clusters by the name the operator gave them in Pantau (registered clusters and k3s/RKE2 clusters reached over SSH, one row each), with access mode (full, no-exec, read-only). Pass that name as cluster to the other kube_* tools.",
		InputSchema: schema(nil, map[string]interface{}{}), run: toolKubeTargets},
	{Name: "kube_get", Description: "List Kubernetes objects. Pass kind (comma-separated, e.g. deployments,statefulsets,daemonsets,cronjobs,jobs,pods) to list several kinds in one call: compact rows with name, namespace, status, ready, age and restarts, plus total_count, by_kind, by_namespace and truncated. namespace '*' or 'all' (or empty) means every namespace; summary_only returns counts and names; unhealthy_only keeps only problem objects. Legacy what = nodes, namespaces, workloads, pods, services, events, ingresses, configmaps, pvcs, pvs, jobs or cronjobs. To count workloads or summarize a cluster, prefer kube_workload_summary or kube_cluster_summary (one call). If you still use kube_get, use namespace='*' and summary_only=true; NEVER call kube_get once per namespace.",
		InputSchema: schema(nil, map[string]interface{}{"cluster": pCluster, "target_id": pTarget, "what": map[string]interface{}{"type": "string", "enum": []string{"nodes", "namespaces", "workloads", "pods", "services", "events", "ingresses", "configmaps", "pvcs", "pvs", "jobs", "cronjobs"}}, "kind": map[string]interface{}{"type": "string", "description": "Comma-separated kinds: deployments, statefulsets, daemonsets, cronjobs, jobs, pods, services, ingresses, configmaps, pvcs, pvs, nodes, namespaces"}, "namespace": pNS, "summary_only": map[string]interface{}{"type": "boolean"}, "unhealthy_only": map[string]interface{}{"type": "boolean"}, "label_selector": str, "field_selector": str, "limit": map[string]interface{}{"type": "integer", "description": "rows, default 50, max 200"}}), run: toolKubeGet},
	{Name: "kube_workload_summary", Description: "Count Kubernetes workloads (Deployments, StatefulSets, DaemonSets, CronJobs, Jobs) on one cluster in ONE read-only call, across all namespaces or one namespace: totals, ready and unhealthy counts, a per-namespace breakdown and up to 25 unhealthy objects. Use it first for any count or 'which namespace has problems' question. include_pods adds pod counts, include_names adds a short list (limit), refresh skips the 25-second cache.",
		InputSchema: schema(nil, map[string]interface{}{"cluster": pCluster, "target_id": pTarget, "namespace": pNS, "include_pods": map[string]interface{}{"type": "boolean"}, "include_names": map[string]interface{}{"type": "boolean"}, "limit": map[string]interface{}{"type": "integer", "description": "names returned with include_names, default 50, max 200"}, "refresh": map[string]interface{}{"type": "boolean"}}),
		keywords:    kubeSummaryKeywords, run: toolKubeWorkloadSummary},
	{Name: "kube_cluster_summary", Description: "Overview of one Kubernetes cluster in ONE read-only call: node Ready and NotReady counts, namespace, workload, service, ingress and PVC counts, and up to 25 active problems (NotReady nodes, unhealthy workloads, Pending or Lost claims). Use it for 'how is the cluster' questions. refresh skips the 25-second cache.",
		InputSchema: schema(nil, map[string]interface{}{"cluster": pCluster, "target_id": pTarget, "refresh": map[string]interface{}{"type": "boolean"}}),
		keywords:    kubeSummaryKeywords, run: toolKubeClusterSummary},
	{Name: "kube_describe", Description: "kubectl describe for one object (secret-looking values masked).",
		InputSchema: schema([]string{"kind", "name"}, map[string]interface{}{"cluster": pCluster, "target_id": pTarget, "kind": map[string]interface{}{"type": "string", "description": "pod, deployment, node, service, ..."}, "namespace": pNS, "name": str}), run: toolKubeDescribe},
	{Name: "kube_logs", Description: "Last lines of a pod's logs.",
		InputSchema: schema([]string{"namespace", "pod"}, map[string]interface{}{"cluster": pCluster, "target_id": pTarget, "namespace": pNS, "pod": str, "container": str, "tail": map[string]interface{}{"type": "integer", "description": "lines, default 100"}}), run: toolKubeLogs},
	{Name: "kube_diff", Description: "Preview what kubectl apply of a manifest would change (read-only).",
		InputSchema: schema([]string{"yaml"}, map[string]interface{}{"cluster": pCluster, "target_id": pTarget, "yaml": str}), run: toolKubeDiff},
	{Name: "kube_action", Description: "scale (deployment/statefulset, needs replicas), restart (rollout restart of deployment/statefulset/daemonset), delete (kind pod only), cordon, uncordon, drain (node). Drain is high impact. Refused when the target is read-only. May wait for operator approval.", gate: gateHigh,
		InputSchema: schema([]string{"op", "kind", "name"}, map[string]interface{}{"cluster": pCluster, "target_id": pTarget, "op": map[string]interface{}{"type": "string", "enum": []string{"scale", "restart", "delete", "cordon", "uncordon", "drain"}}, "kind": str, "namespace": pNS, "name": str, "replicas": map[string]interface{}{"type": "integer"}}), run: toolKubeAction},
	{Name: "kube_apply", Description: "kubectl apply a YAML manifest. Always waits for explicit operator approval, every time. Run kube_diff first. Refused when the target is read-only.", gate: gateInfra,
		InputSchema: schema([]string{"yaml"}, map[string]interface{}{"cluster": pCluster, "target_id": pTarget, "yaml": str}), run: toolKubeApply},
	{Name: "kube_export_workloads", Description: "Export clean Kubernetes workloads from a namespace (stripping cluster runtime metadata, replacing Secret data with {{ vault.SECRET_<NAME>_<KEY> }}, and detecting GKE-to-EKS migration findings).",
		InputSchema: schema([]string{"namespace"}, map[string]interface{}{"cluster": pCluster, "target_id": pTarget, "namespace": str, "kinds": str, "names": str}), run: toolKubeExportWorkloads},
	{Name: "kube_manifests", Description: "List or get saved Kubernetes manifests (raw YAML, Kustomize, Helm) and kubectl/helm CLI status.",
		InputSchema: schema(nil, map[string]interface{}{"id": map[string]interface{}{"type": "integer"}}), run: toolKubeManifests},
	{Name: "kube_manifest_save", Description: "Create or update a saved Kubernetes manifest (raw, kustomize, or helm) in one batch call. Always use {{ vault.KEY }} for secrets.", gate: gateInfra,
		InputSchema: schema([]string{"name", "engine"}, map[string]interface{}{"name": str, "description": str, "engine": str, "source_type": str, "files": map[string]interface{}{"type": "object"}, "helm_chart": str, "helm_repo_url": str, "helm_version": str, "helm_release_name": str, "default_namespace": str}), run: toolKubeManifestSave},
	{Name: "kube_manifest_exec", Description: "Execute render, dry_run, apply, or rollback on a saved Kubernetes manifest. render/dry_run are read-only; apply/rollback require approval and are forbidden on read-only clusters.", gate: gateInfra,
		InputSchema: schema([]string{"manifest_id", "action"}, map[string]interface{}{"manifest_id": map[string]interface{}{"type": "integer"}, "cluster": pCluster, "target_id": pTarget, "namespace": str, "action": str, "revision": map[string]interface{}{"type": "integer"}}), run: toolKubeManifestExec},

	// ---- Ansible
	{Name: "ansible_playbooks", Description: "List Ansible playbooks, or with playbook_id show one (inline source, extra vars, survey).",
		InputSchema: schema(nil, map[string]interface{}{"playbook_id": pPB}), run: toolAnsiblePlaybooks},
	{Name: "ansible_run", Description: "Run a playbook on hosts. mode: syntax, check (dry run), diff (dry run with diff) or run (changes hosts). Real runs always wait for explicit operator approval, every time: do a check run first. Returns a run id; read progress with ansible_runs.", gate: gateInfra,
		InputSchema: schema([]string{"playbook_id", "mode"}, map[string]interface{}{"playbook_id": pPB, "mode": map[string]interface{}{"type": "string", "enum": []string{"syntax", "check", "diff", "run"}}, "host_ids": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "integer"}}, "group": str, "limit": str, "tags": str, "skip_tags": str, "extra_vars": map[string]interface{}{"type": "object"}, "become": map[string]interface{}{"type": "boolean"}}), run: toolAnsibleRun},
	{Name: "ansible_runs", Description: "Recent Ansible runs, or with run_id the status, recap and the end of the log of one run.",
		InputSchema: schema(nil, map[string]interface{}{"run_id": pRunID, "playbook_id": pPB, "limit": map[string]interface{}{"type": "integer"}}), run: toolAnsibleRuns},

	// ---- Terraform
	{Name: "tf_workspaces", Description: "List Terraform workspaces, or with workspace_id show one including its configuration files (secret-looking values masked).",
		InputSchema: schema(nil, map[string]interface{}{"workspace_id": pWS}), run: toolTFWorkspaces},
	{Name: "tf_runs", Description: "Recent runs of a workspace (workspace_id), or one run (run_id) with plan summary, policy result and the end of its log.",
		InputSchema: schema(nil, map[string]interface{}{"workspace_id": pWS, "run_id": pRunID}), run: toolTFRuns},
	{Name: "tf_plan", Description: "Start a plan (type plan, or destroy to plan a destroy; nothing is changed). It locks the workspace until applied or discarded. Read the result with tf_runs.", gate: gateRoutine,
		InputSchema: schema([]string{"workspace_id"}, map[string]interface{}{"workspace_id": pWS, "type": map[string]interface{}{"type": "string", "enum": []string{"plan", "destroy"}}, "message": str}), run: toolTFPlan},
	{Name: "tf_apply", Description: "Apply a finished plan (run in status awaiting_approval) to real infrastructure. Always waits for explicit operator approval, every time. A plan whose policy check warns or fails is refused: tell the operator.", gate: gateInfra,
		InputSchema: schema([]string{"run_id", "comment"}, map[string]interface{}{"run_id": pRunID, "comment": map[string]interface{}{"type": "string", "description": "why, at least 3 characters"}}), run: toolTFApply},
}

// ---------------------------------------------------------------- loopback

// memResp is a minimal http.ResponseWriter that keeps the body in memory.
type memResp struct {
	h    http.Header
	code int
	buf  bytes.Buffer
}

func (m *memResp) Header() http.Header         { return m.h }
func (m *memResp) Write(b []byte) (int, error) { return m.buf.Write(b) }
func (m *memResp) WriteHeader(c int)           { m.code = c }

// loopback runs a request through the real router with a short-lived session, so every handler rule applies.
// Paths are built by the tools from integers and url-encoded values only.
func (s *Server) loopback(ctx context.Context, method, path string, body interface{}) (int, []byte) {
	if method != http.MethodGet && !gatePassed(ctx) {
		return http.StatusForbidden, []byte("internal error: this tool tried to change something without the approval gate")
	}
	tok := randHex(16)
	s.sessions.Store(tok, time.Now().Add(2*time.Minute))
	defer s.sessions.Delete(tok)
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, path, rd)
	if err != nil {
		return http.StatusBadRequest, []byte(err.Error())
	}
	req.Host = "127.0.0.1"
	req.RemoteAddr = "127.0.0.1:0"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(&http.Cookie{Name: "pantau_session", Value: tok}) // #nosec G124 -- request header for an in-process loopback call; Secure/HttpOnly do not apply
	rec := &memResp{h: http.Header{}, code: http.StatusOK}
	s.mux.ServeHTTP(rec, req)
	return rec.code, rec.buf.Bytes()
}

// loopJSON decodes a successful JSON answer into a map. A non-2xx status, or Kubernetes' {"ok":false}, is an error.
func (s *Server) loopJSON(ctx context.Context, method, path string, body interface{}) (map[string]interface{}, error) {
	code, b := s.loopback(ctx, method, path, body)
	var m map[string]interface{}
	_ = json.Unmarshal(b, &m)
	if code/100 != 2 || m["ok"] == false {
		msg, _ := m["error"].(string)
		if msg == "" {
			msg = strings.TrimSpace(string(b))
			if len(msg) > 300 {
				msg = msg[:300]
			}
		}
		return nil, fmt.Errorf("%s (HTTP %d)", msg, code)
	}
	if m == nil {
		return nil, fmt.Errorf("unexpected answer from %s", path)
	}
	return m, nil
}

// ---------------------------------------------------------------- helpers

func argInt(args map[string]interface{}, k string) int64 {
	f, _ := args[k].(float64)
	return int64(f)
}

func pick(m map[string]interface{}, keys ...string) map[string]interface{} {
	out := make(map[string]interface{}, len(keys))
	for _, k := range keys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

func pickAll(list interface{}, keys ...string) []interface{} {
	arr, _ := list.([]interface{})
	out := make([]interface{}, 0, len(arr))
	for _, it := range arr {
		if m, ok := it.(map[string]interface{}); ok {
			out = append(out, pick(m, keys...))
		}
	}
	return out
}

// secretLineRe matches "NAME=value" or "name: value" lines whose name looks like a credential.
// shortcut: name-based masking, a secret under an ordinary name is not caught; upgrade with a real secret scanner.
var secretLineRe = regexp.MustCompile(`(?im)^(\s*-?\s*["']?[A-Za-z0-9_.-]*(?:pass(?:word|wd)?|secret|token|api_?key|private_?key|credential|auth)[A-Za-z0-9_.-]*["']?\s*[:=]\s*).+$`)

func redactSecrets(s string) string { return secretLineRe.ReplaceAllString(s, "${1}***") }

func tailOf(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

func clipTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ---------------------------------------------------------------- Docker

func toolDockerInspect(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	d, err := s.inspector.DockerInspectContainer(id, argStr(args, "container"))
	if err != nil {
		return "", err
	}
	for i, e := range d.Env {
		d.Env[i] = redactSecrets(e)
	}
	return jsonText(d)
}

func toolDockerInfo(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	var v interface{}
	switch argStr(args, "what") {
	case "stats":
		v, err = s.inspector.ListDockerStats(id)
	case "images":
		v, err = s.inspector.DockerListImages(id)
	case "stacks":
		v, err = s.inspector.DockerListStacks(id)
	case "volumes":
		v, err = s.inspector.ListDockerVolumes(id)
	case "networks":
		v, err = s.inspector.ListDockerNetworks(id)
	default:
		return "", fmt.Errorf("what must be stats, images, stacks, volumes or networks")
	}
	if err != nil {
		return "", err
	}
	return jsonText(v)
}

func toolDockerStackFile(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	p, content, err := s.inspector.DockerStackFile(id, argStr(args, "stack"))
	if err != nil {
		return "", err
	}
	return p + "\n" + redactSecrets(content), nil
}

func toolDockerStackAction(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id, err := argHost(args)
	if err != nil {
		return "", err
	}
	stack, action := argStr(args, "stack"), argStr(args, "action")
	gate := gateRoutine
	switch action {
	case "up", "start", "stop", "restart", "pull":
	case "down", "recreate", "update":
		gate = gateHigh
	default:
		return "", fmt.Errorf("unsupported action %q", action)
	}
	if !inspector.ValidDockerName(stack) {
		return "", fmt.Errorf("invalid stack name")
	}
	if err := s.agentGate(r, id, "docker_stack_action", "docker compose "+action+" (project "+stack+")", gate); err != nil {
		return "", err
	}
	return s.inspector.DockerStackOp(id, stack, action, nil)
}

// ---------------------------------------------------------------- Kubernetes

type kubeTarget struct {
	ID   int64
	Name string
	Mode string // full | no-exec | read-only
}

// kubeTargetByName resolves a cluster by the display name the operator sees in Pantau.
func (s *Server) kubeTargetByName(name string) (*kubeTarget, error) {
	var found []kubeTarget
	ext, err := s.db.ListKubeClusters()
	if err != nil {
		return nil, err
	}
	for _, c := range ext {
		if strings.EqualFold(c.Name, name) {
			found = append(found, kubeTarget{-c.ID, c.Name, c.KubeMode})
		}
	}
	for _, c := range s.kubeHostClusters() {
		if strings.EqualFold(c.Name, name) {
			found = append(found, kubeTarget{c.target().ID, c.Name, c.mode()})
		}
	}
	switch len(found) {
	case 1:
		return &found[0], nil
	case 0:
		return nil, fmt.Errorf("no Kubernetes cluster named %q; see kube_targets", name)
	}
	return nil, fmt.Errorf("%d clusters are named %q; the operator must rename one in Pantau", len(found), name)
}

func (s *Server) kubeTargetOf(args map[string]interface{}) (*kubeTarget, error) {
	if name := argStr(args, "cluster"); name != "" {
		return s.kubeTargetByName(name)
	}
	id := argInt(args, "target_id")
	if id == 0 {
		return nil, fmt.Errorf("cluster (name from kube_targets) or target_id is required")
	}
	if inspector.IsKubeClusterTarget(id) {
		c, err := s.db.GetKubeCluster(-id)
		if err != nil || c == nil {
			return nil, fmt.Errorf("cluster not found")
		}
		return &kubeTarget{id, c.Name, c.KubeMode}, nil
	}
	h, err := s.db.GetHost(id)
	if err != nil || h == nil {
		return nil, fmt.Errorf("host not found")
	}
	return &kubeTarget{id, h.Name, h.KubeMode}, nil
}

// kubeGrantBase keeps the session grant of a cluster reached over SSH apart from the grant of the member host whose
// id addresses it: "approve for this session" on a host must not cover cluster-wide actions, nor the reverse.
const kubeGrantBase = 1 << 40

func (t *kubeTarget) grantID() int64 {
	if t.ID > 0 {
		return kubeGrantBase + t.ID
	}
	return t.ID // registered clusters are negative already
}

func (s *Server) kubeWritable(args map[string]interface{}) (*kubeTarget, error) {
	t, err := s.kubeTargetOf(args)
	if err != nil {
		return nil, err
	}
	if t.Mode == "read-only" {
		return nil, fmt.Errorf("kubernetes target %q is in read-only mode; the operator must change it in Pantau", t.Name)
	}
	return t, nil
}

func kubePath(t *kubeTarget, sub string, q url.Values) string {
	p := fmt.Sprintf("/api/hosts/%d/kube/%s", t.ID, sub)
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	return p
}

func toolKubeTargets(s *Server, _ *http.Request, _ map[string]interface{}) (string, error) {
	clusters, err := s.db.ListKubeClusters()
	if err != nil {
		return "", err
	}
	type row struct {
		TargetID int64  `json:"target_id"`
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		Mode     string `json:"mode"`
	}
	var out []row
	for _, c := range clusters {
		out = append(out, row{-c.ID, c.Name, "cluster (" + c.Provider + ")", c.KubeMode})
	}
	for _, c := range s.kubeHostClusters() {
		out = append(out, row{c.target().ID, c.Name, fmt.Sprintf("k3s/rke2 cluster, %d node host(s)", len(c.Members)), c.mode()})
	}
	if len(out) == 0 {
		return "no Kubernetes targets known; run Detect on a host in the Pantau Kubernetes tab or add a cluster", nil
	}
	return jsonText(out)
}

// kubeKindArg reads the kind argument: a comma-separated string, or a list of strings.
func kubeKindArg(args map[string]interface{}) []string {
	switch v := args["kind"].(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return strings.Split(v, ",")
	case []interface{}:
		return argStrList(args, "kind")
	}
	return nil
}

func toolKubeGet(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	t, err := s.kubeTargetOf(args)
	if err != nil {
		return "", err
	}
	if kinds := kubeKindArg(args); len(kinds) > 0 {
		res, err := s.inspector.KubeList(t.ID, kinds, inspector.KubeListOpts{
			Namespace:     argStr(args, "namespace"),
			LabelSelector: argStr(args, "label_selector"),
			FieldSelector: argStr(args, "field_selector"),
			SummaryOnly:   argBool(args, "summary_only"),
			UnhealthyOnly: argBool(args, "unhealthy_only"),
			Limit:         int(argInt(args, "limit")),
		})
		if err != nil {
			return "", err
		}
		return jsonText(res)
	}
	what := argStr(args, "what")
	if what == "" {
		return "", fmt.Errorf("kind or what is required")
	}
	sub, q := what, url.Values{}
	switch what {
	case "nodes", "namespaces", "workloads", "pods", "services", "events":
	case "ingresses", "configmaps", "pvcs", "pvs", "jobs", "cronjobs": // the UI's generic resource table
		sub = "resources"
		q.Set("kind", what)
	default:
		return "", fmt.Errorf("unsupported what %q", what)
	}
	// "*" and "all" mean every namespace, which the legacy endpoints express as no ns parameter.
	if ns := argStr(args, "namespace"); ns != "" && ns != "*" && ns != "all" && what != "nodes" && what != "namespaces" {
		q.Set("ns", ns)
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, kubePath(t, sub, q), nil)
	if err != nil {
		return "", err
	}
	if sub == "resources" {
		return jsonText(pick(m, "columns", "rows"))
	}
	return jsonText(m[what])
}

// kubeSummaryKeywords are the find_tools terms of the cluster summaries, so a question phrased in either language finds them.
var kubeSummaryKeywords = []string{"workload", "workloads", "count", "berapa", "summary", "inventory", "overview", "namespace", "deployments", "statefulsets", "daemonsets", "cronjobs", "jobs", "cluster"}

// kubeSummaryNamespace maps "*" and "all" to the empty namespace, which means every namespace.
func kubeSummaryNamespace(args map[string]interface{}) string {
	if ns := argStr(args, "namespace"); ns != "*" && ns != "all" {
		return ns
	}
	return ""
}

func requestContext(r *http.Request) context.Context {
	if r == nil {
		return context.Background()
	}
	return r.Context()
}

func toolKubeWorkloadSummary(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	t, err := s.kubeTargetOf(args)
	if err != nil {
		return "", err
	}
	sum, err := s.inspector.SummarizeWorkloads(requestContext(r), t.ID, inspector.KubeWorkloadOpts{
		Namespace:    kubeSummaryNamespace(args),
		IncludePods:  argBool(args, "include_pods"),
		IncludeNames: argBool(args, "include_names"),
		Limit:        int(argInt(args, "limit")),
		Refresh:      argBool(args, "refresh"),
	})
	if err != nil {
		return "", err
	}
	return jsonText(sum)
}

func toolKubeClusterSummary(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	t, err := s.kubeTargetOf(args)
	if err != nil {
		return "", err
	}
	inv, err := s.inspector.SummarizeClusterInventory(requestContext(r), t.ID, argBool(args, "refresh"))
	if err != nil {
		return "", err
	}
	return jsonText(inv)
}

func toolKubeDescribe(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	t, err := s.kubeTargetOf(args)
	if err != nil {
		return "", err
	}
	q := url.Values{"kind": {argStr(args, "kind")}, "ns": {argStr(args, "namespace")}, "name": {argStr(args, "name")}}
	m, err := s.loopJSON(r.Context(), http.MethodGet, kubePath(t, "describe", q), nil)
	if err != nil {
		return "", err
	}
	out, _ := m["output"].(string)
	return redactSecrets(out), nil
}

func toolKubeLogs(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	t, err := s.kubeTargetOf(args)
	if err != nil {
		return "", err
	}
	tail := argInt(args, "tail")
	if tail < 1 || tail > 1000 {
		tail = 100
	}
	q := url.Values{"ns": {argStr(args, "namespace")}, "pod": {argStr(args, "pod")}, "container": {argStr(args, "container")}, "tail": {strconv.FormatInt(tail, 10)}}
	m, err := s.loopJSON(r.Context(), http.MethodGet, kubePath(t, "logs", q), nil)
	if err != nil {
		return "", err
	}
	out, _ := m["output"].(string)
	return tailOf(out, agentMaxResultBytes-8), nil
}

func toolKubeDiff(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	t, err := s.kubeTargetOf(args)
	if err != nil {
		return "", err
	}
	preview := true // a POST, but a server-side dry run: no gate
	m, err := s.loopJSON(context.WithValue(r.Context(), gateKey{}, &preview), http.MethodPost, kubePath(t, "diff", nil), map[string]string{"yaml": argStr(args, "yaml")})
	if err != nil {
		return "", err
	}
	out, _ := m["output"].(string)
	if m["changed"] == false {
		return "no changes", nil
	}
	return redactSecrets(out), nil
}

func toolKubeAction(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	t, err := s.kubeWritable(args)
	if err != nil {
		return "", err
	}
	req := inspector.KubeActionReq{Op: argStr(args, "op"), Kind: argStr(args, "kind"), Namespace: argStr(args, "namespace"), Name: argStr(args, "name")}
	if f, ok := args["replicas"].(float64); ok {
		n := int(f)
		req.Replicas = &n
	}
	if err := inspector.ValidateKubeAction(req); err != nil {
		return "", err
	}
	gate := gateRoutine
	if strings.EqualFold(req.Op, "drain") {
		gate = gateHigh
	}
	summary := fmt.Sprintf("kubectl %s %s/%s", req.Op, req.Kind, req.Name)
	if req.Namespace != "" {
		summary += " -n " + req.Namespace
	}
	if req.Replicas != nil {
		summary += fmt.Sprintf(" --replicas=%d", *req.Replicas)
	}
	if err := s.agentGateAs(r, t.grantID(), t.Name, "kube_action", summary, gate); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, kubePath(t, "action", nil), req)
	if err != nil {
		return "", err
	}
	out, _ := m["output"].(string)
	return out, nil
}

func toolKubeApply(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	t, err := s.kubeWritable(args)
	if err != nil {
		return "", err
	}
	y := argStr(args, "yaml")
	if err := inspector.ValidateKubeApply(y); err != nil {
		return "", err
	}
	// Mandatory server-side dry-run & diff before presenting to the approval gate.
	preview := true
	diffRes, err := s.loopJSON(context.WithValue(r.Context(), gateKey{}, &preview), http.MethodPost, kubePath(t, "diff", nil), map[string]string{"yaml": y})
	if err != nil {
		return "", fmt.Errorf("kubectl apply --dry-run=server failed: %w", err)
	}
	changed, _ := diffRes["changed"].(bool)
	diffOut, _ := diffRes["output"].(string)
	diffSummary := "no changes"
	if changed {
		diffSummary = redactSecrets(clipTo(strings.TrimSpace(diffOut), 4000))
		if diffSummary == "" {
			diffSummary = "(changes detected)"
		}
	}
	summary := fmt.Sprintf("kubectl apply -f - on %s (server dry-run: passed, changed: %v)\n--- diff ---\n%s\n--- manifest ---\n%s", t.Name, changed, diffSummary, clipTo(redactSecrets(y), 4000))
	if err := s.agentGateAs(r, t.grantID(), t.Name, "kube_apply", summary, gateInfra); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, kubePath(t, "apply", nil), map[string]string{"yaml": y})
	if err != nil {
		return "", err
	}
	out, _ := m["output"].(string)
	return out, nil
}

// ---------------------------------------------------------------- Ansible

func toolAnsiblePlaybooks(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	if id := argInt(args, "playbook_id"); id > 0 {
		m, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/ansible/playbooks/%d", id), nil)
		if err != nil {
			return "", err
		}
		pb, _ := m["playbook"].(map[string]interface{})
		out := pick(pb, "id", "name", "description", "source", "git_url", "git_branch", "git_path", "extra_vars", "survey", "group_name", "last_sync_commit", "updated_at")
		if c, ok := pb["content"].(string); ok {
			out["content"] = redactSecrets(clipTo(c, 16<<10))
		}
		return jsonText(out)
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, "/api/ansible/playbooks", nil)
	if err != nil {
		return "", err
	}
	return jsonText(pickAll(m["playbooks"], "id", "name", "description", "source", "group_name", "updated_at"))
}

func toolAnsibleRun(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id := argInt(args, "playbook_id")
	if id < 1 {
		return "", fmt.Errorf("playbook_id is required")
	}
	mode := argStr(args, "mode")
	switch mode {
	case "syntax", "check", "diff", "run":
	default:
		return "", fmt.Errorf("mode must be syntax, check, diff or run")
	}
	pbm, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/ansible/playbooks/%d", id), nil)
	if err != nil {
		return "", err
	}
	pb, _ := pbm["playbook"].(map[string]interface{})
	body := map[string]interface{}{"mode": mode, "group": argStr(args, "group"), "limit": argStr(args, "limit"), "tags": argStr(args, "tags"), "skip_tags": argStr(args, "skip_tags")}
	if b, ok := args["become"].(bool); ok {
		body["become"] = b
	}
	if ids, ok := args["host_ids"].([]interface{}); ok {
		var hs []int64
		for _, v := range ids {
			if f, ok := v.(float64); ok {
				hs = append(hs, int64(f))
			}
		}
		body["host_ids"] = hs
	}
	if ev, ok := args["extra_vars"].(map[string]interface{}); ok && len(ev) > 0 {
		b, _ := json.Marshal(ev)
		body["extra_vars"] = string(b)
	}
	// Enforce mandatory workflow order: syntax -> diff (--check --diff) -> approval gate -> run.
	var diffSummary string
	if mode == "diff" || mode == "run" {
		runsRes, rerr := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/ansible/runs?playbook_id=%d&limit=30", id), nil)
		if rerr != nil {
			return "", rerr
		}
		pbUpdatedAt, _ := pb["updated_at"].(string)
		hasSyntax, diffRunID, diffRecap := checkAnsibleWorkflowRuns(runsRes["runs"], pbUpdatedAt)
		if !hasSyntax {
			return "", fmt.Errorf("workflow guard: run mode \"syntax\" first and ensure it passes before running %q", mode)
		}
		if mode == "run" {
			if diffRunID == 0 {
				return "", fmt.Errorf("workflow guard: run mode \"diff\" (--check --diff) and ensure it passes after syntax check before running \"run\"")
			}
			diffSummary = s.ansibleDiffSummary(r.Context(), diffRunID, diffRecap)
		}
	}

	gate := gateRoutine
	if mode == "run" {
		gate = gateInfra
	}
	b, _ := json.Marshal(body)
	name, _ := pb["name"].(string)
	summary := fmt.Sprintf("ansible playbook %q (id %d), mode %s\n%s", name, id, mode, b)
	if diffSummary != "" {
		summary += "\n--- check --diff summary ---\n" + diffSummary
	}
	if err := s.agentGateAs(r, 0, "Ansible", "ansible_run", summary, gate); err != nil {
		return "", err
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, fmt.Sprintf("/api/ansible/playbooks/%d/run", id), body)
	if err != nil {
		return "", err
	}
	run, _ := m["run"].(map[string]interface{})
	return jsonText(pick(run, "id", "status", "mode", "targets", "playbook_name"))
}

func toolAnsibleRuns(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	if id := argInt(args, "run_id"); id > 0 {
		m, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/ansible/runs/%d", id), nil)
		if err != nil {
			return "", err
		}
		run, _ := m["run"].(map[string]interface{})
		out := map[string]interface{}{"run": pick(run, "id", "playbook_name", "status", "mode", "targets", "limit", "tags", "exit_code", "created_at", "started_at", "finished_at"), "recap": m["recap"]}
		if l, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/ansible/runs/%d/log?offset=0", id), nil); err == nil {
			data, _ := l["data"].(string)
			out["log_tail"] = tailOf(data, logTail)
		}
		return jsonText(out)
	}
	q := url.Values{"limit": {"20"}}
	if l := argInt(args, "limit"); l > 0 && l <= 100 {
		q.Set("limit", strconv.FormatInt(l, 10))
	}
	if p := argInt(args, "playbook_id"); p > 0 {
		q.Set("playbook_id", strconv.FormatInt(p, 10))
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, "/api/ansible/runs?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	return jsonText(pickAll(m["runs"], "id", "playbook_name", "status", "mode", "trigger", "exit_code", "created_at", "finished_at"))
}

// ---------------------------------------------------------------- Terraform

func toolTFWorkspaces(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	if id := argInt(args, "workspace_id"); id > 0 {
		m, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/terraform/workspaces/%d", id), nil)
		if err != nil {
			return "", err
		}
		ws, _ := m["workspace"].(map[string]interface{})
		out := pick(ws, "id", "name", "description", "environment", "binary", "source", "git_url", "git_branch", "git_path", "auto_apply", "status", "locked", "lock_reason", "drift_detected", "drift_checked_at", "tf_version", "resource_count", "last_run")
		if files, ok := ws["files"].(map[string]interface{}); ok {
			red := map[string]interface{}{}
			for n, c := range files {
				if txt, ok := c.(string); ok {
					red[n] = redactSecrets(clipTo(txt, 8<<10))
				}
			}
			out["files"] = red
		}
		return jsonText(out)
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, "/api/terraform/workspaces", nil)
	if err != nil {
		return "", err
	}
	// Picked field by field: the raw workspace JSON carries the webhook URL, which embeds a secret token.
	return jsonText(pickAll(m["workspaces"], "id", "name", "environment", "status", "locked", "lock_reason", "drift_detected", "tf_version", "resource_count", "last_run"))
}

func toolTFRuns(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	if id := argInt(args, "run_id"); id > 0 {
		m, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/terraform/runs/%d", id), nil)
		if err != nil {
			return "", err
		}
		run, _ := m["run"].(map[string]interface{})
		out := pick(run, "id", "workspace_id", "type", "status", "message", "has_changes", "plan", "policy", "cost", "targets", "replace", "decision", "decision_comment", "exit_code", "created_at", "finished_at")
		if l, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/terraform/runs/%d/log?offset=0", id), nil); err == nil {
			data, _ := l["log"].(string)
			out["log_tail"] = tailOf(data, logTail)
			if st, _ := run["status"].(string); st == "errored" || st == "failed" {
				if excerpt := terraform.ExtractErrorExcerpt(data); excerpt != "" {
					out["error_excerpt"] = excerpt
				}
			}
		}
		return jsonText(out)
	}
	ws := argInt(args, "workspace_id")
	if ws < 1 {
		return "", fmt.Errorf("workspace_id or run_id is required")
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/terraform/workspaces/%d/runs?limit=10", ws), nil)
	if err != nil {
		return "", err
	}
	return jsonText(pickAll(m["runs"], "id", "type", "status", "message", "has_changes", "plan", "policy_status", "created_at", "finished_at"))
}

func (s *Server) tfWorkspaceName(ctx context.Context, id int64) (string, bool, error) {
	m, err := s.loopJSON(ctx, http.MethodGet, fmt.Sprintf("/api/terraform/workspaces/%d", id), nil)
	if err != nil {
		return "", false, err
	}
	ws, _ := m["workspace"].(map[string]interface{})
	name, _ := ws["name"].(string)
	locked, _ := ws["locked"].(bool)
	return name, locked, nil
}

func toolTFPlan(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id := argInt(args, "workspace_id")
	if id < 1 {
		return "", fmt.Errorf("workspace_id is required")
	}
	typ := argStr(args, "type")
	if typ == "" {
		typ = "plan"
	}
	if typ != "plan" && typ != "destroy" {
		return "", fmt.Errorf("type must be plan or destroy")
	}
	name, locked, err := s.tfWorkspaceName(r.Context(), id)
	if err != nil {
		return "", err
	}
	if locked {
		return "", fmt.Errorf("workspace %q is locked (another run is active or awaiting apply); check tf_runs", name)
	}
	if err := s.agentGateAs(r, 0, "Terraform", "tf_plan", fmt.Sprintf("terraform %s on workspace %q (plan only, nothing is changed)", typ, name), gateRoutine); err != nil {
		return "", err
	}
	msg := "AI agent"
	if m := argStr(args, "message"); m != "" {
		msg += ": " + clipTo(m, 200)
	}
	m, err := s.loopJSON(r.Context(), http.MethodPost, fmt.Sprintf("/api/terraform/workspaces/%d/runs", id), map[string]interface{}{"type": typ, "message": msg})
	if err != nil {
		return "", err
	}
	run, _ := m["run"].(map[string]interface{})
	return jsonText(pick(run, "id", "type", "status"))
}

func toolTFApply(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	id := argInt(args, "run_id")
	if id < 1 {
		return "", fmt.Errorf("run_id is required")
	}
	comment := argStr(args, "comment")
	if len(comment) < 3 {
		return "", fmt.Errorf("comment is required (at least 3 characters)")
	}
	m, err := s.loopJSON(r.Context(), http.MethodGet, fmt.Sprintf("/api/terraform/runs/%d", id), nil)
	if err != nil {
		return "", err
	}
	run, _ := m["run"].(map[string]interface{})
	if st, _ := run["status"].(string); st != "awaiting_approval" {
		return "", fmt.Errorf("run %d is %q; only a finished plan (awaiting_approval) can be applied", id, st)
	}
	if pol, ok := run["policy"].(map[string]interface{}); ok {
		if ps, _ := pol["status"].(string); ps == "failed" || ps == "warning" {
			return "", fmt.Errorf("the policy check is %q; the operator must review and apply this run in Pantau", ps)
		}
	}
	wsID, _ := run["workspace_id"].(float64)
	name, _, _ := s.tfWorkspaceName(r.Context(), int64(wsID))
	plan, _ := json.Marshal(run["plan"])
	summary := fmt.Sprintf("terraform APPLY run #%d on workspace %q (%s)\nplan: %s\nreason: %s", id, name, run["type"], clipTo(string(plan), 400), clipTo(comment, 200))
	if err := s.agentGateAs(r, 0, "Terraform", "tf_apply", summary, gateInfra); err != nil {
		return "", err
	}
	res, err := s.loopJSON(r.Context(), http.MethodPost, fmt.Sprintf("/api/terraform/runs/%d/apply", id), map[string]interface{}{"comment": "AI agent, approved by operator: " + comment, "override_policy": false})
	if err != nil {
		return "", err
	}
	out, _ := res["run"].(map[string]interface{})
	text, _ := jsonText(pick(out, "id", "status"))
	return text + "\napply started; follow it with tf_runs run_id=" + strconv.FormatInt(id, 10), nil
}
