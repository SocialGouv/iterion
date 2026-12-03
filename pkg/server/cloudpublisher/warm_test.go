package cloudpublisher

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// warmFake is the warm subject as the publisher sees it: the commands sent,
// and the holder's answer to each kind.
type warmFake struct {
	mu      sync.Mutex
	sent    []queue.WarmCommand
	answer  func(queue.WarmCommand) (queue.WarmReply, error)
	onPark  func()
	parkErr error
}

func (f *warmFake) run(_ context.Context, _ string, cmd queue.WarmCommand, _ store.LeaseIdentity, _ time.Duration) (queue.WarmReply, error) {
	f.mu.Lock()
	f.sent = append(f.sent, cmd)
	f.mu.Unlock()
	if cmd.Kind == queue.WarmPark {
		if f.onPark != nil {
			f.onPark()
		}
		if f.parkErr != nil {
			return queue.WarmReply{}, f.parkErr
		}
		return queue.WarmReply{Outcome: queue.WarmParked}, nil
	}
	return f.answer(cmd)
}

func (f *warmFake) kinds() []queue.WarmCommandKind {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []queue.WarmCommandKind
	for _, c := range f.sent {
		out = append(out, c.Kind)
	}
	return out
}

type warmPublisherRig struct {
	st        *store.FilesystemRunStore
	p         *Publisher
	fake      *warmFake
	published []*queue.RunMessage
	ctx       context.Context
	runID     string
}

const warmSource = "workflow team_bot:\n  start -> done\n"

// newWarmPublisherRig parks a run at a human gate; held makes a runner hold
// it warm.
func newWarmPublisherRig(t *testing.T, held bool) *warmPublisherRig {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	g := &warmPublisherRig{st: st, fake: &warmFake{}, ctx: store.WithIdentity(context.Background(), "team", "user"), runID: "run-warm-pub"}
	g.p = &Publisher{store: st, logger: iterlog.Nop(), publishRun: func(_ context.Context, msg *queue.RunMessage) error {
		g.published = append(g.published, msg)
		return nil
	}}
	g.p.SetWarmRunForTesting(g.fake.run)
	if _, err := st.CreateRun(g.ctx, g.runID, "team_bot", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRunStatus(g.ctx, g.runID, store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}
	// A history with an earlier pause, claimed by an earlier answer, before
	// the pause the hold serves: its run_resumed is no claim of this one.
	for _, typ := range []store.EventType{store.EventRunStarted, store.EventRunPaused, store.EventRunResumed} {
		if _, err := st.AppendEvent(g.ctx, g.runID, store.Event{Type: typ, Data: map[string]any{"receipt_id": "earlier-answer"}}); err != nil {
			t.Fatal(err)
		}
	}
	paused, err := st.AppendEvent(g.ctx, g.runID, store.Event{Type: store.EventRunPaused, NodeID: "gate"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PauseRun(g.ctx, g.runID, &store.Checkpoint{NodeID: "gate", InteractionID: "i-1"}); err != nil {
		t.Fatal(err)
	}
	if held {
		now := time.Now().UTC().Truncate(time.Millisecond)
		if ok, err := st.SetWarmHold(g.ctx, g.runID, store.WarmHold{Since: now, Until: now.Add(15 * time.Minute), NodeID: "gate", InteractionID: "i-1", RunnerID: "runner-a", PauseSeq: paused.Seq}); err != nil || !ok {
			t.Fatalf("hold: %v %v", ok, err)
		}
	}
	return g
}

func (g *warmPublisherRig) resume(t *testing.T, spec runview.ResumeSpec) error {
	t.Helper()
	spec.RunID, spec.Source = g.runID, warmSource
	if spec.Answers == nil {
		spec.Answers = map[string]any{"ok": true}
	}
	return g.p.SubmitResume(g.ctx, spec, &ir.Workflow{Name: "team_bot"}, &runview.CompiledSource{Hash: "hash"})
}

func (g *warmPublisherRig) load(t *testing.T) *store.Run {
	t.Helper()
	r, err := g.st.LoadRun(g.ctx, g.runID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The answer to a run held warm goes to its holder, bound to the revision it
// was read at; continued, nothing is published and the run is left to the
// holder's claim.
func TestSubmitResume_aRunHeldWarmContinuesOnItsHolder(t *testing.T) {
	g := newWarmPublisherRig(t, true)
	before := g.load(t)
	g.fake.answer = func(cmd queue.WarmCommand) (queue.WarmReply, error) {
		return queue.WarmReply{Outcome: queue.WarmContinued}, nil
	}
	if err := g.resume(t, runview.ResumeSpec{ReceiptID: "receipt-1"}); err != nil {
		t.Fatalf("SubmitResume: %v", err)
	}
	if len(g.published) != 0 {
		t.Fatalf("a warm continuation published %d message(s)", len(g.published))
	}
	if kinds := g.fake.kinds(); len(kinds) != 1 || kinds[0] != queue.WarmAnswer {
		t.Fatalf("sent %v, want one answer", kinds)
	}
	cmd := g.fake.sent[0]
	if cmd.ExpectedCASVersion != before.CASVersion || cmd.ReceiptID != "receipt-1" || cmd.Answers["ok"] != true {
		t.Fatalf("answer sent %+v, want the answers bound to revision %d with the receipt", cmd, before.CASVersion)
	}
	if after := g.load(t); after.Status != store.RunStatusPausedWaitingHuman {
		t.Fatalf("the server moved a warm-continued run to %s: the holder's claim is the one that moves it", after.Status)
	}
}

// Anything but a continuation resumes cold: a refusal or a silent holder
// after a park request, so the cold delivery does not wait on a held lease;
// no holder at all without one.
func TestSubmitResume_aRunTheHolderDoesNotContinueResumesCold(t *testing.T) {
	for _, c := range []struct {
		name      string
		reply     queue.WarmReply
		err       error
		wantKinds []queue.WarmCommandKind
	}{
		{"refused", queue.WarmReply{Outcome: queue.WarmRefused, Error: "moved"}, nil, []queue.WarmCommandKind{queue.WarmAnswer, queue.WarmPark}},
		{"timeout", queue.WarmReply{}, natsq.ErrWarmTimeout, []queue.WarmCommandKind{queue.WarmAnswer, queue.WarmPark}},
		{"no holder", queue.WarmReply{}, natsq.ErrWarmNoHolder, []queue.WarmCommandKind{queue.WarmAnswer}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newWarmPublisherRig(t, true)
			g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) { return c.reply, c.err }
			if err := g.resume(t, runview.ResumeSpec{}); err != nil {
				t.Fatalf("SubmitResume: %v", err)
			}
			if kinds := g.fake.kinds(); len(kinds) != len(c.wantKinds) || kinds[0] != c.wantKinds[0] || (len(kinds) > 1 && kinds[1] != c.wantKinds[1]) {
				t.Fatalf("sent %v, want %v", kinds, c.wantKinds)
			}
			if len(g.published) != 1 || g.published[0].Resume == nil || g.published[0].Resume.Answers["ok"] != true {
				t.Fatalf("published %d, want one cold resume carrying the answers", len(g.published))
			}
			if after := g.load(t); after.Status != store.RunStatusQueued {
				t.Fatalf("status %s, want queued by the cold claim", after.Status)
			}
		})
	}
}

// A run nobody holds, and a resume the warm path does not serve (forced,
// automatic, accepting a scratch's loss), never reach the warm subject.
func TestSubmitResume_onlyAPlainAnswerToAHeldRunGoesWarm(t *testing.T) {
	for _, c := range []struct {
		name string
		held bool
		spec runview.ResumeSpec
	}{
		{"not held", false, runview.ResumeSpec{}},
		{"forced", true, runview.ResumeSpec{Force: true}},
		{"a frozen re-admission", true, runview.ResumeSpec{Frozen: &runview.FrozenResume{}}},
		{"automatic", true, runview.ResumeSpec{Automatic: true}},
		{"a restated budget", true, runview.ResumeSpec{Budget: &ir.BudgetOverrides{UnlimitedWorkflow: true}}},
		{"a restated codemode bound", true, runview.ResumeSpec{CodemodeBounds: &ir.CodemodeBounds{}}},
		{"accepting a scratch loss", true, runview.ResumeSpec{AcceptScratchLoss: true}},
		{"another expected status", true, runview.ResumeSpec{ExpectedStatus: store.RunStatusFailedResumable}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newWarmPublisherRig(t, c.held)
			g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
				return queue.WarmReply{Outcome: queue.WarmContinued}, nil
			}
			_ = g.resume(t, c.spec)
			for _, k := range g.fake.kinds() {
				if k == queue.WarmAnswer {
					t.Fatalf("sent %v: the answer went warm", g.fake.kinds())
				}
			}
		})
	}
}

// A mutation parks the hold first and waits for it to clear; a hold that
// does not clear refuses it by name.
func TestParkWarmHold(t *testing.T) {
	prevSettle, prevPoll := warmParkSettle, warmPollEvery
	warmParkSettle, warmPollEvery = 300*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { warmParkSettle, warmPollEvery = prevSettle, prevPoll })

	t.Run("cleared", func(t *testing.T) {
		g := newWarmPublisherRig(t, true)
		since := g.load(t).WarmHold.Since
		g.fake.onPark = func() {
			if err := g.st.ClearWarmHold(g.ctx, g.runID, since); err != nil {
				t.Error(err)
			}
		}
		if err := g.p.ParkWarmHold(g.ctx, g.runID); err != nil {
			t.Fatalf("ParkWarmHold: %v", err)
		}
		if kinds := g.fake.kinds(); len(kinds) != 1 || kinds[0] != queue.WarmPark || g.fake.sent[0].Reason != "mutation" {
			t.Fatalf("sent %+v, want one park for a mutation", g.fake.sent)
		}
	})
	t.Run("never cleared", func(t *testing.T) {
		g := newWarmPublisherRig(t, true)
		if err := g.p.ParkWarmHold(g.ctx, g.runID); !errors.Is(err, runview.ErrRunHeldWarm) {
			t.Fatalf("ParkWarmHold: %v, want ErrRunHeldWarm", err)
		}
	})
	t.Run("not held", func(t *testing.T) {
		g := newWarmPublisherRig(t, false)
		if err := g.p.ParkWarmHold(g.ctx, g.runID); err != nil || len(g.fake.kinds()) != 0 {
			t.Fatalf("ParkWarmHold on a run nobody holds: %v, sent %v", err, g.fake.kinds())
		}
	})
}

// A lost reply is attributed by the answer's receipt, which the holder's
// continuation stamps on its run_resumed. Found, the answer was applied —
// even when the run already paused again at the next gate, where a cold
// resume would land it a second time. Not found while the run moved: the
// outcome is unknown, said so, and nothing is published.
func TestSubmitResume_aLostReplyIsAttributedByItsReceipt(t *testing.T) {
	for _, c := range []struct {
		name    string
		stamp   bool // the continuation stamps this answer's receipt
		repause bool // the run paused again at the next gate
		wantErr bool
	}{
		{"continued and paused again", true, true, false},
		{"continued", true, false, false},
		{"another claim moved the run", false, false, true},
		{"another claim moved the run, paused again", false, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newWarmPublisherRig(t, true)
			g.fake.answer = func(cmd queue.WarmCommand) (queue.WarmReply, error) {
				if err := g.st.UpdateRunStatus(g.ctx, g.runID, store.RunStatusRunning, ""); err != nil {
					t.Error(err)
				}
				if c.stamp {
					if _, err := g.st.AppendEvent(g.ctx, g.runID, store.Event{Type: store.EventRunResumed, Data: map[string]any{"in_place": true, "receipt_id": cmd.ReceiptID}}); err != nil {
						t.Error(err)
					}
				}
				if c.repause {
					if err := g.st.PauseRun(g.ctx, g.runID, &store.Checkpoint{NodeID: "gate2", InteractionID: "i-2"}); err != nil {
						t.Error(err)
					}
				}
				return queue.WarmReply{}, natsq.ErrWarmTimeout
			}
			err := g.resume(t, runview.ResumeSpec{})
			if (err != nil) != c.wantErr {
				t.Fatalf("SubmitResume: %v, want error=%v", err, c.wantErr)
			}
			if len(g.published) != 0 {
				t.Fatalf("published %d cold resume(s): the answer would be applied twice", len(g.published))
			}
		})
	}
}

// A team moved to another runner pool is refused by name on the cold path:
// its answer never reaches the warm holder on the old pool.
func TestSubmitResume_aRemappedPoolNeverGoesWarm(t *testing.T) {
	g := newWarmPublisherRig(t, true)
	r := g.load(t)
	r.RunnerPool = "old-pool"
	if err := g.st.SaveRun(g.ctx, r); err != nil {
		t.Fatal(err)
	}
	g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
		return queue.WarmReply{Outcome: queue.WarmContinued}, nil
	}
	_ = g.resume(t, runview.ResumeSpec{})
	if kinds := g.fake.kinds(); len(kinds) != 0 {
		t.Fatalf("sent %v to the old pool's holder", kinds)
	}
}

// A hold no runner answers for, on a run whose lease nobody holds, is a dead
// runner's: the park clears it and the mutation proceeds. A live lease waits.
// A new hold (the run continued and paused again) is parked too, never taken
// for a cleared one.
func TestParkWarmHold_deadAndRenewedHolds(t *testing.T) {
	prevSettle, prevPoll := warmParkSettle, warmPollEvery
	warmParkSettle, warmPollEvery = 300*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { warmParkSettle, warmPollEvery = prevSettle, prevPoll })

	for _, locked := range []bool{false, true} {
		g := newWarmPublisherRig(t, true)
		g.fake.parkErr = natsq.ErrWarmNoHolder
		g.p.runLocked = func(context.Context, string) (bool, error) { return locked, nil }
		err := g.p.ParkWarmHold(g.ctx, g.runID)
		if !locked && (err != nil || g.load(t).WarmHold != nil) {
			t.Fatalf("dead holder: %v, hold %+v — want it cleared and the mutation free", err, g.load(t).WarmHold)
		}
		if locked && !errors.Is(err, runview.ErrRunHeldWarm) {
			t.Fatalf("no responder under a held lease: %v, want ErrRunHeldWarm", err)
		}
	}

	g := newWarmPublisherRig(t, true)
	parks := 0
	g.fake.onPark = func() {
		parks++
		cur := g.load(t)
		if err := g.st.ClearWarmHold(g.ctx, g.runID, cur.WarmHold.Since); err != nil {
			t.Error(err)
		}
		if parks == 1 {
			next := cur.WarmHold.Since.Add(time.Second)
			if ok, err := g.st.SetWarmHold(g.ctx, g.runID, store.WarmHold{Since: next, Until: next.Add(time.Hour), NodeID: "gate", InteractionID: "i-1", PauseSeq: cur.WarmHold.PauseSeq + 2}); err != nil || !ok {
				t.Errorf("renew: %v %v", ok, err)
			}
		}
	}
	if err := g.p.ParkWarmHold(g.ctx, g.runID); err != nil || parks != 2 || g.load(t).WarmHoldLive(time.Now()) {
		t.Fatalf("renewed hold: err=%v parks=%d live=%v — want both holds parked", err, parks, g.load(t).WarmHoldLive(time.Now()))
	}
}

// The cold fallback after a warm detour resumes only the pause the answer
// was judged against: a run the holder moved meanwhile — this answer's
// continuation paused again at the next gate, another answer's, a
// continuation that claimed then failed — refuses it, and nothing is
// published. A write that only cleared the hold leaves the same pause, which
// the answer then resumes cold.
func TestSubmitResume_theColdFallbackResumesOnlyTheJudgedPause(t *testing.T) {
	repause := func(g *warmPublisherRig, t *testing.T, receipt string) {
		if err := g.st.UpdateRunStatus(g.ctx, g.runID, store.RunStatusRunning, ""); err != nil {
			t.Error(err)
		}
		if receipt != "" {
			if _, err := g.st.AppendEvent(g.ctx, g.runID, store.Event{Type: store.EventRunResumed, Data: map[string]any{"in_place": true, "receipt_id": receipt}}); err != nil {
				t.Error(err)
			}
		}
		if err := g.st.PauseRun(g.ctx, g.runID, &store.Checkpoint{NodeID: "gate2", InteractionID: "i-2"}); err != nil {
			t.Error(err)
		}
	}
	t.Run("continued after the check, paused again", func(t *testing.T) {
		g := newWarmPublisherRig(t, true)
		var receipt string
		g.fake.answer = func(cmd queue.WarmCommand) (queue.WarmReply, error) {
			receipt = cmd.ReceiptID
			return queue.WarmReply{}, natsq.ErrWarmTimeout
		}
		g.fake.onPark = func() { repause(g, t, receipt) }
		if err := g.resume(t, runview.ResumeSpec{}); err == nil || len(g.published) != 0 {
			t.Fatalf("SubmitResume: %v, published %d — the answer would land on gate2", err, len(g.published))
		}
	})
	t.Run("no holder, another continuation paused again", func(t *testing.T) {
		g := newWarmPublisherRig(t, true)
		g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
			repause(g, t, "")
			return queue.WarmReply{}, natsq.ErrWarmNoHolder
		}
		if err := g.resume(t, runview.ResumeSpec{}); err == nil || len(g.published) != 0 {
			t.Fatalf("SubmitResume: %v, published %d", err, len(g.published))
		}
	})
	t.Run("claimed then failed", func(t *testing.T) {
		g := newWarmPublisherRig(t, true)
		g.fake.answer = func(cmd queue.WarmCommand) (queue.WarmReply, error) {
			if err := g.st.UpdateRunStatus(g.ctx, g.runID, store.RunStatusFailedResumable, "continuation failed"); err != nil {
				t.Error(err)
			}
			return queue.WarmReply{Outcome: queue.WarmRefused, Error: "the continuation failed after its claim"}, nil
		}
		if err := g.resume(t, runview.ResumeSpec{}); err == nil || len(g.published) != 0 {
			t.Fatalf("SubmitResume: %v, published %d — a failed continuation resumed cold on the same answer", err, len(g.published))
		}
	})
	t.Run("only the hold cleared", func(t *testing.T) {
		g := newWarmPublisherRig(t, true)
		g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
			if err := g.st.ClearWarmHold(g.ctx, g.runID, g.load(t).WarmHold.Since); err != nil {
				t.Error(err)
			}
			return queue.WarmReply{}, natsq.ErrWarmTimeout
		}
		if err := g.resume(t, runview.ResumeSpec{}); err != nil || len(g.published) != 1 {
			t.Fatalf("SubmitResume: %v, published %d — the same pause, resumed cold", err, len(g.published))
		}
	})
}

// failingRangeStore fails the nth LoadEventsRange call, and counts the
// whole-log scans the answer path makes.
type failingRangeStore struct {
	*store.FilesystemRunStore
	mu    sync.Mutex
	calls int
	failN int
	scans int
}

func (s *failingRangeStore) LoadEventsRange(ctx context.Context, runID string, from, to int64, limit int) ([]*store.Event, error) {
	s.mu.Lock()
	s.calls++
	n := s.calls
	s.mu.Unlock()
	if n == s.failN {
		return nil, errors.New("store brownout")
	}
	return s.FilesystemRunStore.LoadEventsRange(ctx, runID, from, to, limit)
}

func (s *failingRangeStore) ScanEvents(ctx context.Context, runID string, visit func(*store.Event) bool) error {
	s.mu.Lock()
	s.scans++
	s.mu.Unlock()
	return s.FilesystemRunStore.ScanEvents(ctx, runID, visit)
}

func (s *failingRangeStore) LoadEvents(ctx context.Context, runID string) ([]*store.Event, error) {
	s.mu.Lock()
	s.scans++
	s.mu.Unlock()
	return s.FilesystemRunStore.LoadEvents(ctx, runID)
}

// A review gate waits again on the SAME interaction after a turn: the cold
// fallback is bound to the pause INSTANCE (the run_paused event its hold
// names), so neither this answer's own continuation nor another answer's,
// paused again on the same interaction, receives it a second time.
func TestSubmitResume_aSameInteractionRepauseIsAnotherPause(t *testing.T) {
	claimAndRepause := func(g *warmPublisherRig, t *testing.T, receipt string) {
		if err := g.st.UpdateRunStatus(g.ctx, g.runID, store.RunStatusRunning, ""); err != nil {
			t.Error(err)
		}
		if _, err := g.st.AppendEvent(g.ctx, g.runID, store.Event{Type: store.EventRunResumed, Data: map[string]any{"in_place": true, "receipt_id": receipt}}); err != nil {
			t.Error(err)
		}
		if err := g.st.PauseRun(g.ctx, g.runID, &store.Checkpoint{NodeID: "gate", InteractionID: "i-1"}); err != nil {
			t.Error(err)
		}
	}
	t.Run("this answer's continuation, after the check", func(t *testing.T) {
		g := newWarmPublisherRig(t, true)
		var receipt string
		g.fake.answer = func(cmd queue.WarmCommand) (queue.WarmReply, error) {
			receipt = cmd.ReceiptID
			return queue.WarmReply{}, natsq.ErrWarmTimeout
		}
		g.fake.onPark = func() { claimAndRepause(g, t, receipt) }
		if err := g.resume(t, runview.ResumeSpec{}); err == nil || len(g.published) != 0 {
			t.Fatalf("SubmitResume: %v, published %d — the same answer applied twice", err, len(g.published))
		}
	})
	t.Run("another answer's continuation, refused here", func(t *testing.T) {
		g := newWarmPublisherRig(t, true)
		g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
			claimAndRepause(g, t, "another-answer")
			return queue.WarmReply{Outcome: queue.WarmRefused, Error: "the run moved"}, nil
		}
		if err := g.resume(t, runview.ResumeSpec{}); err == nil || len(g.published) != 0 {
			t.Fatalf("SubmitResume: %v, published %d — an answer judged on turn N applied to turn N+1", err, len(g.published))
		}
	})
}

// A lost reply whose receipt cannot be read is an unknown outcome — never a
// cold resume on the hope that nothing happened.
func TestSubmitResume_anUnreadableReceiptIsAnUnknownOutcome(t *testing.T) {
	g := newWarmPublisherRig(t, true)
	g.p.store = &failingRangeStore{FilesystemRunStore: g.st, failN: 1}
	g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) { return queue.WarmReply{}, natsq.ErrWarmTimeout }
	if err := g.resume(t, runview.ResumeSpec{}); err == nil || len(g.published) != 0 {
		t.Fatalf("SubmitResume: %v, published %d", err, len(g.published))
	}
}

// A cold fallback that cannot read the claims since the pause refuses: it
// cannot tell the judged pause from a later one.
func TestSubmitResume_anUnreadableFallbackRefuses(t *testing.T) {
	g := newWarmPublisherRig(t, true)
	g.p.store = &failingRangeStore{FilesystemRunStore: g.st, failN: 1}
	g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
		return queue.WarmReply{Outcome: queue.WarmRefused, Error: "busy"}, nil
	}
	if err := g.resume(t, runview.ResumeSpec{}); err == nil || len(g.published) != 0 {
		t.Fatalf("SubmitResume: %v, published %d", err, len(g.published))
	}
}

// judgedReadHookStore runs hook once, right after the first LoadRun: the
// document an answer is judged against.
type judgedReadHookStore struct {
	*store.FilesystemRunStore
	mu    sync.Mutex
	calls int
	hook  func()
}

func (s *judgedReadHookStore) LoadRun(ctx context.Context, runID string) (*store.Run, error) {
	r, err := s.FilesystemRunStore.LoadRun(ctx, runID)
	s.mu.Lock()
	s.calls++
	first := s.calls == 1
	s.mu.Unlock()
	if first && s.hook != nil {
		s.hook()
	}
	return r, err
}

// Another answer's continuation claims the run and the review gate waits
// again on the SAME interaction right after this answer's document was read:
// the pause it was judged against is the one its hold names, read in that
// same document, so whatever the holder replies the answer never reaches the
// next turn.
func TestSubmitResume_aClaimRightAfterTheJudgedReadIsSeen(t *testing.T) {
	for _, c := range []struct {
		name  string
		reply queue.WarmReply
		err   error
	}{
		{"the holder refuses the stale revision", queue.WarmReply{Outcome: queue.WarmRefused, Error: "revision moved"}, nil},
		{"no holder", queue.WarmReply{}, natsq.ErrWarmNoHolder},
		{"a lost reply", queue.WarmReply{}, natsq.ErrWarmTimeout},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newWarmPublisherRig(t, true)
			st := &judgedReadHookStore{FilesystemRunStore: g.st}
			st.hook = func() {
				if err := g.st.UpdateRunStatus(g.ctx, g.runID, store.RunStatusRunning, ""); err != nil {
					t.Error(err)
				}
				if _, err := g.st.AppendEvent(g.ctx, g.runID, store.Event{Type: store.EventRunResumed, Data: map[string]any{"in_place": true, "receipt_id": "another-answer"}}); err != nil {
					t.Error(err)
				}
				if _, err := g.st.AppendEvent(g.ctx, g.runID, store.Event{Type: store.EventRunPaused, NodeID: "gate"}); err != nil {
					t.Error(err)
				}
				if err := g.st.PauseRun(g.ctx, g.runID, &store.Checkpoint{NodeID: "gate", InteractionID: "i-1"}); err != nil {
					t.Error(err)
				}
			}
			g.p.store = st
			g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) { return c.reply, c.err }
			if err := g.resume(t, runview.ResumeSpec{ReceiptID: "this-answer"}); err == nil || len(g.published) != 0 {
				t.Fatalf("SubmitResume: %v, published %d — the answer judged on turn N resumed turn N+1", err, len(g.published))
			}
		})
	}
}

// The answer path never asks the store for a run's whole event log: a
// continuation reads no events, and a fallback asks only for the range past
// its pause (which the Mongo store serves from its index).
func TestSubmitResume_theAnswerPathAsksForNoWholeLog(t *testing.T) {
	for _, c := range []struct {
		name  string
		reply queue.WarmReply
		err   error
	}{
		{"continued", queue.WarmReply{Outcome: queue.WarmContinued}, nil},
		{"a lost reply, then cold", queue.WarmReply{}, natsq.ErrWarmTimeout},
		{"refused, then cold", queue.WarmReply{Outcome: queue.WarmRefused, Error: "busy"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newWarmPublisherRig(t, true)
			st := &failingRangeStore{FilesystemRunStore: g.st}
			g.p.store = st
			g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) { return c.reply, c.err }
			if err := g.resume(t, runview.ResumeSpec{}); err != nil {
				t.Fatalf("SubmitResume: %v", err)
			}
			if st.scans != 0 {
				t.Fatalf("%d whole-log read(s) on the answer path", st.scans)
			}
		})
	}
}

// lateWriteFlipStore runs hook once, right before the first revision-bound
// flip: a write that lands between the cold path's read and its flip.
type lateWriteFlipStore struct {
	*store.FilesystemRunStore
	mu    sync.Mutex
	flips int
	hook  func()
}

func (s *lateWriteFlipStore) FlipRevisionToQueued(ctx context.Context, id string, from store.RunStatus, at time.Time, expected int64) (store.QueuedFlip, bool, error) {
	s.mu.Lock()
	s.flips++
	first := s.flips == 1
	s.mu.Unlock()
	if first && s.hook != nil {
		s.hook()
	}
	return s.FilesystemRunStore.FlipRevisionToQueued(ctx, id, from, at, expected)
}

// The holder clears its hold once the park's bank is done, after it replied:
// that write moves the run's revision, not the run. The cold flip it races
// is retried on the fresh revision, and the answer resumes the pause it was
// judged against. A claim racing the flip instead — the run left that pause,
// even to wait again on the same interaction — is never retried past.
func TestSubmitResume_aLateHoldClearDoesNotCostTheAnswer(t *testing.T) {
	for _, c := range []struct {
		name      string
		claim     bool
		spec      runview.ResumeSpec
		wantFlip  bool
		wantFlips int
	}{
		{"the hold cleared late", false, runview.ResumeSpec{}, true, 2},
		{"a claim raced the flip", true, runview.ResumeSpec{}, false, 1},
		// An answer that restates an override goes cold from the start: the
		// holder is told to let the run go, and clears its hold just as late.
		{"an override resumed cold, the hold cleared late", false, runview.ResumeSpec{Budget: &ir.BudgetOverrides{UnlimitedWorkflow: true}}, true, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newWarmPublisherRig(t, true)
			st := &lateWriteFlipStore{FilesystemRunStore: g.st}
			st.hook = func() {
				before := g.load(t)
				if c.claim {
					if err := g.st.UpdateRunStatus(g.ctx, g.runID, store.RunStatusRunning, ""); err != nil {
						t.Error(err)
					}
					if _, err := g.st.AppendEvent(g.ctx, g.runID, store.Event{Type: store.EventRunResumed, Data: map[string]any{"in_place": true, "receipt_id": "another-answer"}}); err != nil {
						t.Error(err)
					}
					if _, err := g.st.AppendEvent(g.ctx, g.runID, store.Event{Type: store.EventRunPaused, NodeID: "gate"}); err != nil {
						t.Error(err)
					}
					if err := g.st.PauseRun(g.ctx, g.runID, &store.Checkpoint{NodeID: "gate", InteractionID: "i-1"}); err != nil {
						t.Error(err)
					}
				} else if before.WarmHold != nil {
					if err := g.st.ClearWarmHold(g.ctx, g.runID, before.WarmHold.Since); err != nil {
						t.Error(err)
					}
				}
				if after := g.load(t); after.CASVersion == before.CASVersion {
					t.Errorf("the late write left the revision at %d: the flip would not race it", after.CASVersion)
				}
			}
			g.p.store = st
			g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
				return queue.WarmReply{Outcome: queue.WarmRefused, Error: "busy"}, nil
			}
			err := g.resume(t, c.spec)
			if c.wantFlip && (err != nil || len(g.published) != 1) {
				t.Fatalf("SubmitResume: %v, published %d — the answer lost to the holder's own write", err, len(g.published))
			}
			if !c.wantFlip && (err == nil || len(g.published) != 0) {
				t.Fatalf("SubmitResume: %v, published %d — retried past a claim", err, len(g.published))
			}
			if st.flips != c.wantFlips {
				t.Fatalf("%d flip(s), want %d", st.flips, c.wantFlips)
			}
		})
	}
}

// successorStore presents, once reborn is set, a successor born under the
// same ID: paused on the same interaction, with a log that starts over below
// the judged pause's seq — only its birth tells it apart. (The filesystem
// store refuses a same-ID rebirth; Mongo can host one.)
type successorStore struct {
	*store.FilesystemRunStore
	mu     sync.Mutex
	reborn bool
	flips  int
}

func (s *successorStore) isReborn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reborn
}

func (s *successorStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	h, err := s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
	if err == nil && s.isReborn() {
		h.BirthID = "successor-birth"
	}
	return h, err
}

func (s *successorStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	if !s.isReborn() {
		return s.FilesystemRunStore.LoadRun(ctx, id)
	}
	r, err := s.FilesystemRunStore.LoadRun(store.WithoutRunDataBinding(ctx), id)
	if err != nil {
		return nil, err
	}
	succ := *r
	succ.BirthID = "successor-birth"
	return &succ, nil
}

func (s *successorStore) FlipRevisionToQueued(ctx context.Context, id string, from store.RunStatus, at time.Time, expected int64) (store.QueuedFlip, bool, error) {
	s.mu.Lock()
	s.flips++
	first := s.flips == 1
	if first {
		s.reborn = true
	}
	s.mu.Unlock()
	if first {
		// The successor's own writes moved the revision the cold path read.
		return store.QueuedFlip{}, false, nil
	}
	return s.FilesystemRunStore.FlipRevisionToQueued(ctx, id, from, at, expected)
}

// A run born again under the same ID between the cold path's read and its
// flip is never flipped by the retry: the answer was judged against its
// predecessor.
func TestSubmitResume_theRetryNeverFlipsARunBornAgain(t *testing.T) {
	g := newWarmPublisherRig(t, true)
	st := &successorStore{FilesystemRunStore: g.st}
	g.p.store = st
	g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
		return queue.WarmReply{Outcome: queue.WarmRefused, Error: "busy"}, nil
	}
	if err := g.resume(t, runview.ResumeSpec{}); err == nil || len(g.published) != 0 {
		t.Fatalf("SubmitResume: %v, published %d — the successor took its predecessor's answer", err, len(g.published))
	}
	if st.flips != 1 {
		t.Fatalf("%d flip(s), want the first only", st.flips)
	}
}

// A resume the platform scheduled once capacity came back publishes its
// cause, a capacity retry; any other resume leaves the cause to the prior
// status and the claim (ADR-184).
func TestSubmitResume_aScheduledRetryPublishesItsCause(t *testing.T) {
	for _, c := range []struct {
		automatic bool
		want      store.AttemptCauseKind
	}{{true, store.AttemptCapacityRetry}, {false, ""}} {
		g := newWarmPublisherRig(t, false)
		// A capacity park leaves the run failed_resumable; the retry carries no answer.
		if err := g.st.UpdateRunStatus(g.ctx, g.runID, store.RunStatusFailedResumable, "usage window"); err != nil {
			t.Fatal(err)
		}
		if err := g.resume(t, runview.ResumeSpec{Automatic: c.automatic, Answers: map[string]any{}}); err != nil {
			t.Fatalf("automatic=%v: SubmitResume: %v", c.automatic, err)
		}
		if len(g.published) != 1 || g.published[0].Resume == nil {
			t.Fatalf("automatic=%v: published %+v", c.automatic, g.published)
		}
		if got := g.published[0].Resume.Cause; got != c.want {
			t.Fatalf("automatic=%v: published cause %q, want %q", c.automatic, got, c.want)
		}
	}
}
