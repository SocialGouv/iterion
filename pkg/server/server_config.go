package server

import (
	"context"
	"embed"
	"github.com/SocialGouv/iterion/pkg/server/cloudpublisher"
	"time"

	"github.com/SocialGouv/iterion/pkg/assistantmission"
	"github.com/SocialGouv/iterion/pkg/audit"
	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/auth/desktopsso"
	"github.com/SocialGouv/iterion/pkg/auth/oidc"
	"github.com/SocialGouv/iterion/pkg/auth/orgsso"
	"github.com/SocialGouv/iterion/pkg/auth/wsticket"
	"github.com/SocialGouv/iterion/pkg/backend/mcp"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/budgetfloor"
	"github.com/SocialGouv/iterion/pkg/cloud/metrics"
	"github.com/SocialGouv/iterion/pkg/cloud/orgsweep"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/configshare"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/connector/intake"
	"github.com/SocialGouv/iterion/pkg/connector/poller"
	"github.com/SocialGouv/iterion/pkg/credpool"
	"github.com/SocialGouv/iterion/pkg/credusage"
	"github.com/SocialGouv/iterion/pkg/dispatcher"
	"github.com/SocialGouv/iterion/pkg/dispatcher/boardmongo"
	"github.com/SocialGouv/iterion/pkg/dispatcher/native"
	"github.com/SocialGouv/iterion/pkg/eventbus"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/knowledge"
	"github.com/SocialGouv/iterion/pkg/lease"
	"github.com/SocialGouv/iterion/pkg/legal"
	"github.com/SocialGouv/iterion/pkg/marketplace"
	"github.com/SocialGouv/iterion/pkg/modelprefs"
	"github.com/SocialGouv/iterion/pkg/orgusage"
	"github.com/SocialGouv/iterion/pkg/pat"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/pluginsource"
	"github.com/SocialGouv/iterion/pkg/pricefeed"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/runview/runstream"
	"github.com/SocialGouv/iterion/pkg/runwatch"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/usagecap"
	"github.com/SocialGouv/iterion/pkg/usernotify"
	"github.com/SocialGouv/iterion/pkg/usernotify/webpush"
	"github.com/SocialGouv/iterion/pkg/valkey"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// StaticFS embeds the built studio so any importer (the server
// itself, and the desktop GUI's asset proxy) can serve it. Exported
// because cmd/iterion-desktop relies on it to ship the SPA inside the
// GUI binary — that way UI updates don't require a daemon restart.
//
//go:embed all:static
var StaticFS embed.FS

// Config holds the server configuration.
type Config struct {
	Port        int      // HTTP port (default 4891). Pass 0 for an OS-assigned random port.
	Bind        string   // bind address (default "127.0.0.1"; use "0.0.0.0" only with explicit user opt-in)
	ExamplesDir string   // path to examples directory
	WorkDir     string   // root directory for file operations
	StoreDir    string   // run store directory (default: <WorkDir>/.iterion)
	RunEnv      []string // project-specific child environment; never installed process-wide
	OpenBrowser bool     // open browser on start

	// RecoveryPassive is a local, loopback-only operational-recovery mode.
	// The HTTP surface, assistant chat and explicit run actions stay live, but
	// ListenAndServe starts no autonomous worker: no dispatcher, watch sweep,
	// admission/reconciliation loop, notification delivery or cleanup reaper.
	// It exists to let an operator safely ask the assistant for a recovery
	// proposal before normal automation is allowed to observe the same store.
	RecoveryPassive bool

	// SkipProjectRegistration disables the boot-time call to the
	// shared project registry (~/.config/Iterion/config.json's
	// recent_projects). Tests set this to true so the user's real
	// recents list isn't polluted with /tmp paths from every
	// `newTestServer(t)`. Production (desktop launcher + CLI studio
	// mode) leaves it false so the launched WorkDir surfaces in the
	// switcher.
	SkipProjectRegistration bool

	// AuthService is the multitenant authentication service. When
	// non-nil, every /api/* request is gated by authMiddleware. CLI
	// local mode leaves this nil and DisableAuth=true so the studio
	// process trusts its TTY user (legacy behaviour).
	AuthService *auth.Service

	// AuthSigner is the JWT verifier used by middleware to validate
	// access tokens. Required when AuthService is set.
	AuthSigner *auth.JWTSigner

	// OIDCRegistry maps provider slugs ("google", "github", "sso")
	// to their connectors. nil disables every OIDC route.
	OIDCRegistry *oidc.Registry

	// OIDCStates persists per-flow PendingAuth records between
	// /start and /callback. Defaults to an in-memory store when nil.
	OIDCStates oidc.StateStore

	// DesktopTickets persists single-use desktop SSO exchange tickets between
	// the OIDC callback (mint) and /api/auth/desktop/exchange (redeem), which
	// can hit different replicas. Defaults to an in-memory store when nil;
	// the cloud control plane wires a Mongo-backed store.
	DesktopTickets desktopsso.Store

	// WSTickets persists single-use WS tickets between POST /api/ws/ticket
	// (mint) and the WS upgrade (redeem), so a client authenticates the WS
	// with an opaque ?ticket= instead of a long-lived JWT in the URL.
	// Defaults to in-memory; the cloud control plane wires Mongo.
	WSTickets wsticket.Store

	// CookieDomain narrows the auth cookies' Domain attribute. Empty
	// means host-only cookie (recommended).
	CookieDomain string

	// CookieSecure forces the Secure flag on auth cookies. Should
	// always be true in production. Defaults to false in test/dev.
	CookieSecure bool

	// AccessTTL is the access JWT lifetime; the auth cookie's
	// MaxAge mirrors it. Defaults to AuthSigner.AccessTTL().
	AccessTTL time.Duration

	// RefreshTTL is the refresh cookie / session lifetime.
	// Defaults to 30d.
	RefreshTTL time.Duration

	// PublicURL is the externally-reachable origin (e.g.
	// https://iterion.example) used to build OIDC redirect URIs.
	PublicURL string

	// CanonicalRedirect sends browser document navigations arriving on any
	// other host to PublicURL. /api/ is never redirected, so webhooks, the
	// CLI and the SDK keep answering on every host.
	CanonicalRedirect bool

	// Legal is the operator's published legal surface (ADR-160): the
	// documents loaded at startup from ITERION_LEGAL_DOCUMENTS_DIR, the
	// contact address and the accessibility declaration. Served public on
	// GET /api/legal/{slug} and summarised in /api/server/info; the zero
	// value publishes nothing (404, no link).
	Legal legal.Surface

	// SignupMode is "open" or "invite_only"; surfaced to the SPA.
	SignupMode string

	// DisableAuth bypasses every auth check — DEV ONLY.
	DisableAuth bool

	// ApiKeys is the BYOK store. When non-nil, the server registers
	// /api/teams/:id/api-keys + /api/me/api-keys and the cloud
	// publisher resolves keys at launch time.
	ApiKeys secrets.ApiKeyStore

	// ConfigShares backs the scoped self-service config-share editor. When
	// nil, the server defaults to an in-memory store (local/desktop); cloud
	// wires a persistent (Mongo) store. The routes additionally require
	// GenericSecrets + Sealer (to resolve the repo's forge_token).
	ConfigShares configshare.Store

	// GenericSecrets stores workflow/user secrets addressable by name
	// from the DSL `secrets:` block. Plaintexts are sealed at rest and
	// are only resolved into per-run sealed bundles by the cloud publisher.
	GenericSecrets secrets.GenericSecretStore

	// Webhook* wire the inbound webhook spine. When WebhookConfigs is
	// non-nil (and the auth stack is present), the server registers the
	// per-org webhook CRUD under /api/teams/:id/webhooks and the inbound
	// /api/webhooks/{provider}/{id} routes.
	WebhookConfigs    webhooks.ConfigStore
	WebhookDeliveries webhooks.DeliveryStore
	WebhookCounter    webhooks.Counter
	// WebhookDeferred parks synchronize-lane review launches for a quiet
	// window (the push debounce, ITERION_WEBHOOK_SYNC_DEBOUNCE). nil →
	// every push launches immediately, as before.
	WebhookDeferred webhooks.DeferredLaunchStore
	// ConnectorIntakes is the durable intake a connector ingress writes an
	// accepted delivery to (ADR-168 §8). Non-nil alongside WebhookConfigs →
	// POST /api/webhooks/c/{id} is registered.
	ConnectorIntakes intake.Store
	// ConnectorPollers is the durable state of the connector pollers
	// (ADR-168 §7): non-nil alongside ConnectorIntakes, the trigger store and
	// the connection plane → the elected poller runs, and a subscription to
	// a polled trigger may be saved.
	ConnectorPollers poller.Store
	// ConnectorIntakeRetention is how long an intake row is kept, its dedup
	// window included (ITERION_CONNECTOR_INTAKE_RETENTION; 0 keeps rows).
	ConnectorIntakeRetention time.Duration
	// ConnectorIntakeBacklogMax caps a tenant's unprocessed intakes
	// (ITERION_CONNECTOR_INTAKE_BACKLOG_MAX; 0 = no cap).
	ConnectorIntakeBacklogMax int

	// OrgUsage is the per-org monthly run/cost metering counter. When
	// non-nil, every launch (REST, resume, webhook) passes the
	// gateLaunch quota checks and increments the month's run counter;
	// the usage REST views read it back. nil → no metering (local mode).
	OrgUsage orgusage.Counter

	// CredUsage, when non-nil, is the per-CREDENTIAL monthly ledger the
	// runner feeds and the /credentials/usage views read. nil leaves those
	// routes unregistered — the org bucket stays the only usage answer.
	CredUsage credusage.Counter

	// CredPool* wire the mutualised credential pool (pkg/credpool): the
	// contributor-lent LLM subscriptions a run with no credential of its
	// own can draw on. All four must be non-nil together — the stores back
	// the donor + operator REST surfaces, the Broker backs selection and
	// the abandoned-lease sweeper. nil → no pool tier anywhere.
	CredPoolBroker  *credpool.Broker
	CredPoolPools   credpool.PoolStore
	CredPoolPledges credpool.PledgeStore
	CredPoolLeases  credpool.LeaseStore
	CredPoolLedger  credpool.Ledger
	// CredPoolAttachments is the scope-scoped pool attachment store
	// (ADR-164). Non-nil together with the broker: nil → no attachment
	// ever resolves, the fold answers nil, and every run keeps today's
	// pool behavior.
	CredPoolAttachments credpool.AttachmentStore
	// PoolUsageProbe is the subscription usage probe the pool-signal-sync
	// reconciler refreshes the attached pools' readings with — the same
	// probe the launch path's stale-but-suggestive fallback runs, wired
	// beside CredPoolAttachments. nil → the reconciler never starts.
	PoolUsageProbe cloudpublisher.UsageProbe

	// Audit, when non-nil, persists control-plane mutations (org
	// status, secrets/bindings/webhooks CRUD, member changes…) and
	// enables GET /api/teams/{id}/audit + /api/admin/audit.
	Audit audit.Store
	// UsageCapSettings, when non-nil, is the platform runtime-settings
	// store (usage-cap percentages, DB-backed over the ITERION_USAGE_CAP_*
	// env defaults). Enables the super-admin
	// GET/PUT /api/admin/settings/usage-caps routes and switches the
	// /healthz usage_cap echo to the EFFECTIVE (db-or-env) values.
	UsageCapSettings usagecap.SettingsStore
	// UsageCaps, when non-nil, is the fleet's shared ledger of usage-window
	// readings (pkg/usagecap Store — written by every runner, read by the
	// launch walk). Enables the super-admin
	// DELETE /api/admin/usage-readings/{fingerprint} escape hatch.
	UsageCaps usagecap.Store
	// OrgDefaults are the platform-wide launch limits applied when a
	// team has no per-org override. Zero values mean "no limit".
	OrgDefaults OrgLimitDefaults

	// PATs, when non-nil, enables personal access tokens: the
	// /api/me/tokens CRUD plus `iap_` bearer authentication in
	// requireAuth. PATMaxTTL (0 = none) caps every token's lifetime
	// regardless of what the caller requests.
	PATs      pat.Store
	PATMaxTTL time.Duration

	// Queue is the cloud-mode NATS connection (*natsq.Conn). When
	// non-nil the server registers the super-admin DLQ endpoints and
	// starts the orphan-run sweeper (paired with a Mongo store).
	//
	// Typed as the narrow QueueBackend interface rather than the
	// concrete type: pass a real *natsq.Conn or nothing at all —
	// never a nil *natsq.Conn, which would read as "wired" here.
	Queue QueueBackend

	// BotBindings is the policy wrapper over GenericSecrets: it maps a
	// stored org/user secret to a bot under the workflow's declared
	// name. When non-nil, the server registers the bot-binding CRUD and
	// the cloud publisher consults it during secret resolution.
	BotBindings secrets.BotSecretBindingStore

	// ForgeConnections + ForgeIntegrations wire the OUTBOUND forge
	// integration layer (pkg/forge): connect a GitLab/GitHub/Forgejo repo
	// via OAuth/PAT and auto-provision the inbound webhook + token binding
	// when a bot is enabled on it. Both (plus WebhookConfigs + GenericSecrets
	// + Sealer + the auth stack) must be present for /api/teams/:id/forge/*
	// and the OAuth callback to register.
	ForgeConnections  connection.ForgeStore
	ForgeIntegrations forge.RepoIntegrationStore
	// Connections + ConnectorCatalog wire the connector-connection CRUD
	// (pkg/connection, ADR-098): /api/teams/:id/connections, tenant-scoped in
	// the store's signature. The catalog resolves the package a credential is
	// pinned against at creation; Sealer (above) seals it. All three plus the
	// auth stack must be present for the routes to register — cloud wires the
	// Mongo twin and the baked catalog; local mode leaves them nil, where
	// `iterion connections` is the surface.
	Connections      connection.Store
	ConnectorCatalog connection.Catalog
	// ConnectorPackageStore wires the durable distribution tiers (#2757):
	// when set, the facade's per-grant catalog composes team → platform →
	// baked (connection.CloudCatalogs) for the grant's tenant. Nil leaves the
	// static ConnectorCatalog serving every call.
	ConnectorPackageStore connection.PackageStore
	// ConnectorCatalogForRun builds the catalog ONE run's facade calls
	// resolve through, from that run's own workspace and trust — the shape
	// runview.LocalConnectors already resolves nodes through. Local launches
	// wire it; nil (cloud) leaves ConnectorCatalog serving every call, whose
	// catalog holds no workspace tier at all.
	ConnectorCatalogForRun func(workDir string, trust connection.ActionTrust) (connection.Catalog, error)
	// BoardBindings ties each team to one forge PROJECT board (ADR-097).
	// Absent (local mode) self-disables the board endpoints and the periodic
	// reconciliation worker.
	BoardBindings forge.BoardBindingStore
	// ProvisionApprovals parks team-admin provisioning requests pending an
	// org admin's decision when Org.RequireProvisionApproval is set. Nil
	// disables the approval gate (every org behaves as if the flag were off).
	ProvisionApprovals forge.ProvisionApprovalStore
	// ForgeOAuthApps holds per-tenant, per-instance forge OAuth-app
	// credentials (sealed client_secret). The connect flow resolves an app
	// from this store for a (tenant, provider, base URL); an instance with no
	// registered app only accepts the PAT fallback. Replaces the legacy
	// process-global ITERION_FORGE_*_OAUTH_* env map.
	ForgeOAuthApps forge.OAuthAppStore
	// ForgeGitHubApp is the global GitHub-App identity for the
	// installation-token connect mode. Empty → that mode is unavailable.
	ForgeGitHubApp ForgeGitHubAppConfig
	// DisableForgeBrandAvatar turns off the connect-time upload of the
	// iterion-bot avatar onto a bot identity (ITERION_FORGE_BRAND_AVATAR=off).
	// The explicit apply action on a connection stays available.
	DisableForgeBrandAvatar bool

	// PluginSources holds team-scoped, git-hosted org-private plugins
	// (pkg/pluginsource). Non-nil registers /api/teams/:id/plugin-sources;
	// nil answers 501 there. The durable counterpart to a plugin installed
	// into a pod's iterion home, which a restart silently loses.
	PluginSources pluginsource.Store
	// PluginSourceFetcher is what POST/PATCH /plugin-sources verify a source
	// with before persisting it (clone + parse the manifest + read the
	// contributions — the same materialisation a launch performs). Nil skips
	// the verification, with a warning per registration: a source accepted
	// unverified is only found broken by the launches that skip it.
	PluginSourceFetcher *pluginsource.Fetcher

	// BotSources holds team-authored bot bundles (pkg/botsource). Non-nil
	// registers /api/teams/:id/bot-sources and enables cloud bot editing
	// (server_info.bot_editing_enabled); nil answers 501 there. The writable,
	// tenant-scoped counterpart to the read-only catalog baked into the image.
	BotSources botsource.Store

	// BotRolesSettings / SandboxSettings are the platform runtime-settings
	// family stores (pkg/platformcfg): role→bot-id overrides for the
	// webhook lanes, and the runtime-mutable sandbox default image. Nil
	// keeps the hardcoded/env defaults (local mode).
	BotRolesSettings platformcfg.Store[platformcfg.BotRoles]
	// PriceFeedConfigs / PriceFeedStates are the gateway price feed's
	// stores (ADR-163): one feed-list document per scope (the platform,
	// each org, each team), one state document per (scope, feed). Nil
	// (local mode) disables the feed entirely — the operator table is the
	// floor, the reconciler does not campaign, and the routes answer the
	// empty view.
	PriceFeedConfigs pricefeed.ConfigStore
	PriceFeedStates  pricefeed.StateStore
	// RunnerPoolsSettings is the sovereign-pool registry (#2029): which
	// pools exist and their lifecycle state. Nil = no pools (every team
	// reads unmapped).
	RunnerPoolsSettings platformcfg.Store[platformcfg.RunnerPools]
	SandboxSettings     platformcfg.Store[platformcfg.Sandbox]
	// BotVarsSettings is the bot-variable override family: DB-resolved
	// values for the `${ITERION_X:-default}` expansions bots declare, so
	// re-tuning a bot (model pin, reasoning effort) is a settings write,
	// not a Helm change + rollout. Nil keeps env-only expansion.
	BotVarsSettings platformcfg.Store[platformcfg.BotVars]
	// MaintenanceSettings is read on each admission, without a stale cache.
	MaintenanceSettings platformcfg.Store[platformcfg.Maintenance]
	// BudgetFloorSettings is the capacity-reservation family (pkg/budgetfloor):
	// which workloads hold a band of the shared budget, and which
	// repositories are capped inside it. Nil leaves both unenforced.
	BudgetFloorSettings platformcfg.Store[budgetfloor.Policy]
	// BudgetFloorResolver shares ONE resolver with the cloud publisher so an
	// admin write reaches the credential walk immediately.
	BudgetFloorResolver *platformcfg.Resolver[budgetfloor.Policy]
	// SandboxResolver, when non-nil, is the SHARED TTL resolver over
	// SandboxSettings, also handed to the cloud publisher — one instance,
	// so the admin PUT's Invalidate reaches publish-time pinning on the
	// same replica. Nil (tests/local) builds a private one.
	SandboxResolver *platformcfg.Resolver[platformcfg.Sandbox]
	// BotVarsResolver, when non-nil, is the SHARED TTL resolver over
	// BotVarsSettings, also installed as ir.SetEnvOverlay by the cmd
	// wiring — one instance, so the admin PUT's Invalidate reaches the
	// same replica's expansions immediately. Nil builds a private one.
	BotVarsResolver *platformcfg.Resolver[platformcfg.BotVars]
	// PlatformCredentialsSettings is the audience family for the PLATFORM
	// credential tier: which tenants may draw on the deployment's own keys.
	// Nil, or a record that does not enforce, admits every tenant — the
	// behaviour before the family existed.
	PlatformCredentialsSettings platformcfg.Store[platformcfg.PlatformCredentials]
	// PlatformCredentialsResolver, when non-nil, is the SHARED TTL resolver
	// over it, also handed to the cloud publisher. It matters more here than
	// for its siblings: the publisher is the ONLY consumer, so a private
	// resolver on the server would make the admin PUT's Invalidate reach
	// nothing at all and the flip land only after the TTL.
	PlatformCredentialsResolver *platformcfg.Resolver[platformcfg.PlatformCredentials]

	// MemoryStore backs the shared-knowledge REST surface
	// (/api/memory/*). nil → the local filesystem store. Cloud mode
	// passes the Mongo store so the studio reads the tenant's memory.
	MemoryStore knowledge.MemoryStore

	// RunSecrets is the per-run sealed bundle store. Required when
	// ApiKeys is set.
	RunSecrets secrets.RunSecretsStore

	// Sealer is the AES-GCM sealer used to encrypt API keys at rest
	// and run-scoped bundles in flight. Required when ApiKeys is set.
	Sealer secrets.Sealer

	// OrgSSO is the per-tenant SSO provider store (per-org Keycloak +
	// GitHub team-gating). When non-nil, the server registers
	// /api/teams/{id}/sso/* CRUD, resolves per-org "oidc-org-<id>"
	// connectors, and surfaces a tenant's providers on
	// /api/auth/providers?org=<slug>. Requires Sealer + AuthService.
	OrgSSO orgsso.Store

	// OrgDomains is the per-tenant verified email-domain store gating per-org
	// SSO auto-link. When set, /api/teams/{id}/sso/domains CRUD is registered.
	OrgDomains orgsso.DomainStore

	// OAuthForfait is the per-user OAuth credential store. When
	// non-nil, the server registers /api/me/oauth/* endpoints and
	// the cloud publisher injects sealed credentials.json /
	// auth.json blobs into the run bundle for runs that don't have
	// a BYOK API key for the relevant provider.
	OAuthForfait secrets.OAuthStore

	// OAuthPending backs the browser OAuth (authorization-code + PKCE)
	// flow — the short-lived per-(owner,kind) PKCE state held between
	// /authorize/start and /authorize/complete. When non-nil (and a
	// client id is configured) the studio can connect a forfait without
	// `claude login` or pasting a credentials.json file.
	OAuthPending secrets.OAuthPendingStore

	// AnthropicOAuthClientID is the OAuth client id used to run the
	// browser connect flow and to refresh Claude Code subscription
	// tokens. Empty refuses the connect route and skips the refresh of
	// the claude_code kind; the config layer defaults it to the public
	// Claude Code client, so it is empty only by explicit override.
	AnthropicOAuthClientID string
	// CodexOAuthClientID is the operator override for Codex refreshes;
	// empty, the refresh derives the id from the uploaded credential.
	// The periodic sweep starts when either id is set, so with both
	// empty no kind is swept (oauthRefreshWorker).
	CodexOAuthClientID string

	// Store overrides the default filesystem store with a caller-
	// supplied implementation (typically the cloud Mongo+S3 store).
	// When non-nil, StoreDir + the .iterion auto-discovery are
	// ignored and the supplied store is wired into runview.NewService
	// directly. Plan §F (T-30).
	Store store.RunStore

	// RunWatches persists assistant→target run watches and their delivery
	// episodes. Cloud wiring supplies the Mongo implementation; local mode
	// derives a filesystem store beside the run store when this is nil.
	RunWatches runwatch.Store

	// AssistantMissions persists bounded assistant control loops. Cloud
	// wiring supplies Mongo; local mode derives an FS twin beside run.json.
	AssistantMissions assistantmission.Store

	// Leases elects the replica that runs each singleton net — the
	// merge-gate sweep first (pkg/lease). Nil derives it: the Mongo store on
	// Store's database in cloud mode, an in-memory one otherwise, where every
	// lease is this process's own.
	Leases lease.Store

	// LaunchPublisher, when non-nil, routes the run console's Launch /
	// Resume / Cancel through the cloud queue instead of spawning the
	// runtime in-process. Used by `iterion server` in cloud mode
	// (T-31, T-32, T-33).
	LaunchPublisher runview.LaunchPublisher

	// StreamSource, when non-nil, replaces the in-process EventBroker /
	// RunLogBuffer machinery for live + historical WS delivery. Cloud
	// mode wires a Mongo change-stream source so the WS handler sees
	// runner-pod writes. ADR-053.
	StreamSource runstream.Source

	// ReadinessChecks, when non-nil, are invoked by /readyz to verify
	// every external dependency (Mongo, NATS, S3) is reachable. Each
	// entry is run with a sub-context bounded by ReadinessTimeout (1s
	// by default) so a slow dependency cannot stall the probe past
	// the kubelet's readiness window. Empty in local mode.
	ReadinessChecks map[string]ReadinessCheck

	// ReadinessTimeout caps each ReadinessCheck individually. Defaults
	// to 1s when zero.
	//
	// Keep it well BELOW the kubelet's probe period (5s in the chart).
	// Checks run concurrently and a check still running from an earlier
	// probe is reported as stalled rather than re-launched — so a value
	// above the period would make a slow-but-honest dependency read as
	// stalled. It must also stay below the probe's own timeoutSeconds,
	// since the handler can take ReadinessTimeout + readinessWaitGrace.
	ReadinessTimeout time.Duration

	// ShutdownDelay is the lame-duck window Shutdown holds open after
	// flipping /readyz to 503 and before tearing anything down, so the
	// endpoints controller has time to pull this pod out of the Service.
	// Zero (the default) tears down without pausing — right for the
	// desktop app, tests and a Ctrl-C'd local studio; cloud wiring sets it
	// from ITERION_SHUTDOWN_DELAY. The caller's Shutdown context must
	// budget for it on top of the teardown itself.
	//
	// Zero does NOT mean /readyz keeps answering 200: the flip is
	// unconditional, so the probe stays honest for however long the
	// teardown itself takes. The delay only controls the pause before it.
	ShutdownDelay time.Duration

	// Mode advertises the deployment mode in the health response.
	// Defaults to "local" when empty for backward compat with callers
	// that don't set it.
	Mode string

	// RunnerEpoch is the generation stamped on every published RunMessage.
	// Superseded keeps a regressive pod live but out of Service and prevents
	// ListenAndServe from starting background workers; the queue backend also
	// rejects publication as a second line of defence.
	RunnerEpoch    uint64
	HighWaterEpoch uint64
	Superseded     bool
	// ClaimRunnerEpoch runs after the HTTP listener has bound but before the
	// server starts any background worker or accepts traffic. It returns the
	// final durable rollout state for this process. Nil is the local-mode path.
	ClaimRunnerEpoch func() (highWater uint64, superseded bool, err error)
	// FleetRegistry is the live fleet the engine floor reads — one record
	// per server and runner process (natsq.Conn.FleetMembers). Nil in local
	// mode, where server and engine are one process and this build answers
	// for both halves (engine_floor.go).
	FleetRegistry FleetRegistry

	// TrustedProxyCIDRs is the allowlist of CIDR ranges whose forwarded
	// client address we believe — X-Forwarded-For, RFC 7239 Forwarded and
	// X-Real-IP. Empty (the default) means no forwarded header is ever
	// trusted: the client of a request is the socket address, which
	// defeats spoofing by an unprivileged client that sends its own
	// header. Set it only when the server sits behind a known L7
	// proxy/ingress that rewrites the header on every request, and no
	// wider than that proxy's own range.
	//
	// It is also what makes the auth rate limiter per-client behind such
	// a proxy: left empty, every request carries the proxy's address and
	// the whole instance shares one bucket (#2673). Filled from
	// ITERION_AUTH_TRUSTED_PROXY_CIDRS (cmd/iterion/server.go); the local
	// studio leaves it empty, nothing sitting in front of a loopback
	// listener.
	TrustedProxyCIDRs []string

	// TrustedProxyHops is how many APPENDING proxies of the operator's own
	// sit in front — the number of the forwarded chain's rightmost entries
	// our infrastructure wrote. 0 is one, the shape the chart ships.
	//
	// It is the bound the right-to-left chain reader stops at, and so the
	// bound on how far a client's own entries reach: a client inside a
	// trusted range writes entries of its own, and only the count tells
	// them from a proxy's (#2673). Filled from
	// ITERION_AUTH_TRUSTED_PROXY_HOPS (cmd/iterion/server.go).
	TrustedProxyHops int

	// ForwardedHeader is the ONE header a trusted peer names the client
	// with — the mechanism the OPERATOR declares, never the one a request
	// picks. Empty is X-Forwarded-For, what every ingress controller
	// writes. "Forwarded" is read with the RFC 7239 grammar; any other
	// name is a comma-separated address list, so X-Real-IP and a CDN's
	// CF-Connecting-IP or True-Client-IP work as themselves.
	//
	// Reading whichever mechanism a request happens to carry would hand
	// the choice to the client: a proxy that computes the client into
	// X-Real-IP and passes X-Forwarded-For through untouched loses to the
	// header the client wrote (#2673). Filled from
	// ITERION_AUTH_FORWARDED_HEADER (cmd/iterion/server.go), which
	// pkg/config refuses at boot when it is not a single field name.
	ForwardedHeader string

	// Metrics, when non-nil, lets the server publish iterion_ws_connections
	// gauge updates as run-console clients connect / disconnect. Other
	// cloud metrics live on the runner / publisher side.
	Metrics *metrics.Registry

	// BrowserRegistry tracks active Chromium CDP sessions for the
	// studio's Browser pane (PR 3 of the browser-simulation feature).
	// When non-nil, the server registers GET
	// /api/runs/{id}/browser/cdp and proxies CDP frames to the
	// matching session. Local + cloud builds wire an in-memory
	// registry shared with the runtime; tests can pass a hand-rolled
	// mock to validate the WS proxy independently of Chromium.
	BrowserRegistry mcp.BrowserRegistry

	// NativeTrackerStore, when non-nil, exposes the dispatcher's native
	// kanban tracker under /api/v1/native/* (issues CRUD + board) so
	// the studio SPA can render the Board view.
	NativeTrackerStore *native.Store

	// TriggerStore, when non-nil alongside NativeTrackerStore, activates the
	// event-driven trigger spine: Serve starts a trigger coordinator that
	// tails native-board transitions, matches them against the stored
	// trigger.Subscriptions, and promotes matching cards (stamping their bot)
	// so the dispatcher picks them up immediately instead of at the next poll.
	// It also backs the /api/v1/triggers subscription CRUD. nil = spine off.
	TriggerStore trigger.SubscriptionStore

	// PushSubscriptions, NotificationPrefs and NotificationSent wire the
	// user-notification stack (pkg/usernotify): browser Web Push for a run
	// pausing on a human form and for run outcomes. All three non-nil +
	// the VAPID keypair set ⇒ the dispatcher starts, the reconciliation
	// sweep runs (when NotifiableRuns is wired), and the
	// /api/v1/notifications/* routes activate. nil ⇒ feature off.
	PushSubscriptions webpush.SubscriptionStore
	NotificationPrefs usernotify.PrefsStore
	NotificationSent  usernotify.SentStore

	// ModelPrefs persists an operator's chosen model/backend/effort per
	// opaque scope key (the studio passes a bot id), so the assistant's model
	// survives the session instead of being re-picked on every launch. File-
	// backed in local mode, Mongo in cloud. nil ⇒ /api/v1/preferences/model
	// 404s and the studio falls back to per-launch choices.
	ModelPrefs modelprefs.Store
	// WebPushVAPIDPublicKey / WebPushVAPIDPrivateKey are the shared VAPID
	// sender identity (public key is exposed via server_info by design);
	// WebPushSubscriber is the VAPID contact (mailto:).
	WebPushVAPIDPublicKey  string
	WebPushVAPIDPrivateKey string
	WebPushSubscriber      string
	// WebPushMaxSubscriptions bounds the push subscriptions one account may
	// register (config.WebPushConfig.MaxSubscriptions); 0 means no bound.
	WebPushMaxSubscriptions int
	// EventsBus, when non-nil, is the shared trigger-event spine the
	// usernotify dispatcher subscribes on (the cloud NATSBus — queue-group
	// delivery ⇒ exactly one replica handles each event). nil → the
	// dispatcher falls back to the local trigger coordinator's in-proc bus.
	EventsBus eventbus.Bus
	// NotifiableRuns is the reconciliation sweep's scan seam (the Mongo
	// store's ListNotifiableRuns). nil → no sweep (bus-only delivery).
	NotifiableRuns usernotify.ListNotifiableRuns

	// AlertsWebhookURL enables the OPERATOR alert dispatcher
	// (alert.OpsDispatcher): parked/failed runs from the runner pods
	// delivered to a deployment webhook (Mattermost/Slack shape) — the
	// cloud twin of the in-process alert Manager, which only sees local
	// runs. Requires NotificationSent (the episode-claim store) to dedup
	// across replicas and against the sweep; empty ⇒ feature off.
	AlertsWebhookURL string

	// CloudBoardFor returns a tenant-scoped board store for cloud mode (a
	// boardmongo.Store). When set, a board-mode slash-command materialises a
	// tracked kanban card on that tenant's board (in addition to launching the
	// run). nil in self-hosted/local mode — board-mode then just launches.
	CloudBoardFor func(tenantID string) native.BoardStore
	// IssueTenantResolver resolves the team ONE board issue lives in,
	// across teams — the by-id capability of the board routes (ADR-141).
	// Cloud mode wires it beside CloudBoardFor; nil keeps the board routes
	// OUT of the by-id class (self-hosted's single store has no tenancy to
	// decouple).
	IssueTenantResolver func(ctx context.Context, issueID string) (string, error)

	// CloudBoardCoordinator, when set, activates the cloud board DISPATCHER:
	// Serve starts a CAS-based loop (no leader election) that claims eligible
	// cards across all tenants and runs each via the publisher. With it active,
	// a board-mode command creates the card in the eligible state and does NOT
	// launch directly (the dispatcher owns execution + state transitions);
	// without it, board-mode creates a tracking card + launches directly.
	CloudBoardCoordinator *boardmongo.Coordinator

	// ScheduledBots, when set (cloud mode), backs the recurring-bot scheduler:
	// Serve starts a cloudsched.Ticker that fires each due schedule exactly
	// once (CAS, multi-replica-safe) via the run publisher. nil disables it.
	ScheduledBots cloudsched.Store

	// OrgPurgeSweeper, when set (cloud mode), runs a nightly sweep that
	// hard-purges orgs whose soft-delete grace has elapsed, on the one replica
	// holding its lease (runElectedOrgPurge). nil disables it.
	OrgPurgeSweeper *orgsweep.Sweeper

	// Bots configures the /api/v1/bots endpoints used by the studio
	// Board ticket form's bot picker. Empty Paths falls back to the
	// project-relative conventions (see BotsConfig.Paths comment).
	Bots BotsConfig

	// Dispatcher, when non-nil, exposes the long-running dispatcher
	// lifecycle + operational endpoints under /api/v1/dispatcher/*.
	// The Manager owns the full surface (config GET/PUT, start/stop/
	// pause/resume, state, refresh, issue cancel, WS) so the studio
	// SPA can configure and pilot the dispatcher without a separate
	// `iterion dispatch` process. When nil the SPA hides the
	// Dispatcher + Board controls beyond plain CRUD.
	Dispatcher *dispatcher.Manager

	// MaxUploadSize bounds the bytes the upload endpoint will accept
	// per attachment. Zero is replaced with a mode-specific default
	// (1 GB desktop, 50 MB web/cloud) at registration time.
	MaxUploadSize int64
	// MaxTotalUploadSize bounds the cumulative bytes per run across
	// every attachment. Zero defaults to 5x MaxUploadSize.
	MaxTotalUploadSize int64
	// MaxUploadsPerRun caps how many distinct attachments may
	// reference a single run. Zero defaults to 20.
	MaxUploadsPerRun int
	// AllowedUploadMIMEs is the server-side allowlist applied to
	// every upload's sniffed MIME. Each entry is a `type/subtype`
	// pattern with optional `*` wildcards (e.g. `image/*`). Empty
	// means "use the built-in safe defaults" (image/png, image/jpeg,
	// image/gif, image/webp, application/pdf, application/json,
	// text/plain, text/markdown, text/csv, application/yaml,
	// application/zip, application/gzip, application/x-tar).
	AllowedUploadMIMEs []string

	// MaxConcurrentPipelines caps how many ROOT pipelines the run
	// console service runs at once (the cross-run limit
	// `max_parallel_branches` never provided). 0 leaves the
	// ITERION_MAX_CONCURRENT_PIPELINES env default (unlimited if unset).
	// Threaded into runview.WithMaxConcurrentPipelines. Inert in cloud
	// mode (the publisher path bypasses the local gate).
	MaxConcurrentPipelines int

	// Alerts, when non-nil, enables run-health alerting (stall / budget /
	// failure) on the run console service. The settings carry the webhook
	// URL, stall window, deep-link base URL and an optional desktop sink;
	// the always-on browser sink publishes EventAlert to each run's broker
	// so the SPA can toast. nil disables alerting entirely.
	Alerts *runview.AlertSettings

	// Marketplace, when non-nil, enables the hosted bot registry under
	// /api/v1/marketplace/* (browse + submit + install). The studio
	// surfaces the Marketplace view only when this is wired; nil hides
	// the feature entirely. Self-host / local mode typically passes the
	// JSON-file store (marketplace.NewJSONStore); cloud mode passes the
	// Mongo store (marketplace.NewMongoStore).
	Marketplace marketplace.Store

	// Redis is the Valkey/Redis client for distributing ephemeral state
	// (forge CSRF state, board-MCP run tokens, auth rate-limit) across
	// replicas. Nil → the in-memory stores are used (local/desktop /
	// single-replica).
	Redis *valkey.Client
}

// ReadinessCheck is the contract /readyz invokes on each external
// dependency. Ping MUST be cheap (HEAD/ping) and MUST respect the
// supplied context's deadline.
//
// Critical decides what a failure MEANS. Every replica pings the same
// backends, so a critical check turns a dependency blip into a fleet-wide
// outage: all pods leave the Service at once and the ingress 503s
// everything, including the routes that never touch that dependency. Mark
// a dependency critical only when the pod genuinely cannot serve without
// it (Mongo — the store IS the product); everything else is reported in
// the checks map with status "degraded" and a 200, and alerting picks it
// up from there.
type ReadinessCheck struct {
	Ping     func(ctx context.Context) error
	Critical bool
}
