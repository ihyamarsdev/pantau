package migration

import (
	"errors"
	"strings"
	"testing"
)

func TestCheckTransition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		from, to   string
		wantReason bool
		wantErr    string // substring; empty means allowed
		wantTerm   bool
	}{
		{name: "forward one step needs no reason", from: Planned, to: Provisioned},
		{name: "every forward step is allowed", from: Cutover, to: Decommissioned},
		{name: "skipping a stage is refused", from: Planned, to: Synced, wantErr: "cannot be skipped"},
		{name: "skipping to cutover is refused", from: Verified, to: Decommissioned, wantErr: "cannot be skipped"},
		{name: "same status is refused", from: Synced, to: Synced, wantErr: "already synced"},
		{name: "retry at the previous stage needs a reason", from: Synced, to: Provisioned, wantReason: true},
		{name: "rollback from planned needs a reason", from: Planned, to: RolledBack, wantReason: true},
		{name: "rollback from provisioned needs a reason", from: Provisioned, to: RolledBack, wantReason: true},
		{name: "rollback from synced needs a reason", from: Synced, to: RolledBack, wantReason: true},
		{name: "rollback from verified needs a reason", from: Verified, to: RolledBack, wantReason: true},
		{name: "rollback from cutover needs a reason", from: Cutover, to: RolledBack, wantReason: true},
		{name: "decommissioned is final", from: Decommissioned, to: RolledBack, wantErr: "final", wantTerm: true},
		{name: "decommissioned cannot move back", from: Decommissioned, to: Cutover, wantErr: "final", wantTerm: true},
		{name: "a rolled back item restarts at planned", from: RolledBack, to: Planned, wantReason: true},
		{name: "a rolled back item cannot jump ahead", from: RolledBack, to: Provisioned, wantErr: "restart at planned"},
		{name: "unknown source status is refused", from: "limbo", to: Planned, wantErr: "unknown status"},
		{name: "unknown target status is refused", from: Planned, to: "done", wantErr: "unknown status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reason, err := CheckTransition(tt.from, tt.to)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				if errors.Is(err, ErrTerminal) != tt.wantTerm {
					t.Fatalf("ErrTerminal = %v, want %v", errors.Is(err, ErrTerminal), tt.wantTerm)
				}
				return
			}
			if err != nil {
				t.Fatalf("want allowed, got %v", err)
			}
			if reason != tt.wantReason {
				t.Fatalf("reasonRequired = %v, want %v", reason, tt.wantReason)
			}
		})
	}
}

// Every active stage can roll back, and every rollback needs a reason. Decommissioned never can.
func TestRollbackFromEveryActiveStage(t *testing.T) {
	t.Parallel()
	for _, from := range []string{Planned, Provisioned, Synced, Verified, Cutover} {
		reason, err := CheckTransition(from, RolledBack)
		if err != nil || !reason {
			t.Fatalf("rollback from %s: reason=%v err=%v", from, reason, err)
		}
	}
	if _, err := CheckTransition(Decommissioned, RolledBack); err == nil {
		t.Fatal("rollback from decommissioned must be refused")
	}
}

func TestMissingFor(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		to    string
		facts ItemFacts
		want  int // number of missing prerequisites
	}{
		{name: "planned needs nothing", to: Planned, want: 0},
		{name: "provisioned without a target", to: Provisioned, want: 1},
		{name: "provisioned with a target", to: Provisioned, facts: ItemFacts{HasTarget: true}, want: 0},
		{name: "synced needs target and parity", to: Synced, facts: ItemFacts{HasTarget: true}, want: 1},
		{name: "synced ready", to: Synced, facts: ItemFacts{HasTarget: true, HasParity: true}, want: 0},
		{name: "verified needs a verification record", to: Verified, want: 1},
		{name: "verified ready", to: Verified, facts: ItemFacts{HasVerification: true}, want: 0},
		{name: "cutover needs a rollback plan", to: Cutover, want: 1},
		{name: "cutover ready", to: Cutover, facts: ItemFacts{HasRollbackPlan: true}, want: 0},
		{name: "decommissioned needs nothing extra", to: Decommissioned, want: 0},
		{name: "rolled_back needs nothing extra", to: RolledBack, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := MissingFor(tt.to, tt.facts); len(got) != tt.want {
				t.Fatalf("missing = %v, want %d", got, tt.want)
			}
		})
	}
}

func TestMissingForWave(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		to       string
		statuses []string
		want     int
	}{
		{name: "empty wave cannot advance", to: Provisioned, want: 1},
		{name: "all items at the target stage", to: Provisioned, statuses: []string{Provisioned, Provisioned}, want: 0},
		{name: "items beyond the target stage count as ready", to: Provisioned, statuses: []string{Synced, Provisioned}, want: 0},
		{name: "one item still behind blocks the wave", to: Synced, statuses: []string{Synced, Provisioned}, want: 1},
		{name: "a rolled back item blocks forward moves", to: Provisioned, statuses: []string{RolledBack}, want: 1},
		{name: "rolled_back has no item requirement", to: RolledBack, statuses: []string{Planned}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := MissingForWave(tt.to, tt.statuses); len(got) != tt.want {
				t.Fatalf("missing = %v, want %d", got, tt.want)
			}
		})
	}
}

func TestValidateReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		reason  string
		wantErr bool
	}{
		{name: "empty", reason: "   ", wantErr: true},
		{name: "normal", reason: "parity failed on disk"},
		{name: "too long", reason: string(make([]byte, 501)), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := ValidateReason(tt.reason); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
		})
	}
}
