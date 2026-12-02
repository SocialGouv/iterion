package cloudpublisher

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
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
)

// warmParkSettle bounds how long a mutation of a paused run waits for its
// hold to clear: the park's teardown — the workspace export, the scratch's
// bank — usually takes seconds. warmPollEvery is its re-read of the run.
var (
	warmParkSettle = 60 * time.Second
	warmPollEvery  = 250 * time.Millisecond
)

// tryWarmResume answers a run held warm on its holder. It reports whether
// the run continued in place; false leaves the resume to the cold path,
// which judges the run again from its own read.
func (p *Publisher) tryWarmResume(ctx context.Context, spec runview.ResumeSpec) bool {
	if p.warmRun == nil || spec.Force || spec.Frozen != nil || spec.Automatic || spec.AcceptScratchLoss {
		return false
	}
	prior, err := p.store.LoadRun(ctx, spec.RunID)
	if err != nil || !prior.WarmHoldLive(time.Now()) {
		return false
	}
	if spec.ExpectedStatus != "" && prior.Status != spec.ExpectedStatus {
		return false
	}
	// The cold path's own checks before its claim, on the document the
	// continuation binds to: a refusal leaves the run to the cold path,
	// which refuses it in its own words.
	if runtime.CheckApprovalReplay(prior) != nil || spec.ExpectOrigin.Verify(prior) != nil || runview.CheckResumeAdmitted(prior, spec.Admitted) != nil {
		return false
	}
	exact, interaction := false, ""
	if cp := prior.Checkpoint; cp != nil {
		exact, interaction = len(cp.BackendPermissionInput) != 0, cp.InteractionID
	}
	if delegate.CheckApprovalAnswer(spec.Answers, exact, interaction) != nil {
		return false
	}
	identity := store.LeaseIdentity{TenantID: prior.TenantID, Pool: prior.RunnerPool}
	reply, err := p.warmRun(ctx, spec.RunID, queue.WarmCommand{
		Kind: queue.WarmAnswer, Answers: spec.Answers, HostInputs: spec.HostInputs,
		ReceiptID: spec.ReceiptID, ExpectedCASVersion: prior.CASVersion,
	}, identity, warmAnswerTimeout)
	if err == nil && reply.Outcome == queue.WarmContinued {
		p.logger.Info("cloudpublisher: run %s continues in place on runner %s", spec.RunID, prior.WarmHold.RunnerID)
		return true
	}
	why := reply.Error
	if err != nil {
		why = err.Error()
	}
	p.logger.Info("cloudpublisher: run %s resumes cold — its warm holder did not continue it: %s", spec.RunID, why)
	if !errors.Is(err, natsq.ErrWarmNoHolder) {
		if _, perr := p.warmRun(ctx, spec.RunID, queue.WarmCommand{Kind: queue.WarmPark, Reason: "cold_resume"}, identity, warmParkTimeout); perr != nil && !errors.Is(perr, natsq.ErrWarmNoHolder) {
			p.logger.Warn("cloudpublisher: run %s: ask its warm holder to let it go: %v — the hold ends when the holder sees the run move", spec.RunID, perr)
		}
	}
	return false
}

// ParkWarmHold makes the runner that holds runID warm park it — scratch
// banked, sandbox and slot freed — and waits until its hold is cleared: what
// a mutation of a paused run (a rewind) needs, the run then at rest as a
// pause was before ADR-183. A run nobody holds returns at once. A hold that
// does not clear in time is runview.ErrRunHeldWarm: the caller says so,
// rather than mutate a run a live sandbox still serves.
func (p *Publisher) ParkWarmHold(ctx context.Context, runID string) error {
	r, err := p.store.LoadRun(ctx, runID)
	if err != nil {
		return fmt.Errorf("cloudpublisher: load run %s: %w", runID, err)
	}
	if !r.WarmHoldLive(time.Now()) {
		return nil
	}
	since := r.WarmHold.Since
	if p.warmRun != nil {
		identity := store.LeaseIdentity{TenantID: r.TenantID, Pool: r.RunnerPool}
		if _, err := p.warmRun(ctx, runID, queue.WarmCommand{Kind: queue.WarmPark, Reason: "mutation"}, identity, warmParkTimeout); err != nil && !errors.Is(err, natsq.ErrWarmNoHolder) {
			p.logger.Warn("cloudpublisher: run %s: ask its warm holder to park it: %v", runID, err)
		}
	}
	deadline := time.Now().Add(warmParkSettle)
	for {
		cur, err := p.store.LoadRun(ctx, runID)
		if err != nil {
			return fmt.Errorf("cloudpublisher: re-read run %s while its hold clears: %w", runID, err)
		}
		if !cur.WarmHoldLive(time.Now()) || !cur.WarmHold.Since.Equal(since) {
			return nil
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
