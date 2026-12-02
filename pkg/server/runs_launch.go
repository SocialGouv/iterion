package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/botregistry"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/workflowfile"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	"github.com/SocialGouv/iterion/pkg/routing"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/server/cloudpublisher"
	"github.com/SocialGouv/iterion/pkg/store"
)

// tracerName is the OTel instrumentation name for server spans. Both
// the launch and resume handlers create root spans here so the runner
// pod can hang per-node spans off of them via NATS trace propagation.
const tracerName = "github.com/SocialGouv/iterion/pkg/server"

// workflowSourceChangedErrorCode is the stable wire code consumed by the
// studio's force-resume affordance. Keep human prose in "error" for display,
// but never require clients to parse it.
const workflowSourceChangedErrorCode = "workflow_source_changed"

// repoLaunchSecretName is the workflow secret a launch on a repository —
// repo-targeted from the API or the studio, or a repo-bound schedule's tick —
// pins to the forge token forge.Orchestrator.ManagedSecretFor returns.
const repoLaunchSecretName = "forge_token"

const (
	artifactContractIncompatibleErrorCode = "artifact_contract_incompatible"
	artifactContractUnavailableErrorCode  = "artifact_contract_unavailable"
)

// runNotResumableErrorCode tells the studio that the resume was refused
// because the run's status changed under it — practically always because
// something else resumed the same parked gate first. A parked chat gate has
// two legitimate resumers (the operator, and the assistant-watch coordinator
// delivering an event), so the caller re-routes to queue-message instead of
// showing the operator a failure they did nothing to cause.
const runNotResumableErrorCode = "run_not_resumable"

// scratchNotPortableErrorCode tells a client that the run's scratch does not
// travel: the resume needs accept_scratch_loss — force never gives it — and,
// when also_needs_force is set, force too for a change it names.
const scratchNotPortableErrorCode = "scratch_not_portable"

// credentialAtCapacityErrorCode tells a client that the resume was refused
// because a key the run sealed is full of other runs, or a pool entry the run
// needs exists but is busy now (cloudpublisher.ErrCredentialAtCapacity):
// nothing was published, the run was put back as it was, and the same request
// succeeds once a slot frees. Every operator surface that resumes a run
// answers it (writeCredentialAtCapacityError, and the WS answer's error code),
// and so does a launch refused on a busy pool entry.
const credentialAtCapacityErrorCode = "credential_at_capacity"

// resumeNotAdmittedErrorCode tells a client that the run service refused a
// resume whose admission does not match the run (runview.ErrResumeNotAdmitted):
// an untrusted run resumed by a surface that crossed no admission gate, or a
// run document that moved under the gate. Nothing was claimed or published;
// the remedy is the gated resume (POST /api/runs/{id}/resume, the WS answer).
const resumeNotAdmittedErrorCode = "resume_not_admitted"

// launchNotAdmittedErrorCode is its launch twin (runview.ErrLaunchNotAdmitted):
// a run the launch names as its parent or delegation source changed trust
// between the gate's read and the run service's. Nothing was published; the
// remedy is to retry the launch, which the gate judges afresh.
const launchNotAdmittedErrorCode = "launch_not_admitted"

// --- Request / response shapes ---

type launchRunRequest struct {
	FilePath string `json:"file_path"`
	// Source is the workflow contents uploaded inline. In cloud mode the
	// studio sends this so the server pod doesn't need a shared
	// filesystem; FilePath is then advisory (used for display + as the
	// AST parserPath). When both are set, Source wins.
	Source string `json:"source,omitempty"`
	// AllowUnknownInputs is the operator's explicit opt-out of the #1757
	// input check (--allow-unknown-inputs' API twin): an input naming no
	// declared var rides the launch instead of refusing it. Absent = the
	// refusal, the default the endpoint exists to give.
	AllowUnknownInputs bool `json:"allow_unknown_inputs,omitempty"`
	// RunSource is typed launch provenance. Deliberately not named `source`:
	// that wire key already carries inline workflow DSL. The public endpoint
	// admits only studio_chat; dispatcher/schedule provenance is stamped by
	// trusted server-side launch paths and cannot be forged by an HTTP caller.
	RunSource *launchRunSource `json:"run_source,omitempty"`
	// BotID names a catalog bundle (e.g. "whats-next") to launch. The server
	// resolves it through the configured catalog in both local and cloud mode:
	// local catalogs may deliberately live outside the active workspace, while
	// cloud callers need the source loaded from the pod/store. It is carried on
	// the LaunchSpec so the runner mirrors the bundle's skills. Optional in
	// cloud: a catalog-shaped FilePath ("bots/<name>/main.bot") is inferred to
	// the same id.
	//
	// It is a LABEL the server resolves, never an identity the launch asserts:
	// only when the request carries no inline source does the server verify it
	// against its own tiers and stamp the canonical name it discovered. With
	// inline source the value is not read as an identity anywhere — the run is
	// gated, funded, bound and attributed as work naming no bot.
	BotID string `json:"bot_id,omitempty"`
	// ExpectSourceSHA256 pins a launch that resolves a bot to the program its
	// caller read: the sha256 GET /api/v1/bots/{name}/launch-source issued —
	// the identity of the whole program (entry source, bundle prompts and
	// presets, fragments, included files). The run service compares it with
	// the identity of the program its compile reads
	// (runview.LaunchSpec.ExpectProgramHash) and refuses a mismatch (409
	// bot_source_changed) — a file of the bot changed, or another tier now
	// serves the name, since the form was rendered. It is the cloud lane's
	// guarantee: outside cloud the launch reads the bot's files again after
	// it is accepted, and a pin is refused (400 launch_pin_unsupported)
	// rather than compared and outrun. It pins a RESOLVED bot only:
	// malformed, beside an inline source or on a launch that resolves no bot
	// it is refused (400) rather than left unchecked, and from a caller who
	// may not read the bot's program (403) — only a reader can have been
	// issued one. Absent, nothing is compared.
	ExpectSourceSHA256 string            `json:"expect_source_sha256,omitempty"`
	RunID              string            `json:"run_id,omitempty"`
	Vars               map[string]string `json:"vars,omitempty"`
	// SourceRunID asks the host to launch the selected worker against the
	// repository that owns one failed run's workflow source. The host resolves
	// provenance, injects a bounded attested failure envelope, and enforces an
	// isolated no-merge worktree.
	SourceRunID string `json:"source_run_id,omitempty"`
	// SourceRunBirth is the birth the caller expects of SourceRunID
	// (checkCarriedBirth): a source replaced under its ID is refused 409
	// run_origin_lost instead of delegated in the original's place.
	// Optional; "historical" expects a run with no birth.
	SourceRunBirth string `json:"source_run_birth,omitempty"`
	Instructions   string `json:"instructions,omitempty"`
	// Preset is the name of an in-source preset (presets: block) to
	// apply before Vars. Maps directly to LaunchSpec.Preset; the engine
	// records it on Run.Preset for resume.
	Preset string `json:"preset,omitempty"`
	// Timeout is a Go-style duration string ("30m", "2h"). Empty disables.
	Timeout string `json:"timeout,omitempty"`
	// MergeInto is the worktree-finalization merge target. See
	// runview.LaunchSpec.MergeInto.
	MergeInto string `json:"merge_into,omitempty"`
	// BranchName overrides the storage branch name created on the
	// worktree's HEAD. See runview.LaunchSpec.BranchName.
	BranchName string `json:"branch_name,omitempty"`
	// MergeStrategy is "squash" (default) or "merge". See
	// runview.LaunchSpec.MergeStrategy.
	MergeStrategy string `json:"merge_strategy,omitempty"`
	// AutoMerge: when true, the engine performs the merge at end of
	// run; when false (default), merge is deferred to a UI action.
	AutoMerge bool `json:"auto_merge,omitempty"`
	// Attachments maps the workflow's attachment names to upload IDs
	// returned by POST /api/runs/uploads. The launch handler promotes
	// each upload from the staging area into the run-scoped store
	// before kicking off execution.
	Attachments map[string]string `json:"attachments,omitempty"`
	// Backend, when non-empty, overrides the workflow's `default_backend:`
	// for this run only. Node-level explicit `backend:` declarations
	// still win. Honored in the in-process spawnRun path; detached mode
	// (ITERION_RUNS_DETACHED=1) logs a warning and ignores it.
	Backend string `json:"backend,omitempty"`
	// Compress is the run-level command-output-compression override
	// ("on"|"ultra"|"off"). Empty inherits the workflow/node compress: DSL
	// then ITERION_COMPRESS. See runview.LaunchSpec.Compress.
	Compress string `json:"compress,omitempty"`
	// AutoMemory is the run-level auto-memory (MEMORY.md) override
	// ("on"|"off"). Empty inherits the workflow/node auto_memory: DSL then
	// ITERION_AUTO_MEMORY. See docs/memory-and-knowledge.md.
	AutoMemory string `json:"auto_memory,omitempty"`
	// AmbientContext is the run-level ambient-context override ("none" |
	// "workspace" | "operator" | "all", ADR-119). Empty inherits the
	// workflow/node ambient_context: DSL then ITERION_AMBIENT_CONTEXT.
	AmbientContext string `json:"ambient_context,omitempty"`
	// Codemode is the run-level codemode override ("on"|"off"; ADR-165).
	// Empty inherits the workflow/node codemode: DSL — deliberately no
	// environment rung (ADR-132 §1). It wins over the authored rungs in BOTH
	// directions; a backend that serves no codemode tool refuses at
	// dispatch, and the cost preview screens that before the run.
	Codemode string `json:"codemode,omitempty"`
	// CodemodeBounds raises codemode bounds for the run, field by field —
	// the HTTP twin of the CLI --codemode-* flags, in the DSL's orthography:
	// durations as strings ("60s"), sizes and counts as raw integers. A zero
	// or absent field means the launch did not choose, and the authored
	// value stands. Every value still passes scripthost.Clamp at spawn (the
	// ceiling, the memory floor, the OnClamp report), so a request can be
	// warned but never bypass a bound by asking.
	CodemodeBounds *runview.CodemodeBoundsRequest `json:"codemode_bounds,omitempty"`
	// LoopBudgetGuard is the run-level override for the loop back-edge
	// affordability guard ("on"|"off"). Empty inherits the workflow
	// loop_budget_guard: DSL then ITERION_LOOP_BUDGET_GUARD. See docs/dsl.md.
	LoopBudgetGuard string `json:"loop_budget_guard,omitempty"`
	// Supervisors is the run-level kill switch for DSL-declared
	// `supervisor NAME:` watchers ("on"|"off"). Empty inherits
	// ITERION_SUPERVISORS; the default is on. See docs/supervisors.md.
	Supervisors string `json:"supervisors,omitempty"`
	// Permission is the run-level tool-permission-gate mode override
	// ("off"|"ask"|"deny"). Empty inherits the workflow/node permission:
	// DSL then ITERION_PERMISSION. See docs/permissions.md.
	Permission string `json:"permission,omitempty"`
	// ReviewMode is the run-level review-topology override
	// ("auto"|"single"|"paired") for review-loop bots. Empty/"auto" resolves
	// to single; the retired "mono"/"dual" spellings still read as
	// single/paired. See pkg/reviewtopology.
	ReviewMode string `json:"review_mode,omitempty"`
	// ModelOverrides are launch-time per-node/-group backend+model overrides
	// (studio Launch dropdowns). Each targets nodes by selector (node id, id
	// glob, or kind keyword) and wins over the node's DSL backend:/model:.
	// See runview.ModelOverrideEntry. The current queue contract carries them
	// to cloud runners as well, where the executor applies them (issue #513).
	ModelOverrides []runview.ModelOverrideEntry `json:"model_overrides,omitempty"`
	// LLMRouting is the RUN level of the adaptive-routing policy
	// (ADR-121, pkg/llmroute): the launcher's own opinion, folded as the
	// HEAD layer — the seat whose explicit lock may reopen strict (the
	// ADR's "only the launcher, for their own run, through an explicit
	// lock"). Optional; it meets the write gate at the request
	// (validateRequestRouting), then folds with the rest of the chain.
	LLMRouting *llmroute.Policy `json:"llm_routing,omitempty"`
	// RoutingPolicy is the launch-frozen outcome contract: what
	// "success" and "blocked" mean for this run (bot-DSL expressions
	// over the terminal outputs), where a success lands, and which
	// actions a consumer may take automatically. Validated and hashed
	// here; immutable afterwards.
	RoutingPolicy *store.RoutingPolicy `json:"routing_policy,omitempty"`
	// Fallback is the operator's ordered run-level fallback chain, taken
	// when an agent node's primary or preceding stage fails. It applies only
	// to agent nodes that declare no `fallbacks:` of their own and never to judges.
	// A single object is promoted to a one-stage chain for compatibility.
	// Omitted = none. See ADR-087.
	Fallback launchFallback `json:"fallback,omitempty"`
	// Budget carries run-level budget-cap overrides for the workflow's
	// `budget:` block — the HTTP twin of the CLI --max-* flags. Non-zero
	// fields win over the DSL/recipe budget; zero fields inherit. A bad
	// max_duration is a 400. Not supported for queued cloud runs yet
	// (rejected with a 400, never silently dropped).
	Budget *launchBudgetSpec `json:"budget,omitempty"`
	// Cap. 3 sharding fields. When ParentRunID is non-empty, this
	// launch is a shard child of an existing parent run; the server
	// propagates the fields to the persisted Run document and (in
	// cloud mode) to the published RunMessage so runner pods and the
	// studio can render parent/child relationships. The hidden CLI
	// command `iterion __scan-shards --mode=cloud` POSTs runs with
	// these set; the API is also reachable by other callers.
	ParentRunID string `json:"parent_run_id,omitempty"`
	ShardIndex  int    `json:"shard_index,omitempty"`
	ShardCount  int    `json:"shard_count,omitempty"`
	ShardLabel  string `json:"shard_label,omitempty"`
	// CallbackURL, when set, is an http/https endpoint iterion POSTs a
	// run-completion webhook to when the run terminates (see pkg/notify
	// + docs/outbound-callbacks.md). Lets a programmatic caller (chat
	// adapter, CI bridge) be told the run finished without polling. The
	// delivery passes an SSRF guard.
	CallbackURL string `json:"callback_url,omitempty"`
	// CallbackToken is echoed back verbatim in the completion payload so
	// the receiver can correlate the callback to its originating request
	// (e.g. a chat thread id) without server-side state.
	CallbackToken string `json:"callback_token,omitempty"`
	// RepoURL / RepoRef aim this run at a git repository: the cloud
	// runner clones it (prepareRepoWorkspace) before sandboxing —
	// the launch-form "Target repository" section. Cloud-only: a
	// local-mode server rejects a repo-targeted launch explicitly
	// (no forge stores → no credential source for an authed clone).
	RepoURL string `json:"repo_url,omitempty"`
	RepoRef string `json:"repo_ref,omitempty"`
	// ConnectionID names the team's forge connection whose managed
	// token authenticates the clone/push: the server pins
	// SecretOverrides[forge secret] to the connection's managed secret
	// — the same Tier-0 pinning webhook launches use. Tenant-checked
	// against the caller's active team (cross-team ids 404).
	ConnectionID string `json:"connection_id,omitempty"`
	// CallbackAnswerNode optionally names the node whose latest artifact
	// holds the run's user-facing answer (the "final_answer" field).
	// Empty → the notifier scans all artifact nodes for "final_answer".
	CallbackAnswerNode string `json:"callback_answer_node,omitempty"`
}

// launchFallback accepts the original single-object request and the ordered
// array form. Its default JSON marshaler always emits the canonical array.
type launchFallback []runview.FallbackEntry

func (f *launchFallback) UnmarshalJSON(data []byte) error {
	raw := bytes.TrimSpace(data)
	if len(raw) == 0 {
		return fmt.Errorf("empty fallback JSON")
	}
	switch raw[0] {
	case 'n':
		if !bytes.Equal(raw, []byte("null")) {
			return fmt.Errorf("invalid fallback JSON %q", raw)
		}
		*f = nil
		return nil
	case '[':
		var entries []runview.FallbackEntry
		if err := json.Unmarshal(raw, &entries); err != nil {
			return fmt.Errorf("decode fallback chain: %w", err)
		}
		*f = entries
		return nil
	case '{':
		var entry runview.FallbackEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return fmt.Errorf("decode legacy fallback: %w", err)
		}
		*f = []runview.FallbackEntry{entry}
		return nil
	default:
		return fmt.Errorf("fallback must be an object or array")
	}
}

// launchBudgetSpec is the wire shape of launchRunRequest.Budget. Field
// types mirror ir.Budget (MaxDuration stays a Go duration string, parsed
// via time.ParseDuration at admission).
type launchBudgetSpec struct {
	MaxCostUSD          float64 `json:"max_cost_usd,omitempty"`
	MaxTokens           int     `json:"max_tokens,omitempty"`
	MaxDuration         string  `json:"max_duration,omitempty"`
	MaxIterations       int     `json:"max_iterations,omitempty"`
	MaxParallelBranches int     `json:"max_parallel_branches,omitempty"`
}

// toOverrides projects the wire shape onto the engine's override type,
// returning nil when every field is zero (no override requested).
func (b *launchBudgetSpec) toOverrides() *ir.BudgetOverrides {
	if b == nil {
		return nil
	}
	o := ir.BudgetOverrides{
		MaxCostUSD:          b.MaxCostUSD,
		MaxTokens:           b.MaxTokens,
		MaxDuration:         b.MaxDuration,
		MaxIterations:       b.MaxIterations,
		MaxParallelBranches: b.MaxParallelBranches,
	}
	if o.IsZero() {
		return nil
	}
	return &o
}

type launchRunResponse struct {
	RunID  string `json:"run_id"`
	Status string `json:"status"`
	// QueuePosition is the 1-based place in the local pipeline-concurrency
	// queue when the launch was deferred (the machine was at its
	// max-concurrent-pipelines cap). 0 when the run started immediately.
	// The studio uses it to tell the operator "queued at position N"
	// instead of a misleading "running".
	QueuePosition int `json:"queue_position,omitempty"`
}

type resumeRunRequest struct {
	// Pointer distinguishes an omitted path (which may use the persisted run
	// path) from an explicit path, including an explicit empty path. The latter
	// must not silently fall back to the old run source.
	FilePath *string `json:"file_path,omitempty"`
	// Source carries the workflow contents inline. Used in cloud mode
	// when the resumer (studio) wants to push a possibly-modified
	// workflow without depending on the server pod's filesystem.
	Source  string         `json:"source,omitempty"`
	Answers map[string]any `json:"answers,omitempty"`
	Force   bool           `json:"force,omitempty"`
	// AcceptScratchLoss is the consent to resume although the run's scratch
	// does not travel (error_code scratch_not_portable); force never gives it.
	AcceptScratchLoss bool   `json:"accept_scratch_loss,omitempty"`
	Timeout           string `json:"timeout,omitempty"`
	// Attachments carries ad-hoc upload IDs (from POST /api/runs/uploads)
	// the operator attached to this answer without the workflow declaring
	// a `file` field — the "here is a diagram explaining my feedback"
	// case. They are promoted to run attachments and surfaced to the
	// workflow on the reserved `_attachments` answer key. A DECLARED
	// `file` field instead carries its upload inline in Answers as
	// `{"upload_id": "..."}`. See runs_answer_uploads.go.
	Attachments []string `json:"attachments,omitempty"`
	// Budget is the this-resume cap ask — the wire counterpart of the
	// CLI's --max-cost-usd / --max-duration / --max-tokens flags on
	// `iterion resume`. Non-nil beats the run doc's persisted launch
	// ask, honouring the "raise the cap + resume" recovery on remote
	// runs where an operator can no longer edit a local .bot to widen
	// the cap. Zero fields inherit. Wired through
	// runview.ResumeSpec.Budget → cloudpublisher.SubmitResume. #652 part 2.
	Budget *launchBudgetSpec `json:"budget,omitempty"`
	// CodemodeStore restates only the run bank quotas: zero inherits each
	// previous override, and restating never clears the bank.
	CodemodeStore *resumeCodemodeStoreRequest `json:"codemode_store,omitempty"`
}

type resumeCodemodeStoreRequest struct {
	StoreEntries int64 `json:"store_entries,omitempty"`
	StoreBytes   int64 `json:"store_bytes,omitempty"`
}

func (s *Server) handleLaunchRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	// Root span for the launch path. Keeping it on the request ctx
	// means the OTel HTTP middleware (when wired) sees it as a child
	// of the inbound HTTP server span. The detached ctx below
	// preserves the span context so the runner-side trace remains a
	// single connected trace.
	spanCtx, span := otel.Tracer(tracerName).Start(r.Context(), "iterion.api.launch_run")
	defer span.End()

	var req launchRunRequest
	// STRICT: an unknown field is refused, not dropped. A launch is the one
	// request whose parameters are read back hours later — a name this
	// struct does not declare took its value with it, the run used the
	// workflow's own default instead, and the payload the client kept is
	// indistinguishable from one that worked.
	if err := readJSONStrict(r, &req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid request: %v", err)
		span.SetStatus(codes.Error, "invalid request")
		return
	}
	dropMaskedGrant(req.Vars)
	runSource, err := validateLaunchRunSource(req.RunSource)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid run_source: %v", err)
		span.SetStatus(codes.Error, "invalid run source")
		return
	}
	// The launch's own routing block is one the request supplies: it meets
	// the write gate here, on the caller's payload alone, before admission
	// meters a slot — the launch reads every layer, this one included, with
	// the stored rule only (resolveRunLLMRoutePolicy).
	if err := validateRequestRouting("llm_routing", req.LLMRouting); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		span.SetStatus(codes.Error, "invalid llm_routing")
		return
	}
	if req.FilePath == "" && req.Source == "" && req.BotID == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "file_path, source or bot_id is required")
		span.SetStatus(codes.Error, "missing file_path/source/bot_id")
		return
	}
	// The launch's codemode override, validated where the other string
	// overrides are: a typo is a 400, never a silent inherit downstream of
	// a surface that did not check. The bounds' duration strings parse here
	// for the same reason the budget's max_duration does (a bad value must
	// be a 400, not a run that reads it as nothing).
	if !ir.ValidCodemode(req.Codemode) {
		s.httpErrorFor(w, r, http.StatusBadRequest, "codemode: %q is not a codemode value (on|off, empty inherits the DSL)", req.Codemode)
		span.SetStatus(codes.Error, "invalid codemode")
		return
	}
	codemodeBounds, err := req.CodemodeBounds.ToBounds()
	if err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		span.SetStatus(codes.Error, "invalid codemode_bounds")
		return
	}
	if pin := req.ExpectSourceSHA256; pin != "" {
		// A pin is judged with the payload, before admission meters a slot:
		// what it must look like, and what it may stand beside.
		if !launchPinPattern.MatchString(pin) {
			s.httpErrorFor(w, r, http.StatusBadRequest, "expect_source_sha256 is not a pin: a pin is the sha256 GET /api/v1/bots/{name}/launch-source answered for the bot, as it wrote it (64 lowercase hex digits) — this value is %d characters long", len(pin))
			span.SetStatus(codes.Error, "malformed pin")
			return
		}
		if req.Source != "" {
			s.httpErrorFor(w, r, http.StatusBadRequest, "expect_source_sha256 pins a bot the server resolves (bot_id), and an inline source is its own program — send one or the other")
			span.SetStatus(codes.Error, "pin beside an inline source")
			return
		}
		if s.cfg.Mode != "cloud" {
			// Outside cloud no lane publishes a frozen program, and the
			// request alone says so: refused here, by name, rather than
			// compared at a compile the run then outruns.
			s.httpErrorCode(w, r, http.StatusBadRequest, launchPinUnsupportedErrorCode, "%s", launchPinUnsupportedSentence)
			span.SetStatus(codes.Error, "pin on a lane that cannot hold it")
			return
		}
	}
	if req.Source != "" && strings.TrimSpace(req.BotID) != "" {
		// An inline source names no bot: the label beside it is ignored, so
		// say so — a scoped key, a bot binding or a pledge stops applying to
		// this launch, and the caller should learn why from the log rather
		// than from a run that lost its funding in silence.
		s.logger.Warn("launch: bot_id %q ignored beside an inline source — a source launch names no bot", strings.TrimSpace(req.BotID))
	}
	// Launch admission: suspend → concurrency → rate → cost cap →
	// monthly run quota (which also meters). Super-admin bypasses.
	//
	// The gate's subject is the bot identity the SERVER can stand behind,
	// never the raw label: it is the request's bot label exactly when this
	// request sends the handler through the tiered resolution below, which
	// verifies the label (an id that resolves nowhere refuses the launch)
	// and refines it to the canonical name it discovered. With inline
	// source the label is never verified, so the launch is judged as work
	// naming no bot — naming a reserved bot must not hand arbitrary inline
	// code the band held for that bot's own work. An empty subject is not
	// neutral (a RESERVED bot would face the ceiling its own reservation
	// lowered), which is why the two share one condition instead of the
	// gate guessing.
	//
	// One spelling residual stays, on purpose: the subject is matched
	// against the reservations EXACTLY (budgetfloor.sameID) while the
	// resolution below tolerates spellings, so a tolerated spelling of a
	// reserved bot is judged as other work and faces the very band its own
	// bot holds — refused, never over-served. Folding the match onto the
	// resolver's rule is the deliberate NOT-taken alternative: NormalizeName
	// is many-to-one (my_bot and my-bot are both valid stored bots), so one
	// reservation would shadow another and a bot could never find its own
	// specifically-sized band.
	//
	// AFTER the decode: the body is size-bounded and touches no store, so
	// nothing but the caller's own payload is parsed before admission — and
	// a request too malformed to name a bot costs no metered run slot
	// either.
	//
	// No repository YET: this surface learns which one it targets only after a
	// connection read and a forge probe, and neither may run in front of the
	// suspend check. The repo half of the admission is re-run below, on the
	// line that resolves `repoProjectPath`.
	resolvesBot := req.Source == "" && (strings.TrimSpace(req.BotID) != "" || s.cfg.Mode == "cloud")
	launchBotLabel := ""
	if resolvesBot {
		launchBotLabel = strings.TrimSpace(req.BotID)
	}
	// No typed id: in CLOUD a catalog-shaped path still names a bot —
	// admission reserves THAT band rather than the anonymous one, and the
	// re-admission below swaps the reservation if resolution lands on a
	// spelling variant. Local mode never infers: no resolution runs there to
	// verify the label, so a catalog-shaped WorkDir file must not borrow a
	// reserved band while publishing no identity.
	inferredAdmission := false
	if launchBotLabel == "" && req.Source == "" && s.cfg.Mode == "cloud" {
		if inferred := inferCatalogBotID(req.FilePath); inferred != "" && inferred == botregistry.NormalizeName(inferred) {
			launchBotLabel = inferred
			inferredAdmission = true
		}
	}
	// A launch built FROM other runs — a REST child or a cloud shard naming
	// parent_run_id, a delegation naming source_run_id — runs under the lowest
	// of their trusts and meters their fork author (Service.Launch's
	// inheritSourceTrust). The gate judges THAT subject, read off the same
	// documents through the same rule, so the run it admits is the run Launch
	// publishes: a launch naming a fork run is the author's spend, refused on
	// the super-admin and local-mode arms and metered on the author's bound
	// like the gesture that created the fork run (ADR-162 decision 5). The run
	// service compares the two (runview.CheckLaunchAdmitted) and refuses a
	// launch whose admission names another trust or author.
	//
	// These are the only store reads ahead of the suspend check, and only a
	// request naming a source pays them — the order a resume takes, whose
	// subject comes from a run document too. A source that cannot be read
	// refuses the launch here with the answer the run service gave it before.
	var sourceAdm runview.GateAdmission
	if s.runs != nil {
		var serr error
		if sourceAdm, serr = s.runs.LaunchSourceAdmission(r.Context(), req.ParentRunID, strings.TrimSpace(req.SourceRunID)); serr != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "launch: %v", serr)
			span.SetStatus(codes.Error, "launch source unreadable")
			return
		}
	}
	subjectFor := func(bot string) launchSubject {
		return launchSubject{BotID: bot}.withStoredTrust(sourceAdm.Trust, sourceAdm.ForkAuthorSubject)
	}
	gateSubj := subjectFor(launchBotLabel)
	adm, d := s.gateLaunch(r.Context(), gateSubj)
	if d != nil {
		s.writeLaunchDenial(w, r, d)
		span.SetStatus(codes.Error, "launch denied")
		return
	}
	// The quota increment IS the metering, so every return between here and
	// the call into the run service abandons an admitted launch and has to
	// hand the MONTHLY unit back — an unresolvable bot would otherwise spend
	// the org's month one request at a time. rollback is nil-safe and a no-op
	// when nothing was metered (local mode, super-admin, the fail-open arms),
	// so this is inert on those paths.
	//
	// It hands back the monthly unit AND the per-minute launch-rate token the
	// gate spent (launchAdmission carries the bucket; #1726): a client looping
	// a bad request no longer empties that bucket.
	runMayExist := false
	defer func() {
		if !runMayExist {
			adm.rollback(s.logger)
		}
	}()
	// The identity the caller asked for is checked BEFORE bot resolution
	// rewrites it and before any source is materialised: an author
	// document is a draft, refused with a stable code, nothing written.
	if workflowfile.IsAuthorDocument(req.FilePath) {
		s.httpErrorCode(w, r, http.StatusBadRequest, "author_document", "%v", bundle.AuthorDocumentError(req.FilePath))
		span.SetStatus(codes.Error, "author document")
		return
	}
	if req.RoutingPolicy != nil {
		// Refuse a malformed contract BEFORE any work happens — a bad
		// expression discovered at the terminal would strand a finished
		// run behind an unreadable policy.
		if perr := routing.Validate(req.RoutingPolicy); perr != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "%v", perr)
			return
		}
		req.RoutingPolicy.Hash = req.RoutingPolicy.ComputeHash()
	}
	// Resolve an explicit bot id through the tiered authority in BOTH modes
	// (bot_resolver.go): the caller's TEAM-AUTHORED bot first, then a PLATFORM
	// override, then the configured catalog. In local mode a configured catalog
	// may intentionally live outside WorkDir (the ubiquitous assistant is the
	// canonical example); treating its path as an ordinary editor file would
	// make safePath reject it and then misleadingly try WorkDir/bots/<id>.
	// Cloud additionally infers an id from a catalog-shaped path because it has
	// no operator filesystem. Stored bots run their store content inline, with
	// the materialized bundle merged at compile and the ref stamped for the
	// runner.
	//
	// botID starts EMPTY and is assigned only from the resolution's result
	// (launchBot.BotID — the canonical name of the tier that served): the
	// requester-typed string is a LABEL, and it reaches an identity only
	// through the server's own resolution. Every bot-scoped read below —
	// spec.BotID (the run document, the BYOK audience, bot secret bindings,
	// credpool pledges), the retry and LLM-route manifest layers, and the PR
	// launch context's per-bot rules — reads this value, so on every path
	// where resolution did not run they see an empty id and fail closed
	// (docs/byok.md). Bot-scoped memory keys on the same value through the
	// executor's own rule (runview.ResolveBotID: the explicit id, then the
	// bundle's declared name, then a name derived from the bundle path,
	// finally the workflow's own name), so on those paths it holds a
	// bundle-derived name — attribution only, never a credential read, and
	// never the typed label.
	botID := ""
	var launchLB *launchBot
	trustedCatalogPath := ""
	if resolvesBot {
		id, _ := auth.FromContext(r.Context())
		resolveCtx := r.Context()
		if req.ExpectSourceSHA256 != "" {
			// Only a reader of the program can have been issued a pin for it,
			// so a pinned launch resolves under the read's own guard and a
			// caller the read refuses is refused here in the same words. The
			// guard protects the TEXT. The digest is no secret: it is the
			// workflow_hash on the header of every run of the bot, readable
			// by whoever may view one.
			resolveCtx = s.withTierReadGuard(resolveCtx, r, id)
		}
		lb, lbErr := s.resolveBotTiered(resolveCtx, id.TeamID, req.BotID, req.FilePath)
		var unreadable *tierReadRefusal
		if errors.As(lbErr, &unreadable) {
			s.httpErrorFor(w, r, http.StatusForbidden, "expect_source_sha256 is issued by the read of the bot's program (GET /api/v1/bots/{name}/launch-source), which this caller may not make — %s; launch it by id with no pin", unreadable.Error())
			span.SetStatus(codes.Error, "pin from a caller who may not read the bot")
			return
		}
		var tierDown *tierUnavailableError
		if errors.As(lbErr, &tierDown) {
			// A stored tier did not answer — the bot's own, or that of a
			// bundle its freeze resolves. Transient, and the store's words
			// are the server's: a 5xx body is masked, where the 400 below
			// would hand the caller the store's address. The slot goes back.
			s.httpErrorFor(w, r, http.StatusServiceUnavailable, "resolve bot: %v", lbErr)
			span.SetStatus(codes.Error, "a bot tier did not answer")
			return
		}
		if lbErr != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "resolve bot: %v", lbErr)
			span.SetStatus(codes.Error, "bot resolution failed")
			return
		}
		if lb == nil && launchBotLabel != "" {
			// The gate judged this label, so the resolution must be the one
			// place it can die: an id that resolves nowhere would otherwise
			// launch as unnamed work admitted on a reservation band the
			// label borrowed.
			s.httpErrorFor(w, r, http.StatusBadRequest, "bot %q resolves nowhere", launchBotLabel)
			span.SetStatus(codes.Error, "bot id resolves nowhere")
			return
		}
		if lb != nil {
			launchLB = lb
			defer launchLB.Cleanup()
			botID = lb.BotID
			var onDisk bool
			req.FilePath, req.Source, onDisk = s.launchProgramOf(lb)
			if onDisk {
				// The resolver already constrained this absolute path to a
				// configured catalog root and read it successfully. Keep the real
				// file so bundle-relative skills/prompts remain adjacent.
				trustedCatalogPath = lb.Path
			}
		}
	}
	if req.ExpectSourceSHA256 != "" && launchLB == nil {
		// A pin nobody checks is a false guarantee: the launch that carries
		// one runs a bot the server resolved, or does not run. A file launch
		// names no bot, so there is no read that could have issued its pin.
		s.httpErrorFor(w, r, http.StatusBadRequest, "expect_source_sha256 pins a bot the server resolves, and this launch resolves none (a file names no bot) — name the bot (bot_id), or drop the pin")
		span.SetStatus(codes.Error, "pin without a resolved bot")
		return
	}
	// A canonical path can resolve to a stored spelling variant. Re-admit that
	// real identity instead of publishing it under the inferred reservation.
	if inferredAdmission && launchLB != nil && botID != launchBotLabel {
		adm.rollback(s.logger)
		adm = nil
		gateSubj = subjectFor(botID)
		adm, d = s.gateLaunch(r.Context(), gateSubj)
		if d != nil {
			s.writeLaunchDenial(w, r, d)
			span.SetStatus(codes.Error, "launch denied")
			return
		}
	}
	// Anything that is not a resolvable bot still requires inline Source in
	// cloud: the server pod cannot read an arbitrary operator path.
	if s.cfg.Mode == "cloud" && req.Source == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "cloud mode: source or a catalog bot_id is required (file_path is not portable across the server pod's filesystem)")
		span.SetStatus(codes.Error, "cloud mode requires source")
		return
	}
	absPath := trustedCatalogPath
	if absPath == "" {
		var pathErr error
		absPath, pathErr = s.resolveWorkflowPath(req.FilePath, req.Source)
		if pathErr != nil {
			s.httpSourcePathError(w, r, pathErr, "invalid file_path: %v")
			span.SetStatus(codes.Error, "invalid file_path")
			return
		}
	}
	timeout, err := parseTimeout(req.Timeout)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid timeout: %v", err)
		span.SetStatus(codes.Error, "invalid timeout")
		return
	}
	budget := req.Budget.toOverrides()
	if launchLB != nil && launchLB.Manifest != nil && launchLB.Manifest.Chat.UnlimitedWorkflowForLaunch(req.Vars) {
		if budget == nil {
			budget = &ir.BudgetOverrides{}
		}
		budget.UnlimitedWorkflow = true
	}
	if budget != nil {
		// Validate max_duration at admission so the caller gets a 400
		// with the offending value instead of a launch-time failure.
		// Cloud mode forwards the overrides on queue.RunMessage.Budget;
		// the runner applies them under its multitenant ceiling.
		if err := budget.Validate(); err != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "invalid budget: %v", err)
			span.SetStatus(codes.Error, "invalid budget")
			return
		}
	}
	// The effort override reaches the provider verbatim, so an unknown level
	// has to be rejected at admission rather than surfacing as a mid-run API
	// error on the first node.
	if err := validateModelOverrides(req.ModelOverrides); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		span.SetStatus(codes.Error, "invalid model override")
		return
	}

	var (
		delegation       *store.RunDelegation
		delegationTarget delegationLaunchTarget
	)
	if strings.TrimSpace(req.SourceRunID) != "" {
		if len(req.Instructions) > 20_000 {
			s.httpErrorFor(w, r, http.StatusBadRequest, "instructions are too long")
			return
		}
		bundleDir := ""
		bundleEntry := ""
		if launchLB != nil {
			bundleDir = launchLB.BundleDir
			bundleEntry = launchLB.BundleEntry
		}
		if _, err := compileDelegatedWorker(absPath, req.Source, bundleDir, bundleEntry); err != nil {
			s.httpErrorFor(w, r, http.StatusUnprocessableEntity, "delegated launch: %v", err)
			return
		}
		var err error
		req.Vars, delegationTarget, req.RunID, delegation, err = s.prepareRunDelegation(r.Context(), req.SourceRunID, req.SourceRunBirth, req.Instructions, req.Vars)
		if err != nil {
			if carriedBirthFailure(err) {
				s.writeCarriedBirthFailure(w, r, err)
				span.SetStatus(codes.Error, "source run origin")
				return
			}
			s.httpErrorFor(w, r, http.StatusUnprocessableEntity, "delegated launch: %v", err)
			return
		}
		// A delegated worker always lands on its own storage branch. Accepting
		// model-supplied merge flags would turn diagnosis into an implicit write
		// on the operator branch.
		req.MergeInto = "none"
		req.AutoMerge = false
		if delegationTarget.RepoURL != "" {
			req.RepoURL, req.RepoRef, req.ConnectionID = delegationTarget.RepoURL, delegationTarget.RepoRef, delegationTarget.ConnectionID
		}
	}

	// Repo-targeted launch (the "Target repository" section): resolve the
	// forge context on the request ctx (auth identity) BEFORE detaching.
	// It pins the connection's forge token as repoLaunchSecretName.
	var repoProjectPath string
	var repoSecretOverrides map[string]string
	if req.RepoURL != "" || req.ConnectionID != "" {
		if s.cfg.Mode != "cloud" {
			s.httpErrorFor(w, r, http.StatusBadRequest, "repo-targeted launches need cloud mode — on a local studio, clone the repo and launch from its checkout")
			span.SetStatus(codes.Error, "repo target on local mode")
			return
		}
		if req.RepoURL == "" || req.ConnectionID == "" || s.forgeConnections == nil || s.forgeOrchestrator == nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "repo_url and connection_id go together (and need forge integrations enabled)")
			span.SetStatus(codes.Error, "incomplete repo target")
			return
		}
		id, _ := auth.FromContext(r.Context())
		conn, err := s.forgeConnections.Get(r.Context(), id.TeamID, req.ConnectionID)
		if err != nil {
			// Cross-team ids 404 (non-enumeration), like every forge route —
			// since #2760 the tenant is the store's filter, not a check here.
			s.httpErrorFor(w, r, http.StatusNotFound, "connection not found")
			span.SetStatus(codes.Error, "connection not found")
			return
		}
		// A watch-only connection cannot clone or push. The orchestrator
		// refuses it too, but only once the launch is under way — say it here,
		// where the operator picked it, instead of failing in the pod.
		if conn.IsSecurityReadOnly() {
			s.httpErrorFor(w, r, http.StatusUnprocessableEntity,
				"connection %s is watch-only (Dependabot alerts only) — it cannot clone or push; pick the team's runtime connection", conn.ID)
			span.SetStatus(codes.Error, "watch-only connection")
			return
		}
		// The repo must live on the connection's forge host: the managed
		// token is only ever aimed at the host it belongs to.
		base := strings.TrimSuffix(conn.BaseURL(), "/")
		if !strings.HasPrefix(req.RepoURL, base+"/") {
			s.httpErrorFor(w, r, http.StatusBadRequest, "repo_url is not on the connection's forge host")
			span.SetStatus(codes.Error, "repo host mismatch")
			return
		}
		// The same canonicalisation whatever the URL's spelling: a "…/widgets.git/"
		// tail that kept its own trim would split the quota key and launch the
		// over-quota repository under a key no ceiling aims at. The trim runs
		// to a fixed point and folds the suffix's case; the slug's own case is
		// folded where the quota and the usage listing READ it, not here — a
		// forge resolves case-variant slugs to one repository (see
		// CanonicalRepoSlug). ProjectPathOnBase is the derivation the board
		// and scheduled lanes share, so one repository is one key everywhere.
		repoProjectPath = forge.ProjectPathOnBase(base, req.RepoURL)
		// The repository half of the admission, taken at the FIRST line where
		// this surface knows which repository it targets. `repoProjectPath` is
		// the identity the run is stamped with below (spec.ProjectPath), which
		// is the one pkg/credusage meters and the one the quota queries — never
		// a second one derived here. Resolving it before the gate above was not
		// an option: it costs a connection read, which a suspended tenant must
		// not be able to drive.
		//
		// Without this the quota bound every automated lane and the resume of
		// a run, but not the surface an operator or a CI loop drives
		// directly: the one place a repository could spend past its ceiling
		// all month. It sits AHEAD of the reachability probe and the
		// managed-secret mint, so an over-quota repository costs neither a
		// forge round trip nor a minted credential.
		//
		// A super-admin bypasses it, as they bypass the gate above — the
		// exemption is inside gateRepoQuota so both callsites read it off the
		// same identity rather than one of them forgetting.
		//
		// Only the repo half of the gate is re-run: its monthly arm METERS,
		// and this launch already charged its run slot up there — so the
		// denial hands that slot back, through the deferred rollback every
		// refusal before the run service call takes. Without it a CI loop
		// against a repository at its ceiling would spend the ORG's monthly
		// run quota on launches that never happened, turning a repo-scoped
		// refusal into a tenant-wide one.
		if d := s.gateRepoQuota(r.Context(), s.budgetFloorPolicy(r.Context()),
			launchSubject{Repo: repoProjectPath}, time.Now().UTC()); d != nil {
			s.writeLaunchDenial(w, r, d)
			span.SetStatus(codes.Error, "launch denied")
			return
		}
		// Fail at launch, not three hours in: a repo outside a "selected
		// repositories" App installation can only fail at push time.
		if err := s.forgeRepoReachable(r.Context(), conn, repoProjectPath); err != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
			span.SetStatus(codes.Error, "repo unreachable by connection")
			return
		}
		secID, err := s.forgeOrchestrator.ManagedSecretFor(store.WithTenant(r.Context(), conn.TenantID), &conn, repoProjectPath, id.UserID)
		if err != nil {
			// A repository with no minted bot is the operator's state, not
			// the forge's: 409, with the enable as the remedy.
			if errors.Is(err, forge.ErrRepoNotEnabled) {
				s.httpErrorFor(w, r, http.StatusConflict, "%v", err)
				span.SetStatus(codes.Error, "repo not enabled")
				return
			}
			s.httpErrorFor(w, r, http.StatusBadGateway, "forge token for the clone: %v", err)
			span.SetStatus(codes.Error, "managed secret")
			return
		}
		repoSecretOverrides = map[string]string{repoLaunchSecretName: secID}
		// Canonicalize to the .git clone URL: the runner clones with
		// http.followRedirects=false (SSRF hardening), and GitLab 301s a
		// bare repo path to its .git twin — which that git config turns
		// into a hard clone failure. GitHub serves both, so the trap only
		// springs on GitLab; canonicalizing here keeps the launch request
		// tolerant of either spelling.
		req.RepoURL = forge.CloneURLFor(base, repoProjectPath)
	}

	// A launch that targets a pull request gets the repo's launch policy (its
	// pinned gate_context) and a per-run forge-publish grant, so the bot's
	// publish node posts through the server's live forge client instead of a
	// workspace-mounted token. Same composition as the board lane — a launch
	// from the studio form must gate under the same context a webhook does.
	if launchID, _ := auth.FromContext(r.Context()); launchID.TeamID != "" {
		// The resolved identity, not the typed label: a repo's per-bot launch
		// rules select on it, and an inline launch names no bot to select by.
		vars, minted, err := s.applyPRLaunchContext(r.Context(), launchID.TeamID, req.ConnectionID, botID, req.Vars, r)
		if err != nil {
			// One table for the whole class (prLaunchContextStatus): an
			// inadmissible request answers 422, the server's own grant
			// capacity 503, and only a forge that could not be asked 502.
			// Either way nothing launches: the same door the webhook lanes
			// keep closed is not left open for a hand-picked PR.
			s.httpErrorFor(w, r, prLaunchContextStatus(err), "%v", err)
			span.SetStatus(codes.Error, "pr launch refused")
			return
		}
		req.Vars = vars
		defer func() {
			if !runMayExist {
				s.revokeUnlaunchedGrant(minted)
			}
		}()
	}

	// Detach lifecycle from the HTTP request context so a client
	// disconnect doesn't abort the run, but keep the trace span so
	// the runner-side span chains under this one. context.WithoutCancel
	// (Go 1.21+) gives us exactly that combination.
	ctx := context.WithoutCancel(spanCtx)

	var promote runtime.AttachmentPromoteFunc
	if len(req.Attachments) > 0 {
		mapping := req.Attachments
		promote = func(promoteCtx context.Context, runID string) error {
			_, _, err := s.promoteStaged(promoteCtx, runID, mapping)
			return err
		}
	}
	// The tenant the bot resolution above ran under, so the retry chain reads
	// the bot layer from the tier that will actually serve this launch.
	retryID, _ := auth.FromContext(r.Context())
	retryTeamID := retryID.TeamID

	var runLayers []llmroute.Layer
	if req.LLMRouting != nil {
		runLayers = append(runLayers, llmroute.Layer{Source: llmroute.SourceRun, Launcher: true, Policy: *req.LLMRouting})
	}
	routePolicy, routeErr := s.resolveRunLLMRoutePolicy(r.Context(), retryTeamID, botID, runLayers...)
	if routeErr != nil {
		s.httpErrorFor(w, r, http.StatusUnprocessableEntity, "%v", routeErr)
		return
	}
	// The pool attachment resolves beside the routing policy (ADR-164); an
	// unreadable level, a vanished pool or a garbage block refuses the
	// launch the same way.
	poolAttachment, poolErr := s.resolveRunPoolAttachment(r.Context(), retryTeamID, botID)
	if poolErr != nil {
		s.httpErrorFor(w, r, http.StatusUnprocessableEntity, "%v", poolErr)
		return
	}

	spec := runview.LaunchSpec{
		FilePath:  absPath,
		Source:    req.Source,
		BotID:     botID,
		SourceRef: runSource,
		RunID:     req.RunID,
		Vars:      req.Vars,
		// The manual launch's vars are the launcher's own (the CLI's --var,
		// the studio launch form) — the operator layer ADR-129 §4 rule 2
		// lets narrow the routing gate.
		TrustedVarNames:    trustedVarNames(req.Vars),
		Preset:             req.Preset,
		AllowUnknownInputs: req.AllowUnknownInputs,
		Timeout:            timeout,
		MergeInto:          req.MergeInto,
		BranchName:         req.BranchName,
		MergeStrategy:      store.MergeStrategy(req.MergeStrategy),
		AutoMerge:          req.AutoMerge,
		AttachmentPromote:  promote,
		Backend:            req.Backend,
		Compress:           req.Compress,
		AutoMemory:         req.AutoMemory,
		AmbientContext:     req.AmbientContext,
		Codemode:           req.Codemode,
		CodemodeBounds:     codemodeBounds,
		LoopBudgetGuard:    req.LoopBudgetGuard,
		Supervisors:        req.Supervisors,
		Permission:         req.Permission,
		ReviewMode:         req.ReviewMode,
		// The manual path resolves the retry chain like every automated
		// one. Skipping it here would let a bot declaring
		// `retry: usage_window: off` be auto-retried anyway whenever a
		// human pressed Launch — a declared directive silently violated on
		// the one path where the author is watching.
		RetryPolicy:        s.resolveRunRetryPolicy(r.Context(), retryTeamID, botID),
		LLMRoutePolicy:     routePolicy,
		PoolAttachment:     poolAttachment,
		ModelOverrides:     req.ModelOverrides,
		RoutingPolicy:      req.RoutingPolicy,
		Fallback:           req.Fallback,
		Budget:             budget,
		ParentRunID:        req.ParentRunID,
		ShardIndex:         req.ShardIndex,
		ShardCount:         req.ShardCount,
		ShardLabel:         req.ShardLabel,
		CallbackURL:        req.CallbackURL,
		CallbackToken:      req.CallbackToken,
		CallbackAnswerNode: req.CallbackAnswerNode,
		RepoURL:            req.RepoURL,
		RepoRef:            req.RepoRef,
		ProjectPath:        repoProjectPath,
		SecretOverrides:    repoSecretOverrides,
		WorkDir:            delegationTarget.WorkDir,
		WorktreeBaseCommit: delegationTarget.WorktreeBaseCommit,
		Delegation:         delegation,
		// What the gate above judged — the trust the source runs hand this
		// launch, and the author subject it charged — for the run service to
		// hold against the trust it publishes under (CheckLaunchAdmitted).
		Admitted: gateAdmitted(gateSubj, adm),
		// The pin, for the run service to hold against the program its
		// compile reads — the one comparison, where what is compared is what
		// runs (runview.ErrProgramChanged).
		ExpectProgramHash: req.ExpectSourceSHA256,
	}
	if origin, originErr := inferRunBotOrigin(&store.Run{FilePath: absPath}); originErr == nil {
		spec.BotOrigin = origin
	}
	// Stored-bot resolution (team/platform): the compile-time bundle dir and
	// the runner-side ref ride the spec. Threaded from the SAME resolution
	// that produced req.Source — never re-fetched, so a push racing this
	// request cannot pair this launch's IR with newer resources.
	launchLB.StampBundle(&spec)
	// A file launch of a bundle's main.bot carries its bundle the way a
	// stored bot does: the studio's file picker sends the file's SOURCE
	// inline, which resolveWorkflowPath materialised above under the store
	// as `<hash>-main.bot` — a name no promotion recognises — so the bundle
	// is read from the path the OPERATOR named, before that rename. The
	// compile then merges its prompts/*.md and the engine mirrors its
	// skills; a bundle that does not open is refused, as the CLI refuses it.
	if launchLB == nil && spec.BundleDir == "" {
		dir, berr := s.launchBundleDirFor(req.FilePath)
		if berr != nil {
			s.httpErrorFor(w, r, http.StatusUnprocessableEntity, "bundle: %v", berr)
			span.SetStatus(codes.Error, "bundle does not open")
			return
		}
		spec.BundleDir = dir
	}
	// Past this statement the slot is spent unless the run service says
	// otherwise. It is the callee that knows: an error out of Launch does NOT
	// by itself mean no run started — spawnRun persists the run document and
	// can still fail afterwards, and a cloud publish reports failure after the
	// message landed — so the fact travels on the error (RunPersistedError)
	// and the arm below reads it. Inferring it here, either way, is what the
	// two failure modes are made of: keep every error and a repeatable launch
	// failure charges per attempt; release every error and a run that started
	// gets refunded.
	runMayExist = true
	res, err := s.launchRun(ctx, requestLaunch(r), spec)
	if err != nil {
		// The callee reports whether anything durable happened; the caller no
		// longer infers it. Absent that marker nothing was persisted and no
		// message was handed to a runner, so the metered slot goes back — that
		// is the ticket's headline case, a repeatable launch failure charging
		// per attempt. Present, it stays: releasing a slot for a run that DID
		// start is an under-count, and lets an org exceed its paid quota.
		if !runview.RunMayHaveStarted(err) {
			runMayExist = false
		}
		if errors.Is(err, runtime.ErrServerDraining) {
			s.httpErrorFor(w, r, http.StatusServiceUnavailable, "server is draining: %v", err)
			span.SetStatus(codes.Error, "server draining")
			return
		}
		if errors.Is(err, runtime.ErrUsageCapped) {
			// A quota refusal, not a malformed request: the same launch
			// succeeds once the window reopens, and the message says when.
			s.httpErrorFor(w, r, http.StatusTooManyRequests, "%v", err)
			span.SetStatus(codes.Error, "usage cap reached")
			return
		}
		if errors.Is(err, runview.ErrRunIDTaken) {
			// A conflict, not a malformed request: the id names a run in
			// any team, and the answer is the same for both.
			s.httpErrorFor(w, r, http.StatusConflict, "%v", err)
			span.SetStatus(codes.Error, "run id taken")
			return
		}
		if errors.Is(err, runview.ErrLaunchPinUnsupported) {
			// The run service owns the lane decision: a cloud server whose
			// service publishes nothing refuses the pin there, in the same
			// words as the mode refusal above, and the slot goes back.
			s.httpErrorCode(w, r, http.StatusBadRequest, launchPinUnsupportedErrorCode, "%s", launchPinUnsupportedSentence)
			span.SetStatus(codes.Error, "pin on a lane that cannot hold it")
			return
		}
		if errors.Is(err, runview.ErrProgramChanged) {
			// The bot is no longer the program the pin names: nothing was
			// compiled into a run, and the metered slot goes back above.
			s.httpErrorCode(w, r, http.StatusConflict, botSourceChangedErrorCode,
				"bot %q changed since the launch form read it: the %s tier now serves another program than the one the form shows — reload the form, check its fields and launch again", botID, spec.BotSourceTier)
			span.SetStatus(codes.Error, "bot source changed")
			return
		}
		if errors.Is(err, runview.ErrLaunchNotAdmitted) {
			// A source run's trust moved between the gate's read and the run
			// service's: nothing was published, and the same launch is judged
			// afresh on retry.
			s.httpErrorCode(w, r, http.StatusConflict, launchNotAdmittedErrorCode, "%s", err.Error())
			span.SetStatus(codes.Error, "launch not admitted")
			return
		}
		if errors.Is(err, bundle.ErrAuthorDocument) {
			s.httpErrorCode(w, r, http.StatusBadRequest, "author_document", "%v", err)
			span.SetStatus(codes.Error, "author document")
			return
		}
		if s.writeQueueOutageError(w, r, "launch", err) {
			span.RecordError(err)
			span.SetStatus(codes.Error, "retryable outage")
			return
		}
		if s.writeCredentialAtCapacityError(w, r, "launch", err) {
			span.SetStatus(codes.Error, "credential at capacity")
			return
		}
		if s.writeNoLLMCredentialError(w, r, "launch", err) {
			span.SetStatus(codes.Error, "no llm credential")
			return
		}
		s.httpErrorFor(w, r, http.StatusBadRequest, "launch: %v", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "launch failed")
		return
	}
	span.SetAttributes(attribute.String("iterion.run_id", res.RunID))
	// The status the launch path persisted the run in wins when it reports
	// one: the cloud publisher's queued, or the failed_resumable of a launch
	// it PARKED before publishing (a sealed credential at its hard
	// concurrency cap) — a CLI, a webhook or the studio must not be told the
	// run runs while it waits for a slot. The local path reports none: its
	// run starts in-process (running), or waits in the local pipeline-
	// concurrency queue (queued + position, so the studio doesn't claim
	// "running" for a pipeline still waiting for a slot).
	status := store.RunStatusRunning
	switch {
	case res.Status != "":
		status = res.Status
	case res.QueuePosition > 0:
		status = store.RunStatusQueued
	}
	w.WriteHeader(http.StatusAccepted)
	s.writeJSONFor(w, r, launchRunResponse{RunID: res.RunID, Status: string(status), QueuePosition: res.QueuePosition})
}

func (s *Server) handleResumeRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	// A resume re-enters the engine (node execution + budget/cost spend),
	// so it is a run launch for admission purposes: it passes the same
	// gate as handleLaunchRun (suspend, concurrency, rate, cost cap,
	// monthly quota — a resume consumes run budget like a launch), else
	// a capped org keeps executing in-flight work via operator/auto
	// resume. Super-admin bypasses.
	// The subject comes from the RUN, so the run is read first; its error is
	// answered after the gate, so a run this read cannot answer for is still
	// gated. That order hides nothing: run existence is not a secret on this
	// route (ADR-103) — on every authenticated request the run-by-id choke
	// point (run_scope.go) has already answered 404 for a run that is missing
	// or that the caller has no standing in, before this handler runs; under
	// DisableAuth the synthesized super-admin bypasses the gate, so the order
	// is moot there. Passing the subject matters in the direction nobody
	// expects: judged as ordinary work, a RESERVED bot faces the ceiling its
	// own reservation lowered, so resuming it by hand could be refused on the
	// band held for it — and where the reserves take a whole cap, no run could
	// be resumed at all. The automated twin (the retry sweeper) reads the same
	// doc and passes the same subject.
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	// A failure of a resume the gate admitted on its expected birth answers
	// run_origin_lost when the run behind the ID is no longer that birth
	// (writeActionFailure), whichever step refused it. Its load below stays
	// unbound (the subject and the source are resolved from it); Resume
	// verifies the run it re-enters against expect, and the upload promotion
	// is bound to the admitted run.
	origin := s.admittedAction(r, id)
	expect, ok := s.actionExpectation(w, r, origin)
	if !ok {
		return
	}
	var (
		gateMeta    *store.Run
		gateMetaErr = errors.New("run service unavailable")
		subj        launchSubject
	)
	// Nil in a degraded/local wiring — and the gate must still answer there,
	// so an unreadable run costs the subject, never the admission.
	// resumeLaunchSubject is the seam that carries the run's TRUST and, on
	// a fork run, the author subject the launch metered (decision 5): an
	// untrusted resume is metered on both counters again, and every arm of
	// the gate that would admit it unmetered refuses instead.
	if s.runs != nil {
		gateMeta, gateMetaErr = s.runs.LoadRunCtx(r.Context(), id)
		if gateMetaErr == nil && gateMeta != nil {
			subj = s.resumeLaunchSubject(gateMeta)
		}
	}
	adm, d := s.gateLaunch(r.Context(), subj)
	if d != nil {
		// The subject was read from the run behind the ID now: on a lost
		// origin the denial judged another run, and the loss is the answer.
		if s.writeActionFailure(w, r, origin, d.err()) {
			return
		}
		s.writeLaunchDenial(w, r, d)
		return
	}
	// Same rule as handleLaunchRun: the increment is the metering, so the
	// returns that precede the resume hand the unit back.
	runMayExist := false
	defer func() {
		if !runMayExist {
			adm.rollback(s.logger)
		}
	}()
	spanCtx, span := otel.Tracer(tracerName).Start(r.Context(), "iterion.api.resume_run",
		trace.WithAttributes(attribute.String("iterion.run_id", id)))
	defer span.End()
	var req resumeRunRequest
	if err := readJSON(r, &req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid request: %v", err)
		span.SetStatus(codes.Error, "invalid request")
		return
	}
	if req.CodemodeStore != nil {
		if field := ir.CodemodeBoundsNegativeField(&ir.CodemodeBounds{
			StoreEntries: req.CodemodeStore.StoreEntries, StoreBytes: req.CodemodeStore.StoreBytes,
		}); field != "" {
			s.httpErrorFor(w, r, http.StatusBadRequest, "codemode_store.%s: quota must be non-negative", field)
			span.SetStatus(codes.Error, "invalid codemode store quota")
			return
		}
	}

	// The budget ask is validated at admission, before any store access:
	// a malformed max_duration ("4 hours") would otherwise ride
	// RunMessage.Budget onto the queue, fail the runner's
	// applyBudgetOverrides on EVERY redelivery, and burn the delivery
	// budget into a DLQ park. Same gate as handleLaunchRun.
	budget := req.Budget.toOverrides()
	if budget != nil {
		if err := budget.Validate(); err != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "invalid budget: %v", err)
			span.SetStatus(codes.Error, "invalid budget")
			return
		}
	}
	// The run read for the gate's subject above, answered HERE: one load
	// serves both. Its persisted FilePath is the fallback when the body omits
	// one, and its TenantID scopes the resume's Mongo queries (see below).
	runMeta, err := gateMeta, gateMetaErr
	if err != nil {
		if s.writeActionFailure(w, r, origin, err) {
			span.SetStatus(codes.Error, "run origin lost")
			return
		}
		s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %v", err)
		span.SetStatus(codes.Error, "run not found")
		return
	}
	// Resolve file path: explicit body wins, falling back to the
	// FilePath persisted at launch.
	explicitFilePath := req.FilePath != nil
	var filePath string
	if explicitFilePath {
		filePath = *req.FilePath
	} else {
		filePath = runMeta.FilePath
	}
	// Shared with the retry sweeper so the automated resume resolves its
	// source exactly like this one (see resolveResumeSource).
	absPath, resolvedSource, resumeLB, pathErr := s.resolveResumeSourceWithFallback(
		r.Context(),
		runMeta.BotSourceTenant,
		filePath,
		req.Source,
		runMeta.WorkflowSource,
		!explicitFilePath,
		runMeta,
	)
	if pathErr != nil {
		// Resolved from the run read above: on a lost origin, another run's.
		if s.writeActionFailure(w, r, origin, pathErr) {
			span.SetStatus(codes.Error, "run origin lost")
			return
		}
		s.httpSourcePathError(w, r, pathErr, "%v")
		span.SetStatus(codes.Error, "resume source unresolvable")
		return
	}
	defer resumeLB.Cleanup()
	req.Source = resolvedSource
	timeout, err := parseTimeout(req.Timeout)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid timeout: %v", err)
		span.SetStatus(codes.Error, "invalid timeout")
		return
	}

	ctx := context.WithoutCancel(spanCtx)
	// Scope the resume to a tenant: Resume runs tenant-scoped store queries
	// (cloud Mongo) that panic without a tenant on the context — the HTTP
	// middleware authenticates the /api/runs route but does NOT stamp the store
	// tenant marker (unlike the /api/teams/{id}/… routes). Prefer the run's own
	// TenantID (the authoritative owner — a super-admin may resume a run in any
	// team); fall back to the caller's active team when the run has none, which
	// happens for a run orphaned before it ever executed (the runner stamps
	// TenantID at execution start, so a never-run queued/failed row can be
	// empty). Empty on a local single-tenant store → WithTenant no-ops.
	tenantID := runMeta.TenantID
	if tenantID == "" {
		if id, ok := auth.FromContext(r.Context()); ok {
			tenantID = id.TeamID
		}
	}
	ctx = store.WithTenant(ctx, tenantID)

	var codemodeBounds *ir.CodemodeBounds
	if quota := req.CodemodeStore; quota != nil && (quota.StoreEntries > 0 || quota.StoreBytes > 0) {
		codemodeBounds = &ir.CodemodeBounds{StoreEntries: quota.StoreEntries, StoreBytes: quota.StoreBytes}
	}

	// Promote any operator upload attached to this answer BEFORE handing
	// the answers to the engine: a `file` field must already be a
	// resolvable attachment by the time the resumed workflow renders a
	// prompt referencing it. Tenant-scoped (the store writes below need
	// the marker the line above stamps). A failure here is the
	// operator's problem to fix and retry — 400, run untouched, staging
	// intact.
	answers := req.Answers
	if len(req.Attachments) > 0 || hasUploadEnvelope(answers) {
		// Promotion consumes the staging, so a resume that Resume is
		// going to reject anyway must not get that far: the studio's
		// force-resume retry re-sends the SAME upload ids, and they
		// would already be gone. Only paid for on an upload-carrying
		// resume — it compiles the workflow a second time.
		pfSpec := runview.ResumeSpec{
			RunID:             id,
			FilePath:          absPath,
			Source:            req.Source,
			Answers:           answers,
			Force:             req.Force,
			AcceptScratchLoss: req.AcceptScratchLoss,
			CodemodeBounds:    codemodeBounds,
			Admitted:          gateAdmitted(subj, adm),
		}
		if resumeLB != nil {
			resumeLB.stampResumeBundle(&pfSpec)
		}
		if pfErr := s.runs.PreflightResume(ctx, pfSpec); pfErr != nil {
			span.RecordError(pfErr)
			if s.writeActionFailure(w, r, origin, pfErr) {
				span.SetStatus(codes.Error, "run origin lost")
				return
			}
			s.writeResumeError(w, r, pfErr)
			span.SetStatus(codes.Error, "resume preflight failed")
			return
		}
		pausedNode := ""
		if runMeta.Checkpoint != nil {
			pausedNode = runMeta.Checkpoint.PausedNodeID()
		}
		promoteCtx, ok := s.bindAction(w, r, origin, ctx)
		if !ok {
			span.SetStatus(codes.Error, "scope unavailable")
			return
		}
		promoted, promoteErr := s.promoteAnswerUploads(promoteCtx, id, pausedNode, answers, req.Attachments)
		if promoteErr != nil {
			span.RecordError(promoteErr)
			if s.writeActionFailure(w, r, origin, promoteErr) {
				span.SetStatus(codes.Error, "run origin lost")
				return
			}
			s.httpErrorFor(w, r, http.StatusBadRequest, "attach upload: %v", promoteErr)
			span.SetStatus(codes.Error, "attach upload failed")
			return
		}
		answers = promoted
	}

	resumeSpec := runview.ResumeSpec{
		RunID:             id,
		FilePath:          absPath,
		Source:            req.Source,
		Answers:           answers,
		Force:             req.Force,
		AcceptScratchLoss: req.AcceptScratchLoss,
		CodemodeBounds:    codemodeBounds,
		Timeout:           timeout,
		Budget:            budget,
		// What the gate above judged on the run it read: the run service
		// refuses the resume when the document it re-enters names another
		// trust or another fork author subject.
		Admitted:     gateAdmitted(subj, adm),
		ExpectOrigin: expect,
	}
	hostInputs, historyErr := s.assistantChatHostInputs(ctx, runMeta)
	if historyErr != nil {
		span.RecordError(historyErr)
		if s.writeActionFailure(w, r, origin, historyErr) {
			span.SetStatus(codes.Error, "run origin lost")
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "project assistant chat history: %v", historyErr)
		span.SetStatus(codes.Error, "chat history projection failed")
		return
	}
	resumeSpec.HostInputs = hostInputs
	if resumeLB != nil {
		resumeLB.stampResumeBundle(&resumeSpec)
	}
	// Past this statement the slot is spent unless the run service says
	// otherwise — see handleLaunchRun. A resume publish can report an error
	// after the runner already claimed the revision it published, and that is
	// one of the cases the callee reports.
	runMayExist = true
	res, err := s.runs.Resume(ctx, resumeSpec)
	if err != nil {
		// Same rule as the launch arm, and it subsumes the lost-resume race:
		// ErrRunNotResumable comes only from validateResumable, ahead of any
		// compile, spawn or publish, so it carries no marker and the unit goes
		// back. A parked gate has two legitimate resumers, so that race is
		// routine and must not meter the studio's own chat.
		if !runview.RunMayHaveStarted(err) {
			runMayExist = false
		}
		if s.writeActionFailure(w, r, origin, err) {
			span.RecordError(err)
			span.SetStatus(codes.Error, "run origin lost")
			return
		}
		if errors.Is(err, runtime.ErrServerDraining) {
			s.httpErrorFor(w, r, http.StatusServiceUnavailable, "server is draining: %v", err)
			span.SetStatus(codes.Error, "server draining")
			return
		}
		if errors.Is(err, bundle.ErrAuthorDocument) {
			s.httpErrorCode(w, r, http.StatusBadRequest, "author_document", "%v", err)
			span.SetStatus(codes.Error, "author document")
			return
		}
		s.writeResumeError(w, r, err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "resume failed")
		return
	}
	w.WriteHeader(http.StatusAccepted)
	s.writeJSONFor(w, r, launchRunResponse{RunID: res.RunID, Status: string(store.RunStatusRunning)})
}

// writeResumeError preserves the normal human-readable error response and
// adds a stable code for the resume failures the studio must ACT on rather
// than merely display: a scratch that does not travel (its own consent), a
// changed source (offer --force) and a run that is no longer parked
// (re-route to queue-message). A refusal that names its remedy answers it
// too (hint, also_needs_force), read from the error as every record of it is.
func (s *Server) writeResumeError(w http.ResponseWriter, r *http.Request, err error) {
	if s.writeQueueOutageError(w, r, "resume", err) {
		return
	}
	if s.writeNoLLMCredentialError(w, r, "resume", err) {
		return
	}
	if s.writeCredentialAtCapacityError(w, r, "resume", err) {
		return
	}
	status, code := http.StatusBadRequest, ""
	var rt *runtime.RuntimeError
	switch {
	case errors.As(err, &rt) && rt.Code == runtime.ErrCodeScratchNotPortable:
		code = scratchNotPortableErrorCode
	case runtime.IsWorkflowSourceChanged(err):
		code = workflowSourceChangedErrorCode
	case errors.Is(err, runtime.ErrArtifactContractUnavailable):
		status, code = http.StatusServiceUnavailable, artifactContractUnavailableErrorCode
	case errors.Is(err, runtime.ErrArtifactContractIncompatible):
		code = artifactContractIncompatibleErrorCode
	case errors.Is(err, runview.ErrRunNotResumable):
		status, code = http.StatusConflict, runNotResumableErrorCode
	case errors.Is(err, runview.ErrResumeNotAdmitted):
		status, code = http.StatusConflict, resumeNotAdmittedErrorCode
	}
	body := map[string]any{"error": fmt.Sprintf("resume: %v", err)}
	if code != "" {
		body["error_code"] = code
	}
	runtime.RemedyOf(err).Record(body)
	s.writeJSONError(w, r, status, body)
}

// writeCredentialAtCapacityError answers a resume the cloud publisher
// refused because a key the run sealed is full of other runs, or a pool entry
// it needs exists but is busy now (cloudpublisher.ErrCredentialAtCapacity):
// 429 with credentialAtCapacityErrorCode — the resume was refused before
// publishing and the run put back as it was, a parked run keeping its armed
// retry, which the sweeper asks again; any other is the caller's to resume
// once a slot frees. The answer the launch gate gives a concurrency cap, with
// the same remedy (wait, or free a slot). Shared by every HTTP surface that
// resumes a run — resume, answer-human, an async answer's auto-resume, a
// host event — so none answers the refusal as a server failure, and by the
// launch, which a busy pool entry refuses the same way. operation prefixes
// the error ("resume", "launch").
func (s *Server) writeCredentialAtCapacityError(w http.ResponseWriter, r *http.Request, operation string, err error) bool {
	if !errors.Is(err, cloudpublisher.ErrCredentialAtCapacity) {
		return false
	}
	s.writeJSONError(w, r, http.StatusTooManyRequests, map[string]any{
		"error":      fmt.Sprintf("%s: %v", operation, err),
		"error_code": credentialAtCapacityErrorCode,
	})
	return true
}

// writeNoLLMCredentialError answers a launch or resume the cloud publisher
// refused for want of an LLM credential (runview.ErrNoLLMCredential): 422 —
// the request is well-formed and the instance healthy; the same request
// succeeds once a credential is provisioned — with the stable code and the
// publisher's own sentence, which names the providers to provision.
func (s *Server) writeNoLLMCredentialError(w http.ResponseWriter, r *http.Request, operation string, err error) bool {
	if !errors.Is(err, runview.ErrNoLLMCredential) {
		return false
	}
	s.writeJSONError(w, r, http.StatusUnprocessableEntity, map[string]any{
		"error":      fmt.Sprintf("%s: %v", operation, err),
		"error_code": runview.NoLLMCredentialErrorCode,
	})
	return true
}

// retryableOutage is a launch or resume refusal the same request clears once
// a backend answers again, its stable code and retry verdict carried by the
// error itself: the queue that cannot accept the run
// (runview.QueueUnavailableError), the price-feed fold that cannot read a
// level (PriceFeedUnreadError). Its message is the one the caller reads.
type retryableOutage interface {
	error
	Code() string
	Retryable() bool
}

// writeQueueOutageError answers a retryable outage — 503 with its code and
// retryable — and is shared by launch and both resume error sites (upload
// preflight and publication). errors.As deliberately handles the wrapping
// and errors.Join shapes produced when queue publication and the
// compensating run-status update both fail.
func (s *Server) writeQueueOutageError(w http.ResponseWriter, r *http.Request, operation string, err error) bool {
	var outage retryableOutage
	if !errors.As(err, &outage) || !outage.Retryable() {
		return false
	}
	s.writeJSONError(w, r, http.StatusServiceUnavailable, map[string]any{
		"error":      fmt.Sprintf("%s: %v", operation, outage),
		"error_code": outage.Code(),
		"retryable":  true,
	})
	return true
}

// parseTimeout accepts an empty string (no timeout) or a Go duration
// string. Negative values are rejected.
func parseTimeout(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("timeout must not be negative")
	}
	return d, nil
}

// httpSourcePathError answers a workflow source the resolver refused. An
// author document named as the source carries its stable error_code, so a
// client tells that refusal from a bad path; anything else is the message
// under the caller's format. Launch and resume answer through this one
// function so the two doors cannot drift.
func (s *Server) httpSourcePathError(w http.ResponseWriter, r *http.Request, pathErr error, format string) {
	if errors.Is(pathErr, bundle.ErrAuthorDocument) {
		s.httpErrorCode(w, r, http.StatusBadRequest, "author_document", "%v", pathErr)
		return
	}
	s.httpErrorFor(w, r, http.StatusBadRequest, format, pathErr)
}
