package migratetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/SocialGouv/iterion/pkg/migrate"
)

const stepID = "fixture-records"

// RunnerContract runs the runner's guarantees against one backend: each
// scenario provisions its own store, seeds fixture records, and checks the
// records AND the ledger, never the report alone.
func RunnerContract(t *testing.T, b Backend) {
	ctx := context.Background()
	none := migrate.NewCapabilities()

	allAt := func(t *testing.T, env Env, want int, ids ...string) {
		t.Helper()
		vs := Versions(t, env)
		for _, id := range ids {
			if vs[id] != want {
				t.Fatalf("record %s at v%d, want v%d (all: %v)", id, vs[id], want, vs)
			}
		}
	}

	t.Run("CensusRecordsTheSnapshotAndWritesNoRecord", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b", "c")
		r := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records})
		reps, err := r.Census(ctx, nil)
		if err != nil {
			t.Fatalf("census: %v", err)
		}
		if len(reps) != 1 || reps[0].Count != 3 || reps[0].Fingerprint == "" || reps[0].Outcome != migrate.OutcomeCensused {
			t.Fatalf("census report = %+v, want one censused step counting 3", reps)
		}
		e := mustEntry(t, env.Ledger, stepID)
		if e.State != migrate.StateCensused || e.Census == nil || e.Census.Count != 3 || e.Census.Fingerprint != reps[0].Fingerprint {
			t.Fatalf("ledger entry = %s, want censused with count 3 and the reported fingerprint", canon(t, e))
		}
		if fmt.Sprint(kinds(e)) != "[census]" {
			t.Fatalf("history = %v, want [census]", kinds(e))
		}
		allAt(t, env, 1, "a", "b", "c")
	})

	t.Run("ACensusCannotWriteThroughItsHandle", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b")
		r := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records, WriteInCensus: true})
		_, err := r.Census(ctx, nil)
		if err == nil {
			t.Fatal("a census that writes through its handle succeeded: the census handle is writable")
		}
		t.Logf("census write refused: %v", err)
		if env.Handles.Backend() == migrate.BackendMongo && !errors.Is(err, migrate.ErrReadOnly) {
			t.Fatalf("census write on Mongo: err = %v, want ErrReadOnly", err)
		}
		vs := Versions(t, env)
		for id, v := range vs {
			if v != 1 {
				t.Fatalf("record %s at v%d after a refused census write, want v1 (all: %v)", id, v, vs)
			}
		}
		if _, ok := entry(t, env.Ledger, stepID); ok {
			t.Fatal("a failed census was recorded in the ledger")
		}
	})

	t.Run("ApplyRefusesAStepWithNoCensus", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		r := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records})
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrNoCensus) {
			t.Fatalf("apply without a census: err = %v, want ErrNoCensus", err)
		}
		allAt(t, env, 1, "a")
		if _, ok := entry(t, env.Ledger, stepID); ok {
			t.Fatal("a refused apply created a ledger entry")
		}
	})

	t.Run("ApplyRefusesASnapshotThatMovedSinceTheCensus", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b")
		r := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records})
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		before := mustEntry(t, env.Ledger, stepID)
		Seed(t, env, "c")
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrSnapshotMoved) {
			t.Fatalf("apply after the snapshot moved: err = %v, want ErrSnapshotMoved", err)
		}
		allAt(t, env, 1, "a", "b", "c")
		if after := mustEntry(t, env.Ledger, stepID); canon(t, after) != canon(t, before) {
			t.Fatalf("a refused apply changed the ledger entry:\n got %s\nwant %s", canon(t, after), canon(t, before))
		}
	})

	t.Run("ApplyRefusesACountTheCensusDidNotAuthorise", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b")
		r := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records, FixedFingerprint: true})
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		before := mustEntry(t, env.Ledger, stepID)
		Seed(t, env, "c")
		_, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
		var mismatch *migrate.CountMismatchError
		if !errors.As(err, &mismatch) || mismatch.Expected != 2 || mismatch.Live != 3 {
			t.Fatalf("apply with a count the census did not see: err = %v, want CountMismatchError{expected 2, live 3}", err)
		}
		allAt(t, env, 1, "a", "b", "c")
		if after := mustEntry(t, env.Ledger, stepID); canon(t, after) != canon(t, before) {
			t.Fatalf("a refused apply changed the ledger entry:\n got %s\nwant %s", canon(t, after), canon(t, before))
		}
	})

	t.Run("ApplyTwiceIsTheSameStateAndTheReplayIsRecordedAsANoop", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b", "c")
		r := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records})
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
		if err != nil {
			t.Fatalf("first apply: %v", err)
		}
		if reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 3 {
			t.Fatalf("first apply report = %+v, want applied, 3 changed", reps[0])
		}
		allAt(t, env, 2, "a", "b", "c")
		first := mustEntry(t, env.Ledger, stepID)
		if first.State != migrate.StateApplied || first.Apply == nil || first.Apply.Expected != 3 || first.Apply.Changed != 3 ||
			first.Apply.FinishedAt.IsZero() || first.Verify == nil || first.Verify.Remaining != 0 {
			t.Fatalf("ledger after the first apply = %s, want applied, 3 expected and changed, verify 0", canon(t, first))
		}
		dataAfterFirst := fmt.Sprint(Versions(t, env))

		reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
		if err != nil {
			t.Fatalf("second apply: %v", err)
		}
		if reps[0].Outcome != migrate.OutcomeNoop {
			t.Fatalf("second apply outcome = %s, want %s", reps[0].Outcome, migrate.OutcomeNoop)
		}
		if got := fmt.Sprint(Versions(t, env)); got != dataAfterFirst {
			t.Fatalf("the replay changed the records: %s, want %s", got, dataAfterFirst)
		}
		second := mustEntry(t, env.Ledger, stepID)
		if got := kinds(second); fmt.Sprint(got[len(got)-1:]) != "[apply-noop]" || len(got) != len(first.History)+1 {
			t.Fatalf("history after the replay = %v, want the first apply's %v plus one apply-noop", got, kinds(first))
		}
		// Same state: everything but the appended noop, the revision and the
		// update time is the first apply's.
		norm := second.Clone()
		norm.History = norm.History[:len(norm.History)-1]
		norm.Revision, norm.UpdatedAt = first.Revision, first.UpdatedAt
		if canon(t, norm) != canon(t, first) {
			t.Fatalf("the replay changed the ledger beyond its noop record:\n got %s\nwant %s", canon(t, norm), canon(t, first))
		}
	})

	t.Run("ApplyRefusesAStepWhoseCapabilityIsNotCompiledIn", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		step := &RecordsStep{StepID: stepID, Records: env.Records, Caps: []string{"cap-x"}}
		r := mustRunner(t, env, none, step)
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatalf("census needs no capability: %v", err)
		}
		before := mustEntry(t, env.Ledger, stepID)
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrCapabilityMissing) {
			t.Fatalf("apply without the capability: err = %v, want ErrCapabilityMissing", err)
		}
		allAt(t, env, 1, "a")
		if after := mustEntry(t, env.Ledger, stepID); canon(t, after) != canon(t, before) {
			t.Fatalf("a refused apply changed the ledger entry: %s", canon(t, after))
		}
		capable := mustRunner(t, env, migrate.NewCapabilities("cap-x"), step)
		if _, err := capable.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil {
			t.Fatalf("apply with the capability: %v", err)
		}
		if e := mustEntry(t, env.Ledger, stepID); e.Apply == nil || !slices.Equal(e.Apply.Capabilities, []string{"cap-x"}) {
			t.Fatalf("the apply did not record its capability: %s", canon(t, e))
		}
	})

	t.Run("AFailedApplyStaysApplyingUntilResumed", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b", "c")
		r := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records, FailAfter: 1})
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err == nil {
			t.Fatal("the failing apply reported success")
		}
		e := mustEntry(t, env.Ledger, stepID)
		if e.State != migrate.StateApplying || fmt.Sprint(kinds(e)) != "[census apply-start apply-failed]" {
			t.Fatalf("after a failed apply: state %s history %v, want applying [census apply-start apply-failed]", e.State, kinds(e))
		}
		healed := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records})
		if _, err := healed.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrInterrupted) {
			t.Fatalf("apply over an interrupted apply: err = %v, want ErrInterrupted", err)
		}
		if _, err := healed.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); err != nil {
			t.Fatalf("resume: %v", err)
		}
		allAt(t, env, 2, "a", "b", "c")
		e = mustEntry(t, env.Ledger, stepID)
		if e.State != migrate.StateApplied || e.Apply.Changed != 2 || e.Verify.Remaining != 0 {
			t.Fatalf("after resume = %s, want applied, 2 changed by the resume, verify 0", canon(t, e))
		}
	})

	t.Run("AConcurrentCensusBeatsTheApplyClaim", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b")
		step := &RecordsStep{StepID: stepID, Records: env.Records}
		if _, err := mustRunner(t, env, none, step).Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		// The ledger the applying runner sees lets a second runner record a
		// census between its read and its claim.
		racer := mustRunner(t, env, none, step)
		cut := &cutInLedger{Ledger: env.Ledger, before: func() {
			if _, err := racer.Census(ctx, nil); err != nil {
				t.Errorf("racing census: %v", err)
			}
		}}
		applier := mustRunner(t, Env{Ledger: cut, Handles: env.Handles, Records: env.Records}, none, step)
		if _, err := applier.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("apply claim after a racing census: err = %v, want ErrLedgerConflict", err)
		}
		allAt(t, env, 1, "a", "b")
		if e := mustEntry(t, env.Ledger, stepID); e.State != migrate.StateCensused {
			t.Fatalf("the losing claim left state %s, want censused", e.State)
		}
	})

	// An operator watches a long apply from another process: the apply
	// must still record its completion. watch reports with t.Errorf, so a
	// watcher that writes the ledger also shows what it did to the apply.
	duringApply := func(t *testing.T, watch func(t *testing.T, env Env, step *RecordsStep)) {
		t.Helper()
		env := b.New(t)
		Seed(t, env, "a", "b", "c")
		step := &RecordsStep{StepID: stepID, Records: env.Records}
		if _, err := mustRunner(t, env, none, step).Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		watched := false
		step.Midway = func() {
			watched = true
			watch(t, env, &RecordsStep{StepID: stepID, Records: env.Records})
		}
		reps, err := mustRunner(t, env, none, step).Apply(ctx, nil, migrate.ApplyOptions{})
		if !watched {
			t.Fatal("the apply never reached its midway hook")
		}
		if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 3 {
			t.Fatalf("apply watched midway: reports %+v err %v, want applied, 3 changed", reps, err)
		}
		allAt(t, env, 2, "a", "b", "c")
		if e := mustEntry(t, env.Ledger, stepID); e.State != migrate.StateApplied || fmt.Sprint(kinds(e)) != "[census apply-start apply-done]" {
			t.Fatalf("ledger after the watched apply = %s, want applied with history [census apply-start apply-done]", canon(t, e))
		}
	}

	t.Run("AVerifyDuringAnApplyReportsAndRecordsNothing", func(t *testing.T) {
		duringApply(t, func(t *testing.T, env Env, step *RecordsStep) {
			before := mustEntry(t, env.Ledger, stepID)
			reps, err := mustRunner(t, env, none, step).Verify(ctx, nil)
			if !errors.Is(err, migrate.ErrNotDone) {
				t.Errorf("verify during an apply: err = %v, want ErrNotDone", err)
			}
			if len(reps) != 1 || reps[0].Outcome != migrate.OutcomePending || reps[0].State != migrate.StateApplying || reps[0].Count != 2 {
				t.Errorf("verify during an apply: reports %+v, want pending, applying, 2 remaining", reps)
			}
			if after := mustEntry(t, env.Ledger, stepID); canon(t, after) != canon(t, before) {
				t.Errorf("a verify during an apply wrote the ledger:\n got %s\nwant %s", canon(t, after), canon(t, before))
			}
		})
	})

	t.Run("ACensusDuringAnApplyIsRefusedAndRecordsNothing", func(t *testing.T) {
		duringApply(t, func(t *testing.T, env Env, step *RecordsStep) {
			before := mustEntry(t, env.Ledger, stepID)
			reps, err := mustRunner(t, env, none, step).Census(ctx, nil)
			if !errors.Is(err, migrate.ErrInterrupted) {
				t.Errorf("census during an apply: err = %v, want ErrInterrupted", err)
			}
			if len(reps) != 1 || reps[0].Outcome != migrate.OutcomeFailed || reps[0].State != migrate.StateApplying {
				t.Errorf("census during an apply: reports %+v, want failed on an applying step", reps)
			}
			if after := mustEntry(t, env.Ledger, stepID); canon(t, after) != canon(t, before) {
				t.Errorf("a census during an apply wrote the ledger:\n got %s\nwant %s", canon(t, after), canon(t, before))
			}
		})
	})

	t.Run("VerifyNamesTheStepsNotDone", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b")
		r := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records})
		reps, err := r.Verify(ctx, nil)
		if !errors.Is(err, migrate.ErrNotDone) || reps[0].Count != 2 || reps[0].Outcome != migrate.OutcomePending {
			t.Fatalf("verify before anything: reports %+v err %v, want pending 2 and ErrNotDone", reps, err)
		}
		if _, ok := entry(t, env.Ledger, stepID); ok {
			t.Fatal("verify created a ledger entry for a step never censused")
		}
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil {
			t.Fatal(err)
		}
		reps, err = r.Verify(ctx, nil)
		if err != nil || reps[0].Outcome != migrate.OutcomeVerified || reps[0].Count != 0 {
			t.Fatalf("verify after apply: reports %+v err %v, want verified 0", reps, err)
		}
		if e := mustEntry(t, env.Ledger, stepID); e.Verify == nil || e.Verify.Remaining != 0 || kinds(e)[len(e.History)-1] != migrate.EventVerify {
			t.Fatalf("verify was not recorded: %s", canon(t, e))
		}
	})

	t.Run("NewRecordsAfterAnApplyNeedANewCensus", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		r := mustRunner(t, env, none, &RecordsStep{StepID: stepID, Records: env.Records})
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil {
			t.Fatal(err)
		}
		if reps, err := r.Census(ctx, nil); err != nil || mustEntry(t, env.Ledger, stepID).State != migrate.StateApplied || reps[0].Count != 0 {
			t.Fatalf("census of an applied step with nothing left: %+v %v, want it applied and counting 0", reps, err)
		}
		Seed(t, env, "b")
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrDrift) {
			t.Fatalf("apply on an applied step with a new record: err = %v, want ErrDrift", err)
		}
		allAt(t, env, 1, "b")
		if _, err := r.Census(ctx, nil); err != nil {
			t.Fatal(err)
		}
		e := mustEntry(t, env.Ledger, stepID)
		if e.State != migrate.StateCensused {
			t.Fatalf("census finding records again left state %s, want censused", e.State)
		}
		// The store was migrated: the census keeps the finished apply, and
		// the floor of a binary that does not know the step still refuses.
		if e.Apply == nil || e.Apply.FinishedAt.IsZero() {
			t.Fatalf("the census dropped the finished apply record: %s", canon(t, e))
		}
		older, err := migrate.NewRegistry()
		if err != nil {
			t.Fatal(err)
		}
		if vs, err := migrate.CheckFloor(ctx, env.Ledger, older, none); err != nil || len(vs) != 1 || vs[0].StepID != stepID {
			t.Fatalf("after a census of the applied step, the floor of a binary that does not know it returned %v, %v; want %s refused", vs, err, stepID)
		}
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil {
			t.Fatalf("apply after the new census: %v", err)
		}
		allAt(t, env, 2, "a", "b")
	})
}

// cutInLedger runs before once, just before the first Swap that claims an
// apply: the window between the runner's read and its compare-and-swap.
type cutInLedger struct {
	migrate.Ledger
	before func()
	done   bool
}

func (c *cutInLedger) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if !c.done && next.State == migrate.StateApplying {
		c.done = true
		c.before()
	}
	return c.Ledger.Swap(ctx, prev, next)
}
