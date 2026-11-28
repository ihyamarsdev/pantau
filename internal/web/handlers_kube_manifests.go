package web

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"pantau/internal/gwupdate"
	"pantau/internal/inspector"
	"pantau/internal/store"
)

func (s *Server) kubeManifestEngine() *inspector.KubeManifestEngine {
	return inspector.NewKubeManifestEngine()
}

// handleKubeCliStatus returns the detection status of kubectl and helm CLIs.
// GET /api/k8s/cli-status?check=1
func (s *Server) handleKubeCliStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	kubectl := inspector.DetectKubectl()
	helm := inspector.DetectHelm()
	resp := map[string]interface{}{
		"kubectl": kubectl,
		"helm":    helm,
	}
	if r.URL.Query().Get("check") == "1" {
		resp["kubectl_update"] = gwupdate.Check(r.Context(), gwupdate.TargetKubectl, kubectl.Version)
		resp["helm_update"] = gwupdate.Check(r.Context(), gwupdate.TargetHelm, helm.Version)
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleKubeHelmInstall downloads, verifies, and installs the requested Helm release.
// POST /api/k8s/helm/install
func (s *Server) handleKubeHelmInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Version) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "version is required"})
		return
	}
	var logBuf bytes.Buffer
	if err := gwupdate.Install(r.Context(), gwupdate.TargetHelm, strings.TrimSpace(body.Version), gwupdate.Dir().Root, &logBuf); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error(), "log": logBuf.String()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":   true,
		"helm": inspector.DetectHelm(),
		"log":  logBuf.String(),
	})
}

// handleKubeManifests handles GET /api/k8s/manifests and POST /api/k8s/manifests.
func (s *Server) handleKubeManifests(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.db.ListKubeManifests()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if list == nil {
			list = []store.KubeManifest{}
		}
		writeJSON(w, http.StatusOK, list)

	case http.MethodPost:
		var req store.KubeManifest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
		if strings.TrimSpace(req.Name) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
			return
		}
		if err := validateKubeManifestInput(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		id, err := s.db.CreateKubeManifest(&req)
		if err != nil {
			if errors.Is(err, store.ErrKubeManifestNameTaken) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		created, err := s.db.GetKubeManifest(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, created)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func validateKubeManifestInput(m *store.KubeManifest) error {
	for relPath := range m.Files {
		if err := inspector.ValidateManifestRelPath(relPath); err != nil {
			return err
		}
	}
	if m.GitPath != "" {
		if err := inspector.ValidateManifestRelPath(m.GitPath); err != nil {
			return err
		}
	}
	if m.DefaultNamespace != "" {
		if err := inspector.ValidateKubeIdentifier(m.DefaultNamespace, "default_namespace"); err != nil {
			return err
		}
	}
	if m.Engine == store.KubeManifestEngineHelm {
		if m.HelmReleaseName != "" {
			if err := inspector.ValidateKubeIdentifier(m.HelmReleaseName, "helm_release_name"); err != nil {
				return err
			}
		}
		if m.HelmChart != "" {
			if err := inspector.ValidateChartRef(m.HelmChart); err != nil {
				return err
			}
		}
	}
	return nil
}

// handleKubeManifestRoute dispatches /api/k8s/manifests/{id}[/{action}].
func (s *Server) handleKubeManifestRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/k8s/manifests/")
	parts := strings.SplitN(strings.Trim(rest, "/"), "/", 2)
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid manifest id"})
		return
	}

	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}

	switch action {
	case "":
		s.handleKubeManifestItem(w, r, id)
	case "render":
		s.handleKubeManifestExec(w, r, id, "render")
	case "dry-run":
		s.handleKubeManifestExec(w, r, id, "dry_run")
	case "apply":
		s.handleKubeManifestExec(w, r, id, "apply")
	case "status":
		s.handleKubeManifestExec(w, r, id, "status")
	case "rollout-status":
		s.handleKubeManifestExec(w, r, id, "rollout_status")
	case "delete":
		s.handleKubeManifestExec(w, r, id, "delete")
	case "runs":
		s.handleKubeManifestRuns(w, r, id)
	case "rollback":
		s.handleKubeManifestRollback(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleKubeManifestItem(w http.ResponseWriter, r *http.Request, id int64) {
	switch r.Method {
	case http.MethodGet:
		m, err := s.db.GetKubeManifest(id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "manifest not found"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, m)

	case http.MethodPut:
		var req store.KubeManifest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
		req.ID = id
		if strings.TrimSpace(req.Name) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
			return
		}
		if err := validateKubeManifestInput(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := s.db.UpdateKubeManifest(&req); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "manifest not found"})
				return
			}
			if errors.Is(err, store.ErrKubeManifestNameTaken) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		updated, err := s.db.GetKubeManifest(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, updated)

	case http.MethodDelete:
		if err := s.db.DeleteKubeManifest(id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "manifest not found"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

type kubeManifestExecBody struct {
	ClusterID int64  `json:"cluster_id"`
	Namespace string `json:"namespace"`
}

func (s *Server) buildManifestExecRequest(m *store.KubeManifest, clusterID int64, namespace string) (inspector.KubeManifestExecRequest, int, error) {
	req := inspector.KubeManifestExecRequest{
		Manifest:     m,
		Namespace:    namespace,
		VaultSecrets: s.vaultSecretsMap(),
	}
	if clusterID > 0 {
		c, err := s.db.GetKubeCluster(clusterID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return req, http.StatusNotFound, errors.New("target cluster not found")
			}
			return req, http.StatusInternalServerError, err
		}
		req.Cluster = c
	}
	if m.SourceType == store.KubeManifestSourceGit && m.GitRepoID > 0 {
		repo, err := s.db.GetGitRepo(m.GitRepoID)
		if err != nil {
			return req, http.StatusBadRequest, errors.New("linked git repository not found")
		}
		req.GitRepoDir = filepath.Join(s.reposDir, repo.Dir)
	}
	return req, 0, nil
}

func (s *Server) handleKubeManifestExec(w http.ResponseWriter, r *http.Request, id int64, action string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	m, err := s.db.GetKubeManifest(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "manifest not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	var body kubeManifestExecBody
	_ = json.NewDecoder(r.Body).Decode(&body)
	clusterID := body.ClusterID
	if clusterID == 0 {
		clusterID = m.DefaultClusterID
	}
	ns := strings.TrimSpace(body.Namespace)
	if ns == "" {
		ns = m.DefaultNamespace
	}

	execReq, statusCode, err := s.buildManifestExecRequest(m, clusterID, ns)
	if err != nil {
		writeJSON(w, statusCode, map[string]string{"error": err.Error()})
		return
	}

	if (action == "apply" || action == "delete") && execReq.Cluster != nil && execReq.Cluster.KubeMode == "read-only" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": inspector.ErrKubeReadOnly.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	eng := s.kubeManifestEngine()
	var res *inspector.KubeManifestExecResult
	switch action {
	case "render":
		res, err = eng.Render(ctx, execReq)
	case "dry_run":
		res, err = eng.DryRun(ctx, execReq)
	case "apply":
		res, err = eng.Apply(ctx, execReq)
	case "status":
		res, err = eng.Status(ctx, execReq)
	case "rollout_status":
		res, err = eng.RolloutStatus(ctx, execReq)
	case "delete":
		res, err = eng.Delete(ctx, execReq)
	}

	if errors.Is(err, inspector.ErrKubeReadOnly) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}

	runRecord := &store.KubeManifestRun{
		ManifestID: m.ID,
		ClusterID:  clusterID,
		Namespace:  ns,
		Action:     action,
		Status:     "success",
	}
	if res != nil {
		runRecord.Status = res.Status
		runRecord.RenderedYAML = res.RenderedYAML
		runRecord.DiffOutput = res.DiffOutput
		runRecord.LogOutput = res.LogOutput
		runRecord.DurationMs = res.DurationMs
	}
	if err != nil {
		runRecord.Status = "failed"
		if runRecord.LogOutput == "" {
			runRecord.LogOutput = inspector.RedactAgentSecrets(err.Error())
		}
	}
	_, _ = s.db.CreateKubeManifestRun(runRecord)

	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{
			"error": err.Error(),
			"run":   runRecord,
		})
		return
	}
	writeJSON(w, http.StatusOK, runRecord)
}

func (s *Server) handleKubeManifestRuns(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	runs, err := s.db.ListKubeManifestRuns(id, 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if runs == nil {
		runs = []store.KubeManifestRun{}
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *Server) handleKubeManifestRollback(w http.ResponseWriter, r *http.Request, id int64) {
	m, err := s.db.GetKubeManifest(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "manifest not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	switch r.Method {
	case http.MethodGet:
		clusterID, _ := strconv.ParseInt(r.URL.Query().Get("cluster_id"), 10, 64)
		if clusterID == 0 {
			clusterID = m.DefaultClusterID
		}
		ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
		if ns == "" {
			ns = m.DefaultNamespace
		}
		execReq, statusCode, err := s.buildManifestExecRequest(m, clusterID, ns)
		if err != nil {
			writeJSON(w, statusCode, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		revs, err := s.kubeManifestEngine().HelmHistory(ctx, execReq)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if revs == nil {
			revs = []inspector.HelmReleaseRevision{}
		}
		writeJSON(w, http.StatusOK, revs)

	case http.MethodPost:
		var body struct {
			ClusterID int64  `json:"cluster_id"`
			Namespace string `json:"namespace"`
			Revision  int    `json:"revision"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
		clusterID := body.ClusterID
		if clusterID == 0 {
			clusterID = m.DefaultClusterID
		}
		ns := strings.TrimSpace(body.Namespace)
		if ns == "" {
			ns = m.DefaultNamespace
		}
		execReq, statusCode, err := s.buildManifestExecRequest(m, clusterID, ns)
		if err != nil {
			writeJSON(w, statusCode, map[string]string{"error": err.Error()})
			return
		}
		if execReq.Cluster != nil && execReq.Cluster.KubeMode == "read-only" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": inspector.ErrKubeReadOnly.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		res, err := s.kubeManifestEngine().HelmRollback(ctx, execReq, body.Revision)
		if errors.Is(err, inspector.ErrKubeReadOnly) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		runRecord := &store.KubeManifestRun{
			ManifestID: m.ID,
			ClusterID:  clusterID,
			Namespace:  ns,
			Action:     "rollback",
			Status:     "success",
		}
		if res != nil {
			runRecord.Status = res.Status
			runRecord.LogOutput = res.LogOutput
			runRecord.DurationMs = res.DurationMs
		}
		if err != nil {
			runRecord.Status = "failed"
			if runRecord.LogOutput == "" {
				runRecord.LogOutput = inspector.RedactAgentSecrets(err.Error())
			}
		}
		_, _ = s.db.CreateKubeManifestRun(runRecord)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{
				"error": err.Error(),
				"run":   runRecord,
			})
			return
		}
		writeJSON(w, http.StatusOK, runRecord)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
