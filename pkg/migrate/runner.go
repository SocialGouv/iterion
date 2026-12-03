package migrate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// recordTimeout bounds the ledger write that records a failed apply. It
// runs on a context detached from the caller's cancellation, so an
// operator's interrupt is still written down.
const recordTimeout = 10 * time.Second

// Runner executes registered steps against one store and its ledger.
type Runner struct {
	Registry     *Registry
	Ledger       Ledger
	Handles      *Handles
	Capabilities Capabilities
	// Actor names who runs the step (binary, host, pid) in every record.
	Actor string
	// Now is the clock; nil means time.Now. Recorded times are UTC and
	// truncated to the millisecond, the precision both twins keep.
	Now func() time.Time
}

// Outcome is what an operation did to one step.
type Outcome string

const (
	// OutcomeCensused: a census is recorded.
	OutcomeCensused Outcome = "censused"
	// OutcomeApplied: the apply finished, Verify at zero.
	OutcomeApplied Outcome = "applied"
	// OutcomeNoop: the step was already applied and the census finds
	// nothing to change; the replay is recorded and nothing is written.
	OutcomeNoop Outcome = "noop"
	// OutcomeVerified: applied and Verify at zero.
	OutcomeVerified Outcome = "verified"
	// OutcomePending: Verify found the step not applied or not at zero. A
	// step not applied is pending and its Verify is not recorded.
	OutcomePending Outcome = "pending"
	// OutcomeFailed: the operation failed or was refused on this step;
	// Error says why.
	OutcomeFailed Outcome = "failed"
)

// Report is one step's result.
type Report struct {
	StepID  string  `json:"step_id"`
	Summary string  `json:"summary"`
	Outcome Outcome `json:"outcome"`
	// State is the ledger state after the operation; empty when the ledger
	// holds no entry for the step.
	State State `json:"state,omitempty"`
	// Count is the census count, the apply's changed count or Verify's
	// remaining count, by operation.
	Count       int64    `json:"count"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Notes       []string `json:"notes,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// ApplyOptions tune Apply.
type ApplyOptions struct {
	// Resume continues a step whose apply was interrupted. Without it such
	// a step is refused with ErrInterrupted.
	Resume bool
}

func (r *Runner) check() error {
	switch {
	case r.Registry == nil:
		return errors.New("migrate: runner has no registry")
	case r.Ledger == nil:
		return errors.New("migrate: runner has no ledger")
	case r.Handles == nil:
		return errors.New("migrate: runner has no store handles")
	case r.Actor == "":
		return errors.New("migrate: runner has no actor")
	}
	return nil
}

func (r *Runner) now() time.Time {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	return now().UTC().Truncate(time.Millisecond)
}

// Census runs each selected step's census on the read-only source and
// records it. It stops at the first failure. A step applying is refused
// with ErrInterrupted, since its apply runs under the census it claimed,
// and the census goes on to the next step; the refusals are joined into
// the returned error.
func (r *Runner) Census(ctx context.Context, ids []string) ([]Report, error) {
	var refused []error
	reports, err := r.each(ctx, ids, func(ctx context.Context, s Step) (Report, error) {
		rep, err := r.censusStep(ctx, s)
		if rep.State == StateApplying && errors.Is(err, ErrInterrupted) {
			rep.Outcome, rep.Error = OutcomeFailed, err.Error()
			refused = append(refused, err)
			return rep, nil
		}
		return rep, err
	})
	return reports, errors.Join(append(refused, err)...)
}

// Apply applies each selected step in registry order and stops at the
// first refusal or failure: a later step may rely on an earlier one.
func (r *Runner) Apply(ctx context.Context, ids []string, opts ApplyOptions) ([]Report, error) {
	return r.each(ctx, ids, func(ctx context.Context, s Step) (Report, error) {
		return r.applyStep(ctx, s, opts.Resume)
	})
}

// Verify runs each selected step's Verify and returns ErrNotDone naming
// every step not applied or not at zero. It records the Verify of an
// applied step only: on a step censused or applying it reports the
// remaining count and records nothing, so an --apply that runs meanwhile,
// from its census to its last swap, finds the revision it read.
func (r *Runner) Verify(ctx context.Context, ids []string) ([]Report, error) {
	var pending []string
	reports, err := r.each(ctx, ids, func(ctx context.Context, s Step) (Report, error) {
		rep, err := r.verifyStep(ctx, s)
		if err == nil && rep.Outcome != OutcomeVerified {
			pending = append(pending, s.ID())
		}
		return rep, err
	})
	if err != nil {
		return reports, err
	}
	if len(pending) > 0 {
		return reports, fmt.Errorf("%w: %s", ErrNotDone, strings.Join(pending, ", "))
	}
	return reports, nil
}

// Unknown returns the ledger entries of steps this binary does not know.
func (r *Runner) Unknown(ctx context.Context) ([]Entry, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	entries, err := r.Ledger.Entries(ctx)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, e := range entries {
		if _, ok := r.Registry.Lookup(e.StepID); !ok {
			out = append(out, e)
		}
	}
	return out, nil
}

func (r *Runner) each(ctx context.Context, ids []string, op func(context.Context, Step) (Report, error)) ([]Report, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	steps, err := r.Registry.Select(ids)
	if err != nil {
		return nil, err
	}
	var reports []Report
	for _, s := range steps {
		rep, err := op(ctx, s)
		if err != nil {
			rep.StepID, rep.Summary, rep.Outcome, rep.Error = s.ID(), s.Summary(), OutcomeFailed, err.Error()
		}
		reports = append(reports, rep)
		if err != nil {
			return reports, err
		}
	}
	return reports, nil
}

// census runs a step's census on the read-only source.
func (r *Runner) census(ctx context.Context, s Step) (Census, error) {
	c, err := s.Census(ctx, r.Handles.Source())
	if err != nil {
		return Census{}, fmt.Errorf("migrate: step %s: census: %w", s.ID(), err)
	}
	if err := c.validate(s.ID()); err != nil {
		return Census{}, err
	}
	return c, nil
}

func (r *Runner) entry(ctx context.Context, id string) (Entry, bool, error) {
	e, ok, err := r.Ledger.Entry(ctx, id)
	if err != nil {
		return Entry{}, false, fmt.Errorf("migrate: step %s: read the ledger: %w", id, err)
	}
	return e, ok, nil
}

func (r *Runner) swap(ctx context.Context, prev, next Entry) (Entry, error) {
	stored, err := r.Ledger.Swap(ctx, prev, next)
	if err != nil {
		return Entry{}, fmt.Errorf("migrate: step %s: record in the ledger: %w", next.StepID, err)
	}
	return stored, nil
}

func (r *Runner) censusStep(ctx context.Context, s Step) (Report, error) {
	rep := Report{StepID: s.ID(), Summary: s.Summary()}
	// The entry is read before the count, so the swap below fails when
	// the ledger moves while the census counts: an apply ending meanwhile
	// keeps its applied entry.
	prev, ok, err := r.entry(ctx, s.ID())
	if err != nil {
		return rep, err
	}
	if ok && prev.State == StateApplying {
		rep.State = prev.State
		return rep, fmt.Errorf("%w: step %s %s; a census would replace the one it applies under: wait for it to finish, or run --resume if it stopped",
			ErrInterrupted, s.ID(), applyingSince(prev))
	}
	c, err := r.census(ctx, s)
	if err != nil {
		return rep, err
	}
	rep.Count, rep.Fingerprint, rep.Notes = c.Count, c.Fingerprint, c.Notes
	next := Entry{StepID: s.ID()}
	if ok {
		next = prev.Clone()
	}
	at := r.now()
	next.Census = &CensusRecord{Fingerprint: c.Fingerprint, Count: c.Count, Notes: slices.Clone(c.Notes), At: at, Actor: r.Actor}
	switch {
	case next.State == StateApplied && c.Count == 0:
		rep.Outcome = OutcomeCensused
	default:
		if next.State == StateApplied {
			rep.Notes = append(rep.Notes, fmt.Sprintf("the step was applied and has %d records to change again", c.Count))
		}
		next.State = StateCensused
		rep.Outcome = OutcomeCensused
	}
	next.History = append(next.History, Event{Kind: EventCensus, At: at, Actor: r.Actor, Count: c.Count, Fingerprint: c.Fingerprint})
	next.UpdatedAt = at
	stored, err := r.swap(ctx, prev, next)
	if err != nil {
		return rep, err
	}
	rep.State = stored.State
	return rep, nil
}

func (r *Runner) applyStep(ctx context.Context, s Step, resume bool) (Report, error) {
	rep := Report{StepID: s.ID(), Summary: s.Summary()}
	req := s.Requirements()
	if missing := r.Capabilities.Missing(req.Capabilities); len(missing) > 0 {
		return rep, fmt.Errorf("%w: step %s needs %s", ErrCapabilityMissing, s.ID(), strings.Join(missing, ", "))
	}
	prev, ok, err := r.entry(ctx, s.ID())
	if err != nil {
		return rep, err
	}
	// An applying entry is resumed from its apply record and a live
	// census; the census it was claimed under is not read again.
	if !ok || (prev.Census == nil && prev.State != StateApplying) {
		return rep, fmt.Errorf("%w for step %s: run --census first", ErrNoCensus, s.ID())
	}
	rep.State = prev.State
	switch prev.State {
	case StateApplying:
		if prev.Apply == nil {
			return rep, fmt.Errorf("migrate: step %s: the ledger records it applying without an apply record", s.ID())
		}
		if !resume {
			return rep, fmt.Errorf("%w: step %s %s; wait for it to finish, or run --resume if it stopped",
				ErrInterrupted, s.ID(), applyingSince(prev))
		}
		return r.resumeStep(ctx, s, prev, rep)
	case StateApplied:
		return r.replayStep(ctx, s, prev, rep)
	}

	live, err := r.census(ctx, s)
	if err != nil {
		return rep, err
	}
	if live.Fingerprint != prev.Census.Fingerprint {
		return rep, fmt.Errorf("%w: step %s: the census recorded %s, the store now reads %s; run --census again",
			ErrSnapshotMoved, s.ID(), prev.Census.Fingerprint, live.Fingerprint)
	}
	if live.Count != prev.Census.Count {
		return rep, &CountMismatchError{StepID: s.ID(), Expected: prev.Census.Count, Live: live.Count}
	}
	token, err := newToken()
	if err != nil {
		return rep, err
	}
	at := r.now()
	next := prev.Clone()
	next.State = StateApplying
	next.Apply = &ApplyRecord{
		Fingerprint:  prev.Census.Fingerprint,
		Expected:     prev.Census.Count,
		Token:        token,
		Capabilities: slices.Clone(req.Capabilities),
		StartedAt:    at,
		Actor:        r.Actor,
	}
	next.History = append(next.History, Event{Kind: EventApplyStart, At: at, Actor: r.Actor, Count: prev.Census.Count, Fingerprint: prev.Census.Fingerprint})
	next.UpdatedAt = at
	cur, err := r.swap(ctx, prev, next)
	if err != nil {
		return rep, err
	}
	return r.run(ctx, s, cur, prev.Census.Count, rep)
}

// resumeStep continues an interrupted apply: a fresh census of what is
// left, a new token taken by compare-and-swap, then the same apply path.
func (r *Runner) resumeStep(ctx context.Context, s Step, prev Entry, rep Report) (Report, error) {
	live, err := r.census(ctx, s)
	if err != nil {
		return rep, err
	}
	if live.Count > prev.Apply.Expected {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%d records to change exceed the %d the interrupted apply was authorised for: records were added since it started", live.Count, prev.Apply.Expected))
	}
	token, err := newToken()
	if err != nil {
		return rep, err
	}
	at := r.now()
	next := prev.Clone()
	next.Apply.Token = token
	next.Apply.Actor = r.Actor
	next.History = append(next.History, Event{Kind: EventResume, At: at, Actor: r.Actor, Count: live.Count, Fingerprint: live.Fingerprint})
	next.UpdatedAt = at
	cur, err := r.swap(ctx, prev, next)
	if err != nil {
		return rep, err
	}
	return r.run(ctx, s, cur, live.Count, rep)
}

// replayStep is Apply on an applied step: nothing to change is a no-op
// recorded as such; records to change again are refused until a census
// re-authorises them.
func (r *Runner) replayStep(ctx context.Context, s Step, prev Entry, rep Report) (Report, error) {
	live, err := r.census(ctx, s)
	if err != nil {
		return rep, err
	}
	if live.Count != 0 {
		return rep, fmt.Errorf("%w: step %s was applied and the store now has %d records to change; run --census, then --apply",
			ErrDrift, s.ID(), live.Count)
	}
	at := r.now()
	next := prev.Clone()
	next.History = append(next.History, Event{Kind: EventApplyNoop, At: at, Actor: r.Actor, Fingerprint: live.Fingerprint})
	next.UpdatedAt = at
	stored, err := r.swap(ctx, prev, next)
	if err != nil {
		return rep, err
	}
	rep.Outcome, rep.State, rep.Fingerprint = OutcomeNoop, stored.State, live.Fingerprint
	return rep, nil
}

// run applies the step under the apply cur records, verifies, and
// records the outcome. A failure leaves the entry applying, so --resume
// continues it.
func (r *Runner) run(ctx context.Context, s Step, cur Entry, expected int64, rep Report) (Report, error) {
	changed, err := s.Apply(ctx, r.Handles.Target(), expected)
	if err != nil {
		return rep, r.recordFailure(ctx, cur, fmt.Errorf("migrate: step %s: apply: %w", s.ID(), err))
	}
	remaining, err := s.Verify(ctx, r.Handles.Source())
	if err != nil {
		return rep, r.recordFailure(ctx, cur, fmt.Errorf("migrate: step %s: verify after apply: %w", s.ID(), err))
	}
	at := r.now()
	next := cur.Clone()
	next.Apply.Changed += changed
	next.Verify = &VerifyRecord{Remaining: remaining, At: at, Actor: r.Actor}
	next.UpdatedAt = at
	if remaining != 0 {
		incomplete := fmt.Errorf("%w: step %s: apply changed %d records and verify still counts %d; run --resume",
			ErrIncomplete, s.ID(), changed, remaining)
		next.History = append(next.History, Event{Kind: EventApplyFailed, At: at, Actor: r.Actor, Count: remaining, Error: incomplete.Error()})
		if _, err := r.swap(ctx, cur, next); err != nil {
			return rep, errors.Join(incomplete, err)
		}
		return rep, incomplete
	}
	next.State = StateApplied
	next.Apply.FinishedAt = at
	next.History = append(next.History, Event{Kind: EventApplyDone, At: at, Actor: r.Actor, Count: changed, Fingerprint: cur.Apply.Fingerprint})
	stored, err := r.swap(ctx, cur, next)
	if err != nil {
		return rep, fmt.Errorf("migrate: step %s: the records are migrated but the ledger refused to record it (did another runner resume the step?): %w", s.ID(), err)
	}
	rep.Outcome, rep.State, rep.Count = OutcomeApplied, stored.State, changed
	return rep, nil
}

// recordFailure appends the failure to the entry's history; the entry
// stays applying. A failure to record is returned with the failure.
func (r *Runner) recordFailure(ctx context.Context, cur Entry, failure error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	at := r.now()
	next := cur.Clone()
	next.History = append(next.History, Event{Kind: EventApplyFailed, At: at, Actor: r.Actor, Error: failure.Error()})
	next.UpdatedAt = at
	if _, err := r.swap(rctx, cur, next); err != nil {
		return errors.Join(failure, err)
	}
	return failure
}

func (r *Runner) verifyStep(ctx context.Context, s Step) (Report, error) {
	rep := Report{StepID: s.ID(), Summary: s.Summary(), Outcome: OutcomePending}
	remaining, err := s.Verify(ctx, r.Handles.Source())
	if err != nil {
		return rep, fmt.Errorf("migrate: step %s: verify: %w", s.ID(), err)
	}
	rep.Count = remaining
	prev, ok, err := r.entry(ctx, s.ID())
	if err != nil {
		return rep, err
	}
	if !ok {
		rep.Notes = append(rep.Notes, "the ledger holds no entry: run --census, then --apply")
		return rep, nil
	}
	// An apply's compare-and-swaps expect the revision it read: the claim
	// a censused one, the last swap the applying one it wrote. A verify
	// record on either would make that apply fail.
	switch prev.State {
	case StateApplied:
	case StateApplying:
		rep.State = prev.State
		rep.Notes = append(rep.Notes, fmt.Sprintf("the step %s: this verify is not recorded; --resume continues an apply that stopped", applyingSince(prev)))
		return rep, nil
	default:
		rep.State = prev.State
		rep.Notes = append(rep.Notes, fmt.Sprintf("the step is %s, not applied: this verify is not recorded", prev.State))
		return rep, nil
	}
	at := r.now()
	next := prev.Clone()
	next.Verify = &VerifyRecord{Remaining: remaining, At: at, Actor: r.Actor}
	next.History = append(next.History, Event{Kind: EventVerify, At: at, Actor: r.Actor, Count: remaining})
	next.UpdatedAt = at
	stored, err := r.swap(ctx, prev, next)
	if err != nil {
		return rep, err
	}
	rep.State = stored.State
	if stored.State == StateApplied && remaining == 0 {
		rep.Outcome = OutcomeVerified
	}
	return rep, nil
}

// applyingSince names the apply an applying entry records, for a refusal
// or a note.
func applyingSince(e Entry) string {
	if e.Apply == nil {
		return "is applying without an apply record"
	}
	return fmt.Sprintf("is applying since %s (%s), running or interrupted", e.Apply.StartedAt.Format(time.RFC3339), e.Apply.Actor)
}

func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("migrate: draw an apply token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
