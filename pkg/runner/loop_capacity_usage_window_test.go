package runner

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/retrypolicy"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
)

// retrySurfaceStore gives the fixture's store a durable retry surface, as
// the cloud store has one. The park hook only asks whether there is one and
// reads the run: a call to any method of the surface is a surprise.
type retrySurfaceStore struct{ store.RunStore }

func (s *retrySurfaceStore) Unwrap() store.RunStore { return s.RunStore }

func (s *retrySurfaceStore) unexpected(what string) {
	panic("retrySurfaceStore: the park hook reads the policy only, the usage-window road was not expected to call " + what)
}

func (s *retrySurfaceStore) ScheduleRunRetry(context.Context, string, time.Time, time.Time, string, string, int) (bool, int, error) {
	s.unexpected("ScheduleRunRetry")
	return false, 0, nil
}

func (s *retrySurfaceStore) DelayRunRetry(context.Context, string, time.Time, time.Time, string, string) (bool, error) {
	s.unexpected("DelayRunRetry")
	return false, nil
}

func (s *retrySurfaceStore) PullRunRetry(context.Context, string, time.Time, time.Time) (bool, error) {
	s.unexpected("PullRunRetry")
	return false, nil
}

func (s *retrySurfaceStore) ReleaseRunRetry(context.Context, string, time.Time, time.Time, string) (bool, error) {
	s.unexpected("ReleaseRunRetry")
	return false, nil
}

func (s *retrySurfaceStore) RearmProbedRunRetry(context.Context, string, time.Time, time.Time) (bool, error) {
	s.unexpected("RearmProbedRunRetry")
	return false, nil
}

func (s *retrySurfaceStore) ClaimRunRetry(context.Context, string, time.Time) (bool, error) {
	s.unexpected("ClaimRunRetry")
	return false, nil
}

func (s *retrySurfaceStore) ClearRunRetry(context.Context, string) error {
	s.unexpected("ClearRunRetry")
	return nil
}

func (s *retrySurfaceStore) AbandonRunRetry(context.Context, string, string, time.Time) (bool, error) {
	s.unexpected("AbandonRunRetry")
	return false, nil
}

func (s *retrySurfaceStore) AnswerRunProbe(context.Context, string, time.Time) (bool, error) {
	s.unexpected("AnswerRunProbe")
	return false, nil
}

// A provider usage-window park is acked on the spot only when the
// usage-window road will take it (#3922). The road takes it with a durable
// retry surface and the run's policy on: it arms the retry and acks the
// delivery, so the hook holds nothing. With `usage_window: off`, or with no
// retry surface, the road hands the park back; the delivery is re-offered,
// and the hook holds the run's places for that redelivery, as for any park
// the queue takes back. The hook used to read the code alone: a re-offered
// usage park held no place, and a newcomer on the capped key took it. Red
// when the hook holds a park the road takes, or holds nothing for a park it
// hands back.
func TestCapacityParkHook_HoldsAUsageWindowParkTheUsageRoadDoesNotTake(t *testing.T) {
	cases := []struct {
		name         string
		policy       *store.RunRetryPolicy
		retrySurface bool
		held         bool
	}{
		{"the road takes it: a retry surface and the policy on", nil, true, false},
		{"usage_window: off", &store.RunRetryPolicy{UsageWindow: retrypolicy.UsageWindowOff, MaxAttempts: 3}, true, true},
		{"no durable retry surface", nil, false, true},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runID := fmt.Sprintf("usage-%d", i)
			// The fixture's own run is the seed of the store; its place is
			// released so the engine's run takes capFP's only place.
			f := newGuardFixture(t, runID+"-seed", store.FailureInterrupted, "")
			if err := store.ReleaseReassertedHolds(idCtx(), store.AsCredSlotStore(f.fs), runID+"-seed",
				[]store.ReassertedHold{{CapacityHold: store.CapacityHold{Subject: capFP, Token: f.token}, At: f.token}}); err != nil {
				t.Fatalf("release the seed's place: %v", err)
			}
			if c.retrySurface {
				f.r.cfg.Store = &retrySurfaceStore{RunStore: f.park}
			}
			msg := *f.msg
			msg.RunID = runID
			g := f.r.newCapacityGuard(&msg, 2, iterlog.Nop())
			fired := 0
			hook := func(ctx context.Context, code store.FailureCode, returned error) {
				fired++
				if c.policy != nil {
					run, err := f.fs.LoadRun(idCtx(), runID)
					if err != nil {
						t.Fatalf("load %s for its policy: %v", runID, err)
					}
					run.RetryPolicy = c.policy
					if err := f.fs.SaveRun(idCtx(), run); err != nil {
						t.Fatalf("save %s's policy: %v", runID, err)
					}
				}
				// The run holds the key's only place, as its admission left it.
				if err := f.fs.SetRunCredStamp(idCtx(), runID, store.RunCredStamp{Fingerprints: []string{capFP}}); err != nil {
					t.Fatalf("stamp: %v", err)
				}
				if adm, err := store.AsCredSlotStore(f.fs).ReserveCredSlot(idCtx(), capFP, runID, 1); err != nil || !adm.Granted {
					t.Fatalf("admission of %s: %+v %v", runID, adm, err)
				}
				g.onResumablePark(ctx, code, returned)
			}
			reset := time.Now().UTC().Add(40 * time.Minute).Truncate(time.Second)
			exec := nodeFailExecutor{"second": &delegate.ErrRateLimited{
				Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow, ResetAt: reset, Detail: "the five-hour window is spent",
			}}
			runErr := runtime.New(twoNodeWorkflow(), f.fs, exec, runtime.WithOnResumablePark(hook)).Run(idCtx(), runID, nil)
			if fired != 1 {
				t.Fatalf("the park hook fired %d time(s) (run error %v), want the engine's one park", fired, runErr)
			}
			run, err := f.fs.LoadRun(idCtx(), runID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureUsageLimitBlocked {
				t.Fatalf("run = %s / %s, want a usage-window park", run.Status, run.FailureCode)
			}
			held := run.InCapacityTransit(time.Now())
			if held != c.held {
				t.Fatalf("hold %v, want %v: the usage-window road %s the park", held, c.held, map[bool]string{true: "takes", false: "hands back"}[!c.held])
			}
			if c.held {
				// The road hands the park back: the delivery's classifier is
				// what decides, and the hook must read it the same way.
				if reoffered := isNakAction(classifyExecResult(runErr, runID).action); !reoffered {
					t.Fatalf("the classifier acks a usage-window park the road hands back (%v): the run would be dropped, not re-offered", runErr)
				}
			}
			newcomer := runID + "-newcomer"
			credSlotRunFS(t, f.fs, newcomer)
			adm, err := store.AsCredSlotStore(f.fs).ReserveCredSlot(idCtx(), capFP, newcomer, 1)
			if err != nil || adm.Granted == held {
				t.Fatalf("a newcomer during the delivery's teardown: %+v %v, want granted %v", adm, err, !held)
			}
			g.endUnlessRedelivered(false)
		})
	}
}

// The park of a run whose policy the hook cannot read is held: an unreadable
// run is no proof that the road will take it.
func TestCapacityParkHook_HoldsAUsageWindowParkWhosePolicyItCannotRead(t *testing.T) {
	f := newGuardFixture(t, "usage-unreadable-seed", store.FailureInterrupted, "")
	msg := *f.msg
	msg.RunID = "usage-ghost"
	g := f.r.newCapacityGuard(&msg, 2, iterlog.Nop())
	// A retry surface is there; the run it would read is not.
	f.r.cfg.Store = &retrySurfaceStore{RunStore: f.park}
	reset := time.Now().UTC().Add(time.Hour)
	returned := &delegate.ErrRateLimited{Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow, ResetAt: reset}
	if g.usageWindowRoadTakes(idCtx(), store.FailureUsageLimitBlocked, returned) {
		t.Fatal("the road is said to take the park of a run nobody can read")
	}
	// With the run present and the policy on, it takes it.
	if _, err := f.fs.CreateRun(idCtx(), "usage-ghost", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if !g.usageWindowRoadTakes(idCtx(), store.FailureUsageLimitBlocked, returned) {
		t.Fatal("the road is said to hand back a usage-window park it arms a retry for")
	}
	// A bare code is read as the usage window it names.
	if !g.usageWindowRoadTakes(idCtx(), store.FailureUsageLimitBlocked, nil) {
		t.Fatal("a bare USAGE_LIMIT_BLOCKED code is not read as a usage window")
	}
	// Another park's code is no usage window to the road.
	if g.usageWindowRoadTakes(idCtx(), store.FailureInterrupted, &runtime.RuntimeError{Code: store.FailureInterrupted}) {
		t.Fatal("the usage-window road is said to take an interruption")
	}
}
