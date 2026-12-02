package runner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
)

// probeStore wraps the rig's store: hooks on LoadRun and WriteInteraction.
type probeStore struct {
	store.RunStore
	afterLoad  func(ctx context.Context, r *store.Run)
	onWriteInt func() error
	mu         sync.Mutex
}

func (s *probeStore) Unwrap() store.RunStore { return s.RunStore }

func (s *probeStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	r, err := s.RunStore.LoadRun(ctx, id)
	if err == nil {
		s.mu.Lock()
		f := s.afterLoad
		s.mu.Unlock()
		if f != nil {
			f(ctx, r)
		}
	}
	return r, err
}

func (s *probeStore) WriteInteraction(ctx context.Context, i *store.Interaction) error {
	s.mu.Lock()
	f := s.onWriteInt
	s.mu.Unlock()
	if f != nil {
		if err := f(); err != nil {
			return err
		}
	}
	return s.RunStore.WriteInteraction(ctx, i)
}

func newProbeRig(t *testing.T, runID, window string) (*warmRig, *probeStore) {
	t.Helper()
	t.Setenv("ITERION_MODE", "local")
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ps := &probeStore{RunStore: windowStore{RunStore: base, window: window}}
	fake := newFakeWarmTransport()
	prev := warmPollInterval
	warmPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { warmPollInterval = prev })
	work := t.TempDir()
	rig := &warmRig{
		t:    t,
		r:    &Runner{cfg: Config{Store: ps, Logger: iterlog.Nop(), RunnerID: "runner-a"}, warmTransport: fake},
		st:   ps,
		fake: fake,
		msg:  &queue.RunMessage{RunID: runID},
	}
	rig.engine = func(opts ...runtime.EngineOption) *runtime.Engine {
		b := []runtime.EngineOption{runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work), runtime.WithSandboxOverride("none")}
		return runtime.New(gateWorkflow(), ps, nopExecutor{}, append(b, opts...)...)
	}
	return rig, ps
}

// P1: the hold as Mongo hands it back (BSON DateTime = ms; the conformance
// suites truncate their own `since` to ms and never see it).
func TestWarmHoldReview_MillisecondStoreKeepsTheHold(t *testing.T) {
	g, ps := newProbeRig(t, "run-probe-ms", "15m")
	ps.afterLoad = func(_ context.Context, r *store.Run) {
		if r.WarmHold != nil {
			r.WarmHold.Since = r.WarmHold.Since.Truncate(time.Millisecond)
			r.WarmHold.Until = r.WarmHold.Until.Truncate(time.Millisecond)
		}
	}
	warmPollInterval = 200 * time.Millisecond
	done := g.start(context.Background())
	probeAwaitHeld(t, g)
	time.Sleep(time.Second) // five polls
	early := g.released()
	if len(early) == 0 {
		if _, err := g.fake.send(t, g.msg.RunID, queue.WarmCommand{Kind: queue.WarmPark}); err != nil {
			t.Logf("park: %v", err)
		}
	}
	err := g.wait(done)
	t.Logf("released within 1s of a 15m hold (no answer, no park): %v; delivery %v", early, err)
	if len(early) == 1 && early[0] == warmSuperseded {
		t.Errorf("PROBE: a 15m hold was parked as superseded at the first poll on a ms-precision store")
	}
}

// P2: a cold resume flips the run to queued AFTER the continuation's read
// (inPlaceRefusal passed) and BEFORE its claim.
func TestWarmHoldReview_ColdFlipBetweenTheContinuationsReadAndItsClaim(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		name := "no-capacity-guard"
		if guarded {
			name = "capacity-guard"
		}
		t.Run(name, func(t *testing.T) {
			g, ps := newProbeRig(t, "run-probe-flip-"+name, "15m")
			bg := context.Background()
			ctx := bg
			if guarded {
				ledger := store.AsCredSlotStore(g.st)
				adm, err := ledger.ReserveCredSlot(bg, "fp-1", g.msg.RunID, 1)
				if err != nil || !adm.Granted {
					t.Fatalf("admission: %+v %v", adm, err)
				}
				g.msg.Capacity = &queue.CapacityAdmission{Holds: []store.CapacityHold{{Subject: "fp-1", Token: adm.At}}}
				ctx = withCapacityGuard(bg, g.r.newCapacityGuard(g.msg, 1, iterlog.Nop()))
			}
			warmPollInterval = time.Hour // no hold poll: the next read after arming is the continuation's
			done := g.start(ctx)
			probeAwaitHeld(t, g)
			paused := g.run()
			var armed atomic.Bool
			var coldClaimed atomic.Bool
			var flipErr atomic.Value
			ps.mu.Lock()
			ps.afterLoad = func(_ context.Context, r *store.Run) {
				if !armed.Load() || r.Status != store.RunStatusPausedWaitingHuman {
					return
				}
				armed.Store(false)
				// The second answer's cold path (no holder any more) lands here.
				_, claimed, err := store.AsRevisionQueuedFlipper(ps.RunStore).FlipRevisionToQueued(context.Background(), r.ID, store.RunStatusPausedWaitingHuman, time.Now(), r.CASVersion)
				coldClaimed.Store(claimed)
				if err != nil {
					flipErr.Store(err)
				}
			}
			ps.mu.Unlock()
			armed.Store(true)
			reply, err := g.answer(paused.CASVersion)
			derr := g.wait(done)
			final := g.run()
			t.Logf("warm reply=%+v err=%v | cold flip claimed=%v err=%v | delivery=%v | final status=%s attempts=%d (paused had %d) | released=%v",
				reply, err, coldClaimed.Load(), flipErr.Load(), derr, final.Status, len(final.Attempts), len(paused.Attempts), g.released())
			if coldClaimed.Load() && reply.Outcome == queue.WarmContinued {
				t.Errorf("PROBE: BOTH won — the cold resume claimed the run (queued, a delivery published with its answer) AND the warm continuation claimed it from queued and continued")
			}
		})
	}
}

// P3: the continuation claims (reply continued), then fails before it adopts
// the held sandbox (here: the answers' write fails, after a claim-first claim).
func TestWarmHoldReview_ClaimedContinuationFailingBeforeAdoption(t *testing.T) {
	g, ps := newProbeRig(t, "run-probe-claimed-fail", "15m")
	bg := context.Background()
	ledger := store.AsCredSlotStore(g.st)
	adm, err := ledger.ReserveCredSlot(bg, "fp-1", g.msg.RunID, 1)
	if err != nil || !adm.Granted {
		t.Fatalf("admission: %+v %v", adm, err)
	}
	g.msg.Capacity = &queue.CapacityAdmission{Holds: []store.CapacityHold{{Subject: "fp-1", Token: adm.At}}}
	ctx := withCapacityGuard(bg, g.r.newCapacityGuard(g.msg, 1, iterlog.Nop()))
	done := g.start(ctx)
	probeAwaitHeld(t, g)
	paused := g.run()
	ps.mu.Lock()
	ps.onWriteInt = func() error { return errors.New("probe: store blip on the answers' write") }
	ps.mu.Unlock()
	reply, rerr := g.answer(paused.CASVersion)
	derr := g.wait(done)
	final := g.run()
	t.Logf("reply=%+v err=%v | delivery=%v (ErrRunPaused=%v) | final status=%s hold=%+v | released=%v", reply, rerr, derr, errors.Is(derr, runtime.ErrRunPaused), final.Status, final.WarmHold, g.released())
	if reply.Outcome == queue.WarmContinued && errors.Is(derr, runtime.ErrRunPaused) && final.Status == store.RunStatusRunning {
		t.Errorf("PROBE: server told continued, the answer was never recorded, the run is left running with no engine, and the delivery reports a PAUSE (acked, sealed secrets deleted)")
	}
	if reply.Outcome == queue.WarmContinued {
		t.Errorf("continued was said for an answer whose record failed")
	}
	if errors.Is(derr, runtime.ErrRunPaused) {
		t.Errorf("a claimed continuation's failure ended the delivery as a pause: %v", derr)
	}
	if got := g.released(); len(got) != 1 || got[0] != warmContinued {
		t.Errorf("released %v, want the one continued release of the claim", got)
	}
}

// P3b: the same without any capacity guard (claim-first is the store's
// correction protocol alone).
func TestWarmHoldReview_ClaimedContinuationFailingBeforeAdoptionNoGuard(t *testing.T) {
	g, ps := newProbeRig(t, "run-probe-claimed-fail-ng", "15m")
	done := g.start(context.Background())
	probeAwaitHeld(t, g)
	paused := g.run()
	ps.mu.Lock()
	ps.onWriteInt = func() error { return errors.New("probe: store blip on the answers' write") }
	ps.mu.Unlock()
	reply, rerr := g.answer(paused.CASVersion)
	derr := g.wait(done)
	final := g.run()
	t.Logf("reply=%+v err=%v | delivery=%v (ErrRunPaused=%v) | final status=%s cp.interaction=%q | released=%v", reply, rerr, derr, errors.Is(derr, runtime.ErrRunPaused), final.Status, func() string {
		if final.Checkpoint == nil {
			return "<nil cp>"
		}
		return final.Checkpoint.InteractionID
	}(), g.released())
	if reply.Outcome == queue.WarmContinued && errors.Is(derr, runtime.ErrRunPaused) && final.Status == store.RunStatusRunning {
		t.Errorf("PROBE: server told continued, the answer was never recorded, the run is left running with no engine, and the delivery reports a PAUSE")
	}
}

// P2b: the cold resume's flip lands after the continuation's admission
// write, while it records the answers (writes-first path), before its claim.
func TestWarmHoldReview_ColdFlipWhileTheContinuationRecordsItsAnswers(t *testing.T) {
	g, ps := newProbeRig(t, "run-probe-flip-late", "15m")
	warmPollInterval = time.Hour
	done := g.start(context.Background())
	probeAwaitHeld(t, g)
	paused := g.run()
	var coldClaimed atomic.Bool
	var flipErr atomic.Value
	var once sync.Once
	ps.mu.Lock()
	ps.onWriteInt = func() error {
		once.Do(func() {
			cur, err := ps.RunStore.LoadRun(context.Background(), g.msg.RunID)
			if err != nil {
				flipErr.Store(err)
				return
			}
			_, claimed, err := store.AsRevisionQueuedFlipper(ps.RunStore).FlipRevisionToQueued(context.Background(), cur.ID, store.RunStatusPausedWaitingHuman, time.Now(), cur.CASVersion)
			coldClaimed.Store(claimed)
			if err != nil {
				flipErr.Store(err)
			}
		})
		return nil
	}
	ps.mu.Unlock()
	reply, err := g.answer(paused.CASVersion)
	derr := g.wait(done)
	final := g.run()
	t.Logf("warm reply=%+v err=%v | cold flip claimed=%v err=%v | delivery=%v | final status=%s queued_at=%v | released=%v",
		reply, err, coldClaimed.Load(), flipErr.Load(), derr, final.Status, final.QueuedAt, g.released())
	if coldClaimed.Load() && reply.Outcome == queue.WarmContinued {
		t.Errorf("PROBE: BOTH won — the cold resume flipped the run to queued (its delivery published), and the warm continuation then claimed it from queued and ran it")
	}
}

// P9: an answer, a park and the drain land together. Invariants: one
// release; a "continued" reply means the run ran in this delivery; a
// "parked" reply means the delivery ended paused; nothing hangs.
func TestWarmHoldReview_AnswerParkDrainRace(t *testing.T) {
	g, _ := newProbeRig(t, "run-probe-race", "15m")
	done := g.start(context.Background())
	probeAwaitHeld(t, g)
	paused := g.run()
	type res struct {
		r   queue.WarmReply
		err error
	}
	var wg sync.WaitGroup
	ans, park := make(chan res, 1), make(chan res, 1)
	send := func(cmd queue.WarmCommand) (queue.WarmReply, error) {
		g.fake.mu.Lock()
		h := g.fake.subs[g.msg.RunID]
		g.fake.mu.Unlock()
		if h == nil {
			return queue.WarmReply{}, errNoHolder
		}
		got := make(chan queue.WarmReply, 1)
		h(cmd, func(r queue.WarmReply) { got <- r })
		select {
		case r := <-got:
			return r, nil
		case <-time.After(5 * time.Second):
			return queue.WarmReply{}, errors.New("timeout: no reply")
		}
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		r, e := send(queue.WarmCommand{Kind: queue.WarmAnswer, Answers: map[string]any{"ok": true}, ExpectedCASVersion: paused.CASVersion})
		ans <- res{r, e}
	}()
	go func() {
		defer wg.Done()
		r, e := send(queue.WarmCommand{Kind: queue.WarmPark, Reason: warmEvicted})
		park <- res{r, e}
	}()
	go func() { defer wg.Done(); _ = g.r.Shutdown(context.Background()) }()
	wg.Wait()
	derr := g.wait(done)
	a, p := <-ans, <-park
	final := g.run()
	rel := g.released()
	t.Logf("answer=%+v/%v park=%+v/%v delivery=%v final=%s released=%v", a.r, a.err, p.r, p.err, derr, final.Status, rel)
	if len(rel) != 1 {
		t.Errorf("PROBE: %d releases %v, want 1", len(rel), rel)
	}
	if a.err != nil && a.err.Error() == "timeout: no reply" || p.err != nil && p.err.Error() == "timeout: no reply" {
		t.Errorf("PROBE: a request was never replied")
	}
	if a.r.Outcome == queue.WarmContinued && final.Status != store.RunStatusFinished {
		t.Errorf("PROBE: continued but the run is %s", final.Status)
	}
	if a.r.Outcome != queue.WarmContinued && final.Status != store.RunStatusPausedWaitingHuman {
		t.Errorf("PROBE: not continued but the run is %s", final.Status)
	}
}

// P4: an operator cancel (cause ErrRunCancelled) lands after the holder
// took the answer, before the continuation's claim.
func TestWarmHoldReview_CancelBetweenAnswerAndClaim(t *testing.T) {
	g, ps := newProbeRig(t, "run-probe-cancel-mid", "15m")
	warmPollInterval = time.Hour
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	done := g.start(ctx)
	probeAwaitHeld(t, g)
	paused := g.run()
	var once sync.Once
	ps.mu.Lock()
	ps.afterLoad = func(_ context.Context, r *store.Run) {
		once.Do(func() {
			// The server's cancel: the document flipped, then the NATS cancel.
			_ = ps.RunStore.UpdateRunStatus(context.Background(), r.ID, store.RunStatusCancelled, "cancelled by operator")
			cancel(runtime.ErrRunCancelled)
		})
	}
	ps.mu.Unlock()
	reply, err := g.answer(paused.CASVersion)
	derr := g.wait(done)
	t.Logf("reply=%+v err=%v | delivery=%v (ErrRunCancelled=%v ErrRunPaused=%v) | final=%s | released=%v", reply, err, derr, errors.Is(derr, runtime.ErrRunCancelled), errors.Is(derr, runtime.ErrRunPaused), g.run().Status, g.released())
	if errors.Is(derr, runtime.ErrRunPaused) {
		t.Errorf("PROBE: an operator cancel during the continuation's start ends the delivery as a PAUSE (released as refused), not cancelled")
	}
}

// probeAwaitHeld: subscribed AND the hold recorded (what the server reads
// before it sends an answer).
func probeAwaitHeld(t *testing.T, g *warmRig) {
	t.Helper()
	g.fake.awaitHeld(t, g.msg.RunID)
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, err := g.st.LoadRun(context.Background(), g.msg.RunID)
		if err == nil && r.WarmHoldLive(time.Now()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no live hold (err %v)", err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// P5: the run is deleted while held. The poll's read fails (not found) and
// is swallowed: the sandbox and the runner stay held until the window ends.
func TestWarmHoldReview_DeletedRunStaysHeld(t *testing.T) {
	g, ps := newProbeRig(t, "run-probe-deleted", "15m")
	done := g.start(context.Background())
	probeAwaitHeld(t, g)
	if err := ps.RunStore.DeleteRun(context.Background(), g.msg.RunID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := ps.RunStore.LoadRun(context.Background(), g.msg.RunID); err == nil {
		t.Fatal("still readable after delete")
	}
	select {
	case err := <-done:
		t.Logf("delivery ended: %v", err)
	case <-time.After(time.Second):
		t.Errorf("PROBE: 50 polls after its run was deleted, the hold still keeps the sandbox and the runner (until its 15m window)")
		g.r.Shutdown(context.Background())
		<-done
	}
}
