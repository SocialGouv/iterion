package server

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/pkg/deeplink"
	"github.com/SocialGouv/iterion/pkg/eventbus"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
)

// A run that owes a merge-gate status and dies without posting one leaves the
// required check ABSENT — and an absent required check is indistinguishable
// from one still running. The pull request waits for a context that will never
// arrive, no error appears on the run, the PR or the check, and only someone
// who knows to re-trigger the bot can unstick it.
//
// It is not a rare path. Observed in production twice in one day: a rolling
// deploy drained a review mid-flight (whenever the lame-duck drain is not
// active — or a run outlives its drain window — a rollout cancels in-flight
// runs), and separately a bot bug made the publish step skip on every run.
// Both left pull requests blocked for hours with every other check green.
//
// So the last thing a gating run does, whether it succeeded or not, is leave a
// verdict the PR can display. When the run ends without one, this posts a
// `failure` naming the interruption and the way out. Failure rather than
// success because a review that did not happen has not approved anything, and
// failure rather than silence because a red check with a reason is a state an
// operator can act on.
const gateReconcilerName = "forge-gate-reconcile"

// The two triggers of the same repair. Which one fired decides how loudly a
// declined repair speaks: the event fires once per run, the sweep re-offers
// the same run every minute for its whole lookback.
const (
	gateTriggerEvent = "event"
	gateTriggerSweep = "sweep"
)

// gateInterruptedDescription is what the operator reads on the check. It has
// to carry the remedy: whoever finds it has no other clue about what happened.
const gateInterruptedDescription = "review ended without a verdict — push again or comment the bot's command to re-run"

// gateReasonWrappers are mechanical prefixes the queue and the runner wrap
// around the actual cause of death. The 60-rune budget below cannot survive
// them: the wrapped form of a runner reject reads "max deliveries exhausted:
// runner: prepare repo workspace for 01a0…: runner: reject repo ref: …" and
// truncates before the only part an operator can act on. Stripping is
// cosmetic — the full error stays on the run the status links to.
var gateReasonWrappers = []*regexp.Regexp{
	regexp.MustCompile(`^max deliveries exhausted: `),
	regexp.MustCompile(`^runner: prepare repo workspace for [^:]*: `),
	regexp.MustCompile(`^runner: `),
	regexp.MustCompile(`^git: `),
}

// gateDLQDescription is what a run parked on the dead-letter queue leaves on
// the head. The generic trailer below would be false advice here: a push, or
// the bot's command, launches a FRESH run and leaves the parked message
// parked, so the check would contradict the DLQ comment on the same pull
// request and hide the one remedy that reaches the message. Reason-free on
// purpose — the DLQ comment carries the cause and the status links to the run,
// so the 140 characters a forge allows go to the remedy.
const gateDLQDescription = "review parked on the DLQ — operator resume needed (iterion remote runs resume)"

// gateDLQDescriptionReplay is gateDLQDescription as heads still carry it from
// before it named the resume: a status this reconciler posted all the same.
const gateDLQDescriptionReplay = "review parked on the DLQ — operator replay needed (iterion remote admin dlq)"

// gateDeclineDescription is what a run that DECLINED its task leaves on the
// head when nothing else answered the check. The generic trailer would be
// false twice over here: the review did not die, and a push does not change
// the refusal — the next dispatch reads the same premise and refuses again.
// It is a `failure` like every other synthetic status, because a bot that
// deliberately changed nothing has approved nothing either.
const gateDeclineDescription = "a bot was dispatched here and declined the task — nothing was pushed, a human decides from here"

// forgePreflightUnavailableFailureCode is the code a BOT stamps on its own
// `fail` node when the delivery preflight it asked about the credential it
// mounts answered nothing at all. Same family as declinedFailureCode — the
// bot writes it, the platform reads it — so it is declared where it is read,
// and nothing here learns which bot ended on it.
const forgePreflightUnavailableFailureCode store.FailureCode = "FORGE_PREFLIGHT_UNAVAILABLE"

// gatePreflightUnavailableRemedy replaces the generic remedy when a bot stood
// down because its delivery preflight did not answer. The bot publishes no
// comment and no verdict on that path, so this synthetic status — the launch's
// own gate claim being closed — is the only thing the pull request carries,
// and "push again" is the one instruction that cannot work: a new head asks
// the same silent service the same question. The run's reason names the cure
// (a relaunch when the service went quiet, a configuration change when it
// names one), so the remedy sends the reader there.
const gatePreflightUnavailableRemedy = ") — the run's reason names the cure, then relaunch"

// gateStatusNotPostedFailureCode is the code a BOT stamps on its own `fail`
// node when its review completed and its verdict reached the pull request (a
// comment, or a review), but the merge-gate status that verdict owed did not
// land. Same family as forgePreflightUnavailableFailureCode: the bot is the
// one that knows — it read its own publish step's answer — so it writes the
// code, and the platform only reads it.
const gateStatusNotPostedFailureCode store.FailureCode = "GATE_STATUS_NOT_POSTED"

// gateNotPostedDescriptionPrefix and gateNotPostedRemedy frame the synthetic
// status such a run's claim is answered with. The generic "review ended
// without a verdict" is false there: the verdict is on the pull request, and
// a reader told otherwise re-runs a review whose answer is already on the
// page. The reason is what gives way to the 140-rune budget, never the remedy.
const (
	gateNotPostedDescriptionPrefix = "verdict on the PR, status not posted ("
	gateNotPostedRemedy            = ") — read it there; re-run the bot to post it"
)

// gateNotPostedDescription renders that status from the run's reason (the
// bot's own message: why its publish step could not post the status).
func gateNotPostedDescription(reason string) string {
	if reason == "" {
		reason = "no reason recorded"
	}
	budget := 140 - utf8.RuneCountInString(gateNotPostedDescriptionPrefix) - utf8.RuneCountInString(gateNotPostedRemedy)
	return gateNotPostedDescriptionPrefix + boundedRunes(reason, budget) + gateNotPostedRemedy
}

// gateBudgetRemedy replaces the generic remedy when the run died on its own
// budget. "Push again or comment the bot's command" is the one instruction
// that cannot work: the next run reviews the same diff against the same cap
// and dies at the same place. Measured on iterion#780 (#788) — three deaths
// at 30–36 $ against a 12 $ cap, the lane's recovery exhausted, and a
// developer told each time to reproduce it.
const gateBudgetRemedy = ") — needs a human reviewer, or a higher budget"

// gateProviderRefusalRemedy and gateDeterministicRefusalRemedy replace the
// generic remedy when the review died on a deterministic refusal
// (runtime.IsProviderRefusalCode): a push or a re-run meets the same refusal,
// so the way out is what the run's own error names. Only
// PROVIDER_REQUEST_INVALID can come from a provider alone; the other codes
// iterion raises too (an image without the backend's CLI, a schema it cannot
// parse), so their remedy blames no one.
const (
	gateProviderRefusalRemedy      = ") — refused by the provider; change the bot's model or schema"
	gateDeterministicRefusalRemedy = ") — deterministic: a re-run meets the same refusal"
)

// gateInterruptedDescriptionFor prefixes the remedy with WHY the run died when
// the run doc can say (budget exceeded, provider error, …). GitHub truncates
// commit-status descriptions at 140 characters, so the reason is bounded and
// the remedy — the part the operator cannot reconstruct — keeps priority.
//
// The remedy is selected by the persisted FailureCode, the same typed WHY the
// DLQ notice keys on, never by parsing run.Error.
func gateInterruptedDescriptionFor(run *store.Run) string {
	if run != nil && run.FailureCode == store.FailureDLQParked {
		return gateDLQDescription
	}
	if run != nil && run.FailureCode == declinedFailureCode {
		return gateDeclineDescription
	}
	reason := ""
	if run != nil {
		reason = strings.TrimSpace(run.Error)
	}
	if i := strings.IndexByte(reason, '\n'); i >= 0 {
		reason = strings.TrimSpace(reason[:i])
	}
	for stripped := true; stripped; {
		stripped = false
		for _, re := range gateReasonWrappers {
			if next := re.ReplaceAllString(reason, ""); next != reason {
				reason, stripped = next, true
			}
		}
	}
	if run != nil && run.FailureCode == gateStatusNotPostedFailureCode {
		return gateNotPostedDescription(reason)
	}
	if reason == "" {
		return gateInterruptedDescription
	}
	// Truncate on a rune boundary: run.Error routinely carries provider prose
	// (accents, ellipses), and a raw byte slice can split a multi-byte rune
	// into invalid UTF-8 that some forges reject with a 422 — turning a long
	// reason into no synthetic status at all.
	const maxReason = 60
	if len(reason) > maxReason {
		cut := maxReason - 1
		for cut > 0 && !utf8.RuneStart(reason[cut]) {
			cut--
		}
		reason = reason[:cut] + "…"
	}
	if run != nil && run.FailureCode == store.FailureBudgetExceeded {
		return gateDiedDescriptionPrefix + reason + gateBudgetRemedy
	}
	if run != nil && run.FailureCode == store.FailureProviderRequestInvalid {
		return gateDiedDescriptionPrefix + reason + gateProviderRefusalRemedy
	}
	if run != nil && runtime.IsProviderRefusalCode(run.FailureCode) {
		return gateDiedDescriptionPrefix + reason + gateDeterministicRefusalRemedy
	}
	if run != nil && run.FailureCode == forgePreflightUnavailableFailureCode {
		return gateDiedDescriptionPrefix + reason + gatePreflightUnavailableRemedy
	}
	return gateDiedDescriptionPrefix + reason + ") — push again or comment the bot's command to re-run"
}

// gateDiedDescriptionPrefix opens the reasoned form of the synthetic status.
const gateDiedDescriptionPrefix = "review died ("

// gateRefusedDescriptionPrefix opens the OTHER diagnosis a missing verdict can
// have: the review completed and the gate REFUSED its verdict (#1586: the
// audited pin was stale or unreadable when the publish arrived). Distinct
// from gateDiedDescriptionPrefix because the remedy differs — nothing died,
// so re-running the same run is pointless; the new head needs a fresh review.
const gateRefusedDescriptionPrefix = "review refused to certify ("

// gateRefusedRemedy is the tail every refusal description ends with — the
// way out, which is the one part a truncation must never eat.
const gateRefusedRemedy = ") — push again or comment the bot's command to re-review"

// gateRefusalDescription renders a recorded refusal as the status description
// the head left bare gets. GitHub truncates descriptions at 140 runes, and
// the remedy is the part the operator cannot reconstruct — so the REASON is
// what gives way, bounded to what the envelope leaves it: 140 − 27 (prefix)
// − 56 (remedy) = 57 runes, counted in RUNES on both constants — the remedy's
// em-dash makes len() (bytes: 58) read two short of the truth.
func gateRefusalDescription(r *gateRefusal) string {
	reason := "no reason recorded"
	if r != nil && strings.TrimSpace(r.Reason) != "" {
		budget := 140 - utf8.RuneCountInString(gateRefusedDescriptionPrefix) - utf8.RuneCountInString(gateRefusedRemedy)
		reason = boundedRunes(strings.TrimSpace(r.Reason), budget)
	}
	return gateRefusedDescriptionPrefix + reason + gateRefusedRemedy
}

// isSyntheticGateInterruption reports whether a gate status description is one
// of the reconciler's own synthetic failures — a status no bot's verdict wrote
// — as opposed to a real verdict a bot posted. The auto-fix lane keys off it:
// a fixer acts on a red verdict, and a synthetic failure is not one, even when
// the bot's verdict sits on the pull request beside it (a `clean` verdict
// whose status was not posted reads red here).
//
// Accepted collision: a bot's `gate.note` REPLACES the verdict description, so
// a note beginning with one of these prefixes classifies a REAL verdict as
// synthetic and denies it an auto-fix pass. The prefixes are iterion's own
// vocabulary ("review died (", "review refused to certify (",
// "verdict on the PR, status not posted ("), the note is the
// bot's free text, and the failure direction is a skipped fixer launch — loud
// in the lane's own logs, never a wrong verdict. Accepted deliberately rather
// than escaped: a bot is told its prefixes are taken the day one collides.
func isSyntheticGateInterruption(description string) bool {
	d := strings.TrimSpace(description)
	return d == gateInterruptedDescription || d == gateDLQDescription || d == gateDLQDescriptionReplay ||
		d == gateDeclineDescription ||
		strings.HasPrefix(d, gateDiedDescriptionPrefix) ||
		strings.HasPrefix(d, gateRefusedDescriptionPrefix) ||
		strings.HasPrefix(d, gateNotPostedDescriptionPrefix) ||
		strings.HasPrefix(d, gatePausedDescriptionPrefix)
}

// startGateReconciler attaches the reconciler to the event spine. It rides the
// same bus as the notification dispatcher — the shared cloud NATSBus, whose
// queue-group delivery hands each run outcome to exactly one replica, or the
// in-proc bus locally. No bus, or no publish grants in play, means nothing to
// reconcile.
func (s *Server) startGateReconciler() {
	if s == nil || s.forgePublishTokens == nil || s.forgeConnections == nil {
		return
	}
	bus := s.eventsBus()
	if bus == nil {
		return
	}
	cancel, err := s.attachGateReconciler(bus)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("server: merge-gate reconciler subscribe failed: %v — an interrupted review will leave its required check absent", err)
		}
		return
	}
	s.gateReconcileCancel = cancel
	if s.logger != nil {
		s.logger.Info("server: merge-gate reconciler attached (an interrupted review posts a failure instead of leaving the check absent)")
	}
}

// attachGateReconciler subscribes the reconciler to run-terminal events.
// Paused is absent: a pause is not an outcome to answer at once. A run paused
// for a human reaches the reconciler through the sweep, which lists every such
// run on each pass, and its claim is answered once the pause outlasts
// gatePauseAnswerAfter (forge_gate_paused.go).
func (s *Server) attachGateReconciler(bus eventbus.Bus) (func(context.Context), error) {
	if s == nil || bus == nil {
		return func(context.Context) {}, nil
	}
	return bus.Subscribe(gateReconcilerName, trigger.Matcher{
		Sources: []trigger.Source{trigger.SourceRun},
		Kinds: []string{
			trigger.KindRunFinished,
			trigger.KindRunFailed,
			trigger.KindRunCancelled,
		},
	}, s.reconcileGateForRun)
}

// reconcileGateForRun is the eventbus handler. It is deliberately quiet about
// runs that owed nothing: most runs hold no publish grant at all.
func (s *Server) reconcileGateForRun(ctx context.Context, ev trigger.Event) error {
	return s.reconcileGateForRunID(ctx, strings.TrimSpace(ev.Subject.ID), gateTriggerEvent)
}

// reconcileGateForRunID is the repair itself, reachable from either of its two
// triggers: the run-outcome event (immediate) and the periodic sweep (the net
// under it). `via` names which one, because a repair that only ever fires from
// the sweep is a broken event path, and the two are indistinguishable in the
// logs otherwise.
//
// Idempotent by construction: it re-reads the live status on the head and
// stands down unless the check is still unanswered, so the two triggers racing
// on the same run costs one redundant read.
func (s *Server) reconcileGateForRunID(ctx context.Context, runID, via string) error {
	if runID == "" || s.cfg.Store == nil || s.forgePublishTokens == nil || s.forgeConnections == nil {
		return nil
	}
	run, err := s.cfg.Store.LoadRun(store.WithoutTenantFilter(ctx), runID)
	if err != nil || run == nil {
		// An offer that cannot read its run attempted work and did none of
		// it, and the cause is the store's — never evidence about the forge
		// (recordGateRunUnreadable).
		recordGateRunUnreadable(ctx, err)
		return nil
	}
	// An operator's own pause is left alone: the operator who paused the run
	// knows, and the sweep does not list paused_operator runs at all.
	if run.Status == store.RunStatusPausedOperator {
		return nil
	}
	// A run paused for a human resumes only when a human acts, and until then
	// its in-flight claim holds the required check pending. Once the pause has
	// lasted gatePauseAnswerAfter the claim is answered below with a synthetic
	// failure that names the pause and its cure, plus one notice on the pull
	// request — and NOTHING is relaunched: the run is alive and a second one
	// would duplicate it. Before the bound, nothing happens (forge_gate_paused.go).
	paused := run.Status == store.RunStatusPausedWaitingHuman
	if paused && !s.gatePauseIsDue(run) {
		return nil
	}
	// A DLQ park is FINAL for automation whatever RetryState still says:
	// the queue exhausted its deliveries and only an operator's replay
	// puts the message back. A retry_after can survive on such a doc (the
	// usage-window park that preceded an operator resume, when the clear
	// on resume did not land), and standing down on it would leave the
	// required check on its in-flight claim for a run nothing will wake.
	// So: say so on the PR once (the event path — the sweep re-offers the
	// same run every minute for an hour), then fall through to the
	// dead-review repair below, which is what actually happens next — the
	// synthetic failure on the head and one relaunch per head.
	if paused {
		// Neither a DLQ park nor a retry: the bound above decided.
	} else if run.Status == store.RunStatusFailedResumable && run.FailureCode == store.FailureDLQParked {
		if via == gateTriggerEvent {
			s.noticeGateDLQParked(ctx, run)
		}
	} else if runWillResume(run, via == gateTriggerEvent, time.Now().UTC()) {
		// A resumable failure is only "not dead" when something will
		// actually resume it. The runner arms a durable retry for
		// usage-window failures (persisted BEFORE the outcome event fires
		// — pkg/runner/loop.go parks first, then fires), and that armed
		// retry is the whole promise. Every other failed_resumable —
		// budget exceeded, retries exhausted, a plain execution failure —
		// sits until a human notices, which with an absent required check
		// is never. Observed in production 2026-08-03: a Vetty run died on
		// its own duration budget mid-audit and the PR it gated stayed
		// silently unmergeable. Those runs ARE dead; reconcile them.
		// Not dead, but not silent either: the check stays on its in-flight
		// claim, which reads identically to a review that died. Say on the
		// PR that it parked and when it resumes — on the EVENT only, since
		// the sweep re-offers this same run every minute for an hour.
		if via == gateTriggerEvent {
			s.noticeGatePausedForRetry(ctx, run)
		}
		return nil
	}

	token := runInputString(run, forgePublishVarToken)
	prURL := runInputString(run, "pr_url")
	if token == "" || prURL == "" {
		return nil // not a gating run
	}

	// Past this line the run held a publish grant and died: it MAY owe a
	// verdict, and every remaining branch that declines to post one is a
	// decision to leave a pull request waiting. Those branches used to return
	// bare nil, so a PR stuck behind an absent check produced not one line
	// anywhere — the failure and the healthy "owed nothing" path were the same
	// silence, and four blocked PRs could not be told apart from four runs
	// that never gated anything. Naming the reason is what makes the next
	// occurrence a grep instead of an investigation.
	//
	// Warn on the EVENT path, and on the sweep's LAST pass over this run.
	// The sweep re-offers the same run every minute for the whole lookback, so
	// a run sitting in a permanent abstain branch — a lost grant, an
	// unreachable forge — would log the identical line ~60 times an hour and
	// bury the branches that carry new information. But Debug is
	// suppressed at the info level deployments run at, so those passes said
	// NOTHING at all: the one Warn the event path emits dies with the pod, and
	// a check stuck for a day leaves nothing to diagnose it with. The last
	// pass is the one that matters anyway — past the lookback nothing revisits
	// the run and the miss becomes permanent — so it speaks, once.
	abstain := func(format string, args ...any) error {
		if s.logger == nil {
			return nil
		}
		msg := "forge gate: run %s (via %s) held a grant on %s but posts nothing: " + format
		args = append([]any{runID, via, prURL}, args...)
		switch {
		case !runAwaitsGateRepair(run):
			// No check is owed or none will be repaired (no pinned context,
			// the gate pinned off, an advisory bot, or a run naming no
			// reviewed revision, which is settled unpinned below): its grant
			// is read only so that a deferred verdict can be replayed, and a
			// Warn that "the check it owes stays unanswered" would send an
			// operator after a check nobody repairs.
			s.logger.Debug(msg, args...)
		case via != gateTriggerSweep:
			s.logger.Warn(msg, args...)
		case paused && s.gatePauseFirstOffers(run):
			// A paused run is offered on every pass for as long as it stays
			// paused, so only the first offers past the bound speak.
			s.logger.Warn(msg+" — the run has been paused for a human for over "+s.gatePauseAnswerAfter().String()+
				", and while this lasts the check it claimed stays pending", args...)
		case paused:
			s.logger.Debug(msg, args...)
		case s.gateSweepIsLastPass(run):
			s.logger.Warn(msg+" — this was the last sweep pass inside the "+
				gateSweepHorizon.String()+" horizon: nothing will offer this run again, so the check it owes stays unanswered until a human acts", args...)
		default:
			s.logger.Debug(msg, args...)
		}
		return nil
	}

	// The repair posts a commit status on the pull request the run names: a
	// grant bound to none (a scheduled run's, whatever pr_url its vars carry)
	// speaks for no head of it.
	grant, ok, err := s.pullRequestGrant(token)
	if err != nil {
		return abstain("%v", err)
	}
	if !ok {
		// The grant outlives the longest retry wait by construction
		// (forgePublishDefaultTTL), so reaching here means the run sat dead
		// longer than that, or the token store lost it.
		return abstain("its publish grant is expired or revoked")
	}
	// The grant must be the RUN's own before any of its scope is trusted: the
	// checks below prove it self-consistent, and one minted for another tenant
	// passes every one of them while aiming this repair — a REQUIRED commit
	// status — at that tenant's pull request under that tenant's identity.
	// Not routed through abstain(): a tenant crossing is a security refusal,
	// always loud, never quieted to Debug on a sweep pass.
	if !s.runOwnsGrant(run, grant, "gate reconcile") {
		return nil
	}
	// A verdict whose post the forge refused for a while waits on the grant
	// for the moment the forge named, or a backoff (deferGateVerdict). Until
	// then the run's silence is answered with nothing — no forge read, no
	// synthetic failure, no relaunch: the budget a read would spend may be the
	// one exhausted, and the silence is not a death. Once due, the deferral is
	// replayed by its own terms, before anything the run's inputs decide.
	if d := grant.Deferred; d != nil {
		if s.gateNow().Before(d.RetryAt) {
			if s.logger != nil {
				s.logger.Debug("forge gate: run %s's verdict waits to be posted until %s", runID, d.RetryAt.UTC().Format(time.RFC3339))
			}
			return nil
		}
		if s.replayGateDeferral(ctx, run, token, grant, d) {
			return nil
		}
		// The replay is over and may have RECORDED a refusal on the grant
		// (its pin was stale by the time the wait ended). Re-read: the copy
		// in hand predates the replay, and the refusal check below would
		// otherwise be blind to what THIS pass just learned — parking the
		// run on a reversible settlement for hours with the answer in hand.
		fresh, found, err := s.pullRequestGrant(token)
		if err != nil {
			return abstain("%v", err)
		}
		if !found {
			return abstain("its publish grant expired or was revoked mid-repair")
		}
		grant = fresh
	}

	// Holding a grant is NOT owing a verdict. The server mints one for any bot
	// launched with a pr_url — the brancher, the docs amender, the implementer
	// — and a repo's gate context is deliberately SHARED between the bots that
	// gate it. Reconciling on "has a token" would let a bot that owes nothing
	// paint another bot's required check red.
	//
	// The anchor is therefore the context the OPERATOR pinned for this repo
	// (`launch_vars.gate_context` on the integration), which is also what a
	// repo must do to make a check required across several bots. Nothing
	// learned, nothing remembered: a first attempt inferred it from contexts
	// the server had posted before, which is empty in exactly the two
	// situations this repair exists for — a bot whose publish step never
	// succeeds, and a rollout that restarts every replica.
	//
	// A run whose launch pinned the gate off owes no verdict either — painting
	// a synthetic failure over its silence would manufacture the very deadlock
	// the pin exists to avoid (see runGateDisabled). Both halves live in
	// runOwesGateVerdict, which the grant reaper reads too: the credential this
	// repair needs is kept exactly as long as this predicate says a repair may
	// still happen.
	if !runOwesGateVerdict(run) {
		return nil
	}
	gateCtx := runInputString(run, "gate_context")

	// Only the revision this run was reviewing. Between its start and its
	// death the head routinely moves — the author pushes a fix, a brancher
	// commits, review_on_sync already has a fresh review in flight. Painting
	// the CURRENT head red would report on a commit this run never read, and
	// a newer head is a newer review's responsibility.
	//
	// REQUIRED, not best-effort: a run that cannot name the revision it
	// reviewed cannot speak for any of them. (An earlier version treated an
	// absent value as "no constraint", which made the guard vacuous — nothing
	// set the var at the time, so it never once fired outside its own test.)
	// Such a run is settled before any forge read.
	reviewed := runInputString(run, "head_sha")
	if reviewed == "" {
		s.settleGateRun(run, gateSettledUnpinned, "")
		if s.logger != nil {
			s.logger.Debug("forge gate: run %s names no reviewed revision — it can speak for no head of %s", runID, prURL)
		}
		return nil
	}
	// The verdict this run owed, recorded on its grant by the publish endpoint
	// that posted it (recordGateVerdict): settled with no forge read, which is
	// what makes a healthy run cost the sweep nothing past the event path.
	// The endpoint knows the grant, not the run, so the record is this run's
	// only while no other run publishes with the grant: on a shared one it may
	// be the other run's verdict, posted before this run claimed the head —
	// the forge decides.
	if v := grant.Verdict; v != nil && verdictAnswersRun(run, grant, v.SHA, v.Context) {
		s.settleOwnVerdict(ctx, run, token, grant, v)
		return nil
	}
	// A run whose verdict the gate REFUSED (#1586: a stale or unreadable
	// audited pin) left nothing on the head either — but it is not dead, and
	// it finished CLEANLY, so without this record no lane ever learns of it:
	// the head-moved stand-down below would leave a required check nothing
	// answers (review_on_sync is off by default — the stand-down's premise
	// that a fresher review is coming is false), and the synthetic failure
	// would read "review died" of a review that completed (#1632). The record
	// is what lets the flow below tell both apart.
	refusal := refusalAnswersRun(run, grant, gateCtx)
	if paused {
		// The refusal belongs to a publish the run makes again when it
		// resumes; answering for it now would speak for a head the paused run
		// has not reviewed. The pause is what the check reports.
		refusal = nil
	}
	// A refusal is honored at most once, by the episode that produced it:
	// every settle below retires the record with the episode (the settle
	// marks are episode-scoped; the refusal must not outlive them — see
	// clearGateRefusal).
	clearRefusal := func() {
		if refusal != nil {
			s.clearGateRefusal(token, refusal)
		}
	}

	host, repo, number, err := forge.ParsePullURL(prURL)
	if err != nil {
		return abstain("its pr_url does not parse: %v", err)
	}
	// pr_url is a LAUNCH VAR — whoever launched the run chose it, and
	// injectForgePublishVars deliberately honours a caller-pinned token. So
	// the grant's scope has to be re-enforced here exactly as the publish
	// endpoint enforces it, or a run could aim a status at any repo the
	// team's connection reaches (for a GitHub App installation, typically the
	// whole org). A red check is not a merge, but it is precisely the blast
	// radius the grant exists to bound.
	if !strings.EqualFold(strings.TrimSpace(repo), strings.TrimSpace(grant.Repo)) {
		return abstain("its grant covers %s — refusing to post outside the grant's repo", grant.Repo)
	}
	conn, err := s.forgeConnections.Get(store.WithoutTenantFilter(ctx), grant.TeamID, grant.ConnectionID)
	if err != nil {
		return abstain("its connection %s is unreadable: %v", grant.ConnectionID, err)
	}
	if connHost := hostOfURL(conn.BaseURL()); connHost == "" || !strings.EqualFold(connHost, host) {
		return abstain("its connection points at %q, not %q", hostOfURL(conn.BaseURL()), host)
	}
	gc, err := s.gateClientFor(ctx, conn, repo)
	if err != nil {
		return abstain("the forge client for %s is unreachable: %v", repo, err)
	}
	if gc == nil {
		return abstain("provider %s cannot post commit statuses", conn.Provider)
	}

	// The offer's first forge round-trip, and the one every later one in this
	// repair depends on: its answer — or the absence of one — is what this
	// replica's forge egress is reported by (recordGateForgeReach). Every
	// branch above declined before any forge traffic, so a run that owed
	// nothing accounts into nothing.
	pr, err := gc.GetPullRequest(ctx, repo, number)
	recordGateForgeReach(ctx, err)
	if err != nil {
		return abstain("the pull request is unreadable: %v", err)
	}
	if strings.TrimSpace(pr.HeadSHA) == "" {
		return abstain("the forge returned no head sha")
	}
	// A pull request that is closed or merged owes nobody a verdict: painting
	// "review died — push again" there tells a developer to re-run a review of
	// work that already shipped, and the relaunch below stands down on the
	// same state anyway. Reachable from every terminal outcome such a run can
	// have — the retry sweeper's abandon republishes one deliberately, the
	// stop-on-close cancel IS one, and the sweep re-offers the run for its
	// whole lookback.
	//
	// Same predicate the relaunch and auto-fix lanes use: an EMPTY state is a
	// provider that does not report one, not a closure, so a verdict is never
	// suppressed on a guess. Debug rather than abstain(): a pull request
	// closed while its review ran is ordinary, not an anomaly.
	//
	// What this leaves behind is an in-flight claim nothing repairs while the
	// pull request stays closed; it blocks nothing there. A merge is final,
	// and nothing will ever post with this run's grant again, so it is cut
	// back. A closed pull request can reopen — and a reopen on the same head
	// launches no fresh review (its delivery shares the original launch's
	// per-head key) — so that settlement is re-checked, and the repair made
	// then.
	if pr.State != "" && pr.State != "open" {
		reason := gateSettledClosed
		if pr.State == "merged" {
			reason = gateSettledMerged
			s.cutBackGrant(run, token)
		}
		s.settleGateRun(run, reason, pr.HeadSHA)
		clearRefusal()
		if s.logger != nil {
			s.logger.Debug("forge gate: run %s owed %s on %s, but the pull request is %s — a closed pull request needs no verdict",
				runID, gateCtx, prURL, pr.State)
		}
		return nil
	}
	// Not routed through abstain(): a head that moved while the review ran is
	// the ORDINARY case (every re-push does it), and the newer head already
	// has its own review claiming its own check. Warning on it would bury the
	// branches that mean something under routine noise. A force-push back to
	// the reviewed commit is possible, so that settlement is re-checked.
	//
	// The exception is the recorded refusal: THIS run's verdict was declined
	// for a stale pin, which is precisely the case where the premise above —
	// "the newer head has its own review" — is unproven: review_on_sync is
	// off by default, so nothing may be coming at all. Fall through with
	// pr.HeadSHA as the revision to answer: the live status evaluation below
	// decides — a real verdict or another run's claim stands the repair
	// down, an absent check gets the refusal's own failure (#1632).
	if !strings.EqualFold(reviewed, pr.HeadSHA) && refusal == nil {
		s.settleGateRun(run, gateSettledHeadMoved, pr.HeadSHA)
		if s.logger != nil {
			s.logger.Debug("forge gate: run %s reviewed %s but %s is now at %s — leaving the newer head to its own review",
				runID, shortSHA(reviewed), prURL, shortSHA(pr.HeadSHA))
		}
		return nil
	}
	// The forge is the authority on whether the verdict landed — not any
	// bookkeeping of ours, which a second replica would not share and a
	// restart would lose. Only a REAL verdict stands the reconciler down: its
	// own synthetic failure does not, or the second death on a head — the
	// relaunched run dying too, exactly the case that must escalate to the
	// board — would find the marker from the first death, read it as "already
	// posted", and go silent right where the recovery runs out.
	gate, readable, err := gateStatusOn(ctx, gc, repo, pr.HeadSHA, gateCtx)
	if err != nil {
		return abstain("the statuses on %s@%s are unreadable: %v", repo, shortSHA(pr.HeadSHA), err)
	}
	if !readable {
		// Cannot tell absent from posted: overwriting a real success with a
		// synthetic failure is a worse outcome than leaving a stuck PR stuck.
		return abstain("provider %s cannot list commit statuses, so a verdict cannot be told from an absence", conn.Provider)
	}
	// Whether this run still owes an answer is decided by WHO the status on the
	// head belongs to, not merely by its state. Every status iterion writes
	// carries the run it speaks for in its target URL, which is what makes the
	// question answerable across replicas with no shared bookkeeping.
	runTarget := gateRunTargetFor(strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/"), runID)
	switch {
	case gate.State == "":
		// Nothing on the head: this run owes the answer.

	case !isGateInFlight(gate) && !isSyntheticGateInterruption(gate.Description):
		// A real verdict on the reviewed head — never overwrite one. Whoever
		// posted it, this run owes nothing more: settled, for good.
		//
		// Whether it is THIS run's own is not readable here: the status's
		// target URL is the review, where reviewers land, not the run. The
		// publish endpoint records the run's own verdict on its grant instead,
		// and the grant check above acts on that record — including the grant
		// shortening a verdict makes safe (settleOwnVerdict). A verdict found
		// only here is another run's, or one posted before the record existed.
		reason := gateSettledVerdictFailure
		if gate.State == forge.CommitStateSuccess {
			reason = gateSettledVerdictSuccess
		}
		s.settleGateRun(run, reason, pr.HeadSHA)
		clearRefusal()
		return nil

	case isGateInFlight(gate):
		// A CLAIM is not an answer, so a run that died still holding its OWN
		// claim is exactly what this repair exists for. But a claim belonging
		// to a DIFFERENT run means someone else is actively reviewing this
		// head right now — the recovery run this repair just launched, or a
		// second bot sharing the repo's one gate context. Painting "review
		// died" over it reports a death that did not happen, and re-enters a
		// relaunch whose idempotency key is already spent, which files a board
		// card telling a human the automation is out of moves while the other
		// run is alive and working.
		if !runTarget.speaksFor(gate) {
			if s.logger != nil {
				s.logger.Debug("forge gate: run %s died on %s@%s but another run holds the in-flight claim — leaving the live review alone",
					runID, repo, shortSHA(pr.HeadSHA))
			}
			return nil
		}

	default: // a synthetic interruption
		// The same run offered twice — the event and the sweep racing, or the
		// sweep re-reading its window every minute for an hour — is already
		// answered as a STATUS. The recovery its first offer started may
		// still owe a retry, though: a relaunch that failed to START is
		// retried on a backoff under the head's claim key and escalated once
		// its budget is spent (relaunchDeadGateRun). One store read decides,
		// and only a launch_error row re-enters the tail, so a settled claim
		// or a relaunch that was refused keeps this the cheap exit it has to
		// be at one offer per minute per dead run.
		if runTarget.speaksFor(gate) {
			if paused {
				// This pause's answer is already on the head, and its notice
				// went with it. Settled for the episode: a resume moves
				// updated_at, and the next pause is a new one.
				s.settleGateRun(run, gateSettledPaused, pr.HeadSHA)
				return nil
			}
			d := deadGateRun{
				run: run, grant: grant, conn: conn, gc: gc,
				repo: repo, number: number, pr: pr, gateCtx: gateCtx, prURL: prURL,
			}
			if s.gateRelaunchRetryPending(ctx, d) {
				s.relaunchDeadGateRun(ctx, d)
			}
			return nil
		}
		// Unattributable: with no PublicURL configured every status is written
		// with an empty target URL, so "mine" and "another run's" are the same
		// observation. Repairing then re-posts and re-enters the recovery on
		// every sweep pass — dozens of forge writes and false escalations per
		// stuck run. Standing down costs the second-death escalation only, and
		// only on a deployment that has not set PublicURL.
		if runTarget.unset() {
			return abstain("a synthetic failure is already on %s@%s and PublicURL is unset, so it cannot be told from this run's own — set PublicURL to enable second-death escalation",
				repo, shortSHA(pr.HeadSHA))
		}
		if paused {
			// Another run's synthetic failure already marks the check failed,
			// and a paused run starts no recovery.
			s.settleGateRun(run, gateSettledPaused, pr.HeadSHA)
			if s.logger != nil {
				s.logger.Debug("forge gate: run %s is paused on %s@%s but another run's synthetic failure already answers the check",
					runID, repo, shortSHA(pr.HeadSHA))
			}
			return nil
		}
		// ANOTHER dead run's synthetic failure already marks this head. One
		// marker is enough: re-posting would only re-point the status's target
		// URL at THIS run, and the next sweep pass on the other run would
		// point it back — observed in production as 116 status writes on one
		// head in 15 minutes, two dead runs alternating every sweep tick
		// (buildkit-operator#21, 2026-08-17). The relaunch tail still runs,
		// because a second death on the head must escalate rather than
		// mistake the first death's marker for an answer; its idempotency
		// claim and the board card's (PR, head) dedup make repeat offers
		// no-ops.
		s.relaunchDeadGateRun(ctx, deadGateRun{
			run: run, grant: grant, conn: conn, gc: gc,
			repo: repo, number: number, pr: pr, gateCtx: gateCtx, prURL: prURL,
		})
		return nil
	}

	// The synthetic failure is a DECISION on this check like any verdict, and
	// it crosses the same single authority (forge_gate_decisions.go) — the
	// read-then-write above is not atomic, and without the claim a success
	// published between the read and this write is painted over (#1590: the
	// reconciler reads the dead run's pending, a fresh run's verdict lands,
	// the failure covers it). Anchored at the run's TERMINAL instant, not at
	// now: a verdict decided after the run died is always newer, whichever
	// side reaches the authority first. What the anchor cannot save is a
	// verdict decided BEFORE the death but POSTED inside the read-then-write
	// window — the live read never saw it, decision-time ordering makes the
	// synthetic "newer", and it is lawfully overwritten: that is the design's
	// stated tradeoff (docs/merge-gate.md), and reassertNewerVerdict keeps it
	// from being made worse (a real verdict that DID land is never covered
	// back over by a synthetic).
	//
	// The terminal instant is FinishedAt, never UpdatedAt: granular setters
	// keep stamping UpdatedAt after the run is over (a budget snapshot on
	// every resume of a failed_resumable run, …), and an anchor reading
	// bookkeeping as the death would refuse — as "superseded" — verdicts
	// decided in the shadow between the true death and the stamp. UpdatedAt
	// stays the fallback for runs written before FinishedAt existed. A paused
	// run carries no FinishedAt (a resume clears it), and its anchor is the
	// instant it paused: the verdict it publishes after resuming is decided
	// later, and supersedes the synthetic failure.
	anchorAt := run.UpdatedAt
	if run.FinishedAt != nil {
		anchorAt = *run.FinishedAt
	}
	// FinishedAt is stamped from the RUNNER's clock; every decision this
	// authority compares it against is taken on OURS. A stamp from a clock
	// running ahead would make the anchor "newer" than verdicts decided
	// after the true death (an operator's approve among them), so clamp it
	// to what this server can vouch for — the decision store's tie-break
	// toward the incumbent then resolves the same-millisecond ties the
	// clamp creates.
	if now := s.gateNow(); anchorAt.After(now) {
		anchorAt = now
	}
	decision := gateDecisionAt(anchorAt)
	description := gateInterruptedDescriptionFor(run)
	if paused {
		description = gatePausedDescription(run)
	}
	if refusal != nil {
		// The review did not die — the gate declined its verdict. Say so:
		// the remedy (a fresh review of the head) is not the died one's
		// (re-run the dead bot), and an operator told the wrong one re-runs
		// a refusal into a refusal.
		description = gateRefusalDescription(refusal)
	}
	markKey := gateDecisionKey(conn, repo, pr.HeadSHA, gateCtx)
	mark := gateMark{Decision: decision, Status: gateMarkStatus{
		State: string(forge.CommitStateFailure), Description: description, TargetURL: runTarget.url,
	}}
	switch ok, claimErr := s.claimGateDecision(ctx, markKey, mark); {
	case claimErr != nil:
		// The authority cannot answer: same rule as an unreadable status —
		// writing blind risks overwriting a real verdict, which is worse
		// than a stuck check. The next offer retries.
		return abstain("the verdict-order authority on %s@%s could not answer: %v", repo, shortSHA(pr.HeadSHA), claimErr)
	case !ok:
		// The claim was refused — but WHY decides whether the run may be
		// settled. Settling superseded is PERMANENT, and its premise is "the
		// incumbent's verdict is posted, or claimed and about to be". That
		// premise is only sound when the incumbent is STRICTLY newer than
		// this run's anchor: a real decision taken after the death. A TIE is
		// this run's own twin pass (two racing offers anchor at the same
		// FinishedAt) or a same-millisecond coincidence — and the twin's
		// post can still fail (it releases and posts nothing), which with a
		// permanent settle would strand the required check forever: the
		// sweep never re-offers. So on a tie, or when the incumbent cannot
		// be read at all, settle nothing: leaving the run offered costs the
		// same one-offer-per-sweep the design already accepts for answered
		// heads, and the next pass either finds the twin's posted synthetic
		// (the speaksFor branch's cheap exit) or re-claims after the release
		// and posts the repair itself.
		// Last-offer detection, same rule as the abstain path: a run this
		// branch leaves OFFERED ages out of the sweep horizon like any
		// other, and a check that still has no answer then strands in the
		// same silence the abstain's last-pass Warn exists to break. Levels
		// mirror abstain's: Warn on the event path (it fires once per run),
		// Debug on mid-horizon sweep passes (a stuck tie is otherwise ~60
		// lines an hour), Warn on the last offer.
		lastOffer := via == gateTriggerSweep && !paused && s.gateSweepIsLastPass(run)
		logOffer := func(format string, args ...any) {
			if s.logger == nil {
				return
			}
			args = append([]any{runID, repo, shortSHA(pr.HeadSHA)}, args...)
			switch {
			case lastOffer:
				s.logger.Warn("forge gate: run %s on %s@%s: "+format+" — this was the last sweep offer inside the "+
					gateSweepHorizon.String()+" horizon: the check may stay unanswered until a human acts", args...)
			case via != gateTriggerSweep:
				s.logger.Warn("forge gate: run %s on %s@%s: "+format, args...)
			default:
				s.logger.Debug("forge gate: run %s on %s@%s: "+format, args...)
			}
		}
		incumbent, found, readErr := s.gateDecisions.newest(ctx, markKey)
		switch {
		case readErr != nil || !found:
			logOffer("its claim was refused but the incumbent could not be read (%v) — leaving the run offered, settling nothing", readErr)
			return nil
		case !incumbent.Decision.newerThan(decision):
			logOffer("its claim tied the incumbent (its own twin pass, or a same-ms coincidence) — leaving the run offered: the incumbent's post is not yet proof")
			return nil
		}
		s.settleGateRun(run, gateSettledSuperseded, pr.HeadSHA)
		clearRefusal()
		if s.logger != nil {
			s.logger.Info("forge gate: run %s died on %s@%s but a strictly newer verdict decision owns the check — leaving it alone",
				runID, repo, shortSHA(pr.HeadSHA))
		}
		return nil
	}
	st := forge.CommitStatus{
		State:       forge.CommitStateFailure,
		Context:     gateCtx,
		Description: description,
		TargetURL:   runTarget.url,
	}
	if err := gc.SetCommitStatus(ctx, repo, pr.HeadSHA, st); err != nil {
		// This verdict will neither post nor wait: free its claim so an
		// older deferred verdict can still land (the sweep re-offers the
		// run, and the next pass re-claims).
		s.releaseGateDecision(ctx, markKey, decision)
		if s.logger != nil {
			s.logger.Error("forge gate: run %s left %s on %s unanswered and the failure status could not be posted: %v — that PR is blocked on a check that will never arrive",
				runID, gateCtx, prURL, err)
		}
		return nil
	}
	s.reassertNewerVerdict(ctx, gc, markKey, repo, pr.HeadSHA, gateCtx, decision)
	if paused {
		// The answer, the one notice, and no relaunch: the run waits for a
		// human, and its own verdict replaces this failure when it resumes.
		s.settleGateRun(run, gateSettledPaused, pr.HeadSHA)
		if s.logger != nil {
			s.logger.Info("forge gate: run %s has been paused for a human since %s; posted %s=failure on %s naming the pause so the PR is not stuck pending",
				runID, run.UpdatedAt.UTC().Format(time.RFC3339), gateCtx, prURL)
		}
		s.noticeGatePausedForHuman(ctx, run, gateCtx)
		return nil
	}
	// The answer is posted; if it carried the refusal's diagnosis, the record
	// is consumed — retire it with the episode (see clearGateRefusal).
	clearRefusal()
	if refusal != nil && !strings.EqualFold(reviewed, pr.HeadSHA) {
		// The refusal's answer is the diagnosis itself, not a re-run: the
		// relaunch replays the run's inputs verbatim — the STALE head
		// included — and would audit the same superseded revision again at
		// full price, earning the same refusal. The fresh review of the new
		// head is the push's own lane (review_on_sync or the developer's),
		// and the check now says why it is needed. Settled for good: the
		// sweep must not re-offer a run that was answered.
		if s.logger != nil {
			s.logger.Info("forge gate: run %s's verdict was refused (%s) and nothing answered %s on the new head of %s — posted a failure naming the refusal",
				runID, refusal.Reason, gateCtx, prURL)
		}
		s.settleGateRun(run, gateSettledRefused, pr.HeadSHA)
		clearRefusal()
		s.cutBackGrant(run, token)
		return nil
	}
	if s.logger != nil {
		s.logger.Info("forge gate: run %s ended without a verdict; posted %s=failure on %s so the PR is not stuck waiting", runID, gateCtx, prURL)
	}
	// The failure status is the truth; the relaunch is the recovery. Posted
	// first so the PR is never blind even when the relaunch cannot happen
	// (local mode, quota, hold label) — the fresh run overwrites the failure
	// with its own verdict when it completes.
	s.relaunchDeadGateRun(ctx, deadGateRun{
		run: run, grant: grant, conn: conn, gc: gc,
		repo: repo, number: number, pr: pr, gateCtx: gateCtx, prURL: prURL,
	})
	return nil
}

// gateRunTarget is how one run is named on the forge: the URL this build
// writes into a commit status, plus the spelling older builds wrote before the
// studio moved under /studio.
//
// Both matter because this package READS BACK what it wrote. A status on a
// pull request opened before the move carries the legacy spelling, and it is
// read by whatever build happens to be running now — a reader that knew only
// the current spelling would answer "not mine" about the run's own claim, and
// that answer is load-bearing: it decides whether a dead run's claim gets
// repaired, whether a live review is painted over, and whether a publish grant
// is revoked. Hence a pair, not a string: a caller cannot compare against one
// spelling and forget the other.
type gateRunTarget struct {
	// url is what a status this build posts carries.
	url string
	// legacy is the pre-/studio spelling. Never written, only recognised.
	legacy string
}

// gateRunTargetFor names the run the check speaks for, so the operator lands
// on the evidence rather than on a bare red cross.
//
// Both spellings are empty when base is: with no PublicURL configured a status
// is written with no target URL at all, and ownership becomes unknowable.
func gateRunTargetFor(base, runID string) gateRunTarget {
	if base == "" {
		return gateRunTarget{}
	}
	return gateRunTarget{
		url:    deeplink.Run(base, runID),
		legacy: deeplink.LegacyRun(base, runID),
	}
}

// unset reports whether this run can be named on the forge at all.
func (t gateRunTarget) unset() bool { return t.url == "" }

// speaksFor reports whether a status iterion wrote belongs to this run. Every
// status this package posts — the in-flight claim and the synthetic failure
// alike — points at the run it speaks for, so ownership is readable straight
// off the forge, with no bookkeeping a second replica would not share and a
// restart would lose.
//
// False when the run cannot be named (no PublicURL configured) or the status
// carries no target URL: ownership is then unknowable, and each caller decides
// which way that ambiguity is safe to resolve rather than having a bare string
// compare silently pick one.
func (t gateRunTarget) speaksFor(st forge.CommitStatus) bool {
	target := strings.TrimSpace(st.TargetURL)
	if t.unset() || target == "" {
		return false
	}
	return strings.EqualFold(target, t.url) || strings.EqualFold(target, t.legacy)
}

// gateRunURL is the single spelling this build WRITES. Kept as its own
// function because the escalation body (gateRunRef) publishes the same link in
// prose, and one shape must serve both.
func gateRunURL(base, runID string) string {
	if base == "" {
		return ""
	}
	return deeplink.Run(base, runID)
}

// runInEvaluationMode reports whether the run was launched with
// publish_mode=off (forge.PublishModeWithholds): it posted nothing on its
// pull request, by design. Every reader that would speak for such a run —
// the gate arms through runGateDisabled, the hand-off walk — asks here, on
// the launch value as stored.
func runInEvaluationMode(run *store.Run) bool {
	if run == nil || run.Inputs == nil {
		return false
	}
	mode, ok := run.Inputs[forge.PublishModeVar].(string)
	return ok && forge.PublishModeWithholds(mode)
}

// runInputString reads one launch input as a trimmed string.
// runGateDisabled reports whether the run was launched with an EXPLICIT
// gate_enabled pin that leaves the gating bot advisory-only (the value
// classification is forge.GateValueDisables — one table shared with the
// provisioning derivation), or in evaluation mode (publish_mode=off,
// forge.PublishModeWithholds), where the bot posts nothing at all. Every
// gate arm (the launch claim, this reconciler, the auto-fix lane, the pause
// and DLQ notices) must consult it: a repo that pinned the gate off while
// still carrying a gate_context would otherwise get a pending claim nothing
// ever resolves, then a synthetic "review died" failure and a relaunch — a
// misconfiguration turned into a deadlock; and an evaluation run would get
// a red check and a comment on a pull request it was launched not to touch.
// Absent key, or a non-string non-bool input shape → the gate stays armed
// (the pre-pin behavior).
func runGateDisabled(run *store.Run) bool {
	if run == nil || run.Inputs == nil {
		return false
	}
	if runInEvaluationMode(run) {
		return true
	}
	v, ok := run.Inputs["gate_enabled"]
	if !ok {
		return false
	}
	switch t := v.(type) {
	case string:
		return forge.GateValueDisables(t)
	case bool:
		return !t
	}
	return false
}

func runInputString(run *store.Run, key string) string {
	if run == nil || run.Inputs == nil {
		return ""
	}
	v, ok := run.Inputs[key]
	if !ok {
		return ""
	}
	sv, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(sv)
}
