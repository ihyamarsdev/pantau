package inspector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"pantau/internal/gwupdate"
	"pantau/internal/store"
	"pantau/internal/vault"
)

// ErrKubeReadOnly is returned when a mutating operation is attempted on a read-only cluster.
var ErrKubeReadOnly = errors.New("cluster is read-only: mutating operations are forbidden")

// HelmStatus describes the detected helm CLI binary.
type HelmStatus struct {
	Path            string `json:"path,omitempty"`
	Version         string `json:"version,omitempty"`
	Source          string `json:"source"` // managed | system | env | missing
	SystemAvailable bool   `json:"system_available"`
	SystemVersion   string `json:"system_version,omitempty"`
}

// ResolveHelmBinary locates the helm binary in priority order:
// PANTAU_HELM_BIN > <data>/cli/helm > PATH.
func ResolveHelmBinary() (string, error) {
	if envBin := strings.TrimSpace(os.Getenv("PANTAU_HELM_BIN")); envBin != "" {
		if _, err := os.Stat(envBin); err == nil {
			return envBin, nil
		}
		return "", fmt.Errorf("PANTAU_HELM_BIN %q not found", envBin)
	}
	if managed, ok := gwupdate.Dir().ManagedBinary("helm"); ok {
		return managed, nil
	}
	return exec.LookPath("helm")
}

// ResolveKubectlBinaryForAgent exposes resolveKubectlBinary for internal/web agent tools.
func ResolveKubectlBinaryForAgent() (string, error) {
	return resolveKubectlBinary()
}

// WriteTempKubeconfigForAgent exposes writeTempKubeconfig for internal/web agent tools.
func WriteTempKubeconfigForAgent(raw string) (string, func(), error) {
	return writeTempKubeconfig(raw)
}

// DetectKubectl probes the available kubectl binary and its version.
func DetectKubectl() KubectlStatus {
	return detectKubectl()
}

// DetectHelm probes the available helm binary and its version.
func DetectHelm() HelmStatus {
	var s HelmStatus
	if envBin := strings.TrimSpace(os.Getenv("PANTAU_HELM_BIN")); envBin != "" {
		if _, err := os.Stat(envBin); err == nil {
			s.Path = envBin
			s.Source = "env"
			s.Version = helmClientVersion(envBin)
		} else {
			s.Source = "missing"
		}
	} else if managed, ok := gwupdate.Dir().ManagedBinary("helm"); ok {
		s.Path = managed
		s.Source = "managed"
		s.Version = helmClientVersion(managed)
	} else if sys, err := exec.LookPath("helm"); err == nil {
		s.Path = sys
		s.Source = "system"
		s.Version = helmClientVersion(sys)
	} else {
		s.Source = "missing"
	}

	if sys, err := exec.LookPath("helm"); err == nil {
		s.SystemAvailable = true
		s.SystemVersion = helmClientVersion(sys)
	}
	return s
}

func helmClientVersion(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version", "--short").Output()
	if err != nil {
		return ""
	}
	return gwupdate.ExtractVersion(string(out))
}

const forbiddenShellChars = ";|&$`()<>\n\r\x00\\'\""

// ValidateKubeIdentifier validates a Helm release name, Kubernetes namespace, or context name
// against flag injection (leading '-') and shell metacharacters.
func ValidateKubeIdentifier(s, kind string) error {
	if s == "" {
		return fmt.Errorf("%s is required", kind)
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("invalid %s %q: cannot start with '-'", kind, s)
	}
	if strings.Contains(s, "..") {
		return fmt.Errorf("invalid %s %q: path traversal '..' not allowed", kind, s)
	}
	if strings.ContainsAny(s, forbiddenShellChars+" \t") {
		return fmt.Errorf("invalid %s %q: contains forbidden characters", kind, s)
	}
	return nil
}

// ValidateChartRef validates a Helm chart reference (repo/chart, oci://..., https://..., or local path).
func ValidateChartRef(s string) error {
	if s == "" {
		return errors.New("helm_chart is required")
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("invalid helm_chart %q: cannot start with '-'", s)
	}
	if strings.Contains(s, "..") {
		return fmt.Errorf("invalid helm_chart %q: path traversal '..' not allowed", s)
	}
	if strings.ContainsAny(s, forbiddenShellChars+" \t") {
		return fmt.Errorf("invalid helm_chart %q: contains forbidden characters", s)
	}
	return nil
}

// ValidateManifestRelPath validates a relative file or subfolder path inside a manifest workspace.
func ValidateManifestRelPath(p string) error {
	if p == "" {
		return errors.New("manifest path cannot be empty")
	}
	if strings.HasPrefix(p, "-") {
		return fmt.Errorf("invalid path %q: cannot start with '-'", p)
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return fmt.Errorf("invalid path %q: must be relative", p)
	}
	if strings.ContainsAny(p, forbiddenShellChars) {
		return fmt.Errorf("invalid path %q: contains forbidden characters", p)
	}
	cleaned := filepath.Clean(p)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || strings.Contains(p, "..") {
		return fmt.Errorf("invalid path %q: path traversal not allowed", p)
	}
	return nil
}

// KubeCommandRunner executes a binary with args (without a shell) and returns stdout, stderr, exitCode, err.
type KubeCommandRunner func(ctx context.Context, bin string, args []string) (stdout, stderr string, exitCode int, err error)

func defaultKubeCommandRunner(ctx context.Context, bin string, args []string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- bin is resolved from trusted paths and args are validated slices, never via sh -c
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return outBuf.String(), errBuf.String(), exitCode, err
}

// KubeManifestExecRequest holds all inputs needed to render, dry-run, apply, or rollback a manifest.
type KubeManifestExecRequest struct {
	Manifest       *store.KubeManifest
	Cluster        *store.KubeCluster // optional for local render
	Namespace      string
	GitRepoDir     string            // resolved root directory of cloned repo when source_type == "git"
	VaultSecrets   map[string]string // resolved vault secrets for {{ vault.KEY }} substitution
	KubeconfigPath string            // optional pre-materialized kubeconfig path
	KubeContext    string            // optional context override
}

// KubeManifestExecResult holds redacted outputs from a manifest operation.
type KubeManifestExecResult struct {
	Status       string `json:"status"` // success | failed
	RenderedYAML string `json:"rendered_yaml,omitempty"`
	DiffOutput   string `json:"diff_output,omitempty"`
	LogOutput    string `json:"log_output,omitempty"`
	DurationMs   int64  `json:"duration_ms"`
}

// HelmReleaseRevision represents one entry from `helm history -o json`.
type HelmReleaseRevision struct {
	Revision    int    `json:"revision"`
	Updated     string `json:"updated"`
	Status      string `json:"status"`
	Chart       string `json:"chart"`
	AppVersion  string `json:"app_version"`
	Description string `json:"description"`
}

// KubeManifestEngine executes raw, kustomize, and helm manifest operations.
type KubeManifestEngine struct {
	Run        KubeCommandRunner
	KubectlBin string
	HelmBin    string
}

// NewKubeManifestEngine creates an engine with default OS command execution.
func NewKubeManifestEngine() *KubeManifestEngine {
	return &KubeManifestEngine{
		Run: defaultKubeCommandRunner,
	}
}

func (e *KubeManifestEngine) runner() KubeCommandRunner {
	if e.Run != nil {
		return e.Run
	}
	return defaultKubeCommandRunner
}

func (e *KubeManifestEngine) kubectlPath() (string, error) {
	if e.KubectlBin != "" {
		return e.KubectlBin, nil
	}
	return resolveKubectlBinary()
}

func (e *KubeManifestEngine) helmPath() (string, error) {
	if e.HelmBin != "" {
		return e.HelmBin, nil
	}
	return ResolveHelmBinary()
}

// materializeWorkspace creates a 0700 temp directory, writes all manifest files with 0600 permissions
// after substituting {{ vault.KEY }} placeholders, and returns the dir path + cleanup func.
func materializeWorkspace(req KubeManifestExecRequest) (string, func(), error) {
	dir, err := os.MkdirTemp("", "pantau-k8s-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp workspace: %w", err)
	}
	cleanup := func() {
		_ = os.RemoveAll(dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("chmod temp workspace: %w", err)
	}

	m := req.Manifest
	if m == nil {
		cleanup()
		return "", nil, errors.New("manifest is required")
	}

	if m.SourceType == store.KubeManifestSourceGit {
		if req.GitRepoDir == "" {
			cleanup()
			return "", nil, errors.New("git repository directory is required for git source")
		}
		srcRoot := req.GitRepoDir
		if m.GitPath != "" {
			if err := ValidateManifestRelPath(m.GitPath); err != nil {
				cleanup()
				return "", nil, err
			}
			srcRoot = filepath.Join(req.GitRepoDir, filepath.FromSlash(m.GitPath))
		}
		err = filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(srcRoot, path)
			if err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
			dst := filepath.Join(dir, rel)
			if d.IsDir() {
				if d.Name() == ".git" {
					return filepath.SkipDir
				}
				return os.MkdirAll(dst, 0o700)
			}
			raw, err := os.ReadFile(path) // #nosec G304 -- path is within validated srcRoot
			if err != nil {
				return err
			}
			content := string(raw)
			if isYAMLFile(rel) && len(req.VaultSecrets) > 0 {
				rendered, err := vault.Render(content, req.VaultSecrets)
				if err != nil {
					return fmt.Errorf("render vault secrets in %s: %w", rel, err)
				}
				content = rendered
			}
			return os.WriteFile(dst, []byte(content), 0o600)
		})
		if err != nil {
			cleanup()
			return "", nil, fmt.Errorf("materialize git workspace: %w", err)
		}
		return dir, cleanup, nil
	}

	// Inline mode
	for relPath, content := range m.Files {
		if err := ValidateManifestRelPath(relPath); err != nil {
			cleanup()
			return "", nil, err
		}
		dst := filepath.Join(dir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("mkdir %s: %w", relPath, err)
		}
		finalContent := content
		if len(req.VaultSecrets) > 0 {
			rendered, err := vault.Render(content, req.VaultSecrets)
			if err != nil {
				cleanup()
				return "", nil, fmt.Errorf("render vault secrets in %s: %w", relPath, err)
			}
			finalContent = rendered
		}
		if err := os.WriteFile(dst, []byte(finalContent), 0o600); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("write %s: %w", relPath, err)
		}
	}
	return dir, cleanup, nil
}

func isYAMLFile(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".yaml" || ext == ".yml"
}

func prepareKubeconfig(req KubeManifestExecRequest) (kcPath string, ctxName string, cleanup func(), err error) {
	if req.KubeconfigPath != "" {
		return req.KubeconfigPath, req.KubeContext, func() {}, nil
	}
	if req.Cluster == nil {
		return "", "", func() {}, errors.New("target cluster is required")
	}
	if req.Cluster.Kubeconfig == "" {
		return "", "", func() {}, errors.New("target cluster has no kubeconfig")
	}
	p, clean, err := writeTempKubeconfig(req.Cluster.Kubeconfig)
	if err != nil {
		return "", "", func() {}, err
	}
	ctx := req.KubeContext
	if ctx == "" {
		ctx = req.Cluster.KubeContextName
	}
	if ctx == "" {
		ctx = req.Cluster.Context
	}
	if ctx != "" {
		if err := ValidateKubeIdentifier(ctx, "context"); err != nil {
			clean()
			return "", "", func() {}, err
		}
	}
	return p, ctx, clean, nil
}

func helmValuesArgs(dir string, m *store.KubeManifest) []string {
	var args []string
	// Check for values.yaml or values.yml in workspace
	for _, candidate := range []string{"values.yaml", "values.yml"} {
		p := filepath.Join(dir, candidate)
		if _, err := os.Stat(p); err == nil {
			args = append(args, "-f", p)
			break
		}
	}
	if m.HelmRepoURL != "" {
		args = append(args, "--repo", m.HelmRepoURL)
	}
	if m.HelmVersion != "" {
		args = append(args, "--version", m.HelmVersion)
	}
	return args
}

func validateHelmInputs(m *store.KubeManifest, ns string) error {
	if err := ValidateKubeIdentifier(m.HelmReleaseName, "helm_release_name"); err != nil {
		return err
	}
	if err := ValidateChartRef(m.HelmChart); err != nil {
		return err
	}
	if ns != "" {
		if err := ValidateKubeIdentifier(ns, "namespace"); err != nil {
			return err
		}
	}
	if m.HelmRepoURL != "" && strings.HasPrefix(m.HelmRepoURL, "-") {
		return fmt.Errorf("invalid helm_repo_url %q", m.HelmRepoURL)
	}
	if m.HelmVersion != "" {
		if err := ValidateKubeIdentifier(m.HelmVersion, "helm_version"); err != nil {
			return err
		}
	}
	return nil
}

// Render renders manifests locally without touching any cluster (allowed even for read-only clusters).
func (e *KubeManifestEngine) Render(ctx context.Context, req KubeManifestExecRequest) (*KubeManifestExecResult, error) {
	start := time.Now()
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" && req.Manifest != nil {
		ns = strings.TrimSpace(req.Manifest.DefaultNamespace)
	}
	if ns != "" {
		if err := ValidateKubeIdentifier(ns, "namespace"); err != nil {
			return nil, err
		}
	}

	dir, cleanup, err := materializeWorkspace(req)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	res := &KubeManifestExecResult{Status: "success"}

	switch req.Manifest.Engine {
	case store.KubeManifestEngineRaw:
		var names []string
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return walkErr
			}
			if isYAMLFile(d.Name()) {
				names = append(names, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		sort.Strings(names)
		var docs []string
		for _, p := range names {
			b, err := os.ReadFile(p) // #nosec G304 -- path is inside temp workspace
			if err != nil {
				return nil, err
			}
			trimmed := strings.TrimSpace(string(b))
			if trimmed != "" {
				docs = append(docs, trimmed)
			}
		}
		res.RenderedYAML = RedactAgentSecrets(strings.Join(docs, "\n---\n"))
		res.LogOutput = fmt.Sprintf("rendered %d raw YAML file(s)", len(docs))

	case store.KubeManifestEngineKustomize:
		kubectl, err := e.kubectlPath()
		if err != nil {
			return nil, fmt.Errorf("kubectl not available: %w", err)
		}
		stdout, stderr, _, runErr := e.runner()(ctx, kubectl, []string{"kustomize", dir})
		res.RenderedYAML = RedactAgentSecrets(stdout)
		res.LogOutput = RedactAgentSecrets(stderr)
		if runErr != nil {
			res.Status = "failed"
			res.DurationMs = time.Since(start).Milliseconds()
			return res, fmt.Errorf("kubectl kustomize failed: %w", runErr)
		}

	case store.KubeManifestEngineHelm:
		if err := validateHelmInputs(req.Manifest, ns); err != nil {
			return nil, err
		}
		helm, err := e.helmPath()
		if err != nil {
			return nil, fmt.Errorf("helm not available: %w", err)
		}
		args := []string{"template", req.Manifest.HelmReleaseName, req.Manifest.HelmChart}
		if ns != "" {
			args = append(args, "-n", ns)
		}
		args = append(args, helmValuesArgs(dir, req.Manifest)...)
		stdout, stderr, _, runErr := e.runner()(ctx, helm, args)
		res.RenderedYAML = RedactAgentSecrets(stdout)
		res.LogOutput = RedactAgentSecrets(stderr)
		if runErr != nil {
			res.Status = "failed"
			res.DurationMs = time.Since(start).Milliseconds()
			return res, fmt.Errorf("helm template failed: %w", runErr)
		}

	default:
		return nil, fmt.Errorf("unsupported engine %q", req.Manifest.Engine)
	}

	res.DurationMs = time.Since(start).Milliseconds()
	return res, nil
}

// DryRun runs server-side dry-run and diff against the target cluster.
func (e *KubeManifestEngine) DryRun(ctx context.Context, req KubeManifestExecRequest) (*KubeManifestExecResult, error) {
	start := time.Now()
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" && req.Manifest != nil {
		ns = strings.TrimSpace(req.Manifest.DefaultNamespace)
	}
	if ns != "" {
		if err := ValidateKubeIdentifier(ns, "namespace"); err != nil {
			return nil, err
		}
	}

	kcPath, ctxName, kcCleanup, err := prepareKubeconfig(req)
	if err != nil {
		return nil, err
	}
	defer kcCleanup()

	dir, wsCleanup, err := materializeWorkspace(req)
	if err != nil {
		return nil, err
	}
	defer wsCleanup()

	res := &KubeManifestExecResult{Status: "success"}

	switch req.Manifest.Engine {
	case store.KubeManifestEngineRaw, store.KubeManifestEngineKustomize:
		kubectl, err := e.kubectlPath()
		if err != nil {
			return nil, fmt.Errorf("kubectl not available: %w", err)
		}
		baseArgs := []string{"--kubeconfig", kcPath}
		if ctxName != "" {
			baseArgs = append(baseArgs, "--context", ctxName)
		}
		if ns != "" {
			baseArgs = append(baseArgs, "-n", ns)
		}

		flag := "-f"
		if req.Manifest.Engine == store.KubeManifestEngineKustomize {
			flag = "-k"
		}

		// 1. kubectl diff (exit code 1 means diff found, which is normal)
		diffArgs := append(append([]string{}, baseArgs...), "diff", flag, dir)
		diffOut, diffErrOut, diffCode, diffErr := e.runner()(ctx, kubectl, diffArgs)
		if diffErr != nil && diffCode != 1 {
			res.DiffOutput = RedactAgentSecrets(diffOut + "\n" + diffErrOut)
		} else {
			res.DiffOutput = RedactAgentSecrets(diffOut)
		}

		// 2. kubectl apply --dry-run=server -o yaml
		dryArgs := append(append([]string{}, baseArgs...), "apply", flag, dir, "--dry-run=server", "-o", "yaml")
		dryOut, dryErrOut, _, dryErr := e.runner()(ctx, kubectl, dryArgs)
		res.RenderedYAML = RedactAgentSecrets(dryOut)
		res.LogOutput = RedactAgentSecrets(strings.TrimSpace(diffErrOut + "\n" + dryErrOut))
		if dryErr != nil {
			res.Status = "failed"
			res.DurationMs = time.Since(start).Milliseconds()
			return res, fmt.Errorf("kubectl dry-run failed: %w", dryErr)
		}

	case store.KubeManifestEngineHelm:
		if err := validateHelmInputs(req.Manifest, ns); err != nil {
			return nil, err
		}
		helm, err := e.helmPath()
		if err != nil {
			return nil, fmt.Errorf("helm not available: %w", err)
		}
		args := []string{"upgrade", "--install", req.Manifest.HelmReleaseName, req.Manifest.HelmChart,
			"--kubeconfig", kcPath, "--dry-run"}
		if ctxName != "" {
			args = append(args, "--kube-context", ctxName)
		}
		if ns != "" {
			args = append(args, "-n", ns, "--create-namespace")
		}
		args = append(args, helmValuesArgs(dir, req.Manifest)...)
		stdout, stderr, _, runErr := e.runner()(ctx, helm, args)
		res.RenderedYAML = RedactAgentSecrets(stdout)
		res.LogOutput = RedactAgentSecrets(stderr)
		if runErr != nil {
			res.Status = "failed"
			res.DurationMs = time.Since(start).Milliseconds()
			return res, fmt.Errorf("helm dry-run failed: %w", runErr)
		}

	default:
		return nil, fmt.Errorf("unsupported engine %q", req.Manifest.Engine)
	}

	res.DurationMs = time.Since(start).Milliseconds()
	return res, nil
}

// Apply applies the manifest to the target cluster. Forbidden if cluster.KubeMode == "read-only".
func (e *KubeManifestEngine) Apply(ctx context.Context, req KubeManifestExecRequest) (*KubeManifestExecResult, error) {
	if req.Cluster != nil && req.Cluster.KubeMode == "read-only" {
		return nil, ErrKubeReadOnly
	}

	start := time.Now()
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" && req.Manifest != nil {
		ns = strings.TrimSpace(req.Manifest.DefaultNamespace)
	}
	if ns != "" {
		if err := ValidateKubeIdentifier(ns, "namespace"); err != nil {
			return nil, err
		}
	}

	kcPath, ctxName, kcCleanup, err := prepareKubeconfig(req)
	if err != nil {
		return nil, err
	}
	defer kcCleanup()

	dir, wsCleanup, err := materializeWorkspace(req)
	if err != nil {
		return nil, err
	}
	defer wsCleanup()

	res := &KubeManifestExecResult{Status: "success"}

	switch req.Manifest.Engine {
	case store.KubeManifestEngineRaw, store.KubeManifestEngineKustomize:
		kubectl, err := e.kubectlPath()
		if err != nil {
			return nil, fmt.Errorf("kubectl not available: %w", err)
		}
		args := []string{"--kubeconfig", kcPath}
		if ctxName != "" {
			args = append(args, "--context", ctxName)
		}
		if ns != "" {
			args = append(args, "-n", ns)
		}
		flag := "-f"
		if req.Manifest.Engine == store.KubeManifestEngineKustomize {
			flag = "-k"
		}
		args = append(args, "apply", flag, dir)
		stdout, stderr, _, runErr := e.runner()(ctx, kubectl, args)
		res.LogOutput = RedactAgentSecrets(strings.TrimSpace(stdout + "\n" + stderr))
		if runErr != nil {
			res.Status = "failed"
			res.DurationMs = time.Since(start).Milliseconds()
			return res, fmt.Errorf("kubectl apply failed: %w", runErr)
		}

	case store.KubeManifestEngineHelm:
		if err := validateHelmInputs(req.Manifest, ns); err != nil {
			return nil, err
		}
		helm, err := e.helmPath()
		if err != nil {
			return nil, fmt.Errorf("helm not available: %w", err)
		}
		args := []string{"upgrade", "--install", req.Manifest.HelmReleaseName, req.Manifest.HelmChart,
			"--kubeconfig", kcPath}
		if ctxName != "" {
			args = append(args, "--kube-context", ctxName)
		}
		if ns != "" {
			args = append(args, "-n", ns, "--create-namespace")
		}
		args = append(args, helmValuesArgs(dir, req.Manifest)...)
		stdout, stderr, _, runErr := e.runner()(ctx, helm, args)
		res.LogOutput = RedactAgentSecrets(strings.TrimSpace(stdout + "\n" + stderr))
		if runErr != nil {
			res.Status = "failed"
			res.DurationMs = time.Since(start).Milliseconds()
			return res, fmt.Errorf("helm upgrade failed: %w", runErr)
		}

	default:
		return nil, fmt.Errorf("unsupported engine %q", req.Manifest.Engine)
	}

	res.DurationMs = time.Since(start).Milliseconds()
	return res, nil
}

// HelmHistory returns release revision history for a Helm manifest.
func (e *KubeManifestEngine) HelmHistory(ctx context.Context, req KubeManifestExecRequest) ([]HelmReleaseRevision, error) {
	if req.Manifest == nil || req.Manifest.Engine != store.KubeManifestEngineHelm {
		return nil, errors.New("helm history is only supported for helm manifests")
	}
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" {
		ns = strings.TrimSpace(req.Manifest.DefaultNamespace)
	}
	if err := ValidateKubeIdentifier(req.Manifest.HelmReleaseName, "helm_release_name"); err != nil {
		return nil, err
	}
	if ns != "" {
		if err := ValidateKubeIdentifier(ns, "namespace"); err != nil {
			return nil, err
		}
	}

	kcPath, ctxName, kcCleanup, err := prepareKubeconfig(req)
	if err != nil {
		return nil, err
	}
	defer kcCleanup()

	helm, err := e.helmPath()
	if err != nil {
		return nil, fmt.Errorf("helm not available: %w", err)
	}
	args := []string{"history", req.Manifest.HelmReleaseName, "--kubeconfig", kcPath, "-o", "json"}
	if ctxName != "" {
		args = append(args, "--kube-context", ctxName)
	}
	if ns != "" {
		args = append(args, "-n", ns)
	}
	stdout, stderr, _, runErr := e.runner()(ctx, helm, args)
	if runErr != nil {
		return nil, fmt.Errorf("helm history failed: %w (%s)", runErr, RedactAgentSecrets(stderr))
	}
	var revs []HelmReleaseRevision
	if strings.TrimSpace(stdout) != "" {
		if err := json.Unmarshal([]byte(stdout), &revs); err != nil {
			return nil, fmt.Errorf("parse helm history: %w", err)
		}
	}
	return revs, nil
}

// HelmRollback rolls back a Helm release to the specified revision. Forbidden on read-only clusters.
func (e *KubeManifestEngine) HelmRollback(ctx context.Context, req KubeManifestExecRequest, revision int) (*KubeManifestExecResult, error) {
	if req.Cluster != nil && req.Cluster.KubeMode == "read-only" {
		return nil, ErrKubeReadOnly
	}
	if req.Manifest == nil || req.Manifest.Engine != store.KubeManifestEngineHelm {
		return nil, errors.New("helm rollback is only supported for helm manifests")
	}
	if revision <= 0 {
		return nil, errors.New("revision must be a positive integer")
	}
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" {
		ns = strings.TrimSpace(req.Manifest.DefaultNamespace)
	}
	if err := ValidateKubeIdentifier(req.Manifest.HelmReleaseName, "helm_release_name"); err != nil {
		return nil, err
	}
	if ns != "" {
		if err := ValidateKubeIdentifier(ns, "namespace"); err != nil {
			return nil, err
		}
	}

	start := time.Now()
	kcPath, ctxName, kcCleanup, err := prepareKubeconfig(req)
	if err != nil {
		return nil, err
	}
	defer kcCleanup()

	helm, err := e.helmPath()
	if err != nil {
		return nil, fmt.Errorf("helm not available: %w", err)
	}
	args := []string{"rollback", req.Manifest.HelmReleaseName, strconv.Itoa(revision), "--kubeconfig", kcPath}
	if ctxName != "" {
		args = append(args, "--kube-context", ctxName)
	}
	if ns != "" {
		args = append(args, "-n", ns)
	}
	stdout, stderr, _, runErr := e.runner()(ctx, helm, args)
	res := &KubeManifestExecResult{
		Status:     "success",
		LogOutput:  RedactAgentSecrets(strings.TrimSpace(stdout + "\n" + stderr)),
		DurationMs: time.Since(start).Milliseconds(),
	}
	if runErr != nil {
		res.Status = "failed"
		return res, fmt.Errorf("helm rollback failed: %w", runErr)
	}
	return res, nil
}

// Status returns live resource status (`kubectl get` or `helm status`) for the manifest.
func (e *KubeManifestEngine) Status(ctx context.Context, req KubeManifestExecRequest) (*KubeManifestExecResult, error) {
	return e.runKubectlOrHelmAction(ctx, req, "status")
}

// RolloutStatus checks rollout status (`kubectl rollout status` or `helm status`) for the manifest.
func (e *KubeManifestEngine) RolloutStatus(ctx context.Context, req KubeManifestExecRequest) (*KubeManifestExecResult, error) {
	return e.runKubectlOrHelmAction(ctx, req, "rollout_status")
}

// Delete removes resources defined by the manifest (`kubectl delete` or `helm uninstall`). Forbidden on read-only clusters.
func (e *KubeManifestEngine) Delete(ctx context.Context, req KubeManifestExecRequest) (*KubeManifestExecResult, error) {
	if req.Cluster != nil && req.Cluster.KubeMode == "read-only" {
		return nil, ErrKubeReadOnly
	}
	return e.runKubectlOrHelmAction(ctx, req, "delete")
}

func (e *KubeManifestEngine) runKubectlOrHelmAction(ctx context.Context, req KubeManifestExecRequest, kind string) (*KubeManifestExecResult, error) {
	start := time.Now()
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" && req.Manifest != nil {
		ns = strings.TrimSpace(req.Manifest.DefaultNamespace)
	}
	if ns != "" {
		if err := ValidateKubeIdentifier(ns, "namespace"); err != nil {
			return nil, err
		}
	}

	kcPath, ctxName, kcCleanup, err := prepareKubeconfig(req)
	if err != nil {
		return nil, err
	}
	defer kcCleanup()

	res := &KubeManifestExecResult{Status: "success"}

	if req.Manifest.Engine == store.KubeManifestEngineHelm {
		if err := ValidateKubeIdentifier(req.Manifest.HelmReleaseName, "helm_release_name"); err != nil {
			return nil, err
		}
		helm, err := e.helmPath()
		if err != nil {
			return nil, fmt.Errorf("helm not available: %w", err)
		}
		sub := "status"
		if kind == "delete" {
			sub = "uninstall"
		}
		args := []string{sub, req.Manifest.HelmReleaseName, "--kubeconfig", kcPath}
		if ctxName != "" {
			args = append(args, "--kube-context", ctxName)
		}
		if ns != "" {
			args = append(args, "-n", ns)
		}
		stdout, stderr, _, runErr := e.runner()(ctx, helm, args)
		res.LogOutput = RedactAgentSecrets(strings.TrimSpace(stdout + "\n" + stderr))
		res.DurationMs = time.Since(start).Milliseconds()
		if runErr != nil {
			res.Status = "failed"
			return res, fmt.Errorf("helm %s failed: %w", sub, runErr)
		}
		return res, nil
	}

	dir, wsCleanup, err := materializeWorkspace(req)
	if err != nil {
		return nil, err
	}
	defer wsCleanup()

	kubectl, err := e.kubectlPath()
	if err != nil {
		return nil, fmt.Errorf("kubectl not available: %w", err)
	}
	args := []string{"--kubeconfig", kcPath}
	if ctxName != "" {
		args = append(args, "--context", ctxName)
	}
	if ns != "" {
		args = append(args, "-n", ns)
	}
	flag := "-f"
	if req.Manifest.Engine == store.KubeManifestEngineKustomize {
		flag = "-k"
	}
	switch kind {
	case "status":
		args = append(args, "get", flag, dir)
	case "rollout_status":
		args = append(args, "rollout", "status", flag, dir, "--timeout=30s")
	case "delete":
		args = append(args, "delete", flag, dir)
	}
	stdout, stderr, _, runErr := e.runner()(ctx, kubectl, args)
	res.LogOutput = RedactAgentSecrets(strings.TrimSpace(stdout + "\n" + stderr))
	res.DurationMs = time.Since(start).Milliseconds()
	if runErr != nil {
		res.Status = "failed"
		return res, fmt.Errorf("kubectl %s failed: %w", kind, runErr)
	}
	return res, nil
}
