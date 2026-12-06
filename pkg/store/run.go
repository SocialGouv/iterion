package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/SocialGouv/iterion/pkg/scripthost"
)

// ErrRunNotFound is the sentinel every RunStore.LoadRun implementation
// wraps when the requested run genuinely does not exist — as opposed to
// a transient store failure (outage, decode error, context deadline).
// Callers that must distinguish "the run is gone" from "the store is
// momentarily unreachable" test with errors.Is(err, ErrRunNotFound); a
// bare (unwrapped) error is treated as unknown/transient and must NOT be
// read as absence. The k8s sandbox reaper relies on this: it may only
// force-delete a run's sandbox + credential Secret when the run is
// provably gone, never on a store blip. The filesystem store additionally
// wraps os.ErrNotExist, so errors.Is(err, os.ErrNotExist) also holds there.
var ErrRunNotFound = errors.New("store: run not found")

// ErrRunConflict means the loaded version changed before a full-document save.
// Reload and reapply the intended edit; never retry the stale document.
var ErrRunConflict = errors.New("store: run changed since it was loaded")

// ErrRunDeleted marks a run that was DELIBERATELY deleted (DeleteRun
// left a durable tombstone). Distinct from ErrRunNotFound so late
// writers — a detached engine goroutine, a stale runner, a replayed
// message — get a hard, typed refusal instead of silently resurrecting
// the run by re-creating its directory / upserting its document. The
// HTTP layer maps it to 410 Gone.
var ErrRunDeleted = errors.New("store: run was deleted")

// RunAbsent reports whether a LoadRun error PROVES the run is gone —
// never came to exist (ErrRunNotFound), or was deliberately deleted and
// left a tombstone (ErrRunDeleted). Both mean "nothing is alive behind
// this id"; a bare error means the store is momentarily unreadable and
// must NOT be read as absence.
//
// It exists because the two sentinels are easy to half-handle: a caller
// that tests only ErrRunNotFound treats a deleted run as a transient
// read failure and conserves forever — which for the claim watchdog is a
// card stuck under a dead owner's claim with no exit. Every authority
// that resolves a card's recorded run answers this question the same
// way, or one bricks the card the other would free.
func RunAbsent(err error) bool {
	return errors.Is(err, ErrRunNotFound) || errors.Is(err, ErrRunDeleted)
}

// ErrRunNotDeletable marks a delete refused on lifecycle grounds — the
// run exists and is ALIVE. Typed so the HTTP layer can answer 409
// instead of 404: a refusal made in the name of "the tombstone is proof
// of absence" must not itself answer with the HTTP proof of absence.
var ErrRunNotDeletable = errors.New("run is not deletable")

// RunDeletable is the ONE lifecycle guard on deleting a run, crossed by
// every delete authority (runview.DeleteRunCtx behind the HTTP handler
// and the MCP tool, `iterion runs prune`). A run that is not TERMINAL is
// refused: the delete tombstone is read everywhere as PROOF the run is
// gone (the board launch authorities admit a fresh run on it), so
// deleting a running/queued/paused run would mint a live sibling while
// the engine goroutine keeps burning.
func RunDeletable(r *Run) error {
	if r == nil {
		return fmt.Errorf("%w: no run record", ErrRunNotDeletable)
	}
	if !r.Status.IsTerminal() {
		return fmt.Errorf("%w: run %s is %s — cancel it first: a delete tombstone reads as proof of absence and would let a second run launch on the same work", ErrRunNotDeletable, r.ID, r.Status)
	}
	return nil
}

// ---------------------------------------------------------------------------
// RunStatus — lifecycle state of a run
// ---------------------------------------------------------------------------

// RunStatus represents the current state of a run.
type RunStatus string

const (
	RunStatusRunning            RunStatus = "running"
	RunStatusPausedWaitingHuman RunStatus = "paused_waiting_human"
	// RunStatusPausedOperator is set when an operator requested a soft
	// pause via the studio Pause button or POST /api/runs/{id}/pause.
	// Distinct from paused_waiting_human (no pending Interaction record),
	// resumes via the same checkpoint machinery as cancelled runs.
	RunStatusPausedOperator  RunStatus = "paused_operator"
	RunStatusFinished        RunStatus = "finished"
	RunStatusFailed          RunStatus = "failed"
	RunStatusFailedResumable RunStatus = "failed_resumable"
	RunStatusCancelled       RunStatus = "cancelled"
	// RunStatusQueued is set on cloud-mode runs that have been submitted
	// to the NATS queue but not yet picked up by a runner pod. Local
	// runs never observe this state — they transition straight to
	// running on Engine.Run(). See cloud-ready plan §A, §F (T-03).
	RunStatusQueued RunStatus = "queued"
)

// IsTerminal returns true when the run has reached a state it cannot
// leave without operator action. Polling consumers (cloud-mode shard
// dispatchers, the studio's run list, etc.) stop refreshing once
// IsTerminal is true. `failed_resumable` is terminal in this sense
// even though the run can be resumed — the resume produces a new
// observable status transition.
func (s RunStatus) IsTerminal() bool {
	switch s {
	case RunStatusFinished, RunStatusFailed, RunStatusFailedResumable, RunStatusCancelled:
		return true
	default:
		return false
	}
}

// IsPaused returns true for the dormant-but-resumable statuses —
// parked on a human gate or an operator pause. The run is neither
// running nor terminal; a resume continues it in place.
func (s RunStatus) IsPaused() bool {
	return s == RunStatusPausedWaitingHuman || s == RunStatusPausedOperator
}

// watchDeliverableStatuses are the statuses in which a run will consume a
// queued message soon — running drains between turns, paused-for-human
// drains on resume — i.e. the runs a watched-card transition or an assistant
// veille can be delivered to. One list, read by the store queries
// (ListDeliverableWatchers) and by the server's deliverability check, so the
// two can never disagree on who gets a notification.
var watchDeliverableStatuses = []RunStatus{RunStatusRunning, RunStatusPausedWaitingHuman}

// WatchDeliverableStatuses returns the statuses a watched-card notification
// can be delivered to, as a fresh slice: a store query embeds it in its
// filter, and no caller may re-point that filter for the whole process.
func WatchDeliverableStatuses() []RunStatus {
	return append([]RunStatus(nil), watchDeliverableStatuses...)
}

// WatchDeliverable reports whether a run in this status is one of
// WatchDeliverableStatuses.
func (s RunStatus) WatchDeliverable() bool {
	for _, d := range watchDeliverableStatuses {
		if s == d {
			return true
		}
	}
	return false
}

// RunEndReason is the typed WHY a run ENDED, persisted on the run doc beside
// FailureCode. It is the protocol between the surface that ends a run and the
// surfaces that must recognise the ending — above all the runner admission,
// which drops a redelivery for a run whose pull request is gone.
//
// It exists because run.Error cannot be that protocol: it is a human message,
// wrapped by the cancel path as "<message> (was <status>: <prior>)", quoted on
// the run list, on board cards and inside the merge-gate synthetic status. Any
// rewording, translation or truncation of a message read by a strings.Contains
// would silently disarm the check that reads it.
//
// The message is DERIVED from the reason (Message below), so a writer states
// the reason alone and the two can never disagree.
type RunEndReason string

const (
	// RunEndReasonOperator: a human asked for the run to stop.
	RunEndReasonOperator RunEndReason = "operator"
	// RunEndReasonPRClosed: the stop-on-close webhook lane ended the run
	// because its pull request was closed or merged. The runner admission
	// drops every redelivery for such a run — including one carrying an
	// explicit resume: nothing the review would say can matter now, and
	// continuing burns provider quota on a diff no one will merge.
	RunEndReasonPRClosed RunEndReason = "pr_closed"
	// RunEndReasonPRRequeued: the merge queue took the pull request back,
	// so the auto-heal run has nothing left to carry.
	RunEndReasonPRRequeued RunEndReason = "pr_requeued"
	// RunEndReasonSuperseded: a newer delivery for the same subject
	// replaced this run.
	RunEndReasonSuperseded RunEndReason = "superseded"
)

// RunTrust says who wrote the code in a run's workspace. It rides the run
// document, not the launching surface, because the decisions it governs are
// taken again long after the launch: a resume and a usage-window retry
// re-resolve credentials from the stored run, and a forked child inherits its
// parent's repository target.
//
// It is deliberately a named string rather than a bool so a third class can
// be added later — and so the predicate every enforcement site calls is
// Trusted(), which admits ONE value and refuses everything else. A future
// RunTrust therefore has to state its own policy instead of inheriting the
// trusted one by being unrecognised.
type RunTrust string

const (
	// RunTrustDefault is the zero value: the workspace is the operator's own
	// checkout, or a repository the tenant controls. Every run written before
	// this field existed decodes to it, which is what those runs are.
	RunTrustDefault RunTrust = ""
	// RunTrustFork marks a workspace whose content was authored by someone
	// outside the tenant — today, the head of a fork pull request served by
	// the opt-in fork review lane. It WITHDRAWS, wherever it is read:
	// the forge publish grant (no status, no review, no comment), the
	// tenant's workflow/generic secrets (no forge_token in the run's
	// credential bundle, hence none written into the workspace's git
	// credential store), the tenant's bound connector connections for any
	// MUTATING `action:` operation (refused where the credential is produced,
	// pkg/connection's resolution; reads still resolve, which is what a review
	// lane needs), and any mutating bot. It does NOT withdraw the LLM
	// credential: the lane's whole purpose is to produce a review, and its
	// spend is bounded by the per-author budget instead. And it withdraws
	// every host capability the workflow declares (HostCapabilities): no
	// board, no run store, no watch — said per node
	// (workspace_trust_withdrawal).
	RunTrustFork RunTrust = "fork"
)

// Trusted is the predicate EVERY enforcement site calls, and it admits
// exactly one value. Written this way round on purpose: the negative form
// (`t == RunTrustFork`) would read an unknown value — a document written by a
// newer replica mid-rollout, a hand-edited row — as trusted and hand it the
// publish grant and the tenant's secrets. `if !run.Trust.Trusted()` withdraws
// for "fork" AND for anything this binary does not recognise, which is the
// only safe answer to "I do not know who wrote this code".
func (t RunTrust) Trusted() bool { return t == RunTrustDefault }

// AmbientLLMRefused reports whether a run of this trust refuses the
// launcher's ambient LLM credentials — the pod environment's vendor keys and
// gateway, which are the deployment's money (ADR-162 decision 7): every
// untrusted run, an unrecognised trust included, spends only the credentials
// sealed for it. It is the ONE predicate both carriers of the refusal read:
// the publisher's stamp on the sealed bundle (RunBundle.AmbientLLMRefused)
// and the runner's derivation from the queue message's trust, which holds
// when the publisher sealed no bundle at all.
func (t RunTrust) AmbientLLMRefused() bool { return !t.Trusted() }

// HostCapabilities is the one answer to "which of the host capabilities a
// workflow declares (`capabilities:`) does a run of this trust hold".
//
// A capability reaches the TENANT's state beyond the workspace — its board, its
// run store, the watch fan-out — and a card or a run is where a prompt injected
// into an outsider's code would go to outlive the run: a board card names a bot
// and the bot args it launches with. So a workspace its tenant did not write
// holds none of them. The refusal is the whole declared list, not a family: a
// capability this binary does not know yet is withdrawn with the rest, until
// someone decides it is safe to hand an outsider's code.
//
// held is never nil on the untrusted side, so a caller that reads nil as
// "inherit the workflow's list" cannot mistake the refusal for an absence.
func (t RunTrust) HostCapabilities(declared []string) (held, withdrawn []string) {
	if t.Trusted() {
		return declared, nil
	}
	return []string{}, append([]string(nil), declared...)
}

// Lowest is the less trusted of two provenances: the untrusted one when either
// is (t first), the trusted default only when both are. A run that learns its
// provenance from two sources — its own launch and the run it was launched
// from — holds the lower.
func (t RunTrust) Lowest(other RunTrust) RunTrust {
	if !t.Trusted() {
		return t
	}
	return other
}

// ErrChildParentUnreadable refuses a run launched from another whose document
// cannot be read: CreateChildRun's parent, a launch's parent_run_id.
//
// Typed because it is a refusal with a policy behind it, not an I/O accident.
// A child executes in what its parent produced — the parent's workspace, a
// shard of its files — so its provenance is the parent's; an unreadable parent
// is an UNKNOWN provenance, and unknown never resolves to trusted. The wrapped
// error says which case it was: a parent that does not exist, one in another
// tenant (the read is tenant-scoped), a store failure.
var ErrChildParentUnreadable = errors.New("store: the parent run cannot be read, so the child cannot inherit its workspace provenance")

// ChildTrustFromParent gives a child run the workspace provenance of the run
// that spawned it: its Trust, and the commit its admission pinned.
//
// A sub-bot executes in its parent's workspace — every local runner hands the
// child the parent's WorkDir — so a child born with an empty Trust under an
// untrusted parent would run the parent's checkout with every floor off. The
// stores stamp it at creation (CreateChildRun) because the store is the one
// place every launcher of a child crosses.
func ChildTrustFromParent(child, parent *Run) {
	if child == nil || parent == nil {
		return
	}
	InheritTrustAndAuthor(child, parent)
	child.RepoSHAExpected = parent.RepoSHAExpected
}

// InheritTrustAndAuthor gives a run built from another the two facts it
// inherits whatever workspace it lands in: who wrote the code it executes
// (Trust) and whose per-contributor bound pays for it (ForkAuthorSubject,
// ADR-162 decision 5). It is the ONE carrier of both, so neither travels
// without the other: a child reading untrusted with no subject is refused on
// every gated resume (no author to meter) and skips the runner's second
// charge on every ungated one. Every constructor of a run from a parent run
// calls it — CreateChildRun through ChildTrustFromParent, and runview's Fork,
// which places the commit pin itself (only the arm that re-clones has a fetch
// for the pin to certify).
func InheritTrustAndAuthor(child, parent *Run) {
	if child == nil || parent == nil {
		return
	}
	child.Trust = parent.Trust
	// The child's spend is its author's spend: a sub-bot or a fork of a fork
	// run charges the SAME per-contributor bound (decision 5's subject rides
	// the document), not a fresh one the child would meter on nothing.
	child.ForkAuthorSubject = parent.ForkAuthorSubject
}

// IsFork names the one untrusted class this binary knows, for the sites that
// must WORD a refusal or pick a lane rather than withhold a capability.
// Never use it to gate a capability — Trusted() is that predicate.
func (t RunTrust) IsFork() bool { return t == RunTrustFork }

// Message is the human sentence a reason writes into run.Error — what the run
// list, the board cards and the merge-gate synthetic status quote. An unknown
// or empty reason reads as a bare "cancelled": an automated stop that cannot
// name itself must not sign an operator's name to its own decision.
func (r RunEndReason) Message() string {
	switch r {
	case RunEndReasonOperator:
		return "cancelled by user"
	case RunEndReasonPRClosed:
		return "pull request closed or merged — nothing left to review"
	case RunEndReasonPRRequeued:
		return "pull request re-entered the merge queue — the heal has nothing left to carry"
	case RunEndReasonSuperseded:
		return "superseded by a newer delivery for the same subject"
	default:
		return "cancelled"
	}
}

// IsPRClosedCancel reports whether run.Error carries the PR-closed message.
// It is the MIGRATION reader, for run documents written before EndReason
// existed and which therefore say why in prose alone; a run carrying the typed
// reason is recognised by that field. Empty string → false.
func IsPRClosedCancel(runError string) bool {
	return runError != "" && strings.Contains(runError, RunEndReasonPRClosed.Message())
}

// EndedBecausePRClosed answers the admission's question over BOTH carriers:
// the typed reason on the doc, and — for a document written before the field
// existed — the message it wrapped. One predicate, so a caller cannot honour
// half the answer.
func EndedBecausePRClosed(r *Run) bool {
	if r == nil {
		return false
	}
	return r.EndReason == RunEndReasonPRClosed || IsPRClosedCancel(r.Error)
}

// IsResumable reports whether a run's STATUS admits `iterion resume`. It is
// the single authority for that question, and it lives on the type because
// the question was previously answered by hand in several packages — which
// diverged: the bot-facing run_get omitted `cancelled` while the engine's own
// gate accepted it, so an assistant reading that tool truthfully reported a
// cancelled run as unresumable and told the operator a door was closed that
// was open. `cancelled` preserves a checkpoint unlike `failed`; a successful
// rewind parks in paused_operator instead, but cancellation remains resumable
// for an interrupted operator.
//
// Status is a necessary condition, not a sufficient one: resuming a run
// parked on a human gate still requires answers, and a changed workflow
// source still requires --force. Those are the caller's checks; this is only
// "is this status one that can come back".
func (s RunStatus) IsResumable() bool {
	return s.IsPaused() || s == RunStatusFailedResumable || s == RunStatusCancelled
}

// ---------------------------------------------------------------------------
// Run — top-level run metadata persisted in run.json
// ---------------------------------------------------------------------------

// RunFormatVersion is the current version of the persisted run.json format.
// Bump this when making breaking changes to the Run struct.
const RunFormatVersion = 1

// The bot-resolution tiers a launch can be served by, persisted on
// Run.BotSourceTier. The vocabulary lives here, next to the field, so the
// resolver that produces it and the publisher that stores it cannot drift.
const (
	// BotSourceTierTeam — the launching team's own botsource row (a fork
	// authored in the studio editor, or a bot only that team has).
	BotSourceTierTeam = "team"
	// BotSourceTierPlatform — a deployment-wide override under the
	// reserved platform sentinel tenant.
	BotSourceTierPlatform = "platform"
	// BotSourceTierBaked — the catalog baked into the image.
	BotSourceTierBaked = "baked"
)

// ServedByStoredBot reports whether this run's bundle came from a botsource
// ROW — a team bot or a platform override — rather than from a file on the
// pod. It is the question every caller that needs the bot's CURRENT source
// has to ask, because for a stored row there is none on this filesystem:
// resolveWorkflowPath answers with the baked catalog twin.
//
// It reads BOTH fields, and that is the whole point of having it. Their
// empty values disagree: BotSourceTier is empty for a launch that predates
// the stamp as well as for a loose .bot, while BotSourceTenant is set for
// exactly the stored rows. A guard on the tier alone therefore misses every
// pre-stamp stored run — measured, on a rewind --auto that then diffed a team
// bot against the baked twin, landed on the ENTRY node and tombstoned all
// four executed nodes' artifacts, reporting auto_targeted true.
func (r *Run) ServedByStoredBot() bool {
	if r == nil {
		return false
	}
	switch r.BotSourceTier {
	case BotSourceTierTeam, BotSourceTierPlatform:
		return true
	case BotSourceTierBaked:
		// Explicitly the image's own catalog: on the filesystem by
		// definition, whatever a stale tenant stamp beside it might say.
		return false
	}
	return r.BotSourceTenant != ""
}

// The credential-resolution tiers a run can be FUNDED by, persisted on
// Run.CredentialTiers. Same rule as the bot tiers above: the vocabulary
// lives beside the field, so the publisher that computes it and the log
// line an operator already greps cannot drift apart.
//
// These are the publisher's own five tiers, not credusage.Tier's four —
// that package merges a tenant's key and its subscription into "team",
// because it meters money and the two spend the same tenant's budget.
// Here they stay apart, because the question is who to TALK to when a run
// is refused, and a dead API key and a shut forfait window are two
// different conversations.
const (
	// CredentialTierBYOK — an API key the run's own tenant stored.
	CredentialTierBYOK = "byok"
	// CredentialTierOAuthForfait — a subscription the run's own tenant or
	// its user connected.
	CredentialTierOAuthForfait = "oauth-forfait"
	// CredentialTierOrg — the parent org's shared credential, lent to the
	// teams its CredentialAudience admits.
	CredentialTierOrg = "org"
	// CredentialTierPool — a contributor's credential lent through the
	// mutualised pool: the spend is the DONOR's.
	CredentialTierPool = "pool"
	// CredentialTierPlatform — the deployment's own DB-backed fallback.
	CredentialTierPlatform = "platform"
)

// Run is the top-level metadata for a single workflow invocation.
//
// bson tags mirror the json tags exactly (same snake_case names) so a
// future Mongo backend can encode/decode against the same struct
// without a parallel BSON struct. The cloud-only fields documented in
// plan §D.1 (queued_at, started_at, runner_id, repo_url, repo_sha,
// queue_msg_id, version) live on Run when they appear; pure
// filesystem callers leave them zero and they round-trip as `null`
// in BSON without breaking the JSON shape.
// RunModelOverride is one persisted launch-time model/backend override
// rule: the node selector (id / glob / kind / "*") plus whatever it
// pins. Mirror of the launch request's override entries, kept on the
// run so the studio can show "launched with model X on backend Y"
// after the fact — the overrides otherwise ride only the transient
// launch request, not the persisted record.
type RunModelOverride struct {
	Selector string `json:"selector" bson:"selector"`
	Backend  string `json:"backend,omitempty" bson:"backend,omitempty"`
	Model    string `json:"model,omitempty" bson:"model,omitempty"`
	Provider string `json:"provider,omitempty" bson:"provider,omitempty"`
	Effort   string `json:"effort,omitempty" bson:"effort,omitempty"`
}

// RunFallbackEntry is one persisted stage of the launch's run-level
// fallback chain — the doc twin of queue.RunFallbackEntry.
type RunFallbackEntry struct {
	Backend  string `json:"backend,omitempty" bson:"backend,omitempty"`
	Model    string `json:"model,omitempty" bson:"model,omitempty"`
	Provider string `json:"provider,omitempty" bson:"provider,omitempty"`
}

// RunLLMRouteOverride is the wire twin of llmroute.Override on the run
// snapshot: one resolved per-node override cell-set, per selector. Kept
// store-local so pkg/store stays importable from pkg/llmroute's own drift
// tests (they reach pkg/secrets, which reaches pkg/store).
type RunLLMRouteOverride struct {
	Selector string `json:"selector" bson:"selector"`
	Backend  string `json:"backend,omitempty" bson:"backend,omitempty"`
	Model    string `json:"model,omitempty" bson:"model,omitempty"`
	Provider string `json:"provider,omitempty" bson:"provider,omitempty"`
	Effort   string `json:"effort,omitempty" bson:"effort,omitempty"`
}

// RunFallback is the ordered persisted chain. New JSON and BSON documents
// encode it as an array; both decoders also promote the legacy single-object
// representation to a one-stage chain.
type RunFallback []RunFallbackEntry

func (f *RunFallback) UnmarshalJSON(data []byte) error {
	raw := bytes.TrimSpace(data)
	if len(raw) == 0 {
		return fmt.Errorf("store: empty fallback JSON")
	}
	switch raw[0] {
	case 'n':
		if !bytes.Equal(raw, []byte("null")) {
			return fmt.Errorf("store: invalid fallback JSON %q", raw)
		}
		*f = nil
		return nil
	case '[':
		var entries []RunFallbackEntry
		if err := json.Unmarshal(raw, &entries); err != nil {
			return fmt.Errorf("store: decode fallback chain: %w", err)
		}
		*f = entries
		return nil
	case '{':
		var entry RunFallbackEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return fmt.Errorf("store: decode legacy fallback: %w", err)
		}
		*f = []RunFallbackEntry{entry}
		return nil
	default:
		return fmt.Errorf("store: fallback must be an object or array")
	}
}

// UnmarshalBSONValue keeps legacy single-route run documents readable while
// the canonical representation is an array.
func (f *RunFallback) UnmarshalBSONValue(typ byte, data []byte) error {
	switch bson.Type(typ) {
	case bson.TypeNull:
		*f = nil
		return nil
	case bson.TypeArray:
		var entries []RunFallbackEntry
		if err := bson.UnmarshalValue(bson.Type(typ), data, &entries); err != nil {
			return fmt.Errorf("store: decode BSON fallback chain: %w", err)
		}
		*f = entries
		return nil
	case bson.TypeEmbeddedDocument:
		var entry RunFallbackEntry
		if err := bson.UnmarshalValue(bson.Type(typ), data, &entry); err != nil {
			return fmt.Errorf("store: decode legacy BSON fallback: %w", err)
		}
		*f = []RunFallbackEntry{entry}
		return nil
	default:
		return fmt.Errorf("store: BSON fallback must be an object or array, got %s", bson.Type(typ))
	}
}

// NodeServed is the (backend, model) that actually served one LLM node.
// Last write wins per node_id — a loop's last pass is what a finished
// run.json reports; the event stream is the full history.
//
// Model is the provider-reported effective model, distinct from
// DeclaredModel (the workflow `model:` / launch override the node
// asked for). They diverge on a fallback chain, an env override
// (ANTHROPIC_MODEL), or a third-party proxy. Empty Model means the
// backend did not report one — DeclaredModel is then the only hint,
// not a substitute for what ran.
type NodeServed struct {
	Backend       string `json:"backend" bson:"backend"`
	Model         string `json:"model,omitempty" bson:"model,omitempty"`
	DeclaredModel string `json:"declared_model,omitempty" bson:"declared_model,omitempty"`
	// Provider is the provider of the route that SERVED — the chain
	// element's resolved hint, or the spec prefix's pin on claw ("zai" for
	// `anthropic/glm-*`). The selected route is provider AND model bound
	// together (#2772): the model alone cannot say whose endpoint answered
	// (a claude id and a glm id are both anthropic-wire), and the route is
	// the unit a `fallbacks:` entry declares. Empty when the route deferred
	// to the wire's default precedence — the fingerprint then names what
	// held it, for the backends that report one.
	Provider        string `json:"provider,omitempty" bson:"provider,omitempty"`
	ContextWindow   int    `json:"context_window,omitempty" bson:"context_window,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty" bson:"max_output_tokens,omitempty"`
	// Fingerprint is the provider fingerprint the backend reported for the
	// session behind this record ("anthropic-oauth", "facade:<slot>:<base url>",
	// …). A model id alone cannot tell that an Anthropic-shaped facade
	// answered a claude id with whatever it aliases it to; the fingerprint
	// can. It names the route that SERVED on a success and the one that
	// was ATTEMPTED on a failure that still reported a model — the same
	// reading as Model beside it, and last-write-wins with it. Empty when
	// the backend reports none (claw and the CLI-agent backends report no
	// fingerprint), so empty is "route unknown", never "not a facade".
	Fingerprint string `json:"fingerprint,omitempty" bson:"fingerprint,omitempty"`
}

// RunBudget is the EFFECTIVE budget cap set captured at launch — the
// workflow's `budget:` block after recipe/preset/CLI overrides AND (in
// cloud) the platform ceiling clamp, snapshotted onto the run so the
// studio Overview can draw budget meters with a stable denominator
// instead of re-deriving caps from budget_warning events. A zero field
// means "no cap on this dimension" (per the runtime's SharedBudget
// convention); nil (the whole pointer) means the workflow declared no
// budget and no overrides were applied. Display-only, like
// RunModelOverride — the live enforcement reads the runtime's
// SharedBudget, never this record. MaxDuration is kept as a Go duration
// string ("30m") — the source of truth — so the frontend parses it and
// no lossy ms conversion happens at the wire boundary.
type RunBudget struct {
	MaxCostUSD          float64 `json:"max_cost_usd,omitempty" bson:"max_cost_usd,omitempty"`
	MaxTokens           int     `json:"max_tokens,omitempty" bson:"max_tokens,omitempty"`
	WarnTokens          int     `json:"warn_tokens,omitempty" bson:"warn_tokens,omitempty"`
	MaxIterations       int     `json:"max_iterations,omitempty" bson:"max_iterations,omitempty"`
	MaxDuration         string  `json:"max_duration,omitempty" bson:"max_duration,omitempty"`
	MaxParallelBranches int     `json:"max_parallel_branches,omitempty" bson:"max_parallel_branches,omitempty"`
}

// RunBudgetOverrides is the operator's launch-time budget ask, persisted
// verbatim so the resume path can replay it — the budget counterpart of
// ModelOverrides ("replayed from the run doc, the single source the
// launch stamped"). Distinct from RunBudget, which is the EFFECTIVE
// resolved cap set the runtime snapshots for display: that one is
// display-only by contract, this one is the replay source. It matters
// because cloud resumes are often unattended (usage-window auto-retries),
// so no operator is present to re-state the override — a resume that
// dropped it silently fell back to the workflow's own cap. Mesure : un
// run posé avec max_duration 8h, parqué par le cap puis repris, est mort
// à 14407s/14400s pendant que son doc affichait 8h. Nil = the launch
// declared no override. No CapImposed field: that marker is a product of
// the grant clamp, recomputed against the CURRENT grant on every
// publication, never a declaration.
type RunBudgetOverrides struct {
	MaxCostUSD          float64 `json:"max_cost_usd,omitempty" bson:"max_cost_usd,omitempty"`
	MaxTokens           int     `json:"max_tokens,omitempty" bson:"max_tokens,omitempty"`
	MaxDuration         string  `json:"max_duration,omitempty" bson:"max_duration,omitempty"`
	MaxIterations       int     `json:"max_iterations,omitempty" bson:"max_iterations,omitempty"`
	MaxParallelBranches int     `json:"max_parallel_branches,omitempty" bson:"max_parallel_branches,omitempty"`
	UnlimitedWorkflow   bool    `json:"unlimited_workflow,omitempty" bson:"unlimited_workflow,omitempty"`
}

// RunBudgetRaises is the live-steering (raise_budget) counterpart of
// RunBudget: the ABSOLUTE caps granted mid-run, persisted so resume
// re-applies them (raise-only) over the workflow's declared budget.
// Zero fields were never raised.
type RunBudgetRaises struct {
	MaxCostUSD    float64 `json:"max_cost_usd,omitempty" bson:"max_cost_usd,omitempty"`
	MaxTokens     int     `json:"max_tokens,omitempty" bson:"max_tokens,omitempty"`
	MaxIterations int     `json:"max_iterations,omitempty" bson:"max_iterations,omitempty"`
	MaxDuration   string  `json:"max_duration,omitempty" bson:"max_duration,omitempty"`
}

// RunRetryPolicy is the launch-time snapshot of the effective retry
// contract (pkg/retrypolicy), plus where each field came from. The
// provenance map is not decoration: a four-layer chain is undebuggable
// without it, and "why is this run waiting 8 days" must be answerable
// without replaying the launch.
type RunRetryPolicy struct {
	UsageWindow string `json:"usage_window,omitempty" bson:"usage_window,omitempty"`
	MaxAttempts int    `json:"max_attempts,omitempty" bson:"max_attempts,omitempty"`
	MaxWait     string `json:"max_wait,omitempty" bson:"max_wait,omitempty"`
	Jitter      string `json:"jitter,omitempty" bson:"jitter,omitempty"`
	// Sources maps each field name to the layer that won it
	// ("run_override", "schedule", "bot", "env", "default",
	// "platform_ceiling").
	Sources map[string]string `json:"sources,omitempty" bson:"sources,omitempty"`
}

// RunLLMRoutePolicy is the launch-time snapshot of the effective
// adaptive-routing policy (pkg/llmroute), plus where each field came from —
// the RunRetryPolicy shape, for the same reason: the provenance map is not
// decoration, and "why did this run route to X" must be answerable without
// replaying the launch. PairOrder carries the wire spelling
// ("claude_code+claude_forfait").
type RunLLMRoutePolicy struct {
	PairOrder []string `json:"pair_order,omitempty" bson:"pair_order,omitempty"`
	// Triggers is never omitempty: an empty list is an ANSWER (the
	// platform ceiling pruned everything the winner named — "never
	// switch"), not an absence, and omitempty would erase it into
	// "inherit" on the way back.
	Triggers         []string `json:"triggers" bson:"triggers"`
	RefusedPinnedKey string   `json:"refused_pinned_key,omitempty" bson:"refused_pinned_key,omitempty"`
	Strict           bool     `json:"strict,omitempty" bson:"strict,omitempty"`
	// ModelClasses carries the RESOLVED model_classes overrides (the
	// entry-wise fold) — the crossings' class targets on this run. The
	// shipped table is NOT materialized here: nil means the shipped
	// cells (the consumer substitutes them), so a snapshot that named no
	// override stays a snapshot that named no override.
	ModelClasses map[string]map[string]string `json:"model_classes,omitempty" bson:"model_classes,omitempty"`
	// CrossHarness is the resolved cross-harness posture ("off" once
	// normalized — the delivery-1 refusal stands under it).
	CrossHarness string `json:"cross_harness,omitempty" bson:"cross_harness,omitempty"`
	// Overrides carries the RESOLVED override cells the policy levels
	// pinned, entry-wise per (selector, field) cell: the provenance half
	// of "why did this node run claw" — Sources names the level, this
	// names the cell. The executor never reads it: the launch folded these
	// cells under the run's model_overrides, and the folded list is what
	// the run replays. A wire twin of llmroute.Override rather than the
	// type itself: this package must stay importable from pkg/llmroute's
	// own drift tests, which reach pkg/secrets → pkg/store.
	Overrides []RunLLMRouteOverride `json:"overrides,omitempty" bson:"overrides,omitempty"`
	// Providers is the resolved provider allowlist (the tenant's
	// credential-routing vocabulary), with its winning level in Sources.
	// Nil = no level set one.
	Providers []string `json:"providers,omitempty" bson:"providers,omitempty"`
	// Sources maps each field name to the layer that won it ("platform",
	// "env", "default", "platform_ceiling", or "<level>_lock" when a lock
	// pinned the field to the default).
	Sources map[string]string `json:"sources,omitempty" bson:"sources,omitempty"`
}

// RunPoolAttachment is the launch-time snapshot of the resolved pool
// attachment (ADR-164) — a wire twin of credpool.Strategy, for the same
// reason RunLLMRouteOverride mirrors llmroute.Override: this package must
// stay importable from pkg/credpool's own tests, which reach pkg/store.
//
// NIL on the run doc = no attachment resolved anywhere in the fold — the
// run keeps today's behavior byte for byte (the legacy audience pools, the
// empty-bundle tier, the door). NON-NIL with an empty PoolID is the
// resolved-DISABLED answer: a level wrote Enabled=false and the fold stops
// there — no pool serves this run, attached or legacy. NON-NIL with a
// PoolID names the one pool that serves it, under the frozen strategy; the
// ENTRY choice re-resolves per attempt (the broker's supersede machinery
// arbitrates per-attempt leases inside the same frozen pool).
type RunPoolAttachment struct {
	PoolID string `json:"pool_id" bson:"pool_id"`
	// ScopeID is the scope whose attachment resolved ("platform",
	// "org:<id>", "team:<id>", "bot:<team>/<bot>", "binding:<source>") —
	// the provenance the borrower-side draw caps book against (the att:
	// ledger row names it). Empty for the disabled answer.
	ScopeID  string          `json:"scope_id,omitempty" bson:"scope_id,omitempty"`
	Strategy RunPoolStrategy `json:"strategy" bson:"strategy"`
	// Limits are the attachment's borrower-side draw caps, frozen so the
	// walk enforces exactly what the scope's record said at launch. Zero
	// fields = uncapped axes.
	Limits RunPoolDrawLimits `json:"limits" bson:"limits"`
}

// RunPoolDrawLimits is the frozen borrower-cap pair (credpool.DrawLimits's
// wire twin).
type RunPoolDrawLimits struct {
	MaxRunsPerDay int     `json:"max_runs_per_day,omitempty" bson:"max_runs_per_day,omitempty"`
	MaxUSDPerDay  float64 `json:"max_usd_per_day,omitempty" bson:"max_usd_per_day,omitempty"`
}

// RunPoolStrategy is the frozen fallback policy. Triggers is never
// omitempty: the frozen list is the EFFECTIVE one (defaults and the
// platform ceiling applied) — an empty list is the answer "never
// pre-empt", not an absence.
type RunPoolStrategy struct {
	Mode      string   `json:"mode,omitempty" bson:"mode,omitempty"`
	MarginPct *float64 `json:"margin_pct,omitempty" bson:"margin_pct,omitempty"`
	Triggers  []string `json:"triggers" bson:"triggers"`
	ResetHold bool     `json:"reset_hold,omitempty" bson:"reset_hold,omitempty"`
}

// ProviderAllowlist is the run's frozen providers list (ADR-129 §5) exactly
// as the launch stamped it — nil on a nil policy or one that named no list:
// no allowlist is in force. Nil-safe, so every lane (the cloud publisher,
// the cloud runner, the in-process lane and its resume) reads it through
// the one method.
func (p *RunLLMRoutePolicy) ProviderAllowlist() []string {
	if p == nil {
		return nil
	}
	return p.Providers
}

// RetryReasonUsageWindow is the failure class a usage-window park writes to
// RunRetryState.Reason. One constant because it is a FILTER term in both
// stores' probe scans and the discriminator every reader of a usage park
// keys on (UsageParkWall): a second spelling would silently make a parked
// run invisible to the pass that probes it.
const RetryReasonUsageWindow = "usage_window"

// RetryReasonCredSlot is the failure class of a park on a credential's hard
// concurrency cap (FailureCredSlotWait). The wait ends when a run holding a
// slot ends, which names no instant: the sweeper asks again on a cadence of
// its own, and the probe pass — keyed on RetryReasonUsageWindow — never
// pulls such a row forward for a provider wall it is not waiting on.
const RetryReasonCredSlot = "cred_slot"

// RunRetryState is the live retry bookkeeping for a run whose failure is
// waiting on a provider quota window to reopen.
//
// Attempts is MONOTONIC over the run's whole lifetime and is never reset:
// it is the anti-loop bound, so a run that trips the window on three
// separate resumes has spent three of its attempts. RetryAfter is unset
// (nil) once a sweeper claims the retry, which is what makes the claim a
// compare-and-swap: two replicas cannot both win it.
type RunRetryState struct {
	// RetryAfter is when the run becomes eligible for an automatic
	// resume. Nil = nothing armed (never armed, already claimed, or
	// deliberately abandoned).
	RetryAfter *time.Time `json:"retry_after,omitempty" bson:"retry_after,omitempty"`
	// ScheduledAt anchors max_wait across circuit deferrals. ScheduleRunRetry
	// resets it for each paid attempt; DelayRunRetry deliberately preserves it
	// so a repeatedly extended shared circuit cannot postpone one run forever.
	ScheduledAt *time.Time `json:"scheduled_at,omitempty" bson:"scheduled_at,omitempty"`
	// Reason names the failure class that armed this retry
	// ("usage_window").
	Reason string `json:"reason,omitempty" bson:"reason,omitempty"`
	// Code is the RuntimeError code that armed it
	// ("USAGE_LIMIT_BLOCKED").
	Code string `json:"code,omitempty" bson:"code,omitempty"`
	// Attempts counts retries armed for this run, ever.
	Attempts int `json:"attempts,omitempty" bson:"attempts,omitempty"`
	// LastError records why the most recent automatic resume did not
	// happen (admission denied, unresolvable source, a Resume error), so
	// a run that stops retrying says why instead of going quiet.
	LastError string `json:"last_error,omitempty" bson:"last_error,omitempty"`
	// ClaimedAt stamps when a sweeper last took the retry.
	ClaimedAt *time.Time `json:"claimed_at,omitempty" bson:"claimed_at,omitempty"`
	// ProbeFrom is the instant the provider announced, kept aside while a
	// pull-forward probe holds RetryAfter at "now". Non-nil IS the probe
	// marker: it says the current RetryAfter is a probe's guess and not the
	// provider's wall, so the arming that follows the probe's re-failure
	// spends no attempt and the announced instant can be put back. The
	// first arming after a probe consumes it.
	//
	// Distinct from Wall, which is durable: this one is the live claim "a
	// probe is in flight on this row", and the two expire differently.
	//
	// Read it through AnnouncedProbeFrom (the wall) or ProbeInFlight (who
	// pays), never bare: the two questions expire differently, and one
	// accessor answering both got each of them wrong in turn.
	ProbeFrom *time.Time `json:"probe_from,omitempty" bson:"probe_from,omitempty"`
	// ProbeCount bounds the probes taken on ONE provider wall: a forfait
	// nobody resets must stop being probed and simply wait. Reset by an
	// arming that MOVES Wall and by nothing else — not by a probe's own
	// re-arming, and not by a charged park that re-states the wall the row
	// is already on. A counter either of those could reset would bound
	// nothing: it would price one wall at max_attempts × budget.
	ProbeCount int `json:"probe_count,omitempty" bson:"probe_count,omitempty"`
	// LastProbeAt paces the probes: one per probe floor on this ROW,
	// whatever the sweeper's own cadence and whatever the wall.
	//
	// The pace is the row's and NO arming clears it — not even one that moves
	// the wall. The probe scan's pace term treats an absent stamp as "never
	// probed" (ListRunsForRetryProbe), so an arming that cleared it made the
	// row eligible on the sweeper's next pass instead of one floor later:
	// a provider whose refusal re-dates its window on every reading was then
	// pulled once a minute, free of attempts, with no bound left. The budget
	// above is the wall's; this is the row's.
	LastProbeAt *time.Time `json:"last_probe_at,omitempty" bson:"last_probe_at,omitempty"`
	// Wall is the instant the wait this row is on is expected to end: the
	// one the provider's refusal named, or — when it named none — the
	// bounded guess the park fell back to. It is the UNIT of a usage park.
	//
	// It carries none of the policy's arithmetic and none of the deployment's:
	// a probe's pull, the shared circuit's deferral and the jitter all move
	// RetryAfter and leave this alone, and unlike the probe marker it is not
	// consumed by the arming that settles a probe. So it is the fact every
	// reader that must tell "the same wait, said again" from "a new wall"
	// keys on — the user notification's episode, the operator alert's, the
	// pull request's pause notice, and the probe ledger above.
	//
	// Absent on a row armed before this field existed. The first arming after
	// that writes it and clears NOTHING: a row that never carried a wall is
	// not a row whose wall moved, and the probe ledger it carries (ProbeCount
	// predates this field, so a spent budget is reachable) belongs to the
	// wait it is already on.
	Wall *time.Time `json:"wall,omitempty" bson:"wall,omitempty"`
	// WallCredentials are the credentials the attempt that met this wait's
	// wall sealed (Run.CredFingerprints as the PAID arming read it): the
	// credential window the wait belongs to (CredentialWindow), which the
	// sweeper probes once for every run parked on it.
	//
	// Copied by the paid arming, in the arming's own update, and written by
	// nothing else: a pull, a free re-arm, a delay and a clear all keep it.
	// Run.CredFingerprints itself cannot be the key — every resume re-stamps
	// it, so a probe's canary whose re-resolution sealed another set (the
	// next pool slot, an empty resolution) left its own window, which then
	// lost its pace, its outstanding probe and its probe budget and pulled a
	// second canary within the hour. Absent on a row armed before this
	// field: such a wait names no credential window, and waits for its own.
	WallCredentials []string `json:"wall_credentials,omitempty" bson:"wall_credentials,omitempty"`
	// ReleasedBy names the run whose probe of this wait's credential window
	// got past the wall, when THAT answer is what pulled this row forward
	// (RunRetryStore.ReleaseRunRetry) — empty on a probe's own pull. It
	// qualifies the marker: written beside ProbeFrom by the release and
	// consumed with it by every write that consumes the marker, so it says
	// nothing once ProbeFrom is gone. Read it through Released.
	//
	// A release is not a probe. A probe is a guess the preflight is expected
	// to refuse, so a resume that never reached the provider stands down to
	// the announced instant and its admission is handed back; a release
	// follows an answer that the wall fell, so it is expected to succeed — a
	// transient refusal of its resume comes back on the ordinary backoff,
	// free, and the window no longer holds it. Only the runner's
	// meets-the-wall-again path treats both alike: either re-arms free on the
	// announced instant (ProbeInFlight).
	ReleasedBy string `json:"released_by,omitempty" bson:"released_by,omitempty"`
	// ProbeAnsweredAt is the instant the runner saw the wall this row's
	// marker sets aside fall: in an attempt that followed the pull, a model
	// call booked on one of the wall's credentials (WallCredentials) was
	// served — it spent tokens or money on that credential
	// (RunProbeAnswerStore.AnswerRunProbe). It is the answer a probe of the
	// credential window gives — the canary's, or a released run's — and the
	// one the sweeper releases the window's other waits on: a fact the
	// runner records, never one inferred from the run's status or from how
	// long ago it was pulled. A run that started late, ran on another
	// credential or was held behind a cap answers nothing.
	//
	// It qualifies the marker like ReleasedBy: written only while ProbeFrom
	// is held, consumed with it by every write that consumes it.
	ProbeAnsweredAt *time.Time `json:"probe_answered_at,omitempty" bson:"probe_answered_at,omitempty"`
}

// Released reports a row pulled forward on its credential window's answer
// (ReleasedBy) whose set-aside wall is still ahead — the wait the window no
// longer holds (retrypolicy.UsageWindowNotBefore), whose transient refusal
// comes back on the ordinary backoff instead of the announced instant, and
// whose resume is metered like any launch. Nil-safe.
func (s *RunRetryState) Released(now time.Time) bool {
	return s.AnnouncedProbeFrom(now) != nil && s.ReleasedBy != ""
}

// SpeculativeProbeInFlight is ProbeInFlight for a probe's OWN pull: the
// resume the preflight is expected to refuse, which nobody meters. A
// release's resume is in flight too (its re-park is free), but it is expected
// to succeed and is metered like any launch. Nil-safe.
func (s *RunRetryState) SpeculativeProbeInFlight(now time.Time) bool {
	return s.ProbeInFlight(now) && s.ReleasedBy == ""
}

// CredentialWindow is the credential-window key of the wait this row is on
// (UsageWindowCredential of WallCredentials), empty when the row names none.
// Nil-safe.
func (s *RunRetryState) CredentialWindow() string {
	if s == nil {
		return ""
	}
	return UsageWindowCredential(s.WallCredentials)
}

// UsageWall is the instant the wait this row is on ends, or the zero time when
// the row carries none (never armed, or armed before the field existed).
func (s *RunRetryState) UsageWall() time.Time {
	if s == nil || s.Wall == nil {
		return time.Time{}
	}
	return s.Wall.UTC()
}

// UsageParkWall is the provider wall a run is PARKED on — the one fact a user
// notification, an operator alert or a pull-request notice about a usage park
// is about, and the episode key each of them dedups on.
//
// Zero when the run is not parked on such a wall, which every one of those
// readers has to tell apart from "parked on a wall nobody named": a run that
// has left failed_resumable, a wait armed for another reason, a retry nothing
// has armed (abandoned, exhausted, or claimed and cleared), and a row from
// before the wall was persisted. Those keep the per-transition episode, where
// "the run failed" is the honest message.
func UsageParkWall(status RunStatus, rs *RunRetryState) time.Time {
	if status != RunStatusFailedResumable || rs == nil || rs.RetryAfter == nil {
		return time.Time{}
	}
	if rs.Reason != RetryReasonUsageWindow {
		return time.Time{}
	}
	return rs.UsageWall()
}

// UsageWallUnannounced reports that the wall this row waits on has not yet
// been named where the run's pull request can see it — so the park firing a
// notice now is the one that OPENED this wall, and the only one that has
// anything to add.
//
// The evidence is the wall's own probe ledger, and it is evidence because the
// ledger belongs to the wall: the only write that clears ProbeCount is an
// arming that MOVES Wall, and the only write that raises it is a pull of THIS
// wall. So an empty ledger on an armed usage park means no pass has probed
// this wall yet, which is true of exactly the park that opened it — a probe's
// re-park and a charged park that re-states the same instant both find it
// non-empty, and a probed refusal that names a DIFFERENT instant moves the
// wall, empties the ledger, and speaks.
//
// A reader comparing walls itself would race the sweeper's pull; the
// comparison belongs to the arming, which makes it in one update.
func (s *RunRetryState) UsageWallUnannounced() bool {
	return s != nil && s.ProbeCount == 0
}

// UsageParkWall is UsageParkWall for a loaded run document.
func (r *Run) UsageParkWall() time.Time {
	if r == nil {
		return time.Time{}
	}
	return UsageParkWall(r.Status, r.RetryState)
}

// ProbeMarkerTTL bounds how long after a pull the probe it started can still
// be the execution that is talking: one sweep tick to claim and publish the
// resume, the claim lease (10 minutes) if the first pod died, and the pod's
// own start and preflight — rounded up to the probe pace's own default floor.
//
// It bounds the PAYMENT question only (ProbeInFlight), never the wall
// (AnnouncedProbeFrom), which is what makes both errors mild and says which
// they are: too short charges a genuinely probed park one attempt and meters
// its resume — max_attempts of each per run — but that park restores the SAME
// announced instant, so it moves no Wall: it opens no second probe budget, it
// leaves the pace where the pull left it, and it says nothing new on the pull
// request the run gates (pkg/server.noticeGatePausedForRetry reads the same
// per-wall ledger). The announced instant survives either way, so the run
// still waits on its wall, and a circuit-delayed probe is the case that
// reaches all of it. Too long gives one later park the probe's free treatment
// within the hour that follows a pull. The greppable escape hatch is the pass
// itself — ITERION_RETRY_PROBE_BUDGET=0 writes no marker at all.
const ProbeMarkerTTL = time.Hour

// AnnouncedProbeFrom is the WALL question: which instant did a pull-forward
// probe set aside, while that instant is still ahead of now. It belongs to the
// ROW and not to whoever pays for the next arming — it is the only DATED fact
// the row has about its wall, so a refusal that names no instant of its own
// must never overwrite it, however long ago the pull was. Nil state, no
// marker, or a marker already behind us all answer nil: the instant IS the
// wait, and once it is behind us there is nothing left to hold aside.
func (s *RunRetryState) AnnouncedProbeFrom(now time.Time) *time.Time {
	if s == nil || s.ProbeFrom == nil || !s.ProbeFrom.After(now) {
		return nil
	}
	return s.ProbeFrom
}

// ProbeInFlight is the PAYMENT question: is the execution now talking the one
// a probe pulled forward, so its refusal costs nothing and nobody owes an
// attempt, a monthly quota unit or a notice for it.
//
// The marker outlives the resume it was written for by design — ClearRunRetry
// keeps it so the pod that parks can read it — and only an arming deletes it.
// A probe-driven resume that never parks (it succeeded, its pod was evicted,
// it failed for an unrelated reason) therefore leaves it on the row for good,
// and a LATER park, which is nobody's probe, would take the whole free
// treatment: uncharged, uncounted, unfed to the shared circuit and silent on
// the pull request, for as long as the announced instant stays ahead — six
// more days on a weekly reset probed on day one. The announced instant does
// not bound this question; the age of the PULL does.
//
// A marker with no LastProbeAt answers no: PullRunRetry writes the pair in one
// update, so the age of a pull is never unknown in production, and the safe
// answer to "is someone else paying for this park" is always "no".
func (s *RunRetryState) ProbeInFlight(now time.Time) bool {
	if s.AnnouncedProbeFrom(now) == nil {
		return false
	}
	return s.LastProbeAt != nil && s.LastProbeAt.After(now.Add(-ProbeMarkerTTL))
}

// OutputCorrectionEpisode is the durable ledger for bounded schema-output
// correction.  An episode belongs to one node execution and survives a
// process restart/resume, so a watcher cannot accidentally turn an invalid
// output into an unbounded model-correction loop.
//
// Attempts is the number of correction calls already made.  The fingerprints
// make the no-progress guard explicit: if the same invalid payload produces
// the same violation twice, the runtime stops immediately even when budget
// remains. Status is one of active, succeeded, exhausted, unchanged or
// spend_blocked. A spend-blocked episode is reconsidered after an operator
// raises the run budget; it does not consume another correction attempt by
// itself.
type OutputCorrectionEpisode struct {
	Generation               string                        `json:"generation,omitempty" bson:"generation,omitempty"`
	Revision                 int64                         `json:"revision,omitempty" bson:"revision,omitempty"`
	LedgerKey                string                        `json:"ledger_key,omitempty" bson:"ledger_key,omitempty"`
	Reservations             []OutputCorrectionReservation `json:"reservations,omitempty" bson:"reservations,omitempty"`
	Usage                    OutputCorrectionUsage         `json:"usage,omitempty" bson:"usage,omitempty"`
	TerminalKind             string                        `json:"terminal_kind,omitempty" bson:"terminal_kind,omitempty"`
	Cause                    *OutputCorrectionCause        `json:"cause,omitempty" bson:"cause,omitempty"`
	EpisodeID                string                        `json:"episode_id,omitempty" bson:"episode_id,omitempty"`
	InvocationID             string                        `json:"invocation_id,omitempty" bson:"invocation_id,omitempty"`
	NodeID                   string                        `json:"node_id,omitempty" bson:"node_id,omitempty"`
	Budget                   int                           `json:"budget,omitempty" bson:"budget,omitempty"`
	Attempts                 int                           `json:"attempts,omitempty" bson:"attempts,omitempty"`
	Status                   string                        `json:"status,omitempty" bson:"status,omitempty"`
	InputFingerprint         string                        `json:"input_fingerprint,omitempty" bson:"input_fingerprint,omitempty"`
	LastOutputFingerprint    string                        `json:"last_output_fingerprint,omitempty" bson:"last_output_fingerprint,omitempty"`
	LastViolationFingerprint string                        `json:"last_violation_fingerprint,omitempty" bson:"last_violation_fingerprint,omitempty"`
	LastError                string                        `json:"last_error,omitempty" bson:"last_error,omitempty"`
	StartedAt                time.Time                     `json:"started_at,omitempty" bson:"started_at,omitempty"`
	UpdatedAt                time.Time                     `json:"updated_at,omitempty" bson:"updated_at,omitempty"`
	RetiredAt                *time.Time                    `json:"retired_at,omitempty" bson:"retired_at,omitempty"`
	RetiredReason            string                        `json:"retired_reason,omitempty" bson:"retired_reason,omitempty"`
}

// WatcherCursor is the durable anti-loop cursor for a supervisor/watch
// instance. It records the last progress sample and evaluation/action window
// so a watcher restart cannot immediately re-evaluate the same unchanged
// evidence and enqueue the same correction again.
type WatcherCursor struct {
	WatcherID               string     `json:"watcher_id,omitempty" bson:"watcher_id,omitempty"`
	LastProgressFingerprint string     `json:"last_progress_fingerprint,omitempty" bson:"last_progress_fingerprint,omitempty"`
	LastProgressAt          time.Time  `json:"last_progress_at,omitempty" bson:"last_progress_at,omitempty"`
	LastEvaluationAt        *time.Time `json:"last_evaluation_at,omitempty" bson:"last_evaluation_at,omitempty"`
	LastAction              string     `json:"last_action,omitempty" bson:"last_action,omitempty"`
	LastTriggerFingerprint  string     `json:"last_trigger_fingerprint,omitempty" bson:"last_trigger_fingerprint,omitempty"`
	NextEvaluationAt        *time.Time `json:"next_evaluation_at,omitempty" bson:"next_evaluation_at,omitempty"`
	ConsecutiveNoProgress   int        `json:"consecutive_no_progress,omitempty" bson:"consecutive_no_progress,omitempty"`
	// ProgressSequence advances on each semantic transition in the observed
	// event stream. Replayed copies of one event retain the sequence, while an
	// A-B-A recurrence gets a fresh trigger identity even though A's payload is
	// byte-for-byte identical.
	ProgressSequence int `json:"progress_sequence,omitempty" bson:"progress_sequence,omitempty"`
	// InterventionSequence advances only after a steering message is accepted.
	InterventionSequence int `json:"intervention_sequence,omitempty" bson:"intervention_sequence,omitempty"`
	// PendingIntervention* reserves the exact delivery identity before the
	// message is inserted. If the process dies after insertion but before the
	// cursor is finalized, the next coordinator reuses the same ID and the
	// inbox's insert-once contract turns the replay into a no-op.
	PendingInterventionID       string    `json:"pending_intervention_id,omitempty" bson:"pending_intervention_id,omitempty"`
	PendingInterventionTrigger  string    `json:"pending_intervention_trigger,omitempty" bson:"pending_intervention_trigger,omitempty"`
	PendingInterventionSequence int       `json:"pending_intervention_sequence,omitempty" bson:"pending_intervention_sequence,omitempty"`
	UpdatedAt                   time.Time `json:"updated_at,omitempty" bson:"updated_at,omitempty"`
}

// RunCredStamp is what one credential resolution leaves on the run
// document: the audit identities of the credentials it sealed, the capacity
// subjects those credentials draw on, and when the earliest credential it
// passed over reopens. Written as a unit — at launch on the in-memory
// document, at resume through RunStore.SetRunCredStamp — so the facts always
// describe the same resolution.
type RunCredStamp struct {
	// Fingerprints replaces Run.CredFingerprints wholesale; nil or empty
	// clears it (a re-resolution that sealed nothing holds no slot).
	Fingerprints []string
	// CapacitySubjects replaces Run.CapacitySubjects wholesale, on the same
	// terms: a re-resolution that sealed no gateway key holds no gateway
	// slot.
	CapacitySubjects []string
	// CapacityStamped says the resolution read CapacitySubjects off the
	// bundle it sealed, so that an empty list says the run seals no gateway
	// key. It replaces Run.CapacityStampedFor: the marker of this stamp's
	// two lists when true (CapacityStampedFor), cleared when false.
	CapacityStamped bool
	// Tiers replaces Run.CredentialTiers wholesale, on the same terms.
	Tiers []string
	// SkippedReopensAt replaces Run.SkippedCredReopensAt; nil clears it.
	SkippedReopensAt *time.Time
}

// Apply writes the stamp on an in-memory run document, every field of the
// unit at once, and clears the model-idle marker (a re-stamp is a fresh
// attempt). The launch path and the filesystem twin of SetRunCredStamp both
// write through it, so a field added to the stamp reaches both or neither;
// the Mongo twin writes the same fields as one update.
func (s RunCredStamp) Apply(r *Run) {
	r.CredFingerprints = s.Fingerprints
	r.CapacitySubjects = s.CapacitySubjects
	r.CapacityStampedFor = s.CapacityStampedFor()
	r.CredentialTiers = s.Tiers
	r.SkippedCredReopensAt = s.SkippedReopensAt
	r.LLMIdleSince = nil
}

// CapacityStampedFor is the Run.CapacityStampedFor value this stamp writes:
// CapacityStampDigest of its fingerprints and subjects when its resolution
// read the subjects (CapacityStamped), "" — the field cleared — otherwise.
// Both twins of SetRunCredStamp write it through here.
func (s RunCredStamp) CapacityStampedFor() string {
	if !s.CapacityStamped {
		return ""
	}
	return CapacityStampDigest(s.Fingerprints, s.CapacitySubjects)
}

// CapacityStampDigest is the marker of a stamp that read its capacity
// subjects (Run.CapacityStampedFor): a digest of the stamp's fingerprints and
// subjects, each list sorted and each value length-prefixed, so the order a
// store keeps does not change it and no value can pass for its neighbours or
// for the other list's. Never empty, the empty stamp's included: a resolution
// that sealed nothing read its subjects too.
func CapacityStampDigest(fingerprints, subjects []string) string {
	h := sha256.New()
	for _, list := range [][]string{fingerprints, subjects} {
		for _, v := range slices.Sorted(slices.Values(list)) {
			fmt.Fprintf(h, "%d:%s,", len(v), v)
		}
		fmt.Fprint(h, ";")
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// CapacitySubjectsRead reports whether r's CapacitySubjects are exactly the
// gateways its latest resolution sealed a key on, an empty list meaning none:
// the latest stamp read them off its bundle, and its marker
// (CapacityStampedFor) still qualifies the fingerprints and subjects on the
// document. False on a run whose latest stamp was written without the
// subjects, and on one a writer that does not know the marker re-stamped —
// its empty CapacitySubjects then says nothing about the gateway it dials,
// and the gateway status route reads its host off its key row, or counts it
// unresolved.
func (r *Run) CapacitySubjectsRead() bool {
	if r == nil || r.CapacityStampedFor == "" {
		return false
	}
	return r.CapacityStampedFor == CapacityStampDigest(r.CredFingerprints, r.CapacitySubjects)
}

// RunContentBoundary identifies the tenant gateway credential a run is
// funded through (ADR-131). Frozen on the run at launch and replayed by
// every resume/fork lane exactly as frozen, never re-derived.
type RunContentBoundary struct {
	// Kind names the credential class that funds the run.
	Kind string `json:"kind" bson:"kind"`
	// KeyID is the id of the gateway key row the launch sealed: under
	// team_gateway the key that answered, under own_keys a key sealed for a
	// route the launch could not decide. Empty when the launch sealed no
	// gateway key — a replay then seals none.
	KeyID string `json:"key_id,omitempty" bson:"key_id,omitempty"`
	// GatewayHost is the canonical host of the tenant gateway serving
	// the key, recorded beside KeyID.
	GatewayHost string `json:"gateway_host,omitempty" bson:"gateway_host,omitempty"`
}

// TeamGateway reports whether the boundary holds the run to its team's
// gateway (ContentBoundaryTeamGateway). Nil-safe: an unstamped run is not.
func (b *RunContentBoundary) TeamGateway() bool {
	return b != nil && b.Kind == ContentBoundaryTeamGateway
}

// The content boundary kinds.
const (
	// ContentBoundaryTeamGateway stamps a run whose LLM spend is funded by
	// the tenant team's gateway credential.
	ContentBoundaryTeamGateway = "team_gateway"
	// ContentBoundaryOwnKeys stamps a run funded by keys of its own.
	ContentBoundaryOwnKeys = "own_keys"
)

type Run struct {
	InitialUsageReservations map[string]OutputCorrectionReservation `json:"initial_usage_reservations,omitempty" bson:"initial_usage_reservations,omitempty"`
	UsageSessionMarks        map[string]float64                     `json:"usage_session_marks,omitempty" bson:"usage_session_marks,omitempty"`

	// BirthID identifies one durable birth, independently of execution claims.
	// The store assigns it once; metadata and pause/resume preserve it. Empty
	// means a historical row without an established birth identity.
	BirthID string `json:"birth_id,omitempty" bson:"birth_id,omitempty"`

	// DataProtocol selects payload ownership independently of numeric format.
	// Zero is historical; incarnation storage remains unavailable until all
	// backend payload domains have qualified the new protocol.
	DataProtocol RunDataProtocol `json:"data_protocol,omitempty" bson:"data_protocol,omitempty"`

	// ExecutionEpoch is store-owned and assigned at birth. Empty is legacy,
	// never a grant. Claims, status changes and queue publications renew it;
	// metadata preserves it, including an existing legacy absence.
	ExecutionEpoch string `json:"execution_epoch,omitempty" bson:"execution_epoch,omitempty"`
	FormatVersion  int    `json:"format_version" bson:"format_version"`
	ID             string `json:"id" bson:"_id"`
	// ExecutionContext is the versioned launch contract. It is optional so
	// runs written before the reliability contract remain readable and keep
	// their legacy behaviour on resume.
	ExecutionContext *ExecutionContext `json:"execution_context,omitempty" bson:"execution_context,omitempty"`
	// Admission records the last pre-execution decision. It is written before
	// attachment promotion, workspace setup or any model call.
	Admission *AdmissionDecision `json:"admission,omitempty" bson:"admission,omitempty"`
	// Name is a deterministic, human-friendly label derived from
	// (file_path + run_id) at run creation. Display-only — the
	// canonical identifier remains ID. Empty for runs persisted
	// before this field existed; surfaces should fall back to
	// WorkflowName in that case.
	Name string `json:"name,omitempty" bson:"name,omitempty"`
	// ParentRunID, ShardIndex, ShardCount, ShardLabel are set on child
	// runs spawned by a parent workflow via `iterion __scan-shards`
	// (see docs/security-bots-distributed.md). Empty / zero for root
	// runs. The studio surfaces parent/child relationships via these
	// fields; aggregation is by polling children's terminal status.
	ParentRunID string `json:"parent_run_id,omitempty" bson:"parent_run_id,omitempty"`

	// PinnedProviders are the provider names some resolved route of this
	// run NAMES — a node's `provider:` chain, a launch-time provider
	// override, a `provider/model` prefix, a fallback route — sorted,
	// lower-cased, restricted to the vocabulary the publisher can fund.
	// It lets a pinned facade provider be funded at the org and platform
	// tiers even when another slot already fills its wire family
	// (cloudpublisher fillFromOrg / fillFromPlatform).
	//
	// LAUNCH-FROZEN, unlike CredFingerprints below: stamped once by the
	// launch that derived it, replayed from here by every resume — the
	// same replay-from-the-doc doctrine as ModelOverrides and Fallback.
	// A resume re-resolves its source, so re-deriving would let a source
	// that moved between launch and resume change which credentials the
	// run is granted: a funding decision taken from a program the launch
	// never approved.
	//
	// Empty means "nothing pinned, or a run that predates this field":
	// the tiers then fill one credential per wire family exactly as
	// before. It is a LOWER BOUND, never a claim of completeness — a
	// route the walk cannot resolve (a subbot's inner nodes, an `auto`
	// hint, a `{{vars.…}}` provider) contributes nothing, so the slot it
	// would have needed stays unfillable and its node is refused by name.
	// That is the safe direction: a missing pin costs a loud refusal, an
	// invented one would hand a run a credential nobody asked for.
	PinnedProviders []string `json:"pinned_providers,omitempty" bson:"pinned_providers,omitempty"`

	// CredFingerprints are the stable audit identities of the credentials
	// the publisher sealed for this run (API-key and OAuth fingerprints —
	// never secrets). Stamped at launch and RE-stamped at every resume,
	// because re-resolution may pick different credentials. The per-key
	// concurrency meter (secrets.ApiKey.MaxConcurrentRuns) counts alive
	// runs through this field.
	CredFingerprints []string `json:"cred_fingerprints,omitempty" bson:"cred_fingerprints,omitempty"`
	// CapacitySubjects name the shared capacities the run's sealed
	// credentials draw on, beyond each credential's own: `gw:<host>` for a
	// gateway every team's key reaches (GatewayCapacitySubject). Written
	// only through RunCredStamp, with CredFingerprints, as one unit, and
	// counted by the same predicate (SpendsCredential), so the run-admission
	// ledger (CredSlotStore) holds, adopts and evicts a subject's holders on
	// the rules it applies to a key's. The ledger reads it as a set: the
	// stores keep the order the stamp gives. Every resolution that seals a
	// gateway key stamps its subject, read from the sealed bundle's two
	// channels at launch and at every resume (cloudpublisher
	// capacitySubjectsOf); no admission reserves one, so the field feeds the
	// gateway readings (iterion_gateway_alive_runs, the gateway status
	// route) and changes no admission.
	//
	// A field of its own, never folded into CredFingerprints: the run
	// snapshot, a usage wait's wall credentials and the credential walk
	// read those as the identities of credentials, and a subject is none.
	CapacitySubjects []string `json:"capacity_subjects,omitempty" bson:"capacity_subjects,omitempty"`
	// CapacityStampedFor marks the stamp whose resolution read the capacity
	// subjects off the bundle it sealed (RunCredStamp.CapacityStamped;
	// cloudpublisher's always does): the CapacityStampDigest of the
	// CredFingerprints and CapacitySubjects it wrote, empty when the latest
	// stamp did not read them. Written only through RunCredStamp, with the
	// two lists it qualifies; read only through CapacitySubjectsRead.
	//
	// A digest of the pair rather than a flag, because a writer that does not
	// know the field leaves it in place while it rewrites the stamp: a T1 or
	// pre-T1 replica's SetRunCredStamp, during a rolling deploy, writes new
	// fingerprints and clears (T1) or keeps (pre-T1) the subjects. The digest
	// then no longer matches the lists on the document, and the marker reads
	// unset — a flag would go on saying that a cleared list was read.
	CapacityStampedFor string `json:"capacity_stamped_for,omitempty" bson:"capacity_stamped_for,omitempty"`
	// CredentialTiers names which resolution tiers funded this run
	// (CredentialTier* above), sorted and deduplicated. Stamped with
	// CredFingerprints, as one unit, at launch and at every resume —
	// a resume can be funded by a different tier than the launch, and a
	// field recording only the first answer would be worse than none.
	//
	// PLURAL because a run is: one attempt can spend a team forfait on its
	// implementer and the platform's codex key on its plan review, and a
	// single "the tier" would have to pick one and be wrong about the
	// other. It carries no slot names — CredFingerprints does not either,
	// and the pair answers the operator's question ("who funded this, who
	// do I talk to") without becoming a second copy of the publisher's
	// GRANTED log line.
	CredentialTiers []string `json:"credential_tiers,omitempty" bson:"credential_tiers,omitempty"`
	// SkippedCredReopensAt is the earliest instant a credential the
	// resolution PASSED OVER reopens — a refused window's reset, a reached
	// cap's reset — or nil when nothing usable was skipped. Stamped with
	// CredFingerprints at launch and re-stamped at every resume. The
	// usage-window retry arms on the earlier of the failed credential's
	// reset and this: a run that parked on the platform forfait's Monday
	// reset comes back the same afternoon, when the team key it was
	// refused only on the five-hour window reopens.
	SkippedCredReopensAt *time.Time `json:"skipped_cred_reopens_at,omitempty" bson:"skipped_cred_reopens_at,omitempty"`
	// LLMIdleSince is set while the run executes NO model-calling node —
	// the last one finished at this instant and none has started since —
	// and nil while one is running, while the run is queued, or before its
	// first model call. Observability (the run views show it): the per-key
	// concurrency cap counts an idle run like a spending one, because a
	// slot lent out during tool-only work has no path back when the next
	// model node starts (SpendsCredential). Cleared by every credential
	// re-stamp (a resumed attempt starts over) and toggled by the runner at
	// each model node's start and finish.
	LLMIdleSince *time.Time `json:"llm_idle_since,omitempty" bson:"llm_idle_since,omitempty"`
	// CredAdmissionPending is set by a resume's flip to queued
	// (QueuedFlipper.FlipToQueued) and cleared once that resume's
	// credential-slot admission has decided (CredSlotStore.
	// SettleCredSlotAdmission) or its flip is reverted. Read only on a
	// queued run (AwaitsCredSlotAdmission): the resume claims the run before
	// it resolves and asks the ledger, so for that window the document
	// spends the keys its stamp names while the run's own admission is still
	// to come.
	CredAdmissionPending bool `json:"cred_admission_pending,omitempty" bson:"cred_admission_pending,omitempty"`
	// ParentNodeID is the IR node id of the subbot node in the parent
	// workflow that spawned this child run; empty for root runs and
	// non-subbot children.
	ParentNodeID string `json:"parent_node_id,omitempty" bson:"parent_node_id,omitempty"`
	ShardIndex   int    `json:"shard_index,omitempty" bson:"shard_index,omitempty"`
	ShardCount   int    `json:"shard_count,omitempty" bson:"shard_count,omitempty"`
	ShardLabel   string `json:"shard_label,omitempty" bson:"shard_label,omitempty"`
	// SubbotChildren maps a subbot-node execution key (node id +
	// loop-iteration path + fan-out branch id) to the child run id that
	// execution spawned. Written when the child is launched and cleared
	// when its terminal output is consumed, so a PARENT resumed after a
	// process restart RE-ATTACHES to the in-flight child (paused on its
	// human gate, or since finished) instead of spawning a fresh one and
	// losing the answered child's work. Empty for parents with no subbot
	// nodes and for runs that predate this field. Set only on the parent.
	SubbotChildren map[string]string `json:"subbot_children,omitempty" bson:"subbot_children,omitempty"`

	// AwaitAnswersWaits contains only nodes currently parked at await_answers.
	// Expiry bounds stale markers; a state transition ends their execution.
	AwaitAnswersWaits map[string]AwaitAnswersWait `json:"await_answers_waits,omitempty" bson:"await_answers_waits,omitempty"`

	// WarmHold is set while a runner keeps this run, paused at a human gate,
	// warm (ADR-183). A state transition ends it; read it through
	// Run.WarmHoldLive, which honours it only on a paused run within its
	// window.
	WarmHold *WarmHold `json:"warm_hold,omitempty" bson:"warm_hold,omitempty"`

	WorkflowName string       `json:"workflow_name" bson:"workflow_name"`
	Attempts     []RunAttempt `json:"attempts,omitempty" bson:"attempts,omitempty"`
	WorkflowHash string       `json:"workflow_hash,omitempty" bson:"workflow_hash,omitempty"` // SHA-256 of the .bot source at run start
	// PublicContract is the bound `contract` of the program this run
	// executes, in its wire form — the engine stamps it at launch and
	// mirrors it on every pass (a resume whose program dropped the contract
	// clears it). A parent that re-attaches to a finished `subbot` child
	// projects the output from THIS contract — the one the run executed —
	// not from a source recompiled after the fact, which may have changed
	// or vanished (#1280, ADR-099).
	PublicContract json.RawMessage `json:"public_contract,omitempty" bson:"public_contract,omitempty"`
	// ArtifactCompatibilityRevision records the workflow revision for which an
	// operator explicitly accepted the source-derived portions of every
	// retained artifact contract with --force. Artifact bodies remain immutable;
	// this run-level acknowledgement keeps a later ordinary/automatic resume
	// from demanding the same force flag again after WorkflowHash is restamped.
	ArtifactCompatibilityRevision string `json:"artifact_compatibility_revision,omitempty" bson:"artifact_compatibility_revision,omitempty"`
	FilePath                      string `json:"file_path,omitempty" bson:"file_path,omitempty"` // absolute .bot source path captured at launch (resume without re-supplying file)
	// BotOrigin identifies the code location that supplied the workflow.
	// It is distinct from Source (the action/ticket that triggered the run)
	// and BotSourceTenant (the stored-bot resolution tier). The host stamps
	// it so assistants never have to reconstruct repository paths or pins.
	BotOrigin *BotOrigin `json:"bot_origin,omitempty" bson:"bot_origin,omitempty"`
	// Delegation links a worker run back to the failed run episode it was
	// launched to address. It is generic orchestration metadata: no bot id or
	// repair policy is encoded here.
	Delegation *RunDelegation `json:"delegation,omitempty" bson:"delegation,omitempty"`
	// WorkflowSource is the .bot text of the program this run is EXECUTING:
	// captured at launch, and re-stamped by every resume that takes the run
	// (by the engine locally, by the publisher on cloud, where the queue
	// message carries no files). WorkflowHash answers "did the source change
	// since?"; this answers "which node changed", which is what
	// `iterion rewind --auto` needs to target the edit. FilePath cannot
	// serve: by the time you rewind, that file holds the NEW version — the
	// whole reason you are rewinding.
	//
	// Best-effort and size-capped (see runtime.maxPersistedWorkflowSource):
	// an unreadable or oversized source disables auto-targeting, leaving
	// `--node` to work as before, and stops `fork --new-inputs` from
	// pre-checking the supplied values against the var constraints the
	// source declares — those values are then admitted with a note and
	// judged at the child's first resume instead (ForkSuppliedInputs).
	WorkflowSource string `json:"workflow_source,omitempty" bson:"workflow_source,omitempty"`
	// WorkflowSources is every file of the unit the run executed — the
	// main and the fragments its imports reach — by slash path from the
	// unit's root, as at launch, main first. A bot in one file records
	// nothing here: WorkflowSource carries it, as it always has. Same
	// best-effort and cap as WorkflowSource, on the total; without it,
	// `rewind --auto` on a bot in several files refuses rather than diff
	// the main alone. A list, not a map: a path holds dots, which a BSON
	// key cannot.
	WorkflowSources []WorkflowSourceFile `json:"workflow_sources,omitempty" bson:"workflow_sources,omitempty"`
	// SourceOmitted marks a record that came from a LISTING, whose
	// projection left the two fields above unread. It exists so their zero
	// value keeps ONE meaning: without it, an empty WorkflowSource would say
	// both "this run recorded none" and "this copy never loaded it", and a
	// reader cannot tell a run that cannot be auto-rewound from one it simply
	// was not asked about.
	//
	// Never persisted, and never set by a whole load.
	SourceOmitted bool `json:"-" bson:"-"`
	// Preset is the in-source preset name selected at launch via
	// `--preset <name>` (or the studio Launch modal). Persisted so
	// `iterion resume` re-applies the same parameter set without the
	// caller having to re-supply it. Empty when no preset was selected
	// or the workflow declares none.
	Preset string `json:"preset,omitempty" bson:"preset,omitempty"`
	// ExtraSkills are skill-library skills the OPERATOR added to this run
	// (`--skill <name>`, repeatable, or the ITERION_SKILLS machine default),
	// on top of whatever the workflow declares. ADDITIVE by construction: a
	// run-level list never removes a skill the bot's author declared.
	//
	// Persisted for the same reason as Preset, and it matters more here: a
	// conversational bot resumes on every turn, so a launch-only list would
	// silently vanish after the first reply. `iterion resume` re-applies
	// this without the caller re-typing it.
	ExtraSkills []string `json:"extra_skills,omitempty" bson:"extra_skills,omitempty"`
	// PermissionMode is the effective run-level tool-permission gate mode
	// surfaced in the studio RunHeader.
	PermissionMode string `json:"permission_mode,omitempty" bson:"permission_mode,omitempty"`
	// PermissionOverride is the operator's launch-time mode. It is persisted
	// separately because it outranks node and workflow declarations and must
	// be replayed verbatim on every local or cloud resume.
	PermissionOverride string `json:"permission_override,omitempty" bson:"permission_override,omitempty"`
	// CodemodeOverride is the operator's launch-time codemode choice
	// (ADR-165, CM-5e) — the same doctrine as PermissionOverride: the
	// override is authoritative run intent, stamped at launch and replayed
	// by every resume that does not re-state it. A resume that said nothing
	// would otherwise fall back to the authored DSL and RE-ARM a capability
	// the operator killed at launch. CodemodeBoundsOverride carries the
	// launch's field-by-field raise; nil, and zero fields inside it, mean
	// the launch did not choose.
	CodemodeOverride       string             `json:"codemode_override,omitempty" bson:"codemode_override,omitempty"`
	CodemodeBoundsOverride *scripthost.Limits `json:"codemode_bounds_override,omitempty" bson:"codemode_bounds_override,omitempty"`
	// CodemodeQuotaClaimedAt is the publication whose queued quota claim won.
	// A parked delivery with the same QueuedAt may not have claimed at all.
	CodemodeQuotaClaimedAt *time.Time          `json:"codemode_quota_claimed_at,omitempty" bson:"codemode_quota_claimed_at,omitempty"`
	ResumePauseHandoff     *ResumePauseHandoff `json:"resume_pause_handoff,omitempty" bson:"resume_pause_handoff,omitempty"`
	// SandboxOverride is the operator's launch-time --sandbox choice
	// ("none", "auto", explicit driver name). Persisted verbatim so
	// resume/rewind replay the isolation decision the launch took: a run
	// launched with --sandbox none on a docker-equipped host must NOT be
	// resumed inside docker just because the resume process saw one on
	// PATH. Empty means the launch declared no override; resume/rewind
	// then falls back to ITERION_SANDBOX_DEFAULT then the workflow's
	// sandbox: block, as at launch.
	SandboxOverride string `json:"sandbox_override,omitempty" bson:"sandbox_override,omitempty"`
	// SandboxDefaultImage is the operator's launch-time
	// --sandbox-default-image (ITERION_SANDBOX_DEFAULT_IMAGE at launch).
	// Persisted for the same reason as SandboxOverride: sandbox: auto on
	// resume must resolve the same image the launch resolved, not
	// whatever the resume process's env now says.
	SandboxDefaultImage string `json:"sandbox_default_image,omitempty" bson:"sandbox_default_image,omitempty"`
	// SandboxHostState is the operator's launch-time --sandbox-host-state
	// ("auto" or "none"). Persisted so resume respects the launch-time
	// isolation of ~/.iterion and ~/.claude; a run launched with none on
	// a multi-tenant runner must not silently bind host state on resume.
	SandboxHostState string `json:"sandbox_host_state,omitempty" bson:"sandbox_host_state,omitempty"`
	// MergeInto is the operator's launch-time --merge-into choice for
	// worktree:auto runs ("", "current", "none", or a branch name).
	// Persisted so resume/rewind's finalize honours the launch's merge
	// target: a --merge-into none launched run must not silently merge
	// on resume just because the operator did not repeat the flag.
	MergeInto string `json:"merge_into,omitempty" bson:"merge_into,omitempty"`
	// BranchName is the operator's launch-time --branch-name override
	// for the worktree finalization's storage branch. Persisted so a
	// resume creates the same branch name the launch would have.
	BranchName string `json:"branch_name,omitempty" bson:"branch_name,omitempty"`
	// ModelOverrides captures the launch-time per-node/-group backend+model+
	// provider/effort pins the run EXECUTES with — the launch's own
	// model_overrides folded under the routing policy's resolved override
	// cells (the ONE fold, runview.EffectiveModelOverrides). This is the
	// resume paths' replay source: the publisher's resume and the CLI's
	// re-read it instead of re-deriving the pins from a policy that may
	// have changed since, and the studio Overview shows what it says.
	ModelOverrides []RunModelOverride `json:"model_overrides,omitempty" bson:"model_overrides,omitempty"`
	// LaunchModelOverrides holds the launch's own override rows as the
	// launch body (or the CLI's flags) wrote them, before the routing
	// policy's cells folded in — bot-free (llmroute.ValidateLaunchRow). A
	// subbot child of this run's tree folds them again on top of the
	// policy's cells for its own bot (runview.FoldForSubbotChild), so a
	// launch row reaches every child while a cell folded for the parent's
	// bot never does. Stamped once at launch, carried by a fork, and never
	// re-derived: a resume leaves it as the launch wrote it.
	LaunchModelOverrides []RunModelOverride `json:"launch_model_overrides,omitempty" bson:"launch_model_overrides,omitempty"`
	// Fallback captures the launch-time run-level fallback chain (CLI
	// `--fallback` / HTTP `fallback`) — the resume path's replay source,
	// same doctrine as the budget ask: cloud resumes are often unattended
	// auto-retries, so nothing else can re-state the route, and a dropped
	// route silently strands the run on exactly the provider wall it was
	// meant to escape.
	Fallback RunFallback `json:"fallback,omitempty" bson:"fallback,omitempty"`
	// NodesServed maps IR node id → last (backend, model) that served
	// it. Display-only / post-hoc: makes a finished run self-describing
	// without replaying events.jsonl. Empty for legacy runs and for
	// nodes that never delegated (tool/compute/human). Written by
	// RecordNodeServed from the delegate_finished / delegate_error
	// hooks; last write wins per node.
	NodesServed map[string]NodeServed `json:"nodes_served,omitempty" bson:"nodes_served,omitempty"`
	// Budget is the effective budget cap set captured at launch (after
	// overrides + cloud ceiling clamp), so the studio Overview draws
	// budget meters with a denominator. Nil when the workflow declares
	// no budget: block and no overrides applied. See RunBudget.
	Budget *RunBudget `json:"budget,omitempty" bson:"budget,omitempty"`
	// BudgetOverrides is the launch-time budget ask persisted verbatim —
	// the resume path's replay source (see RunBudgetOverrides). Nil for
	// launches that declared none and for legacy runs.
	BudgetOverrides *RunBudgetOverrides `json:"budget_overrides,omitempty" bson:"budget_overrides,omitempty"`
	// LoopOverrides is the accumulated per-loop iteration grant applied
	// by live steering (bump_loop): loop name → extra iterations on top
	// of the loop's declared/expr-resolved max. AUTHORITATIVE for
	// enforcement across resume (the engine re-seeds from it); written
	// by the engine goroutine via PatchRunSteering. Empty for runs
	// never bumped.
	LoopOverrides map[string]int `json:"loop_overrides,omitempty" bson:"loop_overrides,omitempty"`
	// BudgetRaises captures the ABSOLUTE budget caps applied by live
	// steering (raise_budget) — not deltas, so a resume on another
	// machine re-applies the exact ceilings. AUTHORITATIVE for
	// enforcement across resume (re-applied before the budget is
	// rebuilt); raise-only vs the workflow's declared budget. Nil for
	// runs never raised.
	BudgetRaises *RunBudgetRaises `json:"budget_raises,omitempty" bson:"budget_raises,omitempty"`
	// PermissionGrants accumulates the `allow always` rules the operator
	// earned at permission-gate pauses, KEYED BY THE NODE that earned
	// them. Each pause is resumed by a fresh engine with a fresh
	// runState, so a grant can only outlive the pause it was answered on
	// if it outlives the run record too. AUTHORITATIVE across resume (the
	// engine re-seeds from it). Order-preserving and deduplicated per
	// node. Empty for runs that never hit an approved gate.
	//
	// Keyed per node, not run-wide, because Evaluate ranks allow rules
	// above the mode default: a run-wide rule would beat a node whose own
	// `permission: deny` made the gate a hard block, so an approval given
	// on a permissive node would silently unlock a strict one.
	PermissionGrants map[string][]string `json:"permission_grants,omitempty" bson:"permission_grants,omitempty"`

	// SpentToolApprovals records interaction IDs consumed before dispatch.
	// Only SpendToolApproval can append; metadata saves preserve the ledger.
	SpentToolApprovals []string `json:"spent_tool_approvals,omitempty" bson:"spent_tool_approvals,omitempty"`
	// ToolApprovalClaim binds one paused interaction to its active resume.
	ToolApprovalClaim *ToolApprovalClaim `json:"tool_approval_claim,omitempty" bson:"tool_approval_claim,omitempty"`
	// UnresolvedToolApproval survives attempt loss until a durable continuation
	// proves the approved invocation does not need to be replayed.
	UnresolvedToolApproval string `json:"unresolved_tool_approval,omitempty" bson:"unresolved_tool_approval,omitempty"`
	// RetryPolicy is the retry contract RESOLVED AT LAUNCH from every
	// layer that can own one (per-run override → launch surface → bot
	// manifest → machine default, then clamped by the platform ceiling).
	// It is resolved server-side because only the launch site can see all
	// the layers, and snapshotted here because the run doc is the one
	// carrier every consumer already loads — the runner reads it from the
	// doc it fetches anyway, so no queue-schema bump is needed and it
	// never has to query schedules. Nil for runs launched before this
	// existed; treat nil as the package defaults.
	RetryPolicy *RunRetryPolicy `json:"retry_policy,omitempty" bson:"retry_policy,omitempty"`
	// LLMRoutePolicy is the adaptive-routing contract RESOLVED AT LAUNCH
	// (ADR-121, pkg/llmroute) — the pair order, the switch triggers,
	// refused_pinned_key (#1999) and strict, each with the level that won
	// it. Snapshotted beside RetryPolicy for the same reasons: only the
	// launch site sees every level, the run doc is the carrier every
	// consumer already loads, and the resolved pair plus its provenance is
	// the audit line the policy owes. Nil for runs launched before this
	// existed; treat nil as the package defaults.
	LLMRoutePolicy *RunLLMRoutePolicy `json:"llm_route_policy,omitempty" bson:"llm_route_policy,omitempty"`
	// PoolAttachment is the launch-frozen pool attachment (ADR-164) — see
	// RunPoolAttachment for the three readings (nil / disabled / named).
	// The resume replays it: the pool and the strategy freeze, the entry
	// choice re-resolves per attempt.
	PoolAttachment *RunPoolAttachment `json:"pool_attachment,omitempty" bson:"pool_attachment,omitempty"`
	// RunPolicy is the run policy (pkg/runpolicy) resolved for this run at
	// its launch, like RetryPolicy. Nil for runs launched before it
	// existed: they keep the behaviour they were launched with (a pause
	// parks at once).
	RunPolicy *RunPolicySnapshot `json:"run_policy,omitempty" bson:"run_policy,omitempty"`
	// RetryState is the live retry bookkeeping for this run (cloud only).
	// Nil until a retryable failure arms one. See RunRetryState.
	RetryState *RunRetryState `json:"retry_state,omitempty" bson:"retry_state,omitempty"`
	// OutputCorrections is the durable, per-node ledger for bounded invalid
	// output correction. Nil/empty means no correction was attempted. Legacy
	// runs keep their existing fail-fast behaviour unless their executor opts
	// into correction through the runtime option.
	OutputCorrections map[string]OutputCorrectionEpisode `json:"output_corrections,omitempty" bson:"output_corrections,omitempty"`
	// OutputCorrectionHistory retains terminal and in-flight correction
	// ledgers invalidated by an explicit rewind. The live map can then start a
	// fresh bounded episode without erasing the audit record of paid calls.
	OutputCorrectionHistory []OutputCorrectionEpisode `json:"output_correction_history,omitempty" bson:"output_correction_history,omitempty"`
	// WatcherCursors is keyed by supervisor/watch identity. It is deliberately
	// separate from run events: a watcher may restart without replaying the
	// entire event stream, while its cooldown and last-action proof remain
	// durable.
	WatcherCursors map[string]WatcherCursor `json:"watcher_cursors,omitempty" bson:"watcher_cursors,omitempty"`
	// DeletedAt is the Mongo-side durable tombstone (the filesystem
	// twin is the .deleted marker file): DeleteRun strips the run's
	// data and leaves a skeleton doc carrying this stamp, so a late
	// writer's upsert/update matches the tombstone and is refused
	// (ErrRunDeleted) instead of resurrecting the run. Reaped by
	// `iterion runs prune`.
	DeletedAt *time.Time `json:"deleted_at,omitempty" bson:"deleted_at,omitempty"`
	// BundleHash is the SHA-256 of the logical content (sorted
	// (relative-path, file-bytes) sequence) of the `.botz` archive
	// backing this run. Format-independent, so it is stable whether the
	// archive is a ZIP or a legacy tar.gz. Used by resume to re-locate
	// the same cache slot (and detect when the archive has changed
	// out from under the run). Empty when the run was launched from a
	// plain .bot file or a directory bundle (no archive).
	BundleHash string `json:"bundle_hash,omitempty" bson:"bundle_hash,omitempty"`
	// BundlePath is the absolute path of the source `.botz` archive
	// or directory bundle captured at launch. Used by resume to
	// re-extract the archive when the cache has been GC'd between
	// runs. Empty for plain .bot runs.
	BundlePath string `json:"bundle_path,omitempty" bson:"bundle_path,omitempty"`
	// BundleName is the bundle's `manifest.yaml` `name` field captured at
	// launch (e.g. "docs-refresh"). Display-only — surfaces it in run lists
	// so dispatcher-spawned bot runs are visually grouped. Empty for
	// plain .bot runs and for bundles whose manifest had no name;
	// consumers fall back to basename(BundlePath) stripped of `.botz`.
	BundleName string `json:"bundle_name,omitempty" bson:"bundle_name,omitempty"`
	// BundleVersion and BundleWorkflow complete the identity of a shared
	// workflow export. BundleWorkflow is the manifest export id (not a path);
	// FilePath remains the resolved source path used for diagnostics.
	BundleVersion  string `json:"bundle_version,omitempty" bson:"bundle_version,omitempty"`
	BundleWorkflow string `json:"bundle_workflow,omitempty" bson:"bundle_workflow,omitempty"`
	// BundleDisplayName is the bundle's friendly persona name (e.g.
	// "Nexie"), captured from manifest.yaml's `display_name` at launch.
	// Empty when the bundle's manifest doesn't declare one. The studio
	// adds a ✨ icon next to the BotChip when this is set, so a run
	// belonging to a named persona reads at a glance.
	BundleDisplayName string         `json:"bundle_display_name,omitempty" bson:"bundle_display_name,omitempty"`
	Status            RunStatus      `json:"status" bson:"status"`
	Inputs            map[string]any `json:"inputs,omitempty" bson:"inputs,omitempty"`
	CreatedAt         time.Time      `json:"created_at" bson:"created_at"`
	UpdatedAt         time.Time      `json:"updated_at" bson:"updated_at"`
	FinishedAt        *time.Time     `json:"finished_at,omitempty" bson:"finished_at,omitempty"`
	Error             string         `json:"error,omitempty" bson:"error,omitempty"`
	// FailureCode is the machine-readable classification of Error —
	// the cause of the CURRENT failure status (failed /
	// failed_resumable / cancelled), cleared by every transition to a
	// non-failure status. Empty for legacy runs and for writers not
	// yet classified: empty means UNKNOWN, never "no failure". One
	// documented exception to "follows Error exactly": the cloud
	// resume-publish rollback restores the PRIOR code under its own
	// rollback text — the code classifies the restored state, not the
	// rollback message. See lifecycle.go (ADR-095) for the vocabulary
	// and the open-world contract.
	FailureCode FailureCode `json:"failure_code,omitempty" bson:"failure_code,omitempty"`

	// PreEngineRefusal belongs to the recorder, never to full-document savers.
	PreEngineRefusal *PreEngineRefusal `json:"pre_engine_refusal,omitempty" bson:"pre_engine_refusal,omitempty"`
	// EndReason is the typed WHY the run ended — the protocol half of
	// Error, whose prose it derives (RunEndReason.Message). It carries on
	// the same statuses as FailureCode and is cleared by the same
	// transitions, so a resumed run never keeps claiming why it once
	// ended. Empty means UNKNOWN, and for a run cancelled before this
	// field existed the message is the only carrier there is — read the
	// pair through EndedBecausePRClosed rather than either half alone.
	EndReason     RunEndReason   `json:"end_reason,omitempty" bson:"end_reason,omitempty"`
	Checkpoint    *Checkpoint    `json:"checkpoint,omitempty" bson:"checkpoint,omitempty"`
	ArtifactIndex map[string]int `json:"artifact_index,omitempty" bson:"artifact_index,omitempty"` // node_id → latest version written
	// ResumeRequiresExplicit is set by a successful rewind. It keeps the run
	// visibly paused while preventing a stale cloud launch delivery from
	// synthesizing an automatic resume before an operator (or a deliberately
	// authorized automation) asks to continue. The flag is consumed by the
	// transition to running, never by queueing the explicit resume request.
	ResumeRequiresExplicit bool `json:"resume_requires_explicit,omitempty" bson:"resume_requires_explicit,omitempty"`
	// WorkDir is the absolute filesystem path the run executes in
	// (the per-run git worktree when Worktree is true, otherwise the
	// engine's resolved cwd at start). Persisted so studio surfaces
	// (e.g. modified-files panel) can locate the run's working tree
	// without re-deriving it from the runtime.
	WorkDir string `json:"work_dir,omitempty" bson:"work_dir,omitempty"`
	// Worktree is true when WorkDir was created by `worktree: auto`,
	// false when WorkDir is the inherited cwd.
	Worktree bool `json:"worktree,omitempty" bson:"worktree,omitempty"`
	// WorktreeReclaimed records a pristine checkout removed after an early
	// terminal refusal. Only this explicit marker permits reconstruction at
	// BaseCommit on rewind/resume; an unexpectedly missing checkout is an error.
	WorktreeReclaimed bool `json:"worktree_reclaimed,omitempty" bson:"worktree_reclaimed,omitempty"`
	// LastRewindAt stamps when the run was most recently rewound. The
	// resume path's advancePastAnsweredHumanNodeOnResume helper (#1435)
	// requires an interaction's `AnsweredAt` to be AFTER this timestamp
	// before reusing its recorded answers — the freshness proof travels
	// with the answer as a FACT, not as an ID coincidence. Without it a
	// rewind onto a human gate would silently replay the pre-rewind
	// answers, defeating the very reason the operator rewound (#1435
	// gate finding Rac891d). Nil for runs never rewound. Companion:
	// rewind also retires the pivot's blocking-pause interactions so
	// the refusal carries the diagnosis at both layers.
	LastRewindAt *time.Time `json:"last_rewind_at,omitempty" bson:"last_rewind_at,omitempty"`
	// RepoRoot is the absolute path of the main git repository the
	// worktree was forked from. Used by the studio's modified-files
	// panel after the worktree directory is gc'd to compute the diff
	// against FinalCommit (the persistent branch lives in this repo's
	// shared .git). Empty for non-worktree runs.
	RepoRoot string `json:"repo_root,omitempty" bson:"repo_root,omitempty"`
	// BaseCommit is the SHA of HEAD on the main repo at the moment the
	// worktree was created — i.e. the run's baseline. The post-finalization
	// diff renders FinalCommit relative to this commit. Empty for non-
	// worktree runs and for legacy runs that predate this field.
	BaseCommit string `json:"base_commit,omitempty" bson:"base_commit,omitempty"`
	// FinalCommit is the SHA the worktree's HEAD pointed to when the
	// run finished successfully, captured before the worktree was torn
	// down. Empty when the run made no commits, didn't use a worktree,
	// or didn't finish.
	FinalCommit string `json:"final_commit,omitempty" bson:"final_commit,omitempty"`
	// FinalBranch is the persistent branch name created on
	// FinalCommit (default "iterion/run/<run id>", overridable
	// via launch params). Acts as a GC guard so the commits remain
	// reachable after the worktree directory is removed.
	FinalBranch string `json:"final_branch,omitempty" bson:"final_branch,omitempty"`
	// FinalBranchError is non-empty when FinalCommit is set but
	// finalizeWorktree could not create a persistent branch on it —
	// the commits exist (reachable via reflog) but the GC guard is
	// missing. The studio surfaces this so the operator can run
	// `git branch <name> <FinalCommit>` before the reflog expires.
	FinalBranchError string `json:"final_branch_error,omitempty" bson:"final_branch_error,omitempty"`
	// RoutingPolicy is the launch-frozen outcome contract (nil = none):
	// what "success" and "blocked" mean for THIS run, where a success
	// lands, and which actions a consumer may take automatically. It is
	// resolved, validated and hashed at launch and never re-read from a
	// mutable source afterwards — re-reading a team/repo setting at the
	// terminal would let the contract of already-produced work change
	// retroactively. Replayed from the run doc on resume, like
	// ModelOverrides.
	RoutingPolicy *RoutingPolicy `json:"routing_policy,omitempty" bson:"routing_policy,omitempty"`
	// OutcomeSeq counts this run's terminal arrivals: every transition
	// INTO finished / failed / failed_resumable / cancelled increments
	// it (a redelivered run that dies again is a NEW episode). It is
	// the stable per-episode key an outcome consumer needs — the
	// event-derived RunOutcomeEventID cannot serve: it truncates
	// UpdatedAt to the second (two episodes in one second collide) and
	// every SaveRun refreshes UpdatedAt (the same episode re-read
	// yields a new key).
	OutcomeSeq int64 `json:"outcome_seq,omitempty" bson:"outcome_seq,omitempty"`
	// The typed cause of the last terminal transition lives in
	// FailureCode (ADR-095) — one taxonomy, not two.
	// ContinuationState says who still owns this run's future after a
	// terminal transition: a platform continuation (queue redelivery in
	// flight, quota retry armed) or nobody (final). An outcome consumer
	// must not act — resume, relaunch, route — while a continuation is
	// pending; until now it had to GUESS from the error prose.
	ContinuationState ContinuationState `json:"continuation_state,omitempty" bson:"continuation_state,omitempty"`
	// ContinuationUntil is the instant a redelivery_pending run stops
	// holding the capacity its last admission reserved (InCapacityTransit):
	// written with the continuation by the runner that hands the delivery
	// back, at its own clock plus the redelivery hold TTL, and removed with
	// any other continuation. Read only beside ContinuationState: an instant
	// next to another continuation holds nothing.
	ContinuationUntil *time.Time `json:"continuation_until,omitempty" bson:"continuation_until,omitempty"`
	// MergedInto is the branch the engine fast-forwarded to FinalCommit
	// after the run, or empty when the FF was skipped (dirty main,
	// non-FF, branch divergence, opt-out, or detached HEAD at start).
	MergedInto string `json:"merged_into,omitempty" bson:"merged_into,omitempty"`
	// MergeStrategy is the strategy used (or planned) for landing the
	// run's commits on the target branch: "squash" or "merge". "squash"
	// collapses all run commits into one (default); "merge" fast-forwards
	// the target onto FinalCommit, preserving history.
	MergeStrategy MergeStrategy `json:"merge_strategy,omitempty" bson:"merge_strategy,omitempty"`
	// AutoMerge captures the launch-time intent: when true, the engine
	// applies MergeStrategy synchronously at end of run; when false, the
	// merge is deferred to a UI-driven action (POST /api/runs/{id}/merge).
	AutoMerge bool `json:"auto_merge,omitempty" bson:"auto_merge,omitempty"`
	// MergeStatus tracks whether the merge has happened yet:
	//   "pending"  — storage branch created, merge awaiting user action
	//   "merging"  — a merge claim is held (one worker is performing it)
	//   "merged"   — merge succeeded; MergedInto + MergedCommit are set
	//   "skipped"  — explicit opt-out (merge_into="none") or no commits
	//   "failed"   — auto-merge attempted but failed; user can retry
	MergeStatus MergeStatus `json:"merge_status,omitempty" bson:"merge_status,omitempty"`
	// MergeClaimedAt is stamped when a worker claims the merge
	// (MergeStatus="merging"). A claim older than the staleness bound a
	// caller passes to ClaimMerge is up for grabs again — the previous
	// claimant crashed mid-merge and must not wedge the run forever.
	MergeClaimedAt time.Time `json:"merge_claimed_at,omitempty" bson:"merge_claimed_at,omitempty"`
	// MergedCommit is the SHA on the target branch after the merge.
	// Equal to FinalCommit for "merge" (FF) strategy; a fresh squash
	// commit SHA for "squash". Empty when not yet merged.
	MergedCommit string `json:"merged_commit,omitempty" bson:"merged_commit,omitempty"`
	// PendingMergeMessage is the squash commit message captured when
	// the deferred merge hit content conflicts. Preserved so the
	// conflict-resolver UI can finalize with the same message the
	// original attempt was going to use, without recomputing (the
	// upstream `git log` walk that BuildSquashMessage runs is
	// non-trivial). Cleared on merge success or abort.
	PendingMergeMessage string `json:"pending_merge_message,omitempty" bson:"pending_merge_message,omitempty"`
	// PendingMergeInto is the target branch the original merge attempt
	// was aimed at. Recorded alongside PendingMergeMessage so the
	// finalize call doesn't second-guess the target if the user
	// switched branches between conflict-time and resolution-time.
	PendingMergeInto string `json:"pending_merge_into,omitempty" bson:"pending_merge_into,omitempty"`

	// --- Cloud-only fields (plan §D.1) -------------------------------
	// These mirror the BSON layout for cloud runs but are zero-valued
	// in filesystem mode. JSON omitempty keeps them out of legacy
	// run.json files; bson omitempty keeps Mongo documents compact.

	// SchemaVersion is the BSON schema version of the persisted document.
	// Set on Mongo writes only; absent from filesystem run.json. The
	// MongoRunStore refuses to decode documents with v > known.
	SchemaVersion int `json:"-" bson:"v,omitempty"`
	// QueuedAt is the wall-clock time the run was accepted by the
	// server and pushed onto the NATS queue. Set in cloud mode at
	// CreateRun time; zero in local mode. Used to compute
	// queue-position aggregates and queue-wait duration metrics.
	QueuedAt *time.Time `json:"queued_at,omitempty" bson:"queued_at,omitempty"`
	// FrozenProgram is the program a park froze for the retry sweeper's
	// re-admission (frozen_program.go), bound to the QueuedAt of the attempt
	// it parked. Written only by a capacity park's single write and by a
	// usage-window park's FrozenProgramWriter (Mongo only: the filesystem
	// store hosts no durable retry); a whole-document save keeps the stored
	// one. Never on the wire or in the studio's JSON.
	FrozenProgram *FrozenProgram `json:"-" bson:"frozen_program,omitempty"`
	// SubmissionAttemptAt is the QueuedAt of the queue attempt the launch
	// path itself made for an idempotent submission — its first launch, or a
	// completion (runview/submission.go). While QueuedAt still equals it and
	// the run is queued, no runner claimed that attempt and nothing re-queued
	// the run since (a resume's flip stamps a QueuedAt of its own). Nil on
	// every other run.
	SubmissionAttemptAt *time.Time `json:"submission_attempt_at,omitempty" bson:"submission_attempt_at,omitempty"`
	// StartedAt is set by a runner pod the first time it picks up the
	// run (transitioning queued → running). Distinct from CreatedAt.
	StartedAt *time.Time `json:"started_at,omitempty" bson:"started_at,omitempty"`
	// RunnerID identifies the runner pod currently holding the lease
	// (e.g. hostname or k8s pod name). Cleared on completion. Used by
	// the observability dashboards to correlate runs to runner pods.
	RunnerID string `json:"runner_id,omitempty" bson:"runner_id,omitempty"`
	// RepoURL / RepoSHA describe the workspace the runner clones for
	// the run. Empty in local mode (workspace is the user's cwd).
	RepoURL string `json:"repo_url,omitempty" bson:"repo_url,omitempty"`
	RepoSHA string `json:"repo_sha,omitempty" bson:"repo_sha,omitempty"`
	// Trust classifies WHO WROTE the code this run's workspace holds, and it
	// is a property of the RUN rather than of its launching surface: a
	// resume, a retry after a usage window and a forked child all rebuild
	// their credentials from THIS document, long after the lane that admitted
	// the work is out of scope. Empty (RunTrustDefault) is every run that
	// exists today; see RunTrust for what RunTrustFork withdraws.
	Trust RunTrust `json:"trust,omitempty" bson:"trust,omitempty"`
	// RepoSHAExpected pins the commit the launch ADMITTED, for a lane whose
	// RepoSHA is a mutable name an untrusted party can move between the
	// admission and the checkout (a fork pull request's head ref). The runner
	// fetches RepoSHA, then refuses the run when the fetched commit is not
	// this one. Empty disables the comparison — every lane whose ref no
	// untrusted party can move.
	RepoSHAExpected string `json:"repo_sha_expected,omitempty" bson:"repo_sha_expected,omitempty"`
	// ForkAuthorSubject is the per-contributor metering subject the fork
	// review lane's launch composed and metered (ADR-162 decision 5):
	// orgusage.ForkAuthorSubject's exact spelling, built on the same id the
	// org budget metered on. Empty on every trusted run and every run that
	// predates the fork lane. Read by the resume/retry surfaces — which
	// re-meter the bound on the SAME subject rather than re-deriving it —
	// and mirrored onto the queue message so the runner's recordOrgSpend
	// charges the author's dollars beside the org's.
	ForkAuthorSubject string `json:"fork_author_subject,omitempty" bson:"fork_author_subject,omitempty"`
	// ProjectPath is the stable forge slug ("group/project" on GitLab,
	// "owner/repo" on GitHub/Forgejo) the run targets. Distinct from the
	// raw RepoURL clone URL: it is the normalized, human-meaningful
	// identifier used to filter/group runs by repository in the studio, and
	// the key pkg/credusage meters the run's spend against — the per-repo
	// quota reads exactly this value (#2371). Set by every repo-targeted
	// cloud launch surface (inbound webhooks, a repo-targeted POST
	// /api/runs, the board dispatcher); empty for local runs and
	// non-repo-targeted cloud launches.
	ProjectPath string `json:"project_path,omitempty" bson:"project_path,omitempty"`
	// BotID is the bot bundle name (for example, "review-pr") that
	// launched this run. It is persisted so cloud resume/retry can
	// re-resolve bot-secret bindings after the initial queue message
	// has been consumed or its sealed secrets bundle has expired. Empty
	// for plain .bot launches and legacy runs.
	BotID string `json:"bot_id,omitempty" bson:"bot_id,omitempty"`
	// BotSourceTenant records WHICH stored-bot tier this run's bundle was
	// resolved from at launch: the owning team id for a team-authored bot,
	// botsource.PlatformTenantID for a platform override, empty for a baked
	// catalog / loose bot. Resume re-resolves the SAME row (fresh version)
	// instead of re-deriving the tier from a path string — without it, a
	// team bot's resume silently picked up a same-slug platform override
	// (or the baked bundle), and a unique-slug team bot could not resume
	// at all.
	BotSourceTenant string `json:"bot_source_tenant,omitempty" bson:"bot_source_tenant,omitempty"`
	// BotSourceTier names the tier that SERVED this launch — BotSourceTierTeam,
	// BotSourceTierPlatform or BotSourceTierBaked. BotSourceTenant already
	// identifies a stored ROW, but its empty value conflates "baked catalog"
	// with "nothing recorded", so it cannot answer which tier a launch
	// resolved through. Empty here means the launch predates the stamp or
	// resolved no bot at all (a loose .bot).
	BotSourceTier string `json:"bot_source_tier,omitempty" bson:"bot_source_tier,omitempty"`
	// KeyOverrides pins a BYOK key per LLM provider (provider → api_key id)
	// for this run, persisted so cloud resume re-resolves with the same
	// keys. Set by webhook launches carrying per-webhook key bindings;
	// empty otherwise. See docs/byok.md.
	KeyOverrides map[string]string `json:"key_overrides,omitempty" bson:"key_overrides,omitempty"`
	// SecretOverrides pins a stored secret per workflow-secret name (name ->
	// secret id) for this run, persisted so cloud resume re-resolves the same
	// secrets. Set by webhook launches. See docs/byok.md.
	SecretOverrides map[string]string `json:"secret_overrides,omitempty" bson:"secret_overrides,omitempty"`
	// QueueMsgID is the NATS Nats-Msg-Id header value, exposed so a
	// cancel can target the queued message before pickup. Empty after
	// pickup or when not in cloud mode.
	QueueMsgID string `json:"queue_msg_id,omitempty" bson:"queue_msg_id,omitempty"`
	// CASVersion advances on every run-document write. SaveRun only accepts
	// the version returned by the last load or successful save. Missing on a
	// legacy document is version zero; its first writer upgrades it atomically.
	CASVersion int64 `json:"cas_version,omitempty" bson:"version,omitempty"`

	// TenantID is the team_id the run belongs to. Set on every cloud
	// run at Launch from the JWT's active team. Local-mode runs leave
	// it empty — the filesystem store is implicitly single-tenant.
	TenantID string `json:"tenant_id,omitempty" bson:"tenant_id,omitempty"`
	// OwnerID is the user_id of the principal who launched the run.
	// Empty for local mode (TTY user) and for legacy runs predating
	// multitenancy.
	OwnerID string `json:"owner_id,omitempty" bson:"owner_id,omitempty"`
	// RunnerPool stamps the sovereign runner pool (#2029) this run is
	// bound to at launch — the team's mapping at that moment, frozen so a
	// later re-mapping cannot silently move (or, on resume, silently
	// follow) an in-flight run. Empty = the shared default pool. Resume
	// compares it against the team's CURRENT mapping and refuses the
	// difference; a deliberate move is a new launch, never a re-stamp.
	RunnerPool string `json:"runner_pool,omitempty" bson:"runner_pool,omitempty"`
	// ContentBoundary records WHICH tenant gateway credential funds this
	// run (ADR-131): the credential's kind, the id of the key that
	// answered, and the canonical gateway host it serves. A frozen
	// credential fact under the PinnedProviders doctrine: it travels with
	// the run, is replayed by every resume/fork lane exactly as frozen,
	// and is never re-derived — a lane that re-derived it would silently
	// move a running run onto whichever key answers today. The cloud
	// publisher writes it at launch from its credential walk: team_gateway
	// when the walk attributes a gateway route to the team's key and seals
	// it, own_keys otherwise. Nil on a run launched before that producer,
	// on a launch whose resolution never walked (a deployment that seals
	// nothing), and on every local run.
	ContentBoundary *RunContentBoundary `json:"content_boundary,omitempty" bson:"content_boundary,omitempty"`

	// Attachments holds the metadata for binary inputs declared in
	// the workflow's `attachments:` block and uploaded at launch.
	// Bytes live in the storage backend keyed by Name; this map
	// stays light enough that a Mongo document with attachments
	// remains well under the 16 MB BSON ceiling.
	Attachments map[string]AttachmentRecord `json:"attachments,omitempty" bson:"attachments,omitempty"`

	// LaunchEnv captures the iterion-relevant env vars active at run
	// creation. Operators tune model + effort + provider via env
	// (ITERION_RENOVACY_MODEL_CLAUDE, ITERION_RENOVACY_EFFORT_*,
	// RESCUE_PROVIDER, …); the run's behaviour depends on those
	// values, so the run record needs them to be reproducible months
	// later. Only env vars whose name starts with the configured
	// prefixes (ITERION_, RESCUE_, …; see store/run_env.go) are
	// captured — process-wide PATH / HOME / etc. would bloat the
	// record without adding signal. Empty for legacy runs predating
	// this field.
	LaunchEnv map[string]string `json:"launch_env,omitempty" bson:"launch_env,omitempty"`

	// IterionVersion is the iterion build identifier (commit SHA, or
	// version string for tagged releases) at the moment the run was
	// created. Different daemon builds can drive the same recipe to
	// different outcomes — capturing the version makes "why did the
	// 2026-05-10 run finish but the 2026-05-15 run fail" answerable
	// without git-bisecting blindly. Empty for legacy runs.
	IterionVersion string `json:"iterion_version,omitempty" bson:"iterion_version,omitempty"`

	// RunnerVersion is the iterion build that EXECUTED the run, stamped by
	// the runner when it claims the delivery. On a laptop it always equals
	// IterionVersion; in cloud they are two deployments that move
	// independently, and the pair is the only place the run itself records
	// which two builds it was made of.
	//
	// It exists because that skew is not hypothetical: a server following
	// `:edge` moved five releases ahead of a digest-pinned runner fleet
	// between two pod recreations, and the IR one compiled would not load
	// on the other. The runs said nothing — the operator had to compare the
	// healthz of two deployments to find out. Empty for a run no runner has
	// claimed, and for legacy rows.
	RunnerVersion string `json:"runner_version,omitempty" bson:"runner_version,omitempty"`

	// ForkedFrom, when non-empty, identifies the parent run this run
	// was forked from via POST /api/runs/{id}/fork. ForkAnchor records
	// the (node_id, turn_index) snapshot the fork was anchored at.
	// SourceHash is the parent's workflow hash at fork time; the
	// current Run.WorkflowHash captures the *child's* workflow at
	// fork, which may differ when the source .bot has changed (fork
	// bypasses the strict-hash check by default — see plan Phase 3).
	ForkedFrom string      `json:"forked_from,omitempty" bson:"forked_from,omitempty"`
	ForkAnchor *ForkAnchor `json:"fork_anchor,omitempty" bson:"fork_anchor,omitempty"`
	SourceHash string      `json:"source_hash,omitempty" bson:"source_hash,omitempty"`
	// ForkSuppliedInputs names the var keys whose values an OPERATOR
	// supplied to a fork and which no gate has judged yet: the fork's
	// `new_inputs` delta over the parent's inputs, plus the keys this run
	// itself inherited unjudged from the fork it was created from (a fork
	// of a fork carries them until a resume settles them). The fork path
	// is the one surface that writes var values into a run without
	// entering Engine.Run, and Resume deliberately never re-judges stored
	// values — so without this record the launch-time constraints
	// (`[enum: …]`, `[matching: …]`) were inert on those values forever.
	// The engine reads it at the child's FIRST resume, judges exactly
	// these keys against the workflow the child compiles, and clears the
	// field when they pass: a declaration tightened after that must never
	// strand the run (the same invariant that keeps Resume off stored
	// values). Empty for a plain recovery fork (nothing supplied, nothing
	// inherited) and for every run that did not begin as a fork.
	ForkSuppliedInputs []string `json:"fork_supplied_inputs,omitempty" bson:"fork_supplied_inputs,omitempty"`

	// Source records the originating action that produced this run —
	// today, only "dispatcher" runs carry an Issue back-reference, but
	// the shape leaves room for CLI / studio / cloud-API variants
	// without another schema bump. The studio's RunHeader reads
	// IssueID / IssueIdentifier / IssueTitle to render a "from ticket
	// #X" link back to the kanban; resume re-stamps the same Source
	// so the linkage survives.
	Source *RunSource `json:"source,omitempty" bson:"source,omitempty"`

	// WatchedIssueIDs is the set of native-kanban issue IDs this run has
	// subscribed to (MVP3b). When a watched issue changes board state,
	// the server-side watch coordinator enqueues a user-message onto the
	// run so the bot sees the transition between turns. Populated by the
	// engine's onNodeFinished hook from a dispatch node's `dispatched_ids`
	// output, and by the explicit POST/DELETE /api/runs/{id}/watch
	// endpoints. Empty for runs that never dispatched / subscribed.
	WatchedIssueIDs []string `json:"watched_issue_ids,omitempty" bson:"watched_issue_ids,omitempty"`

	// CallbackURL, when set, is an http/https endpoint the engine POSTs
	// a run-completion webhook to when the run reaches a terminal state
	// (see pkg/notify). Supplied at launch by a programmatic caller — a
	// chat adapter, a CI bridge — that wants to be told when the run
	// finished without polling. Empty for the common case (CLI / studio
	// launches). The delivery passes an SSRF guard; the URL may embed a
	// caller correlation secret in its query string, so it is never
	// logged.
	CallbackURL string `json:"callback_url,omitempty" bson:"callback_url,omitempty"`
	// CallbackToken is an opaque value echoed back verbatim in the
	// completion payload's callback_token field. Lets the receiver
	// correlate the callback to the originating request (e.g. a chat
	// thread id) without keeping server-side state. Empty when no
	// callback was requested.
	CallbackToken string `json:"callback_token,omitempty" bson:"callback_token,omitempty"`
	// CallbackAnswerNode optionally names the node whose latest artifact
	// holds the run's user-facing answer (read from the "final_answer"
	// field). When empty, the notifier scans every artifact-producing
	// node for a "final_answer" field. Set by callers that know their
	// bot's terminal node id, to disambiguate.
	CallbackAnswerNode string `json:"callback_answer_node,omitempty" bson:"callback_answer_node,omitempty"`
}

// BotOrigin is the durable provenance of the bot/workflow code executed by a
// run. RepoRoot is local-only host state; RepoURL/ProjectID are portable cloud
// identities. WorkflowPath and Package are relative/logical labels.
type BotOrigin struct {
	Kind          string `json:"kind" bson:"kind"`
	ProjectID     string `json:"project_id,omitempty" bson:"project_id,omitempty"`
	RepoURL       string `json:"repo_url,omitempty" bson:"repo_url,omitempty"`
	ConnectionID  string `json:"connection_id,omitempty" bson:"connection_id,omitempty"`
	RepoRoot      string `json:"repo_root,omitempty" bson:"repo_root,omitempty"`
	Commit        string `json:"commit,omitempty" bson:"commit,omitempty"`
	TreeHash      string `json:"tree_hash,omitempty" bson:"tree_hash,omitempty"`
	WorkflowPath  string `json:"workflow_path,omitempty" bson:"workflow_path,omitempty"`
	Package       string `json:"package,omitempty" bson:"package,omitempty"`
	InstallSource string `json:"install_source,omitempty" bson:"install_source,omitempty"`
	InstallRef    string `json:"install_ref,omitempty" bson:"install_ref,omitempty"`
	InstallPath   string `json:"install_path,omitempty" bson:"install_path,omitempty"`
	Dirty         bool   `json:"dirty,omitempty" bson:"dirty,omitempty"`
}

type RunDelegation struct {
	SourceRunID        string `json:"source_run_id" bson:"source_run_id"`
	Kind               string `json:"kind" bson:"kind"`
	EpisodeFingerprint string `json:"episode_fingerprint" bson:"episode_fingerprint"`
	Attempt            int    `json:"attempt" bson:"attempt"`
}

// dedupeNonEmpty returns ids with empty strings and duplicates removed,
// first-seen order preserved. Returns nil when the result is empty so
// the WatchedIssueIDs field stays omitted from the persisted record.
func dedupeNonEmpty(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergeWatchedIssues returns the deduped union of existing and add,
// insertion order preserved (existing entries lead). dedupeNonEmpty
// preserves first-seen order, so feeding it slices.Concat(existing, add)
// produces the same observable ordering as the prior hand-rolled append.
func mergeWatchedIssues(existing, add []string) []string {
	return dedupeNonEmpty(slices.Concat(existing, add))
}

// removeWatchedIssues returns existing with every entry in drop removed.
// Returns nil when the result is empty so the field stays omitted.
func removeWatchedIssues(existing, drop []string) []string {
	if len(existing) == 0 {
		return nil
	}
	dropSet := make(map[string]struct{}, len(drop))
	for _, id := range drop {
		dropSet[id] = struct{}{}
	}
	out := make([]string, 0, len(existing))
	for _, id := range existing {
		if _, ok := dropSet[id]; ok {
			continue
		}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Recognised values for RunSource.Kind. The field stays a free-form
// string so the schema is forward-compatible with future producers
// (cloud-API, scheduled runs, fork variants); these consts cover the
// known set today.
const (
	RunSourceKindDispatcher = "dispatcher"
	RunSourceKindSchedule   = "schedule"
	RunSourceKindStudioChat = "studio_chat"
	// RunSourceKindWebhook is an inbound forge delivery (GitHub, GitLab,
	// Forgejo). It names the same classification the run list already
	// derived STRUCTURALLY from the "webhook:" owner prefix, so no reader
	// learns a new word; what the typed form adds is DeliveryID, the
	// run->delivery back-reference the run-outcome spine needs.
	RunSourceKindWebhook = "webhook"
	// RunSourceKindConnector is a connector event's matched pair (ADR-168
	// §8): ScheduleID names the subscription (the back-reference the
	// run-outcome spine stamps), PairID and IntakeID the pair and the event.
	RunSourceKindConnector = "connector"
)

// RunSource captures who originated this run. Populated by the
// dispatcher when an issue is claimed, by scheduled-launch paths
// (host-cron, trigger spine, cloudsched), by typed Studio chat launches and
// by inbound webhook deliveries; empty for ordinary CLI / Studio Launch /
// fork-spawned runs.
type RunSource struct {
	// Kind is the producer of this run (see RunSourceKind* consts).
	Kind string `json:"kind,omitempty" bson:"kind,omitempty"`
	// IssueID is the tracker-specific opaque id (e.g.
	// "native:55283bbc-…" or "github:repo#123") of the issue that
	// triggered the dispatch.
	IssueID string `json:"issue_id,omitempty" bson:"issue_id,omitempty"`
	// IssueIdentifier is the short, human-facing identifier the
	// tracker exposes (e.g. "55283bbc" or "123") — used in URLs and
	// in the studio's chip label.
	IssueIdentifier string `json:"issue_identifier,omitempty" bson:"issue_identifier,omitempty"`
	// IssueTitle is the issue's title at dispatch time. Snapshot —
	// not re-fetched on resume, so a later title edit doesn't
	// rewrite the historical run record.
	IssueTitle string `json:"issue_title,omitempty" bson:"issue_title,omitempty"`
	// ScheduleID is the stable schedule identity for
	// RunSourceKindSchedule runs: ScheduleEntry.Name (host-cron),
	// trigger.Subscription.ID (spine), cloudsched.ScheduledBot.ID
	// (cloud). Deliberately distinct from IssueID — the overlap gate
	// queries it (ListRunsBySchedule) and the issue index must not be
	// polluted with schedule identities.
	ScheduleID string `json:"schedule_id,omitempty" bson:"schedule_id,omitempty"`
	// ScheduleName is the human label of the schedule when it differs
	// from ScheduleID (display only).
	ScheduleName string `json:"schedule_name,omitempty" bson:"schedule_name,omitempty"`
	// RepoBindingKind/ID snapshot the installation attached at launch, not
	// the repository cloned to execute or persist state. Empty kind means
	// unknown legacy provenance; explicit "none" is a known absence.
	// Scalars deliberately survive the source's value-copy handoffs.
	RepoBindingKind string `json:"repo_binding_kind,omitempty" bson:"repo_binding_kind,omitempty"`
	RepoBindingID   string `json:"repo_binding_id,omitempty" bson:"repo_binding_id,omitempty"`
	// ClientID and ConversationID identify one browser profile's durable chat
	// tab when Kind == studio_chat. They are launch provenance only: the engine
	// treats them as opaque metadata, while the Studio uses them to recover a
	// missing tab→run link and cancel runs whose owning tab disappeared.
	ClientID       string `json:"client_id,omitempty" bson:"client_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty" bson:"conversation_id,omitempty"`
	// DeliveryID is the inbound webhook delivery that launched this run
	// (webhooks.Delivery._id) when Kind == webhook. It is the run->delivery
	// direction: the delivery's own RunID points the other way, and every
	// consumer of this class is keyed by RUN (the run-outcome spine loads
	// the terminal run, then asks each record kind "is this yours"). One
	// direction of provenance, never a second way to find a record.
	DeliveryID string `json:"delivery_id,omitempty" bson:"delivery_id,omitempty"`
	// PairID and IntakeID name the connector pair a RunSourceKindConnector
	// run launched for, and the stored event it was matched from.
	PairID   string `json:"pair_id,omitempty" bson:"pair_id,omitempty"`
	IntakeID string `json:"intake_id,omitempty" bson:"intake_id,omitempty"`
}

// ForkAnchor identifies where a forked run resumes inside the parent's
// execution graph. NodeID is the node whose turn we forked at; TurnIndex
// is the monotonic per-(node,iteration) index (0-based, populated by the
// OnStepFinish observer); LoopIter is the loop iteration count for that
// node when the snapshot was taken. RewindCode is true when the fork
// also reset the worktree to the snapshot's git ref (Phase 3+).
type ForkAnchor struct {
	NodeID     string `json:"node_id" bson:"node_id"`
	LoopIter   int    `json:"loop_iter" bson:"loop_iter"`
	TurnIndex  int    `json:"turn_index" bson:"turn_index"`
	RewindCode bool   `json:"rewind_code,omitempty" bson:"rewind_code,omitempty"`
}

// MergeStrategy enumerates how the run's commits are landed on the
// user's target branch at finalization (or via the deferred UI action).
type MergeStrategy string

const (
	MergeStrategySquash MergeStrategy = "squash"
	MergeStrategyMerge  MergeStrategy = "merge"
)

// MergeIntoOptOut reports whether a run's merge_into value is the
// operator's explicit opt-out a launch intent must not override. This is
// the ONE folded reading — case-insensitive, whitespace-trimmed, the way
// the runtime's finalize reads the same field — shared by the intent
// evaluator (routing.EvaluateAutoMerge) and the filesystem sweep net, and
// mirrored in the mongo sweep net's $expr: readers of one run doc must
// answer the same question, or a doc one net admits and the router
// declines rides the oldest-first sweep page for its whole lookback and
// starves newer landable runs behind the cap.
func MergeIntoOptOut(mergeInto string) bool {
	return strings.EqualFold(strings.TrimSpace(mergeInto), "none")
}

// RoutingPolicy is a run's launch-frozen outcome contract. The
// expressions speak the SAME language as the bot DSL's edge conditions
// (pkg/dsl/expr), resolved against the terminal checkpoint's outputs —
// the contract quotes the gates the bot already publishes instead of
// inventing a parallel vocabulary.
//
// The consumer-side rule is strict: an expression whose path is absent
// or whose value is not a bool NEVER yields an automatic action — it
// escalates. "converged + nothing blocking" has no generic
// representation across bots; only the contract knows the fields, so a
// missing field is a contract violation, not a false.
type RoutingPolicy struct {
	// Version of the policy SCHEMA (this struct), for consumers that
	// must refuse contracts newer than they understand.
	Version int `json:"version" bson:"version"`
	// SuccessWhen must evaluate to boolean true on the terminal
	// checkpoint for the run to be an auto-merge candidate.
	SuccessWhen string `json:"success_when" bson:"success_when"`
	// BlockWhen: if ANY evaluates to boolean true — or fails to
	// evaluate — the run never auto-merges, whatever SuccessWhen says.
	// This is where a bot's explicit blockers (a pending re-baseline
	// request, a re-anchor demand) are quoted.
	BlockWhen []string `json:"block_when,omitempty" bson:"block_when,omitempty"`
	// MergeInto is the branch a success lands on ("" = the run's
	// RepoRef default).
	MergeInto string `json:"merge_into,omitempty" bson:"merge_into,omitempty"`
	// MergeStrategy for the landing ("" = squash default).
	MergeStrategy MergeStrategy `json:"merge_strategy,omitempty" bson:"merge_strategy,omitempty"`
	// AllowedActions bounds what a consumer may do automatically:
	// "merge", "relaunch", "resume". Anything not listed escalates.
	AllowedActions []string `json:"allowed_actions,omitempty" bson:"allowed_actions,omitempty"`
	// MaxRelaunches caps automatic fresh relaunches across the run's
	// lineage (0 = never relaunch automatically). Mirrors the explicit
	// cap the forge-gate autofix reactor carries.
	MaxRelaunches int `json:"max_relaunches,omitempty" bson:"max_relaunches,omitempty"`
	// Hash pins the resolved contract: sha256 over the canonical JSON
	// of every field above, computed at launch. A consumer records it
	// with each decision so an audit can prove WHICH contract decided.
	Hash string `json:"hash,omitempty" bson:"hash,omitempty"`
}

// ComputeHash returns the canonical content hash of the policy (all
// fields except Hash itself, JSON-marshalled — struct field order is
// fixed, so the encoding is canonical).
func (p *RoutingPolicy) ComputeHash() string {
	if p == nil {
		return ""
	}
	c := *p
	c.Hash = ""
	// Canonical: the action SET is order-insensitive — sort a copy so
	// [merge relaunch] and [relaunch merge] are the same contract.
	c.AllowedActions = append([]string(nil), p.AllowedActions...)
	slices.Sort(c.AllowedActions)
	b, err := json.Marshal(&c)
	if err != nil {
		// Marshalling a plain struct of strings/ints cannot fail;
		// guard anyway rather than hash garbage.
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ContinuationState enumerates who owns a run's future after a
// terminal transition. Empty means the transition predates the typed
// bookkeeping (or the writer did not know) — consumers must treat it
// as unknown, never as final.
type ContinuationState string

const (
	// ContinuationRedeliveryPending: the queue still holds the message
	// (NAK'd); a runner will pick the run back up without anyone asking.
	ContinuationRedeliveryPending ContinuationState = "redelivery_pending"
	// ContinuationRetryArmed: a scheduled retry (quota window parking)
	// will resume the run at RetryState.RetryAfter.
	ContinuationRetryArmed ContinuationState = "retry_armed"
	// ContinuationFinal: no platform continuation exists — acting on
	// this run is now the consumer's decision.
	ContinuationFinal ContinuationState = "final"
)

// RunOutcomeMeta is the typed WHY of a status transition, persisted
// with it: the failure classification (ADR-095's Run.FailureCode — one
// taxonomy, not a parallel terminal_code) and the continuation
// ownership. Writers that know pass it; the store clears both fields
// on transitions that cannot carry them, so stale metadata can never
// describe a newer outcome. Continuation is a RUNNER-side statement —
// the engine does not know the queue topology, so engine failure paths
// persist code only (continuation stays unknown until the runner
// promotes it at the actual NAK / retry-arm / park).
type RunOutcomeMeta struct {
	// ExactQueuedAt optionally fences the transition to a publication's
	// marker (also on statuses past queued). It is not outcome data.
	ExactQueuedAt time.Time
	Code          FailureCode
	Continuation  ContinuationState
	// ContinuationUntil is written with a redelivery_pending Continuation
	// (Run.ContinuationUntil): the end of the run's capacity transit. A
	// stated continuation without it, or any other continuation, removes
	// the persisted instant; a transition that states none clears it with
	// the continuation.
	ContinuationUntil time.Time
	// EndReason is the typed WHY the run ended. It follows the FailureCode
	// discipline exactly — persisted only on the statuses that carry an
	// outcome (RunStatus.CarriesFailureCode), cleared by every transition
	// out of them, preserved across a same-status rewrite that states none
	// — so a resumed run cannot keep claiming why it once ended.
	EndReason RunEndReason
}

// MergeStatus enumerates the lifecycle of the merge step independently
// from the overall RunStatus — a finished run may still have a pending
// merge if AutoMerge was off.
type MergeStatus string

const (
	MergeStatusPending MergeStatus = "pending"
	MergeStatusMerged  MergeStatus = "merged"
	MergeStatusSkipped MergeStatus = "skipped"
	MergeStatusFailed  MergeStatus = "failed"
	// MergeStatusMerging is the claim state: exactly one worker holds
	// the right to perform the merge (ClaimMerge is a compare-and-set,
	// so two server replicas cannot both build a squash for the same
	// run). Every persisted exit from this state goes through
	// UpdateRunMergeIf, so a claimant that lost its claim (staleness
	// steal) cannot overwrite the outcome of the worker that took over.
	MergeStatusMerging MergeStatus = "merging"
	// MergeStatusConflicted means `git merge --squash` produced
	// content conflicts and the worktree is currently in the
	// conflicted state (UU paths, markers on disk). The operator
	// resolves via the in-studio editor or aborts; once every file
	// is staged, the finalize endpoint commits the squash and the
	// status flips to "merged".
	MergeStatusConflicted MergeStatus = "conflicted"
)

// RunMergeUpdate is the full merge bookkeeping written by one merge
// transition. UpdateRunMergeIf persists it atomically, conditioned on
// the current MergeStatus — the single choke point every merge-side
// writer goes through, so a racing writer cannot clobber a state
// another worker already landed (in particular: nobody can overwrite
// "merged"). Empty string fields are cleared on the run, mirroring the
// omitempty semantics a full SaveRun would have.
type RunMergeUpdate struct {
	Status              MergeStatus
	MergedCommit        string
	MergedInto          string
	MergeStrategy       MergeStrategy
	PendingMergeMessage string
	PendingMergeInto    string
	// ExpectClaimedAt scopes an exit from "merging" to ONE claim: when
	// non-zero, the CAS additionally requires the persisted
	// MergeClaimedAt to equal it (the token ClaimMerge returned). A
	// claimant whose claim was stolen for staleness then matches
	// nothing — it cannot consume the live claimant's claim, so a late
	// failure write can never overwrite the state of the worker that
	// took over. Zero skips the check (exits from non-merging states,
	// which carry no claim).
	ExpectClaimedAt time.Time
	// ExpectBirth anchors the exit to the run its caller loaded: a
	// successor recreated under the same ID answers
	// ErrRunDataIdentityChanged instead of receiving the original's
	// outcome. Zero skips the check.
	ExpectBirth ExpectedBirth
}

// ExpectedBirth is the birth a merge compare-and-set expects to find. When
// Check, the CAS also requires the stored birth to equal ID — "" is the
// historical empty birth, not "unset"; a different birth answers
// ErrRunDataIdentityChanged. The zero value skips the check.
type ExpectedBirth struct {
	ID    string
	Check bool
}

// ExpectBirthOf is the expectation of r's own birth; r must be non-nil.
func ExpectBirthOf(r *Run) ExpectedBirth {
	return ExpectedBirth{ID: r.BirthID, Check: true}
}

// Verify answers ErrRunDataIdentityChanged when e checks and the birth
// stored under runID differs from the expected one.
func (e ExpectedBirth) Verify(runID, stored string) error {
	if !e.Check || stored == e.ID {
		return nil
	}
	return fmt.Errorf("store: run %s holds birth %q, expected %q: %w", runID, stored, e.ID, ErrRunDataIdentityChanged)
}

// NodeSessionSlot is the durable persist slot for one LLM node (ADR-089).
// StateRef names a blob in BackendSessionStore. Empty StateRef means the
// slot is not rehydratable (id-only is not a slot).
type NodeSessionSlot struct {
	Backend         string `json:"backend"`
	SessionID       string `json:"session_id,omitempty"`
	Fingerprint     string `json:"fingerprint,omitempty"`
	StateRef        string `json:"state_ref,omitempty"`
	ConversationRef string `json:"conversation_ref,omitempty"`
}

// SessionLedgerEntry is one session's entry of Checkpoint.SessionLedger.
type SessionLedgerEntry struct {
	SessionID string   `json:"session_id" bson:"session_id"`
	Tasks     []string `json:"tasks" bson:"tasks"`
}

// NodeFailureStreak is one node's entry of Checkpoint.NodeFailureStreaks.
//
// Fingerprint is a digest, never the failure's text: a checkpoint holds no
// command output. It is salted with the run and the node, so two runs that
// failed alike do not carry the same value.
type NodeFailureStreak struct {
	Fingerprint string `json:"fingerprint" bson:"fingerprint"`
	// Count is how many executions in a row ended on Fingerprint.
	Count int `json:"count" bson:"count"`
}

// Checkpoint captures the runtime state at a pause point (human node or
// backend interaction), enabling exact resume without replaying upstream nodes.
//
// The checkpoint embedded in run.json is the authoritative source of truth for
// resume. Events (events.jsonl) are observational only — they are not replayed
// to reconstruct state. If the checkpoint is lost, recovery is not possible via
// event replay. The separate interaction file (interactions/<id>.json) is a
// convenience for tooling; InteractionQuestions is embedded here for resilience.
type Checkpoint struct {
	NodeID             string                    `json:"node_id" bson:"node_id"`                                               // the node where we paused
	InteractionID      string                    `json:"interaction_id" bson:"interaction_id,omitempty"`                       // pending interaction ID
	Outputs            map[string]map[string]any `json:"outputs" bson:"outputs"`                                               // per-node outputs accumulated so far
	LoopCounters       map[string]int            `json:"loop_counters" bson:"loop_counters"`                                   // current loop iteration counts
	RoundRobinCounters map[string]int            `json:"round_robin_counters,omitempty" bson:"round_robin_counters,omitempty"` // round-robin router counters (keyed by router node ID)
	// LoopPreviousOutput / LoopCurrentOutput preserve the rotating snapshot
	// of source-node outputs at each loop-edge traversal so that
	// {{loop.<name>.previous_output}} resolves correctly across resume.
	// Without these, a paused/failed run would lose the prior-iteration
	// snapshot and the very next iteration would see nil.
	LoopPreviousOutput map[string]map[string]any `json:"loop_previous_output,omitempty" bson:"loop_previous_output,omitempty"`
	LoopCurrentOutput  map[string]map[string]any `json:"loop_current_output,omitempty" bson:"loop_current_output,omitempty"`
	// LoopBudgetMarks preserves what each loop had consumed, per budget
	// dimension, at its last back-edge crossing (or at loop entry) — the
	// basis on which the runtime prices one more iteration against the
	// budget's remaining allowance. Without it a resume landing on a
	// loop's decision node would cross with no measurement and launch a
	// pass the budget cannot fund, which is exactly the stranding the
	// affordability guard exists to prevent.
	LoopBudgetMarks map[string]map[string]float64 `json:"loop_budget_marks,omitempty" bson:"loop_budget_marks,omitempty"`
	// LoopBudgetSizes preserves, per loop with a sized_by clause (#2677),
	// the work signal's reading at the loop's last mark — the denominator
	// of the scale the next crossing's pricing applies. Without it a
	// resumed run would price the crossing it lands on unscaled: the
	// pessimistic first-pass pricing the clause exists to lift.
	LoopBudgetSizes map[string]float64 `json:"loop_budget_sizes,omitempty" bson:"loop_budget_sizes,omitempty"`
	// LoopBudgetMarksV is the format version of LoopBudgetMarks. Version 2
	// marks are measured at a loop's entry or back-edge; earlier engines also
	// wrote the run-start baseline for loops never entered at their head, a
	// zero the resume must not read as a price.
	LoopBudgetMarksV int            `json:"loop_budget_marks_v,omitempty" bson:"loop_budget_marks_v,omitempty"`
	ArtifactVersions map[string]int `json:"artifact_versions" bson:"artifact_versions"` // next artifact version per node
	// Artifacts stores the non-reconstructible values in the exact logical
	// publish-name snapshot. ArtifactOwners carries the complete logical catalog;
	// when a value equals its owner's Output it is omitted here to avoid embedding
	// large bodies twice in Mongo's run document. A verified historical alias can
	// also be omitted when its revision sets ValueFromRevision; unverified and
	// ownerless values remain explicit here.
	Artifacts map[string]map[string]any `json:"artifacts,omitempty" bson:"artifacts,omitempty"`
	// ArtifactOwners is the complete logical snapshot catalog and keeps the
	// producing node even when the value is compacted out of Artifacts or no
	// verified physical revision can be claimed. Rewind and fork use it to prune
	// fallback values without turning ownership into provenance.
	ArtifactOwners map[string]string `json:"artifact_owners,omitempty" bson:"artifact_owners,omitempty"`
	// ArtifactsKnown distinguishes an intentionally empty current logical catalog
	// from a checkpoint written before Artifacts/ArtifactOwners were persisted.
	// Older checkpoints continue to rebuild best-effort values from Outputs.
	ArtifactsKnown bool `json:"artifacts_known,omitempty" bson:"artifacts_known,omitempty"`
	// ArtifactRevisions binds each logical publish name to its selected physical
	// artifact identity. Unless Unverified is set, that is the exact body exposed
	// through {{artifacts.<name>}}. Version counters alone cannot recover this
	// when several nodes share a publish name or parallel branches allocate
	// different versions.
	ArtifactRevisions map[string]ArtifactRevisionRef `json:"artifact_revisions,omitempty" bson:"artifact_revisions,omitempty"`
	// ArtifactRevisionsKnown distinguishes a current checkpoint whose exposed
	// artifact set is intentionally empty (for example after rewind) from a
	// legacy checkpoint that predates ArtifactRevisions and may use the run's
	// ArtifactIndex as a compatibility fallback.
	ArtifactRevisionsKnown bool `json:"artifact_revisions_known,omitempty" bson:"artifact_revisions_known,omitempty"`
	// SelectedIncoming records, per destination node, the incoming edges
	// that routing actually selected for the current visit of that node.
	// buildNodeInputRS applies with-mappings only from those edges so an
	// unselected conditional sibling cannot clobber a selected path
	// (issue #484). Absent on checkpoints written before the field
	// existed — the resolver then falls back to "every incoming edge
	// whose source has produced output".
	SelectedIncoming map[string][]IncomingEdge `json:"selected_incoming,omitempty" bson:"selected_incoming,omitempty"`
	// SettledIncoming records, per convergence node, the incoming edges a
	// fan-out invocation stabilized on whose source produced no output —
	// every branch failed, or the collection fanned over was empty. It has
	// to survive the checkpoint because that failure is exactly what parks
	// the run: a resume restarts AT the convergence node without replaying
	// the fan-out, so a volatile marker would be gone at the one moment it
	// is needed. Kept apart from SelectedIncoming, which a loop head's
	// back-edge replaces on re-entry. Each edge is revalidated against the
	// current graph at resolve time, so a `resume --force` against an
	// edited .bot drops the identities that no longer match rather than
	// the whole set.
	SettledIncoming map[string][]IncomingEdge `json:"settled_incoming,omitempty" bson:"settled_incoming,omitempty"`
	Vars            map[string]any            `json:"vars" bson:"vars"` // resolved workflow variables
	// InteractionQuestions embeds the questions from the interaction record
	// so that resume is self-sufficient even if the interaction file is deleted.
	InteractionQuestions map[string]any `json:"interaction_questions,omitempty" bson:"interaction_questions,omitempty"`
	// BackendSessionID is the session ID of a blocked backend, enabling
	// re-invocation with session: inherit on resume.
	BackendSessionID string `json:"backend_session_id,omitempty" bson:"backend_session_id,omitempty"`
	// BackendSessionFingerprint is the provider fingerprint that produced
	// BackendSessionID. Checkpointed beside the id because the id alone
	// is not usable on a `session: fork` resume: the backend drops a fork
	// whose parent provider it cannot identify, to avoid cross-provider
	// thinking-block 400s. Empty on checkpoints written before this field
	// existed — absent stays "unknown", the conservative reading.
	BackendSessionFingerprint string `json:"backend_session_fingerprint,omitempty" bson:"backend_session_fingerprint,omitempty"`
	// SessionLedger is the run's record of background work that died with a
	// CLI session's last process, one entry per session id (see
	// delegate.SessionLedger): whichever node resumes that session later — a
	// retry, a loop re-entry, a resumed run on another replica — tells the
	// agent the work is gone. Sorted by session id. Absent on checkpoints
	// written before it existed: an empty ledger, the pre-ledger behaviour.
	SessionLedger []SessionLedgerEntry `json:"session_ledger,omitempty" bson:"session_ledger,omitempty"`
	// BackendName identifies which backend was used.
	BackendName string `json:"backend_name,omitempty" bson:"backend_name,omitempty"`
	// BackendConversation is the opaque, backend-specific persisted
	// conversation captured at the moment of an ask_user pause. On
	// resume, the backend rehydrates from this blob (claw: []api.Message)
	// and appends a tool_result block answering BackendPendingToolUseID,
	// avoiding a stateless restart from system+user prompts.
	BackendConversation json.RawMessage `json:"backend_conversation,omitempty" bson:"backend_conversation,omitempty"`
	// BackendPermissionInput carries the validated argument object from the gate.
	BackendPermissionInput json.RawMessage `json:"backend_permission_input,omitempty" bson:"backend_permission_input,omitempty"`
	// BackendPendingToolUseID is the ID of the tool_use block awaiting
	// an answer in BackendConversation. Required when BackendConversation
	// is non-nil.
	BackendPendingToolUseID string `json:"backend_pending_tool_use_id,omitempty" bson:"backend_pending_tool_use_id,omitempty"`
	// BackendCommandNarrowing is the workspace-command `allowed-tools:`
	// narrowing the paused generation held (#1717), marshalled
	// delegate.CommandNarrowingState kept opaque here like the
	// conversation. The resumed generation re-pins the bound: the
	// operator's answer approved one call, not the restriction's lifting.
	// Absent on checkpoints written before the field existed — the
	// pre-field behaviour, a resumed generation that restarts unbounded.
	BackendCommandNarrowing json.RawMessage `json:"backend_command_narrowing,omitempty" bson:"backend_command_narrowing,omitempty"`
	// BackendSessionStranded records that BackendConversation is the turns
	// of a crossing that held none of its session's history (a relayed
	// mirror gap, or a seed the sandbox channel refused — #2461). The
	// stranding travels WITH the pause so a resumed crossing keeps its own
	// captures out of the session store instead of replacing it. Absent on
	// checkpoints written before the field existed — the pre-field
	// behaviour, which is exactly the residual it closes, so only a pause
	// written by a runner that knows the fact can carry it.
	BackendSessionStranded bool `json:"backend_session_stranded,omitempty" bson:"backend_session_stranded,omitempty"`
	// NodeSessions holds persist slots (ADR-089). Keyed by session_slot when
	// authored, otherwise by node id for backward compatibility.
	NodeSessions map[string]NodeSessionSlot `json:"node_sessions,omitempty" bson:"node_sessions,omitempty"`
	// BackendSessionStateRef is the in-flight CLI ask_user pack (ADR-089).
	// Distinct from NodeSessions: that map is the last *completed* visit.
	BackendSessionStateRef string `json:"backend_session_state_ref,omitempty" bson:"backend_session_state_ref,omitempty"`
	// NodeAttempts records prior failed attempts per (node_id, error_code) so
	// that resume preserves the recovery dispatcher's retry budget. Outer key
	// is the node ID, inner key is the runtime error code (string-typed).
	NodeAttempts map[string]map[string]int `json:"node_attempts,omitempty" bson:"node_attempts,omitempty"`
	// NodeFailureStreaks records, per tool node, the last failure of its
	// command and how many executions in a row ended on it, so the count a
	// permanent verdict is taken on (TOOL_FAILED_PERMANENT on an identical
	// repeat) survives the engine that started it: a resume on another
	// replica continues it. Keyed by node ID. A node's entry leaves with its
	// success, with a failure of another kind, and with a rewind that replays
	// it. Absent on checkpoints written before the field existed, and on
	// those of an engine whose limit is off: no streak, the pre-field
	// behaviour.
	NodeFailureStreaks map[string]NodeFailureStreak `json:"node_failure_streaks,omitempty" bson:"node_failure_streaks,omitempty"`
	// RecoveryPause marks a pause written by the recovery dispatcher
	// (RecoveryPauseForHuman) for a node whose execution FAILED. The node
	// still owes its work: the answer that resumes the run is the
	// operator's acknowledgement that the cause is addressed, never the
	// node's output, and resume re-executes the node. RecoveryCode is the
	// classified failure the pause was written for (AUTH_FAILED,
	// BUDGET_EXCEEDED, …). Both are cleared with the pause pointer once a
	// resume claims the run.
	RecoveryPause bool   `json:"recovery_pause,omitempty" bson:"recovery_pause,omitempty"`
	RecoveryCode  string `json:"recovery_code,omitempty" bson:"recovery_code,omitempty"`

	// BudgetTokensUsed / BudgetCostUSD / BudgetIterationsUsed / BudgetElapsedNS
	// persist the run-scoped SharedBudget consumption so a resume continues
	// from what was already spent instead of re-granting the full
	// max_tokens / max_cost_usd / max_iterations / max_duration allowance.
	// Without them a run that auto-resumes (dispatcher retry, transient
	// failure) could spend an unbounded multiple of its declared budget, and
	// the max_iterations runaway-loop guard would reset on every resume.
	// Zero/omitted on legacy checkpoints (a fresh budget — the prior behaviour).
	ResumePauseCostReadings []ResumePauseCostReading `json:"resume_pause_cost_readings,omitempty" bson:"resume_pause_cost_readings,omitempty"`
	BudgetTokensUsed        int                      `json:"budget_tokens_used,omitempty" bson:"budget_tokens_used,omitempty"`
	BudgetCostUSD           float64                  `json:"budget_cost_usd,omitempty" bson:"budget_cost_usd,omitempty"`
	// BudgetUnpricedTokens / BudgetUnpricedNodes carry the volume the cost
	// axis could not price. Absent from checkpoints written before they
	// existed, which restores as zero — the prior behaviour.
	BudgetUnpricedTokens int `json:"budget_unpriced_tokens,omitempty" bson:"budget_unpriced_tokens,omitempty"`
	BudgetUnpricedNodes  int `json:"budget_unpriced_nodes,omitempty" bson:"budget_unpriced_nodes,omitempty"`
	// BudgetUnreportedCalls counts the LLM calls whose usage the provider
	// did not report in full. Absent from earlier checkpoints, which
	// restores as zero — the prior behaviour.
	BudgetUnreportedCalls int   `json:"budget_unreported_calls,omitempty" bson:"budget_unreported_calls,omitempty"`
	BudgetIterationsUsed  int   `json:"budget_iterations_used,omitempty" bson:"budget_iterations_used,omitempty"`
	BudgetElapsedNS       int64 `json:"budget_elapsed_ns,omitempty" bson:"budget_elapsed_ns,omitempty"`
	// CostUSDTotal is the run's cumulative LLM spend across ALL execution
	// segments. Persisted so the daily-spend-cap ledger (a monotonic max of
	// the per-run cumulative) keeps climbing after a resume instead of
	// restarting from 0 — otherwise post-resume spend stays invisible to the
	// cap until it re-exceeds the pre-pause peak.
	CostUSDTotal         float64               `json:"cost_usd_total,omitempty" bson:"cost_usd_total,omitempty"`
	CorrectionAccounting *CorrectionAccounting `json:"correction_accounting,omitempty" bson:"correction_accounting,omitempty"`
	// FiredEvents is the sticky run-scoped emit/wait registry. Persisting it
	// prevents a resumed branch from waiting forever on an event emitted by a
	// sibling whose durable cursor is already Completed and will not replay.
	FiredEvents map[string]map[string]any `json:"fired_events,omitempty" bson:"fired_events,omitempty"`

	// Parallel captures an in-flight fan-out invocation. The router remains
	// the trunk checkpoint NodeID; each branch carries its own cursor and loop
	// state so restart/resume can continue incomplete branches without
	// replaying completed nodes or sharing iteration counters with siblings.
	Parallel *ParallelCheckpoint `json:"parallel,omitempty" bson:"parallel,omitempty"`
}

// PausedNodeID returns the operator-facing node that owns the pending
// interaction. Parallel checkpoints stay anchored on their router for exact
// runtime resume, while the actual human gate is stored in PendingNodeID.
func (c *Checkpoint) PausedNodeID() string {
	if c == nil {
		return ""
	}
	if c.Parallel != nil && c.Parallel.PendingNodeID != "" {
		return c.Parallel.PendingNodeID
	}
	return c.NodeID
}

// ParallelCheckpoint is the durable state of one fan_out_all, fan_out_each,
// or llm-multi invocation. InvocationKey includes the router's enclosing loop
// path, distinguishing repeated visits to the same router deterministically.
type ParallelCheckpoint struct {
	RouterNodeID  string                       `json:"router_node_id" bson:"router_node_id"`
	InvocationKey string                       `json:"invocation_key" bson:"invocation_key"`
	Branches      map[string]*BranchCheckpoint `json:"branches" bson:"branches"`
	// PendingBranchID/PendingNodeID identify the single interaction that
	// paused the parent run. Empty during ordinary crash-recovery checkpoints.
	PendingBranchID             string         `json:"pending_branch_id,omitempty" bson:"pending_branch_id,omitempty"`
	PendingNodeID               string         `json:"pending_node_id,omitempty" bson:"pending_node_id,omitempty"`
	PendingInteractionID        string         `json:"pending_interaction_id,omitempty" bson:"pending_interaction_id,omitempty"`
	PendingInteractionQuestions map[string]any `json:"pending_interaction_questions,omitempty" bson:"pending_interaction_questions,omitempty"`
	// Artifact allocations make a branch execution key idempotent across a
	// restart. NextArtifactVersion is the allocator cursor per publishing node.
	ArtifactAllocations map[string]int `json:"artifact_allocations,omitempty" bson:"artifact_allocations,omitempty"`
	NextArtifactVersion map[string]int `json:"next_artifact_version,omitempty" bson:"next_artifact_version,omitempty"`
}

// BranchCheckpoint is a branch-private execution scope. Outputs contains only
// values produced inside the branch; the immutable parent snapshot is rebuilt
// by the router when the invocation resumes.
type BranchCheckpoint struct {
	BranchID           string                         `json:"branch_id" bson:"branch_id"`
	StartNodeID        string                         `json:"start_node_id" bson:"start_node_id"`
	CurrentNodeID      string                         `json:"current_node_id,omitempty" bson:"current_node_id,omitempty"`
	Outputs            map[string]map[string]any      `json:"outputs,omitempty" bson:"outputs,omitempty"`
	Artifacts          map[string]map[string]any      `json:"artifacts,omitempty" bson:"artifacts,omitempty"`             // expanded for V1 mixed-version readers
	ArtifactOwners     map[string]string              `json:"artifact_owners,omitempty" bson:"artifact_owners,omitempty"` // complete logical catalog
	ArtifactVersions   map[string]int                 `json:"artifact_versions,omitempty" bson:"artifact_versions,omitempty"`
	ArtifactRevisions  map[string]ArtifactRevisionRef `json:"artifact_revisions,omitempty" bson:"artifact_revisions,omitempty"`
	LoopCounters       map[string]int                 `json:"loop_counters,omitempty" bson:"loop_counters,omitempty"`
	LoopPreviousOutput map[string]map[string]any      `json:"loop_previous_output,omitempty" bson:"loop_previous_output,omitempty"`
	LoopCurrentOutput  map[string]map[string]any      `json:"loop_current_output,omitempty" bson:"loop_current_output,omitempty"`
	LoopBudgetMarks    map[string]map[string]float64  `json:"loop_budget_marks,omitempty" bson:"loop_budget_marks,omitempty"`
	LoopBudgetSizes    map[string]float64             `json:"loop_budget_sizes,omitempty" bson:"loop_budget_sizes,omitempty"`
	SelectedIncoming   map[string][]IncomingEdge      `json:"selected_incoming,omitempty" bson:"selected_incoming,omitempty"`
	// SettledIncoming is the branch-private twin of Checkpoint.SettledIncoming:
	// the floor a NESTED fan-out left on a convergence inside this branch.
	SettledIncoming  map[string][]IncomingEdge `json:"settled_incoming,omitempty" bson:"settled_incoming,omitempty"`
	JoinNodeID       string                    `json:"join_node_id,omitempty" bson:"join_node_id,omitempty"`
	TerminalNodeID   string                    `json:"terminal_node_id,omitempty" bson:"terminal_node_id,omitempty"`
	Completed        bool                      `json:"completed,omitempty" bson:"completed,omitempty"`
	TerminatedAtDone bool                      `json:"terminated_at_done,omitempty" bson:"terminated_at_done,omitempty"`
	// CostUSD is this branch's cumulative LLM spend for the current
	// invocation. The daily spend cap records per-branch spend under a
	// monotonic-max ledger key, so a resumed branch must restart its
	// accumulator from the persisted total rather than from zero —
	// otherwise the post-resume nodes' spend is max()'d away.
	CostUSD float64 `json:"cost_usd,omitempty" bson:"cost_usd,omitempty"`
	// ResumeAnswers is populated transiently from the answered interaction.
	// It is persisted before the resumed runner is claimed, so another crash
	// in that window still has the answer needed to finish the human node.
	ResumeAnswers  map[string]any `json:"resume_answers,omitempty" bson:"resume_answers,omitempty"`
	ResumeAnswered bool           `json:"resume_answered,omitempty" bson:"resume_answered,omitempty"`
}

// IncomingEdge identifies a workflow edge that actually fired into a node
// for the current visit. Identity is the routing shape (from/to plus the
// guard and loop/foreach marks), not the with-mapping list: two edges
// between the same pair with different conditions are distinct.
type IncomingEdge struct {
	From          string `json:"from" bson:"from"`
	To            string `json:"to" bson:"to"`
	Condition     string `json:"condition,omitempty" bson:"condition,omitempty"`
	Negated       bool   `json:"negated,omitempty" bson:"negated,omitempty"`
	ExpressionSrc string `json:"expression,omitempty" bson:"expression,omitempty"`
	IsElse        bool   `json:"else,omitempty" bson:"else,omitempty"`
	LoopName      string `json:"loop,omitempty" bson:"loop,omitempty"`
	ForeachName   string `json:"foreach,omitempty" bson:"foreach,omitempty"`
}

// ---------------------------------------------------------------------------
// Artifact — structured output of a node
// ---------------------------------------------------------------------------

// Artifact is a versioned output persisted under artifacts/<node>/<version>.json.
type Artifact struct {
	RunID   string         `json:"run_id" bson:"run_id"`
	NodeID  string         `json:"node_id" bson:"node_id"`
	Version int            `json:"version" bson:"version"`
	Data    map[string]any `json:"data" bson:"data"`
	// Labels categorise the artifact (e.g. "plan", "verdict") so the studio
	// can group artifacts by label. Sourced from the node's DSL
	// `artifact_labels:` plus a shape heuristic (pkg/artifactlabels). Empty
	// on legacy artifacts written before this field existed.
	Labels []string `json:"labels,omitempty" bson:"labels,omitempty"`
	// Contract binds this output to its logical reference, producer revision,
	// schema and dependencies. Nil is the legacy artifact shape and remains
	// readable during the rollout.
	Contract  *ArtifactContract `json:"contract,omitempty" bson:"contract,omitempty"`
	WrittenAt time.Time         `json:"written_at" bson:"written_at"`
}

// ArtifactDependency records the artifact revision consumed while producing
// an output. A resume must not silently feed an incompatible or missing
// revision to a downstream node.
type ArtifactDependency struct {
	LogicalRef string `json:"logical_ref" bson:"logical_ref"`
	NodeID     string `json:"node_id,omitempty" bson:"node_id,omitempty"`
	Version    int    `json:"version" bson:"version"`
	Required   bool   `json:"required,omitempty" bson:"required,omitempty"`
}

// ArtifactRevisionRef identifies one persisted artifact revision. Checkpoints
// store it by the alias visible to the workflow. ContractLogicalRef preserves
// the immutable name in the artifact body when a forced source migration
// exposes that same physical revision through a renamed alias.
type ArtifactRevisionRef struct {
	NodeID             string `json:"node_id" bson:"node_id"`
	Version            int    `json:"version" bson:"version"`
	ContractLogicalRef string `json:"contract_logical_ref,omitempty" bson:"contract_logical_ref,omitempty"`
	// ValueFromRevision means the logical value body is intentionally omitted
	// from Checkpoint.Artifacts and must be restored from this immutable
	// revision. It is used for historical aliases whose value differs from the
	// producer's latest checkpoint output, avoiding a second large body in the
	// Mongo run document.
	ValueFromRevision bool `json:"value_from_revision,omitempty" bson:"value_from_revision,omitempty"`
	// Unverified keeps the producer binding needed to preserve and invalidate
	// the logical checkpoint value after report mode could not read the
	// physical body. It must not be emitted as a verified dependency; a later
	// successful load clears the marker.
	Unverified bool `json:"unverified,omitempty" bson:"unverified,omitempty"`
}

// ArtifactContract is the durable restart contract for one logical output.
// runtime.ValidateArtifactContracts is what reads it, before a resume or a
// rewind may mutate the run.
type ArtifactContract struct {
	LogicalRef       string `json:"logical_ref" bson:"logical_ref"`
	ProducerNode     string `json:"producer_node" bson:"producer_node"`
	ProducerRevision string `json:"producer_revision,omitempty" bson:"producer_revision,omitempty"`
	Version          int    `json:"version" bson:"version"`
	Schema           string `json:"schema,omitempty" bson:"schema,omitempty"`
	// SchemaHash fingerprints the resolved schema DEFINITION. Schema alone is
	// a label: editing a schema's fields — the change that actually
	// invalidates a persisted artifact, because a downstream node reads
	// `outputs.x.field` — keeps the name, while renaming an unchanged schema
	// changes no shape at all. Empty on artifacts written before this field
	// existed and on nodes with no declared output schema; the name
	// comparison stays the fallback for both.
	SchemaHash   string               `json:"schema_hash,omitempty" bson:"schema_hash,omitempty"`
	Dependencies []ArtifactDependency `json:"dependencies,omitempty" bson:"dependencies,omitempty"`

	// Mutable and Effects are RESERVED: they are persisted and exposed, and
	// nothing writes Mutable or reads either one today. Said plainly so the
	// next reader does not take a value here for a decision the engine makes
	// — an earlier comment claimed Effects' vocabulary was "understood",
	// which would have made a stale `["persist"]` look load-bearing.
	//
	// Mutable is intended to mark an output a re-execution may legitimately
	// replace; Effects to describe the publishing policy ("persist" for a
	// store write, "external" for an output whose production also touched
	// something outside the run). Effects is metadata for admission, never a
	// request to replay an external side effect. Give either one a reader
	// before giving it a meaning.
	Mutable bool     `json:"mutable,omitempty" bson:"mutable,omitempty"`
	Effects []string `json:"effects,omitempty" bson:"effects,omitempty"`
}

// ---------------------------------------------------------------------------
// Interaction — human input/output exchange
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// AttachmentRecord — per-run binary input metadata
// ---------------------------------------------------------------------------

// AttachmentRecord is the lightweight metadata persisted for one
// attachment uploaded as part of a run. The bytes themselves live
// in the storage backend (filesystem or S3). Only metadata is
// attached to Run.Attachments so run.json / Mongo documents stay
// compact and replayable.
type AttachmentRecord struct {
	// Name is the declared attachment name from the .bot
	// `attachments:` block (e.g. "logo", "spec").
	Name string `json:"name" bson:"name"`
	// OriginalFilename is the filename provided by the uploader
	// before the server normalised it. Preserved so the resolved
	// path stays human-readable to agents inspecting the file.
	OriginalFilename string `json:"original_filename" bson:"original_filename"`
	// MIME is the validated content type after server-side sniff
	// (http.DetectContentType on the first 512 bytes).
	MIME string `json:"mime" bson:"mime"`
	// Size is the byte length of the upload as stored.
	Size int64 `json:"size" bson:"size"`
	// SHA256 is the hex-encoded SHA-256 of the upload, computed
	// streaming during ingestion.
	SHA256 string `json:"sha256" bson:"sha256"`
	// CreatedAt is the time the upload was promoted to the run
	// (i.e. moved out of the staging area into the run-scoped
	// storage).
	CreatedAt time.Time `json:"created_at" bson:"created_at"`
	// StorageRef is the canonical key in the storage backend.
	// For the filesystem backend this is the path relative to the
	// store root (e.g. "runs/<id>/attachments/<name>/<filename>").
	// For the S3 backend it is the object key
	// (e.g. "attachments/<id>/<name>/<filename>"). Callers should
	// not parse this — go through RunStore.OpenAttachment instead.
	StorageRef string `json:"storage_ref" bson:"storage_ref"`
}

// ---------------------------------------------------------------------------
// Interaction — human input/output exchange
// ---------------------------------------------------------------------------

// Interaction kinds (ADR-081). The zero value ("") is a legacy/blocking
// pause interaction — the run is paused_waiting_human on it.
const (
	// InteractionKindAsync is a non-blocking question posted by an
	// interaction: async agent via the ask_user_async tool. The run keeps
	// executing; pending = AnsweredAt == nil.
	InteractionKindAsync = "async"
	// InteractionKindAwait is the synthetic pause interaction created when
	// an agent calls the await_answers tool while async questions are
	// still pending. Its Questions carry the pending async interaction IDs.
	InteractionKindAwait = "await"
	// InteractionKindRecovery is the synthetic pause interaction the
	// recovery dispatcher writes for a FAILED node (Checkpoint.RecoveryPause).
	// Its answer acknowledges that the cause is addressed; it is never the
	// node's output — the node re-executes on resume.
	InteractionKindRecovery = "recovery"
)

// Interaction records a human pause/resume exchange.
type Interaction struct {
	ID          string         `json:"id" bson:"interaction_id"`
	RunID       string         `json:"run_id" bson:"run_id"`
	NodeID      string         `json:"node_id" bson:"node_id"`
	Kind        string         `json:"kind,omitempty" bson:"kind,omitempty"` // "" (blocking pause) | InteractionKindAsync | InteractionKindAwait | InteractionKindRecovery
	RequestedAt time.Time      `json:"requested_at" bson:"requested_at"`
	AnsweredAt  *time.Time     `json:"answered_at,omitempty" bson:"answered_at,omitempty"`
	Questions   map[string]any `json:"questions,omitempty" bson:"questions,omitempty"`
	Answers     map[string]any `json:"answers,omitempty" bson:"answers,omitempty"`
	// Turns is the ordered companion↔human dialogue for a review gate
	// (interaction: review). The gate re-pauses on the same interaction ID
	// each round and appends a turn, so the whole conversation lives here
	// and re-renders verbatim on resume. Empty for ordinary single-shot
	// human pauses.
	Turns []InteractionTurn `json:"turns,omitempty" bson:"turns,omitempty"`
	// TenantID mirrors Run.TenantID so cross-tenant access checks can
	// be enforced at the interaction layer too. Empty for legacy
	// filesystem records.
	TenantID string `json:"tenant_id,omitempty" bson:"tenant_id,omitempty"`
	// RetiredAt marks a question the run no longer asks — set when a
	// rewind invalidates the node that posted it.
	//
	// ADR-081's async pair is level-triggered against the STORE, not the
	// checkpoint: await_answers parks until the pending list is empty and
	// returns every answered record. So a rewind that only cleared the
	// checkpoint pointer left its questions live, and the replayed node
	// blocked on the union of its new questions and the abandoned ones —
	// or mixed pre- and post-rewind answers into one output. A retired
	// record is in neither list.
	RetiredAt *time.Time `json:"retired_at,omitempty" bson:"retired_at,omitempty"`
}

// InteractionTurn is one message in a guided review-gate dialogue.
// The companion (an LLM that walks the human through testing the change)
// and the human alternate turns until the gate squash-merges.
type InteractionTurn struct {
	Role    string         `json:"role" bson:"role"`                           // "companion" | "human"
	Content string         `json:"content,omitempty" bson:"content,omitempty"` // rendered companion message, or the human's reply text
	Verdict map[string]any `json:"verdict,omitempty" bson:"verdict,omitempty"` // companion's structured verdict (decision/confidence/blockers)
	At      time.Time      `json:"at" bson:"at"`
}

// WorkflowSourceFile is one file of the unit a run executed, as at launch.
type WorkflowSourceFile struct {
	// Path is the slash path from the unit's root: "main.bot", "lib/x.bot".
	Path string `json:"path" bson:"path"`
	Text string `json:"text" bson:"text"`
}
