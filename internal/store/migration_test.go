package store_test

import (
	"encoding/json"
	"errors"
	"testing"

	"pantau/internal/store"
)

// newWaveWithItem creates a wave and one item in it and returns both IDs.
func newWaveWithItem(t *testing.T, db *store.DB, name string) (waveID, itemID int64) {
	t.Helper()
	waveID, err := db.CreateMigrationWave(&store.MigrationWave{Name: name, SourceProvider: "gcp", TargetProvider: "aws"})
	if err != nil {
		t.Fatalf("create wave: %v", err)
	}
	itemID, err = db.CreateMigrationItem(&store.MigrationItem{WaveID: waveID, Title: "api", Kind: "host", SourceRef: "gce-api", TargetRef: "i-0abc"})
	if err != nil {
		t.Fatalf("create item: %v", err)
	}
	return waveID, itemID
}

func TestMigrationWaveAndItemCRUD(t *testing.T) {
	t.Parallel()
	db, cleanup := setupTestDB(t)
	defer cleanup()

	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "new wave starts planned and reads back with its providers",
			run: func(t *testing.T) {
				id, _ := newWaveWithItem(t, db, "Wave 1")
				w, err := db.GetMigrationWave(id)
				if err != nil || w == nil {
					t.Fatalf("get wave: %v %v", w, err)
				}
				if w.Status != "planned" || w.SourceProvider != "gcp" || w.TargetProvider != "aws" {
					t.Fatalf("wave = %+v", w)
				}
			},
		},
		{
			name: "missing wave and item return nil without an error",
			run: func(t *testing.T) {
				if w, err := db.GetMigrationWave(999999); w != nil || err != nil {
					t.Fatalf("missing wave: %v %v", w, err)
				}
				if it, err := db.GetMigrationItem(999999); it != nil || err != nil {
					t.Fatalf("missing item: %v %v", it, err)
				}
			},
		},
		{
			name: "items list per wave and all waves list",
			run: func(t *testing.T) {
				waveA, _ := newWaveWithItem(t, db, "A")
				_, _ = newWaveWithItem(t, db, "B")
				per, _ := db.ListMigrationItems(waveA)
				if len(per) != 1 || per[0].WaveID != waveA {
					t.Fatalf("items of wave A = %+v", per)
				}
				all, _ := db.ListMigrationItems(0)
				if len(all) < 2 {
					t.Fatalf("all items = %d", len(all))
				}
			},
		},
		{
			name: "update edits descriptive fields and leaves the status alone",
			run: func(t *testing.T) {
				_, itemID := newWaveWithItem(t, db, "C")
				it, _ := db.GetMigrationItem(itemID)
				it.Title, it.RollbackPlan, it.Status = "api renamed", "flip the DNS back", "cutover"
				if err := db.UpdateMigrationItem(it); err != nil {
					t.Fatal(err)
				}
				got, _ := db.GetMigrationItem(itemID)
				if got.Title != "api renamed" || got.RollbackPlan != "flip the DNS back" || got.Status != "planned" {
					t.Fatalf("item after update = %+v", got)
				}
			},
		},
		{
			name: "deleting a wave cascades to its items but keeps its audit events",
			run: func(t *testing.T) {
				waveID, itemID := newWaveWithItem(t, db, "D")
				if err := db.TransitionMigrationItem(itemID, "planned", "provisioned", store.MigrationEvent{WaveID: waveID, ItemID: itemID, FromStatus: "planned", ToStatus: "provisioned", Actor: "operator"}); err != nil {
					t.Fatal(err)
				}
				if err := db.DeleteMigrationWave(waveID); err != nil {
					t.Fatal(err)
				}
				if it, _ := db.GetMigrationItem(itemID); it != nil {
					t.Fatal("item must be deleted with its wave")
				}
				if evs, _ := db.ListMigrationEvents(itemID); len(evs) != 1 {
					t.Fatalf("audit events must survive the delete: %d", len(evs))
				}
			},
		},
	}
	for _, tt := range tests {
		// Not parallel: the subtests share one database.
		t.Run(tt.name, tt.run)
	}
}

// A transition applies only from the status the caller read, and it writes its audit row in the same step.
func TestMigrationItemTransitionCompareAndSet(t *testing.T) {
	t.Parallel()
	db, cleanup := setupTestDB(t)
	defer cleanup()
	waveID, itemID := newWaveWithItem(t, db, "E")

	tests := []struct {
		name     string
		from, to string
		wantErr  error
	}{
		{name: "correct from-status applies", from: "planned", to: "provisioned"},
		{name: "a stale from-status is a conflict and changes nothing", from: "planned", to: "synced", wantErr: store.ErrMigrationConflict},
	}
	for _, tt := range tests {
		// Not parallel: the subtests share one database and run in order.
		t.Run(tt.name, func(t *testing.T) {
			ev := store.MigrationEvent{WaveID: waveID, ItemID: itemID, FromStatus: tt.from, ToStatus: tt.to, Actor: "operator", Summary: "test"}
			err := db.TransitionMigrationItem(itemID, tt.from, tt.to, ev)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
	it, _ := db.GetMigrationItem(itemID)
	if it.Status != "provisioned" {
		t.Fatalf("status = %s, want provisioned (the stale transition must not apply)", it.Status)
	}
	evs, _ := db.ListMigrationEvents(itemID)
	if len(evs) != 1 || evs[0].ToStatus != "provisioned" || evs[0].DryRun {
		t.Fatalf("audit = %+v, want exactly the applied transition", evs)
	}
}

func TestMigrationDryRunEventDoesNotChangeStatus(t *testing.T) {
	t.Parallel()
	db, cleanup := setupTestDB(t)
	defer cleanup()
	waveID, itemID := newWaveWithItem(t, db, "F")
	if err := db.RecordMigrationEvent(store.MigrationEvent{WaveID: waveID, ItemID: itemID, FromStatus: "planned", ToStatus: "provisioned", DryRun: true, Actor: "operator", Summary: "dry run: blocked"}); err != nil {
		t.Fatal(err)
	}
	it, _ := db.GetMigrationItem(itemID)
	if it.Status != "planned" {
		t.Fatalf("a dry run changed the status to %s", it.Status)
	}
	evs, _ := db.ListMigrationEvents(itemID)
	if len(evs) != 1 || !evs[0].DryRun {
		t.Fatalf("dry-run event = %+v", evs)
	}
}

// The waves, items and audit events survive an encrypted-snapshot round trip with their IDs and status.
func TestMigrationSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	db1, cleanup1 := setupTestDB(t)
	defer cleanup1()
	waveID, itemID := newWaveWithItem(t, db1, "Wave 1 - API GCP→AWS")
	if err := db1.SetMigrationItemVerification(itemID, `{"summary":"smoke ok"}`); err != nil {
		t.Fatal(err)
	}
	if err := db1.TransitionMigrationItem(itemID, "planned", "provisioned", store.MigrationEvent{WaveID: waveID, ItemID: itemID, FromStatus: "planned", ToStatus: "provisioned", Actor: "operator", Summary: "target ready"}); err != nil {
		t.Fatal(err)
	}

	payload, err := db1.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var decoded store.SnapshotPayload
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}

	db2, cleanup2 := setupTestDB(t)
	defer cleanup2()
	if err := db2.ImportSnapshot(&decoded); err != nil {
		t.Fatalf("import: %v", err)
	}
	w, _ := db2.GetMigrationWave(waveID)
	if w == nil || w.Name != "Wave 1 - API GCP→AWS" {
		t.Fatalf("restored wave = %+v", w)
	}
	it, _ := db2.GetMigrationItem(itemID)
	if it == nil || it.Status != "provisioned" || it.LastVerifyJSON != `{"summary":"smoke ok"}` || it.WaveID != waveID {
		t.Fatalf("restored item = %+v", it)
	}
	if evs, _ := db2.ListMigrationEvents(itemID); len(evs) != 1 || evs[0].Summary != "target ready" {
		t.Fatalf("restored audit = %+v", evs)
	}
}

// A snapshot written before Milestone 2.1 has no migration keys; restoring it must still work and leave no waves behind.
func TestMigrationRestoreOldSnapshot(t *testing.T) {
	t.Parallel()
	db1, cleanup1 := setupTestDB(t)
	defer cleanup1()
	_, _ = newWaveWithItem(t, db1, "to be dropped")
	payload, err := db1.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	payload.MigrationWaves, payload.MigrationItems, payload.MigrationEvents = nil, nil, nil

	db2, cleanup2 := setupTestDB(t)
	defer cleanup2()
	if _, err := db2.CreateMigrationWave(&store.MigrationWave{Name: "local"}); err != nil {
		t.Fatal(err)
	}
	if err := db2.ImportSnapshot(payload); err != nil {
		t.Fatalf("import of an old snapshot: %v", err)
	}
	if waves, _ := db2.ListMigrationWaves(); len(waves) != 0 {
		t.Fatalf("an old snapshot replaces the migration waves with none: %+v", waves)
	}
}
