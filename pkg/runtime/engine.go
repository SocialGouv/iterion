// Package runtime implements the workflow execution engine.
// It walks the compiled IR graph node by node, persists outputs and
// artifacts via the store, evaluates edge conditions and loop counters,
// and emits lifecycle events. It supports both sequential execution and
// parallel fan-out/join patterns via a bounded branch scheduler.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/backend/recipe"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/deeplink"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/internal/appinfo"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/sandbox"
	"github.com/SocialGouv/iterion/pkg/scripthost"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/workspacetrack"
)

// tracerName is the OTel instrumentation name for runtime spans. The
// global tracer is a no-op until cmd/iterion configures a provider, so
// instrumentation here costs nothing in local mode and unit tests.
const tracerName = "github.com/SocialGouv/iterion/pkg/runtime"

// EnvOutputCorrectionBudget is the process-wide default for bounded schema
// correction. Launch surfaces can still override it with the engine option.
const EnvOutputCorrectionBudget = model.EnvOutputCorrectionBudget

func defaultOutputCorrectionBudget() int { return model.DefaultOutputCorrectionBudget() }

// ErrRunPaused is returned by Run or Resume when execution is suspended
// at a human node. This is not a failure — the run can be resumed via
// Engine.Resume.
var ErrRunPaused = errors.New("runtime: run paused waiting for human input")

// ErrRunCancelled is returned when a run is interrupted by context
// cancellation (e.g. SIGINT). Distinguished from failures so callers
// can handle cancellation gracefully.
var ErrRunCancelled = errors.New("runtime: run cancelled")

// ErrRunInterrupted marks a run cancelled by INFRASTRUCTURE — a cloud
// runner draining on deploy (lame-duck) or a lost lease heartbeat — rather
// than by operator intent. A caller requests it by cancelling the run
// context with this as the cause (context.CancelCause); the engine then
// writes failed_resumable (not cancelled) and emits a resumable run_failed
// event (not run_cancelled), so the run auto-resumes on a healthy pod
// instead of being dropped like a deliberate cancel. This single-sources
// the resumable-vs-terminal decision in the engine, next to the existing
// Canceled-vs-DeadlineExceeded split in handleContextDoneWithCheckpoint.
var ErrRunInterrupted = errors.New("runtime: run interrupted (resumable)")

// ErrDeliberateFailure marks a run that the WORKFLOW ended on purpose —
// it reached a `fail` node. It rides as the Cause of the RuntimeError
// failRunDeliberate returns, so a caller tests it with errors.Is, the
// shape every other stop-reason carve-out already uses.
//
// It exists for the cloud runner. A refusal is the one failure an
// automatic retry can never fix: the graph re-executes the same guard
// against the same inputs and refuses identically, so a redelivery is a
// pod and a sandbox spent to reach the same verdict — the pathology
// ErrBudgetExceeded's carve-out was added for. This one is worse, because
// a `resumable: true` refusal parks failed_resumable, which the runner's
// redelivery path otherwise reads as "synthesise a resume". Only a HUMAN
// changing something (a raised cap, a different --var) can change the
// verdict, so the delivery is ACKed and the run waits.
var ErrDeliberateFailure = errors.New("runtime: workflow refused deliberately (fail node)")

// ErrRunPausedOperator is returned when execution is suspended in
// response to a POST /api/runs/{id}/pause request — the operator
// asked for a soft pause (no cancellation) that resumes via the
// same checkpoint machinery as cancelled runs.
var ErrRunPausedOperator = errors.New("runtime: run paused by operator")

// ErrServerDraining is returned by the runview Service when Launch or
// Resume is called after the server has begun graceful shutdown. The
// HTTP layer translates this to 503 Service Unavailable.
var ErrServerDraining = errors.New("runtime: server draining")

// ErrUsageCapped is returned by the runview Service when the operator's
// subscription usage cap (pkg/usagecap) leaves no headroom to start new
// work. The HTTP layer translates it to 429 Too Many Requests — the run was
// refused by a quota, and the caller may retry once the window reopens
// (the error text says when). A run already claimed by a cloud runner takes
// the other road instead: it parks with a durable retry.
var ErrUsageCapped = errors.New("runtime: usage cap reached")

// NodeExecutor is the abstraction called by the engine to actually run a
// node (LLM call, tool invocation, etc.). The runtime itself is agnostic
// to the concrete implementation — tests supply stubs, production code
// plugs in real providers.
type NodeExecutor interface {
	// Execute runs the given node with the provided input and returns its
	// output. For terminal nodes (done/fail) this is never called.
	Execute(ctx context.Context, node ir.Node, input map[string]any) (map[string]any, error)
}

// OutputCorrector is an optional executor capability used after a node
// produced a schema-invalid output. The engine invokes it only for the
// bounded correction budget configured on the Engine. Implementations must
// return a new candidate payload and must not publish external side effects;
// artifact persistence and downstream edges happen only after validation
// succeeds.
type OutputCorrector interface {
	CorrectOutput(ctx context.Context, node ir.Node, output map[string]any, validationErr error) (map[string]any, error)
}

// OutputCorrectionUsage is optional accounting returned by a corrector that
// performs its own model call. The runtime folds it into the node's normal
// `_tokens`/`_cost_usd` metadata before budget enforcement.
type OutputCorrectionUsage = store.OutputCorrectionUsage

// OutputCorrectorWithUsage extends OutputCorrector for executors that can
// report the correction call's spend. Executors may implement either
// interface; the plain capability remains source-compatible and still keeps
// existing underscore metadata intact.
type OutputCorrectorWithUsage interface {
	CorrectOutputWithUsage(ctx context.Context, node ir.Node, output map[string]any, validationErr error) (map[string]any, OutputCorrectionUsage, error)
}

// The following minimal interfaces are optional extensions to NodeExecutor:
// the engine type-asserts the configured executor against each and, on a
// match, pushes the corresponding launch-time state in (workDir, repoRoot,
// resolved vars). Hoisted to package scope so the workspace-persist /
// runInitState / restoreRunEnv / pushExecutorVars paths share one
// declaration instead of redeclaring the same anonymous interface inline.

type workDirSetter interface{ SetWorkDir(string) }

type repoRootSetter interface{ SetRepoRoot(string) }

// scratchDirSetter receives the run's scratch READ ROOTS so the claw read
// tools accept them (#2650, narrowed by #2869): base is the shared project
// scratch (${PROJECT_SCRATCH_DIR}), run the run family's own subtree
// beneath it (${RUN_SCRATCH_DIR}), always a root, and shared reports
// whether base itself is a root too — only while the workflow still
// references it; false means the narrowed scope stands alone. Pushed from
// pushExecutorVars only, which every path reaches after e.repoRoot is
// settled AND after the sandbox decision — the values are keyed on the
// repo root and differ between host and container.
type scratchDirSetter interface {
	SetScratchDirs(base, run string, shared bool)
}

type varsSetter interface{ SetVars(map[string]any) }

// Engine executes workflows. It supports sequential execution and
// parallel fan-out via bounded branch scheduling.
type Engine struct {
	terminationWriteTimeout time.Duration
	resourceScope           *runResourceScope
	workflow                *ir.Workflow
	store                   store.RunStore
	executor                NodeExecutor
	logger                  *iterlog.Logger
	// seamWarnOnce keeps the "this executor cannot answer the seams
	// admission reads" warning to one line per engine: admission asks per
	// node, per branch, on every fan-out.
	seamWarnOnce   sync.Once
	onNodeFinished func(ctx context.Context, runID, nodeID string, output map[string]any)
	// workDirTemp is the throw-away directory defaultWorkDir created under
	// `go test` when the process cwd was the package directory (#1803);
	// releaseTempWorkDir removes it when Run or ResumeWithHostInputs returns.
	workDirTemp            string
	onEvent                func(evt store.Event)     // optional observer fired after every successful append
	recoveryDispatch       RecoveryDispatch          // optional; consulted on node execution failure
	workflowHash           string                    // SHA-256 of the .bot source, set via WithWorkflowHash
	workflowSource         string                    // .bot text at launch, set via WithWorkflowSource (else read from filePath)
	compiledMain           string                    // the main's key in compiledFiles, set via WithCompiledSources
	compiledFiles          map[string]string         // every file of the unit the launch compiled, by path from its root, set via WithCompiledSources
	executionContext       *store.ExecutionContext   // resolved launch/resume context contract, set via WithExecutionContext
	workspaceTracker       workspacetrack.Tracker    // iterion-owned workspace versioning; nil = disabled (see WithWorkspaceTracker)
	filePath               string                    // .bot source path stored verbatim as the launcher wrote it, set via WithFilePath; the sandbox bind-mount source absolutises at bundleResourceDir
	parentRunID            string                    // immediate parent run, set via WithParentRunID for nested executions
	runScratchOwner        string                    // run-family root ${RUN_SCRATCH_DIR} keys on, settled once per execution by runInitState/restoreRunEnv (#2869)
	trust                  store.RunTrust            // who wrote the code in this run's workspace, set via WithTrust
	repoSHAExpected        string                    // the commit the admission pinned, set via WithTrust
	botSourceTier          string                    // which bot-resolution tier served the launch (store.BotSourceTier*), set via WithBotSourceTier; the #1959 isolation floor reads it
	runnerPool             string                    // the sovereign pool the run is frozen to, set via WithRunnerPool
	contentBoundary        *store.RunContentBoundary // the frozen gateway stamp the run replays, set via WithContentBoundary
	parentNodeID           string                    // IR node id of the parent's subbot node that spawned this run, set via WithParentNodeID
	isolatedChild          bool                      // the parent's subbot node declared `isolated:` for this child, set via WithIsolatedChild
	preset                 string                    // in-source preset name selected at launch, set via WithPreset
	runName                string                    // deterministic human-friendly run label, set via WithRunName
	source                 *store.RunSource          // originating action metadata (dispatcher → issue ref), set via WithSource
	mergeInto              string                    // worktree finalization: FF target ("" = current branch, "none" = skip, or branch name); set via WithMergeInto
	branchName             string                    // worktree finalization: storage branch override ("" = iterion/run/<runID>, the stable key per #1366); set via WithBranchName
	mergeStrategy          string                    // worktree finalization: "squash" (default) or "merge" (FF); set via WithMergeStrategy
	autoMerge              bool                      // worktree finalization: when true, apply mergeStrategy at end of run; otherwise leave merge_status=pending for UI; set via WithAutoMerge
	modelOverrides         []store.RunModelOverride  // launch-time per-node/-group model/backend pins, persisted display-only on the run so the studio Overview shows what it launched with; set via WithModelOverrides
	launchModelOverrides   []store.RunModelOverride  // the launch's own raw override rows, before the routing policy folded in, persisted for the subbot children of the run's tree; set via WithLaunchModelOverrides
	llmRoutePolicy         *store.RunLLMRoutePolicy  // the routing-policy snapshot the run's tree froze at launch, persisted on the run doc (a subbot child records its root's); set via WithLLMRoutePolicy
	routingPolicy          *store.RoutingPolicy      // launch-frozen outcome contract, persisted on the run doc (same replay-from-doc doctrine as the model pins); set via WithRoutingPolicy
	budgetAsk              *ir.BudgetOverrides       // the operator's launch-time budget ask, persisted verbatim on the run doc as the resume path's replay source (same doctrine as the model pins); set via WithBudgetAsk
	validateOutputs        bool                      // when true, reject runtime schema mismatches instead of warning
	toolStdoutWrapped      bool                      // the output-validation dial's explicit off: a tool recipe's non-JSON stdout under `output:` is wrapped as {"result": …} instead of failing the node
	outputRefsOwed         bool                      // a tool body reading an output field its producer declared and did not supply fails the node before the body runs; off renders the hole (EnvOutputRefs)
	outputCorrectionBudget int                       // bounded invalid-output correction calls per node invocation
	// parallelSaveWindow coalesces routine fan-out boundary checkpoints into
	// one durable write per window (#561); zero keeps the legacy synchronous
	// one-write-per-boundary behaviour. Immediate writes — branch completion,
	// pause, spend, abandoned resume — bypass the window in both modes.
	parallelSaveWindow time.Duration
	forceResume        bool // when true, skip workflow hash check on resume
	acceptScratchLoss  bool // when true, a resume goes on although its scratch does not travel (WithAcceptScratchLoss)
	// resumeRunCheck judges the run Resume loads by ID before any step of
	// the resume acts on it (WithResumeRunCheck); nil checks nothing.
	resumeRunCheck func(*store.Run) error
	// scratchBankHeld stops the current sandbox's teardown from banking its
	// scratch: set when restoring the bank failed, so a partial scratch
	// never replaces the bank a later resume will retry (ADR-106). Each
	// sandbox starts without it (startSandbox).
	scratchBankHeld          bool
	scratchBankRetryPause    time.Duration                        // first pause between the teardown's banking attempts; zero is scratchBankRetryPauseDefault
	pendingForsake           map[string]any                       // the lineage forsake a lone resume of a child records once it runs (recordPendingForsake)
	recordWriteLimit         time.Duration                        // the budget of a record a resume decides from (recordWriteBudget); zero is scratchBankRecordBudget
	recordRetryPause         time.Duration                        // first pause between tries at writing a record a resume decides from (emitRecord); zero is recordRetryPauseDefault
	expectedResumeStatus     store.RunStatus                      // optional exact CAS source status for a durable host action
	resumeReceiptID          string                               // durable host action correlation stamped on run_resumed
	resumeCause              store.AttemptCauseKind               // the trigger's cause for this resume (WithResumeCause); "" = the claim path's own
	pendingAttemptCause      *store.AttemptCause                  // the cause of the attempt the event being emitted opens (markResumed), before any scrubbing
	onResumeClaimed          func()                               // called once when a resume claims the run (WithOnResumeClaimed)
	onResumeAdmitted         func()                               // called once when a resume is past its refusals (WithOnResumeAdmitted)
	queuedAttempt            time.Time                            // the publication of the delivery a queued resume claims for (WithQueuedAttempt)
	legacyDigestAccepted     bool                                 // the run recorded the bare digest of its bundle's main.bot from before the promotion; accepted, with the artifacts it published under that revision
	artifactContractsChecked bool                                 // caller already ran the synchronous contract gate for this in-process resume
	artifactResumePreflight  *ArtifactResumePreflight             // same-run snapshot from the synchronous in-process resume boundary
	workDir                  string                               // working directory for subprocesses + PROJECT_DIR expansion; defaults to os.Getwd() at Run() time
	runEnv                   []string                             // project-specific child environment snapshot
	workDirDelegated         bool                                 // true when workDir was handed to the engine explicitly (WithWorkDir) — the gate for adopting a linked-worktree workspace as a managed baseline; a defaulted CWD never grants finalization authority
	repoRoot                 string                               // source-of-truth repo root (project_root memory + ${PROJECT_MEMORY_DIR} expansion); empty until runRun resolves it
	containerWorkspace       string                               // when sandbox is active, the in-container path the host workDir is bind-mounted to (e.g. "/workspace"); used to remap ${PROJECT_DIR} so prompts and tool nodes see paths the in-container processes can actually open
	workspaceIntegrity       WorkspaceIntegrity                   // sandbox-side HEAD captured at teardown for export-based drivers (zero when not applicable); read via SandboxWorkspaceIntegrity after Run/Resume returns
	attachmentsContainerDir  string                               // in-container path the run's attachments dir is bind-mounted or copied at; empty when nodes must read them from the host (no sandbox, degraded sandbox, or a driver that drops host binds). Authoritative only once sandboxSettled is true
	attachmentsLocalDir      string                               // on a store with no filesystem root: the per-run directory the engine materialised the attachments into before the sandbox (materializeAttachments) — the bind or seed source, and the path nodes open when they run in this process; removed with the sandbox
	sandboxSettled           bool                                 // true once startSandbox has run: attachmentsContainerDir is then a FACT, not a forecast. Before that, attachmentPath falls back to a pre-flight prediction (the resume path resolves file answers before the bootstrap)
	sandboxOverride          string                               // CLI/Launch-level sandbox mode override; "" means "no override" (workflow + global default win); set via WithSandboxOverride
	sandboxDefault           string                               // global ITERION_SANDBOX_DEFAULT value snapshot; set via WithSandboxDefault
	sandboxDefaultImage      string                               // image ref used as fallback when sandbox: auto and no .devcontainer/devcontainer.json is found; "" lets the runtime pick the built-in pinned to the iterion version; set via WithSandboxDefaultImage
	sandboxDrivers           map[string]sandbox.DriverConstructor // the driver set the factory selects from; nil = the shipped registry (registry.Default()). Set via WithSandboxDrivers — the seam a composition test uses to drive a REAL sandbox lifecycle against a driver it controls
	sandboxHostStateOverride string                               // CLI/Launch-level override for sandbox.host_state ("auto"|"none"|""); set via WithSandboxHostStateOverride
	sandboxHostStateDefault  string                               // global ITERION_SANDBOX_HOST_STATE snapshot; set via WithSandboxHostStateDefault
	loopBudgetGuardOverride  string                               // CLI/Launch-level loop_budget_guard override ("on"|"off"|""); highest precedence, above the workflow block; set via WithLoopBudgetGuard
	repoDevboxOverride       string                               // CLI/Launch-level repo_devbox override ("on"|"off"|""); highest precedence, above the workflow block; set via WithRepoDevbox
	attachmentPromote        AttachmentPromoteFunc                // optional: invoked after CreateRun to materialise attachments
	bundle                   *bundle.Bundle                       // optional: bundle backing this run; nil for a plain .bot run AND for a bot run whose bundle is not in hand — pkg/runner/loop.go resolves none when the bot id does not resolve or its directory fails to open (both warn "skills not mirrored"), and none at all, silently, when ITERION_BOTS_PATH is unset. A nil here is "no bundle in hand", never "this run has no bot": what the run IS lives on its document (store.Run.BotID)
	contributions            *Contributions                       // optional: pre-resolved plugin/library skills (cloud runner pods have no iterion home); nil = resolve locally. Set via WithContributions
	contributionsUnresolved  bool                                 // dispatch arrived without the payload: the ambient declaration is unverifiable (WithContributionsUnresolved); local CLI runs never set it
	pauseSignal              <-chan struct{}                      // optional: closed by Service.Pause to request a soft pause at the next safe boundary; nil disables operator pause
	overrideCh               <-chan *OverrideMsg                  // optional: live-steering commands drained at the same safe boundary (see override.go); nil disables steering
	dailyCap                 *DailyCapGuard                       // optional: per-(store, UTC-day) spend cap; nil disables it. Set via WithDailyCap
	callbackURL              string                               // optional: run-completion webhook target persisted on the run; set via WithCallback
	callbackToken            string                               // optional: opaque correlation token echoed in the completion payload; set via WithCallback
	callbackAnswerNode       string                               // optional: node whose latest artifact holds the run's final answer; set via WithCallback
	boardMCPHandler          http.Handler                         // optional: serves the board MCP routes; when set + a sandbox is active, a per-run gateway-reachable listener is started so sandboxed board-cap nodes can write the operator's board (C082). Set via WithBoardMCP; nil disables sandboxed board-emit (CLI runs with no server).
	boardMCPConnectors       bool                                 // boardMCPHandler also serves /api/v1/mcp/connectors (the server's mux does, the cloud runner pod's does not — #2632); gates the connector endpoint handed to the executor
	subbotRunner             SubbotRunner                         // optional: host-supplied closure that compiles + runs a child .bot for a `subbot` node. nil → subbot nodes hard-error (the runtime can't compile a child itself — import cycle with runview). Set via WithSubbotRunner.
	simulation               Simulation                           // a dry run's answers to the waits on the world; zero for every production engine. Set via WithSimulation.
	sandboxRunObserver       func(sandbox.Run)                    // optional: invoked with the live sandbox Run right after it starts, so the host (cloud runner) can drive mid-run file-secret refresh against the driver's SecretFileRefresher. nil disables it. Set via WithSandboxRunObserver.
	sharedSandbox            *SharedSandbox                       // optional: a PARENT run's live sandbox this engine executes in, instead of starting its own (a subbot child). Set via WithSharedSandbox; nil = this engine decides its own sandbox.
	// Warm pauses (ADR-183, warm_hold.go): the holder a warm-eligible pause's
	// sandbox is offered to, the pause noted for that offer, the held sandbox
	// this engine adopts instead of starting one (and whether it did), and the
	// in-place binding of a warm continuation.
	warmHolder               WarmHolder
	warmPause                *warmPause
	adoptedSandbox           *HeldSandbox
	sandboxAdopted           bool
	inPlace                  *InPlaceResume
	activeShare              *SharedSandbox     // the facts of the sandbox this run executes in (own or shared), handed to subbot children through SubbotRequest.ParentSandbox; nil when the run has no sandbox
	answersBell              answersDoorbell    // in-process fast-path waking await_answers nodes when an async interaction is answered (ADR-081); rung via NotifyInteractionAnswered
	extraSkills              []string           // operator-added skills, additive to the workflow
	extraSkillsOrigin        string             // flag, env, or resume
	permissionOverride       string             // persisted run-level tool gate choice
	codemodeOverride         string             // persisted launch-time codemode choice (ADR-165)
	codemodeBoundsOverride   *scripthost.Limits // persisted launch-time codemode bounds raise
	activeResumePauseHandoff string             // fence of the locally claimed pause handoff
	resumePauseBudget        *store.ResumePauseBudget
	resumeCodemodeQueuedAt   time.Time                   // exact queued marker for a published quota restatement
	resumeCodemodeQuota      store.CodemodeScratchLimits // explicit quota-only restatement for the resume claim
	botOrigin                *store.BotOrigin            // workflow code provenance, distinct from the triggering action
	delegation               *store.RunDelegation        // optional host-owned worker linkage
	worktreeBaseCommit       string                      // explicit verified base for delegated worktrees
	budgetOverrides          *store.RunBudgetOverrides   // raw launch/resume budget intent, persisted for every later engine rebuild

	// activeBudget points at the SharedBudget of the run currently
	// executing in this engine, published atomically by newRunState so an
	// out-of-band observer (the runview/runner active-duration stamping
	// callback) can read the run's monotonic active elapsed without
	// locking the run loop. nil until a run starts, and whenever the
	// workflow declares no budget (then ActiveElapsed returns 0 and the
	// studio falls back to the wall-clock display for that run). One run
	// per engine, so a single slot suffices.
	activeBudget atomic.Pointer[SharedBudget]
	// budgetClock, when set, is the clock of every run budget this engine
	// builds — only tests set it, to advance a run's age by hand.
	budgetClock func() time.Time
	// resumeClaimGuard checks the run every resume claim is about to claim
	// from, before any write of the claim (WithResumeClaimGuard).
	resumeClaimGuard func(ctx context.Context, run *store.Run) error
	// onResumablePark is called after the engine's park writes on its own
	// run (WithOnResumablePark).
	onResumablePark func(ctx context.Context, code store.FailureCode, returned error)
}

// ActiveElapsed returns the monotonic active time consumed by the run
// currently executing in this engine, or 0 when no run is active or the
// workflow declares no budget. The value comes from the run's
// SharedBudget, on its clock — time.Now outside tests, so CLOCK_MONOTONIC
// via startedAt: OS-suspend time is
// EXCLUDED (the monotonic clock freezes while the machine sleeps), long
// LLM thinking IS counted, and prior active time is preserved across
// resume (Restore shifts startedAt back). This is the engine-
// authoritative active-duration source the studio surfaces via
// Event.ActiveMs, replacing the wall-clock event-window derivation that
// miscounted suspend. Safe for concurrent use.
func (e *Engine) ActiveElapsed() time.Duration {
	b := e.activeBudget.Load()
	if b == nil {
		return 0
	}
	_, _, _, elapsed, _, _, _ := b.Snapshot()
	return elapsed
}

// SubbotRequest is the payload a SubbotNode hands to the host-supplied
// SubbotRunner: the child .bot source, the resolved input vars, and the
// parent linkage so the runner can record a child run tied to the parent.
type SubbotRequest struct {
	// OnChildAttached records a reused child through the engine event sink,
	// including the live observer. Direct callers may leave it nil.
	OnChildAttached func(childRunID string) error
	Source          string // child .bot path/ref (relative to the parent workdir)
	// ParentSandbox is the live sandbox the PARENT run executes in, nil when
	// it has none. A child must execute in it — not in a sandbox of its own:
	// on a copy-based driver (kubernetes) a second pod is a second copy of
	// the workspace, and the child's commits die with that pod while the
	// parent re-judges an unchanged tree (measured on the first cloud
	// subbot). On a bind-mount driver (docker) a second container happened
	// to share the tree; sharing the parent's makes the two drivers agree.
	ParentSandbox *SharedSandbox
	Vars          map[string]any // resolved `with:` mappings + `_lease_<resource>` instance ids
	ParentRunID   string
	NodeID        string
	// ReattachKey uniquely identifies THIS execution of the subbot node
	// (node id + loop-iteration path + fan-out branch id) so the runner can
	// persist the child run id under it on the parent and, on a resumed
	// re-execution, re-attach to that in-flight/finished child instead of
	// spawning a fresh one. Stable across resume (branch ids are
	// deterministic), unique per concurrent execution (branch id
	// disambiguates fan-out) and per loop iteration (iteration path
	// disambiguates loops). Mongo-field-safe (no '.'/'$'). Empty disables
	// re-attach (the runner always spawns fresh).
	ReattachKey string
	// WorkDir is the parent engine's EFFECTIVE working directory at the moment
	// the subbot node runs — not the one it was launched with. Under the
	// default `worktree: auto` the engine swaps its workDir for a fresh per-run
	// worktree (engine_run.go), so a runner that reused the launch-time path
	// would point the child at a checkout holding none of the parent's work,
	// including anything the parent committed. Advisory: empty means "the host
	// decides".
	WorkDir string
	// Isolated carries the subbot node's `isolated:` assertion — the child
	// confines every write to its own run store or its own worktree, never to
	// the parent's shared workspace. The runner hands it to the child engine
	// (WithIsolatedChild): it is what keeps the worktree `worktree: auto`
	// gives the child instead of lending it the parent's tree, and the
	// parallel fan-out this same flag admits only overlaps while each child
	// owns a tree of its own.
	Isolated bool
	// AutoMerge carries the subbot node's `auto_merge:` intent: the child's
	// own workflow completion lands its banked branch. The host wires it
	// into the child engine (WithAutoMerge), whose run doc then records it.
	// The child acts on the intent through its OWN worktree finalization and
	// through nothing else — a subbot child is never banked, so a recorded
	// intent with FinalBranch empty is dead. Meaningful only on an isolated
	// child (the compile refuses it elsewhere): a child in the parent's
	// workspace has no finalization of its own, and the launch refuses the
	// three shapes that leave the child without a worktree to finalize — a
	// child whose own workflow renounces it (`worktree: none`), a
	// deployment whose run store has no filesystem root, where every child
	// runs in place, and a parent whose live sandbox the child adopts (the
	// sandbox mounts one workspace whatever the child declares)
	// (RefuseUnlandableSubbotLanding).
	AutoMerge bool
	// MergeInto / MergeStrategy carry the subbot node's landing target and
	// strategy ("current" default, "none", or a branch; "squash" default or
	// "merge"). Wired into the child engine beside AutoMerge.
	MergeInto     string
	MergeStrategy string
}

// RefuseUnlandableSubbotLanding refuses a landing intent the child cannot
// act on. Three shapes are dead the same way. A child whose worktree mode is
// anything but the canonical `auto` — the declared `worktree: none`, an
// unset or foreign value — runs in place: the engine builds a child
// worktree for `worktree: auto` and nothing else (engine_run's decisive
// arm), so the guard mirrors that predicate rather than matching the
// author's vocabulary alone. On a deployment whose run store has no
// filesystem root (the cloud plane) every `worktree: auto` child runs in
// place in its parent's workspace clone too, because there is nowhere
// durable to host a per-run worktree. And a child that adopts its parent's
// live sandbox (ParentSandbox carrying a started Run) runs in place as
// well, whatever its own workflow declares: the sandbox mounts ONE
// workspace tree, which overrides `isolated:` (worktree.go's
// runsInParentWorkspace) — the same decisive arm reads that predicate
// before it reads the worktree mode, so the guard reads it first too. No
// shape has a bank for the child either (the bank serves queue-delivered
// runs only, a child rides its parent's delivery), so the armed intent
// sits on the run doc with FinalBranch empty and the instance's outcome
// router declines it before the claim on every sweep, in silence. C329
// refuses the same dead intent at the parent's compile for a child without
// `isolated:`; this closes the hole one level down, which only the child
// launch sees: the parent's compile never reads the child .bot, and the
// plane is the host's fact. Every child-launch host calls it right after
// the child compiles and before any child run is recorded, passing its
// store's root (empty = the cloud plane) — the CLI runner `iterion run`
// and `iterion resume` share (pkg/cli), the dispatcher daemon's direct
// engine path (pkg/dispatcher), the studio's in-process runner
// (pkg/runview) and the queue runner (pkg/runner).
func RefuseUnlandableSubbotLanding(req SubbotRequest, childWorktreeMode, childStoreRoot string) error {
	if !req.AutoMerge {
		return nil
	}
	if req.ParentSandbox != nil && req.ParentSandbox.Run != nil {
		// The parent's live sandbox is shared with this child: it mounts
		// one workspace tree whatever the child declares, so no worktree
		// mode gives the child a finalization of its own — refuse before
		// the child-declaration arms, whose remediation would be false
		// advice under the shared sandbox.
		return fmt.Errorf("the parent run's live sandbox is shared with this child — it mounts one workspace whatever the child declares, so the child runs in place in the parent's tree, has no worktree finalization of its own to land from and no bank ever writes a subbot child's branch, so the auto_merge intent would sit on the run doc unfired forever; drop the landing fields — the child's commits reach the forge through the parent run's own landing")
	}
	if childWorktreeMode == "none" {
		return fmt.Errorf("the child workflow declares `worktree: none` — a child without a worktree of its own has no finalization to land from and no bank ever writes a subbot child's branch, so the auto_merge intent would sit on the run doc unfired forever; drop the landing fields, or remove `worktree: none` so the child owns a worktree")
	}
	if childStoreRoot == "" {
		// The cloud plane: a run store with no filesystem root runs every
		// `worktree: auto` child in place (the per-run workspace clone is
		// already the isolation), and no bank ever writes a subbot child's
		// branch — banking serves queue-delivered runs only, and a child
		// rides its parent's delivery. Same dead intent, refused while the
		// host still knows the plane.
		return fmt.Errorf("this deployment's run store has no filesystem root (the cloud plane) — the child runs in place in its parent's workspace, has no worktree of its own to finalize and no bank ever writes a subbot child's branch, so the auto_merge intent would sit on the run doc unfired forever and the instance's outcome router would decline it in silence on every sweep; drop the landing fields — the child's commits reach the forge through the parent run's own landing — or launch the child as its own run when an independent landing is wanted")
	}
	if childWorktreeMode != "auto" {
		// Unset or foreign over a rooted store: the compile canonicalizes
		// the mode (empty resolves to `auto`, C142 refuses the rest), so a
		// value here names a child the engine will run in place — the
		// guard reads the engine's own predicate and lets no mode outside
		// it pass.
		return fmt.Errorf("the child's worktree mode is %q, not `auto` — the engine builds a child worktree only for `worktree: auto`: a child without a worktree of its own has no finalization to land from and no bank ever writes a subbot child's branch, so the auto_merge intent would sit on the run doc unfired forever; drop the landing fields, or give the child `worktree: auto`", childWorktreeMode)
	}
	return nil
}

// SubbotRunner compiles and runs a child .bot as a nested run and returns its
// terminal output (mapped to outputs.<subbot>.<field>). Wired by the CLI /
// runview layer where compiling + running a child engine is possible.
//
// The callback receives the parent's original invocation context. A custom
// launcher must explicitly prepare the new child's identity and format before
// building its executor or calling Engine.Run; passing this context directly
// to a different run ID is refused. runview.PrepareSubbotInvocation implements
// the child-birth handoff for adapters outside this package. Keep the original
// parent context for parent events such as OnChildAttached. A format binding
// is not an execution grant; parent accounting/ownership must not be inherited.
type SubbotRunner func(ctx context.Context, req SubbotRequest) (map[string]any, error)

// New creates a new Engine for a raw workflow.
func New(wf *ir.Workflow, s store.RunStore, exec NodeExecutor, opts ...EngineOption) *Engine {
	// A corrector is an optional executor capability. Keeping a small default
	// budget makes the safety feature effective for capable production
	// executors while preserving legacy fail-fast behaviour for executors that
	// do not implement OutputCorrector. WithOutputCorrectionBudget(0) disables
	// it explicitly.
	validation := outputValidationFromEnv()
	e := &Engine{workflow: wf, store: s, executor: exec, validateOutputs: validation == outputValidationStrict, toolStdoutWrapped: validation == outputValidationOff, outputRefsOwed: defaultOutputRefsOwed(), outputCorrectionBudget: defaultOutputCorrectionBudget(), parallelSaveWindow: defaultParallelSaveWindow()}
	for _, opt := range opts {
		opt(e)
	}
	e.installLogRedactor()
	// `run.url` renders empty when the deployment's public origin is unusable,
	// and a bot then publishes its run id with no link. That is the safe
	// behaviour, not a silent one: the reason is said HERE, the first place a
	// logger exists — a typo in ITERION_PUBLIC_URL is an operator's mistake to
	// read, never a link that quietly went missing. Once per engine, so once
	// per run and once per subbot child (pkg/runner builds one each), never
	// per node.
	if _, err := deeplink.PublicOrigin(); err != nil && e.logger != nil {
		e.logger.Warn("run.url resolves empty, so a bot publishing on a forge will print its run id without a link: %v", err)
	}
	return e
}

// NewFromRecipe creates a new Engine by applying a recipe's presets onto
// the given workflow. The recipe merges preset variables, prompt overrides,
// and budget limits, producing a self-contained execution unit.
func NewFromRecipe(r *recipe.RecipeSpec, wf *ir.Workflow, s store.RunStore, exec NodeExecutor, opts ...EngineOption) (*Engine, error) {
	applied, err := r.Apply(wf)
	if err != nil {
		return nil, fmt.Errorf("runtime: apply recipe %q: %w", r.Name, err)
	}
	return New(applied, s, exec, opts...), nil
}

// runState holds the mutable runtime state passed through the execution loop.
//
// CONCURRENCY CONTRACT (no mutex by design — ownership, not exclusion):
// the main execution-loop goroutine is the SINGLE WRITER of every
// unsynchronized field (outputs, artifacts, loopCounters, vars,
// costUSDTotal, ...). Parallel fan-out branches never touch them:
//   - branches receive deep COPIES of outputs/artifacts
//     (fanOutPlan.parentOutputs via copyOutputs) and write only into
//     their own branchResult; the merge back into rs happens
//     mono-thread in processConvergence after collection;
//   - the explicitly synchronized exceptions are budget
//     (SharedBudget, internal mutex), events (runEvents, internal
//     mutex) and resourceSemaphores (channels).
//
// Two rules keep this sound — breaking either introduces a silent data
// race the compiler cannot catch:
//  1. never write an unsynchronized rs field from a branch goroutine;
//  2. fields branches READ through the resolution scope (loopCounters,
//     vars, runInputs) must not be mutated by the main loop while a
//     fan-out is in flight — INCLUDING an abandoned branch that
//     outlives its fan-out (collectBranches' grace-period escape), so
//     the constraint extends until the run ends, not just until the
//     collector returns. TestFanOutAbandonedBranchDoesNotRaceRunState
//     exercises that window under -race.
type runState struct {
	correctionAccounts   *correctionAccounts
	correctionInvocation *correctionInvocation
	// ctx is the per-run context. Stored on runState (despite the
	// usual "no context in struct" rule) because helpers.go threads
	// `rs *runState` deeply through emit/failRun*/checkpoint paths
	// where adding ctx to every signature would 80+ call sites with
	// no semantic gain — the lifetime of rs IS the lifetime of ctx.
	// Set in Run() before execLoop().
	ctx           context.Context
	runID         string
	codemodeState model.CodemodeState
	runInputs     map[string]any
	vars          map[string]any
	outputs       map[string]map[string]any
	// inheritedOutputs is the immutable outer/trunk output snapshot visible
	// to a branch. Branch-local outputs remain in outputs; contract dependency
	// collection consults both to mirror the scope used to build node input.
	inheritedOutputs map[string]map[string]any
	artifacts        map[string]map[string]any // publish name → output
	// artifactOwners tracks logical value ownership independently from exact
	// physical provenance. Report/legacy fallbacks need this so rewind/fork can
	// invalidate stale values without emitting an unverified dependency.
	artifactOwners map[string]string
	// artifactRevisions is the physical producer/version of the value in
	// artifacts. It must travel with that value through branches and checkpoints:
	// publish names are not unique and version counters are allocator cursors.
	artifactRevisions map[string]store.ArtifactRevisionRef
	loopCounters      map[string]int
	// loopOverrides holds the live-steering iteration grants (bump_loop):
	// loop name → extra iterations added to the loop's resolved max.
	// Written only by the execution-loop goroutine (applyOverride) and
	// re-seeded at resume from Run.LoopOverrides. nil until first bump.
	loopOverrides map[string]int
	// permissionGrants accumulates the `allow always` rules earned at a
	// permission-gate pause, keyed by the node that earned them and
	// ordered by grant. Every pause is resumed by a fresh engine with a
	// fresh runState, so a grant that lived only in the node input
	// reached exactly ONE re-invocation and then vanished — the operator
	// re-authorized the same tool at every pause while the runtime told
	// them it had been added "for the rest of this run". Re-seeded at
	// resume from Run.PermissionGrants. Per node, never run-wide: an
	// allow rule outranks the mode default, so a shared set would let an
	// approval on a permissive node unlock one that declared
	// `permission: deny`.
	permissionGrants map[string][]string
	// loopPreviousOutput holds the snapshot of the source node output from
	// the PREVIOUS traversal of a given loop's edge — i.e., one iteration
	// behind the current one. Workflows reference it as
	// {{loop.<name>.previous_output[.field]}}; in the very first iteration
	// of a loop the value is nil. The snapshot is rotated through
	// loopCurrentOutput on each traversal to preserve the one-iteration lag.
	loopPreviousOutput map[string]map[string]any
	loopCurrentOutput  map[string]map[string]any // staging slot for the next iteration's "previous"
	// loopProgressSig / loopStaleness drive the unbounded-loop liveness monitor:
	// the last-seen progress signature (a hash of the source output) per loop,
	// and how many consecutive crossings it has been unchanged. Reset when the
	// signal changes or the loop is re-entered. Not persisted across resume —
	// a resumed run simply starts its stall window fresh.
	loopProgressSig map[string]string
	loopStaleness   map[string]int
	// loopBudgetMarks prices one iteration of each loop: what the run had
	// consumed, per enforced budget dimension, when that loop was entered
	// or last crossed its back-edge. Persisted on the checkpoint, so a
	// resumed run keeps measuring across the pause.
	loopBudgetMarks map[string]loopBudgetMark
	// loopBudgetSizes samples each sized_by loop's work signal at the
	// moment its mark is taken — the denominator of the proration the
	// next crossing's pricing applies (#2677). Lazily allocated: loops
	// without the clause never touch it. Persisted beside the marks.
	loopBudgetSizes map[string]float64
	// branchLocal disables predictive loop pricing against the shared run
	// budget. Concurrent sibling spend cannot price one branch's iteration;
	// the shared 90% pre-exec and hard limits remain authoritative.
	branchLocal bool
	// correctionScope distinguishes otherwise-identical node invocations in
	// concurrent fan-out branches. It is immutable for a branch runState and
	// empty on the trunk.
	correctionScope string
	// enclosingLoopCounters is the immutable trunk loop path at fan-out
	// entry. Branch-local counters remain private in loopCounters; execution
	// identity and model iteration compose both maps.
	enclosingLoopCounters map[string]int
	// enclosingLoopPreviousOutput is the trunk (or outer-branch) snapshot
	// of {{loop.<name>.previous_output}} at fan-out entry. It is not
	// persisted on the branch cursor: C244 already forbids a branch-local
	// loop from reusing an enclosing name, so resolvers compose this map
	// with the branch-private loopPreviousOutput without collision.
	enclosingLoopPreviousOutput map[string]map[string]any
	roundRobinCounters          map[string]int
	// selectedIncoming records, per destination node, the incoming edges
	// routing actually selected for the current visit of that node. Fan-out
	// branches keep a private copy on branchResult so concurrent writers
	// cannot race this map; the trunk copies the join union at
	// processConvergence. Re-seeded at resume from Checkpoint.SelectedIncoming.
	selectedIncoming map[string][]store.IncomingEdge
	// settledIncoming records, per convergence node, the edges a fan-out
	// invocation stabilized on whose source produced no output — every
	// branch failed, or the collection fanned over was empty. Kept apart
	// from selectedIncoming because a join may be a loop head, whose
	// selection the back-edge REPLACES on re-entry; the floor is a
	// forward-pass base that has to survive that. Re-seeded at resume from
	// Checkpoint.SettledIncoming.
	settledIncoming map[string][]store.IncomingEdge
	// parallel is non-nil while the trunk is parked on a fan-out router.
	// Branch goroutines mutate it only through its mutex-protected helpers;
	// the trunk clears/replaces it at router invocation boundaries.
	parallel *parallelExecutionState
	// events is the run-scoped reliable event registry backing the emit/wait
	// node primitives (ADR-051). Sticky: a wait that arrives after the emit
	// still observes it. Distinct from the lossy cross-run pkg/eventbus.
	events                    *runEvents
	artifactVersions          map[string]int
	nodeSessions              map[string]store.NodeSessionSlot
	pauseSessionRef           string // in-flight CLI ask_user pack (ADR-089)
	delegateHandoffRun        *store.Run
	delegateHandoffCheckpoint *store.Checkpoint // original delegate envelope until the successor is durable
	// sessionLedger records the background work a CLI session's processes
	// lost, per session id (delegate.SessionLedger). One
	// ledger per run, shared by the trunk and every branch — its entries are
	// keyed by session id, which no two items share — persisted in each
	// checkpoint and restored on resume.
	sessionLedger *delegate.MemorySessionLedger
	// lastGraceNode/lastGraceDim dedupe the budget_exit_grace event: the
	// pre-exec check and the post-resource-wait duration gate can route
	// the SAME overrun through graceOrFailBudget at one node boundary,
	// and the audit trail must record one deliberate grace per
	// (node, dimension), not one per checkpoint that happened to look.
	lastGraceNode string
	lastGraceDim  string
	// gateAnchors memoises the review-gate anchor of each (node, iter), so
	// the companion and the human are handed the SAME range: the companion
	// runs before the pause, and re-capturing at pause time would move the
	// head under it.
	gateAnchors map[string]int
	// lastWorkspaceSnapshot is the workspacetrack snapshot id capturing
	// the workspace as the previous node boundary left it. Same role as
	// lastSnapshotCommit, for the tracker-backed path.
	lastWorkspaceSnapshot string
	// lastSnapshotCommit is the commit capturing the workspace as the
	// previous node boundary left it, or "" meaning UNKNOWN (run start,
	// resume, or just out of a special dispatch that may have mutated the
	// tree). When it is known, the next node's pre-boundary marker aliases
	// it, so recording "state before node N" costs one update-ref instead
	// of a second index walk. Written and read only on the main execution
	// path (fan-out branches never snapshot — workspace safety admits a
	// single mutating branch), so it needs no lock.
	lastSnapshotCommit string
	// preMarked deduplicates markPreNodeBoundary per (node, loopIter):
	// several dispatch paths bracket the same node — execLoop brackets
	// every isSpecialDispatch kind, and execSpecialNode / the human-node
	// path bracket it again. A second call is pure duplicated work (the
	// same tree, hence the same ref target), but when lastSnapshotCommit
	// is UNKNOWN each one runs a full `git add -A` index walk and leaves
	// an orphan commit object. Same-key entries are dropped; a later loop
	// iteration carries a different key and re-marks.
	preMarked map[string]bool
	// stopCaptured deduplicates captureStopBoundary per (phase, node,
	// loopIter), for the same reason preMarked exists one field up: a
	// single failure travels through several checkpoint-aware handlers
	// (a node error surfaces at execLoopAfterExec, is returned, and the
	// caller hands the same *RuntimeError to failRunErrWithCheckpoint
	// again), and each pass would otherwise re-walk the workspace on the
	// failure path — the one place a run is least able to afford it.
	// Same tree, hence the same snapshot; only the walk is duplicated.
	stopCaptured map[string]bool
	// resumed marks a runState rebuilt by a RESUME, and is cleared by the
	// first workspace boundary that consumes it. That boundary is the one
	// closing the interval in which the run was stopped — the only
	// interval a scoped rewind can prove is not the run's own work.
	resumed bool
	budget  *SharedBudget // shared across branches, nil if no budget

	// startedAt is when this run state was built — the fallback clock for
	// `{{run.elapsed_seconds}}` on a workflow that declares no `budget:`
	// block and therefore has no SharedBudget to measure against. When a
	// budget IS declared, its own monotonic startedAt is authoritative
	// (it is shifted back on resume, so elapsed spans the whole run).
	startedAt time.Time

	// resourceSemaphores holds one buffered channel per declared workflow
	// resource, pre-seeded with its tokens and shared by reference across all
	// branches so contention is global. A node that declares `needs: <resource>`
	// pops a token before running and pushes it back after (even on failure) —
	// bounding e.g. concurrent Godot sessions WITHOUT a global parallelism cap.
	// Token values: the empty string for the counting form (`godot: 5` → 5
	// anonymous tokens), or the member ids for the lease form (`godot: [s1,s2]`
	// → each acquire leases one distinct id, surfaced to the node as `_lease`).
	// nil when no resources declared.
	resourceSemaphores map[string]chan string

	// costUSDTotal is the run's cumulative LLM spend (sum of per-node
	// _cost_usd), tracked independently of `budget` so the daily spend
	// cap works even when the workflow declares no per-run budget. Read
	// and incremented on the post-exec path (recordAndCheckBudget);
	// recorded into the shared daily ledger via Engine.dailyCap.
	costUSDTotal float64

	// nodeAttempts counts prior failed attempts per (nodeID, ErrorCode)
	// so the recovery dispatcher can apply per-class retry budgets and
	// reset them after a successful execution. Keys are created lazily.
	nodeAttempts map[string]map[ErrorCode]int

	// nodeFailureStreaks holds, per tool node, the fingerprint of its last
	// command failure and how many executions in a row ended on it — the
	// count an identical repeat is promoted on (identical_failure.go). It
	// rides the checkpoint beside nodeAttempts. Keys are created lazily.
	nodeFailureStreaks map[string]store.NodeFailureStreak

	// retrySessionCosts holds cost readings already booked during an in-place
	// recovery sequence. Tokens always count calls; only an explicitly
	// session-total cost with the same backend and session can overlap.
	// Success clears the sequence after its final booking.
	retrySessionCosts map[string]map[retrySessionCostKey]float64

	// attachments holds the resolved per-attachment view exposed to
	// templates as {{attachments.X[.path|.url|.mime|.size|.sha256]}}.
	// Populated once at run start from Run.Attachments and the
	// store's PresignAttachment helper.
	attachments map[string]model.AttachmentInfo

	// resumeBackend carries the persisted backend rehydration payload
	// from the checkpoint at resume time, injected into the input map
	// of the FIRST execution of cp.NodeID so the backend picks up
	// where the parent left off. Cleared after the first injection so
	// downstream nodes do not see it.
	resumeBackend resumeBackendState

	// isWorktree mirrors Run.Worktree, set once at run start by
	// setupWorktree / on resume restoration. Read by the per-node
	// snapshot hook to avoid one LoadRun per node finish.
	isWorktree bool
}

// resumeBackendState bundles the three fields the engine uses to
// rehydrate a backend at the resume entry node: the persisted claw
// conversation, the claude_code session id, and the anchor node these
// payloads target. Bundling them keeps callers from partially
// updating the group.
type resumeBackendState struct {
	nodeID string
	// conversation is raw JSON; typed json.RawMessage so the value
	// injected under delegate.ResumeConversationKey satisfies the
	// consumer's json.RawMessage assertion in applyResumeContinuity
	// (a plain []byte silently failed it and dropped the rehydration).
	conversation json.RawMessage
	// commandNarrowing is the checkpointed command narrowing (#1717),
	// injected under delegate.ResumeCommandNarrowingKey beside the
	// conversation.
	commandNarrowing json.RawMessage
	sessionID        string
	// sessionStranded is the sandbox-mirror stranding fact (#2461)
	// checkpointed beside the conversation; injected under
	// delegate.ResumeSessionStrandedKey so the resumed crossing keeps
	// its captures out of the session store.
	sessionStranded bool
}

// markFailedBestEffort transitions the run to status=failed with a
// formatted message describing the origin error. Used on pre-execLoop
// setup failures where the engine is about to return the same error to
// the caller — a store-side failure of the status flip itself can't be
// propagated, so it's retried then logged instead of being silently
// dropped (without this, an op error during startup leaves the run
// stuck in `running` in the UI).
//
// The retry exists because this write shares its failure domain with
// whatever just failed (the store): a transient blip (Mongo hiccup, a
// ctx already torn down) that broke setup often clears within seconds,
// and a lost flip costs an operator round trip — or waits for the
// periodic orphan reconcile. Attempts run on a detached ctx: the run
// ctx being dead is one of the very triggers that lands here.
// The status it writes is not always `failed`. Setup runs on the same
// ctx the node loop does, so the same two interruptions reach it — and
// they mean the same thing here as there: a runner drained mid-rollout,
// or an operator cancelling, has not produced a workflow failure. Marked
// terminal, such a run cannot be resumed, and for a review that means the
// merge gate it owed stays absent for good. The node loop already
// classifies both (handleContextDoneWithCheckpoint); this is that
// classification, minus the checkpoint, which no node has yet earned —
// resume then restarts from the entry, which it is built to do.
//
// It RETURNS the (status, code) it decided: the caller maps that one
// decision to the error it hands the runner (setupErrFrom), so the record
// and the return can never be two different reads of a racing context
// (#2862). When the compare-and-set declined — a peer recorded its own
// outcome first, nominally the publisher's cancel — the returned decision
// is the DOCUMENT's, re-read: the returned error must agree with what the
// run actually says, not with this attempt's losing read.
func (e *Engine) markFailedBestEffort(ctx context.Context, runID, phase string, cause error) (store.RunStatus, store.FailureCode, error) {
	// Authority/format refusals are not an execution failure of this row.
	if errors.Is(cause, errCorrectionOwnershipLost) || store.IsValueFormatRefusal(cause) {
		return "", "", cause
	}
	writeCtx := context.WithoutCancel(ctx)
	status, msg, code := setupFailureStatus(ctx, phase, cause)
	remedy := setupFailureRemedy(cause, code)
	var err error
	for attempt, delay := 0, 500*time.Millisecond; attempt < 3; attempt, delay = attempt+1, delay*4 {
		if attempt > 0 {
			time.Sleep(delay)
		}
		var changed bool
		if changed, err = e.recordSetupOutcome(writeCtx, runID, status, remedy.Annotate(msg), code, setupErrFrom(status, code, cause)); err == nil {
			if changed {
				// Only the writer that RECORDED the stop announces it: a
				// declined CAS means a peer got there first with its own
				// reason, and a second event would contradict the document.
				e.emitSetupFailure(writeCtx, runID, phase, status, msg, code, remedy)
				return status, code, cause
			}
			if _, cur, lerr := store.LoadRunWithValueFormat(writeCtx, e.store, runID); lerr == nil && cur != nil {
				return cur.Status, cur.FailureCode, cause
			} else if errors.Is(lerr, errCorrectionOwnershipLost) || store.IsValueFormatRefusal(lerr) {
				return "", "", lerr
			}
			return status, code, cause
		}
		if errors.Is(err, errCorrectionOwnershipLost) || store.IsValueFormatRefusal(err) {
			return "", "", err
		}
	}
	if e.logger != nil {
		e.logger.Warn("runtime: failed to record run %s as %s during %s after 3 attempts: %v (original cause: %v — the run stays running until the orphan reconcile catches it)", runID, status, phase, err, cause)
	}
	return status, code, cause
}

// recordSetupOutcome writes the setup phase's verdict on the run and reports
// whether THIS call is the one that recorded it.
//
// A CANCELLED or FAILED_RESUMABLE outcome — IsTerminalResumable's set, the
// outcomes a peer may record first — is compare-and-set from `running`,
// like the resume arm's: in cloud the publisher CASes the doc to
// `cancelled` with the operator's own reason BEFORE the cancel subject
// reaches the engine, and an unconditional write here replaced that reason
// with a generic "sandbox start cancelled before the first node" — or, one
// race later, stranded the run `failed_resumable` over the cancelled
// document while the returned error already read as the cancel (#2862).
// A decline is the nominal shape, not an error, so it reports changed=false
// and the caller stays quiet.
//
// A plain FAILED outcome stays an unconditional write: the run is `running`
// and owned by this engine, nothing competes for it, and the 3-attempt
// retry above exists precisely because the store may be the thing that just
// failed.
func (e *Engine) recordSetupOutcome(ctx context.Context, runID string, status store.RunStatus, msg string, code store.FailureCode, returned error) (bool, error) {
	if status.IsTerminalResumable() {
		changed, err := e.recordFailureStatusIf(ctx, runID, status, msg, code,
			[]store.RunStatus{store.RunStatusRunning})
		if changed && err == nil && status == store.RunStatusFailedResumable {
			e.resumablePark(ctx, code, returned)
		}
		return changed, err
	}
	if err := e.recordFailureStatus(ctx, runID, status, msg, code); err != nil {
		return false, err
	}
	return true, nil
}

// emitSetupFailure puts a setup-phase death on the run's TIMELINE, not only
// on its document. Every other terminal transition emits one; this one did
// not, so a run killed before its first node ended `failed` with three
// sandbox markers and nothing else — no code, no reason. A headless router
// that triages terminals by the tree (run_failed.code, the error) cannot
// classify that at all, and an infrastructure timeout lands in a human
// queue. Measured 2026-09-05 on a pod that never became Ready.
//
// `phase` names the setup step, which is what an operator acts on: a
// sandbox that would not start and a bundle skill that would not mirror are
// the same status and a very different morning. remedy is what the failure
// tells the operator to do (setupFailureRemedy).
func (e *Engine) emitSetupFailure(ctx context.Context, runID, phase string, status store.RunStatus, reason string, code store.FailureCode, remedy Remedy) {
	data := map[string]any{"error": reason, "phase": phase}
	if code != "" {
		data["code"] = string(code)
	}
	remedy.Record(data)
	if status == store.RunStatusCancelled {
		// The operator stopped it during setup: the same event the node
		// loop writes for a cancel, so a consumer reads one vocabulary.
		if err := e.emit(ctx, runID, store.EventRunCancelled, "", map[string]any{"reason": reason, "phase": phase}); err != nil && e.logger != nil {
			e.logger.Warn("runtime: failed to emit run_cancelled for run %s during %s: %v", runID, phase, err)
		}
		return
	}
	if status == store.RunStatusFailedResumable {
		data["resumable"] = true
	}
	if err := e.emit(ctx, runID, store.EventRunFailed, "", data); err != nil && e.logger != nil {
		e.logger.Warn("runtime: failed to emit run_failed for run %s during %s: %v", runID, phase, err)
	}
}

// setupFailureStatus classifies a pre-execLoop failure, mirroring what
// handleContextDoneWithCheckpoint decides inside a node.
//
//   - a sandbox driver's bounded setup phase timing out
//     (sandbox.ErrPhaseTimeout) — a transient infrastructure stall (a
//     stuck kubectl-exec pipe, a rescheduled apiserver): the CHILD ctx
//     expired while the run ctx stayed live. failed_resumable, so the
//     runner's NAK redelivers the run to a healthy pod, which routinely
//     clears the stall;
//   - a sandbox the driver could not PLACE (sandbox.ErrCapacity) — the
//     cluster had no room for the pod, or its node was still bringing the
//     container up: nothing of the run executed. failed_resumable, so the
//     redelivery re-places it once the fleet has room;
//   - the run ctx cancelled with ErrRunInterrupted (runner drain, lost
//     heartbeat) — infrastructure took the run away: failed_resumable, so
//     the ordinary retry puts it on a healthy pod;
//   - the run ctx cancelled by an operator: cancelled, which is resumable
//     too and says who stopped it;
//   - anything else — a real setup error: failed, as before.
//
// It reads the CTX, not just the error: a drain kills the work by
// cancelling, so what surfaces is whatever the interrupted step returned
// (a killed `kubectl exec`, a half-written worktree), never the cause.
func setupFailureStatus(ctx context.Context, phase string, cause error) (store.RunStatus, string, store.FailureCode) {
	// An operator's cancel that reached the run ctx wins over everything a
	// setup phase reports: a phase timeout or an unplaced pod observed in
	// the same instant must not record a resumable failure the redelivery
	// would resume — the run the operator cancelled. (A drain is decided
	// below, after the two sentinels, as before.)
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) && !errors.Is(context.Cause(ctx), ErrRunInterrupted) {
		return store.RunStatusCancelled, fmt.Sprintf("%s cancelled before the first node: %v", phase, cause), store.FailureCancelled
	}
	// Checked BEFORE the ctx: a phase timeout fires on a child ctx and
	// leaves the run ctx live, so the "ctx.Err() == nil ⇒ failed" arm
	// below would hard-fail — and the queue would drop — a run a peer pod
	// resumes in seconds.
	if errors.Is(cause, sandbox.ErrPhaseTimeout) {
		return store.RunStatusFailedResumable,
			fmt.Sprintf("%s: sandbox setup phase timed out (resumable — a fresh pod on redelivery routinely clears the stall): %v", phase, cause),
			store.FailureSandboxSetupTimeout
	}
	// Same arm, same reason, one step earlier: the sandbox never got
	// PLACED (the driver classified the cluster's own evidence). Nothing
	// of the run executed, so a terminal status would lose the whole
	// launch — an hourly sentinel's tick, a campaign's start — over a
	// condition that clears as soon as the fleet has room.
	if errors.Is(cause, sandbox.ErrCapacity) {
		return store.RunStatusFailedResumable,
			fmt.Sprintf("%s: the sandbox could not be placed (resumable — the run executed nothing; a redelivery re-places it): %v", phase, cause),
			store.FailureSandboxCapacity
	}
	if ctx == nil || ctx.Err() == nil {
		// The store did not hand the run's attachments over before the
		// sandbox, the run's own context still live: nothing of the run
		// executed, and a fresh delivery fetches again. Under the live
		// context only — a fetch an operator's cancel or a drain cut short is
		// the cancel's or the drain's, decided below.
		if setupFailureCode(cause) == store.FailureAttachmentsUnfetchable {
			return store.RunStatusFailedResumable,
				fmt.Sprintf("%s: the run's attachments could not be fetched (resumable — nothing of this attempt executed; a redelivery fetches them again): %v", phase, cause),
				store.FailureAttachmentsUnfetchable
		}
		return store.RunStatusFailed, fmt.Sprintf("%s: %v", phase, cause), setupFailureCode(cause)
	}
	if errors.Is(context.Cause(ctx), ErrRunInterrupted) {
		return store.RunStatusFailedResumable, fmt.Sprintf("%s interrupted before the first node (resumable): %v", phase, cause), store.FailureInterrupted
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return store.RunStatusCancelled, fmt.Sprintf("%s cancelled before the first node: %v", phase, cause), store.FailureCancelled
	}
	return store.RunStatusFailed, fmt.Sprintf("%s: %v", phase, cause), setupFailureCode(cause)
}

// setupFailureRemedy is the remedy a setup failure's records carry: the
// cause's own when the recorded code is the cause's verdict, none when
// setupFailureStatus read the failure as a stall, a placement, a drain or a
// cancel, whose remedy is not the cause's.
func setupFailureRemedy(cause error, code store.FailureCode) Remedy {
	if code == "" || code != setupFailureCode(cause) {
		return Remedy{}
	}
	return RemedyOf(cause)
}

// setupFailureCode recovers a typed classification from a setup error
// when one is present; a plain error stays unknown (empty).
func setupFailureCode(cause error) store.FailureCode {
	var rtErr *RuntimeError
	if errors.As(cause, &rtErr) {
		return rtErr.Code
	}
	return ""
}

// setupErrFrom maps the ONE decision markFailedBestEffort recorded to the
// error returned to the runner, so the record and the return can never be
// two different reads of a racing context (#2862): previously setupErr
// re-read the ctx after the record was written, and a cancel, a drain or
// the run's deadline landing between the two reads made them disagree — a
// terminal record re-offered by the runner, a cancelled run stranded
// failed_resumable.
//
// The mapping, by the DECIDED (status, code) — the runner NAKs on
// ErrRunInterrupted (the run is redelivered to a healthy pod) and on the
// two sandbox sentinels / the unfetchable code (a delayed re-offer the
// DLQ park still bounds), and ACKs on anything else:
//
//   - cancelled → ErrRunCancelled, wrapped with %v so the failure's own
//     typed code does not ride along: the runner acks the cancelled run.
//   - failed_resumable + INTERRUPTED (a drain) → ErrRunInterrupted.
//   - failed_resumable otherwise (a sandbox phase timeout, an unplaced
//     pod, unfetchable attachments) → the error as passed: its sentinel
//     (sandbox.ErrPhaseTimeout / sandbox.ErrCapacity) or typed code IS the
//     runner's re-offer signal, and the record agrees — resumable.
//   - terminal failed → the error as passed, minus the one re-offer
//     signal a terminal decision can carry: ATTACHMENTS_UNFETCHABLE, typed
//     by fetchFailure under a live ctx the deadline then took. On a
//     terminal record that code must not reach the runner — it would
//     re-offer a finished run — so the code is stripped while the message
//     stays intact.
//
// A setup site that returns without this mapping keeps the runner's
// generic reading.
func setupErrFrom(status store.RunStatus, code store.FailureCode, err error) error {
	if errors.Is(err, errCorrectionOwnershipLost) || store.IsValueFormatRefusal(err) {
		return err
	}
	switch {
	case status == store.RunStatusCancelled:
		return fmt.Errorf("%w: %v", ErrRunCancelled, err)
	case status == store.RunStatusFailedResumable && code == store.FailureInterrupted:
		return fmt.Errorf("%w: %v", ErrRunInterrupted, err)
	case status == store.RunStatusFailedResumable:
		return err
	default:
		if code == store.FailureAttachmentsUnfetchable || setupFailureCode(err) == store.FailureAttachmentsUnfetchable {
			return errors.New(err.Error())
		}
		return err
	}
}

// newRunState builds a runState with all maps allocated. Resume paths
// then overwrite specific fields (outputs, loop counters, vars, etc.)
// from the persisted checkpoint.
func (e *Engine) newRunState(runID string, inputs map[string]any) *runState {
	rs := &runState{
		runID:              runID,
		runInputs:          inputs,
		outputs:            make(map[string]map[string]any),
		artifacts:          make(map[string]map[string]any),
		artifactOwners:     make(map[string]string),
		artifactRevisions:  make(map[string]store.ArtifactRevisionRef),
		loopCounters:       make(map[string]int),
		loopPreviousOutput: make(map[string]map[string]any),
		loopCurrentOutput:  make(map[string]map[string]any),
		loopProgressSig:    make(map[string]string),
		loopStaleness:      make(map[string]int),
		loopBudgetMarks:    make(map[string]loopBudgetMark),
		roundRobinCounters: make(map[string]int),
		selectedIncoming:   make(map[string][]store.IncomingEdge),
		artifactVersions:   make(map[string]int),
		nodeSessions:       make(map[string]store.NodeSessionSlot),
		sessionLedger:      delegate.NewSessionLedger(nil),
		preMarked:          make(map[string]bool),
		nodeAttempts:       make(map[string]map[ErrorCode]int),
		nodeFailureStreaks: make(map[string]store.NodeFailureStreak),
		budget:             e.newRunBudget(),
		resourceSemaphores: buildResourceSemaphores(e.workflow.Resources, e.workflow.ResourceMembers),
		events:             newRunEvents(),
		startedAt:          time.Now(),
	}
	// Publish the run's budget so the active-duration stamping callback
	// (runview Service / runner) can read its monotonic elapsed. nil when
	// the workflow declares no budget — ActiveElapsed then returns 0.
	if e.correctionProtocolCapable() {
		if rs.budget == nil {
			rs.budget = &SharedBudget{logger: e.logger, startedAt: time.Now(), warningsEmitted: map[string]bool{}}
		}
		rs.correctionAccounts, _ = newCorrectionAccounts(rs.budget, nil)
	}
	e.activeBudget.Store(rs.budget)
	return rs
}

// runStartedPayload builds the run_started event payload.
//
// It carries each named loop's iteration bound (MaxIterations), so the
// runview snapshot can render a run-level loop indicator (current/max) —
// the current counter comes from each node_started's iteration_path.
// Literal caps only; expression / unbounded caps report 0 (max unknown),
// which the studio renders as a bare current count.
//
// And it carries the PROVENANCE of the execution: which build is running
// the workflow, which build compiled it (they are separate deployments in
// cloud), and the workflow hash that identifies the source revision. A run
// whose IR was produced by one release and executed by another had nothing
// on its timeline saying so — the operator had to compare the healthz of
// two deployments to find out.
func runStartedPayload(wf *ir.Workflow, run *store.Run) map[string]any {
	data := map[string]any{
		"engine_version": appinfo.Version,
	}
	if c := appinfo.Commit; c != "" {
		data["engine_commit"] = c
	}
	if run != nil {
		if run.WorkflowHash != "" {
			data["workflow_hash"] = run.WorkflowHash
		}
		// Only when they DIFFER: on a laptop they are the same build, and
		// a field that is always present and always equal teaches a reader
		// to stop looking at it.
		if lv := run.IterionVersion; lv != "" && lv != appinfo.FullVersion() {
			data["launched_by_version"] = lv
		}
	}
	if wf != nil && len(wf.Loops) > 0 {
		bounds := make(map[string]any, len(wf.Loops))
		for name, loop := range wf.Loops {
			if loop == nil {
				continue
			}
			bounds[name] = loop.MaxIterations
		}
		if len(bounds) > 0 {
			data["loops"] = bounds
		}
	}
	return data
}

// leaseInputKey is the node-input key under which a node's acquired
// instance leases are surfaced (resource name → leased member id), e.g.
// input["_lease"]["godot"] == "godot-s3". Only present for lease-form
// resources; consumed by bots to bind the leased instance (cwd/MCP).
const leaseInputKey = "_lease"

// buildResourceSemaphores creates one buffered channel per declared resource,
// PRE-SEEDED with its tokens: the buffer holds the available slots, so a
// receive acquires (blocks when empty) and a send returns the token. For the
// counting form the tokens are empty strings (capacity anonymous slots); for
// the lease form they are the distinct member ids, so an acquire pops a
// specific instance to lease. Returns nil when the workflow declares no
// resources, so acquireResources is a no-op.
func buildResourceSemaphores(resources map[string]int, members map[string][]string) map[string]chan string {
	if len(resources) == 0 {
		return nil
	}
	sem := make(map[string]chan string, len(resources))
	for name, capacity := range resources {
		if capacity <= 0 {
			continue // defensive; validate rejects ≤ 0
		}
		ch := make(chan string, capacity)
		if pool := members[name]; len(pool) > 0 {
			// Lease form: seed with the distinct instance ids.
			for _, id := range pool {
				ch <- id
			}
		} else {
			// Counting form: seed with `capacity` anonymous tokens.
			for i := 0; i < capacity; i++ {
				ch <- ""
			}
		}
		sem[name] = ch
	}
	return sem
}

// acquireResources blocks until a token of every resource in `needs` is free,
// then returns a release func that frees them and the leases it took. Resources
// are acquired in a stable (sorted, de-duplicated) order so two nodes that need
// the same pair can never deadlock via inconsistent lock ordering. A cancelled
// ctx aborts the wait, releasing any tokens already taken and returning
// ctx.Err(). The caller must `defer release()` so the tokens free even when the
// node fails. `leases` maps a resource name to the distinct instance id it
// acquired, but ONLY for lease-form resources (counting-form tokens are empty
// and omitted); nil when nothing was leased.
func (e *Engine) acquireResources(ctx context.Context, rs *runState, needs []string) (func(), map[string]string, error) {
	if len(needs) == 0 || rs.resourceSemaphores == nil {
		return func() {}, nil, nil
	}
	// De-duplicate + sort for a consistent global acquisition order.
	seen := make(map[string]bool, len(needs))
	ordered := make([]string, 0, len(needs))
	for _, r := range needs {
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		ordered = append(ordered, r)
	}
	sort.Strings(ordered)

	type held struct{ name, tok string }
	acquired := make([]held, 0, len(ordered))
	release := func() {
		for _, h := range acquired {
			rs.resourceSemaphores[h.name] <- h.tok // return the exact token/id
		}
	}
	var leases map[string]string
	for _, r := range ordered {
		ch := rs.resourceSemaphores[r]
		if ch == nil {
			continue // undeclared resource (validate flags it); skip defensively
		}
		select {
		case tok := <-ch:
			acquired = append(acquired, held{r, tok})
			if tok != "" { // lease form → record the leased instance id
				if leases == nil {
					leases = make(map[string]string, len(ordered))
				}
				leases[r] = tok
			}
		case <-ctx.Done():
			release()
			return nil, nil, ctx.Err()
		}
	}
	return release, leases, nil
}
