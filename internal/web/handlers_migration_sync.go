package web

// Data sync for a migration item (Milestone 3.1). Every run has two phases: a dry run that changes nothing and reports
// what would happen, and an execution that needs approve=true on the request. The operator confirms in the UI first,
// so nothing here runs on its own. Executions stream their progress as server-sent events.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"pantau/internal/cloudinv"
	"pantau/internal/inspector"
	"pantau/internal/migrationdata"
	"pantau/internal/s3"
	"pantau/internal/sshrunner"
	"pantau/internal/store"
	"pantau/internal/terraform"
)

// migrationSeams lets tests replace the SSH dial and the provider endpoints. The zero value uses the real ones.
type migrationSeams struct {
	Dial        func(h *store.Host) (migrationdata.Execer, func(), error)
	GCSBase     string
	S3Endpoint  string
	GCPTokenURL string
	CFBase      string // Cloudflare API base for tests; empty uses the public API
	// AfterDNSChange runs between the record update and the status move. Tests use it to race the move.
	AfterDNSChange func()
	HTTP        *http.Client
}

// migrationRuns keeps one execution per item at a time.
type migrationRuns struct {
	mu     sync.Mutex
	active map[int64]bool
}

func (r *migrationRuns) claim(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		r.active = map[int64]bool{}
	}
	if r.active[id] {
		return false
	}
	r.active[id] = true
	return true
}

func (r *migrationRuns) release(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, id)
}

// syncRequest is the body of POST /api/migration/items/{id}/sync-data.
type syncRequest struct {
	Mode    string       `json:"mode"` // files | db_stream | docker_volume | object_storage
	DryRun  bool         `json:"dry_run"`
	Approve bool         `json:"approve"` // required for an execution: the operator confirmed it
	DB      *syncDBReq   `json:"db,omitempty"`
	Volume  *syncVolReq  `json:"volume,omitempty"`
	Objects *syncObjReq  `json:"objects,omitempty"`
	Files   *syncFileReq `json:"files,omitempty"`
}

type syncEndpointReq struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"` // used once for this run; never stored, logged or echoed
}

type syncDBReq struct {
	Engine   string          `json:"engine"`
	Database string          `json:"database"`
	Source   syncEndpointReq `json:"source"`
	Target   syncEndpointReq `json:"target"`
}

type syncVolReq struct {
	SourceVolume string `json:"source_volume"`
	TargetVolume string `json:"target_volume"`
	Image        string `json:"image"`
}

type syncObjReq struct {
	SourceAccountID int64  `json:"source_account_id"` // a GCP cloud account
	TargetAccountID int64  `json:"target_account_id"` // an AWS cloud account
	SourceBucket    string `json:"source_bucket"`
	SourcePrefix    string `json:"source_prefix"`
	TargetBucket    string `json:"target_bucket"`
	TargetPrefix    string `json:"target_prefix"`
}

type syncFileReq struct {
	SourcePath string `json:"source_path"`
	DestPath   string `json:"dest_path"`
}

// modesFor says which sync modes an item kind may use.
func modesFor(kind string) []string {
	switch kind {
	case "host":
		return []string{"files"}
	case "database":
		return []string{"db_stream"}
	case "storage":
		return []string{"docker_volume", "object_storage"}
	}
	return nil
}

func modeAllowed(kind, mode string) bool {
	for _, m := range modesFor(kind) {
		if m == mode {
			return true
		}
	}
	return false
}

const maxSyncBodyBytes = 64 << 10

func (s *Server) handleMigrationSyncData(w http.ResponseWriter, r *http.Request, seg string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := migrationID(w, seg)
	if !ok {
		return
	}
	var req syncRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSyncBodyBytes)).Decode(&req); err != nil {
		writeMigrationError(w, http.StatusBadRequest, errors.New("bad request"))
		return
	}
	item, err := s.db.GetMigrationItem(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if item == nil {
		writeMigrationError(w, http.StatusNotFound, errors.New("item not found"))
		return
	}
	if !modeAllowed(item.Kind, req.Mode) {
		writeMigrationError(w, http.StatusUnprocessableEntity, fmt.Errorf("mode %q does not apply to a %s item", req.Mode, item.Kind))
		return
	}
	if !req.DryRun && !req.Approve {
		writeMigrationError(w, http.StatusUnprocessableEntity, errors.New("approval required: confirm the sync in the board, then send approve: true"))
		return
	}
	if !s.migrationRuns.claim(id) {
		writeMigrationError(w, http.StatusConflict, errors.New("a sync is already running for this item"))
		return
	}
	defer s.migrationRuns.release(id)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var work func(ctx context.Context, progress func(int64)) (any, error)
	switch req.Mode {
	case "db_stream":
		work, err = s.dbSyncWork(item, req, req.DryRun)
	case "docker_volume":
		work, err = s.volumeSyncWork(item, req, req.DryRun)
	case "object_storage":
		work, err = s.objectSyncWork(item, req, req.DryRun)
	case "files":
		work, err = s.fileSyncWork(item, req, req.DryRun)
	default:
		err = fmt.Errorf("unknown mode %q", req.Mode)
	}
	if err != nil {
		writeMigrationError(w, http.StatusUnprocessableEntity, err)
		return
	}
	s.runMigrationSync(w, ctx, item, req, work)
}

// runMigrationSync answers a dry run as JSON and an execution as an event stream, and records either in the audit trail.
func (s *Server) runMigrationSync(w http.ResponseWriter, ctx context.Context, item *store.MigrationItem, req syncRequest, work func(context.Context, func(int64)) (any, error)) {
	var moved atomic.Int64
	progress := func(n int64) { moved.Store(n) }

	if req.DryRun {
		res, err := work(ctx, progress)
		if err != nil {
			writeMigrationError(w, http.StatusBadGateway, errors.New(scrubRunError(err)))
			return
		}
		s.recordSync(item, req, true, res, nil)
		writeJSON(w, http.StatusOK, map[string]interface{}{"dry_run": true, "mode": req.Mode, "report": res})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming is not supported by this connection", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	type outcome struct {
		res any
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := work(ctx, progress)
		done <- outcome{res, err}
	}()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	writeSSE(w, flusher, "started", map[string]string{"mode": req.Mode})
	for {
		select {
		case <-ticker.C:
			writeSSE(w, flusher, "progress", map[string]int64{"bytes": moved.Load()})
		case out := <-done:
			if out.err != nil {
				msg := scrubRunError(out.err)
				s.recordSync(item, req, false, nil, errors.New(msg))
				writeSSE(w, flusher, "error", map[string]string{"message": msg})
				return
			}
			s.recordSync(item, req, false, out.res, nil)
			writeSSE(w, flusher, "result", map[string]interface{}{"mode": req.Mode, "report": out.res})
			return
		}
	}
}

func writeSSE(w http.ResponseWriter, f http.Flusher, event string, data any) {
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
	f.Flush()
}

// scrubRunError keeps every error short and free of credentials: a database password is never part of a run's output.
func scrubRunError(err error) string {
	msg := err.Error()
	if len(msg) > 800 {
		msg = msg[:800] + "…"
	}
	return inspector.RedactAgentSecrets(msg)
}

// recordSync appends one audit row for a dry run or an execution. The details carry the outcome only, never a secret.
func (s *Server) recordSync(item *store.MigrationItem, req syncRequest, dry bool, res any, runErr error) {
	summary := fmt.Sprintf("sync %s", req.Mode)
	if dry {
		summary = "dry run: " + summary
	}
	if runErr != nil {
		summary += " failed: " + runErr.Error()
	} else {
		summary += " completed"
	}
	details, _ := json.Marshal(map[string]interface{}{"mode": req.Mode, "report": res})
	_ = s.db.RecordMigrationEvent(store.MigrationEvent{
		WaveID: item.WaveID, ItemID: item.ID, FromStatus: item.Status, ToStatus: item.Status,
		DryRun: dry, Actor: migrationActor, Summary: summary, DetailsJSON: string(details),
	})
}

// migrationExecer opens an SSH connection to a host of the migration item. The cleanup closes it.
func (s *Server) migrationExecer(hostID int64) (migrationdata.Execer, func(), error) {
	if hostID == 0 {
		return nil, nil, errors.New("the item has no host set for this side of the sync")
	}
	h, err := s.db.GetHost(hostID)
	if err != nil {
		return nil, nil, err
	}
	if h == nil {
		return nil, nil, fmt.Errorf("host %d does not exist", hostID)
	}
	if s.migrationSeam.Dial != nil {
		return s.migrationSeam.Dial(h)
	}
	target, err := s.hostTarget(h)
	if err != nil {
		return nil, nil, err
	}
	run, err := sshrunner.Connect(target, 0)
	if err != nil {
		return nil, nil, err
	}
	return run, func() { _ = run.Close() }, nil
}

func (s *Server) dbSyncWork(item *store.MigrationItem, req syncRequest, dry bool) (func(context.Context, func(int64)) (any, error), error) {
	if req.DB == nil {
		return nil, errors.New("db is required for db_stream")
	}
	spec := migrationdata.DBSpec{
		Engine: req.DB.Engine, Database: req.DB.Database,
		Source: migrationdata.DBEndpoint{Host: req.DB.Source.Host, Port: req.DB.Source.Port, User: req.DB.Source.User, Password: req.DB.Source.Password},
		Target: migrationdata.DBEndpoint{Host: req.DB.Target.Host, Port: req.DB.Target.Port, User: req.DB.Target.User, Password: req.DB.Target.Password},
	}
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	return func(ctx context.Context, progress func(int64)) (any, error) {
		src, closeSrc, err := s.migrationExecer(item.SourceHostID)
		if err != nil {
			return nil, fmt.Errorf("source: %w", err)
		}
		defer closeSrc()
		dst, closeDst, err := s.migrationExecer(item.TargetHostID)
		if err != nil {
			return nil, fmt.Errorf("target: %w", err)
		}
		defer closeDst()
		if dry {
			return migrationdata.DBStreamDryRun(ctx, src, dst, spec)
		}
		n, err := migrationdata.DBStream(ctx, src, dst, spec, progress)
		return map[string]interface{}{"bytes_moved": n}, err
	}, nil
}

func (s *Server) volumeSyncWork(item *store.MigrationItem, req syncRequest, dry bool) (func(context.Context, func(int64)) (any, error), error) {
	if req.Volume == nil {
		return nil, errors.New("volume is required for docker_volume")
	}
	spec := migrationdata.VolumeSpec{SourceVolume: req.Volume.SourceVolume, TargetVolume: req.Volume.TargetVolume, Image: req.Volume.Image}
	if spec.Image == "" {
		spec.Image = "alpine:3.20"
	}
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	return func(ctx context.Context, progress func(int64)) (any, error) {
		src, closeSrc, err := s.migrationExecer(item.SourceHostID)
		if err != nil {
			return nil, fmt.Errorf("source: %w", err)
		}
		defer closeSrc()
		dst, closeDst, err := s.migrationExecer(item.TargetHostID)
		if err != nil {
			return nil, fmt.Errorf("target: %w", err)
		}
		defer closeDst()
		if dry {
			return migrationdata.VolumeDryRunCheck(ctx, src, dst, spec)
		}
		return migrationdata.VolumeCopy(ctx, src, dst, spec, progress)
	}, nil
}

func (s *Server) fileSyncWork(item *store.MigrationItem, req syncRequest, dry bool) (func(context.Context, func(int64)) (any, error), error) {
	if req.Files == nil {
		return nil, errors.New("files is required for files")
	}
	if err := migrationdata.ValidAbsPath(req.Files.SourcePath); err != nil {
		return nil, err
	}
	if err := migrationdata.ValidAbsPath(req.Files.DestPath); err != nil {
		return nil, err
	}
	return func(ctx context.Context, progress func(int64)) (any, error) {
		src, closeSrc, err := s.migrationExecer(item.SourceHostID)
		if err != nil {
			return nil, fmt.Errorf("source: %w", err)
		}
		defer closeSrc()
		dst, closeDst, err := s.migrationExecer(item.TargetHostID)
		if err != nil {
			return nil, fmt.Errorf("target: %w", err)
		}
		defer closeDst()
		if dry {
			return migrationdata.FileDryRunCheck(ctx, src, dst, req.Files.SourcePath, req.Files.DestPath)
		}
		// The files copy runs through the existing verified transfer engine, which streams through memory too.
		job, err := s.transferMgr.StartTransfer(item.SourceHostID, req.Files.SourcePath, item.TargetHostID, req.Files.DestPath, "verified")
		if err != nil {
			return nil, err
		}
		return map[string]interface{}{"transfer_job_id": job.ID, "note": "follow the copy in the transfers view"}, nil
	}, nil
}

// objectSyncWork copies objects from a GCP account's bucket into an AWS account's bucket. Both accounts come from
// the Cloud Accounts already registered; their credentials are read here and never returned.
func (s *Server) objectSyncWork(item *store.MigrationItem, req syncRequest, dry bool) (func(context.Context, func(int64)) (any, error), error) {
	if req.Objects == nil {
		return nil, errors.New("objects is required for object_storage")
	}
	o := req.Objects
	spec := migrationdata.ObjectSpec{SourceBucket: o.SourceBucket, SourcePrefix: o.SourcePrefix, TargetBucket: o.TargetBucket, TargetPrefix: o.TargetPrefix}
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	srcAcct, err := s.db.GetTFCloudAccount(o.SourceAccountID)
	if err != nil || srcAcct == nil || srcAcct.Provider != "gcp" {
		return nil, errors.New("source_account_id must be a registered GCP cloud account")
	}
	dstAcct, err := s.db.GetTFCloudAccount(o.TargetAccountID)
	if err != nil || dstAcct == nil || dstAcct.Provider != "aws" {
		return nil, errors.New("target_account_id must be a registered AWS cloud account")
	}
	hc := s.migrationSeam.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	tokenURL := s.migrationSeam.GCPTokenURL
	if tokenURL == "" {
		tokenURL = cloudinv.DefaultClient(hc).GCPToken
	}
	return func(ctx context.Context, progress func(int64)) (any, error) {
		token, err := terraform.GCPAccessToken(ctx, hc, tokenURL, srcAcct.Fields["credentials_json"])
		if err != nil {
			return nil, fmt.Errorf("source credentials: %w", err)
		}
		gcs := migrationdata.GCSClient{HTTP: hc, Base: s.migrationSeam.GCSBase, Token: token}
		region := dstAcct.Fields["region"]
		if region == "" {
			region = "us-east-1"
		}
		pathStyle := "0"
		if s.migrationSeam.S3Endpoint != "" {
			pathStyle = "1"
		}
		cfg := s3.NewConfig(s.migrationSeam.S3Endpoint, region, o.TargetBucket, dstAcct.Fields["access_key_id"], dstAcct.Fields["secret_access_key"], pathStyle)
		target := s3.New(cfg)
		if dry {
			plan, err := migrationdata.Plan(ctx, gcs, target, spec)
			return plan, err
		}
		return migrationdata.Sync(ctx, gcs, target, spec, 4, progress)
	}, nil
}
