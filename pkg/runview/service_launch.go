package runview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/ambient"
	"github.com/SocialGouv/iterion/pkg/backend/detect"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/workflowfile"
	gitlib "github.com/SocialGouv/iterion/pkg/git"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/reviewtopology"
	"github.com/SocialGouv/iterion/pkg/routing"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/scripthost"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/supervise"
)

// LaunchResult is returned by Launch on success.
type LaunchResult struct {
	RunID string
	// Done is closed when the run goroutine exits (success or
	// failure). Callers that want to wait can `<-result.Done`. Cloud-
	// mode launches return a Done channel that is already closed —
	// the runner pod owns the lifecycle, not this server.
	Done <-chan struct{}
	// QueuePosition is the 1-based position on the cloud queue at
	// the moment of submission. Zero when launching in-process.
	QueuePosition int
	// Status is the status the run document was persisted in when the
	// launch path knows it — the cloud publisher's queued, or the
	// failed_resumable of a launch PARKED before publishing (a sealed
	// credential at its hard concurrency cap, store.FailureCredSlotWait).
	// Empty on the local path, whose run starts in-process. A caller that
	// reports the launch must not call a parked run running or queued.
	Status store.RunStatus
	// FailureCode names why a parked launch waits; empty otherwise.
	FailureCode store.FailureCode
	// AlreadySubmitted reports an idempotent submission whose run had
	// already been handed on: this call published and started nothing, and
	// Status is the run's status as read.
	AlreadySubmitted bool
}

// LaunchSubmission is what a LaunchPublisher's SubmitLaunch landed: the
// status it persisted the run document in and, for a queued run, its
// 1-based position on the queue. The park is a field of the result rather
// than a sentinel position: the fact travels with the answer, never
// reconstructed from a zero.
type LaunchSubmission struct {
	// Status is the status the run was persisted in: queued when its
	// message is on the queue, failed_resumable when the launch was parked
	// before publishing (store.FailureCredSlotWait).
	Status store.RunStatus
	// FailureCode names why a parked launch waits; empty otherwise.
	FailureCode store.FailureCode
	// QueuePosition is the 1-based position on the cloud queue at the
	// moment of submission; zero when the lookup failed or the run was not
	// queued.
	QueuePosition int
	// AlreadySubmitted reports a keyed submission the publisher found
	// already handed on at its own read (a runner claimed the run between
	// the service's read and the publisher's): nothing was persisted or
	// published.
	AlreadySubmitted bool
}

// LaunchPublisher routes Launch / Resume / Cancel to the cloud
// queue + Mongo store instead of spawning the runtime in-process.
// When NewService is called with WithLaunchPublisher, every Launch
// becomes a "submit + return queue_position"; the runner pool drains
// the queue separately. Plan §F (T-31, T-32, T-33).
type LaunchPublisher interface {
	// SubmitLaunch persists the run in the cloud store and publishes a
	// RunMessage — or PARKS it before publishing when a credential it sealed
	// is at its hard concurrency cap. The submission says which: the status
	// the row was written in, and the 1-based queue position of a queued run.
	//
	// cs is what the launch COMPILED: its identity hash AND the unit's files.
	// The files matter as much as the hash — the queue message carries the
	// compiled IR and never the text, so a runner pod cannot record what it
	// executed, and `rewind --auto` has nothing to diff against unless the
	// publisher stamps the pair on the run document here.
	SubmitLaunch(ctx context.Context, runID string, spec LaunchSpec, wf *ir.Workflow, cs *CompiledSource) (LaunchSubmission, error)
	// CancelRun signals the runner pool to abort the run. Idempotent —
	// flips the Mongo doc to cancelled regardless of whether a runner
	// is currently holding the lease.
	CancelRun(ctx context.Context, runID string) error
	// CancelRunWithReason is CancelRun with an explicit, TYPED reason
	// recorded on the run — the field the runner admission reads, and the
	// message the run list shows, both derived from it. Automated
	// cancellations — the webhook supersede, re-queue and closed-PR lanes
	// — say what actually happened; CancelRun stays the operator-click
	// shape (store.RunEndReasonOperator).
	CancelRunWithReason(ctx context.Context, runID string, reason store.RunEndReason) error
	// SubmitResume republishes a RunMessage with ResumeSpec set so
	// the runner picks the run back up.
	//
	// It takes the COMPILED SOURCE, not just its hash, for the same reason
	// SubmitLaunch does: the queue message carries the IR and the identity
	// hash and never the files, so the runner's engine has no text of its
	// own to record and whatever the document holds is all `rewind --auto`
	// will ever have. This is the only holder of the text on that path.
	SubmitResume(ctx context.Context, spec ResumeSpec, wf *ir.Workflow, cs *CompiledSource) error
}

// validateRoutingPolicyForLaunch is the ONE choke point freezing the
// outcome contract (adversarial gate F2/F3): every launch surface that
// reaches an engine — HTTP handler, MCP, a future reactor relaunch —
// funnels through Service.Launch, so grammar, hash and workflow-ref
// resolution happen here, not per-handler. A blocker on a field the
// bot never publishes must be refused BEFORE any work happens: at the
// terminal it would read "unreadable → escalate, forever" and silently
// disable the automation the contract exists to allow.
func validateRoutingPolicyForLaunch(p *store.RoutingPolicy, wf *ir.Workflow) error {
	if p == nil {
		return nil
	}
	if err := routing.Validate(p); err != nil {
		return err
	}
	hasNode := func(node string) bool {
		_, ok := wf.Nodes[node]
		return ok
	}
	hasField := func(node, field string) bool {
		n, ok := wf.Nodes[node]
		if !ok {
			return false
		}
		schemaName := ir.NodeOutputSchema(n)
		if schemaName == "" {
			return true // dynamic output shape — not statically checkable
		}
		schema, ok := wf.Schemas[schemaName]
		if !ok || schema == nil {
			return true
		}
		for _, f := range schema.Fields {
			if f.Name == field {
				return true
			}
		}
		return false
	}
	if err := routing.ValidateRefs(p, hasNode, hasField); err != nil {
		return err
	}
	p.Hash = p.ComputeHash()
	return nil
}

// ErrRunIDTaken reports a launch whose caller-supplied run id already
// names a run, in any team — the same contract CreateRun's exclusive
// create enforces as the race backstop, enforced earlier: before the
// launch reaches anything that acts on the id.
var ErrRunIDTaken = errors.New("runview: run id already exists")

// ErrInProcessCannotDescribe reports a launch the in-process path refuses
// because it carries a fact only the cloud publisher persists onto the run
// document — an untrusted trust, a pinned commit, a fork author's metering
// subject. Every arm of that refusal wraps it, so a caller (and a witness)
// tells it from a launch that failed later on its own merits.
var ErrInProcessCannotDescribe = errors.New("runview: refusing a launch the in-process path cannot describe")

// answerSubmission derives a keyed submission's run id onto spec and judges
// the run that id already names (submission.go). It returns a result when the
// run was handed on, and nil to let the launch proceed: on no run, and on a
// queued cloud run whose submission the publisher completes. A store that
// cannot answer is an error, never "no run" — read as absence, it would launch
// a second run beside one it could not see.
// AnswerSubmission answers a keyed launch from the run its key already
// derived, when that run was handed on (ClassifySubmission): the caller
// returns that run instead of spending a launch gate on it again. nil, nil
// means the key's launch is still owed. spec.RunID is set to the key's run id.
func (s *Service) AnswerSubmission(parent context.Context, spec *LaunchSpec) (*LaunchResult, error) {
	if spec.SubmissionKey == "" {
		return nil, errors.New("runview: AnswerSubmission needs a submission key")
	}
	return s.answerSubmission(parent, spec)
}

func (s *Service) answerSubmission(parent context.Context, spec *LaunchSpec) (*LaunchResult, error) {
	tenantID, _ := store.TenantFromContext(parent)
	runID := SubmissionRunID(tenantID, spec.SubmissionKey)
	if spec.RunID != "" && spec.RunID != runID {
		return nil, fmt.Errorf("runview: run id %q is not the one submission key %q derives (%q): a keyed launch takes its id from its key", spec.RunID, spec.SubmissionKey, runID)
	}
	spec.RunID = runID
	// Team-blind like the taken-id lookup: the id must be judged against the
	// run that holds it in ANY team, which a tenant-scoped read cannot see.
	r, err := s.store.LoadRun(store.TeamBlind(context.WithoutCancel(parent)), runID)
	switch {
	case errors.Is(err, store.ErrRunNotFound):
		return nil, nil
	case errors.Is(err, store.ErrRunDeleted):
		return nil, SubmissionDeleted(runID, err)
	case err != nil:
		return nil, fmt.Errorf("runview: read submission run %s: %w", runID, err)
	}
	verdict, err := ClassifySubmission(r, tenantID, s.publisher != nil)
	if err != nil {
		return nil, err
	}
	if verdict != SubmissionAcknowledged {
		return nil, nil
	}
	// Nothing started here, so there is nothing to wait for.
	closed := make(chan struct{})
	close(closed)
	return &LaunchResult{RunID: runID, Done: closed, Status: r.Status, FailureCode: r.FailureCode, AlreadySubmitted: true}, nil
}

// endCreatedRun ends the run THIS launch created when the launch fails before
// its engine started (store.FailRunAtLaunch): the row would otherwise read
// running with nothing behind it until a restart reconciles it — and an
// idempotent re-submission of its key would take it for a run that was handed
// on. The run was persisted, so the error stays a RunPersistedError.
func (s *Service) endCreatedRun(ctx context.Context, runID string, err error) error {
	if ferr := store.FailRunAtLaunch(ctx, s.store, runID, err.Error()); ferr != nil {
		err = errors.Join(err, fmt.Errorf("end the run it created: %w", ferr))
	}
	return &RunPersistedError{RunID: runID, Err: err}
}

// Launch starts a workflow asynchronously and returns once the run
// handle has been registered with the manager (i.e. Cancel will work
// from the moment Launch returns nil error).
//
// The caller is expected to have already validated spec.FilePath
// against any sandbox / origin policy. The service does not double-
// check origins — its job is lifecycle, not authentication.
func (s *Service) Launch(parent context.Context, spec LaunchSpec) (*LaunchResult, error) {
	if s.draining.Load() {
		return nil, runtime.ErrServerDraining
	}
	if spec.FilePath == "" && spec.Source == "" {
		return nil, errors.New("runview: file_path or source is required")
	}
	if workflowfile.IsAuthorDocument(spec.FilePath) {
		// A draft is refused before anything is reserved, admitted or
		// queued: the pipeline queue persists a run before compiling it,
		// so the compile floor alone would leave a queued run behind.
		return nil, bundle.AuthorDocumentError(spec.FilePath)
	}
	// An idempotent submission answers from the run its key already names
	// BEFORE anything judges the request again: a run that was handed on is
	// the truth whatever a later re-check would say, and an at-least-once
	// caller re-submitting it must hear "submitted", never a refusal that
	// would send it retrying a launch that happened.
	if spec.SubmissionKey != "" {
		res, err := s.answerSubmission(parent, &spec)
		if err != nil || res != nil {
			return res, err
		}
	} else if IsSubmissionRunID(spec.RunID) {
		return nil, fmt.Errorf("%w for idempotent submissions: %q", ErrRunIDReserved, spec.RunID)
	} else if store.RunIDCarriesIRBlobFamilyInfix(spec.RunID) && store.AsIRBlobStore(s.store) != nil {
		// Refused before the taken-id lookup and everything that acts on the
		// id, on a store with an IR blob key space: a run named
		// "<other run>-bundle-<suffix>" would own that run's IR blob key as
		// its own, and the deletion of "<other run>" would sweep the IR
		// objects of a run named "<other run>-bundle". A local store has no
		// IR blob key space, and takes either id.
		return nil, fmt.Errorf("%w: %q carries %q, the infix of a run's IR blob ids, or ends with %q", ErrRunIDReserved, spec.RunID, store.IRBlobFamilyInfix, strings.TrimSuffix(store.IRBlobFamilyInfix, "-"))
	}
	// A run launched FROM another works on what that run produced, so it is
	// never more trusted than it (inheritSourceTrust) — settled before the
	// in-process refusal below reads the trust, and before anything is
	// compiled or published under it.
	if err := s.inheritSourceTrust(parent, &spec); err != nil {
		return nil, err
	}
	// Only the cloud publisher persists Trust and RepoSHAExpected onto the run
	// document. The in-process path builds its run from its own field list, so
	// an untrusted launch would land as a run reading TRUSTED — and every
	// enforcement site downstream (the publish grant, the credential resolve,
	// a resume, a forked child) reads the marker off that document. Refuse
	// rather than carry a fact this path cannot keep: silently downgrading an
	// untrusted launch to a trusted run is worse than not launching it. The
	// fork author's metering subject rides the same refusal: a launch that
	// names one is a fork gesture's, and dropping it here would un-meter the
	// author's dollars on every later re-entry.
	if (!spec.Trust.Trusted() || spec.RepoSHAExpected != "" || spec.ForkAuthorSubject != "") && s.publisher == nil {
		return nil, fmt.Errorf("%w (trust=%q, pinned_commit=%v, fork_author=%v): it persists none of the three, so the run would read as trusted, unpinned and unmetered", ErrInProcessCannotDescribe, string(spec.Trust), spec.RepoSHAExpected != "", spec.ForkAuthorSubject != "")
	}
	// A pin rides the same refusal: only the publisher lane runs the program
	// its compile read (ErrLaunchPinUnsupported says why), and this is the one
	// place every other lane — detached, parked behind the pipeline cap, in
	// process — is still ahead, before a compile, a run document or a queue
	// slot exists.
	if spec.ExpectProgramHash != "" && s.publisher == nil {
		return nil, ErrLaunchPinUnsupported
	}
	// The trust is settled: the launch is published under it only on an
	// admission that judged it (ADR-162 decision 5). The one choke point every
	// launch surface crosses, so a surface whose gate judged the request
	// rather than the run — a launch naming a fork run as its source — cannot
	// publish an untrusted run past the author's bound.
	if err := CheckLaunchAdmitted(spec); err != nil {
		return nil, err
	}
	if spec.BranchName != "" {
		if err := gitlib.ValidateBranchName(spec.BranchName); err != nil {
			return nil, fmt.Errorf("branch_name: %w", err)
		}
	}
	// Validate budget overrides up front so a malformed max_duration fails
	// the launch synchronously instead of being silently dropped by
	// newSharedBudget. Mirrors pkg/cli/run.go's pre-flight Validate.
	if spec.Budget != nil {
		if err := spec.Budget.Validate(); err != nil {
			return nil, fmt.Errorf("budget: %w", err)
		}
	}
	// Same pre-flight for the supervisors kill switch: a typo would read
	// as "inherit" in-process while the detached runner's CLI rejects it
	// — one input, one behaviour.
	if err := supervise.ValidateSupervisorsMode(spec.Supervisors); err != nil {
		return nil, fmt.Errorf("supervisors: %w", err)
	}
	if err := ambient.Validate(spec.AmbientContext); err != nil {
		return nil, fmt.Errorf("ambient_context: %w", err)
	}
	// Same pre-flight as the launch's other string overrides: a typo would
	// read as "inherit" in-process while every other surface refuses it.
	if !ir.ValidCodemode(spec.Codemode) {
		return nil, fmt.Errorf("codemode: %q is not a codemode value (on|off, empty inherits the DSL)", spec.Codemode)
	}
	if field := ir.CodemodeBoundsNegativeField(spec.CodemodeBounds); field != "" {
		return nil, fmt.Errorf("codemode_bounds.%s: bound must be non-negative", field)
	}
	// A keyed submission's id was derived and its run judged by
	// answerSubmission — no run, or a queued cloud run this launch
	// completes — so only an id a caller chose is looked up here.
	runID := spec.RunID
	if runID == "" {
		generated, err := store.GenerateRunID()
		if err != nil {
			return nil, fmt.Errorf("mint run id: %w", err)
		}
		runID = generated
	} else if spec.SubmissionKey == "" {
		if _, err := s.store.LoadRun(store.TeamBlind(context.WithoutCancel(parent)), runID); err == nil || errors.Is(err, store.ErrRunDeleted) {
			// The id names a run in ANY team: refuse it before the launch
			// reaches anything that acts on the id — the credential pool
			// supersedes a run id's leases, and its lease query knows no
			// team. The lookup is team-blind on purpose: a plain detached
			// context would keep the caller's tenant stamp, and the query
			// would only see the caller's own team.
			return nil, fmt.Errorf("%w: %q", ErrRunIDTaken, runID)
		}
	}

	// Cloud-mode: hand off to the runner pool via the queue. The
	// publisher persists the run in Mongo as queued + emits the
	// RunMessage; the runner pod takes it from there. We compile
	// the workflow here so the wire payload carries the IR (inline,
	// or offloaded under its content id when it exceeds the queue
	// payload — the publisher's IRRef fallback). When
	// Source is supplied (cloud HTTP API) we compile from memory
	// instead of reading from disk — the server pod has no shared
	// filesystem with the client.
	if s.publisher != nil {
		// Budget overrides ride the RunMessage (queue.RunMessage.Budget);
		// the runner applies them after loading the workflow, under its
		// multitenant cloud ceiling.
		// The runner pod re-resolves the catalog against its own clone
		// (loop.go's PrepareWorkflow); the expansion computed here carries
		// the launch surface's answer for the pre-flight checks (#1800).
		wf, cs, _, err := compileForLaunch(spec.FilePath, spec.Source, spec.BundleDir, spec.BundleEntry, s.effectiveWorkDir(spec.WorkDir), spec.Trust)
		if err != nil {
			return nil, err
		}
		if err := checkPinnedProgram(spec, cs); err != nil {
			return nil, err
		}
		// Fail before persisting/publishing a queued run. The runner repeats
		// this check in BuildExecutor, but discovering an unsafe backend only
		// after queue admission would leave a paid launch to fail remotely.
		// Admission and the runner receive the same run-level permission
		// override, so one authoritative resolution is sufficient.
		//
		// The policy's override cells fold under the launch's own rows
		// BEFORE the permission screen — one shared body (foldAndScreen)
		// for every launch-shaped entry, so the order exists in exactly
		// one place: a cell folded in after the screen would reach past a
		// guard the launcher's own override cannot.
		warnings, err := foldAndScreenLaunch(wf, &spec, "")
		if err != nil {
			return nil, err
		}
		logZeroMatchOnce(s.logger, warnings)
		if err := validateRoutingPolicyForLaunch(spec.RoutingPolicy, wf); err != nil {
			return nil, err
		}
		// Operator-bound context documents (ADR-147): resolved HERE, on the
		// launching replica, and folded into the promote chain — the
		// publisher's PromoteForHandoff then lands them in the shared blob
		// store the runner reads back.
		s.composeBoundContexts(parent, runID, &spec, wf)
		sub, err := s.publisher.SubmitLaunch(parent, runID, spec, wf, cs)
		if err != nil {
			// A publish that may have landed leaves a run behind under the id
			// minted here, which no caller holds: the error names it, so the
			// audit line, the delivery row and an operator can say which run
			// the runner may be executing.
			var persisted *RunPersistedError
			if RunMayHaveStarted(err) && !errors.As(err, &persisted) {
				return nil, &RunPersistedError{RunID: runID, Err: err}
			}
			return nil, err
		}
		// Synthesise a closed Done channel — the cloud handler is
		// fire-and-forget. UI consumers track lifecycle via the WS
		// event stream the runner pod populates.
		closed := make(chan struct{})
		close(closed)
		return &LaunchResult{RunID: runID, Done: closed, QueuePosition: sub.QueuePosition, Status: sub.Status, FailureCode: sub.FailureCode, AlreadySubmitted: sub.AlreadySubmitted}, nil
	}

	// Usage cap, local path: a cap that stops runs mid-flight but lets new
	// ones start is not a cap. Placed after the cloud hand-off because a
	// queued run is governed by the RUNNER's pre-flight instead, which
	// reads the shared ledger and parks the run with a retry rather than
	// refusing it — here the operator is present, so an immediate refusal
	// is the honest answer.
	if blocked, reason := usagePreflightFrom(s.usageCapSource); blocked {
		// …unless this workflow has a model-free path (the collect half of
		// a two-mode bot): refusing it loses what only it fetches. The
		// mid-run guard stops its claude_code calls under a HARD cap; a soft
		// cap, or a backend that reports no readings, lets it finish
		// (docs/usage-caps.md). The compile is paid ONLY on
		// the blocked path, so the common case stays free.
		if wf, _, _, err := compileForLaunch(spec.FilePath, spec.Source, spec.BundleDir, spec.BundleEntry, s.effectiveWorkDir(spec.WorkDir), spec.Trust); err != nil || wf.AlwaysReachesLLM() {
			return nil, fmt.Errorf("%w: %s", runtime.ErrUsageCapped, reason)
		}
	}

	if detachedEnabled() {
		return s.launchDetached(parent, runID, spec)
	}

	// Local pipeline-concurrency gate. Only ROOT launches (no parent)
	// count against the cap; a child belongs to a root that already holds
	// a slot, so children always start immediately. nil queue = unlimited
	// (existing behaviour). Over the limit, the launch is parked as a
	// queued doc (surfaced on the board's TODO lane) and started later by
	// the scheduler when a slot frees.
	if spec.ParentRunID == "" && s.pipelineQueue != nil {
		// A queued document is already a launch commitment. Resolve before
		// admitting it; the scheduler revalidates the source when it starts.
		wf, cs, _, err := compileForLaunch(spec.FilePath, spec.Source, spec.BundleDir, spec.BundleEntry, s.effectiveWorkDir(spec.WorkDir), spec.Trust)
		if err != nil {
			return nil, err
		}
		spec.ExecutionContext, err = s.resolveExecutionContext(parent, runID, spec, wf, cs.Hash)
		if err != nil {
			return nil, err
		}
		admitted, pos := s.pipelineQueue.admitOrEnqueue(runID, spec)
		if !admitted {
			return s.enqueuePipeline(parent, runID, spec, pos)
		}
		res, startErr := s.startInProcess(parent, runID, spec, true)
		if startErr != nil {
			// Release the reserved slot so a failed start can't wedge the queue.
			s.pipelineQueue.slotFreed(runID)
		}
		return res, startErr
	}
	return s.startInProcess(parent, runID, spec, true)
}

// inheritSourceTrust lowers a launch's trust to that of the runs it is
// launched from: its parent (parent_run_id — a REST child, a cloud shard of
// `__scan-shards`) and the run a delegation repairs. The new run works on what
// its source produced — a shard of its files, a repair of its failure on its
// repository — so it takes the lower of the two trusts (store.RunTrust.Lowest),
// read off the source's document under the launch's own identity.
//
// A source that cannot be read is refused, typed
// (store.ErrChildParentUnreadable), the rule CreateChildRun applies to a
// sub-bot's parent: an unknown provenance never resolves to trusted, and a
// launch naming a run its tenant cannot read describes nothing the product
// produces.
//
// An untrusted source hands its fork author's metering subject over with its
// trust (store.InheritTrustAndAuthor's rule, on a spec): the new run is that
// author's spend, and an untrusted run with no subject is refused on every
// gated resume. Two sources naming two different authors are refused — one
// run meters one author's bound, and picking either is a guess.
//
// It hands its runner pool over too (ADR-162 Q3): the new run executes the
// fork's code, so it runs where the fork lane put the source — the pool the
// publisher stamps on the launch (LaunchSpec.ForkLanePool). Two untrusted
// sources on two pools, or a launch already naming another pool, are refused:
// one run executes on one pool.
func (s *Service) inheritSourceTrust(ctx context.Context, spec *LaunchSpec) error {
	delegationSource := ""
	if spec.Delegation != nil {
		delegationSource = spec.Delegation.SourceRunID
	}
	inherited, pool, err := s.launchSourceFacts(ctx, spec.ParentRunID, delegationSource)
	if err != nil {
		return err
	}
	spec.Trust = spec.Trust.Lowest(inherited.Trust)
	if pool != "" {
		if spec.ForkLanePool != "" && spec.ForkLanePool != pool {
			return fmt.Errorf("runview: the launch's untrusted source runs execute on runner pool %q, and the launch already names %q — one run executes on one pool", pool, spec.ForkLanePool)
		}
		spec.ForkLanePool = pool
	}
	if inherited.ForkAuthorSubject == "" {
		return nil
	}
	if spec.ForkAuthorSubject != "" && spec.ForkAuthorSubject != inherited.ForkAuthorSubject {
		return fmt.Errorf("runview: the launch's source runs are metered on fork author %q, and the launch already names %q — one run meters one author's bound", inherited.ForkAuthorSubject, spec.ForkAuthorSubject)
	}
	spec.ForkAuthorSubject = inherited.ForkAuthorSubject
	return nil
}

// LaunchSourceAdmission is what a launch built FROM other runs inherits from
// them — its parent (parent_run_id) and the run a delegation repairs: the
// lowest of their trusts and, from an untrusted one, the fork author subject
// it meters. It is inheritSourceTrust's reading, offered to the launch
// surface so its admission gate judges the trust the run will be published
// under BEFORE Launch publishes it (CheckLaunchAdmitted holds the two to the
// same answer). The zero value — trusted, no author — when the launch names
// no source.
//
// A source that cannot be read is refused, typed
// (store.ErrChildParentUnreadable), and two untrusted sources metering two
// different authors are refused as well.
func (s *Service) LaunchSourceAdmission(ctx context.Context, parentRunID, delegationSourceRunID string) (GateAdmission, error) {
	adm, _, err := s.launchSourceFacts(ctx, parentRunID, delegationSourceRunID)
	return adm, err
}

// launchSourceFacts is LaunchSourceAdmission's reading plus the runner pool
// an untrusted source was stamped with — the facts a launch built from other
// runs inherits, read off their documents once. The pool is "" when no
// untrusted source carries one; two untrusted sources on two pools are
// refused.
func (s *Service) launchSourceFacts(ctx context.Context, parentRunID, delegationSourceRunID string) (GateAdmission, string, error) {
	var out GateAdmission
	pool := ""
	for _, src := range []struct{ role, id string }{
		{"parent_run_id", parentRunID},
		{"delegation source run", delegationSourceRunID},
	} {
		if strings.TrimSpace(src.id) == "" {
			continue
		}
		r, err := s.store.LoadRun(ctx, src.id)
		if err != nil {
			return GateAdmission{}, "", fmt.Errorf("runview: %w: the launch's %s %q: %w", store.ErrChildParentUnreadable, src.role, src.id, err)
		}
		out.Trust = out.Trust.Lowest(r.Trust)
		if r.Trust.Trusted() {
			continue
		}
		if r.RunnerPool != "" {
			if pool != "" && pool != r.RunnerPool {
				return GateAdmission{}, "", fmt.Errorf("runview: the launch's %s %q executes on runner pool %q, and its other source on %q — one run executes on one pool", src.role, src.id, r.RunnerPool, pool)
			}
			pool = r.RunnerPool
		}
		if r.ForkAuthorSubject == "" {
			continue
		}
		if out.ForkAuthorSubject != "" && out.ForkAuthorSubject != r.ForkAuthorSubject {
			return GateAdmission{}, "", fmt.Errorf("runview: the launch's %s %q is metered on fork author %q, and its other source on %q — one run meters one author's bound", src.role, src.id, r.ForkAuthorSubject, out.ForkAuthorSubject)
		}
		out.ForkAuthorSubject = r.ForkAuthorSubject
	}
	return out, pool, nil
}

// foldAndScreen folds the resolved routing policy's override cells under
// the launch's own rows, refuses the (backend, provider) pair the
// per-field composition can assemble from two entries (#2637) and the
// element dispatch refuses as a gateway crossing (gatewayCrossingFindings),
// refuses a routing field the launch's vars cannot decide on the card
// lanes' shape (#2665), and runs the permission and route crossing screen
// (screenModelOverridePermissions, ValidateModelOverridePermissions' launch
// reading) on the FOLDED list —
// one body for every launch-shaped entry (cloud, local, preview), so the
// fold-before-screen order exists in exactly one place: a cell folded in
// after the screen would reach past a guard the launcher's own override
// cannot, and an entry that skipped the fold would show the operator a
// preview of a launch shape that is not the launch's.
//
// The launch's own rows are judged by the selector grammar first
// (llmroute.ValidateLaunchRow): a row with a bot dimension, or pinning a
// field its class does not carry, refuses the launch rather than folding
// into a pin nothing honours. The rows the fold read stay on the spec as
// LaunchModelOverrides — the raw rows a launch stamps on its document for
// the subbot children of its tree.
//
// runBackend is the launch's run-level backend when this process
// dispatches the run under it (startInProcess: BuildExecutor hands it to
// model.WithDefaultBackend, which replaces the workflow's
// `default_backend:`), "" on a lane whose runner reads the .bot's default
// (the cloud runner never reads LaunchSpec.Backend): the screens judge the
// workflow as that dispatch reads it (withRunDefaultBackend).
//
// The warnings are the gateway crossings a slot dial decides at the
// runner, the route crossings read on a node backend dial's default, then
// the policy cells written for the launch's bot by name that
// reach nothing in it (ADR-132 §2's zero-match warning): the launch paths
// log each once per process (logZeroMatchOnce), the preview shows them
// every time. A launch of its own rows adds the rows that reach nothing
// (foldAndScreenLaunch); a subbot child folds its root's rows through this
// body alone.
func foldAndScreen(wf *ir.Workflow, spec *LaunchSpec, runBackend string) ([]string, error) {
	wf = withRunDefaultBackend(wf, runBackend)
	for _, r := range spec.ModelOverrides {
		if err := llmroute.ValidateLaunchRow(r.Selector, r.Backend, r.Provider, r.Effort); err != nil {
			return nil, fmt.Errorf("runview: model_overrides: %w", err)
		}
	}
	bot := launchBotIdentity(spec)
	spec.LaunchModelOverrides = slices.Clone(spec.ModelOverrides)
	sourced := foldSourcedOverrides(spec.ModelOverrides, spec.LLMRoutePolicy, bot)
	spec.ModelOverrides = plainModelOverrideEntries(sourced)
	// A finding a slot dial decides at the runner warns; the first decided
	// one refuses.
	var warnings []string
	for _, f := range composedPairFindings(wf, sourced, runBackend, bot, spec.LLMRoutePolicy) {
		if f.undecided {
			warnings = append(warnings, "the launch's override cells "+f.sentence())
			continue
		}
		return nil, fmt.Errorf("runview: model overrides for %s: %w", f.subject(), f.err)
	}
	if spec.RefuseUndecidedRoutingFields {
		if err := refuseUndecidedRoutingFields(wf, spec); err != nil {
			return nil, err
		}
	}
	screenWarnings, err := screenModelOverridePermissions(wf, toModelOverrides(spec.ModelOverrides), spec.Permission)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, screenWarnings...)
	warnings = append(warnings, codemodeLaunchWarnings(wf, spec.Codemode, spec.CodemodeBounds)...)
	return append(warnings, zeroMatchWarnings(wf, spec.LLMRoutePolicy, bot)...), nil
}

// codemodeLaunchWarnings is the launch-time half of the two compile
// diagnostics the authored surface already carries: C348 (bounds beside an
// off) and C347 (bounds above the ceiling). The launch rung can produce both
// shapes, the launch is where the operator is looking, and both warn rather
// than refuse — philosophy 1 — because the runtime still enforces the truth:
// an off installs no tool, and Clamp serves the ceiling with an OnClamp
// report.
// firstNonEmpty is the resume's re-state-over-replay rule for the codemode
// MODE: what the caller expressed, else what the doc carries.
func firstNonEmpty(restated, replayed string) string {
	if restated != "" {
		return restated
	}
	return replayed
}

func codemodeLaunchWarnings(wf *ir.Workflow, codemode string, bounds *ir.CodemodeBounds) []string {
	var out []string
	// The EFFECTIVE mode decides both warnings, resolved through the same
	// resolver the dispatch reads so the spellings cannot drift ("OFF",
	// " off " warn exactly like "off"): the launch's choice where it made
	// one, else the authored ladder over the whole workflow. Bounds are
	// inert when no program can ever run — whether the off came from the
	// launch or from the author — and a ceiling warning about bounds no
	// child will ever carry is noise, so it stays behind the same gate.
	effectiveOn := false
	switch norm := ir.ResolveCodemode(codemode, "", ""); norm.Source {
	case ir.CodemodeFromRun:
		effectiveOn = norm.On
	default:
		effectiveOn = ir.CodemodeOnSomewhere(wf)
	}
	if ir.CodemodeBoundsSet(bounds) && !effectiveOn {
		out = append(out, "codemode: the launch set bounds but no program runs — the mode is off (launch or authored), so the bounds are inert (C348 is the compile-time twin)")
	}
	if over := ir.CodemodeBoundsAboveCeiling(bounds); len(over) > 0 && effectiveOn {
		out = append(out, fmt.Sprintf("codemode: the launch's bounds exceed the platform ceiling (%s) — where a program runs, it runs at the ceiling and the clamp report says so (C347 is the compile-time twin)", strings.Join(over, "; ")))
	}
	return out
}

// foldAndScreenLaunch is foldAndScreen for a launch of its own rows — the
// cloud and in-process launches and the preview — warning, after its
// warnings, on each row that reaches nothing in wf
// (unreachedLaunchRowWarnings). A subbot child folds its root's rows
// through foldAndScreen alone: a root row names the root's sites as well as
// a child's, so one that pins nothing in a child is no typo.
func foldAndScreenLaunch(wf *ir.Workflow, spec *LaunchSpec, runBackend string) ([]string, error) {
	rows := slices.Clone(spec.ModelOverrides)
	warnings, err := foldAndScreen(wf, spec, runBackend)
	if err != nil {
		return nil, err
	}
	return append(warnings, unreachedLaunchRowWarnings(wf, rows, launchBotIdentity(spec))...), nil
}

// startInProcess compiles + builds + spawns a run in this process. It is
// the shared body of an immediate Launch and the scheduler's start of a
// previously-queued root. precreate controls doc creation: true mints a
// fresh running doc (the normal launch path); false starts against an
// existing queued doc (the engine's runResolveDoc transitions it
// queued→running), used when the concurrency gate deferred the launch.
func (s *Service) startInProcess(parent context.Context, runID string, spec LaunchSpec, precreate bool) (result *LaunchResult, returnErr error) {
	// The in-process engine roots at the effective workdir (the launch's
	// override, else the service root) — the same directory the plugin
	// `{{workspace}}` placeholders resolve against at compile time,
	// which is why it is resolved BEFORE the compile (#1800).
	workDir := s.effectiveWorkDir(spec.WorkDir)
	wf, cs, launchBundle, err := compileForLaunch(spec.FilePath, spec.Source, spec.BundleDir, spec.BundleEntry, workDir, spec.Trust)
	if err != nil {
		return nil, err
	}
	hash := cs.Hash
	// Operator-bound context documents (ADR-147): resolved on this process
	// and folded into the promote chain, so the engine's
	// runPromoteAttachments delivers them between the bundle's defaults
	// (author) and the launch's uploads — the D4 precedence.
	s.composeBoundContexts(parent, runID, &spec, wf)
	if err := validateRoutingPolicyForLaunch(spec.RoutingPolicy, wf); err != nil {
		return nil, err
	}

	// Apply budget overrides AFTER compile but BEFORE BuildExecutor — the
	// executor snapshots Budget at construction, so a later mutation would
	// be invisible to the model/cost layer. Same ordering contract as the
	// CLI path (pkg/cli/run.go).
	if spec.Budget != nil {
		ir.ApplyBudgetOverrides(wf, *spec.Budget)
	}
	rawBudget := RunBudgetOverrides(spec.Budget)

	// Local launch and resume both replay the same persisted override.
	//
	// The fold runs here too, for the same reason as the cloud path, through
	// the SAME shared body (foldAndScreen): the permission screen below
	// must see the policy's cells, and the folded list is what
	// BuildExecutor executes with and the run doc stamps.
	foldWarnings, err := foldAndScreenLaunch(wf, &spec, spec.Backend)
	if err != nil {
		return nil, err
	}
	logZeroMatchOnce(s.logger, foldWarnings)

	ctxContract, contextErr := s.resolveExecutionContext(parent, runID, spec, wf, hash)
	if contextErr != nil {
		return nil, contextErr
	}
	// Fold the bundle's file-based presets (presets/<name>.md) into wf so a
	// studio `--preset <name>` selection resolves a file-based sous-bot — not
	// just an in-source presets: entry — and its var overrides apply below.
	// The engine re-applies this as a backstop and also pushes the prompt
	// bias + skill hints into every model task it builds ("## Focus"). The
	// bundle is the one the compile used — one open, one truth.
	if launchBundle != nil {
		runtime.MergeBundlePresets(wf, launchBundle, spec.Preset, s.runLoggerFor(runID))
	}

	inputs := make(map[string]any, len(spec.Vars))
	if spec.Preset != "" {
		preset, ok := wf.Presets[spec.Preset]
		if !ok {
			available := make([]string, 0, len(wf.Presets))
			for name := range wf.Presets {
				available = append(available, name)
			}
			sort.Strings(available)
			if len(available) == 0 {
				return nil, fmt.Errorf("preset %q: workflow has no presets declared", spec.Preset)
			}
			return nil, fmt.Errorf("preset %q: unknown preset (available: %s)", spec.Preset, strings.Join(available, ", "))
		}
		for k, v := range preset.Values {
			inputs[k] = v
		}
	}
	for k, v := range spec.Vars {
		inputs[k] = v
	}
	// An input that names no var of the workflow is refused, not dropped:
	// the run would execute on defaults while the operator believes it was
	// parameterised (#1757) — the verdict, the report and the journal would
	// all be about a configuration that was never applied. Naming the key
	// and the declared set. Spec.AllowUnknownInputs is the operator's
	// explicit opt-out (CLI --allow-unknown-inputs, the dispatcher's
	// warn-and-proceed contract): the keys ride, said at warn — forwarding
	// an undeclared payload key to a subbot through {{input.*}} is their
	// legitimate use (C149), a typo'd key is the default's refusal. The
	// runner re-applies the same check on the queued path, so a cloud run
	// cannot skip it by having been admitted here.
	//
	// The engine-injected names are NOT unknowns (#2416): an env-shaped
	// bot-var name (a provision's stamped ITERION_VIBE_* dials) is answered
	// by the engine's expansion through the bot-vars ladder, so refusing it
	// refused every API launch of a provisioned bot. The classification is
	// platformcfg's, shared by every door so the check cannot drift.
	if unknown := ir.UnknownInputNames(wf, spec.Vars); len(unknown) > 0 {
		if _, refused := platformcfg.SplitEngineInjectedInputs(unknown); len(refused) > 0 {
			if !spec.AllowUnknownInputs {
				return nil, fmt.Errorf("launch input %s names no var of the workflow (declared: %s)",
					strings.Join(refused, ", "), strings.Join(ir.DeclaredVarNames(wf), ", "))
			}
			s.logger.Warn("launch input %s name(s) no var of the workflow — riding the launch on the operator's opt-out (declared: %s)",
				strings.Join(refused, ", "), strings.Join(ir.DeclaredVarNames(wf), ", "))
		}
	}

	// Resolve the credential-derived topology vars (review_mode,
	// plan_review, llm_families; no-op unless the workflow declares the
	// matching var). Mirrors the CLI so studio/API/dispatcher launches
	// resolve the same way. The spec override (studio toggle) wins over a
	// --var review_mode; both win over auto.
	if inj := reviewtopology.InjectAll(wf, inputs, reviewtopology.InventoryFromReport(detect.Detect(parent)), spec.ReviewMode); inj.Summary() != "" {
		s.logger.Info("%s", inj.Summary())
	}

	// The tenant's providers lock holds on this lane too (#2665 item 7):
	// the publisher's gate, read before it seals, is read here before the
	// executor is built — on the inputs the run stores, after the preset
	// merge and the topology injection, so the launch walks exactly the
	// vars the resume gate later reads back and a run the launch admits is
	// never refused at the resume of its unchanged document. A value the
	// launch did not set — a preset's, written by the bot author, or one the
	// engine injected — narrows as trusted; a key the launch also sets keeps
	// the launch's own trust.
	gateTrusted := append([]string(nil), spec.TrustedVarNames...)
	for k := range inputs {
		if _, launched := spec.Vars[k]; !launched {
			gateTrusted = append(gateTrusted, k)
		}
	}
	if err := refuseOutsideAllowlistOn(wf, &spec, inputs, gateTrusted); err != nil {
		return nil, err
	}

	// The var constraints, on the values the engine will start with, before
	// the run is spawned: refused on the request, as the cloud publisher
	// refuses them, rather than by the engine a moment after the launch was
	// accepted. The engine judges them again.
	if err := GateLaunchVars(wf, inputs); err != nil {
		return nil, err
	}

	var preparation store.RunInvocationPreparation = store.ExistingRunInvocation{ID: runID}
	if precreate {
		preparation = store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: runID, WorkflowName: wf.Name, ParentRunID: spec.ParentRunID, Inputs: inputs, BotID: ResolveBotID(spec.BotID, BundleNameForPath(spec.FilePath), spec.FilePath)}}
	}
	invocation, err := store.PrepareRunInvocation(parent, s.store, preparation)
	if err != nil {
		if invocation.Context != nil {
			err = runtime.AbortPreparedRun(invocation.Context, s.store, invocation, err)
		}
		if invocation.OwnedBirth && !store.IsValueFormatRefusal(err) {
			return nil, &RunPersistedError{RunID: runID, Err: err}
		}
		return nil, err
	}
	parent = invocation.Context
	defer func() {
		if returnErr == nil {
			return
		}
		var persisted *RunPersistedError
		if runtime.PreparedCancellation(parent, returnErr) {
			// A cancelled launch retires its birth against the original.
			returnErr = runtime.AbortPreparedRun(parent, s.store, invocation, returnErr)
		} else if invocation.OwnedBirth && !store.IsValueFormatRefusal(returnErr) && !errors.As(returnErr, &persisted) {
			// Any other failure before the engine starts ends the run this
			// launch made as never having left its launch path, written under
			// the birth's binding: a submission key's next attempt then reads
			// it spent, never handed on. spawnRun ends the run of each failure
			// it reports as a RunPersistedError.
			returnErr = s.endCreatedRun(context.WithoutCancel(parent), runID, returnErr)
			return
		}
		if returnErr != nil && invocation.OwnedBirth && !store.IsValueFormatRefusal(returnErr) && !errors.As(returnErr, &persisted) {
			returnErr = &RunPersistedError{RunID: runID, Err: returnErr}
		}
	}()

	runLog, runLogger := s.prepareRunLog(parent, runID)
	// The bail stays the launcher's until spawnRun hands the run to its
	// goroutine: an error before that releases it and classifies the run.
	logOwner := s.ownRunLog(parent, runID, runLog, logMemoryOnly)
	defer logOwner.Abandon()

	// The connector catalog an `action:` node resolves through, on the same
	// terms as the CLI: without it the same `.bot` runs from `iterion run` and
	// fails here at its first action node.
	//
	// The launch's own trust decides what those nodes may do: the refusal
	// above keeps an untrusted launch off this path entirely while nothing
	// persists the marker, and the resolver refuses a mutating action for one
	// that ever reaches it (#1802).
	connectors, connectorClient, err := s.localConnectors(wf, spec.WorkDir, connection.TrustOfRun(spec.Trust))
	if err != nil {
		// logOwner.Abandon (deferred) returns the bail and classifies the run.
		return nil, err
	}

	// LaunchSpec.ExtraObservers (ADR-046) reach the run through TWO
	// disjoint seams — WITHOUT wrapping the store (a wrapper would shadow
	// the concrete FilesystemRunStore's optional capabilities against the
	// PlanWriter / RunFilesStore / … type-probes the executor + sandbox
	// run). Backend-hook events (the high-frequency tool stream) fire the
	// observers via ExecutorSpec.EventObservers; engine events fire them
	// via runtime.WithEventObserver (wired in engineOptions from
	// launchExtras.observers). The raw store keeps every capability.
	executor, err := BuildExecutor(ExecutorSpec{
		Ctx:            context.WithoutCancel(parent),
		Workflow:       wf,
		Vars:           spec.Vars,
		Store:          s.store,
		EventObservers: spec.ExtraObservers,
		EventBroker:    s.broker,
		RunID:          runID,
		Logger:         runLogger,
		StoreDir:       s.storeDir,
		WorkDir:        workDir,
		Inbox:          s.inboxBinder(),
		AsyncAsk:       s.asyncAskBinder(),
		Backend:        spec.Backend,
		// The engine of a LAUNCH receives this default and no
		// CLI-strength override (ex.sandboxOverride is set on the resume
		// path only), so these are its exact tiers.
		SandboxDefault:    s.sandboxDefault,
		SandboxTiersKnown: true,
		// The tier the launch resolver served (#1959): the MCP start
		// prediction and the fallback screen must judge the floored
		// workflow, or a team bot's `sandbox: none` would start its
		// MCP servers beside the launcher for a run that sandboxes.
		BotSourceTier:  spec.BotSourceTier,
		ModelOverrides: toModelOverrides(spec.ModelOverrides),
		// The fold above kept the launch's own rows apart (foldAndScreen).
		LaunchModelOverrides: knownLaunchOverrides(toModelOverrides(spec.LaunchModelOverrides)),
		RunFallback:          toRunFallback(spec.Fallback),
		LLMProviders:         spec.LLMRoutePolicy.ProviderAllowlist(),
		// Resolved, not taken raw: spec.BotID is empty whenever the caller
		// launched by path (the studio's own file picker), and the executor
		// would then fall back to the workflow name — while a RESUME of that
		// same run derives the id from the path and lands on a different
		// memory space. Same rule on both sides, so the two cannot diverge.
		BotID:           ResolveBotID(spec.BotID, BundleNameForPath(spec.FilePath), spec.FilePath),
		BoardRegister:   s.boardRegister,
		BoardRevoke:     s.boardRevoke,
		Compress:        spec.Compress,
		AutoMemory:      spec.AutoMemory,
		AmbientContext:  spec.AmbientContext,
		Codemode:        spec.Codemode,
		CodemodeBounds:  spec.CodemodeBounds,
		Permission:      spec.Permission,
		LocalSecrets:    s.localSecrets,
		LocalSealer:     s.localSealer,
		Connectors:      connectors,
		ConnectorClient: connectorClient,
		UsageCapSource:  s.usageCapSource,
	})
	if err != nil {
		return nil, err
	}
	executor.SetRunExtraEnv(s.runEnv)

	runName := store.GenerateRunName(spec.FilePath + ":" + runID)
	fin := finalizationOpts{
		mergeInto:     spec.MergeInto,
		branchName:    spec.BranchName,
		mergeStrategy: spec.MergeStrategy,
		autoMerge:     spec.AutoMerge,
	}
	cb := callbackOpts{
		url:        spec.CallbackURL,
		token:      spec.CallbackToken,
		answerNode: spec.CallbackAnswerNode,
	}

	return s.spawnRun(parent, runID, wf, hash, spec.FilePath, runName, launchBundle, fin, cb, executor, runLogger, runLog, logOwner, spec.Timeout, false,
		spec.AttachmentPromote, spec.Preset, RunModelOverrides(spec.ModelOverrides),
		spec.ParentRunID,
		invocation.OwnedBirth,
		launchExtras{workDir: workDir, dailyCap: spec.DailyCap, source: spec.SourceRef, routingPolicy: spec.RoutingPolicy, routePolicy: spec.LLMRoutePolicy, launchRows: RunModelOverrides(spec.LaunchModelOverrides), poolAttachment: spec.PoolAttachment, onOutcome: spec.OnOutcome, observers: spec.ExtraObservers, loopBudgetGuard: spec.LoopBudgetGuard, supervisors: spec.Supervisors, budgetAsk: spec.Budget, executionContext: ctxContract, permission: spec.Permission, codemode: spec.Codemode, codemodeBounds: spec.CodemodeBounds, worktreeBaseCommit: spec.WorktreeBaseCommit, botOrigin: spec.BotOrigin, delegation: spec.Delegation, budgetOverrides: rawBudget, compiled: cs, botSourceTier: spec.BotSourceTier},
		s.store,
		func(ctx, _ context.Context, eng *runtime.Engine) error {
			return eng.RunPrepared(ctx, runID, inputs, invocation)
		})
}

// resumeSourceRefusal is what the source check refuses without --force, nil
// when the source is unchanged: a shared dependency whose identity changed,
// else a workflow digest that changed. The bare digest of a run launched
// before the promotion is accepted (legacy) only while the dependency's
// identity matches, as the engine accepts it under its claim.
func resumeSourceRefusal(r *store.Run, hash string, b *bundle.Bundle, identityErr error) (refusal error, legacy bool) {
	if identityErr != nil {
		return identityErr, false
	}
	err := runtime.ValidateResumeWorkflowHash(r.ID, r.WorkflowHash, hash, false)
	if err == nil {
		return nil, false
	}
	if b != nil && runtime.LegacyBareDigestMatches(r, b.IterPath) {
		return nil, true
	}
	return err, false
}

// alsoNamingSourceChange is a scratch or lineage refusal that also names
// the source check's refusal when there is one, as the engine's does: the
// operator sees every consent the resume needs before giving any.
func alsoNamingSourceChange(refusal, sourceRefusal error, forced bool) error {
	if sourceRefusal == nil {
		return refusal
	}
	if forced {
		return runtime.WithSourceChangeForced(refusal)
	}
	return runtime.WithSourceChange(refusal)
}

// PreflightResume runs the checks Resume performs before it takes any
// action, WITHOUT starting anything: the run must exist, be in a
// resumable status, and (unless spec.Force) keep its scratch and its
// lineage and still hash-match the workflow source.
//
// It exists for callers that must not perform an irreversible side
// effect on a resume that is going to be rejected anyway. The HTTP layer
// promotes an operator's staged uploads into run attachments before
// calling Resume, and promotion CONSUMES the staging — so a resume that
// then fails on a changed workflow hash would leave the studio's
// "Resume with updated workflow (force)" retry re-sending upload ids
// that no longer exist, making the documented recovery impossible.
//
// Resume repeats every check after acquiring the run, so this is a
// courtesy gate, not a guarantee: it narrows the window, it does not
// remove it.
func (s *Service) PreflightResume(parent context.Context, spec ResumeSpec) error {
	if spec.RunID == "" {
		return errors.New("runview: run_id is required")
	}
	// A source with no path resumes, as it launches (#3924): a cloud launch
	// may send its source alone.
	if spec.FilePath == "" && spec.Source == "" {
		return errors.New("runview: file_path or source is required")
	}
	parent, r, err := store.LoadRunWithValueFormat(parent, s.store, spec.RunID)
	if err != nil {
		return err
	}
	// Resume's own choke point, answered here too: the preflight exists so
	// a resume Resume would refuse never consumes what the caller staged.
	if err := CheckResumeAdmitted(r, spec.Admitted); err != nil {
		return err
	}
	if err := runtime.CheckApprovalReplay(r); err != nil && !spec.Force {
		return err
	}
	if err := validateResumable(r, spec.Answers, spec.Automatic); err != nil {
		return err
	}
	identityErr, err := resolveSharedResumeSpec(r, &spec)
	if err != nil {
		return err
	}
	spec.BundleDir = resumeBundleDir(r, spec)
	wf, pfSources, pfBundle, err := compileForLaunch(spec.FilePath, spec.Source, spec.BundleDir, spec.BundleEntry, s.effectiveWorkDir(r.WorkDir), r.Trust)
	if err != nil {
		return err
	}
	// A scratch or a lineage that does not travel is refused before the
	// source check — the workflow's digest and a shared dependency's
	// identity alike — as the engine does: a force offered for an edited
	// source would otherwise waive a loss the operator was never shown.
	hash := pfSources.Hash
	sourceErr, legacy := resumeSourceRefusal(r, hash, pfBundle, identityErr)
	if err := runtime.ValidateResumeScratch(parent, s.store, r, wf, spec.AcceptScratchLoss); err != nil {
		return alsoNamingSourceChange(err, sourceErr, spec.Force)
	}
	if err := runtime.ValidateResumeLineage(parent, s.store, r, spec.Force, spec.AcceptScratchLoss); err != nil {
		return alsoNamingSourceChange(err, sourceErr, spec.Force)
	}
	if sourceErr != nil && !spec.Force {
		return s.scratchBeforeForce(parent, r, wf, spec, runtime.WithSourceChange, sourceErr)
	}
	// The providers lock, restated before anything consumes the staged
	// uploads: on a publisher it anticipates SubmitResume's own walk (same
	// frozen list, same dispatch view).
	if err := refuseResumeOutsideAllowlist(wf, r); err != nil {
		return err
	}
	_, err = runtime.ValidateResumeArtifactsPreflight(parent, s.store, r, wf, hash, spec.Force || legacy)
	if errors.Is(err, runtime.ErrArtifactContractIncompatible) && !spec.Force {
		return s.scratchBeforeForce(parent, r, wf, spec, runtime.WithArtifactContractChange, err)
	}
	return err
}

// scratchBeforeForce is a refusal --force accepts — a changed source, an
// artifact contract — shown after any loss of the scratch, which --force
// does not accept: judged even while the latest execution may still be
// banking, so the operator sees every consent the resume needs at once.
func (s *Service) scratchBeforeForce(ctx context.Context, r *store.Run, wf *ir.Workflow, spec ResumeSpec, naming func(error) error, forceable error) error {
	if err := runtime.ResumeScratchRefusal(ctx, s.store, r, wf, spec.AcceptScratchLoss); err != nil {
		return naming(err)
	}
	return forceable
}

// Resume re-enters a human-paused, operator-paused, failed_resumable,
// or cancelled run with optional answers. The .bot source must be
// supplied (and must hash-match the original unless spec.Force).
func (s *Service) Resume(parent context.Context, spec ResumeSpec) (*LaunchResult, error) {
	if s.draining.Load() {
		return nil, runtime.ErrServerDraining
	}
	if spec.RunID == "" {
		return nil, errors.New("runview: run_id is required")
	}
	if spec.ExpectedStatus == store.RunStatusCancelled {
		return nil, fmt.Errorf("runview: durable resume refuses cancelled run %q", spec.RunID)
	}
	// A frozen re-admission carries its program, not a path to compile, and
	// a source with no path resumes as it launches (#3924).
	if spec.FilePath == "" && spec.Source == "" && spec.Frozen == nil {
		return nil, errors.New("runview: file_path or source is required")
	}
	if spec.Frozen != nil {
		if s.publisher == nil {
			return nil, fmt.Errorf("runview: resume %s: %w", spec.RunID, ErrFrozenResumeNotCloud)
		}
		if spec.Force {
			return nil, fmt.Errorf("runview: resume %s: a frozen-program re-admission is never forced", spec.RunID)
		}
	}
	if err := supervise.ValidateSupervisorsMode(spec.Supervisors); err != nil {
		return nil, fmt.Errorf("supervisors: %w", err)
	}
	if err := ambient.Validate(spec.AmbientContext); err != nil {
		return nil, fmt.Errorf("ambient_context: %w", err)
	}
	// The launch's pre-flight, restated: a typo on resume would read as
	// "inherit" in-process while the CLI refuses it at parse time.
	if !ir.ValidCodemode(spec.Codemode) {
		return nil, fmt.Errorf("codemode: %q is not a codemode value (on|off, empty inherits the DSL)", spec.Codemode)
	}
	if field := ir.CodemodeBoundsNegativeField(spec.CodemodeBounds); field != "" {
		return nil, fmt.Errorf("codemode_bounds.%s: bound must be non-negative", field)
	}
	// E3 (part of #652 review round 1): validate the resume budget
	// ask synchronously — a malformed max_duration ("4 hours") would
	// otherwise ride RunMessage.Budget through the cloud queue, fail
	// the runner's applyBudgetOverrides on EVERY redelivery, and burn
	// the delivery budget into a DLQ park. Same pre-flight as Launch.
	if spec.Budget != nil {
		if err := spec.Budget.Validate(); err != nil {
			return nil, fmt.Errorf("budget: %w", err)
		}
	}

	// Wait out a previous runner that is still tearing down, BEFORE anything
	// takes a resource it holds. This is the top of the resume path on purpose:
	// the store flock (taken inside spawnRun) is what a resume in the hand-off
	// window actually collides with — it is released two deferred statements
	// before the manager handle — so a wait placed at Register would only cover
	// the sliver between them and the operator would still see a failure, just
	// with a different message. No-op unless the previous runner has announced
	// it is leaving (see Manager.AwaitHandoff).
	s.manager.AwaitHandoff(parent, spec.RunID)

	// Propagate parent so the mongo backend's tenant filter applies:
	// a cross-tenant Resume must resolve to not-found, not panic on a
	// missing tenant_id in ctx (which Background carries).
	parent, r, err := store.LoadRunWithValueFormat(parent, s.store, spec.RunID)
	if err != nil {
		return nil, err
	}
	// A checked resume re-enters the run its surface admitted or nothing:
	// compared before the admission and the reconcile below, which would
	// otherwise judge and move a successor recreated under the ID.
	if err := spec.ExpectOrigin.Verify(r); err != nil {
		return nil, err
	}
	// The one choke point every resume surface crosses, judged on the
	// document this resume re-enters before anything is reconciled, compiled,
	// spawned or published: an untrusted run resumes only on an admission
	// that metered its own bound. The cloud publisher repeats the comparison
	// against the document it republishes from.
	if err := CheckResumeAdmitted(r, spec.Admitted); err != nil {
		return nil, err
	}
	if r.Status == store.RunStatusRunning {
		// Targeted reconcile: turn an orphan running run (server
		// restart, abrupt goroutine exit) into a resumable status
		// before validating, so the user doesn't have to wait for
		// the next NewService call to clean it up.
		reconciled, didReconcile, rcErr := s.reconcileRun(parent, spec.RunID)
		if rcErr != nil {
			return nil, rcErr
		}
		if didReconcile {
			if _, err := store.BindRunValueFormat(parent, reconciled); err != nil {
				return nil, err
			}
			r = reconciled
		}
	}
	if spec.ExpectedStatus != "" && r.Status != spec.ExpectedStatus {
		return nil, fmt.Errorf("runview: run %q status changed: got %s, expected %s", r.ID, r.Status, spec.ExpectedStatus)
	}
	if err := runtime.CheckApprovalReplay(r); err != nil && !spec.Force {
		return nil, err
	}
	if err := validateResumable(r, spec.Answers, spec.Automatic); err != nil {
		return nil, err
	}
	// A frozen re-admission resumes the program its record names, bound to
	// THIS document: an operator's resume or a re-admission since moved its
	// attempt, and the record no longer speaks for the run.
	if spec.Frozen != nil {
		if err := spec.Frozen.Bind(r); err != nil {
			return nil, err
		}
	}

	// A bare spec (answer-human HTTP/WS, the async auto-resume) carries no
	// source: re-derive it from the persisted run so a stored-bot run
	// resumes on ITS bundle, not the pod's baked twin. Callers that already
	// resolved (the resume handler, the retry sweeper) are left untouched.
	// A frozen re-admission resolves no source: its program travels with it.
	var identityErr error
	if spec.Frozen == nil {
		if s.resumeFiller != nil && spec.Source == "" && spec.BundleDir == "" && spec.BotBundle == nil {
			cleanup, ferr := s.resumeFiller(parent, r, &spec)
			if ferr != nil {
				return nil, fmt.Errorf("runview: resolve resume source: %w", ferr)
			}
			if cleanup != nil {
				defer cleanup()
			}
		}
		identityErr, err = resolveSharedResumeSpec(r, &spec)
		if err != nil {
			return nil, err
		}
	}
	if s.resumePolicyFiller != nil {
		if err := s.resumePolicyFiller(parent, r, &spec); err != nil {
			return nil, fmt.Errorf("runview: resolve resume policy: %w", err)
		}
	}

	// Compile and compare synchronously before handing the resume to any
	// asynchronous execution mode. Without this preflight, in-process runs
	// returned from spawnRun before Engine.Resume checked the hash, while
	// detached/cloud runners only discovered the mismatch after this service
	// had already reported success (202) to the HTTP caller — the studio then
	// treats the human answer as accepted and hides the form even though the
	// run is still paused. A synchronous error lets the existing UI preserve
	// the answer and offer its explicit force-resume retry.
	//
	// Engine.Resume repeats the same check after acquiring the run lock, so a
	// source/status change between this point and execution still fails closed.
	var wf *ir.Workflow
	var cs *CompiledSource
	var resumeBundle *bundle.Bundle
	if spec.Frozen != nil {
		// The parked program, decoded as the runner decodes it, its identity
		// the envelope's — equal to the run's by the binding above, so no
		// source check follows.
		wf, err = DecodeTransportWorkflow(spec.Frozen.Envelope.IR)
		if err != nil {
			return nil, fmt.Errorf("runview: resume %s: decode its frozen program: %w", spec.RunID, err)
		}
		cs = &CompiledSource{Hash: spec.Frozen.Envelope.WorkflowHash}
	} else {
		spec.BundleDir = resumeBundleDir(r, spec)
		wf, cs, resumeBundle, err = compileForLaunch(spec.FilePath, spec.Source, spec.BundleDir, spec.BundleEntry, s.effectiveWorkDir(r.WorkDir), r.Trust)
		if err != nil {
			// Typed here, not inside the compile: its path shortening
			// rebuilds the error from its text.
			err = currentProgramUnloadable{err}
		}
	}
	if err == nil {
		// The launch's codemode warnings, restated — judged on the EFFECTIVE
		// values (the re-state coalesced over the doc's replay, exactly what
		// the executor will carry): bounds beside an off warn inert,
		// above-ceiling bounds warn the ceiling, silence otherwise.
		for _, w := range codemodeLaunchWarnings(wf, firstNonEmpty(spec.Codemode, r.CodemodeOverride), ir.ReplayCodemodeBounds(spec.CodemodeBounds, r.CodemodeBoundsOverride)) {
			s.logger.Warn("runview: resume %s: %s", spec.RunID, w)
		}
	}
	if err != nil {
		return nil, err
	}
	// A scratch or a lineage that does not travel is refused here, before
	// anything moves the run and before the source check — the workflow's
	// digest and a shared dependency's identity alike: a force offered for
	// an edited source would otherwise waive a loss the operator was never
	// shown. The engine repeats both under its own boundary. A run launched
	// before its bundle's prompts entered the digest recorded the bare
	// main.bot's: accepted here and by the engine under its claim (which
	// never rewrites the run — a whole-document save outside the claim
	// would race every other writer).
	hash := cs.Hash
	var sourceErr error
	var legacy bool
	if spec.Frozen == nil {
		sourceErr, legacy = resumeSourceRefusal(r, hash, resumeBundle, identityErr)
	}
	if err := runtime.ValidateResumeScratch(parent, s.store, r, wf, spec.AcceptScratchLoss); err != nil {
		return nil, alsoNamingSourceChange(err, sourceErr, spec.Force)
	}
	if err := runtime.ValidateResumeLineage(parent, s.store, r, spec.Force, spec.AcceptScratchLoss); err != nil {
		return nil, alsoNamingSourceChange(err, sourceErr, spec.Force)
	}
	if sourceErr != nil && !spec.Force {
		return nil, s.scratchBeforeForce(parent, r, wf, spec, runtime.WithSourceChange, sourceErr)
	}
	// The tenant's providers lock holds on the local lanes' resume too: the
	// cloud resume runs the same walk in SubmitResume before it republishes,
	// so a deployment that publishes holds none here. Read before anything
	// moves the run — before the budget writes, resumeDetached (no
	// subprocess is spawned past this line) and spawnRun — on the run's own
	// frozen policy, so a source edited between park and resume cannot add a
	// shape the launch's gate never walked.
	if s.publisher == nil {
		if err := refuseResumeOutsideAllowlist(wf, r); err != nil {
			return nil, err
		}
	}
	inProcessResume := s.publisher == nil && !detachedEnabled()
	validateArtifacts := runtime.ValidateResumeArtifactsPreflight
	if inProcessResume {
		// This exact workflow is handed to an engine in this process. Emit any
		// report-mode violation here, then let that engine reuse the verdict and
		// the immutable bodies loaded by the exact-availability guard.
		// Queued/detached engines repeat the emitting pass at their own boundary.
		validateArtifacts = runtime.ValidateResumeArtifacts
	}
	// A legacy digest waives the revision the run's artifacts were published
	// under, exactly as --force would: nothing else changed. A checked
	// resume's pass reads and reports on the run it verified: bound to its
	// origin, a successor recreated under the ID since refuses its reads and
	// the violation event it reports.
	artifactCtx, err := spec.ExpectOrigin.Bind(parent, s.store)
	if err != nil {
		return nil, err
	}
	artifactPreflight, err := validateArtifacts(artifactCtx, s.store, r, wf, hash, spec.Force || legacy)
	if errors.Is(err, runtime.ErrArtifactContractIncompatible) && !spec.Force {
		return nil, s.scratchBeforeForce(parent, r, wf, spec, runtime.WithArtifactContractChange, err)
	}
	if err != nil {
		return nil, err
	}
	if !inProcessResume {
		artifactPreflight = nil
	}

	rawBudget := runtime.MergeResumeBudgetAsk(spec.Budget, r.BudgetOverrides)
	// The budget a resume executes against composes, per field, the ask
	// persisted at launch (the doc's replay source) and THIS resume's
	// ask — non-zero wins, zero inherits — applied to wf BEFORE the
	// branch fork so every downstream path (cloud publish, detached,
	// in-process) sees the same caps. The executor snapshots Budget at
	// construction time, so this must happen before BuildExecutor below.
	// Same merge the cloud wire performs (resolveResumeBudgetAsk).
	if fromDoc := runtime.BudgetOverridesFromRun(r.BudgetOverrides); fromDoc != nil {
		ir.ApplyBudgetOverrides(wf, *fromDoc)
	}
	raised := spec.Budget != nil && !spec.Budget.IsZero()
	if raised {
		ir.ApplyBudgetOverrides(wf, *spec.Budget)
	}

	// Cloud-mode resume: republish the RunMessage with ResumeSpec
	// set so the runner pool re-enters the engine via Engine.Resume.
	// Plan §F (T-33). CAS protection on the Mongo checkpoint lives
	// in MongoRunStore.SaveCheckpoint (CASVersion increment). The doc's
	// effective-caps snapshot is the publisher's to stamp, from the
	// merged ask, after its own status CAS — not this layer's: the wire
	// carries the merge, and the doc copy loaded above is stale by then.
	if s.publisher != nil {
		if err := s.publisher.SubmitResume(parent, spec, wf, cs); err != nil {
			return nil, err
		}
		closed := make(chan struct{})
		close(closed)
		return &LaunchResult{RunID: spec.RunID, Done: closed}, nil
	}

	// Local paths (detached subprocess, in-process): a raised cap is
	// persisted here twice over, the way SubmitResume does it on the
	// cloud path — the MERGED ask as the replay source (so the next
	// resume, ask-less or not, and the detached subprocess that re-reads
	// the doc, keep the raise), and the effective caps as the snapshot
	// the studio Overview draws — the engine re-stamps the same figure
	// when it claims the resume, this write moves it before the claim so
	// the meter never shows the cap that just killed the run. Both
	// granular on purpose: a whole-doc SaveRun from the
	// copy loaded at the top of this method would revert any transition
	// that landed since (a cancel, a finish). Best-effort: a store blip
	// here does not fail the resume. A checked resume writes the run it
	// verified: both writes are bound to its origin, and a write refused
	// because the run behind the ID is no longer that origin refuses the
	// resume — in every local mode, before a detached subprocess that would
	// re-read the run by ID is spawned.
	if raised {
		bctx, berr := spec.ExpectOrigin.Bind(parent, s.store)
		if berr != nil {
			return nil, berr
		}
		failed := func(what string, err error) error {
			if err == nil {
				return nil
			}
			if spec.ExpectOrigin.Checked() && originRefused(err) {
				return fmt.Errorf("runview: resume: %s on %s: %w", what, spec.RunID, err)
			}
			if s.logger != nil {
				s.logger.Warn("runview: resume: %s on %s: %v", what, spec.RunID, err)
			}
			return nil
		}
		merged := runtime.MergeResumeBudgetAsk(spec.Budget, r.BudgetOverrides)
		if err := failed("persist merged budget ask", s.store.SetRunBudgetOverrides(bctx, spec.RunID, runtime.RunBudgetOverridesOf(merged))); err != nil {
			return nil, err
		}
		if snap := runtime.SnapshotBudgetForPersist(wf.Budget); snap != nil {
			if err := failed("refresh budget snapshot", s.store.SetRunBudgetSnapshot(bctx, spec.RunID, snap)); err != nil {
				return nil, err
			}
		}
	}

	if detachedEnabled() && (spec.ExpectedStatus != "" || spec.ReceiptID != "") {
		return nil, errors.New("runview: durable mission resume is unavailable in detached mode")
	}
	if detachedEnabled() {
		spec.Budget = rawBudget
		return s.resumeDetached(parent, spec, r.PermissionOverride)
	}

	// The steps below are the first to touch the run's directory: the log
	// opened for append, the files directory, the lock file. A checked
	// resume verifies the run behind the ID again right before them, so a
	// successor recreated since the check at the top gains no entry of a
	// resume refused later (the check under the spawn lock, the engine's).
	if err := s.verifyOrigin(parent, spec.RunID, spec.ExpectOrigin); err != nil {
		return nil, err
	}
	runLog, runLogger := s.prepareRunLog(parent, spec.RunID)
	// Armed until spawnRun hands the run over: an error before that releases
	// the bail and classifies the run (a failed resume of a paused run keeps
	// logEndPaused, it does not read as a terminal finish).
	logOwner := s.ownRunLog(parent, spec.RunID, runLog, logMemoryOnly)
	defer logOwner.Abandon()

	// A resume rebuilds the executor from scratch, so it needs the catalog
	// too: without it a run that launched fine dies at the first action node
	// it re-executes.
	//
	// The trust comes from the RUN DOCUMENT, which is the whole point of
	// store.RunTrust riding the run: a resume happens long after the lane that
	// admitted the work is out of scope, and it must not re-earn trust by
	// arriving through a different surface.
	connectors, connectorClient, err := s.localConnectors(wf, "", connection.TrustOfRun(r.Trust))
	if err != nil {
		return nil, err
	}

	executorSpec := s.resumeExecutorSpec(wf, r, runLogger, spec.AutoMemory)
	// The resume's identity, detached from its cancellation, as the launch's
	// executor carries it (startInProcess).
	executorSpec.Ctx = context.WithoutCancel(parent)
	executorSpec.AmbientContext = spec.AmbientContext
	// A re-stating resume wins over the run doc's replay (resumeExecutorSpec
	// already filled the replayed values); an empty re-state keeps the
	// replayed launch decision — the fail-open direction the replay exists
	// to close.
	if spec.Codemode != "" {
		executorSpec.Codemode = spec.Codemode
	}
	if spec.CodemodeBounds != nil {
		executorSpec.CodemodeBounds = ir.ReplayCodemodeBounds(spec.CodemodeBounds, r.CodemodeBoundsOverride)
	}
	executorSpec.Connectors, executorSpec.ConnectorClient = connectors, connectorClient
	executor, err := BuildExecutor(executorSpec)
	if err != nil {
		return nil, err
	}
	executor.SetRunExtraEnv(s.runEnv)
	if len(r.Inputs) > 0 {
		// The stored inputs are the launch's TEXT, undeclared names
		// included: SetLaunchVars reads them as the launch seed does.
		executor.SetLaunchVars(r.Inputs)
	}

	// Preserve an existing name; back-fill one for legacy runs that
	// predate the friendly-name field so the studio never falls back
	// to workflow_name after a resume.
	runName := r.Name
	if runName == "" {
		runName = store.GenerateRunName(spec.FilePath + ":" + spec.RunID)
	}

	// Finalization params for resume: replayed from the run record, the
	// same doctrine that governs ModelOverrides and the budget ask. The
	// launch's decisions are persisted at launch (engine_run.go's
	// SaveRun block) so a resume rebuilt from scratch — the studio's
	// dock is one resume per operator message, and cloud resumes fire
	// unattended on quota reopen — replays the same worktree behaviour
	// the launch took. Without this, a run launched with `--merge-into
	// none` on the CLI and resumed through the studio would silently
	// merge on completion, and its storage branch would be named by run
	// id (finalizeOptions.runID fallback) instead of run name (#1366).
	resumeFin := finalizationOpts{
		mergeInto:     r.MergeInto,
		branchName:    r.BranchName,
		mergeStrategy: r.MergeStrategy,
		autoMerge:     r.AutoMerge,
	}
	claim := newResumeClaim()
	res, err := s.spawnRun(parent, spec.RunID, wf, hash, spec.FilePath, runName, resumeBundle, resumeFin, callbackOpts{}, executor, runLogger, runLog, logOwner, spec.Timeout, spec.Force,
		nil, r.Preset, nil,
		r.ParentRunID,
		false,
		// r.ExtraSkills, re-read from the run record, is what makes an
		// operator-added skill survive the SECOND turn of a conversation:
		// the dock drives one resume per message.
		launchExtras{
			acceptScratchLoss: spec.AcceptScratchLoss,
			automatic:         spec.Automatic,
			onResumeAdmitted:  claim.admit,
			onResumeClaimed:   claim.claim,
			onOutcome:         claim.end,
			loopBudgetGuard:   spec.LoopBudgetGuard, supervisors: spec.Supervisors,
			expectedResumeStatus: spec.ExpectedStatus, resumeReceiptID: spec.ReceiptID,
			artifactResumePreflight: artifactPreflight,
			budgetOverrides:         RunBudgetOverrides(rawBudget),
			expectOrigin:            spec.ExpectOrigin,
			compiled:                cs,
			extraSkills:             r.ExtraSkills, extraSkillsOrigin: "resume", permission: r.PermissionOverride,
			// Execution bounds replay the doc, but a quota patch only comes
			// from the resume request. Replayed dimensions are not writes.
			codemode:            executorSpec.Codemode,
			codemodeBounds:      executorSpec.CodemodeBounds,
			resumeCodemodeQuota: CodemodeResumeQuota(spec.CodemodeBounds),
			// The launch's sandbox choices, replayed off the record so
			// the studio's in-process resume respects `--sandbox none`
			// the same way the CLI resume now does (#1435).
			sandboxOverride:          r.SandboxOverride,
			sandboxDefaultImage:      r.SandboxDefaultImage,
			sandboxHostStateOverride: r.SandboxHostState,
		},
		nil,
		func(ctx, sctx context.Context, eng *runtime.Engine) error {
			// Re-validate under the lock acquired by spawnRun (TOCTOU
			// guard against a concurrent resume / state change), under the
			// resume's identity: on the Mongo store a tenantless read here
			// panics, and nothing recovers in the run goroutine.
			_, r2, err := store.LoadRunWithValueFormat(sctx, s.store, spec.RunID)
			if err != nil {
				return err
			}
			if err := spec.ExpectOrigin.Verify(r2); err != nil {
				return err
			}
			if spec.ExpectedStatus != "" && r2.Status != spec.ExpectedStatus {
				return fmt.Errorf("runview: run %q status changed: got %s, expected %s", r2.ID, r2.Status, spec.ExpectedStatus)
			}
			if err := runtime.CheckApprovalReplay(r2); err != nil && !spec.Force {
				return err
			}
			if err := validateResumable(r2, spec.Answers, spec.Automatic); err != nil {
				return err
			}
			err = eng.ResumeWithHostInputs(ctx, spec.RunID, spec.Answers, spec.HostInputs)
			if err != nil && !claim.isClaimed() {
				// Said where the run is read too: past the grace its caller
				// was answered "started", and only this line tells it
				// otherwise.
				runLogger.Error("resume of run %s refused before it claimed the run: %s", spec.RunID, runtime.OperatorMessage(err))
			}
			return err
		})
	if err != nil {
		return nil, err
	}
	return claim.await(parent, res)
}

// resumeRefusalGrace bounds how long an in-process resume's caller waits,
// once its engine is past its own refusals, for the claim or a refusal of
// the resume's path — an await gate's unanswered questions, a node the
// workflow lost. They come within milliseconds unless the engine first
// waits for the workspace's resources, which another run's node in the same
// directory can hold for as long as it runs.
const resumeRefusalGrace = time.Second

// resumeClaim holds an in-process resume's caller until its engine claims
// the run or ends before, so a refusal the engine makes before its claim is
// the caller's error, as the surface's own refusals are. Past the engine's
// own refusals (the admission) the hold lasts at most resumeRefusalGrace: a
// claim behind another run's node is not waited for, and a refusal that
// comes after the caller was answered is said in the run's log.
type resumeClaim struct {
	admitOnce, claimOnce sync.Once
	admitted, claimed    chan struct{}
	ended                chan struct{}
	outcome              error // written by end, before ended closes
}

func newResumeClaim() *resumeClaim {
	return &resumeClaim{admitted: make(chan struct{}), claimed: make(chan struct{}), ended: make(chan struct{})}
}

func (c *resumeClaim) admit() { c.admitOnce.Do(func() { close(c.admitted) }) }

func (c *resumeClaim) claim() { c.claimOnce.Do(func() { close(c.claimed) }) }

func (c *resumeClaim) isClaimed() bool {
	select {
	case <-c.claimed:
		return true
	default:
		return false
	}
}

func (c *resumeClaim) end(err error) {
	c.outcome = err
	close(c.ended)
}

// await returns res once the engine claimed the run, the run's error when it
// ended before its claim, and res when the grace after the admission runs
// out first. A claim wins over an end seen with it: a resume that started,
// then failed, is the run's outcome, not a refusal. A caller that goes away
// first gets the resume as started: it goes on.
func (c *resumeClaim) await(ctx context.Context, res *LaunchResult) (*LaunchResult, error) {
	admitted := c.admitted
	var grace <-chan time.Time
	for ended := false; !ended; {
		select {
		case <-c.claimed:
			return res, nil
		case <-ctx.Done():
			return res, nil
		case <-grace:
			return res, nil
		case <-admitted:
			grace, admitted = time.After(resumeRefusalGrace), nil
		case <-c.ended:
			ended = true
		}
	}
	if c.isClaimed() {
		return res, nil
	}
	if c.outcome != nil {
		return nil, c.outcome
	}
	return res, nil
}

// resumeExecutorSpec is the executor a resume rebuilds for an EXISTING run.
//
// The one thing it must not do is forget what the run was launched with. A
// resume gets no LaunchSpec — the operator is continuing a run, not starting
// one — so every launch-time decision has to come back off the run document.
// Model/backend/effort overrides are persisted there precisely for this, and
// omitting them does not fail loudly: the executor quietly falls back to the
// .bot's own model:/backend:/reasoning_effort: while the studio header goes
// on displaying the choice the operator made.
//
// It matters most where it is least visible. A conversational run pauses on
// its chat node and every operator reply is a Resume, so the chosen model
// applied to exactly the first turn and nothing after it.
// runSandboxOverride reads the CLI-strength sandbox tier a run recorded
// at launch, tolerating a nil run the way the rest of this file does.
func runSandboxOverride(r *store.Run) string {
	if r == nil {
		return ""
	}
	return r.SandboxOverride
}

// runBotSourceTier reads the bot-resolution tier a run recorded at launch,
// tolerating a nil run the way runSandboxOverride beside it does.
func runBotSourceTier(r *store.Run) string {
	if r == nil {
		return ""
	}
	return r.BotSourceTier
}

// ResumeProbeWorkDir is the directory a RESUMED run's fallback screen resolves
// its repository from: the root the launch recorded, else the run's workspace,
// else none — and the probe then falls back to the engine's own directory.
// Exported because both resume surfaces answer with it (the studio's
// in-process resume and `iterion resume`), and a second copy of a precedence
// is a second answer.
//
// It is the precedence the engine applies on a resume: run.RepoRoot wins
// (runtime.seedRepoRootForResume, and the sandbox re-bootstrap beside it),
// which is why the recorded root must not be re-derived from a workspace that
// may no longer resolve back to it — a pruned or finalized worktree, or a run
// document read on a replica that never held one.
func ResumeProbeWorkDir(r *store.Run) string {
	if r == nil {
		return ""
	}
	if r.RepoRoot != "" {
		return r.RepoRoot
	}
	return r.WorkDir
}

func (s *Service) resumeExecutorSpec(wf *ir.Workflow, r *store.Run, runLogger *iterlog.Logger, autoMemory string) ExecutorSpec {
	runWorkDir := ""
	if r != nil {
		runWorkDir = r.WorkDir
	}
	spec := ExecutorSpec{
		Workflow: wf,
		// A resume passes no launch vars; the run's minted grant (its forge
		// publish bearer and endpoints) is replayed from the record the fields
		// below already read, where the engine reads every other input.
		Vars:     store.MintedLaunchVarsOfRun(r),
		Store:    s.store,
		Logger:   runLogger,
		StoreDir: s.storeDir,
		// The resumed engine re-resolves the sandbox from the override the
		// run recorded and the service's default (see the engine options
		// built for a resume). Predict from the same two, or the executor
		// would answer for a run that is not the one about to execute.
		SandboxOverride:   runSandboxOverride(r),
		SandboxDefault:    s.sandboxDefault,
		SandboxTiersKnown: true,
		// The resumed run's frozen tier (#1959) — replayed from the
		// document like the override beside it, so the floor judges the
		// source the LAUNCH resolved, on every attempt.
		BotSourceTier: runBotSourceTier(r),
		WorkDir:       s.effectiveWorkDir(runWorkDir),
		// The repository the resumed engine roots this run at, which is the
		// RECORDED root before the workspace below: WorkDir is Claw's
		// file-tool root and stays what it was.
		SandboxProbeWorkDir: ResumeProbeWorkDir(r),
		Inbox:               s.inboxBinder(),
		AsyncAsk:            s.asyncAskBinder(),
		// Same hook-seam wiring as a launch: a resume-spawned supervisor
		// (or any live subscriber) is otherwise blind to assistant_text /
		// tool_* events, which never fire the engine's observer.
		EventBroker:    s.broker,
		AutoMemory:     autoMemory,
		BoardRegister:  s.boardRegister,
		BoardRevoke:    s.boardRevoke,
		LocalSecrets:   s.localSecrets,
		LocalSealer:    s.localSealer,
		UsageCapSource: s.usageCapSource,
		// Resolved, not read raw: only a cloud launch persists BotID, so a
		// studio-launched bundle would otherwise fall back to the workflow
		// name here and aim the resumed run at a different space than its own
		// earlier nodes wrote to — an empty memory, and notes landing where
		// nothing will read them again. It stays IN the literal (nil-safe)
		// rather than being assigned below: the bot-identity guard reads the
		// composite literal, and a field-by-field BotID reads to it as a site
		// that decided nothing.
		BotID: BotIDForRun(r),
	}
	if r != nil {
		spec.RunID = r.ID
		spec.ModelOverrides = ModelOverridesFromRun(r.ModelOverrides)
		spec.LaunchModelOverrides = knownLaunchOverrides(LaunchOverridesOfRun(r))
		spec.Permission = r.PermissionOverride
		// The codemode launch choice replays from the run doc — the doc is
		// the only carrier a resume surface that cannot re-state an
		// override (the studio's answers, the retry sweeper) has. A
		// re-stating caller overwrites both below.
		spec.Codemode = r.CodemodeOverride
		spec.CodemodeBounds = r.CodemodeBoundsOverride
		spec.LLMProviders = r.LLMRoutePolicy.ProviderAllowlist()
	}
	return spec
}

// effectiveWorkDir is the one workspace precedence used by both executor
// construction and engine launch: a per-run override wins, otherwise the
// service root is used. Keeping it shared prevents Claw tools and ${PROJECT_DIR}
// from silently targeting different projects.
func (s *Service) effectiveWorkDir(override string) string {
	if strings.TrimSpace(override) != "" {
		return override
	}
	return s.workDir
}

// validateResumable returns nil if r is in a state from which Resume
// can proceed; otherwise it returns a descriptive error.
// ErrRunNotResumable marks a resume refused because the run's STATUS no
// longer admits one — most often because something else resumed it a moment
// earlier. Since a parked gate has two legitimate resumers (the operator and
// the assistant-watch coordinator, both through this same call), the loser of
// that race must be able to tell "you were beaten to it" from "your request
// was malformed" and re-route its intent instead of surfacing a raw error.
var ErrRunNotResumable = errors.New("run cannot be resumed")

func validateResumable(r *store.Run, answers map[string]any, automatic ...bool) error {
	if len(automatic) > 0 && automatic[0] {
		if !r.Status.CanAutoResume() {
			return fmt.Errorf("run %q cannot be auto-resumed (status: %s) — CanAutoResume() excludes it deliberately: %w", r.ID, r.Status, ErrRunNotResumable)
		}
	} else if !r.Status.CanOperatorResume() {
		return fmt.Errorf("run %q cannot be resumed (status: %s): %w", r.ID, r.Status, ErrRunNotResumable)
	}
	if r.Status.RequiresResumeAnswers() && len(answers) == 0 {
		return fmt.Errorf("no answers provided; resume of paused run requires answers")
	}
	return nil
}

// spawnRun owns the lock + register + goroutine + defer-cleanup
// scaffolding shared by Launch and Resume. body is invoked inside the
// goroutine with the registered ctx, the store context and the constructed
// engine; its return value is fed into logRunOutcome. ctx is the run's,
// cancellable, for the engine; sctx is the one every store call the body
// makes takes — the launch's identity without its cancellation, the context
// spawnRun's own store calls take. spawnRun returns once the run handle is
// registered (so Cancel works from that moment).
func (s *Service) spawnRun(
	parent context.Context,
	runID string,
	wf *ir.Workflow,
	hash, filePath, runName string,
	launchBundle *bundle.Bundle,
	fin finalizationOpts,
	cb callbackOpts,
	executor *model.ClawExecutor,
	runLogger *iterlog.Logger,
	runLog *RunLogBuffer,
	logOwner *runLogOwner,
	timeout time.Duration,
	force bool,
	promote runtime.AttachmentPromoteFunc,
	preset string,
	modelOverrides []store.RunModelOverride,
	parentRunID string,
	startedRun bool,
	ex launchExtras,
	emitStore store.RunStore,
	body func(ctx, sctx context.Context, eng *runtime.Engine) error,
) (*LaunchResult, error) {
	executorClosed := false
	closeExecutor := func() {
		if executorClosed {
			return
		}
		executorClosed = true
		_ = executor.Close()
	}
	transferred := false
	defer func() {
		if !transferred {
			closeExecutor()
		}
	}()

	// emitStore is the store the engine writes events through. It is the
	// raw s.store — ADR-046 ExtraObservers ride the WithEventObserver /
	// ExecutorSpec.EventObservers seams (see startInProcess), not a store
	// wrapper, so every optional store capability survives to the probes.
	if emitStore == nil {
		emitStore = s.store
	}
	// Every store call below outlives the request, which is why none of them
	// runs under parent itself — but each keeps the request's IDENTITY. The
	// calls are tenant-scoped, and on the Mongo store a tenant-scoped call
	// whose context carries no tenant does not fail soft: withTenantFilter
	// panics, there being a programming error rather than a recoverable
	// condition. CreateChildRun reads the parent to inherit its workspace
	// provenance, so a parented launch would reach that panic on its first
	// write. WithoutCancel drops only the cancellation and the deadline.
	sctx := context.WithoutCancel(parent)
	if _, _, err := store.LoadRunWithValueFormat(sctx, s.store, runID); err != nil {
		// The bail was armed before this call: a refusal here returns it, so
		// no lane is left with a producer that never started.
		logOwner.Abandon()
		return nil, err
	}
	lock, err := s.store.LockRun(sctx, runID)
	if err != nil {
		logOwner.Abandon()
		return nil, fmt.Errorf("runview: lock run: %w", err)
	}

	ctx, regErr := s.manager.Register(parent, runID)
	if regErr != nil {
		func() { defer func() { _ = lock.Unlock() }(); closeExecutor() }()
		logOwner.Abandon()
		return nil, regErr
	}
	// The alert registration joins the lifecycle registration: the run's
	// observation is captured and adopted BEFORE any engine event exists,
	// so every alert of this episode carries the birth's truth. releaseAlerts
	// rolls it back on the abort paths below; the normal termination
	// releases through closeRunAndReleaseAlerts (the spawnRun defer). A
	// failure keeps the launch (its event bridging is unaffected) and turns
	// alerting off for the run — honest degradation, never a by-ID route.
	releaseAlerts, alertErr := s.registerRunAlertOrigin(ctx, runID)
	if alertErr != nil {
		if s.logger != nil {
			s.logger.Warn("runview: alert registration of %s: %v — alerts stay off for this run", runID, alertErr)
		}
		releaseAlerts = func() {}
	}

	// Birth (if any) completed before the executor was built. startedRun is
	// supplied only by the exclusive preparation response, never a reload.

	// Persist the launch's resolved routing policy on the run document, as
	// the cloud publisher stamps its own (#2665 item 7): a local resume
	// replays the frozen providers list from here (resumeExecutorSpec), the
	// way the cloud runner replays RunMessage.LLMProviders. Nil on a resume
	// and on a CLI launch, which resolved none: nothing to stamp.
	if ex.routePolicy != nil {
		_, doc, stampErr := store.LoadRunWithValueFormat(sctx, s.store, runID)
		if stampErr == nil {
			lp := *ex.routePolicy // copy: never share the caller's pointer
			doc.LLMRoutePolicy = &lp
			stampErr = s.store.SaveRun(sctx, doc)
		}
		if stampErr != nil {
			releaseAlerts()
			s.manager.Deregister(runID)
			func() { defer func() { _ = lock.Unlock() }(); closeExecutor() }()
			logOwner.Abandon()
			err := fmt.Errorf("runview: persist routing policy: %w", stampErr)
			if startedRun {
				return nil, s.endCreatedRun(sctx, runID, err)
			}
			return nil, err
		}
	}

	// Persist the launch's resolved pool attachment on the run document
	// (ADR-164), the same carrier and the same reasons as routePolicy
	// above. Non-nil even when disabled: the disabled answer (an empty
	// PoolID) must reach the doc, or a level's opt-out would vanish on the
	// way to the run — and a resume must replay the frozen pool even after
	// a detach.
	if ex.poolAttachment != nil {
		doc, stampErr := s.store.LoadRun(sctx, runID)
		if stampErr == nil {
			pa := *ex.poolAttachment // copy: never share the caller's pointer
			doc.PoolAttachment = &pa
			stampErr = s.store.SaveRun(sctx, doc)
		}
		if stampErr != nil {
			releaseAlerts()
			s.manager.Deregister(runID)
			func() { defer func() { _ = lock.Unlock() }(); closeExecutor() }()
			logOwner.Abandon()
			err := fmt.Errorf("runview: persist pool attachment: %w", stampErr)
			if startedRun {
				return nil, s.endCreatedRun(sctx, runID, err)
			}
			return nil, err
		}
	}

	// Persist the RAW budget intent while this runner owns the run lock. The
	// launch engine also stamps it through WithBudgetOverrides, but Resume does
	// not call runtime.runResolveDoc; without this explicit write, a debug-mode
	// activation would enforce correctly for one turn and then disappear on the
	// next HTTP/WS/watch-driven resume. SaveRun is a full-document replacement,
	// hence doing it here rather than in the HTTP handler is the race-safe seam.
	// A checked resume's write is bound to the origin its surface admitted:
	// a successor recreated under the ID since its check refuses it, and the
	// resume with it, before anything executes.
	if ex.budgetOverrides != nil {
		var saveErr error
		pctx, bindErr := ex.expectOrigin.Bind(sctx, s.store)
		switch patcher := store.AsRunBudgetOverridesPatcher(s.store); {
		case bindErr != nil:
			saveErr = bindErr
		case patcher != nil:
			saveErr = patcher.PatchRunBudgetOverrides(pctx, runID, ex.budgetOverrides)
		default:
			_, r, loadErr := store.LoadRunWithValueFormat(pctx, s.store, runID)
			if loadErr != nil {
				saveErr = loadErr
			} else {
				copy := *ex.budgetOverrides
				r.BudgetOverrides = &copy
				saveErr = s.store.SaveRun(pctx, r)
			}
		}
		if saveErr != nil {
			releaseAlerts()
			s.manager.Deregister(runID)
			func() { defer func() { _ = lock.Unlock() }(); closeExecutor() }()
			logOwner.Abandon()
			err := fmt.Errorf("runview: persist budget override: %w", saveErr)
			// Only when THIS call made the run. On a resume the document
			// existed all along and nothing has been published yet, so
			// nothing started — and the question a meter asks is whether
			// this call started work, never whether a document exists.
			if startedRun {
				return nil, s.endCreatedRun(sctx, runID, err)
			}
			return nil, err
		}
	}

	var cancelTimeout context.CancelFunc
	if timeout > 0 {
		ctx, cancelTimeout = context.WithTimeout(ctx, timeout)
	}

	opts := s.engineOptions(runLogger, hash, filePath, runName, fin, ex, launchBundle)
	opts = consumeArtifactResumePreflight(opts, &ex)
	// Subbot nodes need a host-supplied runner (the bare engine can't compile
	// a child .bot — import cycle with runview). Wired on BOTH the launch and
	// resume paths; without it, in-process studio runs of subbot-bearing bots
	// died with "no SubbotRunner is wired" (only the CLI paths were covered).
	opts = append(opts, runtime.WithSubbotRunner(s.subbotRunnerFor(filePath, runLogger)))
	if force {
		opts = append(opts, runtime.WithForceResume(true))
	}
	if ex.acceptScratchLoss {
		opts = append(opts, runtime.WithAcceptScratchLoss(true))
	}
	if ex.automatic {
		opts = append(opts, runtime.WithResumeCause(store.AttemptCapacityRetry))
	}
	// A checked resume's engine checks the run it loads against the origin
	// its surface admitted: the run lock does not hold a successor off, so
	// one recreated after the check under it is refused by the engine,
	// before its claim. The check reads the document; it binds nothing the
	// execution keeps.
	if ex.expectOrigin.Checked() {
		opts = append(opts, runtime.WithResumeRunCheck(ex.expectOrigin.Verify))
	}
	if ex.onResumeAdmitted != nil {
		opts = append(opts, runtime.WithOnResumeAdmitted(ex.onResumeAdmitted))
	}
	if ex.onResumeClaimed != nil {
		opts = append(opts, runtime.WithOnResumeClaimed(ex.onResumeClaimed))
	}
	if promote != nil {
		opts = append(opts, runtime.WithAttachmentPromote(promote))
	}
	if preset != "" {
		opts = append(opts, runtime.WithPreset(preset))
	}
	if len(ex.extraSkills) > 0 {
		opts = append(opts, runtime.WithExtraSkills(ex.extraSkills, ex.extraSkillsOrigin))
	}
	if parentRunID != "" {
		opts = append(opts, runtime.WithParentRunID(parentRunID))
	}
	// The resolved tier must reach the DOCUMENT, not only the executor's
	// predictions (ExecutorSpec.BotSourceTier): a resume rebuilds the engine
	// from the run document, so a tier this lane never stamped reads as the
	// operator's own and the floor hands the bot's `sandbox: none` back on
	// the second attempt. The same trap WithTrust closed for trust — except
	// that trust is REFUSED here because the lane cannot persist it, while
	// the tier can be, so it is carried rather than refused.
	if ex.botSourceTier != "" {
		opts = append(opts, runtime.WithBotSourceTier(ex.botSourceTier))
	}
	// Persist launch-time model/backend overrides on the run record
	// (display-only) so the studio Overview shows what it launched with.
	// Empty on resume, leaving the original launch's value intact.
	if len(modelOverrides) > 0 {
		opts = append(opts, runtime.WithModelOverrides(modelOverrides))
	}
	// The launch's raw rows, for the subbot children of the run's tree
	// (FoldForSubbotChild). Empty on resume, leaving the launch's intact.
	if len(ex.launchRows) > 0 {
		opts = append(opts, runtime.WithLaunchModelOverrides(ex.launchRows))
	}
	if ex.routingPolicy != nil {
		opts = append(opts, runtime.WithRoutingPolicy(ex.routingPolicy))
	}
	if cb.url != "" {
		opts = append(opts, runtime.WithCallback(cb.url, cb.token, cb.answerNode))
	}
	// Wire the operator-pause channel so POST /api/runs/{id}/pause
	// can interrupt this run at the next safe boundary. The Manager
	// owns the channel (created in Register above); we hand a
	// receive-only view to the engine via WithPauseSignal.
	if pauseCh, perr := s.manager.PauseSignal(runID); perr == nil {
		opts = append(opts, runtime.WithPauseSignal(pauseCh))
	}
	// Live-steering channel (bump_loop / raise_budget): buffered so a
	// burst of commands never blocks the HTTP handler; the engine
	// drains it at the same safe boundary as the pause signal.
	steerCh := make(chan *runtime.OverrideMsg, 8)
	opts = append(opts, runtime.WithOverrideChannel(steerCh))
	eng := runtime.New(wf, emitStore, executor, opts...)
	// Publish the engine so the store's Event.ActiveMs stamping can read
	// this run's monotonic active elapsed. Removed when the goroutine exits.
	s.registerRunEngine(runID, eng, steerCh)

	done := make(chan struct{})
	// The bail changes hands HERE, synchronously before the goroutine exists:
	// a launcher's deferred Abandon that runs after this point is a no-op, so
	// it can never release the log lane of a run that is alive.
	logOwner.Transfer()
	transferred = true
	go func() {
		var paused bool
		defer close(done)
		// Deregister runs LAST of the teardown (defers are LIFO, so the
		// earliest-registered manager defer executes latest). It closes the
		// handle's done channel, which is what AwaitHandoff releases on — so it
		// has to mean "this goroutine is finished", not "it is partway through
		// its teardown". Registered below dropRunLog / unregisterRunEngine, a
		// released successor raced them: those two are keyed on runID alone,
		// and the successor has already installed its own log buffer and engine
		// by then, so they tore down the NEW run's — a resume that reported
		// success with a dead log tail and no steering channel. That is worse
		// than the "already registered" it replaced, because it is silent.
		defer s.manager.Deregister(runID)
		defer s.unregisterRunEngine(runID)
		defer s.dropRunLog(runID, runLog)
		// Keep WS subscribers across a pause: the goroutine exits on
		// ErrRunPaused(Operator) like on any outcome, but the run is only
		// dormant — the resume's goroutine publishes to the same broker
		// runID, and dropping subscribers here loses the very events that
		// announce the pause/resume (the human-gate form then lags until a
		// reload). Terminal outcomes still close the stream — and release
		// the alert registration with it: the epoch ends with the episode.
		defer func() {
			if !paused {
				s.closeRunAndReleaseAlerts(runID)
				return
			}
			// A pause keeps the broker (subscribers must see the resume),
			// but the PRODUCER's bail ends here: the resume takes a fresh
			// one, and a bail outliving its producer would orphan the
			// epoch (H5 / codex-F1).
			//
			// The log epoch ends PAUSED, not terminal: a dormant run is not a
			// finished one, and the retained value says so before dropRunLog
			// releases the bail (this defer runs first, LIFO).
			runLog.setLogEnd(logEndPaused)
			releaseAlerts()
		}()
		// Release this root's pipeline-concurrency slot. A no-op for run IDs
		// that never held a slot (children, resumes, or when the cap is
		// disabled). It runs before Deregister now; harmless, because the
		// waiter it admits is a DIFFERENT run and pipelineQueue keeps its own
		// accounting — it never consults the Manager.
		defer s.pipelineQueue.slotFreed(runID)
		// Defers run LIFO, so this fires BEFORE slotFreed above — deliberately.
		// slotFreed wakes the FIFO drain, and if that drain still saw a cached
		// reservation set computed before this run died, it would hand the slot
		// this very failure just reserved to the next waiter. Dropping the cache
		// first makes the drain recompute against a store that already carries
		// the terminal status (the engine wrote it before body() returned).
		defer s.invalidatePipelineReserved()
		defer func() { _ = lock.Unlock() }()
		defer closeExecutor()
		if cancelTimeout != nil {
			defer cancelTimeout()
		}

		// Spawn any DSL-declared supervisors for the lifetime of the run.
		// They observe via the broker (in-process) and steer via
		// QueueMessage; Close drains them before the goroutine exits.
		// The spawn map is the run's stored inputs — the same map the
		// engine re-resolves for its nodes — never the precreateInputs
		// nil-out, which is a doc-creation knob: a resume (or a
		// pipeline-launched run) would otherwise resolve a supervisor
		// model pin against the defaults alone, diverging from the nodes
		// it watches.
		var spawnVars map[string]any
		_, spawnRun, spawnErr := store.LoadRunWithValueFormat(sctx, s.store, runID)
		if store.IsValueFormatRefusal(spawnErr) {
			// A refused original invocation cannot start auxiliaries for the
			// successor now stored at this ID. Preserve the outcome channel,
			// but emit no completion or trigger for work that never started.
			s.manager.MarkLeaving(runID)
			// The producer never started: its epoch is LOST, not a run that
			// finished (the sibling Abandon classifies the same way).
			runLog.setLogEnd(logEndLost)
			if ex.onOutcome != nil {
				ex.onOutcome(spawnErr)
			}
			return
		}
		if spawnErr == nil && spawnRun.Inputs != nil {
			spawnVars = spawnRun.Inputs
		}
		// The supervisors and the session board below read the overrides
		// the executor dispatches with — on a resume, the run document's
		// folded rows (resumeExecutorSpec) — never modelOverrides, the
		// launch-only stamp that is nil on a resume.
		stopSupervisors := s.startDeclaredSupervisors(ctx, runID, wf, eng.ResolveVars(spawnVars), executor.ModelOverrides(), runLogger, ex.supervisors)
		defer stopSupervisors()

		// Spawn the Session-board curation coordinator (opt-in via
		// ITERION_SESSION_BOARD). No-op when disabled — the deterministic
		// task-list board (Phase 1) runs in the studio regardless.
		stopBoard := s.startSessionBoard(ctx, runID, runName, supervise.WorkflowNamesGateway(wf, executor.ModelOverrides()), runLogger)
		defer stopBoard()

		bodyErr := body(ctx, sctx, eng)
		// The engine has written its terminal/paused status to the store, so
		// the run now READS resumable while this handle is still held through
		// the teardown below (a completion webhook, a supervisor drain). Say
		// so, and a resume arriving in that window waits the handoff out
		// instead of failing on "already registered".
		s.manager.MarkLeaving(runID)
		paused = errors.Is(bodyErr, runtime.ErrRunPaused) || errors.Is(bodyErr, runtime.ErrRunPausedOperator)
		s.logRunOutcome(runID, bodyErr)
		// Hand the terminal error to a blocking caller (ADR-046: the
		// dispatcher's EngineRunner routing through Launch) BEFORE Done
		// closes, so it returns the same typed error the direct engine.Run
		// would have. No-op for fire-and-forget launches.
		if ex.onOutcome != nil {
			ex.onOutcome(bodyErr)
		}
		// A rejected original invocation did not finish the successor now at
		// this ID. Return its error to the launcher, but publish no completion,
		// trigger or recovery based on a new unbound read of that successor.
		if store.IsValueFormatRefusal(bodyErr) || errors.Is(bodyErr, runtime.ErrAdmissionStopped) || (startedRun && errors.Is(bodyErr, store.ErrRunConflict)) {
			return
		}
		// Fire the run-completion webhook (no-op unless the run carries a
		// callback URL). Uses the detached launch context, not the run ctx,
		// which may be cancelled at this point; WithoutTenantFilter keeps a
		// launch that carried no tenant (a local one) able to read its own
		// run, and a tenant it carried still scopes the read. FireForRun
		// re-reads the persisted run, so it sees the terminal status the
		// engine just wrote regardless of bodyErr's shape.
		if s.completionNotifier != nil {
			nctx := store.WithoutTenantFilter(sctx)
			s.completionNotifier.FireForRun(nctx, s.store, runID)
		}
		// Emit the run-outcome trigger event ("runned by iterion"): a
		// finished/failed/cancelled run can fire downstream runs (pipelines,
		// on-failure escalation), and a paused run marks its board card
		// "awaiting input". No-op unless an event publisher is wired.
		s.emitRunOutcome(runID, bodyErr)
		// On cancel, the engine flipped run.Status to cancelled but didn't
		// run finalizeWorktree (that's the success path only). If the run
		// produced commits, RecoverFinalize promotes the worktree HEAD to
		// a storage branch so the studio's "Squash and merge" button can
		// act on it without waiting for a daemon restart. Idempotent +
		// scoped to worktree runs with no FinalBranch yet, so it's safe to
		// call unconditionally.
		if errors.Is(bodyErr, runtime.ErrRunCancelled) {
			// Post-cancel housekeeping: the run ctx is cancelled at
			// this point, so use the detached launch context with
			// WithoutTenantFilter — the runID is already known, and this
			// is a system-level recovery operation, not a
			// tenant-discovery lookup.
			fctx := store.WithoutTenantFilter(sctx)
			if _, r, loadErr := store.LoadRunWithValueFormat(fctx, s.store, runID); loadErr == nil {
				// This run's logger, not the service's: RecoverFinalize logs
				// the worktree's git output on the handle it is given, and
				// only this one carries the run's secret matcher
				// (iterion#2822).
				if recErr := runtime.RecoverFinalize(fctx, s.store, r, runLogger); recErr != nil {
					runLogger.Warn("runview: post-cancel finalize for %s: %v", runID, recErr)
				}
			}
		}
	}()

	return &LaunchResult{RunID: runID, Done: done}, nil
}

// finalizationOpts groups the worktree-finalization params Launch (and
// Resume, in case the user wants to revisit the choice mid-run) wants
// to thread through to the engine without inflating engineOptions's
// signature for every callsite.
type callbackOpts struct {
	url        string
	token      string
	answerNode string
}

type finalizationOpts struct {
	mergeInto     string
	branchName    string
	mergeStrategy store.MergeStrategy
	autoMerge     bool
}

// launchExtras groups the per-launch overrides ADR-046 added to
// LaunchSpec so the dispatcher's EngineRunner.Dispatch can converge on
// runview.Service.Launch without losing its workspace / cap / source
// semantics. Each field overrides the matching service-level default
// (s.workDir / s.dailyCap) when set; the zero value inherits it. Resume
// and subbot launches pass the zero value.
type launchExtras struct {
	// acceptScratchLoss is a resume's consent to go on although the run's
	// scratch does not travel (ResumeSpec.AcceptScratchLoss).
	acceptScratchLoss bool
	// automatic is a resume the platform scheduled once capacity came back:
	// its attempt is a capacity retry (ADR-184).
	automatic bool
	// expectOrigin is a checked resume's admitted origin
	// (ResumeSpec.ExpectOrigin): the write spawnRun makes before the
	// execution starts is bound to it, and the engine checks the run it
	// loads against it (runtime.WithResumeRunCheck). Zero on every launch.
	expectOrigin ActionOrigin
	// compiled is what the launch's compile read — the unit's files — so
	// the run records them from the same read as its identity: a studio
	// run's FilePath is the store's copy of its main, beside which no
	// fragment lives.
	compiled *CompiledSource
	workDir  string
	dailyCap *runtime.DailyCapGuard
	source   *store.RunSource
	// routingPolicy mirrors LaunchSpec.RoutingPolicy: the launch-frozen
	// outcome contract, handed to the engine for doc persistence.
	routingPolicy      *store.RoutingPolicy
	worktreeBaseCommit string
	botOrigin          *store.BotOrigin
	delegation         *store.RunDelegation
	// botSourceTier mirrors LaunchSpec.BotSourceTier on a LAUNCH (#1959):
	// the tier the bot resolver served, which the isolation floor judges.
	// Empty on a resume, whose document carries it already.
	botSourceTier string
	// poolAttachment mirrors LaunchSpec.PoolAttachment (ADR-164): the
	// frozen {pool, strategy} — non-nil even when disabled (empty PoolID),
	// so a level's opt-out stamps the run instead of vanishing.
	poolAttachment *store.RunPoolAttachment
	// routePolicy mirrors LaunchSpec.LLMRoutePolicy on a LAUNCH: the
	// resolved adaptive-routing snapshot the in-process lane stamps on the
	// run document (#2665 item 7), for a local resume to replay. Nil on a
	// resume, whose document carries it already.
	routePolicy *store.RunLLMRoutePolicy
	// launchRows mirrors LaunchSpec.LaunchModelOverrides on a LAUNCH: the
	// launch's raw rows the engine stamps on the run document. Nil on a
	// resume, whose document carries them already.
	launchRows []store.RunModelOverride
	// onOutcome mirrors LaunchSpec.OnOutcome: fired once in the run
	// goroutine with the terminal body error before Done closes, so a
	// blocking caller reads the same typed error engine.Run returned.
	onOutcome func(error)
	// onResumeAdmitted is called once, when a resume's engine is past its
	// refusals (runtime.WithOnResumeAdmitted).
	onResumeAdmitted func()
	// onResumeClaimed is called once, when a resume's engine claims the run
	// (runtime.WithOnResumeClaimed).
	onResumeClaimed func()
	// observers mirrors LaunchSpec.ExtraObservers: fired on every
	// engine-level event via runtime.WithEventObserver (the backend-hook
	// half rides ExecutorSpec.EventObservers). Together they feed the
	// dispatcher's stall heartbeat the full store-level event stream
	// without wrapping the store.
	observers []func(store.Event)
	// loopBudgetGuard mirrors LaunchSpec/ResumeSpec.LoopBudgetGuard: the
	// run-level override for the back-edge affordability guard, the level
	// above the workflow's own `loop_budget_guard:`.
	loopBudgetGuard string
	// extraSkills are the skill-library skills the OPERATOR added to this
	// run, carried on BOTH paths for different reasons: on launch it is the
	// caller's request, on resume it is re-read from the run record.
	//
	// The resume half is the load-bearing one. A conversational bot resumes
	// on every turn, and the dock drives those resumes — so a list applied
	// only at launch would be gone by the operator's second message, on a
	// run they launched from the CLI with --skill precisely to get it.
	extraSkills []string
	// extraSkillsOrigin is "flag" | "env" | "flag+env" | "resume", reported
	// on the skills_injected event so the run says where the list came from.
	extraSkillsOrigin string
	// supervisors mirrors LaunchSpec/ResumeSpec.Supervisors: the
	// run-level kill switch for DSL-declared supervisor watchers,
	// resolved above ITERION_SUPERVISORS.
	supervisors string
	// permission is the strongest-precedence run-level gate choice. It is
	// supplied on launch and replayed from the run document on resume.
	permission string
	// codemode is the strongest-precedence run-level codemode choice
	// (ADR-165), supplied on launch and replayed from the run document on
	// resume — the run doc stamp (engine_run.go) is what makes the replay
	// possible for the surfaces that cannot re-state an override (the
	// studio's answers, the retry sweeper).
	codemode            string
	codemodeBounds      *scripthost.Limits
	resumeCodemodeQuota store.CodemodeScratchLimits
	// sandboxOverride, sandboxDefaultImage, sandboxHostStateOverride are
	// the launch-time --sandbox / --sandbox-default-image /
	// --sandbox-host-state choices, persisted on the run at launch
	// (engine_run.go) and replayed here on resume so a run launched
	// with `--sandbox none` on a docker host resumes without docker
	// through the studio too, not just through the CLI. Empty means
	// the launch declared no override.
	sandboxOverride          string
	sandboxDefaultImage      string
	sandboxHostStateOverride string
	// budgetAsk mirrors LaunchSpec.Budget: the operator's launch-time
	// budget ask, handed to the engine so the run doc persists it as the
	// replay source every resume surface reads (runtime.WithBudgetAsk).
	budgetAsk *ir.BudgetOverrides
	// executionContext is the resolved, versioned launch contract persisted
	// by the engine before the first node executes.
	executionContext *store.ExecutionContext
	// artifactResumePreflight is confined to a synchronous same-process resume.
	// It must never cross a detached process or queue boundary.
	artifactResumePreflight *runtime.ArtifactResumePreflight
	// budgetOverrides is the raw run-level intent, not the effective budget
	// snapshot. It is replayed before executor construction and persisted under
	// the run lock so automatic/non-HTTP resumers inherit the same semantics.
	budgetOverrides      *store.RunBudgetOverrides
	expectedResumeStatus store.RunStatus
	resumeReceiptID      string
}

// engineOptions builds the standard option set for both Launch and
// Resume: logger, recovery dispatch, broker observer, extra observers,
// workflow hash, file path, run name, and worktree-finalization
// targets. The logger is always per-run (built by prepareRunLog) so
// every iterion log line is captured into the run's log buffer for
// streaming to the studio.
func (s *Service) engineOptions(runLogger *iterlog.Logger, hash, filePath, runName string, fin finalizationOpts, ex launchExtras, b *bundle.Bundle) []runtime.EngineOption {
	if runLogger == nil {
		// A fork of the service logger, never the service logger itself:
		// the engine installs this run's secret matcher on the handle it is
		// given, and the service logger is shared by every run in this
		// process (iterion#2822).
		runLogger = s.logger.WithOwnRedactor()
	}
	opts := []runtime.EngineOption{
		runtime.WithLogger(runLogger),
		runtime.WithRecoveryDispatch(s.recoveryDispatch),
		runtime.WithEventObserver(s.broker.Publish),
		runtime.WithOnNodeFinished(s.stampWatchedFromOutput),
	}
	if len(s.runEnv) > 0 {
		opts = append(opts, runtime.WithRunEnv(s.runEnv))
	}
	// Global sandbox default (sandbox-by-default): injected by the
	// PRODUCT constructors (studio/server/dispatch daemons) via
	// WithSandboxDefault. A Service built without it (tests, embedders)
	// stays neutral, mirroring the engine's own contract.
	if s.sandboxDefault != "" {
		opts = append(opts, runtime.WithSandboxDefault(s.sandboxDefault))
	}
	// Launch-time sandbox choices persisted on the run (#1435). On
	// resume, ex.sandboxOverride is read from r.SandboxOverride (see
	// service_launch.Resume); on launch it is read from LaunchSpec. A
	// non-empty override wins over the workflow's own `sandbox:` block
	// as it does on the CLI. Empty leaves the workflow + default tier
	// to decide, same as before.
	if ex.sandboxOverride != "" {
		opts = append(opts, runtime.WithSandboxOverride(ex.sandboxOverride))
	}
	if ex.sandboxDefaultImage != "" {
		opts = append(opts, runtime.WithSandboxDefaultImage(ex.sandboxDefaultImage))
	}
	if ex.sandboxHostStateOverride != "" {
		opts = append(opts, runtime.WithSandboxHostStateOverride(ex.sandboxHostStateOverride))
	}
	if ex.loopBudgetGuard != "" {
		opts = append(opts, runtime.WithLoopBudgetGuard(ex.loopBudgetGuard))
	}
	if ex.compiled != nil {
		opts = append(opts, runtime.WithCompiledSources(ex.compiled.Main, ex.compiled.Files))
	}
	if ex.permission != "" {
		opts = append(opts, runtime.WithPermissionOverride(ex.permission))
	}
	if ex.codemode != "" || ex.codemodeBounds != nil {
		opts = append(opts, runtime.WithCodemodeOverride(ex.codemode, ex.codemodeBounds))
	}
	if ex.resumeCodemodeQuota != (store.CodemodeScratchLimits{}) {
		opts = append(opts, runtime.WithResumeCodemodeQuota(ex.resumeCodemodeQuota))
	}
	if ex.budgetOverrides != nil {
		opts = append(opts, runtime.WithBudgetOverrides(ex.budgetOverrides))
	}
	if ex.expectedResumeStatus != "" {
		opts = append(opts, runtime.WithExpectedResumeStatus(ex.expectedResumeStatus))
	}
	if ex.resumeReceiptID != "" {
		opts = append(opts, runtime.WithResumeReceiptID(ex.resumeReceiptID))
	}
	// Per-launch WorkDir (ADR-046) overrides the service default; the
	// dispatcher points it at the per-issue worktree so ${PROJECT_DIR}
	// resolves there, not the daemon's cwd.
	workDir := s.effectiveWorkDir(ex.workDir)
	if workDir != "" {
		opts = append(opts, runtime.WithWorkDir(workDir))
	}
	if ex.worktreeBaseCommit != "" {
		opts = append(opts, runtime.WithWorktreeBaseCommit(ex.worktreeBaseCommit))
	}
	if ex.botOrigin != nil {
		opts = append(opts, runtime.WithBotOrigin(ex.botOrigin))
	}
	if ex.delegation != nil {
		opts = append(opts, runtime.WithDelegation(ex.delegation))
	}
	if s.boardMCPHandler != nil {
		opts = append(opts, runtime.WithBoardMCP(s.boardMCPHandler))
	}
	// Per-launch DailyCap (ADR-046) overrides the service default so the
	// dispatcher's singleton-SpendStore guard writes the one shared ledger.
	dailyCap := s.dailyCap
	if ex.dailyCap != nil {
		dailyCap = ex.dailyCap
	}
	if dailyCap != nil {
		opts = append(opts, runtime.WithDailyCap(dailyCap))
	}
	// Per-launch SourceRef (ADR-046) stamps the originating dispatcher issue
	// onto the run record. Nil for CLI / studio / fork launches.
	if ex.source != nil {
		opts = append(opts, runtime.WithSource(ex.source))
	}
	if ex.budgetAsk != nil {
		opts = append(opts, runtime.WithBudgetAsk(ex.budgetAsk))
	}
	if ex.executionContext != nil {
		opts = append(opts, runtime.WithExecutionContext(ex.executionContext))
	}
	// Run-health alerting. In-process runs feed the broker directly (not
	// the events.jsonl file tailer, which only runs for detached /
	// reattached / non-Active runs via the runstream file tailer). Without this
	// observer the alert Manager would never see budget / failure events
	// or advance its stall heartbeat for the default in-process path.
	// Detached runs are fed via the runstream file tailer instead; the two paths do
	// not overlap (an Active in-process run never gets a file tailer), so
	// there is no double-observe.
	if s.alertManager != nil {
		opts = append(opts, runtime.WithEventObserver(s.alertManager.Observe))
	}
	for _, obs := range s.extraObservers {
		opts = append(opts, runtime.WithEventObserver(obs))
	}
	// Per-launch ExtraObservers (ADR-046): the engine-level half of the
	// dispatcher's stall-heartbeat seam. The backend-hook half is wired
	// through ExecutorSpec.EventObservers; the two event sets are disjoint
	// (engine emits fire e.onEvent, backend hooks fire the redacting
	// emitter), so an event reaches each observer exactly once.
	for _, obs := range ex.observers {
		opts = append(opts, runtime.WithEventObserver(obs))
	}
	if hash != "" {
		opts = append(opts, runtime.WithWorkflowHash(hash))
	}
	// Workspace versioning: the engine captures the files at each node
	// boundary so a rewind can restore what a node produced, not merely
	// what it declared. Only engaged for runs with no isolated worktree —
	// those keep the per-node git snapshots.
	if s.workspaceTracker != nil {
		opts = append(opts, runtime.WithWorkspaceTracker(s.workspaceTracker))
	}
	if filePath != "" {
		opts = append(opts, runtime.WithFilePath(filePath))
	}
	// The bundle the launch COMPILED against — a promoted main.bot, a
	// stored bot's dir, a subbot child's bundle — so the engine mirrors
	// its skills/ + recipes/ + attachments/ into the workspace before any
	// node runs. One open, one truth: it is never re-resolved from
	// filePath here, which for a studio launch is the store's materialised
	// copy of the source, a name no promotion recognises. Nil → the engine
	// no-ops (inline / standalone .bot files).
	if b != nil {
		opts = append(opts, runtime.WithBundle(b))
	}
	if runName != "" {
		opts = append(opts, runtime.WithRunName(runName))
	}
	if fin.mergeInto != "" {
		opts = append(opts, runtime.WithMergeInto(fin.mergeInto))
	}
	if fin.branchName != "" {
		opts = append(opts, runtime.WithBranchName(fin.branchName))
	}
	if fin.mergeStrategy != "" {
		opts = append(opts, runtime.WithMergeStrategy(string(fin.mergeStrategy)))
	}
	if fin.autoMerge {
		opts = append(opts, runtime.WithAutoMerge(true))
	}
	return opts
}

// consumeArtifactResumePreflight transfers the same-process resume snapshot
// into the engine option and clears launchExtras before spawnRun captures it in
// the execution goroutine. Without the clear, the service would retain every
// validation-only artifact body until the resumed run finished even after the
// engine consumed its one-shot copy.
func consumeArtifactResumePreflight(opts []runtime.EngineOption, ex *launchExtras) []runtime.EngineOption {
	if ex == nil || ex.artifactResumePreflight == nil {
		return opts
	}
	opts = append(opts, runtime.WithArtifactResumePreflight(ex.artifactResumePreflight))
	ex.artifactResumePreflight = nil
	return opts
}

// stampWatchedFromOutput subscribes a run to the kanban issues it just
// dispatched. Wired as the engine's onNodeFinished hook: when a node's
// output carries `dispatched_ids` (the assign_to_bots / triage_board
// convention — IDs transitioned to `ready`), those issues are merged
// into Run.WatchedIssueIDs so the server-side watch coordinator fans
// future board transitions back to this run. The convention lives here,
// not in the generic engine, so the runtime stays decoupled from a
// bot-specific schema field.
//
// Subscribing a run to issues is the `watch.subscribe` host capability by
// another door, so it is decided by the one resolver of those: a run whose
// workspace its tenant did not write holds none, and its nodes' output
// subscribes it to nothing. The trust is read off the run document, fail
// closed — a run that cannot be read is not trusted.
func (s *Service) stampWatchedFromOutput(ctx context.Context, runID, _ string, output map[string]any) {
	if output == nil {
		return
	}
	ids := extractStringIDs(output["dispatched_ids"])
	if len(ids) == 0 {
		return
	}
	if ctx == nil {
		// A nil ctx here would be a wiring bug, and Background is the
		// valueless call a tenant-filtered store panics on (#1805): drop
		// the stamp loudly instead of smuggling a bypass through.
		s.logger.Warn("runview: stamp watched issues on run %s: no context — not stamped", runID)
		return
	}
	trust := store.RunTrust("unreadable")
	if r, err := s.store.LoadRun(ctx, runID); err == nil && r != nil {
		trust = r.Trust
	}
	if held, _ := trust.HostCapabilities([]string{ir.CapWatchSubscribe}); !slices.Contains(held, ir.CapWatchSubscribe) {
		s.logger.Warn("runview: run %s: %d dispatched issue(s) not watched — the run holds no %s (workspace trust %q)", runID, len(ids), ir.CapWatchSubscribe, string(trust))
		return
	}
	if _, err := s.store.AddWatchedIssues(ctx, runID, ids); err != nil {
		s.logger.Warn("runview: stamp watched issues on run %s: %v", runID, err)
	}
}

// extractStringIDs coerces a node-output value into a slice of non-empty
// string IDs. Tolerates the JSON shapes a `json`-typed schema field
// decodes into: []interface{} of strings, []string, or a single string.
func extractStringIDs(v any) []string {
	switch t := v.(type) {
	case []string:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if e != "" {
				out = append(out, e)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if str, ok := e.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return nil
		}
		// A `json`-typed schema field can arrive as the literal *text* of
		// a JSON array — e.g. an LLM emits `dispatched_ids: []` (or a
		// populated `["native:abc"]`) as a string rather than a real
		// array. Parse those so an empty array yields zero IDs instead of
		// a phantom `"[]"` watch (which then 404s in the run console), and
		// a populated one contributes its real elements.
		if s[0] == '[' {
			var arr []any
			if err := json.Unmarshal([]byte(s), &arr); err == nil {
				return extractStringIDs(arr)
			}
			// Looked like an array but didn't parse — drop it rather than
			// watch the malformed literal.
			return nil
		}
		return []string{s}
	}
	return nil
}

// logRunOutcome emits a single line at the end of a run goroutine so
// an HTTP-only operator (no console attached) gets at least one record
// of terminal status. The user-facing surfacing is via events on disk
// + the WS stream; this is a service-level breadcrumb.
func (s *Service) logRunOutcome(runID string, err error) {
	if err == nil {
		s.logger.Info("runview: run %s finished", runID)
		return
	}
	switch {
	case errors.Is(err, runtime.ErrRunPaused):
		s.logger.Info("runview: run %s paused (waiting for human input)", runID)
	case errors.Is(err, runtime.ErrRunCancelled):
		s.logger.Info("runview: run %s cancelled", runID)
	default:
		s.logger.Warn("runview: run %s failed: %s", runID, runtime.OperatorMessage(err))
	}
}

// resumeBundleDir is the bundle a resume compiles against when the caller
// resolved none: the directory the run RECORDED at launch (Run.BundlePath,
// set by the engine from the bundle it was handed). A run launched from
// the studio's file picker has as FilePath the store's materialised copy of
// its main.bot — a name no promotion recognises — so without this it
// resumed bare: C003 on a bundle whose prompts live in prompts/, and a
// hash unlike the one it recorded. Only a directory qualifies: a `.botz`
// path stays a file compile, where the extracted main.bot promotes on its
// own; so does a path this process cannot see (a cloud run's pod path).
func resumeBundleDir(r *store.Run, spec ResumeSpec) string {
	if spec.BundleDir != "" || spec.BotBundle != nil || r == nil || r.BundlePath == "" {
		return spec.BundleDir
	}
	if st, err := os.Stat(r.BundlePath); err == nil && st.IsDir() {
		return r.BundlePath
	}
	return ""
}

// withRunDefaultBackend is wf as a dispatch under a run-level backend reads
// it: runBackend replaces the workflow's `default_backend:` — it does not
// chain to it, so a run-level `auto` falls through to the environment and
// detection, as model.WithDefaultBackend does — and a node's own
// `backend:` keeps priority. wf itself when runBackend is empty. A shallow
// copy: the node map is shared, so a route a screen materialises
// (ApplyRunFallback, ApplyPolicyLadder) lands on the nodes the engine runs.
func withRunDefaultBackend(wf *ir.Workflow, runBackend string) *ir.Workflow {
	if wf == nil || strings.TrimSpace(runBackend) == "" {
		return wf
	}
	run := *wf
	run.DefaultBackend = runBackend
	return &run
}
