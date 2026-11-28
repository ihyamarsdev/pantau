package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	KubeManifestEngineRaw       = "raw"
	KubeManifestEngineKustomize = "kustomize"
	KubeManifestEngineHelm      = "helm"

	KubeManifestSourceInline = "inline"
	KubeManifestSourceGit    = "git"

	maxKubeManifestRunsPerManifest = 50
)

var ErrKubeManifestNameTaken = errors.New("a manifest with this name already exists")

// KubeManifest stores a Kubernetes manifest definition (raw YAML, Kustomize, or Helm).
type KubeManifest struct {
	ID               int64             `json:"id"`
	Name             string            `json:"name"`
	Description      string            `json:"description"`
	Engine           string            `json:"engine"`      // raw | kustomize | helm
	SourceType       string            `json:"source_type"` // inline | git
	Files            map[string]string `json:"files,omitempty"`
	FilesJSON        string            `json:"-"`
	GitRepoID        int64             `json:"git_repo_id,omitempty"`
	GitPath          string            `json:"git_path,omitempty"`
	HelmChart        string            `json:"helm_chart,omitempty"`
	HelmRepoURL      string            `json:"helm_repo_url,omitempty"`
	HelmVersion      string            `json:"helm_version,omitempty"`
	HelmReleaseName  string            `json:"helm_release_name,omitempty"`
	DefaultClusterID int64             `json:"default_cluster_id,omitempty"`
	DefaultNamespace string            `json:"default_namespace,omitempty"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`

	LastRunStatus    string     `json:"last_run_status,omitempty"`
	LastRunAction    string     `json:"last_run_action,omitempty"`
	LastRunCreatedAt *time.Time `json:"last_run_at,omitempty"`
}

// KubeManifestRun stores one execution record (render, dry_run, apply, rollback) for a manifest.
type KubeManifestRun struct {
	ID           int64     `json:"id"`
	ManifestID   int64     `json:"manifest_id"`
	ClusterID    int64     `json:"cluster_id"`
	Namespace    string    `json:"namespace"`
	Action       string    `json:"action"` // render | dry_run | apply | rollback
	Status       string    `json:"status"` // success | failed
	RenderedYAML string    `json:"rendered_yaml,omitempty"`
	DiffOutput   string    `json:"diff_output,omitempty"`
	LogOutput    string    `json:"log_output,omitempty"`
	DurationMs   int64     `json:"duration_ms"`
	CreatedAt    time.Time `json:"created_at"`
}

const kubeManifestColumns = `id, name, description, engine, source_type, files_json, git_repo_id, git_path,
	helm_chart, helm_repo_url, helm_version, helm_release_name, default_cluster_id, default_namespace,
	created_at, updated_at`

func normalizeManifestEngine(engine string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case KubeManifestEngineRaw, "":
		return KubeManifestEngineRaw, nil
	case KubeManifestEngineKustomize:
		return KubeManifestEngineKustomize, nil
	case KubeManifestEngineHelm:
		return KubeManifestEngineHelm, nil
	default:
		return "", fmt.Errorf("invalid manifest engine %q: must be raw, kustomize, or helm", engine)
	}
}

func normalizeManifestSourceType(src string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(src)) {
	case KubeManifestSourceInline, "":
		return KubeManifestSourceInline, nil
	case KubeManifestSourceGit:
		return KubeManifestSourceGit, nil
	default:
		return "", fmt.Errorf("invalid source_type %q: must be inline or git", src)
	}
}

func encodeManifestFiles(files map[string]string, rawJSON string) (string, map[string]string, error) {
	if files != nil {
		b, err := json.Marshal(files)
		if err != nil {
			return "", nil, fmt.Errorf("marshal files: %w", err)
		}
		return string(b), files, nil
	}
	if strings.TrimSpace(rawJSON) == "" {
		return "{}", map[string]string{}, nil
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return "", nil, fmt.Errorf("invalid files_json: %w", err)
	}
	if parsed == nil {
		parsed = map[string]string{}
	}
	return rawJSON, parsed, nil
}

func scanKubeManifest(s rowScanner) (KubeManifest, error) {
	var m KubeManifest
	err := s.Scan(&m.ID, &m.Name, &m.Description, &m.Engine, &m.SourceType, &m.FilesJSON,
		&m.GitRepoID, &m.GitPath, &m.HelmChart, &m.HelmRepoURL, &m.HelmVersion, &m.HelmReleaseName,
		&m.DefaultClusterID, &m.DefaultNamespace, &m.CreatedAt, &m.UpdatedAt)
	if err != nil {
		return m, err
	}
	if m.FilesJSON != "" {
		_ = json.Unmarshal([]byte(m.FilesJSON), &m.Files)
	}
	if m.Files == nil {
		m.Files = map[string]string{}
	}
	return m, nil
}

// CreateKubeManifest inserts a new Kubernetes manifest record.
func (d *DB) CreateKubeManifest(m *KubeManifest) (int64, error) {
	engine, err := normalizeManifestEngine(m.Engine)
	if err != nil {
		return 0, err
	}
	src, err := normalizeManifestSourceType(m.SourceType)
	if err != nil {
		return 0, err
	}
	filesJSON, files, err := encodeManifestFiles(m.Files, m.FilesJSON)
	if err != nil {
		return 0, err
	}
	m.Engine = engine
	m.SourceType = src
	m.FilesJSON = filesJSON
	m.Files = files

	res, err := d.Exec(`INSERT INTO kube_manifests (
		name, description, engine, source_type, files_json, git_repo_id, git_path,
		helm_chart, helm_repo_url, helm_version, helm_release_name, default_cluster_id, default_namespace
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		strings.TrimSpace(m.Name), m.Description, m.Engine, m.SourceType, m.FilesJSON,
		m.GitRepoID, m.GitPath, m.HelmChart, m.HelmRepoURL, m.HelmVersion, m.HelmReleaseName,
		m.DefaultClusterID, m.DefaultNamespace)
	if err != nil {
		if isUniqueConstraintError(err) {
			return 0, ErrKubeManifestNameTaken
		}
		return 0, err
	}
	return res.LastInsertId()
}

// GetKubeManifest returns a manifest by ID.
func (d *DB) GetKubeManifest(id int64) (*KubeManifest, error) {
	m, err := scanKubeManifest(d.QueryRow(`SELECT `+kubeManifestColumns+` FROM kube_manifests WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// GetKubeManifestByName returns a manifest by case-insensitive name.
func (d *DB) GetKubeManifestByName(name string) (*KubeManifest, error) {
	m, err := scanKubeManifest(d.QueryRow(`SELECT `+kubeManifestColumns+` FROM kube_manifests WHERE name = ? COLLATE NOCASE`, strings.TrimSpace(name)))
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// ListKubeManifests returns all manifests ordered by name, enriched with their latest run status.
func (d *DB) ListKubeManifests() ([]KubeManifest, error) {
	rows, err := d.Query(`SELECT ` + kubeManifestColumns + ` FROM kube_manifests ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []KubeManifest
	for rows.Next() {
		m, err := scanKubeManifest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Enrich with latest run status per manifest.
	for i := range out {
		var status, action string
		var createdAt sql.NullTime
		err := d.QueryRow(`SELECT status, action, created_at FROM kube_manifest_runs
			WHERE manifest_id = ? ORDER BY id DESC LIMIT 1`, out[i].ID).Scan(&status, &action, &createdAt)
		if err == nil {
			out[i].LastRunStatus = status
			out[i].LastRunAction = action
			if createdAt.Valid {
				t := createdAt.Time
				out[i].LastRunCreatedAt = &t
			}
		}
	}
	return out, nil
}

// UpdateKubeManifest updates an existing manifest by ID.
func (d *DB) UpdateKubeManifest(m *KubeManifest) error {
	engine, err := normalizeManifestEngine(m.Engine)
	if err != nil {
		return err
	}
	src, err := normalizeManifestSourceType(m.SourceType)
	if err != nil {
		return err
	}
	filesJSON, files, err := encodeManifestFiles(m.Files, m.FilesJSON)
	if err != nil {
		return err
	}
	m.Engine = engine
	m.SourceType = src
	m.FilesJSON = filesJSON
	m.Files = files

	res, err := d.Exec(`UPDATE kube_manifests SET
		name = ?, description = ?, engine = ?, source_type = ?, files_json = ?,
		git_repo_id = ?, git_path = ?, helm_chart = ?, helm_repo_url = ?, helm_version = ?,
		helm_release_name = ?, default_cluster_id = ?, default_namespace = ?,
		updated_at = CURRENT_TIMESTAMP
		WHERE id = ?`,
		strings.TrimSpace(m.Name), m.Description, m.Engine, m.SourceType, m.FilesJSON,
		m.GitRepoID, m.GitPath, m.HelmChart, m.HelmRepoURL, m.HelmVersion,
		m.HelmReleaseName, m.DefaultClusterID, m.DefaultNamespace, m.ID)
	if err != nil {
		if isUniqueConstraintError(err) {
			return ErrKubeManifestNameTaken
		}
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeleteKubeManifest removes a manifest and its cascaded runs.
func (d *DB) DeleteKubeManifest(id int64) error {
	res, err := d.Exec(`DELETE FROM kube_manifests WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// CreateKubeManifestRun records an execution run and prunes runs beyond the latest 50 for the manifest.
func (d *DB) CreateKubeManifestRun(r *KubeManifestRun) (int64, error) {
	res, err := d.Exec(`INSERT INTO kube_manifest_runs (
		manifest_id, cluster_id, namespace, action, status, rendered_yaml, diff_output, log_output, duration_ms
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ManifestID, r.ClusterID, r.Namespace, r.Action, r.Status,
		r.RenderedYAML, r.DiffOutput, r.LogOutput, r.DurationMs)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	_, _ = d.Exec(`DELETE FROM kube_manifest_runs
		WHERE manifest_id = ? AND id NOT IN (
			SELECT id FROM kube_manifest_runs WHERE manifest_id = ? ORDER BY id DESC LIMIT ?
		)`, r.ManifestID, r.ManifestID, maxKubeManifestRunsPerManifest)
	return id, nil
}

// ListKubeManifestRuns returns recent runs for a manifest, newest first.
func (d *DB) ListKubeManifestRuns(manifestID int64, limit int) ([]KubeManifestRun, error) {
	if limit <= 0 || limit > maxKubeManifestRunsPerManifest {
		limit = maxKubeManifestRunsPerManifest
	}
	rows, err := d.Query(`SELECT id, manifest_id, cluster_id, namespace, action, status,
		rendered_yaml, diff_output, log_output, duration_ms, created_at
		FROM kube_manifest_runs WHERE manifest_id = ? ORDER BY id DESC LIMIT ?`, manifestID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []KubeManifestRun
	for rows.Next() {
		var r KubeManifestRun
		if err := rows.Scan(&r.ID, &r.ManifestID, &r.ClusterID, &r.Namespace, &r.Action, &r.Status,
			&r.RenderedYAML, &r.DiffOutput, &r.LogOutput, &r.DurationMs, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
