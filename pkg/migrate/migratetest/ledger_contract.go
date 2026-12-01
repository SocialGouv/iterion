package migratetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/migrate"
)

// LedgerContract is the contract every ledger twin passes. newLedger
// returns an empty ledger owned by t.
func LedgerContract(t *testing.T, newLedger func(t *testing.T) migrate.Ledger) {
	at := time.Date(2026, 12, 1, 9, 30, 15, 123_000_000, time.UTC)
	full := func(id string) migrate.Entry {
		return migrate.Entry{
			StepID: id,
			State:  migrate.StateApplying,
			Census: &migrate.CensusRecord{Fingerprint: "sha256:aa", Count: 7, Notes: []string{"one note"}, At: at, Actor: "census-actor"},
			Apply: &migrate.ApplyRecord{
				Fingerprint: "sha256:aa", Expected: 7, Token: "tok", Capabilities: []string{"cap-a"},
				StartedAt: at.Add(time.Minute), Changed: 3, Actor: "apply-actor",
			},
			Verify: &migrate.VerifyRecord{Remaining: 4, At: at.Add(2 * time.Minute), Actor: "verify-actor"},
			History: []migrate.Event{
				{Kind: migrate.EventCensus, At: at, Actor: "census-actor", Count: 7, Fingerprint: "sha256:aa"},
				{Kind: migrate.EventApplyFailed, At: at.Add(time.Minute), Actor: "apply-actor", Error: "boom"},
			},
			UpdatedAt: at.Add(3 * time.Minute),
		}
	}
	censused := func(id, fp string) migrate.Entry {
		return migrate.Entry{StepID: id, State: migrate.StateCensused,
			Census:    &migrate.CensusRecord{Fingerprint: fp, Count: 1, At: at, Actor: "a"},
			UpdatedAt: at}
	}
	ctx := context.Background()

	t.Run("AnEmptyLedgerHasNoEntries", func(t *testing.T) {
		l := newLedger(t)
		es, err := l.Entries(ctx)
		if err != nil {
			t.Fatalf("Entries: %v", err)
		}
		if len(es) != 0 {
			t.Fatalf("Entries = %d entries, want none", len(es))
		}
		if _, ok, err := l.Entry(ctx, "absent"); err != nil || ok {
			t.Fatalf("Entry(absent) = ok %v err %v, want absent and no error", ok, err)
		}
	})

	t.Run("AnInsertReadsBackWhole", func(t *testing.T) {
		l := newLedger(t)
		want := full("s1")
		stored, err := l.Swap(ctx, migrate.Entry{}, want)
		if err != nil {
			t.Fatalf("Swap insert: %v", err)
		}
		if stored.Revision != 1 {
			t.Fatalf("inserted revision = %d, want 1", stored.Revision)
		}
		want.Revision = 1
		got := mustEntry(t, l, "s1")
		if canon(t, got) != canon(t, want) {
			t.Fatalf("read back\n got %s\nwant %s", canon(t, got), canon(t, want))
		}
		if canon(t, stored) != canon(t, want) {
			t.Fatalf("Swap returned\n got %s\nwant %s", canon(t, stored), canon(t, want))
		}
		es, err := l.Entries(ctx)
		if err != nil || len(es) != 1 || canon(t, es[0]) != canon(t, want) {
			t.Fatalf("Entries = %v (err %v), want the one inserted entry", es, err)
		}
	})

	t.Run("AnInsertOverAPresentEntryConflicts", func(t *testing.T) {
		l := newLedger(t)
		first, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-2")); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("second insert: err = %v, want ErrLedgerConflict", err)
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, first) {
			t.Fatalf("a refused insert changed the entry: %s", canon(t, got))
		}
	})

	t.Run("ASwapFromAStaleRevisionConflicts", func(t *testing.T) {
		l := newLedger(t)
		r1, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		next := r1.Clone()
		next.UpdatedAt = at.Add(time.Hour)
		r2, err := l.Swap(ctx, r1, next)
		if err != nil {
			t.Fatalf("swap from the current revision: %v", err)
		}
		if r2.Revision != 2 {
			t.Fatalf("revision after one swap = %d, want 2", r2.Revision)
		}
		stale := r1.Clone()
		stale.UpdatedAt = at.Add(2 * time.Hour)
		if _, err := l.Swap(ctx, r1, stale); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("swap from revision 1 over revision 2: err = %v, want ErrLedgerConflict", err)
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, r2) {
			t.Fatalf("a refused swap changed the entry: %s", canon(t, got))
		}
	})

	t.Run("ASwapExpectingAnotherStateConflicts", func(t *testing.T) {
		l := newLedger(t)
		r1, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		prev := r1.Clone()
		prev.State = migrate.StateApplied
		if _, err := l.Swap(ctx, prev, r1.Clone()); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("swap expecting state applied over censused: err = %v, want ErrLedgerConflict", err)
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, r1) {
			t.Fatalf("a refused swap changed the entry: %s", canon(t, got))
		}
	})

	t.Run("ASwapExpectingAnotherCensusFingerprintConflicts", func(t *testing.T) {
		l := newLedger(t)
		r1, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		prev := r1.Clone()
		prev.Census.Fingerprint = "fp-other"
		if _, err := l.Swap(ctx, prev, r1.Clone()); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("swap expecting another census fingerprint: err = %v, want ErrLedgerConflict", err)
		}
		prev.Census = nil
		if _, err := l.Swap(ctx, prev, r1.Clone()); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("swap expecting no census over a censused entry: err = %v, want ErrLedgerConflict", err)
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, r1) {
			t.Fatalf("a refused swap changed the entry: %s", canon(t, got))
		}
	})

	t.Run("ASwapOfAnAbsentEntryConflicts", func(t *testing.T) {
		l := newLedger(t)
		prev := censused("ghost", "fp-1")
		prev.Revision = 3
		if _, err := l.Swap(ctx, prev, censused("ghost", "fp-2")); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("swap of an absent entry: err = %v, want ErrLedgerConflict", err)
		}
		if _, ok := entry(t, l, "ghost"); ok {
			t.Fatal("a refused swap created the entry")
		}
	})

	t.Run("AMalformedSwapIsRefusedBeforeStorage", func(t *testing.T) {
		l := newLedger(t)
		if _, err := l.Swap(ctx, migrate.Entry{}, migrate.Entry{State: migrate.StateCensused}); err == nil || errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("swap without a step id: err = %v, want a validation error", err)
		}
		if _, err := l.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: "s1", State: "exploded"}); err == nil || errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("swap to an unknown state: err = %v, want a validation error", err)
		}
		if es, err := l.Entries(ctx); err != nil || len(es) != 0 {
			t.Fatalf("a refused swap wrote %d entries (err %v)", len(es), err)
		}
	})

	t.Run("EntriesAreSortedByStepID", func(t *testing.T) {
		l := newLedger(t)
		for _, id := range []string{"c-step", "a-step", "b-step"} {
			if _, err := l.Swap(ctx, migrate.Entry{}, censused(id, "fp")); err != nil {
				t.Fatal(err)
			}
		}
		es, err := l.Entries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range es {
			got = append(got, e.StepID)
		}
		if fmt.Sprint(got) != "[a-step b-step c-step]" {
			t.Fatalf("Entries order = %v, want [a-step b-step c-step]", got)
		}
	})

	t.Run("ConcurrentSwapsFromOneRevisionHaveOneWinner", func(t *testing.T) {
		l := newLedger(t)
		r1, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		const racers = 8
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			winners []migrate.Entry
			other   []error
		)
		for i := range racers {
			wg.Go(func() {
				next := r1.Clone()
				next.State = migrate.StateApplying
				next.Apply = &migrate.ApplyRecord{Fingerprint: "fp-1", Expected: 1, Token: fmt.Sprintf("racer-%d", i), StartedAt: at, Actor: "racer"}
				stored, err := l.Swap(ctx, r1, next)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					winners = append(winners, stored)
				case !errors.Is(err, migrate.ErrLedgerConflict):
					other = append(other, err)
				}
			})
		}
		wg.Wait()
		if len(other) > 0 {
			t.Fatalf("racers failed with errors other than a conflict: %v", other)
		}
		if len(winners) != 1 {
			t.Fatalf("%d racers won the swap from one revision, want exactly 1", len(winners))
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, winners[0]) {
			t.Fatalf("stored entry is not the winner's:\n got %s\nwant %s", canon(t, got), canon(t, winners[0]))
		}
	})
}
