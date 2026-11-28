// Package migration holds the deterministic state machine of a migration. It is pure Go with no store or I/O, so every
// rule is checked in one place before any row changes.
package migration

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Stage names. Normal progress is planned → provisioned → synced → verified → cutover → decommissioned.
const (
	Planned        = "planned"
	Provisioned    = "provisioned"
	Synced         = "synced"
	Verified       = "verified"
	Cutover        = "cutover"
	Decommissioned = "decommissioned"
	RolledBack     = "rolled_back"
)

// chain is the forward order of the six progress stages.
var chain = []string{Planned, Provisioned, Synced, Verified, Cutover, Decommissioned}

// Statuses lists every status a wave or an item can hold.
var Statuses = append(slices.Clone(chain), RolledBack)

// Kinds lists what a migration item moves.
var Kinds = []string{"host", "kubernetes", "database", "storage", "dns"}

// ErrTerminal is returned for any change out of a decommissioned item.
var ErrTerminal = errors.New("a decommissioned item is final")

// Known reports whether s is a valid status.
func Known(s string) bool { return slices.Contains(Statuses, s) }

func index(s string) int { return slices.Index(chain, s) }

// CheckTransition validates a status change independent of the item's data. reasonRequired is true for moves that
// go backwards or to rolled_back, and for the restart from rolled_back: those must carry a written reason.
func CheckTransition(from, to string) (reasonRequired bool, err error) {
	switch {
	case !Known(from) || !Known(to):
		return false, fmt.Errorf("unknown status %q → %q", from, to)
	case from == to:
		return false, fmt.Errorf("already %s", from)
	case from == Decommissioned:
		return false, ErrTerminal
	case from == RolledBack:
		if to != Planned {
			return false, fmt.Errorf("a rolled back item can only restart at %s", Planned)
		}
		return true, nil
	case to == RolledBack:
		// from is an active stage here: decommissioned and rolled_back were handled above.
		return true, nil
	}
	fi, ti := index(from), index(to)
	switch ti - fi {
	case 1:
		return false, nil
	case -1:
		return true, nil // retry at the previous stage
	}
	return false, fmt.Errorf("cannot move from %s to %s: stages cannot be skipped", from, to)
}

// ItemFacts is what an item has recorded so far. The caller fills it from the stored row.
type ItemFacts struct {
	HasTarget       bool // a target host, target reference or Terraform workspace is set
	HasParity       bool // a source-vs-target parity check was recorded
	HasVerification bool // a verification result was recorded
	HasRollbackPlan bool
}

// MissingFor lists what must be recorded before an item may enter stage to. An empty result means it may.
func MissingFor(to string, f ItemFacts) []string {
	var missing []string
	need := func(ok bool, what string) {
		if !ok {
			missing = append(missing, what)
		}
	}
	switch to {
	case Provisioned:
		need(f.HasTarget, "a target (target host, target reference or Terraform workspace)")
	case Synced:
		need(f.HasTarget, "a target (target host, target reference or Terraform workspace)")
		need(f.HasParity, "a parity check (run check-parity first)")
	case Verified:
		need(f.HasVerification, "a verification record")
	case Cutover:
		need(f.HasRollbackPlan, "a rollback plan")
	}
	return missing
}

// MissingForWave lists the blockers for moving a wave forward to stage to: every item must already be at that stage or
// beyond. Backward moves and rolled_back carry no item requirement. itemStatuses holds one status per item.
func MissingForWave(to string, itemStatuses []string) []string {
	ti := index(to)
	if ti < 0 {
		return nil // rolled_back: no item requirement
	}
	if len(itemStatuses) == 0 {
		return []string{"at least one item"}
	}
	behind := 0
	for _, s := range itemStatuses {
		if i := index(s); i < 0 || i < ti {
			behind++
		}
	}
	if behind == 0 {
		return nil
	}
	return []string{fmt.Sprintf("%d item(s) not yet at %s or beyond", behind, to)}
}

// IsForward reports whether to is the stage directly after from in the normal progression.
func IsForward(from, to string) bool {
	fi, ti := index(from), index(to)
	return fi >= 0 && ti == fi+1
}

// ValidateReason enforces the written reason for moves that require one.
func ValidateReason(reason string) error {
	r := strings.TrimSpace(reason)
	if r == "" {
		return errors.New("a reason is required for this transition")
	}
	if len(r) > 500 {
		return errors.New("reason must be at most 500 characters")
	}
	return nil
}
