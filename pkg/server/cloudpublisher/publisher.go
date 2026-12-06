// Package cloudpublisher wires runview.LaunchPublisher on top of
// NATS + Mongo so the cloud-mode `iterion server` can hand work off
// to the runner pool instead of executing in-process.
//
// The package lives under pkg/server/ rather than pkg/runview/ to
// keep the runview package free of NATS / Mongo imports — runview
// remains the local-mode entry point even when a cloud build is in
// the binary, and a build-time cycle would prevent that.
//
// Plan §F (T-31, T-32, T-33).
package cloudpublisher

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/SocialGouv/iterion/pkg/dsl/unit"
	"github.com/google/uuid"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"os"
	"path/filepath"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/botregistry"
	"github.com/SocialGouv/iterion/pkg/budgetfloor"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/cloud/metrics"
	"github.com/SocialGouv/iterion/pkg/credpool"
	"github.com/SocialGouv/iterion/pkg/reviewtopology"
	"github.com/SocialGouv/iterion/pkg/usagecap"

	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
	"github.com/SocialGouv/iterion/pkg/errtrack"
	"github.com/SocialGouv/iterion/pkg/forge"

	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/internal/appinfo"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/pluginsource"
	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/reliability"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Config bundles the dependencies of the publisher.
type Config struct {
	NATS  *natsq.Conn
	Store store.RunStore
	// PriceFeedEffective answers the run's effective gateway price-feed
	// table (ADR-163): the server-side fold over the platform, org and
	// team feeds, nil when no feed answers. A func, not a store handle:
	// the publisher never learns where feeds live, and the fold's
	// precedence (an answering feed over the operator floor, team over
	// org over platform) stays beside the stores that own it. Nil (local
	// shape, no stores) means no feed and the operator table is the floor.
	// An error is a level the fold could not read: the launch or resume
	// is refused with it (ADR-166 §4).
	PriceFeedEffective func(ctx context.Context, orgID, teamID string, named []string) (json.RawMessage, error)
	// RunPolicyEffective answers the run policy (pkg/runpolicy, ADR-183)
	// a launch is stamped with: the server-side fold over the bot, team,
	// org and platform levels. It never fails a launch — a level it cannot
	// read stamps a run that parks its pauses at once, and says so. Nil
	// (local shape, no stores) stamps nothing: the run parks at once.
	RunPolicyEffective func(ctx context.Context, orgID, teamID, botID string) *store.RunPolicySnapshot
	// MongoColl is the Mongo collection the publisher counts
	// queued runs against (for queue_position computation). The
	// caller passes it directly so the publisher doesn't have to
	// re-resolve it from the store interface.
	MongoColl *mongo.Collection
	Logger    *iterlog.Logger
	// Metrics, when non-nil, increments iterion_runs_created_total
	// after every successful Launch / Resume publish.
	Metrics *metrics.Registry

	// ApiKeys is the BYOK store. When non-nil, the publisher
	// resolves per-tenant credentials at launch time and seals
	// them into a per-run RunSecrets record. The runner unseals
	// and injects them into the engine ctx.
	ApiKeys secrets.ApiKeyStore
	// GenericSecrets stores workflow/user secrets addressable by name
	// from the DSL `secrets:` block.
	GenericSecrets secrets.GenericSecretStore
	// BotBindings, when non-nil, is consulted during generic-secret
	// resolution so an org-bound secret resolves for the launching bot
	// (user > binding > team priority).
	BotBindings secrets.BotSecretBindingStore
	// RunSecrets persists the sealed bundle keyed by SecretsRef.
	RunSecrets secrets.RunSecretsStore
	// Sealer is the AES-GCM master-key sealer (shared with the
	// REST handlers).
	Sealer secrets.Sealer
	// OAuthForfait is the per-user OAuth credential store. When
	// non-nil and a run's owner has connected an OAuth subscription,
	// the publisher embeds the verbatim credentials.json / auth.json
	// into the run bundle so the runner can materialise it for the
	// CLI subprocess.
	OAuthForfait secrets.OAuthStore
	// RotatedOAuthKinds names the forfait kinds this server's refresh
	// worker rotates (the kinds it has a client id for). A slot of such a
	// kind names its record, which the runner follows; any other slot names
	// none, and the runner keeps refreshing its own copy — a record nobody
	// rotates would otherwise let a long run die at token expiry.
	RotatedOAuthKinds []secrets.OAuthKind
	// ForgeConnections, when non-nil, lets the publisher resolve the
	// github_app connection a run's forge_token came from and thread its
	// bot login to the runner, so an installation token's commits are
	// attributed to the App bot (the runner can't self-resolve it — see
	// RunBundle.ForgeAppBotLogin).
	ForgeConnections connection.ForgeStore
	// PluginSources, when non-nil, resolves the launching team's git-hosted
	// org-private plugins at launch (pkg/pluginsource). This is the DURABLE
	// counterpart to a plugin installed into the pod's iterion home, which a
	// restart silently loses. Nil keeps local-only resolution.
	PluginSources *pluginsource.Resolver
	// SandboxImage, when non-nil, resolves the deployment's effective
	// `sandbox: auto` fallback image (platform runtime setting over the env
	// default) at publish time so the pinned value rides the RunMessage.
	// Nil → the runner keeps its own env/built-in resolution.
	SandboxImage func(context.Context) string
	// UsageCaps, when non-nil, is the shared record of what the fleet has
	// learned about each subscription's own quota windows (pkg/usagecap,
	// written by every runner). The launch consults it to skip a forfait
	// whose window is CLOSED, which is what lets the run fall through to
	// the next credential tier instead of parking for a reset.
	UsageCaps usagecap.Store
	// PlatformCredentialAudience, when non-nil, gates who may draw on the
	// PLATFORM credential tier. A nil resolver — or a deployment that never
	// wrote the record — admits every tenant, which is the behaviour before
	// the family existed.
	PlatformCredentialAudience *platformcfg.Resolver[platformcfg.PlatformCredentials]
	// CapPolicy, when non-nil, is the operator's usage-cap posture
	// (pkg/usagecap PolicySource). The walk consults it over the SAME
	// readings as the refusal skip: a credential the runner's pre-flight
	// is certain to park (hard cap reached, reset instant known) is
	// passed over like a refused one, so the tiers stay a fallback chain.
	// Nil keeps the walk refusal-evidence-only.
	CapPolicy usagecap.PolicySource
	// BudgetFloor, when non-nil, reserves window capacity for named
	// workloads (pkg/budgetfloor). It LOWERS the cap above for every bot a
	// reservation does not name, so the reserved workload still finds the
	// credential usable at a utilisation where the others have already been
	// passed over — the band between the two ceilings is the reserve.
	//
	// Consulted at the same place and over the same readings as CapPolicy,
	// deliberately: a reservation that decided on a different signal from
	// the skip it modifies would hold back a band the skip never respects.
	// Nil, or a policy reserving nothing, leaves the walk exactly as it was.
	BudgetFloor BudgetFloorSource
	// UsageCapTrust bounds how long a stored reading is believed by the
	// credential walk — the refusal evidence and the cap mirror alike
	// (usagecap.TrustFromEnv). The zero value applies the package
	// defaults.
	UsageCapTrust usagecap.Trust
	// UsageProbe, when non-nil, refreshes a forfait's readings from the
	// provider before the walk decides on stale-but-suggestive ones (see
	// UsageProbe). Nil keeps the walk on the ledger alone: past the trust
	// window a stale reading is simply not believed.
	UsageProbe UsageProbe
	// CredPool, when non-nil, lets a run with no credential of its own
	// draw on a contributor's lent subscription (pkg/credpool). Nil — the
	// default — simply means no pool tier.
	CredPool *credpool.Broker
	// Identity, when non-nil, lets the publisher resolve a run's team
	// to its parent org so the RunMessage carries the org id the launch
	// gate metered the run on. The runner charges LLM spend to that key
	// — without it (nil, or a pre-backfill org-less team) spend falls
	// back to the team key and an org-level monthly cost cap can never
	// accumulate against the org document.
	Identity TeamResolver
	// RequireLLMCredential refuses, at publish time, a run that cannot
	// possibly start: one whose every LLM route pins a provider iterion
	// knows and for which no tier (BYOK, OAuth forfait, pool, platform)
	// holds a credential. Off by default: the runner legitimately proceeds
	// on its pod's ambient env when the bundle carries nothing (see
	// runner.Config.SecretsRef semantics), so refusing is a deployment
	// decision — ITERION_CLOUD_REQUIRE_LLM_CREDENTIAL. A route the walk
	// cannot attribute (no model prefix, no provider hint, `auto`, a hint
	// outside the vocabulary) is never refused, on or off.
	RequireLLMCredential bool
	// RunnerPools, when non-nil, is the sovereign-pool registry: a mapped
	// team's launch routes only when the registry knows the pool AND its
	// state is active. Nil means no registry exists — no pool can be
	// mapped, so every team reads as unmapped (the adjusted F10 shape).
	// A registry read ERROR with a mapped team REFUSES: routing is a
	// boundary, never served from a stale cache.
	RunnerPools RunnerPoolResolver
}

// RunnerPoolResolver is the slice of the sovereign-pool registry the
// publisher needs: a fresh registry read (never cached — routing is a
// boundary).
type RunnerPoolResolver interface {
	Get(ctx context.Context) (*platformcfg.RunnerPools, error)
}

// TeamResolver is the slice of the identity store the publisher needs
// for org spend attribution and for the ORG credential tier, whose
// audience lives on the Org document.
type TeamResolver interface {
	GetTeam(ctx context.Context, id string) (identity.Team, error)
	GetOrg(ctx context.Context, id string) (identity.Org, error)
	// GetTeamByRunnerPool answers which team holds a pool (identity.Store's
	// one-team-per-pool accessor, ErrNotFound when none): the fork lane's
	// pool rule reads it, because a fork run must not land on another
	// team's sovereign pool (forkLanePoolRefusal).
	GetTeamByRunnerPool(ctx context.Context, pool string) (identity.Team, error)
}

// Publisher is a runview.LaunchPublisher backed by NATS + Mongo.
type Publisher struct {
	nats       *natsq.Conn
	publishRun func(context.Context, *queue.RunMessage) error
	// publishRetryDelays is nil in production (the bounded default below).
	// Tests replace it with zero delays while exercising the same choke point.
	publishRetryDelays []time.Duration
	cancelRun          func(string, store.LeaseIdentity) error
	// warmRun sends a command on a run's warm subject (ADR-183, warm.go).
	warmRun func(ctx context.Context, runID string, cmd queue.WarmCommand, admitted store.LeaseIdentity, timeout time.Duration) (queue.WarmReply, error)
	// runLocked reports whether a runner holds the run's lease (natsq).
	runLocked func(ctx context.Context, runID string) (bool, error)
	// maxPayload reports the NATS server-negotiated max message size so
	// the offload path can size a RunMessage against it. Nil (the default
	// in unit tests) disables IR offload — the message is published as-is.
	maxPayload           func() int64
	store                store.RunStore
	runs                 *mongo.Collection
	logger               *iterlog.Logger
	metrics              *metrics.Registry
	apiKeys              secrets.ApiKeyStore
	genericSecrets       secrets.GenericSecretStore
	botBindings          secrets.BotSecretBindingStore
	runSecrets           secrets.RunSecretsStore
	sealer               secrets.Sealer
	oauthForfait         secrets.OAuthStore
	rotatedOAuthKinds    map[string]bool
	forgeConns           connection.ForgeStore
	pluginSources        *pluginsource.Resolver
	sandboxImage         func(context.Context) string
	credPool             *credpool.Broker
	usageCaps            usagecap.Store
	capPolicy            usagecap.PolicySource
	budgetFloor          BudgetFloorSource
	platformAudience     *platformcfg.Resolver[platformcfg.PlatformCredentials]
	trust                usagecap.Trust
	usageProbe           UsageProbe
	identity             TeamResolver
	pools                RunnerPoolResolver
	requireLLMCredential bool
	// priceFeedEffective answers the run's effective gateway price-feed
	// table (ADR-163): the server-side fold over the platform, org and
	// team feeds, nil when no feed answers. A func, not a store handle:
	// the publisher never learns where feeds live, and the fold's
	// precedence (an answering feed over the operator floor, team over
	// org over platform) stays beside the stores that own it. Nil (local
	// shape, no stores) means no feed and the operator table is the floor
	// — the bundle then serializes exactly as before this field existed.
	// An error refuses the launch or resume.
	priceFeedEffective func(ctx context.Context, orgID, teamID string, named []string) (json.RawMessage, error)
	runPolicyEffective func(ctx context.Context, orgID, teamID, botID string) *store.RunPolicySnapshot
	// irNonceSource is nil in production: an offloaded IR's content id
	// draws its nonce from crypto/rand.Reader. Tests replace it to exercise
	// a source that fails.
	irNonceSource io.Reader

	// probedNoReading remembers the account keys whose provider probe came back
	// with NO READING — the provider reported no window at all, or it could not
	// be reached — with the instant it did.
	//
	// Both outcomes belong here, and the unreachable one is the likelier: an
	// outage is what re-fires the probe hardest, exactly when each attempt
	// costs a full timeout. A memo kept only for the successful-but-empty
	// answer converges on the rare branch and leaves the common one spinning.
	//
	// Without it the initial-account probe cannot converge: it fires
	// whenever a verified-account key holds zero readings, and the only
	// thing that ends that is a reading being recorded — which neither a probe
	// returning an empty slice nor a failing one ever does. The provider
	// produces the empty answer whenever the usage body omits the window keys,
	// sets them null, or omits utilization, so "nothing to report" was
	// indistinguishable from "never asked". Since fillFromPlatform probes
	// per ranked candidate, one publish could serialize a 5s round trip for
	// each of user + team + org + every platform rank, on the SYNCHRONOUS
	// launch path, at every launch.
	//
	// Deliberately a per-replica memo, not stored state: it is a cache of
	// an absence, and the trust window already governs how long an
	// observation is believed. A replica that restarts, or a second one,
	// simply asks once more.
	probedNoReadingMu sync.Mutex
	probedNoReading   map[string]time.Time

	// detached tracks fire-and-forget goroutines (e.g. MarkUsed
	// observability writes) so Drain can wait for them on shutdown
	// rather than letting orphan Mongo writes pile up against a
	// pod that's already past the SIGTERM mark.
	detached sync.WaitGroup
}

// spendOrgIDForTeam is the org id stamped on a run's queue message, the
// one its spend is charged on: the runner charges the org's budget on it
// and DERIVES the team's ceiling counter from it (ADR-175 D2), which the
// launch gate composes from the same Team.OrgID read fresh. So it is read
// fresh too, like the runner pool and the fallback policy, and a store
// error refuses the launch: a cached answer could name the org the team
// left, and a swallowed error would charge the run's dollars on neither
// the org nor the team the gate charged it on. "" when no team row answers,
// the team has no org, or no resolver is wired — the gate then meters the
// launch on the team's own key, and so does the runner.
func (p *Publisher) spendOrgIDForTeam(ctx context.Context, teamID string) (string, error) {
	if teamID == "" || p.identity == nil {
		return "", nil
	}
	t, err := p.identity.GetTeam(ctx, teamID)
	if errors.Is(err, identity.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cloudpublisher: resolve the org of team %s: %w (refusing the launch — its spend is charged on the team's org, never on a guess)", teamID, err)
	}
	return t.OrgID, nil
}

// ErrPoolRemapped marks a resume refused because the team's runner-pool
// mapping has moved past the run's frozen stamp. It is PERMANENT: the retry
// sweeper abandons (never re-arms) a resume failing with it — re-arming
// would flip the doc queued→failed every cycle until the attempt budget
// burned, on a refusal no retry can cure.
var ErrPoolRemapped = errors.New("cloudpublisher: the run's runner pool no longer matches its team's mapping")

// ErrPoolNotRouted marks the registry's DECIDED refusal to route a pool
// (poolRoutes): no registry wired, a registry holding no pools, a pool it
// does not know, a pool not in state active. A registry that cannot be read
// is not this error — it refuses as the transient it is.
var ErrPoolNotRouted = errors.New("cloudpublisher: the runner-pool registry does not route this pool")

// errPoolInTransition marks, beside ErrPoolNotRouted, a pool the registry
// knows in a lifecycle state the operator moves through — provisioning
// (topology up, runners not yet consuming) or draining. The refusal is
// decided, but the next state change cures it with no edit to whatever named
// the pool, so a reader that treats a decided refusal as permanent (the fork
// lane's, routesForTrust) keeps this one transient.
var errPoolInTransition = errors.New("the pool is in a lifecycle transition")

// poolRoutes decides whether a team's frozen pool may route right now: the
// registry must know the pool AND its state must be active (the operator's
// explicit "runners for this pool are deployed and consuming" — plan v2.1
// D4' lifecycle). A registry read error refuses; an unknown or non-active
// pool refuses naming its state. No registry wired at all with a mapped
// team also refuses: routing without an explicit registry is the leak this
// slice exists to make impossible.
func (p *Publisher) poolRoutes(ctx context.Context, pool string) error {
	if pool == "" {
		return nil
	}
	if p.pools == nil {
		return fmt.Errorf("%w: team is mapped to runner pool %q but no pool registry is wired — refusing (routing requires an explicit registry entry in state active)", ErrPoolNotRouted, pool)
	}
	rec, err := p.pools.Get(ctx)
	if err != nil {
		return fmt.Errorf("cloudpublisher: read the runner-pool registry for pool %q: %w (refusing)", pool, err)
	}
	if rec == nil {
		return fmt.Errorf("%w: team is mapped to runner pool %q but the registry holds no pools — refusing", ErrPoolNotRouted, pool)
	}
	for i := range rec.Pools {
		if rec.Pools[i].Name != pool {
			continue
		}
		switch rec.Pools[i].State {
		case platformcfg.RunnerPoolActive:
		case platformcfg.RunnerPoolProvisioning, platformcfg.RunnerPoolDraining:
			return fmt.Errorf("%w (%w): runner pool %q is %q — routing requires state %q (the operator flips it when the pool's runners are deployed and consuming)", ErrPoolNotRouted, errPoolInTransition, pool, rec.Pools[i].State, platformcfg.RunnerPoolActive)
		default:
			return fmt.Errorf("%w: runner pool %q is %q — routing requires state %q (the operator flips it when the pool's runners are deployed and consuming)", ErrPoolNotRouted, pool, rec.Pools[i].State, platformcfg.RunnerPoolActive)
		}
		return nil
	}
	return fmt.Errorf("%w: team is mapped to runner pool %q but the registry does not know it — refusing", ErrPoolNotRouted, pool)
}

// resumePoolRefusal is the pool rule a resume answers to, read by
// SubmitResume and by the pre-metering ResumeFundingRefusal alike. A resume
// follows the run's FROZEN pool stamp, never the team's current mapping: the
// run's checkpoint, bundle and sealed credentials were bound to the pool it
// launched on, and silently following a re-mapping would move them across
// the boundary the stamp exists to hold. The current mapping is still read
// (fail closed) to NAME the disagreement; a deliberate move is a new launch.
// An untrusted run's stamp is its fork lane's pool, not its team's mapping:
// it follows the rule its launch crossed, re-judged now — a team mapped
// since, or a pool another team has taken, refuses it. Then the dispatch
// gate the launch carries: a pool-stamped resume routes only when its pool
// is registry-active.
// codemodeOrReplayed returns the resume's re-stated codemode choice, else
// the launch's persisted one. Empty wins over empty: a run launched without
// an override stays without one.
func codemodeOrReplayed(restated string, prior *store.Run) string {
	if restated != "" {
		return restated
	}
	if prior == nil {
		return ""
	}
	return prior.CodemodeOverride
}

// codemodeBoundsOrReplayed replays the prior launch's codemode bounds when
// unstated. An explicit quota-only restatement changes just the named quotas.
func codemodeBoundsOrReplayed(restated *ir.CodemodeBounds, prior *store.Run) *ir.CodemodeBounds {
	if prior == nil {
		return restated
	}
	return ir.ReplayCodemodeBounds(restated, prior.CodemodeBoundsOverride)
}

func (p *Publisher) resumePoolRefusal(ctx context.Context, prior *store.Run) error {
	currentPool, err := p.runnerPoolForTeam(ctx, prior.TenantID)
	if err != nil {
		return err
	}
	if prior.Trust.Trusted() {
		if currentPool != prior.RunnerPool {
			return fmt.Errorf("%w: run %s is bound to runner pool %q but its team is now mapped to %q — resume refused; relaunch the run on the new pool (a pool move is a new launch, never a re-stamp)", ErrPoolRemapped, prior.ID, prior.RunnerPool, currentPool)
		}
	} else if err := p.forkLanePoolRefusal(ctx, prior.TenantID, currentPool, prior.RunnerPool); err != nil {
		return fmt.Errorf("cloudpublisher: resume of run %s refused: %w", prior.ID, err)
	}
	if err := p.routesForTrust(ctx, prior.RunnerPool, prior.Trust); err != nil {
		return fmt.Errorf("cloudpublisher: resume of run %s refused: %w", prior.ID, err)
	}
	return nil
}

// runnerPoolForTeam names the runner pool the team is CURRENTLY mapped to,
// reading the team FRESH — never the 5-min org cache: a mapping is a
// security boundary, and a stale "unmapped" answer would route the run
// onto the shared pool. A store error REFUSES the launch (fail closed);
// only a definitive answer (mapped or not) lets it proceed.
func (p *Publisher) runnerPoolForTeam(ctx context.Context, teamID string) (string, error) {
	if teamID == "" {
		return "", nil
	}
	// p.identity == nil reads as "this deployment has no identity seam at
	// all" — and therefore NO mapping table: no team can be mapped, so the
	// only possible answer is the shared default. (The fail-closed case that
	// matters is a STORE ERROR with the seam wired, refused above; prod
	// wires the store at cmd/iterion/server.go.)
	if p.identity == nil {
		return "", nil
	}
	t, err := p.identity.GetTeam(ctx, teamID)
	if errors.Is(err, identity.ErrNotFound) {
		// A definitive answer: the team row does not exist, so it cannot be
		// mapped — the shared default applies. (The CI smoke launches under
		// exactly this shape.) A store that cannot ANSWER is the different
		// case below, and it refuses.
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cloudpublisher: resolve runner pool for team %s: %w (refusing the launch — the pool mapping must be known, never guessed)", teamID, err)
	}
	return t.RunnerPool, nil
}

// llmFallbackForTeam names the team's credential-fallback policy, read FRESH
// — the same boundary discipline as the pool mapping above: a stale or
// guessed answer would seal platform credentials into a sovereign team's
// runs. A store error refuses (fail closed); so does an unknown value, which
// is never read as the default. The same read answers the team's org: ""
// when no team row answers or the team has none.
func (p *Publisher) llmFallbackForTeam(ctx context.Context, teamID string) (policy, orgID string, err error) {
	if teamID == "" || p.identity == nil {
		return "", "", nil
	}
	t, err := p.identity.GetTeam(ctx, teamID)
	if errors.Is(err, identity.ErrNotFound) {
		// A definitive answer: no team row, no policy — the platform
		// default applies (the CI smoke launches under exactly this shape).
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("cloudpublisher: resolve llm fallback for team %s: %w (refusing the launch — the policy must be known, never guessed)", teamID, err)
	}
	if !identity.ValidLLMFallback(t.LLMFallback) {
		return "", "", fmt.Errorf("cloudpublisher: team %s carries an unknown llm_fallback policy %q — refusing the launch (set a valid policy with PUT /api/admin/teams/%s/llm-fallback)", teamID, t.LLMFallback, teamID)
	}
	return t.LLMFallback, t.OrgID, nil
}

// New builds a Publisher.
func New(cfg Config) (*Publisher, error) {
	if cfg.NATS == nil {
		return nil, fmt.Errorf("cloudpublisher: NATS connection is required")
	}
	if cfg.Store == nil {
		return nil, fmt.Errorf("cloudpublisher: Store is required")
	}
	if cfg.MongoColl == nil {
		return nil, fmt.Errorf("cloudpublisher: MongoColl is required for queue_position computation")
	}
	p := newPublisher(cfg)
	p.nats = cfg.NATS
	p.publishRun = func(ctx context.Context, msg *queue.RunMessage) error {
		_, err := cfg.NATS.PublishRun(ctx, msg)
		return err
	}
	p.cancelRun = cfg.NATS.CancelRun
	p.warmRun = cfg.NATS.WarmRun
	p.runLocked = cfg.NATS.IsRunLocked
	p.maxPayload = cfg.NATS.MaxPayload
	return p, nil
}

// NewForTesting builds a Publisher over cfg without the NATS connection and
// the Mongo queue collection New requires, handing every RunMessage to
// publish instead. It exists for the witnesses of OTHER packages that must
// drive the real publisher behind their carriers — the launch gate's funding
// arm (pkg/server) asks this publisher's own unfunded decision, and a double
// gentler or stricter than it would prove nothing about the decision it
// stands in for. Production wiring goes through New.
func NewForTesting(cfg Config, publish func(context.Context, *queue.RunMessage) error) *Publisher {
	p := newPublisher(cfg)
	p.publishRun = publish
	return p
}

// SetCancelForTesting hands the NATS cancel subject (iterion.cancel.<run_id>)
// of a NewForTesting publisher to cancel, for the witnesses of other packages
// that must see whether the real cancel path signalled a run, and which.
// Production wiring goes through New.
func (p *Publisher) SetCancelForTesting(cancel func(runID string, admitted store.LeaseIdentity) error) {
	p.cancelRun = cancel
}

// newPublisher maps cfg onto a Publisher, the queue transport left to the
// caller.
func newPublisher(cfg Config) *Publisher {
	if cfg.Logger == nil {
		cfg.Logger = iterlog.New(iterlog.LevelInfo, nil)
	}
	return &Publisher{
		store:                cfg.Store,
		runs:                 cfg.MongoColl,
		logger:               cfg.Logger,
		metrics:              cfg.Metrics,
		apiKeys:              cfg.ApiKeys,
		genericSecrets:       cfg.GenericSecrets,
		botBindings:          cfg.BotBindings,
		runSecrets:           cfg.RunSecrets,
		sealer:               cfg.Sealer,
		oauthForfait:         cfg.OAuthForfait,
		rotatedOAuthKinds:    rotatedOAuthKindSet(cfg.RotatedOAuthKinds),
		forgeConns:           cfg.ForgeConnections,
		pluginSources:        cfg.PluginSources,
		sandboxImage:         cfg.SandboxImage,
		credPool:             cfg.CredPool,
		usageCaps:            cfg.UsageCaps,
		priceFeedEffective:   cfg.PriceFeedEffective,
		runPolicyEffective:   cfg.RunPolicyEffective,
		capPolicy:            cfg.CapPolicy,
		budgetFloor:          cfg.BudgetFloor,
		platformAudience:     cfg.PlatformCredentialAudience,
		trust:                cfg.UsageCapTrust.Normalized(),
		usageProbe:           cfg.UsageProbe,
		identity:             cfg.Identity,
		pools:                cfg.RunnerPools,
		requireLLMCredential: cfg.RequireLLMCredential,
	}
}

// allKnownProviders is the static set the publisher tries to resolve
// for every run — the WALK's vocabulary (model.KnownRoutingProviders), the
// openai_compatible gateway included: every tier fills, restores and reports
// over it, and a gateway key travels as the pair its resolution carries (key,
// canonical URL, endpoint-aware fingerprint). Providers without a configured
// key are simply omitted from the bundle; the runner falls back to env or
// surfaces "no credentials" at the LLM call site. What a POOL may be asked
// for is the other list (model.KnownPoolProviders: poolWantOrder,
// wantForSlot).
var allKnownProviders = model.KnownRoutingProviders

func genericSecretNamesForWorkflow(wf *ir.Workflow) []string {
	if wf == nil || len(wf.Secrets) == 0 {
		return nil
	}
	names := make([]string, 0, len(wf.Secrets))
	for name, s := range wf.Secrets {
		if s.HasInlineValue() {
			continue
		}
		names = append(names, name)
	}
	return names
}

// requiredSecretsRefusal is the required-secret gate's refusal for missing
// (sorted), unreadable the resolver's report
// (secrets.ResolveGenericWithBindingsReport). A missing name with no
// unreadable candidate resolves to nothing: the refusal is
// secrets.ErrRequiredSecretUnresolved, which ends an automatic resume. When
// every missing name dropped a candidate on a read or an unseal error, nothing
// is known to be missing: the refusal names those errors and is not that
// error, so an automatic resume is retried.
func requiredSecretsRefusal(missing []string, unreadable map[string]error) error {
	readErrs := make([]error, 0, len(missing))
	for _, name := range missing {
		rerr, ok := unreadable[name]
		if !ok {
			return secrets.RequiredSecretsError(missing, "this team/bot")
		}
		readErrs = append(readErrs, fmt.Errorf("%q: %w", name, rerr))
	}
	return fmt.Errorf("cloudpublisher: %s — a stored candidate could not be read: %w", secrets.RequiredSecretsError(missing, "this team/bot").Error(), errors.Join(readErrs...))
}

// appBotLoginForForgeToken returns the github_app bot login (e.g.
// "iterion-forge-1234[bot]") whose managed secret backs the run's resolved
// forge push token, or "" when the token is a PAT/OAuth/GitLab token (the
// runner resolves those from the token's own /user) or the store is
// unavailable. Best-effort: any store error yields "".
func (p *Publisher) appBotLoginForForgeToken(ctx context.Context, tenantID string, resolved map[string]secrets.GenericResolution) string {
	if p.forgeConns == nil || tenantID == "" {
		return ""
	}
	var secretID string
	for _, name := range []string{"forge_token", "github_token"} {
		if r, ok := resolved[name]; ok && r.SecretID != "" {
			secretID = r.SecretID
			break
		}
	}
	if secretID == "" {
		return ""
	}
	conns, err := p.forgeConns.ListByTenant(ctx, tenantID)
	if err != nil {
		return ""
	}
	for _, c := range conns {
		if c.Kind == forge.KindGitHubApp && c.ManagedSecretID == secretID && strings.TrimSpace(c.AccountLogin) != "" {
			return c.AccountLogin
		}
	}
	return ""
}

// errUntrustedRequiresSecrets refuses a launch that pairs an untrusted
// workspace with a workflow whose secrets are not optional. The two cannot be
// honoured together — the tier that would resolve them is exactly the one an
// untrusted workspace must not reach — so the launch stops here, named, rather
// than starting a bot whose credential is silently unset.
var errUntrustedRequiresSecrets = errors.New("untrusted workspace cannot be given the workflow's required secrets")

// resolveAndSealCredentials looks up every provider key visible to
// (tenantID, ownerID), pairs it with any OAuth-forfait the owner has
// connected — falling back to a contributor's pooled subscription when the
// tenant has none — seals the resulting bundle, and persists it under a
// fresh secrets ref. An empty ref means no credentials are available; the
// runner then falls back to env.
//
// trust decides whether the tenant's WORKFLOW secrets are part of that
// bundle. It is a required parameter rather than a field read from somewhere
// convenient precisely so a future caller cannot omit it: the compiler asks
// every call site who wrote the code this bundle is about to be handed to.
// boundary is required for the same reason: whether this resolution derives
// the run's content boundary (a launch) or replays the one the run froze (a
// resume) decides the bundle's ambient refusal and the ladder's screen
// (content_boundary.go).
func (p *Publisher) resolveAndSealCredentials(ctx context.Context, runID, orgID, tenantID, ownerID, botID, runnerPool string, wf *ir.Workflow, keyOverrides, secretOverrides map[string]string, view model.RouteView, launchVars map[string]string, trust store.RunTrust, pinnedProviders []string, routePolicy *store.RunLLMRoutePolicy, poolAttachment *store.RunPoolAttachment, boundary boundarySource) (credResolution, error) {
	// The launch-frozen pinned set (store.Run.PinnedProviders), passed in
	// rather than derived here: the resume path must replay the launch's
	// answer, not re-derive it from a source that may have moved. Only the
	// SHARED tiers read it — a tenant's own keys are never gated on a wire
	// family, so nothing about this reaches them.
	// ADR-129 §5, the gate half: the run's FROZEN allowlist (the launch's
	// resolved policy here, the run doc's replay on a resume) is checked on
	// the walk every derivation below reads. A primary route with no
	// allowed route left refuses the launch naming node, provider and the
	// level that set the list; a rescue outside the list is pruned from the
	// set every fill and refusal reads; a route the list cannot check
	// refuses. Before the sealing-config early return: tenancy outranks
	// whether this deployment seals at all.
	allowed := model.AllowedProviderSet(policyProviders(routePolicy))
	if allowed != nil {
		view.AllowedProviders = policyProviders(routePolicy)
		if view.Workflow != nil {
			walk := model.EffectiveProviders(view, walkProviderSet)
			if err := model.AllowlistRefusal(walk, routePolicy.Sources[llmroute.FieldProviders]); err != nil {
				return credResolution{}, err
			}
			// A pruned rescue is not a refusal: the launch proceeds without
			// its second server, and the tenant's own statement took it away
			// — the launch says so, naming every provider and its sites, so
			// the prune has an artifact the operator can read (ADR-129 §5).
			for _, prov := range sortedForbiddenProviders(walk.Forbidden) {
				p.logger.Info("cloudpublisher: provider %q outside this run's providers allowlist (%s) — route(s) at %s pruned; no credential is sealed for it and no unfunded refusal names it",
					prov, model.ProviderAllowlistNames(allowed), strings.Join(walk.Forbidden[prov], ", "))
			}
		}
	}
	pinnedSet := pinnedProviderSet(pinnedProviders)
	if p.runSecrets == nil || p.sealer == nil {
		return credResolution{}, nil
	}
	// Defence in depth: every caller (SubmitLaunch, SubmitResume)
	// already derives tenantID from either auth.FromContext or the
	// prior run document, but a future caller that forgets to thread
	// the identity must not silently produce a bundle keyed under
	// the empty tenant — that would let any team's runner unseal it.
	if tenantID == "" {
		if runID != "" && p.logger != nil {
			p.logger.Warn("cloudpublisher: refusing to seal credentials for run %s without a tenant_id", runID)
		}
		return credResolution{}, nil
	}
	// The team's credential-fallback policy, read fresh at every resolution
	// (launch and resume alike): "none" walks only the team's own tiers and
	// arms the strict per-provider refusal below. A second fresh GetTeam
	// after the caller's pool read: the policy rides the same boundary
	// discipline, and the indexed _id read costs less than threading
	// another parameter through every walk caller.
	llmFallback, teamOrgID, err := p.llmFallbackForTeam(ctx, tenantID)
	if err != nil {
		return credResolution{}, err
	}
	sovereign := llmFallback == identity.LLMFallbackNone
	// The BYOK audience — and ONLY it — compares canonical spellings.
	//
	// A previous revision folded `botID` itself. That was a defect: the same
	// variable feeds two other stores that match it EXACTLY and have no
	// folding write edge. `ResolveGenericWithBindings` reads bot secret
	// bindings, stored raw from the route's path value, and `acquireFromPool`
	// reads pledge rows written before canonicalBotIDs existed. A stored bot
	// may legitimately be named `my_bot` (botsource.ValidSlug admits `_`), so
	// folding the shared variable made a REQUIRED secret resolve to nothing
	// and blocked the launch — and, for an `optional: true` secret, let the
	// bot run unauthenticated instead.
	//
	// A fold belongs to the reader whose write edge folds too. Everyone else
	// keeps the raw value.
	audienceBotID := botregistry.NormalizeName(botID)
	bundle := secrets.RunBundle{
		APIKeys:            map[secrets.Provider]string{},
		GenericSecrets:     map[string]string{},
		GenericSecretHosts: map[string][]string{},
		GenericSecretRefs:  map[string]string{},
		OAuthCredentials:   map[string][]byte{},
		PlatformSourced:    map[string]bool{},
		PoolSourced:        map[string]bool{},
	}
	// ADR-162 decision 7: every untrusted run carries the ambient stamp.
	// The stamp is the producer `ambientStampRefusal` has honoured all
	// along — under it the run's LLM routes are funded by this bundle's
	// credentials only, every fallback to the pod environment answers a
	// typed refusal, and #1768's ambient channel stops counting. Set on the
	// bundle as it is BUILT, before any return below, so whichever way the
	// walk leaves, a bundle it seals carries it. It does not travel alone:
	// the walk seals NO bundle for a run no tier funds (the noLLMCred
	// return below), so the runner derives the same refusal from the
	// message's trust (store.RunTrust.AmbientLLMRefused — this predicate)
	// whether or not a bundle arrives (#3126). A trusted run keeps whatever
	// the credential tiers decided (ADR-131 §7 stamps a run held to its
	// team's gateway regardless of trust, where its content boundary is
	// decided below; this adds the untrusted case, it never clears one).
	if trust.AmbientLLMRefused() {
		bundle.AmbientLLMRefused = true
	}

	// #2038 under ADR-131 §5: a run whose every LLM route is an
	// openai_compatible route NO tier this walk consults holds a gateway key
	// for is funded by the RUNNER's environment — the walk acquires nothing
	// for it: no BYOK, org or platform key, no forfait, no pool lease, no
	// restore. Generic `secrets:` still resolve (their tier below is not
	// skipped). When a tier does hold one serving this launch — or the
	// sovereign posture owes the routes one — the gateway routes are
	// attributed to the key on the view every derivation below reads
	// (gatewayRouting, the preview's own answer too), and the walk seals it.
	// An env-dependent route counts as UNRESOLVED, never env-funded nor
	// key-funded: ${ROUTE} may resolve to the gateway on the publisher and to
	// Anthropic on the runner. The same is true, one level up, of a var the
	// publisher's OWN environment decided (RouteView.LateVars): the walk
	// reads the run's vars through the view, and a late name leaves the route
	// undecided. The same answer says whether the gateway slot may seal at
	// all (gatewayRoutes.sealable, joined to the seal gate below). The probe
	// reads the run's frozen lists — built first, below — and opens a held
	// key as the walk does, so a key that cannot seal attributes nothing.
	// The shared tiers' ordering, read ONCE: the org fill, the platform fill
	// and the restore of this launch apply the same answer. The facade
	// policy's `auto` asks each tier whether it holds an Anthropic-native
	// credential, lazily — a tier the question never reaches costs no read.
	policy := p.sharedTierPolicyFor(ctx)
	// The adaptive-routing whitelist (ADR-121 §1, slice 3): the launch's
	// RESOLVED policy — the spec's snapshot on a launch, the run doc's
	// frozen one on a resume — names the (harness, credential) pairs a run
	// may occupy; a slot no listed pair names is invisible to every tier.
	// nil (an unwired launch) admits everything: today's behavior.
	//
	// ADR-131 §5's second half rides the same gate: the frozen list is
	// replayed as stored AND says once what it held out. The record is
	// opened here and emitted at the walk's end (never per site). It carries
	// the allowlist because its line prescribes a remedy: a slot the OTHER
	// frozen list holds out too is not lifted by widening this one.
	pairRefusals := newPairOrderRefusals(routePolicy, allowed)
	if routePolicy != nil {
		policy = policy.withSlotWhitelist(routePolicy.PairOrder, pairRefusals)
	}
	// ADR-129 §5: the allowlist bounds what any tier may seal — the pruned
	// provider is funded by no channel (the nil-allowed gate admits
	// everything, as before).
	if allowed != nil {
		policy = policy.withProviderAllowlist(allowed)
	}
	gateway := p.gatewayRouting(ctx, view, tenantID, orgID, ownerID, audienceBotID, sovereign, runnerPool != "",
		gatewayProbe{lists: policy, allowed: allowed, attachment: poolAttachment, botID: botID, boundary: boundary, opens: func(k secrets.ApiKey) error {
			_, err := secrets.OpenApiKey(p.sealer, k)
			return err
		}})
	view, envFunded := gateway.view, gateway.envFunded
	if gateway.replayHeldOut != "" && p.logger != nil {
		p.logger.Warn("cloudpublisher: run %s — %s; its openai_compatible routes ride the runner's environment gateway, as at its launch", runID, gateway.replayHeldOut)
	}

	// Refused-but-only keys, per provider AND per tier, remembered across
	// the tiers for the restore step — the api-key twin of skippedForfaits
	// below. Every candidate, not one per provider: see skipped_creds.go.
	skippedAPIKeys := skippedAPIKeys{}
	// When the earliest credential passed over by any tier reopens — the
	// instant the run's usage-window retry may arm on (see credResolution).
	skips := &skipTracker{}
	// Audit identity of the API key that filled each provider slot, for
	// the run-document stamp (the OAuth side rides bundle.OAuthFingerprints).
	// ONE identity per provider, in either channel: the fills skip a
	// provider the other channel holds, so the stamp and the bundle's own
	// fingerprint map agree by construction. A future policy that seals a
	// provider in BOTH channels needs per-channel stamps before it can meter
	// honestly — a change of its own, outside #2005 PR-C' (arbitration 7).
	apiKeyFPs := map[secrets.Provider]string{}
	// The key row that filled each slot, beside its stamp: the content
	// boundary names the gateway slot's (ADR-131 §4).
	apiKeyIDs := newSealedKeyIDs()
	// The capped keys every tier seals, by fingerprint, for the admission
	// step after the walk (cred_slots.go); narrowed to the stamp at the end.
	wants := credSlotWants{}

	skippedForfaits := skippedForfaits{}
	// Every tier's walk reports here what its audience kept out, so the one
	// thing a refusal does not leave behind — a trace — exists by the end.
	withheld := newAudienceWithholdings(audienceBotID, secrets.LaunchRepoFromContext(ctx))
	// ADR-131 §5: the gateway slot seals only for a run that may ride a
	// gateway route — every tier that could fill it asks this gate.
	policy = policy.withGatewaySlot(gateway.sealable)
	// The probes stay unread for an env-funded run: no tier is consulted.
	var tenantNative, orgNative, platformNative *tierNative
	if envFunded {
		// An env-funded run consults no tier, and the facade question is
		// theirs: the probes stay unread.
	} else {
		tenantOwners := []string{ownerID}
		if tenantID != "" {
			tenantOwners = append(tenantOwners, secrets.OrgOwnerKey(tenantID))
		}
		tenantNative = p.newTierNative(ctx, "tenant", tenantID, audienceBotID, tenantOwners...)
		// D13: a pool team's launch consults no shared tier — their
		// natives stay unread exactly like the fill below skips them.
		if runnerPool == "" {
			platformNative = p.newTierNative(ctx, "platform", secrets.PlatformTenantID, audienceBotID, secrets.PlatformOwnerKey)
			if orgID != "" {
				orgNative = p.newTierNative(ctx, "org", secrets.OrgTierTenantID(orgID), audienceBotID, secrets.OrgTierOwnerKey(orgID))
			}
		}
	}
	// `auto` is the RUN's question, not a tier's (#1998): a native credential
	// ANY tier holds — the team's own forfait or key, the org tier's, the
	// platform tier's — keeps every tier's facade key off the wire's default.
	// The composite is asked through the policy value the fill, the restore
	// and the platform stage all receive.
	policy.runNative = orNative(orNative(tenantNative, orgNative), platformNative)

	// Deferred, not called after the walk: a walk that returns an error exits
	// before any trailing statement, and a launch that fails while a key was
	// withheld is exactly when the reason matters most. Said once, whichever
	// way the function leaves — mid-walk it would cry wolf on every launch of
	// a team that scopes its keys at all.
	defer func() { withheld.warn(p, runID) }()
	// Deferred for the reason the withholdings are: a walk that returns an
	// error exits before any trailing statement, and a launch that failed
	// while the frozen list held a credential out is exactly when the fact
	// matters. Said once, whichever way the function leaves. The funding fact
	// is read AT that moment — the line's level follows whether the walk
	// ended up owing this run a credential, which only its end knows.
	defer func() { pairRefusals.warn(p, runID, llmCredentialOwed(bundle, wf, envFunded)) }()
	res := credResolution{busy: busyProviders{}}
	err = walkCredentialTiers(func() bool { return holdsDefaultLLMCredential(bundle) },
		func() bool { return res.grant != nil || len(res.grants) > 0 },
		func() bool { return poolAttachment != nil && poolAttachment.PoolID != "" },
		func(tier credentialTier) error {
			if envFunded && tier != credentialTierGeneric {
				// Nothing on this tier funds an openai_compatible route.
				return nil
			}
			if blocksSharedTiers(runnerPool != "", sovereign) {
				switch tier {
				case credentialTierOrg, credentialTierPool, credentialTierPlatform:
					// D13 (a pool team) and llm_fallback=none (the sovereign
					// posture): the team's bundle never carries shared-tier
					// credentials — a pool pod would hold other tenants'
					// keys, and a sovereign team lends nothing from the
					// platform. The team's own tiers (BYOK, workflow secrets,
					// its OAuth forfaits) and the restore of its own prior
					// bundle walk as usual; a route nothing of the team's
					// funds refuses the launch with the remedy named.
					return nil
				}
			}
			switch tier {
			case credentialTierBYOK:
				// 1. BYOK API keys.
				if p.apiKeys != nil {
					// Per-webhook key overrides (provider name → api_key id) take
					// precedence over the org/user default inside secrets.Resolve.
					var overrides map[secrets.Provider]string
					if len(keyOverrides) > 0 {
						overrides = make(map[secrets.Provider]string, len(keyOverrides))
						for prov, keyID := range keyOverrides {
							overrides[secrets.Provider(prov)] = keyID
						}
					}
					// Evidence-based skip: a key the provider freshly refused is
					// passed over so the priority walk yields the next key of that
					// provider — the BYOK tier becomes an ordered fallback chain.
					resolved, err := secrets.Resolve(ctx, p.apiKeys, tenantID, ownerID, audienceBotID, allKnownProviders, overrides, p.sealer,
						policy.heldSlotUsable(p.apiKeyUsable(ctx, usagecap.TenantScope(tenantID), runID, botID, skips)), withheld.note)
					if err != nil {
						return fmt.Errorf("cloudpublisher: resolve creds: %w", err)
					}
					now := time.Now().UTC()
					usedIDs := make([]string, 0, len(resolved))
					for prov, r := range resolved {
						if len(r.Plaintext) == 0 {
							continue
						}
						// The adaptive-routing whitelist, asked again at the
						// SEAL: the usability predicate above already refuses
						// an unlisted slot — with the credential in hand, which
						// is what reaches the §5 record and what leaves its
						// meter unread — but a PINNED candidate bypasses every
						// predicate inside secrets.Resolve, and what may seal
						// must not depend on an optimisation.
						if !policy.sealableHeldSlot(slotOfProvider(prov)) {
							continue
						}
						setAPIKey(&bundle, prov, string(r.Plaintext), r.BaseURL, r.Fingerprint, false)
						noteSealedAPIKey(apiKeyFPs, apiKeyIDs, wants, prov, sealedKey{id: r.KeyID, fingerprint: r.Fingerprint, max: r.MaxConcurrentRuns, name: r.Name})
						usedIDs = append(usedIDs, r.KeyID)
					}
					p.warnRefusedPins(ctx, runID, tenantID, botID, overrides, resolved, withheld, allowed, pairRefusals, policy.sealableSlot)
					// A provider whose EVERY key was refused resolves to nothing under
					// the predicate. Remember what an unfiltered walk would have chosen:
					// if the end of the resolution finds that wire still empty — no
					// second key, no forfait, no pool grant, no platform credential —
					// the refused key is restored, because a run that makes one refused
					// call parks on a durable usage-window retry, while a run published
					// with an empty wire fails on a no-credential auth error nothing
					// retries (or silently spends the runner pod's ambient env).
					if refused := providersWithoutKey(allKnownProviders, bundle.APIKeys, bundle.PinnedAPIKeys); len(refused) > 0 {
						fallback, ferr := secrets.Resolve(ctx, p.apiKeys, tenantID, ownerID, audienceBotID, refused, overrides, p.sealer, restorableKey(skips), withheld.note)
						if ferr != nil {
							p.logger.Warn("cloudpublisher: refused-key fallback resolve: %v", ferr)
						}
						for prov, r := range fallback {
							if len(r.Plaintext) == 0 {
								continue
							}
							skippedAPIKeys.remember(prov, skippedAPIKey{plaintext: string(r.Plaintext), baseURL: r.BaseURL, keyID: r.KeyID, fingerprint: r.Fingerprint, maxConcurrentRuns: r.MaxConcurrentRuns, name: r.Name})
						}
					}
					// Bumping last_used_at is best-effort observability, not on
					// the launch's critical path. Fire it detached with a short
					// timeout so a slow Mongo write doesn't block the NATS
					// publish.
					if len(usedIDs) > 0 {
						ids, t, tenant := usedIDs, now, tenantID
						p.goSafeDetached("apikey-markused", func() {
							// MarkUsed is tenant-filtered; carry the run's tenant onto the
							// detached ctx (matching the generic-secrets path below) or the
							// update silently matches nothing and last_used_at never moves.
							bg, cancel := context.WithTimeout(store.WithTenant(context.Background(), tenant), 5*time.Second)
							defer cancel()
							for _, id := range ids {
								_ = p.apiKeys.MarkUsed(bg, id, t)
							}
						})
					}
				}

			case credentialTierGeneric:
				// An untrusted workspace resolves NO workflow secret. This is
				// the tier that puts the tenant's forge_token into the run's
				// credential bundle, and the runner writes that token into
				// the clone's git credential store (pkg/runner/loop_gitws.go)
				// — i.e. into a working tree whose content the PR author
				// wrote. The refusal is loud rather than a silent skip: a bot
				// whose manifest declares a secret it cannot be given here is
				// a misconfigured lane, not a run to start anyway.
				//
				// The predicate is Trusted(), not "== fork": a trust value
				// this binary does not recognise must lose the secrets too.
				if !trust.Trusted() {
					if wf != nil {
						if missing := secrets.UnresolvedRequired(wf.RequiredSecretNames(), nil); len(missing) > 0 {
							return fmt.Errorf("cloudpublisher: run %s runs on an untrusted workspace (trust=%q), so no workflow secret is resolved — but its workflow REQUIRES %v: %w",
								runID, string(trust), missing, errUntrustedRequiresSecrets)
						}
					}
					if p.logger != nil && wf != nil && len(wf.Secrets) > 0 {
						p.logger.Info("cloudpublisher: run %s: trust=%q — %d declared workflow secret(s) withheld from the run bundle", runID, string(trust), len(wf.Secrets))
					}
					return nil
				}
				// 2. Workflow/user generic secrets. A declared secret with an empty
				// value means "resolve a stored secret of the same name" for this run.
				if p.genericSecrets != nil && wf != nil && len(wf.Secrets) > 0 {
					names := genericSecretNamesForWorkflow(wf)
					resolved, unreadable, err := secrets.ResolveGenericWithBindingsReport(ctx, p.genericSecrets, p.botBindings, tenantID, ownerID, botID, names, secretOverrides, p.sealer, p.logger)
					if err != nil {
						return fmt.Errorf("cloudpublisher: resolve workflow secrets: %w", err)
					}
					// Required-secret launch gate: a non-`optional` declared secret with no
					// inline value MUST resolve to a non-empty value. If it resolves to
					// nothing (store secret deleted, no binding, no override) fail the launch
					// loudly here — never let the runner skip the empty value and run the bot
					// with the credential unset. `optional: true` secrets are excluded and
					// keep the runner's skip behaviour.
					haveValue := make(map[string]bool, len(resolved))
					for name, r := range resolved {
						if len(r.Plaintext) > 0 {
							haveValue[name] = true
						}
					}
					if missing := secrets.UnresolvedRequired(wf.RequiredSecretNames(), haveValue); len(missing) > 0 {
						return requiredSecretsRefusal(missing, unreadable)
					}
					now := time.Now().UTC()
					usedIDs := make([]string, 0, len(resolved))
					for name, r := range resolved {
						if len(r.Plaintext) == 0 {
							// Resolved to a metadata-only record with no plaintext (e.g. a
							// nil-sealer resolution). Skip it — but trace the drop so an
							// operator debugging a missing credential isn't left grepping
							// for nothing. Required secrets are already gated loudly above.
							if p.logger != nil {
								p.logger.Debug("cloudpublisher: generic secret %q resolved with empty plaintext (scope=%s) — not injected", name, r.SourceScope)
							}
							continue
						}
						bundle.GenericSecrets[name] = string(r.Plaintext)
						// A binding-sourced resolution may carry an egress allowlist
						// that NARROWS where this credential can go. Thread it to the
						// runner, which intersects it with the workflow's declared
						// hosts in the secret guard. Empty = no binding restriction.
						if len(r.AllowedHosts) > 0 {
							bundle.GenericSecretHosts[name] = r.AllowedHosts
						}
						if r.SecretID != "" {
							// ID only (never the value): lets the runner re-read the
							// worker-refreshed store record mid-run — the snapshot above
							// outlives short-TTL credentials (App tokens live 1h).
							bundle.GenericSecretRefs[name] = r.SecretID
						}
						usedIDs = append(usedIDs, r.SecretID)
					}
					if len(usedIDs) > 0 {
						ids, t, tenant := usedIDs, now, tenantID
						p.goSafeDetached("generic-secret-markused", func() {
							bg, cancel := context.WithTimeout(store.WithTenant(context.Background(), tenant), 5*time.Second)
							defer cancel()
							for _, id := range ids {
								_ = p.genericSecrets.MarkUsed(bg, id, t)
							}
						})
					}
					// When the run's forge token came from a github_app connection,
					// thread the App bot login so the runner can seed the App-bot git
					// committer (an installation token can't `GET /user`). Best-effort:
					// a lookup failure just leaves the neutral fallback identity.
					if login := p.appBotLoginForForgeToken(ctx, tenantID, resolved); login != "" {
						bundle.ForgeAppBotLogin = login
					}
				}

			case credentialTierOAuth:
				// 3. OAuth-forfait blobs. Resolution is user-primary with an org
				//    fallback: the run owner's personal forfait wins per kind, and
				//    for any kind the owner hasn't connected we fall back to the
				//    team/org credential (stored under OrgOwnerKey(tenantID)). The
				//    org fallback is what covers automated runs (webhook/dispatcher/
				//    cron) whose owner is a synthetic identity with no personal
				//    forfait. The runner falls back to env when neither an API key
				//    nor an OAuth bundle is present.
				if p.oauthForfait != nil {
					addOAuth := func(ownerKey, label string) {
						if ownerKey == "" {
							return
						}
						records, err := p.oauthForfait.ListByUser(ctx, ownerKey)
						if err != nil {
							p.logger.Warn("cloudpublisher: oauth list for %s: %v", ownerKey, err)
							return
						}
						for _, rec := range records {
							// User record wins; don't let the org fallback overwrite it.
							if _, exists := bundle.OAuthCredentials[string(rec.Kind)]; exists {
								continue
							}
							// The adaptive-routing whitelist: an unlisted slot is
							// never SEALED by this tier, and remembered by no skip
							// (the restore is gated by the same predicate). Asked
							// BEFORE the window read below, so an unlisted slot
							// arms no reopening in the skip tracker — the parity
							// the key legs reach through heldSlotUsable.
							if !policy.sealableHeldSlot(slotOfKind(string(rec.Kind))) {
								continue
							}
							payload, err := secrets.OpenOAuthPayload(p.sealer, rec.UserID, rec.Kind, rec.SealedPayload)
							if err != nil {
								p.logger.Warn("cloudpublisher: unseal oauth %s/%s: %v", rec.UserID, rec.Kind, err)
								continue
							}
							// A forfait whose provider window is CLOSED is not a
							// usable credential: handing it to the run means one LLM
							// call, a rate-limit refusal, and a park until the window
							// resets — up to a week on the weekly one — while another
							// tier (a second forfait, the pool) could have served it
							// immediately. Skipping it here is what makes the tiers a
							// FALLBACK CHAIN rather than a fixed first choice.
							meterScope := usagecap.ScopePlatform
							if ownerKey != secrets.PlatformOwnerKey && tenantID != "" {
								meterScope = usagecap.TenantScope(tenantID)
							}
							if until, why, floorHeld := p.forfaitWindowClosed(ctx, meterScope, ownerKey, botID, rec, payload); !until.IsZero() {
								p.logger.Info("cloudpublisher: oauth-forfait(%s) SKIPPED for run=%s kind=%s fp=%s — %s (reopens %s); falling through to the next credential tier",
									label, runID, rec.Kind, rec.Fingerprint, why, until.UTC().Format(time.RFC3339))
								skips.note(until)
								if floorHeld {
									// The RESERVE passed it over, not a closed window:
									// the restore at the end of the walk must not hand
									// back a credential another workload is holding. This
									// forfait — a sibling of the same kind whose window is
									// genuinely spent must stay restorable.
									skips.noteFloorHeld(rec.Fingerprint)
								}
								// Remembered: if the end of the resolution finds the
								// wire still empty, this forfait is restored — a
								// parked run with a durable retry beats a stuck one.
								// EVERY one of them: a member's own subscription and
								// the team's are two candidates of one kind, and the
								// restore owes the dead one even when the reserve
								// holds the other (skipped_creds.go).
								skippedForfaits.remember(string(rec.Kind), skippedForfait{payload: payload, fp: rec.Fingerprint, id: rec.ID, connectedAt: rec.CreatedAt})
								continue
							}
							setOAuthCredential(&bundle, string(rec.Kind), payload, rec.Fingerprint, rec.ID, rec.CreatedAt)
							p.logger.Info("cloudpublisher: oauth-forfait(%s) used run=%s owner=%s kind=%s fp=%s", label, runID, ownerKey, rec.Kind, rec.Fingerprint)
						}
					}
					addOAuth(ownerID, "user")
					// Labelled "team", not "org": OrgOwnerKey's argument is a TENANT
					// id, so this record is the team's shared forfait. The genuine
					// org tier is step 4 below.
					addOAuth(secrets.OrgOwnerKey(tenantID), "team")
				}

			case credentialTierOrg:
				// 4. ORG tier — the parent org's own shared credentials, lent to the
				//    teams its CredentialAudience admits. It sits here, below
				//    everything the team resolved and above the pool, because that is
				//    what "shared inside the org" means: a team that brought its own
				//    key spends it, a team the org lends to spends the org's, and
				//    neither takes a stranger's donation while either is available.
				//    Fills per WIRE FAMILY like the platform tier, so an org key can
				//    never shadow a credential the team already holds in another shape.
				p.fillFromOrg(ctx, runID, orgID, tenantID, botID, audienceBotID, withheld, &bundle, apiKeyFPs, apiKeyIDs, wants, skips, skippedAPIKeys, skippedForfaits, pinnedSet, policy, orgNative)

			case credentialTierPool:
				// 5a. ATTACHED pool (ADR-164): the resolved attachment names one
				//     pool and the tier fills every slot the pool can serve that
				//     tiers 1–4 left empty — one grant per slot, forfaits before
				//     metered keys, the gateway slot only through the attachment
				//     (ADR-131 §5 amended). Law 1 lives inside: the pool never
				//     touches a slot an explicit tier sealed.
				if poolAttachment != nil && poolAttachment.PoolID != "" {
					p.acquireFromAttachedPools(ctx, runID, orgID, tenantID, ownerID, botID, view, poolAttachment, &bundle, apiKeyFPs, apiKeyIDs, wants, skips, skippedAPIKeys, skippedForfaits, policy, &res)
					return nil
				}
				// 5. Mutualised pool — the LAST resort, and only for a run that has no
				//    credential of its own at all. Spending a contributor's lent
				//    subscription while the tenant holds a usable key of its own would
				//    be taking a donation nobody needed; "the tenant is out of
				//    credentials" is the condition the pool exists for. An org-funded
				//    run therefore never reaches it — by construction, since the fill
				//    above left the bundle non-empty.
				//
				//    A resolved-disabled attachment (non-nil, empty PoolID) skips the
				//    legacy walk too: the scope opted OUT of pools entirely —
				//    "attached or legacy audience pools" is what the frozen
				//    snapshot's doc promises, and law 2 is the opt-out's own text.
				//
				//    "No credential of its own" is holdsDefaultLLMCredential's
				//    reading: a gateway key funds the gateway routes alone, so it
				//    leaves a vendor route the pool may still serve.
				if poolAttachment == nil && !holdsDefaultLLMCredential(bundle) {
					grant, released := p.acquireFromPool(ctx, runID, orgID, tenantID, ownerID, botID, view, bundle.PinnedAPIKeys, res.busy)
					if released != nil {
						// Released for its lent key's audience: the acquisition
						// superseded a previous lease all the same, so the
						// rollback must reopen it.
						res.releasedGrants = append(res.releasedGrants, released)
					}
					if grant != nil {
						// The lent credential goes in the slot its KIND belongs to, so
						// the runner cannot tell a donation from the tenant's own.
						// A grant the walk does not SEAL — its slot refused by the
						// adaptive-routing whitelist, or a gateway key the pool
						// never lends — is released here and never retained: a
						// lease held on an unsealed grant would skip the platform
						// tier (poolGranted), clamp the budget to the donor's
						// allowance and charge the donor for a key the run never
						// carried. Only a sealed grant is the run's.
						sealed := false
						switch grant.Source {
						case credpool.SourceOAuth:
							if policy.sealableSlot(slotOfKind(grant.Ref)) {
								// The donor's own credential identity, so the borrower's
								// meter follows the lent subscription rather than the slot
								// it landed in: a donor who reconnects a fresh one is not
								// parked by the readings of the account it replaced. The
								// donor's record rides along: the borrower's runner
								// follows it instead of exchanging the donor's token.
								setOAuthCredential(&bundle, grant.Ref, grant.Payload, grant.Fingerprint, grant.RecordID, grant.RecordConnectedAt)
								bundle.PoolSourced[grant.Ref] = true
								sealed = true
							}
						case credpool.SourceAPIKey:
							prov := secrets.Provider(grant.Ref)
							// A gateway key is bound to its tenant's endpoint and
							// the pool never lends one (ADR-131 §5): a grant that
							// names the provider — a pledge written before the
							// refusal, or a pool vocabulary that drifted — is
							// refused by name, never sealed.
							if prov == secrets.ProviderOpenAICompatible {
								p.logger.Warn("cloudpublisher: run %s — pool grant for an openai_compatible key REFUSED: a gateway key authenticates against its own tenant's endpoint and is never lent; the lease is released", runID)
							} else if policy.sealableSlot(slotOfProvider(prov)) {
								// The lent key's own audit identity — the donor record's
								// stamp, falling back to the identity the runner derives
								// for a record stored before stamping (APIKeyFingerprint,
								// the one helper) — so the GRANTED line, the run-document
								// stamp and the metering-time last_used_at bump all name
								// the donor's key, not an unstamped slot.
								fp := grant.Fingerprint
								if fp == "" {
									fp = secrets.APIKeyFingerprint(prov, string(grant.Payload), "")
								}
								setAPIKey(&bundle, prov, string(grant.Payload), "", fp, false)
								noteSealedAPIKey(apiKeyFPs, apiKeyIDs, wants, prov, sealedKey{id: grant.KeyID, fingerprint: fp, max: grant.KeyMaxConcurrentRuns, name: grant.KeyName})
								// The lent key's row lives in the DONOR's tenant: the
								// runner's metering bump must reach it without the run's
								// tenant filter.
								bundle.PoolSourced[string(prov)] = true
								sealed = true
							}
						}
						if sealed {
							res.grant = grant
						} else {
							p.logger.Info("cloudpublisher: run %s — pool grant %s not sealed (slot refused by the routing whitelist, or a key the pool never lends): lease released, the walk continues", runID, grant.String())
							p.credPool.ReleaseGrant(ctx, grant)
							// The acquisition superseded a previous lease all
							// the same: the rollback must reopen it.
							res.releasedGrants = append(res.releasedGrants, grant)
						}
					}
				}

			case credentialTierPlatform:
				// 6. Platform tier — the deployment's own DB-backed credentials, the
				//    last stop before the runner's env fallback (which stays: an empty
				//    platform store keeps today's behaviour byte-identical). Fills only
				//    the slots tiers 1–4 left empty, per WIRE FAMILY, so a platform key
				//    can never shadow a credential the run already holds in another
				//    shape (delegate precedence ranks an API key above an OAuth dir on
				//    the same wire). Skipped entirely when the pool granted: a granted
				//    run runs on its donor — filling alongside would outrank the lent
				//    credential while still consuming the donor's quota and slot.
				if res.grant == nil {
					p.fillFromPlatform(ctx, runID, orgID, tenantID, botID, audienceBotID, withheld, &bundle, skippedAPIKeys, apiKeyFPs, apiKeyIDs, wants, skips, skippedForfaits, pinnedSet, policy, platformNative)
				}

			case credentialTierRestore:
				// A skipped credential is only an improvement when some other tier
				// could actually serve its wire. If nothing did — no second key, no
				// second forfait, no pool grant, no platform credential — restore it:
				// the run then parks on the provider refusal with a DURABLE
				// usage-window retry, instead of failing on a no-credential auth
				// error nothing retries. One per wire family, TIER BY TIER in the
				// order the walk visits them — the tenant's own before the org's,
				// the org's before the platform's — so the credential restored is
				// the one a healthy launch would have used: within the tenant, its
				// keys before its forfaits (the walk resolves BYOK first); within a
				// shared tier, the order that tier fills in (sharedTierPolicy.inOrder).
				// One exception: a tenant key whose provider's routes a shared tier
				// already funded comes back last, and only into a family no tier
				// refilled — those routes are served, the refused key is not.
				// Keys among themselves in allKnownProviders order, so the winner is
				// deterministic. A shared tier's key comes back in the channel its
				// fill would have sealed it in (sealDecision): the default of a free
				// family, or — beside the credential holding the family — only for
				// the routes that name its provider. Those park on the key's own
				// refusal, with its durable retry, instead of running without a
				// credential of that provider: a claude_code facade hint is refused
				// by name, a pi route or an `anthropic` hint beside no forfait falls
				// to the pod's env, and claw's `anthropic/…` provider spends the
				// family's holder — the z.ai key in a sandbox, or a Claude forfait it
				// bills as extra usage. (claude_code spends a run's forfait before
				// such a key.)
				//
				// A credential the RESERVE held back is the one exception, and it has to
				// be, or the feature is inert exactly where it was built for: with ONE
				// shared subscription every metered credential is held back identically,
				// nothing else fills the wire, and the restore would hand the unreserved
				// bot the very credential the reservation kept for the reviewer. The two
				// refusals are not the same fact — a provider refusal means the
				// credential is DEAD, where parking with a retry beats dying; a
				// reservation means it is alive and spoken for, where drawing on it is
				// the starvation the reserve exists to prevent. (The mutualised pool
				// above may still serve such a run: a donation is precisely what "this
				// deployment's own capacity is spoken for" calls for, and the donor's own
				// audience and ceilings still decide.)
				if len(skippedForfaits) > 0 || len(skippedAPIKeys) > 0 {
					taken := map[string]bool{}
					for prov := range bundle.APIKeys {
						taken[secrets.WireFamily(string(prov))] = true
					}
					for kind := range bundle.OAuthCredentials {
						taken[secrets.WireFamily(kind)] = true
					}
					natives := map[restoreTier]*tierNative{restoreTierOrg: orgNative, restoreTierPlatform: platformNative}
					restoreKey := func(prov secrets.Provider, sk skippedAPIKey, outcome sealOutcome) {
						pinnedOnly := fillAPIKeySlotAs(&bundle, taken, prov, sk.plaintext, sk.baseURL, sk.fingerprint, outcome)
						noteSealedAPIKey(apiKeyFPs, apiKeyIDs, wants, prov, sealedKey{id: sk.keyID, fingerprint: sk.fingerprint, max: sk.maxConcurrentRuns, name: sk.name})
						if sk.platform {
							bundle.PlatformSourced[string(prov)] = true
						}
						if sk.org {
							bundle.OrgSourced[string(prov)] = true
						}
						p.logger.Info("cloudpublisher: refused api-key RESTORED for run=%s provider=%s%s — no other tier could serve; a parked run with a durable retry beats a stuck one", runID, prov, map[bool]string{true: " (pinned route only)", false: ""}[pinnedOnly])
					}
					// Tenant keys whose provider's routes a shared tier already
					// funded: restored as the default, such a key would displace
					// that healthy key — every route naming the provider reads the
					// default first (APIKeyForRoute) — and park routes that can
					// run. They wait for the shared tiers' own restore, which may
					// refill the family (a closed Claude forfait under `auto`).
					var deferredTenantKeys []deferredTenantKey
					// Per provider, the candidates of THIS tier are walked in
					// the order the fill preferred them, and the first one the
					// slot accepts comes back. A candidate-level refusal — the
					// reserve holds this credential — takes the NEXT candidate;
					// a SLOT-level one (the whitelist, a family another
					// credential holds, the refused_pinned_key knob, a pin to
					// defer to) ends the provider, because it answers the same
					// way for every candidate and trying the next would only
					// repeat it.
					restoreKeys := func(tier restoreTier) {
						for _, prov := range allKnownProviders {
							for _, sk := range skippedAPIKeys.candidatesAt(prov, tier) {
								if skips.heldByFloor(sk.fingerprint) {
									p.logger.Info("cloudpublisher: refused api-key NOT restored for run=%s provider=%s fp=%s bot=%s — the reserve holds it for another workload; the credential is usable, it is spoken for",
										runID, prov, sk.fingerprint, botID)
									continue
								}
								// The whitelist gates the restore like the fill: an
								// unlisted slot never comes back.
								if !policy.sealableHeldSlot(slotOfProvider(prov)) {
									break
								}
								outcome := sealDefault
								if tier == restoreTierTenant {
									if taken[secrets.WireFamily(string(prov))] {
										break
									}
									if bundle.PinnedAPIKeys[prov] != "" {
										deferredTenantKeys = append(deferredTenantKeys, deferredTenantKey{prov: prov, sk: sk})
										break
									}
								} else {
									// A slot an earlier tier funded is not
									// rewritten.
									if bundle.APIKeys[prov] != "" || bundle.PinnedAPIKeys[prov] != "" {
										break
									}
									familyTaken := taken[secrets.WireFamily(string(prov))]
									// The shared tier's own rule, facade policy
									// included: "nothing else serves the wire"
									// must not hand back as the default a key the
									// fill keeps off it.
									outcome = sealDecision(prov, familyTaken, pinnedSet[strings.ToLower(string(prov))],
										func() bool { return policy.facadeMayDefault(natives[tier]) })
									if outcome == sealNone {
										break
									}
									// refused_pinned_key (#1999, ADR-121): under
									// the default `forfait`, a refused key stays
									// out of a family another credential holds —
									// the routes naming its provider spend that
									// holder instead of parking on the key's own
									// refusal. Facades are out of the knob's scope
									// (no forfait alternative) and always come
									// back; `park` restores as before.
									if outcome == sealPinnedOnly && policy.restoreRefusedKey(prov, familyTaken) {
										p.logger.Info("cloudpublisher: refused api-key for run=%s provider=%s stays OUT (refused_pinned_key=forfait): %s serves the routes naming it — set refused_pinned_key=park to restore it", runID, prov, familyHolderName(&bundle, prov))
										break
									}
								}
								restoreKey(prov, sk, outcome)
								// One credential per slot: the rest of this
								// provider's candidates were the fallbacks for
								// exactly this restore.
								break
							}
						}
					}
					restoreForfaits := func(tier restoreTier) {
						for _, kind := range skippedForfaits.kinds() {
							for _, sf := range skippedForfaits.candidatesAt(kind, tier) {
								if taken[secrets.WireFamily(kind)] {
									break
								}
								if skips.heldByFloor(sf.fp) {
									p.logger.Info("cloudpublisher: window-closed forfait NOT restored for run=%s kind=%s fp=%s bot=%s — the reserve holds it for another workload; the credential is usable, it is spoken for",
										runID, kind, sf.fp, botID)
									continue
								}
								if !policy.sealableHeldSlot(slotOfKind(kind)) {
									break
								}
								setOAuthCredential(&bundle, kind, sf.payload, sf.fp, sf.id, sf.connectedAt)
								if sf.org {
									bundle.OrgSourced[kind] = true
								}
								if sf.platform {
									bundle.PlatformSourced[kind] = true
								}
								taken[secrets.WireFamily(kind)] = true
								p.logger.Info("cloudpublisher: window-closed forfait RESTORED for run=%s kind=%s fp=%s — no other tier could serve; a parked run with a durable retry beats a stuck one", runID, kind, sf.fp)
								break
							}
						}
					}
					restoreKeys(restoreTierTenant)
					restoreForfaits(restoreTierTenant)
					for _, tier := range []restoreTier{restoreTierOrg, restoreTierPlatform} {
						policy.inOrder(func() { restoreForfaits(tier) }, func() { restoreKeys(tier) })
					}
					// A deferred tenant key is the family's last park point: it
					// comes back only when no tier refilled the family and some
					// route may read the family's default, as that default, over
					// the shared route key — which leaves with its marks, so the
					// slot names one credential. The routes naming its provider
					// then park with the run: a wire left empty fails its
					// default-reading routes on a no-credential error nothing
					// retries, or spends the runner pod's ambient env. A run
					// whose every route names its provider has no such route, and
					// the key would only park routes the shared key serves.
					for _, deferred := range deferredTenantKeys {
						prov := deferred.prov
						if taken[secrets.WireFamily(string(prov))] {
							p.logger.Info("cloudpublisher: run=%s provider=%s — the tenant's own refused key stays out: a shared key serves the routes naming it, and another credential holds the wire", runID, prov)
							continue
						}
						if !mayReadWireDefault(view, prov) {
							p.logger.Info("cloudpublisher: run=%s provider=%s — the tenant's own refused key stays out: a shared key serves the routes naming it, and no route reads the wire's default", runID, prov)
							continue
						}
						clearAPIKey(&bundle, prov, true)
						delete(bundle.PlatformSourced, string(prov))
						delete(bundle.OrgSourced, string(prov))
						p.logger.Info("cloudpublisher: run=%s provider=%s — the tenant's own refused key comes back as the default, over the shared key sealed for its routes: nothing else holds the wire", runID, prov)
						// The candidate the tenant pass DEFERRED, carried here
						// with it: re-reading the provider's memory would pick
						// the first entry, which another tier may have added.
						restoreKey(prov, deferred.sk, sealDefault)
					}
				}

			}
			return nil
		})
	if err != nil {
		return credResolution{}, err
	}
	res.skippedReopensAt = skips.earliest

	// ADR-131 §6: a pin on a gateway key is exclusive (gateway_pin.go). Asked
	// HERE: after the tier walk — every tier that could fill the gateway slot
	// has had its turn, and an env-funded run's walk consulted none — and
	// before the content boundary is derived from what sealed, so a refused
	// pin stamps no boundary on a key the operator did not name. Returned
	// WITH res: a pool grant the walk acquired must reach the caller's
	// release.
	if refusal := p.gatewayPinRefusal(ctx, tenantID, ownerID, audienceBotID, keyOverrides, gateway.mayRide, bundle, apiKeyIDs, policy, allowed, boundary); refusal != nil {
		return res, refusal
	}

	// The run's content boundary (ADR-131 §4), decided HERE: after the tier
	// walk, the last step that may seal the gateway key (the door never
	// lends one, the pool and the door refuse it by name), and before the
	// door and the ladder, which both compose crossings the boundary
	// refuses. A launch derives it from the view the walk read — the gateway
	// routes it attributed — and the bundle it sealed; a resume replays the
	// frozen stamp. Written by applyTo at launch; the bundle's ambient
	// refusal and the two screens below read the same value.
	res.contentBoundary = boundary.resolve(func() *store.RunContentBoundary {
		held, baseURL := sealedGatewayKey(bundle)
		return derivedContentBoundary(teamGatewayBoundary(view, held), held, apiKeyIDs.of(secrets.ProviderOpenAICompatible), baseURL)
	})
	teamGateway := res.contentBoundary.TeamGateway()
	// ADR-131 §7, the ambient stamp's second fact: a run held to its team's
	// gateway carries it whatever its trust — the same decision as the stamp
	// on the run document (derived at launch, replayed at resume), so the two
	// carriages never disagree. Set here, as the boundary is decided and
	// before any return below, beside ADR-162's untrusted arm set as the
	// bundle was built; neither clears it, and a trusted own_keys run keeps
	// what the tiers decided.
	if teamGateway {
		bundle.AmbientLLMRefused = true
	}

	// The routing fallback door (ADR-121 § Delivery 2, slice 5): a run
	// that holds its own credential can still have a policy ladder whose
	// rungs name a kind the bundle lacks — those rungs would drop at
	// materialization, silently. When a donor consented (`fallback_use`),
	// ONE grant of the missing kind seals here, BEFORE HeldPairs reads
	// the bundle below, so the granted pair becomes HELD and its rungs
	// materialize like any other. The whole-bundle tier above is
	// untouched: this runs only after it declined (res.grant == nil), and
	// never on an env-funded run or an empty bundle (the pool tier's own
	// condition — a run with nothing acquires through it, not the door).
	doorGrantSealed, doorReleased := p.acquireDoorGrant(ctx, runID, orgID, tenantID, ownerID, botID, view, routePolicy, launchVars, &bundle, res.grant, envFunded, blocksSharedTiers(runnerPool != "", sovereign), trust, apiKeyFPs, apiKeyIDs, wants, policy.sealableSlot, teamGateway)
	if doorReleased != nil {
		res.releasedGrants = append(res.releasedGrants, doorReleased)
	}
	res.doorGrant = doorGrantSealed

	// The adaptive-routing ladder (ADR-121 §1, slice 3), composed by the
	// producer the credential preview reads too (composePolicyLadder): the
	// held pairs in policy order, landed on the program the derivations below
	// judge. envFunded above already read the PRE-ladder program: what it
	// decided (acquire nothing) is what makes the selection idle.
	if stages := composePolicyLadder(wf, view, routePolicy, allowed, launchVars, doorServes(bundle, trust.AmbientLLMRefused()), teamGateway, func(refusal string) {
		if p.logger != nil {
			p.logger.Info("cloudpublisher: %s (run=%s)", refusal, runID)
		}
	}); len(stages) > 0 {
		for _, st := range stages {
			res.Ladder = append(res.Ladder, queue.RunFallbackEntry{
				Backend:      st.Harness,
				Provider:     st.Credential,
				On:           st.On,
				Policy:       true,
				CrossHarness: st.CrossHarness,
			})
		}
		res.ModelClasses = routePolicy.ModelClasses
	}

	// The attached pool's entry rungs (ADR-164): the sealed entries with an
	// explicit route binding land after the operator chain and the policy
	// ladder, On the attachment's frozen triggers — the run's fallback
	// chain literally ends at the paid gateway key. Same advisory screen,
	// same refusals channel.
	if poolAttachment != nil && poolAttachment.PoolID != "" {
		var entryRefused []string
		composeEntryRungs(wf, view, res.grants, poolAttachment.Strategy.Triggers, launchVars, func(refusal string) {
			entryRefused = append(entryRefused, refusal)
		})
		for _, refusal := range entryRefused {
			if p.logger != nil {
				p.logger.Info("cloudpublisher: %s (run=%s)", refusal, runID)
			}
		}
	}

	// Record which review families the resolved credentials back — every
	// tier included (BYOK, oauth-forfait, org, pool grant, platform). This is
	// what lets SubmitLaunch resolve the credential-derived topology vars
	// (review_mode / plan_review / llm_families) for a queued run, where
	// no host detection report applies. Empty when nothing resolved: the
	// runner's env fallback is unknowable here, and injecting "no family"
	// facts about credentials we cannot see would be asserting a falsehood.
	// bundle.APIKeys only, deliberately: a pinned key is spendable by the
	// routes that name it, but one of these vars SHAPES THE PROGRAM
	// (`llm_families`), and widening a run's family set because one node
	// pins a provider would report a host that is not this one. The review
	// mode is not one of them any more — it reads no credential (ADR-169).
	providers := make([]string, 0, len(bundle.APIKeys))
	for prov := range bundle.APIKeys {
		providers = append(providers, string(prov))
	}
	oauthKinds := make([]string, 0, len(bundle.OAuthCredentials))
	for kind := range bundle.OAuthCredentials {
		oauthKinds = append(oauthKinds, kind)
	}
	res.families = reviewtopology.InventoryFromCredentialNames(providers, oauthKinds)
	// Harvest the audit identity of every sealed credential the run can
	// actually SPEND, for the run-doc stamp: API keys from the slot records
	// above, OAuth from the bundle's own fingerprint map (each fill site
	// stamps it there). The bundle keeps every credential; the stamp — what
	// the per-key concurrency ceiling counts — keeps only those some
	// resolved route of the run targets. A rite whose every node pins the
	// OAuth-backed model held one of the facade key's two slots for its
	// whole life without ever spending it, and the next launch pinned to
	// the facade was refused the only credential its model could use.
	// Unpinned or unresolvable routes keep everything (fail open toward
	// protection: that run takes whatever the process holds).
	spend := spendableProviders(view)
	seen := map[string]bool{}
	for prov, fp := range apiKeyFPs {
		if fp != "" && !seen[fp] && spend.spendsKey(bundle, prov) {
			seen[fp] = true
			res.fingerprints = append(res.fingerprints, fp)
		}
	}
	for kind, fp := range bundle.OAuthFingerprints {
		if fp != "" && !seen[fp] && spend.allows(providerOfOAuthKind(kind)) {
			seen[fp] = true
			res.fingerprints = append(res.fingerprints, fp)
		}
	}
	sort.Strings(res.fingerprints)
	// The capped keys among them, in that order: what the admission step
	// reserves (cred_slots.go). Read off the stamp, so a key the stamp
	// narrows out holds no slot either.
	res.credSlots = wants.sealed(res.fingerprints)
	// The capacity subjects the sealed keys draw on (ADR-167 §2): the
	// gateway of every openai_compatible key the bundle seals, both
	// channels, read off the bundle every fill and the refused-key restore
	// above have finished with. A sealed gateway key is always spent
	// (spendsKey), so the subjects are narrowed exactly as the fingerprints
	// are. Observed only: no gateway slot is reserved (credSlots keeps the
	// keys alone).
	res.capacitySubjects = capacitySubjectsOf(bundle)

	// Which TIERS funded the run — the same spendable narrowing, but walked
	// over the slots the bundle actually SEALED rather than over the
	// fingerprint maps. That is the source logGrantedCredentials reads, so
	// the field and the line an operator greps answer identically.
	//
	// It cannot ride the harvest above, which is keyed on a fingerprint and
	// skips a credential that has none: setOAuthFingerprint refuses an empty
	// stamp outright, so an unstamped forfait never even enters the map. A
	// credential with no audit identity still PAID, and a run funded only by
	// one reported no tier at all — an empty answer where the log line says
	// `<unstamped>`, which is exactly the confident silence this field exists
	// to remove. Deduplicated: a tier is a fact about the run, not a
	// per-slot count.
	tiers := map[string]bool{}
	for _, prov := range fundedAPIKeySlots(bundle) {
		if spend.spendsKey(bundle, prov) {
			tiers[credentialTierForSlot(bundle, res.poolLease(), string(prov), credpool.SourceAPIKey, store.CredentialTierBYOK)] = true
		}
	}
	for kind := range bundle.OAuthCredentials {
		if spend.allows(providerOfOAuthKind(kind)) {
			tiers[credentialTierForSlot(bundle, res.poolLease(), kind, credpool.SourceOAuth, store.CredentialTierOAuthForfait)] = true
		}
	}
	for tier := range tiers {
		res.tiers = append(res.tiers, tier)
	}
	sort.Strings(res.tiers)

	// The moment "no LLM credential" becomes definitive: every tier
	// abstained, and the runner will either spend its pod's ambient env or
	// fail at the first LLM call. ONE Warn here, naming the tiers consulted
	// — the per-tier lines above say which said no and why. A workflow that
	// cannot call a model (tool-only, a nil workflow is unknown) spends
	// nothing and gets no Warn.
	//
	// Generic secrets do not fund an LLM call: a webhook-launched review
	// resolves a forge or tracker token into this same bundle, which is the
	// most common cloud shape, so gating the Warn on the whole bundle would
	// silence it exactly where it matters.
	noLLMCred := !holdsLLMCredential(bundle)
	// The same judgement ADR-131 §5's line reads for its level: the symptom
	// and its only explanation must not disagree about whether this run was
	// left unfunded.
	credentialOwed := llmCredentialOwed(bundle, wf, envFunded)
	if envFunded {
		switch {
		case p.logger == nil:
		case gateway.note != "":
			// A held key the run cannot use is said by name: the line that
			// claims no tier holds one would be false.
			p.logger.Warn("cloudpublisher: run %s is env-funded — every model route rides the runner's openai_compatible gateway: %s; no LLM credential acquired", runID, gateway.note)
		default:
			p.logger.Info("cloudpublisher: run %s is env-funded — every model route rides the runner's openai_compatible gateway and no credential tier this launch consults holds a gateway key serving it; no LLM credential acquired", runID)
		}
	} else if credentialOwed {
		tiersConsulted := "byok, oauth-forfait, org, pool, platform"
		if sovereign {
			tiersConsulted = "byok, oauth-forfait (llm_fallback=none — the shared tiers were not consulted)"
		}
		p.logger.Warn("cloudpublisher: no credential resolved for run=%s tenant=%s — tiers consulted: %s; the runner falls back to its env or fails at the first LLM call",
			runID, tenantID, tiersConsulted)
	}
	// The deployment may REFUSE what the Warn only reports. Per route, on
	// the walk the stamp above reads: refused only when every LLM route
	// pins a provider the vocabulary knows and none of the pinned providers
	// is funded by any tier. One funded provider is enough — the other
	// route's failure is the run's to report — and a route the walk cannot
	// attribute may still be funded by the pod's env, so it is never
	// refused. Returned WITH res: a pool grant acquired above must reach
	// the caller's release.
	// The ATTRIBUTED set, read once for every arm below and read AFTER the
	// policy ladder landed its rungs: a rung the walk cannot attribute used
	// to empty the set and disarm the refusals, where it now simply
	// contributes no name of its own. The credential preview reads it at the
	// same stage, through the same composer, or it judges a program this
	// launch does not.
	attributed := attributedRoutes(view)
	// A gateway route the probe attributed to a key no tier then sealed rides
	// the runner's environment gateway outside the boundary, as a held key
	// that cannot seal leaves it: named here, and read by the refusals below
	// as the environment's — never a provider the run left unfunded.
	gatewaySealed, _ := sealedGatewayKey(bundle)
	if unsealed := gateway.unsealedNote(gatewaySealed, teamGateway, res.grant != nil); unsealed != "" {
		gateway.note = unsealed
		attributed = attributed.gatewayToEnvironment()
	}
	// A held gateway key that cannot seal leaves a mixed run's gateway routes
	// to the runner's environment: said by name, as the env-funded line says
	// it for a run whose every route rides the gateway.
	if gateway.note != "" && !envFunded && !slices.Contains(attributed.providers, string(secrets.ProviderOpenAICompatible)) && p.logger != nil {
		p.logger.Warn("cloudpublisher: run %s — its openai_compatible routes ride the runner's environment gateway: %s", runID, gateway.note)
	}
	// The fine plan rides ONLY a pool-served run: it is the producer the
	// lease's fine booking slices by, and a lease-less run has no consumer
	// for it. Derived from the same post-ladder walk the refusal reads —
	// the rungs' providers are the door's, and those are the rows the
	// broker books on.
	if res.poolLease() != nil && view.Workflow != nil {
		res.plan = model.CredentialPlan(model.EffectiveProviders(view, walkProviderSet), bundle)
	}
	// EVERY arm through ONE producer (unfundedRefusalFor): the deployment
	// knob stays permissive — one funded provider lets the run start, the
	// other route's failure is the run's to report — the sovereign policy
	// and the team_gateway boundary (whose ambient refusal leaves the pod's
	// env funding nothing) refuse every unfunded provider a route names, and
	// the sovereign policy refuses a workflow the walk can attribute NOTHING
	// of when the team holds nothing at all. Env-funded runs acquire nothing and answer to no team policy;
	// an unattributable route stays unrefused, contributing no name. What
	// #2485 changed is the SET the first two read: the attributed providers,
	// which an unattributable route no longer empties. The credential preview
	// reads this same producer, so the view it shows an operator cannot
	// contradict the launch it describes — a refusal left outside it is a
	// refusal no view mirrors.
	posture := p.unfundedPostureFor(wf, sovereign, teamGateway, envFunded, trust, runnerPool)
	if refusal := unfundedRefusalFor(tenantID, attributed, bundleFunding(bundle, posture), !holdsDefaultLLMCredential(bundle), posture, gateway, res.busy); refusal != nil {
		return res, refusal
	}
	// What the boundary's strict arm leaves unrefused is said: a provider only
	// a rescue route, an undecided route or a supervisor names, which nothing
	// the run carries funds.
	if posture.TeamGateway && p.logger != nil {
		if tolerated, why := teamGatewayTolerated(attributed.providers, attributed.pins, attributed.primary, bundleFunding(bundle, posture)); tolerated != "" {
			p.logger.Warn("cloudpublisher: run %s is held to its team's gateway (team_gateway) and no credential it carries funds %s — %s", runID, tolerated, why)
		}
	}
	// A run held to its team's gateway seals its bundle even with nothing in
	// it: the ambient refusal travels there and nowhere else, and without it
	// the runner would serve the run's gateway routes from the pod's
	// environment — the operator's gateway, the crossing the boundary exists
	// to refuse. A launch never reaches this with nothing (team_gateway needs
	// the sealed key); a resume replaying the stamp may, when the team's key
	// is gone since.
	if noLLMCred && len(bundle.GenericSecrets) == 0 && !teamGateway {
		return res, nil
	}

	// #659 pt 1: log the granted credential set once per run, symmetric
	// with the per-tier SKIPPED lines above. This is what lets an
	// operator answer "which credential funded that run?" from the
	// server logs, instead of grepping /proc/<pid>/environ inside a pod
	// (measured, 2026-09-03). Only fingerprints (never plaintext) and
	// tier tags — bundle.PlatformSourced already tracks the platform
	// vs tenant/tier split.
	logGrantedCredentials(p.logger, runID, bundle, apiKeyFPs, res.poolLease())
	if res.doorGrant != nil {
		p.logger.Info("cloudpublisher: fallback door credential of run %s: %s (donor %s) — the policy ladder's kind the run lacked",
			runID, res.doorGrant.String(), res.doorGrant.DonorID)
	}
	p.keepFollowableRecordRefs(&bundle)

	// ADR-163: the run's effective price-feed table seals with the bundle
	// — the one channel a runner reads without a database. Folded HERE,
	// fresh at every launch and resume alike, so a feed refresh reaches
	// the next run without a deployment order. Not secret; sealed because
	// the bundle is sealed. A nil fold (no stores, no fresh feed) leaves
	// the field absent and the runner at the operator floor.
	//
	// The fold reads the org this resolution's fresh team read names, and
	// orgID only when that read names none (no identity seam, no team row,
	// an org-less team). orgID is the launch's or the resume's fresh stamp
	// (spendOrgIDForTeam), "" for an org-less team or no team row; a failed
	// identity read refused the launch before this point. Folded under an
	// org-less answer, the org level's declarations would leave the run's
	// table.
	//
	// A fold that could not read a level refuses, launch and resume alike,
	// as the identity and pool reads above do: a table sealed without the
	// level would carry none of its accepted efforts, and the gateway
	// refuses a level the run then sends unmapped. The error keeps its
	// type (retryable, PRICE_FEED_UNREAD) for the caller's answer.
	if p.priceFeedEffective != nil {
		foldOrgID := orgID
		if teamOrgID != "" {
			foldOrgID = teamOrgID
		}
		table, err := p.priceFeedEffective(ctx, foldOrgID, tenantID, model.RouteGatewayModelIDs(wf, view.Overrides))
		if err != nil {
			return res, fmt.Errorf("cloudpublisher: the price-feed fold of team %s: %w", tenantID, err)
		}
		bundle.GatewayPriceFeed = table
	}

	// ADR-123: the bundle seals under a fresh per-run DEK that travels in
	// the message — runner pods hold no platform key material. The ring
	// stays server-side, sealing at-rest records only.
	dek, err := secrets.NewRunBundleDEK()
	if err != nil {
		return res, fmt.Errorf("cloudpublisher: dek: %w", err)
	}
	dekSealer, err := secrets.NewAESGCMSealer(dek)
	if err != nil {
		return res, fmt.Errorf("cloudpublisher: dek sealer: %w", err)
	}
	sealed, keyID, err := secrets.SealRunBundle(dekSealer, tenantID, runnerPool, runID, bundle)
	if err != nil {
		return res, fmt.Errorf("cloudpublisher: seal bundle: %w", err)
	}
	ref := secrets.NewSecretsRef()
	now := time.Now().UTC()
	rec := secrets.RunSecretsRecord{
		ID:           ref,
		TenantID:     tenantID,
		RunID:        runID,
		KeyID:        keyID,
		SealedBundle: sealed,
		CreatedAt:    now,
		ExpiresAt:    now.Add(secrets.DefaultRunSecretsTTL),
	}
	if err := p.runSecrets.Put(ctx, rec); err != nil {
		return res, fmt.Errorf("cloudpublisher: persist run secrets: %w", err)
	}
	res.secretsRef = ref
	res.dek = dek
	return res, nil
}

// credResolution is what resolving a run's credentials produced: the sealed
// bundle's ref, plus the pool grant when a contributor's subscription was
// what made the run possible. The grant travels back to the caller because
// it carries the donor's remaining allowance, which must become the run's
// own cost ceiling.
type credResolution struct {
	// busy is the pool entries the walk met that exist for the launch but
	// could not serve it now, per provider (busy_entries.go): a refusal
	// whose every named provider only such an entry holds is a wait.
	busy busyProviders
	// Ladder is the adaptive-routing policy's computed fallback stages
	// (ADR-121 §1) — the pairs the sealed bundle serves, in policy order.
	// The caller composes them onto the RunMessage beside the operator's
	// chain; the run doc's own Fallback stays the operator's.
	Ladder []queue.RunFallbackEntry
	// ModelClasses is the resolved policy's model_classes overrides — the
	// crossings' class targets, riding the RunMessage message-level (one
	// map per run, not per rung).
	ModelClasses map[string]map[string]string
	secretsRef   string
	// dek is the per-run bundle key (ADR-123): it rides the RunMessage
	// beside the ref — the stream split is what carries it, not any
	// platform key material.
	dek   []byte
	grant *credpool.Grant
	// grants carries EVERY sealed pool grant of an ATTACHED run (ADR-164):
	// the per-slot acquisition seals one grant per slot the pool can serve,
	// so an attached run may carry its forfait AND its gateway key side by
	// side. grant stays the FIRST sealed grant (the whole-bundle semantics
	// — platform skip, budget clamp, poolLease — read it); the release
	// paths walk the slice so no sealed slot leaks its lease.
	grants []*credpool.Grant
	// doorGrant is the routing fallback door's grant (ADR-121 § Delivery
	// 2, slice 5) — a DONOR-CONSENTED credential sealed for the policy
	// ladder's needs on a run that holds its own credential. Kept apart
	// from grant: the tier semantics (platform skip, budget clamp) are
	// whole-bundle-only, while the LEASE semantics ("a pool lease serves
	// this attempt") read both via poolLease.
	doorGrant *credpool.Grant
	// releasedGrants are the grants the walk refused to seal (a slot the
	// routing whitelist refused, a gateway key the pool never lends) and
	// released in place. They are carried because their ACQUISITION
	// superseded a previous lease: a failed launch or resume that reopens
	// what its grant superseded must reopen these too — a released grant
	// superseded the previous donor's slot all the same.
	releasedGrants []*credpool.Grant
	// families is the set of review families the sealed credentials back
	// (reviewtopology), so the launch can resolve the credential-derived
	// topology vars for a queued run. Empty = nothing resolved (env
	// fallback), in which case no injection happens.
	families reviewtopology.FamilyInventory
	// fingerprints are the audit identities of every credential the
	// bundle sealed — API keys and OAuth records alike, never secrets.
	// The caller stamps them on the run document so the per-key
	// concurrency meter can count alive runs by credential.
	fingerprints []string
	// plan is the node-and-provider → credential-fingerprint map the
	// publisher stamps on the RunMessage (queue.RunMessage.CredPlan) —
	// model.CredentialPlan's join of the routing walk and the sealed
	// bundle, so the runner's fine spend table keys in the lease's space
	// (#2288). Nil unless a pool lease serves the run AND the walk is
	// narrow-safe: the plan is the fine booking's producer, and half of
	// one would book the donor's share as zero.
	plan map[string]string
	// tiers names which resolution tiers funded the credentials above
	// (store.CredentialTier*), sorted and deduplicated. Plural because one
	// run is: a team forfait can serve the implementer while the platform's
	// codex key serves the plan review, and naming one of them "the tier"
	// would be wrong about the other.
	tiers []string
	// skippedReopensAt is when the earliest credential the walk passed
	// over (refused window, reached cap) reopens; zero when none was.
	// Stamped on the run document next to the fingerprints, so a run that
	// parks on the credential it fell THROUGH to retries when the one it
	// was refused reopens, not when the fallback does.
	skippedReopensAt time.Time
	// capacitySubjects are the shared capacities the sealed credentials draw
	// on (store.Run.CapacitySubjects): the `gw:<host>` of every gateway key
	// the bundle seals, both channels (capacitySubjectsOf). Stamped beside
	// fingerprints as one unit, at launch and at every resume; observed
	// only — the admission reserves none of them.
	capacitySubjects []string
	// credSlots are the capped API keys the stamp names, in stamp order —
	// the slots the admission step must hold before the run is queued
	// (cred_slots.go). Narrowed like fingerprints: a key sealed for a route
	// the run never takes holds no slot.
	credSlots []credSlotWant
	// contentBoundary is the run's content boundary (ADR-131 §4,
	// content_boundary.go): derived by a launch's walk — team_gateway or an
	// explicit own_keys — or the frozen stamp a resume replays. Nil only when
	// the resolution never walked (no sealing configured, no tenant) or
	// replays a run stamped before the producer. A LAUNCH fact: applyTo
	// writes it, stamp() never carries it (see applyTo).
	contentBoundary *store.RunContentBoundary
}

// stamp is the run-document form of the resolution. CapacityStamped is set
// on every stamp, the empty resolution's included: the subjects are what
// capacitySubjectsOf read off the bundle sealed, so an empty list says the
// run seals no gateway key.
func (c credResolution) stamp() store.RunCredStamp {
	s := store.RunCredStamp{Fingerprints: c.fingerprints, CapacitySubjects: c.capacitySubjects, CapacityStamped: true, Tiers: c.tiers}
	if !c.skippedReopensAt.IsZero() {
		at := c.skippedReopensAt.UTC()
		s.SkippedReopensAt = &at
	}
	return s
}

// poolLease disambiguates "no pool lease serves this attempt" — the
// publication plumbing (PoolGrantless, SupersedeRun, the rollback's
// reopen, publishInstant) reads THIS, never the whole-bundle grant alone:
// a door-served run is leased exactly like a granted one, and mistaking
// it for grantless would silence its spend report (the donor's ledger
// never learns) and close the door lease itself as superseded at
// publication.
func (c credResolution) poolLease() *credpool.Grant {
	if c.grant != nil {
		return c.grant
	}
	return c.doorGrant
}

// poolAttemptID is the attempt identity of the resolution's pool leases —
// one per resolution, shared by every lease it opened — that the run
// message carries to the attempt's spend report. Empty without a lease.
func (c credResolution) poolAttemptID() string {
	if g := c.poolLease(); g != nil {
		return g.AttemptID
	}
	return ""
}

// applyTo writes the resolution onto an IN-MEMORY run document — the launch
// path's counterpart to RunStore.SetRunCredStamp, which the resume path
// takes. Both go through stamp(), and this path writes it with
// RunCredStamp.Apply — the filesystem twin's own writer — so a fact a resume
// RE-RESOLVES cannot reach one path and silently miss the other: that unit is
// the whole promise of RunCredStamp.
//
// One field is a launch fact and deliberately outside stamp(): the content
// boundary (ADR-131 §4). It is frozen when the launch derives it and the
// resume replays the document's bytes — SubmitResume passes the stored stamp
// back in (boundaryFrozen) and publishes prior.ContentBoundary — so no
// re-resolution may write it: putting it in stamp() would let a resume move a
// running run onto whichever answer its walk gives today.
func (c credResolution) applyTo(r *store.Run) {
	c.stamp().Apply(r)
	r.ContentBoundary = c.contentBoundary
}

// spendable answers "may a run with these routes spend a credential of
// this provider?" — the narrowing the run-doc stamp applies. A nil set
// means every provider: the run has a route the walk could not resolve
// (no pin, an explicit auto, a hint nobody knows, a model-answering node
// with no LLMFields), and such a route takes whatever the process holds.
type spendable struct {
	pinned map[string]bool
	// forfaitFirst are the providers whose every route runs on a consumer
	// that spends the provider's forfait before a key pinned for the route
	// (model.ProviderResolution.ForfaitFirst). Empty when the walk is not
	// NarrowSafe: an unread route may spend anything.
	forfaitFirst map[string]bool
}

// spendsKey is the one predicate the stamp and the funding tiers read for an
// API key the bundle seals for prov: the run may spend it, unless the key
// rides only for the routes that name prov and every one of those routes
// spends a sealed forfait of prov first — then no route ever reaches it, and
// counting it would hold a slot of its concurrency ceiling (and report a
// funding tier) for a run that never draws on it.
func (s spendable) spendsKey(bundle secrets.RunBundle, prov secrets.Provider) bool {
	// A sealed gateway key is spent by construction: the walk seals the pair
	// only for a run that may ride a gateway route (gatewayRoutes.sealable),
	// including a route deferring to a runner pool's environment that this
	// process cannot read — so it is counted whatever the routes narrow the
	// vendor keys to.
	if prov == secrets.ProviderOpenAICompatible {
		return true
	}
	slot := strings.ToLower(string(prov))
	if !s.allows(slot) {
		return false
	}
	if bundle.APIKeys[prov] != "" || !s.forfaitFirst[slot] {
		return true
	}
	for kind := range bundle.OAuthCredentials {
		if providerOfOAuthKind(kind) == slot {
			return false
		}
	}
	return true
}

func (s spendable) allows(provider string) bool {
	if s.pinned == nil || provider == "" {
		return true
	}
	return s.pinned[provider]
}

// spendableProviders reads the run's resolved routes through the same walk
// the pool's wants derivation uses (wantsFor), under the WALK's vocabulary:
// the two surfaces disagree on exactly one name, by design — a gateway route
// a sealed key funds is spent by the run (its key's fingerprint is stamped)
// and lent by no pool. Both read the same RouteView: the run's vars by
// provenance, so a templated route the launch's declared defaults decide
// narrows here exactly as it resolves at dispatch (ADR-129 §4). The gateway
// key is not narrowed here: spendsKey counts a sealed one by construction.
func spendableProviders(view model.RouteView) spendable {
	res := model.EffectiveProviders(view, walkProviderSet)
	if !res.NarrowSafe || len(res.Providers) == 0 {
		return spendable{}
	}
	pinned := make(map[string]bool, len(res.Providers))
	for _, p := range res.Providers {
		pinned[p] = true
	}
	forfaitFirst := make(map[string]bool, len(res.ForfaitFirst))
	for _, p := range res.ForfaitFirst {
		forfaitFirst[p] = true
	}
	return spendable{pinned: pinned, forfaitFirst: forfaitFirst}
}

// pinnedProviderSet is the launch-frozen pinned set in the form the fill
// tiers read it. Empty when the run pins nothing, which is what keeps a
// workflow with no pin on exactly the behaviour it had before the rule.
func pinnedProviderSet(pinned []string) map[string]bool {
	if len(pinned) == 0 {
		return nil
	}
	out := make(map[string]bool, len(pinned))
	for _, p := range pinned {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			out[p] = true
		}
	}
	return out
}

// derivePinnedProviders reads the run's routes through the SAME walk and
// vocabulary the run-doc fingerprint stamp uses (model.EffectiveProviders /
// walkProviderSet), so the two cannot disagree about what a run targets.
//
// It reads `Providers` and deliberately ignores NarrowSafe, which is where
// it differs from spendableProviders next door: that one NARROWS a request
// and must fail OPEN, treating an unresolvable route as "may spend
// anything". Funding is the opposite direction — failing open would make
// every slot fillable for every run and dissolve the one-key-per-family
// rule. `Providers` is a sound LOWER BOUND either way: a name in it is
// named by some resolved route; a route the walk cannot read contributes
// nothing, so the slot it needed stays unfillable and its node is refused
// by name, which is this feature's safe direction.
func derivePinnedProviders(view model.RouteView) []string {
	return model.EffectiveProviders(view, walkProviderSet).Providers
}

// fillAPIKeySlot puts a resolved key in the bundle and reports whether it
// landed as PINNED-ONLY — the one function both shared tiers fill through,
// because the choice of map is the whole safety property and a second copy
// of it is where the next tier would get it wrong.
//
// A slot whose wire family is still free fills it normally: that is the
// pre-existing rule, untouched. A slot only reachable because a route PINS
// it — its family already filled — goes to PinnedAPIKeys, where no
// default-precedence reader looks, and does NOT mark the family: it did
// not fill it, and a later tier must still be able to serve a DIFFERENT
// pinned slot on the same wire.
func fillAPIKeySlot(bundle *secrets.RunBundle, taken map[string]bool, prov secrets.Provider, plaintext, baseURL, fingerprint string) (pinnedOnly bool) {
	family := secrets.WireFamily(string(prov))
	if taken[family] {
		setAPIKey(bundle, prov, plaintext, baseURL, fingerprint, true)
		return true
	}
	setAPIKey(bundle, prov, plaintext, baseURL, fingerprint, false)
	taken[family] = true
	return false
}

// fundedAPIKeySlots returns every provider slot the bundle carries a key for,
// in EITHER channel — the default one and the pinned one — in
// allKnownProviders order so two readers never disagree about which came
// first.
//
// This is the question every "what funded this run?" reader asks: the tier
// stamp, the granted-credential audit line, the required-credential gate. A
// pinned key funds its provider as surely as a default one — it just serves
// only the routes that name it — so a reader that walks APIKeys alone reports
// a run as unfunded while its credential is sealed in the same bundle. The
// readers that must NOT see a pinned key ask a different question ("what may
// the DEFAULT precedence spend?"), and they read bundle.APIKeys directly.
func fundedAPIKeySlots(bundle secrets.RunBundle) []secrets.Provider {
	out := make([]secrets.Provider, 0, len(bundle.APIKeys)+len(bundle.PinnedAPIKeys))
	for _, prov := range allKnownProviders {
		if bundle.APIKeys[prov] != "" || bundle.PinnedAPIKeys[prov] != "" {
			out = append(out, prov)
		}
	}
	return out
}

// providerOfOAuthKind maps an OAuth slot to the provider its credential
// authenticates against; "" for a kind the stamp does not know (kept).
// Read through model.OAuthProvider so the fine plan's keys and the
// stamp's funding readings answer from one table (#2288).
func providerOfOAuthKind(kind string) string {
	return model.OAuthProvider(kind)
}

// skipTracker remembers the earliest reopening among the credentials one
// resolution passed over. Nil-safe, so a caller with no resolution to
// report into (a unit test of the predicate) passes nil.
type skipTracker struct {
	earliest time.Time
	// floorHeld names the credentials this walk passed over because a
	// RESERVATION holds their window back from this bot, rather than because
	// the credential is unusable. The restore step at the end of the walk
	// reads it: a dead credential is worth restoring (a parked run with a
	// durable retry beats one that dies on an empty wire), a reserved one is
	// not — handing it over is the starvation the reserve exists to prevent.
	//
	// Keyed by FINGERPRINT, because the restore decides about ONE credential
	// and a provider can offer several. Keyed by provider or forfait kind, a
	// walk that passed over a dead key AND a reserved one of the same
	// provider marked the whole provider held, and then refused to restore
	// the DEAD key — turning the park-and-retry that restore exists to buy
	// into a run that dies on an empty wire. The fingerprint is also what
	// makes the flag safe to set: only a metered credential can be
	// floor-held (meteredWindow), and a metered one always has one.
	floorHeld map[string]bool
}

// noteFloorHeld records that the credential with this fingerprint was passed
// over by the budget floor.
func (s *skipTracker) noteFloorHeld(fingerprint string) {
	if s == nil || fingerprint == "" {
		return
	}
	if s.floorHeld == nil {
		s.floorHeld = map[string]bool{}
	}
	s.floorHeld[fingerprint] = true
}

// heldByFloor reports whether the walk passed this credential over for the
// floor. An empty fingerprint is never held: nothing that can be floor-held
// reaches the walk without one.
func (s *skipTracker) heldByFloor(fingerprint string) bool {
	return s != nil && fingerprint != "" && s.floorHeld[fingerprint]
}

func (s *skipTracker) note(until time.Time) {
	if s == nil || until.IsZero() {
		return
	}
	if s.earliest.IsZero() || until.Before(s.earliest) {
		s.earliest = until
	}
}

// setOAuthFingerprint stamps the audit identity of the credential that
// filled an OAuth slot, whichever tier it came from. Every tier must do it:
// the runner's usage-cap meter keys on this, and a slot filled without one
// falls back to the historical slot-shaped meter — where a rotated
// credential inherits the exhausted readings of the account it replaced.
// An empty fingerprint (a record predating stamping) is left absent rather
// than written blank, so the historical key stays reachable.

func setOAuthFingerprint(bundle *secrets.RunBundle, kind, fp string) {
	if fp == "" {
		return
	}
	if bundle.OAuthFingerprints == nil {
		bundle.OAuthFingerprints = map[string]string{}
	}
	bundle.OAuthFingerprints[kind] = fp
}

func rotatedOAuthKindSet(kinds []secrets.OAuthKind) map[string]bool {
	set := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		set[string(k)] = true
	}
	return set
}

// keepFollowableRecordRefs drops, from the bundle about to be sealed, the
// record ref of every slot whose kind this server does not rotate: a run
// following a record no refresher rotates would never renew its token, and
// its self-refresh is the only one that record has.
func (p *Publisher) keepFollowableRecordRefs(bundle *secrets.RunBundle) {
	for kind := range bundle.OAuthRecordRefs {
		if !p.rotatedOAuthKinds[kind] {
			delete(bundle.OAuthRecordRefs, kind)
			delete(bundle.OAuthRecordConnectedAt, kind)
		}
	}
}

// setOAuthCredential fills one OAuth slot: the payload, the subscription's
// fingerprint, and the id and connect time of the store record it was read
// from. Every tier fills its slot through here, so no slot can carry a
// payload whose record the runner cannot follow — the ref is what lets a run
// pick up the refresh worker's rotations instead of exchanging the token
// itself. A slot filled without a record id keeps no stale ref: the runner
// then refreshes its own copy, and logs that it does.
func setOAuthCredential(bundle *secrets.RunBundle, kind string, payload []byte, fp, recordID string, connectedAt time.Time) {
	bundle.OAuthCredentials[kind] = payload
	setOAuthFingerprint(bundle, kind, fp)
	delete(bundle.OAuthRecordConnectedAt, kind)
	if recordID == "" {
		delete(bundle.OAuthRecordRefs, kind)
		return
	}
	if bundle.OAuthRecordRefs == nil {
		bundle.OAuthRecordRefs = map[string]string{}
	}
	bundle.OAuthRecordRefs[kind] = recordID
	if connectedAt.IsZero() {
		return
	}
	if bundle.OAuthRecordConnectedAt == nil {
		bundle.OAuthRecordConnectedAt = map[string]time.Time{}
	}
	bundle.OAuthRecordConnectedAt[kind] = connectedAt
}

// fillFromPlatform fills the API-key and OAuth slots still empty after the
// tenant tiers and the pool from the platform stores — the DB-backed form
// of the runner-pod env fallback, so rotating the deployment's credential
// is one CLI call instead of a redeploy. It fills per WIRE FAMILY
// (secrets.WireFamily), never adding a credential to a wire the run
// already holds in another shape — the delegates rank a ctx API key above
// a ctx OAuth dir, so a platform key filled next to a tenant's own forfait
// would silently serve every call. Filled slots are recorded on
// bundle.PlatformSourced so the runner's usage-cap scope check keeps
// metering them on the shared platform key rather than per tenant.
//
// Best-effort like the pool: a degraded store read or unseal failure logs
// and leaves the slot to the env fallback — it must never fail a launch
// that env can still serve.
//
// botID is the run's raw bot id, the key the budget floor matches;
// audienceBotID is its canonical spelling, read by the BYOK audience only.
func (p *Publisher) fillFromPlatform(ctx context.Context, runID, orgID, tenantID, botID, audienceBotID string, withheld *audienceWithholdings, bundle *secrets.RunBundle, skippedAPIKeys skippedAPIKeys, apiKeyFPs map[secrets.Provider]string, apiKeyIDs sealedKeyIDs, wants credSlotWants, skips *skipTracker, skippedForfaits skippedForfaits, pinned map[string]bool, policy sharedTierPolicy, native *tierNative) {
	if p.sealer == nil {
		return
	}
	if !p.platformAudienceAllows(ctx, runID, orgID, tenantID) {
		return
	}
	taken := map[string]bool{}
	for prov := range bundle.APIKeys {
		taken[secrets.WireFamily(string(prov))] = true
	}
	for kind := range bundle.OAuthCredentials {
		taken[secrets.WireFamily(kind)] = true
	}
	// One credential per wire family, EXCEPT a slot a route of the run
	// pins: that one is fundable on its own name (fillAPIKeySlot then
	// keeps it out of the default precedence). A run with no pin sees the
	// original rule, unchanged.
	fillable := func(slot string) bool { return !taken[secrets.WireFamily(slot)] || pinned[strings.ToLower(slot)] }

	// Forfaits BEFORE keys. One credential per wire family, and the first to
	// fill a family is what the run's UNPINNED nodes spend (default
	// precedence): a subscription the deployment already pays for must win it
	// over a key billed per token, which then funds only the routes that NAME
	// it (fillAPIKeySlot keeps a pinned slot out of the default precedence) —
	// the pool's poolWantOrder states the same doctrine. Keys first would
	// let a platform z.ai key take the anthropic wire of every run whose team
	// holds no credential of its own and serve their claude nodes GLM, the
	// platform's Claude forfait unsealed beside it. A forfait whose window is
	// closed is skipped below, and the wire it leaves free is exactly what
	// the keys then fill: that is the capacity fall-through, not a loss.
	fillForfaits := func() {
		// Platform OAuth-forfait blobs under the reserved owner key. Skipped —
		// like the api-key read below via its `missing` guard — when no OAuth
		// kind is still fillable, so a run already funded on both wires costs
		// zero extra store reads here.
		if p.oauthForfait != nil &&
			(fillable(string(secrets.OAuthKindClaudeCode)) || fillable(string(secrets.OAuthKindCodex))) {
			records, err := p.oauthForfait.ListByUser(ctx, secrets.PlatformOwnerKey)
			if err != nil {
				p.logger.Warn("cloudpublisher: platform oauth list: %v", err)
				return
			}
			for _, rec := range records {
				if !fillable(string(rec.Kind)) {
					continue
				}
				// The adaptive-routing whitelist.
				if !policy.sealableHeldSlot(slotOfKind(string(rec.Kind))) {
					continue
				}
				payload, err := secrets.OpenOAuthPayload(p.sealer, rec.UserID, rec.Kind, rec.SealedPayload)
				if err != nil {
					p.logger.Warn("cloudpublisher: unseal platform oauth %s: %v", rec.Kind, err)
					continue
				}
				// The last tier can still hold several ranked accounts. Try the
				// next rank before restoring a blocked credential for a durable
				// usage-window retry when the entire chain is exhausted.
				if until, why, floorHeld := p.forfaitWindowClosed(ctx, usagecap.ScopePlatform, rec.UserID, botID, rec, payload); !until.IsZero() {
					skips.note(until)
					if floorHeld {
						skips.noteFloorHeld(rec.Fingerprint)
					}
					skippedForfaits.remember(string(rec.Kind), skippedForfait{payload: payload, fp: rec.Fingerprint, id: rec.ID, connectedAt: rec.CreatedAt, platform: true})
					p.logger.Info("cloudpublisher: platform forfait SKIPPED run=%s kind=%s rank=%d fp=%s — %s", runID, rec.Kind, rec.Rank, rec.Fingerprint, why)
					continue
				}
				bundle.PlatformSourced[string(rec.Kind)] = true
				// The platform forfait is ONE meter for the whole deployment
				// (ScopePlatform), which makes rotating it exactly the lived
				// failure one tier up: without the identity, a super-admin who
				// swaps in a fresh subscription inherits the exhausted
				// readings of the one it replaced, fleet-wide.
				setOAuthCredential(bundle, string(rec.Kind), payload, rec.Fingerprint, rec.ID, rec.CreatedAt)
				taken[secrets.WireFamily(string(rec.Kind))] = true
				p.logger.Info("cloudpublisher: platform credential used run=%s slot=%s fp=%s", runID, rec.Kind, rec.Fingerprint)
			}
		}
	}
	fillKeys := func() {
		mayDefault := func() bool { return policy.facadeMayDefault(native) }
		// Platform API keys live under the sentinel tenant; the ctx tenant must
		// match or the store's isolation filter (correctly) returns nothing.
		if p.apiKeys != nil {
			missing := make([]secrets.Provider, 0, len(allKnownProviders))
			for _, prov := range allKnownProviders {
				// A slot an earlier stage funded is NOT rewritten: the first
				// tier to fill a slot owns it, and a later tier overwriting it
				// would move the spend onto its own invoice in silence.
				if bundle.APIKeys[prov] != "" || bundle.PinnedAPIKeys[prov] != "" {
					continue
				}
				family := secrets.WireFamily(string(prov))
				pin := pinned[strings.ToLower(string(prov))]
				if sealDecision(prov, taken[family], pin, mayDefault) != sealNone {
					missing = append(missing, prov)
				}
			}
			if len(missing) > 0 {
				pctx := store.WithTenant(ctx, secrets.PlatformTenantID)
				resolved, err := secrets.Resolve(pctx, p.apiKeys, secrets.PlatformTenantID, "", audienceBotID, missing, nil, p.sealer,
					policy.heldSlotUsable(p.apiKeyUsable(pctx, usagecap.ScopePlatform, runID, botID, skips)), withheld.note)
				if err != nil {
					p.logger.Warn("cloudpublisher: platform api-key resolve: %v", err)
				} else {
					now := time.Now().UTC()
					usedIDs := make([]string, 0, len(resolved))
					// Iterate `missing` (allKnownProviders order), NOT the
					// resolved map: when the platform holds two keys on one wire
					// family (anthropic + zai both map to "anthropic-wire"),
					// fillable() lets only the first through — and map iteration
					// order is randomised, so which key funds a run would flip
					// between launches. The provider slice fixes the winner.
					for _, prov := range missing {
						r, ok := resolved[prov]
						if !ok || len(r.Plaintext) == 0 {
							continue
						}
						// The adaptive-routing whitelist, asked where the two
						// other key legs ask it — at the seal, and before it
						// inside the usability predicate (heldSlotUsable), so
						// the slot this tier held and the frozen list refuses
						// reaches the §5 record (ADR-131 §5) instead of being
						// dropped before any read, and reaches no meter. A
						// refused slot in `missing` costs this tier what it
						// costs the tenant and org legs: its place in the one
						// key list the resolve reads. Nothing new is sealed —
						// the restore asks this same gate.
						if !policy.sealableHeldSlot(slotOfProvider(prov)) {
							continue
						}
						// Decided again: a key filled earlier in this loop
						// may have taken the family since.
						familyTaken := taken[secrets.WireFamily(string(prov))]
						outcome := sealDecision(prov, familyTaken, pinned[strings.ToLower(string(prov))], mayDefault)
						if outcome == sealNone {
							continue
						}
						pinnedOnly := fillAPIKeySlotAs(bundle, taken, prov, string(r.Plaintext), r.BaseURL, r.Fingerprint, outcome)
						bundle.PlatformSourced[string(prov)] = true
						noteSealedAPIKey(apiKeyFPs, apiKeyIDs, wants, prov, sealedKey{id: r.KeyID, fingerprint: r.Fingerprint, max: r.MaxConcurrentRuns, name: r.Name})
						usedIDs = append(usedIDs, r.KeyID)
						if pinnedOnly {
							p.logger.Info("cloudpublisher: platform credential used run=%s slot=%s (pinned route only — %s)", runID, prov, routeOnlyWhy(familyTaken, policy))
						} else {
							p.logger.Info("cloudpublisher: platform credential used run=%s slot=%s", runID, prov)
						}
					}
					if len(usedIDs) > 0 {
						ids, t := usedIDs, now
						p.goSafeDetached("platform-apikey-markused", func() {
							bg, cancel := context.WithTimeout(store.WithTenant(context.Background(), secrets.PlatformTenantID), 5*time.Second)
							defer cancel()
							for _, id := range ids {
								_ = p.apiKeys.MarkUsed(bg, id, t)
							}
						})
					}
				}
				// This tier is the last DB-backed one and the runner's env
				// backstop is invisible from here, so a refused platform key
				// must not vanish outright — the rule the forfait branch above
				// states verbatim. It is remembered for the restore step
				// instead, behind any tenant key of the same provider, whose
				// restore takes precedence — an ORDER the restore applies
				// itself, tier by tier. Recording this candidate only when the
				// provider was not already "seen" is what masked it: a tenant
				// entry the reserve holds is refused at the restore, and the
				// platform sibling that would have parked the run had never
				// been written down.
				if refused := providersWithoutKey(missing, bundle.APIKeys, bundle.PinnedAPIKeys); len(refused) > 0 {
					fallback, ferr := secrets.Resolve(pctx, p.apiKeys, secrets.PlatformTenantID, "", audienceBotID, refused, nil, p.sealer, restorableKey(skips), withheld.note)
					if ferr != nil {
						p.logger.Warn("cloudpublisher: platform refused-key fallback resolve: %v", ferr)
					}
					for prov, r := range fallback {
						if len(r.Plaintext) == 0 {
							continue
						}
						skippedAPIKeys.remember(prov, skippedAPIKey{plaintext: string(r.Plaintext), baseURL: r.BaseURL, keyID: r.KeyID, fingerprint: r.Fingerprint, platform: true, maxConcurrentRuns: r.MaxConcurrentRuns, name: r.Name})
					}
				}
			}
		}
	}
	policy.inOrder(fillForfaits, fillKeys)
}

// restoreTier is the tier a skipped credential came from, in the order the
// credential walk visits them; the restore step hands credentials back in the
// same order.
type restoreTier int

const (
	restoreTierTenant restoreTier = iota
	restoreTierOrg
	restoreTierPlatform
)

func restoreTierOf(org, platform bool) restoreTier {
	switch {
	case platform:
		return restoreTierPlatform
	case org:
		return restoreTierOrg
	}
	return restoreTierTenant
}

// poolWantOrder is the order the pool is asked for a credential when a run
// has none.
//
// Subscriptions first, and claude_code before codex: a lent Claude forfait
// runs natively on the Claude Code CLI, drawing on a plan its lender has
// already paid for. Metered keys come last on purpose — spending one costs
// its lender real money per token, so it is the option of last resort even
// among donations. The keys are the POOL's vocabulary
// (model.KnownPoolProviders): the gateway is no want of this order — an
// attached pool brings it in through the attachment alone (ADR-164).
var poolWantOrder = func() []credpool.Credential {
	out := []credpool.Credential{
		{Source: credpool.SourceOAuth, Ref: string(secrets.OAuthKindClaudeCode)},
		{Source: credpool.SourceOAuth, Ref: string(secrets.OAuthKindCodex)},
	}
	for _, prov := range model.KnownPoolProviders {
		out = append(out, credpool.Credential{Source: credpool.SourceAPIKey, Ref: string(prov)})
	}
	return out
}()

// skippedForfait remembers a window-closed forfait so the end of the
// resolution can restore it when no other tier served its wire.
type skippedForfait struct {
	payload []byte
	fp      string
	// id and connectedAt name the store record the forfait was read from,
	// so a restored slot stays followable by the runner like any other.
	id          string
	connectedAt time.Time
	// org marks a forfait the ORG tier passed over, so a restore re-stamps
	// the provenance the metering scope depends on.
	org      bool
	platform bool
}

// skippedAPIKey is a provider's refused-but-only key, held back by the
// evidence predicate and restored when no other tier served its wire.
// platform marks the deployment's own key so the restore keeps its
// PlatformSourced metering scope.
type skippedAPIKey struct {
	plaintext string
	// baseURL is the gateway root an openai_compatible key is sealed for;
	// "" on every other provider. Restored with the key, as one credential.
	baseURL     string
	keyID       string
	fingerprint string
	platform    bool
	// org marks a key the ORG tier passed over — same role as platform:
	// a restored credential must carry the provenance its meter keys on,
	// or one org subscription is charged once per borrowing team.
	org bool
	// maxConcurrentRuns and name ride with the candidate for the reason the
	// fingerprint does: a restored key is admitted against its cap like a
	// chosen one, and the park names it.
	maxConcurrentRuns int
	name              string
}

// providersWithoutKey returns the subset of provs that filled no API-key
// slot — the candidates for the refused-key fallback lookup.
func providersWithoutKey(provs []secrets.Provider, apiKeys, pinnedKeys map[secrets.Provider]string) []secrets.Provider {
	var missing []secrets.Provider
	for _, prov := range provs {
		// A PINNED fill funds the provider as surely as a default one — it
		// just serves only the routes that name it. Counting it as
		// unfunded would remember a key that was used as "refused".
		if apiKeys[prov] == "" && pinnedKeys[prov] == "" {
			missing = append(missing, prov)
		}
	}
	return missing
}

// usageCapLookupTimeout bounds the meter read on the launch path — the
// same ceiling the runner puts on the identical call. The meter is an
// optimisation; a slow store must not hold a launch.
const usageCapLookupTimeout = 5 * time.Second

// forfaitWindowClosed reports when a forfait's provider window is closed
// (and why), or the zero time when it is usable.
//
// Two signals close a window, because two gates can park the run:
//   - the provider's own refusal (a fresh StatusRejected reading) — true
//     without any operator policy, so the skip works on a deployment
//     that never configured a cap;
//   - the operator's usage cap over the same readings (CapPolicy,
//     usagecap.Preflight's Blocked — a soft cap included: soft never
//     interrupts work in flight, but it lets no NEW run start, and a
//     launch is one): the runner's pre-flight enforces it before any
//     node runs, so a credential at a cap with a known reset is not a
//     usable credential — granting it parks the run for that reset
//     while a lower tier could have served. (This deliberately supersedes the
//     earlier evidence-only doctrine: it kept the walk from spending
//     another tier to dodge a tenant budget, but the week cap is the
//     operator's machine-wide posture, the fallthrough tiers are the
//     same operator's, and the pre-flight parks either way.)
//
// Everything uncertain means "usable", because a wrong skip spends
// somebody else's quota for a subscription that would have worked:
//   - no store wired, or no fingerprint ⇒ usable (nothing to judge with);
//   - no reading for this credential ⇒ usable ("nothing learned yet"
//     is the store's documented meaning for an unknown key);
//   - a STALE reading ⇒ usable (Fresh already encodes "past its own
//     reset", so a window that reopened stops blocking by itself);
//   - allowed/warning at ANY utilization, reset instant or not ⇒ usable.
//
// meterScope is the usage-cap ledger this credential's readings live in.
// It is a PARAMETER and no longer derived from the tenant id, because the
// derivation could only express two of the three answers: a reserved scope
// wrapped in TenantScope produces a key nothing ever writes
// ("tenant:orgtier:<org>" while the runner meters "org:<org>"), so the
// window-skip read a ledger that was always empty and never skipped an
// exhausted credential — the precise failure the skip exists to prevent.
func (p *Publisher) forfaitWindowClosed(ctx context.Context, meterScope, ownerKey, botID string, rec secrets.OAuthRecord, payload []byte) (time.Time, string, bool) {
	backend := usageBackendForKind(rec.Kind)
	scope := meterScope
	if scope == "" {
		scope = usagecap.ScopePlatform
	}
	until, why, floorHeld := p.refusedUntil(ctx, backend, scope, rec.Fingerprint, string(rec.Kind), botID)
	if !until.IsZero() || p.usageCaps == nil || p.usageProbe == nil || backend == "" || rec.Fingerprint == "" || len(payload) == 0 {
		return until, why, floorHeld
	}
	// Nothing fresh closes the window — but a STALE reading may say it
	// was closed when it was taken. Past the trust window that reading is
	// suggestive, not binding; rather than either believing it (the lock
	// through an early reset) or ignoring it (one wasted pod when the
	// wall is real), ask the provider, record the answer where the
	// session telemetry lands, and decide on that.
	key := usagecap.Key(backend, scope, rec.Fingerprint)
	if !p.accountNeedsInitialProbe(ctx, key, rec.Fingerprint) && !p.staleSuggestsClosed(ctx, key, botID) {
		return time.Time{}, "", false
	}
	pctx, cancel := context.WithTimeout(ctx, usageProbeTimeout)
	defer cancel()
	readings, err := p.usageProbe(pctx, payload)
	if err != nil {
		// A probe that FAILED records nothing either, so it re-fires at every
		// launch for as long as the provider is down — serializing the probe
		// timeout per ranked candidate on the synchronous publish path, at the
		// worst possible moment. Memoized on the same window as the empty
		// answer: both mean "asked, came away with no reading", and neither
		// can be written to the ledger.
		p.rememberProbeWithoutReading(key, time.Now())
		p.logger.Info("cloudpublisher: oauth-forfait fp=%s: new or stale account ledger could not be refreshed (%v) — trusting the credential", rec.Fingerprint, err)
		return time.Time{}, "", false
	}
	if len(readings) == 0 {
		// A successful probe that reports no window records nothing, so the
		// ledger stays empty and the initial-account probe would fire again
		// at the next launch, forever. Remember the answer instead.
		p.rememberProbeWithoutReading(key, time.Now())
	}
	for _, r := range readings {
		if rerr := p.usageCaps.Record(ctx, key, r); rerr != nil {
			p.logger.Warn("cloudpublisher: oauth-forfait fp=%s: record refreshed %s reading: %v", rec.Fingerprint, r.Window, rerr)
		}
	}
	p.logger.Info("cloudpublisher: oauth-forfait fp=%s: %d window reading(s) refreshed from the provider", rec.Fingerprint, len(readings))
	return p.refusedUntil(ctx, backend, scope, rec.Fingerprint, string(rec.Kind), botID)
}

// Connecting an identified account must not treat its first stable meter as
// evidence of unused quota. Ask the provider once before admitting it; the
// ordinary freshness rules govern every later launch. Legacy records preserve
// their existing no-reading behavior, and an unavailable provider still follows
// the documented fail-open policy with an explicit log.
func (p *Publisher) accountNeedsInitialProbe(ctx context.Context, key, fp string) bool {
	if !secrets.IsAccountFingerprint(fp) {
		return false
	}
	lctx, cancel := context.WithTimeout(ctx, usageCapLookupTimeout)
	defer cancel()
	readings, err := p.usageCaps.Latest(lctx, key)
	if err != nil {
		return false
	}
	return p.initialProbeWanted(key, fp, readings, time.Now())
}

// initialProbeWanted is the single decision both the launch path and the
// preview read, so the preview cannot announce a probe the launch will skip.
// A verified account with no reading has never been asked — unless the memo
// says it WAS asked and came away with nothing, whether the provider reported
// no window or could not be reached. Neither can be recorded as a reading, and
// neither is a reason to ask again on the very next launch.
func (p *Publisher) initialProbeWanted(key, fp string, readings []usagecap.Reading, now time.Time) bool {
	if !secrets.IsAccountFingerprint(fp) || len(readings) != 0 {
		return false
	}
	return !p.probedWithoutReadingFresh(key, now)
}

// probedWithoutReadingFresh reports whether this key was probed to no reading
// recently enough to still believe it, on the same trust window that governs
// a recorded reading.
func (p *Publisher) probedWithoutReadingFresh(key string, now time.Time) bool {
	p.probedNoReadingMu.Lock()
	defer p.probedNoReadingMu.Unlock()
	at, ok := p.probedNoReading[key]
	return ok && now.Sub(at) < p.trust.Normalized().MaxAge
}

// rememberProbeWithoutReading records that a probe happened and yielded no
// reading — an answer naming no window, or no answer at all. Expired entries
// are dropped on the way through, so the map cannot outgrow the set of
// credentials in play.
func (p *Publisher) rememberProbeWithoutReading(key string, now time.Time) {
	maxAge := p.trust.Normalized().MaxAge
	p.probedNoReadingMu.Lock()
	defer p.probedNoReadingMu.Unlock()
	if p.probedNoReading == nil {
		p.probedNoReading = make(map[string]time.Time, 4)
	}
	for k, at := range p.probedNoReading {
		if now.Sub(at) >= maxAge {
			delete(p.probedNoReading, k)
		}
	}
	p.probedNoReading[key] = now
}

// staleSuggestsClosed reports whether the credential's ledger holds a
// reading the trust window no longer believes, whose window has NOT rolled
// over, and which would have closed the window had it been fresh — a
// provider refusal, or the operator's cap reached. A rolled-over reading is
// dead, not stale, and a low reading suggests nothing: neither is worth a
// round trip.
func (p *Publisher) staleSuggestsClosed(ctx context.Context, key, botID string) bool {
	lctx, cancel := context.WithTimeout(ctx, usageCapLookupTimeout)
	defer cancel()
	readings, err := p.usageCaps.Latest(lctx, key)
	if err != nil || len(readings) == 0 {
		return false
	}
	return p.staleReadingsSuggestClosed(ctx, readings, time.Now(), botID)
}

func (p *Publisher) staleReadingsSuggestClosed(ctx context.Context, readings []usagecap.Reading, now time.Time, botID string) bool {
	trust := p.trust.Normalized()
	// Trusted "forever": only the reset instant can end a reading, which
	// is exactly the pre-trust-window notion of fresh.
	const forever = 100 * 365 * 24 * time.Hour
	unbounded := usagecap.Trust{MaxAge: forever, Window: forever, MaxRefusalRest: forever}
	var stale []usagecap.Reading
	for _, r := range readings {
		if r.Fresh(now, trust) || !r.Fresh(now, unbounded) {
			continue
		}
		stale = append(stale, r)
	}
	if len(stale) == 0 {
		return false
	}
	for _, r := range stale {
		if r.Status == usagecap.StatusRejected && usagecap.FamilyOf(r.Window) != usagecap.FamilyNone {
			return true
		}
	}
	if p.capPolicy != nil {
		// The bot's LOWERED ceiling, never its reservation: a bot held out of
		// the window entirely was already refused by heldOutUntil before this
		// function is reached — through refusedUntil on a launch, directly in
		// the preview — and deciding it a second time here would be a second
		// place for the two answers to drift.
		if usagecap.Preflight(stale, p.capPolicyFor(ctx, botID).effective, now, unbounded).Blocked {
			return true
		}
	}
	return false
}

// BudgetFloorSource supplies the deployment's capacity reservations, resolved
// per call so a runtime change reaches the walk without a restart (the
// ADR-090 doctrine the usage caps already follow).
type BudgetFloorSource interface {
	// Resolve returns the stored policy, or nil when none is written, and
	// whether a read has landed: false while the replica's first read has
	// failed or not answered, when the nil served means "nothing known",
	// not "nothing stored". The platformcfg.Resolver shape, so the server's
	// launch gate and this walk share ONE resolver instance and see an
	// admin write together.
	Resolve(ctx context.Context) (*budgetfloor.Policy, bool)
}

// walkFailOpenBudgetFloorRead is the launch gate's budget_floor_read arm of
// iterion_launch_gate_fail_open_total (pkg/cloud/metrics): the walk applies
// the policy the gate applies, so an unread one fails open in both, and one
// alert names it.
const walkFailOpenBudgetFloorRead = "budget_floor_read"

// countUnreadFloor counts a fail-open where the launch walk judges a metered
// credential against usage caps a reservation could lower while no read of
// the budget-floor policy has landed on this replica: capPolicyFor then
// lowers no window, and the other workloads' reserves hold nothing back.
// One increment per judgment that applies the policy (refusedUntil): not
// for a credential its provider already refused, whose verdict the policy
// cannot change. A deployment whose caps cannot block applies nothing
// (capPolicyFor leaves such a window untouched either way), and the
// credential preview, which observes, never reaches this.
func (p *Publisher) countUnreadFloor(ctx context.Context) {
	if p.metrics == nil || p.budgetFloor == nil || p.capPolicy == nil {
		return
	}
	if _, read := p.budgetFloor.Resolve(ctx); read {
		return
	}
	if base := p.capPolicy.Effective(ctx); !base.FiveHour.Enabled() && !base.Week.Enabled() {
		return
	}
	p.metrics.LaunchGateFailOpenTotal.WithLabelValues(walkFailOpenBudgetFloorRead).Inc()
}

// capPolicyFor lowers the operator's usage-cap ceilings by what every OTHER
// workload has reserved, producing the policy THIS bot is judged against.
//
// The reserve is subtracted rather than added anywhere: a reservation makes
// the unreserved stop EARLIER, it never lets its holder run past the
// deployment's own cap. That asymmetry is what keeps a reservation from
// becoming a way to overspend the provider window it is meant to share.
//
// The arithmetic itself is budgetfloor.WindowCeiling's, not a second copy of
// it here, and three guards carry the safety argument:
//
//   - a window that cannot block is returned untouched. The test is
//     usagecap's own Enabled(), not MaxPercent: a percentage with mode `off`
//     is a guard the operator DISARMED (what the ITERION_USAGE_CAP kill
//     switch leaves over a stored percentage), and lowering it would let a
//     reservation re-arm it. A floor may hold work back; it may not invent a
//     ceiling, nor rebuild one somebody switched off.
//   - a window whose cap the OTHER reserves swallow whole cannot be expressed
//     as a lowered ceiling at all: MaxPercent 0 means "unenforced" to
//     usagecap, so clamping there would hand the credential to precisely the
//     workloads the reserve holds off. It comes back as `heldOut` instead,
//     and the caller refuses the credential for this bot rather than judging
//     it against a policy that cannot block.
//   - the deployment's own cap is returned ALONGSIDE the lowered one, because
//     the difference decides whether a refusal was the credential's fault or
//     the reserve's — and that decides whether the walk's restore step may
//     hand it back.
//
// A bot the policy does not name gets the full subtraction, including the
// empty bot id: a plain .bot launch belongs to no workload, and treating
// "unknown" as "reserved" would let anything unnamed spend the band.
func (p *Publisher) capPolicyFor(ctx context.Context, botID string) botCapPolicy {
	if p.capPolicy == nil {
		return botCapPolicy{}
	}
	base := p.capPolicy.Effective(ctx)
	out := botCapPolicy{effective: base, deployment: base}
	if p.budgetFloor == nil {
		return out
	}
	stored, _ := p.budgetFloor.Resolve(ctx) // an unread policy is counted where the walk applies it (countUnreadFloor)
	if stored == nil || len(stored.Reservations) == 0 {
		return out
	}
	floor := *stored
	lower := func(wp usagecap.WindowPolicy, w budgetfloor.Window) usagecap.WindowPolicy {
		if !wp.Enabled() {
			// Not just MaxPercent: a window with a percentage but mode `off`
			// is a guard the operator DISARMED (the ITERION_USAGE_CAP kill
			// switch leaves exactly that shape), and Preflight can never block
			// on it. Treating its number as a cap would let a reservation
			// re-arm a guard that was switched off — a floor may hold work
			// back, it may never invent a ceiling.
			return wp
		}
		ceiling, held := floor.WindowCeiling(botID, w, wp.MaxPercent)
		if held {
			// Left at the deployment's own cap: the caller refuses the
			// credential on `heldOut`, and a policy that still enforces
			// SOMETHING is the safer thing to hand back if it ever stopped.
			if out.heldOut == "" {
				out.heldOut = fmt.Sprintf("the %s window is entirely reserved for other workloads (%d%% held of a %.0f%% cap)",
					w, floor.OtherReserved(botID, w), wp.MaxPercent)
			}
			return wp
		}
		wp.MaxPercent = ceiling
		return wp
	}
	out.effective.FiveHour = lower(base.FiveHour, budgetfloor.WindowFiveHour)
	out.effective.Week = lower(base.Week, budgetfloor.WindowWeek)
	return out
}

// botCapPolicy is what one bot is judged against, and what it would have been
// judged against without the reservations — kept side by side because the
// DIFFERENCE is a decision of its own: a credential refused under `effective`
// but usable under `deployment` was not refused for being unusable, it was
// held for another workload, and the walk's restore step must not hand it
// back (skipTracker.floorHeld).
type botCapPolicy struct {
	// effective is the deployment cap lowered by every OTHER workload's
	// reserve — the policy this bot is actually judged against.
	effective usagecap.Policy
	// deployment is the operator's own cap, untouched by any reservation.
	deployment usagecap.Policy
	// heldOut is non-empty when the other reserves take a whole window: not
	// expressible as a ceiling (usagecap reads MaxPercent 0 as "unenforced"),
	// so the caller refuses the credential outright instead.
	heldOut string
}

// refusedUntil is the ONE evidence reading shared by every credential-skip
// site (the oauth-forfait tiers and the BYOK api-key walk): it reports when
// fresh provider refusals against this credential lapse, or the zero time
// when the credential is usable. label is for the lookup-failure log only.
//
// botID names the workload the credential would serve, so a reservation can
// hold a band of the window back from everyone else (capPolicyFor).
//
// Two distinct reasons, deliberately answered in this order: what the
// CREDENTIAL's own evidence says first, and only then what the deployment's
// reservations hold back from this bot. Evidence wins when both apply, so a
// skip reports the provider's real reopening instant rather than a synthesised
// one — and refusedByEvidence stays callable on its own by the pin warning,
// which asks "is this KEY dead?", a question a reservation does not answer.
func (p *Publisher) refusedUntil(ctx context.Context, backend string, scope string, fingerprint, label, botID string) (time.Time, string, bool) {
	if !p.meteredWindow(backend, fingerprint) {
		return time.Time{}, "", false
	}
	until, why, floor, applied := p.refusedByEvidence(ctx, backend, scope, fingerprint, label, botID)
	if !until.IsZero() {
		if applied {
			p.countUnreadFloor(ctx)
		}
		return until, why, floor
	}
	// The reservation is asked next, and it applies the policy whatever the
	// evidence read.
	p.countUnreadFloor(ctx)
	if until, why := p.heldOutUntil(ctx, botID, time.Now()); !until.IsZero() {
		return until, why, true
	}
	return time.Time{}, "", false
}

// heldOutUntil is the reservation's own refusal: the other workloads'
// reserves take this bot's whole window, so no reading can make the
// credential usable for it, and the walk falls through to the next tier.
// Bounded by the trust window like every other synthesised refusal, so an
// edited reservation is picked up without a restart and the run's own retry
// lands after the same delay. ONE decision point, read by refusedUntil and by
// the credential preview, so the two cannot disagree about it.
func (p *Publisher) heldOutUntil(ctx context.Context, botID string, now time.Time) (time.Time, string) {
	if reserved := p.capPolicyFor(ctx, botID).heldOut; reserved != "" {
		return now.Add(p.trust.Normalized().MaxAge), reserved
	}
	return time.Time{}, ""
}

// meteredWindow reports whether this credential has a window ledger at all.
// A provider iterion does not meter is never skipped — not on evidence (there
// is none to read) and not on a reservation either, since a reserve holds a
// band of a provider WINDOW and holding back a share of a window nobody
// measures would refuse a credential on an arithmetic that does not apply to
// it.
func (p *Publisher) meteredWindow(backend, fingerprint string) bool {
	return p.usageCaps != nil && backend != "" && fingerprint != ""
}

// refusedByEvidence is the credential's OWN answer: a fresh provider refusal
// against this fingerprint, or the operator's usage cap reached over these
// same readings. It knows the bot only to judge against that bot's lowered
// ceiling — it never refuses on the reservation itself (refusedUntil does).
// capsApplied is evaluateCredentialWindows's: false on a failed meter read.
func (p *Publisher) refusedByEvidence(ctx context.Context, backend string, scope string, fingerprint, label, botID string) (until time.Time, why string, floorHeld, capsApplied bool) {
	if !p.meteredWindow(backend, fingerprint) {
		return time.Time{}, "", false, false
	}
	lctx, cancel := context.WithTimeout(ctx, usageCapLookupTimeout)
	defer cancel()
	readings, err := p.usageCaps.Latest(lctx, usagecap.Key(backend, scope, fingerprint))
	if err != nil {
		// The meter is an optimisation; its failure must not change which
		// credential a run gets.
		p.logger.Warn("cloudpublisher: usage-cap lookup for %s/%s: %v", label, fingerprint, err)
		return time.Time{}, "", false, false
	}
	return p.evaluateCredentialWindows(ctx, readings, time.Now(), botID)
}

// evaluateCredentialWindows is the pure policy shared by launch and preview,
// judged for botID's workload (capPolicyFor). capsApplied reports whether
// the judgment consulted that workload's caps, and with them the
// budget-floor policy: false when a provider refusal already decided.
func (p *Publisher) evaluateCredentialWindows(ctx context.Context, readings []usagecap.Reading, now time.Time, botID string) (until time.Time, why string, floorHeld, capsApplied bool) {
	trust := p.trust.Normalized()
	// When several windows are refused, the one that reopens LAST rules:
	// the credential stays unusable until every refusal has lapsed. Folded
	// by usagecap so the key view an operator reads and this gate cannot
	// disagree about what "refused" means.
	ref := usagecap.RefusedUntil(readings, now, trust)
	until, why = ref.Until, ref.Reason
	if until.IsZero() && p.capPolicy != nil {
		// No provider refusal on record — but the runner's pre-flight
		// enforces the operator's caps over these same readings and parks
		// BEFORE any node runs; otherwise the walk re-grants the same
		// capped credential on every retry while a usable lower tier sits
		// unreached, and the park writes no refusal that would ever break
		// the loop.
		//
		// The gate mirrored is Decision.Blocked, NOT Stop: soft means
		// "never interrupts work in flight", and it still lets no NEW run
		// start (docs/usage-caps.md) — which is precisely what a launch
		// is. Requiring Stop would leave the shipped default posture (5h
		// soft) reproducing the very loop this closes, and would also
		// mask a hard week decision whenever Preflight's latest-reset
		// arbitration picks a soft five-hour one.
		//
		// A blocked window with no reset instant is trusted for the
		// reading's own staleness bound, the same synthesis the refusal
		// branch above applies: bounded, self-healing, and symmetric.
		caps := p.capPolicyFor(ctx, botID)
		capsApplied = true
		if d := usagecap.Preflight(readings, caps.effective, now, trust); d.Blocked {
			reopen := d.ResetsAt
			if reopen.IsZero() {
				reopen = now.Add(trust.MaxAge)
			}
			until = reopen
			why = fmt.Sprintf("the operator's cap on the %s window is reached (%.0f%% ≥ %.0f%%)", d.Window, d.Percent, d.Cap)
			// Whose refusal is this? A credential the DEPLOYMENT's own cap
			// would have admitted is not being refused for being spent — a
			// reservation is holding it for another workload, and that
			// distinction decides whether the walk may hand it back at the
			// end (skipTracker.floorHeld).
			floorHeld = !usagecap.Preflight(readings, caps.deployment, now, trust).Blocked
			if floorHeld {
				why += " — the band above it is reserved for another workload"
			}
		}
	}
	return until, why, floorHeld, capsApplied
}

// warnRefusedPins says out loud that a PINNED key is one the provider is
// currently refusing.
//
// Its fate lines are a vendor pin's: a gateway pin is exclusive (ADR-131 §6)
// — honoured, idle on a run that rides no gateway route, or refused by name
// at the walk's end (gatewayPinRefusal) — never warned about and walked past.
// The usage-evidence line below still speaks for an honoured gateway pin.
//
// The pin bypasses the evidence predicate by design — the operator named
// that key, and honouring the pin over the optimisation is what keeps the
// predicate an optimisation. But the bypass is silent: the only trace of a
// pinned dead key was the ABSENCE of a skip log, so a webhook fed the same
// wall on every delivery and nothing said why. Warning is the whole change;
// the pin still wins.
//
// A pin the WORKLOAD AUDIENCE withheld is the same failure wearing a
// different cause, and it is the one the audience introduced: that pin does
// NOT win — the gate is read before the exemption — so the operator gets
// neither their key nor a word about it, which is precisely the silence this
// function was written to end. It is reported first, because "your pin was
// refused" outranks "your pin is rate-limited".
//
// A pin a frozen list of the run leaves no slot for is the third shape: the
// fill resolved the key and passed it over (nothing is sealed), so the pin is
// DROPPED — and a dropped pin must be named as dropped, by the list that
// dropped it. The evidence line below is skipped for it: "the pin is
// honoured, so this run will meet that wall" would promise a wall this run
// never meets, and with no evidence at all the operator would hear nothing
// about a pin that did not act.
//
// Nothing is logged for a healthy pin, so the line means something when it
// appears.
//
// sealable is the walk's seal gate in its COMPOSED form — the pin's fate is
// whatever the walk actually did with the key — and `allowed` lets
// excluderOfSlot name WHICH frozen list answered: prescribing "widen
// pair_order" for a slot that list already admits sends the operator to the
// wrong knob, and for an allowlist refusal this line is the only statement
// the pin gets (the §5 record notes the pair order's refusals only, and the
// prune line at the head of the walk speaks of routes, not pins).
//
// Two lists may refuse one slot, and then ONE knob does not lift it: the
// allowlist arm asks pairRefusals for the clause the §5 line's own
// alsoHeldByTheAllowlist is the mirror of, so neither message sends an
// operator to widen a list, relaunch, and meet the other one.
func (p *Publisher) warnRefusedPins(ctx context.Context, runID, tenantID, botID string, overrides map[secrets.Provider]string, resolved map[secrets.Provider]secrets.Resolution, withheld *audienceWithholdings, allowed map[string]bool, pairRefusals *pairOrderRefusals, sealable func(slot string) bool) {
	if len(overrides) == 0 {
		return
	}
	// Judged ONCE, read twice: the line below names the pin's fate, and the
	// usage-evidence loop skips a pin that never acted. Only a pin the walk
	// RESOLVED to its own key can be dropped — a pin that matched nothing
	// left the walk to choose, and that choice is not this pin's fate.
	dropped := map[secrets.Provider]bool{}
	for prov, keyID := range overrides {
		r, ok := resolved[prov]
		if !ok || keyID == "" || r.KeyID != keyID {
			continue
		}
		if !sealable(slotOfProvider(prov)) {
			dropped[prov] = true
		}
	}
	for prov, keyID := range overrides {
		// A gateway pin's fate is not a warning: it is exclusive (ADR-131 §6),
		// so gatewayPinRefusal refuses the launch by name when the run may
		// ride the gateway, and a run that rides none has no use for the key
		// — its slot is out for that reason, which no frozen list caused.
		if prov == secrets.ProviderOpenAICompatible {
			continue
		}
		switch {
		case withheld.holds(keyID):
			p.logger.Warn(
				"cloudpublisher: run %s pinned api key %s for %s, but %s — the pin does NOT lift an audience, and the walk moved on",
				runID, keyID, prov, withheld.cause(keyID))
		case dropped[prov] && excluderOfSlot(allowed, slotOfProvider(prov)) == excludedByProviderAllowlist:
			p.logger.Warn(
				"cloudpublisher: run %s pinned api key %s for %s, but that provider is outside this run's providers allowlist (%s) — the pin is DROPPED, not honoured: the walk sealed no credential for it. Widen the providers list, or repin the webhook to a provider this run may spend%s",
				runID, keyID, prov, model.ProviderAllowlistNames(allowed), pairRefusals.alsoRefusedByThePairOrder(slotOfProvider(prov)))
		case dropped[prov]:
			p.logger.Warn(
				"cloudpublisher: run %s pinned api key %s for %s, but this run's frozen routing pair order names no pair for the %s slot — the pin is DROPPED, not honoured: the walk sealed no credential for it. Widen pair_order, or repin the webhook to a provider this run may occupy",
				runID, keyID, prov, slotOfProvider(prov))
		}
	}
	if p.usageCaps == nil {
		return
	}
	for prov, keyID := range overrides {
		r, ok := resolved[prov]
		// Only the key the pin actually selected: a pin that matched
		// nothing left the walk to choose, and that choice already passed
		// the predicate. A DROPPED pin is out too — it was named above as
		// dropped, and the wall below belongs to a run that spends the key.
		if !ok || keyID == "" || r.KeyID != keyID || r.Fingerprint == "" || dropped[prov] {
			continue
		}
		backend := usageBackendForProvider(prov)
		if backend == "" {
			continue
		}
		// The credential's own evidence ONLY: a key the deployment's
		// reservations hold back from this bot is not a DEAD key, the pin
		// overrides that policy as it overrides the evidence, and warning
		// "expect a park" about it would promise a wall the run never meets.
		//
		// refusedByEvidence judges against the bot's LOWERED ceiling, so it
		// answers "refused" for both cases; floorHeld is what separates them,
		// and dropping it is what made this comment false. The runner's own
		// guard enforces the deployment-wide policy (pkg/budgetfloor), so a
		// key blocked only by the reservation runs to the deployment's cap
		// like any other — there is no park to announce.
		until, why, floorHeld, _ := p.refusedByEvidence(ctx, backend, usagecap.TenantScope(tenantID), r.Fingerprint, string(prov), botID)
		if until.IsZero() || floorHeld {
			continue
		}
		p.logger.Warn("cloudpublisher: run=%s uses the pinned api key %s (%s fp=%s) although %s — the pin is honoured, so this run will meet that wall; expect a park until %s, or repin the webhook to another key",
			runID, keyID, prov, r.Fingerprint, why, until.UTC().Format(time.RFC3339))
	}
}

// usageBackendForKind maps a forfait kind to the meter backend the runner
// records under. "" for a kind whose windows are not metered.
func usageBackendForKind(kind secrets.OAuthKind) string {
	return UsageBackendForKind(kind)
}

// UsageBackendForKind maps an OAuth subscription kind to the backend its
// usage-cap readings key on. Exported for the server-side pool reconciler,
// which must key readings exactly as the launch-path margin predicate does
// — two mappings would be two meters for one subscription.
func UsageBackendForKind(kind secrets.OAuthKind) string {
	if kind == secrets.OAuthKindClaudeCode {
		return delegate.BackendClaudeCode
	}
	return ""
}

// usageBackendForProvider maps a BYOK api-key provider to the meter backend
// its refusals are recorded under, "" for a provider with no metered
// evidence — those keys are never skipped. Deferred to the delegate that
// does the metering, so this walk and the credential view cannot classify a
// new provider differently.
func usageBackendForProvider(prov secrets.Provider) string {
	return delegate.UsageMeterBackendForProvider(prov)
}

// apiKeyUsable builds the Resolve predicate for one resolution: a key with
// fresh provider-refusal evidence under its fingerprint is skipped, and the
// priority walk hands the NEXT key of that provider over — the ordered
// fallback the 2026-09-02 fair-usage freeze was routed around by hand.
// Everything uncertain means "usable", same contract as refusedUntil. A
// skipped key's reopening is reported into skips (nil-safe) so the run can
// retry when THAT key reopens rather than when its fallback does.
func (p *Publisher) apiKeyUsable(ctx context.Context, scope, runID, botID string, skips *skipTracker) func(secrets.ApiKey) bool {
	return func(k secrets.ApiKey) bool {
		backend := usageBackendForProvider(k.Provider)
		// ONE skip exit, so every reason the walk passes a key over records
		// the same two facts: the key's reopening instant (nil-safe, zero
		// means "none to report") and whether a RESERVATION is holding it.
		// The second is what the restore step reads, and a skip that leaves
		// it unrecorded is indistinguishable from a dead key at the end of
		// the walk — which hands an unreserved bot the very credential the
		// reserve keeps for another workload. Noted against THIS key's
		// fingerprint: a sibling of the same provider that is genuinely dead
		// must stay restorable.
		skip := func(until time.Time, floorHeld bool) bool {
			skips.note(until)
			if floorHeld {
				skips.noteFloorHeld(k.Fingerprint)
			}
			return false
		}
		// Concurrency ceiling first — cheaper than the meter read, and a
		// key at its ceiling must rest whatever its refusal history says.
		// Providers with fair-usage frequency limits publish no numeric
		// bound to adapt to; the operator sets one on the key, and the
		// walk passes a full key over exactly like a refused one. Fails
		// OPEN on a count error: this skip only CHOOSES the key — the
		// admission step after the walk (admitCredSlots) is the cap's
		// enforcer, atomic on the slot ledger, and it fails closed.
		if k.MaxConcurrentRuns > 0 && p.store != nil && k.Fingerprint != "" {
			n, err := p.store.CountAliveRunsWithCredFingerprint(ctx, k.Fingerprint, runID)
			if err != nil {
				p.logger.Warn("cloudpublisher: concurrency count for api-key(%s) %q: %v — ceiling not applied", k.Provider, k.Name, err)
			} else if n >= k.MaxConcurrentRuns {
				p.logger.Info("cloudpublisher: api-key(%s) %q AT ITS CEILING for run=%s (%d/%d alive runs); trying the next key of this provider",
					k.Provider, k.Name, runID, n, k.MaxConcurrentRuns)
				// The ceiling answers before the meter, so the reserve is
				// asked HERE too: a key that is both full and held is
				// spoken for, not dead, and the restore must not hand it
				// over. Asked only where a reservation can exist — with no
				// budget floor configured, capPolicyFor lowers nothing and
				// floorHeld is false by construction, so the extra meter
				// read would buy a deployment that reserved nothing an
				// answer it already has. The key's reopening is NOT noted:
				// a ceiling lapses when a run ends, not at a window's
				// reset, so the window's instant would arm the run's retry
				// on a moment that answers a different question.
				floorHeld := false
				if p.budgetFloor != nil {
					_, _, floorHeld = p.refusedUntil(ctx, backend, scope, k.Fingerprint, string(k.Provider), botID)
				}
				if floorHeld {
					p.logger.Info("cloudpublisher: api-key(%s) %q is ALSO held by the reserve for run=%s bot=%s — it is spoken for, not dead, and the walk's restore will not hand it back",
						k.Provider, k.Name, runID, botID)
				}
				return skip(time.Time{}, floorHeld)
			}
		}
		until, why, floorHeld := p.refusedUntil(ctx, backend, scope, k.Fingerprint, string(k.Provider), botID)
		if until.IsZero() {
			return true
		}
		p.logger.Info("cloudpublisher: api-key(%s) %q SKIPPED for run=%s — %s (reopens %s); trying the next key of this provider",
			k.Provider, k.Name, runID, why, until.UTC().Format(time.RFC3339))
		return skip(until, floorHeld)
	}
}

// providerOfWant maps a want back to the LLM provider it authenticates
// against, so a run that pinned its models can be matched to donations it
// could actually use. "" for a want with no single provider.
func providerOfWant(w credpool.Credential) string {
	if w.Source == credpool.SourceAPIKey {
		return w.Ref
	}
	switch secrets.OAuthKind(w.Ref) {
	case secrets.OAuthKindClaudeCode:
		return string(secrets.ProviderAnthropic)
	case secrets.OAuthKindCodex:
		return string(secrets.ProviderOpenAI)
	}
	return ""
}

// buildModelOverrides folds launch entries into the executor's overrides.
// A tiny type-adapter over model.OverridesFrom — the single source of
// truth now lives in pkg/backend/model, next to ModelOverrides itself,
// so the runner's own fold consumes the same helper.
func buildModelOverrides(entries []runview.ModelOverrideEntry) model.ModelOverrides {
	out := make([]model.OverrideEntry, len(entries))
	for i, e := range entries {
		out[i] = model.OverrideEntry{Selector: e.Selector, Backend: e.Backend, Model: e.Model, Provider: e.Provider, Effort: e.Effort}
	}
	return model.OverridesFrom(out)
}

// buildModelOverridesFromRun is the resume-path twin (persisted form).
func buildModelOverridesFromRun(entries []store.RunModelOverride) model.ModelOverrides {
	out := make([]model.OverrideEntry, len(entries))
	for i, e := range entries {
		out[i] = model.OverrideEntry{Selector: e.Selector, Backend: e.Backend, Model: e.Model, Provider: e.Provider, Effort: e.Effort}
	}
	return model.OverridesFrom(out)
}

// runFallbackEntries adapts the launch's fallback chain onto
// model.FallbackEntry, so the wants derivation sees the operator's
// run-level `--fallback` alongside per-node fallbacks.
func runFallbackEntries(entries []runview.FallbackEntry) []model.FallbackEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]model.FallbackEntry, len(entries))
	for i, e := range entries {
		out[i] = model.FallbackEntry{Backend: e.Backend, Model: e.Model, Provider: e.Provider}
	}
	return out
}

// runFallbackEntriesFromRun is the resume-path twin.
func runFallbackEntriesFromRun(entries []store.RunFallbackEntry) []model.FallbackEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]model.FallbackEntry, len(entries))
	for i, e := range entries {
		out[i] = model.FallbackEntry{Backend: e.Backend, Model: e.Model, Provider: e.Provider}
	}
	return out
}

// launchVarsAsStrings is the screens' reading of the run document's stored
// inputs: the texts, kept as the launch wrote them. A stored value that is
// not a text is dropped — undecided for the screen that would resolve it —
// the conservative half of what the run document carries.
func launchVarsAsStrings(inputs map[string]any) map[string]string {
	if len(inputs) == 0 {
		return nil
	}
	out := make(map[string]string, len(inputs))
	for k, v := range inputs {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

// walkProviderSet is the WALK's vocabulary as the set EffectiveProviders
// takes — allKnownProviders, the gateway included. Every reading that decides
// what the run spends and who funds it reads it: the env-funded predicate,
// the allowlist gate, the attributed set the unfunded refusals name, the
// run-doc stamp's narrowing, the pinned set, the fine plan and the restore's
// last park point.
var walkProviderSet = model.KnownProviderSet()

// poolProviderSet is the POOL's vocabulary (model.KnownPoolProviderSet): the
// wants derivation resolves against it, so a hint outside it names a pin the
// pool cannot serve by name, and a gateway route — key-funded or not — names
// nothing the pool lends.
var poolProviderSet = model.KnownPoolProviderSet()

// policyProviders is the run's frozen allowlist (ADR-129 §5) exactly as
// the launch stamped it: nil when the launch carried no routing policy or
// the policy named no providers list — no allowlist is in force.
func policyProviders(policy *store.RunLLMRoutePolicy) []string {
	return policy.ProviderAllowlist()
}

// sortedForbiddenProviders renders a walk's Forbidden map in a
// deterministic order — the pruned providers by name — so a launch log and
// a preview never depend on map iteration for what they name.
func sortedForbiddenProviders(forbidden map[string][]string) []string {
	out := make([]string, 0, len(forbidden))
	for p := range forbidden {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// allowlistedPairs drops the policy pairs whose credential slot names a
// provider the tenant's allowlist excludes (ADR-129 §5): a pair outside it
// never becomes a ladder rung and the door never asks a donor for it — the
// walk pruned the provider, so the ladder must not re-arm it through the
// back door. Nil allowed keeps every pair; an unparseable pair is kept and
// dropped downstream, as before.
func allowlistedPairs(pairs []string, allowed map[string]bool) []string {
	if allowed == nil {
		return pairs
	}
	out := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		if _, c, err := llmroute.ParsePair(pair); err != nil || allowed[providerOfSlot(c)] {
			out = append(out, pair)
		}
	}
	return out
}

// wantsFor narrows the pool request to donations a run can actually spend,
// and returns the resolution it narrowed on for the log lines.
//
// A bot that pins `model: "anthropic/…"` has no use for a lent z.ai key:
// granting one would consume a unit of the donor's daily runs and hold a
// concurrency slot for a run that then fails at the first LLM call, and
// every retry would pick the same wrong donation. The narrowing is exact
// per provider because the delegates are: a `zai` hint spends a z.ai key
// and nothing else (no fall-through to the OAuth dir), `anthropic` spends
// the Anthropic key or the claude_code forfait.
//
// And it FAILS OPEN. A run that pins nothing takes the FULL order — claw
// substitutes the first available provider, so any donation serves it —
// and so does any run with ONE route the walk cannot resolve (no pin, an
// explicit "auto", a ${VAR} empty here, a name nobody knows, a
// model-answering node with no LLMFields): that route takes whatever the
// process holds, so narrowing on its pinned peers would drop the very
// donation it needs. A run whose cross-family reviewer pins openai but
// whose implementer pins nothing keeps the claude_code forfait in its
// wants, and a typo in a provider hint costs a Warn, never the pool tier.
//
// The walk reads the POOL's vocabulary, under which a gateway route names
// nothing — key-funded or not (RouteView.GatewayKeyFunded) — so a run whose
// EVERY route rides the gateway is not a run that "pins nothing": it asks
// for nothing at all (ADR-131 §5). Read through its empty provider list
// alone, it would take the full order and the pool would lend every slot to
// a run that spends none of them.
func wantsFor(view model.RouteView) ([]credpool.Credential, model.ProviderResolution) {
	res := model.EffectiveProviders(view, poolProviderSet)
	if res.OnlyEnvFunded() {
		return nil, res
	}
	if !res.NarrowSafe || len(res.Providers) == 0 {
		return poolWantOrder, res
	}
	pinned := make(map[string]bool, len(res.Providers))
	for _, p := range res.Providers {
		pinned[p] = true
	}
	out := make([]credpool.Credential, 0, len(poolWantOrder))
	for _, w := range poolWantOrder {
		if prov := providerOfWant(w); prov != "" && pinned[prov] {
			out = append(out, w)
		}
	}
	return out, res
}

// mayReadWireDefault reports whether some route of the run may spend prov's
// slot as the run's DEFAULT credential rather than as a key its hint or spec
// names — what the restore's last park point is for.
func mayReadWireDefault(view model.RouteView, prov secrets.Provider) bool {
	return readsWireDefault(model.EffectiveProviders(view, walkProviderSet), prov)
}

// readsWireDefault is mayReadWireDefault on a resolution already walked (the
// preview's). "No" is proven only on the anthropic wire, for a walk that
// resolved every route (model.ProviderResolution.AnthropicWireDefaultReads);
// every other answer is "yes".
func readsWireDefault(res model.ProviderResolution, prov secrets.Provider) bool {
	if secrets.WireFamily(string(prov)) != secrets.WireFamilyAnthropic || !res.NarrowSafe {
		return true
	}
	return slices.Contains(res.AnthropicWireDefaultReads, string(prov))
}

// withoutFundedProviders drops the wants whose provider a key sealed for its
// routes already funds. The pool lends to a run with nothing to spend, and a
// donation beside such a key would take its routes over — a default key comes
// before a pinned one — spending a stranger's donation where the run's own
// tier held a credential.
func withoutFundedProviders(wants []credpool.Credential, funded func(provider string) bool) []credpool.Credential {
	out := make([]credpool.Credential, 0, len(wants))
	for _, w := range wants {
		if prov := providerOfWant(w); prov != "" && funded(prov) {
			continue
		}
		out = append(out, w)
	}
	return out
}

// acquireFromPool asks the credential pool for a donor. Returns nil when no
// pool is wired, none serves this requester, or every donor is currently
// unavailable — all ordinary outcomes that must let the launch proceed
// exactly as it would have without a pool. Every abstention is logged Warn
// at the moment it becomes final: the run is about to spend someone else's
// credential (platform tier) or fail at the LLM call, both worth a line an
// operator can grep instead of half a day of investigation on a path that
// decides who pays (#654).
func (p *Publisher) acquireFromPool(ctx context.Context, runID, orgID, tenantID, ownerID, botID string, view model.RouteView, pinned map[secrets.Provider]string, busy busyProviders) (granted, released *credpool.Grant) {
	if p.credPool == nil {
		// No pool at all — a static configuration fact. Debug, not Warn:
		// pkg/log forwards Warn to the error tracker's breadcrumbs, and a
		// platform-funded deployment with no pool would emit one per
		// credential-less launch, forever. The definitive "no credential"
		// Warn at the end of resolveAndSealCredentials is the signal.
		p.logger.Debug("cloudpublisher: credential pool NOT CONSULTED for run %s — no pool broker wired (reason=%s)",
			runID, credpool.ReasonPoolDisabled)
		return nil, nil
	}
	// One walk per launch: the wants, the diagnostics and the consulted
	// line all read the same resolution.
	wants, res := wantsFor(view)
	// Deliberately NOT widened by a pinned family: this tier is the
	// MUTUALISED pool, and it grants ONE credential (want-major, the first
	// that admits). Widening it here is useless when the pool also holds
	// the routes' family (the route want comes first and the pin stays
	// unserved), and harmful when it holds only the pinned family: the
	// grant then skips the platform tier wholesale (ADR-131), orphaning
	// the family the routes spend. The pinned family is served by the
	// ATTACHED tier, which fills per slot.
	if len(res.Unknown) > 0 {
		// A pin nobody knows never narrows the request to nothing: the
		// walk widened to the full order instead. Name the pin — a typo
		// in `provider:` is worth one line, not a silently skipped tier.
		p.logger.Warn("cloudpublisher: credential pool asked for the FULL order for run %s — provider hint(s) match no known provider: %s (%s)",
			runID, strings.Join(res.Unknown, ","), providersSummary(res.Providers))
	}
	if asked := len(wants); asked > 0 {
		wants = withoutFundedProviders(wants, func(prov string) bool { return pinned[secrets.Provider(prov)] != "" })
		if len(wants) == 0 {
			p.logger.Info("cloudpublisher: credential pool NOT CONSULTED for run %s — every provider it would lend is already funded by a key sealed for the routes that name it (%s)",
				runID, providersSummary(res.Providers))
			return nil, nil
		}
	}
	if len(wants) == 0 && res.OnlyEnvFunded() {
		// Every route rides the gateway — a key the team holds, held out of
		// this bundle (a frozen pair order that predates it), or the pod's
		// own: nothing the pool lends serves it (ADR-131 §5).
		p.logger.Info("cloudpublisher: credential pool NOT CONSULTED for run %s — every model route rides the openai_compatible gateway, which no pool lends", runID)
		return nil, nil
	}
	if len(wants) == 0 {
		// Every route resolved to a KNOWN provider the pool never lends.
		// The want order covers every known provider today, so this is
		// the guard for a narrower order tomorrow, not a live path.
		p.logger.Warn("cloudpublisher: credential pool NOT CONSULTED for run %s — bot pins provider(s) no donation matches (%s)",
			runID, providersSummary(res.Providers))
		return nil, nil
	}
	// Trace the derived wants once per run — the pointer the incident
	// this fix serves (#668) asked for so an operator can see what the
	// resolver is asking on their behalf, not only what it got back.
	p.logger.Info("cloudpublisher: credential pool consulted for run %s — wants=%s (%s narrow_safe=%v)",
		runID, wantsSummary(wants), providersSummary(res.Providers), res.NarrowSafe)
	grant, released, err := p.acquireLent(ctx, credpool.Request{
		RunID:     runID,
		OrgID:     orgID,
		TenantID:  tenantID,
		UserID:    ownerID,
		BotID:     botID,
		Wants:     wants,
		AttemptID: uuid.NewString(),
	})
	if err != nil {
		var withheld *LentKeyWithheldError
		if errors.As(err, &withheld) {
			p.logger.Warn("cloudpublisher: credential pool declined run %s — %v", runID, err)
			return nil, released
		}
		// A typed abstention names the reason: distinguishing "the audience
		// refused me" from "every donor was cooling" is exactly the class
		// of ambiguity that turned a half-day of investigation into "the
		// pool answered nothing".
		var nd *credpool.NoDonorError
		if errors.As(err, &nd) {
			if nd.Reason == credpool.ReasonNoEnabledPool {
				// Static configuration, like the nil broker above.
				p.logger.Debug("cloudpublisher: credential pool NOT CONSULTED for run %s — no enabled pool (reason=%s)", runID, nd.Reason)
				return nil, nil
			}
			// A pool EXISTS and refused: which pools opened, how many
			// pledges of a wanted kind were walked, and what state held
			// each one out (paused / unhealthy / out_of_hours /
			// bot_filtered / cooling / exhausted / serving). An entry only
			// unavailable now is noted for the refusals (busy_entries.go).
			p.noteBusySkips(ctx, busy, "the credential pool's", true, nd, botID)
			p.logger.Warn("cloudpublisher: credential pool declined run %s — reason=%s pools_enabled=%d pools_admitted=%d pledges_considered=%d skips=%s wants=%s",
				runID, nd.Reason, nd.PoolsEnabled, nd.PoolsAdmitted, nd.PledgesConsidered, pledgeSkipSummary(nd.Skips), wantsSummary(wants))
			return nil, nil
		}
		if errors.Is(err, credpool.ErrNoDonor) {
			// A wrapper we did not recognise still counts as an abstention;
			// keep it visible instead of falling silently to the next tier.
			p.logger.Warn("cloudpublisher: credential pool declined run %s — %v", runID, err)
			return nil, nil
		}
		if errors.Is(err, credpool.ErrRunHeldElsewhere) {
			// The run id's open leases belong to another team: not this
			// caller's to supersede. Best-effort tier — the launch proceeds
			// on its own credentials, and the log names the refusal rather
			// than a store blip.
			p.logger.Warn("cloudpublisher: credential pool refused run %s — %v", runID, err)
			return nil, nil
		}
		// A store failure must not fail the launch: the pool is a
		// best-effort extra tier, and a run with no credential still
		// surfaces a legible error at the LLM call site.
		p.logger.Warn("cloudpublisher: credential pool lookup for run %s: %v", runID, err)
		return nil, nil
	}
	p.logger.Info("cloudpublisher: run %s runs on a pooled contributor credential (donor=%s %s allowance=$%.2f)",
		runID, grant.DonorID, grant.Credential, grant.RemainingUSD)
	return grant, nil
}

// wantsSummary renders a wants list for the abstention log — the field
// that answers "was this decision even made against the right set?".
func wantsSummary(wants []credpool.Credential) string {
	if len(wants) == 0 {
		return "<none>"
	}
	parts := make([]string, 0, len(wants))
	for _, w := range wants {
		parts = append(parts, string(w.Source)+":"+w.Ref)
	}
	return strings.Join(parts, ",")
}

// providersSummary renders a set of provider names for a log line.
// "<none>" when empty — the log stays readable when a walk found nothing.
func providersSummary(provs []string) string {
	if len(provs) == 0 {
		return "pinned=<none>"
	}
	return "pinned=" + strings.Join(provs, ",")
}

// pledgeSkipSummary renders the per-pledge decline states an abstention
// carries — `<pledge-id>:<status>` per donor, "<none>" when the walk
// considered nobody.
func pledgeSkipSummary(skips []credpool.PledgeSkip) string {
	if len(skips) == 0 {
		return "<none>"
	}
	parts := make([]string, 0, len(skips))
	for _, sk := range skips {
		parts = append(parts, sk.PledgeID+":"+string(sk.Status))
	}
	return strings.Join(parts, ",")
}

// logGrantedCredentials emits ONE INFO line per run listing which
// credential funded which slot at the end of resolveAndSealCredentials.
// Symmetric with the per-tier SKIPPED log lines the file already emits
// (a grant used to be silent — #659 pt 1), and the answer an operator
// needed to `grep run=<id>` for instead of `/proc/<pid>/environ` inside
// a pod (measured, 2026-09-03). The line carries the credential's
// TIER (byok / oauth-forfait / org / pool / platform), the slot name
// (provider or oauth kind), and the FINGERPRINT — never plaintext.
func logGrantedCredentials(logger *iterlog.Logger, runID string, bundle secrets.RunBundle, apiKeyFPs map[secrets.Provider]string, grant *credpool.Grant) {
	if logger == nil {
		return
	}
	parts := make([]string, 0, len(bundle.APIKeys)+len(bundle.OAuthCredentials))
	// API keys — the provenance maps tell apart the shared tiers
	// (deployment-wide fallback keys, the org's lent key) from tenant BYOK.
	for _, prov := range fundedAPIKeySlots(bundle) {
		tier := credentialTierForSlot(bundle, grant, string(prov), credpool.SourceAPIKey, store.CredentialTierBYOK)
		fp := apiKeyFPs[prov]
		if fp == "" {
			fp = "<unstamped>"
		}
		// A pinned key is named as such: it paid for part of the run, and an
		// operator reading this line to answer "which credential funded that
		// run?" must not have to infer why a fingerprint is there.
		if bundle.APIKeys[prov] == "" && bundle.PinnedAPIKeys[prov] != "" {
			parts = append(parts, fmt.Sprintf("%s(api_key:%s fp=%s pinned-routes-only)", tier, prov, fp))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s(api_key:%s fp=%s)", tier, prov, fp))
	}
	// OAuth-forfait — grant != nil means a donor's subscription came in
	// via the pool tier; the platform sentinel marks the deployment's own
	// fallback forfait, the org one the parent org's lent forfait;
	// otherwise it is a user-or-team connect.
	for _, kind := range []string{string(secrets.OAuthKindClaudeCode), string(secrets.OAuthKindCodex)} {
		if _, ok := bundle.OAuthCredentials[kind]; !ok {
			continue
		}
		tier := credentialTierForSlot(bundle, grant, kind, credpool.SourceOAuth, store.CredentialTierOAuthForfait)
		fp := bundle.OAuthFingerprints[kind]
		if fp == "" {
			fp = "<unstamped>"
		}
		parts = append(parts, fmt.Sprintf("%s(oauth:%s fp=%s)", tier, kind, fp))
	}
	if len(parts) == 0 {
		return
	}
	logger.Info("cloudpublisher: credentials GRANTED for run=%s — %s", runID, strings.Join(parts, ", "))
}

// credentialTierForSlot names which resolution tier filled one slot, in the
// publisher's own five-tier vocabulary (store.CredentialTier*).
//
// ONE function for the GRANTED log line and for the run document's
// CredentialTiers stamp. They answer the same question — the line is what an
// operator greps while the logs live, the stamp is what still answers once
// they have rotated — and two copies of this switch would disagree about the
// same run the day a sixth tier lands.
//
// own is the tier a slot falls to when no shared tier claimed it: the
// tenant's own key (byok) or the subscription it connected itself
// (oauth-forfait).
func credentialTierForSlot(bundle secrets.RunBundle, grant *credpool.Grant, slot string, poolSource credpool.CredentialSource, own string) string {
	switch {
	case grant != nil && grant.Source == poolSource && grant.Ref == slot:
		return store.CredentialTierPool
	case bundle.PlatformSourced[slot]:
		return store.CredentialTierPlatform
	case bundle.OrgSourced[slot]:
		return store.CredentialTierOrg
	}
	return own
}

// SubmitLaunch persists the run as queued in Mongo, then publishes
// the RunMessage to JetStream. The runner pool drains the queue and
// transitions queued → running on pickup.
//
// Tenant and owner identifiers are pulled from ctx (stamped by the
// server's auth middleware) and propagate to both the persisted Run
// document and the NATS message so the runner can verify isolation.

// doorServes adapts a bundle to the held-pair predicate the ladder block
// also uses: does the run's OWN credential set fund this policy slot?
//
// untrusted is the run's posture (store.RunTrust.AmbientLLMRefused), read the
// way fundedProviderSet reads it: under the untrusted posture a forfait funds
// nothing — it cannot cross the run's sandbox (ADR-162 decision 7) — so no
// forfait pair is held and the ladder lands no forfait rung on a fork run's
// program. Such a rung would carry no provider hint (a forfait slot has
// none) and a bare model, a route the walk cannot attribute: the fork run
// would be refused on a rung its runner never spends, with a remedy no
// routing override reaches.
func doorServes(bundle secrets.RunBundle, untrusted bool) func(_, credential string) bool {
	return func(_, credential string) bool {
		for prov := range bundle.APIKeys {
			if slotOfProvider(prov) == credential {
				return true
			}
		}
		for prov := range bundle.PinnedAPIKeys {
			if slotOfProvider(prov) == credential {
				return true
			}
		}
		if untrusted {
			return false
		}
		for kind := range bundle.OAuthCredentials {
			if slotOfKind(kind) == credential {
				return true
			}
		}
		return false
	}
}

// doorWantsFor derives the fallback door's wants — the ONE derivation the
// live consult and the preview share (they differ in the bundle they see:
// live post-resolution, preview metadata assuming materialization — that
// difference is the serves argument, never a second derivation). The
// missing pairs are the pair order's slots `serves` does not fund; a kind
// is asked for iff some node's rung CARRIES it after the REAL screen's
// every refusal (StageModel's mapping is one refusal of five, beside ask
// rules, tools inversion, session continuity, unresolvable tools and the
// sandboxed-codex refusal). The probe rungs it lands on wf are stripped
// before returning — no Policy-flagged fallback exists outside the real
// ladder block, so the strip restores the program byte-exactly, which is
// what lets a read-only preview run it.
//
// teamGateway is the run's content boundary (ADR-131 §4): the probe screens
// like the real ladder, so a kind only a node routed to the team's gateway
// would carry is never asked of a donor.
func doorWantsFor(routePolicy *store.RunLLMRoutePolicy, view model.RouteView, launchVars map[string]string, serves func(_, credential string) bool, teamGateway bool) (wants []credpool.Credential, unmapped []string, ok bool) {
	wf := view.Workflow
	// The tenant's allowlist (ADR-129 §5) bounds the door like every other
	// builder of rescue routes: a pair whose credential the list excludes
	// is never probed, never asked of a donor, never sealed.
	allowed := model.AllowedProviderSet(view.AllowedProviders)
	var missing []ir.PolicyLadderStage
	for _, pair := range routePolicy.PairOrder {
		h, c, err := llmroute.ParsePair(pair)
		if err != nil || serves(h, c) || (allowed != nil && !allowed[providerOfSlot(c)]) {
			continue
		}
		// The probe runs the SAME screen the real ladder block runs —
		// including the posture: the session-continuity refusal lifts only
		// for a stage carrying an active cross_harness, so a probe without
		// the field would refuse crossings the real screen lands, and the
		// door would never arm for exactly the posture slice 3 introduced.
		missing = append(missing, ir.PolicyLadderStage{Harness: h, Credential: c, On: routePolicy.Triggers, CrossHarness: routePolicy.CrossHarness})
	}
	if len(missing) == 0 {
		return nil, nil, false
	}
	// One probe PER missing stage: the rung the screen attaches carries the
	// derived PROVIDER hint, not the slot it came from, so reading the
	// attachment back cannot say WHICH stage landed. Per-stage probing can:
	// a stage is dispatchable iff its single-stage probe leaves a Policy
	// rung on some node, and the strip restores the program byte-exactly
	// between probes.
	// The workflow's own block, unfloored for the reason stated at the other
	// screen: a door probe is reachable from a credential preview that has
	// resolved no bot source, so there is no tier here to apply the #1959
	// floor with. Advisory; the runner decides.
	sandboxed := runtime.WorkflowSandboxActive(wf, "", "")
	landed := map[string]bool{}
	for _, st := range missing {
		_ = ir.ApplyPolicyLadder(wf, []ir.PolicyLadderStage{st}, sandboxed, launchVars, view.Overrides.LadderRoute, func(n ir.LLMNode) string {
			ov := view.Overrides.ForNode(n.NodeID(), n.NodeKind())
			return ov.Backend
		}, llmroute.ResolveClasses(routePolicy.ModelClasses), teamGateway)
		stripped := false
		for _, n := range wf.Nodes {
			agent, ok := n.(*ir.AgentNode)
			if !ok {
				continue
			}
			kept := agent.Fallbacks[:0]
			for _, fb := range agent.Fallbacks {
				if fb.Policy {
					stripped = true
					continue
				}
				kept = append(kept, fb)
			}
			agent.Fallbacks = kept
		}
		if stripped {
			landed[st.Credential] = true
		}
	}
	seen := map[string]bool{}
	for _, pair := range routePolicy.PairOrder {
		_, c, err := llmroute.ParsePair(pair)
		if err != nil || !landed[c] || seen[c] || (allowed != nil && !allowed[providerOfSlot(c)]) {
			continue
		}
		w, mapped := wantForSlot(c)
		if !mapped {
			// A slot the pool vocabulary cannot fund: its rungs stay
			// dropped (as they are today), named to the caller.
			unmapped = append(unmapped, c)
			continue
		}
		seen[c] = true
		wants = append(wants, w)
	}
	return wants, unmapped, len(wants) > 0
}

// acquireDoorGrant is the routing fallback door (ADR-121 § Delivery 2,
// slice 5): one donor-consented grant sealing a credential kind the run's
// OWN credential set lacks, so the policy ladder's rungs naming it
// materialize instead of dropping in silence. It runs AFTER the tier walk
// declined (wholeGrant == nil) and BEFORE HeldPairs reads the bundle, and
// never on the whole-bundle tier's own cases: an env-funded run acquires
// no LLM credential at all (#2038), and an EMPTY bundle belongs to the
// whole-bundle tier — the door widens a run that HAS its own money, it is
// not that tier's second chance.
//
// The wants come from the REAL screen run on the MISSING pairs (a kind is
// asked for iff some node's rung carries it after every refusal — the
// StageModel mapping is one refusal of five, beside ask rules, tools
// inversion, session continuity, unresolvable tools and the sandboxed
// codex refusal). The landed probe rungs are stripped before the real
// ladder block runs: no Policy-flagged fallback exists at this point, so
// stripping them all restores the pre-probe program exactly.
func (p *Publisher) acquireDoorGrant(
	ctx context.Context,
	runID, orgID, tenantID, ownerID, botID string,
	view model.RouteView,
	routePolicy *store.RunLLMRoutePolicy,
	launchVars map[string]string,
	bundle *secrets.RunBundle,
	wholeGrant *credpool.Grant,
	envFunded bool,
	sharedTiersBlocked bool,
	trust store.RunTrust,
	apiKeyFPs map[secrets.Provider]string,
	apiKeyIDs sealedKeyIDs,
	slotWants credSlotWants,
	sealable func(slot string) bool,
	teamGateway bool,
) (*credpool.Grant, *credpool.Grant) {
	if p.credPool == nil || routePolicy == nil || view.Workflow == nil || len(routePolicy.Triggers) == 0 || len(routePolicy.PairOrder) == 0 {
		return nil, nil
	}
	if sharedTiersBlocked {
		// D13 (a pool team) and llm_fallback=none: the pool tier itself is
		// skipped for these launches, and the door is the pool tier wearing
		// another coat — a donor's consent does not un-block the shared
		// tiers, and a sealed donation would both contradict the policy and
		// fund the pinned providers the strict refusal is there to name.
		return nil, nil
	}
	if wholeGrant != nil || envFunded || !holdsDefaultLLMCredential(*bundle) {
		return nil, nil
	}

	wants, unmapped, ok := doorWantsFor(routePolicy, view, launchVars, doorServes(*bundle, trust.AmbientLLMRefused()), teamGateway)
	if p.logger != nil {
		for _, slot := range unmapped {
			p.logger.Info("cloudpublisher: fallback door skips run %s — pair slot %q matches no pool credential kind", runID, slot)
		}
	}
	if !ok {
		return nil, nil
	}

	doorReq := credpool.Request{RunID: runID, OrgID: orgID, TenantID: tenantID, UserID: ownerID, BotID: botID, Wants: wants, FallbackOnly: true, AttemptID: uuid.NewString()}
	if ok, err := p.credPool.HasFallbackDonors(ctx, doorReq); err != nil || !ok {
		if p.logger != nil {
			p.logger.Info("cloudpublisher: fallback door NOT CONSULTED for run %s — no opted-in donor serves wants=%s (reason=%v)", runID, wantsSummary(doorReq.Wants), err)
		}
		return nil, nil
	}
	if p.logger != nil {
		p.logger.Info("cloudpublisher: fallback door consulted for run %s — wants=%s (donor-consented only)", runID, wantsSummary(doorReq.Wants))
	}
	grant, released, err := p.acquireLent(ctx, doorReq)
	if err != nil {
		var withheld *LentKeyWithheldError
		if errors.As(err, &withheld) {
			if p.logger != nil {
				p.logger.Warn("cloudpublisher: fallback door declined for run %s — %v", runID, err)
			}
			return nil, released
		}
		var nd *credpool.NoDonorError
		if errors.As(err, &nd) {
			if p.logger != nil {
				p.logger.Warn("cloudpublisher: fallback door declined for run %s — reason=%s pledges_considered=%d skips=%s wants=%s",
					runID, nd.Reason, nd.PledgesConsidered, pledgeSkipSummary(nd.Skips), wantsSummary(doorReq.Wants))
			}
			return nil, nil
		}
		if p.logger != nil {
			p.logger.Warn("cloudpublisher: fallback door failed for run %s: %v", runID, err)
		}
		return nil, nil
	}
	// Seal — the whole-bundle path's mechanics, so the runner cannot tell
	// a door donation from any other pool-funded slot. The whitelist never
	// refuses here (a ladder slot is a pair-order slot by construction);
	// kept as the belt.
	// Only a SEALED grant is the run's: an unsealed one — its slot refused
	// by the whitelist, or a gateway key the pool never lends — is released
	// and not returned, or the lease would outlive a credential the run
	// never carried (see the pool lane).
	sealed := false
	switch grant.Source {
	case credpool.SourceOAuth:
		if sealable(slotOfKind(grant.Ref)) {
			setOAuthCredential(bundle, grant.Ref, grant.Payload, grant.Fingerprint, grant.RecordID, grant.RecordConnectedAt)
			bundle.PoolSourced[grant.Ref] = true
			sealed = true
		}
	case credpool.SourceAPIKey:
		prov := secrets.Provider(grant.Ref)
		if prov == secrets.ProviderOpenAICompatible {
			if p.logger != nil {
				p.logger.Warn("cloudpublisher: run %s — fallback door grant for an openai_compatible key REFUSED: a gateway key is never lent; the lease is released", runID)
			}
		} else if sealable(slotOfProvider(prov)) {
			fp := grant.Fingerprint
			if fp == "" {
				fp = secrets.APIKeyFingerprint(prov, string(grant.Payload), "")
			}
			setAPIKey(bundle, prov, string(grant.Payload), "", fp, false)
			noteSealedAPIKey(apiKeyFPs, apiKeyIDs, slotWants, prov, sealedKey{id: grant.KeyID, fingerprint: fp, max: grant.KeyMaxConcurrentRuns, name: grant.KeyName})
			bundle.PoolSourced[string(prov)] = true
			sealed = true
		}
	}
	if !sealed {
		if p.logger != nil {
			p.logger.Info("cloudpublisher: fallback door grant %s for run %s not sealed: lease released", grant.String(), runID)
		}
		p.credPool.ReleaseGrant(ctx, grant)
		return nil, grant
	}
	if p.logger != nil {
		p.logger.Info("cloudpublisher: fallback door granted for run %s — %s (donor %s); the granted kind's rungs materialize with the held pairs",
			runID, grant.String(), grant.DonorID)
	}
	return grant, nil
}

func (p *Publisher) SubmitLaunch(ctx context.Context, runID string, spec runview.LaunchSpec, wf *ir.Workflow, cs *runview.CompiledSource) (sub runview.LaunchSubmission, retErr error) {
	// 1. Build the run doc (status=queued + workflow_hash + file_path so
	//    List endpoints see it instantly and Resume can reload the
	//    workflow). It is PERSISTED only once everything the queue message
	//    needs has resolved — see the choke point before SaveRun.
	var hash string
	// The text of what was compiled, stamped HERE because nothing downstream
	// can: the queue message carries the IR and the identity hash, never the
	// files, so the runner's engine records nothing and leaves whatever this
	// document already holds (engine_run.go writes the pair only when it has
	// one). Same helper as a local launch, so the 1 MiB cap and the main-first
	// ordering are one rule rather than two.
	var srcText string
	var srcFiles []store.WorkflowSourceFile
	if cs != nil {
		hash = cs.Hash
		srcText, srcFiles = runtime.RecordedSourcesOf(cs.Main, cs.Files)
	}
	now := time.Now().UTC()
	tenantID, _ := store.TenantFromContext(ctx)
	ownerID, _ := store.OwnerFromContext(ctx)
	// A keyed submission is judged again HERE, at the persistence point
	// (runview/submission.go): the service read the run before compiling, and
	// a runner may have claimed it since. A run still queued by the launch
	// path's own attempt is completed as a new attempt — the save below
	// replaces it under compare-and-swap on the version read here, so a claim
	// or a flip landing in between refuses the save instead of being
	// overwritten.
	prior, err := p.priorSubmission(ctx, runID, tenantID, spec.SubmissionKey)
	if err != nil {
		return runview.LaunchSubmission{}, err
	}
	if prior != nil && prior.acknowledged {
		return runview.LaunchSubmission{Status: prior.run.Status, FailureCode: prior.run.FailureCode, AlreadySubmitted: true}, nil
	}
	// One inputs map shared by the run doc and the RunMessage, so the
	// credential-derived topology injection below reaches both carriers.
	inputs := varsAsAny(spec.Vars)
	// The #1757 input check, cloud side: refused HERE, synchronously —
	// before a run doc is persisted or anything is queued — so the
	// operator's 202 is never a lie about a run that would only fail (or
	// worse, run on defaults) at runner pickup. The runner re-applies the
	// check on its side; spec.AllowUnknownInputs is the operator's opt-out
	// (--allow-unknown-inputs, the dispatcher's warn-and-proceed contract).
	// The engine-injected names are carved out (#2416): a provision's
	// stamped ITERION_* dials are answered by the engine's expansion,
	// not by a DSL var — refusing them refused every API launch of a
	// provisioned bot.
	if unknown := ir.UnknownInputNames(wf, inputs); len(unknown) > 0 && !spec.AllowUnknownInputs {
		if _, refused := platformcfg.SplitEngineInjectedInputs(unknown); len(refused) > 0 {
			return runview.LaunchSubmission{}, fmt.Errorf("launch input %s names no var of the workflow (declared: %s)",
				strings.Join(refused, ", "), strings.Join(ir.DeclaredVarNames(wf), ", "))
		}
	}
	// The team's pool mapping, resolved BEFORE anything persists: the run
	// document freezes it (a later re-mapping must not move this run), and
	// a mapped team whose pool dispatch is not wired yet is refused here —
	// synchronously, so the operator's 202 is never a lie about a run that
	// would only fail at runner pickup. An identity-store error refuses the
	// launch too: an unknown mapping must fail closed, not land on the
	// shared pool.
	// An untrusted launch executes on the pool its fork lane names instead
	// (ADR-162 Q3, decision 10) — refused, typed, when it names none or one
	// the team's mapping or another team's sovereignty forbids.
	runnerPool, err := p.launchRunnerPool(ctx, tenantID, spec.Trust, spec.ForkLanePool)
	if err != nil {
		return runview.LaunchSubmission{}, err
	}
	if runnerPool != "" {
		if err := p.routesForTrust(ctx, runnerPool, spec.Trust); err != nil {
			return runview.LaunchSubmission{}, err
		}
	}
	if runnerPool != "" && !queue.ValidPoolName(runnerPool) {
		return runview.LaunchSubmission{}, fmt.Errorf("team %s is mapped to runner pool %q: invalid pool name (want 1–31 chars [a-z0-9-], starting alphanumeric)", tenantID, runnerPool)
	}
	r := &store.Run{
		FormatVersion: store.RunFormatVersion,
		ID:            runID,
		WorkflowName:  wf.Name,
		WorkflowHash:  hash,
		// What `rewind --auto` diffs the current file against to name the
		// changed node. Empty when the compile busted the cap: that costs the
		// run auto-targetability and nothing else.
		WorkflowSource:  srcText,
		WorkflowSources: srcFiles,
		// The build that RESOLVED and COMPILED this workflow. A local
		// launch gets it from CreateRun; the cloud path builds its own doc
		// and never stamped it, so every queued run carried an empty
		// iterion_version — on the one path where launcher and runner are
		// separate deployments that move independently, and where the IR
		// one compiles has to load on the other.
		IterionVersion:    appinfo.FullVersion(),
		FilePath:          spec.FilePath,
		Status:            store.RunStatusQueued,
		Inputs:            inputs,
		CreatedAt:         now,
		UpdatedAt:         now,
		QueuedAt:          &now,
		TenantID:          tenantID,
		OwnerID:           ownerID,
		RunnerPool:        runnerPool,
		RepoURL:           spec.RepoURL,
		RepoSHA:           spec.RepoRef,
		Trust:             spec.Trust,
		RepoSHAExpected:   spec.RepoSHAExpected,
		ForkAuthorSubject: spec.ForkAuthorSubject,
		ProjectPath:       spec.ProjectPath,
		BotID:             spec.BotID,
		BotSourceTenant:   botSourceTenantOf(spec.BotBundle),
		// The tier the launch resolver actually served, in its own field:
		// BotSourceTenant is empty for a baked bundle AND for a run that
		// resolved no bot, so it cannot say which of the two happened.
		BotSourceTier:   spec.BotSourceTier,
		BotOrigin:       spec.BotOrigin,
		Delegation:      spec.Delegation,
		KeyOverrides:    spec.KeyOverrides,
		SecretOverrides: spec.SecretOverrides,
		// The override is authoritative run intent, not display metadata: the
		// resume publisher replays it onto every later queue attempt.
		PermissionOverride: spec.Permission,
		PermissionMode:     spec.Permission,
		// Same doctrine for the codemode launch choice (ADR-165): stamped so
		// every later resume — the studio's answers, the retry sweeper,
		// surfaces that cannot re-state an override — replays the launch's
		// decision instead of falling back to the authored DSL.
		CodemodeOverride:       spec.Codemode,
		CodemodeBoundsOverride: spec.CodemodeBounds,
		// Same display parity a local launch gets from the engine: the
		// studio Overview reads the pins from the run doc, and the resume
		// path replays them onto its RunMessage from here.
		ModelOverrides: runModelOverrides(spec.ModelOverrides),
		// The launch's raw rows, before the policy folded in: what every
		// subbot child of the run's tree folds again for its own bot (the
		// runner reads them off this document). Never re-derived on resume.
		LaunchModelOverrides: runModelOverrides(spec.LaunchModelOverrides),
		// Cap. 3 sharding fields — propagate to the persisted Run so
		// studio surfaces can render the parent/child relationship,
		// and onto the published RunMessage below so the runner pod
		// that claims this work knows its place in the shard set.
		ParentRunID:        spec.ParentRunID,
		ParentNodeID:       spec.ParentNodeID,
		ShardIndex:         spec.ShardIndex,
		ShardCount:         spec.ShardCount,
		ShardLabel:         spec.ShardLabel,
		CallbackURL:        spec.CallbackURL,
		CallbackToken:      spec.CallbackToken,
		CallbackAnswerNode: spec.CallbackAnswerNode,
		// The launch-frozen outcome contract, same replay-from-the-doc
		// doctrine: consumers read it from the run, never from a
		// mutable setting.
		RoutingPolicy: spec.RoutingPolicy,
		// The run-level fallback chain, same doctrine: stamped raw so the
		// resume path replays it, and mirrored onto the RunMessage below
		// so the claiming runner applies it.
		Fallback: runFallbackOf(spec.Fallback),
		// The raw budget ask, same doctrine as the model pins above: the
		// run doc is the single source the resume path replays from. The
		// clamped/effective figure is NOT what is stamped — the resume
		// re-clamps against its own grant.
		BudgetOverrides: runtime.RunBudgetOverridesOf(spec.Budget),
	}
	if r.PermissionMode == "" {
		r.PermissionMode = wf.Permission
	}
	if spec.SubmissionKey != "" {
		// The attempt this launch queues, recorded so a later submission of
		// the key can tell it from any re-queue (runview.QueuedBySubmission).
		attempt := now
		r.SubmissionAttemptAt = &attempt
	}
	if prior != nil {
		// Completing: the same row at the version read, created when it was,
		// queued NOW. The new queued_at is what retires the first attempt: a
		// runner claims a queued run only for a delivery published at or
		// after its queued_at (ClaimQueuedRunIfAttempt), so a first
		// publication that did land can no longer claim it.
		r.CASVersion = prior.run.CASVersion
		r.CreatedAt = prior.run.CreatedAt
	}
	// Resolve the same versioned context the local launch authority stamps.
	// The default policy is THIS process's rollout mode — the process floor,
	// capped per tenant by the legacy exemption list — the same resolution
	// every other launch surface applies; a policy declared on the launch
	// spec keeps winning (ResolveExecutionContext fills only an empty one).
	// It is persisted before the queued row is published so admission on the
	// runner and diagnostics on the server read one contract.
	resolvedContext, contextErr := runview.ResolveExecutionContext(ctx, p.store, runID, spec, wf, hash, reliability.ContextPolicyForTenant(tenantID), "")
	if contextErr != nil {
		return sub, contextErr
	}
	r.ExecutionContext = resolvedContext
	r.ExecutionContext.LaunchSurface = "cloudpublisher"
	// Typed provenance (schedule / dispatcher / trigger spine). The queued
	// doc is the ONLY carrier: the RunMessage has no source field, and the
	// runner's engine only stamps run.Source when it was given one, so a
	// value lost here is lost for good — taking the run's source_kind back
	// to "manual" and blinding the overlap gate, which counts a schedule's
	// live runs through source.schedule_id.
	if spec.SourceRef != nil {
		src := *spec.SourceRef // copy: never share the caller's pointer
		r.Source = &src
	}
	// Same "the queued doc is the only carrier" reasoning as Source above:
	// the RunMessage has no retry field, and the launch site is the only
	// place that could see every layer of the policy. A value lost here
	// leaves the runner falling back to defaults for a run whose owner
	// asked for something else.
	if spec.RetryPolicy != nil {
		rp := *spec.RetryPolicy // copy: never share the caller's pointer
		r.RetryPolicy = &rp
	}
	// The adaptive-routing policy rides the same carrier for the same
	// reason (the RunMessage has no routing field, the launch site is the
	// only place that sees every level, and the resolved pair plus its
	// provenance is the audit line the policy owes).
	if spec.LLMRoutePolicy != nil {
		lp := *spec.LLMRoutePolicy // copy: never share the caller's pointer
		r.LLMRoutePolicy = &lp
	}
	// The pool attachment rides the same carrier (ADR-164): the resume
	// replays the frozen pool even after a detach, and the disabled answer
	// (empty PoolID) stamps too — a level's opt-out must not vanish.
	if spec.PoolAttachment != nil {
		pa := *spec.PoolAttachment // copy: never share the caller's pointer
		r.PoolAttachment = &pa
	}
	// 1b. Resolve BYOK credentials and seal them under a fresh
	//     secrets_ref. Empty ref means "no team-scoped credentials
	//     configured" — the runner falls back to env. This runs BEFORE the
	//     run record is persisted so a required-secret launch failure leaves
	//     NO run record behind (never a stray queued/running run for a launch
	//     that could not resolve its mandatory credentials).
	orgID, err := p.spendOrgIDForTeam(ctx, tenantID)
	if err != nil {
		return runview.LaunchSubmission{}, err
	}
	// The run policy rides the queued doc like the retry and routing
	// policies above: resolved here, where the org is known, and read by
	// the runner from the document it loads (ADR-183's warm window).
	if p.runPolicyEffective != nil {
		r.RunPolicy = p.runPolicyEffective(ctx, orgID, tenantID, spec.BotID)
	}
	// The pinned set is derived ONCE, here, and stamped on the document
	// before it is persisted: every later resolution of this run (every
	// resume) replays it from the doc instead of re-reading a source that
	// may have moved. Same doctrine as the model pins and the fallback
	// chain above. The launch view reads the run's vars by provenance
	// (RouteViewForLaunch): declared defaults narrow the gate, launch
	// values only where the lane pinned them (spec.TrustedVarNames), a
	// late name leaves the route undecided (ADR-129 §4).
	launchOverrides := buildModelOverrides(spec.ModelOverrides)
	launchFallbacks := runFallbackEntries(spec.Fallback)
	launchView := model.RouteViewForLaunch(wf, launchOverrides, launchFallbacks, spec.Vars, spec.TrustedVarNames)
	// The allowlist rides the view the stamp reads: a pruned rescue provider
	// is not this run's spend, so the launch-frozen stamp names only the
	// routes the tenant allows (ADR-129 §5). resolveAndSealCredentials
	// re-derives it from the same frozen policy for its own walks.
	launchView.AllowedProviders = policyProviders(spec.LLMRoutePolicy)
	r.PinnedProviders = derivePinnedProviders(launchView)
	// The repository this launch serves rides the context into the walk:
	// a key restricted to repositories is spent only for one of them.
	ctx = secrets.WithLaunchRepo(ctx, spec.ProjectPath)
	creds, err := p.resolveAndSealCredentials(ctx, runID, orgID, tenantID, ownerID, spec.BotID, runnerPool, wf, spec.KeyOverrides, spec.SecretOverrides, launchView, spec.Vars, spec.Trust, r.PinnedProviders, spec.LLMRoutePolicy, spec.PoolAttachment, boundaryDerived)
	// A donor's admission is consumed the moment it is granted. Armed BEFORE
	// the error check: resolveAndSealCredentials can fail AFTER acquiring —
	// sealing the bundle, persisting it — and still returns the grant. Every
	// exit below is a launch that will never happen, so it must be returned,
	// or one Mongo write blip spends a contributor's daily quota and holds
	// their concurrency slot for the lease's whole 12h life, on a run that
	// never ran.
	launched := false
	if creds.grant != nil {
		defer func() {
			if !launched {
				p.credPool.ReleaseGrant(ctx, creds.grant)
			}
		}()
	}
	// The per-slot attached tier seals BEYOND the first grant (ADR-164):
	// every additional sealed slot releases under the same !launched
	// condition, or its lease holds the donor's slot for the whole TTL on
	// a run that never ran (the failure mode the arming comment names).
	for gi, g := range creds.grants {
		if gi == 0 || g == nil {
			continue // grant (the first) is released above
		}
		g2 := g
		defer func() {
			if !launched {
				p.credPool.ReleaseGrant(ctx, g2)
			}
		}()
	}
	if creds.doorGrant != nil {
		defer func() {
			if !launched {
				p.credPool.ReleaseGrant(ctx, creds.doorGrant)
			}
		}()
	}
	if err != nil {
		return runview.LaunchSubmission{}, err
	}
	// The sealed credentials' audit identities ride the run document's
	// single SaveRun below (never secrets): the per-key concurrency meter
	// counts alive runs by them. Assigned on the in-memory doc rather
	// than patched afterwards — at this point the document does NOT
	// exist yet (the launch's one persist comes later), and a patch here
	// would be a warn-and-lose no-op that leaves the ceiling blind to
	// every launched run.
	creds.applyTo(r)

	// A run served by the pool may not spend more than what remains of its
	// donor's allowance. This is the enforcement: the engine stops the run
	// on its own cost budget, instead of the overspend being discovered
	// after the fact when the donor is already out of pocket.
	budget := clampBudgetToGrant(spec.Budget, wf, creds.grant, 0, p.logger, runID, creds.grants...)

	// Resolve the review mode on EVERY lane, credential or not: it reads no
	// credential since ADR-169, so the empty-bundle exception below — which
	// exists because plan_review and llm_families are facts about
	// credentials this publisher cannot see — does not apply to it.
	// Skipping it let a frozen `mono` reach the bot's enum gate (a refusal)
	// and a `dual` reach its guards as an unknown value (a paired review
	// silently downgraded to single).
	if _, declares := wf.Vars[reviewtopology.VarReviewMode]; declares {
		if inputs == nil {
			inputs = map[string]any{}
			r.Inputs = inputs
		}
		if mode, injected := reviewtopology.InjectReviewModeIfDeclared(wf, inputs, spec.ReviewMode); injected {
			p.logger.Info("cloudpublisher: run %s review topology: %s", runID, mode)
		}
	}
	// The two injections that READ the bundle — plan_review and
	// llm_families — only when it resolved at least one participating
	// credential: an empty set means the run rides the runner's env
	// fallback, which is unknowable here, and the bots' own defaults must
	// survive untouched rather than be resolved from a false "no
	// credentials" premise.
	if len(creds.families.Families()) > 0 {
		if inputs == nil {
			inputs = map[string]any{}
			r.Inputs = inputs
		}
		if inj := reviewtopology.InjectDerivedIfDeclared(wf, inputs, creds.families); inj.Summary() != "" {
			p.logger.Info("cloudpublisher: run %s %s", runID, inj.Summary())
		}
	}

	// The var constraints, judged on the values the RunMessage carries —
	// the injection above applied — before a row exists or anything is
	// queued: a value outside its `[enum: …]` or `[matching: …]` is refused
	// on the request, not by the runner pod after the operator has gone. The
	// runner's engine judges them again, and alone judges a value only its
	// environment can read.
	if err := runview.GateLaunchVars(wf, inputs); err != nil {
		return runview.LaunchSubmission{}, err
	}

	// 2. Resolve what the RunMessage carries BEFORE the run row exists, so a
	//    failure here leaves no row at all. We marshal the AST inline;
	//    p.publish then offloads it out-of-band via an IRRef (T-42) if it
	//    would exceed the NATS max_payload. The runner side re-parses +
	//    re-compiles, so the wire payload is the AST File, not the compiled
	//    IR.
	body, err := marshalAttemptIR(wf, spec.FilePath, spec.Source, spec.BundleDir)
	if err != nil {
		return runview.LaunchSubmission{}, err
	}
	// Plugin/library skills resolved HERE, from this instance's iterion home:
	// the runner pod's is empty, so an operator-installed plugin's skill would
	// otherwise never reach the workspace (see resolveContributions).
	contributions, err := resolveContributionsFor(ctx, wf, "", tenantID, runID, p.pluginSources, p.logger)
	if err != nil {
		return runview.LaunchSubmission{}, err
	}

	// 3. Persist the run — a single SaveRun (upsert). From here on a row
	//    exists, and every exit that is not a successful publish must leave
	//    it TERMINAL, in this one place: a `queued` row that no queue message
	//    backs is a run nothing will ever claim, sitting in every list as
	//    waiting (93 of them accumulated in one incident, one per failed
	//    webhook launch). The row is kept, not deleted — `failed` with the
	//    launch error is what the studio, the gate reconciler and an
	//    operator can act on; a vanished row explains nothing. Cancel-immune
	//    ctx: a launch failed BY request cancellation must not also doom the
	//    rollback.
	persisted := false
	parked := false
	// launchStatus is the status the one persist below writes — queued, or
	// failed_resumable for a park — and the only status the rollback ends.
	var launchStatus store.RunStatus
	// heldSlots are the credential slots this launch's admission holds
	// (cred_slots.go), set once it is granted. Given back by the rollback
	// below ONLY when the launch provably never handed the run on: no row
	// persisted (the publish follows the persist, so no message either), or
	// a row the rollback itself ended. A publish can report an error after
	// its message landed — an ack timeout, a context cancelled past the
	// send — and a runner may claim and execute that attempt; a slot given
	// back under a run that runs lets the next admission take it, the cap
	// exceeded by one until the run ends. Kept, the slots follow the run
	// document like any holder's (store.CredSlotHolderStale).
	var heldSlots []heldCredSlot
	defer func() {
		if launched || parked {
			return
		}
		if !persisted {
			p.releaseCredSlots(ctx, runID, heldSlots)
			return
		}
		cause := "launch failed before its queue message was published"
		if retErr != nil {
			cause = retErr.Error()
		}
		rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer rbCancel()
		// Conditional on the status this launch persisted, like the resume's
		// rollback: a runner that claimed a message the publish reported as
		// failed owns the run, and a row marked failed under it would read
		// as a run that never left its launch path while it executes — and
		// hand its slot to the next refusal's reconcile.
		ended, uerr := store.FailRunAtLaunchIf(rbCtx, p.store, runID, cause, launchStatus)
		switch {
		case ended:
			// Ended, its timeline aside: no executor will run this row.
			p.releaseCredSlots(rbCtx, runID, heldSlots)
			if uerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("cloudpublisher: run %s marked failed after launch failure: %w", runID, uerr))
			}
		case uerr != nil:
			retErr = errors.Join(retErr, fmt.Errorf("cloudpublisher: mark run %s failed after launch failure (run may be stuck %s): %w", runID, launchStatus, uerr))
		default:
			p.logger.Warn("cloudpublisher: run %s: the launch failed (%s) but the row is no longer %s — a runner claimed the attempt whose publish reported the failure, or the run moved on; the run and its credential slots are left to it", runID, cause, launchStatus)
		}
	}()
	// 2b. The HARD per-key concurrency cap, after the key is chosen and
	//     before anything is persisted or published (cred_slots.go): one
	//     atomic reservation per capped key the stamp names. A full key
	//     PARKS the launch — the row is written failed_resumable with its
	//     retry armed, and nothing is queued — rather than refusing it: a
	//     webhook delivery has nobody to click again. A store error refuses
	//     the launch, never admits it.
	held, refusal, err := p.admitCredSlots(ctx, runID, creds.credSlots)
	if err != nil {
		return runview.LaunchSubmission{}, err
	}
	heldSlots = held
	// One read of the durable retry for the park's words and its arming,
	// so the row never promises a wake the store cannot arm.
	retryStore := store.AsRunRetryStore(p.store)
	// A store that hosts the capacity park writes the parked launch and its
	// armed retry in the one persist: no reader ever sees the park without
	// its retry, and no failure between two writes strands it.
	parker := store.AsCapacityParker(p.store)
	save := p.store.SaveRun
	if refusal != nil {
		parkRunOnCredSlot(r, refusal, retryStore)
		if parker != nil {
			park := launchCapacityPark(r, refusal)
			save = func(ctx context.Context, r *store.Run) error { return parker.SaveParkedLaunchRun(ctx, r, park) }
		}
	}
	launchStatus = r.Status
	// PersistLaunchRun, not a PersistLaunch closure over r: a scheduler's
	// guard runs this write in a transaction the driver replays, and SaveRun
	// advances r.CASVersion in place — so the replay has to start from the
	// run as it stood before the first attempt, or it offers a version the
	// rolled-back document never reached and refuses the launch.
	if err := store.PersistLaunchRun(ctx, r, save); err != nil {
		return runview.LaunchSubmission{}, fmt.Errorf("cloudpublisher: save run: %w", err)
	}
	persisted = true

	// The staged uploads the launch names are promoted HERE, once the row
	// exists and before the run is handed on — to the queue message, or to
	// the park: the runner pod has no staging area to promote from, a run
	// queued without its attachments would start without them in silence,
	// and a parked run's resume — the retry sweeper's, minutes to hours
	// later, when staging may be reaped — reads the attachments off the run
	// document alone. A promotion that fails fails the launch, and the
	// rollback above marks the row LAUNCH_FAILED with its cause — a parked
	// row too, before any retry is armed on it.
	if err := runview.PromoteForHandoff(ctx, runID, spec.AttachmentPromote); err != nil {
		return runview.LaunchSubmission{}, fmt.Errorf("cloudpublisher: %w", err)
	}

	if refusal != nil {
		if parker == nil {
			// A parked row nothing wakes is a stuck run: an arming that fails
			// leaves the deferred choke point above to mark the row
			// LAUNCH_FAILED, which the caller re-does.
			if err := p.armCredSlotRetry(ctx, retryStore, r, refusal); err != nil {
				return runview.LaunchSubmission{}, err
			}
		} else {
			p.logger.Warn("cloudpublisher: run %s PARKED — %v; retry armed with the park, then asked again every %s until a slot frees or the run's max_wait passes", r.ID, refusal, CredSlotProbeInterval)
		}
		parked = true
		if p.metrics != nil {
			p.metrics.RunsCreatedTotal.WithLabelValues(string(store.RunStatusFailedResumable)).Inc()
		}
		return runview.LaunchSubmission{Status: store.RunStatusFailedResumable, FailureCode: store.FailureCredSlotWait}, nil
	}

	// C3 (ADR-167): the slots are re-asserted right before the message is
	// published — a launch that stalled between its admission and here past
	// the ledger's grace may have lost one, or had it adopted. One gone and
	// none free parks the persisted run instead of publishing it.
	reasserted, lostSlot, err := p.reassertLaunchSlots(ctx, runID, heldSlots)
	heldSlots = reasserted
	if err != nil {
		return runview.LaunchSubmission{}, err
	}
	if lostSlot != nil {
		if err := p.parkQueuedLaunch(ctx, r, lostSlot); err != nil {
			return runview.LaunchSubmission{}, err
		}
		parked = true
		if p.metrics != nil {
			p.metrics.RunsCreatedTotal.WithLabelValues(string(store.RunStatusFailedResumable)).Inc()
		}
		return runview.LaunchSubmission{Status: store.RunStatusFailedResumable, FailureCode: store.FailureCredSlotWait}, nil
	}

	msg := &queue.RunMessage{
		V:                  queue.SchemaVersion,
		Contributions:      contributions,
		RunID:              runID,
		WorkflowName:       wf.Name,
		WorkflowHash:       hash,
		ExecutionContext:   r.ExecutionContext.Clone(),
		IRCompiled:         body,
		Vars:               inputs,
		AllowUnknownInputs: spec.AllowUnknownInputs,
		SecretsRef:         creds.secretsRef,
		BundleDEK:          creds.dek,
		// The stored-bundle ref THREADED from the launch surface's own
		// resolution (never re-fetched here — a push racing the launch must
		// not pair this compile's IR with newer resources). The runner
		// rebuilds the bundle from the store and verifies the version.
		BotBundle:       queueBotBundleRef(spec.BotBundle),
		SandboxImage:    p.effectiveSandboxImage(ctx),
		AutoMemory:      spec.AutoMemory,
		AmbientContext:  spec.AmbientContext,
		Codemode:        spec.Codemode,
		CodemodeBounds:  spec.CodemodeBounds,
		LoopBudgetGuard: spec.LoopBudgetGuard,
		Supervisors:     spec.Supervisors,
		Permission:      spec.Permission,
		BackendConfig:   queue.BackendConfig{Default: queue.BackendClaw},
		PoolGrantless:   creds.poolLease() == nil,
		PoolAttemptID:   creds.poolAttemptID(),
		PublishedAtRFC:  publishInstant(time.Now().UTC(), *r.QueuedAt, creds.poolLease()).Format(time.RFC3339Nano),
		TenantID:        tenantID,
		OrgID:           orgID,
		OwnerID:         ownerID,
		RunnerPool:      runnerPool,
		// The frozen gateway stamp mirrors the document it was frozen on —
		// never re-derived on the wire path. Nil until the producer lands;
		// a nil pointer serialises as absent.
		ContentBoundary: r.ContentBoundary,
		// The fine plan rides beside the credentials it names (#2288): the
		// runner's fine spend table keys in the lease's fingerprint space
		// through it. Nil on a run no lease serves.
		CredPlan: creds.plan,
		// What this launch's admission reserved, by the identity of each
		// entry (ADR-167): the runner re-asserts them on a redelivery.
		Capacity: capacityHoldsOf(heldSlots),
		// Cap. 3 sharding: when this run is a child shard, the runner
		// pod that picks it up sees its place in the set so the studio
		// can group siblings and so a future event-based aggregator
		// can correlate completions.
		ParentRunID:        spec.ParentRunID,
		ShardIndex:         spec.ShardIndex,
		ShardCount:         spec.ShardCount,
		ShardLabel:         spec.ShardLabel,
		CallbackURL:        spec.CallbackURL,
		CallbackToken:      spec.CallbackToken,
		CallbackAnswerNode: spec.CallbackAnswerNode,
		// Repo to clone before sandboxing (webhook-launched runs have no
		// operator checkout). RepoRef carries a branch or sha. ProjectPath
		// is NOT on the wire — the runner clones from RepoURL and the
		// persisted run doc is the authoritative carrier of the slug.
		RepoURL: spec.RepoURL,
		RepoSHA: spec.RepoRef,
		// Trust and the admitted commit ride the wire as well as the
		// document: the runner compares before it has any reason to read
		// the document, and a comparison that needs a second store round
		// trip is one a degraded store turns off. The fork author's
		// metering subject rides with them (decision 5's second charge):
		// the runner's recordOrgSpend reads it where spend is measured,
		// not from the document a failed run may never have loaded.
		Trust:             spec.Trust,
		RepoSHAExpected:   spec.RepoSHAExpected,
		ForkAuthorSubject: spec.ForkAuthorSubject,
		BotID:             spec.BotID,
		// The resolved source's tier rides the wire beside BotID (#1959):
		// the runner's isolation floor reads it before any document read,
		// and a subbot's child message — a struct copy — inherits it.
		BotSourceTier: spec.BotSourceTier,
		Budget:        budget,
		// The operator's model/backend pins must ride the wire: the runner
		// pod builds its own executor, so a pin only persisted on the run
		// doc is display-only — the studio would show an override the
		// delegates never honoured.
		ModelOverrides: queueModelOverrides(spec.ModelOverrides),
		// The run-level fallback chain rides the wire for the same reason:
		// a chain only persisted on the doc is display-only, and this one
		// exists precisely for unattended cloud runs hitting a provider's
		// usage window.
		// The operator's chain first, then the adaptive-routing ladder the
		// resolution computed (ADR-121 §1) — the runner screens both; the
		// run DOC's Fallback stays the operator's (the resume recomputes
		// the ladder from its re-sealed bundle under the frozen policy).
		Fallback:             append(queueFallbackOf(spec.Fallback), creds.Ladder...),
		FallbackModelClasses: creds.ModelClasses,
		// The frozen allowlist rides the wire (ADR-129 §5, queue v=25): the
		// claiming runner drops every dispatch chain element resolving
		// outside it — a forbidden rescue burns no retry budget on the pod.
		LLMProviders: policyProviders(spec.LLMRoutePolicy),
	}
	if prior != nil {
		// A new attempt of a run queued once: its own message identity, or
		// the broker's dedup window would swallow it for the first one's —
		// which its queued_at has just retired.
		msg.LaunchAttempt = r.QueuedAt.Format(time.RFC3339Nano)
	}
	if err := p.publish(ctx, msg); err != nil {
		// The deferred choke point above flips the row to failed — while it
		// is still queued for this launch.
		return runview.LaunchSubmission{}, fmt.Errorf("cloudpublisher: publish: %w", err)
	}
	launched = true
	if prior != nil && creds.poolLease() == nil && p.credPool != nil {
		// Published: the first attempt is over, as after a resume. A grant
		// acquired here superseded its pool lease already; without one, it
		// is superseded now, or it holds its donor's slot to the lease TTL.
		supersedingPublishedAt, perr := time.Parse(time.RFC3339Nano, msg.PublishedAtRFC)
		if perr != nil {
			supersedingPublishedAt = time.Time{}
		}
		if err := p.credPool.SupersedeRun(context.WithoutCancel(ctx), runID, tenantID, supersedingPublishedAt); err != nil {
			p.logger.Warn("cloudpublisher: supersede the first attempt's pool lease of %s after its completion: %v", runID, err)
		}
	}
	if p.metrics != nil {
		p.metrics.RunsCreatedTotal.WithLabelValues(string(store.RunStatusQueued)).Inc()
	}

	// 4. Compute queue position: count of runs with status=queued
	//    and created_at <= ours.
	pos, err := p.queuePosition(ctx, runID)
	if err != nil {
		// Non-fatal: the studio falls back to "Waiting on the queue"
		// generic copy when queue_position is zero.
		p.logger.Warn("cloudpublisher: queue position lookup: %v", err)
	}
	return runview.LaunchSubmission{QueuePosition: pos, Status: store.RunStatusQueued}, nil
}

// priorRun is the run a keyed submission's id already names, as the
// publisher read it.
type priorRun struct {
	run *store.Run
	// acknowledged: the run was handed on; nothing is persisted or published.
	acknowledged bool
}

// priorSubmission reads the run a keyed submission's id names and judges it
// (runview.ClassifySubmission): nil when there is none, a run to complete, or
// an acknowledged one. The id must be the one the key derives — the service
// derived it, and a publisher handed another would complete a run the key
// does not name.
//
// Completing is a new attempt, as a resume is: it re-resolves and re-seals
// the credentials, and its acquisition supersedes the first attempt's pool
// lease — that attempt can no longer claim the run. The first attempt's
// sealed bundle is left to its own expiry.
func (p *Publisher) priorSubmission(ctx context.Context, runID, tenantID, key string) (*priorRun, error) {
	if key == "" {
		return nil, nil
	}
	if want := runview.SubmissionRunID(tenantID, key); runID != want {
		return nil, fmt.Errorf("cloudpublisher: run id %q is not the one submission key %q derives in tenant %q (%q)", runID, key, tenantID, want)
	}
	r, err := p.store.LoadRun(ctx, runID)
	switch {
	case errors.Is(err, store.ErrRunNotFound):
		return nil, nil
	case errors.Is(err, store.ErrRunDeleted):
		return nil, runview.SubmissionDeleted(runID, err)
	case err != nil:
		return nil, fmt.Errorf("cloudpublisher: read submission run %s: %w", runID, err)
	}
	verdict, err := runview.ClassifySubmission(r, tenantID, true)
	if err != nil {
		return nil, err
	}
	return &priorRun{run: r, acknowledged: verdict == runview.SubmissionAcknowledged}, nil
}

// CancelRun flips the Mongo doc to cancelled. Two effects:
//   - the runner's cooperative-cancel check on next pickup acks the
//     JetStream delivery without executing;
//   - if a runner is currently holding the lease, the cancel subject
//     `iterion.cancel.<run_id>` unwinds engine.Run.
//
// Idempotent: running CancelRun on an already-terminal run is a no-op.
func (p *Publisher) CancelRun(ctx context.Context, runID string) error {
	return p.CancelRunWithReason(ctx, runID, store.RunEndReasonOperator)
}

// CancelRunWithReason is CancelRun with an explicit, TYPED reason. It lands on
// the run twice: as store.Run.EndReason, the field the runner admission reads
// to drop a redelivery for a dead pull request, and — through
// RunEndReason.Message — as the run.Error the run list, the board cards and
// the merge-gate synthetic status all quote. An AUTOMATED cancel must say what
// actually happened instead of masquerading as an operator action: a webhook
// supersede once overwrote a runner validation error with "cancelled by user",
// and the PR's synthetic gate then blamed a human who had touched nothing.
//
// One reason, one message: the caller states the reason and the message is
// derived, so a rewording can never disarm a reader keyed on the meaning.
//
// The prior error, when present, is carried forward (same rationale as
// runview.CancelInactiveCtx): run.Error is the only record in run.json of WHY
// the run was in its pre-cancel state, and cancelling must not erase it.
func (p *Publisher) CancelRunWithReason(ctx context.Context, runID string, reason store.RunEndReason) error {
	// Cancel descends here with a NON-request context (runview.Service.Cancel
	// takes no ctx), so the mongo tenant filter has no tenant and its
	// tenant-scoped queries panic. The caller (handleCancelRun / the WS
	// handleCancel) has ALREADY gated access with a tenant-scoped LoadRunCtx,
	// so bypass the filter explicitly here rather than crashing — exactly the
	// seam store.WithoutTenantFilter exists for. Without this, cancelling any
	// cloud run 502s (panic: "tenant-scoped query without tenant in ctx").
	//
	// A checked caller (runview.Service.CancelCtx) hands a context bound to
	// the run it admitted; the bypass keeps that binding, so the load and
	// the flip below refuse a successor recreated under the ID — and the
	// NATS cancel, keyed by run ID, follows only a flip that landed.
	ctx = store.WithoutTenantFilter(ctx)
	r, err := p.store.LoadRun(ctx, runID)
	if err != nil {
		return fmt.Errorf("cloudpublisher: load run %s: %w", runID, err)
	}
	if !r.Status.CanBeCancelled() || r.FailureCode == store.FailureAmbiguousEffect {
		return nil // already settled
	}
	// CAS on the cancellable statuses. A SubmitResume that races this
	// call can flip queued → running between our LoadRun and the
	// UpdateRunStatus below; without the conditional update we'd
	// silently overwrite the in-flight resume back to cancelled with
	// no visible warning. The expectedFrom set lists every status we
	// consider cancellable here.
	// The cloud publisher owns the queue AND the doc, so its reach is
	// the full canonical set — including paused_operator (once missing
	// here, which made an operator-paused cloud run un-cancellable) and
	// queued (this surface can retract a queued attempt; the engine's
	// narrower CAS cannot).
	var cancellable []store.RunStatus
	for _, st := range store.AllRunStatuses {
		if st.CanBeCancelled() {
			cancellable = append(cancellable, st)
		}
	}
	msg := reason.Message()
	if prior := strings.TrimSpace(r.Error); prior != "" {
		msg += " (was " + string(r.Status) + ": " + prior + ")"
	}
	changed, err := p.store.UpdateRunOutcome(ctx, runID, store.RunStatusCancelled, msg,
		store.RunOutcomeMeta{Code: store.FailureCancelled, EndReason: reason}, cancellable)
	if err != nil {
		return fmt.Errorf("cloudpublisher: flip status: %w", err)
	}
	if !changed {
		// Status raced from under us — re-read and decide if this is
		// an actual no-op (already terminal) or a transient state we
		// should surface for the operator to retry. A checked caller's
		// re-read is bound: its refusal says the run behind the ID is no
		// longer the admitted one, and is the answer — not the no-op of a
		// run that settled.
		r2, rerr := p.store.LoadRun(ctx, runID)
		if _, bound := store.RunDataBindingFrom(ctx); bound && rerr != nil {
			return fmt.Errorf("cloudpublisher: re-read run %s after a flip that changed nothing: %w", runID, rerr)
		}
		if r2 != nil {
			if !r2.Status.CanBeCancelled() || r2.FailureCode == store.FailureAmbiguousEffect {
				return nil
			}
			return fmt.Errorf("cloudpublisher: cancel raced (status now %s) — retry", r2.Status)
		}
		return nil
	}
	if err := p.cancel(runID, store.LeaseIdentity{TenantID: r.TenantID, Pool: r.RunnerPool}); err != nil {
		p.logger.Warn("cloudpublisher: nats cancel %s: %v", runID, err)
	}
	return nil
}

// SubmitResume republishes a RunMessage with ResumeSpec set. The
// runner picks it up and dispatches to engine.Resume which threads
// the answers in.
//
// A JetStream redelivery of the ORIGINAL launch message is a different
// resume path (the runner converts it in place, keeping the message's
// launch-time budget — the figure clamped against the launch grant):
// only this explicit republication re-clamps the persisted budget ask
// against the CURRENT grant. Two resumes of the same run can therefore
// carry different caps, each honest about its own grant.
//
// On publish failure the run is reverted to its prior resumable status
// so the studio surfaces an actionable error instead of leaving a
// "queued" row that no runner will ever pick up. Mirrors the rollback
// pattern in SubmitLaunch.
// publishInstant composes the instants a publication must follow: never
// inside the run marker's millisecond, never inside the millisecond of the
// lease the pool grant opened — the identity comparisons that read the
// pair (a delivery against its marker; a spend report against its lease)
// never meet a tie.
func publishInstant(now time.Time, marker time.Time, grant *credpool.Grant) time.Time {
	pub := store.PublishAt(now, marker)
	if grant != nil {
		pub = store.PublishAt(pub, grant.AcquiredAt)
	}
	return pub
}

func (p *Publisher) SubmitResume(ctx context.Context, spec runview.ResumeSpec, wf *ir.Workflow, cs *runview.CompiledSource) (retErr error) {
	// A run its runner holds warm (ADR-183) continues in place there; any
	// other answer, or one the holder does not continue, resumes cold below.
	handled, judged, err := p.tryWarmResume(ctx, spec)
	if handled {
		return err
	}
	// The program this attempt runs: a frozen re-admission republishes the
	// parked delivery's IR byte for byte, under the identity the envelope
	// records (runview.FrozenResume); any other resume publishes what the run
	// service compiled.
	var body []byte
	var hash, workflowName string
	if spec.Frozen != nil {
		if spec.Frozen.Envelope == nil {
			return fmt.Errorf("cloudpublisher: resume %s: %w: no envelope", spec.RunID, runview.ErrFrozenProgramStale)
		}
		if spec.Force {
			return fmt.Errorf("cloudpublisher: resume %s: a frozen-program re-admission is never forced", spec.RunID)
		}
		body = append([]byte(nil), spec.Frozen.Envelope.IR...)
		hash, workflowName = spec.Frozen.Envelope.WorkflowHash, spec.Frozen.Envelope.WorkflowName
	} else {
		var err error
		body, err = marshalAttemptIR(wf, spec.FilePath, spec.Source, spec.BundleDir)
		if err != nil {
			return err
		}
		if cs != nil {
			hash = cs.Hash
		}
		workflowName = wf.Name
	}
	// Capture the prior status so we can roll back to the right
	// resumable state if publish fails — the user could be resuming
	// from paused_waiting_human, paused_operator, failed_resumable, or
	// cancelled.
	prior, loadErr := p.store.LoadRun(ctx, spec.RunID)
	if loadErr != nil {
		return fmt.Errorf("cloudpublisher: load prior run %s: %w", spec.RunID, loadErr)
	}
	// After a warm detour (ADR-183) the run may have moved: its holder may
	// have continued it — this answer's continuation or another's — and it
	// may wait at another gate already. The answer resumes only the pause it
	// was judged against, never a later one.
	if judged != nil {
		if why := p.leftJudgedPause(ctx, prior, judged); why != nil {
			return fmt.Errorf("cloudpublisher: resume raced for %s — %v, while its warm holder was asked; reload the run before answering again", spec.RunID, why)
		}
	}
	if err := runtime.CheckApprovalReplay(prior); err != nil && !spec.Force {
		return err
	}
	// A checked resume republishes the run its surface admitted: the run
	// service verified its own earlier read, and the document is read again
	// here, so it is compared again — a successor recreated under the ID
	// in the same status would otherwise be claimed below.
	if err := spec.ExpectOrigin.Verify(prior); err != nil {
		return fmt.Errorf("cloudpublisher: %w", err)
	}
	// A frozen re-admission republishes the program its record binds on THIS
	// document, before the claim: once the flip moves the attempt marker the
	// record no longer names the run's attempt.
	if spec.Frozen != nil {
		if err := spec.Frozen.Bind(prior); err != nil {
			return fmt.Errorf("cloudpublisher: resume %s: %w", spec.RunID, err)
		}
	}
	priorStatus := prior.Status
	if spec.ExpectedStatus != "" && priorStatus != spec.ExpectedStatus {
		return fmt.Errorf("cloudpublisher: run %s status changed: got %s, expected %s", spec.RunID, priorStatus, spec.ExpectedStatus)
	}
	if spec.ExpectedStatus == store.RunStatusCancelled {
		return fmt.Errorf("cloudpublisher: durable resume refuses cancelled run %s", spec.RunID)
	}
	// The message below replays prior's Trust and ForkAuthorSubject, so the
	// admission is judged against THIS document, before the claim: the run
	// service compared it with its own earlier read, and a resume published
	// from a document the gate never judged would carry an untrusted run past
	// the bound it launched under.
	if err := runview.CheckResumeAdmitted(prior, spec.Admitted); err != nil {
		return fmt.Errorf("cloudpublisher: %w", err)
	}
	// The runview layer validates first, but SubmitResume repeats the
	// boundary check because another request may have changed the row
	// since that read.
	//
	// An automatic resume (the retry sweeper) gates on the NARROWER
	// CanAutoResume(): cancelled is excluded there, so a cancel that landed
	// between the sweeper's claim and this republish is refused before the
	// CAS. Operator resumes keep the wider surface (paused /
	// failed_resumable / cancelled).
	if spec.Automatic {
		if !priorStatus.CanAutoResume() {
			return fmt.Errorf("cloudpublisher: run %s is not auto-resumable from status %s (CanAutoResume() excludes it deliberately)", spec.RunID, priorStatus)
		}
	} else if !priorStatus.CanOperatorResume() {
		return fmt.Errorf("cloudpublisher: run %s is not resumable from status %s", spec.RunID, priorStatus)
	}

	if bounds := spec.CodemodeBounds; bounds != nil && (bounds.StoreEntries < 0 || bounds.StoreBytes < 0) {
		return fmt.Errorf("cloudpublisher: invalid codemode resume quota (entries=%d, bytes=%d)", bounds.StoreEntries, bounds.StoreBytes)
	}
	quota := runview.CodemodeResumeQuota(spec.CodemodeBounds)

	// Claim this resume BEFORE resolving credentials. The status CAS is the
	// serialization point for double-clicks/client retries: only one request
	// may create the next queue attempt, so only that request may acquire a
	// credential-pool lease or publish. Transitioning to queued also stamps
	// QueuedAt, the durable attempt marker used to reject stale deliveries —
	// and the flip hands back what it replaced, read in the same write, for
	// the rollback below.
	var exactPause bool
	var interactionID string
	if priorStatus == store.RunStatusPausedWaitingHuman && prior.Checkpoint != nil {
		exactPause = len(prior.Checkpoint.BackendPermissionInput) != 0
		interactionID = prior.Checkpoint.InteractionID
	}
	if err := delegate.CheckApprovalAnswer(spec.Answers, exactPause, interactionID); err != nil {
		return fmt.Errorf("cloudpublisher: %w", err)
	}
	// the rollback below. A checked resume's claim is bound to the origin it
	// verified: the flip compares the birth in its own write (the FS lock,
	// Mongo's bound metadata predicate), so a successor recreated since the
	// check is refused, not queued. Everything after the claim — credentials,
	// stamps, the publication, the rollback — keeps the unbound ctx.
	claimCtx, bindErr := spec.ExpectOrigin.Bind(ctx, p.store)
	if bindErr != nil {
		return fmt.Errorf("cloudpublisher: claim resume %s: %w", spec.RunID, bindErr)
	}
	flipper := store.AsQueuedFlipper(p.store)
	if flipper == nil && quota != (store.CodemodeScratchLimits{}) {
		return fmt.Errorf("cloudpublisher: resume of %s with codemode quota requires an exact queued flip", spec.RunID)
	}
	var flip store.QueuedFlip
	var claimed bool
	var claimErr error
	if priorStatus == store.RunStatusPausedWaitingHuman || spec.Force {
		bound := store.AsRevisionQueuedFlipper(p.store)
		if bound == nil {
			return fmt.Errorf("cloudpublisher: store does not support revision-bound human resume")
		}
		flipper = bound
		// A forced resume is the operator's acknowledgement past an
		// unresolved approved dispatch (CheckApprovalReplay above): the
		// acknowledged flip is what carries it to the queue.
		if spec.Force {
			flip, claimed, claimErr = bound.FlipAcknowledgedRevisionToQueued(claimCtx, spec.RunID, priorStatus, time.Now(), prior.CASVersion)
		} else {
			flip, claimed, claimErr = bound.FlipRevisionToQueued(claimCtx, spec.RunID, priorStatus, time.Now(), prior.CASVersion)
			// After a warm detour the holder's own writes — its hold's
			// clear once the park's bank is done — move the run's revision
			// without moving the run. The flip is retried on the fresh
			// revision while the run is still the pause the answer was
			// judged against (same birth, no claim past its run_paused),
			// never past it.
			for retry := 0; retry < warmFlipRetries && claimErr == nil && !claimed && judged != nil; retry++ {
				_, cur, rerr := store.ObserveRun(ctx, p.store, spec.RunID)
				if rerr != nil || cur.BirthID != prior.BirthID || p.leftJudgedPause(ctx, cur, judged) != nil {
					break
				}
				flip, claimed, claimErr = bound.FlipRevisionToQueued(claimCtx, spec.RunID, priorStatus, time.Now(), cur.CASVersion)
			}
		}
	} else if flipper != nil {
		flip, claimed, claimErr = flipper.FlipToQueued(claimCtx, spec.RunID, priorStatus, time.Now())
	} else {
		claimed, claimErr = p.store.UpdateRunStatusIf(claimCtx, spec.RunID, store.RunStatusQueued, "", []store.RunStatus{priorStatus})
	}
	if claimErr != nil {
		return fmt.Errorf("cloudpublisher: claim resume %s: %w", spec.RunID, claimErr)
	}
	if !claimed {
		current, _ := p.store.LoadRun(ctx, spec.RunID)
		if current != nil {
			return fmt.Errorf("cloudpublisher: resume raced for %s (status now %s)", spec.RunID, current.Status)
		}
		return fmt.Errorf("cloudpublisher: resume raced for %s", spec.RunID)
	}

	// Any failure before a successful publish puts back what this resume's
	// flip replaced — and only while the run is still queued for that flip:
	// a cancel, a claim, or another resume's flip since is never undone.
	// The pool grant the resume acquired (below) superseded the previous
	// attempt's lease: reverted, the flip gives it back to that attempt,
	// which goes on (credpool ReopenSuperseded); refused, a newer resume
	// owns the run and the lease stays superseded.
	republished := false
	var grant *credpool.Grant
	// releasedGrants are the walk's released (refused-unsealed) grants, set
	// once the resolution returns: their acquisition superseded a previous
	// lease, which the rollback reopens beside the sealed grant's.
	var releasedGrants []*credpool.Grant
	// The attached tier's sealed grants BEYOND the first (ADR-164): their
	// superseded undo rides the rollback beside releasedGrants.
	var extraSealedGrants []*credpool.Grant
	// heldSlots are the credential slots this resume's admission holds
	// (cred_slots.go), set once it is granted. Given back by the rollback
	// below ONLY when it reverted the flip: a publish can report an error
	// after the message landed, the runner then claims and executes the
	// attempt, and a slot released under a run that runs lets the next
	// admission take it — the cap exceeded by one until the run ends. A
	// flip the rollback could not revert keeps its slots: the ledger follows
	// the run document, and a refusal's reconcile evicts the holder once
	// the run stops holding one (store.CredSlotHolderStale). Each slot goes
	// back by the entry this resume's admission wrote: another resume of
	// the run can flip the reverted run and re-admit it before this undo
	// runs, and the entry it writes is its own.
	var heldSlots []heldCredSlot
	defer func() {
		if republished {
			return
		}
		// What an undone flip gives back, in one place: the superseded pool
		// leases and the slots.
		undo := func(rollbackCtx context.Context) {
			p.credPool.ReopenSuperseded(rollbackCtx, grant)
			// A grant the walk released (refused unsealed) superseded the
			// previous lease all the same: its acquisition is undone with
			// the sealed grant's.
			for _, g := range releasedGrants {
				p.credPool.ReopenSuperseded(rollbackCtx, g)
			}
			// The attached tier's EXTRA sealed grants (slot 2+) superseded
			// previous leases too — their undo rides the same rollback
			// (ADR-164 per-slot sealing).
			for _, g := range extraSealedGrants {
				p.credPool.ReopenSuperseded(rollbackCtx, g)
			}
			p.releaseCredSlots(rollbackCtx, spec.RunID, heldSlots)
		}
		// The run goes back to the state it was in — its failure code, its
		// episode, its continuation, the previous attempt's marker (only a
		// publication makes an attempt, so a delivery of that attempt still
		// in flight is not superseded by a flip), the rewind baseline the
		// source stamp below replaced — with the refusal as its text.
		runErr := ""
		if retErr != nil {
			runErr = fmt.Sprintf("queue resume: %v", retErr)
		}
		rollbackCtx, rollbackCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer rollbackCancel()
		if flipper != nil {
			reverted, rbErr := flipper.RevertQueuedFlip(rollbackCtx, spec.RunID, flip, runErr)
			if rbErr != nil {
				p.logger.Error("cloudpublisher: rollback %s after resume failure: %v", spec.RunID, rbErr)
			}
			if reverted {
				undo(rollbackCtx)
			}
			return
		}
		if runErr == "" {
			runErr = prior.Error
		}
		p.logger.Warn("cloudpublisher: rollback %s: this store cannot tell its own flip from another resume's, nor restore the attempt marker — a concurrent resume's queued attempt can be reverted, and a delivery of the previous attempt still in flight will read as superseded", spec.RunID)
		rolledBack, rbErr := p.store.UpdateRunStatusIfCoded(rollbackCtx, spec.RunID, priorStatus, runErr, prior.FailureCode,
			[]store.RunStatus{store.RunStatusQueued})
		if rbErr != nil {
			p.logger.Error("cloudpublisher: rollback %s after resume failure: %v", spec.RunID, rbErr)
		}
		if rolledBack {
			// This branch RUNS under test — a flip-less store
			// (retryStoreSpy) lands here — but with a nil grant and an empty
			// releasedGrants, so its reopen loop is unasserted HERE. The loop
			// is undo, shared with the flip branch above, where
			// TestFailedResumeWithARefusedGrantReopensTheSupersededLease
			// asserts it with a refused grant. The door's released grant
			// has no production path to witness: its wants read the pool's
			// vocabulary, which never names the gateway (ADR-131 §5), and
			// its whitelist belt never refuses a ladder slot — its carry is
			// witnessed at the unit level
			// (TestAcquireDoorGrant_AnUnsealedGrantIsReleased).
			undo(rollbackCtx)
		}
		// The rewind baseline goes back with the status — and ONLY with it.
		// The source is stamped just before the publish, so a publish that
		// fails leaves the document describing an attempt that never ran, and
		// `rewind --auto` would then diff against a program no run executed:
		// too FEW nodes dropped, stale state left behind, silently.
		//
		// Conditional on that CAS for the symmetric reason. It is queued-only
		// precisely because a publish can report an error AFTER the message
		// landed — an ack timeout, a context cancelled past the send. The
		// runner then claims and executes the revision this call published,
		// the rollback correctly does nothing, and putting the previous pair
		// back would describe the run as executing a revision it is not: the
		// same silent mis-target, from the other side.
		//
		// A no-op for every return above the stamp: it writes back what is
		// already there.
		if !rolledBack {
			return
		}
		if rsErr := p.store.SetRunRecordedSource(rollbackCtx, spec.RunID,
			prior.WorkflowSource, prior.WorkflowSources, prior.WorkflowHash); rsErr != nil && p.logger != nil {
			p.logger.Warn("cloudpublisher: restore the rewind baseline of %s after a refused resume: %v — "+
				"`rewind --auto` on it would target from a revision this run never executed", spec.RunID, rsErr)
		}
	}()

	rawBudget := runview.MergeBudgetOverrides(budgetOverridesFromRun(prior.BudgetOverrides), spec.Budget)
	if rawBudget != nil && rawBudget.UnlimitedWorkflow && (prior.BudgetOverrides == nil || !prior.BudgetOverrides.UnlimitedWorkflow) {
		persisted := runBudgetOverrides(rawBudget)
		patcher := store.AsRunBudgetOverridesPatcher(p.store)
		if patcher == nil {
			return fmt.Errorf("cloudpublisher: store cannot atomically persist resume budget activation")
		}
		if err := patcher.PatchRunBudgetOverrides(ctx, spec.RunID, persisted); err != nil {
			return fmt.Errorf("cloudpublisher: persist resume budget activation: %w", err)
		}
		prior.BudgetOverrides = persisted
	}

	// Keys may have rotated between launch and resume; using the prior run's
	// secrets ref blindly would inject stale plaintext. Preserve BotID so bot-
	// secret bindings remain durable across pause/failure/TTL republishes.
	secretsCtx := store.WithTenant(ctx, prior.TenantID)
	secretsCtx = store.WithOwner(secretsCtx, prior.OwnerID)
	priorOrgID, err := p.spendOrgIDForTeam(ctx, prior.TenantID)
	if err != nil {
		return err
	}
	if err := p.resumePoolRefusal(ctx, prior); err != nil {
		return err
	}
	// prior.PinnedProviders, never a fresh derivation: a resume re-resolves
	// its source, so re-deriving would let a program the launch never
	// approved decide which credentials this run is granted. Empty on runs
	// launched before the field existed — the pre-existing
	// one-key-per-family fill, which is what those runs already had.
	// The resume re-runs the selection under the run doc's FROZEN policy
	// (ADR-121 §2: pair_order is identity — the resume replays the launch's
	// answer; the windows it consults are volatile and re-resolve). The
	// ladder recomputes from the re-sealed bundle and rides THIS attempt's
	// RunMessage; the doc's own Fallback stays the operator's.
	// The resume reads the run's OWN inputs — the launch persisted them and
	// nothing rewrites them — through the DISPATCH view, the reading the
	// runner applies to those same values: the run spends what its inputs
	// say. The trust question (who may CERTIFY a route) was answered at the
	// launch and is frozen beside them (prior.PinnedProviders, the policy's
	// own Providers); a resume certifies nothing new, so declaring the run's
	// inputs late here would leave every templated routing field undecided
	// and refuse the resume of a run the launch admitted — under a non-empty
	// allowlist, a paused run could never be answered (ADR-129 §7's parity:
	// fill, restore, preview and dispatch read one program one way). A
	// stored value that is not a text is undecided for the screens
	// (launchVarsAsStrings keeps texts only).
	resumeView := model.RouteViewForDispatch(wf, buildModelOverridesFromRun(prior.ModelOverrides), runFallbackEntriesFromRun(prior.Fallback), prior.Inputs)
	secretsCtx = secrets.WithLaunchRepo(secretsCtx, prior.ProjectPath)
	// The run's content boundary replays as the launch froze it (ADR-131
	// §4): the bundle this resume seals carries the ambient refusal, and the
	// ladder screens, on the stamp the message replays beside it.
	creds, secretsErr := p.resolveAndSealCredentials(secretsCtx, spec.RunID, priorOrgID, prior.TenantID, prior.OwnerID, prior.BotID, prior.RunnerPool, wf, prior.KeyOverrides, prior.SecretOverrides, resumeView, launchVarsAsStrings(prior.Inputs), prior.Trust, prior.PinnedProviders, prior.LLMRoutePolicy, prior.PoolAttachment, boundaryFrozen(prior.ContentBoundary).forkOf(prior.ForkedFrom))
	grant = creds.poolLease()
	releasedGrants = creds.releasedGrants
	if len(creds.grants) > 1 {
		extraSealedGrants = creds.grants[1:]
	}
	// Armed before the error check — see SubmitLaunch. Runs before the
	// rollback above (defers unwind in reverse): the grant's own lease is
	// closed before the one it superseded can be reopened.
	if creds.grant != nil {
		defer func() {
			if !republished {
				p.credPool.ReleaseGrant(ctx, creds.grant)
			}
		}()
	}
	// grants[1:] release beside it (ADR-164 per-slot sealing): same
	// !republished undo, the run never republished.
	for gi, g := range creds.grants {
		if gi == 0 || g == nil {
			continue
		}
		g2 := g
		defer func() {
			if !republished {
				p.credPool.ReleaseGrant(ctx, g2)
			}
		}()
	}
	if creds.doorGrant != nil {
		defer func() {
			if !republished {
				p.credPool.ReleaseGrant(ctx, creds.doorGrant)
			}
		}()
	}
	if secretsErr != nil {
		return secretsErr
	}
	// Re-stamp on resume, UNCONDITIONALLY: re-resolution may have picked
	// different credentials — or none at all (key deleted, every
	// candidate refused with nothing to restore, env fallback) — and a
	// stale stamp would hold a slot on a credential the run demonstrably
	// no longer carries, for its whole remaining alive life. An empty
	// re-resolution therefore CLEARS the stamp.
	//
	// Fail-closed when the resume reserves a capped key: the slot ledger's
	// reconcile reads THIS stamp (store.CredSlotHolderStale), and a run
	// whose document does not name a key it holds a slot of — a rotated
	// key, a failed write — reads as a run that stopped spending it, so the
	// next refusal on that key would evict it while it executes.
	//
	// Fail-closed as well as soon as the old stamp or the new one carries a
	// capacity subject (ADR-167 §2). A lost write leaves the old
	// fingerprints beside the old subjects, which still agree with each
	// other: a run whose key moved to another gateway would dial the new
	// host while its document names the old one, and no reading of the
	// document — the gateway status route's unnamed count, the activation
	// guard — can see it. An over-count is no safe direction here either: a
	// stale `gw:` holder takes a place every team shares. The old stamp is
	// the one the lost write left on the document, read again after the
	// claim (lostCapacityStampRefusal), never prior: prior predates the
	// claim, and a concurrent resume can flip, stamp and revert the run in
	// between — its revert puts the status back, not the stamp.
	//
	// With neither a capped key nor a subject the write stays best-effort: a
	// stale stamp then errs toward counting the run against a key it left
	// (over-protection), never toward a cap held open.
	if serr := p.store.SetRunCredStamp(secretsCtx, spec.RunID, creds.stamp()); serr != nil {
		if len(creds.credSlots) > 0 {
			w := creds.credSlots[0]
			return fmt.Errorf("cloudpublisher: resume of run %s refused: re-stamp its credential fingerprints: %w — api-key(%s) %q carries max_concurrent_runs=%d, and a slot its run document does not name would be evicted while the run executes", spec.RunID, serr, w.provider, w.name, w.max)
		}
		if refusal := p.lostCapacityStampRefusal(ctx, spec.RunID, creds.capacitySubjects, serr); refusal != nil {
			return refusal
		}
		p.logger.Warn("cloudpublisher: re-stamp cred fingerprints on run %s: %v", spec.RunID, serr)
	}
	// The HARD per-key concurrency cap, asked again on every resume
	// (cred_slots.go): the slot this run held from a previous attempt is
	// admitted again without taking a second one; a key full of OTHER runs
	// refuses the resume before anything is published, and the rollback
	// above puts the run back as it was — a parked run stays parked with its
	// retry armed, a paused one stays paused. Asking again is the caller's
	// (ErrCredentialAtCapacity): the retry sweeper defers for free, the
	// automations with a retry of their own wait on it, an operator is
	// answered 429. Granted, the slots are the rollback's to give back, and
	// only with a reverted flip (heldSlots).
	held, refusal, admitErr := p.admitCredSlots(secretsCtx, spec.RunID, creds.credSlots)
	if admitErr != nil {
		return admitErr
	}
	if refusal != nil {
		return fmt.Errorf("cloudpublisher: resume of run %s refused before publishing, the run put back as it was: %w", spec.RunID, refusal)
	}
	heldSlots = held
	p.settleCredSlotAdmission(ctx, spec.RunID, flip)
	// Re-resolved on resume too: the engine re-mirrors skills on every resume,
	// so a resumed run must carry the same payload a fresh launch would.
	contributions, contribErr := resolveContributionsFor(ctx, wf, "", prior.TenantID, spec.RunID, p.pluginSources, p.logger)
	if contribErr != nil {
		return contribErr
	}
	// The budget the resumed attempt executes against, computed ONCE: the
	// launch ask replayed from the run doc, this resume's ask merged over
	// it per field (#652 part 2 — the remote CLI's --max-* flags beat the
	// persisted replay, or the documented "raise the cap + resume"
	// recovery is inert), then clamped to the donor's remaining allowance
	// when a credential-pool grant serves the run. It rides the wire below
	// AND stamps the doc's effective-caps snapshot further down — the same
	// figure, so the studio never advertises a cap the run does not have.
	merged := runtime.MergeResumeBudgetAsk(spec.Budget, prior.BudgetOverrides)
	wire := clampBudgetToGrant(merged, wf, creds.grant, checkpointCostUSD(prior), p.logger, spec.RunID, creds.grants...)
	var quotaPatch *queue.CodemodeQuotaPatch
	if quota != (store.CodemodeScratchLimits{}) {
		claim := store.CodemodeQuotaResumeClaim{ExpectedStatus: store.RunStatusQueued, QueuedAt: flip.At}
		if err := claim.Validate(quota); err != nil {
			return fmt.Errorf("cloudpublisher: resume of %s: %w", spec.RunID, err)
		}
		quotaPatch = &queue.CodemodeQuotaPatch{Entries: quota.Entries, Bytes: quota.Bytes, QueuedAt: flip.At}
	}
	msg := &queue.RunMessage{
		V:                queue.SchemaVersion,
		Contributions:    contributions,
		RunID:            spec.RunID,
		WorkflowName:     workflowName,
		WorkflowHash:     hash,
		ExecutionContext: prior.ExecutionContext.Clone(),
		IRCompiled:       body,
		Resume: &queue.ResumeSpec{
			Answers:           spec.Answers,
			HostInputs:        spec.HostInputs,
			Force:             spec.Force,
			ExpectedStatus:    spec.ExpectedStatus,
			ReceiptID:         spec.ReceiptID,
			PriorStatus:       priorStatus,
			AcceptScratchLoss: spec.AcceptScratchLoss,
			CodemodeQuota:     quotaPatch,
			Cause:             resumeCauseOfSpec(spec),
		},
		SecretsRef: creds.secretsRef,
		BundleDEK:  creds.dek,
		// Re-resolved by the resume surface like credentials are re-sealed:
		// the resumed attempt runs the CURRENT stored bundle, consistently
		// across the compile above and the runner-side materialization —
		// except a frozen re-admission, which runs the bundle its parked
		// delivery ran (resumeBotBundle).
		BotBundle:      resumeBotBundle(spec),
		SandboxImage:   p.effectiveSandboxImage(ctx),
		AutoMemory:     spec.AutoMemory,
		AmbientContext: spec.AmbientContext,
		// The codemode launch choice replays from the run doc when the resume
		// does not re-state it — the doc is the only carrier a resume surface
		// that cannot re-state an override (the studio's answers, the retry
		// sweeper) has. A silence here would re-arm a capability the
		// operator killed at launch.
		Codemode:        codemodeOrReplayed(spec.Codemode, prior),
		CodemodeBounds:  codemodeBoundsOrReplayed(spec.CodemodeBounds, prior),
		LoopBudgetGuard: spec.LoopBudgetGuard,
		Supervisors:     spec.Supervisors,
		Permission:      prior.PermissionOverride,
		// A resumed attempt must honour the SAME pins the launch declared —
		// replayed from the run doc, the single source the launch stamped.
		ModelOverrides: queueOverridesFromRun(prior.ModelOverrides),
		// A resume re-acquires from the pool, so it re-inherits the donor's
		// CURRENT remaining allowance as its cost ceiling — a run that was
		// paused for a day must not come back holding yesterday's budget.
		// Offset by what the run already banked: the engine restores that
		// figure into the very tracker this ceiling is checked against.
		// The launch's own budget ask is replayed from the run doc (same
		// doctrine as ModelOverrides below): cloud resumes are often
		// unattended auto-retries, so nothing else can re-state it, and a
		// dropped override silently reverts the run to the workflow's cap.
		// A THIS-RESUME override is also persisted to the run doc below so
		// a subsequent auto-retry keeps the raised cap rather than
		// reverting to the launch ask that already killed the run.
		Budget:        wire,
		BackendConfig: queue.BackendConfig{Default: queue.BackendClaw},
		PoolGrantless: creds.poolLease() == nil,
		PoolAttemptID: creds.poolAttemptID(),
		// The fine plan re-derived with the re-sealed bundle, the same rule
		// the launch stamps (#2288): the resumed attempt's donors may be
		// different donors, and the plan must name THESE credentials.
		CredPlan: creds.plan,
		// What this resume's own admission reserved (ADR-167), never the
		// run document's stamp: the runner re-asserts them on a redelivery.
		Capacity: capacityHoldsOf(heldSlots),
		// Never inside the millisecond of the instant this delivery's
		// identity follows — the run's marker, or the lease its grant
		// opened — so the identity comparisons that read the pair never
		// meet a tie.
		PublishedAtRFC: publishInstant(time.Now().UTC(), flip.At, creds.poolLease()).Format(time.RFC3339Nano),
		// The fallback chain is replayed from the doc for the same reason:
		// the auto-retry that follows a usage-window park is exactly the
		// publication that must still carry the rescue chain.
		Fallback:             append(queueFallbackFromRun(prior.Fallback), creds.Ladder...),
		FallbackModelClasses: creds.ModelClasses,
		// Replayed from the run doc's FROZEN policy (ADR-129 §5): the resume
		// never re-resolves the allowlist — a level's list that moved since
		// the launch does not retroactively govern a running run.
		LLMProviders: policyProviders(prior.LLMRoutePolicy),
		// Carry the prior run's tenant onto the resume publication so
		// the runner re-acquires the lease in the right scope. We trust
		// the loaded prior doc rather than ctx: a super-admin resuming
		// from another team's UI must still target that team's tenant —
		// and the resumed attempt's spend must charge that team's org,
		// not the resumer's.
		TenantID: prior.TenantID,
		OrgID:    priorOrgID,
		OwnerID:  prior.OwnerID,
		// The FROZEN pool stamp, judged above by resumePoolRefusal: a trusted
		// run's stamp equals its team's current mapping; an untrusted run's
		// is its fork lane's pool, re-judged by the lane's pool rule
		// (forkLanePoolRefusal), never compared with the team's mapping.
		RunnerPool: prior.RunnerPool,
		// The FROZEN gateway stamp, replayed exactly as the prior document
		// froze it: the credential that funded the launch funds the resume.
		ContentBoundary: prior.ContentBoundary,
		// Preserve webhook/cloud source metadata so a resumed runner can
		// reconstruct the same workspace as the original launch. ProjectPath
		// is carried by the persisted run doc, not the wire.
		RepoURL: prior.RepoURL,
		RepoSHA: prior.RepoSHA,
		// A resume rebuilds the SAME workspace, so it inherits the same
		// verdict on who wrote it — and the same pinned commit. Read off the
		// prior document beside RepoURL/RepoSHA: an attempt that re-cloned
		// the fork's head without them would resolve credentials as a
		// trusted run and fetch whatever the ref points at now. The fork
		// author's metering subject replays with them — a resumed fork run
		// charges the SAME per-contributor bound, and its runner charges
		// the same subject's dollars.
		Trust:             prior.Trust,
		RepoSHAExpected:   prior.RepoSHAExpected,
		ForkAuthorSubject: prior.ForkAuthorSubject,
		BotID:             prior.BotID,
		// Same replay doctrine as Trust: the resumed attempt inherits the
		// tier the launch resolved, so the runner's isolation floor (#1959)
		// judges the SAME source on every attempt — a resume must never
		// come back with the bot's sandbox opt-out rehabilitated.
		BotSourceTier: prior.BotSourceTier,
	}
	// The text this resume compiled, stamped WITH the hash of that same
	// compile — the pair `rewind --auto` diffs against, and its only chance on
	// this path. The queue message carries the IR and the hash, never the
	// files, so the runner's engine has nothing of its own to record
	// (restampWorkflowSource returns early on an empty source) and a FORCED
	// resume actively CLEARS the stored pair when the hash beside it names
	// another revision. Stamping both together is what makes that condition
	// false: the clear drops a source that no longer describes the accepted
	// revision, and after this write it does describe it.
	//
	// The position is exact on both sides. AFTER every refusal above —
	// credentials, contributions, the budget patch — because each returns
	// while rolling the STATUS back and could not roll this back: the doc
	// would keep describing an attempt that never ran, and a later --auto
	// would diff against a program no run executed, dropping too few nodes
	// and leaving stale state behind (the direction this feature exists to
	// prevent). BEFORE the publish, because a runner may claim the attempt
	// the instant it lands on the queue and a forced resume that claims first
	// wipes the pair.
	//
	// Best-effort, like every other granular write here: not recording the
	// source costs this run its auto-targetability, which is what it had
	// before any of this; failing the resume over it would cost the operator
	// their resume, and on the sweeper path one of a finite number of retry
	// attempts.
	//
	// And only when there IS a source to pair the hash with. A compile that
	// busts the 1 MiB cap records nothing, so there is no pair to protect and
	// the hash write buys the run nothing — while it would still overwrite a
	// legacy bare digest, retiring the LegacyBareDigestMatches waiver that
	// stands in for it. Leaving the older pair whole is also coherent on the
	// other side: it describes a revision this attempt is not executing, so a
	// forced resume clearing it is doing exactly its job.
	//
	// A frozen re-admission records nothing here: its CompiledSource carries
	// the envelope's hash and no files (RecordedSourcesOf answers ""), and the
	// run's recorded pair already describes the program it republishes — the
	// binding holds the hashes equal.
	if cs != nil {
		if srcText, srcFiles := runtime.RecordedSourcesOf(cs.Main, cs.Files); srcText != "" {
			if serr := p.store.SetRunRecordedSource(ctx, spec.RunID, srcText, srcFiles, hash); serr != nil && p.logger != nil {
				p.logger.Warn("cloudpublisher: record the source resumed for %s: %v — this run keeps the previous "+
					"attempt's baseline, so `rewind --auto` on it may refuse or target from the wrong revision", spec.RunID, serr)
			}
		}
	}
	if err := p.publish(ctx, msg); err != nil {
		return fmt.Errorf("cloudpublisher: republish: %w", err)
	}
	republished = true
	if p.metrics != nil {
		p.metrics.RunsCreatedTotal.WithLabelValues("resumed").Inc()
	}
	// Published: the previous attempt is over. A pool grant superseded its
	// lease when it was acquired; without one — no donor, no pool asked —
	// its lease is superseded now, or it would hold its donor's slot and
	// allowance until the lease TTL. The close carries this publication's
	// identity: a report of exactly it is the takeover's own, and stays
	// silent on the lease.
	if creds.poolLease() == nil && p.credPool != nil {
		supersedingPublishedAt, perr := time.Parse(time.RFC3339Nano, msg.PublishedAtRFC)
		if perr != nil {
			supersedingPublishedAt = time.Time{}
		}
		if err := p.credPool.SupersedeRun(context.WithoutCancel(ctx), spec.RunID, prior.TenantID, supersedingPublishedAt); err != nil {
			p.logger.Warn("cloudpublisher: supersede the previous attempt's pool lease of %s after its resume: %v", spec.RunID, err)
		}
	}
	// E4 (#652 review round 1): persist the MERGED budget ask onto the
	// run doc, so a subsequent unattended auto-retry (usage-window
	// sweeper) keeps the raised cap rather than reverting to the
	// launch ask that already killed the run. Only when the operator
	// asked for a change on THIS resume — an ask-less resume leaves the
	// ASK untouched, and the ask is persisted UN-CLAMPED on purpose: the
	// donor allowance is re-derived against the current grant on every
	// resume, so a run capped at $5 today correctly replays its $120 ask
	// once the donor recovers. Granular SetRunBudgetOverrides so the CAS
	// status transition above (queued) stays intact. Best-effort.
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer persistCancel()
	if spec.Budget != nil && !spec.Budget.IsZero() {
		if err := p.store.SetRunBudgetOverrides(persistCtx, spec.RunID, runtime.RunBudgetOverridesOf(merged)); err != nil && p.logger != nil {
			p.logger.Warn("cloudpublisher: persist merged budget ask for %s after resume: %v", spec.RunID, err)
		}
	}
	// The doc's effective-caps snapshot (Run.Budget, the studio
	// Overview's denominator) is stamped on EVERY resume that puts a
	// budget on the wire — ask or no ask — from the figure the wire
	// carries (merged AND clamped to the donor's allowance), never from
	// the ask: the allowance moves between resumes in both directions
	// (an ask-less auto-retry can find a $5 donor after a $500 one, or
	// the reverse), and the engine stamps this field only at launch
	// (post-clamp, so the field means "enforced"). Enforcement is
	// correct on the wire in every case; without this stamp it is the
	// doc that lies — the studio reading $120 while the pod dies at the
	// donor's $5 with CapImposed denying the exit grace, or $5 while the
	// run may spend $120. A nil wire means nothing changed: the runner's
	// post-ceiling launch stamp stands. What this stamp cannot see is the
	// PLATFORM ceiling (ITERION_CLOUD_MAX_*): it lives in the runner's
	// environment, not the publisher's. This figure is therefore the
	// doc's caps only until a pod claims the attempt — the engine
	// re-stamps post-clamp when it claims the resume
	// (runtime.Engine.stampEffectiveBudget).
	if wire != nil {
		if snap := runtime.EffectiveBudgetSnapshot(wf, runtime.BudgetOverridesFromWire(wire)); snap != nil {
			if err := p.store.SetRunBudgetSnapshot(persistCtx, spec.RunID, snap); err != nil && p.logger != nil {
				p.logger.Warn("cloudpublisher: refresh budget snapshot for %s after resume: %v", spec.RunID, err)
			}
		}
	}
	// Disarm any usage-window retry the retry sweeper had armed for this
	// run: an operator (or the auto-retry) is resuming it NOW, and a
	// surviving retry_after re-fires the sweeper days later on a run that
	// finished. Observed live (#669 part 3): a manual resume left the pre-park
	// retry_state in place, and the 09-08 21:07 sweep would have claimed a
	// completed run. Best-effort — a store blip here does not cancel the
	// resume: the sweep's ClaimRunRetry CAS still checks the run status
	// (which is now queued/running), so the worst case is one spurious
	// abandon audit line.
	//
	// E5 (#652 review round 1): bound the detached-context write like
	// every other sibling detached store call (publisher.go:1553's
	// rollback uses 10s, usage_retry follows the same convention) so a
	// wedged store cannot pin the resume goroutine indefinitely.
	if retryStore := store.AsRunRetryStore(p.store); retryStore != nil {
		clearCtx, clearCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := retryStore.ClearRunRetry(clearCtx, spec.RunID); err != nil && p.logger != nil {
			p.logger.Warn("cloudpublisher: clear armed retry for %s after manual resume: %v", spec.RunID, err)
		}
		clearCancel()
	}
	return nil
}

func (p *Publisher) publish(ctx context.Context, msg *queue.RunMessage) error {
	if err := p.offloadBundleSnapshot(ctx, msg); err != nil {
		return err
	}
	if err := p.offloadOversizedIR(ctx, msg); err != nil {
		return err
	}
	return p.publishWithRetry(ctx, msg)
}

const publishRetryWindow = 10 * time.Second

var defaultPublishRetryDelays = []time.Duration{
	250 * time.Millisecond,
	500 * time.Millisecond,
	750 * time.Millisecond,
}

// publishWithRetry is the single retry choke point for cloud launches and
// resumes. RunMessage's Nats-Msg-Id stays stable across attempts, so a publish
// whose acknowledgement was lost is absorbed by JetStream deduplication.
func (p *Publisher) publishWithRetry(ctx context.Context, msg *queue.RunMessage) error {
	retryCtx, cancel := context.WithTimeout(ctx, publishRetryWindow)
	defer cancel()

	delays := p.publishRetryDelays
	if delays == nil {
		delays = defaultPublishRetryDelays
	}
	attempts := len(delays) + 1
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		// PublishRun owns its 5s acknowledgement deadline. Do not impose a
		// shorter outer attempt timeout: cancelling only the ack wait after the
		// broker accepted the message can turn a successful publish into retries
		// and finally a false QUEUE_UNAVAILABLE response.
		lastErr = p.publishOnce(retryCtx, msg)
		if lastErr == nil {
			return nil
		}
		// A caller cancellation is not a queue outage and must retain its
		// cancellation semantics. PublishRun's own deadline, on the other
		// hand, is a transient NATS timeout and is retried below.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !natsq.IsTransientPublishError(lastErr) {
			return lastErr
		}
		if attempt == attempts || retryCtx.Err() != nil {
			break
		}
		delay := delays[attempt-1]
		if p.logger != nil {
			p.logger.Warn("cloudpublisher: queue publish attempt %d/%d failed transiently: %v — retrying in %s", attempt, attempts, lastErr, delay)
		}
		if delay <= 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-retryCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return &runview.QueueUnavailableError{Cause: lastErr}
		}
	}
	return &runview.QueueUnavailableError{Cause: lastErr}
}

func (p *Publisher) publishOnce(ctx context.Context, msg *queue.RunMessage) error {
	if p.publishRun != nil {
		return p.publishRun(ctx, msg)
	}
	if p.nats == nil {
		return fmt.Errorf("cloudpublisher: NATS publisher is not configured")
	}
	_, err := p.nats.PublishRun(ctx, msg)
	return err
}

// irEnvelopeReserve is the byte headroom kept for the RunMessage's
// non-IR fields (ids, vars, trace, backend, …) when deciding whether the
// inline IR still fits under max_payload. IRCompiled is embedded verbatim
// (json.RawMessage), so the marshaled envelope is ~len(IRCompiled) plus
// these fields; the reserve lets the common (small-IR) path skip the
// precise marshal below.
const irEnvelopeReserve = 64 * 1024

// offloadOversizedIR swaps the inline compiled IR for a lightweight IRRef
// when the marshaled RunMessage would exceed the NATS max_payload. It
// stashes the IR in the store's out-of-band blob backend (S3, via the
// IRBlobStore seam) under its content id — the run id, the SHA-256 of the
// exact bytes and a nonce drawn for this publication
// (store.IRContentLogicalID) — and points the message at it with that
// digest, which the runner checks before compiling. Every publication of
// the same run (a resume, a re-publish after a reverted flip), even of
// identical bytes, writes its own object, so a redelivery of this message
// still loads this program. This is the T-42 fallback that keeps a workflow
// whose compiled IR is larger than the payload budget (default 1 MiB)
// dispatchable instead of hard-failing at enqueue.
//
// No-op when: NATS is not wired (unit tests stub publishRun), the message
// already carries an IRRef, there is no inline IR, or the IR comfortably
// fits. Fails loudly — rather than silently truncating — when the IR is
// oversized but the store cannot host an IR blob, and — rather than naming
// the blob with a predictable id — when the nonce source fails.
func (p *Publisher) offloadOversizedIR(ctx context.Context, msg *queue.RunMessage) error {
	if p.maxPayload == nil || msg.IRRef != nil || len(msg.IRCompiled) == 0 {
		return nil
	}
	maxPayload := p.maxPayload()
	if maxPayload <= 0 {
		return nil
	}
	// Cheap gate: if the IR plus the envelope reserve is under the limit,
	// it fits — skip the precise (re-)marshal on the hot path.
	if msg.BotBundle == nil && int64(len(msg.IRCompiled))+irEnvelopeReserve <= maxPayload {
		return nil
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("cloudpublisher: marshal RunMessage for run %s: %w", msg.RunID, err)
	}
	if int64(len(body)) <= maxPayload {
		return nil
	}

	blobs := store.AsIRBlobStore(p.store)
	if blobs == nil {
		return fmt.Errorf("cloudpublisher: RunMessage for run %s is %d bytes (exceeds NATS max_payload %d) but the store cannot host an out-of-band IR blob (IRRef fallback unavailable)", msg.RunID, len(body), maxPayload)
	}
	backend, err := irBackendForName(blobs.IRBlobBackend())
	if err != nil {
		return err
	}
	digest := queue.IRDigest(msg.IRCompiled)
	nonceSource := p.irNonceSource
	if nonceSource == nil {
		nonceSource = rand.Reader
	}
	logicalID, err := store.IRContentLogicalID(msg.RunID, digest, nonceSource)
	if err != nil {
		return fmt.Errorf("cloudpublisher: name oversized IR for run %s: %w", msg.RunID, err)
	}
	key, err := blobs.PutIRBlob(ctx, logicalID, msg.IRCompiled)
	if err != nil {
		return fmt.Errorf("cloudpublisher: stash oversized IR for run %s: %w", msg.RunID, err)
	}
	msg.IRCompiled = nil
	msg.IRRef = &queue.IRRef{StorageKey: key, Backend: backend, Digest: digest}
	p.logger.Info("cloudpublisher: run %s compiled IR (%d bytes) exceeds NATS max_payload %d — offloaded to %s:%s", msg.RunID, len(body), maxPayload, backend, key)
	return nil
}

// irBackendForName maps an IRBlobStore backend name to the wire enum the
// runner validates, rejecting anything the queue contract doesn't accept.
func irBackendForName(name string) (queue.IRBackend, error) {
	switch queue.IRBackend(name) {
	case queue.IRBackendS3:
		return queue.IRBackendS3, nil
	case queue.IRBackendMongo:
		return queue.IRBackendMongo, nil
	default:
		return "", fmt.Errorf("cloudpublisher: IR blob store reported unsupported backend %q (want s3|mongo)", name)
	}
}

func (p *Publisher) cancel(runID string, admitted store.LeaseIdentity) error {
	if p.cancelRun != nil {
		return p.cancelRun(runID, admitted)
	}
	if p.nats == nil {
		return fmt.Errorf("cloudpublisher: NATS publisher is not configured")
	}
	return p.nats.CancelRun(runID, admitted)
}

// queuePosition counts the runs with status=queued and created_at
// less than or equal to ours. The result is 1-based, matching the
// "1st in queue" copy the studio renders.
func (p *Publisher) queuePosition(ctx context.Context, runID string) (int, error) {
	if p.runs == nil {
		return 0, nil
	}
	var doc struct {
		CreatedAt time.Time `bson:"created_at"`
	}
	if err := p.runs.FindOne(ctx, bson.M{"_id": runID}).Decode(&doc); err != nil {
		return 0, err
	}
	count, err := p.runs.CountDocuments(ctx, bson.M{
		"status":     store.RunStatusQueued,
		"created_at": bson.M{"$lte": doc.CreatedAt},
	})
	if err != nil {
		return 0, err
	}
	return int(count), nil
}

// marshalIRFromSpec returns the AST.File bytes for the workflow.
// Resolution order: inline `source` (preferred in cloud mode where
// the studio SPA uploads source verbatim and the server pod has no
// shared filesystem) → `path` on local disk (fallback for tests and
// migration tooling). The runner re-parses + re-compiles, so the
// wire payload is the AST File, not the compiled IR.
func marshalAttemptIR(wf *ir.Workflow, path, source, bundleDir string) ([]byte, error) {
	if wf != nil && wf.SourceSnapshot != nil {
		return runview.MarshalSourceSnapshot(wf.SourceSnapshot)
	}
	return marshalIRFromSpec(path, source, bundleDir)
}

func marshalIRFromSpec(path, source string, bundleDirs ...string) (json.RawMessage, error) {
	var src string
	parserPath := path
	switch {
	case source != "":
		src = source
		if parserPath == "" {
			parserPath = "<inline>"
		}
	case path != "":
		body, err := os.ReadFile(path)
		if err != nil {
			// The refusal crosses to the client (a launch's 400, a
			// resume's): name the file, not its absolute path on this
			// server — the #1934 root cut, with the file's directory as
			// the root the loader would have used (#1970).
			return nil, fmt.Errorf("cloudpublisher: read %s: %s", filepath.Base(path), unit.RelTextRoot(filepath.Dir(path), err.Error()))
		}
		src = string(body)
	default:
		return nil, fmt.Errorf("cloudpublisher: launch spec has no source and no file_path; cannot serialise IR")
	}
	// A prompt's {{include}} resolves beside the file the prompt came from.
	// For a bundle launch that file is the snapshot's entry on THIS server,
	// under the name the launch bot has (a bundle's main.bot; a loose
	// catalog .bot keeps its own name), whatever directory the client named;
	// the parse is attributed to it so the includes find their files. An
	// inline upload has no files beside its source at all — its includes
	// cannot travel, and are refused below rather than looked up in the
	// server's working directory.
	bundleDir := ""
	if len(bundleDirs) > 0 {
		bundleDir = bundleDirs[0]
	}
	if bundleDir != "" {
		// Absolute, whatever the caller's form: InlinePromptIncludes
		// refuses a relative source path, which it would otherwise look
		// up in the process working directory.
		abs, err := filepath.Abs(bundleDir)
		if err != nil {
			return nil, fmt.Errorf("cloudpublisher: resolve snapshot directory %q: %w", bundleDir, err)
		}
		bundleDir = abs
		entry := "main.bot"
		if path != "" {
			entry = filepath.Base(path)
		}
		parserPath = filepath.Join(bundleDir, entry)
	}
	// The program that travels is the UNIT's: the entry's text as its main
	// — the snapshot's file, or the studio's document — with the fragments
	// its imports reach read beside the entry in the snapshot, merged into
	// one file with no import line left, since the runner compiles the AST
	// it receives and never reads a file beside it. An inline upload has no
	// files beside its source: an import it carries is refused here, with
	// the remedy, rather than compiled on the pod with its pieces missing.
	var u *unit.Unit
	var loadErr error
	if bundleDir != "" || source == "" {
		u, loadErr = unit.LoadDirWithMain(parserPath, parserPath, []byte(src))
	} else {
		u, loadErr = unit.LoadMap(map[string]string{parserPath: src}, parserPath)
		if loadErr == nil && len(u.Files) > 0 && u.Files[0].AST != nil && len(u.Files[0].AST.Imports) > 0 {
			return nil, fmt.Errorf("cloudpublisher: %w — launch the bot as a bundle", runview.ErrInlineImport)
		}
	}
	var short *unit.ShortError
	if errors.As(loadErr, &short) {
		// A load a bound cut short, a file no text the reader reads, or a
		// fragment there and not read: nothing is published of what was
		// read. The refusal is the client's — its root cut first.
		short.RelDiagnostics()
		return nil, fmt.Errorf("cloudpublisher: parse %s: %w", unit.RelTextRoot(short.Root(), parserPath), loadErr)
	}
	if loadErr != nil {
		return nil, fmt.Errorf("cloudpublisher: parse %s: %w", parserPath, loadErr)
	}
	// The refusal below crosses to the client as the 400 body `launch: %v`:
	// a disk-loaded unit's diagnostics are cut to the unit's relative names
	// (#1934's rule, on the publish path: #1970) — a no-op for a files map.
	u.RelDiagnostics()
	for _, d := range u.Diagnostics {
		if d.Severity == parser.SeverityError {
			return nil, fmt.Errorf("cloudpublisher: parse %s: %s", u.RelName(parserPath), d.Error())
		}
	}
	file := u.Merged
	if file == nil {
		return nil, fmt.Errorf("cloudpublisher: empty AST for %s", u.RelName(parserPath))
	}
	if source != "" && bundleDir == "" {
		for _, p := range file.Prompts {
			if ir.HasPromptInclude(p.Body) {
				return nil, fmt.Errorf("cloudpublisher: prompt %q uses {{include}}, which an inline launch cannot carry (the included file is not uploaded with the source) — launch the bot as a bundle", p.Name)
			}
		}
	}
	if bundleDir != "" {
		b, err := bundle.OpenDir(bundleDir)
		if err != nil {
			return nil, fmt.Errorf("cloudpublisher: open snapshotted bundle: %w", err)
		}
		if err := runview.MergeBundlePrompts(file, b); err != nil {
			return nil, err
		}
	}
	// The AST that travels must compile on a pod that has none of the files
	// beside the source: every include is resolved into its prompt body here,
	// on the server that has them. A refusal names the include as the prompt
	// wrote it — the resolved path it stats is the server's, and rides the
	// error rather than any diagnostic, so the root cut is the error's (#1970).
	if err := ir.InlinePromptIncludes(file); err != nil {
		return nil, fmt.Errorf("cloudpublisher: %w", u.RelError(err))
	}
	body, err := ast.MarshalFile(file)
	if err != nil {
		return nil, fmt.Errorf("cloudpublisher: marshal IR: %w", err)
	}
	return body, nil
}

// Drain waits for any in-flight fire-and-forget goroutines (MarkUsed
// writes, etc.) to complete or the supplied ctx to fire — whichever
// comes first. Returns the ctx error on timeout so the server's
// graceful-shutdown path can log how many writes were lost.
//
// Safe to call multiple times; concurrent calls all observe the same
// WaitGroup.
func (p *Publisher) Drain(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		p.detached.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// goSafeDetached runs fn in a tracked, panic-recovering goroutine: it
// increments the detached WaitGroup so Drain still waits for it, and
// contains any panic in the best-effort body (a MarkUsed write into a
// driver) so it can't crash the process from a goroutine the caller
// can't recover. label identifies the task in the recovery log.
func (p *Publisher) goSafeDetached(label string, fn func()) {
	p.detached.Add(1)
	go func() {
		defer p.detached.Done()
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			// A no-op unless SENTRY_DSN is set; the recovery semantics
			// are unchanged either way.
			errtrack.CapturePanicFields(r, map[string]any{"task": label, "surface": "cloudpublisher.goSafeDetached"})
			if p.logger != nil {
				p.logger.Error("cloudpublisher: detached task %q panicked: %v", label, r)
			}
		}()
		fn()
	}()
}

// checkpointCostUSD is what a run has already banked across its earlier
// attempts, 0 for a run that never checkpointed.
func checkpointCostUSD(r *store.Run) float64 {
	if r == nil || r.Checkpoint == nil {
		return 0
	}
	return r.Checkpoint.BudgetCostUSD
}

// clampBudgetToGrant caps a run's cost budget at what remains of its
// donor's allowance, and returns the wire form.
//
// This is what makes a pledge an actual ceiling rather than a hope: the
// engine enforces max_cost_usd as the run proceeds, so a run that would
// exhaust the donation stops itself. The post-hoc ledger charge is the
// final truth, but it arrives too late to protect anyone.
//
// A grant with RemainingUSD == 0 means the donor set NO spend cap, not
// "nothing left" (an exhausted donor is never selected in the first
// place) — so it imposes no ceiling. Otherwise the tightest of the
// requested override, the workflow's own declared budget, and the
// allowance wins; the clamp only ever lowers.
//
// alreadySpentUSD is what THIS run banked in its earlier attempts, and it
// must be added on a resume: the engine restores the checkpoint's
// cumulative cost into the same tracker it checks max_cost_usd against
// (runtime/checkpoint.go), whereas a grant is what the donor will lend
// NEXT. Handing the marginal figure to a cumulative tracker fails the
// budget check before the first node runs — a $6-of-$10 run coming back
// with a $4 ceiling against $6 already counted, dead on arrival.
func clampBudgetToGrant(o *ir.BudgetOverrides, wf *ir.Workflow, grant *credpool.Grant, alreadySpentUSD float64, logger *iterlog.Logger, runID string, grants ...*credpool.Grant) *queue.BudgetOverrides {
	if grant == nil || grant.RemainingUSD <= 0 {
		return budgetForWire(o)
	}
	allowance := grant.RemainingUSD
	if alreadySpentUSD > 0 {
		allowance += alreadySpentUSD
	}
	// The ATTACHMENT's draw cap is a ceiling like the donor's (ADR-164):
	// an attached run clamps to the TIGHTEST of its donors' allowances and
	// every capped attachment remaining — a capped scope whose balance was
	// mostly committed to concurrent runs must not be spendable past its
	// cap by the one run that held the largest grant. Zero = uncapped axis.
	for _, g := range grants {
		if g == nil || g.AttachmentRemainingUSD <= 0 {
			continue
		}
		if g.AttachmentRemainingUSD < allowance {
			allowance = g.AttachmentRemainingUSD
			if logger != nil {
				logger.Info("cloudpublisher: run %s cost budget capped at $%.2f by its attachment's remaining draw allowance", runID, allowance)
			}
		}
	}
	effective := ir.BudgetOverrides{}
	if o != nil {
		effective = *o
	}
	// What the run would have spent up to, absent the pool: a launch
	// override replaces the workflow's own figure (ApplyBudgetOverrides
	// semantics), and zero means unlimited.
	resolved := ir.Budget{MaxCostUSD: effective.MaxCostUSD}
	if resolved.MaxCostUSD <= 0 && !effective.UnlimitedWorkflow && wf != nil && wf.Budget != nil {
		resolved.MaxCostUSD = wf.Budget.MaxCostUSD
	}
	// The donor's allowance is a ceiling like any other, so it goes through
	// the same primitive the platform ceiling uses: lower what exceeds it,
	// impose it on a run that declared nothing, never raise.
	resolved.ClampToCeiling(&ir.Budget{MaxCostUSD: allowance})
	if effective.MaxCostUSD != resolved.MaxCostUSD && logger != nil {
		logger.Info("cloudpublisher: run %s cost budget capped at $%.2f by its donor's remaining allowance", runID, resolved.MaxCostUSD)
	}
	effective.MaxCostUSD = resolved.MaxCostUSD
	// The donor's allowance is an ABSOLUTE promise: the exit grace must
	// not spend past it, so the imposed-cap marker travels with the
	// override (ir.Budget.CapImposed on the runner side).
	effective.CapImposed = effective.CapImposed || resolved.CapImposed
	effective.DonorMaxCostUSD = allowance
	return budgetForWire(&effective)
}

// budgetForWire converts launch-time budget overrides to their queue wire
// mirror. Nil (or all-zero) overrides publish as nil so old payload diffs
// stay byte-identical and the runner's nil-check stays meaningful.
func budgetForWire(o *ir.BudgetOverrides) *queue.BudgetOverrides {
	if o == nil || o.IsZero() {
		return nil
	}
	return &queue.BudgetOverrides{
		MaxCostUSD:          o.MaxCostUSD,
		MaxTokens:           o.MaxTokens,
		MaxDuration:         o.MaxDuration,
		MaxIterations:       o.MaxIterations,
		MaxParallelBranches: o.MaxParallelBranches,
		UnlimitedWorkflow:   o.UnlimitedWorkflow,
		CapImposed:          o.CapImposed,
		DonorMaxCostUSD:     o.DonorMaxCostUSD,
	}
}

// varsAsAny upgrades a string-keyed map to interface{} so the wire
// payload can carry richer types if the launch spec ever evolves.
func varsAsAny(in map[string]string) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// queueModelOverrides converts the launch entries into the wire form the
// claiming runner applies to its executor. Nil in, nil out — an absent
// field keeps older messages byte-identical.
func queueModelOverrides(entries []runview.ModelOverrideEntry) []queue.ModelOverride {
	if len(entries) == 0 {
		return nil
	}
	out := make([]queue.ModelOverride, 0, len(entries))
	for _, e := range entries {
		out = append(out, queue.ModelOverride{Selector: e.Selector, Backend: e.Backend, Model: e.Model, Provider: e.Provider, Effort: e.Effort})
	}
	return out
}

// runModelOverrides converts the launch entries into the persisted run-doc
// form (studio display + the resume path's replay source).
func runModelOverrides(entries []runview.ModelOverrideEntry) []store.RunModelOverride {
	if len(entries) == 0 {
		return nil
	}
	out := make([]store.RunModelOverride, 0, len(entries))
	for _, e := range entries {
		out = append(out, store.RunModelOverride{Selector: e.Selector, Backend: e.Backend, Model: e.Model, Provider: e.Provider, Effort: e.Effort})
	}
	return out
}

// runFallbackOf converts the launch's run-level fallback chain into the
// persisted run-doc form (the resume path's replay source). Targetless
// stages are omitted so override-less launches stay byte-identical.
func runFallbackOf(entries []runview.FallbackEntry) store.RunFallback {
	var out store.RunFallback
	for _, e := range entries {
		if e.Backend == "" && e.Model == "" && e.Provider == "" {
			continue
		}
		out = append(out, store.RunFallbackEntry{
			Backend: e.Backend, Model: e.Model, Provider: e.Provider,
		})
	}
	return out
}

// queueFallbackOf puts the launch's run-level fallback chain on the wire.
func queueFallbackOf(entries []runview.FallbackEntry) queue.RunFallback {
	var out queue.RunFallback
	for _, e := range entries {
		if e.Backend == "" && e.Model == "" && e.Provider == "" {
			continue
		}
		out = append(out, queue.RunFallbackEntry{
			Backend: e.Backend, Model: e.Model, Provider: e.Provider,
		})
	}
	return out
}

// queueFallbackFromRun replays a run doc's persisted fallback chain onto
// a resume publication.
func queueFallbackFromRun(entries store.RunFallback) queue.RunFallback {
	if len(entries) == 0 {
		return nil
	}
	out := make(queue.RunFallback, 0, len(entries))
	for _, f := range entries {
		out = append(out, queue.RunFallbackEntry{
			Backend: f.Backend, Model: f.Model, Provider: f.Provider,
		})
	}
	return out
}

// queueOverridesFromRun replays a run doc's persisted pins onto a resume
// publication.
func queueOverridesFromRun(entries []store.RunModelOverride) []queue.ModelOverride {
	if len(entries) == 0 {
		return nil
	}
	out := make([]queue.ModelOverride, 0, len(entries))
	for _, e := range entries {
		out = append(out, queue.ModelOverride{Selector: e.Selector, Backend: e.Backend, Model: e.Model, Provider: e.Provider, Effort: e.Effort})
	}
	return out
}

func runBudgetOverrides(o *ir.BudgetOverrides) *store.RunBudgetOverrides {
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

func budgetOverridesFromRun(o *store.RunBudgetOverrides) *ir.BudgetOverrides {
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

// closedAtMargin builds the pre-exhaustion predicate ONE time per launch
// and hands it to the broker inside credpool.Request{ClosedAtMargin} — the
// single construction the live walk and the credential preview share, so
// they cannot diverge on who is near limit. An OAUTH-shaped entry whose
// freshest account reading sits at or past the margin (or was rejected)
// with a future reset is skipped; every other shape has no proactive
// signal today (plain keys, gateway keys, zai/moonshot facades) and gates
// on its provider cooldown alone — the preview says "reactive" about them
// instead of promising a margin that would never fire.
func (p *Publisher) closedAtMargin(ctx context.Context, marginPct float64) func(credpool.Pledge) (time.Time, bool) {
	if p.usageCaps == nil || p.oauthForfait == nil {
		return nil
	}
	return func(pl credpool.Pledge) (time.Time, bool) {
		if pl.Source != credpool.SourceOAuth {
			return time.Time{}, false
		}
		rec, err := p.oauthForfait.Get(ctx, pl.UserID, secrets.OAuthKind(pl.Ref))
		if err != nil || rec.Fingerprint == "" {
			return time.Time{}, false
		}
		backend := usageBackendForKind(rec.Kind)
		if backend == "" {
			return time.Time{}, false
		}
		// The scope argument collapses: an account fingerprint keys the
		// account meter wherever the entry lends from (org-tier, platform,
		// personal — one subscription, one meter).
		key := usagecap.Key(backend, usagecap.ScopePlatform, rec.Fingerprint)
		readings, err := p.usageCaps.Latest(ctx, key)
		if err != nil {
			return time.Time{}, false
		}
		for _, r := range readings {
			if r.Status == usagecap.StatusRejected || r.Utilization*100 >= marginPct {
				if !r.ResetsAt.IsZero() && r.ResetsAt.After(time.Now()) {
					return r.ResetsAt, true
				}
			}
		}
		return time.Time{}, false
	}
}

// acquireFromAttachedPools is the ATTACHED pool tier (ADR-164). The
// resolved attachment names ONE pool; the tier fills every slot the pool
// can serve that tiers 1–4 left empty — one grant per slot, the forfait
// slots before the metered keys (poolWantOrder's order), the gateway slot
// only when the attachment brought it in (the ADR-131 §5 amendment: the
// key and its canonical URL seal as the PAIR the bundle maps already
// carry). A grant the walk does not seal is released in place — its
// acquisition superseded a lease all the same, so releasedGrants carries
// it. Sealed grants append to res.grants; res.grant stays the FIRST
// sealed one, the whole-bundle semantics' answer (platform skip, budget
// clamp, poolLease).
func (p *Publisher) acquireFromAttachedPools(ctx context.Context, runID, orgID, tenantID, ownerID, botID string, view model.RouteView, att *store.RunPoolAttachment, bundle *secrets.RunBundle, apiKeyFPs map[secrets.Provider]string, apiKeyIDs sealedKeyIDs, wants credSlotWants, skips *skipTracker, skippedAPIKeys skippedAPIKeys, skippedForfaits skippedForfaits, policy sharedTierPolicy, res *credResolution) {
	if p.credPool == nil {
		return
	}
	// One resolution per launch, exactly like the legacy tier: the wants,
	// the diagnostics and the consulted line read the same walk.
	wantList, resolution := wantsFor(view)
	// The gateway want enters the vocabulary ONLY through the attachment
	// (ADR-131 §5 amended) — appended last, metered last, and asked only
	// where the run may ride a gateway route: the seal gate below answers
	// that (sharedTierPolicy.gatewayOut, gatewayRoutes.sealable), the one
	// predicate every tier filling the slot reads.
	wantList = append(wantList, credpool.Credential{Source: credpool.SourceAPIKey, Ref: string(secrets.ProviderOpenAICompatible)})
	if len(resolution.Unknown) > 0 {
		p.logger.Warn("cloudpublisher: attached pool asked for the FULL order for run %s — provider hint(s) match no known provider: %s (%s)",
			runID, strings.Join(resolution.Unknown, ","), providersSummary(resolution.Providers))
	}
	// The attachment's request shape, built once: the margin predicate (law
	// 4), the draw caps, the rank mode — the preview's and the probe's too.
	base := p.attachedPoolRequest(ctx, orgID, tenantID, ownerID, botID, att, nil)
	// The FIRST acquisition of this resolution is the attempt's takeover:
	// it supersedes whatever the run's previous attempt left open (a pod
	// killed mid-run leaves its leases open — a resume that never closed
	// them would hold every donor's slot and committed allowance until the
	// TTL). Every acquisition AFTER a grant is that grant's SIBLING (the
	// forfait and the gateway sealed side by side) and must never free it.
	sideBySide := false
	// One attempt identity for every lease this resolution opens: the
	// attempt's report settles exactly these siblings (credpool
	// ReportAttempt), never another attempt's leases of the same run.
	attemptID := uuid.NewString()
	for _, want := range wantList {
		var slot string
		switch want.Source {
		case credpool.SourceOAuth:
			slot = slotOfKind(want.Ref)
		case credpool.SourceAPIKey:
			slot = slotOfProvider(secrets.Provider(want.Ref))
		}
		// Law 1: the pool fills only EMPTY slots. A slot tiers 1–4 sealed
		// (or the routing whitelist holds out) is passed over — never
		// displaced, never duplicated.
		if slotFilled(bundle, want) || !policy.sealableSlot(slot) {
			continue
		}
		// reset_hold (ADR-164): the run's held entry of this kind leads the
		// ranking, and the lease this acquisition opens is marked held when
		// the strategy switches. A failed read of the hold degrades to the
		// ordinary ranking — named, never silent.
		var preferPledge string
		if att.Strategy.ResetHold {
			held, herr := p.credPool.HeldPledge(ctx, runID, want)
			if herr != nil {
				p.logger.Warn("cloudpublisher: run %s: the held pool entry of %s could not be read — ranking without the hold: %v", runID, want, herr)
			}
			preferPledge = held
		}
		req := base
		req.Wants = []credpool.Credential{want}
		req.RunID = runID
		req.HoldOnSwitch = att.Strategy.ResetHold
		req.PreferPledgeID = preferPledge
		req.SideBySide = sideBySide
		req.AttemptID = attemptID
		grant, released, err := p.acquireLent(ctx, req)
		if grant != nil || released != nil {
			// The resolution's first acquisition took the attempt over —
			// a grant the lent key's audience then refused included.
			sideBySide = true
		}
		if err != nil {
			// A grant its lent key's audience refused was released: the
			// acquisition superseded a lease all the same.
			var withheld *LentKeyWithheldError
			if errors.As(err, &withheld) {
				res.releasedGrants = append(res.releasedGrants, released)
				p.logger.Warn("cloudpublisher: run %s — attached pool %s abstained on slot %s: %v", runID, att.PoolID, slot, err)
				continue
			}
			// An ordinary abstention (no eligible entry for this slot): the
			// loop moves to the next slot. A near-limit skip arms the
			// durable retry on its reopen instant, per candidate.
			var nd *credpool.NoDonorError
			if errors.As(err, &nd) {
				for _, s := range nd.Skips {
					if s.Status == credpool.StatusNearLimit && !s.ReopenAt.IsZero() {
						skips.note(s.ReopenAt)
					}
				}
				// An entry only unavailable now (busy, its day or the
				// attachment's draw cap spent, cooling) is noted: a refusal
				// it alone leaves unfunded is a wait (busy_entries.go).
				p.noteBusySkips(ctx, res.busy, "the attached pool "+att.PoolID+"'s", false, nd, botID)
				p.logger.Info("cloudpublisher: run %s — attached pool %s abstained on slot %s: %v", runID, att.PoolID, slot, err)
			} else {
				p.logger.Warn("cloudpublisher: run %s — attached pool acquire failed on slot %s: %v", runID, slot, err)
			}
			continue
		}
		sealed := false
		switch grant.Source {
		case credpool.SourceOAuth:
			if policy.sealableSlot(slotOfKind(grant.Ref)) {
				setOAuthCredential(bundle, grant.Ref, grant.Payload, grant.Fingerprint, grant.RecordID, grant.RecordConnectedAt)
				bundle.PoolSourced[grant.Ref] = true
				sealed = true
			}
		case credpool.SourceAPIKey:
			prov := secrets.Provider(grant.Ref)
			if prov == secrets.ProviderOpenAICompatible {
				// The amendment's whole point: a gateway entry seals as the
				// PAIR — key + canonical URL through the one chokepoint, the
				// endpoint-aware fingerprint riding the bundle. A grant
				// carrying no URL is a pledge written before the entry's
				// model requirement: refused by name, never sealed.
				if grant.BaseURL == "" {
					p.logger.Warn("cloudpublisher: run %s — attached pool grant for an openai_compatible key carries no base URL: refused, the lease is released", runID)
				} else if policy.sealableSlot(slotOfProvider(prov)) {
					fp := grant.Fingerprint
					if fp == "" {
						fp = secrets.APIKeyFingerprint(prov, string(grant.Payload), grant.BaseURL)
					}
					setAPIKey(bundle, prov, string(grant.Payload), grant.BaseURL, fp, false)
					noteSealedAPIKey(apiKeyFPs, apiKeyIDs, wants, prov, sealedKey{id: grant.KeyID, fingerprint: fp, max: grant.KeyMaxConcurrentRuns, name: grant.KeyName})
					bundle.PoolSourced[string(prov)] = true
					sealed = true
				}
			} else if policy.sealableSlot(slotOfProvider(prov)) {
				fp := grant.Fingerprint
				if fp == "" {
					fp = secrets.APIKeyFingerprint(prov, string(grant.Payload), "")
				}
				setAPIKey(bundle, prov, string(grant.Payload), "", fp, false)
				noteSealedAPIKey(apiKeyFPs, apiKeyIDs, wants, prov, sealedKey{id: grant.KeyID, fingerprint: fp, max: grant.KeyMaxConcurrentRuns, name: grant.KeyName})
				bundle.PoolSourced[string(prov)] = true
				sealed = true
			}
		}
		if sealed {
			if res.grant == nil {
				res.grant = grant
			}
			res.grants = append(res.grants, grant)
			note := ""
			if grant.Source.Metered() {
				note = ", metered"
			}
			p.logger.Info("cloudpublisher: run %s — attached pool %s sealed slot %s (%s%s)", runID, att.PoolID, slot, grant.Credential, note)
		} else {
			p.logger.Info("cloudpublisher: run %s — attached pool grant %s not sealed (slot refused by the routing whitelist, or a gateway grant without its URL): lease released, the walk continues", runID, grant.String())
			p.credPool.ReleaseGrant(ctx, grant)
			res.releasedGrants = append(res.releasedGrants, grant)
		}
	}
}

// attachedPoolRequest is an attached pool's Request as the attachment shapes
// it (ADR-164): the named pool, the attachment's draw scope and its
// borrower-side caps, the strategy's rank mode and — when the frozen triggers
// answer usage_window — its margin predicate (law 4). One constructor for the
// live walk (which adds the run's own fields: its id, the hold, the attempt,
// side by side), the credential preview (whose candidates are then the ones
// the walk would draw now) and the gateway probe (which reads existence and
// audience only, attachedGatewayHold).
func (p *Publisher) attachedPoolRequest(ctx context.Context, orgID, tenantID, ownerID, botID string, att *store.RunPoolAttachment, wants []credpool.Credential) credpool.Request {
	var marginFn func(credpool.Pledge) (time.Time, bool)
	if slices.Contains(att.Strategy.Triggers, "usage_window") {
		// The frozen list is the EFFECTIVE one (defaults applied at the
		// fold): usage_window present = the strategy answers exhaustion.
		marginFn = p.closedAtMargin(ctx, strategyMargin(att.Strategy))
	}
	return credpool.Request{
		OrgID: orgID, TenantID: tenantID, UserID: ownerID, BotID: botID,
		Wants: wants, PoolIDs: []string{att.PoolID},
		AttachmentID: att.ScopeID,
		DrawLimits:   credpool.DrawLimits{MaxRunsPerDay: att.Limits.MaxRunsPerDay, MaxUSDPerDay: att.Limits.MaxUSDPerDay},
		RankMode:     credpool.StrategyMode(att.Strategy.Mode), ClosedAtMargin: marginFn,
	}
}

// strategyMargin resolves the frozen margin: nil means the pool package's
// default (85%).
func strategyMargin(s store.RunPoolStrategy) float64 {
	if s.MarginPct == nil {
		return credpool.DefaultMarginPct
	}
	return *s.MarginPct
}

// slotFilled reports whether the bundle already holds a credential of the
// want's kind — law 1's per-slot gate.
func slotFilled(bundle *secrets.RunBundle, want credpool.Credential) bool {
	switch want.Source {
	case credpool.SourceOAuth:
		return len(bundle.OAuthCredentials[want.Ref]) > 0
	case credpool.SourceAPIKey:
		return bundle.APIKeys[secrets.Provider(want.Ref)] != ""
	}
	return false
}

// resumeCauseOfSpec is the cause a resume's trigger knows beyond the run's
// prior status (ADR-184): a resume the platform scheduled once capacity came
// back is a capacity retry. Empty leaves it to the prior status and the claim.
func resumeCauseOfSpec(spec runview.ResumeSpec) store.AttemptCauseKind {
	if spec.Automatic {
		return store.AttemptCapacityRetry
	}
	return ""
}
