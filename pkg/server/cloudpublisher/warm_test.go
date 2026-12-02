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
	mu     sync.Mutex
	sent   []queue.WarmCommand
	answer func(queue.WarmCommand) (queue.WarmReply, error)
	onPark func()
}

func (f *warmFake) run(_ context.Context, _ string, cmd queue.WarmCommand, _ store.LeaseIdentity, _ time.Duration) (queue.WarmReply, error) {
	f.mu.Lock()
	f.sent = append(f.sent, cmd)
	f.mu.Unlock()
	if cmd.Kind == queue.WarmPark {
		if f.onPark != nil {
			f.onPark()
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
	if err := st.PauseRun(g.ctx, g.runID, &store.Checkpoint{NodeID: "gate", InteractionID: "i-1"}); err != nil {
		t.Fatal(err)
	}
	if held {
		now := time.Now().UTC()
		if ok, err := st.SetWarmHold(g.ctx, g.runID, store.WarmHold{Since: now, Until: now.Add(15 * time.Minute), NodeID: "gate", InteractionID: "i-1", RunnerID: "runner-a"}); err != nil || !ok {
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
		{"accepting a scratch loss", true, runview.ResumeSpec{AcceptScratchLoss: true}},
		{"another expected status", true, runview.ResumeSpec{ExpectedStatus: store.RunStatusFailedResumable}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newWarmPublisherRig(t, c.held)
			g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
				return queue.WarmReply{Outcome: queue.WarmContinued}, nil
			}
			_ = g.resume(t, c.spec)
			if kinds := g.fake.kinds(); len(kinds) != 0 {
				t.Fatalf("sent %v, want nothing on the warm subject", kinds)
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
