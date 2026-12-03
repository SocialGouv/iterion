package migratetest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/migrate"
)

// Env is one store under test: its ledger, its handles, its fixture
// records, and the locator a helper process reopens it from.
type Env struct {
	Ledger  migrate.Ledger
	Handles *migrate.Handles
	Records Records
	Locator string
	// Snapshot digests the whole store (StoreSnapshot); nil walks the
	// filesystem root through the read-only source.
	Snapshot func(t *testing.T) string
}

// Backend provisions stores for the contract suites.
type Backend interface {
	// New returns a fresh, isolated store owned by t; t's cleanups release
	// it.
	New(t *testing.T) Env
	// Reopen opens the store a locator names, from a helper process. The
	// returned func releases what Reopen opened.
	Reopen(ctx context.Context, locator string) (Env, func(), error)
}

// FSBackend provisions filesystem stores under t.TempDir.
type FSBackend struct{}

// New implements Backend.
func (FSBackend) New(t *testing.T) Env {
	t.Helper()
	env, release, err := FSBackend{}.Reopen(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("open filesystem store: %v", err)
	}
	t.Cleanup(release)
	return env
}

// Reopen implements Backend; the locator is the store root.
func (FSBackend) Reopen(_ context.Context, root string) (Env, func(), error) {
	h, err := migrate.OpenFS(root)
	if err != nil {
		return Env{}, nil, err
	}
	return Env{Ledger: migrate.NewFSLedger(root), Handles: h, Records: FSRecords{}, Locator: root}, func() { _ = h.Close() }, nil
}

// runner builds a runner over env with a clock that ticks one second per
// reading, so every record carries a distinct time.
func runner(env Env, caps migrate.Capabilities, steps ...migrate.Step) (*migrate.Runner, error) {
	reg, err := migrate.NewRegistry(steps...)
	if err != nil {
		return nil, err
	}
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	return &migrate.Runner{
		Registry:     reg,
		Ledger:       env.Ledger,
		Handles:      env.Handles,
		Capabilities: caps,
		Actor:        "migratetest",
		Now: func() time.Time {
			clock = clock.Add(time.Second)
			return clock
		},
	}, nil
}

func mustRunner(t *testing.T, env Env, caps migrate.Capabilities, steps ...migrate.Step) *migrate.Runner {
	t.Helper()
	r, err := runner(env, caps, steps...)
	if err != nil {
		t.Fatalf("build runner: %v", err)
	}
	return r
}

// canon renders an entry in a form both twins round-trip identically:
// times in UTC, empty slices as absent.
func canon(t *testing.T, e migrate.Entry) string {
	t.Helper()
	e = e.Clone()
	e.UpdatedAt = e.UpdatedAt.UTC()
	if e.Census != nil {
		e.Census.At = e.Census.At.UTC()
		if len(e.Census.Notes) == 0 {
			e.Census.Notes = nil
		}
	}
	if e.Apply != nil {
		e.Apply.StartedAt = e.Apply.StartedAt.UTC()
		e.Apply.FinishedAt = e.Apply.FinishedAt.UTC()
		if len(e.Apply.Capabilities) == 0 {
			e.Apply.Capabilities = nil
		}
	}
	if e.Verify != nil {
		e.Verify.At = e.Verify.At.UTC()
	}
	if len(e.History) == 0 {
		e.History = nil
	}
	for i := range e.History {
		e.History[i].At = e.History[i].At.UTC()
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("encode entry: %v", err)
	}
	return string(b)
}

func kinds(e migrate.Entry) []migrate.EventKind {
	out := make([]migrate.EventKind, len(e.History))
	for i, ev := range e.History {
		out[i] = ev.Kind
	}
	return out
}

func entry(t *testing.T, l migrate.Ledger, id string) (migrate.Entry, bool) {
	t.Helper()
	e, ok, err := l.Entry(context.Background(), id)
	if err != nil {
		t.Fatalf("read ledger entry %s: %v", id, err)
	}
	return e, ok
}

func mustEntry(t *testing.T, l migrate.Ledger, id string) migrate.Entry {
	t.Helper()
	e, ok := entry(t, l, id)
	if !ok {
		t.Fatalf("ledger has no entry for %s", id)
	}
	return e
}
