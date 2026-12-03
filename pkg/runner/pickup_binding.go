package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The run a delivery picked up (ADR-181 D8, Exact P5c). The pickup observes
// the run through store.ObserveRun before its first load and keeps the run
// data binding it observed on the delivery's context; every later read the
// runner makes of that run in the same delivery is made under that binding
// (readRun), so a run deleted and born again under its ID mid-delivery is
// refused with store.ErrRunDataIdentityChanged, never read as the run this
// delivery picked up.
//
// The binding rides the context under a key of this package, not under the
// store's own binding: the store compares its binding on every write, and the
// engine's context, its subbot children's included, carries no data binding
// until the runtime binds its own. Only the runner's reads apply it
// (runReadContext).
//
// A binding the context already carries when the pickup observes the run —
// what a queue message carrying its run's header binds — is compared with the
// observation, never replaced: a successor born under the same ID is then
// refused at the pickup itself.

type pickedRunKey struct{}

// withPickedRun returns ctx carrying b, the binding of the run its delivery
// picked up.
func withPickedRun(ctx context.Context, b store.RunDataBinding) context.Context {
	return context.WithValue(ctx, pickedRunKey{}, b)
}

// pickedRunFrom returns the binding of the run ctx's delivery picked up.
func pickedRunFrom(ctx context.Context) (store.RunDataBinding, bool) {
	b, ok := ctx.Value(pickedRunKey{}).(store.RunDataBinding)
	return b, ok && b.Header().RunID != ""
}

// carryPickedRun returns dst carrying the picked-run binding src carries: a
// detached context built for one of the delivery's store calls keeps the
// binding its reads compare.
func carryPickedRun(dst, src context.Context) context.Context {
	if b, ok := pickedRunFrom(src); ok {
		return withPickedRun(dst, b)
	}
	return dst
}

// runReadContext returns the context a read of run id is made under. A read
// of the run the delivery picked up is bound to the picked binding: a binding
// or a value format ctx carries for that run is compared with it, one ctx
// carries for another run (a subbot child's format, read beside its parent)
// is dropped from the read. A read of any other run is a fresh read: the
// binding and format ctx carries for another run are dropped, its own are
// kept and compared by the door.
func runReadContext(ctx context.Context, id string) (context.Context, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: runner: nil context reading run %s", store.ErrRunDataBindingRequired, id)
	}
	if carriesAnotherRun(ctx, id) {
		ctx = store.WithoutRunDataBinding(ctx)
	}
	picked, ok := pickedRunFrom(ctx)
	if !ok || picked.Header().RunID != id {
		return ctx, nil
	}
	return store.WithRunDataBinding(ctx, picked)
}

// carriesAnotherRun reports whether ctx carries a run data binding or a value
// format intent for a run other than id.
func carriesAnotherRun(ctx context.Context, id string) bool {
	if b, ok := store.RunDataBindingFrom(ctx); ok && b.Header().RunID != id {
		return true
	}
	_, err := store.ValueFormatForWrite(ctx, id)
	return errors.Is(err, store.ErrValueFormatChanged)
}

// readRun reads run id through store.ObserveRun under runReadContext: the run
// the delivery picked up is read under the binding its pickup observed, any
// other run is observed afresh. The bound context ObserveRun returns stays
// here: the runner's writes and the engine's context carry no data binding.
func readRun(ctx context.Context, runs store.RunStore, id string) (*store.Run, error) {
	_, run, err := readRunBound(ctx, runs, id)
	return run, err
}

// readRunBound is readRun that also returns the context ObserveRun bound to
// the incarnation it read. A further read of the same run in the same step
// (its events) is made under that context, so it compares the incarnation it
// reaches with the one the run was read from. Writes never take it.
func readRunBound(ctx context.Context, runs store.RunStore, id string) (context.Context, *store.Run, error) {
	rctx, err := runReadContext(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	return store.ObserveRun(rctx, runs, id)
}

// incarnationChanged reports whether err says the run reading now is another
// incarnation than the one this delivery picked up: the run was deleted and
// born again under its ID.
func incarnationChanged(err error) bool {
	return errors.Is(err, store.ErrRunDataIdentityChanged)
}

// incarnationChangedStatus is the final status of a delivery dropped because
// its run was born again under its ID after the pickup observed it.
const incarnationChangedStatus = "incarnation_changed"

// incarnationChangedOutcome drops a delivery whose run was born again under
// its ID after the pickup observed it: the successor carries its own
// delivery, and nothing of this one may act on it.
func incarnationChangedOutcome(msg *queue.RunMessage, err error) preconditionOutcome {
	return preconditionOutcome{
		finalStatus: incarnationChangedStatus,
		op:          "ack-incarnation-changed",
		action:      actionAck,
		level:       logWarn,
		logFmt:      "runner: run %s was deleted and born again under its ID since this delivery picked it up (%v) — dropping the delivery; the successor carries its own",
		logArgs:     []any{msg.RunID, err},
	}
}

// unservedRunData reports whether err is a store's refusal to serve a run's
// data in this binary: a protocol or a value format it does not support, or
// one whose storage capability it was not compiled with (a protocol-1 run on
// a build without iterion_exact). The run is intact; a runner that can serve
// it can take it.
func unservedRunData(err error) bool {
	return errors.Is(err, store.ErrRunDataCapability) ||
		errors.Is(err, store.ErrUnsupportedRunDataProtocol) ||
		errors.Is(err, store.ErrUnsupportedValueFormat) ||
		errors.Is(err, store.ErrValueFormatCapability)
}

// unservedRunDataNakDelay spaces the re-offers of a delivery whose run this
// runner cannot serve. The cure is a runner that can (another build of the
// fleet, a rollout finishing), not this one retrying: a bare Nak would spend
// the delivery budget on the same refusal within seconds.
var unservedRunDataNakDelay = 2 * time.Minute

// unservedRunDataOutcome leaves a delivery whose run this runner cannot
// serve to a runner that can: re-offered after unservedRunDataNakDelay, and
// archived on the DLQ on its last permitted attempt. Never terminated, and
// the run is never written: its status stays what its owner left.
func unservedRunDataOutcome(msg *queue.RunMessage, err error) preconditionOutcome {
	park := preconditionOutcome{
		finalStatus: "run_data_unserved_parked",
		op:          "park-run-data-unserved",
		level:       logError,
		logFmt:      "runner: run %s: this runner cannot serve the run's data (%v) and this is the last permitted delivery — archiving it on the DLQ, the run unchanged",
		logArgs:     []any{msg.RunID, err},
		archive:     err,
	}
	return preconditionOutcome{
		finalStatus:    "run_data_unserved",
		op:             "nak-run-data-unserved",
		action:         actionNakDelayed,
		delay:          unservedRunDataNakDelay,
		level:          logWarn,
		logFmt:         "runner: run %s: this runner cannot serve the run's data (%v) — leaving it to a runner that can, re-offered in %s",
		logArgs:        []any{msg.RunID, err, unservedRunDataNakDelay},
		onLastDelivery: &park,
	}
}

// dispatchPickup dispatches a pre-lock outcome that does not proceed: an
// outcome carrying an archive cause is parked on the DLQ with the run left
// unchanged (archiveUnservedDelivery), every other one takes its action.
func (r *Runner) dispatchPickup(msg *queue.RunMessage, delivery jsDelivery, out preconditionOutcome, logger *iterlog.Logger) {
	if out.archive != nil {
		r.archiveUnservedDelivery(msg, delivery, logger, out.archive)
		return
	}
	dispatchPrecondition(logger, delivery, out, msg.RunID)
}

// archiveUnservedDelivery retains a delivery whose run this runner cannot
// serve, once the queue would re-offer it no more: a copy goes to the DLQ for
// a replay on a runner that can serve it, and the run is not written — no
// status, no event: a runner that cannot read its data has no business
// writing it. A confirmed copy acknowledges the delivery. A copy the DLQ did
// not confirm (it may have landed, its PubAck lost) naks it: the delivery is
// not claimed handled, and the log says the copy is unconfirmed.
func (r *Runner) archiveUnservedDelivery(msg *queue.RunMessage, delivery jsDelivery, logger *iterlog.Logger, cause error) {
	reason := fmt.Sprintf("run data this runner cannot serve after %d deliveries: %v; run state unchanged — replay this delivery once a runner that serves it runs (an iterion_exact build for a protocol-1 run)", delivery.NumDelivered(), cause)
	if err := r.publishDeliveryArchive(delivery, reason); err != nil {
		logger.Error("runner: run %s: the DLQ did not confirm the archive of a delivery this runner cannot serve: %v — a DLQ copy may or may not exist and the queue re-offers nothing past this last delivery: inspect the DLQ, then replay the copy or resume the run on a runner that serves it", msg.RunID, err)
		nakTerminal(logger, delivery, "nak-run-data-unserved-archive-unconfirmed", msg.RunID)
		return
	}
	logger.Warn("runner: run %s: delivery archived on the DLQ for a runner that can serve it; the run is unchanged", msg.RunID)
	ackTerminal(logger, delivery, "ack-run-data-unserved-archived", msg.RunID)
}
