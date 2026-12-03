// Package migrate is the data-migration runner: every persisted-data
// migration is a registered Step of one runner, and a ledger records what
// each step counted, changed and left behind.
//
// The contract a step signs:
//
//   - Census reads, never writes. It receives a read-only Source and
//     returns the fingerprint of the snapshot it saw and the number of
//     records it would change. The fingerprint is the step's identity of
//     that snapshot: the same data yields the same fingerprint, a change
//     to a record the step would touch yields a different one.
//   - Apply changes the records and receives the count the census
//     recorded. It refuses (CountMismatchError) when the records it finds
//     do not number expected, and it is idempotent: a record already
//     migrated is not a record to change, so an Apply that is killed and
//     run again converges.
//   - Verify reads, never writes, and returns how many records still need
//     the step: zero means done.
//
// The runner adds the guarantees no single step can give itself: Apply
// runs only after a census of the same snapshot (the fingerprint is
// re-taken and compared before any write), the ledger transition that
// authorises it is a compare-and-swap on the entry's revision, state and
// census fingerprint, an interrupted Apply is resumable (--resume), a
// second Apply of a done step is a no-op recorded as such, and a step
// that needs a compiled capability refuses to apply on a binary that
// lacks it.
//
// A census item (CensusItem) is a count with no apply: it reads the same
// read-only Source, the runner reports it beside the steps' censuses
// (Runner.CensusItems) and records nothing, so a cut's preflight is
// repeated as often as needed without touching the store or the ledger.
//
// The ledger has two twins behind one Ledger interface and one contract
// suite (pkg/migrate/migratetest): the JSON file under a filesystem store
// root (FSLedger) and the schema_migrations collection
// (pkg/store/mongo.SchemaMigrations). CheckFloor reads it at boot: the
// server and every runner pod refuse to start on a ledger that records a
// step this binary does not know, a step whose capability it lacks, a
// state it does not know, or a boot-required step not applied.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Step is one registered data migration. Implementations are stateless
// values: every handle they touch arrives through Source or Target, which
// is what keeps Census and Verify on the read-only side.
type Step interface {
	// ID is the step's stable identity, the ledger key. It never changes
	// once a binary carrying it has shipped.
	ID() string
	// Summary is one line an operator reads in the census report.
	Summary() string
	// Requirements declares what the binary must carry for Apply to run
	// and whether the boot floor waits for the step.
	Requirements() Requirements
	// Census counts the records Apply would change and fingerprints the
	// snapshot it read.
	Census(ctx context.Context, src Source) (Census, error)
	// Apply changes the records. expected is the count the authorising
	// census recorded; a live count that differs is refused with a
	// CountMismatchError before any write. It returns how many records it
	// changed.
	Apply(ctx context.Context, dst Target, expected int64) (int64, error)
	// Verify returns how many records still need the step.
	Verify(ctx context.Context, src Source) (int64, error)
}

// Requirements is what a step asks of the binary that runs it.
type Requirements struct {
	// Capabilities the binary must compile in before Apply (or a resume)
	// may run. The ledger records them with the apply, and the boot floor
	// refuses a binary missing one of them once the step is applying or
	// applied, or censused after an apply: data written under a capability
	// is unreadable without it.
	Capabilities []string `json:"capabilities,omitempty"`
	// Boot makes the boot floor refuse a server or a runner until the step
	// is applied.
	Boot bool `json:"boot,omitempty"`
}

// Census is what a step's census observed.
type Census struct {
	// Fingerprint identifies the snapshot the census read. Never empty.
	Fingerprint string `json:"fingerprint"`
	// Count is the number of records Apply would change. Never negative.
	Count int64 `json:"count"`
	// Notes are signals for the operator: records the step will not
	// change but someone should look at. Recorded with the census.
	Notes []string `json:"notes,omitempty"`
}

func (c Census) validate(stepID string) error {
	if c.Fingerprint == "" {
		return fmt.Errorf("migrate: step %s: census returned an empty fingerprint", stepID)
	}
	if c.Count < 0 {
		return fmt.Errorf("migrate: step %s: census returned a negative count %d", stepID, c.Count)
	}
	return nil
}

// Backend names the kind of store a runner migrates.
type Backend string

const (
	// BackendFS is a filesystem run store (a local .iterion root).
	BackendFS Backend = "fs"
	// BackendMongo is the cloud Mongo database.
	BackendMongo Backend = "mongo"
)

// Source is the read-only view Census and Verify receive. Exactly one
// field is set, the one of the runner's backend. Neither carries a write
// path: FS opens every file read-only and Mongo refuses any write.
type Source struct {
	Backend Backend
	// FS is the store root as a read-only file system confined to it.
	FS fs.FS
	// Mongo is the database behind a read-only handle.
	Mongo *ReadDB
}

// Target is the writable view Apply receives.
type Target struct {
	Backend Backend
	// StoreRoot is the filesystem store's root directory.
	StoreRoot string
	// Mongo is the database Apply writes to.
	Mongo *mongo.Database
}

// Handles hold the store a runner migrates: the read-only Source handed to
// Census and Verify, and the Target handed to Apply.
type Handles struct {
	location string
	source   Source
	target   Target
	close    func() error
}

// OpenFS opens the filesystem store rooted at root. The root must exist:
// a census of a store that is not there is a mistyped path, not an empty
// store.
func OpenFS(root string) (*Handles, error) {
	if root == "" {
		return nil, errors.New("migrate: filesystem store root is empty")
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("migrate: open store root %s: %w", root, err)
	}
	return &Handles{
		location: root,
		source:   Source{Backend: BackendFS, FS: r.FS()},
		target:   Target{Backend: BackendFS, StoreRoot: root},
		close:    r.Close,
	}, nil
}

// ForMongo wraps a Mongo database. The caller owns the client and closes
// it; Close on the returned handles is a no-op.
func ForMongo(db *mongo.Database) (*Handles, error) {
	if db == nil {
		return nil, errors.New("migrate: mongo database is nil")
	}
	return &Handles{
		location: db.Name(),
		source:   Source{Backend: BackendMongo, Mongo: &ReadDB{db: db}},
		target:   Target{Backend: BackendMongo, Mongo: db},
		close:    func() error { return nil },
	}, nil
}

// Backend reports which store the handles reach.
func (h *Handles) Backend() Backend { return h.source.Backend }

// Location names the store for a report: the root directory or the
// database name.
func (h *Handles) Location() string { return h.location }

// Source returns the read-only view.
func (h *Handles) Source() Source { return h.source }

// Target returns the writable view.
func (h *Handles) Target() Target { return h.target }

// Close releases what OpenFS opened.
func (h *Handles) Close() error { return h.close() }

// CountMismatchError is Apply's refusal when the live count of records to
// change is not the count the authorising census recorded.
type CountMismatchError struct {
	StepID   string
	Expected int64
	Live     int64
}

func (e *CountMismatchError) Error() string {
	return fmt.Sprintf("migrate: step %s: %d records to change, the census authorised %d: the data moved since the census; run --census again",
		e.StepID, e.Live, e.Expected)
}

// Is makes errors.Is(err, ErrCountMismatch) hold.
func (e *CountMismatchError) Is(target error) bool { return target == ErrCountMismatch }

// Errors the runner returns; each wraps into the step's own message.
var (
	// ErrCountMismatch: the live count differs from the census count.
	ErrCountMismatch = errors.New("migrate: live count differs from the census count")
	// ErrNoCensus: Apply was asked for a step the ledger holds no census of.
	ErrNoCensus = errors.New("migrate: no census recorded")
	// ErrSnapshotMoved: the snapshot fingerprint taken before Apply is not
	// the one the census recorded.
	ErrSnapshotMoved = errors.New("migrate: snapshot moved since the census")
	// ErrInterrupted: the step's last Apply has not finished, running or
	// interrupted; only --resume may continue it, and a census of the step
	// is refused until it is applied.
	ErrInterrupted = errors.New("migrate: interrupted apply")
	// ErrCapabilityMissing: the step needs a capability this binary does
	// not compile in.
	ErrCapabilityMissing = errors.New("migrate: capability not compiled in")
	// ErrIncomplete: Apply returned but Verify still counts records.
	ErrIncomplete = errors.New("migrate: apply left records behind")
	// ErrDrift: an applied step's census counts records again.
	ErrDrift = errors.New("migrate: applied step has records to change again")
	// ErrNotDone: Verify found a step not applied or with records left.
	ErrNotDone = errors.New("migrate: steps not done")
)
