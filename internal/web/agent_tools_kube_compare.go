package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"pantau/internal/inspector"
)

func init() {
	agentTools = append(agentTools, agentTool{
		Name: "kube_compare_repo",
		Description: "GitOps drift check in ONE read-only call: render a cloned Git repository folder with kustomize (every kustomization below path) " +
			"and compare each object with the live cluster. Returns in_sync, drift (field path, repo value, live value), missing_live (in Git, not in the cluster) " +
			"and only_live (in the cluster namespace, not in Git). Use it for 'does the cluster match the repo', ArgoCD/Flux drift and manifest audits, " +
			"instead of reading files and describing objects one by one. Secrets are never fetched or compared.",
		InputSchema: schema([]string{"repo_id"}, map[string]interface{}{
			"cluster": pCluster, "target_id": pTarget, "repo_id": pRepo,
			"path":      map[string]interface{}{"type": "string", "description": "folder in the repository, default the root"},
			"namespace": map[string]interface{}{"type": "string", "description": "namespace for objects that set none, default 'default'"},
		}),
		keywords: []string{"drift", "gitops", "argocd", "argo", "flux", "compare", "sync", "sesuai", "repo", "manifest", "kustomize", "diff", "audit"},
		run:      toolKubeCompareRepo,
	})
}

const (
	compareMaxDirs    = 200
	compareMaxDiffs   = 15
	compareValueBytes = 160
)

// kubeClusterScoped lists kinds fetched without -n; only_live is not reported for them (too many unrelated objects).
var kubeClusterScoped = map[string]bool{
	"Namespace": true, "ClusterRole": true, "ClusterRoleBinding": true, "CustomResourceDefinition": true,
	"PersistentVolume": true, "StorageClass": true, "IngressClass": true, "PriorityClass": true,
	"MutatingWebhookConfiguration": true, "ValidatingWebhookConfiguration": true, "APIService": true,
}

type compareObj struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Source    string `json:"source,omitempty"`
	body      map[string]interface{}
}

func (o compareObj) key() string { return o.Kind + "/" + o.Namespace + "/" + o.Name }

type compareDiff struct {
	Path string `json:"path"`
	Repo string `json:"repo"`
	Live string `json:"live"`
}

type compareDrift struct {
	compareObj
	Diffs     []compareDiff `json:"diffs"`
	MoreDiffs int           `json:"more_diffs,omitempty"`
}

func toolKubeCompareRepo(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	t, err := s.kubeTargetOf(args)
	if err != nil {
		return "", err
	}
	repo, _, err := s.agentRepo(args)
	if err != nil {
		return "", err
	}
	rel := strings.Trim(strings.TrimSpace(argStr(args, "path")), "/")
	if rel != "" && rel != "." {
		if err := inspector.ValidateManifestRelPath(rel); err != nil {
			return "", err
		}
	}
	defNS := strings.TrimSpace(argStr(args, "namespace"))
	if defNS == "" {
		defNS = "default"
	}
	root := filepath.Join(repo.Dir, filepath.FromSlash(rel))

	dirs, err := kustomizeDirs(root)
	if err != nil {
		return "", err
	}
	if len(dirs) == 0 {
		return "", fmt.Errorf("no kustomization.yaml under %q in repository %s", rel, repoLabel(repo))
	}
	kubectl, err := inspector.ResolveKubectlBinaryForAgent()
	if err != nil {
		return "", err
	}
	run := s.kubeManifestEngine().Run
	out := map[string]interface{}{"repo": repoLabel(repo), "path": rel, "rendered_dirs": len(dirs)}

	// Render every kustomization; a later object with the same key wins, so overlays beat the bases they share.
	desired := map[string]compareObj{}
	var renderErrs []map[string]string
	skippedSecrets := 0
	for _, d := range dirs {
		src, _ := filepath.Rel(repo.Dir, d)
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		stdout, stderr, _, runErr := run(ctx, kubectl, []string{"kustomize", d})
		cancel()
		if runErr != nil {
			renderErrs = append(renderErrs, map[string]string{"dir": src, "error": clipTo(redactSecrets(strings.TrimSpace(stderr)), 300)})
			continue
		}
		objs, err := parseYAMLObjects(stdout, defNS)
		if err != nil {
			renderErrs = append(renderErrs, map[string]string{"dir": src, "error": err.Error()})
			continue
		}
		for _, o := range objs {
			if o.Kind == "Secret" {
				skippedSecrets++
				continue
			}
			o.Source = filepath.ToSlash(src)
			desired[o.key()] = o
		}
	}

	// One kubectl get per namespace (all kinds at once), falling back to one call per kind on an error.
	byNS := map[string]map[string]bool{}
	for _, o := range desired {
		if byNS[o.Namespace] == nil {
			byNS[o.Namespace] = map[string]bool{}
		}
		byNS[o.Namespace][strings.ToLower(o.Kind)] = true
	}
	live := map[string]compareObj{}
	var fetchErrs []string
	for ns, kindSet := range byNS {
		kinds := sortedKeys(kindSet)
		for _, items := range s.fetchLive(t.ID, kinds, ns, &fetchErrs) {
			live[items.key()] = items
		}
	}

	var inSync []string
	var drift []compareDrift
	var missing, onlyLive []compareObj
	for _, k := range sortedKeys(desired) {
		want := desired[k]
		got, ok := live[k]
		if !ok {
			missing = append(missing, want)
			continue
		}
		var diffs []compareDiff
		diffSubset(want.body, got.body, "", &diffs)
		if len(diffs) == 0 {
			inSync = append(inSync, k)
			continue
		}
		dr := compareDrift{compareObj: want}
		if len(diffs) > compareMaxDiffs {
			dr.MoreDiffs = len(diffs) - compareMaxDiffs
			diffs = diffs[:compareMaxDiffs]
		}
		dr.Diffs = diffs
		drift = append(drift, dr)
	}
	for _, k := range sortedKeys(live) {
		o := live[k]
		if _, ok := desired[k]; !ok && o.Namespace != "" && !kubeClusterScoped[o.Kind] {
			onlyLive = append(onlyLive, compareObj{Kind: o.Kind, Namespace: o.Namespace, Name: o.Name})
		}
	}

	out["summary"] = map[string]int{"in_sync": len(inSync), "drift": len(drift), "missing_live": len(missing), "only_live": len(onlyLive), "secrets_skipped": skippedSecrets}
	out["drift"] = drift
	out["missing_live"] = missing
	out["only_live"] = onlyLive
	out["in_sync"] = inSync
	if len(renderErrs) > 0 {
		out["render_errors"] = renderErrs
	}
	if len(fetchErrs) > 0 {
		out["fetch_errors"] = fetchErrs
	}
	out["note"] = "Compared fields set in Git only (server defaults ignored); list items with a name match by name, extra live items (e.g. injected sidecars) are ignored. An HPA can make replicas differ."
	return jsonText(out)
}

// fetchLive reads the live objects of kinds in ns. Objects owned by another object (ReplicaSets, generated Endpoints) are left out.
func (s *Server) fetchLive(targetID int64, kinds []string, ns string, errs *[]string) []compareObj {
	var cluster, namespaced []string
	for _, k := range kinds {
		if kubeClusterScoped[kindFromLower(k)] {
			cluster = append(cluster, k)
		} else {
			namespaced = append(namespaced, k)
		}
	}
	var out []compareObj
	var get func(list []string, ns string)
	get = func(list []string, ns string) {
		if len(list) == 0 {
			return
		}
		raw, err := s.inspector.KubeGetJSON(targetID, strings.Join(list, ","), ns)
		if err != nil && len(list) > 1 {
			for _, k := range list { // one unknown kind (a missing CRD) must not hide the others
				get([]string{k}, ns)
			}
			return
		}
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("%s in %q: %s", list[0], ns, clipTo(err.Error(), 200)))
			return
		}
		objs, err := parseLiveList(raw)
		if err != nil {
			*errs = append(*errs, err.Error())
			return
		}
		out = append(out, objs...)
	}
	get(namespaced, ns)
	get(cluster, "")
	return out
}

// kindFromLower maps a lower-case kind back to the cluster-scoped table key.
func kindFromLower(k string) string {
	for kind := range kubeClusterScoped {
		if strings.EqualFold(kind, k) {
			return kind
		}
	}
	return k
}

// kustomizeDirs returns root when it holds a kustomization, otherwise every top-most folder below it that does.
func kustomizeDirs(root string) ([]string, error) {
	if hasKustomization(root) {
		return []string{root}, nil
	}
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if d.Name() == ".git" || d.Name() == "node_modules" {
			return filepath.SkipDir
		}
		if p != root && hasKustomization(p) {
			dirs = append(dirs, p)
			if len(dirs) >= compareMaxDirs {
				return fs.SkipAll
			}
		}
		return nil
	})
	sort.Strings(dirs)
	return dirs, err
}

func hasKustomization(dir string) bool {
	for _, n := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
		if fi, err := os.Stat(filepath.Join(dir, n)); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

// parseYAMLObjects splits rendered multi-document YAML into objects, flattening v1 List documents.
func parseYAMLObjects(text, defNS string) ([]compareObj, error) {
	dec := yaml.NewDecoder(strings.NewReader(text))
	var out []compareObj
	for {
		var doc map[string]interface{}
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, fmt.Errorf("parse rendered YAML: %w", err)
		}
		docs := []map[string]interface{}{doc}
		if items, ok := doc["items"].([]interface{}); ok && strings.HasSuffix(fmt.Sprint(doc["kind"]), "List") {
			docs = docs[:0]
			for _, it := range items {
				if m, ok := it.(map[string]interface{}); ok {
					docs = append(docs, m)
				}
			}
		}
		for _, d := range docs {
			if o, ok := toCompareObj(d, defNS); ok {
				out = append(out, o)
			}
		}
	}
}

func parseLiveList(raw string) ([]compareObj, error) {
	var list struct {
		Items []map[string]interface{} `json:"items"`
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("parse kubectl output: %w", err)
	}
	var out []compareObj
	for _, it := range list.Items {
		if md, _ := it["metadata"].(map[string]interface{}); md != nil && md["ownerReferences"] != nil {
			continue
		}
		if o, ok := toCompareObj(it, ""); ok {
			out = append(out, o)
		}
	}
	return out, nil
}

func toCompareObj(d map[string]interface{}, defNS string) (compareObj, bool) {
	kind, _ := d["kind"].(string)
	md, _ := d["metadata"].(map[string]interface{})
	if kind == "" || md == nil {
		return compareObj{}, false
	}
	name, _ := md["name"].(string)
	ns, _ := md["namespace"].(string)
	if ns == "" && !kubeClusterScoped[kind] {
		ns = defNS
	}
	if kubeClusterScoped[kind] {
		ns = ""
	}
	return compareObj{Kind: kind, Namespace: ns, Name: name, body: d}, name != ""
}

// diffSubset records every value set in want that live lacks or holds differently. Server-added fields are ignored.
func diffSubset(want, live interface{}, path string, out *[]compareDiff) {
	switch w := want.(type) {
	case map[string]interface{}:
		l, _ := live.(map[string]interface{})
		for _, k := range sortedKeys(w) {
			if path == "" && (k == "status" || k == "apiVersion") {
				continue
			}
			if path == ".metadata" && (k == "namespace" || k == "name") {
				continue
			}
			var lv interface{}
			if l != nil {
				lv = l[k]
			}
			diffSubset(w[k], lv, path+"."+k, out)
		}
	case []interface{}:
		l, _ := live.([]interface{})
		if named(w) {
			byName := map[string]interface{}{}
			for _, it := range l {
				if m, ok := it.(map[string]interface{}); ok {
					byName[fmt.Sprint(m["name"])] = m
				}
			}
			for _, it := range w {
				n := fmt.Sprint(it.(map[string]interface{})["name"])
				diffSubset(it, byName[n], path+"["+n+"]", out)
			}
			return
		}
		if len(w) != len(l) {
			if len(w) == 0 {
				return
			}
			*out = append(*out, compareDiff{Path: path, Repo: shortVal(w), Live: shortVal(live)})
			return
		}
		for i := range w {
			diffSubset(w[i], l[i], path+"["+strconv.Itoa(i)+"]", out)
		}
	default:
		if isEmptyVal(want) && isEmptyVal(live) {
			return
		}
		if scalarEqual(want, live, path) {
			return
		}
		*out = append(*out, compareDiff{Path: path, Repo: shortVal(want), Live: shortVal(live)})
	}
}

// named reports whether every item is a map with a name, so the list is matched by name (containers, ports, env).
func named(list []interface{}) bool {
	if len(list) == 0 {
		return false
	}
	for _, it := range list {
		m, ok := it.(map[string]interface{})
		if !ok || m["name"] == nil {
			return false
		}
	}
	return true
}

func isEmptyVal(v interface{}) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case map[string]interface{}:
		return len(x) == 0
	case []interface{}:
		return len(x) == 0
	}
	return false
}

func scalarEqual(want, live interface{}, path string) bool {
	a, b := fmt.Sprint(want), fmt.Sprint(live)
	if a == b {
		return true
	}
	// The API server rewrites quantities into canonical form ("1000m" -> "1", "0.5" -> "500m").
	if strings.Contains(path, ".resources.") || strings.Contains(path, ".storage") {
		qa, okA := parseQuantity(a)
		qb, okB := parseQuantity(b)
		return okA && okB && qa == qb
	}
	return false
}

// parseQuantity reads a Kubernetes quantity as a float in base units.
func parseQuantity(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	mult := 1.0
	for _, suf := range []struct {
		s string
		m float64
	}{{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"Pi", 1 << 50}, {"Ei", 1 << 60},
		{"m", 1e-3}, {"k", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"P", 1e15}, {"E", 1e18}} {
		if strings.HasSuffix(s, suf.s) {
			s, mult = strings.TrimSuffix(s, suf.s), suf.m
			break
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return f * mult, true
}

func shortVal(v interface{}) string {
	if v == nil {
		return "<absent>"
	}
	var s string
	switch v.(type) {
	case map[string]interface{}, []interface{}:
		b, _ := json.Marshal(v)
		s = string(b)
	default:
		s = fmt.Sprint(v)
	}
	return clipTo(redactSecrets(s), compareValueBytes)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
