package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Warm pauses (ADR-183), runner side. When a run pauses at a human gate, the
// engine offers its live sandbox to the delivery's warmHold. Taken, the
// runner keeps the run — its delivery, its lease, its sandbox, its slot —
// for the run's window, subscribed to the run's warm subject:
//
//   - an answer continues the run in place: a new engine adopts the sandbox
//     and resumes the run, which opens no attempt;
//   - the window's end, a park request (a launch waiting for capacity, a
//     cold resume, a mutation of the paused run), the runner's drain or a
//     run that moved park it exactly as a pause did before: scratch banked,
//     sandbox shut down, then the delivery's post-engine steps and its ack.
//
// The hold is recorded on the run (store.WarmHold) for the server's answer
// path and the eviction; the resume claim's compare-and-set is what decides
// between a warm continuation and a cold resume.

// warmPollInterval is the hold's re-read of its run: a status or a hold the
// runner did not write — a cold resume claimed it, a cancel, a rewind — parks
// it within this bound even when no park request reached the runner.
var warmPollInterval = 2 * time.Second

// warmTransport is the runner's end of the warm subject.
type warmTransport interface {
	SubscribeWarm(ctx context.Context, runID string, admitted store.LeaseIdentity, handler func(queue.WarmCommand, func(queue.WarmReply))) (func(), error)
}

var _ warmTransport = (*natsq.Conn)(nil)

// warmHold is one delivery's runtime.WarmHolder.
type warmHold struct {
	r   *Runner
	ctx context.Context
	msg *queue.RunMessage

	mu     sync.Mutex
	held   *runtime.HeldSandbox
	window time.Duration
}

func (r *Runner) newWarmHold(ctx context.Context, msg *queue.RunMessage) *warmHold {
	return &warmHold{r: r, ctx: ctx, msg: msg}
}

// HoldSandbox takes the sandbox of a run that paused at a warm-eligible gate
// when its window is open: a window of 0 — the run's policy, a draining
// runner, a delivery deadline too close — leaves the engine to park the run
// as before.
func (h *warmHold) HoldSandbox(s *runtime.HeldSandbox) bool {
	window := h.r.warmWindow(h.ctx, h.msg)
	if window <= 0 {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held, h.window = s, window
	return true
}

// take hands over the sandbox the last engine call left with the hold.
func (h *warmHold) take() (*runtime.HeldSandbox, time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, w := h.held, h.window
	h.held, h.window = nil, 0
	return s, w
}

// warmWindow is how long the run may stay warm now: its policy's window; 0
// when it may not. A delivery with a deadline (RunMessage.TimeoutSec) parks
// at once: its continuation would inherit a deadline the human's wait spent,
// where a cold resume's delivery starts a fresh one.
func (r *Runner) warmWindow(ctx context.Context, msg *queue.RunMessage) time.Duration {
	if r.warmTransport == nil || store.AsWarmHoldStore(r.cfg.Store) == nil || r.draining.Load() {
		return 0
	}
	if _, ok := ctx.Deadline(); ok {
		r.cfg.Logger.Info("runner: run %s: its delivery has a deadline — its pause is parked at once, so an answer resumes it on a fresh one", msg.RunID)
		return 0
	}
	lctx, cancel := context.WithTimeout(store.WithIdentity(context.WithoutCancel(ctx), msg.TenantID, msg.OwnerID), 5*time.Second)
	defer cancel()
	_, run, err := store.ObserveRun(lctx, r.cfg.Store, msg.RunID)
	if err != nil {
		r.cfg.Logger.Warn("runner: run %s: read its warm window: %v — parked at once", msg.RunID, err)
		return 0
	}
	window, err := run.HumanPauseWarmWindow()
	if err != nil {
		r.cfg.Logger.Warn("runner: %v — parked at once", err)
		return 0
	}
	return window
}

// warmWake is how a warm hold's wait ended.
type warmWake struct {
	// answer: continue in place, then reply through answerReply.
	answer      *queue.WarmCommand
	answerReply func(queue.WarmReply)
	// otherwise the run is parked for outcome; parkReply, when set, is
	// the park request to answer.
	outcome   string
	parkReply func(queue.WarmReply)
	// cancelled: the delivery's context ended — its cause decides.
	cancelled bool
}

const (
	warmContinued  = "continued"
	warmExpired    = "expired"
	warmEvicted    = "evicted"
	warmDrained    = "drained"
	warmSuperseded = "superseded"
	warmCancelled  = "cancelled"
	warmRefused    = "refused"
)

type warmRequest struct {
	cmd   queue.WarmCommand
	reply func(queue.WarmReply)
}

// awaitWarm records the hold, subscribes to the run's warm subject, and
// waits for what ends the hold. A park clears the hold it recorded; a
// continuation's claim does it in the same write (a status transition ends a
// hold).
func (r *Runner) awaitWarm(ctx context.Context, msg *queue.RunMessage, held *runtime.HeldSandbox, window time.Duration) (warmWake, time.Time) {
	// Whole milliseconds: what the run document keeps, so the hold this
	// runner re-reads is the one it wrote (store.ValidateWarmHold).
	since := time.Now().UTC().Truncate(time.Millisecond)
	idCtx := store.WithIdentity(context.WithoutCancel(ctx), msg.TenantID, msg.OwnerID)
	hold := store.WarmHold{
		Since: since, Until: since.Add(window).Truncate(time.Millisecond), NodeID: held.NodeID(), InteractionID: held.InteractionID(),
		Pool: msg.RunnerPool, RunnerID: r.cfg.RunnerID, PauseSeq: held.PauseSeq(),
	}
	// Subscribed before the hold is recorded: once the hold reads live, a
	// request that finds no subscriber means its runner is gone.
	requests := make(chan warmRequest, 8)
	// closed is set once the hold has ended, under reqMu: a request the
	// transport delivers after that — its handler racing the subject's
	// close — is refused at once rather than queued where nobody reads.
	var (
		reqMu  sync.Mutex
		closed bool
	)
	unsubscribe, err := r.warmTransport.SubscribeWarm(ctx, msg.RunID, store.LeaseIdentity{TenantID: msg.TenantID, Pool: msg.RunnerPool}, func(cmd queue.WarmCommand, reply func(queue.WarmReply)) {
		reqMu.Lock()
		refusal := ""
		switch {
		case closed:
			refusal = "the run is no longer held warm"
		default:
			select {
			case requests <- warmRequest{cmd: cmd, reply: reply}:
			default:
				refusal = "the warm holder is busy"
			}
		}
		reqMu.Unlock()
		if refusal != "" {
			reply(queue.WarmReply{Outcome: queue.WarmRefused, Error: refusal})
		}
	})
	if err != nil {
		r.cfg.Logger.Warn("runner: run %s: subscribe its warm subject: %v — parked", msg.RunID, err)
		return warmWake{outcome: warmSuperseded}, since
	}
	// Leftover requests — a second answer, a park racing the first — are
	// refused once the subject is closed: their caller resumes cold, or
	// finds the run already moved.
	defer func() {
		unsubscribe()
		reqMu.Lock()
		closed = true
		reqMu.Unlock()
		for {
			select {
			case req := <-requests:
				req.reply(queue.WarmReply{Outcome: queue.WarmRefused, Error: "the run is no longer held warm"})
			default:
				return
			}
		}
	}()
	ok, err := store.AsWarmHoldStore(r.cfg.Store).SetWarmHold(idCtx, msg.RunID, hold)
	if err != nil || !ok {
		if err != nil {
			r.cfg.Logger.Warn("runner: run %s: record its warm hold: %v — parked", msg.RunID, err)
		}
		return warmWake{outcome: warmSuperseded}, since
	}
	r.emitWarm(idCtx, msg.RunID, store.EventRunWarmHeld, map[string]any{
		"until": hold.Until.Format(time.RFC3339Nano), "node_id": hold.NodeID, "interaction_id": hold.InteractionID, "pool": hold.Pool,
	})
	if m := r.cfg.Metrics; m != nil {
		m.WarmHolds.Inc()
		defer m.WarmHolds.Dec()
	}
	r.cfg.Logger.Info("runner: run %s held warm at %q until %s", msg.RunID, hold.NodeID, hold.Until.Format(time.RFC3339))

	expire := time.NewTimer(window)
	defer expire.Stop()
	poll := time.NewTicker(warmPollInterval)
	defer poll.Stop()
	for {
		select {
		case req := <-requests:
			switch req.cmd.Kind {
			case queue.WarmAnswer:
				cmd := req.cmd
				return warmWake{answer: &cmd, answerReply: req.reply}, since
			case queue.WarmPark:
				outcome := warmSuperseded
				if req.cmd.Reason == warmEvicted {
					outcome = warmEvicted
				}
				return warmWake{outcome: outcome, parkReply: req.reply}, since
			default:
				req.reply(queue.WarmReply{Outcome: queue.WarmRefused, Error: fmt.Sprintf("unknown warm command %q", req.cmd.Kind)})
			}
		case <-expire.C:
			return warmWake{outcome: warmExpired}, since
		case <-r.warmDrained():
			return warmWake{outcome: warmDrained}, since
		case <-ctx.Done():
			return warmWake{cancelled: true}, since
		case <-poll.C:
			_, run, err := store.ObserveRun(idCtx, r.cfg.Store, msg.RunID)
			if errors.Is(err, store.ErrRunNotFound) || errors.Is(err, store.ErrRunDeleted) {
				return warmWake{outcome: warmSuperseded}, since
			}
			if err != nil {
				continue
			}
			if run.Status != store.RunStatusPausedWaitingHuman || run.WarmHold == nil || !run.WarmHold.Since.Equal(since) {
				if run.Status == store.RunStatusCancelled {
					return warmWake{outcome: warmCancelled}, since
				}
				return warmWake{outcome: warmSuperseded}, since
			}
		}
	}
}

// continueWarm runs a delivery's warm holds after an engine call: while the
// call left a sandbox with the hold, it waits, then continues the run in
// place on a new engine (next builds it) or parks it. It returns the engine
// whose teardown the runner reads, and the delivery's outcome: the last
// engine's error, ErrRunPaused for a parked run.
func (r *Runner) continueWarm(ctx context.Context, msg *queue.RunMessage, hold *warmHold, engine *runtime.Engine, runErr error, next func(...runtime.EngineOption) *runtime.Engine) (*runtime.Engine, error) {
	for {
		held, window := hold.take()
		if held == nil {
			return engine, runErr
		}
		if !errors.Is(runErr, runtime.ErrRunPaused) {
			// A sandbox handed over by an engine that did not end on its
			// pause: nothing waits on it.
			engine.TeardownHeldSandbox(context.WithoutCancel(ctx), held)
			return engine, runErr
		}
		wake, since := r.awaitWarm(ctx, msg, held, window)
		if wake.answer == nil {
			return engine, r.parkWarm(ctx, msg, engine, held, since, wake)
		}
		cmd := wake.answer
		claimed := make(chan struct{})
		var once sync.Once
		reply := func(rp queue.WarmReply) { once.Do(func() { wake.answerReply(rp) }) }
		opts := []runtime.EngineOption{
			runtime.WithAdoptedSandbox(held),
			// Continued is said once the sandbox is adopted — the run claimed
			// and its answers recorded, whichever order the resume takes.
			runtime.WithInPlaceResume(runtime.InPlaceResume{ExpectedCASVersion: cmd.ExpectedCASVersion, PausedAt: held.PausedAt(), OnAdopted: func() {
				reply(queue.WarmReply{Outcome: queue.WarmContinued})
			}}),
			// A warm continuation claims a run still paused, never one a cold
			// resume queued meanwhile.
			runtime.WithExpectedResumeStatus(store.RunStatusPausedWaitingHuman),
			runtime.WithResumeReceiptID(cmd.ReceiptID),
			// The hold ends at the claim: its held_ms covers the wait
			// alone, and its release precedes the continuation's events.
			runtime.WithOnResumeClaimed(func() {
				close(claimed)
				r.releaseWarm(context.WithoutCancel(ctx), msg, since, warmContinued)
			}),
		}
		// The delivery's places (keys, gateways): re-asserted at the
		// continuation's claim — a pause holds none of them.
		if g := capacityGuardFrom(ctx); g != nil {
			opts = append(opts, runtime.WithResumeClaimGuard(g.warmClaimGuard))
		}
		cont := next(opts...)
		r.registerRunEngine(msg.RunID, cont)
		contErr := cont.ResumeWithHostInputs(ctx, msg.RunID, cmd.Answers, cmd.HostInputs)
		didClaim := false
		select {
		case <-claimed:
			didClaim = true
		default:
			// Refused before its claim: nothing was written, the run still
			// waits — the server resumes it cold. The held sandbox, never
			// adopted, is parked like any hold.
			reason := "refused before its claim"
			if contErr != nil {
				reason = contErr.Error()
			}
			reply(queue.WarmReply{Outcome: queue.WarmRefused, Error: reason})
		}
		if left := cont.UnadoptedSandbox(); left != nil {
			if didClaim {
				// Claimed, then failed before it adopted the sandbox: the
				// run is the continuation's, and its error decides the
				// delivery. The sandbox it never adopted goes down with it.
				reply(queue.WarmReply{Outcome: queue.WarmRefused, Error: fmt.Sprintf("the continuation failed after its claim: %v", contErr)})
				cont.TeardownHeldSandbox(context.WithoutCancel(ctx), left)
				return cont, contErr
			}
			return cont, r.parkWarm(ctx, msg, cont, left, since, warmWake{outcome: warmRefused, cancelled: ctx.Err() != nil})
		}
		engine, runErr = cont, contErr
	}
}

// parkWarm ends a hold without its continuation: the held sandbox's teardown
// on behalf of engine (export, bank, shutdown — a pause's before ADR-183),
// the hold cleared, and the delivery's outcome: a pause, or the cancel that
// ended it.
func (r *Runner) parkWarm(ctx context.Context, msg *queue.RunMessage, engine *runtime.Engine, held *runtime.HeldSandbox, since time.Time, wake warmWake) error {
	outcome := wake.outcome
	result := runtime.ErrRunPaused
	if wake.cancelled {
		outcome = warmSuperseded
		if errors.Is(context.Cause(ctx), runtime.ErrRunCancelled) {
			outcome, result = warmCancelled, runtime.ErrRunCancelled
		}
	}
	if outcome == warmCancelled {
		result = runtime.ErrRunCancelled
	}
	engine.TeardownHeldSandbox(context.WithoutCancel(ctx), held)
	r.releaseWarm(context.WithoutCancel(ctx), msg, since, outcome)
	if wake.parkReply != nil {
		wake.parkReply(queue.WarmReply{Outcome: queue.WarmParked})
	}
	r.cfg.Logger.Info("runner: run %s parked after %s warm (%s)", msg.RunID, time.Since(since).Round(time.Second), outcome)
	return result
}

// releaseWarm records how a hold ended: the hold cleared (a continuation's
// claim already did), the event, the metrics.
func (r *Runner) releaseWarm(ctx context.Context, msg *queue.RunMessage, since time.Time, outcome string) {
	idCtx := store.WithIdentity(ctx, msg.TenantID, msg.OwnerID)
	if outcome != warmContinued {
		if err := store.AsWarmHoldStore(r.cfg.Store).ClearWarmHold(idCtx, msg.RunID, since); err != nil {
			r.cfg.Logger.Warn("runner: run %s: clear its warm hold: %v — it expires at its until", msg.RunID, err)
		}
	}
	held := time.Since(since)
	r.emitWarm(idCtx, msg.RunID, store.EventRunWarmReleased, map[string]any{"outcome": outcome, "held_ms": held.Milliseconds()})
	if m := r.cfg.Metrics; m != nil {
		m.WarmHoldOutcomesTotal.WithLabelValues(outcome).Inc()
		m.WarmHoldSeconds.Observe(held.Seconds())
	}
}

func (r *Runner) emitWarm(ctx context.Context, runID string, typ store.EventType, data map[string]any) {
	ectx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := r.cfg.Store.AppendEvent(ectx, runID, store.Event{Type: typ, Data: data}); err != nil {
		r.cfg.Logger.Warn("runner: run %s: emit %s: %v", runID, typ, err)
	}
}

// warmDrained is closed once the runner drains.
func (r *Runner) warmDrained() <-chan struct{} {
	r.warmMu.Lock()
	defer r.warmMu.Unlock()
	if r.warmDrain == nil {
		r.warmDrain = make(chan struct{})
	}
	return r.warmDrain
}

// closeWarmDrain parks every hold of this runner: a draining runner keeps no
// run warm (ADR-183 point 6). Idempotent.
func (r *Runner) closeWarmDrain() {
	r.warmMu.Lock()
	defer r.warmMu.Unlock()
	if r.warmDrain == nil {
		r.warmDrain = make(chan struct{})
	}
	if !r.warmDrainClosed {
		close(r.warmDrain)
		r.warmDrainClosed = true
	}
}
