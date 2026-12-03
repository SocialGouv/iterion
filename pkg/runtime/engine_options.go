package runtime

import (
	"context"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/credroute"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/sandbox"
	"github.com/SocialGouv/iterion/pkg/scripthost"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/workspacetrack"
)

// WithSubbotRunner wires the closure invoked by `subbot` nodes.
func WithSubbotRunner(r SubbotRunner) EngineOption {
	return func(e *Engine) { e.subbotRunner = r }
}

// WithSandboxRunObserver registers a callback invoked with the live
// sandbox [sandbox.Run] immediately after it starts. The cloud runner
// uses it to drive mid-run file-secret refresh against a driver that
// implements [sandbox.SecretFileRefresher] (a long sandboxed run must
// not push/comment with a token that expired since launch). The callback
// must not block — spawn any long-lived work on a goroutine keyed to the
// run's context. nil (the default) disables the hook.
func WithSandboxRunObserver(fn func(sandbox.Run)) EngineOption {
	return func(e *Engine) { e.sandboxRunObserver = fn }
}

// SharedSandbox is what a child engine needs to execute inside a PARENT
// run's live sandbox: the driver handle its executor routes commands
// through, the in-container workspace path ${PROJECT_DIR} remaps to, and
// the host-state directory both sides can reach. Facts only — the parent
// owns the sandbox's lifecycle; a child never prepares, starts or cleans
// it up.
type SharedSandbox struct {
	Run             sandbox.Run
	WorkspaceFolder string
	SharedStateDir  string
	// The parent's per-run MCP listeners, reachable from the same sandbox:
	// a child's board-capability and interactive nodes use them instead of
	// listeners of their own (none are started for a child).
	// ConnectorEndpoint is empty when the parent's host does not serve the
	// connector facade (the cloud runner pod, #2632) — a child inherits the
	// same degradation as a first-class run there.
	BoardEndpoint     string
	ConnectorEndpoint string
	AskUserEndpoint   string
	AskUserToken      string
	// ScratchContainerLocal: the sandbox's ${PROJECT_SCRATCH_DIR} lives in
	// the container and dies with it. The parent's teardown banks it
	// (ADR-106); a child resumed on its own starts a sandbox without it.
	ScratchContainerLocal bool
	// CredentialHome is what the sandbox binds of the operator's home, as
	// the parent's credential admission read it: an adopted child's own
	// admission judges its nodes on the same mount (ADR-161 decision 4).
	CredentialHome credroute.SandboxHomeState
}

// WithSharedSandbox makes the engine execute every node in the given
// live sandbox instead of starting one of its own — the shape of a
// subbot child under a sandboxed parent. Applies only when the shared
// Run is non-nil; a nil value leaves the engine's own sandbox decision
// untouched.
func WithSharedSandbox(s *SharedSandbox) EngineOption {
	return func(e *Engine) {
		if s != nil && s.Run != nil {
			e.sharedSandbox = s
		}
	}
}

// AttachmentPromoteFunc is invoked once at the start of a run, right
// after the run is created in the store but before the engine walks
// the graph. It is expected to populate Run.Attachments by calling
// store.WriteAttachment for each attachment declared in the
// workflow's `attachments:` block.
type AttachmentPromoteFunc func(ctx context.Context, runID string) error

// EngineOption configures an Engine.
type EngineOption func(*Engine)

// WithLogger sets a leveled logger for console output during execution.
func WithLogger(l *iterlog.Logger) EngineOption {
	return func(e *Engine) { e.logger = l }
}

// WithBoardMCP wires the dedicated host MCP HTTP handler used to serve a
// per-run gateway-reachable listener when a sandbox is active (C082): the
// board tools, the read-only run tools AND the connector facade — the
// shape of the server's dedicated mux (boardMCPServiceOption). The handler
// must never be the full server mux. The historical option name is
// retained for compatibility.
func WithBoardMCP(h http.Handler) EngineOption {
	return WithBoardMCPScoped(h, true)
}

// WithBoardMCPScoped is WithBoardMCP for a mux that serves only PART of the
// host MCP surface: connectors says whether /api/v1/mcp/connectors is among
// the routes. The cloud runner pod's mux serves board + runs only (#2632 —
// the connection plane lives on the server), and a sandboxed node must NOT
// be handed a connector endpoint that 404s at every call: with connectors
// false the executor is never given one, so a `connectors`-capability node
// keeps the documented degradation — the delegate's loud warning, tools
// disabled — instead of an AlwaysLoad MCP server that fails per call.
func WithBoardMCPScoped(h http.Handler, connectors bool) EngineOption {
	return func(e *Engine) {
		e.boardMCPHandler = h
		e.boardMCPConnectors = connectors
	}
}

// WithSandboxOverride sets the CLI / Launch-modal level sandbox mode.
// Highest precedence in the resolution chain (CLI > workflow > global
// default). The value is one of "", "none", or "auto". An empty
// string means "no override".
func WithSandboxOverride(mode string) EngineOption {
	return func(e *Engine) { e.sandboxOverride = mode }
}

// WithSandboxDefault sets the global default sandbox mode (the
// snapshot of ITERION_SANDBOX_DEFAULT or the project config). Lowest
// precedence in the resolution chain — workflow and CLI override it.
func WithSandboxDefault(mode string) EngineOption {
	return func(e *Engine) { e.sandboxDefault = mode }
}

// WithLoopBudgetGuard sets the run-level loop_budget_guard override
// ("on"|"off"). Highest precedence in the chain — above the workflow
// block, the env default and the built-in on. Empty means "no override".
func WithLoopBudgetGuard(mode string) EngineOption {
	return func(e *Engine) { e.loopBudgetGuardOverride = mode }
}

// WithRepoDevbox sets the run-level repo_devbox override ("on"|"off"),
// deciding whether the TARGET REPO's devbox.json is installed. Highest
// precedence in the chain — above the workflow block, ITERION_REPO_DEVBOX
// and the built-in on. Empty means "no override".
func WithRepoDevbox(mode string) EngineOption {
	return func(e *Engine) { e.repoDevboxOverride = mode }
}

// WithSandboxDefaultImage sets the image ref used as fallback when
// `sandbox: auto` is active but no .devcontainer/devcontainer.json is
// found. Empty string lets the runtime pick the built-in default
// (`ghcr.io/socialgouv/iterion-sandbox-slim:<iterion-version>`).
func WithSandboxDefaultImage(ref string) EngineOption {
	return func(e *Engine) { e.sandboxDefaultImage = ref }
}

// WithSandboxDrivers replaces the driver set the sandbox factory selects
// from. Nil (the default) means the shipped registry, so production
// wiring is unchanged.
//
// The seam exists because the driver was read from a process-global
// (registry.Default()), which left the sandbox arms of a run — the setup
// phases, their typed failures, the resume park — testable only by
// handing the consumer an outcome by hand. A test that supplies what
// production must produce certifies the consumer alone, and the arm that
// failed in #669 was a COMPOSITION failure: a phase timeout landing
// untyped on a resumed run. With this, a test drives the real
// selectSandboxDriver → Prepare → Start sequence against a driver whose
// setup it controls.
func WithSandboxDrivers(drivers map[string]sandbox.DriverConstructor) EngineOption {
	return func(e *Engine) { e.sandboxDrivers = drivers }
}

// WithSandboxHostStateOverride sets the CLI / Launch-modal level
// override for sandbox.host_state. Highest precedence. Value is one
// of "", "auto", or "none". An empty string means "no override".
func WithSandboxHostStateOverride(mode string) EngineOption {
	return func(e *Engine) { e.sandboxHostStateOverride = mode }
}

// WithSandboxHostStateDefault sets the global default for
// sandbox.host_state (the snapshot of ITERION_SANDBOX_HOST_STATE).
// Lowest precedence — workflow and CLI override it.
func WithSandboxHostStateDefault(mode string) EngineOption {
	return func(e *Engine) { e.sandboxHostStateDefault = mode }
}

// WithAttachmentPromote registers a callback invoked right after
// CreateRun to materialise attachments declared in the workflow's
// `attachments:` block. The callback is responsible for writing the
// bytes (typically via store.WriteAttachment) so that
// Run.Attachments is populated before the first node runs.
func WithAttachmentPromote(fn AttachmentPromoteFunc) EngineOption {
	return func(e *Engine) { e.attachmentPromote = fn }
}

// WithOnNodeFinished registers a callback invoked after each node finishes
// with the run ID, the node's ID, and the raw (unsanitized) output map.
// The callback must be safe for concurrent use (parallel branches finish
// concurrently). The runID lets a single registered callback serve every
// run the engine drives, so convention-specific logic (e.g. stamping
// Run.WatchedIssueIDs from a dispatch node's `dispatched_ids` output)
// can live in the wiring layer instead of the generic engine.
func WithOnNodeFinished(fn func(ctx context.Context, runID, nodeID string, output map[string]any)) EngineOption {
	return func(e *Engine) { e.onNodeFinished = fn }
}

// WithEventObserver registers a callback invoked after every successful
// event append (including branch_started/finished). It must be safe for
// concurrent use; the callback runs in the goroutine that emitted the
// event. Use it to fan out events to non-store observers (Prometheus,
// custom metrics) without changing the persistence layer.
//
// Observers CHAIN: multiple WithEventObserver options all fire (in
// registration order), so registering e.g. both the studio WS broker and
// the run-health alert manager delivers events to both. (Previously the
// last registration silently overwrote the earlier ones — enabling
// alerting would have killed the live console feed.)
func WithEventObserver(fn func(evt store.Event)) EngineOption {
	return func(e *Engine) {
		if fn == nil {
			return
		}
		prev := e.onEvent
		if prev == nil {
			e.onEvent = fn
			return
		}
		e.onEvent = func(evt store.Event) {
			prev(evt)
			fn(evt)
		}
	}
}

// WithRecoveryDispatch installs the dispatcher consulted when a node's
// executor returns an error. The dispatcher decides between retry,
// compact-and-retry, pause for human, and terminal failure. When unset,
// every error falls straight through to failed_resumable (legacy
// behaviour).
//
// Build the dispatcher with recovery.Dispatch(recovery.DefaultRecipes()).
func WithRecoveryDispatch(d RecoveryDispatch) EngineOption {
	return func(e *Engine) { e.recoveryDispatch = d }
}

// WithWorkflowHash sets a hash of the .bot source so that Resume can
// detect if the workflow changed since the run was started.
func WithWorkflowHash(hash string) EngineOption {
	return func(e *Engine) { e.workflowHash = hash }
}

// WithBudgetClock sets the clock every run budget this engine builds reads
// its age on. Only tests set it, to advance a run's age by hand: a duration
// witness then decides on the order of the events it staged — the node
// holding its deadline, THEN the cap spent — never on a race between the
// engine's own startup and a cap of a few hundred milliseconds on a loaded
// machine. nil (the default) reads the wall clock.
func WithBudgetClock(now func() time.Time) EngineOption {
	return func(e *Engine) { e.budgetClock = now }
}

// WithParallelSaveWindow sets the coalescing window for routine fan-out
// boundary checkpoints (#561). Within a window the boundaries of sibling
// branches share one durable write; completion, pause, spend and abandoned
// resume always write immediately. Zero or negative disables coalescing and
// restores the legacy synchronous one-write-per-boundary behaviour.
func WithParallelSaveWindow(d time.Duration) EngineOption {
	return func(e *Engine) { e.parallelSaveWindow = d }
}

// WithWorkspaceTracker wires iterion's own workspace versioning, used to
// capture and restore the files a run produces.
//
// It is what makes a rewind able to undo a node's real work on a run that
// has NO isolated worktree — the default shape, and the one where git
// cannot serve: there the workspace is the operator's live checkout, and
// snapshotting it with `git add -A` would stage their own uncommitted
// work as a side effect of running a bot.
//
// nil disables workspace versioning (worktree runs keep using the
// per-node git snapshots).
func WithWorkspaceTracker(t workspacetrack.Tracker) EngineOption {
	return func(e *Engine) { e.workspaceTracker = t }
}

// WithWorkflowSource records the .bot text as it is at launch, so a
// later `iterion rewind --auto` can diff the edited workflow against
// what this run actually executed and target the changed node.
//
// Callers that already hold the source (cloud launches, which receive it
// uploaded rather than on disk) should pass it here; otherwise the
// engine reads it from the path given to WithFilePath.
func WithWorkflowSource(src string) EngineOption {
	return func(e *Engine) { e.workflowSource = src }
}

// WithCompiledSources records every file of the unit the launch COMPILED,
// by slash path from the unit's root, with the main's key — the same
// read the run's identity came from. A launcher whose FilePath is a copy
// of the main (the studio materialises the source it launches under the
// store) must pass them: no fragment lives beside that copy, and a unit
// recorded main-only is one `rewind --auto` can only refuse. Without
// them the engine reads the unit beside filePath.
func WithCompiledSources(main string, files map[string]string) EngineOption {
	return func(e *Engine) {
		if len(files) == 0 {
			return
		}
		e.compiledMain = main
		e.compiledFiles = files
	}
}

// WithExecutionContext supplies the resolved, versioned context contract
// stamped on the run at launch. The engine clones it so a caller cannot
// mutate the persisted contract while execution is in flight.
func WithExecutionContext(c *store.ExecutionContext) EngineOption {
	return func(e *Engine) {
		if c != nil {
			e.executionContext = c.Clone()
		}
	}
}

// WithFilePath records the .bot source path on the run metadata so
// resume (and the run console) can re-locate the workflow without the
// caller threading it back through the API. Optional — empty string is
// ignored.
//
// The value is stored VERBATIM: the launcher's meaning survives on the
// run doc (a bundle-relative name from a studio launch, an absolute
// path from `iterion run --file …`, a stored-bot cache path from the
// server), and readers of `Run.FilePath` (`pkg/runview/workflow_path.go`
// resolver, `pkg/server/run_delegation.go`'s git describe, the
// dispatcher, the studio) see the same shape the launcher wrote. The
// docker bind-mount source — the half of #1435 that refused a
// non-absolute path — is absolutised at its OWN chokepoint
// (`bundleResourceDir` in `pkg/runtime/sandbox_devbox.go`) so the fix
// lives where the mount is built, not on the persisted metadata.
func WithFilePath(path string) EngineOption {
	return func(e *Engine) { e.filePath = path }
}

// WithParentRunID records the immediate parent of a nested run. Empty values
// are ignored so pickup/resume paths that do not re-supply the option preserve
// any lineage already stored on the run document.
func WithParentRunID(parentRunID string) EngineOption {
	return func(e *Engine) { e.parentRunID = parentRunID }
}

// WithTrust records who wrote the code in this run's workspace, and the
// commit its admission pinned, onto the run DOCUMENT.
//
// A sub-bot child inherits both from its parent's queue message (the runner
// copies the message wholesale), but the child's document is built from a
// named field list — so without this the child executed the parent's
// untrusted tree while its own document read as trusted, and every
// enforcement site that resolves a run BY ID (the publish grant, the
// merge-time forge token) would have consulted that document.
//
// Empty values are ignored, mirroring WithParentRunID: a trusted launch says
// nothing and keeps saying nothing.
func WithTrust(trust store.RunTrust, repoSHAExpected string) EngineOption {
	return func(e *Engine) {
		if trust != "" {
			e.trust = trust
		}
		if repoSHAExpected != "" {
			e.repoSHAExpected = repoSHAExpected
		}
	}
}

// WithBotSourceTier records which bot-resolution tier served this run's
// launch (store.BotSourceTierTeam/Platform/Baked) — the fact the #1959
// isolation floor judges. It rides the queue message (schema v28), is
// replayed from the run document on resume, and a subbot child inherits it
// from its parent's message, exactly like WithTrust: the child's document
// is built from a named field list and would otherwise read as the
// operator's own, so the option also stamps the document.
//
// Empty means "no tier spoke" — a local launch of the operator's own file,
// or a run document that predates the stamp — and stamps nothing (never
// cleared: the floor treats empty as operator-trusted).
func WithBotSourceTier(tier string) EngineOption {
	return func(e *Engine) {
		if tier != "" {
			e.botSourceTier = tier
		}
	}
}

// WithRunnerPool stamps the sovereign runner pool (#2029) the run is frozen
// to onto the persisted run document. The wire message carries the field
// (child := *msg), but the DOCUMENT is built from a named field list — the
// same trap WithTrust's subbot wiring closes for Trust. Empty means the
// shared default pool and stamps nothing (never cleared: the lanes replay
// the stamp verbatim, and the store-level conformance test witnesses a
// re-stamp surviving).
func WithRunnerPool(pool string) EngineOption {
	return func(e *Engine) {
		if pool != "" {
			e.runnerPool = pool
		}
	}
}

// WithContentBoundary replays the run's frozen gateway stamp (ADR-131) onto
// the persisted run document: the credential that funds the run travels
// with it, and a lane holding the pair passes it through exactly as frozen
// — never re-derived. Nil stamps nothing (the document keeps its own value;
// the lanes replay the stamp verbatim).
func WithContentBoundary(b *store.RunContentBoundary) EngineOption {
	return func(e *Engine) {
		if b != nil {
			e.contentBoundary = b
		}
	}
}

// WithParentNodeID records the IR node id of the subbot node in the parent
// workflow that spawned this child run. Empty values are ignored, mirroring
// WithParentRunID.
func WithParentNodeID(parentNodeID string) EngineOption {
	return func(e *Engine) { e.parentNodeID = parentNodeID }
}

// WithIsolatedChild records that the parent's subbot node declared
// `isolated:` for this child — the author's assertion that it confines every
// write to its own run store or its own worktree and never to the parent's
// shared workspace. It is what the workspace-safety guard admits a parallel
// subbot fan-out on, so a child carrying it keeps the worktree `worktree:
// auto` gives it (runsInParentWorkspace): siblings then overlap instead of
// queueing on one tree's resource gate.
func WithIsolatedChild(isolated bool) EngineOption {
	return func(e *Engine) { e.isolatedChild = isolated }
}

// WithRunName records a deterministic, human-friendly label on the
// run metadata at creation. Display-only — the canonical identifier
// remains the run ID. Optional — empty string is ignored.
func WithRunName(name string) EngineOption {
	return func(e *Engine) { e.runName = name }
}

// WithPreset records the in-source preset name selected at launch
// (`--preset <name>`) on the run metadata so resume re-applies the
// same parameter set without re-typing it. Empty when no preset was
// selected.
func WithPreset(name string) EngineOption {
	return func(e *Engine) { e.preset = name }
}

// WithExtraSkills adds skill-library skills to a run on top of whatever the
// workflow declares (`iterion run --skill <name>`, repeatable, or the
// ITERION_SKILLS machine default).
//
// ADDITIVE, never a filter. The bot's author declared a set for a reason, and
// an operator adding their own house standard must not be able to silently
// remove one — the union is taken in collectSkillRefs. It is also not
// posture-aware on purpose: a node's posture is a bias its own turn may flip,
// so filtering the roster by it would lock the agent out of a skill exactly on
// the turn it discovers it needs one.
//
// An unresolvable name is a LAUNCH ERROR, unlike a workflow's own reference
// which is soft: the operator typed this one and is entitled to be told it
// landed nowhere.
func WithExtraSkills(names []string, origin string) EngineOption {
	return func(e *Engine) {
		e.extraSkills = names
		e.extraSkillsOrigin = origin
	}
}

// WithBudgetAsk records the operator's launch-time budget ask (the
// `--max-*` flags, the launch modal's budget object) so runResolveDoc
// persists it on the run doc as Run.BudgetOverrides — the replay source
// every resume surface reads, so an ask-less resume keeps the cap the
// operator launched with instead of falling back to the .bot's own. The
// effective caps (Run.Budget) are stamped separately from wf.Budget,
// which the caller has already applied the ask to. Nil or all-zero
// persists nothing. Every LOCAL launch surface passes it (the CLI, the
// in-process service, and through the CLI the detached subprocess); the
// cloud publisher persists the ask itself at publish time and the
// runner therefore does not.
func WithBudgetAsk(o *ir.BudgetOverrides) EngineOption {
	return func(e *Engine) {
		if o == nil || o.IsZero() {
			return
		}
		ask := *o
		e.budgetAsk = &ask
	}
}

// WithSource records the originating action that produced this run.
// The dispatcher passes a non-nil *store.RunSource carrying the
// issue back-reference so the studio's RunHeader can link back to
// the kanban. nil for CLI / studio / fork-spawned runs.
func WithSource(src *store.RunSource) EngineOption {
	return func(e *Engine) { e.source = src }
}

// WithBotOrigin records the workflow code provenance on the run.
func WithBotOrigin(origin *store.BotOrigin) EngineOption {
	return func(e *Engine) { e.botOrigin = origin }
}

// WithDelegation records the failed-run episode that launched this worker.
func WithDelegation(d *store.RunDelegation) EngineOption {
	return func(e *Engine) { e.delegation = d }
}

// WithWorktreeBaseCommit pins worktree:auto to an explicit host-verified
// commit instead of the target checkout's moving HEAD.
func WithWorktreeBaseCommit(commit string) EngineOption {
	return func(e *Engine) { e.worktreeBaseCommit = strings.TrimSpace(commit) }
}

// WithCallback records the run-completion webhook parameters on the run
// metadata at creation. url is the http/https endpoint the completion
// notifier POSTs to when the run reaches a terminal state; token is an
// opaque value echoed back to the receiver for correlation; answerNode
// optionally names the node whose latest artifact holds the run's
// user-facing answer (read from the "final_answer" field). All optional
// — an empty url leaves the run without a callback (the common case).
func WithCallback(url, token, answerNode string) EngineOption {
	return func(e *Engine) {
		e.callbackURL = url
		e.callbackToken = token
		e.callbackAnswerNode = answerNode
	}
}

// WithMergeInto controls the worktree-finalization fast-forward target
// for `worktree: auto` runs. Values:
//   - "" or "current" → fast-forward the user's currently-checked-out
//     branch (default behaviour)
//   - "none"          → skip the fast-forward; the storage branch
//     remains the only landing
//   - <branch-name>   → fast-forward this named branch (only honoured
//     when it matches the currently-checked-out branch; otherwise a
//     warning is logged and the FF is skipped)
//
// No effect on runs without `worktree: auto`.
func WithMergeInto(target string) EngineOption {
	return func(e *Engine) { e.mergeInto = target }
}

// WithBranchName overrides the storage branch name for the worktree
// finalization. The default `iterion/run/<runID>` (the stable key, #1366) is used when this
// is empty. The branch is always created (it is the GC guard for the
// run's commits); on collision the engine appends a numeric suffix.
//
// No effect on runs without `worktree: auto`.
func WithBranchName(name string) EngineOption {
	return func(e *Engine) { e.branchName = name }
}

// WithMergeStrategy selects how the run's commits are landed on the
// merge target when AutoMerge is on (or when triggered later via the
// UI). Accepted values:
//
//   - "squash" (default) — collapse all run commits into one new commit
//     on top of the target branch, with an aggregated message.
//   - "merge"            — fast-forward the target onto the run's HEAD,
//     preserving the per-iteration commit history (legacy behaviour).
//
// Empty string falls back to "squash".
func WithMergeStrategy(strategy string) EngineOption {
	return func(e *Engine) { e.mergeStrategy = strategy }
}

// WithAutoMerge controls whether the engine applies the merge strategy
// synchronously at the end of the run (true) or stops after creating
// the storage branch (false, default), leaving merge_status="pending"
// so the studio can offer a deferred GitHub-style merge action.
func WithAutoMerge(auto bool) EngineOption {
	return func(e *Engine) { e.autoMerge = auto }
}

// WithModelOverrides records the launch-time per-node/-group model/
// backend pins so the engine persists them (display-only) on the run
// record. The overrides are applied to the executor separately at
// launch; this option exists solely so the studio Overview can show
// what a run was launched with. Empty on resume (not re-supplied), so
// the persisted value is left untouched — see engine_run.go.
func WithModelOverrides(o []store.RunModelOverride) EngineOption {
	return func(e *Engine) { e.modelOverrides = o }
}

// WithLaunchModelOverrides records the launch's own override rows as the
// launch wrote them, before the routing policy's cells folded in, so the
// engine persists them on the run record (store.Run.LaunchModelOverrides):
// every subbot child of the run's tree folds them again for its own bot.
// Empty on resume (not re-supplied), so the persisted value is left
// untouched — see engine_run.go.
func WithLaunchModelOverrides(o []store.RunModelOverride) EngineOption {
	return func(e *Engine) { e.launchModelOverrides = o }
}

// WithLLMRoutePolicy records the routing-policy snapshot the run's tree
// froze at launch (store.Run.LLMRoutePolicy) so the engine persists it on
// the run record. A subbot child's engine is handed its root run's: a
// resume of the child on its own replays the root's providers allowlist
// from its document, and the child's own children fold the root's snapshot
// when the resumed child is the top of their tree. Nil on resume (not
// re-supplied), so the persisted value is left untouched.
func WithLLMRoutePolicy(p *store.RunLLMRoutePolicy) EngineOption {
	return func(e *Engine) { e.llmRoutePolicy = p }
}

// WithBudgetOverrides records the raw run-level budget intent. Enforcement is
// wired separately by mutating the workflow before Engine construction; this
// option makes that intent durable for later resumes. The value is copied so
// callers cannot mutate the run record through their own pointer.
func WithBudgetOverrides(o *store.RunBudgetOverrides) EngineOption {
	return func(e *Engine) {
		if o == nil {
			e.budgetOverrides = nil
			return
		}
		copy := *o
		e.budgetOverrides = &copy
	}
}

// WithPermissionOverride records the operator's run-level gate mode on the
// run document. Executor enforcement is wired separately; this option makes
// the choice durable across resumes and visible as the effective header mode.
func WithPermissionOverride(mode string) EngineOption {
	return func(e *Engine) { e.permissionOverride = mode }
}

// WithCodemodeOverride records the operator's launch-time codemode choice
// (ADR-165) and its bounds raise on the run document — the same
// persisted-and-replayed doctrine as WithPermissionOverride: a resume that
// says nothing must find the launch's decision on the doc, not fall back to
// the authored DSL and re-arm a capability the operator killed.
func WithCodemodeOverride(mode string, bounds *scripthost.Limits) EngineOption {
	return func(e *Engine) { e.codemodeOverride, e.codemodeBoundsOverride = mode, bounds }
}

// WithResumeCodemodeQuota supplies only the quota dimensions explicitly restated at resume.
func WithResumeCodemodeQuota(quota store.CodemodeScratchLimits) EngineOption {
	return func(e *Engine) { e.resumeCodemodeQuota = quota }
}

// WithResumeCodemodeQueuedAt pins a published quota restatement to its exact queued marker.
func WithResumeCodemodeQueuedAt(at time.Time) EngineOption {
	return func(e *Engine) { e.resumeCodemodeQueuedAt = at }
}

// WithRoutingPolicy pins the launch-frozen outcome contract on the
// engine; it is persisted on the run doc at start (same
// replay-from-the-doc doctrine as the model pins).
func WithRoutingPolicy(p *store.RoutingPolicy) EngineOption {
	return func(e *Engine) { e.routingPolicy = p }
}

// WithForceResume allows resuming a run even when the workflow source has
// changed since the run was started. The hash mismatch is logged as a warning
// instead of causing an error. It accepts a changed source (and a changed
// artifact contract), never the loss of the run's scratch:
// WithAcceptScratchLoss is that consent.
func WithForceResume(force bool) EngineOption {
	return func(e *Engine) { e.forceResume = force }
}

// WithAcceptScratchLoss lets a resume go on although its scratch does not
// travel (SCRATCH_NOT_PORTABLE): without it — a bank its teardown could not
// write, a bank that is gone or does not extract, no sandbox to restore it
// into, a subbot child resumed outside its parent's container-local scratch
// — or on an older bank the run has moved past. Each is said on the run's
// timeline. It is the operator's consent to that loss, given once they were
// shown it, for this resume: a caller that re-executes the same request
// (a redelivery, an adoption, an automatic retry) does not carry it over to
// a loss that execution met.
func WithAcceptScratchLoss(accept bool) EngineOption {
	return func(e *Engine) { e.acceptScratchLoss = accept }
}

// WithResumeRunCheck hands Resume the check the run it loads by ID must pass
// before any step of the resume acts on it. A surface that admitted the
// resume on the run's birth passes its comparison (runview.ActionOrigin's
// Verify): the run lock is a file of the admitted run's directory, so a
// successor recreated under the ID after that surface's last check would
// otherwise be the run this engine claims and executes. Nil, the default,
// checks nothing: the CLI, a detached `iterion resume`, the cloud runner.
func WithResumeRunCheck(check func(*store.Run) error) EngineOption {
	return func(e *Engine) { e.resumeRunCheck = check }
}

// WithOnResumeClaimed calls fn once, the moment a resume claims the run:
// past every refusal the engine makes before its claim, before anything of
// the run executes. A caller that hands the resume to a goroutine reads it
// to tell a resume the engine refused — fn never called, the run where it
// was — from one that started.
func WithOnResumeClaimed(fn func()) EngineOption {
	return func(e *Engine) { e.onResumeClaimed = fn }
}

// WithOnResumeAdmitted calls fn once, when a resume is past every refusal
// the engine makes before its claim — before it waits for the workspace's
// resources, which another run's node in the same directory can hold for as
// long as that node runs. A caller that must hear those refusals, and must
// not wait on another run, reads this rather than the claim.
func WithOnResumeAdmitted(fn func()) EngineOption {
	return func(e *Engine) { e.onResumeAdmitted = fn }
}

// WithResumeClaimGuard hands every resume claim a check of the run document
// it is about to claim from, called once per claim attempt before any write
// of the claim — after the supersession check, on every claim road (a quota
// or handoff restatement, a correction entry, a plain or queued-attempt
// claim). An error refuses the claim with nothing written: the engine returns
// it wrapped, and records no status for it. A guard also makes the pause path
// claim first (claimsFirst), so no write of that path moves the run to a
// status the guard did not see. Not propagated to a subbot child's engine.
// The cloud runner passes its capacity guard (store.ErrCapacityPlaceLost,
// store.ErrCapacityLedgerUnavailable).
func WithResumeClaimGuard(guard func(ctx context.Context, run *store.Run) error) EngineOption {
	return func(e *Engine) { e.resumeClaimGuard = guard }
}

// WithOnResumablePark calls fn after EACH write of failed_resumable the
// engine makes on its own run — a node's failure, a resumable `fail` node,
// an interruption, a timeout, the setup phase, a sandbox start, the budget
// preflight, a resume whose pause handoff did not complete, a failed
// restoration of child resources, the failed re-invocation of a denied tool
// approval, the stop of a prepared run — with the code it wrote and the
// error it returns for that park:
// the error its caller will read, sentinels included (a deliberate failure, a
// trust refusal), or nil where that error carries nothing beyond the code. A
// caller that holds places for the run past the engine's return reads them to
// start that hold at the park itself, not after its own post-engine steps.
// TestEveryEngineParkFiresTheHook inventories the park's writers from the
// store's source and keeps a new one from skipping the hook.
func WithOnResumablePark(fn func(ctx context.Context, code store.FailureCode, returned error)) EngineOption {
	return func(e *Engine) { e.onResumablePark = fn }
}

// WithQueuedAttempt makes the resume claim of a queued run the claim of one
// attempt: the one queued no later than publishedAt, the publication of the
// delivery this engine executes. A run queued again after it — a cancel, then
// a new resume — is the newer delivery's to claim, with its own parameters (a
// consent, --force, answers); this one refuses it.
func WithQueuedAttempt(publishedAt time.Time) EngineOption {
	return func(e *Engine) { e.queuedAttempt = publishedAt }
}

// WithExpectedResumeStatus narrows the resume claim to one exact source
// state. It prevents a delayed durable action from consuming a newer pause.
func WithExpectedResumeStatus(status store.RunStatus) EngineOption {
	return func(e *Engine) { e.expectedResumeStatus = status }
}

// WithResumeReceiptID stamps the host-issued durable action identity on the
// authoritative run_resumed event.
func WithResumeReceiptID(id string) EngineOption {
	return func(e *Engine) { e.resumeReceiptID = id }
}

// WithResumeCause names why the trigger resumes the run (ADR-184): a
// capacity retry, a recovery after a lost runner, an operator resume of a
// run the claim finds queued. It wins over the cause the claim path knows
// (an answer, a failure), keeping that path's gate; "" leaves the path's own.
func WithResumeCause(kind store.AttemptCauseKind) EngineOption {
	return func(e *Engine) { e.resumeCause = kind }
}

// WithArtifactContractsPrevalidated avoids re-running the contract-only gate
// when an in-process launch authority has just validated the same immutable
// artifact set synchronously. Under enforce, exact checkpoint bodies are still
// loaded and identity-checked by Resume because they are required to rebuild
// execution state; legacy/report retain their compatibility behavior. Do not
// carry this option across a process or queue boundary.
func WithArtifactContractsPrevalidated(prevalidated bool) EngineOption {
	return func(e *Engine) { e.artifactContractsChecked = prevalidated }
}

// WithArtifactResumePreflight reuses the immutable artifact bodies loaded by
// ValidateResumeArtifacts at the immediately preceding same-process resume
// boundary. Resume accepts the snapshot only while the artifact-relevant run
// state, exact workflow pointer, revision and force decision still match;
// otherwise it falls back to a fresh authoritative validation.
func WithArtifactResumePreflight(preflight *ArtifactResumePreflight) EngineOption {
	return func(e *Engine) { e.artifactResumePreflight = preflight }
}

// WithWorkDir sets the working directory used for backend subprocesses and
// for resolving the `${PROJECT_DIR}` placeholder in workflow var defaults.
// When unset, defaults to os.Getwd() at Run() time. With worktree: auto on
// the workflow, the engine overrides this with the per-run worktree path.
//
// Passing the workspace explicitly also marks it as DELEGATED to the
// engine (dispatcher-seeded per-issue worktrees, studio-bound dirs):
// runPersistWorkspace may then adopt a linked-worktree workspace as a
// managed-worktree baseline (Worktree=true → finalization authority).
// A defaulted CWD stays the operator's own place — the engine never
// claims lifecycle authority over it (a `worktree: none` run launched
// from inside a foreign linked worktree, e.g. a Claude Code session
// worktree, must not get branched/FF'd/cleaned on close).
func WithWorkDir(dir string) EngineOption {
	return func(e *Engine) {
		e.workDir = dir
		e.workDirDelegated = dir != ""
	}
}

// WithRunEnv supplies the immutable project environment snapshot used by host
// commands and the changed keys inherited by a sandbox.
func WithRunEnv(env []string) EngineOption {
	return func(e *Engine) {
		e.runEnv = append([]string(nil), env...)
	}
}

func projectEnvironmentOverlay(snapshot []string) map[string]string {
	base := make(map[string]string)
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			base[key] = value
		}
	}
	overlay := make(map[string]string)
	for _, entry := range snapshot {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if current, exists := base[key]; !exists || current != value {
			overlay[key] = value
		}
	}
	return overlay
}

// WithBundle attaches a resolved `.botz` bundle to the engine. The
// runtime mirrors the bundle's `skills/` directory into the workDir's
// `.claude/skills/` so claude_code and the claw skill registry pick
// them up transparently. Pass nil (the default) for plain .bot
// runs without a backing bundle.
func WithBundle(b *bundle.Bundle) EngineOption {
	return func(e *Engine) { e.bundle = b }
}

// WithContributions hands the engine PRE-RESOLVED plugin contributions and
// skill-library skills instead of letting it resolve them from the local
// iterion home. Set by the cloud runner from the queue message: a runner pod's
// iterion home is ephemeral and empty, so without this an operator-installed
// plugin's skill (or a DSL `skills:` reference) silently never reaches the
// workspace there. Passing a non-nil value — including an empty one — makes the
// payload authoritative and suppresses local resolution. See Contributions.
func WithContributions(c *Contributions) EngineOption {
	return func(e *Engine) { e.contributions = c }
}

// WithContributionsUnresolved marks the dispatch as having arrived WITHOUT the
// contributions payload (the runner sets it when the queue message's
// msg.Contributions is nil — a field the publisher ships on every launch and
// every resume, so nil means the field was lost, not that nothing is enabled).
// The engine then treats the ambient plugin declaration as unverifiable: the
// mirror pass mirrors nothing for plugins and reports the pass incomplete, so
// the orphan pruner skips instead of deleting what earlier passes mirrored.
// A local CLI/studio run never sets this — there, local resolution IS the
// declaration.
func WithContributionsUnresolved() EngineOption {
	return func(e *Engine) { e.contributionsUnresolved = true }
}

// EnvOutputValidation is the output-validation dial, read once per engine on
// every surface (run, resume, subbot, studio, runner, dispatcher). It has
// three positions:
//
//   - unset or empty — the default: an output that misses its declared
//     schema is reported (node_output_schema_mismatch) and kept, and a tool
//     recipe that declares `output:` and prints something else than a JSON
//     object fails its node (model.ToolStdoutNotJSONError);
//   - on (1, true, yes, y, on, enabled) — strict: every mismatch fails the
//     node as well;
//   - off, written out (0, false, no, n, off, disabled) — every mismatch is
//     reported and kept, and a tool recipe's non-JSON stdout is wrapped as
//     `{"result": "<text>"}` again.
//
// An unknown value warns and reads as unset.
const EnvOutputValidation = model.EnvStrictOutputValidation

// outputValidationDial is one position of EnvOutputValidation.
type outputValidationDial uint8

const (
	outputValidationDefault outputValidationDial = iota
	outputValidationStrict
	outputValidationOff
)

func outputValidationFromEnv() outputValidationDial {
	raw := os.Getenv(EnvOutputValidation)
	if strings.TrimSpace(raw) == "" {
		return outputValidationDefault
	}
	enabled, known := parseEnvBool(raw)
	switch {
	case !known:
		iterlog.New(iterlog.LevelWarn, os.Stderr).Warn("OUTPUT_VALIDATION_INVALID: %s=%q is not a boolean; using the default (advisory validation, a tool node's non-JSON stdout under `output:` refused)", EnvOutputValidation, raw)
		return outputValidationDefault
	case enabled:
		return outputValidationStrict
	}
	return outputValidationOff
}

func defaultOutputValidation() bool {
	return outputValidationFromEnv() == outputValidationStrict
}

// WithOutputValidation sets the output-validation dial by hand, over the
// environment: true is its strict position, false its explicit off — advisory
// warnings, and a tool recipe's non-JSON stdout wrapped (EnvOutputValidation).
// Executor-validated LLM outputs retain their validation and correction loop.
func WithOutputValidation(enabled bool) EngineOption {
	return func(e *Engine) {
		e.validateOutputs = enabled
		e.toolStdoutWrapped = !enabled
	}
}

// EnvOutputRefs is the dial on what a tool body's unresolved
// `{{outputs.<node>.<field>}}` does when the producer ran and its own
// `output:` schema declares the field. On by default: the node fails before
// its body runs (model.UnresolvedOutputRefError). Off, written out (0, false,
// no, n, off, disabled), restores the rendering of the hole — the reference's
// own text in a `command:` / `postcondition:`, `null` in a `script:` or an
// action parameter. Every other hole renders that way on both positions. An
// unknown value warns and keeps the default.
const EnvOutputRefs = model.EnvStrictOutputRefs

func defaultOutputRefsOwed() bool {
	raw := os.Getenv(EnvOutputRefs)
	if strings.TrimSpace(raw) == "" {
		return true
	}
	enabled, known := parseEnvBool(raw)
	if !known {
		iterlog.New(iterlog.LevelWarn, os.Stderr).Warn("OUTPUT_REFS_INVALID: %s=%q is not a boolean; keeping the default (an owed output reference fails its tool node)", EnvOutputRefs, raw)
		return true
	}
	return enabled
}

// WithOutputCorrectionBudget bounds the number of optional correction calls
// made after a schema-invalid node output. A zero budget disables correction;
// negative values are treated as zero. The budget is per node invocation and is
// persisted on the run so a resume cannot reset the bound.
func WithOutputCorrectionBudget(budget int) EngineOption {
	return func(e *Engine) {
		if budget < 0 {
			budget = 0
		}
		e.outputCorrectionBudget = budget
	}
}

// WithPauseSignal wires an external pause request channel into the
// engine. When a caller closes the channel (or sends a non-blocking
// send-and-don't-care signal), the engine pauses at the next safe
// boundary (top of execLoop, between LLM turns inside an agent, etc.)
// and returns ErrRunPausedOperator after saving a checkpoint.
//
// This is the engine-side hook the studio's "Pause now" button + the
// POST /api/runs/{id}/pause endpoint depend on (Phase 1). Distinct
// from ctx cancellation: a paused run is resumable like a
// failed_resumable run; a cancelled run is terminal.
//
// Pass nil (the default) to opt out — engine pause is then disabled
// and the only way to interrupt a run is ctx cancellation (i.e.
// Cancel).
func WithPauseSignal(ch <-chan struct{}) EngineOption {
	return func(e *Engine) { e.pauseSignal = ch }
}

// WithOverrideChannel wires the live-steering command channel
// (bump_loop / raise_budget — see override.go). The engine drains it at
// the top of every execution-loop iteration, on the loop goroutine
// itself, so overrides never race the single-writer run state. Senders
// use OverrideMsg.Await to bound their wait: a run busy inside a long
// node acks at the next boundary, exactly like operator pause. nil
// disables steering (the default).
func WithOverrideChannel(ch <-chan *OverrideMsg) EngineOption {
	return func(e *Engine) { e.overrideCh = ch }
}

// WithDailyCap wires a per-(store, UTC-day) LLM spend cap into the
// engine. Before each node executes, the engine checks the shared daily
// ledger; if the cap is over (and not overridden for the day) it pauses
// the run (resumable, status paused_operator) with a run_paused event
// tagged reason=cost_cap_daily. After each node it records the run's
// cumulative cost back into the ledger. Because the ledger is shared
// across all runs in a store, one run tripping the cap causes every
// other running run to pause at its next node boundary, and the
// dispatcher to stop launching new work.
//
// Pass nil (the default, or a disabled guard from NewDailyCapGuard) to
// opt out — the cap is then inert.
func WithDailyCap(g *DailyCapGuard) EngineOption {
	return func(e *Engine) { e.dailyCap = g }
}
