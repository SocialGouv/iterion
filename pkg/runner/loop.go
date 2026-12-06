// Package runner implements the cloud-mode iterion runner pod. It
// pulls RunMessages from the NATS JetStream queue, claims a
// distributed lease, hydrates the workflow IR, and executes runs
// against the Mongo+S3 store.
//
// One runner pod handles one in-flight run at a time (its fetch loop
// is sequential; the shared consumer's MaxAckPending caps fleet-wide
// in-flight deliveries); horizontal scale
// comes from spawning more pods (KEDA scales on lag — see plan §F
// T-36 runner-keda-scaledobject.yaml).
//
// Cloud-ready plan §F (T-27, T-28, T-29).
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/SocialGouv/iterion/pkg/internal/appinfo"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/backend/mcp"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/backend/tool"
	"github.com/SocialGouv/iterion/pkg/botregistry"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/cloud/metrics"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/credpool"
	"github.com/SocialGouv/iterion/pkg/credusage"
	"github.com/SocialGouv/iterion/pkg/dispatcher/native"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/errtrack"
	"github.com/SocialGouv/iterion/pkg/eventbus"
	gitlib "github.com/SocialGouv/iterion/pkg/git"
	"github.com/SocialGouv/iterion/pkg/hostmcp"
	"github.com/SocialGouv/iterion/pkg/knowledge"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/notify"
	"github.com/SocialGouv/iterion/pkg/orgusage"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/retrycoord"
	"github.com/SocialGouv/iterion/pkg/retrypolicy"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/runtime/recovery"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/sandbox"
	"github.com/SocialGouv/iterion/pkg/scripthost"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/supervise"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/usagecap"
)

const tracerName = "github.com/SocialGouv/iterion/pkg/runner"

// logDeliveryErr surfaces failures from delivery state transitions
// (Ack / Nak / Term) that the caller can't propagate. A missed Term
// leaves a malformed or forged message looping in the queue; a missed
// Nak leaves a transient failure stuck until ack-wait; a missed Ack
// can cause a successful run to redeliver. Without surfacing these,
// the operator has no breadcrumb to chase.
func logDeliveryErr(logger *iterlog.Logger, op, runID string, err error) {
	if err == nil {
		return
	}
	logger.Warn("runner: %s for %s: %v", op, runID, err)
}

// ackTerminal performs delivery.Ack and surfaces the error via
// logDeliveryErr. The triple `logDeliveryErr(logger, op, runID,
// delivery.Ack())` recurs on every ack-and-return path in processOne;
// this helper is the single point that pairs the action with its
// breadcrumb.
// jsDelivery is the slice of *natsq.Delivery the admission, lock and
// terminal-dispatch helpers touch — an interface so those decisions are
// unit-testable without a JetStream message.
type jsDelivery interface {
	Ack() error
	Nak() error
	NakWithDelay(delay time.Duration) error
	Term() error
	NumDelivered() int
}

func ackTerminal(logger *iterlog.Logger, delivery jsDelivery, op, runID string) {
	logDeliveryErr(logger, op, runID, delivery.Ack())
}

// nakTerminal performs delivery.Nak and surfaces the error via
// logDeliveryErr. Use for transient failures where JetStream
// redelivery is the safety net (lock held, store transient, heartbeat
// loss, generic engine failure).
func nakTerminal(logger *iterlog.Logger, delivery jsDelivery, op, runID string) {
	logDeliveryErr(logger, op, runID, delivery.Nak())
}

// termTerminal performs delivery.Term and surfaces the error via
// logDeliveryErr. Use for poisoned/forged messages whose redelivery
// would loop forever (decode failure, run-not-found, tenant
// mismatch, DLQ-parked).
func termTerminal(logger *iterlog.Logger, delivery jsDelivery, op, runID string) {
	logDeliveryErr(logger, op, runID, delivery.Term())
}

// deliveryAction selects which JetStream state transition (Ack / Nak
// / Term) a terminal outcome warrants.
type deliveryAction int

const (
	actionAck deliveryAction = iota
	actionNak
	actionTerm
	// actionNakDelayed re-offers the delivery after preconditionOutcome.delay
	// — the under-lock adoption's answer to a running doc younger than the
	// staleness floor, so the remaining deliveries are not burnt inside it.
	actionNakDelayed
)

// logLevel mirrors the three log channels processOne uses for its
// terminal messages so a returned outcome carries enough metadata for
// the caller to log without the helper itself touching a logger.
type logLevel int

const (
	logInfo logLevel = iota
	logWarn
	logError
)

// preconditionOutcome describes the result of the pre-execution
// gauntlet (decode + pre-lock observation + tenant validation). When
// proceed is true the caller continues to lock + execute with the
// loaded preRun; otherwise action + finalStatus + op tell the caller
// which terminal transition to perform on the delivery.
type preconditionOutcome struct {
	proceed bool
	preRun  *store.Run
	// picked is the run data binding the pickup observed (store.ObserveRun):
	// the delivery's later reads of its run are made under it (readRun).
	// Set by resolveDeliveryPreconditions whenever the observation read the
	// run.
	picked store.RunDataBinding
	// archive, when set, parks the delivery on the DLQ with the run left
	// unchanged instead of taking action (dispatchPickup): the cause is a
	// run this runner cannot serve, on the delivery's last permitted attempt.
	archive error
	// skippedRetry, when set, is the failure code that made this delivery
	// a deliberate DROP rather than a resume. The caller records it on the
	// run's timeline: without it a failed_resumable row whose redelivery
	// was dropped on purpose reads like one still waiting for a pod.
	skippedRetry store.FailureCode
	skippedCause string
	finalStatus  string
	op           string // for logDeliveryErr
	action       deliveryAction
	delay        time.Duration // actionNakDelayed only
	level        logLevel
	logFmt       string
	logArgs      []any
	// onLastDelivery replaces this disposition on the delivery's last
	// permitted attempt (lastDeliveryDisposition): a re-offer there would
	// re-offer nothing.
	onLastDelivery *preconditionOutcome
}

// execOutcome describes the result of classifying engine.Run's
// error (or success). The caller takes action based on it. The
// terminal-DLQ branch is intentionally NOT modelled here because it
// has side effects (PublishDLQ + UpdateRunStatusIf); the caller
// inspects the trigger conditions before invoking classifyExecResult.
type execOutcome struct {
	finalStatus string
	op          string
	action      deliveryAction
	delay       time.Duration // actionNakDelayed only
	level       logLevel
	logFmt      string
	logArgs     []any
}

// isNakAction reports whether a delivery action hands the message back to
// JetStream for redelivery — immediately or after a delay. Every consumer
// that reasons about "will this run come back on its own" (the pool lease
// report, the continuation promote, the outcome side effects) must read
// the two the same way: a delayed Nak is still a Nak.
func isNakAction(a deliveryAction) bool {
	return a == actionNak || a == actionNakDelayed
}

// sandboxSetupTimeoutNakDelay spaces the redeliveries of a run whose
// sandbox setup phase timed out. The stall is infrastructure catching its
// breath (a stuck kubectl-exec pipe, a rescheduled apiserver, a copy the
// pod cannot finish in the phase budget); a bare Nak re-offers within
// seconds, so a copy that ALWAYS stalls burns the whole delivery budget
// as back-to-back pods (8 × the 15-minute phase budget ≈ 2 hours) before
// the DLQ park, and nothing on the run's timeline says so in between.
const sandboxSetupTimeoutNakDelay = 2 * time.Minute

// sandboxCapacityNakDelay spaces the redeliveries of a run whose sandbox
// pod never got placed. The cure is the cluster growing, not the pod
// retrying: the measured autoscaler cycle on a full fleet was a
// TriggeredScaleUp followed by a Ready node about two minutes later, plus
// the image pull on that cold node. Re-offering sooner just re-hits the
// same ceiling and spends a delivery for it.
const sandboxCapacityNakDelay = 3 * time.Minute

// attachmentsFetchNakDelay spaces the redeliveries of a run whose
// attachments the store did not hand over before the sandbox
// (ATTACHMENTS_UNFETCHABLE). A storage blip clears on the store's side; a
// bare Nak re-offers within seconds, spends every permitted delivery on the
// same blip, and the DLQ park then writes DLQ_PARKED over the code. The
// setup-timeout spacing is the same kind of wait.
const attachmentsFetchNakDelay = 2 * time.Minute

// resolveDeliveryPreconditions runs the pre-lock store gauntlet: the
// run's observation through store.ObserveRun (with its own short detached
// timeout context so a runner shutdown can't terminate a live delivery),
// which binds before its first load, and the status switch (which may
// mutate msg.Resume to convert a redelivered launch into a resume). It
// performs no Ack/Nak/Term and installs no defer — the caller acts on the
// returned outcome.
//
// ctx gives the observation the picked-run binding it carries (what a
// message carrying its run's header binds), never its cancellation: the
// binding is compared with the observation, so a successor born under the
// same ID is dropped, and a refusal nothing confirms re-offered
// (rebirthOutcome). Without one, a successor born between the observation's
// header and its load is re-offered: the redelivery observes the run afresh.
//
// A run whose data this runner cannot serve (unservedRunData: a protocol-1
// run on a build without iterion_exact) is left to a runner that can
// (unservedRunDataOutcome): re-offered, archived on the last permitted
// delivery, never terminated nor written.
//
// When outcome.proceed is true the caller continues with outcome.preRun
// (the loaded run document, guaranteed non-nil) and outcome.picked (the
// binding its later reads are made under). Otherwise the caller logs
// outcome.{level,logFmt,logArgs} and dispatches the outcome on the
// delivery (dispatchPickup) before returning.
//
// It never WRITES the run: this runs before the per-run lock, and the
// lock is the only liveness authority. A `running` doc proceeds as-is;
// whether it is an orphan is decided under the lock
// (adoptRunningUnderLock).
//
// Tenant validation is intentionally OUT of this helper: the failed-
// Term log message for a tenant mismatch is a security-shaped alarm
// (different message + ERROR level) that processOne raises inline so
// the helper stays focused on the routine status machinery.
func (r *Runner) resolveDeliveryPreconditions(ctx context.Context, msg *queue.RunMessage) preconditionOutcome {
	// Detach from runCtx: it descends from r.cancel(), so a Shutdown
	// firing between SubscribeCancel and this observation would yield
	// context.Canceled and Term a live delivery. The detached ctx
	// still carries tenant identity for the store filter, and the
	// picked-run binding ctx carries, if any.
	loadCtx, loadCancel := context.WithTimeout(
		store.WithIdentity(carryPickedRun(context.Background(), ctx), msg.TenantID, msg.OwnerID),
		5*time.Second)
	carriedBinding, carried := pickedRunFrom(ctx)
	carried = carried && carriedBinding.Header().RunID == msg.RunID
	observed, preRun, preErr := r.observePickup(loadCtx, msg.RunID)
	loadCancel()

	if identityRefused(preErr) {
		if carried {
			return r.rebirthOutcome(ctx, msg, preErr)
		}
		return preconditionOutcome{
			finalStatus: "incarnation_changed_during_observation",
			op:          "nak-incarnation-changed-during-observation",
			action:      actionNak,
			level:       logWarn,
			logFmt:      "runner: run %s was born again under its ID while this delivery observed it (%v) — naking, the redelivery observes it afresh",
			logArgs:     []any{msg.RunID, preErr},
		}
	}
	if unservedRunData(preErr) {
		return unservedRunDataOutcome(msg, preErr)
	}

	// Transient store errors (timeout) get Nak'd so the message
	// redelivers to a healthier runner; only persistent NotFound /
	// forged-message shapes warrant a Term.
	if preErr != nil && (errors.Is(preErr, context.DeadlineExceeded) || errors.Is(preErr, context.Canceled)) {
		return preconditionOutcome{
			finalStatus: "store_load_transient",
			op:          "nak-store-load-transient",
			action:      actionNak,
			level:       logWarn,
			logFmt:      "runner: pre-lock LoadRun %s transient: %v — naking",
			logArgs:     []any{msg.RunID, preErr},
		}
	}
	// A message whose run document we can't load is unsafe to execute:
	// either the publisher's SaveRun never landed (orphan publish), the
	// run was deleted out from under us, or the message is forged /
	// replayed against a runID that never belonged to this control plane.
	// In every case, terming the delivery is the conservative call —
	// re-delivery would just hit the same NotFound on the next runner.
	if preErr != nil || preRun == nil {
		return preconditionOutcome{
			finalStatus: "store_load_failed",
			op:          "term-store-load-failed",
			action:      actionTerm,
			level:       logError,
			logFmt:      "runner: run %s not found in store (err=%v) — terming",
			logArgs:     []any{msg.RunID, preErr},
		}
	}
	out := dispositionForStatus(msg, preRun)
	out.picked = observed
	return out
}

// observePickup observes run id through store.ObserveRun under the binding
// ctx's delivery carries, if any (runReadContext), and returns the binding
// the observation bound.
func (r *Runner) observePickup(ctx context.Context, id string) (store.RunDataBinding, *store.Run, error) {
	rctx, err := runReadContext(ctx, id)
	if err != nil {
		return store.RunDataBinding{}, nil, err
	}
	bound, run, err := store.ObserveRun(rctx, r.cfg.Store, id)
	if err != nil {
		return store.RunDataBinding{}, nil, err
	}
	observed, ok := store.RunDataBindingFrom(bound)
	if !ok {
		return store.RunDataBinding{}, nil, fmt.Errorf("%w: runner: the observation of run %s returned no binding", store.ErrRunDataBindingRequired, id)
	}
	return observed, run, nil
}

// dispositionForStatus is the status switch of the admission gauntlet,
// shared by the pre-lock pass and by the under-lock re-read of a running
// doc: the same status must mean the same thing wherever it is read. The
// decision is queue.Admit's — the one rule the DLQ replay refuses by too —
// and this maps it onto the delivery's disposition and its log.
//
// Redelivered launch messages can arrive after the first attempt
// already persisted resumable state (failed_resumable,
// paused_operator, or cancellation-with-checkpoint during shutdown).
// Re-running them through Engine.Run would be a poison loop because
// runResolveDoc refuses to restart non-queued statuses; convert the
// in-memory dispatch to Resume so JetStream redelivery actually uses
// the checkpoint it exists to protect. A pre-pickup user-cancelled run
// has no checkpoint and remains a stale delivery to ack/drop.
//
// `queued` is the one status runResolveDoc DOES restart, so it is the
// status where a redelivery from an earlier life of the run costs the
// most: the rule tells the message apart from the doc's current attempt
// (QueuedAt) and from its history (the checkpoint) before letting a
// launch through.
func dispositionForStatus(msg *queue.RunMessage, run *store.Run) preconditionOutcome {
	admission := queue.Admit(msg, run)
	switch admission.Drop {
	case queue.DropSupersededAttempt:
		return supersededOutcome(msg, run)
	case queue.DropExplicitResumeRequired:
		// A successful rewind deliberately parks at paused_operator, but an
		// old launch delivery must not turn that visible pause into a silent
		// replay of an edited workflow. The marker survives the explicit
		// resume's queued hand-off and is consumed only when that resume
		// claims running.
		return preconditionOutcome{
			finalStatus: string(run.Status),
			op:          "ack-explicit-resume-required",
			action:      actionAck,
			level:       logInfo,
			logFmt:      "runner: run %s was rewound — dropping stale delivery (explicit resume required to continue)",
			logArgs:     []any{msg.RunID},
		}
	case queue.DropCancelled:
		// Cancelled is terminal for a redelivery — checkpoint or not, resume
		// or not. Every cloud resume CASes the doc to queued BEFORE it
		// publishes, so a doc that reads cancelled here was cancelled AFTER
		// the publish: by an operator, or by stop-on-close. That decision
		// wins over the message (the runner itself never writes cancelled —
		// a drain or a lost lease parks failed_resumable), and this read is
		// the only barrier: the per-run NATS cancel is core NATS, lost when
		// no runner is subscribed yet. The checkpoint stays on the doc; an
		// operator's explicit resume re-queues it.
		//
		// A PR-closed cancel keeps its own line: the redelivered message
		// does not carry the cancel, so the reason on the doc is the only
		// signal that the PR is gone. store.EndedBecausePRClosed reads the
		// TYPED EndReason the cancel writes, and falls back to the message
		// for a document cancelled before that field existed — the prose is
		// a migration carrier here, never the protocol.
		if store.EndedBecausePRClosed(run) {
			return preconditionOutcome{
				finalStatus: "cancelled",
				op:          "ack-pr-closed-cancel",
				action:      actionAck,
				level:       logWarn,
				logFmt:      "runner: run %s is cancelled because its pull request closed or merged — dropping redelivery (resume=%v; nothing the review would say can matter now)",
				logArgs:     []any{msg.RunID, msg.Resume != nil},
			}
		}
		level := logInfo
		if msg.Resume != nil {
			// A queued resume overridden by a cancel is an operator-visible
			// decision, not routine housekeeping.
			level = logWarn
		}
		return preconditionOutcome{
			finalStatus: "cancelled",
			op:          "ack-cancelled",
			action:      actionAck,
			level:       level,
			logFmt:      "runner: run %s is cancelled (%q) — dropping delivery (resume=%v; an explicit operator resume re-queues it)",
			logArgs:     []any{msg.RunID, strings.TrimSpace(run.Error), msg.Resume != nil},
		}
	case queue.DropDeliberateFailure:
		// A run parked on a BOT-defined code refused deliberately: only an
		// operator changing something (a raised cap, a different --var)
		// can change the verdict, so synthesising a resume here re-runs
		// the guard against identical inputs, forever. The runner holds no
		// allow-list of its own — the ENGINE's vocabulary is the boundary,
		// so only a reserved (engine) code may be auto-resumed. The same
		// answer for an ENGINE code the shared classification calls
		// deterministic (pkg/retrypolicy): a compute expression, a schema
		// the output cannot meet, a credential the sealed bundle cannot
		// refresh. Being the engine's own vocabulary does not make a
		// verdict re-decidable — this arm is what turned each of the seven
		// redeliveries of run 01a07804 back into a run.
		code := run.FailureCode
		origin := "bot-defined"
		if code.Reserved() {
			origin = "deterministic"
		}
		return preconditionOutcome{
			finalStatus:  string(run.Status),
			op:           "ack-deliberate-failure",
			action:       actionAck,
			level:        logWarn,
			skippedRetry: code,
			skippedCause: strings.TrimSpace(run.Error),
			logFmt:       "runner: run %s is parked on the %s code %q — dropping the redelivery, NOT auto-resuming (the same step would fail identically; an operator resume with changed inputs re-queues it)",
			logArgs:      []any{msg.RunID, origin, code},
		}
	case queue.DropOperatorPausedHoldsCapacity:
		// The pause released the places this message's admission reserved:
		// resuming here would run the run on places nobody holds for it. The
		// operator's resume re-admits it.
		return preconditionOutcome{
			finalStatus: string(run.Status),
			op:          "ack-operator-paused-holds-capacity",
			action:      actionAck,
			level:       logWarn,
			logFmt:      "runner: run %s was paused by an operator and this delivery carries the capacity places its admission reserved — dropping it, NOT resuming (the pause released them; an operator resume re-admits the run)",
			logArgs:     []any{msg.RunID},
		}
	case queue.DropRetryArmed:
		// The retry sweeper owns the run's future: its re-admission resumes
		// it. A redelivery resuming it here would run beside that retry.
		return preconditionOutcome{
			finalStatus: string(run.Status),
			op:          "ack-retry-armed",
			action:      actionAck,
			level:       logInfo,
			logFmt:      "runner: run %s is parked with its retry armed (%q) — dropping the redelivery, the retry sweeper resumes it",
			logArgs:     []any{msg.RunID, run.FailureCode},
		}
	case queue.DropSettled:
		return preconditionOutcome{
			finalStatus: string(run.Status),
			op:          "ack-stale-status",
			action:      actionAck,
			level:       logInfo,
			logFmt:      "runner: run %s already in status %s — dropping stale delivery",
			logArgs:     []any{msg.RunID, run.Status},
		}
	}
	if !admission.Proceeds() {
		// A drop this switch does not word is still a drop: never executed.
		return preconditionOutcome{
			finalStatus: string(run.Status),
			op:          "ack-admission-drop",
			action:      actionAck,
			level:       logWarn,
			logFmt:      "runner: run %s dropped on admission (%s) in status %s",
			logArgs:     []any{msg.RunID, admission.Drop, run.Status},
		}
	}
	if admission.AsResume {
		msg.Resume = &queue.ResumeSpec{Cause: redeliveredLaunchCause(run)}
		if run.Status.IsQueued() {
			// Evidence, when identity is unavailable (a publication with no
			// usable published_at) or the message is the current attempt's:
			// a queued doc carrying a checkpoint has already executed, so
			// running it as a launch would re-spend exactly what the
			// checkpoint exists to save.
			return preconditionOutcome{
				proceed: true,
				preRun:  run,
				level:   logInfo,
				logFmt:  "runner: run %s is queued with a checkpoint from an earlier life — resuming instead of restarting (launch delivery, published_at=%q)",
				logArgs: []any{msg.RunID, msg.PublishedAtRFC},
			}
		}
		return preconditionOutcome{
			proceed: true,
			preRun:  run,
			level:   logInfo,
			logFmt:  "runner: run %s redelivered in status %s — resuming",
			logArgs: []any{msg.RunID, run.Status},
		}
	}
	// running (a live owner, or an orphan — told apart under the lock), a
	// queued first attempt, and any status the rule does not know:
	// proceed.
	return preconditionOutcome{proceed: true, preRun: run}
}

// supersededAttempt is the identity rule of a delivery (queue.Superseded):
// a run queued after this delivery was published belongs to a newer
// attempt, whatever its status now (queued, running, parked, terminal).
// That attempt carries its own delivery; this one would act on it with its
// own answers, consents and inputs, so it is dropped.
func supersededAttempt(msg *queue.RunMessage, run *store.Run) (preconditionOutcome, bool) {
	if !queue.Superseded(msg, run) {
		return preconditionOutcome{}, false
	}
	return supersededOutcome(msg, run), true
}

// supersededOutcome is the disposition of a delivery its run was queued
// past: dropped — unless the run is still queued, that newer attempt not
// claimed yet. A resume flips the run to queued before its publication and
// is refused if the publication fails, putting the previous attempt's marker
// back (RevertQueuedFlip): this delivery is then the run's current one
// again, and an ack is forever. While the run is queued the delivery is
// re-offered after supersededQueuedNakDelay — the newer attempt's own
// delivery claims the run meanwhile, or its flip is reverted — except on its
// last permitted attempt, where it is dropped as ever. Never parked on the
// DLQ: a park would write on the newer attempt's run.
func supersededOutcome(msg *queue.RunMessage, run *store.Run) preconditionOutcome {
	kind := "launch"
	if msg.Resume != nil {
		kind = "resume"
	}
	drop := preconditionOutcome{
		finalStatus: "stale_attempt",
		op:          "ack-stale-attempt",
		action:      actionAck,
		level:       logWarn,
		logFmt:      "runner: run %s carries a different queue marker (%s) than this %s delivery (%s) — dropping the stale delivery (the newer attempt carries its own)",
		logArgs:     []any{msg.RunID, fmtQueuedMarker(run), kind, deliveryAttemptLabel(msg)},
	}
	if !run.Status.IsQueued() {
		return drop
	}
	return preconditionOutcome{
		finalStatus:    "stale_attempt_unclaimed",
		op:             "nak-stale-attempt-unclaimed",
		action:         actionNakDelayed,
		delay:          supersededQueuedNakDelay,
		level:          logWarn,
		logFmt:         "runner: run %s carries a different queue marker (%s) than this %s delivery (%s), and nobody has claimed that attempt yet — re-offering this delivery in %s rather than dropping it: a resume refused before its publication puts this attempt back",
		logArgs:        []any{msg.RunID, fmtQueuedMarker(run), kind, deliveryAttemptLabel(msg), supersededQueuedNakDelay},
		onLastDelivery: &drop,
	}
}

// supersededQueuedNakDelay spaces the re-offers of a delivery its run was
// queued past while that newer attempt is unclaimed (supersededOutcome). It
// outlasts a resume's window between its flip to queued and its publication
// or its rollback — the publish retries (cloudpublisher's
// defaultPublishRetryDelays, a few seconds) then a rollback write bounded at
// ten — so the re-offered delivery reads the run settled. A var so a test
// can shrink it.
var supersededQueuedNakDelay = 30 * time.Second

// lastDeliveryDisposition is out on the delivery's attempt delivered: the
// disposition it names for the last permitted attempt (onLastDelivery) when
// this is that attempt — JetStream re-offers nothing past it.
func (r *Runner) lastDeliveryDisposition(out preconditionOutcome, delivered int) preconditionOutcome {
	if out.onLastDelivery == nil {
		return out
	}
	if max := r.maxDeliver(); max > 0 && delivered >= max {
		return *out.onLastDelivery
	}
	return out
}

// supersededAfterEngine is the disposition of a delivery its engine refused
// as superseded (runtime.ErrResumeSuperseded), on the run as it reads now:
// still queued past it, re-offered as supersededOutcome says; no longer
// superseded — that newer flip was reverted — re-offered too, to run as the
// current attempt; claimed or settled past it, dropped. A run that cannot be
// read is re-offered: the next attempt reads it again. The read is made under
// the binding the delivery's pickup observed (ctx's values, never its
// cancellation): a run born again under its ID since is dropped, a refusal
// nothing confirms re-offered (rebirthOutcome).
func (r *Runner) supersededAfterEngine(ctx context.Context, msg *queue.RunMessage, engineErr error) preconditionOutcome {
	loadCtx, cancel := context.WithTimeout(store.WithIdentity(carryPickedRun(context.Background(), ctx), msg.TenantID, msg.OwnerID), 5*time.Second)
	defer cancel()
	run, err := readRun(loadCtx, r.cfg.Store, msg.RunID)
	if identityRefused(err) {
		return r.rebirthOutcome(ctx, msg, err)
	}
	drop := preconditionOutcome{
		finalStatus: "superseded",
		op:          "ack-superseded",
		action:      actionAck,
		level:       logWarn,
		logFmt:      "runner: run %s: this resume was superseded by a newer one — dropping it (%v)",
		logArgs:     []any{msg.RunID, engineErr},
	}
	reoffer := func(why string, args ...any) preconditionOutcome {
		return preconditionOutcome{
			finalStatus:    "superseded_unclaimed",
			op:             "nak-superseded-unclaimed",
			action:         actionNakDelayed,
			delay:          supersededQueuedNakDelay,
			level:          logWarn,
			logFmt:         "runner: run %s: this resume was superseded (%v), but " + why + " — re-offering it in %s rather than dropping it",
			logArgs:        append(append([]any{msg.RunID, engineErr}, args...), supersededQueuedNakDelay),
			onLastDelivery: &drop,
		}
	}
	switch {
	case err != nil || run == nil:
		return reoffer("the run cannot be read to tell whether that attempt is settled (%v)", err)
	case !queue.Superseded(msg, run) && msg.Resume != nil && msg.Resume.CodemodeQuota != nil && !run.Status.IsQueued():
		return drop
	case !queue.Superseded(msg, run):
		return reoffer("the newer attempt's flip was reverted since: this attempt is the run's current one")
	case run.Status.IsQueued():
		return reoffer("nobody has claimed the newer attempt yet: a resume refused before its publication puts this attempt back")
	}
	return drop
}

// supersededUnderLock re-reads the run once its lock is held and applies
// the identity rule (supersededAttempt) to what the doc says now: a newer
// attempt queued between the admission read and the lock is its own
// delivery's. The read is made under the binding the delivery's pickup
// observed (ctx's values, never its cancellation): a run born again under
// its ID since is dropped, a refusal nothing confirms re-offered
// (rebirthOutcome). Any other doc it cannot read is left to the steps that
// follow, which read it again and fail by name.
func (r *Runner) supersededUnderLock(ctx context.Context, msg *queue.RunMessage, logger *iterlog.Logger) (preconditionOutcome, bool) {
	loadCtx, cancel := context.WithTimeout(store.WithIdentity(carryPickedRun(context.Background(), ctx), msg.TenantID, msg.OwnerID), 5*time.Second)
	defer cancel()
	run, err := readRun(loadCtx, r.cfg.Store, msg.RunID)
	if identityRefused(err) {
		return r.rebirthOutcome(ctx, msg, err), true
	}
	if err != nil || run == nil {
		logger.Warn("runner: run %s: re-reading the run under its lock to tell a newer attempt failed (%v) — the steps that follow read it again", msg.RunID, err)
		return preconditionOutcome{}, false
	}
	return supersededAttempt(msg, run)
}

// spendResumeIntent drops one-shot intent unless the run is still queued for
// this message. After its claim, a redelivery or adoption replays the bank's
// quotas from the run doc and may not accept a new loss or overwrite a quota.
// Called under the run's lock.
func (r *Runner) spendResumeIntent(ctx context.Context, msg *queue.RunMessage, logger *iterlog.Logger) error {
	if msg.Resume == nil || (!msg.Resume.AcceptScratchLoss && msg.Resume.CodemodeQuota == nil) {
		return nil
	}
	loadCtx, cancel := context.WithTimeout(store.WithIdentity(context.WithoutCancel(ctx), msg.TenantID, msg.OwnerID), 5*time.Second)
	defer cancel()
	run, err := readRun(loadCtx, r.cfg.Store, msg.RunID)
	if identityRefused(err) {
		return fmt.Errorf("runner: run %s: read the resume attempt: %w", msg.RunID, r.confirmRebirth(ctx, msg, err))
	}
	queued := false
	if patch := msg.Resume.CodemodeQuota; patch != nil {
		if err != nil || run == nil {
			if err == nil {
				err = store.ErrRunNotFound
			}
			return fmt.Errorf("runner: run %s: read quota resume attempt: %w", msg.RunID, err)
		}
		if queue.Superseded(msg, run) {
			return fmt.Errorf("%w: run %s: codemode quota queue marker changed", runtime.ErrResumeSuperseded, msg.RunID)
		}
		queued = run.Status.IsQueued()
		if !queued && !store.MatchesExactQueuedAt(run.CodemodeQuotaClaimedAt, patch.QueuedAt) {
			return fmt.Errorf("%w: run %s: codemode quota resume is no longer queued and never claimed its quota", runtime.ErrResumeSuperseded, msg.RunID)
		}
		msg.Resume.CodemodeQuotaSpent = !queued
	} else if err == nil && run != nil && run.Status.IsQueued() {
		publishedAt, parseErr := time.Parse(time.RFC3339Nano, msg.PublishedAtRFC)
		queued = parseErr == nil && (run.QueuedAt == nil || !run.QueuedAt.After(publishedAt))
	}
	if !queued && msg.Resume.AcceptScratchLoss {
		logger.Warn("runner: run %s: the consent to its scratch's loss came with a resume already claimed once — not carried over", msg.RunID)
		msg.Resume.AcceptScratchLoss = false
	}
	return nil
}

func codemodeQuotaQueuedAt(msg *queue.RunMessage) time.Time {
	if msg.Resume != nil && msg.Resume.CodemodeQuota != nil {
		return msg.Resume.CodemodeQuota.QueuedAt
	}
	return time.Time{}
}

func deliveryAttemptLabel(msg *queue.RunMessage) string {
	if !codemodeQuotaQueuedAt(msg).IsZero() {
		return "queued_at=" + codemodeQuotaQueuedAt(msg).Format(time.RFC3339Nano)
	}
	return "published_at=" + msg.PublishedAtRFC
}

func fmtQueuedMarker(run *store.Run) string {
	if run.QueuedAt == nil {
		return "(missing)"
	}
	return run.QueuedAt.UTC().Format(time.RFC3339Nano)
}

// runningAdoptionFloor is how old a `running` doc's last write must be
// before a delivery that holds the run's lock may adopt it as an orphan.
// The lock proves nobody holds the LEASE; it does not prove the previous
// holder is gone. A pod whose lease lapsed while it was alive (a NATS
// blip longer than the TTL, a GC pause) keeps writing from `running`
// during its unwind, and its terminal write is unconditional — it would
// land on top of the adopter's resumed run. Sized on that mechanism:
//
//	lease TTL (DefaultLockTTL)          60s   the lapse itself
//	+ heartbeat tick (HeartbeatInterval) 20s   the pod notices at its next refresh
//	+ unwind (sandbox export, bank)     120s   the interrupted engine's own exit
//	+ margin                             40s
//	= 4m
//
// A doc written more recently than that is re-offered after the
// remainder (a delayed Nak) instead of burning a delivery. Not the
// sweeper's 10m: that floor guards a lock-less probe against a run
// between claim and first heartbeat; here the lock is held, and the
// question is only how long a dead pod's last words can arrive late. The
// floor is a heuristic, not a fence: a pod silent for longer than the
// floor before losing its lease could still be unwinding.
const runningAdoptionFloor = 4 * time.Minute

// lockProvesLiveness reports whether a held run lock is a liveness
// authority: the NATS-KV lease is (the queue sweeper and the k8s reaper
// trust the same signal); the Mongo store's lock-less no-op is not, and
// under it an orphan cannot be told from a live owner — the admission
// then leaves the status to the engine, as it always did.
func (r *Runner) lockProvesLiveness() bool {
	return r.cfg.NATS != nil || r.lockLivenessOverride
}

// maxDeliver is the queue's redelivery budget, 0 when no queue is wired
// (a test may pin one through maxDeliverOverride, the way
// lockLivenessOverride pins the lease authority).
func (r *Runner) maxDeliver() int {
	if r.cfg.NATS == nil {
		return r.maxDeliverOverride
	}
	return r.cfg.NATS.MaxDeliver()
}

// adoptRunningUnderLock decides what to do with a doc the pre-lock pass
// read as `running`, now that this delivery holds the run's lock: nobody
// holds the lease, so either the holder pod died before its terminal
// write (an orphan — #669 part 2: seven redeliveries in two minutes each
// refused on `cannot resume run … with status "running"`, then a DLQ
// park) or it lapsed while alive and is still unwinding. The doc is
// re-read under the lock (the pre-lock copy is stale by construction),
// a status a peer moved meanwhile takes the ordinary disposition, a
// young `running` doc is re-offered after the floor's remainder, and an
// old one is promoted to failed_resumable — the continuation is
// redelivery_pending, because THIS delivery resumes it next: a `final`
// marker would let the board dispatcher block its card, the stuck-card
// watchdog re-park it into a duplicate run and the outcome router route
// it, all inside the seconds before the resume claims it. The delivery
// is converted into a resume so the checkpoint is honoured.
//
// Its reads and its promote are made under the binding the delivery's
// pickup observed (ctx's values, never its cancellation): a run born again
// under its ID since is dropped, a refusal nothing confirms re-offered
// (rebirthOutcome), and the promote never lands on it.
func (r *Runner) adoptRunningUnderLock(ctx context.Context, msg *queue.RunMessage, preRun *store.Run, delivery jsDelivery, now time.Time) preconditionOutcome {
	if !r.lockProvesLiveness() {
		return preconditionOutcome{
			proceed: true,
			preRun:  preRun,
			level:   logInfo,
			logFmt:  "runner: run %s reads running with no lease authority wired — an orphan cannot be told from a live owner, leaving the status to the engine",
			logArgs: []any{msg.RunID},
		}
	}
	originalCtx, formatErr := store.BindRunValueFormat(store.WithIdentity(carryPickedRun(context.Background(), ctx), msg.TenantID, msg.OwnerID), preRun)
	if formatErr != nil {
		return preconditionOutcome{finalStatus: "value_format_refused", op: "term-value-format", action: actionTerm, level: logWarn, logFmt: "runner: run %s original format refused: %v", logArgs: []any{msg.RunID, formatErr}}
	}
	// The promote below is a write on the run this delivery picked up: made
	// under its binding too, so a successor's doc is never promoted.
	originalCtx, bindErr := runReadContext(originalCtx, msg.RunID)
	if bindErr != nil {
		return preconditionOutcome{finalStatus: "value_format_refused", op: "term-value-format", action: actionTerm, level: logWarn, logFmt: "runner: run %s: the binding its pickup observed is refused: %v", logArgs: []any{msg.RunID, bindErr}}
	}
	loadCtx, loadCancel := context.WithTimeout(
		originalCtx,
		5*time.Second)
	run, err := readRun(loadCtx, r.cfg.Store, msg.RunID)
	loadCancel()
	if identityRefused(err) {
		return r.rebirthOutcome(ctx, msg, err)
	}
	if err != nil || run == nil {
		// The lock is released on the way out; a redelivery re-reads.
		return preconditionOutcome{
			finalStatus: "store_load_transient",
			op:          "nak-store-load-transient",
			action:      actionNak,
			level:       logWarn,
			logFmt:      "runner: run %s: re-read under the lock failed (%v) — naking",
			logArgs:     []any{msg.RunID, err},
		}
	}
	if run.Status != store.RunStatusRunning {
		// A peer moved it between our two reads (its own terminal write
		// landing late, the sweeper, an operator): the ordinary
		// disposition applies to what the doc says now.
		return dispositionForStatus(msg, run)
	}
	age := runningAdoptionFloor
	if !run.UpdatedAt.IsZero() {
		age = now.Sub(run.UpdatedAt)
	}
	delivered, maxDeliver := delivery.NumDelivered(), r.maxDeliver()
	if age < runningAdoptionFloor {
		remaining := runningAdoptionFloor - age
		if maxDeliver > 0 && delivered >= maxDeliver {
			// The LAST permitted delivery: JetStream will not re-offer it
			// whatever we answer, so a delayed Nak here would claim a
			// re-offer that never comes and leave the doc `running` with
			// nothing saying who reconciles it. Nothing is written — the
			// floor exists precisely because the previous holder may still
			// be alive and about to write its own terminal status, and a
			// DLQ park over a live writer would be clobbered or clobber it.
			// The server's orphan sweeper owns this doc: once it crosses the
			// sweeper's staleness floor with no lease, it is flipped to
			// failed_resumable (PROCESS_ORPHANED, final), which every
			// consumer that waits on a dead run — the gate reconciler
			// foremost — already acts on. Term makes the queue's side
			// explicit instead of letting the message age out on its
			// ack-wait.
			return preconditionOutcome{
				finalStatus: "running_young_last_delivery",
				op:          "term-running-young-last-delivery",
				action:      actionTerm,
				level:       logWarn,
				logFmt:      "runner: run %s reads running under our lock but its doc was written %s ago (< %s adoption floor — a lapsed-but-alive pod may still be unwinding) and this is the LAST permitted delivery (%d/%d): JetStream will not re-offer it — terming; if the previous holder never writes its terminal status, the orphan sweeper flips the doc to failed_resumable once it crosses the sweeper's staleness floor",
				logArgs:     []any{msg.RunID, age.Round(time.Second), runningAdoptionFloor, delivered, maxDeliver},
			}
		}
		return preconditionOutcome{
			finalStatus: "running_young",
			op:          "nak-running-young",
			action:      actionNakDelayed,
			delay:       remaining,
			level:       logWarn,
			logFmt:      "runner: run %s reads running under our lock but its doc was written %s ago (< %s adoption floor — a lapsed-but-alive pod may still be unwinding); delivery %d/%d re-offered in %s",
			logArgs:     []any{msg.RunID, age.Round(time.Second), runningAdoptionFloor, delivered, maxDeliver, remaining.Round(time.Second)},
		}
	}
	casCtx, casCancel := context.WithTimeout(
		originalCtx,
		5*time.Second)
	defer casCancel()
	changed, cerr := r.cfg.Store.UpdateRunOutcome(casCtx, msg.RunID,
		store.RunStatusFailedResumable,
		fmt.Sprintf("promoted from running under the delivery's lock: no lease holder, last doc write %s ago (admission-time orphan)", age.Round(time.Second)),
		store.RunOutcomeMeta{Code: store.FailureProcessOrphaned, Continuation: store.ContinuationRedeliveryPending, ContinuationUntil: r.transitUntil(now), ExactQueuedAt: codemodeQuotaQueuedAt(msg)},
		[]store.RunStatus{store.RunStatusRunning})
	if cerr != nil {
		// The CAS itself failed (store outage). Fall through unchanged:
		// the engine refuses a running doc, the delivery naks, the next
		// one re-decides — loud, and no worse than before.
		return preconditionOutcome{
			proceed: true,
			preRun:  run,
			level:   logWarn,
			logFmt:  "runner: run %s: stale-running promote CAS failed (%v) — falling through to the engine",
			logArgs: []any{msg.RunID, cerr},
		}
	}
	if !changed {
		// Moved between the re-read and the CAS: read once more and take
		// what the doc says now.
		reCtx, reCancel := context.WithTimeout(
			originalCtx,
			5*time.Second)
		moved, merr := readRun(reCtx, r.cfg.Store, msg.RunID)
		reCancel()
		if identityRefused(merr) {
			return r.rebirthOutcome(ctx, msg, merr)
		}
		if merr != nil || moved == nil {
			return preconditionOutcome{
				finalStatus: "store_load_transient",
				op:          "nak-store-load-transient",
				action:      actionNak,
				level:       logWarn,
				logFmt:      "runner: run %s: re-read after a declined promote failed (%v) — naking",
				logArgs:     []any{msg.RunID, merr},
			}
		}
		return dispositionForStatus(msg, moved)
	}
	if msg.Resume == nil {
		msg.Resume = &queue.ResumeSpec{Cause: store.AttemptRecovered}
	}
	return preconditionOutcome{
		proceed: true,
		preRun:  run,
		level:   logWarn,
		logFmt:  "runner: run %s adopted from stale running (lock acquired, no lease holder; prior status running, last doc write %s ago; delivery %d/%d) — resuming from its checkpoint",
		logArgs: []any{msg.RunID, age.Round(time.Second), delivered, maxDeliver},
	}
}

// classifyExecResult turns engine.Run's (success-or-error) outcome
// into a terminal delivery decision. Pure: no I/O, no defer, no log
// call — the caller logs outcome.{level,logFmt,logArgs} and invokes
// the matching {ack,nak,term}Terminal.
//
// The DLQ branch (NumDelivered >= MaxDeliver) is NOT handled here
// because it has side effects (PublishDLQ + UpdateRunStatusIf). The
// caller checks that trigger inline BEFORE delegating the remaining
// generic-error case to this helper.
func classifyExecResult(execErr error, runID string) execOutcome {
	if execErr == nil {
		return execOutcome{
			finalStatus: "finished",
			op:          "ack-finished",
			action:      actionAck,
			level:       logInfo,
			logFmt:      "runner: run %s completed",
			logArgs:     []any{runID},
		}
	}
	// Distinguish transient (resumable) vs terminal failures.
	// runtime.ErrRunPaused / ErrRunCancelled are not "the
	// delivery failed" — they're successful checkpoint writes
	// and we ack accordingly.
	if errors.Is(execErr, runtime.ErrRunPaused) {
		return execOutcome{
			finalStatus: "paused",
			op:          "ack-paused",
			action:      actionAck,
			level:       logInfo,
			logFmt:      "runner: run %s checkpointed (%v)",
			logArgs:     []any{runID, execErr},
		}
	}
	if errors.Is(execErr, runtime.ErrRunPausedOperator) {
		return execOutcome{
			finalStatus: "paused_operator",
			op:          "ack-paused-operator",
			action:      actionAck,
			level:       logInfo,
			logFmt:      "runner: run %s operator-paused (%v)",
			logArgs:     []any{runID, execErr},
		}
	}
	// Budget FIRST: an interruption that also carries a spent budget must
	// not be auto-resumed. errors.Is short-circuits, so the order of these
	// two is the precedence — pinned by a table case.
	// Budget exceeded is a RESUMABLE checkpoint, not a transient blip:
	// the engine saved a failed_resumable checkpoint (failBudgetExceeded).
	// Ack it — do NOT Nak for auto-redelivery. Auto-resuming a
	// budget-exceeded run is worse than useless: the same message carries
	// the same (already-spent) budget, so a duration cap re-fails
	// instantly, and each redelivery re-provisions a FRESH pod whose
	// recordRunGitMeta overwrites the first attempt's good git metadata
	// with base==head — silently destroying the run's exported commits
	// (observed live: run 019f8e08 lost 40 in-pod doc commits this way).
	// The operator resumes MANUALLY with a raised cap
	// (`iterion resume --max-duration/--max-cost-usd`), the documented
	// "budget exceeded → raise the cap + resume" recovery.
	//
	// Matched by sentinel AND by RuntimeError code: the engine has two budget
	// exits (the branch scheduler wraps the sentinel, the per-node pre-check
	// historically did not), and a budget death that misses this carve-out is
	// naked into exactly the redelivery loop described above — observed live
	// on 2026-08-04 (run 019fcc30-b9be: six ~40s resume/refail turns at a 96%
	// duration hard limit, each re-provisioning a sandbox). The code match
	// also covers a mixed-version deploy where an older engine produced the
	// unwrapped shape.
	if errors.Is(execErr, runtime.ErrBudgetExceeded) || runtimeCodeOf(execErr) == runtime.ErrCodeBudgetExceeded {
		return execOutcome{
			finalStatus: "budget_exceeded",
			op:          "ack-budget-exceeded",
			action:      actionAck,
			level:       logWarn,
			logFmt:      "runner: run %s hit a budget cap — failed_resumable, NOT auto-resuming (resume manually with a raised cap): %v",
			logArgs:     []any{runID, execErr},
		}
	}
	// The WORKFLOW refused on purpose — it reached a `fail` node. This is
	// the one failure an automatic retry can never fix: the graph
	// re-executes the same guard against the same inputs and refuses
	// identically, so every redelivery is a pod and a sandbox spent to
	// reach the same verdict. Worse than the budget case it sits beside,
	// because a `resumable: true` fail parks failed_resumable, which
	// dispositionForStatus otherwise reads as "synthesise a resume" — the
	// loop then runs to MaxDeliver, where the DLQ park overwrites the
	// bot's typed code with DLQ_PARKED, destroying the diagnosis the
	// typed fail existed to publish.
	//
	// Matched by SENTINEL, not by code: the code is bot-defined
	// (PLAN_BUDGET_EXHAUSTED, LOT_NOT_ACTIONABLE, …), so no allow-list the
	// runner could hold would recognise it. Ack; the run stays exactly as
	// the engine left it (failed_resumable or failed, with its own code)
	// and waits for a HUMAN who changed something.
	if isTrustFloorRefusal(execErr) {
		return execOutcome{
			finalStatus: "untrusted_workspace_refused",
			op:          "ack-untrusted-workspace-refused",
			action:      actionAck,
			level:       logWarn,
			logFmt:      "runner: run %s refused by the workspace-trust floor — NOT redelivering (the same run under the same trust meets the same refusal): %v",
			logArgs:     []any{runID, execErr},
		}
	}
	if errors.Is(execErr, runtime.ErrDeliberateFailure) {
		return execOutcome{
			finalStatus: "deliberate_failure",
			op:          "ack-deliberate-failure",
			action:      actionAck,
			level:       logWarn,
			logFmt:      "runner: run %s refused deliberately at a fail node — NOT auto-resuming (only changed inputs can change the verdict): %v",
			logArgs:     []any{runID, execErr},
		}
	}
	// Infrastructure interruption (runner drain / lost heartbeat): the
	// engine already wrote failed_resumable (via the ErrRunInterrupted
	// cancel cause). Nak so JetStream redelivers and the reconciliation
	// auto-resumes from the checkpoint — no manual intervention.
	if errors.Is(execErr, runtime.ErrRunInterrupted) {
		return execOutcome{
			finalStatus: "interrupted",
			op:          "nak-interrupted",
			action:      actionNak,
			level:       logWarn,
			logFmt:      "runner: run %s interrupted (resumable) — naking for auto-resume (%v)",
			logArgs:     []any{runID, execErr},
		}
	}
	// A sandbox setup phase that hit its own bound (workspace copy / git
	// fixup, sandbox.ErrPhaseTimeout): the engine wrote failed_resumable
	// + SANDBOX_SETUP_TIMEOUT. Nak — after sandboxSetupTimeoutNakDelay,
	// not at once — so a fresh pod retries once the infrastructure has had
	// a moment: the stall is a transient condition a healthy pod routinely
	// clears. Deliberately NOT an interruption: the DLQ park on the last
	// permitted delivery still applies, so a stall that repeats through
	// every delivery ends parked and announced instead of naking into
	// nothing.
	if errors.Is(execErr, sandbox.ErrPhaseTimeout) {
		return execOutcome{
			finalStatus: "sandbox_setup_timeout",
			op:          "nak-sandbox-setup-timeout",
			action:      actionNakDelayed,
			delay:       sandboxSetupTimeoutNakDelay,
			level:       logWarn,
			logFmt:      "runner: run %s: sandbox setup phase timed out (resumable) — re-offered to a fresh pod in %s (%v)",
			logArgs:     []any{runID, sandboxSetupTimeoutNakDelay, execErr},
		}
	}
	// A sandbox pod that never got placed (sandbox.ErrCapacity): the
	// engine wrote failed_resumable + SANDBOX_CAPACITY. Same treatment as
	// the phase timeout above and for the same reason, with a longer
	// spacing — the cure is the cluster growing, not the pod retrying, and
	// an autoscaler cycle is minutes. The DLQ park on the last permitted
	// delivery still applies, so a fleet that stays full ends parked and
	// announced instead of naking into nothing.
	if errors.Is(execErr, sandbox.ErrCapacity) {
		return execOutcome{
			finalStatus: "sandbox_capacity",
			op:          "nak-sandbox-capacity",
			action:      actionNakDelayed,
			delay:       sandboxCapacityNakDelay,
			level:       logWarn,
			logFmt:      "runner: run %s: the sandbox could not be placed (resumable) — re-offered in %s (%v)",
			logArgs:     []any{runID, sandboxCapacityNakDelay, execErr},
		}
	}
	// The store did not hand the run's attachments over before the sandbox
	// (ATTACHMENTS_UNFETCHABLE): the engine wrote failed_resumable. Same
	// treatment as the two above — a delayed Nak, the DLQ park on the last
	// permitted delivery still applying — keyed on the code, which the
	// engine's typed error carries.
	if runtimeCodeOf(execErr) == runtime.ErrCodeAttachmentsUnfetchable {
		return execOutcome{
			finalStatus: "attachments_unfetchable",
			op:          "nak-attachments-unfetchable",
			action:      actionNakDelayed,
			delay:       attachmentsFetchNakDelay,
			level:       logWarn,
			logFmt:      "runner: run %s: the run's attachments could not be fetched (resumable) — re-offered in %s (%v)",
			logArgs:     []any{runID, attachmentsFetchNakDelay, execErr},
		}
	}
	// The stored out-of-band IR is not the program this message published
	// (its bytes miss the message's digest): every redelivery fetches the
	// same object, so Ack like any unloadable IR — with the cause and the
	// way out that fit it, not the fleet-skew advice below.
	if errors.Is(execErr, ErrIRDigestMismatch) {
		return execOutcome{
			finalStatus: "ir_unloadable",
			op:          "ack-ir-unloadable",
			action:      actionAck,
			level:       logError,
			logFmt:      "runner: run %s: the stored out-of-band IR is not the program its message published — failed_resumable, NOT redelivered: resume to republish the run's current program (%v)",
			logArgs:     []any{runID, execErr},
		}
	}
	// The IR does not load on this runner (a server ahead of the fleet):
	// deterministic here, so Ack — a redelivery reaches the same runner
	// image and the same verdict, eight times, then the DLQ park overwrites
	// the diagnosis with DLQ_PARKED. The run is failed_resumable with
	// IR_UNLOADABLE (failUnloadableIR); the resume after the fleet is
	// aligned re-compiles on the server.
	if errors.Is(execErr, ErrIRUnloadable) {
		return execOutcome{
			finalStatus: "ir_unloadable",
			op:          "ack-ir-unloadable",
			action:      actionAck,
			level:       logError,
			logFmt:      "runner: run %s: the IR the server compiled does not load on this runner (%s) — failed_resumable, NOT redelivered: align the runner with the server, then resume (%v)",
			logArgs:     []any{runID, appinfo.Version, execErr},
		}
	}
	// The bundle names an engine floor this build is below: a comparison
	// between two constants, so every redelivery reaches the same verdict.
	// Ack — the run is already terminal (failBotRequiresNewerEngine) and the
	// cure is a deploy or a bot edit followed by a fresh launch.
	if errors.Is(execErr, ErrBotRequiresNewerEngine) {
		return execOutcome{
			finalStatus: "bot_requires_newer_engine",
			op:          "ack-bot-requires-newer-engine",
			action:      actionAck,
			level:       logError,
			logFmt:      "runner: run %s: the bot declares an engine this runner (%s) is below — failed, NOT redelivered: bump the runner image or relax the bot's requires.iterion, then re-launch (%v)",
			logArgs:     []any{runID, appinfo.Version, execErr},
		}
	}
	// An attempt stopped at admission produces no execution outcome. A queued
	// supersession's reoffer window is handled separately by processOne.
	if stoppedAttempt(execErr) {
		return execOutcome{
			finalStatus: "superseded",
			op:          "ack-superseded",
			action:      actionAck,
			level:       logWarn,
			logFmt:      "runner: run %s: this delivery no longer applies — dropping it (%v)",
			logArgs:     []any{runID, execErr},
		}
	}
	// Operator cancel: terminal cancelled, acked (redelivery drops it).
	if errors.Is(execErr, runtime.ErrRunCancelled) {
		return execOutcome{
			finalStatus: "cancelled",
			op:          "ack-cancelled",
			action:      actionAck,
			level:       logInfo,
			logFmt:      "runner: run %s checkpointed (%v)",
			logArgs:     []any{runID, execErr},
		}
	}
	// A DETERMINISTIC engine failure: re-executing would run the same step
	// against the same checkpoint and reach the same verdict, so every
	// redelivery is a pod, a clone and a sandbox spent to be told the same
	// thing — then the DLQ park overwrites the diagnosis with DLQ_PARKED.
	// Measured on run 01a07804: seven attempts in ten minutes on a compute
	// node's expression error. Ack; the run stays exactly as the engine left
	// it and waits for an operator who changed something.
	//
	// Keyed on the code, through the one table both this path and the CLI's
	// `--auto-resume` loop read (pkg/retrypolicy). The carve-outs above stay
	// ahead of it: each names a specific remedy (arm a retry, re-offer to a
	// fresh pod, bank the work) this generic arm does not know about.
	if code := runtimeCodeOf(execErr); retrypolicy.IsDeterministic(code) {
		return execOutcome{
			finalStatus: "deterministic_failure",
			op:          "ack-deterministic-failure",
			action:      actionAck,
			level:       logError,
			logFmt:      "runner: run %s failed deterministically (%s) — failed_resumable, NOT redelivering (the same inputs produce the same failure; fix the cause, then resume): %v",
			logArgs:     []any{runID, code, execErr},
		}
	}
	// Generic error → caller checks DLQ trigger before falling back to
	// the plain-nak outcome below.
	return execOutcome{
		finalStatus: "failed",
		op:          "nak-exec-failed",
		action:      actionNak,
		level:       logError,
		logFmt:      "runner: run %s execution failed: %v",
		logArgs:     []any{runID, execErr},
	}
}

// bankableStatus says whether a run that classified to this finalStatus
// should push its workspace branch to the forge (bankRepoWorkspace).
// Keyed on classifyExecResult's OUTPUT, not on raw sentinels, so the
// budget-beats-interrupted precedence lives in exactly one place: an
// interruption that also carries a spent budget classifies as
// budget_exceeded — a manual-resume death whose redelivery never comes
// back on its own — and must bank like one. classifyExecResult is pure,
// so the bank site calls it a second time without side effects.
//
// The criterion is NOT "did the run succeed" but "will anything come back
// for it": a status the runner ACKS has no successor attempt to bank what
// this one committed in stride, so the work either reaches the forge here
// or dies with the pod. Every acked death therefore banks —
// budget_exceeded, deterministic_failure and deliberate_failure alike. The
// naked statuses (interrupted, sandbox_*) do not: their redelivery
// re-clones and banks on its own next attempt. Adding a new acked status
// without adding it here is how a campaign silently loses forty commits.
func bankableStatus(finalStatus string) bool {
	switch finalStatus {
	case "finished", "budget_exceeded", "failed", "deterministic_failure", "deliberate_failure":
		return true
	}
	return false
}

// bankIfBankable is the single gate between a run's outcome and the
// forge push. Kept as one method so the decision and the action are
// testable TOGETHER against a real bare remote — the measured regression
// this blocks is someone quietly reverting the gate to success-only,
// which every direct bankRepoWorkspace test is blind to.
func (r *Runner) bankIfBankable(ctx context.Context, msg *queue.RunMessage, workDir, base string, integ runtime.WorkspaceIntegrity, runErr error) {
	finalStatus := classifyExecResult(runErr, msg.RunID).finalStatus
	// The operator refusing the work is honoured on EVERY road out of
	// here — including a cancel that lands while the run was pausing or
	// tearing down (the cancel subscription cancels the run ctx from a
	// NATS goroutine, and the sandbox export gives it a minutes-wide
	// window to race the engine's own paused/interrupted return).
	operatorRefused := errors.Is(context.Cause(ctx), runtime.ErrRunCancelled)
	if bankableStatus(finalStatus) {
		bankCtx, cancel, ok := bankContext(ctx)
		if ok {
			defer cancel()
			r.bankRepoWorkspace(bankCtx, msg, workDir, base, integ, finalStatus)
			return
		}
		if operatorRefused {
			// The operator refused the work — it is not parked anywhere.
			r.cfg.Logger.Warn("runner: run %s: NOT banking — the run ctx was cancelled by the operator. This attempt's work stays in the git-meta snapshot.", msg.RunID)
			return
		}
		// The refusal protects the STORAGE branch from a lease that may
		// already belong to another pod; a ref named after this chain's
		// own head cannot contest anything, so the work parks there
		// instead of stranding in the snapshot.
		r.cfg.Logger.Warn("runner: run %s: NOT banking the storage branch — the run ctx was cancelled (%v), not merely deadlined: this pod's lease may already have moved. Parking this attempt's work on its own ref instead.", msg.RunID, context.Cause(ctx))
		r.bankAttemptRef(ctx, msg, workDir, base, integ, "lease-loss death ("+finalStatus+")")
		return
	}
	if operatorRefused {
		r.cfg.Logger.Warn("runner: run %s: NOT parking (%s) — the operator cancelled the run; refused work parks nowhere.", msg.RunID, finalStatus)
		return
	}
	switch finalStatus {
	case "interrupted", "paused", "paused_operator":
		// Not the storage branch — an interrupted delivery redelivers and
		// its successor banks that branch; recording FinalBranch on a
		// paused run would make it merge-eligible mid-flight — but the
		// work itself is as stranded as a death's (the successor
		// re-clones at base), so it parks on a uniquely-named ref, run
		// doc untouched.
		r.bankAttemptRef(ctx, msg, workDir, base, integ, finalStatus)
	}
	// cancelled stays unbanked entirely: the operator refused the work.
}

// bankContext decides whether the bank may outlive the run ctx.
//
// The wall-clock death is the one this PR most exists for, and it is the
// one the run ctx cannot serve: executeRun wraps ctx in
// context.WithTimeout(msg.TimeoutSec), the engine returns a
// sentinel-free RuntimeError on that deadline (classified `failed`, so
// bankable), and every git op goes through exec.CommandContext — whose
// Start() refuses outright on a done ctx. Unfixed, the ls-remote, the
// fetch and the push all fail instantly and the branch never reaches the
// forge.
//
// Only OUR OWN deadline is resurrectable: the work is done, the pod is
// healthy, the lease is still ours (the heartbeat never stopped). Every
// other cancellation — operator cancel, drain, heartbeat/lease loss —
// means either the operator refused the work or ANOTHER POD may already
// own this run, and force-pushing the storage branch from here would be
// a split-brain write. Those causes can still arrive classified as a
// generic `failed`: handleContextDoneWithCheckpoint falls back to
// failRun — LOSING the ErrRunInterrupted sentinel — when the
// FailRunResumable store write itself fails. That is exactly why the
// cancellation CAUSE is the oracle here and the returned error is not.
//
// Cause propagation makes this correct in both orders: parent cancelled
// first ⇒ the child reports the parent's ErrRunInterrupted/
// ErrRunCancelled; child deadline first ⇒ DeadlineExceeded. A DSL
// max_duration budget death never cancels ctx at all, so it takes the
// live-ctx arm unchanged.
//
// The detachment relies on the wall-clock deadline living on a CHILD of
// the heartbeat's ctx (executeRun wraps ctx; the heartbeat watches the
// parent), so DeadlineExceeded-as-cause proves the lease never stopped.
// That layering is load-bearing: a deadline moved onto the run ctx
// itself would make a heartbeat-lost pod read as "merely deadlined" and
// force-push from a lease that may have moved. Keep any new deadline
// below executeRun's.
//
// BOTH arms get an aggregate deadline: per-op gitOpTimeout bounds each
// git subprocess but not the sequence — the bank issues up to four
// network ops (ls-remote, fetch, archive push, push) and retries the
// push, and a wedged forge must not pin a pod for attempts×ops×op-timeout.
// The live arm needs it just as much as the detached one: a run launched
// without --timeout carries NO deadline, so the run ctx bounds nothing
// there. The two arms bound DIFFERENT things and so carry different
// horizons — see liveBankBudget. When the operator disabled per-op bounds
// (ITERION_RUNNER_GIT_TIMEOUT<=0, "unbounded git ops"), that choice is
// honoured on both.
func bankContext(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	cause := context.Cause(ctx)
	switch {
	case cause == nil:
		// Live ctx — nothing to detach, but still to bound.
		if gitOpTimeout > 0 {
			bounded, cancel := context.WithTimeout(ctx, liveBankBudget())
			return bounded, cancel, true
		}
		return ctx, func() {}, true
	case errors.Is(cause, context.DeadlineExceeded):
		detached := context.WithoutCancel(ctx)
		if gitOpTimeout > 0 {
			bounded, cancel := context.WithTimeout(detached, bankBudget)
			return bounded, cancel, true
		}
		return detached, func() {}, true
	default:
		return nil, nil, false
	}
}

// bankBudget bounds the bank sequence of a run whose deadline ALREADY
// passed. Generous against the nominal case (seconds) and deliberately
// small against the deadlines it outlives (hours): the operator set that
// deadline precisely to cap the run, and this is the grace period past it.
const bankBudget = 10 * time.Minute

// liveBankBudget bounds the same sequence for a run still inside its
// deadline, or carrying none at all. It DERIVES from gitOpTimeout rather
// than standing beside it: an aggregate below the per-op bound would kill
// an operation the operator explicitly allowed — and pushBankWithRetry
// treats a dead ctx as final, so that push would lose its retry too.
// Two op-ceilings leave room for one full retry while keeping
// ITERION_RUNNER_BANK_ATTEMPTS from multiplying the pin, so raising
// ITERION_RUNNER_GIT_TIMEOUT still extends the bank with it.
func liveBankBudget() time.Duration {
	if derived := 2 * gitOpTimeout; derived > bankBudget {
		return derived
	}
	return bankBudget
}

// liveBankBudgetDefault is liveBankBudget at the default git op bound — what
// the lease's post-engine ceiling counts. A raised ITERION_RUNNER_GIT_TIMEOUT
// extends a live bank up to that ceiling only: past it the lease is let go,
// and the run ctx the bank rides with it.
const liveBankBudgetDefault = max(2*gitOpTimeoutDefault, bankBudget)

// bankStepBudget bounds bankIfBankable on its longest road, each road's git
// work on its aggregate bound and its store work on its own: the storage bank
// of a live run (liveBankBudgetDefault) or of a deadlined one (bankBudget),
// then the run doc's read and its write; or the attempt ref, then its
// timeline record.
const bankStepBudget = max(
	liveBankBudgetDefault+2*bankDocOpTimeout,
	bankBudget+2*bankDocOpTimeout,
	attemptBankBudgetDefault+parkStoreOpTimeout,
)

// logAt routes a pre-formatted log triple (level, fmt, args) to the
// matching Logger channel. Used by processOne to drain the log
// metadata carried in preconditionOutcome / execOutcome.
// withDeliveryAttempt suffixes a precondition log line with the JetStream
// attempt count and stream sequence, so a drop reads on its own line as a
// first-delivery pre-cancel arrival (delivery=1) or a redelivery
// (delivery>=2) of one identifiable message. An outcome that logs nothing
// stays silent.
func withDeliveryAttempt(format string, args []any, numDelivered int, streamSeq uint64) (string, []any) {
	if format == "" {
		return "", nil
	}
	out := make([]any, 0, len(args)+2)
	out = append(out, args...)
	return format + " (delivery=%d seq=%d)", append(out, numDelivered, streamSeq)
}

func logAt(logger *iterlog.Logger, level logLevel, format string, args ...any) {
	if format == "" {
		return
	}
	switch level {
	case logInfo:
		logger.Info(format, args...)
	case logWarn:
		logger.Warn(format, args...)
	case logError:
		logger.Error(format, args...)
	}
}

// dispatchTerminal performs the JetStream state transition selected
// by `action` and surfaces any error via logDeliveryErr.
func dispatchTerminal(logger *iterlog.Logger, delivery jsDelivery, action deliveryAction, op, runID string) {
	switch action {
	case actionAck:
		ackTerminal(logger, delivery, op, runID)
	case actionNak:
		nakTerminal(logger, delivery, op, runID)
	case actionTerm:
		termTerminal(logger, delivery, op, runID)
	}
}

// dispatchPrecondition dispatches an admission outcome, including the
// delayed Nak the under-lock adoption uses to wait out its floor.
func dispatchPrecondition(logger *iterlog.Logger, delivery jsDelivery, out preconditionOutcome, runID string) {
	dispatchDelivery(logger, delivery, out.action, out.delay, out.op, runID)
}

// dispatchExecOutcome dispatches an execution outcome, including the
// delayed Nak a sandbox setup timeout is re-offered with.
func dispatchExecOutcome(logger *iterlog.Logger, delivery jsDelivery, out execOutcome, runID string) {
	dispatchDelivery(logger, delivery, out.action, out.delay, out.op, runID)
}

// dispatchDelivery is the one place a delayed Nak is turned into
// NakWithDelay; every other action goes through dispatchTerminal.
func dispatchDelivery(logger *iterlog.Logger, delivery jsDelivery, action deliveryAction, delay time.Duration, op, runID string) {
	if action == actionNakDelayed {
		logDeliveryErr(logger, op, runID, delivery.NakWithDelay(delay))
		return
	}
	dispatchTerminal(logger, delivery, action, op, runID)
}

// Config is the runner bootstrap.
type Config struct {
	NATS *natsq.Conn
	// RunnerPool names the sovereign pool this pod serves (#2029). Empty =
	// the shared default pool. It is the admission identity: a delivery
	// stamped for another pool is parked with the run failed, never
	// executed.
	RunnerPool string
	// PreparedConsumer, when non-nil, is a durable consumer whose creation was
	// already proven by the entrypoint before it claims the rollout epoch. It
	// remains inert until Run starts fetching. Nil preserves the convenient
	// NewConsumer path for local callers and tests.
	PreparedConsumer  *natsq.Consumer
	Store             store.RunStore
	RunnerID          string
	WorkDir           string        // base directory for per-run workspaces
	HeartbeatInterval time.Duration // how often to refresh the NATS KV lease
	PendingPoll       time.Duration // how often to refresh nats_pending_messages (0 = 15s)
	// StalledAfter is how long the consumer may hold pending messages
	// with no claim before the stall gauge fires and the runner logs
	// the wedge (0 = 10m). A healthy fleet claims runs in seconds, so
	// the window only trips on a wedged broker or consumer.
	StalledAfter time.Duration
	// DisableStallSelfHeal turns off the stall onset's consumer
	// recreate. The self-heal deletes and re-creates the durable runs
	// consumer once per frozen-stall episode — the Oct 30 wedge never
	// self-resolved and only a deletion cleared it (#2890) — and held
	// deliveries a still-executing run owns redeliver onto the run
	// lock (parking on the DLQ, never double-executing). The same
	// switch gates the fast path: the post-election verification the
	// fetch loop runs when the broker reports a leadership change.
	// Operators who would rather gate that deletion by hand set this
	// and run \`admin dlq replay\` / \`consumer rm\` themselves.
	DisableStallSelfHeal bool
	// LeadershipVerifyWindow bounds the post-election verification the
	// fetch loop runs when the broker reports a leadership change
	// (#2890): held work frozen while the stream advances across the
	// whole window is the wedge shape and pays a consumer recreate;
	// anything else (nothing held, deliveries moving, a quiet stream —
	// the healthy busy fleet reads exactly like that) heals or defers
	// to the stall detector without touching the consumer. 0 →
	// natsq.DefaultLeadershipVerifyWindow.
	LeadershipVerifyWindow time.Duration
	FetchWait              time.Duration // long-poll wait per fetch
	// SchemaMismatchDelay is the redelivery delay applied when this runner
	// rejects a delivery whose schema version it does not recognise (mixed
	// fleet during a rolling schema bump). Must be long enough that the
	// MaxDeliver budget stretches over the duration of a rolling restart —
	// an immediate Nak burns it in seconds (issue #481). 0 →
	// natsq.SchemaMismatchNakDelay.
	SchemaMismatchDelay time.Duration
	// RunnerEpoch is this pod's immutable rollout generation. A message from a
	// higher generation is refused in decodeOrTerm before any execution-side
	// effect. EpochMismatchDelay controls its delayed redelivery.
	RunnerEpoch        uint64
	EpochMismatchDelay time.Duration
	// HighWaterEpoch and Superseded are startup-gate observations surfaced in
	// probes. A superseded runner is never passed to Run by the entrypoint.
	HighWaterEpoch uint64
	Superseded     bool
	// Presence is this runner's record in the fleet registry
	// (natsq.Presence), which the engine floor reads to learn which builds
	// can execute a new launch. The loop fetches only while the record is
	// Fresh, and Shutdown marks it draining once fetching has stopped. Nil
	// (local runs, tests) skips both.
	Presence FleetPresence
	// DrainMode governs SIGTERM handling. "complete" (default, the
	// lame-duck posture): stop fetching new runs but let the in-flight run
	// finish naturally before exiting — a rolling deploy interrupts
	// nothing. "interrupt": cancel the in-flight run immediately, checkpoint
	// it, and let it auto-resume on a healthy pod. Either way an interrupted
	// run is promoted to failed_resumable + redelivered (never stranded).
	DrainMode string
	// DrainTimeout is the lame-duck ceiling: the longest Shutdown waits for
	// the in-flight run before capping it (cancel → checkpoint → auto-resume
	// on another pod). It is the internal bound; the k8s
	// terminationGracePeriodSeconds is the hard external one and must be set
	// >= DrainTimeout + margin for the cap to checkpoint cleanly. 0 → 8h.
	DrainTimeout time.Duration
	// RedeliveryHoldTTL is the length of the capacity transit this runner
	// writes when it hands a run back to the queue
	// (store.RedeliveryHoldTTLFromEnv, read at boot). 0 →
	// store.DefaultRedeliveryHoldTTL.
	RedeliveryHoldTTL time.Duration
	Logger            *iterlog.Logger
	// MemoryStore, when non-nil, backs the agents' workspace-memory
	// tools with a shared store (the cloud Mongo store) instead of the
	// pod's ephemeral filesystem. nil → local filesystem memory.
	MemoryStore knowledge.MemoryStore
	// Metrics, when non-nil, receives counters/gauges updates from the
	// runner loop (in-flight runs, durations, heartbeat errors, NATS
	// queue depth, LLM token usage). Nil-safe: passing nil disables
	// metrics emission without changing the loop's behaviour, useful
	// for unit tests and the local-mode dev runner.
	Metrics *metrics.Registry

	// RunSecrets + Sealer carry the BYOK / OAuth bundle the
	// publisher pre-resolved. Both nil → runner falls back to env
	// vars at the LLM call site.
	RunSecrets secrets.RunSecretsStore
	Sealer     secrets.Sealer

	// GenericSecrets, when non-nil, is the tenant generic-secret store
	// (same Mongo DB, same Sealer). It powers the mid-run refresh of
	// materialised file secrets: the bundle's value is a launch-time
	// snapshot, so a short-TTL credential (1h GitHub App installation
	// token) dies under a long run — the server-side refresh worker
	// keeps the STORE record fresh, and the runner re-reads it via
	// RunBundle.GenericSecretRefs. nil → no refresh (snapshot only).
	GenericSecrets secrets.GenericSecretStore

	// OAuthForfaits, when non-nil, is the OAuth-forfait store (same Mongo DB,
	// same Sealer). The server's refresh worker is the one refresher of a
	// record; the runner FOLLOWS the record a run was sealed with
	// (RunBundle.OAuthRecordRefs) and rewrites the materialised credentials
	// file with each rotation. nil, or a slot without a ref → the runner
	// refreshes the claude_code file itself.
	OAuthForfaits secrets.OAuthStore

	// ApiKeys, when non-nil, is the BYOK store shared with the publisher.
	// The runner bumps `last_used_at` on every credential the run actually
	// spent tokens on at metering time (recordOrgSpend), so the studio
	// distinguishes an idle key from one currently serving — the mute
	// launch-grant-only signal fixed by #659 pt 2. nil disables the bump;
	// today's launch-time-only behaviour is preserved byte-identical.
	ApiKeys secrets.ApiKeyStore

	// UsageCapSource answers the operator's ceiling on the LLM
	// subscription's own usage windows (pkg/usagecap) — consulted per
	// evaluation, so a DB-backed source (usagecap.Resolver) makes a
	// runtime cap change effective on live runs within its TTL. Wrap a
	// fixed policy in usagecap.StaticPolicy for the env-only shape. nil
	// caps nothing, which leaves runs bounded only by the provider's
	// wall — the historical behaviour.
	UsageCapSource usagecap.PolicySource
	// UsageCaps is where readings of those windows are shared across
	// replicas, so a pod can park a run before spending anything on
	// rediscovering a ceiling another pod already hit. nil disables the
	// pre-flight; the in-run guard still applies.
	UsageCaps usagecap.Store
	// UsageCapTrust bounds how long a stored reading is believed by the
	// pre-flight (usagecap.TrustFromEnv). The zero value applies the
	// package defaults.
	UsageCapTrust usagecap.Trust

	// OrgUsage, when non-nil, receives each run's accumulated LLM
	// cost/tokens into the org's monthly bucket at the end of every
	// execution attempt (the billing source of truth — Prometheus
	// counters above stay tenant-unlabelled). nil → no org metering.
	OrgUsage orgusage.Counter

	// CredUsage, when non-nil, receives the same spend split per
	// CREDENTIAL — the question the org bucket cannot answer ("what did
	// this key cost"), since it charges every tier to one org key. nil →
	// no per-credential metering. See pkg/credusage.
	CredUsage credusage.Counter

	// CredPool, when non-nil, receives the spend of a run served by a
	// lending contributor's pooled subscription, closing its lease and
	// freeing the donor's concurrency slot. nil → runs never draw on a
	// pool, or the deployment has none.
	CredPool *credpool.Broker

	// Events, when non-nil, receives a run-outcome trigger.Event
	// (run.finished/failed/cancelled/paused) after every execution
	// attempt — the runner-side twin of runview.emitRunOutcome, so
	// server-side consumers (the usernotify dispatcher, trigger
	// chaining) see runner-pod runs too, not only in-process ones.
	// Lossy fan-out by design; the notification sweep is the safety
	// net. nil → no event publishing.
	Events eventbus.Bus

	// BotsPaths is where bot bundles are resolved from (the image ships
	// the catalog at /opt/iterion/bots via ITERION_BOTS_PATH). A run
	// carrying a BotID gets its bundle wired into the engine so the
	// bundle's skills/ are mirrored into <workspace>/.claude/skills —
	// without it, system prompts referencing `.claude/skills/<x>.md`
	// point at nothing in cloud runs. Empty → no bundle resolution.
	BotsPaths []string

	// BotSources resolves STORED bot bundles (team-authored bots and
	// platform overrides — pkg/botsource rows) when a RunMessage carries a
	// BotBundle ref: the runner fetches the row, verifies the version, and
	// materializes it as the run's bundle instead of the baked BotsPaths
	// one. nil → a ref-carrying message fails explicitly (the runner must
	// never silently substitute the stale baked bundle).
	BotSources botsource.Store

	// SandboxDefault / SandboxHostState carry the operator's
	// ITERION_SANDBOX_DEFAULT / ITERION_SANDBOX_HOST_STATE (cfg.Sandbox.*) into
	// the engine. Without this the cloud runner read them (config/env.go) then
	// dropped them: a bot's `sandbox: auto` on the kubernetes driver hard-errored
	// on host_state=auto (no host fs to bind) even with
	// ITERION_SANDBOX_HOST_STATE=none set, because the runner never wired the
	// value the way pkg/cli/run.go does for `iterion run`.
	SandboxDefault   string
	SandboxHostState string

	// SandboxOverride carries ITERION_SANDBOX_OVERRIDE (cfg.Sandbox.Override)
	// into the engine at CLI-override strength, where "none" beats a
	// workflow's inline `sandbox:` block. Set to "none" on runners that are
	// themselves the isolation boundary (a k8s runner pod shipping its own
	// toolchain): a bot's sandbox block — written for local runs — must not
	// spawn a sibling sandbox pod there. SandboxDefault cannot express this
	// (a workflow block outranks the default tier).
	SandboxOverride string

	// SandboxDrivers is the driver set the no-sandbox file-secret gate's
	// sandbox probe (runtime.RunWillBeSandboxed) selects from. Nil — every
	// production deployment — means the shipped registry, the same default
	// the engine selects its driver from (runtime.WithSandboxDrivers is the
	// engine-side twin of this seam). Set it in tests to pin the host's
	// driver answer, which is otherwise whatever this machine happens to
	// have installed.
	SandboxDrivers map[string]sandbox.DriverConstructor

	// BoardFor, when non-nil, resolves the tenant-scoped board store a
	// sandboxed node's board MCP calls dispatch to (C082 on the cloud path,
	// #2632): the runner mints a per-node token against an in-process
	// registry, and the engine's per-run gateway listener serves the
	// grant-scoped routes (/api/v1/mcp/board + /api/v1/mcp/runs) to the
	// sibling sandbox pod, which reaches them at the runner pod IP — the
	// same path the egress proxy advertises. The tenant a token may touch
	// is pinned at mint time from the run MESSAGE, never from the request.
	// nil → sandboxed board-emit stays disabled, the pre-#2632 behaviour.
	BoardFor func(tenantID string) native.BoardStore
}

// Runner is the long-running consumer loop.
type Runner struct {
	cfg      Config
	consumer *natsq.Consumer

	// completionNotifier POSTs a run-completion webhook when a run
	// carrying a callback URL reaches a terminal state. Built in New;
	// no-op unless the run requested a callback.
	completionNotifier *notify.Notifier

	// boardMCP serves the token-gated host MCP routes (/api/v1/mcp/board +
	// /api/v1/mcp/runs) to sandboxed runs over the engine's per-run gateway
	// listener; boardTokens holds the grants the per-node minter registers.
	// Both nil unless Config.BoardFor is wired (#2632).
	boardMCP    http.Handler
	boardTokens *hostmcp.Registry

	mu      sync.Mutex
	current *inFlight          // non-nil while a run is being processed; guarded by mu
	cancel  context.CancelFunc // loop-context canceller installed by Run; guarded by mu

	// Probe state (see health.go). lastTick is the unix-nano stamp of the
	// consume loop's most recent iteration — what tells a wedged loop from
	// an idle one, and (non-zero) that the loop started at all. draining is
	// set at the top of Shutdown.
	draining atomic.Bool
	lastTick atomic.Int64
	// Warm pauses (ADR-183, warm_hold.go): the run's warm subject, and the
	// signal that parks every hold once the runner drains.
	warmTransport   warmTransport
	warmMu          sync.Mutex
	warmDrain       chan struct{}
	warmDrainClosed bool
	// presencePaused is set while the loop holds its fetches because the
	// fleet registry has not stored this runner's record recently
	// (presenceAllowsFetch). The probes report it, and the stall detector
	// abstains while it holds: a loop that does not pull is no witness of
	// whether the consumer delivers.
	presencePaused atomic.Bool

	// logWriters maps an in-flight run to its RunLogStore batching
	// writer so the store's LogPositionFn hook (logWriterTotal) can
	// stamp Event.LogOffset. See runlog_writer.go.
	logWritersMu sync.Mutex
	logWriters   map[string]*runLogWriter

	// runEngines maps an in-flight run to its Engine so the store's
	// ActiveDurationFn hook (activeDurationTotal) can stamp
	// Event.ActiveMs with the run's monotonic SharedBudget elapsed —
	// the cloud twin of the runview Service wiring. Guarded by its own
	// mutex (the engine is registered slightly later than the log
	// writer, in processOne after construction). See runlog_writer.go.
	runEnginesMu sync.Mutex
	runEngines   map[string]*runtime.Engine

	// steer maps an in-flight run to its live-steering state (override
	// channel + command-id dedup cache) so the per-run NATS subscriber
	// can push bump_loop / raise_budget into the engine. See steer.go.
	steerMu sync.Mutex
	steer   map[string]*runSteerState
	// steerAckFn / steerAckTimeout are test seams for the steering
	// transport (default: NATS PublishSteerAck / 4s engine wait).
	steerAckFn      func(runID, commandID string, body []byte) error
	steerAckTimeout time.Duration

	// ssrfPinUnavailableOnce demotes the expected, permanent "hosts file not
	// writable" SSRF IP-pin condition (non-root runner + kubelet-managed
	// /etc/hosts) to a single info log for the runner's lifetime, instead of a
	// per-clone warn that trains operators to ignore warns. See prepareRepoWorkspace.
	ssrfPinUnavailableOnce sync.Once

	// sandboxRuns maps an in-flight run to its live sandbox Run handle
	// (registered by the engine's sandbox-run observer) so the mid-run
	// credential refreshers can write rotated tokens THROUGH into the
	// sandbox — the k8s workspace is a tar COPY, so a host-side rewrite
	// alone never reaches it. See sandbox_registry.go.
	sandboxRunsMu sync.Mutex
	sandboxRuns   map[string]sandbox.Run

	// lockLivenessOverride declares, in unit tests without a queue, that
	// the store's run lock is a liveness authority (the filesystem flock
	// is one). False in production; the runner reads r.cfg.NATS then.
	lockLivenessOverride bool
	// maxDeliverOverride pins the redelivery budget in unit tests without
	// a queue. 0 in production; the runner reads r.cfg.NATS then.
	maxDeliverOverride int
	// Test seam for the final delivery archives (publishDeliveryArchive);
	// production uses NATS.PublishDLQ.
	dlqArchive func(context.Context, jsDelivery, string) error
	// publishTimeout bounds ONLY the DLQ publish of publishDeliveryArchive, so a
	// test can exhaust a publish deadline in microseconds instead of waiting
	// out a broker outage. 0 in production (archiveWriteTimeout). It must
	// never reach the audit context: shortening both would expire the audit
	// write too, and the regression would then fail WITH the fix applied —
	// proving the opposite of what it exists to prove.
	publishTimeout time.Duration
}

type inFlight struct {
	runID string
	// delivery only reports progress: processOne dispatches it once the
	// engine returns, and the run holds its lease until then.
	delivery progressReporter
	// cancelFn cancels the run context WITH A CAUSE (context.CancelCause).
	// The cause is the single source of the shutdown-vs-operator decision:
	// runtime.ErrRunInterrupted (runner drain / lost heartbeat) → the engine
	// writes failed_resumable and the run auto-resumes; runtime.ErrRunCancelled
	// (operator cancel subject) → terminal cancelled. This replaces inferring
	// intent from the loop ctx, which would misclassify an operator cancel
	// arriving during a (up-to-DrainTimeout-long) lame-duck drain and
	// resurrect a deliberately-cancelled run.
	cancelFn context.CancelCauseFunc
	// done is closed once processOne has Ack'd or Nak'd the delivery.
	// Shutdown selects on it to avoid double-acting on a delivery
	// processOne already finalised.
	done chan struct{}
}

const (
	// DrainModeComplete (default) is the lame-duck posture: on SIGTERM the
	// runner stops fetching new runs but lets the in-flight one finish
	// before exiting, so a rolling deploy interrupts nothing.
	DrainModeComplete = "complete"
	// DrainModeInterrupt cancels the in-flight run immediately on SIGTERM,
	// checkpoints it, and lets it auto-resume on a healthy pod — the fast
	// path for an urgent (e.g. security) deploy.
	DrainModeInterrupt = "interrupt"
	// DefaultDrainTimeout is the lame-duck ceiling when unset.
	DefaultDrainTimeout = 8 * time.Hour
	// interruptCheckpointGrace bounds how long Shutdown waits, after
	// capping a lame-duck run at the ceiling, for the engine's checkpoint +
	// status promotion to land before best-effort naking.
	interruptCheckpointGrace = 30 * time.Second
)

// DrainTimeout reports the lame-duck ceiling so the entrypoint can size the
// Shutdown context to it (single source of truth for the bound).
func (r *Runner) DrainTimeout() time.Duration { return r.cfg.DrainTimeout }

// DrainMode reports the resolved drain mode.
func (r *Runner) DrainMode() string { return r.cfg.DrainMode }

// New builds a runner from the supplied dependencies and creates the
// JetStream consumer. The actual loop starts via Run.
func New(ctx context.Context, cfg Config) (*Runner, error) {
	if cfg.NATS == nil {
		return nil, fmt.Errorf("runner: NATS connection is required")
	}
	if cfg.Store == nil {
		return nil, fmt.Errorf("runner: Store is required")
	}
	if cfg.RunnerID == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = fmt.Sprintf("runner-%d", time.Now().UnixNano())
		}
		cfg.RunnerID = host
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 20 * time.Second
	}
	if cfg.PendingPoll == 0 {
		cfg.PendingPoll = 15 * time.Second
	}
	if cfg.FetchWait == 0 {
		cfg.FetchWait = 5 * time.Second
	}
	if cfg.DrainMode == "" {
		cfg.DrainMode = DrainModeComplete
	}
	if cfg.DrainTimeout == 0 {
		cfg.DrainTimeout = DefaultDrainTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = iterlog.NewFromEnv(os.Stderr)
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = os.TempDir()
	}

	cons := cfg.PreparedConsumer
	if cons == nil {
		var err error
		cons, err = cfg.NATS.NewConsumer(ctx)
		if err != nil {
			return nil, err
		}
	}
	// Run-completion webhook notifier (the env-configured construction
	// every settling lane shares — see notify.NewFromEnv).
	notifier := notify.NewFromEnv(cfg.Logger, 0)
	r := &Runner{cfg: cfg, consumer: cons, completionNotifier: notifier, warmTransport: cfg.NATS}
	r.boardMCP, r.boardTokens = boardMCPWiring(cfg)
	return r, nil
}

// boardMCPWiring builds the sandboxed host-MCP transport (C082 on the cloud
// path, #2632): one mux + one in-process registry for the pod's lifetime.
// The listener is per run (the engine binds it beside the sandbox); tokens
// are per node, minted scoped to the node's capabilities and pinned to the
// run's tenant. The registry never leaves the pod: the only listener that
// checks these tokens is the one this process serves. nil BoardFor → the
// transport stays off, the pre-#2632 behaviour.
func boardMCPWiring(cfg Config) (http.Handler, *hostmcp.Registry) {
	if cfg.BoardFor == nil {
		return nil, nil
	}
	mux := http.NewServeMux()
	tokens := hostmcp.NewRegistry()
	hostmcp.RegisterBoardRoutes(mux, "/api/v1/mcp/board", hostmcp.BoardResolver(cfg.BoardFor), tokens)
	hostmcp.RegisterRunsRoutes(mux, "/api/v1/mcp/runs", cfg.Store, tokens)
	return mux, tokens
}

// SetRolloutState publishes the final epoch claim into runner health just
// before the entrypoint exposes the Runner to probes or starts Run. It must be
// called before concurrent use.
func (r *Runner) SetRolloutState(self, highWater uint64, superseded bool) {
	if r == nil {
		return
	}
	r.cfg.RunnerEpoch = self
	r.cfg.HighWaterEpoch = highWater
	r.cfg.Superseded = superseded
}

// Run drains the queue until ctx is cancelled. Each iteration fetches
// one message, processes it synchronously, and acks (or naks/terms
// on failure). Returns ctx.Err() when shut down cleanly.
func (r *Runner) Run(ctx context.Context) error {
	loopCtx, cancel := context.WithCancel(ctx)
	// Publish the loop canceller under mu: Shutdown reads it from another
	// goroutine, so an unsynchronised write here is a data race (and the
	// Go memory model permits Shutdown to observe a stale nil and silently
	// skip cancelling the loop, defeating the graceful drain).
	r.mu.Lock()
	r.cancel = cancel
	r.mu.Unlock()
	defer cancel()

	r.tick() // the probes' "started" signal (health.go)
	r.cfg.Logger.Info("runner: started, runnerID=%s workdir=%s", r.cfg.RunnerID, r.cfg.WorkDir)

	// NATS queue depth gauge: every PendingPoll the runner samples the
	// JetStream consumer info and publishes the Pending count to the
	// Prometheus registry. KEDA scales on the same value via the
	// nats-jetstream scaler — this gauge gives operators a parallel
	// signal in their own dashboards without competing with the scaler.
	if r.cfg.Metrics != nil {
		errtrack.Go("runner.pollPending", func() { r.pollPending(loopCtx) })
	}
	// K8s sandbox reaper (ADR-070): at boot + on a ticker, a healthy
	// runner force-deletes the orphaned sandbox pod + both Secrets +
	// NetworkPolicy of any run no longer held by a NATS lease. This is
	// the managed-cloud counterpart to the runview.Service reaper, which
	// never fires in the cloud (lock-less store + no runview.Service) —
	// closing the OOM-with-surviving-pod plaintext-credential leak that
	// the ownerReference cascade misses (the pod UID survives a container
	// restart). No-op when not in-cluster / no NATS. See reaper.go.
	errtrack.Go("runner.sandboxReaper", func() { r.runSandboxReaper(loopCtx) })
	// Stamp Event.LogOffset from the per-run log writer on stores that
	// support the hook (mongo + filesystem both do) — the cloud twin of
	// the runview Service wiring, powering per-node log slicing.
	if setter, ok := r.cfg.Store.(logPositionSetter); ok {
		setter.SetLogPositionFn(r.logWriterTotal)
	}
	// Same seam: stamp Event.ActiveMs from the run's monotonic
	// SharedBudget elapsed so the studio active timer excludes OS-suspend.
	if setter, ok := r.cfg.Store.(activeDurationSetter); ok {
		setter.SetActiveDurationFn(r.activeDurationTotal)
	}

	for {
		// Liveness stamp: proof the loop is still cycling. An idle loop
		// ticks every FetchWait; a busy one stops ticking, which the probe
		// reads as "busy", not "wedged" (see health.go).
		r.tick()
		select {
		case <-loopCtx.Done():
			r.cfg.Logger.Info("runner: ctx done — exiting loop")
			return loopCtx.Err()
		default:
		}

		if !r.presenceAllowsFetch() {
			select {
			case <-time.After(presencePauseDelay):
			case <-loopCtx.Done():
				return loopCtx.Err()
			}
			continue
		}

		delivery, err := r.consumer.Fetch(loopCtx, r.cfg.FetchWait)
		if err != nil {
			if errors.Is(err, natsq.ErrNoMessage) {
				continue // long-poll elapsed; loop back
			}
			if errors.Is(err, context.Canceled) {
				return err
			}
			if r.consumer.RecoverIfGone(loopCtx, err) {
				// A sibling's stall self-heal deleted the consumer under
				// us and this pod rebuilt its handle; CreateOrUpdate is
				// idempotent, racing pods converge on one consumer.
				r.cfg.Logger.Warn("runner: the runs consumer was deleted (a pod's stall self-heal) — recreated, fetching resumes")
				continue
			}
			if natsq.IsLeadershipChange(err) {
				// The Oct 30 wedge (#2890) opened with exactly this
				// signal: the election costs seconds, but it can freeze
				// the durable consumer's raft state, after which every
				// fetch long-polls an empty answer forever — silent,
				// since ErrNoMessage logs nothing. Verify the posture
				// right away instead of waiting for the (minutes-long)
				// stall detector: a healthy election costs ~a second,
				// and only the frozen shape pays a recreate.
				r.logLeadershipRecovery(r.consumer.RecoverFromLeadershipChange(loopCtx, r.cfg.LeadershipVerifyWindow, r.cfg.DisableStallSelfHeal))
				continue
			}
			r.cfg.Logger.Warn("runner: fetch error: %v (backing off)", err)
			select {
			case <-time.After(2 * time.Second):
			case <-loopCtx.Done():
				return loopCtx.Err()
			}
			continue
		}

		r.processOne(loopCtx, delivery)
	}
}

// Shutdown signals the loop to stop fetching new messages and then, per
// DrainMode, either lets the in-flight run finish (lame-duck, default) or
// cancels it immediately for a checkpoint-resume. An interrupted run is
// promoted to failed_resumable and redelivered by processOne, so a rolling
// deploy never strands a run. `ctx` carries the drain ceiling
// (DrainTimeout); k8s terminationGracePeriodSeconds is the hard external
// bound. Plan §F T-28.
//
// Narrow benign race: a delivery Fetched in the instant before SIGTERM may
// not have published r.current yet, so Shutdown sees nil and returns
// without engaging the drain machinery for it. The run still executes
// safely on its decoupled runCtx (the process stays alive because Run
// blocks in processOne) — only the DrainTimeout ceiling is skipped;
// terminationGracePeriodSeconds remains the hard bound and the orphan
// sweeper recovers anything the SIGKILL leaves `running`. No state is lost.
func (r *Runner) Shutdown(ctx context.Context) error {
	// Flip readiness first: a pod that may sit in a lame-duck drain for
	// hours must not look like a fresh one to an operator or a rollout.
	r.draining.Store(true)
	// A draining runner keeps no run warm: its holds park now, so the
	// drain below waits on parks, not on windows.
	r.closeWarmDrain()
	r.mu.Lock()
	cur := r.current
	cancel := r.cancel
	r.mu.Unlock()

	// Stop fetching new deliveries. The in-flight run's context is
	// decoupled from the loop context (see processOne), so this does NOT
	// cancel the running run — Shutdown owns that decision below.
	if cancel != nil {
		cancel()
	}
	// Only now is the runner draining in the registry's sense: it takes no
	// new run, so the engine floor may stop counting its build. Recorded
	// off this path — the drain below never waits on the registry.
	r.markDraining()
	if cur == nil {
		return nil
	}

	if r.cfg.DrainMode == DrainModeInterrupt {
		// Cancel the in-flight run now and wait only long enough for
		// processOne to checkpoint + nak; it auto-resumes on a healthy pod
		// from the redelivery. The wait is the SHORT checkpoint grace, not
		// the caller's drain ceiling: this mode exists to leave quickly, and
		// an engine that does not unwind promptly (a delegate ignoring its
		// ctx, a stuck subprocess) would otherwise hold the pod for the full
		// ceiling — the opposite of what the operator asked for. A checkpoint
		// that misses the window is recovered by the orphan sweeper.
		capCtx, capCancel := context.WithTimeout(context.Background(), interruptCheckpointGrace)
		defer capCancel()
		r.cancelAndAwaitCheckpoint(cur, capCtx)
		return nil
	}

	// Lame-duck (complete): let the in-flight run finish. The loop is
	// single-threaded and blocked inside processOne, and the run's
	// heartbeat keeps its NATS lease + ack window alive, so the pod stays
	// up (until the k8s grace ceiling) while the run runs to completion —
	// interrupting nothing.
	r.cfg.Logger.Info("runner: draining — letting in-flight run %s finish (lame-duck, ceiling %s)", cur.runID, r.cfg.DrainTimeout)
	select {
	case <-cur.done:
		r.cfg.Logger.Info("runner: in-flight run %s finished during drain", cur.runID)
	case <-ctx.Done():
		// Ceiling hit (or k8s grace about to SIGKILL): cap the run within a
		// short bounded window so it checkpoints + auto-resumes elsewhere.
		r.cfg.Logger.Warn("runner: drain ceiling reached for run %s — capping for checkpoint resume", cur.runID)
		capCtx, cancel := context.WithTimeout(context.Background(), interruptCheckpointGrace)
		defer cancel()
		r.cancelAndAwaitCheckpoint(cur, capCtx)
	}
	return nil
}

// cancelAndAwaitCheckpoint cancels the in-flight run so the engine unwinds
// via handleContextDoneWithCheckpoint (preserving the checkpoint), extends
// the ack window, and waits for processOne to finalise (promote to
// failed_resumable + nak). If waitCtx expires first, the run is still
// unwinding and holds its lease: a sibling handed the delivery now would
// only find the lock held, and spend a delivery per try. processOne
// dispatches it once the engine returns; a pod that dies first leaves it to
// the ack deadline. Shared by the interrupt drain and the lame-duck ceiling
// cap.
func (r *Runner) cancelAndAwaitCheckpoint(cur *inFlight, waitCtx context.Context) {
	// Cancel WITH the interrupted cause so the engine writes failed_resumable
	// (auto-resume) rather than terminal cancelled — the shutdown-vs-operator
	// decision lives entirely in this cause.
	cur.cancelFn(runtime.ErrRunInterrupted)
	logDeliveryErr(r.cfg.Logger, "in-progress-shutdown", cur.runID, cur.delivery.InProgress())
	select {
	case <-cur.done:
		r.cfg.Logger.Info("runner: in-flight run %s interrupted + checkpointed for resume", cur.runID)
	case <-waitCtx.Done():
		r.cfg.Logger.Warn("runner: drain grace expired for run %s — it still unwinds; its delivery is dispatched when the engine returns", cur.runID)
	}
}

// processOne validates, locks, executes a single delivery. The
// per-run context inherits from the runner's loop context so
// shutdown unwinds cleanly via handleContextDoneWithCheckpoint
// (preserving the checkpoint for resume).
func (r *Runner) processOne(parent context.Context, delivery *natsq.Delivery) {
	msg, ok := r.decodeOrTerm(delivery)
	if !ok {
		return
	}

	logger := r.cfg.Logger
	// The attempt count on the opening line pairs the run with its JetStream
	// delivery for every line that follows.
	logger.Info("runner: processing run %s (workflow=%s delivery=%d)", msg.RunID, msg.WorkflowName, delivery.NumDelivered())

	// runs_active{status=running}: incremented as soon as the runner
	// commits to executing this delivery (post-decode), decremented in
	// the deferred block below regardless of outcome. run_duration_seconds
	// is observed once with the final terminal status so percentile
	// dashboards stay clean even when a run nak's mid-flight.
	start := time.Now()
	finalStatus := "failed"
	if r.cfg.Metrics != nil {
		r.cfg.Metrics.RunsActive.WithLabelValues("running").Inc()
		defer func() {
			r.cfg.Metrics.RunsActive.WithLabelValues("running").Dec()
			r.cfg.Metrics.RunDurationSeconds.WithLabelValues(finalStatus).Observe(time.Since(start).Seconds())
		}()
	}

	spanCtx, span := r.startProcessSpan(parent, delivery, msg)
	// Decouple the run's cancellation from the loop context: a SIGTERM
	// cancels loopCtx to stop fetching, but the in-flight run must NOT die
	// with it — Shutdown drives run cancellation explicitly per drain mode
	// (lame-duck lets it finish; interrupt cancels it via cur.cancelFn).
	// WithoutCancel keeps the OTel span/trace values while severing the
	// parent-chain cancel. WithCancelCause lets each cancel site stamp WHY
	// (drain/heartbeat → ErrRunInterrupted → resumable; operator subject →
	// ErrRunCancelled → terminal), which the engine reads via context.Cause.
	runCtx, runCancel := context.WithCancelCause(context.WithoutCancel(spanCtx))
	defer runCancel(nil)
	defer func() {
		span.SetAttributes(attribute.String("iterion.run.status", finalStatus))
		if finalStatus == "failed" || finalStatus == "lock_held" {
			span.SetStatus(codes.Error, finalStatus)
		}
		span.End()
	}()

	done := make(chan struct{})
	inflight := &inFlight{runID: msg.RunID, delivery: delivery, cancelFn: runCancel, done: done}
	r.mu.Lock()
	r.current = inflight
	r.mu.Unlock()
	// Registered LAST, so it runs FIRST on the way out. Beyond the close
	// ordering below, that position bounds the liveness probe's blind
	// spot: between clearing current and the loop's next tick the runner
	// reads "idle with an old tick", so this must not drift later in the
	// defer chain (health.go).
	defer func() {
		// Close before nilling: a Shutdown that captured the cur
		// pointer must always observe the channel close.
		close(done)
		r.mu.Lock()
		r.current = nil
		r.mu.Unlock()
	}()

	// Subscribe to the cancel subject for this run. A POST cancel on
	// the API publishes on iterion.cancel.<run_id>; we react by cancelling
	// runCtx with the OPERATOR cause, so the engine writes terminal
	// cancelled (never resurrected), distinct from a shutdown-drain cancel.
	if _, err := r.cfg.NATS.SubscribeCancel(runCtx, msg.RunID, store.LeaseIdentity{TenantID: msg.TenantID, Pool: msg.RunnerPool}, func() { runCancel(runtime.ErrRunCancelled) }); err != nil {
		logger.Warn("runner: subscribe cancel %s: %v (continuing without)", msg.RunID, err)
	}

	// Live steering: register the override channel BEFORE the engine is
	// built (the engine picks it up at construction via
	// steerChannelFor), then subscribe the per-run steer subject. Same
	// lifecycle as the cancel subscription — torn down with runCtx.
	r.registerSteerChannel(runCtx, msg.RunID)
	defer r.unregisterSteerChannel(msg.RunID)
	if _, err := r.cfg.NATS.SubscribeSteer(runCtx, msg.RunID, store.LeaseIdentity{TenantID: msg.TenantID, Pool: msg.RunnerPool}, func(body []byte, cmdID string) {
		r.handleSteerDelivery(msg.RunID, body, cmdID)
	}); err != nil {
		logger.Warn("runner: subscribe steer %s: %v (steering disabled for this run)", msg.RunID, err)
	}

	// Cooperative cancel check: if the server flipped the run to
	// cancelled before we picked it up (T-32 cancel-queued path),
	// ack the JetStream delivery without doing any work.
	pre := r.lastDeliveryDisposition(r.resolveDeliveryPreconditions(runCtx, msg), delivery.NumDelivered())
	preFmt, preArgs := withDeliveryAttempt(pre.logFmt, pre.logArgs, delivery.NumDelivered(), delivery.StreamSeq())
	logAt(logger, pre.level, preFmt, preArgs...)
	if !pre.proceed {
		finalStatus = pre.finalStatus
		if pre.skippedRetry != "" {
			r.recordRetrySkipped(msg, pre.skippedRetry, pre.skippedCause, nil, "")
		}
		r.dispatchPickup(msg, delivery, pre, logger)
		return
	}

	if !r.verifyTenantOrTerm(pre, msg, delivery, logger) {
		finalStatus = "tenant_mismatch"
		return
	}

	// The pool admission (plan v2.1 D4'): the pod serves ONE pool — a
	// delivery stamped for another pool, or whose frozen document stamp
	// disagrees with its message, is a corrupted or replayed publish.
	// Executing it under either pool's scope is the leak #2029 exists to
	// make possible.
	if !r.verifyPoolOrTerm(pre, msg, delivery, logger) {
		finalStatus = "pool_mismatch"
		return
	}

	// The binding the pickup observed rides the delivery: every later read
	// of the run is made under it (readRun).
	runCtx = withPickedRun(runCtx, pre.picked)
	boundCtx, formatErr := store.BindRunValueFormat(runCtx, pre.preRun)
	if formatErr != nil {
		finalStatus = "value_format_refused"
		logDeliveryErr(logger, "term-value-format", msg.RunID, delivery.Term())
		return
	}
	runCtx = boundCtx

	lock, lockOK, lockStatus := r.acquireRunLock(runCtx, msg, delivery, logger)
	if !lockOK {
		finalStatus = lockStatus
		return
	}
	defer func() {
		// Surface release errors at warn level so a stuck KV entry
		// (network partition, permissions) shows up in the runner
		// logs instead of being silently dropped — without this, an
		// expired-but-not-deleted lease blocks siblings for the full
		// LockTTL window with no operator visibility. An identity
		// refusal is the takeover class, not the stuck-KV class: same
		// ERROR level the heartbeat uses mid-run.
		if err := lock.Unlock(); err != nil {
			if errors.Is(err, natsq.ErrLeaseIdentityMismatch) {
				logger.Error("runner: lock release for %s refused — the lease belongs to another admitted identity: %v", msg.RunID, err)
			} else {
				logger.Warn("runner: lock release for %s: %v", msg.RunID, err)
			}
		}
	}()

	if stale, ok := r.supersededUnderLock(runCtx, msg, logger); ok {
		stale = r.lastDeliveryDisposition(stale, delivery.NumDelivered())
		logAt(logger, stale.level, stale.logFmt, stale.logArgs...)
		finalStatus = stale.finalStatus
		dispatchPrecondition(logger, delivery, stale, msg.RunID)
		return
	}

	// A doc still `running` now that we hold its lock has no live lease
	// holder: an orphan to adopt, or a lapsed-but-alive pod still
	// unwinding — decided under the lock, never before it. A deferred
	// answer releases the lock on the way out.
	if pre.preRun.Status == store.RunStatusRunning {
		adopt := r.lastDeliveryDisposition(r.adoptRunningUnderLock(runCtx, msg, pre.preRun, delivery, time.Now().UTC()), delivery.NumDelivered())
		logAt(logger, adopt.level, adopt.logFmt, adopt.logArgs...)
		if !adopt.proceed {
			finalStatus = adopt.finalStatus
			dispatchPrecondition(logger, delivery, adopt, msg.RunID)
			return
		}
	}

	// The capacity guard (loop_capacity.go): a delivery whose message carries
	// its admission's places proves them under the lock, before anything
	// executes, on the status the transit write finds. Every exit below
	// dispatches through rec, so the transit's end knows whether the queue
	// hands the delivery back.
	rec := &nakRecorder{jsDelivery: delivery}
	capacity, capacityOut, capacityProceeds := r.capacityAtPickup(runCtx, msg, pre.preRun, delivery.NumDelivered(), logger)
	if capacity != nil {
		defer func() {
			capacity.endUnlessRedelivered(rec.nakked && r.maxDeliver() > 0 && delivery.NumDelivered() < r.maxDeliver())
		}()
		runCtx = withCapacityGuard(runCtx, capacity)
	}
	if !capacityProceeds {
		logAt(logger, capacityOut.level, capacityOut.logFmt, capacityOut.logArgs...)
		finalStatus = capacityOut.finalStatus
		dispatchPrecondition(logger, rec, capacityOut, msg.RunID)
		return
	}

	// The lease is held by the heartbeat through the engine's teardown and
	// the runner's post-engine steps, within LeaseUnwindCeiling once the run
	// can be resumed, and let go before the terminal Ack/Nak below: the
	// heartbeat issues periodic InProgress() on this same delivery, and one
	// landing after the Ack/Nak would log a spurious already-acked error.
	var usage *metricsEmitter
	err := r.executeHoldingLease(runCtx, runCancel, msg, pre.preRun, lock, delivery, &usage)
	// The engine has returned: a run born again under its ID since the pickup
	// is the successor's, and nothing below — a park, a release, the
	// continuation promote, an announced outcome, a re-offer — acts on it.
	// The delivery's own pool lease is reported final and its capacity
	// transit forgotten, as the capacity park leaves a successor
	// (leaveToSuccessorOrReoffer).
	if !stoppedAttempt(err) {
		if born := r.bornAgainAfterEngine(runCtx, msg, logger); born != nil {
			if capacity != nil {
				capacity.disown()
			}
			r.reportDeliveryPoolSpend(runCtx, msg, usage, err, false)
			out := incarnationChangedOutcome(msg, born)
			logAt(logger, out.level, out.logFmt, out.logArgs...)
			finalStatus = out.finalStatus
			dispatchPrecondition(logger, rec, out, msg.RunID)
			return
		}
	}
	if capacity != nil {
		if status, handled := capacity.afterEngine(runCtx, err, rec, usage); handled {
			finalStatus = status
			return
		}
	}

	if err != nil && !codemodeQuotaQueuedAt(msg).IsZero() {
		// A newer flip can land during pre-engine work. Even a preflight
		// failure must then follow the superseded path rather than publish
		// an outcome, release the pause, or park the newer attempt.
		if _, stale := r.supersededUnderLock(runCtx, msg, logger); stale {
			err = fmt.Errorf("%w: run %s: codemode quota queue marker changed during preflight", runtime.ErrResumeSuperseded, msg.RunID)
		}
	}
	// An attempt stopped before execution does not report, release, park,
	// promote or announce an outcome. Only a queued supersession retains the
	// existing rollback/reoffer window; a status-only stop acknowledges.
	if stoppedAttempt(err) {
		out := r.stoppedAttemptOutcome(runCtx, msg, err, delivery.NumDelivered())
		logAt(logger, out.level, out.logFmt, out.logArgs...)
		finalStatus = out.finalStatus
		dispatchPrecondition(logger, rec, out, msg.RunID)
		return
	}

	var unapplied *unappliedQuotaUsageRefusal
	if errors.As(err, &unapplied) {
		var interim bool
		finalStatus, interim = r.finishUnappliedQuotaUsageRefusal(runCtx, msg, unapplied, rec, logger)
		if finalStatus == "quota_not_applied" || finalStatus == "quota_refusal_release_failed" {
			r.reportDeliveryPoolSpend(runCtx, msg, usage, err, interim)
		}
		return
	}

	// Run-outcome side effects (completion webhook + run.<outcome> event →
	// push notifications, chained triggers) fire ONLY when this delivery
	// reaches a FINAL disposition: an ack, or a park (usage-window retry /
	// DLQ). A plain Nak with redeliveries remaining means the platform
	// itself is about to auto-resume the run — firing there pushed one
	// "run failed" episode per redelivery (the episode key deliberately
	// folds updated_at so a LATER real re-failure notifies again), i.e. up
	// to MaxDeliver notifications for a single deterministic failure
	// within a minute. A non-operator interruption (runner drain / lost
	// heartbeat, ErrRunInterrupted) is excluded for the same reason on its
	// own path: the engine wrote failed_resumable and the redelivery
	// auto-resumes, so a fire here would ping on every deploy.
	outcome := classifyExecResult(err, msg.RunID)
	fireOutcome := func() {
		if !errors.Is(err, runtime.ErrRunInterrupted) {
			r.fireCompletionNotifier(msg)
			r.fireOutcomeEvent(msg, err)
		}
	}

	// The park branches below (usage-window / DLQ) are final by
	// construction and fire through the closure's interruption guard
	// alone; the plain dispatch path at the bottom consults
	// outcomeSideEffectsFire.

	// Checked BEFORE the DLQ park so a usage-window failure on the FINAL
	// delivery still arms a retry instead of being parked: the window is
	// exactly the condition that makes every prior delivery useless, so
	// reaching delivery 8 is evidence for retrying later, not against it.
	// Close the credential-pool lease unless JetStream is about to hand the
	// SAME sealed bundle to another pod — the only case where a later
	// attempt still runs on this lease and can report against it. A parked
	// delivery (usage-window retry, DLQ) is final for this bundle: an armed
	// retry re-publishes and acquires afresh, and a DLQ'd run never comes
	// back. Reporting `interim` there would strand the donor's slot and
	// committed allowance until the 12h lease TTL. The park reports the
	// lease itself (parkUsageLimitRetry).
	if handled, retryStatus := r.parkUsageLimitRetry(runCtx, err, rec, msg, usage, logger); handled {
		switch retryStatus {
		case incarnationChangedStatus:
			// The run is the successor's: nothing of this delivery is
			// announced, and its transit is forgotten (leaveToSuccessorOrReoffer).
			if capacity != nil {
				capacity.disown()
			}
		case identityUnconfirmedStatus:
			// Re-offered: no final disposition, nothing to announce.
		default:
			fireOutcome()
		}
		finalStatus = retryStatus
		return
	}

	if handled, dlqStatus := r.parkOnDLQOnFinalDelivery(err, delivery, msg, logger); handled {
		r.reportDeliveryPoolSpend(runCtx, msg, usage, err, false)
		fireOutcome()
		finalStatus = dlqStatus
		return
	}

	// Interim only when JetStream will really redeliver. A Nak does not
	// imply one: ErrRunInterrupted (drain / lost heartbeat) is exempt from
	// the DLQ park above, so on its LAST permitted delivery it Naks into
	// nothing — and a lease left open there strands the donor's slot and
	// committed allowance until the 12h TTL.
	redeliverable := r.cfg.NATS != nil && delivery.NumDelivered() < r.cfg.NATS.MaxDeliver()
	r.reportDeliveryPoolSpend(runCtx, msg, usage, err, isNakAction(outcome.action) && redeliverable)

	// A resume the engine refused before its claim goes back to the status
	// it came from (releaseRefusedResume). A paused run is waiting again,
	// as it was: no outcome happened to announce.
	var released store.RunStatus
	if !isNakAction(outcome.action) {
		released = r.releaseRefusedResume(msg, err, logger)
	}
	if releasedOutcomeFires(err, outcome.action, released) {
		fireOutcome()
	}
	// The continuation promote: only the RUNNER knows whether a Nak
	// really means a redelivery (the engine has no queue topology, so
	// its park writers leave continuation unknown). Promote to
	// redelivery_pending at the actual Nak — a same-status write that
	// states ownership without touching the engine's cause or message,
	// and without inventing an episode. A Nak into nothing (last
	// permitted delivery of an ErrRunInterrupted, exempt from DLQ)
	// stays unknown, which is honest: nobody owns that run's future.
	//
	// The promote also starts the run's capacity transit (ADR-167 C1): the
	// run keeps the places its admission reserved until the instant written
	// here, at this runner's clock, so the redelivery finds them held.
	if isNakAction(outcome.action) && redeliverable && r.cfg.Store != nil {
		bg, cancel := context.WithTimeout(context.WithoutCancel(runCtx), 10*time.Second)
		sctx := store.WithIdentity(bg, msg.TenantID, msg.OwnerID)
		until := r.transitUntil(time.Now())
		changed, serr := r.cfg.Store.UpdateRunOutcome(sctx, msg.RunID, store.RunStatusFailedResumable, "",
			store.RunOutcomeMeta{Continuation: store.ContinuationRedeliveryPending, ContinuationUntil: until, ExactQueuedAt: codemodeQuotaQueuedAt(msg)},
			[]store.RunStatus{store.RunStatusFailedResumable})
		if serr != nil {
			logger.Warn("runner: continuation promote for %s: %v", msg.RunID, serr)
		} else if changed && capacity != nil {
			capacity.own(until, nil)
		}
		cancel()
		// A DELAYED redelivery leaves the run parked for minutes with
		// nothing on its timeline between two attempts: say why, and for
		// how long, where the operator reads.
		if outcome.action == actionNakDelayed {
			r.recordRedeliveryDeferred(msg, outcome, err, delivery.NumDelivered(), r.cfg.NATS.MaxDeliver())
		}
	}
	r.recordDeliveryEnd(msg, err, outcome.finalStatus, released)
	logAt(logger, outcome.level, outcome.logFmt, outcome.logArgs...)
	finalStatus = outcome.finalStatus
	dispatchExecOutcome(logger, rec, outcome, msg.RunID)
}

// recordRedeliveryDeferred puts a delayed redelivery on the run's
// timeline — the only trace, between two attempts, of why the run sits
// failed_resumable and when the next pod picks it up. Best-effort and
// bounded like every teardown-path timeline write: a wedged store must
// not pin the pod, and a missed event never changes the disposition.
func (r *Runner) recordRedeliveryDeferred(msg *queue.RunMessage, outcome execOutcome, execErr error, delivered, maxDeliver int) {
	if r.cfg.Store == nil {
		return
	}
	data := map[string]any{
		"reason":        outcome.finalStatus,
		"delay_seconds": int(outcome.delay / time.Second),
		"delivery":      delivered,
		"max_deliver":   maxDeliver,
	}
	if execErr != nil {
		data["error"] = execErr.Error()
	}
	wctx, cancel := context.WithTimeout(context.Background(), parkStoreOpTimeout)
	defer cancel()
	idCtx := store.WithIdentity(wctx, msg.TenantID, msg.OwnerID)
	if _, err := r.cfg.Store.AppendEvent(idCtx, msg.RunID, store.Event{
		Type: store.EventRunRedeliveryDeferred,
		Data: data,
	}); err != nil {
		r.cfg.Logger.Warn("runner: run %s: could not emit run_redelivery_deferred: %v", msg.RunID, err)
	}
}

// recordRunnerBuild stamps the build that is about to EXECUTE this run
// beside the one that launched it, and says out loud when the two differ.
//
// A WARN, never a refusal: skew is normal for the whole length of every
// rolling deploy, and refusing on it would stop the fleet each time. What
// was NOT normal is that the run said nothing — five runs died in 75 s on
// a five-release skew and the operator had to compare the healthz of two
// deployments to find out. The pair on the document is what makes it
// answerable from the run alone.
func (r *Runner) recordRunnerBuild(ctx context.Context, msg *queue.RunMessage, launched *store.Run) {
	self := appinfo.FullVersion()
	launcher := ""
	if launched != nil {
		launcher = strings.TrimSpace(launched.IterionVersion)
	}
	if launcher != "" && launcher != self {
		r.cfg.Logger.Warn("runner: run %s was launched by iterion %s and runs on %s — a workflow compiled by one build is executing on another (normal during a rolling deploy; if the run fails to load its IR, align the two)",
			msg.RunID, launcher, self)
	}
	if r.cfg.Store == nil {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), parkStoreOpTimeout)
	defer cancel()
	idCtx := store.WithIdentity(wctx, msg.TenantID, msg.OwnerID)
	if err := r.cfg.Store.SetRunnerVersion(idCtx, msg.RunID, self); err != nil {
		// Observational: a run whose build stamp did not land still runs.
		r.cfg.Logger.Warn("runner: run %s: could not stamp the runner build: %v", msg.RunID, err)
	}
}

// recordRetrySkipped puts on the run's timeline the fact that no further
// attempt follows. A failed_resumable row is otherwise ambiguous — a
// redelivery in flight and a redelivery deliberately dropped look the same
// — so the operator either waits for a pod that never comes or reads the
// two deployments' logs to find out. Best-effort and bounded like every
// teardown-path timeline write.
//
// released is the status a resume refused before its claim went back to
// (releaseRefusedResume), empty when the run was not released: the event
// then says where the run waits.
//
// refusal is the error that decided it, nil when only the document's code
// and error are known (a redelivery dropped on the document's code). The
// remedy the hint names is the refusal's own, else its code's
// (runtime.RemedyOf, runtime.CodeRemedy); "fix the cause, then --force" is
// left to a failure that names none: --force never cures a scratch that did
// not travel, and an operator sent there comes back to the same refusal.
// announceWithdrawnMCP says what the workspace-trust floor took from the run's
// MCP catalog: a warning naming each server with its plugin, and one
// workspace_trust_withdrawal event on the run's timeline, before any node runs.
// A trusted run withdraws nothing and says nothing.
func (r *Runner) announceWithdrawnMCP(ctx context.Context, msg *queue.RunMessage, withdrawn []ir.WithdrawnMCPServer) {
	if len(withdrawn) == 0 {
		return
	}
	items := make([]string, 0, len(withdrawn))
	for _, w := range withdrawn {
		if w.Name == "" {
			items = append(items, w.Source)
			continue
		}
		items = append(items, w.Name+" ("+w.Source+")")
	}
	const reason = "this run's workspace was not written by its tenant, and an ambient MCP server runs where the agent runs — " +
		"its launcher reads its own configuration from the checkout, with the server's secret in its environment"
	r.cfg.Logger.Warn("runner: run %s: MCP servers withdrawn (%s): %s", msg.RunID, strings.Join(items, ", "), reason)
	if r.cfg.Store == nil {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), parkStoreOpTimeout)
	defer cancel()
	idCtx := store.WithIdentity(wctx, msg.TenantID, msg.OwnerID)
	if _, err := r.cfg.Store.AppendEvent(idCtx, msg.RunID, store.Event{
		Type: store.EventWorkspaceTrustWithdrawal,
		Data: map[string]any{"withdrawn": "mcp_servers", "items": items, "reason": reason},
	}); err != nil {
		r.cfg.Logger.Warn("runner: run %s: could not emit workspace_trust_withdrawal: %v", msg.RunID, err)
	}
}

func (r *Runner) recordRetrySkipped(msg *queue.RunMessage, code store.FailureCode, cause string, refusal error, released store.RunStatus) {
	if r.cfg.Store == nil {
		return
	}
	wctx, cancel := context.WithTimeout(context.Background(), parkStoreOpTimeout)
	defer cancel()
	idCtx := store.WithIdentity(wctx, msg.TenantID, msg.OwnerID)
	remedy := runtime.RemedyOf(refusal)
	if remedy.Hint == "" {
		remedy = runtime.CodeRemedy(code)
	}
	why := "re-executing would run the same step against the same inputs"
	todo := "fix the cause, then `iterion resume --force`"
	if released != "" {
		why = "the resume was refused before it claimed the run, which is back to " + string(released)
		todo = "fix the cause, or resume with --force"
	}
	hint := why + "; " + todo
	switch {
	case released != "" && code == store.FailureIRUnloadable:
		hint = why + ": this runner cannot load the IR the server compiled; align the runner with the server, then resume"
	case released != "" && code == store.FailureBotRequiresNewerEngine:
		hint = why + ": the bot requires a newer engine than this runner; bump the runner image, then resume"
	case remedy.Hint != "":
		hint = why + "; " + remedy.Hint
	}
	data := map[string]any{
		"reason": "deterministic",
		"code":   string(code),
		"error":  cause,
		"hint":   hint,
	}
	if remedy.AlsoNeedsForce {
		data["also_needs_force"] = true
	}
	if released != "" {
		data["status"] = string(released)
	}
	if _, err := r.cfg.Store.AppendEvent(idCtx, msg.RunID, store.Event{
		Type: store.EventRunRetrySkipped,
		Data: data,
	}); err != nil {
		r.cfg.Logger.Warn("runner: run %s: could not emit run_retry_skipped: %v", msg.RunID, err)
	}
}

// recordDeliveryEnd puts an executed delivery's end on the run's timeline
// when no further attempt follows (recordsRetrySkipped), with the error that
// decided it: its code, its words and its remedy.
func (r *Runner) recordDeliveryEnd(msg *queue.RunMessage, execErr error, finalStatus string, released store.RunStatus) {
	if !recordsRetrySkipped(finalStatus, released) {
		return
	}
	r.recordRetrySkipped(msg, refusalCode(execErr), execErr.Error(), execErr, released)
}

// recordsRetrySkipped reports that a delivery's end is put on the run's
// timeline as run_retry_skipped: a deterministic failure, which is not
// redelivered, and any resume the runner put back where it came from — its
// own verdicts (an IR it cannot load, a bot above its engine) included.
func recordsRetrySkipped(finalStatus string, released store.RunStatus) bool {
	return finalStatus == "deterministic_failure" || released != ""
}

// releaseRefusedResume puts back where it came from a resume the engine
// refused before claiming it, and returns that status (empty when the run
// was not released). The publisher flipped the run to queued before
// publishing, and a refusal the runner acks is never redelivered: without
// this the run sat queued until the orphan sweeper — past the redelivery
// window, never while the consumer has a backlog — flipped it
// failed_resumable, losing both the status it was resumed from (a paused
// run's pending question with it) and the refusal's code. The doc decides,
// never the error: only this attempt, and only while nobody claimed it — a
// run the engine claimed is no longer queued, and a newer resume carries a
// newer QueuedAt.
func (r *Runner) releaseRefusedResume(msg *queue.RunMessage, execErr error, logger *iterlog.Logger) store.RunStatus {
	if msg == nil || msg.Resume == nil || execErr == nil || r.cfg.Store == nil {
		return ""
	}
	rel := store.AsQueuedResumeReleaser(r.cfg.Store)
	if rel == nil {
		return ""
	}
	publishedAt, perr := time.Parse(time.RFC3339Nano, msg.PublishedAtRFC)
	if perr != nil {
		logger.Warn("runner: run %s: the resume ended before any claim, but its published_at %q does not parse — the run stays queued: %v", msg.RunID, msg.PublishedAtRFC, perr)
		return ""
	}
	to := msg.Resume.PriorStatus
	if !to.CanOperatorResume() {
		to = store.RunStatusFailedResumable
	}
	meta := store.RunOutcomeMeta{Code: refusalCode(execErr), ExactQueuedAt: codemodeQuotaQueuedAt(msg)}
	switch {
	case to == store.RunStatusCancelled:
		// Nobody cancelled anything anew: the run keeps the cancel's code.
		meta.Code, meta.Continuation = store.FailureCancelled, store.ContinuationFinal
	case !to.IsPaused():
		meta.Continuation = store.ContinuationFinal
	}
	ctx, cancel := context.WithTimeout(context.Background(), parkStoreOpTimeout)
	defer cancel()
	sctx := store.WithIdentity(ctx, msg.TenantID, msg.OwnerID)
	changed, err := rel.ReleaseQueuedRunIfAttempt(sctx, msg.RunID, to, runtime.OperatorMessage(execErr), publishedAt, meta)
	switch {
	case err != nil:
		logger.Warn("runner: run %s: could not put the refused resume back to %s — the run stays queued: %v", msg.RunID, to, err)
		return ""
	case !changed:
		return ""
	}
	logger.Info("runner: run %s: resume refused before its claim — the run is back to %s", msg.RunID, to)
	return to
}

// refusalCode is the typed code of a refusal: the engine's, or the runner's
// own verdict on a bundle it will not run.
func refusalCode(err error) store.FailureCode {
	switch {
	case errors.Is(err, ErrIRUnloadable):
		return store.FailureIRUnloadable
	case errors.Is(err, ErrBotRequiresNewerEngine):
		return store.FailureBotRequiresNewerEngine
	}
	return runtimeCodeOf(err)
}

// releasesRefusedResumes reports that a refusal of msg, before any claim,
// will be put back where the resume came from (releaseRefusedResume) — so a
// writer of its own verdict leaves the run to it.
func (r *Runner) releasesRefusedResumes(msg *queue.RunMessage) bool {
	if msg == nil || msg.Resume == nil || r.cfg.Store == nil || store.AsQueuedResumeReleaser(r.cfg.Store) == nil {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, msg.PublishedAtRFC)
	return err == nil
}

// outcomeSideEffectsFire reports whether a delivery ending on the plain
// dispatch path (no park) is a FINAL disposition that must fire the
// run-outcome side effects (completion webhook + run.<outcome> event). A
// Nak — immediate or delayed — is not final: JetStream redelivers and the
// run auto-resumes, so user-facing "run failed" episodes must wait for a
// disposition that actually settles the run. Named (rather than inlined)
// so the err → fires mapping is pinned by a table test next to
// TestClassifyExecResult.
func outcomeSideEffectsFire(execErr error, action deliveryAction) bool {
	return !errors.Is(execErr, runtime.ErrRunInterrupted) && !stoppedAttempt(execErr) && !isNakAction(action)
}

// releasedOutcomeFires is outcomeSideEffectsFire once the release of a
// refused resume is known (releaseRefusedResume): a run put back to its
// pause is waiting again, and one put back to its cancel stays cancelled —
// neither is an outcome to announce.
func releasedOutcomeFires(execErr error, action deliveryAction, released store.RunStatus) bool {
	return outcomeSideEffectsFire(execErr, action) && released != store.RunStatusCancelled && !released.IsPaused()
}

// startProcessSpan builds the runner-side OTel root span for this
// delivery. It inherits the publisher's trace (so engine spans hang off
// the originating studio span — plan §F T-41), stamps tenant + owner on
// the context (so every downstream Mongo write picks them up and every
// read stays scoped to the run's tenant — re-validated against the
// loaded run doc below), and starts the iterion.runner.process_one
// span. The span ends in a deferred block in processOne; finalStatus is
// set at every exit path.
func (r *Runner) startProcessSpan(parent context.Context, delivery *natsq.Delivery, msg *queue.RunMessage) (context.Context, trace.Span) {
	// Inherit the publisher's trace so OTel spans created by the
	// engine appear under the originating studio span (plan §F T-41).
	traced := delivery.PropagateTraceTo(parent)
	// Stamp tenant + owner from the message into ctx so every
	// downstream Mongo write picks them up and every Mongo read
	// stays scoped to the run's tenant. The runner trusts the
	// publisher to have set these from a verified Identity; we
	// re-validate against the loaded run doc below.
	traced = store.WithIdentity(traced, msg.TenantID, msg.OwnerID)
	// Root span for the runner-side execution. Per-node spans created
	// inside engine.Run hang off this one, so a single trace covers
	// API → queue → runner → node graph. The span ends in the deferred
	// block below; finalStatus is set at every exit path.
	return otel.Tracer(tracerName).Start(traced, "iterion.runner.process_one",
		trace.WithAttributes(
			attribute.String("iterion.run_id", msg.RunID),
			attribute.String("iterion.workflow_name", msg.WorkflowName),
			attribute.String("iterion.workflow_hash", msg.WorkflowHash),
			attribute.String("iterion.tenant_id", msg.TenantID),
		),
	)
}

// fireCompletionNotifier fires the run-completion webhook (no-op unless
// the run carries a callback URL). FireForRun re-reads the persisted run
// and gates on the terminal status via shouldNotify — paused runs (the
// run is not done, just waiting) and usage parks (failed_resumable with a
// retry armed on a provider wall — the same wait, keyed on the persisted
// wall) are filtered there, so no error-type guard is needed here. The
// resume that actually terminates fires it then; a run whose retry is
// abandoned never resumes, and the sweeper's settlement fires it instead.
// Mirrors runview.spawnRun's in-process fire (same shouldNotify
// authority) so cloud and local behave identically.
func (r *Runner) fireCompletionNotifier(msg *queue.RunMessage) {
	if r.completionNotifier == nil {
		return
	}
	nctx := store.WithIdentity(context.Background(), msg.TenantID, msg.OwnerID)
	r.completionNotifier.FireForRun(nctx, r.cfg.Store, msg.RunID)
}

// fireOutcomeEvent publishes the run-outcome trigger.Event onto the events
// bus — the runner-side twin of runview.emitRunOutcome, sharing the same
// trigger.BuildRunOutcome authority. Fired after the execution attempt with
// the checkpoint already persisted, so a human-input pause carries its
// pending interaction_id. Best-effort: a publish failure is logged, never
// fails the delivery (the usernotify sweep reconciles missed episodes).
func (r *Runner) fireOutcomeEvent(msg *queue.RunMessage, execErr error) {
	if r.cfg.Events == nil {
		return
	}
	ectx := store.WithIdentity(context.Background(), msg.TenantID, msg.OwnerID)
	ev := trigger.BuildRunOutcome(ectx, r.cfg.Store, msg.RunID, execErr)
	if err := r.cfg.Events.Publish(ectx, ev); err != nil {
		r.cfg.Logger.Warn("runner: publish %s trigger event for run %s: %v", ev.Kind, msg.RunID, err)
	}
}

// executeRun hydrates the IR from the message, builds the runtime
// engine + Claw executor, then dispatches to Run or Resume based on
// the message shape.
//
// The return is named so the deferred spend accounting can see how the
// attempt ended: a credential pool must know whether it was a provider
// quota window or a rejected credential that stopped the run, not merely
// how much it cost.
// usageOut, when non-nil, receives the run's metrics emitter as soon as it
// exists so the CALLER can report pool spend once it knows the delivery's
// real disposition. The pool report cannot live in this function's defer:
// whether an attempt is the last one — parked on the DLQ rather than
// redelivered — is decided above, after this returns.
//
// engineReturned, when non-nil, is called the moment the engine returns,
// with whether a resume can wait on the run (awaitedAfterEngine): what
// follows — the git snapshot, the bank, the upload, the deferred records — is
// the runner's post-engine work, which the lease covers within
// postEngineCeiling when one can (leaseHold).
func (r *Runner) executeRun(ctx context.Context, msg *queue.RunMessage, usageOut **metricsEmitter, engineReturned func(awaited bool)) (execErr error) {
	invocation, err := store.PrepareRunInvocation(ctx, r.cfg.Store, store.ExistingRunInvocation{ID: msg.RunID})
	if err != nil {
		return r.refuseUnpreparedInvocation(ctx, msg, err)
	}
	ctx = invocation.Context
	// Honour a per-run wall-clock budget the message carries
	// (queue.RunMessage.TimeoutSec). No producer sets it today: the
	// field is the runner's side of an operator-level deadline, and a
	// delivery that carries one parks a human-gate pause at once rather
	// than hold it warm (warmWindow). The DSL budget (max_duration) is
	// enforced inside the engine either way.
	if msg.TimeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(msg.TimeoutSec)*time.Second)
		defer cancel()
	}

	wf, err := loadWorkflow(ctx, msg, store.AsIRBlobStore(r.cfg.Store), r.cfg.Logger)
	if err != nil {
		if errors.Is(err, ErrIRUnloadable) {
			r.failUnloadableIR(ctx, msg, err)
			return err
		}
		return r.refuseBeforeEngine(ctx, msg, "workflow", err)
	}

	// Launch-time budget overrides (studio Launch modal / API `budget`
	// object). Applied BEFORE the cloud ceiling below so a tenant's
	// override can only lower the effective caps, never pierce the
	// platform ceiling.
	if err := applyBudgetOverrides(wf, msg.Budget, r.cfg.Logger); err != nil {
		return r.refuseBeforeEngine(ctx, msg, "budget", err)
	}

	// Multitenant safeguard: clamp the workflow budget to the platform's hard
	// ceiling so a tenant's bot — however large its declared budget, and
	// especially an `as X(unbounded)` loop whose fuel falls back to
	// budget.MaxIterations — can never exceed what the platform allows. The
	// tenant cannot raise this; it only ever lowers (or, for an unbudgeted
	// bot, imposes) the limits. See ir.Budget.ClampToCeiling.
	applyCloudBudgetCeiling(wf, r.cfg.Logger)

	// Phase C: fetch + decrypt the per-run sealed credentials bundle when the
	// publisher attached one — BEFORE the repo clone + executor so all three
	// see the credentials in ctx. The result lives only in ctx; the runner
	// process itself stays clean of plaintext keys.
	ctx, cleanup, credErr := r.injectCredentials(ctx, msg)
	if cleanup != nil {
		defer cleanup()
	}
	if credErr != nil {
		// A run whose publisher sealed credentials the runner cannot open
		// MUST NOT proceed without them: everything downstream fails on
		// symptoms that never name this cause (a credential-less clone, an
		// unauthenticated LLM call). Returning routes through the ordinary
		// nak/redelivery path — the sealed bundle deliberately survives
		// non-terminal outcomes precisely so a redelivery can re-fetch it.
		// A run with no bundle at all (SecretsRef == "") still proceeds:
		// injectCredentials returns nil for that legitimate case.
		return r.refuseBeforeEngine(ctx, msg, "credentials", fmt.Errorf("runner: credentials inject %s: %w", msg.RunID, credErr))
	}

	// Usage cap, pre-flight. Placed after the credentials (which name the
	// subscription this run would draw on) and before the clone and the
	// container: at this point the run has cost nothing yet, so a capped
	// run parks for free instead of paying a workspace and one LLM call to
	// rediscover a ceiling another pod already measured.
	if capErr := r.admitAttempt(ctx, wf, msg); capErr != nil {
		return capErr
	}

	// Workspace: an inbound webhook/repo-bound run carries RepoURL/RepoSHA —
	// clone it into a per-run dir (authed with the bound forge token for a
	// private repo) and point the engine there so ${PROJECT_DIR} is the repo
	// under review. Otherwise use the runner's base WorkDir.
	workDir := r.cfg.WorkDir
	// gitBase is the clone's HEAD before the workflow runs — or, when a
	// re-execution restored the chain an earlier attempt banked, the base that
	// chain forked from — the baseline the per-run commit/file view and the
	// bank are measured against. Captured here (while the clone is on-disk)
	// so recordRunGitMeta can persist the commit/file metadata into the store
	// before the pod's ephemeral workspace is wiped; the server pod, which
	// has no worktree, serves the panels from that.
	// A pin with no repository to clone is a pin nobody can enforce:
	// prepareRepoWorkspace — which holds both the guard and the commit
	// comparison — is entered only when RepoURL is set, so this message would
	// run in the pod's own workdir while its run document advertises an
	// admitted commit. Refused here, at the branch that decides there is no
	// repo workspace, because that is the only place the shape is visible.
	if strings.TrimSpace(msg.RepoSHAExpected) != "" && strings.TrimSpace(msg.RepoURL) == "" {
		return r.refuseBeforeEngine(ctx, msg, "repository_pin", fmt.Errorf("runner: run %s: admitted for commit %s but carries no repository to clone — refusing rather than running with the pin unenforced", msg.RunID, msg.RepoSHAExpected))
	}
	gitBase := ""
	if strings.TrimSpace(msg.RepoURL) != "" {
		cloneStart := time.Now()
		repoDir, baseline, derr := r.prepareRepoWorkspace(ctx, wf, msg)
		// Observed on BOTH outcomes (a clone that limps 10 minutes into an
		// auth failure is exactly what the histogram exists to show), with
		// the same nil guard every other Metrics site carries.
		if r.cfg.Metrics != nil {
			r.cfg.Metrics.WorkspaceCloneDuration.Observe(time.Since(cloneStart).Seconds())
		}
		if derr != nil {
			return r.refuseBeforeEngine(ctx, msg, "workspace", fmt.Errorf("runner: prepare repo workspace for %s: %w", msg.RunID, derr))
		}
		workDir = repoDir
		if baseline != "" {
			gitBase = baseline
		} else if head, herr := gitlib.RevParseHead(repoDir); herr == nil {
			gitBase = head
		} else {
			r.cfg.Logger.Warn("runner: run %s: capture git baseline: %v", msg.RunID, herr)
		}
		defer func() { _ = os.RemoveAll(repoDir) }()
	}

	// Resolve the MCP catalog (project .mcp.json + enabled-plugin servers)
	// against the run's workspace. loadWorkflow → ir.Compile only builds the
	// graph; it does NOT merge plugin/project MCP servers — that is
	// PrepareWorkflow's job, and the studio/CLI run paths call it via
	// runview.compileWith. The runner hydrates from a pre-compiled AST and so
	// must call it explicitly here, else wf.ResolvedMCPServers stays empty,
	// buildMCPManager returns a nil manager, and every `mcp.<server>.*`
	// wildcard resolves to zero tools (the firecrawl/repo-falcon plugins were
	// silently inert in cloud runs). The clone IS the project, so workDir is
	// both the project dir (.mcp.json) and the run workspace ({{workspace}})
	// — stated, never derived (#1800). Fail loudly on a malformed catalog
	// rather than run a bot missing the tools it declared. Resolved for the
	// run's own trust, the one its engine is launched with.
	if err := mcp.PrepareWorkflow(wf, workDir, workDir, msg.Trust, r.cfg.Logger); err != nil {
		if errors.Is(err, mcp.ErrWithdrawnMCPServer) {
			r.recordTrustRefusal(ctx, msg, "mcp_servers", err)
		}
		return r.refuseBeforeEngine(ctx, msg, "mcp", fmt.Errorf("runner: resolve MCP servers for %s: %w", msg.RunID, err))
	}
	if wf.MCPPrepared != nil {
		r.announceWithdrawnMCP(ctx, msg, wf.MCPPrepared.Withdrawn)
	}

	// No-sandbox file secrets: a workflow with `as: file` secrets whose run
	// will NOT execute in a container — no sandbox declared, an explicit
	// override none, or a `sandbox: auto` this host degrades to unsandboxed
	// — needs them materialized as 0600 files at their mount paths in the
	// runner pod so the in-pod agent can read them — e.g. review-pr's
	// forge_token for glab. Removed on return.
	fileSecrets, rm, ferr := r.materializeFileSecretsNoSandbox(ctx, wf, runtime.EngineRepoRoot(workDir), msg.BotSourceTier)
	if rm != nil {
		// Always schedule cleanup, even on error: materialize returns a
		// non-nil remover covering the files it wrote BEFORE failing, so
		// partial 0600 secret files (e.g. forge_token) don't leak on disk.
		defer rm()
	}
	if ferr != nil {
		r.cfg.Logger.Warn("runner: materialize file secrets %s: %v", msg.RunID, ferr)
	}
	// Mid-run refresh of materialised file secrets: the bundle value is a
	// launch-time snapshot and a GitHub App installation token lives 1h, so
	// a long (or redelivered) run would push/comment with a dead credential.
	// The server-side refresh worker keeps the STORE record fresh; re-read
	// it and rewrite the file so `cat` at use time gets a live token.
	//
	// secretGuard is the late-bound handle the rotation loops register each
	// rotated value on (#2756): BuildExecutor builds the run's guard AFTER
	// these loops arm, so they read it through the holder per tick.
	secretGuard := &runSecretGuard{}
	if len(fileSecrets) > 0 && r.cfg.GenericSecrets != nil {
		if creds, ok := secrets.CredentialsFromContext(ctx); ok && len(creds.GenericRefs) > 0 {
			refreshCtx, stopRefresh := context.WithCancel(ctx)
			defer stopRefresh()
			errtrack.Go("runner.refreshFileSecrets", func() {
				r.refreshFileSecretsLoop(refreshCtx, msg.TenantID, creds.GenericRefs, fileSecrets, secretGuard)
			})
		}
	}
	// Same rotation problem for the token GIT uses. Independent of the file
	// secrets above: a repo-targeted run has a forge token even when the
	// workflow declares no `as: file` secret at all, and its push is the last
	// thing the run does — hours after the credential was minted.
	if msg.RepoURL != "" && workDir != "" {
		if ref := r.gitCredentialSecretRef(ctx); ref != "" {
			gitCredCtx, stopGitCred := context.WithCancel(ctx)
			defer stopGitCred()
			errtrack.Go("runner.refreshGitCredentials", func() {
				r.refreshGitCredentialsLoop(gitCredCtx, msg.TenantID, ref, msg.RunID, workDir, msg.RepoURL, secretGuard)
			})
		}
	}

	// Isolate the forge CLI (glab/gh) auth config to a PER-RUN directory so a
	// bot's `glab auth login` / `gh auth login` can never leak its forge
	// identity to a LATER run on the same (reused) runner pod. Without this,
	// glab persists its token in $HOME/.config/glab-cli; a subsequent run
	// whose `glab auth status` reports "ok" (against the stale token) skips
	// re-login and posts under the PREVIOUS run's bot account — a cross-run /
	// cross-tenant forge-identity leak (observed live: a review summary posted
	// under a prior run's identity). The per-run forge_token FILE is already
	// isolated above; this isolates the CLI's own persisted auth. The delegate
	// subprocess inherits these from os.Environ(); no-op for sandboxed runs
	// (fresh container HOME). Safe because each runner pod processes one
	// run at a time (sequential fetch loop).
	if cliDir, derr := os.MkdirTemp("", "iterion-cli-"); derr == nil {
		prevGlab, hadGlab := os.LookupEnv("GLAB_CONFIG_DIR")
		prevGH, hadGH := os.LookupEnv("GH_CONFIG_DIR")
		_ = os.Setenv("GLAB_CONFIG_DIR", filepath.Join(cliDir, "glab"))
		_ = os.Setenv("GH_CONFIG_DIR", filepath.Join(cliDir, "gh"))
		defer func() {
			if hadGlab {
				_ = os.Setenv("GLAB_CONFIG_DIR", prevGlab)
			} else {
				_ = os.Unsetenv("GLAB_CONFIG_DIR")
			}
			if hadGH {
				_ = os.Setenv("GH_CONFIG_DIR", prevGH)
			} else {
				_ = os.Unsetenv("GH_CONFIG_DIR")
			}
			_ = os.RemoveAll(cliDir)
		}()
	} else {
		r.cfg.Logger.Warn("runner: isolate forge CLI config %s: %v", msg.RunID, derr)
	}

	// Per-run log persistence (ADR-053): tee the engine logger into the
	// store's RunLogStore so the server pod can live-stream and replay
	// the run's log without a shared filesystem. The offset seed makes a
	// resumed/redelivered run append after the persisted tail. Flushes
	// ride a background ctx carrying the run's tenant identity — NOT the
	// run ctx — so a cancelled run still flushes its final lines. Built
	// BEFORE the executor so the executor's agent-stream lines (the
	// `[node#iter/backend]` tool/LLM tags the studio's per-node Logs tab
	// filters on) persist too — not only the engine's node-level lines.
	// A FORK even without a RunLogStore: this handle is what buildExecutor
	// sets the run's secret matcher on (iterion#2822), and the pod runs
	// many runs through one r.cfg.Logger — setting it there would let the
	// next run replace this one's matcher mid-flight.
	runLogger := r.cfg.Logger.WithOwnRedactor()
	if ls := store.AsRunLogStore(r.cfg.Store); ls != nil {
		idCtx := store.WithIdentity(context.WithoutCancel(ctx), msg.TenantID, msg.OwnerID)
		seed, serr := ls.RunLogSize(idCtx, msg.RunID)
		if serr != nil {
			r.cfg.Logger.Warn("runner: run %s: seed log offset: %v — starting at 0", msg.RunID, serr)
		}
		w := newRunLogWriter(idCtx, ls, msg.RunID, seed, r.cfg.Logger)
		defer func() { _ = w.Close() }()
		r.registerLogWriter(msg.RunID, w)
		defer r.unregisterLogWriter(msg.RunID)
		runLogger = runLogger.WithWriter(io.MultiWriter(r.cfg.Logger.Writer(), w))
	}

	// DSL-declared supervisors run on the pod alongside the engine —
	// this path builds its engine directly (no runview.Launch), so it
	// wires the hub + coordinators itself, exactly like the CLI. The hub
	// is created BEFORE the executor so it also rides the backend-hook
	// seam (the only one carrying assistant_text / tool events). The
	// run-level override travels on the queue (msg.Supervisors); the
	// pod's ITERION_SUPERVISORS is the layer below.
	var superviseHub *supervise.EventHub
	if len(wf.Supervisors) > 0 && supervise.DeclaredEnabledOrWarn(msg.Supervisors, len(wf.Supervisors), runLogger) {
		superviseHub = supervise.NewEventHub()
	}
	var hookObservers []func(store.Event)
	if superviseHub != nil {
		hookObservers = []func(store.Event){superviseHub.Publish}
	}
	executor, usage, err := r.buildExecutor(ctx, msg, wf, workDir, runLogger, hookObservers, secretGuard)
	if err != nil {
		return r.refuseBeforeEngine(ctx, msg, "executor", err)
	}
	defer closeExecutor(executor)

	if usageOut != nil {
		*usageOut = usage
	}
	// Charge the run's spend whatever the outcome — paused, cancelled and
	// failed attempts incurred real LLM spend. The credential pool's half is
	// reported by the caller instead, which alone knows whether this
	// delivery is the last one. Ctx captures the credentials the executor
	// runs under so #659 pt 2's `last_used_at` bump reads the same
	// fingerprints the delegate actually spent tokens on.
	defer func() { r.recordOrgSpend(ctx, msg, usage) }()

	finalizationRun, ferr := r.readFinalizationRun(ctx, msg)
	if ferr != nil {
		return r.refuseBeforeEngine(ctx, msg, "finalization", ferr)
	}
	// The attempt that follows a pull answers its credential window's probe
	// (probe_answer.go), from the record read before the engine runs.
	r.armProbeAnswer(msg, usage, finalizationRun, runLogger)
	defer usage.waitProbeAnswer()

	engineOpts := []runtime.EngineOption{
		runtime.WithLogger(runLogger),
		runtime.WithWorkflowHash(msg.WorkflowHash),
		runtime.WithWorkDir(workDir),
		// The frozen pool stamp reaches the engine so any document the run
		// writes (resume re-stamps, child flows) keeps naming the pool —
		// the admission compares document ≡ message, and a doc the engine
		// rebuilt without the stamp would contradict its own message.
		runtime.WithRunnerPool(msg.RunnerPool),
		// The launch fact the isolation floor (#1959) judges: which
		// bot-resolution tier served this run. From the MESSAGE (queue v28),
		// not a document read — the same doctrine as Trust above it — and
		// the engine stamps it onto the document for the floors that read
		// there (a local resume, a subbot's child row).
		runtime.WithBotSourceTier(msg.BotSourceTier),
		// The same stamping for the workspace's trust (#1768): the wire
		// message carries Trust and RepoSHAExpected (the clone gate reads
		// them), and the subbot child already stamps its document — without
		// the twin here a TOP-LEVEL untrusted run's document read as
		// trusted, and the fork-lane admissions (the sandbox credential
		// refusal) never judged it. Empty-safe: a trusted launch stamps
		// nothing, so this is inert until the lane marks a run untrusted.
		runtime.WithTrust(msg.Trust, msg.RepoSHAExpected),
		// The frozen content boundary rides beside the pool stamp: the
		// same doc ≡ message rule, and a doc the engine rebuilt without it
		// would read unstamped to every server-side guard.
		runtime.WithContentBoundary(msg.ContentBoundary),
		// The launch-time overrides an attempt carries are durable run
		// intent: feeding them to the engine lets its run-doc stamp persist
		// a resume re-statement, so the next silent resume (the retry
		// sweeper, a studio answer) replays THE OPERATOR'S latest choice,
		// not the launch's original one. Without this the re-state lived
		// for one attempt (found by tour 2, executed).
		// The launch-time overrides an attempt carries are durable run
		// intent: feeding them to the engine lets its run-doc stamp persist
		// a resume re-statement, so the next silent resume (the retry
		// sweeper, a studio answer) replays THE OPERATOR'S latest choice,
		// not the launch's original one. Without this the re-state lived
		// for one attempt (found by tour 2, executed).
		// Sandbox defaults from the operator config (ITERION_SANDBOX_DEFAULT /
		// ITERION_SANDBOX_HOST_STATE). pkg/cli/run.go wires these for `iterion
		// run`; the cloud runner must too — else cfg.Sandbox.* is read and
		// dropped and a bot's `sandbox: auto` hard-errors on the kubernetes
		// driver (host_state=auto has no host filesystem to bind).
		runtime.WithSandboxDefault(r.cfg.SandboxDefault),
		// The publish-time platform-resolved `sandbox: auto` fallback image
		// (schema v9). Empty leaves the engine's own env/built-in resolution.
		// Reading it from the MESSAGE, not a live setting, is what keeps a
		// redelivery or checkpoint re-claim in the same environment.
		runtime.WithSandboxDefaultImage(msg.SandboxImage),
		runtime.WithSandboxHostStateDefault(r.cfg.SandboxHostState),
		// CLI-strength override (ITERION_SANDBOX_OVERRIDE): "none" on a
		// runner that is itself the isolation boundary beats a bot's inline
		// sandbox block, so the run executes directly in the runner pod.
		runtime.WithSandboxOverride(r.cfg.SandboxOverride),
		// Engine-side twin of Config.SandboxDrivers: the gate's probe and
		// the engine select from the same set. Nil is a no-op (shipped
		// registry) on both sides.
		runtime.WithSandboxDrivers(r.cfg.SandboxDrivers),
		// The launch-time decision, carried on the wire (schema v7). Without
		// it the pod resolves the guard from the workflow and its own (empty)
		// environment, so an operator's `--loop-budget-guard off` on a bot
		// that declares nothing would run guarded anyway.
		runtime.WithLoopBudgetGuard(msg.LoopBudgetGuard),
		// Recovery recipes. Every other host wires these (pkg/cli/run.go,
		// pkg/runview, pkg/dispatcher); the cloud runner did not, so
		// recovery.Classify was never called on the one surface that runs
		// unattended — no transient-network backoff, no compaction retry,
		// and every terminal failure reported as EXECUTION_FAILED whatever
		// its cause. Cloud runs got strictly less recovery than a local
		// `iterion run` of the same bot.
		runtime.WithRecoveryDispatch(recovery.Dispatch(recovery.DefaultRecipes())),
	}
	// The launch-time overrides an attempt carries are durable run intent:
	// feeding them to the engine lets its run-doc stamp persist a resume
	// re-statement, so the next silent resume (the retry sweeper, a studio
	// answer) replays THE OPERATOR'S latest choice, not the launch's
	// original one. Without this the re-state lived for one attempt (found
	// by tour 2, executed).
	engineOpts = append(engineOpts, withEngineOverride(msg.Permission, msg.Codemode, msg.CodemodeBounds)...)
	if msg.ExecutionContext != nil {
		engineOpts = append(engineOpts, runtime.WithExecutionContext(msg.ExecutionContext))
	}
	// Replay the finalization decisions the launch took. Without these
	// the cloud pod skips the merge (default autoMerge=false) and loses
	// the operator's `--merge-into` / `--branch-name` / merge-strategy
	// choices — a cloud resume of a run launched `--merge-into none`
	// would silently merge anyway (#1366). The storage branch label
	// itself is keyed on the run ID by finalizeWorktree (the stable
	// key), so WithRunName here feeds display surfaces (the
	// squash-commit title), not the branch name.
	if finalizationRun != nil {
		if finalizationRun.Name != "" {
			engineOpts = append(engineOpts, runtime.WithRunName(finalizationRun.Name))
		}
		if finalizationRun.MergeInto != "" {
			engineOpts = append(engineOpts, runtime.WithMergeInto(finalizationRun.MergeInto))
		}
		if finalizationRun.BranchName != "" {
			engineOpts = append(engineOpts, runtime.WithBranchName(finalizationRun.BranchName))
		}
		if finalizationRun.MergeStrategy != "" {
			engineOpts = append(engineOpts, runtime.WithMergeStrategy(string(finalizationRun.MergeStrategy)))
		}
		engineOpts = append(engineOpts, runtime.WithAutoMerge(finalizationRun.AutoMerge))
	}
	// Sandbox-run observer: registers the live sandbox Run so the mid-run
	// credential refreshers can write rotated tokens THROUGH into the
	// container (forfait credentials + the k8s workspace's git credential
	// copy — see sandbox_registry.go), and starts the sandboxed
	// file-secret refresh loop when the run carries refreshable file
	// secrets (a `sandbox: auto` run mounts them as a launch-time
	// snapshot — docker bind-mount / k8s Secret — so a long run would
	// otherwise push/comment with a dead token, #99).
	sbObsCtx, stopSbObs := context.WithCancel(ctx)
	defer stopSbObs()
	defer r.unregisterSandboxRun(msg.RunID)
	// A workflow that declares `workspace_checkpoint: off` is telling the
	// engine it writes no commit for the repository it was pointed at — so
	// the net would hold nothing, and its push would put a branch on that
	// repository anyway. Said once, because a net silently not laid is
	// indistinguishable from one that had nothing to preserve.
	checkpointOn := runtime.WorkspaceCheckpointEnabled(wf)
	if !checkpointOn {
		r.cfg.Logger.Info("runner: run %s: workspace_checkpoint is off — the sandbox tree is NOT preserved mid-run and no checkpoint branch is pushed to the run's remote; node outputs remain durable in the store", msg.RunID)
	}
	engineOpts = append(engineOpts, runtime.WithSandboxRunObserver(
		r.sandboxRunObserver(sbObsCtx, sandboxObserverOpts{
			runID: msg.RunID, tenantID: msg.TenantID, ownerID: msg.OwnerID,
			secretRefs: r.sandboxFileSecretRefs(ctx, wf),
			checkpoint: checkpointOn,
			// The sandboxed file-secret refresher registers each rotated
			// value on the run's live guard too (#2756) — same handle the
			// pod-side loops carry, filled by buildExecutor above.
			secretGuard: secretGuard,
		})))
	// Bundle resources: a bot-qualified run attaches its bundle so the
	// engine mirrors skills/ into <workspace>/.claude/skills AND
	// provisions the bot's devbox.json (host devbox provisioning — the
	// runner pod is the isolation boundary, no sandbox starts here),
	// exactly like a local `iterion run bots/<bot>` does.
	//
	// A STORED bot (BotBundle ref — team-authored or platform override) is
	// rebuilt from the DB and REPLACES the baked lookup entirely: the baked
	// bundle is by definition the code the override exists to supersede, and
	// its skills would shadow the shipped ones by mirror precedence. That
	// path is strict where the baked one is best-effort — a ref the runner
	// cannot honor fails the attempt loudly (nak → redelivery → DLQ with an
	// actionable status) rather than running the run against stale
	// resources; a resume re-resolves the ref fresh and self-heals.
	// The parent bundle's directory, for `subbot` nodes to resolve their
	// children beside it (see subbotRunnerFor).
	parentBundleDir := ""
	snapshotRoot := ""
	// runBundle is whichever bundle this run executes with, hoisted out of the
	// two resolution branches so the engine-requirement guard below is ONE
	// point both traverse rather than a check copied into each.
	var runBundle *bundle.Bundle
	if msg.BotBundle != nil {
		b, cleanupBundle, berr := r.materializeBotBundle(ctx, msg.BotBundle)
		if berr != nil {
			return r.refuseBeforeEngine(ctx, msg, "bundle", fmt.Errorf("runner: bot bundle %s/%s@%d: %w", msg.BotBundle.TenantID, msg.BotBundle.Slug, msg.BotBundle.Version, berr))
		}
		defer cleanupBundle()
		parentBundleDir = b.Dir
		if msg.BotBundle.SnapshotDigest != "" {
			snapshotRoot = filepath.Dir(b.Dir)
		}
		runBundle = b
		engineOpts = append(engineOpts, runtime.WithBundle(b))
	} else if msg.BotID != "" && len(r.cfg.BotsPaths) > 0 {
		// Best-effort: an unresolvable bot id or a loose .bot just skips the
		// bundle with a warning — the run proceeds without skills or devbox
		// tools.
		if mainFile, rerr := botregistry.ResolveBotPath(msg.BotID, r.cfg.BotsPaths); rerr == nil {
			parentBundleDir = filepath.Dir(mainFile)
			if b, berr := bundle.OpenDir(filepath.Dir(mainFile)); berr == nil {
				runBundle = b
				engineOpts = append(engineOpts, runtime.WithBundle(b))
			} else {
				r.cfg.Logger.Warn("runner: bot %q bundle open: %v (skills not mirrored, devbox tools not provisioned)", msg.BotID, berr)
			}
		} else {
			r.cfg.Logger.Warn("runner: bot %q not resolvable in %v (skills not mirrored, devbox tools not provisioned)", msg.BotID, r.cfg.BotsPaths)
		}
	}
	// The bundle and the image that executes it move independently — a push
	// lands in a second, a runner digest bump is a deploy. A bundle that names
	// an engine this build is below is refused HERE, before the first node.
	if err := r.guardEngineRequirement(ctx, msg, runBundle); err != nil {
		return err
	}
	// Plugin/library skills the LAUNCHING instance resolved for us. This pod's
	// iterion home is ephemeral and empty, so local resolution would silently
	// find nothing but the compiled-in builtins; passing the payload (even
	// empty) makes it authoritative and suppresses that dead local lookup. A
	// missing payload is an anomaly (see contributionsEngineOptions) and is
	// never read as "nothing enabled".
	engineOpts = append(engineOpts, contributionsEngineOptions(msg.Contributions, r.cfg.Logger)...)
	// The delivery's own resume — its --force, its consent to a scratch's
	// loss, its codemode quota, its queued attempt, its receipt — applies to
	// the engine this delivery starts, never to a warm continuation of the
	// run (ADR-183), which is the human's next answer, not this delivery.
	deliveryResumeOpts := deliveryResumeOptions(msg.Resume, r.recordRunnerBuildOnResume(ctx, msg))
	if msg.Resume != nil {
		if quota := msg.Resume.CodemodeQuota; quota != nil {
			deliveryResumeOpts = append(deliveryResumeOpts, runtime.WithResumeCodemodeQueuedAt(quota.QueuedAt))
			if !msg.Resume.CodemodeQuotaSpent {
				deliveryResumeOpts = append(deliveryResumeOpts, runtime.WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: quota.Entries, Bytes: quota.Bytes}))
			}
		}
		// The claim of a queued run is this delivery's attempt's, never one
		// queued since it was published: that resume's own delivery claims
		// it, with its own consent, --force and answers.
		if publishedAt, perr := time.Parse(time.RFC3339Nano, msg.PublishedAtRFC); perr == nil {
			deliveryResumeOpts = append(deliveryResumeOpts, runtime.WithQueuedAttempt(publishedAt))
		} else {
			r.cfg.Logger.Warn("runner: run %s: the resume's published_at %q does not parse — its claim of a queued run is by status alone: %v", msg.RunID, msg.PublishedAtRFC, perr)
		}
	}
	if capacity := capacityGuardFrom(ctx); capacity != nil {
		// The claim proves the places on the document it claims from, and a park
		// the queue will redeliver starts the transit at the engine's own park
		// write.
		engineOpts = append(engineOpts, runtime.WithResumeClaimGuard(capacity.claimGuard), runtime.WithOnResumablePark(capacity.onResumablePark))
	}
	if msg.Resume != nil && msg.Resume.ReceiptID != "" {
		// The publisher already consumed ExpectedStatus in its exact CAS to
		// queued. The runner claims queued, but must retain the durable
		// receipt so reconciliation can prove whether the action happened.
		deliveryResumeOpts = append(deliveryResumeOpts, runtime.WithResumeReceiptID(msg.Resume.ReceiptID))
	}
	// Live steering: hand the engine the override channel processOne
	// registered for this run, so bump_loop / raise_budget commands
	// arriving on iterion.steer.<run_id> reach the execution loop.
	if steerCh := r.steerChannelFor(msg.RunID); steerCh != nil {
		engineOpts = append(engineOpts, runtime.WithOverrideChannel(steerCh))
	}
	// The engine's own events (chiefly node_recovery) carry classifications
	// nothing else reports. Observed through the engine's dedicated seam
	// rather than a store decorator: a decorator's method set is the
	// INTERFACE's, which would hide the concrete store's optional
	// capabilities (RunFilesStore, InteractionAnswerCAS, …) from the
	// type-assertion probes inside the engine — silently, since each one
	// degrades rather than errors.
	engineOpts = append(engineOpts, runtime.WithEventObserver(usage.observe))
	// Model-idle marker: the run reads as executing no model-calling node on
	// its views while none does (cred_slot.go); the cap counts it still.
	if slots := r.credSlotObserver(ctx, msg, wf, runLogger); slots != nil {
		engineOpts = append(engineOpts, runtime.WithEventObserver(slots.observe))
	}
	if superviseHub != nil {
		engineOpts = append(engineOpts, runtime.WithEventObserver(superviseHub.Publish))
	}
	// `subbot` nodes: the closure that compiles and runs a child bot on
	// this pod. Every other launch surface wired one; without it a subbot
	// node dies at dispatch with "no SubbotRunner is wired" — and a
	// deterministic node failure under the usage-window retry is a
	// resume loop that recreates the sandbox pod on every attempt.
	engineOpts = append(engineOpts, runtime.WithSubbotRunner(r.subbotRunnerFor(msg, parentBundleDir, workDir, runLogger, snapshotRoot)))
	// The sandboxed host-MCP transport's serving half (C082, #2632): with
	// the handler wired, the engine binds a per-run gateway-reachable
	// listener beside the sandbox (the sandbox pod reaches it at this pod's
	// IP, the same path the egress proxy advertises) and stamps the
	// endpoint onto the executor; the per-node token is minted by
	// executorSpec's BoardRegister above. SCOPED without the connector
	// facade: the pod's mux serves board + runs only (the connection plane
	// lives on the server), so a `connectors`-capability node must keep the
	// documented degradation — endpoint empty, the delegate's warning —
	// rather than an endpoint that 404s at every call. Nil handler (no
	// Config.BoardFor) leaves sandboxed board-emit disabled, as before.
	if r.boardMCP != nil {
		engineOpts = append(engineOpts, runtime.WithBoardMCPScoped(r.boardMCP, false))
	}
	// A pause at a human gate may stay warm (ADR-183): the engine offers its
	// sandbox to this delivery's holder, which keeps the run for its window.
	warm := r.newWarmHold(ctx, msg)
	engineOpts = append(engineOpts, runtime.WithWarmHolder(warm))
	engine := runtime.New(wf, r.cfg.Store, executor, append(slices.Clone(engineOpts), deliveryResumeOpts...)...)
	if superviseHub != nil {
		// The spawn resolves the run's OWN inputs: on a resume the message
		// carries none (the engine re-reads the stored ones), so read the
		// row — a pin resolved from the defaults alone would diverge from
		// the nodes it watches.
		spawnVars := msg.Vars
		if msg.Resume != nil {
			if run, err := readRun(ctx, r.cfg.Store, msg.RunID); err == nil && run.Inputs != nil {
				spawnVars = run.Inputs
			}
		}
		// The supervisors the resolver funds (ADR-161 decision 4): the
		// content boundary's refusal, then the claw arm on each evaluator's
		// model under the run's credentials — a stamped run's own sealed key
		// serves its supervisor, the pod's money does not, and a spec no
		// credential funds is dropped by name rather than refused at every
		// evaluation. The pre-flight meters this same list.
		specs := runview.FundedSupervisorSpecs(ctx, supervise.SpecsFromWorkflow(wf, engine.ResolveVars(spawnVars), modelOverridesFromMsg(msg.ModelOverrides), runLogger), msg.ContentBoundary, msg.RunnerPool, runLogger)
		// F12: a supervisor's evaluations are the run's money — each one
		// books its tokens on its own route (source supervisor:<name>), the
		// same route totals recordCredentialSpend meters per credential at
		// the run's end.
		meterSupervisorSpecs(ctx, specs, usage)
		stopSup := supervise.StartDeclared(ctx, superviseHub, &supervise.StoreInjector{Store: r.cfg.Store},
			msg.RunID, specs, runLogger)
		defer stopSup()
	}
	// Publish the engine so the store's Event.ActiveMs stamping reads
	// this run's monotonic active elapsed; drop it when the run returns.
	r.registerRunEngine(msg.RunID, engine)
	defer r.unregisterRunEngine(msg.RunID)

	var runErr error
	if msg.Resume != nil {
		// A clone and a bundle that outlasted a quarter of the capacity hold
		// refresh it before the engine loads the run (loop_capacity.go). Its
		// refusal is recorded by the delivery's guard, which parks the run or
		// re-offers the delivery.
		if err := r.capacityBeforeEngine(ctx); err != nil {
			return err
		}
		runErr = engine.ResumeWithHostInputs(ctx, msg.RunID, msg.Resume.Answers, msg.Resume.HostInputs)
	} else {
		// The #1757 input check, runner side: the wire check for the launch
		// the publisher admitted — an old queued message, or one admitted
		// before this check existed, cannot skip it by being old. Late but
		// effective: the run fails naming the key, never runs on defaults
		// as if parameterised. msg.AllowUnknownInputs is the operator's
		// opt-out riding the wire (CLI --allow-unknown-inputs, the
		// dispatcher's warn-and-proceed contract). The engine-injected
		// names are carved out exactly as the admission did (#2416): a
		// provision's stamped dials must not kill the run at pickup after
		// the launch was admitted with them.
		if unknown := ir.UnknownInputNames(wf, msg.Vars); len(unknown) > 0 {
			_, refused := platformcfg.SplitEngineInjectedInputs(unknown)
			switch {
			case len(refused) == 0:
				runErr = engine.Run(ctx, msg.RunID, msg.Vars)
			case !msg.AllowUnknownInputs:
				runErr = fmt.Errorf("launch input %s names no var of the workflow (declared: %s) — re-launch, or pass allow_unknown_inputs to ride it",
					strings.Join(refused, ", "), strings.Join(ir.DeclaredVarNames(wf), ", "))
				runErr = r.refuseBeforeEngine(ctx, msg, "launch_inputs", runErr)
				runLogger.Error("%s", runErr.Error())
			default:
				runLogger.Warn("launch input %s name(s) no var of the workflow — riding the launch on the operator's opt-out (declared: %s)",
					strings.Join(refused, ", "), strings.Join(ir.DeclaredVarNames(wf), ", "))
				runErr = engine.Run(ctx, msg.RunID, msg.Vars)
			}
		} else {
			runErr = engine.Run(ctx, msg.RunID, msg.Vars)
		}
	}
	// A warm hold keeps the delivery — its lease, its sandbox, its slot —
	// until the run continues in place, ending as any run does, or is
	// parked as a pause was before (ADR-183). Only then has the engine
	// returned in the lease's sense.
	engine, runErr = r.continueWarm(ctx, msg, warm, engine, runErr, func(opts ...runtime.EngineOption) *runtime.Engine {
		return runtime.New(wf, r.cfg.Store, executor, append(slices.Clone(engineOpts), opts...)...)
	})
	if engineReturned != nil {
		engineReturned(r.awaitedAfterEngine(ctx, msg.RunID))
	}
	if runErr == nil {
		r.resetRetryCircuitAfterSuccessfulExecution(ctx, msg.RunID)
	}

	// Persist the run's git metadata (commits + modified files vs the
	// baseline) BEFORE the deferred `os.RemoveAll(repoDir)` wipes the clone.
	// The server pod has no worktree, so this snapshot is the only source
	// the Commits/Files panels have for a finished cloud run. Best-effort:
	// a recording failure must never change the run's outcome.
	if stoppedAttempt(runErr) {
		// Admission stopped this delivery before execution. It records no git
		// outcome on the document that replaced its initial snapshot.
		return runErr
	}
	if workDir != r.cfg.WorkDir {
		// On an export-based sandbox (kubernetes) the clone at workDir is a
		// COPY streamed back from the pod — hold it against the pod-side
		// HEAD the engine captured, so a lost export can never read as a
		// clean "no commits" (run 01a02a4b).
		integ := engine.SandboxWorkspaceIntegrity()
		r.recordRunGitMeta(ctx, msg, workDir, gitBase, integ)
		// Bank a repo-targeted run's work to the forge before the clone
		// is wiped — on success AND on the deaths whose successor would
		// otherwise restart from RepoSHA: the worktree-finalization path
		// never fires here, so an unbanked death leaves its commits only
		// in the git-meta snapshot above, and turning that snapshot back
		// into a branch takes a manual replay every time (measured: nine
		// manual recoveries in three days of one campaign). An interrupted
		// delivery must NOT touch the storage branch — the lease may
		// already belong to another pod, and a bank from here could race
		// the new owner's push (bankContext refuses on the same oracle) —
		// and a paused run must not either: FinalBranch on a half-done
		// run would make it merge-eligible mid-flight. But their work is
		// as stranded as a death's (the successor re-clones at RepoSHA
		// and banks only its OWN later commits), so both park it on a
		// uniquely-named attempt ref instead — doc untouched, no name
		// contested (bankAttemptRef). A cancel is the operator saying
		// the work is not wanted; it parks nowhere.
		r.bankIfBankable(ctx, msg, workDir, gitBase, integ, runErr)
	}

	// Upload any tool-produced artifact files (run reports, SBOMs) from
	// the runner-local scratch dir to the durable read backend (S3), so
	// the server pod's Artifacts panel can serve them for this finished
	// run. Best-effort: a recording failure must never change the run's
	// outcome. No-op for stores that don't need the bridge.
	if provider, ok := executor.(interface{ RunFilesGrant() store.RunFilesGrant }); ok {
		r.uploadRunFilesWithGrant(ctx, msg, provider.RunFilesGrant())
	} else {
		r.uploadRunFiles(ctx, msg)
	}

	// Delete the sealed credentials bundle only on a terminal-clean
	// outcome (success, or paused-for-resume). On every Nak-for-
	// redelivery path — a transient/generic engine error, or a
	// heartbeat-loss ErrRunCancelled — JetStream redelivers the SAME
	// message with the SAME SecretsRef, so the bundle MUST survive for
	// the retry. Deleting it here was the bug: the redelivered attempt
	// hit ErrRunSecretsNotFound, logged "continuing without", ran
	// credential-less and failed again, turning one transient blip into
	// a guaranteed MaxDeliver drop for every BYOK/OAuth run. Paused runs
	// Ack and resume via a FRESH SecretsRef (cloudpublisher.SubmitResume
	// re-seals — run_secrets.go documents "the runner deletes the record
	// on success"), so the old bundle is safe to drop. The store's 24h
	// TTL is the backstop for the user-cancel / terminal-fail paths we
	// intentionally skip here.
	if cleanup != nil && (runErr == nil || errors.Is(runErr, runtime.ErrRunPaused)) {
		r.deleteRunSecrets(msg)
	}
	return runErr
}

// readFinalizationRun reads the run's persisted launch-time
// worktree-finalization decisions (Run.Name / MergeInto / BranchName /
// MergeStrategy / AutoMerge) so a cloud resume finalises with the same branch
// name and merge target the CLI/studio launch chose (#1366). Best-effort: a
// read failure returns no run and leaves the engine defaults, rather than
// failing the pickup. Sandbox override is intentionally NOT replayed — the
// runner pod IS the isolation boundary, per docs/sandbox.md.
//
// The read is made under the binding the delivery's pickup observed: a run
// born again under its ID by then is an error (identityRefused), which
// stops the attempt before its engine starts. It is the last pre-engine read
// that stops one: a supervisor spawn on a resume reads the run's inputs after
// it and falls back to the message's own.
func (r *Runner) readFinalizationRun(ctx context.Context, msg *queue.RunMessage) (*store.Run, error) {
	finalCtx, finalCancel := context.WithTimeout(
		store.WithIdentity(carryPickedRun(context.Background(), ctx), msg.TenantID, msg.OwnerID),
		5*time.Second)
	defer finalCancel()
	run, err := readRun(finalCtx, r.cfg.Store, msg.RunID)
	switch {
	case err == nil:
		return run, nil
	case identityRefused(err):
		return nil, fmt.Errorf("runner: run %s: read the finalization decisions: %w", msg.RunID, r.confirmRebirth(ctx, msg, err))
	}
	r.cfg.Logger.Warn("runner: load run for finalization replay %s: %v — falling back to engine defaults", msg.RunID, err)
	return nil, nil
}

// bornAgainAfterEngine reads the delivery's run once its engine has returned,
// under the binding the pickup observed, and returns the refusal when the run
// was born again under its ID since, as confirmRebirth confirms it: every
// post-engine step of processOne acts on msg.RunID, and from then on that ID
// names the successor. Any other read failure, an identity refusal nothing
// confirms included, is logged and nil: the post-engine steps read what they
// need and answer their own failures.
func (r *Runner) bornAgainAfterEngine(ctx context.Context, msg *queue.RunMessage, logger *iterlog.Logger) error {
	if r.cfg.Store == nil {
		return nil
	}
	rctx, cancel := context.WithTimeout(store.WithIdentity(context.WithoutCancel(ctx), msg.TenantID, msg.OwnerID), parkStoreOpTimeout)
	defer cancel()
	_, err := readRun(rctx, r.cfg.Store, msg.RunID)
	if err == nil {
		return nil
	}
	if err = r.confirmRebirth(ctx, msg, err); incarnationChanged(err) {
		return fmt.Errorf("runner: run %s: read after its engine returned: %w", msg.RunID, err)
	}
	logger.Warn("runner: run %s: read after its engine returned: %v — the post-engine steps go on", msg.RunID, err)
	return nil
}

// awaitedAfterEngine reports whether a resume can wait on a run its engine
// just returned, from what the store reads, whatever the engine returned: a
// park, an interruption, a death, a review dialogue re-paused for its next
// reply can be resumed; a run the store reads finished is waited on by
// nobody, an error its engine returned past the finish included (its
// run_finished event not appended). A run that cannot be read is held as a
// park is.
func (r *Runner) awaitedAfterEngine(ctx context.Context, runID string) bool {
	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	run, err := readRun(loadCtx, r.cfg.Store, runID)
	if err != nil || run == nil {
		return true
	}
	return !run.Status.IsFinalSuccess()
}

// retryCircuitResetTimeout bounds the retry circuit's reset — the run's read,
// then the breaker's write, on one deadline.
const retryCircuitResetTimeout = 5 * time.Second

// resetRetryCircuitAfterSuccessfulExecution closes the shared workflow
// breaker only when durable run state proves execution reached its terminal
// success. Some successful Engine.Resume calls deliberately re-pause a review
// dialogue and return nil; those are not provider-recovery evidence.
func (r *Runner) resetRetryCircuitAfterSuccessfulExecution(ctx context.Context, runID string) {
	resetCtx, resetCancel := context.WithTimeout(context.WithoutCancel(ctx), retryCircuitResetTimeout)
	defer resetCancel()
	runMeta, loadErr := readRun(resetCtx, r.cfg.Store, runID)
	if loadErr != nil {
		if r.cfg.Logger != nil {
			r.cfg.Logger.Warn("runner: run %s: retry circuit reset skipped, cannot read run metadata: %v", runID, loadErr)
		}
		return
	}
	if runMeta == nil || runMeta.Status != store.RunStatusFinished {
		return
	}
	if key := retrycoord.Key(runMeta); key != "" {
		if resetErr := retrycoord.RecordSuccess(resetCtx, r.cfg.Store, key, time.Now().UTC()); resetErr != nil && r.cfg.Logger != nil {
			r.cfg.Logger.Warn("runner: run %s: retry circuit reset failed: %v", runID, resetErr)
		}
	}
}

// loadWorkflow decodes the AST for a run and compiles it to IR. The IR
// travels inline on RunMessage.IRCompiled for the vast majority of
// workflows; when it exceeds the NATS max_payload the publisher offloads
// it out-of-band (T-42) and sends an IRRef instead, which the runner
// fetches here via the store's IRBlobStore seam (blobs may be nil for a
// store without the seam — then an IRRef is unrecoverable and fails loudly).
//
// The fetched bytes must hash to IRRef.Digest: anything else is not the
// program this message published, and is refused as ErrIRDigestMismatch.
// A legacy reference — no digest, from a publisher that does not stamp
// one — loads unchecked, and logger says so.
func loadWorkflow(ctx context.Context, msg *queue.RunMessage, blobs store.IRBlobStore, logger *iterlog.Logger) (*ir.Workflow, error) {
	raw := msg.IRCompiled
	if len(raw) == 0 {
		if msg.IRRef == nil || msg.IRRef.StorageKey == "" {
			return nil, fmt.Errorf("runner: RunMessage for run %s carries neither IRCompiled nor IRRef", msg.RunID)
		}
		if blobs == nil {
			return nil, fmt.Errorf("runner: run %s references out-of-band IR (%s:%s) but this store cannot fetch IR blobs", msg.RunID, msg.IRRef.Backend, msg.IRRef.StorageKey)
		}
		fetched, err := blobs.GetIRBlob(ctx, msg.IRRef.StorageKey)
		if err != nil {
			return nil, fmt.Errorf("runner: fetch out-of-band IR %s for run %s: %w", msg.IRRef.StorageKey, msg.RunID, err)
		}
		if want := msg.IRRef.Digest; want != "" {
			if got := queue.IRDigest(fetched); got != want {
				return nil, fmt.Errorf("runner: %w: %s holds sha256 %s, run %s's message published sha256 %s", ErrIRDigestMismatch, msg.IRRef.StorageKey, got, msg.RunID, want)
			}
		} else {
			logger.Warn("runner: run %s: out-of-band IR %s carries no digest (a legacy reference) — loaded without the digest check", msg.RunID, msg.IRRef.StorageKey)
		}
		raw = fetched
	}
	wf, err := runview.DecodeTransportWorkflow(raw)
	var unloadable *runview.TransportIRUnloadable
	if errors.As(err, &unloadable) {
		return nil, fmt.Errorf("runner: %w: %s", ErrIRUnloadable, unloadable.Detail)
	}
	if err != nil {
		return nil, fmt.Errorf("runner: %w", err)
	}
	return wf, nil
}

// ErrIRUnloadable marks a RunMessage whose compiled IR this runner cannot
// decode or compile — the shape a server ahead of the runner produces. It
// is deterministic for this runner, so the delivery is acked, not naked:
// redelivering it burns the delivery budget on the same verdict and parks
// it on the DLQ with the diagnosis overwritten, which is how five runs died
// mute on a five-release server/runner skew.
var ErrIRUnloadable = errors.New("the IR does not load on this runner")

// ErrIRDigestMismatch marks an out-of-band IR whose stored bytes do not hash
// to the digest its message carries: it is not the program that message
// published. It is an ErrIRUnloadable — every redelivery fetches the same
// object and reaches the same verdict — so the delivery is acked and the run
// fails resumable; a resume republishes the run's current program.
var ErrIRDigestMismatch = fmt.Errorf("%w: the stored IR is not the program its message published", ErrIRUnloadable)

// failUnloadableIR writes the verdict a mute runner never wrote: the run
// goes failed_resumable with a typed code — resumable, because a resume
// after the fleet is aligned re-compiles the source on the server, and a
// resume republishes the program a digest mismatch could not load — and a
// run_failed event carries the runner's version beside the workflow hash,
// so the skew is readable from the run alone. The hint names the way out
// that fits the cause.
func (r *Runner) failUnloadableIR(ctx context.Context, msg *queue.RunMessage, cause error) {
	hint := "the IR was compiled by a server this runner cannot follow; align the runner with the server, then resume"
	if errors.Is(cause, ErrIRDigestMismatch) {
		hint = "the stored out-of-band IR is not the program this message published; resume to republish the run's current program"
	}
	r.recordPreEngineRefusal(ctx, msg, cause, preEngineVerdict{
		Phase: "workflow_ir", Code: store.FailureIRUnloadable, Disposition: store.PreEngineFinalVerdict, FinalStatus: store.RunStatusFailedResumable,
		Hint:    hint,
		Details: map[string]any{"workflow_hash": msg.WorkflowHash},
	})
}

// applyBudgetOverrides folds launch-time budget overrides from the queue
// message into the loaded workflow ("non-zero wins, zero inherits" — same
// contract as the CLI flags and the local launch path). Must run before
// applyCloudBudgetCeiling so the platform ceiling still clamps whatever the
// tenant asked for. A malformed max_duration fails the run loudly rather
// than silently running without the cap the caller asked for.
func applyBudgetOverrides(wf *ir.Workflow, b *queue.BudgetOverrides, logger *iterlog.Logger) error {
	if wf == nil || b == nil {
		return nil
	}
	o := *runtime.BudgetOverridesFromWire(b)
	if o.IsZero() {
		return nil
	}
	if err := o.Validate(); err != nil {
		// The publisher validates at launch; reaching this means a
		// hand-crafted or corrupted message — same treatment as a tenant
		// mismatch: corrupted queue entry, fail the run.
		return fmt.Errorf("runner: launch budget override: %w", err)
	}
	ir.ApplyBudgetOverrides(wf, o)
	logger.Info("runner: launch budget overrides applied (cost=%.2f tokens=%d duration=%q iterations=%d branches=%d unlimited_workflow=%t)",
		o.MaxCostUSD, o.MaxTokens, o.MaxDuration, o.MaxIterations, o.MaxParallelBranches, o.UnlimitedWorkflow)
	return nil
}

// applyCloudBudgetCeiling clamps wf.Budget to the platform ceiling read from
// the environment — the cloud-side enforcement of the unbounded-loop fuel
// invariant. Set any of ITERION_CLOUD_MAX_ITERATIONS, ITERION_CLOUD_MAX_TOKENS,
// ITERION_CLOUD_MAX_COST_USD, ITERION_CLOUD_MAX_DURATION,
// ITERION_CLOUD_MAX_PARALLEL_BRANCHES to impose a hard, tenant-unraisable cap.
// No env set → no-op (self-hosted / single-tenant keeps DSL budgets verbatim).
func applyCloudBudgetCeiling(wf *ir.Workflow, logger *iterlog.Logger) {
	if wf == nil {
		return
	}
	ceiling := &ir.Budget{}
	any := false
	if v, ok := envPositiveInt("ITERION_CLOUD_MAX_ITERATIONS"); ok {
		ceiling.MaxIterations, any = v, true
	}
	if v, ok := envPositiveInt("ITERION_CLOUD_MAX_TOKENS"); ok {
		ceiling.MaxTokens, any = v, true
	}
	if v, ok := envPositiveInt("ITERION_CLOUD_MAX_PARALLEL_BRANCHES"); ok {
		ceiling.MaxParallelBranches, any = v, true
	}
	if f, ok := envPositiveFloat("ITERION_CLOUD_MAX_COST_USD"); ok {
		ceiling.MaxCostUSD, any = f, true
	}
	if s := os.Getenv("ITERION_CLOUD_MAX_DURATION"); s != "" {
		ceiling.MaxDuration, any = s, true
	}
	if !any {
		return
	}
	if wf.Budget == nil {
		wf.Budget = &ir.Budget{}
	}
	if imposed := wf.Budget.ClampToCeiling(ceiling); logger != nil && imposed {
		logger.Info("runner: clamped workflow budget to platform ceiling (iterations=%d tokens=%d cost=%.2f dur=%q)",
			wf.Budget.MaxIterations, wf.Budget.MaxTokens, wf.Budget.MaxCostUSD, wf.Budget.MaxDuration)
	}
}

func envPositiveInt(key string) (int, bool) {
	s := os.Getenv(key)
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func envPositiveFloat(key string) (float64, bool) {
	s := os.Getenv(key)
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f <= 0 {
		return 0, false
	}
	return f, true
}

// buildExecutor reuses runview.BuildExecutor so the runner shares
// exactly the same backend / tool / MCP wiring as the studio server
// and the CLI run path. Vars from the message are forwarded so
// {{vars.X}} expansion works without re-resolving from disk.
//
// The returned metricsEmitter is the same wrapper the executor writes
// through — executeRun reads its RunTotals at the end of the attempt
// to charge the org's monthly usage. Always wrapped (Prometheus
// registry may be nil) so org metering works without metrics.
func (r *Runner) buildExecutor(ctx context.Context, msg *queue.RunMessage, wf *ir.Workflow, workDir string, logger *iterlog.Logger, hookObservers []func(store.Event), guard *runSecretGuard) (runtime.NodeExecutor, *metricsEmitter, error) {
	if err := store.RequireRunValueFormat(ctx, msg.RunID); err != nil {
		return nil, nil, err
	}
	if _, err := readRun(ctx, r.cfg.Store, msg.RunID); err != nil {
		return nil, nil, err
	}
	// runview.BuildExecutor stats this directory to root Claw's file tools,
	// while the engine only creates a missing workspace lazily on its first
	// write — a run with no repository to clone keeps the pod's base
	// WorkDir, which nothing else materializes before this point.
	if workDir != "" {
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return nil, nil, fmt.Errorf("runner: create run workspace %s: %w", workDir, err)
		}
	}
	spec, usage, err := r.executorSpec(ctx, msg, wf, workDir, logger, hookObservers, guard)
	if err != nil {
		return nil, nil, err
	}
	exec, err := runview.BuildExecutor(spec)
	if err != nil {
		return nil, nil, err
	}
	return exec, usage, nil
}

// launchOverridesFor is the launch's own rows among the overrides msg's run
// executes with (runview.LaunchOverridesOfRun), read off the run's document.
// A subbot child's executor is built before its engine creates the child's
// document: its parent's document records the tree's root rows the child's
// fold read. nil when neither document answers — the executor then names the
// folded overrides as the source of an effort they set.
func (r *Runner) launchOverridesFor(ctx context.Context, msg *queue.RunMessage, logger *iterlog.Logger) *model.ModelOverrides {
	run, err := readRun(ctx, r.cfg.Store, msg.RunID)
	if err != nil && !identityRefused(err) && msg.ParentRunID != "" {
		run, err = readRun(ctx, r.cfg.Store, msg.ParentRunID)
	}
	if identityRefused(err) {
		err = r.confirmRebirth(ctx, msg, err)
	}
	if err != nil {
		logger.Warn("runner: run %s: its document does not say which override rows the launch carried (%v) — a node effort they set is reported as the run's overrides", msg.RunID, err)
		return nil
	}
	o := runview.LaunchOverridesOfRun(run)
	return &o
}

// executorSpec assembles the pod's ExecutorSpec. Split from
// buildExecutor so the wiring is assertable: a binder missing here is a
// capability that silently dies on every cloud run (the supervisor-steer
// and operator-chat inbox was exactly that).
// withEngineOverride carries the run-level override choices to the engine's
// run-doc stamp: the permission gate and the codemode choice (mode + bounds
// raise). A message carrying neither feeds no option — an absence must stay
// an absence, never a stamped zero.
func withEngineOverride(permission, codemode string, bounds *scripthost.Limits) []runtime.EngineOption {
	var opts []runtime.EngineOption
	if permission != "" {
		opts = append(opts, runtime.WithPermissionOverride(permission))
	}
	if codemode != "" || bounds != nil {
		opts = append(opts, runtime.WithCodemodeOverride(codemode, bounds))
	}
	return opts
}

func (r *Runner) executorSpec(ctx context.Context, msg *queue.RunMessage, wf *ir.Workflow, workDir string, logger *iterlog.Logger, hookObservers []func(store.Event), guard *runSecretGuard) (runview.ExecutorSpec, *metricsEmitter, error) {
	operatorFallbacks, policyLadder := splitMsgFallback(msg.Fallback)
	var zero runview.ExecutorSpec
	// The launch's codemode override must be a codemode value. Every current
	// producer validates before publishing; this is the pod's half of the
	// same decision — a hand-published message that skipped it would decide
	// a typo as an off and kill a declared capability in silence, the one
	// direction a refusal cannot fix after the fact.
	if !ir.ValidCodemode(msg.Codemode) {
		return zero, nil, fmt.Errorf("run %s: codemode %q is not a codemode value (on|off, empty inherits the DSL)", msg.RunID, msg.Codemode)
	}
	emitter, ok := r.cfg.Store.(model.EventEmitter)
	if !ok {
		return zero, nil, fmt.Errorf("runner: store does not satisfy model.EventEmitter")
	}
	// Wrap the emitter so LLM step + delegate events update the
	// iterion_llm_tokens_total / iterion_llm_cost_usd_total counters
	// (and the per-run totals) as they are written to Mongo. Wrapping
	// at the runner boundary keeps pkg/backend/model free of any
	// metrics dependency.
	usage := newMetricsEmitter(emitter, r.cfg.Metrics, msg.CredPlan, ctx)
	vars, err := stringifyVars(msg.Vars)
	if err != nil {
		return zero, nil, err
	}
	// A resume message carries no launch vars, and the run's minted grant is
	// the one input the engine's own re-resolution cannot bring to a tool
	// process: the guard serves the bearer from the executor's vars. Replayed
	// from the run's own record, under whatever the message itself carries.
	if msg.Resume != nil {
		run, rerr := readRun(ctx, r.cfg.Store, msg.RunID)
		switch {
		case rerr == nil:
			vars = store.ReplayMintedLaunchVars(vars, run)
		case errors.Is(rerr, store.ErrRunNotFound):
			// A sub-bot child's executor is built before its document exists.
		default:
			return zero, nil, fmt.Errorf("runner: run %s: read the recorded launch vars of a resume: %w", msg.RunID, rerr)
		}
	}
	spec := runview.ExecutorSpec{
		Ctx:      ctx,
		Workflow: wf,
		Vars:     vars,
		Store:    usage,
		// usage wraps the run store and loads no records: a resume message
		// carries no launch vars, and the guard reads the grant from here.
		Runs:        r.cfg.Store,
		RunID:       msg.RunID,
		ParentRunID: msg.ParentRunID,
		// Backend-hook events (assistant_text, tool_*, llm_*) fire only
		// this seam — the declared-supervisor hub rides it.
		EventObservers: hookObservers,
		// The rotation loops armed before this build register each rotated
		// credential on the run's LIVE guard through the holder (#2756):
		// the sink is the late binding, and a binder missing here is the
		// rotated token landing verbatim in the run's log on every cloud run.
		SecretGuardSink: secretGuardSinkOf(guard),
		// The run-scoped logger (teed into the RunLogStore) — the executor
		// emits the `[node#iter/backend]` agent-stream lines the studio's
		// per-node Logs tab filters on; on the raw pod logger they would
		// reach stdout but never the persisted run.log.
		Logger:   logger,
		StoreDir: r.cfg.WorkDir,
		// The directory the ENGINE is rooted at (its runtime.WithWorkDir):
		// the per-run clone for a repo-bound run, the pod's base workspace
		// otherwise — never r.cfg.WorkDir alone. Claw's relative file tools
		// and the fallback screen's sandbox probe both follow that run tree.
		WorkDir:             workDir,
		SandboxProbeWorkDir: workDir,
		BotID:               msg.BotID,
		// The wire-carried tier (queue v28): the fallback screen's sandbox
		// probe and the MCP start policy judge the floored workflow with
		// it (#1959) — a team source's `sandbox: none` must not start
		// workflow MCP servers on this pod for a run the floor sandboxes.
		BotSourceTier: msg.BotSourceTier,
		// The launch-time decision, carried on the wire. Without it the pod
		// would resolve auto-memory from the workflow and its own (empty)
		// environment, so an operator's `--auto-memory off` on a bot whose
		// DSL says `on` would run with memory on — the knob failing open.
		AutoMemory: msg.AutoMemory,
		// Same failure direction for the ambient context: dropping it would hand
		// the run the workflow's policy instead of the operator's explicit one.
		AmbientContext: msg.AmbientContext,
		// The launch-time codemode override (queue v33). Dropping an explicit
		// off would run the capability the operator asked away — the knob
		// failing open, the direction the v33 bump exists to reject. The
		// bounds raise is field by field; a zero field keeps the authored
		// value and everything passes Clamp at spawn.
		Codemode:       msg.Codemode,
		CodemodeBounds: msg.CodemodeBounds,
		// Keep this as the ExecutorSpec's run-level override: folding it into
		// wf.Permission would let a node-level `off` beat an operator `deny`.
		Permission: msg.Permission,
		// The launch-time model/backend/provider/effort choice. Without this
		// the pod silently runs the bot's DSL defaults while the run record
		// advertises the model the operator picked — see
		// queue.RunMessage.ModelOverrides.
		ModelOverrides: runview.ModelOverridesFromRun(modelOverridesFromWire(msg.ModelOverrides)),
		// Which of those rows the launch itself carried, read off the run's
		// document: what lets the executor tell a routing cell's effort from
		// the launch's own.
		LaunchModelOverrides: r.launchOverridesFor(ctx, msg, logger),
		MemoryStore:          r.cfg.MemoryStore,
		// The operator's subscription ceiling, published to the shared
		// store as this run measures it — the pod is where the provider's
		// telemetry is observable, and the only place it can be captured.
		UsageGuard: r.usageGuardFor(ctx, msg, logger),
		// The operator's run-level fallback chain, carried on the wire for
		// the same reason as the pins above — and applied through the SAME
		// ir.ApplyRunFallback screen a local launch passes, so a pod can
		// never take a crossing the compiler would refuse. The ADAPTIVE-
		// ROUTING ladder's stages (ADR-121, Policy-flagged) split off: their
		// model maps PER NODE at materialization, so they ride
		// PolicyLadder (ir.ApplyPolicyLadder) instead.
		RunFallback:          operatorFallbacks,
		PolicyLadder:         policyLadder,
		LLMRouteTriggers:     llmRouteTriggers(msg),
		LLMRouteClasses:      llmRouteClasses(msg),
		LLMRouteCrossHarness: llmRouteCrossHarness(msg),
		// The frozen content boundary rides into the ladder's screen: under
		// team_gateway no stage lands on a node routed to the team's
		// gateway (ADR-131 §4) — the publisher's screen is advisory, this one
		// decides.
		ContentBoundary: msg.ContentBoundary,
		// The run's frozen provider allowlist (ADR-129 §5): the dispatch
		// drops every chain element resolving outside it, so a rescue route
		// the tenant forbids burns no retry budget. Nil = no allowlist.
		LLMProviders: msg.LLMProviders,
		// The same deployment default the engine resolves sandbox modes
		// against — the fallback screen refuses codex stages on nodes
		// that will run sandboxed, and sandboxed-or-not is this value's
		// call for an inherit-everything node.
		SandboxOverride: r.cfg.SandboxOverride,
		// Both tiers come from the runner's own configuration — the same
		// two the engine receives below.
		SandboxTiersKnown: true,
		SandboxDefault:    r.cfg.SandboxDefault,
		// Inbox/AsyncAsk drain the run's queued messages into the agent's
		// live turn — supervisor steering and operator chat both ride
		// them. Every other launch surface binds these; without them the
		// pod's supervisors evaluate and inject but nothing ever delivers
		// (and ask_user_async has no store to post to). Publish stays nil
		// on cloud: the Mongo change-stream surfaces the transitions.
		Inbox:    &model.StoreInboxBinder{Store: r.cfg.Store},
		AsyncAsk: &model.StoreAsyncAskBinder{Store: r.cfg.Store},
	}
	// The board's NATIVE action transport (ADR-151, #2834): on the runner
	// the instance's board is the TENANT's Mongo store (#2465), resolved
	// through the same Config.BoardFor the sandboxed host-MCP transport
	// uses — never the pod-local fs store BuildExecutor would default to
	// (it yields to this explicit registration). The run's tenant comes
	// from the MESSAGE, the authoritative launch fact — same doctrine as
	// the token pin below. And a runner that CANNOT resolve that store
	// refuses the run here, at admission: letting the fs default serve a
	// pod-local board that is not the instance's would answer reads with
	// an empty board and nobody would learn why (#2465's whole point).
	if runview.WorkflowHasNativeBoardAction(wf) {
		if r.cfg.BoardFor == nil || msg.TenantID == "" {
			return zero, nil, fmt.Errorf("runner: workflow declares a native board action (board.*) but this runner resolves no tenant board (Config.BoardFor wired: %t, run tenant %q) — refusing rather than reading a pod-local board that is not the instance's",
				r.cfg.BoardFor != nil, msg.TenantID)
		}
		// BoardFor's contract INCLUDES answering nil (the grant names a board
		// this process does not serve — hostmcp's 404 is the same answer one
		// transport over). A wired resolver that answers nil for this tenant
		// is the refusal's case exactly: resolve ONCE, here, and refuse
		// rather than let the fs default in BuildExecutor read a pod-local
		// board that is not the instance's.
		board := r.cfg.BoardFor(msg.TenantID)
		if board == nil {
			return zero, nil, fmt.Errorf("runner: workflow declares a native board action (board.*) but the board resolver answered nil for tenant %q — the grant names a board this process does not serve; refusing rather than reading a pod-local board that is not the instance's",
				msg.TenantID)
		}
		// The owning ticket rides this transport as it rides every board
		// transport BuildExecutor wires (planner provenance on a create):
		// resolved once here through the spec's run loader and carried on
		// the spec, so BuildExecutor's own reading answers the same id
		// without a second record load.
		spec.SourceIssueID = runview.SourceIssueIDOf(spec)
		spec.ActionTransports = append(spec.ActionTransports, runview.NativeBoardTransport(board, spec.SourceIssueID))
	}
	// The sandboxed host-MCP transport (C082, #2632): mint a per-node token
	// scoped to the node's capabilities and pinned to the run's tenant — the
	// pin comes from the MESSAGE (the authoritative launch fact, same
	// doctrine as WithTrust above), never from a caller-supplied value — and
	// revoke it as the node returns. The engine-side half (the listener the
	// sandbox dials) is wired where the engine is built, beside the same
	// nil check. A run message without a tenant refuses to mint: an
	// unpinned token would resolve no board, so the node degrades to
	// capability-disabled with the delegate's loud warning instead of
	// handing out a grant that 404s per call.
	if r.boardTokens != nil {
		tenantID := msg.TenantID
		trust := msg.Trust
		spec.BoardRegister = func(caps []string, sourceIssueID, runID string) string {
			if tenantID == "" {
				logger.Warn("runner: host MCP: run %s has no tenant; sandboxed board-emit disabled for a node", runID)
				return ""
			}
			token := hostmcp.MintToken()
			if token == "" {
				logger.Warn("runner: host MCP: token generation failed; sandboxed board-emit disabled for a node")
				return ""
			}
			if err := r.boardTokens.Register(token, caps, sourceIssueID, tenantID, trust, true, workDir); err != nil {
				logger.Error("runner: host MCP: %v; sandboxed board-emit disabled for a node", err)
				return ""
			}
			return token
		}
		spec.BoardRevoke = r.boardTokens.Revoke
	}
	return spec, usage, nil
}

// modelOverridesFromWire lifts the queue's override rows back into the
// persisted shape runview.ModelOverridesFromRun folds. The two types are
// field-identical by design: queue keeps a local mirror so the schema package
// stays dependency-free, and this is the one place they meet.
func modelOverridesFromWire(rows []queue.ModelOverride) []store.RunModelOverride {
	if len(rows) == 0 {
		return nil
	}
	out := make([]store.RunModelOverride, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.RunModelOverride{
			Selector: r.Selector,
			Backend:  r.Backend,
			Model:    r.Model,
			Provider: r.Provider,
			Effort:   r.Effort,
		})
	}
	return out
}

// stringifyVars converts the wire payload's free-form vars into the
// string-typed map the executor expects. Non-string scalars are
// formatted with %v; nested structures (maps, slices, structs, …) are
// JSON-encoded so the downstream template engine can still see them.
// A nested value JSON cannot encode surfaces as an error — never
// silently degraded to Go %v syntax.
func stringifyVars(in map[string]any) (map[string]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		switch t := v.(type) {
		case string:
			out[k] = t
		case nil:
			out[k] = ""
		default:
			switch reflect.ValueOf(v).Kind() {
			case reflect.Bool,
				reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
				reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
				reflect.Float32, reflect.Float64,
				reflect.Complex64, reflect.Complex128,
				reflect.String:
				out[k] = fmt.Sprintf("%v", t)
			default:
				b, err := json.Marshal(v)
				if err != nil {
					return nil, fmt.Errorf("runner: JSON-encode var %q (%T): %w", k, v, err)
				}
				out[k] = string(b)
			}
		}
	}
	return out, nil
}

// runFallbackFromMsg folds the wire chain into the IR form the executor
// applies. Names are stamped here (not on the wire) so every consumer
// reports the stages under the recognisable launch-route label.
// llmRouteTriggers reads the run's RESOLVED adaptive-routing trigger set
// off the wire (ADR-121 §1, the launch-frozen snapshot): the ledger's
// extension gate is the RUN's set — every node teaches, judges and
// authored-route agents included.
// llmRouteClasses reads the run's RESOLVED model_classes overrides off
// the wire (ADR-121 § Delivery 2): the crossings' class targets. Nil =
// the shipped table (the empty-on-ignore direction — a stale runner or
// an old publisher runs the shipped cells, never a partial override).
func llmRouteClasses(msg *queue.RunMessage) map[string]map[string]string {
	return msg.FallbackModelClasses
}

// llmRouteCrossHarness reads the run's RESOLVED cross-harness posture off
// the wire (ADR-121 § Delivery 2): the first policy entry's value — the
// publisher stamps every entry from ONE snapshot value, so the first is
// deterministic. Empty (an old publisher, no policy, or a posture the
// snapshot clamped away) is the off direction: the runview layer
// constructs no handoff recorder, the crossings re-refuse at the screen.
func llmRouteCrossHarness(msg *queue.RunMessage) string {
	for _, f := range msg.Fallback {
		if !f.Policy {
			continue
		}
		return f.CrossHarness
	}
	return ""
}

func llmRouteTriggers(msg *queue.RunMessage) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range msg.Fallback {
		if !f.Policy {
			continue
		}
		for _, t := range f.On {
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	return out
}

// splitMsgFallback partitions the wire chain ONCE — operator stages onto
// the executor's fallback list, the adaptive-routing ladder's POLICY
// stages (ADR-121 §1) onto its ladder field. It reads WITHOUT mutating:
// the entries slice is the caller's (the composite literal below evaluates
// two fields from the same msg.Fallback — a DeleteFunc here would zero the
// tail the second reader sees).
func splitMsgFallback(entries queue.RunFallback) (operator []ir.Fallback, ladder []ir.PolicyLadderStage) {
	for _, f := range entries {
		if f.Policy {
			ladder = append(ladder, ir.PolicyLadderStage{Harness: f.Backend, Credential: f.Provider, On: f.On, CrossHarness: f.CrossHarness})
			continue
		}
		operator = append(operator, ir.Fallback{
			Name:     ir.RunFallbackName,
			Backend:  f.Backend,
			Model:    f.Model,
			Provider: f.Provider,
			On:       f.On,
		})
	}
	return operator, ladder
}

// wireModelOverrides is modelOverridesFromWire's inverse for a folded entry
// list: the rows a subbot child's message carries.
func wireModelOverrides(entries []runview.ModelOverrideEntry) []queue.ModelOverride {
	if len(entries) == 0 {
		return nil
	}
	out := make([]queue.ModelOverride, 0, len(entries))
	for _, e := range entries {
		out = append(out, queue.ModelOverride{
			Selector: e.Selector,
			Backend:  e.Backend,
			Model:    e.Model,
			Provider: e.Provider,
			Effort:   e.Effort,
		})
	}
	return out
}

// modelOverridesFromMsg adapts the wire pins onto model.OverridesFrom —
// the one fold runview's launch entries and the publisher's launch/resume
// entries also go through, so a cloud run resolves per-node models
// exactly like a local launch with the same flags.
func modelOverridesFromMsg(entries []queue.ModelOverride) model.ModelOverrides {
	out := make([]model.OverrideEntry, len(entries))
	for i, e := range entries {
		out[i] = model.OverrideEntry{Selector: e.Selector, Backend: e.Backend, Model: e.Model, Provider: e.Provider, Effort: e.Effort}
	}
	return model.OverridesFrom(out)
}

// isTrustFloorRefusal reports whether execErr is one of the workspace-trust
// floor's typed refusals. Each is decided by the run's own trust and program,
// so a redelivery meets the same answer: acked, never retried — a retry costs
// a pod and a clone of an outsider's tree per attempt, for nothing.
//
// The connector chokepoint's two sentinels are here by name (ADR-162 decision
// 6): a fork run refused at ResolveAction/ResolveAgent is the floor refusing
// reads and mutations alike, and a resolver nobody stated is the same floor
// seen from a wiring defect — both are trust, neither is a transient.
//
// A host tool refused for a capability the node never declared is not one:
// that is the program's own fault, on any trust, and it classifies (by its
// code, TOOL_FAILED_PERMANENT) as the deterministic failure it is — acked,
// and banked like one.
func isTrustFloorRefusal(execErr error) bool {
	return errors.Is(execErr, mcp.ErrWithdrawnMCPServer) ||
		errors.Is(execErr, delegate.ErrUntrustedWorkspaceRefused) ||
		errors.Is(execErr, connection.ErrUntrustedAction) ||
		errors.Is(execErr, connection.ErrTrustUnstated) ||
		errors.Is(execErr, tool.ErrHostCapabilityWithdrawn)
}

// recordTrustRefusal puts on the run's timeline a withdrawal the run could not
// run without — an MCP server its workflow activates by name — before the
// refusal is returned: the engine that would otherwise say it never starts.
func (r *Runner) recordTrustRefusal(ctx context.Context, msg *queue.RunMessage, what string, cause error) {
	if r.cfg.Store == nil {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), parkStoreOpTimeout)
	defer cancel()
	idCtx := store.WithIdentity(wctx, msg.TenantID, msg.OwnerID)
	if _, err := r.cfg.Store.AppendEvent(idCtx, msg.RunID, store.Event{
		Type: store.EventWorkspaceTrustWithdrawal,
		Data: map[string]any{"withdrawn": what, "reason": cause.Error(), "refused": true},
	}); err != nil {
		r.cfg.Logger.Warn("runner: run %s: could not emit workspace_trust_withdrawal: %v", msg.RunID, err)
	}
}

// stoppedAttemptOutcome is the disposition of a delivery whose attempt
// stopped (stoppedAttempt): a read refused as another incarnation is judged
// by rebirthOutcome, a superseded resume by supersededAfterEngine on its
// delivered-th delivery, and any other stop is acknowledged.
func (r *Runner) stoppedAttemptOutcome(ctx context.Context, msg *queue.RunMessage, err error, delivered int) preconditionOutcome {
	switch {
	case identityRefused(err):
		return r.rebirthOutcome(ctx, msg, err)
	case errors.Is(err, runtime.ErrResumeSuperseded):
		return r.lastDeliveryDisposition(r.supersededAfterEngine(ctx, msg, err), delivered)
	}
	return preconditionOutcome{finalStatus: "admission_stopped", op: "ack-admission-stopped", action: actionAck, level: logWarn, logFmt: "runner: run %s admission stopped (%v)", logArgs: []any{msg.RunID, err}}
}

// stoppedAttempt is the common no-outcome class. Queue disposition still
// distinguishes supersession from a status-only admission stop. A read of the
// run refused as another incarnation (identityRefused) is one, confirmed or
// not: its outcome may be nobody's on a successor. Whether the delivery is
// dropped or re-offered is confirmRebirth's verdict (rebirthOutcome).
func stoppedAttempt(err error) bool {
	return store.IsValueFormatRefusal(err) || identityRefused(err) || errors.Is(err, runtime.ErrResumeSuperseded) || errors.Is(err, runtime.ErrAdmissionStopped)
}

// deliveryResumeCause is why this delivery resumes its run (ADR-184): the
// cause its trigger named, else the status the publisher's claim moved the
// run from. Empty leaves it to the claim path, which knows better what it
// does: an operator's pause or cancel is an operator resume, but a run that
// failed is resumed for as many reasons as there are triggers — a capacity
// park, a lost runner, a failure — and the claim path sees whether it
// replays an answered gate.
func deliveryResumeCause(spec *queue.ResumeSpec) store.AttemptCauseKind {
	if spec == nil {
		return ""
	}
	if spec.Cause != "" {
		return spec.Cause
	}
	if spec.PriorStatus.IsOperatorStopped() {
		return store.AttemptOperatorResume
	}
	return ""
}

// redeliveredLaunchCause is why a launch delivery that reached a run with
// resumable state resumes it (ADR-184), and only what the run's code proves:
// a capacity park (a usage window, a credential slot, a rate limit, sandbox
// capacity) is a capacity retry; a runner the run's owner lost (interrupted,
// orphaned) is a recovery. Any other park names nothing — the claim path
// does, since the redelivery resumes a run that failed.
func redeliveredLaunchCause(run *store.Run) store.AttemptCauseKind {
	if run == nil {
		return ""
	}
	switch run.FailureCode {
	case store.FailureUsageLimitBlocked, store.FailureCredSlotWait, store.FailureRateLimited, store.FailureSandboxCapacity:
		return store.AttemptCapacityRetry
	case store.FailureInterrupted, store.FailureProcessOrphaned:
		// The two codes that say the runner executing the run was lost: a
		// liveness probe found its owner dead, or a stop of the runner
		// itself parked the run.
		return store.AttemptRecovered
	}
	// Any other park — a node that failed, a network blip, a timeout — says
	// nothing about a runner: the redelivery resumes a run that failed, and
	// the claim path names why.
	return ""
}

// recordRunnerBuildOnResume is the delivery's claim callback: the runner's
// build is recorded on the run for the attempt this delivery opens.
func (r *Runner) recordRunnerBuildOnResume(ctx context.Context, msg *queue.RunMessage) func() {
	return func() { r.recordRunnerBuild(ctx, msg, nil) }
}

// deliveryResumeOptions are the engine options of the resume this delivery
// starts: its --force (at construction, so the hash-mismatch guard reads
// it), its consent to a scratch's loss, and its cause (ADR-184) — the
// trigger's own, else what the status it moved from says. They never reach a
// warm continuation of the run (ADR-183), which is the human's next answer.
func deliveryResumeOptions(spec *queue.ResumeSpec, onClaimed func()) []runtime.EngineOption {
	if spec == nil {
		return nil
	}
	var opts []runtime.EngineOption
	if spec.Force {
		opts = append(opts, runtime.WithForceResume(true))
	}
	if spec.AcceptScratchLoss {
		opts = append(opts, runtime.WithAcceptScratchLoss(true))
	}
	if kind := deliveryResumeCause(spec); kind != "" {
		opts = append(opts, runtime.WithResumeCause(kind))
	}
	if spec.CodemodeQuota != nil {
		opts = append(opts, runtime.WithOnResumeClaimed(onClaimed))
	}
	return opts
}
