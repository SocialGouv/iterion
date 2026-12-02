package bundle

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/internal/yamlx"

	gitlib "github.com/SocialGouv/iterion/pkg/git"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	"github.com/SocialGouv/iterion/pkg/retrypolicy"
)

// CurrentManifestSchema is the manifest schema version this build understands.
// Bumped only on breaking changes; minor additive fields use the reserved
// `Compat` map to avoid forcing a version bump on every new key.
const CurrentManifestSchema = 1

// maxIconLen caps the manifest `icon:` value. Generous enough for any
// multi-codepoint emoji sequence (ZWJ families run ~25 bytes) while
// rejecting prose.
const maxIconLen = 32

// Manifest is the parsed `manifest.yaml` shipped at the bundle root.
// All fields are optional except SchemaVersion, which defaults to 1 when
// omitted (treated as "explicit v1"). Future minor extensions add to
// Compat without changing SchemaVersion.
type Manifest struct {
	// Name is the bundle's technical id (falls back to the file stem
	// when empty). Distinct from the workflow's own name. Surfaced in
	// the studio's bundle picker, `iterion bots list`, and on the run
	// header next to the workflow name.
	Name string `yaml:"name"`

	// DisplayName is the bundle's friendly persona — the name an
	// operator actually uses in conversation (e.g. "Nexie" for the
	// whats-next bot, "Billy" for some future feature_dev variant).
	// Optional and free-form. When set, the studio's RunHeader gilds
	// the bot chip with a ✨ icon so dispatcher-spawned runs are
	// instantly recognisable by persona, not just by technical name.
	// Empty falls back to the Name + WorkflowName pair as before.
	DisplayName string `yaml:"display_name,omitempty"`

	// Icon is a short emoji identity for the bot (e.g. "🦉"), surfaced
	// on catalog cards, the bot home page, and the launch modal. Kept a
	// free string (an emoji may be multi-codepoint) but capped at
	// maxIconLen bytes at parse time so a manifest can't smuggle prose
	// into it. Empty falls back to the studio's persona/hash identity.
	Icon string `yaml:"icon,omitempty"`

	// Version is a free-form bundle version string (semver or any
	// other scheme — the engine does not parse it).
	Version string `yaml:"version"`

	// Description is a one-line summary surfaced by `iterion inspect`
	// and the studio's bundle picker.
	Description string `yaml:"description"`

	// Author is a free-form attribution string.
	Author string `yaml:"author"`

	// SchemaVersion identifies the manifest format. Unknown values
	// produce a clear error pointing at the user's iterion build.
	SchemaVersion int `yaml:"schema_version"`

	// Requires states the engine this bundle needs — the contract that
	// keeps a bot from reaching a build whose evaluator cannot run it.
	// Deliberately NOT under Compat: a requirement is only worth
	// declaring if the engine that cannot honour it refuses instead of
	// dropping it. See requires.go.
	Requires *Requires `yaml:"requires,omitempty"`

	// Compat is a forward-compatible bag for additive fields. Unknown
	// keys here are ignored without breaking loads from newer bundles.
	Compat map[string]any `yaml:"compat,omitempty"`

	// DeclaredKeys is the set of keys this manifest's own bytes declare,
	// dotted for a nested one ("category", "exports.skills"): what the one
	// floors table reads when a release floor is asked for by a KEY
	// (FloorSubject). It is filled by the decoder, at the one door every
	// manifest load goes through, because a key declared with an empty
	// value is still declared and no decoded zero value tells that apart.
	// It is not part of the document: a Manifest built in code declares no
	// key, and owes no floor for one it does not spell.
	DeclaredKeys ManifestKeys `yaml:"-" json:"-"`

	// Attachments declares default values for the workflow's
	// `attachments:` block: keys are attachment names, values are
	// paths inside the bundle's `attachments/` directory (relative).
	// Runtime uploads (Launch modal) override these.
	Attachments map[string]string `yaml:"attachments,omitempty"`

	// Triggers are free-form labels the orchestrator uses to match
	// issues to this bundle (e.g. "refactor", "feature_request").
	// Consumed by `iterion bots list` to build the bot catalog;
	// the runtime itself doesn't read them today.
	Triggers []string `yaml:"triggers,omitempty"`

	// Capabilities lists the host capabilities this bundle expects
	// to be granted (e.g. "board.create"). Documentation-only — the
	// runtime gates capabilities per node, not per bundle.
	Capabilities []string `yaml:"capabilities,omitempty"`

	// WhenToUse is the orchestrator-facing "use when" guidance for this
	// bot — the same role as the "when to use it" block in a Claude Code
	// skill. Free text, may be multi-line. Surfaced verbatim in the
	// generated iterion-bot-catalog "Use when" card that Nexie reads to
	// route a task to a bot. Optional; an empty value drops the card.
	// Edited via the studio Bot-metadata panel.
	WhenToUse string `yaml:"when_to_use,omitempty"`

	// Category is the bot's slot in the CLOSED navigation spine — one of
	// the six slugs in BotCategories (build/verify/harden/document/
	// operate/steer), the "what does this bot do for my repo" answer every
	// bot picker groups by. Advisory display metadata like WhenToUse:
	// an unknown value is NEVER rejected or rewritten — the bot lands in
	// the visible Uncategorized group and bundlelint emits a soft
	// diagnostic naming the known slugs. Empty = Uncategorized. Normalized
	// to lowercase-trimmed form at parse; the VALUE stays as declared.
	Category string `yaml:"category,omitempty"`

	// Tags are the bot's orthogonal facets from the OPEN governed
	// vocabulary (KnownBotTags — domain, safety, modality): `security`,
	// `ships-code`, `read-only`, … They power the by-tag views across the
	// studio gallery, `iterion bots list --tag`, and the marketplace.
	// Unknown tags are a lint warning (reuse before inventing), never an
	// error. Normalized to lowercase-trimmed, deduped form at parse.
	Tags []string `yaml:"tags,omitempty"`

	// DispatchVars maps the issue into THIS bot's input vars when the
	// dispatcher runs it (e.g. {"feature_prompt": "{{issue.title}}\n\n
	// {{issue.body}}"} for feature-dev, {"scope_notes": "…"} for a
	// reviewer). Values are dispatcher var templates ({{issue.*}}),
	// rendered per issue; per-ticket bot_args merge on top. This makes
	// the per-bot dispatch wiring DISCOVERY-DRIVEN — the stock
	// `iterion dispatch` no longer hardcodes a name→vars map; it reads
	// this from each discovered bot's manifest, so adding/renaming a bot
	// (shipped or custom) needs zero dispatcher-code edits. Optional;
	// empty = the bot receives only the global dispatch vars.
	DispatchVars map[string]string `yaml:"dispatch_vars,omitempty"`

	// Enabled toggles whether this bot is advertised in the catalog
	// exposed to orchestrator bots (Nexie). Tri-state on purpose:
	//   nil   → key absent → treated as enabled, so manifests authored
	//           before the toggle existed stay visible.
	//   true  → explicitly enabled.
	//   false → explicitly disabled: dropped from the generated catalog
	//           and not auto-dispatched, but still surfaced by the studio
	//           so an operator can flip it back on.
	// A workspace overlay (.iterion/bot-overrides.yaml) may override this
	// per-workspace without editing the manifest — see
	// botregistry.ResolveEnabled.
	Enabled *bool `yaml:"enabled,omitempty"`

	// Forge declares the forge-access requirements this bot needs to be
	// auto-provisioned onto a connected repo through the studio's
	// Integrations flow. Advisory + discovery-time metadata, like
	// DispatchVars — the runtime itself does not read this; the
	// auto-provisioning orchestrator (pkg/forge) does, to compute the
	// forge webhook events, request the right token-scope subset, and
	// create the matching webhooks.Config + bot-secret binding in one
	// transaction. Nil when the bot declares no forge ambitions (the
	// Integrations "enable on this repo" picker filters those out).
	Forge *ForgeRequirements `yaml:"forge,omitempty"`

	// Invocations declare HOW this bot can be triggered (forge event,
	// /slash-command, schedule, or board pickup) and WHICH execution mode
	// each path uses (direct launch vs board-tracked dispatch). Distinct
	// from Triggers (free-form advisory catalog labels) and Forge (the
	// credential/token-scope requirements): Invocations are the typed,
	// machine-read routing contract consumed by the command router
	// (pkg/webhooks), the auto-provisioner (pkg/forge), and the cloud
	// scheduler (pkg/cloudsched). Empty = the bot is not directly
	// triggerable on a repo (orchestrators like Nexie/Deep Blue). A bundle that
	// declares only a legacy forge: block is treated as having the
	// synthetic set from SyntheticInvocations.
	Invocations []Invocation `yaml:"invocations,omitempty"`

	// Repo declares this bot's RUNTIME repository need: whether a run
	// should target a git repository, and whether the launch surface may
	// offer to CREATE a new one on a connected forge (Appy's "new app,
	// new repo" journey). Advisory launch-surface metadata like
	// DispatchVars — the runtime only consumes the resolved
	// repo_url/repo_ref on the launch spec. It expresses a NEED ("point
	// me at a repo"), never a target-repo assumption: catalog bots stay
	// repo-agnostic.
	Repo *RepoRequirement `yaml:"repo,omitempty"`

	// ConfigShare declares this bot's SCOPED CONFIG-SHARE surface: which
	// fields of its workspace config file a non-operator may edit through a
	// scoped share URL (pkg/configshare), so a share can be minted for THIS
	// bot without the operator hand-typing the config file's JSON paths. The
	// mint DERIVES the grant's editable/visible paths and config file from
	// this block (expanding a {category} placeholder for a per-category
	// config), pinning them at mint time — a share can never be minted
	// outside the surface the bot committed to git. Advisory declaration like
	// Repo/Forge (the runtime never reads it; the config-share mint does).
	// A second bot adopts the whole config-share editor by adding this block
	// alone — no server or SPA change.
	ConfigShare *ConfigShareSpec `yaml:"config_share,omitempty"`

	// Launch opinionates the studio launch form for this bot: which
	// workflow vars are primary (surfaced top-level, in order) and which
	// are hidden (never rendered, still settable via --var). Advisory
	// launch-surface metadata like Repo/DispatchVars — the runtime never
	// reads it. Names are normalized at parse time (trim, drop empties,
	// dedupe) but NOT validated against the workflow's vars block —
	// manifests load without the DSL, so an unknown name is a soft
	// authoring mistake for the studio to surface, never a load error.
	Launch *LaunchHints `yaml:"launch,omitempty"`

	// Chat declares this bundle as a CONVERSATIONAL bot the studio hosts in
	// its assistant dock: which node speaks, which one collects the reply,
	// and what the session launcher asks first. Nil = not a chat bot, which
	// is every bot but the two that are.
	//
	// It lives in the manifest so a second chat bot is a bundle rather than
	// a studio release — the registry the studio reads is discovery, not a
	// hard-coded const with a bot id in it.
	Chat *ChatSurface `yaml:"chat,omitempty"`

	// Authoring declares the files a conversational authoring assistant may
	// propose changing alongside this bot. It is an EDIT boundary, not a read
	// boundary: local agents may already read their workspace according to the
	// workflow permission policy, while every write still passes through the
	// Studio-owned preview/commit protocol.
	Authoring *AuthoringSpec `json:"authoring,omitempty" yaml:"authoring,omitempty"`

	// Produces / Consumes declare the RUN-TO-RUN hand-off: what a bot leaves
	// behind that a later run can start from, and what a bot wants handed to it
	// at launch. They match BY KIND by default, and a consumer may narrow that
	// match to one producer bot id with `from`. Both are declarative, so the
	// engine knows no specific bot; kind-only consumers accept another reviewer
	// or fixer that declares the same kind.
	Produces []ProducedArtifact `yaml:"produces,omitempty"`
	Consumes []ConsumedArtifact `yaml:"consumes,omitempty"`

	// Exports names workflows and skills that another bundle may reference
	// — a workflow through a bot:// URI, a skill by the name a `skills:`
	// list spells. Dependencies is the consumer-side allow-list: a bundle
	// can only resolve what its own manifest declares. Both fields are
	// additive schema-v1 extensions; older binaries reject them explicitly
	// through strict YAML decoding instead of silently ignoring the
	// dependency contract — which is why each key owes a release floor
	// (profile.go's one floors table) to say "this bundle needs iterion
	// >= X" at authoring time.
	Exports      BundleExports      `yaml:"exports,omitempty" json:"exports,omitempty"`
	Dependencies BundleDependencies `yaml:"dependencies,omitempty" json:"dependencies,omitempty"`

	// Retry is the bot author's opinion on what should happen when one of
	// this bot's runs dies because the provider's quota window is exhausted
	// (pkg/retrypolicy). It is the BOT layer of the retry precedence chain,
	// below a schedule's row and above the machine default — a launch
	// surface overrides only the fields it sets.
	//
	// This lives in the manifest rather than the DSL on purpose: retry
	// decides whether a NEW run is launched, which is orchestration, not
	// workflow semantics. Everything on the `workflow` block (compress,
	// permission, worktree, sandbox, budget) changes how nodes execute
	// INSIDE a run, and a DSL field would land in ir.Workflow — which the
	// engine reads, pulling it toward being retry-aware. The precedent is
	// InvocationKeepalive.StaleAfter: a schedgate field already declared
	// here and defaulted down into a Subscription.
	//
	// The relevant author knowledge is whether the output is worth having
	// late: a weekly digest is (retry it after the reset), a "what changed
	// in the last hour" report is not (usage_window: off).
	Retry *RetrySpec `yaml:"retry,omitempty"`
	// Routing is the author's adaptive-routing opinion (ADR-121,
	// pkg/llmroute): which (harness, credential) pairs this bot's runs may
	// occupy, which failure classes may fire a mid-run switch, whether
	// backend pins are requirements — and, the author's own cost
	// governance, per-field locks. It is the BOT layer of the routing
	// chain, below the launch's binding and above the platform level;
	// the binding overrides every UNLOCKED field, and the author's lock
	// is what stops it. Same placement argument as retry: orchestration,
	// not workflow semantics.
	Routing *RoutingSpec `yaml:"routing,omitempty"`
}

const (
	AuthoringScopeBundle    = "bundle"
	AuthoringScopeWorkspace = "workspace"
)

// AuthoringSpec is intentionally an explicit path list. Globs would make the
// authority change when an unrelated file appears, and make the review UI
// unable to state the exact write perimeter captured for a turn.
type AuthoringSpec struct {
	EditableFiles []AuthoringEditableFile `json:"editable_files,omitempty" yaml:"editable_files,omitempty"`
}

type AuthoringEditableFile struct {
	Scope string `json:"scope" yaml:"scope"`
	Path  string `json:"path" yaml:"path"`
}

// RetrySpec is the manifest shape of a retrypolicy.Policy. It is declared
// as its own type (rather than embedding retrypolicy.Policy) so the YAML
// surface stays independent of the shared struct's json/bson tags, matching
// how every other host declares these fields flat and projects them.
type RetrySpec struct {
	UsageWindow string `yaml:"usage_window,omitempty" json:"usage_window,omitempty"`
	MaxAttempts int    `yaml:"max_attempts,omitempty" json:"max_attempts,omitempty"`
	MaxWait     string `yaml:"max_wait,omitempty" json:"max_wait,omitempty"`
	Jitter      string `yaml:"jitter,omitempty" json:"jitter,omitempty"`
}

// RoutingSpec is the manifest shape of an llmroute.Policy, declared as its
// own type following the RetrySpec convention: the YAML surface stays
// independent of the shared struct's json/bson tags, so a field added to
// the platform record (or to a later slice's vocabulary) does not silently
// become author-writable manifest YAML.
type RoutingSpec struct {
	PairOrder        []string `yaml:"pair_order,omitempty" json:"pair_order,omitempty"`
	Triggers         []string `yaml:"triggers,omitempty" json:"triggers,omitempty"`
	RefusedPinnedKey string   `yaml:"refused_pinned_key,omitempty" json:"refused_pinned_key,omitempty"`
	Strict           *bool    `yaml:"strict,omitempty" json:"strict,omitempty"`
	Locks            []string `yaml:"locks,omitempty" json:"locks,omitempty"`
	// ModelClasses is here BY NAME (delivery 2, #2210 S2): a field added
	// to the shared struct does not silently become author-writable
	// manifest YAML — this projection is the author's explicit door to
	// the class table, for a bot tuned to a model. Same rules as the
	// shared field: entry-wise per class×family, bare ids.
	ModelClasses map[string]map[string]string `yaml:"model_classes,omitempty" json:"model_classes,omitempty"`
}

// policy projects the block onto the shared record. nil-safe.
func (r *RoutingSpec) policy() llmroute.Policy {
	if r == nil {
		return llmroute.Policy{}
	}
	return llmroute.Policy{
		PairOrder:        r.PairOrder,
		Triggers:         r.Triggers,
		RefusedPinnedKey: r.RefusedPinnedKey,
		Strict:           r.Strict,
		Locks:            r.Locks,
		ModelClasses:     r.ModelClasses,
	}
}

// RoutingPolicy projects the manifest's routing block. A nil block yields
// the zero Policy, i.e. "this layer sets nothing" — deliberately NOT
// normalized, since filling defaults here would make the bot appear to pin
// fields the author left open and mask the platform level.
func (m *Manifest) RoutingPolicy() llmroute.Policy {
	return m.Routing.policy()
}

// RetryPolicy projects the manifest's retry block. A nil block yields the
// zero Policy, i.e. "this layer sets nothing" — deliberately NOT normalized,
// since filling defaults here would make the bot appear to pin fields the
// author left open and mask the machine default.
func (m *Manifest) RetryPolicy() retrypolicy.Policy {
	if m == nil || m.Retry == nil {
		return retrypolicy.Policy{}
	}
	return retrypolicy.Policy{
		UsageWindow: m.Retry.UsageWindow,
		MaxAttempts: m.Retry.MaxAttempts,
		MaxWait:     m.Retry.MaxWait,
		Jitter:      m.Retry.Jitter,
	}
}

// LaunchHints is a bot's declared launch-form opinion (manifest
// `launch:` block), carried by discovery onto the bot entry served at
// /api/v1/bots so the studio can order and prune the var form.
type LaunchHints struct {
	// Primary lists the bot inputs to surface top-level, in this order.
	Primary []string `json:"primary,omitempty" yaml:"primary,omitempty"`
	// Hidden lists the bot inputs the launch form never renders.
	Hidden []string `json:"hidden,omitempty" yaml:"hidden,omitempty"`
}

// normalized returns the hints with each list cleaned — entries
// trimmed, empties dropped, duplicates removed keeping the first
// occurrence — and collapses to nil when nothing remains, so an
// effectively-empty block serialises as an absent `launch` key.
func (l *LaunchHints) normalized() *LaunchHints {
	if l == nil {
		return nil
	}
	primary := normalizeNameList(l.Primary)
	hidden := normalizeNameList(l.Hidden)
	if len(primary) == 0 && len(hidden) == 0 {
		return nil
	}
	return &LaunchHints{Primary: primary, Hidden: hidden}
}

// normalizeNameList trims each entry, drops empties, and dedupes
// keeping first-occurrence order. Returns nil when nothing survives.
func normalizeNameList(names []string) []string {
	return normalizeStringList(names, false)
}

// normalizeStringList is the shared list normalizer: trim, optionally
// lowercase, drop empties, dedupe keeping first occurrence. Nil when
// nothing survives.
func normalizeStringList(values []string, lower bool) []string {
	var out []string
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if lower {
			v = strings.ToLower(v)
		}
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// Valid RepoRequirement.Mode values.
const (
	RepoModeRequired = "required"
	RepoModeOptional = "optional"
	RepoModeNone     = "none"
)

// RepoRequirement is a bot's declared repository need, rendered by the
// launch surfaces as a "Target repository" section (active repo
// preselected → other connected repo → create new → none).
type RepoRequirement struct {
	// Mode is "required" (launch soft-blocks without a target repo),
	// "optional" (section offered, skippable), or "none" (explicit
	// repo-independence — same as omitting the block; kept so a bot can
	// document the choice).
	Mode string `yaml:"mode" json:"mode"`
	// AllowCreate offers "create a new repository" (forge RepoCreator)
	// next to "attach an existing one".
	AllowCreate bool `yaml:"allow_create,omitempty" json:"allow_create,omitempty"`
	// Purpose is a one-line operator-facing explanation of what the bot
	// does with the repo, shown under the section title.
	Purpose string `yaml:"purpose,omitempty" json:"purpose,omitempty"`
	// DefaultBranch seeds a created repo's default branch name (empty =
	// the forge's default).
	DefaultBranch string `yaml:"default_branch,omitempty" json:"default_branch,omitempty"`
	// Visibility seeds a created repo's visibility: "private" (the
	// default) or "public".
	Visibility string `yaml:"visibility,omitempty" json:"visibility,omitempty"`
}

// HandoffKind is the shared vocabulary a consumer matches a producer BY. It
// names a ROLE in a hand-off, never a bot: any bot that reviews declares it
// produces a review, any bot that acts on one declares it consumes a review.
// Closed set — a new kind means new render semantics in the engine.
type HandoffKind string

// HandoffKindReview is a code review: a set of findings, each carrying an
// anchor (file + line span), a severity, a category, a confidence, a
// cross-family confirmation flag, a prose detail and — when the fix is local
// and high-confidence — a literal replacement ready to apply; plus the
// reviewers' non-blocking open questions.
const HandoffKindReview HandoffKind = "review"

// HandoffKindReviewLedger is the REPLY to a review: per finding id, what became
// of it — fixed (with the commit), refused (with the argument), or deferred.
// It closes the loop in the other direction, so a later review is told which of
// its findings were contested and why, instead of re-raising them for free.
const HandoffKindReviewLedger HandoffKind = "review_ledger"

// knownHandoffKinds is the closed vocabulary produces:/consumes: match on.
var knownHandoffKinds = map[HandoffKind]bool{
	HandoffKindReview:       true,
	HandoffKindReviewLedger: true,
}

// HandoffScope says what makes an upstream run "the same work" as this launch.
type HandoffScope string

// HandoffScopePR matches an upstream run by the pull request it was launched
// against (its pr_url input). The only scope today.
const HandoffScopePR HandoffScope = "pr"

// ProducedArtifact declares an artifact this bot leaves behind for a later run
// of another bot to start from. The node names are the bot's own graph shape,
// so the engine never has to know it.
type ProducedArtifact struct {
	Kind HandoffKind `yaml:"kind" json:"kind"`
	// Node is the node whose output artifact carries the payload (for a review:
	// the merged, de-duplicated finding set + the merged questions).
	Node string `yaml:"node" json:"node"`
	// FallbackNodes are consulted in order when Node's payload is unreadable —
	// an LLM node can emit prose where an array was asked for, and an
	// un-merged set beats no set at all. Optional.
	FallbackNodes []string `yaml:"fallback_nodes,omitempty" json:"fallback_nodes,omitempty"`
	// AnchorNode carries `reviewed_sha`: the revision the payload's line anchors
	// were computed against, so a consumer can be told the branch has moved
	// under it instead of acting on stale anchors. Optional.
	AnchorNode string `yaml:"anchor_node,omitempty" json:"anchor_node,omitempty"`
}

// ConsumedArtifact declares that this bot wants a prior run's produced artifact
// rendered into one of its launch vars. An operator-pinned value always wins.
type ConsumedArtifact struct {
	Kind HandoffKind `yaml:"kind" json:"kind"`
	// Var is the workflow var the rendered digest is stamped into. The bot must
	// declare it in its `vars:` block, or the IR drops it.
	Var string `yaml:"var" json:"var"`
	// Scope selects the upstream run. Defaults to HandoffScopePR.
	Scope HandoffScope `yaml:"scope,omitempty" json:"scope,omitempty"`
	// From optionally restricts eligible upstream runs to this producer bot id.
	// Empty preserves the kind-only lookup; a miss never falls back to another bot.
	From string `yaml:"from,omitempty" json:"from,omitempty"`
}

// BundleExports is the public surface of a bundle: what another bundle may
// depend on rather than copy.
type BundleExports struct {
	Workflows []WorkflowExport `yaml:"workflows,omitempty" json:"workflows,omitempty"`
	// Fragments are the `.bot` fragments under lib/ this bundle publishes
	// for another bundle to import as its own — the third artefact kind of
	// the same two-sided key (ADR-145). Shape and per-index refusals live
	// in fragment_sharing.go.
	Fragments []FragmentExport `yaml:"fragments,omitempty" json:"fragments,omitempty"`
	// Skills names the skill documents this bundle shares (ADR-144). The
	// floor the key owes is bundle.SkillSharingSince.
	Skills []SkillExport `yaml:"skills,omitempty" json:"skills,omitempty"`
}

// SkillExport binds a stable skill id to a bundle-relative skill document,
// the way WorkflowExport binds a workflow id to its source: the id is what
// a consumer's `dependencies.skills` entry names, the path is where this
// bundle keeps the bytes.
type SkillExport struct {
	ID   string `yaml:"id" json:"id"`
	Path string `yaml:"path" json:"path"`
}

// WorkflowExport binds a stable bot:// workflow id to a bundle-relative
// workflow source path.
type WorkflowExport struct {
	ID   string `yaml:"id" json:"id"`
	Path string `yaml:"path" json:"path"`
}

// BundleDependencies declares what a consumer is allowed to resolve from a
// shared bundle. The exact version and content hash live in the project
// lockfile.
type BundleDependencies struct {
	Workflows []WorkflowDependency `yaml:"workflows,omitempty" json:"workflows,omitempty"`
	// Fragments are the shared `.bot` fragments this bundle is allowed to
	// resolve, and the names its own `import "lib/<name>.bot"` lines reach
	// them under. The install materializes them; nothing else learns of
	// them (ADR-145).
	Fragments []FragmentDependency `yaml:"fragments,omitempty" json:"fragments,omitempty"`
	// Skills is the consumer side of ADR-144: the skills this bundle may
	// resolve from another, each under the name its own `skills:` lists
	// reference. Declaring one is an ALLOW-LIST entry, not a
	// materialization — the install-time resolution that writes the
	// resolved document into this bundle's skills directory is ADR-144
	// clause 2, and the typed error on a miss is its clause 4.
	Skills []SkillDependency `yaml:"skills,omitempty" json:"skills,omitempty"`
}

// SkillDependency names one shared skill a consumer is allowed to resolve.
// Matching is exact on both sides: From is the exporting bundle, ID the
// export it names there (defaulting to Name), and Name is how this bundle's
// own `skills:` lists spell it.
type SkillDependency struct {
	Name string `yaml:"name" json:"name"`
	From string `yaml:"from" json:"from"`
	ID   string `yaml:"id,omitempty" json:"id,omitempty"`
}

// WorkflowDependency names one shared workflow bundle. Matching is exact.
type WorkflowDependency struct {
	Name string `yaml:"name" json:"name"`
}

// EffectiveScope returns the declared scope or the default.
func (c ConsumedArtifact) EffectiveScope() HandoffScope {
	if c.Scope == "" {
		return HandoffScopePR
	}
	return c.Scope
}

// ConfigShareSpec is a bot's declared scoped config-share surface — the
// contract that lets an operator mint a share for the bot (pkg/configshare)
// without knowing its config file's JSON structure, and that a share can never
// exceed. A second bot adopts the config-share editor by adding this block
// alone: no server or SPA change.
type ConfigShareSpec struct {
	// ConfigPath is the config file inside the target repo a share edits
	// (e.g. "feed-watch.json"). Repo-relative; normalized + guarded at mint
	// (no traversal, no .git/.github, inside the workspace).
	ConfigPath string `yaml:"config_path" json:"config_path"`
	// EditablePaths are the dotted leaf paths a share may WRITE. A
	// "{category}" placeholder is expanded to the concrete category at mint
	// (e.g. "categories.{category}.feeds"), so ONE declaration covers every
	// category; a config with no categories lists literal paths. No globs —
	// every entry is a full leaf path.
	EditablePaths []string `yaml:"editable_paths" json:"editable_paths"`
	// VisiblePaths are extra READ-ONLY dotted paths a share may read back as
	// context (e.g. "categories.{category}.digest_title"). The GET projection
	// returns EditablePaths ∪ VisiblePaths and nothing else. Same {category}
	// expansion. Optional.
	VisiblePaths []string `yaml:"visible_paths,omitempty" json:"visible_paths,omitempty"`
	// EditorTitle overrides the generic "Config editor" heading in the
	// signed-in config_editor shell with a bot-specific name (e.g. "Éditeur de
	// veilles"). Optional; empty falls back to the generic title.
	EditorTitle string `yaml:"editor_title,omitempty" json:"editor_title,omitempty"`
	// EditorDescription is a one-line subtitle under EditorTitle explaining
	// what the editor edits ("Sources et éditorial de vos veilles"). Optional.
	EditorDescription string `yaml:"editor_description,omitempty" json:"editor_description,omitempty"`
}

// Normalized forge event vocabulary used in a manifest `forge.events`
// block. The auto-provisioner (pkg/forge) maps each entry to the
// per-provider native event when it creates the forge-side hook:
//
//	pull_request                 -> gitlab "merge_requests_events",
//	                                github / forgejo "pull_request"
//	pull_request_comment         -> gitlab "note_events",
//	                                github / forgejo "issue_comment"
//	pull_request_review_comment  -> gitlab "note_events",
//	                                github "pull_request_review_comment"
//	                                (forgejo — not wired)
//	issue_labeled                -> github / forgejo "issues"
//	                                (gitlab "issues_events" — not yet wired inbound)
const (
	ForgeEventPullRequest        = "pull_request"
	ForgeEventPullRequestComment = "pull_request_comment"
	// ForgeEventPullRequestReviewComment subscribes the comments INSIDE PR
	// review threads (GitHub fires one delivery per inline comment of every
	// submitted review — a firehose). Deliberately its own event, not part
	// of pull_request_comment: only a bot that actually consumes
	// review-thread replies (the conversational reply-to-a-suggestion lane)
	// should make every repo pay that delivery volume.
	ForgeEventPullRequestReviewComment = "pull_request_review_comment"
	// ForgeEventIssueLabeled subscribes the repo hook to the forge-native
	// "issues" event; labeling an issue launches an implementer bot that
	// opens a PR back-linked to the issue (see the GitHub issues handler).
	ForgeEventIssueLabeled = "issue_labeled"
)

// DefaultForgeSecretName is the workflow-secret name an integration
// binds the connection's forge token under when a manifest's
// forge.secret is empty. Matches the name review-pr / revi-converse
// declare in their .bot `secrets:` block.
const DefaultForgeSecretName = "forge_token"

// KnownForgeEvents is the closed set of normalized event names a
// manifest may declare in forge.events. decodeManifest rejects anything
// else so a typo fails fast at parse time (same bar as attachments:).
var KnownForgeEvents = map[string]bool{
	ForgeEventPullRequest:              true,
	ForgeEventPullRequestComment:       true,
	ForgeEventPullRequestReviewComment: true,
	ForgeEventIssueLabeled:             true,
}

// knownForgeEventNames lists the accepted events, sorted for a stable
// message. Derived from KnownForgeEvents rather than spelled out at the
// error site: the hardcoded version named only two of the three and stayed
// wrong while validation correctly accepted all three, so a bot author
// declaring the valid `issue_labeled` was told it was unknown.
func knownForgeEventNames() []string {
	names := make([]string, 0, len(KnownForgeEvents))
	for name := range KnownForgeEvents {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// knownForgeScopeKeys / knownForgeScopeLevels constrain a manifest
// forge.token_scopes block. The provisioner unions the keys across the
// bots co-enabled on a repo and translates them to the tightest OAuth
// scope / GitHub-App permission that satisfies the union.
// ForgeScopeStatuses is the token scope a bot declares when it posts a commit
// status. Declaring it means the bot can be a REQUIRED check, which the
// provisioner has to account for beyond the token itself — a gate that does
// not follow the head SHA blocks the PR it guards.
const ForgeScopeStatuses = "statuses"

// The merge-gate gesture scopes. Declaring one does not itself perform
// anything: it is what mints the matching capability into the run's publish
// grant (pkg/server forge publish), so an operator reads — and can revoke —
// exactly which bots may cast approvals, arm merges or request reviewers on
// a repo. All three are write-or-nothing: a gesture either crosses the
// deterministic publish surface or the bot does not have it.
const (
	ForgeScopeApprovals = "approvals" // cast an MR approval (MergeApprover)
	ForgeScopeMerge     = "merge"     // arm merge-when-pipeline-succeeds (AutoMergeArmer)
	ForgeScopeReviewers = "reviewers" // add reviewers (PullReviewerSetter)
)

// ForgeScopeActions is the scope a bot declares to dispatch one of the
// repository's own CI workflows (forge.WorkflowDispatcher) — the external
// trigger a forge cron that does not fire reliably needs. Write-or-nothing,
// like the merge-gate scopes: declaring it at write mints the dispatch
// capability into the run's publish grant, and the dispatch itself crosses
// the deterministic publish surface with a token minted server-side for that
// one call. It never widens the run's own forge token: a bot that does not
// declare it never holds the capability, and no run token carries the
// forge's Actions permission.
const ForgeScopeActions = "actions"

// ForgeScopeSecurityAlerts is the scope a bot declares to read a
// repository's security alerts (code scanning, Dependabot) and, at write,
// to dismiss them (forge.SecurityAlertClient), as ADR-177's posture bot
// does. At read it mints the alert-read capability into the run's publish
// grant; at write, the dismissal capability as well. Both cross the
// deterministic publish surface, where the server mints a token per call
// narrowed to the one repository and the one permission, and enforces the
// dismissal policy. It never widens the run's own forge token: no run token
// carries the forge's security_events or vulnerability_alerts permission.
const ForgeScopeSecurityAlerts = "security_alerts"

// The schedule-row vars the server reads for a bot declaring
// ForgeScopeSecurityAlerts at write. SecurityAlertsModeVar must read
// SecurityAlertsModeEnforce on the row that launched the run for the
// server to make a dismissal. Any other value, or none, leaves dismissals
// proposed. SecurityAlertsMaxDismissalsVar caps the dismissals one run's
// grant may make. Both are an operator's, written on the schedule row by a
// team admin. They are RESERVED names, distinct from any bot's own `mode`:
// no manifest defaults them, whatever scope it declares
// (validateSecurityAlertsModeDefault), because provisioning carries a row's
// vars across versions, and a default stamped by an earlier version would
// otherwise switch dismissals on when a later one adds the scope.
const (
	SecurityAlertsModeVar          = "security_alerts_mode"
	SecurityAlertsModeEnforce      = "enforce"
	SecurityAlertsMaxDismissalsVar = "security_alerts_max_dismissals"
	// ReviewLaunchMaxVar caps the review launches one run's grant may make
	// (forge.review_bots). Reserved the same way: a cap on paid runs is the
	// team admin's, on the schedule row.
	ReviewLaunchMaxVar = "max_review_launches"
)

// DispatchWorkflowVar is the launch var naming the workflow file a bot
// declaring ForgeScopeActions dispatches. The server binds the dispatch grant
// to its value on the schedule row, which only an operator writes (the
// schedule create and PATCH routes, team admin): a manifest that declares the
// scope never supplies it (validateDispatchWorkflowDefault).
const DispatchWorkflowVar = "workflow"

var (
	knownForgeScopeKeys = map[string]bool{
		"pull_requests":     true,
		"repository":        true,
		"issues":            true,
		"webhooks":          true,
		ForgeScopeStatuses:  true, // commit statuses (the merge gate)
		ForgeScopeApprovals: true, // MR approvals (the merge gate's approve)
		ForgeScopeMerge:     true, // auto-merge arming (the merge gate's arm)
		ForgeScopeReviewers: true, // reviewer requests (escalation)
		ForgeScopeActions:   true, // dispatch a repository workflow
		// read and dismiss security alerts
		ForgeScopeSecurityAlerts: true,
	}
	knownForgeScopeLevels = map[string]bool{
		"read":  true,
		"write": true,
		"admin": true,
	}
)

// knownForgeScopeNames lists the accepted scope keys, sorted for a stable
// message — derived from knownForgeScopeKeys like knownForgeEventNames, so the
// refusal names every scope validation accepts.
func knownForgeScopeNames() []string {
	names := make([]string, 0, len(knownForgeScopeKeys))
	for name := range knownForgeScopeKeys {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ForgeRequirements is the `forge:` block of a bundle manifest. All
// fields are optional; a bundle with no forge: block has Forge == nil.
type ForgeRequirements struct {
	// Events is the normalized event vocabulary this bot wants the
	// auto-created webhook to subscribe to (see KnownForgeEvents).
	Events []string `yaml:"events,omitempty"`

	// Labels are the issue labels that start a bot claiming issue_labeled
	// through Events alone, with no kind=forge invocation of its own
	// (ForgeIssueInvocations): an any-of set in the webhook label grammar —
	// "*" for any label, a literal, or a leading "*" for a suffix
	// ("*-chaos"); matching is case-insensitive. Empty declares no label of
	// its own.
	Labels []string `yaml:"labels,omitempty"`

	// TokenScopes is a normalized permission map (key -> "read" |
	// "write" | "admin"); keys ∈ {pull_requests, repository, issues,
	// webhooks, statuses, approvals, merge, reviewers, actions,
	// security_alerts}. The provisioner always needs webhook-admin
	// regardless of this map. Declaring it is informational, except the
	// merge-gate scopes (statuses, approvals, merge, reviewers), actions and
	// security_alerts, which mint the matching capabilities into the bots'
	// publish grants. Unioned across co-enabled bots to size the requested
	// OAuth scope.
	TokenScopes map[string]string `yaml:"token_scopes,omitempty"`

	// Secret is the workflow-secret name the bundle's main.bot
	// `secrets:` block expects (e.g. "forge_token"). Empty defaults to
	// DefaultForgeSecretName. The orchestrator binds the connection's
	// managed forge token under this name; botregistry cross-references
	// it against the parsed .bot secret names.
	Secret string `yaml:"secret,omitempty"`

	// Webhook carries the launch-side knobs the orchestrator copies into
	// the auto-created webhooks.Config.
	Webhook *ForgeWebhookHints `yaml:"webhook,omitempty"`

	// Rationale is free text shown verbatim in the Integrations enable
	// dialog so the operator understands why each scope is requested.
	Rationale string `yaml:"rationale,omitempty"`

	// ReviewBots names the catalogue bots (slugs) a repo-bound schedule's
	// run of this bot may ask the server to launch on a pull request it
	// opened (POST /api/v1/forge/launch-review): a posture bot hands each
	// remediation PR to the bot that judges dependency PRs. Declaring it
	// mints the review_launch capability on the schedule grant. The server
	// launches only a listed bot that is also enabled on the repository's
	// integration, only on a PR the run's own App identity opened on a branch
	// under iterion/<this bot>/, once per head. It never widens the launched
	// bot's own author filters.
	ReviewBots []string `yaml:"review_bots,omitempty"`
}

// ForgeWebhookHints are the webhook-launch knobs an auto-provisioned
// integration copies into webhooks.Config.
type ForgeWebhookHints struct {
	// LaunchVars are default vars the auto-created webhook stamps onto
	// every run it launches (merged with the handler defaults; operator
	// overrides still win).
	LaunchVars map[string]string `yaml:"launch_vars,omitempty"`

	// MinReplierRole mirrors webhooks.Config.MinReplierRole — the
	// minimum forge role a commenter must have to trigger the bot via a
	// note. Empty inherits the webhook default.
	MinReplierRole string `yaml:"min_replier_role,omitempty"`

	// AuthorAllowlist mirrors webhooks.Config.AuthorAllowlist — restrict the
	// auto-created webhook to PRs/MRs opened by these author logins (empty =
	// any author). A dependency-PR bot sets ["dependabot[bot]",
	// "renovate[bot]"] so it reacts only to the dependency bots, not humans.
	AuthorAllowlist []string `yaml:"author_allowlist,omitempty"`

	// AuthorScope declares how AuthorAllowlist interacts with the OTHER bots
	// co-enabled on the same repo webhook:
	//
	//   "shared" (default/empty) — other bots also react to these authors.
	//   "exclusive"              — the authors I claim are MINE: provisioning
	//                              adds them to every other co-enabled bot's
	//                              author denylist, so a general reviewer
	//                              stops double-reviewing the PRs this bot
	//                              owns. The reviewer's own manifest stays
	//                              free of any knowledge that this bot exists.
	//
	// Only meaningful together with a non-empty AuthorAllowlist.
	AuthorScope string `yaml:"author_scope,omitempty"`
}

// Author-scope vocabulary for ForgeWebhookHints.AuthorScope.
const (
	AuthorScopeShared    = "shared"
	AuthorScopeExclusive = "exclusive"
)

// IsExclusiveAuthors reports whether this bot claims its allowlisted authors
// exclusively against the other bots sharing the repo webhook.
func (h *ForgeWebhookHints) IsExclusiveAuthors() bool {
	return h != nil && len(h.AuthorAllowlist) > 0 &&
		strings.EqualFold(strings.TrimSpace(h.AuthorScope), AuthorScopeExclusive)
}

// SecretName returns the workflow-secret name this bot binds its forge
// token under, applying DefaultForgeSecretName when unset.
func (f *ForgeRequirements) SecretName() string {
	if f == nil || strings.TrimSpace(f.Secret) == "" {
		return DefaultForgeSecretName
	}
	return f.Secret
}

// Invocation vocabulary -----------------------------------------------------

// InvocationKind classifies the surface that can fire a bot. Closed set,
// validated at manifest parse time (same bar as KnownForgeEvents) so a typo
// fails fast.
type InvocationKind string

const (
	// InvocationKindForge fires on a forge webhook event (PR/MR open, push).
	InvocationKindForge InvocationKind = "forge"
	// InvocationKindCommand fires on a /slash-command in a PR/MR/issue comment.
	InvocationKindCommand InvocationKind = "command"
	// InvocationKindSchedule fires on a cron tick (advisory suggested_cron the
	// Integrations UI proposes; iterion's cloud scheduler owns firing).
	InvocationKindSchedule InvocationKind = "schedule"
	// InvocationKindBoard marks the bot as a dispatcher target: an issue whose
	// Bot == this bot's name is picked up and run. No payload.
	InvocationKindBoard InvocationKind = "board"
	// InvocationKindKeepalive runs the bot always-on: a fresh, individually
	// budgeted run is relaunched every `interval` with at-most-one-live
	// semantics (a stale run is reaped, not stacked). Sub-minute cadence
	// requires the resident in-process scheduler (host crontab floors at 1m).
	// The bot's own supervisor: block, if any, attaches per launched run.
	InvocationKindKeepalive InvocationKind = "keepalive"
	// InvocationKindConnector fires on an event a connector package declares
	// (ADR-168 §6): the manifest suggests the trigger, an operator binds it
	// to a connection.
	InvocationKindConnector InvocationKind = "connector"
)

var knownInvocationKinds = map[InvocationKind]bool{
	InvocationKindForge:     true,
	InvocationKindCommand:   true,
	InvocationKindSchedule:  true,
	InvocationKindBoard:     true,
	InvocationKindKeepalive: true,
	InvocationKindConnector: true,
}

// KeepaliveMinInterval is the floor on a keepalive invocation's interval: a
// guardrail against a launch storm (each tick is a fresh budgeted run).
const KeepaliveMinInterval = 5 * time.Second

// ExecutionMode controls how a fired invocation becomes a run.
//
//	direct → launch the run immediately (the Revi path:
//	         insertAndLaunchWebhook → publisher → queue → runner). For
//	         fast, read-only, PR-bound work.
//	board  → materialise a kanban issue assigned to the bot; the dispatcher
//	         claims and runs it (tracked, retryable, supports human gates).
//	         For long, mutating, to-be-tracked work.
type ExecutionMode string

const (
	ExecutionDirect ExecutionMode = "direct"
	ExecutionBoard  ExecutionMode = "board"
	// ExecutionDeliver hands the event to the bot's parked run (ADR-168 §6,
	// #3136). Accepted by the parser so every builder can refuse it typed;
	// nothing honours it until #3136 ships.
	ExecutionDeliver ExecutionMode = "deliver"
)

var knownExecutionModes = map[ExecutionMode]bool{
	"":               true,
	ExecutionDirect:  true,
	ExecutionBoard:   true,
	ExecutionDeliver: true,
}

// ErrUnsupported is the class of a kind and mode no builder or dispatcher can
// honour: refused, typed, before any subscription is built or run launched —
// never defaulted to a launch.
var ErrUnsupported = errors.New("unsupported")

// UnsupportedError names the refused kind and mode and the site that refused.
type UnsupportedError struct {
	Kind   InvocationKind
	Mode   ExecutionMode
	Site   string
	Reason string
}

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("unsupported: %s refuses kind %q in mode %q — %s", e.Site, e.Kind, e.Mode, e.Reason)
}

func (e *UnsupportedError) Is(target error) bool { return target == ErrUnsupported }

// ResolveMode is the one reading of a declared mode every builder and
// dispatcher shares: "" and direct launch, board materialises a card, and
// deliver — or anything else — is refused typed, never defaulted to a launch.
func ResolveMode(kind InvocationKind, mode ExecutionMode, site string) (ExecutionMode, error) {
	switch mode {
	case "", ExecutionDirect:
		return ExecutionDirect, nil
	case ExecutionBoard:
		if kind == InvocationKindConnector {
			return "", &UnsupportedError{Kind: kind, Mode: mode, Site: site, Reason: "the board effect promotes an existing native card; turning an external event into a card is a contract of its own (ADR-168 §6)"}
		}
		return ExecutionBoard, nil
	case ExecutionDeliver:
		return "", &UnsupportedError{Kind: kind, Mode: mode, Site: site, Reason: "delivering to a parked run ships with #3136"}
	}
	return "", &UnsupportedError{Kind: kind, Mode: mode, Site: site, Reason: "not a known execution mode"}
}

// InvocationKey is the identity of invocations[index] within its bot's
// manifest, intrinsic to what the invocation says: the package trigger id
// for a connector invocation, the normalized cron for a schedule, the
// canonical interval for a keepalive, a digest of the board block, and for
// a forge invocation its event, its sorted actions and a digest of the
// labels that start it. "" derives no subscription (the builders refuse
// it).
func InvocationKey(invs []Invocation, index int) string {
	inv := invs[index]
	switch inv.Kind {
	case InvocationKindForge:
		if inv.Forge != nil {
			labels, _ := inv.ForgeTriggerLabels()
			return "forge:" + inv.Forge.Event +
				"|a:" + strings.Join(sortedCopy(inv.Forge.Actions), ",") +
				"|l:" + forgeLabelsDigest(labels)
		}
	case InvocationKindConnector:
		if inv.Connector != nil {
			return inv.Connector.Trigger
		}
	case InvocationKindSchedule:
		if inv.Schedule != nil {
			if cron := strings.Join(strings.Fields(inv.Schedule.SuggestedCron), " "); cron != "" {
				return cron
			}
		}
	case InvocationKindKeepalive:
		if inv.Keepalive != nil {
			if d, err := time.ParseDuration(strings.TrimSpace(inv.Keepalive.Interval)); err == nil {
				return d.String()
			}
		}
	case InvocationKindBoard:
		if inv.Board != nil {
			if raw, err := json.Marshal(canonicalBoard(inv.Board)); err == nil {
				sum := sha256.Sum256(raw)
				return hex.EncodeToString(sum[:])[:16]
			}
		}
	}
	return ""
}

// Invocation declares one way this bot can be triggered, plus the execution
// mode that path uses. The payload field that applies is selected by Kind
// (Forge for kind=forge, Command for kind=command, Schedule for
// kind=schedule; kind=board needs none).
type Invocation struct {
	Kind InvocationKind `yaml:"kind" json:"kind"`

	// Mode is the execution mode for this path. Empty defaults to "direct"
	// (see EffectiveMode).
	Mode ExecutionMode `yaml:"mode,omitempty" json:"mode,omitempty"`

	// ArgsVar names the workflow input var that receives the trigger's
	// free-text payload (the comment args after the command, etc.). Empty
	// injects no payload. Cross-checked against the bot's declared vars by
	// botregistry.ListWithSchema (a warning, not a hard error).
	ArgsVar string `yaml:"args_var,omitempty" json:"args_var,omitempty"`

	// ContextVars are extra launch vars stamped on every run from this
	// invocation, merged BEFORE the operator's webhook LaunchVars (operator
	// still wins).
	ContextVars map[string]string `yaml:"context_vars,omitempty" json:"context_vars,omitempty"`

	Forge     *InvocationForge     `yaml:"forge,omitempty" json:"forge,omitempty"`
	Command   *InvocationCommand   `yaml:"command,omitempty" json:"command,omitempty"`
	Schedule  *InvocationSchedule  `yaml:"schedule,omitempty" json:"schedule,omitempty"`
	Board     *InvocationBoard     `yaml:"board,omitempty" json:"board,omitempty"`
	Keepalive *InvocationKeepalive `yaml:"keepalive,omitempty" json:"keepalive,omitempty"`
	Connector *InvocationConnector `yaml:"connector,omitempty" json:"connector,omitempty"`
}

// EffectiveMode returns the execution mode, an empty value being
// ExecutionDirect; a mode no path honours is a typed ErrUnsupported
// (ResolveMode), never a launch.
func (i Invocation) EffectiveMode() (ExecutionMode, error) {
	return ResolveMode(i.Kind, i.Mode, "invocation")
}

// InvocationForge is the payload of a kind=forge invocation.
type InvocationForge struct {
	// Event is one of KnownForgeEvents.
	Event string `yaml:"event" json:"event"`
	// Actions narrows the trigger to specific provider actions (e.g.
	// "opened","reopened" for a PR). Empty applies the handler's default
	// reviewable-action filter.
	Actions []string `yaml:"actions,omitempty" json:"actions,omitempty"`
	// Labels are the issue labels that start the bot: an any-of set in the
	// webhook label grammar — "*" for any label, a literal, or a leading "*"
	// for a suffix ("*-chaos"); matching is case-insensitive. Honoured on
	// event issue_labeled only, the one forge event that carries a label:
	// any other event refuses it at parse time (ForgeLabelsError).
	Labels []string `yaml:"labels,omitempty" json:"labels,omitempty"`
}

// ForgeTriggerLabels returns the labels that start this invocation's bot on
// a labelled issue — its forge.labels, copied so a caller can reorder them
// without touching the manifest. aliased reports that the labels come from a
// key other than forge.labels: no other key is read, so it is always false,
// and callers take both values so that reading an alias changes none of them.
// A non-forge invocation has none.
func (i Invocation) ForgeTriggerLabels() (labels []string, aliased bool) {
	if i.Kind != InvocationKindForge || i.Forge == nil || len(i.Forge.Labels) == 0 {
		return nil, false
	}
	return append([]string(nil), i.Forge.Labels...), false
}

// ErrForgeLabels is the class of a `labels:` declaration the manifest
// decoder refuses: on a forge event that carries no label, or with a
// pattern that can match nothing.
var ErrForgeLabels = errors.New("forge labels refused")

// ForgeLabelsError names the refused `labels:` declaration: where it sits in
// the manifest, the event it is declared on when the event is the reason,
// and why it is refused.
type ForgeLabelsError struct {
	// Path is the manifest path of the declaration, "invocations[2].forge.labels"
	// or "forge.labels".
	Path string
	// Event is the invocation's event when labels sit on an event that
	// carries none; "" for a refused pattern.
	Event string
	// Reason says what is refused.
	Reason string
}

func (e *ForgeLabelsError) Error() string {
	if e.Event != "" {
		return fmt.Sprintf("%s: declared on event %q — %s", e.Path, e.Event, e.Reason)
	}
	return fmt.Sprintf("%s: %s", e.Path, e.Reason)
}

func (e *ForgeLabelsError) Is(target error) bool { return target == ErrForgeLabels }

// validateForgeLabels refuses a label pattern that is empty or blank: the
// webhook label matcher (webhooks.MatchLabel) trims a pattern before reading
// it and matches no label with an empty one, so the entry would sit in the
// manifest and claim nothing. path names the list in the manifest.
func validateForgeLabels(path string, labels []string) error {
	for i, label := range labels {
		if strings.TrimSpace(label) == "" {
			return &ForgeLabelsError{
				Path:   fmt.Sprintf("%s[%d]", path, i),
				Reason: `an empty pattern matches no label (want "*", a label, or a leading "*" for a suffix)`,
			}
		}
	}
	return nil
}

// InvocationCommand is the payload of a kind=command invocation.
type InvocationCommand struct {
	// Name is the slash-command id WITHOUT the leading "/" (e.g. "revi",
	// "featurly"). Lowercase ^[a-z][a-z0-9_-]*$.
	Name string `yaml:"name" json:"name"`
	// Aliases are additional command ids that route to this bot (e.g. the
	// technical name "feature-dev" aliasing the persona "featurly").
	Aliases []string `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	// Scope restricts where the command is honoured: "pr" (default),
	// "issue", or "any".
	Scope string `yaml:"scope,omitempty" json:"scope,omitempty"`
	// MinReplierRole overrides the webhook's MinReplierRole for THIS
	// command — a mutating bot can demand "maintainer" while a reviewer
	// stays "developer". Empty inherits the webhook default.
	MinReplierRole string `yaml:"min_replier_role,omitempty" json:"min_replier_role,omitempty"`
	// Disambiguator resolves a same-name command shared by two co-enabled
	// bots (the review-pr vs revi-converse pattern): "when_args_empty"
	// claims a bare "/cmd", "when_args_present" claims "/cmd <args>". Empty
	// claims the command unconditionally.
	Disambiguator string `yaml:"disambiguator,omitempty" json:"disambiguator,omitempty"`

	// OpensMR marks this command as one whose bot opens a merge/pull request
	// AND should back-link the original issue the human commented on. When set
	// and the command fires in board mode, the dispatch layer stamps
	// open_mr="true" + source_issue_ref=<subject URL/ref> into the materialised
	// card's bot_args, so the routed bot (a code-improvement bot that declares
	// the matching open_mr / source_issue_ref vars) opens the MR and links the
	// issue. Off for read-only commands (e.g. /revi) so unrelated board
	// commands aren't stamped.
	OpensMR bool `yaml:"opens_mr,omitempty" json:"opens_mr,omitempty"`
}

// InvocationSchedule is the payload of a kind=schedule invocation.
type InvocationSchedule struct {
	// SuggestedCron is a 5-field cron expression the Integrations UI
	// proposes as a default. Advisory — the operator picks the final
	// schedule; iterion's cloud scheduler (pkg/cloudsched) owns firing.
	SuggestedCron string `yaml:"suggested_cron,omitempty" json:"suggested_cron,omitempty"`
	// DefaultVars are vars stamped on each scheduled run.
	DefaultVars map[string]string `yaml:"default_vars,omitempty" json:"default_vars,omitempty"`
}

// InvocationKeepalive is the payload of a kind=keepalive invocation.
// InvocationConnector is the payload of a kind=connector invocation
// (ADR-168 §6): the trigger a connector package declares, the filter values
// the bot suggests, and its var map — a bot var to an expression over
// `event`. The manifest suggests; an operator binds it to a connection.
type InvocationConnector struct {
	// Trigger is the package trigger id, `<connector>.<resource>.<verb>`.
	Trigger string `yaml:"trigger" json:"trigger"`
	// Filters are suggested values per filter id the trigger declares.
	Filters map[string][]string `yaml:"filters,omitempty" json:"filters,omitempty"`
	// Vars maps a bot var to an expression over the event.
	Vars map[string]string `yaml:"vars,omitempty" json:"vars,omitempty"`
}

var (
	connectorTriggerRe = regexp.MustCompile(`^[a-z][a-z0-9-]*(\.[a-z][a-z0-9_-]*)+$`)
	connectorFilterRe  = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	connectorVarRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

type InvocationKeepalive struct {
	// Interval is how often to relaunch the bot (Go duration, e.g. "30s",
	// "5m"). Required, must be >= KeepaliveMinInterval. Sub-minute values
	// need the resident in-process scheduler.
	Interval string `yaml:"interval" json:"interval"`
	// StaleAfter is the silence cutoff: a running run whose last progress is
	// older than this is treated as dead, so a fresh run relaunches and the
	// zombie is reaped. Empty defaults to schedgate.DefaultStaleAfter.
	StaleAfter string `yaml:"stale_after,omitempty" json:"stale_after,omitempty"`
	// DefaultVars are vars stamped on each relaunched run.
	DefaultVars map[string]string `yaml:"default_vars,omitempty" json:"default_vars,omitempty"`
}

// Board card-event kinds a kind=board invocation may filter on. These mirror
// the trigger package's Kind* constants; bundle can't import trigger (trigger
// imports bundle), so they are duplicated here and kept in sync — the closed
// set is enforced at parse time so a typo fails fast.
const (
	BoardKindCardCreated = "card.created"
	BoardKindCardMoved   = "card.moved"
	BoardKindCardLabeled = "card.labeled"
	BoardKindCardUpdated = "card.updated"
)

var knownBoardKinds = map[string]bool{
	BoardKindCardCreated: true,
	BoardKindCardMoved:   true,
	BoardKindCardLabeled: true,
	BoardKindCardUpdated: true,
}

// InvocationBoard is the optional payload of a kind=board invocation. It
// declares which native-board transitions fire this bot: the card-event
// kinds (On), the board states the card must have entered (ToStates), and the
// labels the card must ALL carry (AllLabels). An empty block keeps the legacy
// behaviour — the bot is a plain dispatcher target picked up when an issue's
// Bot == this bot. With a block, the orchestrator/operator derives a
// trigger.Subscription whose Matcher fires the bot the moment a matching card
// transition lands, instead of waiting for the dispatcher poll.
type InvocationBoard struct {
	// On filters by card-event kind (subset of knownBoardKinds). Empty = any.
	On []string `yaml:"on,omitempty" json:"on,omitempty"`
	// ToStates fires only when the card enters one of these board states.
	// Empty = any state.
	ToStates []string `yaml:"to_states,omitempty" json:"to_states,omitempty"`
	// AllLabels requires the card to carry every listed label (AND). Empty =
	// no label constraint.
	AllLabels []string `yaml:"all_labels,omitempty" json:"all_labels,omitempty"`
	// ConsumeLabels strips the AllLabels set from the card atomically before
	// firing, so the labels act as a one-shot trigger: a card-event storm
	// (forge re-syncs, edits) cannot re-fire, and re-adding the label re-arms
	// the trigger. Only meaningful with mode=direct (the promote path is
	// already idempotent); requires a non-empty AllLabels.
	ConsumeLabels bool `yaml:"consume_labels,omitempty" json:"consume_labels,omitempty"`
}

var (
	commandNameRe       = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	knownCommandScopes  = map[string]bool{"": true, "pr": true, "issue": true, "any": true}
	knownDisambiguators = map[string]bool{"": true, "when_args_empty": true, "when_args_present": true}
)

// validateInvocations rejects malformed invocations at parse time so a typo
// fails fast (same bar as forge.events). It checks the kind/mode enums, the
// per-kind required payload + payload mutual-exclusivity, the command-name
// shape, intra-bot command-name uniqueness, and that forge.labels sits on
// the one event that carries a label. Cross-bot command collisions are a
// provisioning-time concern (pkg/forge), not a manifest one.
func validateInvocations(invs []Invocation) error {
	seenCmd := map[string]bool{}
	seenKey := map[string]bool{}
	for idx, inv := range invs {
		if !knownInvocationKinds[inv.Kind] {
			return fmt.Errorf("invocations[%d]: unknown kind %q (known: forge, command, schedule, board, keepalive, connector)", idx, inv.Kind)
		}
		if !knownExecutionModes[inv.Mode] {
			return fmt.Errorf("invocations[%d]: invalid mode %q (want direct, board or deliver)", idx, inv.Mode)
		}
		if inv.Connector != nil && inv.Kind != InvocationKindConnector {
			return fmt.Errorf("invocations[%d]: only kind=connector takes a connector: block", idx)
		}
		switch inv.Kind {
		case InvocationKindForge:
			if inv.Forge == nil {
				return fmt.Errorf("invocations[%d]: kind=forge requires a forge: block", idx)
			}
			if !KnownForgeEvents[inv.Forge.Event] {
				return fmt.Errorf("invocations[%d].forge: unknown event %q (known: %s)", idx, inv.Forge.Event, strings.Join(knownForgeEventNames(), ", "))
			}
			if inv.Command != nil || inv.Schedule != nil || inv.Keepalive != nil {
				return fmt.Errorf("invocations[%d]: kind=forge must not set a command:/schedule:/keepalive: block", idx)
			}
			// A label starts a bot on a labelled issue and nowhere else: on
			// any other event the list would be read by nothing, so it is
			// refused where it is written instead of being ignored.
			labelsPath := fmt.Sprintf("invocations[%d].forge.labels", idx)
			if len(inv.Forge.Labels) > 0 && inv.Forge.Event != ForgeEventIssueLabeled {
				return &ForgeLabelsError{
					Path:   labelsPath,
					Event:  inv.Forge.Event,
					Reason: fmt.Sprintf("labels start a bot on event %q only", ForgeEventIssueLabeled),
				}
			}
			if err := validateForgeLabels(labelsPath, inv.Forge.Labels); err != nil {
				return err
			}
		case InvocationKindCommand:
			if inv.Command == nil {
				return fmt.Errorf("invocations[%d]: kind=command requires a command: block", idx)
			}
			if !knownCommandScopes[inv.Command.Scope] {
				return fmt.Errorf("invocations[%d].command: invalid scope %q (want pr, issue, or any)", idx, inv.Command.Scope)
			}
			if !knownDisambiguators[inv.Command.Disambiguator] {
				return fmt.Errorf("invocations[%d].command: invalid disambiguator %q (want when_args_empty or when_args_present)", idx, inv.Command.Disambiguator)
			}
			for _, nm := range append([]string{inv.Command.Name}, inv.Command.Aliases...) {
				lc := strings.ToLower(nm)
				if !commandNameRe.MatchString(lc) {
					return fmt.Errorf("invocations[%d].command: invalid name %q (want ^[a-z][a-z0-9_-]*$)", idx, nm)
				}
				if seenCmd[lc] {
					return fmt.Errorf("invocations[%d].command: duplicate command name %q within this bot", idx, lc)
				}
				seenCmd[lc] = true
			}
			if inv.Forge != nil || inv.Schedule != nil || inv.Keepalive != nil {
				return fmt.Errorf("invocations[%d]: kind=command must not set a forge:/schedule:/keepalive: block", idx)
			}
		case InvocationKindSchedule:
			if inv.Schedule == nil {
				return fmt.Errorf("invocations[%d]: kind=schedule requires a schedule: block", idx)
			}
			if c := strings.TrimSpace(inv.Schedule.SuggestedCron); c != "" {
				if fields := strings.Fields(c); len(fields) != 5 {
					return fmt.Errorf("invocations[%d].schedule: suggested_cron %q must be a 5-field cron expression", idx, c)
				}
			}
			if inv.Forge != nil || inv.Command != nil || inv.Keepalive != nil {
				return fmt.Errorf("invocations[%d]: kind=schedule must not set a forge:/command:/keepalive: block", idx)
			}
		case InvocationKindBoard:
			if inv.Forge != nil || inv.Command != nil || inv.Schedule != nil || inv.Keepalive != nil {
				return fmt.Errorf("invocations[%d]: kind=board takes only an optional board: block (not forge:/command:/schedule:/keepalive:)", idx)
			}
			if inv.Board != nil {
				for _, k := range inv.Board.On {
					if !knownBoardKinds[k] {
						return fmt.Errorf("invocations[%d].board: unknown on %q (known: %s, %s, %s, %s)", idx, k, BoardKindCardCreated, BoardKindCardMoved, BoardKindCardLabeled, BoardKindCardUpdated)
					}
				}
				if inv.Board.ConsumeLabels && len(inv.Board.AllLabels) == 0 {
					return fmt.Errorf("invocations[%d].board: consume_labels requires a non-empty all_labels", idx)
				}
			}
		case InvocationKindKeepalive:
			if inv.Keepalive == nil {
				return fmt.Errorf("invocations[%d]: kind=keepalive requires a keepalive: block", idx)
			}
			iv := strings.TrimSpace(inv.Keepalive.Interval)
			if iv == "" {
				return fmt.Errorf("invocations[%d].keepalive: interval is required", idx)
			}
			d, err := time.ParseDuration(iv)
			if err != nil {
				return fmt.Errorf("invocations[%d].keepalive: invalid interval %q: %w", idx, iv, err)
			}
			if d < KeepaliveMinInterval {
				return fmt.Errorf("invocations[%d].keepalive: interval %q is below the %s floor", idx, iv, KeepaliveMinInterval)
			}
			if sa := strings.TrimSpace(inv.Keepalive.StaleAfter); sa != "" {
				sd, err := time.ParseDuration(sa)
				if err != nil {
					return fmt.Errorf("invocations[%d].keepalive: invalid stale_after %q: %w", idx, sa, err)
				}
				if sd <= 0 {
					return fmt.Errorf("invocations[%d].keepalive: stale_after must be > 0 (got %q)", idx, sa)
				}
			}
			if inv.Forge != nil || inv.Command != nil || inv.Schedule != nil || inv.Board != nil {
				return fmt.Errorf("invocations[%d]: kind=keepalive must not set a forge:/command:/schedule:/board: block", idx)
			}
		case InvocationKindConnector:
			if err := validateConnectorInvocation(inv); err != nil {
				return fmt.Errorf("invocations[%d]: %w", idx, err)
			}
		}
		// Two invocations of one kind sharing an identity derive the same
		// subscription: one row cannot answer for both. A kind=forge pair is
		// the exception: a stored manifest may declare one, and refusing it
		// here would stop a bot that loads from loading, so the pair is
		// warned (ForgeDuplicateKeyWarnings) and derives once
		// (ForgeIssueInvocations) instead of failing the whole manifest.
		if inv.Kind == InvocationKindForge {
			continue
		}
		if key := InvocationKey(invs, idx); key != "" {
			if seenKey[string(inv.Kind)+"\x00"+key] {
				return fmt.Errorf("invocations[%d]: a second %s invocation derives the same subscription (%s %q) — two of one kind must differ", idx, inv.Kind, keyField(inv.Kind), key)
			}
			seenKey[string(inv.Kind)+"\x00"+key] = true
		}
	}
	return nil
}

// canonicalBoard copies b with its lists sorted: the matcher reads them
// insensible to order (any-of on kinds and states, all-of on labels), so a
// cosmetic reorder of the manifest must not change the invocation's
// identity.
func canonicalBoard(b *InvocationBoard) *InvocationBoard {
	c := *b
	c.On = sortedCopy(b.On)
	c.ToStates = sortedCopy(b.ToStates)
	c.AllLabels = sortedCopy(b.AllLabels)
	return &c
}

func sortedCopy(in []string) []string {
	if in == nil {
		return nil
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// canonicalForgeLabels is a label set as the webhook label matcher reads
// it: each pattern trimmed and lower-cased (the match is case-insensitive
// and trims), the set sorted and without repeats (the match is any-of). Two
// lists that claim the same labels have one canonical form.
func canonicalForgeLabels(labels []string) []string {
	out := make([]string, 0, len(labels))
	seen := map[string]bool{}
	for _, label := range labels {
		label = strings.ToLower(strings.TrimSpace(label))
		if seen[label] {
			continue
		}
		seen[label] = true
		out = append(out, label)
	}
	sort.Strings(out)
	return out
}

// forgeLabelsDigest is the 16-hex digest of a label set's canonical form.
// Each label is hashed behind its length, so no label text — a comma, a
// separator — makes two different sets read alike; an empty set has a
// digest of its own, so every forge key carries the same three parts.
func forgeLabelsDigest(labels []string) string {
	h := sha256.New()
	var n [8]byte
	for _, label := range canonicalForgeLabels(labels) {
		binary.BigEndian.PutUint64(n[:], uint64(len(label)))
		h.Write(n[:])
		h.Write([]byte(label))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// keyField names what an invocation key is made of, for the duplicate
// refusal.
func keyField(kind InvocationKind) string {
	switch kind {
	case InvocationKindConnector:
		return "trigger"
	case InvocationKindSchedule:
		return "cron"
	case InvocationKindKeepalive:
		return "interval"
	}
	return "board block"
}

// validateConnectorInvocation checks a kind=connector invocation's shape. What
// its trigger, filters and expressions mean is the package's to say, checked
// when an operator binds it to a connection.
func validateConnectorInvocation(inv Invocation) error {
	c := inv.Connector
	if c == nil {
		return fmt.Errorf("kind=connector requires a connector: block")
	}
	if inv.Forge != nil || inv.Command != nil || inv.Schedule != nil || inv.Board != nil || inv.Keepalive != nil {
		return fmt.Errorf("kind=connector must not set a forge:/command:/schedule:/board:/keepalive: block")
	}
	if inv.ArgsVar != "" {
		return fmt.Errorf("kind=connector takes no args_var: its vars map names what each var reads")
	}
	if !connectorTriggerRe.MatchString(c.Trigger) {
		return fmt.Errorf("connector.trigger %q is not a <connector>.<resource>.<verb> trigger id", c.Trigger)
	}
	for id, values := range c.Filters {
		if !connectorFilterRe.MatchString(id) {
			return fmt.Errorf("connector.filters: %q is not a filter id", id)
		}
		if len(values) == 0 {
			return fmt.Errorf("connector.filters.%s: no value", id)
		}
	}
	for name, from := range c.Vars {
		if !connectorVarRe.MatchString(name) {
			return fmt.Errorf("connector.vars: %q is not a var name", name)
		}
		if strings.TrimSpace(from) == "" {
			return fmt.Errorf("connector.vars.%s: empty expression", name)
		}
	}
	return nil
}

// IsEnabled reports whether this bot should be advertised in the
// orchestrator-facing catalog by default. A nil Enabled (key absent
// from the manifest) is treated as enabled, so bots authored before the
// toggle existed remain visible. A workspace overlay may still override
// this — see botregistry.ResolveEnabled.
func (m *Manifest) IsEnabled() bool {
	if m == nil || m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

// LoadManifest reads and parses a manifest.yaml file. Missing file
// is not an error (returns nil, nil); only parse or schema errors fail.
func LoadManifest(path string) (*Manifest, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("bundle: read manifest %s: %w", path, err)
	}
	return decodeManifest(body, path)
}

// LoadManifestForDir loads dir's manifest whichever spelling carries it —
// the same both-spellings read OpenDir does. ADR-140: a bundle is a bundle
// on every surface, so a reader of the literal manifest.yaml would hand
// the .yml twin of one bundle two verdicts. A manifest.yaml that EXISTS
// and fails keeps its own failure as the verdict; the .yml spelling is
// only consulted when manifest.yaml is absent.
func LoadManifestForDir(dir string) (*Manifest, error) {
	m, err := LoadManifest(filepath.Join(dir, ManifestFile))
	if _, statErr := os.Stat(filepath.Join(dir, ManifestFile)); statErr == nil {
		return m, err
	}
	return LoadManifest(filepath.Join(dir, ManifestFileAlt))
}

// DecodeManifest parses + validates manifest bytes without touching the
// filesystem — the seam generators (pkg/botscaffold) use to hold their
// rendered manifest to the same bar as a loaded one before writing it.
func DecodeManifest(body []byte, srcLabel string) (*Manifest, error) {
	return decodeManifest(body, srcLabel)
}

// decodeManifest parses + validates manifest bytes (strict unmarshal,
// schema version, attachment-path safety). srcLabel names the source in
// errors. Shared by LoadManifest and WriteManifest's pre-write
// validation so a rewritten manifest is held to exactly the same bar as
// a loaded one.
func decodeManifest(body []byte, srcLabel string) (*Manifest, error) {
	var m Manifest
	if err := yamlx.UnmarshalStrict(body, &m); err != nil {
		return nil, fmt.Errorf("bundle: parse manifest %s: %w", srcLabel, err)
	}
	if m.SchemaVersion == 0 {
		m.SchemaVersion = CurrentManifestSchema
	}
	if m.SchemaVersion != CurrentManifestSchema {
		return nil, fmt.Errorf(
			"bundle: manifest schema_version %d not supported by this iterion build (expected %d) — upgrade iterion or downgrade the bundle",
			m.SchemaVersion, CurrentManifestSchema,
		)
	}
	// The keys the document DECLARES, read from the bytes here so every
	// load carries them: the floors table is asked for a release by a
	// key's PRESENCE (CatalogTaxonomySince), which a decoded zero value
	// cannot tell from an absent key.
	keys, err := DeclaredManifestKeys(body)
	if err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	m.DeclaredKeys = keys
	m.Icon = strings.TrimSpace(m.Icon)
	if len(m.Icon) > maxIconLen {
		return nil, fmt.Errorf("bundle: manifest %s: icon %q exceeds %d bytes — expected a short emoji", srcLabel, m.Icon, maxIconLen)
	}
	// The engine contract is parsed HERE, at the one door every manifest
	// load goes through, so a requirement this build cannot read fails on
	// the manifest rather than at the admission site that meant to enforce
	// it — a requirement silently skipped is the failure mode the field
	// exists to close.
	if err := m.Requires.Validate(); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	// Soft-normalize only — launch names may reference workflow vars,
	// which the manifest loader cannot see, so nothing here hard-fails.
	m.Launch = m.Launch.normalized()
	m.Chat = m.Chat.normalized()
	// Category/tags normalize FORM only (trim + lowercase + dedup): an
	// unknown slug or tag stays declared for the soft lint and the
	// Uncategorized group to name — never blanked, never rejected here.
	m.Category = normalizeBotCategory(m.Category)
	m.Tags = normalizeBotTagList(m.Tags)
	// Every attachment value is later joined to the bundle's attachments/
	// directory and opened as a file by the runtime. Reject absolute or
	// "../"-escaping values at parse time so a hostile bundle can't turn
	// that join into an arbitrary host-file read. This mirrors the tar
	// extractor's guardEntry — both untrusted path sources in a .botz are
	// validated identically.
	for name, rel := range m.Attachments {
		if err := validateAttachmentRelPath(name, rel); err != nil {
			return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
		}
	}
	if err := validateForgeRequirements(m.Forge); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateInvocations(m.Invocations); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateSecurityAlertsModeDefault(&m); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateDispatchWorkflowDefault(&m); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateChatSurface(m.Chat); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateAuthoring(m.Authoring); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateRepoRequirement(m.Repo); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateHandoff(m.Produces, m.Consumes); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateWorkflowSharing(m.Exports, m.Dependencies); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateFragmentSharing(m.Exports, m.Dependencies); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	if err := validateSkillSharing(&m.Exports, &m.Dependencies); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	// A typo in retry: must fail at parse time, next to its source. Left
	// unvalidated it would surface days later as a silently-defaulted
	// policy on a run nobody is watching.
	if err := retrypolicy.Validate(m.RetryPolicy()); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	// Same for routing: a typo in the author's routing block must fail the
	// load, not surface days later as a silently-ignored policy.
	if err := llmroute.Validate(m.RoutingPolicy()); err != nil {
		return nil, fmt.Errorf("bundle: manifest %s: %w", srcLabel, err)
	}
	return &m, nil
}

func validateWorkflowSharing(exports BundleExports, dependencies BundleDependencies) error {
	exportIDs := make(map[string]struct{}, len(exports.Workflows))
	for i := range exports.Workflows {
		exp := &exports.Workflows[i]
		exp.ID = strings.TrimSpace(exp.ID)
		exp.Path = filepath.ToSlash(filepath.Clean(strings.TrimSpace(exp.Path)))
		if exp.ID == "" {
			return fmt.Errorf("exports.workflows[%d].id is required", i)
		}
		if strings.ContainsAny(exp.ID, `/\\`) || exp.ID == "." || exp.ID == ".." {
			return fmt.Errorf("exports.workflows[%d].id %q must not contain path separators", i, exp.ID)
		}
		if _, duplicate := exportIDs[exp.ID]; duplicate {
			return fmt.Errorf("exports.workflows[%d].id %q is duplicated", i, exp.ID)
		}
		exportIDs[exp.ID] = struct{}{}
		if exp.Path == "" || exp.Path == "." {
			return fmt.Errorf("exports.workflows[%d].path is required", i)
		}
		if filepath.IsAbs(exp.Path) || strings.HasPrefix(exp.Path, "../") || exp.Path == ".." {
			return fmt.Errorf("exports.workflows[%d].path %q must stay inside the bundle", i, exp.Path)
		}
		if !strings.HasSuffix(strings.ToLower(exp.Path), ".bot") {
			return fmt.Errorf("exports.workflows[%d].path %q must name a .bot workflow", i, exp.Path)
		}
	}

	dependencyNames := make(map[string]struct{}, len(dependencies.Workflows))
	for i := range dependencies.Workflows {
		dep := &dependencies.Workflows[i]
		dep.Name = strings.TrimSpace(dep.Name)
		if dep.Name == "" {
			return fmt.Errorf("dependencies.workflows[%d].name is required", i)
		}
		if strings.ContainsAny(dep.Name, `/\\`) || dep.Name == "." || dep.Name == ".." {
			return fmt.Errorf("dependencies.workflows[%d].name %q must not contain path separators", i, dep.Name)
		}
		if _, duplicate := dependencyNames[dep.Name]; duplicate {
			return fmt.Errorf("dependencies.workflows[%d].name %q is duplicated", i, dep.Name)
		}
		dependencyNames[dep.Name] = struct{}{}
	}
	return nil
}

// validateSkillSharing holds both sides of `exports.skills` /
// `dependencies.skills` to the shape ADR-144 decided, one refusal per index
// so an author is told WHICH entry is wrong — the bar
// validateWorkflowSharing sets for the other artefact kind. It normalizes
// in place: trimmed names, a cleaned bundle-relative path, and an id that
// defaults to the name it is referenced under (the default the record
// spells out, never a guess at load time).
func validateSkillSharing(exports *BundleExports, dependencies *BundleDependencies) error {
	exportIDs := make(map[string]struct{}, len(exports.Skills))
	for i := range exports.Skills {
		exp := &exports.Skills[i]
		exp.ID = strings.TrimSpace(exp.ID)
		exp.Path = filepath.ToSlash(filepath.Clean(strings.TrimSpace(exp.Path)))
		if exp.ID == "" {
			return fmt.Errorf("exports.skills[%d].id is required", i)
		}
		if strings.ContainsAny(exp.ID, `/\`) || exp.ID == "." || exp.ID == ".." {
			return fmt.Errorf("exports.skills[%d].id %q must not contain path separators", i, exp.ID)
		}
		if _, duplicate := exportIDs[exp.ID]; duplicate {
			return fmt.Errorf("exports.skills[%d].id %q is duplicated", i, exp.ID)
		}
		exportIDs[exp.ID] = struct{}{}
		if exp.Path == "" || exp.Path == "." {
			return fmt.Errorf("exports.skills[%d].path is required", i)
		}
		if filepath.IsAbs(exp.Path) || strings.HasPrefix(exp.Path, "../") || exp.Path == ".." {
			return fmt.Errorf("exports.skills[%d].path %q must stay inside the bundle", i, exp.Path)
		}
		if !strings.HasSuffix(strings.ToLower(exp.Path), skillExtension) {
			return fmt.Errorf("exports.skills[%d].path %q must name a %s skill document", i, exp.Path, skillExtension)
		}
	}

	dependencyNames := make(map[string]struct{}, len(dependencies.Skills))
	for i := range dependencies.Skills {
		dep := &dependencies.Skills[i]
		dep.Name = strings.TrimSpace(dep.Name)
		dep.From = strings.TrimSpace(dep.From)
		dep.ID = strings.TrimSpace(dep.ID)
		if dep.Name == "" {
			return fmt.Errorf("dependencies.skills[%d].name is required", i)
		}
		if strings.ContainsAny(dep.Name, `/\`) || dep.Name == "." || dep.Name == ".." {
			return fmt.Errorf("dependencies.skills[%d].name %q must not contain path separators", i, dep.Name)
		}
		if err := refuseUnmaterializableSkillName(i, *dep); err != nil {
			return err
		}
		if _, duplicate := dependencyNames[dep.Name]; duplicate {
			return fmt.Errorf("dependencies.skills[%d].name %q is duplicated", i, dep.Name)
		}
		dependencyNames[dep.Name] = struct{}{}
		if dep.From == "" {
			return fmt.Errorf("dependencies.skills[%d].from is required: name the bundle that exports %q, since a name alone would resolve from any installed bundle that happens to export it", i, dep.Name)
		}
		if strings.ContainsAny(dep.From, `/\`) || dep.From == "." || dep.From == ".." {
			return fmt.Errorf("dependencies.skills[%d].from %q must not contain path separators", i, dep.From)
		}
		if dep.ID == "" {
			dep.ID = dep.Name
		}
		if strings.ContainsAny(dep.ID, `/\`) || dep.ID == "." || dep.ID == ".." {
			return fmt.Errorf("dependencies.skills[%d].id %q must not contain path separators", i, dep.ID)
		}
	}
	return nil
}

func validateAuthoring(a *AuthoringSpec) error {
	if a == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(a.EditableFiles))
	for i := range a.EditableFiles {
		f := &a.EditableFiles[i]
		f.Scope = strings.ToLower(strings.TrimSpace(f.Scope))
		rawPath := strings.ReplaceAll(strings.TrimSpace(f.Path), "\\", "/")
		switch f.Scope {
		case AuthoringScopeBundle, AuthoringScopeWorkspace:
		default:
			return fmt.Errorf("authoring.editable_files[%d]: unknown scope %q (known: %s, %s)", i, f.Scope, AuthoringScopeBundle, AuthoringScopeWorkspace)
		}
		if rawPath == "" || rawPath == "." {
			return fmt.Errorf("authoring.editable_files[%d]: path is required", i)
		}
		if filepath.IsAbs(rawPath) || strings.HasPrefix(rawPath, "/") || (len(rawPath) >= 3 && rawPath[1] == ':' && rawPath[2] == '/') {
			return fmt.Errorf("authoring.editable_files[%d]: path must be relative, got %q", i, rawPath)
		}
		for _, part := range strings.Split(rawPath, "/") {
			if part == ".." {
				return fmt.Errorf("authoring.editable_files[%d]: path escapes its %s root (%q)", i, f.Scope, rawPath)
			}
		}
		if strings.IndexByte(rawPath, 0) >= 0 {
			return fmt.Errorf("authoring.editable_files[%d]: path contains NUL", i)
		}
		if strings.ContainsAny(rawPath, "*?[") {
			return fmt.Errorf("authoring.editable_files[%d]: globs are not allowed; declare an exact path (%q)", i, rawPath)
		}
		f.Path = filepath.ToSlash(filepath.Clean(rawPath))
		if authoringSensitivePath(f.Path) {
			return fmt.Errorf("authoring.editable_files[%d]: secret-bearing path is not allowed (%q)", i, f.Path)
		}
		key := f.Scope + ":" + f.Path
		if _, ok := seen[key]; ok {
			return fmt.Errorf("authoring.editable_files[%d]: duplicate %s", i, key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func authoringSensitivePath(path string) bool {
	lower := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(lower)
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	if base == ".netrc" || base == ".git-credentials" || base == "secrets.json" || base == "secrets.key" || base == "auth.json" {
		return true
	}
	// The clone's own credential store holds the run's LIVE forge token in
	// plaintext, and for a repo-targeted run the workspace scope IS the clone
	// root — so a `{scope: workspace, path: .git/iterion-credentials}`
	// declaration would hand the token to the authoring surface. The name
	// comes from gitlib, where its writer reads it too; the prefix also covers
	// the sibling the atomic replace writes first (`.tmp`, `.tmp.$$`).
	if strings.HasPrefix(base, gitlib.CredentialStoreFile) {
		return true
	}
	if strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") || strings.HasSuffix(base, ".p12") || strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") {
		return true
	}
	for _, dir := range []string{"/.ssh/", "/.aws/", "/.gnupg/"} {
		if strings.Contains("/"+lower+"/", dir) {
			return true
		}
	}
	return false
}

// validateHandoff rejects an unusable produces:/consumes: declaration at parse
// time. Left unchecked, every one of these degrades to silence: an unknown kind
// matches no counterpart, a producer with no node has nothing to load, and a
// consumer with no var has nowhere to put the result — and the hand-off is
// best-effort by design, so nothing downstream would ever report the mistake.
func validateHandoff(produces []ProducedArtifact, consumes []ConsumedArtifact) error {
	for _, p := range produces {
		if !knownHandoffKinds[p.Kind] {
			return fmt.Errorf("produces: unknown kind %q (known: %s, %s)", p.Kind, HandoffKindReview, HandoffKindReviewLedger)
		}
		if strings.TrimSpace(p.Node) == "" {
			return fmt.Errorf("produces: kind %q declares no node to read the artifact from", p.Kind)
		}
	}
	for _, c := range consumes {
		if !knownHandoffKinds[c.Kind] {
			return fmt.Errorf("consumes: unknown kind %q (known: %s, %s)", c.Kind, HandoffKindReview, HandoffKindReviewLedger)
		}
		if strings.TrimSpace(c.Var) == "" {
			return fmt.Errorf("consumes: kind %q declares no var to stamp the result into", c.Kind)
		}
		if c.From != strings.TrimSpace(c.From) {
			return fmt.Errorf("consumes: from %q must equal its trimmed form", c.From)
		}
		if c.EffectiveScope() != HandoffScopePR {
			return fmt.Errorf("consumes: unknown scope %q (known: %s)", c.Scope, HandoffScopePR)
		}
	}
	return nil
}

// validateRepoRequirement rejects unknown mode/visibility values at parse
// time so a typo fails fast (same bar as forge: and invocations:).
func validateRepoRequirement(r *RepoRequirement) error {
	if r == nil {
		return nil
	}
	switch r.Mode {
	case RepoModeRequired, RepoModeOptional, RepoModeNone:
	default:
		return fmt.Errorf("repo: unknown mode %q (known: %s, %s, %s)", r.Mode, RepoModeRequired, RepoModeOptional, RepoModeNone)
	}
	switch r.Visibility {
	case "", "private", "public":
	default:
		return fmt.Errorf("repo: unknown visibility %q (known: private, public)", r.Visibility)
	}
	return nil
}

// validateForgeRequirements rejects an unknown event name or a malformed
// token-scope entry in a manifest `forge:` block at parse time, so a typo
// fails fast (same bar as attachments:). The forge.secret cross-reference
// against the bundle's main.bot `secrets:` block is a soft check surfaced
// by botregistry, not enforced here — decodeManifest does not see main.bot.
func validateForgeRequirements(f *ForgeRequirements) error {
	if f == nil {
		return nil
	}
	for _, ev := range f.Events {
		if !KnownForgeEvents[ev] {
			return fmt.Errorf("forge: unknown event %q (known: %s, %s)", ev, ForgeEventPullRequest, ForgeEventPullRequestComment)
		}
	}
	if err := validateForgeLabels("forge.labels", f.Labels); err != nil {
		return err
	}
	for key, level := range f.TokenScopes {
		if !knownForgeScopeKeys[key] {
			return fmt.Errorf("forge.token_scopes: unknown scope %q (known: %s)", key, strings.Join(knownForgeScopeNames(), ", "))
		}
		if !knownForgeScopeLevels[level] {
			return fmt.Errorf("forge.token_scopes[%s]: invalid level %q (want read, write, or admin)", key, level)
		}
	}
	seenReview := map[string]bool{}
	for _, slug := range f.ReviewBots {
		if !reviewBotSlug(slug) {
			return fmt.Errorf("forge.review_bots: %q is not a bot slug (lowercase letters, digits and dashes)", slug)
		}
		if seenReview[slug] {
			return fmt.Errorf("forge.review_bots: %q is listed twice", slug)
		}
		seenReview[slug] = true
	}
	if f.Webhook != nil {
		switch scope := strings.ToLower(strings.TrimSpace(f.Webhook.AuthorScope)); scope {
		case "", AuthorScopeShared, AuthorScopeExclusive:
		default:
			return fmt.Errorf("forge.webhook.author_scope: unknown value %q (known: %s, %s)", scope, AuthorScopeShared, AuthorScopeExclusive)
		}
	}
	return nil
}

// reviewBotSlug reports whether s spells a catalogue bot slug: lowercase
// letters, digits and single dashes, starting with a letter.
func reviewBotSlug(s string) bool {
	if s == "" || len(s) > 64 || s[0] < 'a' || s[0] > 'z' || strings.HasSuffix(s, "-") || strings.Contains(s, "--") {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// validateDispatchWorkflowDefault refuses an invocation default_vars naming
// DispatchWorkflowVar in a manifest that declares the actions scope.
// Provisioning stamps a schedule invocation's default_vars onto the schedule
// row, and a bot row is written by roles below the team admin who owns the
// schedule — so a default there would let the bot's author, not the
// operator, choose the workflow every tick dispatches. A keepalive's
// default_vars are refused alike: the same author, the same row.
func validateDispatchWorkflowDefault(m *Manifest) error {
	if m.Forge == nil {
		return nil
	}
	if _, declared := m.Forge.TokenScopes[ForgeScopeActions]; !declared {
		return nil
	}
	for idx, inv := range m.Invocations {
		var defaults map[string]string
		switch {
		case inv.Schedule != nil:
			defaults = inv.Schedule.DefaultVars
		case inv.Keepalive != nil:
			defaults = inv.Keepalive.DefaultVars
		}
		if _, ok := defaults[DispatchWorkflowVar]; ok {
			return fmt.Errorf("invocations[%d]: default_vars names %q, the workflow the %s scope dispatches — an operator names it on the schedule row; a manifest never supplies it",
				idx, DispatchWorkflowVar, ForgeScopeActions)
		}
	}
	return nil
}

// validateSecurityAlertsModeDefault refuses an invocation default_vars that
// names SecurityAlertsModeVar or SecurityAlertsMaxDismissalsVar, in ANY
// manifest. Provisioning stamps a schedule invocation's default_vars onto the
// schedule row and keeps them across later versions (mergeScheduleVars), and
// the server reads the dismissal authority from that row. A default there,
// even from a version that did not declare the scope yet, would let the
// bot's author, not the team admin, switch dismissals on or raise their cap.
func validateSecurityAlertsModeDefault(m *Manifest) error {
	for idx, inv := range m.Invocations {
		var defaults map[string]string
		switch {
		case inv.Schedule != nil:
			defaults = inv.Schedule.DefaultVars
		case inv.Keepalive != nil:
			defaults = inv.Keepalive.DefaultVars
		}
		for _, name := range []string{SecurityAlertsModeVar, SecurityAlertsMaxDismissalsVar, ReviewLaunchMaxVar} {
			if _, ok := defaults[name]; ok {
				return fmt.Errorf("invocations[%d]: default_vars names %q, a schedule-row var reserved to a team admin (an authority the server reads from the row): a manifest never sets it",
					idx, name)
			}
		}
	}
	return nil
}

// validateAttachmentRelPath rejects a manifest `attachments:` value that
// is absolute or escapes the bundle root via "..". The downstream
// consumer builds the on-disk path with a bare
// filepath.Join(AttachmentsDir, value) followed by os.Open, so an
// unvalidated value such as "../../../../etc/passwd" would read an
// arbitrary host file. Keep this in lock-step with tar.go's guardEntry.
func validateAttachmentRelPath(name, rel string) error {
	if strings.TrimSpace(rel) == "" {
		return fmt.Errorf("attachment %q has an empty path", name)
	}
	if filepath.IsAbs(rel) {
		return fmt.Errorf("attachment %q path must be relative, got absolute %q", name, rel)
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == "." {
		return fmt.Errorf("attachment %q has an empty path", name)
	}
	if strings.HasPrefix(clean, "/") {
		return fmt.Errorf("attachment %q path must be relative, got absolute %q", name, rel)
	}
	for _, part := range strings.Split(clean, "/") {
		if part == ".." {
			return fmt.Errorf("attachment %q path escapes the bundle (%q)", name, rel)
		}
	}
	return nil
}
