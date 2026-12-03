package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// WarmHold records that a runner keeps a run paused at a human gate warm
// (ADR-183): its sandbox and its runner slot stay up until Until, so an
// answer continues the run in place instead of resuming it cold.
//
// The hold is a view and an eviction key, never an arbiter. What decides
// between a warm continuation and a cold resume is the resume claim, a
// compare-and-set bound to the run's revision: whichever claim lands first
// wins, the other is refused. A hold whose runner died is never cleared by
// it, and expires at its Until.
type WarmHold struct {
	// Since is when the runner took the hold; the eviction parks the
	// oldest first.
	Since time.Time `json:"since" bson:"since"`
	// Until is when the window ends and the runner parks the run.
	Until time.Time `json:"until" bson:"until"`
	// NodeID is the human node the run waits at.
	NodeID string `json:"node_id" bson:"node_id"`
	// InteractionID is the pause the hold serves. A hold is written only
	// while the run's checkpoint still names it.
	InteractionID string `json:"interaction_id,omitempty" bson:"interaction_id,omitempty"`
	// Pool is the runner pool whose capacity the hold takes ("" = the
	// default pool). Only a backlog in this pool evicts it.
	Pool string `json:"pool,omitempty" bson:"pool,omitempty"`
	// RunnerID names the runner pod that holds the run, for operators.
	RunnerID string `json:"runner_id,omitempty" bson:"runner_id,omitempty"`
	// PauseSeq is the seq of the run_paused event that opened the held
	// pause. Every claim of that pause emits a run_resumed after it and
	// every earlier claim one before it: an answer read against this hold
	// tells the pause it was for from any later one — a review gate waits
	// again on the same interaction — by the run_resumed events past it.
	PauseSeq int64 `json:"pause_seq" bson:"pause_seq"`
}

// ErrWarmHoldInvalid marks a hold that is refused before any write.
var ErrWarmHoldInvalid = errors.New("invalid warm hold")

// ValidateWarmHold refuses a hold that could never be read back as one: no
// node, no window, or a window that ends before it starts.
func ValidateWarmHold(h WarmHold) error {
	switch {
	case strings.TrimSpace(h.NodeID) == "":
		return fmt.Errorf("%w: no node", ErrWarmHoldInvalid)
	case h.PauseSeq <= 0:
		// A pause's run_paused follows at least its run_started.
		return fmt.Errorf("%w: pause_seq %d names no run_paused event", ErrWarmHoldInvalid, h.PauseSeq)
	case h.Since.IsZero() || h.Until.IsZero():
		return fmt.Errorf("%w: since and until are required", ErrWarmHoldInvalid)
	case !h.Until.After(h.Since):
		return fmt.Errorf("%w: until %s is not after since %s", ErrWarmHoldInvalid, h.Until.Format(time.RFC3339Nano), h.Since.Format(time.RFC3339Nano))
	case !h.Since.Equal(h.Since.Truncate(time.Millisecond)) || !h.Until.Equal(h.Until.Truncate(time.Millisecond)):
		// Mongo keeps milliseconds: an instant finer than that reads back
		// different from what its writer holds, and the writer's own
		// comparison of since — the identity of its hold — would fail.
		return fmt.Errorf("%w: since %s and until %s must be whole milliseconds, what every store keeps", ErrWarmHoldInvalid, h.Since.Format(time.RFC3339Nano), h.Until.Format(time.RFC3339Nano))
	}
	return nil
}

// WarmHoldLive reports whether r is held warm at now: paused at a human gate
// with a hold whose window has not ended. Every other status makes a hold
// inert, whatever it says.
func (r *Run) WarmHoldLive(now time.Time) bool {
	return r != nil && r.Status == RunStatusPausedWaitingHuman && r.WarmHold != nil && now.Before(r.WarmHold.Until)
}

// warmHoldWritable reports why a hold cannot be written on r, or "" when it
// can: the run must still be paused at the interaction the hold serves.
func warmHoldWritable(r *Run, h WarmHold) string {
	if r.Status != RunStatusPausedWaitingHuman {
		return fmt.Sprintf("status %s", r.Status)
	}
	if h.InteractionID != "" && (r.Checkpoint == nil || r.Checkpoint.InteractionID != h.InteractionID) {
		return "its checkpoint no longer names interaction " + h.InteractionID
	}
	return ""
}

// WarmHoldRef is one live hold, as the eviction lists them.
type WarmHoldRef struct {
	RunID    string
	TenantID string
	Hold     WarmHold
}

// SortWarmHolds orders holds oldest first, the run id breaking ties, so two
// readers of the same set pick the same oldest hold.
func SortWarmHolds(refs []WarmHoldRef) {
	slices.SortStableFunc(refs, func(a, b WarmHoldRef) int {
		if c := a.Hold.Since.Compare(b.Hold.Since); c != 0 {
			return c
		}
		return strings.Compare(a.RunID, b.RunID)
	})
}

// WarmHoldStore persists warm holds (ADR-183). It is an optional capability:
// a store without it holds nothing warm, and every pause parks at once.
type WarmHoldStore interface {
	// SetWarmHold records hold on a run paused at the interaction the hold
	// names. It reports false, writing nothing, when the run is no longer
	// paused there: the caller then parks the run.
	SetWarmHold(ctx context.Context, runID string, hold WarmHold) (bool, error)
	// ClearWarmHold removes the hold taken at since. A hold taken later is
	// left in place, and a missing run or hold is not an error.
	ClearWarmHold(ctx context.Context, runID string, since time.Time) error
	// ListWarmHolds lists the holds live at now in pool, oldest first
	// (SortWarmHolds). It reads across tenants: the eviction serves the
	// fleet, not a team.
	ListWarmHolds(ctx context.Context, pool string, now time.Time) ([]WarmHoldRef, error)
}

// AsWarmHoldStore returns s's warm-hold capability, or nil.
func AsWarmHoldStore(s RunStore) WarmHoldStore { return capability[WarmHoldStore](s) }

func (s *FilesystemRunStore) SetWarmHold(ctx context.Context, runID string, hold WarmHold) (bool, error) {
	if err := ValidateWarmHold(hold); err != nil {
		return false, err
	}
	run, unlock, err := s.lockExistingRunMetadata(ctx, runID)
	if err != nil {
		return false, err
	}
	defer unlock()
	if why := warmHoldWritable(run, hold); why != "" {
		return false, nil
	}
	h := hold
	run.WarmHold = &h
	run.UpdatedAt = time.Now().UTC()
	if err := s.writeRunLockedContext(ctx, run, false, nil); err != nil {
		return false, err
	}
	return true, nil
}

func (s *FilesystemRunStore) ClearWarmHold(ctx context.Context, runID string, since time.Time) error {
	run, unlock, err := s.lockExistingRunMetadata(ctx, runID)
	if errors.Is(err, ErrRunNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	if run.WarmHold == nil || !run.WarmHold.Since.Equal(since) {
		return nil
	}
	run.WarmHold = nil
	run.UpdatedAt = time.Now().UTC()
	return s.writeRunLockedContext(ctx, run, false, nil)
}

func (s *FilesystemRunStore) ListWarmHolds(ctx context.Context, pool string, now time.Time) ([]WarmHoldRef, error) {
	ids, err := s.ListRuns(ctx)
	if err != nil {
		return nil, err
	}
	var refs []WarmHoldRef
	for _, id := range ids {
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			if errors.Is(err, ErrRunNotFound) {
				continue
			}
			return nil, fmt.Errorf("store: list warm holds: load run %s: %w", id, err)
		}
		if !r.WarmHoldLive(now) || r.WarmHold.Pool != pool {
			continue
		}
		refs = append(refs, WarmHoldRef{RunID: r.ID, TenantID: r.TenantID, Hold: *r.WarmHold})
	}
	SortWarmHolds(refs)
	return refs, nil
}
