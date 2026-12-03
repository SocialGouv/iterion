package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Ledger records, per step, what the runner counted, applied and
// verified. Two twins implement it — FSLedger and the Mongo
// schema_migrations collection — and both pass the same contract suite
// (migratetest.LedgerContract).
type Ledger interface {
	// Entries returns every recorded entry, sorted by step id. A ledger
	// that was never written (no file, no collection) has none.
	Entries(ctx context.Context) ([]Entry, error)
	// Entry returns one step's entry; ok is false when it is absent.
	Entry(ctx context.Context, stepID string) (e Entry, ok bool, err error)
	// Swap replaces prev with next when the stored entry still matches
	// prev on revision, state and census fingerprint; prev.Revision == 0
	// means the entry must be absent. It returns next as stored, with the
	// revision the ledger gave it (prev.Revision + 1), or ErrLedgerConflict
	// when the stored entry is not prev.
	Swap(ctx context.Context, prev, next Entry) (Entry, error)
}

// ErrLedgerConflict is Swap's refusal: the stored entry moved since it was
// read (another runner, or a hand edit).
var ErrLedgerConflict = errors.New("migrate: ledger entry changed since it was read")

// State is where a step stands in the ledger.
type State string

const (
	// StateCensused: a census is recorded and the step owes an apply.
	StateCensused State = "censused"
	// StateApplying: an apply started and has not finished; --resume
	// continues it.
	StateApplying State = "applying"
	// StateApplied: the last apply finished with Verify at zero.
	StateApplied State = "applied"
)

// Entry is one step's ledger record.
type Entry struct {
	StepID   string `json:"step_id" bson:"_id"`
	State    State  `json:"state" bson:"state"`
	Revision int64  `json:"revision" bson:"revision"`
	// Census is the census that authorises the next apply.
	Census *CensusRecord `json:"census,omitempty" bson:"census,omitempty"`
	// Apply is the last apply, finished or not. A census keeps it: the
	// boot floor reads a censused entry that has one as a migrated store.
	Apply *ApplyRecord `json:"apply,omitempty" bson:"apply,omitempty"`
	// Verify is the last verification.
	Verify *VerifyRecord `json:"verify,omitempty" bson:"verify,omitempty"`
	// History lists every action taken on the step, oldest first.
	History   []Event   `json:"history,omitempty" bson:"history,omitempty"`
	UpdatedAt time.Time `json:"updated_at" bson:"updated_at"`
}

// Recorded names what the ledger records of the step, as the boot floor's
// refusals and the `migrate epoch` report say it: its state, or "censused
// after an apply" for a census that kept an apply record, which is a
// migrated store and not a rehearsal.
func (e Entry) Recorded() string {
	if e.State == StateCensused && e.Apply != nil {
		return "censused after an apply"
	}
	return string(e.State)
}

// CensusRecord is a recorded census.
type CensusRecord struct {
	Fingerprint string    `json:"fingerprint" bson:"fingerprint"`
	Count       int64     `json:"count" bson:"count"`
	Notes       []string  `json:"notes,omitempty" bson:"notes,omitempty"`
	At          time.Time `json:"at" bson:"at"`
	Actor       string    `json:"actor" bson:"actor"`
}

// ApplyRecord is a recorded apply.
type ApplyRecord struct {
	// Fingerprint is the census fingerprint the apply was authorised by.
	Fingerprint string `json:"fingerprint" bson:"fingerprint"`
	// Expected is the count the apply was authorised to change.
	Expected int64 `json:"expected" bson:"expected"`
	// Token identifies the runner holding the apply; a resume takes a new
	// one, so the runner it replaced fails its next swap.
	Token string `json:"token" bson:"token"`
	// Capabilities the step required; the boot floor checks them.
	Capabilities []string  `json:"capabilities,omitempty" bson:"capabilities,omitempty"`
	StartedAt    time.Time `json:"started_at" bson:"started_at"`
	// FinishedAt is zero while the apply is running or interrupted.
	FinishedAt time.Time `json:"finished_at" bson:"finished_at"`
	// Changed sums what the recorded attempts changed; an attempt killed
	// before it returned is not counted.
	Changed int64  `json:"changed" bson:"changed"`
	Actor   string `json:"actor" bson:"actor"`
}

// VerifyRecord is a recorded verification.
type VerifyRecord struct {
	Remaining int64     `json:"remaining" bson:"remaining"`
	At        time.Time `json:"at" bson:"at"`
	Actor     string    `json:"actor" bson:"actor"`
}

// EventKind names an action recorded in an entry's history.
type EventKind string

const (
	EventCensus      EventKind = "census"
	EventApplyStart  EventKind = "apply-start"
	EventApplyDone   EventKind = "apply-done"
	EventApplyNoop   EventKind = "apply-noop"
	EventApplyFailed EventKind = "apply-failed"
	EventResume      EventKind = "resume"
	EventVerify      EventKind = "verify"
)

// Event is one recorded action.
type Event struct {
	Kind        EventKind `json:"kind" bson:"kind"`
	At          time.Time `json:"at" bson:"at"`
	Actor       string    `json:"actor" bson:"actor"`
	Count       int64     `json:"count" bson:"count"`
	Fingerprint string    `json:"fingerprint,omitempty" bson:"fingerprint,omitempty"`
	Error       string    `json:"error,omitempty" bson:"error,omitempty"`
}

// CensusFingerprint is the fingerprint of the entry's census, empty when
// none is recorded.
func (e Entry) CensusFingerprint() string {
	if e.Census == nil {
		return ""
	}
	return e.Census.Fingerprint
}

// Clone returns a deep copy, so a runner can build next from prev without
// aliasing prev's records.
func (e Entry) Clone() Entry {
	out := e
	if e.Census != nil {
		c := *e.Census
		c.Notes = slices.Clone(e.Census.Notes)
		out.Census = &c
	}
	if e.Apply != nil {
		a := *e.Apply
		a.Capabilities = slices.Clone(e.Apply.Capabilities)
		out.Apply = &a
	}
	if e.Verify != nil {
		v := *e.Verify
		out.Verify = &v
	}
	out.History = slices.Clone(e.History)
	return out
}

// CheckSwap validates a swap request; both twins call it before touching
// storage.
func CheckSwap(prev, next Entry) error {
	if next.StepID == "" {
		return errors.New("migrate: ledger swap: next entry has no step id")
	}
	if prev.Revision < 0 {
		return fmt.Errorf("migrate: ledger swap %s: negative previous revision %d", next.StepID, prev.Revision)
	}
	if prev.Revision > 0 && prev.StepID != next.StepID {
		return fmt.Errorf("migrate: ledger swap: previous entry is %s, next is %s", prev.StepID, next.StepID)
	}
	switch next.State {
	case StateCensused, StateApplying, StateApplied:
	default:
		return fmt.Errorf("migrate: ledger swap %s: unknown state %q", next.StepID, next.State)
	}
	return nil
}

// Matches reports whether a stored entry is the one a swap expects: same
// revision, state and census fingerprint. The FS twin compares with it;
// the Mongo twin puts the same three fields in its filter.
func Matches(stored, prev Entry) bool {
	return stored.Revision == prev.Revision &&
		stored.State == prev.State &&
		stored.CensusFingerprint() == prev.CensusFingerprint()
}
