package store

// Migration waves and items (Milestone 2.1): the rows, their CRUD, and the status transitions. The rules live in
// internal/migration; this file only persists them.

import (
	"database/sql"
	"errors"
	"time"
)

// ErrMigrationConflict means the row's status changed between the caller's read and its write.
var ErrMigrationConflict = errors.New("the status changed since it was read: reload and try again")

type MigrationWave struct {
	ID              int64     `json:"id"`
	Name            string    `json:"name"`
	Description     string    `json:"description"`
	SourceProvider  string    `json:"source_provider"`
	TargetProvider  string    `json:"target_provider"`
	ScheduledWindow string    `json:"scheduled_window"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type MigrationItem struct {
	ID                   int64     `json:"id"`
	WaveID               int64     `json:"wave_id"`
	Title                string    `json:"title"`
	Kind                 string    `json:"kind"`
	SourceHostID         int64     `json:"source_host_id"`
	TargetHostID         int64     `json:"target_host_id"`
	SourceRef            string    `json:"source_ref"`
	TargetRef            string    `json:"target_ref"`
	TerraformWorkspaceID int64     `json:"terraform_workspace_id"`
	AnsiblePlaybookID    int64     `json:"ansible_playbook_id"`
	CFZoneID             string    `json:"cf_zone_id"`
	CFRecordName         string    `json:"cf_record_name"`
	RollbackPlan         string    `json:"rollback_plan"`
	Status               string    `json:"status"`
	LastParityJSON       string    `json:"last_parity_json"`
	LastVerifyJSON       string    `json:"last_verify_json"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

// MigrationEvent is one append-only audit row: a status change, a dry-run evaluation or a rollback.
type MigrationEvent struct {
	ID          int64     `json:"id"`
	WaveID      int64     `json:"wave_id"`
	ItemID      int64     `json:"item_id"`
	FromStatus  string    `json:"from_status"`
	ToStatus    string    `json:"to_status"`
	DryRun      bool      `json:"dry_run"`
	Actor       string    `json:"actor"`
	Summary     string    `json:"summary"`
	DetailsJSON string    `json:"details_json"`
	CreatedAt   time.Time `json:"created_at"`
}

const migrationWaveCols = `id, name, description, source_provider, target_provider, scheduled_window, status, created_at, updated_at`

const migrationItemCols = `id, wave_id, title, kind, source_host_id, target_host_id, source_ref, target_ref,
	terraform_workspace_id, ansible_playbook_id, cf_zone_id, cf_record_name, rollback_plan, status,
	last_parity_json, last_verify_json, created_at, updated_at`

func scanMigrationWave(sc rowScanner) (*MigrationWave, error) {
	var w MigrationWave
	err := sc.Scan(&w.ID, &w.Name, &w.Description, &w.SourceProvider, &w.TargetProvider, &w.ScheduledWindow, &w.Status, &w.CreatedAt, &w.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &w, nil
}

func scanMigrationItem(sc rowScanner) (*MigrationItem, error) {
	var it MigrationItem
	err := sc.Scan(&it.ID, &it.WaveID, &it.Title, &it.Kind, &it.SourceHostID, &it.TargetHostID, &it.SourceRef, &it.TargetRef,
		&it.TerraformWorkspaceID, &it.AnsiblePlaybookID, &it.CFZoneID, &it.CFRecordName, &it.RollbackPlan, &it.Status,
		&it.LastParityJSON, &it.LastVerifyJSON, &it.CreatedAt, &it.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// ---- waves

func (d *DB) CreateMigrationWave(w *MigrationWave) (int64, error) {
	res, err := d.Exec(`INSERT INTO migration_waves (name, description, source_provider, target_provider, scheduled_window, status) VALUES (?, ?, ?, ?, ?, 'planned')`,
		w.Name, w.Description, w.SourceProvider, w.TargetProvider, w.ScheduledWindow)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetMigrationWave returns nil, nil when no wave has the ID.
func (d *DB) GetMigrationWave(id int64) (*MigrationWave, error) {
	w, err := scanMigrationWave(d.QueryRow(`SELECT `+migrationWaveCols+` FROM migration_waves WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return w, err
}

func (d *DB) ListMigrationWaves() ([]MigrationWave, error) {
	rows, err := d.Query(`SELECT ` + migrationWaveCols + ` FROM migration_waves ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MigrationWave{}
	for rows.Next() {
		w, err := scanMigrationWave(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

// UpdateMigrationWave edits the descriptive fields only. The status moves through TransitionMigrationWave.
func (d *DB) UpdateMigrationWave(w *MigrationWave) error {
	_, err := d.Exec(`UPDATE migration_waves SET name = ?, description = ?, source_provider = ?, target_provider = ?, scheduled_window = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		w.Name, w.Description, w.SourceProvider, w.TargetProvider, w.ScheduledWindow, w.ID)
	return err
}

// DeleteMigrationWave removes the wave and, through the foreign key, its items. Its audit events stay.
func (d *DB) DeleteMigrationWave(id int64) error {
	_, err := d.Exec(`DELETE FROM migration_waves WHERE id = ?`, id)
	return err
}

// ---- items

func (d *DB) CreateMigrationItem(it *MigrationItem) (int64, error) {
	res, err := d.Exec(`INSERT INTO migration_items (wave_id, title, kind, source_host_id, target_host_id, source_ref, target_ref,
		terraform_workspace_id, ansible_playbook_id, cf_zone_id, cf_record_name, rollback_plan, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'planned')`,
		it.WaveID, it.Title, it.Kind, it.SourceHostID, it.TargetHostID, it.SourceRef, it.TargetRef,
		it.TerraformWorkspaceID, it.AnsiblePlaybookID, it.CFZoneID, it.CFRecordName, it.RollbackPlan)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetMigrationItem returns nil, nil when no item has the ID.
func (d *DB) GetMigrationItem(id int64) (*MigrationItem, error) {
	it, err := scanMigrationItem(d.QueryRow(`SELECT `+migrationItemCols+` FROM migration_items WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// ListMigrationItems returns the items of one wave, or every item when waveID is 0.
func (d *DB) ListMigrationItems(waveID int64) ([]MigrationItem, error) {
	q := `SELECT ` + migrationItemCols + ` FROM migration_items`
	args := []any{}
	if waveID > 0 {
		q += ` WHERE wave_id = ?`
		args = append(args, waveID)
	}
	rows, err := d.Query(q+` ORDER BY wave_id, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MigrationItem{}
	for rows.Next() {
		it, err := scanMigrationItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

// UpdateMigrationItem edits the descriptive and reference fields only. Status, parity and verification have their own writers.
func (d *DB) UpdateMigrationItem(it *MigrationItem) error {
	_, err := d.Exec(`UPDATE migration_items SET title = ?, kind = ?, source_host_id = ?, target_host_id = ?, source_ref = ?, target_ref = ?,
		terraform_workspace_id = ?, ansible_playbook_id = ?, cf_zone_id = ?, cf_record_name = ?, rollback_plan = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?`,
		it.Title, it.Kind, it.SourceHostID, it.TargetHostID, it.SourceRef, it.TargetRef,
		it.TerraformWorkspaceID, it.AnsiblePlaybookID, it.CFZoneID, it.CFRecordName, it.RollbackPlan, it.ID)
	return err
}

func (d *DB) DeleteMigrationItem(id int64) error {
	_, err := d.Exec(`DELETE FROM migration_items WHERE id = ?`, id)
	return err
}

// SetMigrationItemParity stores the latest source-vs-target parity result as JSON.
func (d *DB) SetMigrationItemParity(id int64, parityJSON string) error {
	_, err := d.Exec(`UPDATE migration_items SET last_parity_json = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, parityJSON, id)
	return err
}

// SetMigrationItemVerification stores the operator's verification record as JSON.
func (d *DB) SetMigrationItemVerification(id int64, verifyJSON string) error {
	_, err := d.Exec(`UPDATE migration_items SET last_verify_json = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, verifyJSON, id)
	return err
}

// ---- transitions and events

// TransitionMigrationWave moves a wave from one status to another and records ev in the same transaction. The UPDATE
// only applies while the row still holds from, so a concurrent change makes the caller reload instead of overwriting it.
func (d *DB) TransitionMigrationWave(id int64, from, to string, ev MigrationEvent) error {
	return d.transitionMigration("migration_waves", id, from, to, ev)
}

// TransitionMigrationItem is TransitionMigrationWave for items.
func (d *DB) TransitionMigrationItem(id int64, from, to string, ev MigrationEvent) error {
	return d.transitionMigration("migration_items", id, from, to, ev)
}

func (d *DB) transitionMigration(table string, id int64, from, to string, ev MigrationEvent) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// table is one of two fixed names passed by this file, never input. The status guard is the compare-and-set.
	res, err := tx.Exec(`UPDATE `+table+` SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status = ?`, to, id, from) // #nosec G202 -- table is a fixed name from this file
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrMigrationConflict
	}
	if err := insertMigrationEvent(tx, ev); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordMigrationEvent appends an audit row without changing any status (used for dry runs).
func (d *DB) RecordMigrationEvent(ev MigrationEvent) error {
	return insertMigrationEvent(d, ev)
}

type migrationExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func insertMigrationEvent(e migrationExecer, ev MigrationEvent) error {
	_, err := e.Exec(`INSERT INTO migration_events (wave_id, item_id, from_status, to_status, dry_run, actor, summary, details_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.WaveID, ev.ItemID, ev.FromStatus, ev.ToStatus, boolInt(ev.DryRun), ev.Actor, ev.Summary, ev.DetailsJSON)
	return err
}

// ListMigrationEvents returns the audit trail of one item, newest first.
func (d *DB) ListMigrationEvents(itemID int64) ([]MigrationEvent, error) {
	rows, err := d.Query(`SELECT id, wave_id, item_id, from_status, to_status, dry_run, actor, summary, details_json, created_at
		FROM migration_events WHERE item_id = ? ORDER BY id DESC LIMIT 200`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMigrationEvents(rows)
}

// ListAllMigrationEvents returns every audit row, oldest first. Used by the System Snapshot.
func (d *DB) ListAllMigrationEvents() ([]MigrationEvent, error) {
	rows, err := d.Query(`SELECT id, wave_id, item_id, from_status, to_status, dry_run, actor, summary, details_json, created_at
		FROM migration_events ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMigrationEvents(rows)
}

func scanMigrationEvents(rows *sql.Rows) ([]MigrationEvent, error) {
	out := []MigrationEvent{}
	for rows.Next() {
		var ev MigrationEvent
		var dry int
		if err := rows.Scan(&ev.ID, &ev.WaveID, &ev.ItemID, &ev.FromStatus, &ev.ToStatus, &dry, &ev.Actor, &ev.Summary, &ev.DetailsJSON, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.DryRun = dry == 1
		out = append(out, ev)
	}
	return out, rows.Err()
}
