package runview

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SocialGouv/iterion/pkg/alert"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/clock"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/notify"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/runtime/recovery"
	"github.com/SocialGouv/iterion/pkg/runview/runstream"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/sessionboard"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/usagecap"
	"github.com/SocialGouv/iterion/pkg/workspacetrack"
)

// LaunchSpec describes a workflow invocation. Mirrors the inputs of
// `iterion run` but framed as data so HTTP handlers (and any future
// programmatic caller) construct it without going through cobra flags.
type LaunchSpec struct {
	FilePath string // absolute .bot path; sandbox check is the caller's job
	// Source carries the .bot source verbatim. Used by cloud-mode
	// callers when the server pod has no local copy of the workflow
	// (the studio SPA uploads the source inline). When non-empty it
	// takes precedence over FilePath for parsing; FilePath is still
	// retained for display and for the runner to recompile against
	// the same logical workflow.
	Source string
	// ExecutionContext is an optional caller declaration for the versioned
	// run-context contract. When omitted, the service resolves a legacy
	// compatible context from the launch inputs and persists it on the run.
	ExecutionContext *store.ExecutionContext `json:"execution_context,omitempty"`
	Vars             map[string]string       // --var-style overrides
	// TrustedVarNames are the launch var names whose value the OPERATOR
	// decided, as the lane that built this spec declares them (the CLI's
	// --var, cfg.OperatorLaunchVars, a schedule's own vars). The launch-time
	// pre-flights narrow a routing gate through a declared default or one of
	// these names — never through a lane-filled value, which the webhook
	// lanes seed from the delivery payload (reviewPRVars, fixerPRVars), and
	// which would hand the gate a route the payload chose (ADR-129 §4, rule
	// 2). Empty means launch values narrow nothing and only declared
	// defaults do — the conservative half, and the DELIBERATE answer of
	// every lane whose vars are not an operator's own gesture: a board card
	// and a pipeline ticket carry bot_args a webhook wrote from the delivery
	// payload (ensureBoardCard: the comment body, the PR url, a hand-off),
	// so those lanes pin nothing. The manual launch (runs_launch.go) and the
	// webhook config's OPERATOR layer do.
	TrustedVarNames []string
	// AllowUnknownInputs is the operator's explicit opt-out of the #1757
	// input check: an input that names no declared var rides the launch
	// (warned, never silent) instead of refusing it. The forwarding channel
	// a parent's undeclared payload key rides to a subbot ({{input.extra}}
	// in a node's `with:`) is this opt-out's legitimate user; a typo'd key
	// stays the default's refusal. False = the check runs.
	AllowUnknownInputs bool
	// RefuseUndecidedRoutingFields is the card lanes' launch shape
	// (ADR-129 §7, #2665): a board card's vars are the delivery payload's
	// own answer and no operator gesture follows the launch, so a
	// backend/model/provider/effort field the launch's vars reading cannot
	// decide (a {{vars.*}} span naming an undeclared or late var) refuses
	// the launch instead of running undecided — a gate may only certify
	// the route the run will spend. False = every other lane's shape: the
	// undecided field stays undecided and the per-reader pre-flights
	// answer as they always have.
	RefuseUndecidedRoutingFields bool
	// Preset is the name of an in-source preset (presets: block) to
	// apply before Vars. Unknown name → launch error. Empty means no
	// preset.
	Preset string
	RunID  string // optional explicit ID; auto-generated when empty
	// SubmissionKey makes the launch an idempotent submission (submission.go):
	// the run id is derived from the key and the caller's tenant, and a key
	// whose run already exists answers from that run — completing a cloud run
	// persisted but never published, refusing a spent one — instead of
	// failing or creating a second run. A RunID set beside it must be the
	// derived one.
	SubmissionKey string
	Timeout       time.Duration // 0 disables
	// MergeInto controls the worktree-finalization fast-forward target
	// for `worktree: auto` runs. "" or "current" → FF the user's
	// currently-checked-out branch (default); "none" → skip FF;
	// <branch-name> → FF that branch (only honoured when it matches
	// the currently-checked-out branch).
	MergeInto string
	// BranchName overrides the default storage branch
	// `iterion/run/<runID>` (the stable key, #1366) created on the worktree's HEAD.
	BranchName string
	// MergeStrategy selects how the run's commits are landed on the
	// merge target: "squash" (default — collapse into one commit) or
	// "merge" (fast-forward, preserve history). Persisted on run.json
	// so the deferred-merge UI can pre-fill the same choice.
	MergeStrategy store.MergeStrategy
	// AutoMerge captures the launch-time intent. When true, the engine
	// applies MergeStrategy synchronously at end of run; when false the
	// engine creates the storage branch only and leaves merge_status
	// pending for the UI to drive via POST /api/runs/{id}/merge.
	AutoMerge bool
	// AttachmentPromote, when set, is invoked after CreateRun and
	// before the engine starts. It is expected to materialise every
	// attachment declared in `attachments:` into the run-scoped store
	// (typically by promoting uploads from a staging area). Errors
	// abort the launch. An out-of-process path — the cloud publisher, a
	// detached runner — invokes it before its hand-off, once the run row
	// exists (PromoteForHandoff): the process that runs the engine has no
	// staging area, and a run handed over without its attachments would
	// start without them in silence.
	AttachmentPromote runtime.AttachmentPromoteFunc
	// Backend, when non-empty, overrides the workflow's `default_backend:`
	// for this run. Node-level explicit `backend:` declarations still
	// win — this is a soft default override, not a hard force. Empty
	// preserves the resolver chain. NOTE: the detached runner path
	// (ITERION_RUNS_DETACHED=1) does not yet honor this field; the
	// service layer logs a warning and ignores it there.
	Backend string
	// Compress is the run-level command-output-compression override
	// ("", "on", "ultra", "off") from the studio Launch toggle. ""
	// inherits the workflow/node `compress:` DSL then ITERION_COMPRESS. Highest
	// priority input to rewrite.Resolve. See docs/plugins.md.
	Compress string
	// AutoMemory is the run-level auto-memory (MEMORY.md) override ("", "on",
	// "off") from the studio Launch toggle. "" inherits the workflow/node
	// `auto_memory:` DSL then ITERION_AUTO_MEMORY.
	AutoMemory string
	// AmbientContext is the run-level ambient-context override ("", "none",
	// "workspace", "operator", "all"; ADR-119). "" inherits the workflow/node
	// `ambient_context:` DSL then ITERION_AMBIENT_CONTEXT.
	AmbientContext string
	// Codemode is the run-level codemode override ("", "on", "off"; ADR-165).
	// "" inherits the workflow/node `codemode:` DSL — deliberately no
	// environment rung. It wins over the authored rungs in BOTH directions:
	// an operator may keep a declared capability off for this run, and may
	// arm it on a node whose author stayed silent (then a backend that
	// serves no codemode tool refuses at dispatch, and the picker screen
	// names that before the run).
	// CodemodeBounds raises bounds for the run, field by field: a zero field
	// means the launch did not choose and the authored value stands. Every
	// value still passes scripthost.Clamp at spawn (ceiling, floor, OnClamp
	// report), so the launch never bypasses a bound by asking.
	Codemode       string
	CodemodeBounds *ir.CodemodeBounds
	// LoopBudgetGuard is the run-level back-edge affordability override
	// ("", "on", "off"). "" inherits the workflow `loop_budget_guard:` then
	// ITERION_LOOP_BUDGET_GUARD.
	LoopBudgetGuard string
	// Supervisors is the run-level kill switch for DSL-declared
	// `supervisor NAME:` watchers ("", "on", "off"). "" inherits
	// ITERION_SUPERVISORS; the default is on. See docs/supervisors.md.
	Supervisors string
	// Permission is the run-level tool-permission-gate mode override
	// ("", "off", "ask", "deny") from the studio Launch toggle. ""
	// inherits the workflow/node `permission:` DSL then
	// ITERION_PERMISSION. See docs/permissions.md.
	Permission string
	// ReviewMode is the run-level review-topology override
	// ("", "auto", "single", "paired") from the studio Launch toggle /
	// dispatcher. Only affects bots that declare a review_mode var. ""
	// / "auto" resolves to single; "paired" adds the second reviewer. The
	// retired "mono"/"dual" spellings still read as single/paired. See
	// pkg/reviewtopology.
	ReviewMode string
	// RetryPolicy is the retry contract already RESOLVED across its layers
	// by the launch site (per-run override → launching surface → bot
	// manifest → machine default, clamped by the platform ceiling). It is
	// snapshotted verbatim onto the run document so the runner can read it
	// without knowing schedules or manifests exist. Nil = the consumer
	// applies pkg/retrypolicy's defaults.
	RetryPolicy *store.RunRetryPolicy
	// LLMRoutePolicy is the adaptive-routing policy already RESOLVED by
	// the launch site (pkg/llmroute, ADR-121): pair order, triggers,
	// refused_pinned_key, strict — with provenance. Snapshotted verbatim
	// onto the run doc beside RetryPolicy. Nil = the consumer applies the
	// package defaults.
	LLMRoutePolicy *store.RunLLMRoutePolicy
	// PoolAttachment is the pool attachment already RESOLVED by the launch
	// site (ADR-164): the frozen {pool, strategy} — nil when no attachment
	// resolved (today's pool behavior), non-nil with an empty PoolID when a
	// level resolved-disabled. Snapshotted verbatim onto the run doc beside
	// LLMRoutePolicy.
	PoolAttachment *store.RunPoolAttachment
	// ModelOverrides are launch-time per-node/-group backend+model overrides
	// (studio Launch dropdowns). Each entry targets nodes by selector (node id,
	// id glob, or kind keyword agent|judge) and wins over the node's DSL
	// backend:/model:. Empty applies nothing. Composes with ReviewMode. See
	// model_override.go. Detached mode (ITERION_RUNS_DETACHED=1) carries
	// neither this nor the resolved routing policy — both are ignored
	// there, and the launch logs a warning naming it.
	//
	// Precedence, as the fold (EffectiveModelOverrides) implements it: a
	// launch row wins a policy cell on the SAME selector (the launch's rows
	// sit after the policy's, and the later rule wins a tie), and a launch
	// row pinning a field on "*" shadows the policy's cells on that field
	// outright — the launcher's canonical gesture (a dropdown / bare flag
	// records "*") must beat a more specific policy selector on score
	// alone. Residual: a policy cell on a more specific selector than any
	// launch row pinning the same field still wins on specificity inside
	// the folded list. Within the launch's own rows, specificity rules as
	// before.
	ModelOverrides []ModelOverrideEntry
	// LaunchModelOverrides is the launch's own rows as ModelOverrides held
	// them before the fold: foldAndScreen records them here, and the launch
	// stamps them on the run document (store.Run.LaunchModelOverrides) for
	// the subbot children of the run's tree. A caller never sets it.
	LaunchModelOverrides []ModelOverrideEntry
	// RoutingPolicy is the launch-frozen outcome contract (validated
	// and hashed by the HTTP layer); persisted on the run doc and
	// replayed from it on resume.
	RoutingPolicy *store.RoutingPolicy
	// Fallback is the operator's ordered run-level fallback chain (the
	// studio Launch row; a single CLI --fallback becomes a one-stage chain).
	// It applies to agent nodes that declare no `fallbacks:` of their own,
	// and never to judges —
	// a weaker judge still emits a well-formed verdict, so a blanket
	// launch setting must not reach one. Empty = none. See ADR-087.
	Fallback []FallbackEntry
	// Budget carries launch-time budget-cap overrides for the workflow's
	// `budget:` block — the HTTP equivalent of the CLI --max-cost-usd /
	// --max-tokens / --max-duration / --max-iterations /
	// --max-parallel-branches flags. Applied to the compiled workflow after
	// recipe/preset resolution and before the executor snapshots Budget
	// (non-zero field wins, zero inherits — see ir.ApplyBudgetOverrides).
	// The detached path forwards it as the CLI flags; the queued cloud
	// path publishes it on the RunMessage (clamped to the pool grant),
	// persists the raw ask on the run doc, and replays it on resume so
	// unattended auto-retries keep the cap the launch declared.
	Budget *ir.BudgetOverrides
	// ParentRunID, ShardIndex, ShardCount, ShardLabel are set when a
	// parent run dispatches this as a shard child (see Cap. 3 in
	// docs/security-bots-distributed.md). The cloudpublisher copies
	// them onto the persisted Run document AND onto the published
	// RunMessage so the runner pod that picks up the work knows it's
	// part of a sharded set.
	ParentRunID string
	// ParentNodeID identifies the parent subbot node for nested launches.
	// Shard children leave it empty; runtime still persists the legacy
	// ParentNodeID field when the direct engine supplies it.
	ParentNodeID string
	ShardIndex   int
	ShardCount   int
	ShardLabel   string
	// CallbackURL, when set, is an http/https endpoint the engine POSTs
	// a run-completion webhook to when the run terminates (see
	// pkg/notify). Lets a programmatic caller (chat adapter, CI bridge)
	// be told the run finished without polling. Empty for CLI / studio.
	CallbackURL string
	// CallbackToken is an opaque value echoed back verbatim in the
	// completion payload so the receiver can correlate the callback to
	// the originating request (e.g. a chat thread id) without state.
	CallbackToken string
	// CallbackAnswerNode optionally names the node whose latest artifact
	// holds the run's user-facing answer (the "final_answer" field).
	// Empty → the notifier scans all artifact nodes for "final_answer".
	CallbackAnswerNode string
	// RepoURL / RepoRef, when set, propagate onto the published
	// RunMessage so a cloud runner clones the repo before sandboxing.
	// Used by webhook-launched runs (inbound MR review) where the
	// operator has no local checkout.
	RepoURL string
	RepoRef string
	// Trust classifies who wrote the code RepoURL/RepoRef resolve to. The
	// zero value is the trusted default; a launch surface that admits an
	// outsider's tree (the fork review lane) sets store.RunTrustFork, and
	// everything the run is then denied is decided from the RUN, not from
	// here — this field only gets the fact onto the document.
	Trust store.RunTrust
	// RepoSHAExpected pins the commit this launch admitted, for a RepoRef an
	// untrusted party can move. Empty disables the runner's comparison.
	RepoSHAExpected string
	// ForkAuthorSubject is the per-contributor metering subject the fork
	// review lane's admission composed (orgusage.ForkAuthorSubject's exact
	// spelling, built on the metering id the org budget used). Persisted on
	// the run document and mirrored onto the queue message, so the runner's
	// recordOrgSpend charges the author's dollars beside the org's and every
	// resume/retry re-enters the SAME subject. Empty on every trusted
	// launch.
	ForkAuthorSubject string
	// Admitted is what the launch gate judged for this launch, stamped by the
	// surface that crossed it (the run launch API, the inbound webhook tail):
	// the trust it admitted and the fork author subject it charged. Launch
	// compares it with the trust the launch is published under — its own,
	// lowered to that of the runs it is launched from — and refuses an
	// untrusted launch on a nil or a different admission
	// (CheckLaunchAdmitted). Nil on every surface that crossed no gate.
	Admitted *GateAdmission
	// ForkLanePool is the runner pool an UNTRUSTED launch executes on
	// (ADR-162 Q3 and decision 10): the pool its fork-lane config names, or
	// the pool the untrusted run it is launched from was stamped with
	// (inheritSourceTrust). The cloud publisher stamps it as the run's
	// RunnerPool — the document and the wire — so a fork run lands on that
	// pool alone, and refuses an untrusted launch that names none. Empty on
	// every trusted launch, whose pool is its team's mapping.
	ForkLanePool string
	// ProjectPath is the stable forge slug ("group/project") the run
	// targets, persisted on the run so the studio can filter/group runs
	// by repository and the runner's spend meter (repoForSpend) can charge
	// the run to it. Set by every repo-targeted cloud launch surface:
	// the inbound webhooks, the repo-targeted POST /api/runs, and the
	// board dispatcher (#2371, D33); empty otherwise.
	ProjectPath string
	// BotID is the id of the bot this run launches: a catalogue bot's
	// name ("review-pr"), a team or platform bot's slug
	// ("review-pr-pool"). The cloud publisher uses it to resolve
	// bot-secret bindings during credential sealing; memory, pledges and
	// the BYOK audience key on it too. Empty for plain .bot launches.
	BotID string
	// BotManifestName is the manifest name of the bundle the launch serves
	// — the second spelling the routing cells' bot dimension reaches the
	// bot by (a team fork keeps its catalogue bot's name under its own
	// slug). Never an identity key: the launch fold alone reads it.
	BotManifestName string
	// BundleDir, when set, is the launch-materialized directory of a resolved
	// cloud bundle (catalog, team bot or platform override): compile merges
	// its prompts/ into the AST exactly like a baked bundle's, so they
	// participate in IR validation and the workflow hash. Server-owned temp
	// dir, cleaned up by the launch surface after Launch returns; never
	// persisted.
	BundleDir string
	// BundleEntry is the launched entry's base name inside BundleDir when it
	// is not the canonical main.bot: a bundle's promoted sibling entry, or
	// the loose catalogue file the snapshot froze without one (#1896). The
	// compile opens BundleDir with it as the main (bundle.OpenDirEntry).
	// Empty means main.bot.
	BundleEntry string
	// ExpectProgramHash pins the launch to a program its caller read: the
	// workflow identity (CompiledSource.Hash — the main, the bundle's
	// prompts/ and presets/, the fragments and the include closure) that
	// LaunchProgramHash answered for it. It is held on the publisher lane
	// alone: the launch is refused (ErrProgramChanged) when the compile whose
	// result is published reads another program (checkPinnedProgram). A lane
	// that reads the bot again after accepting the launch refuses a pin
	// outright (ErrLaunchPinUnsupported). Empty compares nothing.
	ExpectProgramHash string
	// BotBundle carries the immutable collection and its origin to the cloud
	// publisher. Nil for loose/inline launches that bypass bundle resolution.
	BotBundle *BotBundleRef
	// BotSourceTier names which tier served this launch (store.BotSourceTier*):
	// team, platform or baked. Persisted on the run so a launch says which
	// bundle it ran — BotBundle answers it only for the two STORED tiers, and
	// a baked resolution is otherwise indistinguishable from no resolution at
	// all. Empty for loose/inline launches.
	BotSourceTier string
	// KeyOverrides pins a specific BYOK key per LLM provider for this run
	// (provider name → api_key id), overriding the org/user default in
	// secrets.Resolve. Set by webhook launches that carry per-webhook key
	// bindings; empty for normal launches. See docs/byok.md.
	KeyOverrides map[string]string
	// SecretOverrides pins a stored secret per workflow-secret name (name ->
	// secret id) for this run, overriding the org bot-secret binding. Set by
	// webhook launches carrying per-webhook secret bindings. See docs/byok.md.
	SecretOverrides map[string]string

	// --- Dispatcher-convergence fields (ADR-046) ---
	// These four carry the invariants the dispatcher's EngineRunner.Dispatch
	// needs so it can route its execution step through this single launch
	// authority without losing workspace / stall / cap / retry semantics. All
	// are per-launch overrides; empty/nil inherits the service-level default.

	// WorkDir overrides the service-level working directory for this launch
	// (runtime.WithWorkDir). The dispatcher sets it to the per-issue isolated
	// worktree so `${PROJECT_DIR}` in bot var defaults expands to that
	// worktree, not the daemon's cwd. Empty inherits WithWorkDir.
	WorkDir string
	// WorktreeBaseCommit pins worktree:auto to a host-verified commit.
	// Cross-project delegation uses it to execute an exact snapshot without
	// moving or staging the operator's checkout.
	WorktreeBaseCommit string
	// BotOrigin is the workflow code provenance; Delegation links an
	// optional worker run to the source run episode that requested it.
	BotOrigin  *store.BotOrigin
	Delegation *store.RunDelegation
	// ExtraObservers are per-launch event observers fired on EVERY run
	// event — both the engine-level events runtime.WithEventObserver sees
	// AND the high-frequency tool_started/tool_called events the backend
	// hook layer emits (which bypass the engine callback) — matching the
	// dispatcher's stall-heartbeat semantics. The dispatcher wires one that
	// advances its last-event watermark for stall detection. Empty adds
	// none. Delivered through TWO disjoint seams — runtime.WithEventObserver
	// for engine events + ExecutorSpec.EventObservers for backend-hook
	// events — so no store wrapper is interposed (a wrapper would shadow the
	// store's optional capabilities against the executor/sandbox type-probes;
	// ADR-046).
	ExtraObservers []func(store.Event)
	// DailyCap, when non-nil, overrides the service-level per-(store, UTC-day)
	// spend-cap guard for this launch (runtime.WithDailyCap). The dispatcher
	// builds it from its SINGLETON SpendStore so every concurrent dispatched
	// run writes the one ledger, serialising on a single mutex. Nil inherits
	// the service's dailyCap.
	DailyCap *runtime.DailyCapGuard
	// SourceRef stamps who originated this run onto the run record
	// (runtime.WithSource); the studio RunHeader links back to it. Dispatcher,
	// schedule, and typed Studio-chat launches populate it. Nil leaves Source
	// unset (CLI / ordinary Studio Launch / fork launches).
	SourceRef *store.RunSource
	// PipelineTicketID is the native ticket this ROOT launch belongs to.
	// Purely a concurrency-gate hint: a ticket whose last run died sits in
	// the pipeline board's needs-attention lane and RESERVES a slot so
	// nothing takes the place it needs to restart into. Passing the id here
	// makes this launch CONSUME that ticket's own reservation instead of
	// being refused by it — without it, the card would deadlock behind the
	// slot it is holding for itself. Empty for every non-ticket launch.
	PipelineTicketID string
	// OnOutcome, when set, is invoked once with the run's terminal Go error
	// (nil on success, runtime.ErrRunPaused/ErrRunPausedOperator on a pause,
	// the failure error otherwise) just before the run goroutine closes
	// LaunchResult.Done. It is the return-path completion of the four data
	// fields above: a blocking caller (the dispatcher's EngineRunner routing
	// through this launch authority) reads the SAME typed error the direct
	// engine.Run would have returned, so its retry / park / sandbox-backoff
	// logic stays byte-identical. Nil for fire-and-forget CLI / studio /
	// webhook launches. Not honoured on the cloud-queue or detached paths.
	OnOutcome func(error)
}

// ModelOverrideEntry is one launch-time per-node/-group model+backend
// override directive (studio Launch dropdowns). Selector matches a node by
// exact id, id glob ("reviewer_*"), or kind keyword ("agent"|"judge"). Empty
// Backend/Model/Provider fields leave that dimension unchanged.
type ModelOverrideEntry struct {
	Selector string `json:"selector"`
	Backend  string `json:"backend,omitempty"`
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Effort re-targets reasoning_effort for the matched nodes. Validated by
	// the HTTP handler against ir.ValidReasoningEfforts before it gets here.
	Effort string `json:"effort,omitempty"`
}

// FallbackEntry is one stage of the operator's ordered run-level
// fallback chain.
type FallbackEntry struct {
	Backend  string `json:"backend,omitempty"`
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
}

// toRunFallback folds launch entries into the IR chain. Targetless
// entries stay in place so ApplyRunFallback can preserve stage indexes
// while screening every stage independently.
func toRunFallback(entries []FallbackEntry) []ir.Fallback {
	if len(entries) == 0 {
		return nil
	}
	out := make([]ir.Fallback, 0, len(entries))
	for _, e := range entries {
		out = append(out, ir.Fallback{
			Name:     ir.RunFallbackName,
			Backend:  e.Backend,
			Model:    e.Model,
			Provider: e.Provider,
		})
	}
	return out
}

// toModelOverrides folds the launch entries into the engine's ModelOverrides
// through model.OverridesFrom — the one fold every launch surface shares.
func toModelOverrides(entries []ModelOverrideEntry) model.ModelOverrides {
	return ModelOverridesFromRun(RunModelOverrides(entries))
}

// knownLaunchOverrides marks a launch's own rows as known to the executor
// (ExecutorSpec.LaunchModelOverrides): empty rows say the launch carried none.
func knownLaunchOverrides(o model.ModelOverrides) *model.ModelOverrides { return &o }

// LaunchOverridesOfRun is the launch's own rows among a run's overrides, as
// its document records them (store.Run.LaunchModelOverrides — a subbot
// child's records its tree's root rows). A document that records none holds
// no launch row, unless its routing policy froze no override cell: then its
// overrides are the launch's rows whole (a CLI launch, or a document written
// before the field). A document written before the field WITH policy cells
// cannot be split, and reads as cells only.
func LaunchOverridesOfRun(run *store.Run) model.ModelOverrides {
	if run == nil {
		return model.ModelOverrides{}
	}
	if len(run.LaunchModelOverrides) > 0 {
		return ModelOverridesFromRun(run.LaunchModelOverrides)
	}
	if run.LLMRoutePolicy == nil || len(run.LLMRoutePolicy.Overrides) == 0 {
		return ModelOverridesFromRun(run.ModelOverrides)
	}
	return model.ModelOverrides{}
}

// ModelOverridesFromRun adapts persisted pins through the same fold used by
// launch and cloud execution, including the operator's reasoning effort.
func ModelOverridesFromRun(rows []store.RunModelOverride) model.ModelOverrides {
	out := make([]model.OverrideEntry, len(rows))
	for i, e := range rows {
		out[i] = model.OverrideEntry{Selector: e.Selector, Backend: e.Backend, Model: e.Model, Provider: e.Provider, Effort: e.Effort}
	}
	return model.OverridesFrom(out)
}

// ModelOverrideEntriesFromRun reads persisted rows back as launch entries,
// the inverse of RunModelOverrides.
func ModelOverrideEntriesFromRun(rows []store.RunModelOverride) []ModelOverrideEntry {
	if len(rows) == 0 {
		return nil
	}
	out := make([]ModelOverrideEntry, len(rows))
	for i, r := range rows {
		out[i] = ModelOverrideEntry{Selector: r.Selector, Backend: r.Backend, Model: r.Model, Provider: r.Provider, Effort: r.Effort}
	}
	return out
}

// RunModelOverrides converts the launch entries into the persisted
// representation stamped on the run record (so the studio Overview can show
// what a run was launched with) and, in cloud mode, published on the queue for
// the runner pod. Distinct from ModelOverridesFromRun, which builds the
// engine's live override set applied to the executor.
func RunModelOverrides(entries []ModelOverrideEntry) []store.RunModelOverride {
	if len(entries) == 0 {
		return nil
	}
	out := make([]store.RunModelOverride, 0, len(entries))
	for _, e := range entries {
		out = append(out, store.RunModelOverride{
			Selector: e.Selector,
			Backend:  e.Backend,
			Model:    e.Model,
			Provider: e.Provider,
			Effort:   e.Effort,
		})
	}
	return out
}

// BotBundleRef freezes a cloud bundle collection and identifies a stored
// origin, when present, by its
// tenant scope — a team id, or botsource.PlatformTenantID for a
// deployment-wide override — plus slug and the row version resolved at
// launch. The runner fetches the row, VERIFIES the version still matches
// (a push racing the launch fails the run loudly instead of pairing this
// launch's IR with newer resources), and materializes it as the run's
// bundle.
type BotBundleRef struct {
	TenantID string `json:"tenant_id"`
	Slug     string `json:"slug"`
	Version  int    `json:"version"`
	// Snapshot carries the immutable launch-resolved collection (including
	// sibling subbots). The publisher may offload it; the digest binds bytes.
	Snapshot       json.RawMessage `json:"snapshot,omitempty"`
	SnapshotDigest string          `json:"snapshot_digest,omitempty"`
}

// ResumeSpec describes a resume request.
type ResumeSpec struct {
	RunID    string
	FilePath string // .bot file (loaded fresh; must match the run's WorkflowHash unless Force)
	// ExpectedStatus is an optional authority-side compare-and-set guard. It
	// is used by durable assistant missions so a proposal prepared against a
	// failed run can never resume a later operator-paused or cancelled state.
	ExpectedStatus store.RunStatus
	// ReceiptID correlates the durable mission action with run_resumed. It is
	// host-issued and never accepted from an assistant artifact directly.
	ReceiptID string
	// Admitted is what the launch gate judged for this resume, stamped by the
	// surfaces that cross it (the HTTP resume, the WS answer, the retry
	// sweeper); nil on every surface that crosses none. Resume and the cloud
	// publisher's SubmitResume compare it with the run document they resume
	// (CheckResumeAdmitted): an untrusted run is never resumed on a nil or a
	// mismatched admission.
	Admitted *GateAdmission
	// ExpectOrigin is the origin a checked surface admitted for RunID.
	// Resume verifies the run it loads against it before anything is
	// reconciled, written, published or spawned, binds its budget writes to
	// it, and verifies the run again under the spawn lock; the cloud
	// publisher verifies the document it republishes from and binds its
	// queued claim to it. The resumed execution never inherits the binding.
	// The zero value is unchecked.
	ExpectOrigin ActionOrigin
	// Source mirrors LaunchSpec.Source: cloud-mode callers can supply
	// the .bot contents inline so the server pod does not need to
	// resolve FilePath against a local filesystem.
	Source string
	// BundleDir / BotBundle mirror LaunchSpec's fields: a cloud resume of a
	// stored bot re-resolves the bundle fresh (like credentials are
	// re-sealed), so the compile merge and the runner-side materialization
	// stay consistent with THIS resume's source. BundleEntry is
	// LaunchSpec's entry of the same pair — the launched entry's base name
	// inside BundleDir when it is not main.bot (#1896).
	BundleDir   string
	BundleEntry string
	BotBundle   *BotBundleRef
	Answers     map[string]any // answers for human nodes; ignored for failed_resumable
	// HostInputs are host-attested, ephemeral fields merged into the paused
	// human node output for downstream mappings. They are deliberately kept
	// out of human_answers_recorded and published artifacts: this is a derived
	// projection (for example bounded chat history), not operator speech and
	// not a second durable authority.
	HostInputs map[string]any
	Force      bool // skip workflow hash check
	// AcceptScratchLoss is the operator's consent to resume although the
	// run's scratch does not travel (SCRATCH_NOT_PORTABLE): without it, or
	// with an older bank. Force never gives it — it accepts a changed source
	// or artifact contract only.
	AcceptScratchLoss bool
	Timeout           time.Duration // 0 disables
	// AutoMemory re-states the run-level auto-memory override ("", "on",
	// "off"). It is not inherited from the original launch: overrides are not
	// persisted on the run, so a resume that said nothing would silently fall
	// back to the workflow's own value — turning memory on for a run the
	// operator had launched hermetically.
	AutoMemory string
	// AmbientContext re-states the run-level ambient-context override, for the
	// same reason AutoMemory does: a resume that said nothing would fall back
	// to the workflow's value, and could hand the operator's setup to a run
	// launched with `none`.
	AmbientContext string
	// Codemode re-states the run-level codemode override ("", "on", "off").
	// Unlike AutoMemory the launch PERSISTED its choice on the run doc, so
	// a resume that says nothing replays the launch's decision
	// (resumeExecutorSpec reads it); an explicit re-state here wins over
	// the replay. CodemodeBounds re-states the launch's bounds raise the
	// same way.
	Codemode       string
	CodemodeBounds *ir.CodemodeBounds
	// LoopBudgetGuard re-states the run-level back-edge affordability
	// override ("", "on", "off"), for the same reason AutoMemory does.
	LoopBudgetGuard string
	// Supervisors re-states the run-level supervisors kill switch
	// ("", "on", "off"), for the same reason AutoMemory does.
	Supervisors string
	// Automatic marks a machine-initiated resume — the retry sweeper, or any
	// caller resuming without an operator's request: the resume gate then
	// applies CanAutoResume() instead of CanOperatorResume(). CanAutoResume
	// excludes cancelled (an operator's cancel is a decision automation never
	// overrides), so a cancel landing between a sweeper's claim and its
	// publish is refused instead of being flipped back to queued by the CAS —
	// which clears run.Error, the only PR-closed marker the runner admission
	// reads. Operator surfaces (HTTP resume, WS answers, chat commands,
	// studio, MCP) leave this false.
	Automatic bool

	// Frozen, when set, re-admits the program a park froze (FrozenResume,
	// LoadFrozenProgram) instead of the run's current source — a capacity
	// park's always, a usage-window park's once its current source was
	// refused for a change: no file path or source is resolved or compiled,
	// the envelope's IR and bundle reference are republished verbatim, and
	// the record's binding to the run is checked again on every document the
	// resume acts on (ErrFrozenProgramStale). Cloud only, never forced; the
	// credentials, the capacity admission and everything else an attempt
	// carries are resolved as every resume's are. Set by the retry sweeper.
	Frozen *FrozenResume

	// Budget re-states the operator's cap ask FOR THIS RESUME. Non-nil
	// overrides the launch-time budget persisted on the run doc (which
	// is otherwise the replay source) — the "raise the cap + resume"
	// recovery. Persisted to the run doc so a subsequent auto-retry
	// keeps the raised cap instead of silently reverting to the launch
	// ask that already killed the run. Nil = inherit the doc's replay
	// source (today's behaviour).
	// UnlimitedWorkflow can also be activated between conversational turns;
	// once active, subsequent resumes preserve that choice.
	Budget *ir.BudgetOverrides
}

// CodemodeResumeQuota extracts only a resume request's explicit scratch quota
// dimensions. Call it before merging the request with persisted bounds.
func CodemodeResumeQuota(bounds *ir.CodemodeBounds) store.CodemodeScratchLimits {
	if bounds == nil {
		return store.CodemodeScratchLimits{}
	}
	return store.CodemodeScratchLimits{Entries: max(0, bounds.StoreEntries), Bytes: max(0, bounds.StoreBytes)}
}

// RunBudgetOverrides converts an engine launch override into the persisted
// raw replay source. It is intentionally distinct from store.RunBudget, which
// is the effective/display snapshot after workflow and host ceilings resolve.
func RunBudgetOverrides(o *ir.BudgetOverrides) *store.RunBudgetOverrides {
	if o == nil || o.IsZero() {
		return nil
	}
	return &store.RunBudgetOverrides{
		MaxCostUSD:          o.MaxCostUSD,
		MaxTokens:           o.MaxTokens,
		MaxDuration:         o.MaxDuration,
		MaxIterations:       o.MaxIterations,
		MaxParallelBranches: o.MaxParallelBranches,
		UnlimitedWorkflow:   o.UnlimitedWorkflow,
	}
}

// BudgetOverridesFromRun rebuilds the engine override persisted on a run.
func BudgetOverridesFromRun(o *store.RunBudgetOverrides) *ir.BudgetOverrides {
	if o == nil {
		return nil
	}
	return &ir.BudgetOverrides{
		MaxCostUSD:          o.MaxCostUSD,
		MaxTokens:           o.MaxTokens,
		MaxDuration:         o.MaxDuration,
		MaxIterations:       o.MaxIterations,
		MaxParallelBranches: o.MaxParallelBranches,
		UnlimitedWorkflow:   o.UnlimitedWorkflow,
	}
}

// MergeBudgetOverrides replays base and admits only a monotonic unlimited
// activation from next. A resume is continuation, not a second launch form:
// allowing it to replace finite caps would make unattended resumers silently
// change operator intent. Once unlimited, re-capping is unsafe because the
// session may already have spent beyond the old workflow limit.
func MergeBudgetOverrides(base, next *ir.BudgetOverrides) *ir.BudgetOverrides {
	if base == nil && (next == nil || !next.UnlimitedWorkflow) {
		return nil
	}
	merged := ir.BudgetOverrides{}
	if base != nil {
		merged = *base
	}
	if next != nil && next.UnlimitedWorkflow {
		merged.UnlimitedWorkflow = true
	}
	if merged.IsZero() {
		return nil
	}
	return &merged
}

// RunSummary is the lightweight per-row shape returned by List.
// Heavier fields (events, artifacts, checkpoint detail) live in
// RunSnapshot — call Snapshot for the full view.
type RunSummary struct {
	ID string `json:"id"`
	// BirthID is the run's birth identity, as on the snapshot header
	// (RunHeader.BirthID): a view opened from this row expects it, so a run
	// replaced between the listing and the navigation is refused rather
	// than shown in its place. "" is a historical run.
	BirthID string `json:"birth_id"`
	// Name is the deterministic, human-friendly label for the run.
	// Empty for legacy runs persisted before this field existed.
	Name         string `json:"name,omitempty"`
	WorkflowName string `json:"workflow_name"`
	// BundleName is the bot/bundle label (e.g. "docs-refresh"). Sourced
	// from the persisted Run.BundleName; falls back server-side to
	// basename(BundlePath) (stripped of `.botz`) for legacy runs.
	// Empty for plain .bot runs with no bundle.
	BundleName string `json:"bundle_name,omitempty"`
	// BundleDisplayName is the bot's persona label (e.g. "Nexie") from
	// the bundle manifest. Empty for plain runs; the studio falls back
	// to BundleName then WorkflowName. Carried so the run list can
	// render readable bot-filter chips without a per-run fetch.
	BundleDisplayName string `json:"bundle_display_name,omitempty"`
	// SourceKind classifies how the run was triggered, for list filtering /
	// grouping: "manual" | "webhook" | "dispatcher" | "fork" | "shard".
	// Derived server-side from the run's source/owner; never persisted.
	SourceKind string `json:"source_kind,omitempty"`
	// TenantID is the team the run belongs to (wire name team_id, the
	// same spelling the ?team_id= scope parameter uses). Empty for
	// local-mode runs — the filesystem store is implicitly
	// single-tenant. Carried so a cross-tenant listing can attribute
	// each row (#2148); a per-team listing answers with the caller's
	// own team.
	TenantID string `json:"team_id,omitempty"`
	// RunnerPool is the sovereign runner pool (#2029) the run was
	// stamped with at launch. Empty = the shared default pool. Carried
	// so a cross-tenant view keeps pool-sovereign rows visually marked
	// (A19).
	RunnerPool string          `json:"runner_pool,omitempty"`
	Status     store.RunStatus `json:"status"`
	FilePath   string          `json:"file_path,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
	FinishedAt *time.Time      `json:"finished_at,omitempty"`
	Error      string          `json:"error,omitempty"`
	// PreEngineRefusal explains a refused delivery without inventing a failed status.
	PreEngineRefusal *store.PreEngineRefusal `json:"pre_engine_refusal,omitempty"`
	// FailureCode is Error's machine-readable classification (ADR-095);
	// empty = unknown/legacy.
	FailureCode store.FailureCode `json:"failure_code,omitempty"`
	// EndReason is the typed WHY the run ended, of which Error is the
	// human sentence — what tells "cancelled because its pull request
	// closed" from an operator's click. Empty = unknown/legacy.
	EndReason store.RunEndReason `json:"end_reason,omitempty"`
	// Source records the provenance needed to recover Studio chat tabs.
	Source *store.RunSource `json:"source,omitempty"`
	// Active reports whether the run is currently held by this
	// process's manager. A run with status "running" but Active=false
	// belongs to another process or to a previous boot — Cancel won't
	// reach it from here.
	Active bool `json:"active"`
	// RetryAfter is when a failed_resumable run will be resumed
	// automatically, once its provider quota window reopens. Nil means no
	// retry is armed — which is the whole point of surfacing it: a row
	// that will resume in 33h and a row that never will are otherwise
	// indistinguishable, both just "failed_resumable". RetryAttempts is
	// the run's position in its attempt budget.
	RetryAfter    *time.Time `json:"retry_after,omitempty"`
	RetryAttempts int        `json:"retry_attempts,omitempty"`
	// Worktree finalization summary (only populated for `worktree:
	// auto` runs that reached a clean exit). See store.Run for the
	// full semantics.
	FinalCommit      string              `json:"final_commit,omitempty"`
	FinalBranch      string              `json:"final_branch,omitempty"`
	FinalBranchError string              `json:"final_branch_error,omitempty"`
	BankState        store.BankState     `json:"bank_state,omitempty"`
	MergedInto       string              `json:"merged_into,omitempty"`
	MergedCommit     string              `json:"merged_commit,omitempty"`
	MergeStrategy    store.MergeStrategy `json:"merge_strategy,omitempty"`
	MergeStatus      store.MergeStatus   `json:"merge_status,omitempty"`
	AutoMerge        bool                `json:"auto_merge,omitempty"`
	// WorkDir / RepoRoot locate where a local run executed: WorkDir is
	// the absolute exec dir (worktree path or inherited cwd), RepoRoot
	// the main git repo it was forked from. The studio uses these to
	// offer a "by folder" run filter in desktop/local mode. Empty for
	// cloud runs (which carry ProjectPath instead) and legacy runs.
	WorkDir  string `json:"work_dir,omitempty"`
	RepoRoot string `json:"repo_root,omitempty"`
	// ProjectPath is the stable forge slug ("group/project") for
	// repo-targeted cloud runs — webhook, repo-targeted REST and
	// board-dispatched alike (#2371) — powering the "by repo" filter.
	// Empty in local mode.
	ProjectPath string `json:"project_path,omitempty"`
	// QueuePosition is set only for cloud-mode runs whose Status is
	// "queued"; nil otherwise. 1 means "next to be picked up". Computed
	// by the server (Mongo aggregation), not persisted on the run doc.
	// See cloud-ready plan §F (T-03, T-31).
	QueuePosition *int `json:"queue_position,omitempty"`
	// Run-tree shard tuple (T4b, refs #125): the child←parent edge plus
	// the shard coordinates mirrored from the queue message. Empty for a
	// top-level (non-sharded) run. Carried so the run list / children
	// endpoint can project a run's shard/child subtree without a per-run
	// fetch. See store.Run.
	ParentRunID string `json:"parent_run_id,omitempty"`
	// ParentNodeID is the IR node id of the subbot node in the parent
	// workflow that spawned this child run; empty for root runs and
	// non-subbot children. See store.Run.ParentNodeID.
	ParentNodeID string `json:"parent_node_id,omitempty"`
	ShardIndex   int    `json:"shard_index,omitempty"`
	ShardCount   int    `json:"shard_count,omitempty"`
	ShardLabel   string `json:"shard_label,omitempty"`
}

// ListFilter scopes a List request. Empty fields mean no filter.
type ListFilter struct {
	Status   store.RunStatus // exact match
	Workflow string          // exact match on WorkflowName
	Repo     string          // exact match on ProjectPath (cloud repo slug)
	// Bundle filters runs to those whose resolved bundle name (persisted
	// BundleName, falling back to basename(BundlePath) minus ".botz" —
	// see resolveBundleName) matches case-insensitively. Wire name: ?bot=.
	Bundle string
	Since  time.Time // UpdatedAt >= Since
	Limit  int       // 0 = no limit
	// Node filters runs to those whose persisted events include at
	// least one node_started for this IR node ID. Used by the studio
	// to surface "this node was touched by N runs" without scanning
	// every run on the client. Scanning happens at request time —
	// fine for hundreds of runs; wire an inverted index later if the
	// store grows past low thousands.
	Node string
	// Match keeps only the runs it accepts. It is Go-only, never on the wire:
	// a server-side reader states a predicate over the whole record (a bot's
	// identity across BotID, BotSourceTenant and the bundle name) that no
	// single field filter expresses.
	Match func(*store.Run) bool
}

// ArtifactSummary is the lightweight shape returned by ListArtifacts —
// just enough for the UI to populate a version selector without
// reading every artifact body.
type ArtifactSummary struct {
	Version   int       `json:"version"`
	WrittenAt time.Time `json:"written_at"`
}

// Service is the canonical façade over runtime + store + broker +
// manager. The HTTP server, the studio, and (optionally) the CLI all
// route through here — keeping a single source of truth for run
// lifecycle, validation, and event fan-out.
type Service struct {
	store    store.RunStore
	storeDir string
	// mergeTemps caches the per-run private temp dirs the no-storeDir
	// merge clone fallback lives in (merge_remote.go), keyed by run id —
	// one os.MkdirTemp per run, so the clone materialises once and the
	// later merge attempts reuse it. mergeTempsMu guards the lazily
	// built map.
	mergeTemps   map[string]string
	mergeTempsMu sync.Mutex
	// repositoryWrites is the host's hold on a repository the service's merge
	// methods write — merge, conflict staging by hand and by the agent,
	// finalize, abort (WithRepositoryWrites); nil holds nothing. The engine's
	// own merges do not go through it.
	repositoryWrites func(ctx context.Context, repoRoot string) (release func(), err error)
	// workspaceTracker versions the files a run produces, so a rewind can
	// undo a node's real work — the output map is only a summary for a
	// bot whose product is documentation or code. Filesystem-backed, so
	// nil in cloud mode (no local store dir) and for injected stores.
	workspaceTracker workspacetrack.Tracker
	// workspaceTrackDisabled is the per-service opt-out (see
	// WithoutWorkspaceTracking), checked alongside the env default.
	workspaceTrackDisabled bool
	// boardMCPHandler serves the capability-gated board/runs MCP routes for
	// the per-run gateway-reachable listener (C082); boardRegister mints
	// per-node host tokens. The historical field names remain for wire
	// compatibility.
	boardMCPHandler http.Handler
	boardRegister   func(caps []string, sourceIssueID, runID string) string
	// boardRevoke ends a grant boardRegister minted, as the node that held
	// it returns.
	boardRevoke func(token string)
	// workDir is the directory the engine should treat as ${PROJECT_DIR}
	// and as the repo-lookup seed for worktree: auto. Empty means
	// "default to os.Getwd() at Run() time" — the right thing for the
	// CLI (which runs in the user's cwd) but wrong for the desktop
	// server (whose process cwd is the user's home).
	workDir string
	// runEnv is the project-specific child-process environment snapshot. It is
	// immutable for the service lifetime and never applied to the host process.
	runEnv  []string
	logger  *iterlog.Logger
	broker  *EventBroker
	manager *Manager

	// skipRunLogged dedupes the "skip run" diagnostic emitted when a
	// listed run fails to load: the same stale/corrupt id is reported
	// once per service lifetime instead of on every UI poll.
	skipRunLogged sync.Map

	// sandboxDefault is the global sandbox default injected into every
	// in-process engine this service launches (see WithSandboxDefault).
	// Empty = neutral (no default), the contract tests rely on.
	sandboxDefault string

	// usageCapSource, when non-nil, is the LIVE usage-cap policy source
	// (the DB-backed runtime-settings resolver) consulted by the launch
	// preflight and threaded into every in-process executor's guard —
	// see WithUsageCapSource. Nil keeps the env-only resolution.
	usageCapSource usagecap.PolicySource

	// sbStore persists per-run Session-board specs (the LLM curation
	// layer's output). Nil when no on-disk store dir is available (cloud
	// mode) — curation then stays disabled. The deterministic task-list
	// board (Phase 1) is unaffected; it lives entirely in the studio.
	sbStore sessionboard.Store

	// currentPoolForTenant, when non-nil, is the D12 guard's fresh
	// tenant→pool lookup for the PRE-STAMP cohort: runs launched before
	// the stamp existed carry no stamp, and the current mapping is the
	// only signal left. Wired by the cloud server from the identity store.
	currentPoolForTenant func(ctx context.Context, tenantID string) (string, error)

	// botContexts, when non-nil, materialises the bot's operator-bound
	// context documents into every launch this service drives (ADR-147).
	// Nil on a service that cannot materialise — launches then behave as
	// before the seam existed.
	botContexts *BotContextResolver

	// alertSettings, when non-nil, requests construction of an alert
	// Manager that observes the run event stream (via the file-event
	// tail) and fans stall / budget / failure alerts out to a webhook,
	// the studio browser (broker → WS toast), and optionally a desktop
	// Wails sink. Set via WithAlerts.
	alertSettings *AlertSettings
	alertManager  *alert.Manager
	// alertRegistry carries manager-published alerts to the native merges
	// by registration (R54 slice 3): one epoch per adoption, closed at the
	// last bail's release. nil on wrapper stores and without alerts —
	// those runs keep the legacy-only alert path.
	alertRegistry *alertRegistry
	// alertSeamMu serializes THIS service's registration seam: capture,
	// acquire and adopt must be one step against the other seams (a
	// rotation re-registration racing a resume's launch seam must not
	// install two epochs of one observation). Per service, not package
	// level — a hot-swap pair must not serialize each other.
	alertSeamMu sync.Mutex

	// logRegistry carries the log lanes of this service's producers to its
	// bound log subscribers (R54 slice 4): one retained epoch per producer
	// registration, wakes without payload, and the epoch's one end. nil only
	// on a Service built outside NewService — log lanes then stay off.
	logRegistry *logRegistry
	// logSeamMu serializes THIS service's log registration seam, as
	// alertSeamMu does for alerts, and for the same reason.
	logSeamMu sync.Mutex
	// logAdmissionHook, when set (tests), runs before the bound log
	// admission's store read so a witness can drive the retry against the
	// native store without wrapping it (a wrapper stays legacy, arbitration
	// C). Nil in production.
	logAdmissionHook func(ctx context.Context, runID string) error

	// recoveryDispatch is built once on construction so each Launch /
	// Resume reuses the same dispatcher rather than allocating a new
	// recipes map + closure on the per-run hot path.
	recoveryDispatch runtime.RecoveryDispatch
	// executionContextPolicy is the service default for newly resolved
	// contexts. Legacy is deliberately the default; operators can opt into
	// report or enforce during the rollout.
	executionContextPolicy store.ContextPolicy

	// extraObservers are runtime EventObservers chained alongside
	// the broker fan-out. Used to attach Prometheus / OTLP / custom
	// observers when constructing a server-side service.
	extraObservers []func(store.Event)

	// wireWFCache memoises WireWorkflow projections by (filePath, hash)
	// so /api/runs/{id}/workflow doesn't re-parse + re-compile on every
	// request. Invalidated implicitly when the .bot source changes
	// (hash mismatch). See workflow_export.go.
	wireWFCache wireWorkflowCache

	// runLogs holds a per-run log buffer for the lifetime of each
	// in-process run. Created in spawnRun, removed when the run
	// goroutine exits. The buffer captures the iterion logger output
	// scoped to that run and fans it out to live WS subscribers; see
	// runlog.go and the /api/runs/{id}/log endpoint.
	runLogsMu sync.RWMutex
	runLogs   map[string]*RunLogBuffer
	// runLoggers holds the per-run LOGGER prepareRunLog built beside the
	// buffer: the fork carrying this run's secret matcher (BuildExecutor
	// sets it there, iterion#2822). It is what the finalize helpers a
	// control or lifecycle call reaches for log on — those run outside the
	// run's goroutine and have no other handle to the run's matcher. Same
	// lifecycle and lock as runLogs.
	runLoggers map[string]*iterlog.Logger
	// runEngines holds the live in-process Engine for each active run so
	// the active-duration stamping callback (activeDurationForRun) can
	// read the run's monotonic SharedBudget elapsed. Registered in
	// spawnRun, removed when the run goroutine exits. Same lifecycle as
	// runLogs, so it shares runLogsMu.
	runEngines map[string]*runtime.Engine
	// runSteer holds the send side of each live run's override channel
	// (live steering: bump_loop / raise_budget). Registered/removed
	// together with runEngines under runLogsMu; the engine holds the
	// receive side and drains it at its safe boundary.
	runSteer map[string]chan *runtime.OverrideMsg

	// draining is set by Drain at the start of graceful shutdown.
	// Once true, Launch and Resume early-return runtime.ErrServerDraining
	// so the HTTP layer can map it to 503 Service Unavailable.
	draining atomic.Bool

	// reconcileStop ends the periodic orphan-reconcile goroutine (see
	// startPeriodicReconcile). Closed by Drain and Stop via
	// reconcileStopOnce so double-teardown is safe.
	reconcileStop     chan struct{}
	reconcileStopOnce sync.Once
	// reconcileNoAuthorityOnce says once per process why the orphan scan is
	// skipped on a store without a cross-process lock (reconcileOrphans).
	reconcileNoAuthorityOnce sync.Once
	// reconcileCancel interrupts the scan that goroutine may be running
	// right now; reconcileDone is closed when it has returned. Signalling
	// reconcileStop alone only stops the NEXT tick — the scan already in
	// flight keeps flipping run statuses into a store the caller believes
	// it has finished with. stopPeriodicReconcile cancels, then awaits.
	reconcileCancel context.CancelFunc
	reconcileDone   chan struct{}

	// publisher, when non-nil, intercepts Launch/Resume/Cancel and
	// routes them through the cloud queue. When nil the service runs
	// the engine in-process (local mode). See LaunchPublisher and
	// WithLaunchPublisher.
	publisher LaunchPublisher
	// resumeFiller re-derives a bare ResumeSpec's source/bundle from the
	// persisted run (see WithResumeSourceFiller). Nil = no-op.
	resumeFiller ResumeSourceFiller
	// resumePolicyFiller applies host-derived, monotonic session policy to
	// EVERY resume surface (HTTP, WS, assistant watch, retry sweeper). Unlike
	// resumeFiller it always runs, including when a caller supplied source.
	resumePolicyFiller ResumePolicyFiller

	// localSecrets + localSealer are the local (non-cloud) sealed secret
	// store and its AES-GCM sealer. When set (local studio / desktop),
	// in-process launches resolve the workflow's declared secrets from the
	// store into ctx via BuildExecutor. Nil in cloud mode (credentials are
	// injected by the runner from a sealed per-run bundle). Set via
	// WithLocalSecrets.
	localSecrets secrets.GenericSecretStore
	localSealer  secrets.Sealer

	// forgeToken resolves the forge credential for a repo-targeted run's
	// server-side merge (clone + push). Installed by the server via
	// WithForgeTokenResolver; nil on local studios, where merges happen
	// in the user's own checkout.
	forgeToken ForgeTokenResolver

	// forkKeyPinCheck reports whether a key pin's row still exists, so a fork
	// drops a pin the credential sweep would have cleared (Fork). Installed by
	// the server via WithForkKeyPinCheck; nil keeps every pin the parent froze.
	forkKeyPinCheck ForkKeyPinCheck

	// completionNotifier POSTs a run-completion webhook when an
	// in-process run carrying a callback URL reaches a terminal state.
	// Default-constructed in NewService; never nil for in-process runs.
	completionNotifier *notify.Notifier

	// eventPublisher, when set, receives a trigger.Event on every run
	// terminal state (run.finished / run.failed / run.cancelled) — the
	// "runned by iterion" run-completion source feeding the trigger spine.
	// nil disables emission (the default). Wired post-construction via
	// SetEventPublisher by the server so it shares the trigger
	// coordinator's event bus.
	eventPublisher trigger.Publisher

	// injectedStore captures the WithStore option so NewService can
	// honour a caller-supplied store. nil → fall back to the
	// filesystem auto-discovery path (local mode).
	injectedStore store.RunStore

	// streamSrc, when non-nil, replaces the in-process EventBroker /
	// RunLogBuffer machinery for live + historical delivery. Cloud mode
	// injects a runstream.MongoSource via WithStreamSource so the WS
	// handler streams from change streams instead of relying on the
	// local broker (which only sees this process's writes). ADR-053.
	streamSrc runstream.Source
	// observedEvents owns only explicit observed feeds, never the legacy Source.
	observedEvents *observedEventBridges
	// liveEvents owns the retained per-client event subscriptions
	// StreamSource serves on the native filesystem store; nil on any other
	// store or with an injected streamSrc.
	liveEvents *liveEventStreams

	// fileSrcs tracks on-demand events.jsonl tailers started by
	// ensureEventSource for runs not produced in this process (e.g.
	// dispatcher-spawned in-process runs, whose runtime observer feeds
	// the dispatcher heartbeat — not this broker). Refcounted across WS
	// subscribers; the tailer stops when the last subscriber releases.
	fileSrcMu sync.Mutex
	fileSrcs  map[string]*fileSrcHandle
	// eventTailers owns every events tailer startEventSource spawns (the
	// fileSrcs ones and the detached producers' ones): Stop and Drain join
	// them, so none emits or persists an alert's run_health twin after.
	eventTailers eventTailerSet
	// logSrcs is the run.log twin of fileSrcs: on-demand run.log tailers
	// started by ensureLogSource for active runs not produced in this process,
	// so the WS log stream is live instead of a one-shot replay. Guarded by
	// fileSrcMu (same low-contention lock). Refcounted; the tailer + buffer are
	// torn down when the last WS subscriber releases.
	logSrcs map[string]*fileSrcHandle
	// logReleaseGap, when set (tests), runs between a log tailer's last
	// release unlocking fileSrcMu and dropping its buffer.
	logReleaseGap func(runID string)

	// maxCostPerDayUSD configures the per-(store, UTC-day) LLM spend cap
	// enforced across every run this service launches. 0 disables it.
	// Set via the ITERION_MAX_COST_PER_DAY_USD env default.
	maxCostPerDayUSD float64
	// dailyCap is the shared spend-cap guard built from maxCostPerDayUSD
	// + the wired SpendStore. nil when the cap is disabled (no limit, or
	// a store that can't persist a ledger — e.g. cloud Mongo).
	dailyCap *runtime.DailyCapGuard

	// maxConcurrentPipelines caps how many ROOT pipelines run at once on
	// this machine (the cross-run limit `max_parallel_branches` never
	// provided). 0 disables the cap. Set via WithMaxConcurrentPipelines
	// (CLI flag) or the ITERION_MAX_CONCURRENT_PIPELINES env.
	maxConcurrentPipelines int
	// recoveryPassive leaves explicit HTTP-driven launch/resume controls
	// available while suppressing every boot-time or periodic store mutation.
	// It is used by the local recovery console and by workspace rehearsals.
	recoveryPassive bool
	// pipelineQueue is the local admission gate + FIFO built from
	// maxConcurrentPipelines. nil = unlimited (in-process launches start
	// eagerly, exactly as before). Only the in-process (non-publisher,
	// non-detached) local path honours it.
	pipelineQueue *pipelineQueue
	// pipelineStop ends the pipeline scheduler goroutine (see
	// startPipelineScheduler). Closed by Drain/Stop via pipelineStopOnce.
	pipelineStop     chan struct{}
	pipelineStopOnce sync.Once
	// pipelineReservedInvalidate drops the reservation provider's cache; see
	// SetPipelineReservedProvider. Nil unless a board is wired.
	pipelineReservedMu         sync.RWMutex
	pipelineReservedInvalidate func()
}

// WatcherProgressStore exposes the service's run store to the optional
// supervisor cursor. The coordinator uses a capability assertion, so this
// does not widen the Observer/Injector contracts used by other callers.
func (s *Service) WatcherProgressStore() store.RunStore {
	if s == nil {
		return nil
	}
	return s.store
}

// ServiceOption configures a Service at construction time.
type ServiceOption func(*Service)

// WithWorkDir sets the working directory the engine should use for
// `${PROJECT_DIR}` expansion and as the seed for the worktree git-repo
// lookup. Without this, the engine falls back to os.Getwd() at Run()
// time, which in the desktop server case is whatever cwd the desktop
// process was launched from (typically the user's home dir, not the
// project root). Set this to the same directory the host server's
// WorkDir was configured with.
func WithWorkDir(dir string) ServiceOption {
	return func(s *Service) {
		s.workDir = dir
	}
}

// WithRepositoryWrites installs the host's hold on a repository the
// service's merge methods write: the squash merge, a resolution's staging
// (by hand and by the agent), the commit that finalizes a resolved conflict
// and the abort each write repoRoot's index and working tree under the hold
// hold returns, so the host's other writers of that checkout wait for them
// instead of failing on git's index.lock or reading a half-merged tree. A
// model call or a push runs outside it. The engine's own merges — the
// review gate's, a run end's auto-merge — do not take it.
func WithRepositoryWrites(hold func(ctx context.Context, repoRoot string) (release func(), err error)) ServiceOption {
	return func(s *Service) {
		s.repositoryWrites = hold
	}
}

// underRepository runs write, a write of repoRoot's index and working tree,
// under the host's hold (WithRepositoryWrites).
func (s *Service) underRepository(ctx context.Context, repoRoot string, write func() error) error {
	if s.repositoryWrites == nil {
		return write()
	}
	release, err := s.repositoryWrites(ctx, repoRoot)
	if err != nil {
		return err
	}
	defer release()
	return write()
}

// WithRunEnv installs the environment snapshot used by every executor this
// project service creates.
func WithRunEnv(env []string) ServiceOption {
	return func(svc *Service) {
		svc.runEnv = append([]string(nil), env...)
	}
}

// WithExecutionContextPolicy selects the policy stamped on contexts that do
// not provide an explicit policy. It is intentionally opt-in so upgrading a
// server does not reject legacy launch callers unexpectedly.
func WithExecutionContextPolicy(policy store.ContextPolicy) ServiceOption {
	return func(s *Service) {
		switch policy {
		case store.ContextPolicyLegacy, store.ContextPolicyReport, store.ContextPolicyEnforce:
			s.executionContextPolicy = policy
		}
	}
}

// WithLogger sets the logger used for service-level diagnostics.
func WithLogger(l *iterlog.Logger) ServiceOption {
	return func(s *Service) {
		if l != nil {
			s.logger = l
		}
	}
}

// WithSandboxDefault sets the global sandbox default injected into
// every in-process engine this service launches (the studio/dispatch
// counterpart of `iterion run`'s ITERION_SANDBOX_DEFAULT resolution —
// product daemons pass runtime.ResolveGlobalSandboxDefault()). Empty
// keeps the service neutral: workflows without a sandbox: block run
// unsandboxed, the pre-sandbox-by-default behaviour.
func WithSandboxDefault(mode string) ServiceOption {
	return func(s *Service) {
		s.sandboxDefault = mode
	}
}

// WithUsageCapSource wires a LIVE usage-cap policy source (the DB-backed
// runtime-settings resolver, pkg/usagecap.Resolver) into the service: the
// launch-time preflight and every in-process executor's guard then read
// the effective (db-or-env) policy per evaluation instead of the env
// value frozen at process start. Nil keeps env-only resolution.
func WithUsageCapSource(src usagecap.PolicySource) ServiceOption {
	return func(s *Service) { s.usageCapSource = src }
}

// AlertSettings configures the run-health alert Manager the service
// builds when WithAlerts is supplied. The webhook + desktop sinks are
// optional; browser delivery (broker → WS toast) is always wired so
// studio sessions get alerts regardless of these fields.
type AlertSettings struct {
	// WebhookURL targets a generic incoming webhook (Slack/Discord
	// shape). Empty disables webhook delivery. Treated as a secret.
	WebhookURL string
	// StallTimeout is the no-activity window for stall alerts. Zero or
	// negative disables stall detection; the caller resolves the default.
	StallTimeout time.Duration
	// BaseURL is the origin used to build /runs/<id> deep links.
	BaseURL string
	// DesktopSink, when non-nil, is added as an extra sink — the desktop
	// app injects a Wails EventsEmit sink here for in-window
	// notifications. Nil in headless server / browser-only mode.
	DesktopSink alert.Sink
}

// WithAlerts enables run-health alerting. The service constructs an
// alert.Manager, attaches a browser-delivery sink (publishing an
// in-process `alert` event to the broker), optional webhook + desktop
// sinks, wires it into the file-event tail, and starts its poll loop.
func WithAlerts(set AlertSettings) ServiceOption {
	return func(s *Service) {
		cp := set
		s.alertSettings = &cp
	}
}

// AlertManager returns the service's alert Manager, or nil when alerts
// are disabled. Exposed for tests + shutdown.
func (s *Service) AlertManager() *alert.Manager { return s.alertManager }

// WithLaunchPublisher wires the cloud-mode publisher; when nil the
// service stays in local-mode (in-process engine).
func WithLaunchPublisher(p LaunchPublisher) ServiceOption {
	return func(s *Service) { s.publisher = p }
}

// ResumeSourceFiller re-derives a resume's Source/BundleDir/BotBundle from
// the persisted run when the caller supplied none. Resume invokes it for
// every bare ResumeSpec, so surfaces that answer a run without carrying
// source (answer-human HTTP/WS, the ADR-081 async auto-resume) resolve the
// same stored-bot tiers as an explicit resume — never the pod's baked twin.
// The returned cleanup (may be nil) releases any materialized bundle dir
// once the resume has been handed off.
type ResumeSourceFiller func(ctx context.Context, run *store.Run, spec *ResumeSpec) (func(), error)

// WithResumeSourceFiller wires the server-side resume-source resolution
// into every Resume call that arrives without an explicit source.
func WithResumeSourceFiller(fn ResumeSourceFiller) ServiceOption {
	return func(s *Service) { s.resumeFiller = fn }
}

// ResumePolicyFiller derives host-owned continuation policy from the durable
// run/checkpoint. It runs while Resume still has the authoritative run record
// and before the workflow/executor is rebuilt.
type ResumePolicyFiller func(ctx context.Context, run *store.Run, spec *ResumeSpec) error

func WithResumePolicyFiller(fn ResumePolicyFiller) ServiceOption {
	return func(s *Service) { s.resumePolicyFiller = fn }
}

// ForkKeyPinCheck reports whether the API key row keyID still exists in the
// tenant's key store: false with a nil error only when the row is gone. An
// error is a store that could not answer.
type ForkKeyPinCheck func(ctx context.Context, tenantID, keyID string) (exists bool, err error)

// WithForkKeyPinCheck wires the key-row lookup a fork reads to drop a key pin
// whose key no longer exists (Fork). See ForkKeyPinCheck.
func WithForkKeyPinCheck(fn ForkKeyPinCheck) ServiceOption {
	return func(s *Service) { s.forkKeyPinCheck = fn }
}

// WithForgeTokenResolver wires the forge-credential lookup used to merge
// repo-targeted runs server-side. See ForgeTokenResolver.
func WithForgeTokenResolver(fn ForgeTokenResolver) ServiceOption {
	return func(s *Service) { s.forgeToken = fn }
}

// WithMaxConcurrentPipelines caps how many ROOT pipelines run at once on
// this machine. Over-limit launches wait in a FIFO (surfaced on the
// pipeline board's TODO lane) and start when a slot frees. 0 (or
// negative) disables the cap — every launch starts eagerly, as before.
// The CLI wires it from --max-concurrent-pipelines; a non-positive value
// leaves the ITERION_MAX_CONCURRENT_PIPELINES env default to apply.
func WithMaxConcurrentPipelines(n int) ServiceOption {
	return func(s *Service) {
		if n > 0 {
			s.maxConcurrentPipelines = n
		}
	}
}

// WithRecoveryPassive disables boot reconciliation, sandbox reaping, alerts,
// and pipeline scheduling. Explicit Service operations remain available.
func WithRecoveryPassive() ServiceOption {
	return func(s *Service) { s.recoveryPassive = true }
}

// WithLocalSecrets wires the local (non-cloud) sealed secret store + its
// AES-GCM sealer so in-process launches resolve the workflow's declared
// secrets into ctx (BuildExecutor). No-op in cloud mode. Set by the local
// studio/desktop server wiring from server.Config.GenericSecrets + Sealer.
func WithLocalSecrets(store secrets.GenericSecretStore, sealer secrets.Sealer) ServiceOption {
	return func(svc *Service) {
		svc.localSecrets = store
		svc.localSealer = sealer
	}
}

// WithStore replaces the default filesystem store with a caller-
// supplied implementation. When set, NewService skips the store
// auto-discovery and uses the supplied store directly. Used by
// cloud-mode entry points to inject the Mongo+S3 store. Plan §F
// (T-19, T-30).
func WithStore(s store.RunStore) ServiceOption {
	return func(svc *Service) { svc.injectedStore = s }
}

// WithBoardMCP wires the dedicated host MCP HTTP transport for sandboxed
// board/runs-capability nodes (C082). handler must serve ONLY the token-gated
// MCP routes — never the full server mux. register mints a per-node token
// against the server's historical BoardMCPTokenRegistry name, and revoke ends
// it when the node that held it returns.
//
// The two travel TOGETHER, in one option, because a deployment that wired the
// minter and not the reaper is the state this had: the registry's contract is
// "Register at the start and Revoke at the end", and a token nobody revokes
// stays live for the whole TTL — which since #2758 is a day of being able to
// spend the tenant's credentials through the facade.
func WithBoardMCP(handler http.Handler, register func(caps []string, sourceIssueID, runID string) string, revoke func(token string)) ServiceOption {
	return func(svc *Service) {
		svc.boardMCPHandler = handler
		svc.boardRegister = register
		svc.boardRevoke = revoke
	}
}

// WithStreamSource installs an alternative streaming source (typically
// runstream.MongoSource in cloud mode) so the WS handler streams from
// change streams instead of the in-process EventBroker / RunLogBuffer
// machinery, which only sees this process's writes. See ADR-053.
func WithStreamSource(src runstream.Source) ServiceOption {
	return func(svc *Service) { svc.streamSrc = src }
}

// workspaceTrackingEnabled reports whether runs should version their
// workspace. ITERION_WORKSPACE_TRACK=off|0|false disables it globally.
//
// Default ON: without it a rewind cannot undo what a node actually
// produced for the majority of bots, which is most of the point. The
// escape hatch exists because the cost scales with the workspace, not
// with the run.
func workspaceTrackingEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ITERION_WORKSPACE_TRACK"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// WorkspaceTrackerFor builds the workspace tracker for a store dir, or
// nil when versioning is disabled. Exported so the CLI's own engine
// assembly (`iterion run` / `iterion resume`, which do not go through
// Service) enables the same thing on the same terms — without it, a run
// launched from the terminal captures nothing and a later rewind reports
// "no snapshots" for a run created seconds earlier.
func WorkspaceTrackerFor(storeDir string) workspacetrack.Tracker {
	if storeDir == "" || !workspaceTrackingEnabled() {
		return nil
	}
	return workspacetrack.NewNative(storeDir)
}

// WithoutWorkspaceTracking disables workspace versioning for this
// service, whatever the environment says.
func WithoutWorkspaceTracking() ServiceOption {
	return func(s *Service) { s.workspaceTrackDisabled = true }
}

// NewService constructs a Service rooted at storeDir. When the
// caller wires WithStore, storeDir may be "" — the service uses the
// injected store directly without resolving a filesystem path.
func NewService(storeDir string, opts ...ServiceOption) (*Service, error) {
	logger := iterlog.NewFromEnv(os.Stderr)

	s := &Service{
		storeDir:               storeDir,
		logger:                 logger,
		broker:                 NewEventBroker(),
		manager:                NewManager(),
		recoveryDispatch:       recovery.Dispatch(recovery.DefaultRecipes()),
		executionContextPolicy: ExecutionContextPolicyFromEnv(),
		runLogs:                make(map[string]*RunLogBuffer),
		runLoggers:             make(map[string]*iterlog.Logger),
		runEngines:             make(map[string]*runtime.Engine),
		runSteer:               make(map[string]chan *runtime.OverrideMsg),
	}
	for _, opt := range opts {
		opt(s)
	}

	switch {
	case s.injectedStore != nil:
		s.store = s.injectedStore
	case storeDir != "":
		st, err := store.New(storeDir, store.WithLogger(s.logger))
		if err != nil {
			return nil, fmt.Errorf("runview: open store: %w", err)
		}
		s.store = st
	default:
		// Fall back to the prior implicit ".iterion" behaviour so
		// pre-existing local callers keep working.
		st, err := store.New(".iterion", store.WithLogger(s.logger))
		if err != nil {
			return nil, fmt.Errorf("runview: open store: %w", err)
		}
		s.store = st
		s.storeDir = ".iterion"
	}

	// Wire log-position stamping when the store is a local
	// FilesystemRunStore. The closure reads the current byte total
	// from the per-run RunLogBuffer (created lazily by
	// prepareRunLog); a missing entry returns 0, which the studio
	// interprets as "no offset info — show live tail". Cloud
	// (Mongo) stores skip this wiring — they have no on-host log
	// buffer to attach.
	if fs, ok := s.store.(*store.FilesystemRunStore); ok {
		fs.SetLogPositionFn(s.logPositionForRun)
		// Same seam: stamp Event.ActiveMs from the run's monotonic
		// SharedBudget so the studio active timer excludes OS-suspend.
		fs.SetActiveDurationFn(s.activeDurationForRun)
	}

	// Workspace versioning needs the same on-disk store dir. It is what
	// lets a rewind restore files for a run with NO isolated worktree —
	// the default shape, where git cannot serve because the workspace is
	// the operator's live checkout.
	// Off switch: this walks and hashes the workspace at every node
	// boundary of every non-worktree run, so an operator whose workspace is
	// large (or who simply does not use rewind) needs a way out that is not
	// "declare worktree: auto".
	if s.storeDir != "" && s.workspaceTracker == nil && !s.workspaceTrackDisabled && workspaceTrackingEnabled() {
		s.workspaceTracker = workspacetrack.NewNative(s.storeDir)
	}

	// Session-board curation needs an on-disk dir to persist specs
	// (runs/<id>/sessionboard.json). Skipped in cloud mode (no storeDir).
	if s.storeDir != "" {
		if sb, err := sessionboard.NewFileStore(s.storeDir); err == nil {
			s.sbStore = sb
		} else {
			s.logger.Warn("runview: session board store unavailable: %v", err)
		}
	}

	// Build the daily spend-cap guard from the ITERION_MAX_COST_PER_DAY_USD
	// env default. NewDailyCapGuard returns nil (cap disabled) when the
	// limit is non-positive or the store can't persist a ledger (cloud
	// Mongo stores).
	if s.maxCostPerDayUSD <= 0 {
		s.maxCostPerDayUSD = envDailyCostCap()
	}
	s.dailyCap = runtime.NewDailyCapGuard(
		store.AsSpendStore(s.store),
		clock.Default,
		runtime.DailyCapConfig{MaxCostPerDayUSD: s.maxCostPerDayUSD},
	)

	// Build the local pipeline-concurrency gate from the
	// ITERION_MAX_CONCURRENT_PIPELINES env default when no explicit cap was
	// wired. nil (unlimited) when the resolved value is non-positive. Only
	// in-process (local) mode has a gate: the cloud publisher path bypasses
	// Launch's in-process branch entirely, so a queue there would be inert.
	if s.maxConcurrentPipelines <= 0 {
		s.maxConcurrentPipelines = envMaxConcurrentPipelines()
	}
	if s.publisher == nil && !s.recoveryPassive {
		s.pipelineQueue = newPipelineQueue(s.maxConcurrentPipelines)
	}

	// The log registry precedes the recovery pass for the same reason the
	// alert registry does: a boot-time reattach of a detached runner
	// registers its log lane during reconcileOrphans.
	s.logRegistry = newLogRegistry()

	if s.alertSettings != nil {
		s.alertManager = s.buildAlertManager(*s.alertSettings)
		// The registry precedes the recovery pass: a boot-time reattach of
		// a detached runner registers its alert origin during
		// reconcileOrphans, so both halves of the registration must exist
		// by then.
		s.alertRegistry = newAlertRegistry()
		if !s.recoveryPassive {
			s.alertManager.Start(context.Background())
		}
	}

	if s.completionNotifier == nil {
		// Run-completion webhooks are off-by-default in behaviour (no-op
		// unless a launched run carries a callback URL) but the notifier
		// itself is always present so spawnRun can fire unconditionally.
		// The env-configured construction every settling lane shares — see
		// notify.NewFromEnv.
		s.completionNotifier = notify.NewFromEnv(s.logger, 0)
	}

	if !s.recoveryPassive {
		s.reconcileOrphans(context.Background())
		s.reconcileSandboxContainers()
		s.reconcileSandboxK8sResources(context.Background())
		s.startPeriodicReconcile()
		// Recover any pipelines left waiting in the queue by a previous
		// process lifetime (persisted as queued docs), then start the
		// scheduler that admits them as slots free. No-op when the cap is
		// disabled (pipelineQueue == nil).
		s.rebuildPipelineQueue()
		s.startPipelineScheduler()
	}
	s.initObservedEventFeeds()
	s.initLiveEventStreams()
	return s, nil
}

// buildAlertManager wires the alert Manager's sinks (webhook, optional
// desktop, tracker), the origin-bound lookups, the persisted twin, and the
// legacy broker carrier. The manager itself is fed events by the file-event
// tail (see runstream.TailEventsFile).
func (s *Service) buildAlertManager(set AlertSettings) *alert.Manager {
	var sinks []alert.Sink
	if wh := alert.NewWebhookSink(set.WebhookURL, s.logger); wh != nil {
		sinks = append(sinks, wh)
	}
	if set.DesktopSink != nil {
		sinks = append(sinks, set.DesktopSink)
	}
	// Error tracking, when an operator configured a DSN: a failed or
	// stalled run reaches the same incident stream as a panic. nil (and
	// therefore absent) whenever tracking is off.
	if tk := alert.NewTrackerSink(); tk != nil {
		sinks = append(sinks, tk)
	}

	// Alert callbacks run outside request contexts. Bootstrap the identity
	// from the exact run already observed by this internal manager, then
	// restore its tenant for descendant reads and the persisted health event.
	loadAlertRun := func(ctx context.Context, id string) (*store.Run, context.Context, error) {
		if s.store == nil {
			return nil, ctx, fmt.Errorf("alert store unavailable")
		}
		systemCtx := store.WithoutTenantFilter(ctx)
		r, err := s.store.LoadRun(systemCtx, id)
		if err != nil {
			return nil, ctx, fmt.Errorf("load alert run %s: %w", id, err)
		}
		if r == nil {
			return nil, ctx, fmt.Errorf("alert run %s is missing", id)
		}
		if r.TenantID == "" {
			ctx = systemCtx // local/legacy runs have no tenant identity
		}
		return r, store.WithIdentity(ctx, r.TenantID, r.OwnerID), nil
	}
	runLookup := func(id string, obs store.RunObservation, registered bool) (string, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if registered {
			// A registered run resolves under its captured observation: the
			// name is the birth's, never whatever run holds the ID now.
			bound, err := alertObservationContext(ctx, obs)
			if err != nil {
				return "", false
			}
			r, err := s.store.LoadRun(bound, id)
			if err != nil || r == nil {
				// A successor refused the bound read: no name decorates the
				// alert, and the by-ID fallback stays out of reach (R3).
				return "", false
			}
			if r.Name != "" {
				return r.Name, true
			}
			return r.WorkflowName, true
		}
		r, _, err := loadAlertRun(ctx, id)
		if err != nil || r == nil {
			return "", false
		}
		if r.Name != "" {
			return r.Name, true
		}
		return r.WorkflowName, true
	}

	opts := []alert.Option{
		alert.WithSinks(sinks...),
		alert.WithRunLookup(runLookup),
		// The wait probe splits the root from its descendants (F11): the
		// root read validates under the captured binding (a successor is
		// refused), then the traversal runs on a tenant-stamped UNBOUND
		// context — the root's run binding must not refuse each child's
		// load, or a genuinely paused descendant reads as absent and the
		// watchdog false-stalls.
		alert.WithHumanWaitLookup(func(ctx context.Context, id string, obs store.RunObservation, registered bool, now time.Time) bool {
			if registered {
				bound, err := alertObservationContext(ctx, obs)
				if err != nil {
					return false
				}
				// The root is validated under the captured binding and the
				// VALIDATED row is pinned into the traversal (M4): a
				// replacement between the two reads must not decide this
				// stall on the successor's data. Descendants traverse on a
				// tenant-stamped unbound context — the root's run binding
				// must not refuse each child's load, or a genuinely paused
				// descendant reads as absent and the watchdog false-stalls.
				root, err := s.store.LoadRun(bound, id)
				if err != nil || root == nil {
					return false
				}
				unbound := store.WithoutRunDataBinding(ctx)
				if tenant := obs.TenantID(); tenant != "" {
					unbound = store.WithIdentity(unbound, tenant, "")
				} else {
					unbound = store.WithoutTenantFilter(unbound)
				}
				return store.HasBlockingHumanWaitWithRoot(unbound, s.store, root, id, now)
			}
			_, ctx, err := loadAlertRun(ctx, id)
			if err != nil {
				return false
			}
			return store.HasBlockingHumanWait(ctx, s.store, id, now)
		}),
		alert.WithBaseURL(set.BaseURL),
		alert.WithStallTimeout(set.StallTimeout),
		alert.WithLogger(s.logger),
	}
	// The legacy broker carrier (fact 13): the manager publishes every
	// fired alert inline along its captured route — stamped when the run
	// was registered, unstamped (today's shape) otherwise. Unbound and
	// wrapper consumers keep this carrier; merges holding the registry
	// lane dedup it per-merge.
	if s.broker != nil {
		opts = append(opts, alert.WithLegacyAlertPublish(func(evt store.Event) {
			s.broker.Publish(evt)
		}))
	}
	// Persisted twin: append every alert as a durable run_health event
	// so the stall episode survives a WS reconnect and shows in the
	// timeline. Loop-free by construction — Observe ignores
	// EventRunHealth — and best-effort: an append failure is logged,
	// never blocks alerting.
	//
	// The twin lands under the registration captured at the alert's birth
	// (F10): the capability check runs BEFORE any write (F17), and once an
	// observed append was ATTEMPTED the by-ID append is out of reach — a
	// refusal after a partial write must never replay a second row.
	if s.store != nil {
		opts = append(opts, alert.WithStoreSink(func(a alert.Alert, obs store.RunObservation, registered bool) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			evt := store.Event{
				Type:      store.EventRunHealth,
				RunID:     a.RunID,
				NodeID:    a.NodeID,
				Timestamp: a.Timestamp,
				Data:      a.AsEventData(),
			}
			if !registered {
				// A run nobody registered keeps today's by-ID append.
				_, ctx, err := loadAlertRun(ctx, a.RunID)
				if err != nil {
					if s.logger != nil {
						s.logger.Warn("alert: recover run identity for %s: %v", a.RunID, err)
					}
					return
				}
				if _, err := s.store.AppendEvent(ctx, a.RunID, evt); err != nil && s.logger != nil {
					s.logger.Warn("alert: persist run_health for %s: %v", a.RunID, err)
				}
				return
			}
			if err := store.RequireEventObservationProducer(s.store); err != nil {
				// A store without the observed-producer capability keeps
				// today's by-ID append — detected before any write (F17).
				_, ctx, err := loadAlertRun(ctx, a.RunID)
				if err != nil {
					if s.logger != nil {
						s.logger.Warn("alert: recover run identity for %s: %v", a.RunID, err)
					}
					return
				}
				if _, err := s.store.AppendEvent(ctx, a.RunID, evt); err != nil && s.logger != nil {
					s.logger.Warn("alert: persist run_health for %s: %v", a.RunID, err)
				}
				return
			}
			bound, err := alertObservationContext(ctx, obs)
			if err != nil {
				if s.logger != nil {
					s.logger.Warn("alert: bind run_health for %s to its registration: %v", a.RunID, err)
				}
				return
			}
			if _, err := store.AppendObservedEvent(bound, s.store, a.RunID, evt); err != nil && s.logger != nil {
				// Any error AFTER the attempt — identity changed, capability,
				// store failure — logs and stops: the append may have landed,
				// so a by-ID replay could double-persist the row.
				s.logger.Warn("alert: persist run_health for %s under its registration: %v", a.RunID, err)
			}
		}))
	}
	return alert.NewManager(opts...)
}

// alertObservationContext restores a captured registration's identity for
// store reads and writes under the alert manager's callbacks: the tenant
// (or an explicit no-filter for local runs), then the observation's header
// as the read/write binding — a successor is refused, not adopted (F10).
func alertObservationContext(ctx context.Context, obs store.RunObservation) (context.Context, error) {
	if tenant := obs.TenantID(); tenant != "" {
		ctx = store.WithIdentity(ctx, tenant, "")
	} else {
		ctx = store.WithoutTenantFilter(ctx)
	}
	return store.BindRunObservation(ctx, obs)
}

// Broker exposes the event broker for transports that need to
// subscribe directly (the WS handler).
func (s *Service) Broker() *EventBroker { return s.broker }

// DailyCap returns the service's shared spend-cap guard, or nil when the
// daily cap is disabled. The HTTP layer uses it to read status and apply
// per-day overrides.
func (s *Service) DailyCap() *runtime.DailyCapGuard { return s.dailyCap }

// SetEventPublisher wires the run-completion event source: every terminal run
// emits a trigger.Event onto p. Called once by the server after the trigger
// coordinator is up so runs publish onto the same bus the evaluator consumes.
// Passing nil disables emission. Safe to call before Serve; not safe to call
// concurrently with active runs (set it once at wiring time).
func (s *Service) SetEventPublisher(p trigger.Publisher) { s.eventPublisher = p }

// envDailyCostCap parses ITERION_MAX_COST_PER_DAY_USD as a float dollar
// amount, returning 0 (disabled) when unset or unparseable.
func envDailyCostCap() float64 {
	v := os.Getenv("ITERION_MAX_COST_PER_DAY_USD")
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return 0
	}
	return f
}

// envMaxConcurrentPipelines parses ITERION_MAX_CONCURRENT_PIPELINES as a
// positive integer cap on concurrent root pipelines, returning 0
// (disabled) when unset or unparseable.
func envMaxConcurrentPipelines() int {
	v := os.Getenv("ITERION_MAX_CONCURRENT_PIPELINES")
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// PipelineConcurrency returns the current state of the local pipeline
// concurrency gate (limit, active, waiting) for server_info. A disabled
// cap reports Enabled=false.
func (s *Service) PipelineConcurrency() PipelineConcurrencyStatus {
	if s == nil {
		return PipelineConcurrencyStatus{}
	}
	return s.pipelineQueue.status()
}

// SetPipelineReservedProvider wires the board-derived source of RESERVED
// concurrency slots — tickets whose pipeline died mid-flight and now sit in
// the board's needs-attention lane. Those runs consume nothing (no
// goroutine, no budget) but their slot is held so the operator's fix
// restarts into it instead of queueing behind whatever grabbed it.
//
// runview owns the cap but knows nothing about boards, so the predicate is
// injected by the server. Nil (the default, and every non-studio embedding)
// means no reservations and therefore no behaviour change at all.
//
// invalidate, when non-nil, drops whatever cache the provider keeps. The
// run teardown calls it just before releasing a slot: the release wakes the
// FIFO drain immediately, and a drain reading a set computed before the
// failure would hand out the slot that failure just reserved.
//
// Safe to call after construction and more than once — a studio project
// switch rebuilds the Service and re-points it at the new board.
func (s *Service) SetPipelineReservedProvider(reserved func() map[string]struct{}, invalidate func()) {
	if s == nil {
		return
	}
	s.pipelineReservedMu.Lock()
	s.pipelineReservedInvalidate = invalidate
	s.pipelineReservedMu.Unlock()
	s.pipelineQueue.setReservedProvider(reserved)
}

// invalidatePipelineReserved drops the reservation provider's cache, if it
// keeps one. Nil-safe in every direction so the launch teardown can call it
// unconditionally.
func (s *Service) invalidatePipelineReserved() {
	if s == nil {
		return
	}
	s.pipelineReservedMu.RLock()
	fn := s.pipelineReservedInvalidate
	s.pipelineReservedMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// inboxBinder returns the runtime's operator-chatbox plumbing
// scoped to this service's store + broker. Built once per Build-
// Executor call so the binder closures see a consistent store
// handle even when a service is hot-swapped (project switch).
func (s *Service) inboxBinder() model.InboxBinder {
	if s == nil || s.store == nil {
		return nil
	}
	binder := &model.StoreInboxBinder{Store: s.store}
	if s.broker != nil {
		binder.Publish = s.broker.Publish
	}
	return binder
}

// asyncAskBinder returns the async-question plumbing (ADR-081) scoped
// to this service's store + broker, the sibling of inboxBinder.
func (s *Service) asyncAskBinder() model.AsyncAskBinder {
	if s == nil || s.store == nil {
		return nil
	}
	binder := &model.StoreAsyncAskBinder{Store: s.store}
	if s.broker != nil {
		binder.Publish = s.broker.Publish
	}
	return binder
}

// StoreDir returns the on-disk store directory. Exposed so HTTP
// handlers can fall back to persisted run.log when the in-memory
// buffer is gone.
func (s *Service) StoreDir() string { return s.storeDir }

// WorkspaceTracker returns the service's workspace versioning tracker,
// or nil when versioning is disabled. Used by the review-scope panel to
// build gate-to-gate ranges for in-place runs.
func (s *Service) WorkspaceTracker() workspacetrack.Tracker {
	if s == nil {
		return nil
	}
	return s.workspaceTracker
}

// StoreRoot returns the filesystem root the underlying RunStore
// operates on, or empty when the store has no filesystem (cloud
// stores). Used by the upload handlers to materialise a staging
// directory.
func (s *Service) StoreRoot() string {
	if s == nil || s.store == nil {
		return ""
	}
	return s.store.Root()
}

// RunStore exposes the underlying store handle for callers that need
// to drive read-only iteration patterns (ScanEvents over many runs,
// for instance the /runs/stats aggregator). Mutators are intentionally
// gated behind Service methods so the broker / manager bookkeeping
// stays coherent — call those instead of reaching into the store for
// writes.
func (s *Service) RunStore() store.RunStore {
	if s == nil {
		return nil
	}
	return s.store
}

// validatePathComponent delegates to store.SanitizePathComponent so
// the validation rules stay in lock-step with the storage layer.
func validatePathComponent(name, component string) error {
	return store.SanitizePathComponent(name, component)
}
