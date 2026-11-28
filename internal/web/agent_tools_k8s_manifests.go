package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"pantau/internal/inspector"
	"pantau/internal/store"
)

const defaultExportKinds = "deployments,statefulsets,daemonsets,cronjobs,services,ingresses,configmaps,hpa,pvc,serviceaccounts,secrets"

var nonVaultKeyCharRe = regexp.MustCompile(`[^A-Z0-9_]+`)

func sanitizeVaultKeyPart(s string) string {
	up := strings.ToUpper(strings.TrimSpace(s))
	up = nonVaultKeyCharRe.ReplaceAllString(up, "_")
	return strings.Trim(up, "_")
}

// KubeExportFinding describes one GKE-to-EKS compatibility finding.
type KubeExportFinding struct {
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	Category       string `json:"category"` // storage | ingress | iam | registry
	Detail         string `json:"detail"`
	Recommendation string `json:"recommendation"`
}

// KubeExportResult is the structured JSON returned by kube_export_workloads.
type KubeExportResult struct {
	Cluster         string                   `json:"cluster"`
	Namespace       string                   `json:"namespace"`
	Items           []map[string]interface{} `json:"items"`
	VaultKeysNeeded []string                 `json:"vault_keys_needed,omitempty"`
	Findings        []KubeExportFinding      `json:"gke_to_eks_findings,omitempty"`
}

// CleanAndAnalyzeExportedWorkloads strips cluster runtime metadata, redacts Secret data
// into {{ vault.SECRET_<NAME>_<KEY> }} placeholders, and detects GKE-to-EKS findings.
func CleanAndAnalyzeExportedWorkloads(clusterName, namespace string, rawJSON []byte, nameFilter map[string]bool) (*KubeExportResult, error) {
	var list struct {
		Items []map[string]interface{} `json:"items"`
	}
	if err := json.Unmarshal(rawJSON, &list); err != nil {
		return nil, fmt.Errorf("parse kubectl json: %w", err)
	}

	res := &KubeExportResult{
		Cluster:   clusterName,
		Namespace: namespace,
		Items:     []map[string]interface{}{},
	}
	vaultSeen := map[string]bool{}

	for _, item := range list.Items {
		kind, _ := item["kind"].(string)
		meta, _ := item["metadata"].(map[string]interface{})
		name, _ := meta["name"].(string)
		if len(nameFilter) > 0 && !nameFilter[name] {
			continue
		}

		// Strip runtime metadata
		if meta != nil {
			delete(meta, "uid")
			delete(meta, "resourceVersion")
			delete(meta, "generation")
			delete(meta, "managedFields")
			delete(meta, "creationTimestamp")
			if ann, ok := meta["annotations"].(map[string]interface{}); ok {
				delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
				if len(ann) == 0 {
					delete(meta, "annotations")
				}
			}
		}
		delete(item, "status")

		if spec, ok := item["spec"].(map[string]interface{}); ok {
			if kind == "Service" {
				delete(spec, "clusterIP")
				delete(spec, "clusterIPs")
			}
		}

		// Absolute Secret Security: replace data/stringData with {{ vault.SECRET_<NAME>_<KEY> }}
		if kind == "Secret" {
			newStringData := map[string]interface{}{}
			for _, field := range []string{"data", "stringData"} {
				if m, ok := item[field].(map[string]interface{}); ok {
					for k := range m {
						vKey := fmt.Sprintf("SECRET_%s_%s", sanitizeVaultKeyPart(name), sanitizeVaultKeyPart(k))
						newStringData[k] = "{{ vault." + vKey + " }}"
						if !vaultSeen[vKey] {
							vaultSeen[vKey] = true
							res.VaultKeysNeeded = append(res.VaultKeysNeeded, vKey)
						}
					}
					delete(item, field)
				}
			}
			if len(newStringData) > 0 {
				item["stringData"] = newStringData
			}
		}

		// GKE -> EKS findings
		res.Findings = append(res.Findings, detectGKEToEKSFindings(kind, name, item, meta)...)
		res.Items = append(res.Items, item)
	}
	return res, nil
}

func detectGKEToEKSFindings(kind, name string, item, meta map[string]interface{}) []KubeExportFinding {
	var findings []KubeExportFinding
	spec, _ := item["spec"].(map[string]interface{})
	ann, _ := meta["annotations"].(map[string]interface{})

	// 1. StorageClass GCP
	if kind == "PersistentVolumeClaim" && spec != nil {
		if sc, ok := spec["storageClassName"].(string); ok {
			switch sc {
			case "standard", "standard-rwo", "premium-rwo", "pd-standard", "pd-ssd", "pd-balanced":
				findings = append(findings, KubeExportFinding{
					Kind: kind, Name: name, Category: "storage",
					Detail:         fmt.Sprintf("Uses GCP StorageClass %q", sc),
					Recommendation: "Replace storageClassName with EKS EBS 'gp3' (or EFS for RWX).",
				})
			}
		}
	}

	// 2. Ingress / Service GCP annotations
	if ann != nil {
		for k, v := range ann {
			vs, _ := v.(string)
			if (k == "kubernetes.io/ingress.class" && vs == "gce") || strings.HasPrefix(k, "cloud.google.com/") {
				findings = append(findings, KubeExportFinding{
					Kind: kind, Name: name, Category: "ingress",
					Detail:         fmt.Sprintf("Uses GCP annotation %s=%s", k, vs),
					Recommendation: "Migrate to AWS Load Balancer Controller (kubernetes.io/ingress.class: alb or alb.ingress.kubernetes.io/*).",
				})
			}
			if kind == "ServiceAccount" && k == "iam.gke.io/gcp-service-account" {
				findings = append(findings, KubeExportFinding{
					Kind: kind, Name: name, Category: "iam",
					Detail:         fmt.Sprintf("Uses GKE Workload Identity (%s=%s)", k, vs),
					Recommendation: "Replace with EKS IRSA annotation eks.amazonaws.com/role-arn.",
				})
			}
		}
	}

	// 3. Container images on gcr.io or *-docker.pkg.dev
	checkContainers := func(containers []interface{}) {
		for _, c := range containers {
			cm, _ := c.(map[string]interface{})
			img, _ := cm["image"].(string)
			if strings.HasPrefix(img, "gcr.io/") || strings.Contains(img, "-docker.pkg.dev/") {
				findings = append(findings, KubeExportFinding{
					Kind: kind, Name: name, Category: "registry",
					Detail:         fmt.Sprintf("Image %q is hosted on GCP Registry", img),
					Recommendation: "Mirror image to Amazon ECR and update image reference.",
				})
			}
		}
	}
	if spec != nil {
		if tpl, ok := spec["template"].(map[string]interface{}); ok {
			if pSpec, ok := tpl["spec"].(map[string]interface{}); ok {
				if cs, ok := pSpec["containers"].([]interface{}); ok {
					checkContainers(cs)
				}
				if ics, ok := pSpec["initContainers"].([]interface{}); ok {
					checkContainers(ics)
				}
			}
		}
	}
	return findings
}

func resolveKubeClusterForAgent(s *Server, name string, targetID int64) (*store.KubeCluster, error) {
	if targetID != 0 {
		id := targetID
		if id < 0 {
			id = -id
		}
		return s.db.GetKubeCluster(id)
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("cluster or target_id is required")
	}
	clusters, err := s.db.ListKubeClusters()
	if err != nil {
		return nil, err
	}
	for i := range clusters {
		if strings.EqualFold(clusters[i].Name, strings.TrimSpace(name)) {
			return &clusters[i], nil
		}
	}
	return nil, fmt.Errorf("no Kubernetes cluster named %q; see kube_targets", name)
}

func toolKubeExportWorkloads(s *Server, r *http.Request, argsMap map[string]interface{}) (string, error) {
	ctx := r.Context()
	raw, _ := json.Marshal(argsMap)
	var args struct {
		Cluster   string `json:"cluster"`
		TargetID  int64  `json:"target_id"`
		Namespace string `json:"namespace"`
		Kinds     string `json:"kinds"`
		Names     string `json:"names"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if strings.TrimSpace(args.Namespace) == "" {
		return "", errors.New("namespace is required")
	}
	if err := inspector.ValidateKubeIdentifier(args.Namespace, "namespace"); err != nil {
		return "", err
	}
	kinds := strings.TrimSpace(args.Kinds)
	if kinds == "" {
		kinds = defaultExportKinds
	}
	if err := inspector.ValidateKubeIdentifier(kinds, "kinds"); err != nil {
		return "", err
	}

	cluster, err := resolveKubeClusterForAgent(s, args.Cluster, args.TargetID)
	if err != nil {
		return "", err
	}

	eng := s.kubeManifestEngine()
	kcPath, ctxName, clean, err := prepareExportKubeconfig(cluster)
	if err != nil {
		return "", err
	}
	defer clean()

	kubectl, err := inspector.ResolveKubectlBinaryForAgent()
	if err != nil {
		return "", err
	}
	kArgs := []string{"--kubeconfig", kcPath}
	if ctxName != "" {
		kArgs = append(kArgs, "--context", ctxName)
	}
	kArgs = append(kArgs, "get", kinds, "-n", args.Namespace, "-o", "json")

	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stdout, stderr, _, runErr := eng.Run(runCtx, kubectl, kArgs)
	if runErr != nil {
		return "", fmt.Errorf("kubectl get failed: %w (%s)", runErr, inspector.RedactAgentSecrets(stderr))
	}

	nameFilter := map[string]bool{}
	for _, n := range strings.Split(args.Names, ",") {
		if trimmed := strings.TrimSpace(n); trimmed != "" {
			nameFilter[trimmed] = true
		}
	}

	exported, err := CleanAndAnalyzeExportedWorkloads(cluster.Name, args.Namespace, []byte(stdout), nameFilter)
	if err != nil {
		return "", err
	}
	out, _ := json.Marshal(exported)
	return string(out), nil
}

func prepareExportKubeconfig(c *store.KubeCluster) (string, string, func(), error) {
	if c.Kubeconfig == "" {
		return "", "", func() {}, errors.New("cluster has no kubeconfig")
	}
	p, clean, err := inspector.WriteTempKubeconfigForAgent(c.Kubeconfig)
	if err != nil {
		return "", "", func() {}, err
	}
	ctx := c.KubeContextName
	if ctx == "" {
		ctx = c.Context
	}
	return p, ctx, clean, nil
}

func toolKubeManifests(s *Server, r *http.Request, argsMap map[string]interface{}) (string, error) {
	raw, _ := json.Marshal(argsMap)
	var args struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(raw, &args)
	if args.ID > 0 {
		m, err := s.db.GetKubeManifest(args.ID)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(m)
		return string(b), nil
	}
	list, err := s.db.ListKubeManifests()
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(map[string]interface{}{
		"manifests": list,
		"kubectl":   inspector.DetectKubectl(),
		"helm":      inspector.DetectHelm(),
	})
	return string(b), nil
}

func toolKubeManifestSave(s *Server, r *http.Request, argsMap map[string]interface{}) (string, error) {
	raw, _ := json.Marshal(argsMap)
	var req store.KubeManifest
	if err := json.Unmarshal(raw, &req); err != nil {
		return "", err
	}
	if strings.TrimSpace(req.Name) == "" {
		return "", errors.New("name is required")
	}
	if err := validateKubeManifestInput(&req); err != nil {
		return "", err
	}
	if existing, err := s.db.GetKubeManifestByName(req.Name); err == nil && existing != nil {
		req.ID = existing.ID
		if err := s.db.UpdateKubeManifest(&req); err != nil {
			return "", err
		}
		updated, _ := s.db.GetKubeManifest(existing.ID)
		b, _ := json.Marshal(updated)
		return string(b), nil
	}
	id, err := s.db.CreateKubeManifest(&req)
	if err != nil {
		return "", err
	}
	created, _ := s.db.GetKubeManifest(id)
	b, _ := json.Marshal(created)
	return string(b), nil
}

func toolKubeManifestExec(s *Server, r *http.Request, argsMap map[string]interface{}) (string, error) {
	ctx := r.Context()
	raw, _ := json.Marshal(argsMap)
	var args struct {
		ManifestID int64  `json:"manifest_id"`
		Cluster    string `json:"cluster"`
		TargetID   int64  `json:"target_id"`
		Namespace  string `json:"namespace"`
		Action     string `json:"action"` // render | dry_run | apply | rollback
		Revision   int    `json:"revision"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	m, err := s.db.GetKubeManifest(args.ManifestID)
	if err != nil {
		return "", fmt.Errorf("manifest %d not found: %w", args.ManifestID, err)
	}
	var clusterID int64
	if args.Cluster != "" || args.TargetID != 0 {
		c, err := resolveKubeClusterForAgent(s, args.Cluster, args.TargetID)
		if err != nil {
			return "", err
		}
		clusterID = c.ID
	} else {
		clusterID = m.DefaultClusterID
	}

	execReq, _, err := s.buildManifestExecRequest(m, clusterID, args.Namespace)
	if err != nil {
		return "", err
	}
	if (args.Action == "apply" || args.Action == "rollback") && execReq.Cluster != nil && execReq.Cluster.KubeMode == "read-only" {
		return "", inspector.ErrKubeReadOnly
	}

	eng := s.kubeManifestEngine()
	var res *inspector.KubeManifestExecResult
	switch args.Action {
	case "render":
		res, err = eng.Render(ctx, execReq)
	case "dry_run":
		res, err = eng.DryRun(ctx, execReq)
	case "apply":
		res, err = eng.Apply(ctx, execReq)
	case "rollback":
		res, err = eng.HelmRollback(ctx, execReq, args.Revision)
	default:
		return "", fmt.Errorf("invalid action %q: must be render, dry_run, apply, or rollback", args.Action)
	}
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(res)
	return string(b), nil
}
