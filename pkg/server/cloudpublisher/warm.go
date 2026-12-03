package cloudpublisher

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Warm pauses (ADR-183), server side. Every answer to a paused run reaches
// SubmitResume; a run its runner holds warm is answered on its warm subject
// first, and continues in place on that runner. Anything else — no holder, a
// refusal, a timeout — resumes it cold as before, after asking the holder to
// let the run go, so the cold delivery does not wait on a held lease.
//
// Never twice: the warm continuation and the cold resume both claim the run
// by a compare-and-set on the same revision, and one loses. Never lost: the
// answer is either claimed and recorded by the holder (its reply says so) or
// carried by the cold resume.

const (
	// warmAnswerTimeout bounds the wait for a holder's reply: the claim and
	// the answers' record, on a runner that is idle by construction.
	warmAnswerTimeout = 10 * time.Second
	// warmParkTimeout bounds the wait for a holder's park reply.
	warmParkTimeout = 10 * time.Second
	// warmFlipRetries bounds the cold flip's retries after a warm detour:
	// each follows a write that moved the revision, not the run (the
	// holder's hold clear), and is made only while the run is still the
	// judged pause.
	warmFlipRetries = 3
)

// warmParkSettle bounds how long a mutation of a paused run waits for its
// hold to clear: the park's teardown — the workspace export, the scratch's
// bank — usually takes seconds. warmPollEvery is its re-read of the run.
var (
	warmParkSettle = 60 * time.Second
	warmPollEvery  = 250 * time.Millisecond
)

// warmJudged is the pause instance a warm answer was sent for: its
// interaction, and the seq of the run_paused event that opened it — read
// from the hold, in the same document the answer was judged against. Every
// claim of the pause emits a run_resumed after that event, so one past it
// means the run left this instance — even when it waits again on the same
// interaction, as a review gate's next turn does.
type warmJudged struct {
	interaction string
	pauseSeq    int64
}

// tryWarmResume answers a run held warm on its holder. handled true ends the
// resume: nil when the run continued in place, an error when the answer's
// outcome cannot be known. handled false leaves it to the cold path; judged,
// when set, is the pause instance the answer was sent for — the cold path
// then resumes that instance or refuses, never one the run reached since.
func (p *Publisher) tryWarmResume(ctx context.Context, spec runview.ResumeSpec) (handled bool, judged *warmJudged, err error) {
	if p.warmRun == nil || spec.Force || spec.Frozen != nil || spec.Automatic || spec.AcceptScratchLoss {
		return false, nil, nil
	}
	// The judged document, through the one door (ADR-181 D8): every later
	// read of this run below is made under its binding, so a run born again
	// under the same ID is refused, never taken for the pause judged here.
	ctx, prior, err := store.ObserveRun(ctx, p.store, spec.RunID)
	if err != nil || !prior.WarmHoldLive(time.Now()) {
		return false, nil, nil
	}
	identity := store.LeaseIdentity{TenantID: prior.TenantID, Pool: prior.RunnerPool}
	exact, interaction := false, ""
	if cp := prior.Checkpoint; cp != nil {
		exact, interaction = len(cp.BackendPermissionInput) != 0, cp.InteractionID
	}
	judgedPause := &warmJudged{interaction: interaction, pauseSeq: prior.WarmHold.PauseSeq}
	if !warmCarries(spec) {
		// Resumed cold to carry what the warm path cannot: the holder lets
		// the run go first, so the cold delivery meets no held lease. Its
		// park clears the hold after this returns, so the cold flip is bound
		// to this pause too, and retried past that clear.
		p.letWarmGo(ctx, spec.RunID, identity)
		return false, judgedPause, nil
	}
	if spec.ExpectedStatus != "" && prior.Status != spec.ExpectedStatus {
		return false, nil, nil
	}
	// The cold path's own checks before its claim, on the document the
	// continuation binds to: a refusal leaves the run to the cold path,
	// which refuses it in its own words.
	if runtime.CheckApprovalReplay(prior) != nil || spec.ExpectOrigin.Verify(prior) != nil || runview.CheckResumeAdmitted(prior, spec.Admitted) != nil {
		return false, nil, nil
	}
	if delegate.CheckApprovalAnswer(spec.Answers, exact, interaction) != nil {
		return false, nil, nil
	}
	// A team moved to another runner pool resumes nowhere it launched: the
	// cold path refuses it by name (a pool move is a new launch).
	if p.resumePoolRefusal(ctx, prior) != nil {
		return false, nil, nil
	}
	// Every warm answer carries a receipt — the surface's, or one minted
	// here — which the continuation stamps on its run_resumed: what tells
	// this answer's continuation from any other when its reply is lost.
	receipt := spec.ReceiptID
	if receipt == "" {
		receipt = "warm-" + uuid.NewString()
	}
	reply, err := p.warmRun(ctx, spec.RunID, queue.WarmCommand{
		Kind: queue.WarmAnswer, Answers: spec.Answers, HostInputs: spec.HostInputs,
		ReceiptID: receipt, ExpectedCASVersion: prior.CASVersion,
	}, identity, warmAnswerTimeout)
	if err == nil && reply.Outcome == queue.WarmContinued {
		p.logger.Info("cloudpublisher: run %s continues in place on runner %s", spec.RunID, prior.WarmHold.RunnerID)
		return true, nil, nil
	}
	// No reply the holder chose (a timeout, a transport error): the holder
	// may have continued the run and lost its reply. Its receipt on a
	// run_resumed says it did; a run untouched since the answer was read
	// says it did not, and resumes cold; anything else is unknown — the run
	// may even have paused again at another gate, which this answer must
	// never reach.
	if err != nil && !errors.Is(err, natsq.ErrWarmNoHolder) {
		applied, aerr := p.warmReceiptApplied(ctx, spec.RunID, receipt, judgedPause.pauseSeq)
		if aerr != nil {
			return true, nil, fmt.Errorf("cloudpublisher: run %s: the answer's outcome is unknown — its warm holder did not reply (%v) and its receipt could not be read (%v); reload the run before answering again", spec.RunID, err, aerr)
		}
		if applied {
			p.logger.Warn("cloudpublisher: run %s: its warm holder's reply was lost (%v), and its run_resumed carries the answer's receipt — continued in place", spec.RunID, err)
			return true, nil, nil
		}
		_, cur, lerr := store.ObserveRun(ctx, p.store, spec.RunID)
		if lerr != nil || p.leftJudgedPause(ctx, cur, judgedPause) != nil {
			return true, nil, fmt.Errorf("cloudpublisher: run %s: the answer's outcome is unknown — its warm holder did not reply (%v) and the run left the pause this answer was for; reload the run before answering again", spec.RunID, err)
		}
	}
	why := reply.Error
	if err != nil {
		why = err.Error()
	}
	p.logger.Info("cloudpublisher: run %s resumes cold — its warm holder did not continue it: %s", spec.RunID, why)
	if !errors.Is(err, natsq.ErrWarmNoHolder) {
		p.letWarmGo(ctx, spec.RunID, identity)
	}
	return false, judgedPause, nil
}

// letWarmGo asks a run's warm holder to park it, so a cold resume's
// delivery does not wait on its held lease. Best-effort: a holder that does
// not hear it parks when it sees the run move.
func (p *Publisher) letWarmGo(ctx context.Context, runID string, identity store.LeaseIdentity) {
	if _, err := p.warmRun(ctx, runID, queue.WarmCommand{Kind: queue.WarmPark, Reason: "cold_resume"}, identity, warmParkTimeout); err != nil && !errors.Is(err, natsq.ErrWarmNoHolder) {
		p.logger.Warn("cloudpublisher: run %s: ask its warm holder to let it go: %v — the hold ends when the holder sees the run move", runID, err)
	}
}

// claimsSince reads the run_resumed events past the run_paused event at
// pauseSeq: the claims of that pause and of any pause after it. A range read
// from the pause on — an index range on Mongo, and nothing an events TTL has
// reached.
func (p *Publisher) claimsSince(ctx context.Context, runID string, pauseSeq int64) ([]*store.Event, error) {
	events, err := p.store.LoadEventsRange(ctx, runID, pauseSeq+1, 0, 0)
	if err != nil {
		return nil, err
	}
	var claims []*store.Event
	for _, ev := range events {
		if ev.Type == store.EventRunResumed {
			claims = append(claims, ev)
		}
	}
	return claims, nil
}

// leftJudgedPause says why r is no longer the pause instance j: another
// status, another interaction, or a claim of it. Nil when r still waits on
// it. Claims it cannot read are a refusal, never a guess.
func (p *Publisher) leftJudgedPause(ctx context.Context, r *store.Run, j *warmJudged) error {
	if r.Status != store.RunStatusPausedWaitingHuman || r.Checkpoint == nil || r.Checkpoint.InteractionID != j.interaction {
		return fmt.Errorf("the run is %s, no longer paused at the interaction the answer was for", r.Status)
	}
	claims, err := p.claimsSince(ctx, r.ID, j.pauseSeq)
	if err != nil {
		return fmt.Errorf("its claims since the pause could not be read: %w", err)
	}
	if len(claims) != 0 {
		return fmt.Errorf("the pause the answer was for was claimed (run_resumed at seq %d), and the run waits again on the same interaction", claims[0].Seq)
	}
	return nil
}

// warmReceiptApplied reports whether a claim of the pause at pauseSeq, or of
// one after it, carries receipt.
func (p *Publisher) warmReceiptApplied(ctx context.Context, runID, receipt string, pauseSeq int64) (bool, error) {
	claims, err := p.claimsSince(ctx, runID, pauseSeq)
	if err != nil {
		return false, err
	}
	for _, ev := range claims {
		if r, _ := ev.Data["receipt_id"].(string); r == receipt {
			return true, nil
		}
	}
	return false, nil
}

// warmCarries reports whether a warm continuation honours everything the
// resume states: it carries the answers, the host inputs and the receipt,
// nothing else. A resume that restates a budget, a codemode bound or another
// launch override resumes cold, which applies and persists it — the next
// answer can then go warm again.
func warmCarries(spec runview.ResumeSpec) bool {
	return (spec.Budget == nil || *spec.Budget == ir.BudgetOverrides{}) && spec.CodemodeBounds == nil && spec.Codemode == "" &&
		spec.LoopBudgetGuard == "" && spec.Supervisors == "" && spec.AutoMemory == "" && spec.AmbientContext == "" && spec.Timeout == 0
}

// ParkWarmHold makes the runner that holds runID warm park it — scratch
// banked, sandbox and slot freed — and waits until its hold is cleared: what
// a mutation of a paused run (a rewind) needs, the run then at rest as a
// pause was before ADR-183. A run nobody holds returns at once. A hold that
// does not clear in time is runview.ErrRunHeldWarm: the caller says so,
// rather than mutate a run a live sandbox still serves.
func (p *Publisher) ParkWarmHold(ctx context.Context, runID string) error {
	ctx, r, err := store.ObserveRun(ctx, p.store, runID)
	if err != nil {
		return fmt.Errorf("cloudpublisher: load run %s: %w", runID, err)
	}
	if !r.WarmHoldLive(time.Now()) {
		return nil
	}
	identity := store.LeaseIdentity{TenantID: r.TenantID, Pool: r.RunnerPool}
	// park asks the holder of the hold taken at since; a hold no runner
	// answers for, on a run whose lease nobody holds, is a dead runner's —
	// cleared here, the run at rest since its runner died.
	park := func(since time.Time) error {
		if p.warmRun == nil {
			return nil
		}
		_, err := p.warmRun(ctx, runID, queue.WarmCommand{Kind: queue.WarmPark, Reason: "mutation"}, identity, warmParkTimeout)
		switch {
		case errors.Is(err, natsq.ErrWarmNoHolder):
			if p.runLocked == nil {
				return nil
			}
			locked, lerr := p.runLocked(ctx, runID)
			if lerr != nil || locked {
				return nil
			}
			if store.AsWarmHoldStore(p.store) != nil {
				return store.AsWarmHoldStore(p.store).ClearWarmHold(ctx, runID, since)
			}
		case err != nil:
			p.logger.Warn("cloudpublisher: run %s: ask its warm holder to park it: %v", runID, err)
		}
		return nil
	}
	since := r.WarmHold.Since
	if err := park(since); err != nil {
		return fmt.Errorf("cloudpublisher: clear the dead hold of run %s: %w", runID, err)
	}
	deadline := time.Now().Add(warmParkSettle)
	for {
		_, cur, err := store.ObserveRun(ctx, p.store, runID)
		if err != nil {
			return fmt.Errorf("cloudpublisher: re-read run %s while its hold clears: %w", runID, err)
		}
		if !cur.WarmHoldLive(time.Now()) {
			return nil
		}
		if !cur.WarmHold.Since.Equal(since) {
			// The run continued and paused again under a new hold: that
			// hold is parked too, before the mutation may proceed.
			since = cur.WarmHold.Since
			if err := park(since); err != nil {
				return fmt.Errorf("cloudpublisher: clear the dead hold of run %s: %w", runID, err)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: run %s is still held warm by runner %s after %s — retry once its park lands", runview.ErrRunHeldWarm, runID, cur.WarmHold.RunnerID, warmParkSettle)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(warmPollEvery):
		}
	}
}

// SetWarmRunForTesting replaces the warm subject's sender.
func (p *Publisher) SetWarmRunForTesting(fn func(ctx context.Context, runID string, cmd queue.WarmCommand, admitted store.LeaseIdentity, timeout time.Duration) (queue.WarmReply, error)) {
	p.warmRun = fn
}
