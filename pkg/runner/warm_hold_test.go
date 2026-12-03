package runner

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
)

// fakeWarmTransport is the warm subject in memory: one subscriber per run,
// and a request with no subscriber answers "no holder" at once, like NATS.
type fakeWarmTransport struct {
	mu   sync.Mutex
	subs map[string]func(queue.WarmCommand, func(queue.WarmReply))
	up   chan string
}

func newFakeWarmTransport() *fakeWarmTransport {
	return &fakeWarmTransport{subs: map[string]func(queue.WarmCommand, func(queue.WarmReply)){}, up: make(chan string, 16)}
}

func (f *fakeWarmTransport) SubscribeWarm(_ context.Context, runID string, _ store.LeaseIdentity, handler func(queue.WarmCommand, func(queue.WarmReply))) (func(), error) {
	f.mu.Lock()
	f.subs[runID] = handler
	f.mu.Unlock()
	f.up <- runID
	return func() {
		f.mu.Lock()
		delete(f.subs, runID)
		f.mu.Unlock()
	}, nil
}

var errNoHolder = errors.New("no warm holder")

// send is the server's request: the holder's reply, or errNoHolder.
func (f *fakeWarmTransport) send(t *testing.T, runID string, cmd queue.WarmCommand) (queue.WarmReply, error) {
	t.Helper()
	f.mu.Lock()
	h := f.subs[runID]
	f.mu.Unlock()
	if h == nil {
		return queue.WarmReply{}, errNoHolder
	}
	got := make(chan queue.WarmReply, 1)
	h(cmd, func(r queue.WarmReply) { got <- r })
	select {
	case r := <-got:
		return r, nil
	case <-time.After(10 * time.Second):
		t.Fatal("the holder never replied")
		return queue.WarmReply{}, nil
	}
}

func (f *fakeWarmTransport) awaitHeld(t *testing.T, runID string) {
	t.Helper()
	select {
	case id := <-f.up:
		if id != runID {
			t.Fatalf("held %s, want %s", id, runID)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("run %s was never held warm", runID)
	}
}

// windowStore stamps every run it reads with a warm window, as the publisher
// stamps a launch.
type windowStore struct {
	store.RunStore
	window string
}

func (s windowStore) Unwrap() store.RunStore { return s.RunStore }

func (s windowStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	r, err := s.RunStore.LoadRun(ctx, id)
	if err == nil && r.RunPolicy == nil {
		r.RunPolicy = &store.RunPolicySnapshot{HumanPauseWarm: s.window}
	}
	return r, err
}

type nopExecutor struct{}

func (nopExecutor) Execute(context.Context, ir.Node, map[string]any) (map[string]any, error) {
	return map[string]any{}, nil
}

func gateWorkflow() *ir.Workflow {
	return &ir.Workflow{
		Name:  "warm_gate",
		Entry: "gate",
		Nodes: map[string]ir.Node{
			"gate": &ir.HumanNode{BaseNode: ir.BaseNode{ID: "gate"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "gate", To: "done"}},
	}
}

type warmRig struct {
	t      *testing.T
	r      *Runner
	st     store.RunStore
	fake   *fakeWarmTransport
	msg    *queue.RunMessage
	engine func(...runtime.EngineOption) *runtime.Engine
}

func newWarmRig(t *testing.T, runID, window string) *warmRig {
	t.Helper()
	t.Setenv("ITERION_MODE", "local")
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := windowStore{RunStore: base, window: window}
	fake := newFakeWarmTransport()
	prev := warmPollInterval
	warmPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { warmPollInterval = prev })
	work := t.TempDir()
	rig := &warmRig{
		t:    t,
		r:    &Runner{cfg: Config{Store: st, Logger: iterlog.Nop(), RunnerID: "runner-a"}, warmTransport: fake},
		st:   st,
		fake: fake,
		msg:  &queue.RunMessage{RunID: runID},
	}
	rig.engine = func(opts ...runtime.EngineOption) *runtime.Engine {
		base := []runtime.EngineOption{runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work), runtime.WithSandboxOverride("none")}
		return runtime.New(gateWorkflow(), st, nopExecutor{}, append(base, opts...)...)
	}
	return rig
}

// start runs the delivery up to its pause and hands it to continueWarm in
// the background; the result arrives on the returned channel.
func (g *warmRig) start(ctx context.Context) <-chan error {
	g.t.Helper()
	warm := g.r.newWarmHold(ctx, g.msg)
	first := g.engine(runtime.WithWarmHolder(warm))
	runErr := first.Run(ctx, g.msg.RunID, nil)
	done := make(chan error, 1)
	go func() {
		_, err := g.r.continueWarm(ctx, g.msg, warm, first, runErr, func(opts ...runtime.EngineOption) *runtime.Engine {
			return g.engine(append([]runtime.EngineOption{runtime.WithWarmHolder(warm)}, opts...)...)
		})
		done <- err
	}()
	return done
}

// awaitHeld waits until the runner both answers the run's warm subject and
// has recorded its hold: what the server reads before it sends an answer.
func (g *warmRig) awaitHeld() {
	g.t.Helper()
	g.fake.awaitHeld(g.t, g.msg.RunID)
	awaitHoldLive(g.t, g.st, g.msg.RunID)
}

func awaitHoldLive(t *testing.T, st store.RunStore, runID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, err := st.LoadRun(context.Background(), runID)
		if err == nil && r.WarmHoldLive(time.Now()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s: no live hold recorded (err %v)", runID, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (g *warmRig) wait(done <-chan error) error {
	g.t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		g.t.Fatal("the delivery never ended")
		return nil
	}
}

func (g *warmRig) run() *store.Run {
	g.t.Helper()
	r, err := g.st.LoadRun(context.Background(), g.msg.RunID)
	if err != nil {
		g.t.Fatal(err)
	}
	return r
}

func (g *warmRig) released() []string {
	g.t.Helper()
	evs, err := g.st.LoadEvents(context.Background(), g.msg.RunID)
	if err != nil {
		g.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.Type == store.EventRunWarmReleased {
			out = append(out, ev.Data["outcome"].(string))
		}
	}
	return out
}

func (g *warmRig) answer(cas int64) (queue.WarmReply, error) {
	return g.fake.send(g.t, g.msg.RunID, queue.WarmCommand{Kind: queue.WarmAnswer, Answers: map[string]any{"ok": true}, ExpectedCASVersion: cas, ReceiptID: "receipt-1"})
}

// In the window, the answer continues the run in place: the holder replies
// continued once the run is claimed, the run finishes in this delivery with
// the attempt it paused with, and the hold says so.
func TestWarmHold_anAnswerInTheWindowContinuesInPlace(t *testing.T) {
	g := newWarmRig(t, "run-warm-answer", "15m")
	done := g.start(context.Background())
	g.awaitHeld()
	paused := g.run()
	if !paused.WarmHoldLive(time.Now()) || paused.WarmHold.RunnerID != "runner-a" || paused.WarmHold.NodeID != "gate" {
		t.Fatalf("hold %+v, want this runner's, live, at gate", paused.WarmHold)
	}
	// The hold names the run_paused event that opened its pause: what binds
	// an answer to it server side.
	evs, err := g.st.LoadEvents(context.Background(), g.msg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var pauseSeq int64
	for _, ev := range evs {
		if ev.Type == store.EventRunPaused {
			pauseSeq = ev.Seq
		}
	}
	if pauseSeq == 0 || paused.WarmHold.PauseSeq != pauseSeq {
		t.Fatalf("hold pause_seq %d, want the run_paused seq %d", paused.WarmHold.PauseSeq, pauseSeq)
	}
	reply, err := g.answer(paused.CASVersion)
	if err != nil || reply.Outcome != queue.WarmContinued {
		t.Fatalf("answer: %+v, %v — want continued", reply, err)
	}
	if err := g.wait(done); err != nil {
		t.Fatalf("delivery: %v, want the run finished in place", err)
	}
	r := g.run()
	if r.Status != store.RunStatusFinished || len(r.Attempts) != len(paused.Attempts) || r.WarmHold != nil {
		t.Fatalf("run %s, %d attempt(s), hold %+v — want finished with its %d attempt(s), no hold", r.Status, len(r.Attempts), r.WarmHold, len(paused.Attempts))
	}
	if got := g.released(); len(got) != 1 || got[0] != warmContinued {
		t.Fatalf("released %v, want [continued]", got)
	}
	// The hold ends at the claim: its release precedes the continuation's
	// own events, and its held_ms covers the wait alone.
	evs, err = g.st.LoadEvents(context.Background(), g.msg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	released, resumed := int64(-1), int64(-1)
	for _, ev := range evs {
		switch ev.Type {
		case store.EventRunWarmReleased:
			released = ev.Seq
		case store.EventRunResumed:
			resumed = ev.Seq
		}
	}
	if released < 0 || resumed < 0 || released > resumed {
		t.Fatalf("run_warm_released at seq %d, the continuation's run_resumed at %d: the release must come at the claim, before the continuation's own events", released, resumed)
	}
}

// Past the window the run is parked exactly as a pause was: the delivery
// ends paused, the hold is gone, and the answer then resumes it cold — a new
// attempt.
func TestWarmHold_theWindowsEndParksAndTheAnswerResumesCold(t *testing.T) {
	g := newWarmRig(t, "run-warm-expire", "50ms")
	done := g.start(context.Background())
	g.awaitHeld()
	if err := g.wait(done); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("delivery: %v, want ErrRunPaused", err)
	}
	r := g.run()
	if r.Status != store.RunStatusPausedWaitingHuman || r.WarmHold != nil {
		t.Fatalf("run %s hold %+v, want paused without a hold", r.Status, r.WarmHold)
	}
	if got := g.released(); len(got) != 1 || got[0] != warmExpired {
		t.Fatalf("released %v, want [expired]", got)
	}
	if _, err := g.answer(r.CASVersion); !errors.Is(err, errNoHolder) {
		t.Fatalf("an answer after the park reached a holder: %v", err)
	}
	if err := g.engine().Resume(context.Background(), g.msg.RunID, map[string]any{"ok": true}); err != nil {
		t.Fatalf("cold resume: %v", err)
	}
	if done := g.run(); done.Status != store.RunStatusFinished || len(done.Attempts) != len(r.Attempts)+1 {
		t.Fatalf("cold resume: %s with %d attempt(s), want finished with one more than %d", done.Status, len(done.Attempts), len(r.Attempts))
	}
}

// A window of 0 is the behaviour before ADR-183: nothing is held, the
// delivery ends on the pause at once.
func TestWarmHold_aZeroWindowParksAtOnce(t *testing.T) {
	g := newWarmRig(t, "run-warm-zero", "0s")
	if err := g.wait(g.start(context.Background())); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("delivery: %v, want ErrRunPaused", err)
	}
	if got := g.released(); len(got) != 0 {
		t.Fatalf("a zero window held the run: %v", got)
	}
	if r := g.run(); r.WarmHold != nil {
		t.Fatalf("a zero window recorded a hold: %+v", r.WarmHold)
	}
}

// A park request (a launch waiting for capacity) and the runner's drain both
// park at once.
func TestWarmHold_anEvictionAndADrainPark(t *testing.T) {
	t.Run("evicted", func(t *testing.T) {
		g := newWarmRig(t, "run-warm-evicted", "15m")
		done := g.start(context.Background())
		g.awaitHeld()
		reply, err := g.fake.send(t, g.msg.RunID, queue.WarmCommand{Kind: queue.WarmPark, Reason: warmEvicted})
		if err != nil || reply.Outcome != queue.WarmParked {
			t.Fatalf("park: %+v, %v", reply, err)
		}
		if err := g.wait(done); !errors.Is(err, runtime.ErrRunPaused) {
			t.Fatalf("delivery: %v, want ErrRunPaused", err)
		}
		if got := g.released(); len(got) != 1 || got[0] != warmEvicted {
			t.Fatalf("released %v, want [evicted]", got)
		}
	})
	t.Run("drained", func(t *testing.T) {
		g := newWarmRig(t, "run-warm-drained", "15m")
		done := g.start(context.Background())
		g.awaitHeld()
		if err := g.r.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if err := g.wait(done); !errors.Is(err, runtime.ErrRunPaused) {
			t.Fatalf("delivery: %v, want ErrRunPaused", err)
		}
		if got := g.released(); len(got) != 1 || got[0] != warmDrained {
			t.Fatalf("released %v, want [drained]", got)
		}
	})
	t.Run("a draining runner holds nothing", func(t *testing.T) {
		g := newWarmRig(t, "run-warm-draining", "15m")
		g.r.draining.Store(true)
		if err := g.wait(g.start(context.Background())); !errors.Is(err, runtime.ErrRunPaused) {
			t.Fatalf("delivery: %v, want ErrRunPaused", err)
		}
		if got := g.released(); len(got) != 0 {
			t.Fatalf("a draining runner held the run: %v", got)
		}
	})
}

// A lost wake: the answer never reaches the holder, and the server resumes
// cold — its claim flips the run to queued. The holder sees the run move and
// parks it; the cold resume then runs it. One execution.
func TestWarmHold_aLostWakeFallsBackCold(t *testing.T) {
	g := newWarmRig(t, "run-warm-lost", "15m")
	done := g.start(context.Background())
	g.awaitHeld()
	r := g.run()
	if _, claimed, err := store.AsRevisionQueuedFlipper(g.st).FlipRevisionToQueued(context.Background(), r.ID, store.RunStatusPausedWaitingHuman, time.Now(), r.CASVersion); err != nil || !claimed {
		t.Fatalf("cold claim: %v %v", claimed, err)
	}
	if err := g.wait(done); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("delivery: %v, want ErrRunPaused (parked)", err)
	}
	if got := g.released(); len(got) != 1 || got[0] != warmSuperseded {
		t.Fatalf("released %v, want [superseded]", got)
	}
	if q := g.run(); q.Status != store.RunStatusQueued {
		t.Fatalf("the park moved the cold claim's run to %s", q.Status)
	}
}

// The warm answer and a cold claim race on the same revision: whichever
// lands first wins, the other is refused, in both orders — never two
// executions, never a lost answer.
func TestWarmHold_aWarmAnswerAndAColdClaimNeverBothWin(t *testing.T) {
	t.Run("warm first", func(t *testing.T) {
		g := newWarmRig(t, "run-race-warm-first", "15m")
		done := g.start(context.Background())
		g.awaitHeld()
		r := g.run()
		if reply, err := g.answer(r.CASVersion); err != nil || reply.Outcome != queue.WarmContinued {
			t.Fatalf("answer: %+v %v", reply, err)
		}
		if _, claimed, err := store.AsRevisionQueuedFlipper(g.st).FlipRevisionToQueued(context.Background(), r.ID, store.RunStatusPausedWaitingHuman, time.Now(), r.CASVersion); err != nil || claimed {
			t.Fatalf("the cold claim after a warm continuation: claimed=%v err=%v, want lost", claimed, err)
		}
		if err := g.wait(done); err != nil {
			t.Fatalf("delivery: %v", err)
		}
	})
	t.Run("cold first", func(t *testing.T) {
		g := newWarmRig(t, "run-race-cold-first", "15m")
		done := g.start(context.Background())
		g.awaitHeld()
		r := g.run()
		if _, claimed, err := store.AsRevisionQueuedFlipper(g.st).FlipRevisionToQueued(context.Background(), r.ID, store.RunStatusPausedWaitingHuman, time.Now(), r.CASVersion); err != nil || !claimed {
			t.Fatalf("cold claim: %v %v", claimed, err)
		}
		reply, err := g.answer(r.CASVersion)
		if err == nil && reply.Outcome == queue.WarmContinued {
			t.Fatal("a warm answer continued a run a cold resume had claimed")
		}
		if err := g.wait(done); !errors.Is(err, runtime.ErrRunPaused) {
			t.Fatalf("delivery: %v, want parked", err)
		}
		if q := g.run(); q.Status != store.RunStatusQueued {
			t.Fatalf("run %s, want it left to the cold resume (queued)", q.Status)
		}
	})
}

// An operator's cancel ends the delivery as a cancel, not a pause.
func TestWarmHold_aCancelEndsTheDeliveryCancelled(t *testing.T) {
	g := newWarmRig(t, "run-warm-cancel", "15m")
	ctx, cancel := context.WithCancelCause(context.Background())
	done := g.start(ctx)
	g.awaitHeld()
	cancel(runtime.ErrRunCancelled)
	if err := g.wait(done); !errors.Is(err, runtime.ErrRunCancelled) {
		t.Fatalf("delivery: %v, want ErrRunCancelled", err)
	}
	if got := g.released(); len(got) != 1 || got[0] != warmCancelled {
		t.Fatalf("released %v, want [cancelled]", got)
	}
}

// A delivery with a deadline parks its pause at once: a continuation would
// inherit the deadline the human's wait spent, where a cold resume's delivery
// starts a fresh one. Nothing is held.
func TestWarmHold_aDeliveryWithADeadlineParksAtOnce(t *testing.T) {
	g := newWarmRig(t, "run-warm-deadline", "15m")
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if err := g.wait(g.start(ctx)); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("delivery: %v, want ErrRunPaused", err)
	}
	r := g.run()
	if r.Status != store.RunStatusPausedWaitingHuman || r.WarmHold != nil {
		t.Fatalf("run %s hold %+v, want paused without a hold", r.Status, r.WarmHold)
	}
	if got := g.released(); len(got) != 0 {
		t.Fatalf("released %v, want nothing held", got)
	}
}

// A cancel that reaches the run only through its document — the server
// flipped it, the NATS cancel was lost — is seen by the hold's re-read: the
// delivery ends cancelled.
func TestWarmHold_aCancelSeenOnTheRunEndsTheDeliveryCancelled(t *testing.T) {
	g := newWarmRig(t, "run-warm-cancel-doc", "15m")
	done := g.start(context.Background())
	g.awaitHeld()
	if err := g.st.UpdateRunStatus(context.Background(), g.msg.RunID, store.RunStatusCancelled, "cancelled by operator"); err != nil {
		t.Fatal(err)
	}
	if err := g.wait(done); !errors.Is(err, runtime.ErrRunCancelled) {
		t.Fatalf("delivery: %v, want ErrRunCancelled", err)
	}
	if got := g.released(); len(got) != 1 || got[0] != warmCancelled {
		t.Fatalf("released %v, want [cancelled]", got)
	}
}

// The wiring, end to end: a delivery whose run pauses at a human gate keeps it
// warm in executeRun itself, and the answer finishes the run in the same
// delivery — the run's one attempt, its resume in place.
func TestExecuteRun_aHumanGatePauseStaysWarmAndItsAnswerFinishesTheDelivery(t *testing.T) {
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	prev := warmPollInterval
	warmPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { warmPollInterval = prev })
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := "schema answer:\n  go: bool\n\nprompt ask:\n  Continue?\n\nhuman gate:\n  interaction: human\n  instructions: ask\n  output: answer\n\nworkflow main:\n  worktree: none\n  sandbox: none\n  entry: gate\n  gate -> done\n"
	body, err := ast.MarshalFile(parsertest.Parse("main.bot", source).File)
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithIdentity(t.Context(), "team-1", "u1")
	const runID = "run-warm-wiring"
	row, err := fs.CreateRun(ctx, runID, "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	row.Status, row.TenantID, row.OwnerID, row.QueuedAt = store.RunStatusQueued, "team-1", "u1", &now
	row.RunPolicy = &store.RunPolicySnapshot{HumanPauseWarm: "15m0s"}
	if err := fs.SaveRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	msg := &queue.RunMessage{V: queue.SchemaVersion, RunID: runID, WorkflowName: "main", IRCompiled: body, TenantID: "team-1", OwnerID: "u1", PublishedAtRFC: now.Add(time.Millisecond).Format(time.RFC3339Nano)}
	fake := newFakeWarmTransport()
	r := &Runner{cfg: Config{Store: fs, WorkDir: t.TempDir(), Logger: iterlog.Nop(), RunnerID: "runner-a"}, warmTransport: fake}
	done := make(chan error, 1)
	go func() { done <- r.executeRun(ctx, msg, nil, nil) }()
	fake.awaitHeld(t, runID)
	awaitHoldLive(t, fs, runID)
	paused, err := fs.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := fake.send(t, runID, queue.WarmCommand{Kind: queue.WarmAnswer, Answers: map[string]any{"go": true}, ExpectedCASVersion: paused.CASVersion})
	if err != nil || reply.Outcome != queue.WarmContinued {
		t.Fatalf("answer: %+v %v", reply, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("executeRun: %v, want the run finished in this delivery", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("executeRun never returned")
	}
	finished, err := fs.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.Status != store.RunStatusFinished || len(finished.Attempts) != len(paused.Attempts) {
		t.Fatalf("run %s with %d attempt(s), want finished with its %d", finished.Status, len(finished.Attempts), len(paused.Attempts))
	}
}

// A pause holds none of the delivery's places, so the continuation's claim
// re-asserts them: kept, it continues in place; taken by another run while
// it waited, the continuation is refused before any write and the run is
// parked, left paused for the server's cold resume and its own admission.
func TestWarmHold_aContinuationReassertsTheDeliverysPlaces(t *testing.T) {
	for _, lost := range []bool{false, true} {
		name := "kept"
		if lost {
			name = "taken"
		}
		t.Run(name, func(t *testing.T) {
			g := newWarmRig(t, "run-warm-places-"+name, "15m")
			bg := context.Background()
			ledger := store.AsCredSlotStore(g.st)
			adm, err := ledger.ReserveCredSlot(bg, "fp-1", g.msg.RunID, 1)
			if err != nil || !adm.Granted {
				t.Fatalf("admission: %+v %v", adm, err)
			}
			g.msg.Capacity = &queue.CapacityAdmission{Holds: []store.CapacityHold{{Subject: "fp-1", Token: adm.At}}}
			ctx := withCapacityGuard(bg, g.r.newCapacityGuard(g.msg, 1, iterlog.Nop()))
			done := g.start(ctx)
			g.awaitHeld()
			if lost {
				if err := ledger.ReleaseCredSlot(bg, "fp-1", g.msg.RunID, adm.At); err != nil {
					t.Fatal(err)
				}
				if other, err := ledger.ReserveCredSlot(bg, "fp-1", "other-run", 1); err != nil || !other.Granted {
					t.Fatalf("other admission: %+v %v", other, err)
				}
			}
			paused := g.run()
			reply, err := g.answer(paused.CASVersion)
			if err != nil {
				t.Fatal(err)
			}
			if !lost {
				if reply.Outcome != queue.WarmContinued {
					t.Fatalf("places kept: %+v, want continued", reply)
				}
				if err := g.wait(done); err != nil {
					t.Fatalf("delivery: %v", err)
				}
				return
			}
			if reply.Outcome != queue.WarmRefused {
				t.Fatalf("a place taken: %+v, want refused", reply)
			}
			if err := g.wait(done); !errors.Is(err, runtime.ErrRunPaused) {
				t.Fatalf("delivery: %v, want parked", err)
			}
			if r := g.run(); r.Status != store.RunStatusPausedWaitingHuman || r.CASVersion == 0 {
				t.Fatalf("run %s, want still paused for the cold resume", r.Status)
			}
			if got := g.released(); len(got) != 1 || got[0] != warmRefused {
				t.Fatalf("released %v, want [refused]", got)
			}
		})
	}
}

// A request the transport delivers as the hold ends — its handler called
// after the subject closed and the leftovers were refused — is answered at
// once: never left in a queue nobody reads, where its caller would wait out
// its timeout before falling back.
func TestWarmHold_aRequestDeliveredAfterTheHoldEndedIsAnswered(t *testing.T) {
	g := newWarmRig(t, "run-warm-late-request", "15m")
	done := g.start(context.Background())
	g.awaitHeld()
	g.fake.mu.Lock()
	handler := g.fake.subs[g.msg.RunID]
	g.fake.mu.Unlock()
	if handler == nil {
		t.Fatal("the holder did not subscribe its warm subject")
	}
	if err := g.r.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	_ = g.wait(done)
	got := make(chan queue.WarmReply, 1)
	handler(queue.WarmCommand{Kind: queue.WarmAnswer, Answers: map[string]any{"ok": true}, ExpectedCASVersion: g.run().CASVersion}, func(r queue.WarmReply) { got <- r })
	select {
	case r := <-got:
		if r.Outcome != queue.WarmRefused {
			t.Fatalf("late request answered %+v, want refused", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a request delivered after the hold ended was never answered")
	}
}
