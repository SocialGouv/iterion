package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/SocialGouv/iterion/internal/envtrust"
	"github.com/SocialGouv/iterion/pkg/audit"
	iterauth "github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/auth/desktopsso"
	"github.com/SocialGouv/iterion/pkg/auth/oidc"
	"github.com/SocialGouv/iterion/pkg/auth/orgsso"
	"github.com/SocialGouv/iterion/pkg/auth/wsticket"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/budgetfloor"
	"github.com/SocialGouv/iterion/pkg/cli"
	"github.com/SocialGouv/iterion/pkg/cloud/metrics"
	"github.com/SocialGouv/iterion/pkg/cloud/orgsweep"
	"github.com/SocialGouv/iterion/pkg/cloud/tracing"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	iterconfig "github.com/SocialGouv/iterion/pkg/config"
	"github.com/SocialGouv/iterion/pkg/configshare"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/connector/intake"
	"github.com/SocialGouv/iterion/pkg/connector/poller"
	"github.com/SocialGouv/iterion/pkg/credpool"
	"github.com/SocialGouv/iterion/pkg/credusage"
	"github.com/SocialGouv/iterion/pkg/dispatcher/boardmongo"
	"github.com/SocialGouv/iterion/pkg/dispatcher/native"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/errtrack"
	"github.com/SocialGouv/iterion/pkg/eventbus"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/legal"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/mail"
	"github.com/SocialGouv/iterion/pkg/marketplace"
	"github.com/SocialGouv/iterion/pkg/memlimit"
	"github.com/SocialGouv/iterion/pkg/modelprefs"
	"github.com/SocialGouv/iterion/pkg/orgusage"
	"github.com/SocialGouv/iterion/pkg/pat"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/pluginsource"
	"github.com/SocialGouv/iterion/pkg/pricefeed"
	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/runview/runstream"
	"github.com/SocialGouv/iterion/pkg/runwatch"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/server"
	"github.com/SocialGouv/iterion/pkg/server/cloudpublisher"
	"github.com/SocialGouv/iterion/pkg/store"
	mongostore "github.com/SocialGouv/iterion/pkg/store/mongo"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/usagecap"
	"github.com/SocialGouv/iterion/pkg/usernotify"
	usernotifywebpush "github.com/SocialGouv/iterion/pkg/usernotify/webpush"
	"github.com/SocialGouv/iterion/pkg/valkey"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// `iterion server` is the cloud-mode HTTP server entry point. In
// local mode it delegates to cli.RunStudio (same handler tree as
// `iterion studio`). In cloud mode it builds a Mongo+S3 store + a
// NATS-backed LaunchPublisher and feeds them into pkg/server.Server
// so handleLaunchRun publishes to the queue instead of spawning the
// runtime in-process.
//
// Differences from `iterion studio` regardless of mode:
//   - default --bind is 0.0.0.0 (cloud pods need LAN exposure);
//   - --no-browser is forced on (no display in a container).
//
// Cloud-ready plan §F (T-30, T-31, T-32, T-33).

var serverOpts struct {
	port       int
	bind       string
	dir        string
	storeDir   string
	configPath string
}

var serverCmd = &cobra.Command{
	Use:   "server",
	Short: "Start the iterion HTTP server (studio + run console + cloud API)",
	Long: `iterion server is the cloud-deployment HTTP entry point. It serves the
studio, the run console (REST + WebSocket), and the launch /
resume / cancel API on a single port. Health endpoints (/healthz,
/readyz) live alongside the API.

Mode is chosen by ITERION_MODE:
  - local (default): in-process engine; same as 'iterion studio'.
  - cloud: persists to Mongo+S3, publishes runs onto NATS for the
    runner pool to consume.

For local dev, prefer 'iterion studio' which keeps the loopback bind
default and opens the browser.`,
	Args: cobra.NoArgs,
	RunE: runServer,
}

func init() {
	f := serverCmd.Flags()
	f.IntVar(&serverOpts.port, "port", 4891, "HTTP port")
	f.StringVar(&serverOpts.bind, "bind", "0.0.0.0", "Bind address (default 0.0.0.0 for cloud pods)")
	f.StringVar(&serverOpts.dir, "dir", "", "Working directory")
	f.StringVar(&serverOpts.storeDir, "store-dir", "", "Run store directory (local mode only)")
	f.StringVar(&serverOpts.configPath, "config", "", "Path to YAML config (env vars take precedence)")
	serverCmd.AddCommand(webpushKeysCmd)
	rootCmd.AddCommand(serverCmd)
}

// webpushKeysCmd mints the VAPID keypair browser push notifications ride
// on. Run once per deployment; every server replica must share the SAME
// pair (rotating it invalidates all stored browser subscriptions).
var webpushKeysCmd = &cobra.Command{
	Use:   "webpush-keys",
	Short: "Generate a VAPID keypair for browser push notifications",
	Long: `Generate the VAPID keypair web-push notifications are signed with.

Store both values in the server environment (e.g. the deploy secret):
every replica must share the one pair, and rotating it invalidates every
registered browser subscription (users just re-enable notifications in
their settings).`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		priv, pub, err := usernotifywebpush.GenerateVAPIDKeys()
		if err != nil {
			return fmt.Errorf("generate VAPID keys: %w", err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "ITERION_WEBPUSH_VAPID_PUBLIC_KEY=%s\nITERION_WEBPUSH_VAPID_PRIVATE_KEY=%s\n", pub, priv)
		return nil
	},
}

// randomBootstrapPassword returns a URL-safe random temporary password for the
// bootstrap super-admin. base64 of 18 bytes (~24 chars) is comfortably above
// the MinPasswordLen the rotation endpoint enforces.
// orgLimitDefaultsFromEnv reads the platform-wide launch limits
// applied to teams without a per-org override. Unset / invalid /
// zero values mean "no limit" — the safe default for existing
// deployments. A team's own executor caps (the org admin's) stay under
// these defaults; the platform lifts one past them through the team's
// caps override (PUT /api/admin/teams/{id}/caps-override).
//
// The fork review lane's per-contributor bound is the exception
// (ADR-162 Q4): its platform default is 20 runs / $20, because it is
// the perimeter against an outside party rather than operator
// convenience — an unset value is a number, and the escape hatch is
// the explicit `unbounded` (the literal string, on either env var,
// which resolves to no cap). Any other value that is not a positive
// number is refused at boot (forkBoundEnvInt), 0 included.
func orgLimitDefaultsFromEnv() (server.OrgLimitDefaults, error) {
	intEnv := func(key string) int {
		n, err := strconv.Atoi(os.Getenv(key))
		if err != nil || n < 0 {
			return 0
		}
		return n
	}
	var d server.OrgLimitDefaults
	d.MonthlyRunQuota = intEnv("ITERION_ORG_DEFAULT_MONTHLY_RUN_QUOTA")
	d.MaxConcurrentRuns = intEnv("ITERION_ORG_DEFAULT_MAX_CONCURRENT_RUNS")
	d.LaunchRatePerMin = intEnv("ITERION_ORG_DEFAULT_LAUNCH_RATE_PER_MIN")
	if f, err := strconv.ParseFloat(os.Getenv("ITERION_ORG_DEFAULT_MONTHLY_COST_CAP_USD"), 64); err == nil && f > 0 {
		d.MonthlyCostCapUSD = f
	}
	var err error
	if d.ForkAuthorRunQuota, err = forkBoundEnvInt(forkAuthorRunQuotaEnv, defaultForkAuthorRunQuota); err != nil {
		return server.OrgLimitDefaults{}, err
	}
	if d.ForkAuthorCostCapUSD, err = forkBoundEnvFloat(forkAuthorCostCapEnv, defaultForkAuthorCostCapUSD); err != nil {
		return server.OrgLimitDefaults{}, err
	}
	return d, nil
}

// The fork review lane's per-contributor bound knobs (ADR-162 Q4) and the
// values the platform ships when they are unset.
const (
	forkAuthorRunQuotaEnv       = "ITERION_ORG_DEFAULT_FORK_AUTHOR_RUN_QUOTA"
	forkAuthorCostCapEnv        = "ITERION_ORG_DEFAULT_FORK_AUTHOR_COST_CAP_USD"
	defaultForkAuthorRunQuota   = 20
	defaultForkAuthorCostCapUSD = 20.0
	forkBoundUnbounded          = "unbounded"
)

// forkBoundEnvInt / forkBoundEnvFloat read a fork-author bound knob. Unset
// resolves to the shipped default, because the bound is a perimeter and its
// unset state is a number, never "open". The literal `unbounded`
// (case-insensitive) resolves to 0 — no cap, the ONE spelling of the escape
// hatch. A positive number is the cap. Everything else is refused, typed, at
// boot: a 0 would be a second, implicit spelling of `unbounded` (the
// neighbouring ITERION_ORG_DEFAULT_* knobs read 0 as "no limit", so an
// operator setting it by analogy would open the perimeter without meaning
// to), and a negative or unparseable value is a typo the default must not
// silently replace.
func forkBoundEnvInt(key string, def int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	switch {
	case raw == "":
		return def, nil
	case strings.EqualFold(raw, forkBoundUnbounded):
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, forkBoundEnvError(key, raw)
	}
	return n, nil
}

func forkBoundEnvFloat(key string, def float64) (float64, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	switch {
	case raw == "":
		return def, nil
	case strings.EqualFold(raw, forkBoundUnbounded):
		return 0, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, forkBoundEnvError(key, raw)
	}
	// One predicate for every value the counter cannot enforce as a cap —
	// 0 and negatives, NaN, inf, a sub-millidollar amount that rounds to 0,
	// one past int64 millidollars: each would read as "no cap" in AllowRun,
	// a second spelling of `unbounded`.
	if _, ok := orgusage.CostCapMillis(f); !ok {
		return 0, forkBoundEnvError(key, raw)
	}
	return f, nil
}

// errForkBoundEnv types the boot refusal of a fork-author bound knob.
var errForkBoundEnv = errors.New("server: invalid fork-author bound")

func forkBoundEnvError(key, raw string) error {
	return fmt.Errorf("%w: %s=%q — set a positive number (the per-contributor cap; a dollar cap of at least one millidollar, 0.001), the literal %q (no cap), or leave it unset (the shipped default); 0 is not a spelling of unbounded", errForkBoundEnv, key, raw, forkBoundUnbounded)
}

// trustedProxyWarning names what a trusted-proxy list costs a deployment
// when it is empty or when it trusts everything, or "" when the operator
// has named ranges that mean something. Both ends are honoured, never
// refused (philosophy 1) — and both are silent in the logs otherwise.
//
// Empty: the chart ships the private ranges, so emptying the list was
// deliberate; with no trusted range the forwarded client address is
// never read, so every request carries the proxy's own address and the
// auth rate limiter holds ONE bucket for the whole instance instead of
// one per client (#2673).
//
// A /0: the config refuses `10.42.0.7/16` for widening trust by a typo
// to a whole /16, and `0.0.0.0/0` widens it to the internet — the
// canonical footgun of this knob, nginx's own
// `set_real_ip_from 0.0.0.0/0`. Every client is then a proxy the
// operator vouches for, so the audit IP and the rate-limit key are
// whatever the request's forwarded header says.
func trustedProxyWarning(cidrs []string) string {
	if len(cidrs) == 0 {
		return "server: ITERION_AUTH_TRUSTED_PROXY_CIDRS is empty — no forwarded client address is trusted, so behind a proxy every request is keyed on the proxy's own address and the auth rate limiter shares one bucket across the whole instance; set it to the range of the ingress in front (docs/environment-variables.md)"
	}
	// Every /0 entry, not the first: with both 0.0.0.0/0 and ::/0 named,
	// reporting one would leave the operator fixing half of it.
	all := []string{}
	for _, cidr := range cidrs {
		// An entry that does not parse is refused by config.Validate,
		// which Load runs before this: nothing to warn about here.
		_, network, err := net.ParseCIDR(strings.TrimSpace(cidr))
		if err != nil {
			continue
		}
		if ones, _ := network.Mask.Size(); ones == 0 {
			all = append(all, network.String())
		}
	}
	if len(all) == 0 {
		return ""
	}
	return fmt.Sprintf("server: ITERION_AUTH_TRUSTED_PROXY_CIDRS contains %s — every client is then trusted to name its own address, so the audit IP and the auth rate-limit key are whatever the request's forwarded header says and one client can drain another's bucket; name the ingress controller's pod CIDR instead (docs/environment-variables.md)", strings.Join(all, " and "))
}

// forgeBrandAvatarDisabled reads ITERION_FORGE_BRAND_AVATAR: "off", "0",
// "false" or "no" (the values every other falsy switch in the repo takes)
// keeps iterion from uploading the iterion-bot avatar onto a bot identity at
// connect time (docs/brand.md). Anything else — including unset — leaves it on.
func forgeBrandAvatarDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ITERION_FORGE_BRAND_AVATAR"))) {
	case "off", "0", "false", "no":
		return true
	}
	return false
}

// forgeGitHubAppFromEnv reads the GitHub-App identity for the
// installation-token connect mode. The PEM private key is loaded from a file
// (the canonical k8s-secret mount), falling back to an inline env value.
// Empty AppID → the App mode is unavailable (OAuth/PAT still work).
func forgeGitHubAppFromEnv() server.ForgeGitHubAppConfig {
	appID, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("ITERION_FORGE_GITHUB_APP_ID")), 10, 64)
	key := strings.TrimSpace(os.Getenv("ITERION_FORGE_GITHUB_APP_PRIVATE_KEY"))
	if path := strings.TrimSpace(os.Getenv("ITERION_FORGE_GITHUB_APP_PRIVATE_KEY_FILE")); path != "" {
		if b, err := os.ReadFile(path); err == nil {
			key = string(b)
		}
	}
	return server.ForgeGitHubAppConfig{
		AppID:      appID,
		PrivateKey: key,
		AppSlug:    strings.TrimSpace(os.Getenv("ITERION_FORGE_GITHUB_APP_SLUG")),
		// Optional user-auth OAuth creds: when set (+ "Request user
		// authorization during installation" enabled on the App), the install
		// callback verifies installation ownership before minting a token,
		// closing the installation_id IDOR on the shared-app path.
		ClientID:     strings.TrimSpace(os.Getenv("ITERION_FORGE_GITHUB_APP_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(os.Getenv("ITERION_FORGE_GITHUB_APP_CLIENT_SECRET")),
	}
}

func randomBootstrapPassword() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// cloudBoardFor builds the per-tenant board factory. The pipeline launch
// guard measures claim leases against the board's ServerNow; the inner
// pin below holds the method on the bare factory ONLY — a wrapper around
// the returned closure would still compile, and is caught at runtime by
// boardNow's warn (any non-FS board without a server clock is loud).
func cloudBoardFor(st *mongostore.Store) func(string) native.BoardStore {
	factory := func(tenantID string) *boardmongo.Store { return boardmongo.New(st.DB(), tenantID) }
	var _ interface {
		ServerNow(context.Context) (time.Time, error)
	} = factory("")
	return func(tenantID string) native.BoardStore { return factory(tenantID) }
}

// issueTenantResolver exposes the cross-team issue-id lookup the board
// routes' by-id class needs (ADR-141). An ambiguous prefix translates to
// the server's sentinel, so the choke point falls back to the ambient
// stamp instead of refusing.
func issueTenantResolver(st *mongostore.Store) func(context.Context, string) (string, error) {
	bm := boardmongo.New(st.DB(), "")
	return func(_ context.Context, issueID string) (string, error) {
		team, err := bm.ResolveIssueTenant(issueID)
		if errors.Is(err, boardmongo.ErrAmbiguousIssue) {
			return "", server.ErrAmbiguousIssueID
		}
		return team, err
	}
}

func runServer(cmd *cobra.Command, _ []string) error {
	cfg, err := iterconfig.Load(iterconfig.LoadOptions{
		YAMLPath:         serverOpts.configPath,
		DefaultLogFormat: iterconfig.LogFormatJSON,
	})
	if err != nil {
		return fmt.Errorf("server: load config: %w", err)
	}

	// Both modes of this command are deployment shapes behind a Service,
	// so both owe the warning: a server that trusts no range keys every
	// request on the proxy's own address.
	logger := cfg.Log.NewLogger(cmd.ErrOrStderr())
	if w := trustedProxyWarning(cfg.Auth.TrustedProxyCIDRs); w != "" {
		logger.Warn("%s", w)
	}

	// Local mode: keep the existing studio handlers; only difference
	// from `iterion studio` is the cloud-friendly --bind default.
	if cfg.Mode == iterconfig.ModeLocal {
		legalSurface, err := loadLegalSurface(cfg, cfg.Log.NewLogger(cmd.ErrOrStderr()))
		if err != nil {
			return err
		}
		return cli.RunStudio(cmd.Context(), cli.StudioOptions{
			Legal:             legalSurface,
			Port:              serverOpts.port,
			Bind:              serverOpts.bind,
			Dir:               serverOpts.dir,
			StoreDir:          serverOpts.storeDir,
			NoBrowser:         true,
			TrustedProxyCIDRs: cfg.Auth.TrustedProxyCIDRs,
			TrustedProxyHops:  cfg.Auth.TrustedProxyHops,
			ForwardedHeader:   cfg.Auth.ForwardedHeader,
		}, newPrinter())
	}

	// Cloud mode: build Mongo+S3 store + NATS publisher + server
	// directly. We bypass cli.RunStudio because it auto-discovers a
	// filesystem store, which doesn't make sense when persistence
	// lives in Mongo.
	// The GC's memory limit tracks the pod's cgroup ceiling (#2693), so the
	// collector works before the OOM-killer does. The operator's GOMEMLIMIT
	// wins; ITERION_MEMLIMIT=off removes the derivation. Local mode above is
	// untouched: a studio shares the operator's machine, no pod limit.
	memlimit.Apply(logger.Info)
	// Couple the process logger to the error tracker (no-op unless
	// SENTRY_DSN is set): every error line becomes an event, every warn
	// line a breadcrumb on the next one. Init already ran at the root.
	errtrack.Init(errtrack.Config{Logger: logger, ServerName: "iterion-server"})
	errtrack.AttachLogHook(logger)
	defer errtrack.Flush()
	logger.Info("server: starting (mode=cloud)")

	rootCtx, cancel := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	traceShutdown, err := tracing.Init(rootCtx, "iterion-server", logger)
	if err != nil {
		return fmt.Errorf("server: init tracing: %w", err)
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		_ = traceShutdown(shutCtx)
	}()

	natsConn, err := natsq.Connect(rootCtx, natsConfig(cfg, logger))
	if err != nil {
		return fmt.Errorf("server: connect NATS: %w", err)
	}
	defer natsConn.Close()

	bc, err := newCloudBlob(rootCtx, cfg.S3)
	if err != nil {
		return fmt.Errorf("server: build blob client: %w", err)
	}
	defer func() { _ = bc.Close() }()

	// Server-side store: no NATS lock provider — the server never
	// executes runs, only publishes them. The runner pod is the
	// only place that takes leases.
	st, err := newCloudMongoStore(rootCtx, cfg.Mongo, bc, logger, nil)
	if err != nil {
		return fmt.Errorf("server: build mongo store: %w", err)
	}
	defer closeCloudStoreWithTimeout(st)
	if err := serverMigrationFloor.enforce(rootCtx, mongostore.NewSchemaMigrations(st.DB()), logger); err != nil {
		return err
	}

	// Prometheus registry: built early so cloudpublisher + runstream
	// + the run-console WS handler all share the same registry.
	mreg := metrics.New()
	selfEpoch, highWaterEpoch := natsConn.RunnerEpoch()
	if natsConn.Superseded() {
		mreg.RolloutEpochRegression.WithLabelValues("server").Inc()
		logger.WithFields(map[string]any{"self_epoch": selfEpoch, "high_water_epoch": highWaterEpoch}).Error("server: epoch regression detected — staying live in diagnostic-only mode; background workers and run publication are fenced")
	}

	// This replica's fleet registry record: the server compiles a bot at
	// launch and its epoch decides which runners can take what it
	// publishes, so the engine floor counts every live server. Joined in
	// the claim callback below, left at exit.
	serverHost, _ := os.Hostname()
	presence, err := natsConn.NewPresence(queue.FleetRoleServer, serverHost, "")
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	membership := newFleetMembership(presence, logger, "server")
	defer membership.leave()

	// AES-GCM master key for sealing BYOK + OAuth credentials at
	// rest. Built early so the publisher can pick up the BYOK store.
	if cfg.Auth.SecretsKeys != "" && cfg.Auth.SecretsKey != "" {
		logger.Warn("both ITERION_SECRETS_KEYS and ITERION_SECRETS_KEY are set; the ring wins and the bare key is ignored")
	}
	if cfg.Auth.SecretsKeyID != "" && cfg.Auth.SecretsKeys == "" {
		logger.Warn("ITERION_SECRETS_KEY_ID is set without ITERION_SECRETS_KEYS; the id is ignored")
	}
	sealer, err := secrets.NewKeyRingFromConfig(cfg.Auth.SecretsKey, cfg.Auth.SecretsKeys, cfg.Auth.SecretsKeyID)
	if err != nil {
		return fmt.Errorf("server: build sealer: %w", err)
	}

	stores, err := buildCloudStores(rootCtx, st, logger)
	if err != nil {
		return err
	}

	// The auth stack is built before the publisher so the publisher can
	// resolve team → org for spend attribution (RunMessage.OrgID).
	authStack, err := buildAuthStack(rootCtx, cfg, st, stores, logger)
	if err != nil {
		return err
	}

	// The mutualised credential pool: contributor-lent subscriptions a run
	// with no credential of its own can draw on. One broker shared by the
	// publisher (selection at launch) and the server (abandoned-lease
	// sweeper), so both see the same stores.
	credBroker := credpool.NewBroker(credpool.BrokerConfig{
		Pools:   stores.credPools,
		Pledges: stores.credPledges,
		Leases:  stores.credLeases,
		Ledger:  stores.credLedger,
		OAuth:   stores.oauth,
		APIKeys: stores.apiKeys,
		Sealer:  sealer,
		Logger:  logger,
	})

	sandboxResolver := platformcfg.NewResolver[platformcfg.Sandbox](stores.sandboxCfg, logger.Warn)
	// Bot-var settings reach ${ITERION_X:-default} expansion through the
	// ir overlay — installed once at boot, shared with the admin PUT's
	// Invalidate so this replica's own compile-time previews see a
	// mutation immediately. Precedence: setting > pod env > .bot default.
	botVarsResolver := platformcfg.NewResolver[platformcfg.BotVars](stores.botVars, logger.Warn)
	// Who may draw on the deployment's own credentials. Own resolver
	// instance, like CapPolicy: the admin write invalidates the server's,
	// this one converges within the resolver's TTL bound.
	platformCredAudience := platformcfg.NewResolver[platformcfg.PlatformCredentials](stores.platformCreds, logger.Warn)
	// Capacity reservations. ONE resolver shared by the server's launch gate
	// and the publisher's credential walk, so an admin write reaches both at
	// once — a floor honoured by one and not the other would hold a band the
	// other hands out.
	budgetFloorResolver := platformcfg.NewResolver[budgetfloor.Policy](stores.budgetFloor, budgetfloor.ResolverWarn(logger.Warn))
	// The shared-tier ordering knobs' env defaults are read on every launch;
	// a value neither parses is refused here, at boot, rather than read as
	// the built-in default.
	if err := platformcfg.ValidateEnv(); err != nil {
		return err
	}
	ir.SetEnvOverlay(platformcfg.EnvOverlayFor(botVarsResolver, os.Getenv, logger.Warn, logger.Info))
	// Workflow text never reads a credential-shaped name from this process's
	// environment: it holds the platform's credentials, not the tenant's.
	ir.SetProcessEnvPolicy(platformcfg.CloudProcessEnvPolicy())
	// One fetcher for both halves of the plugin-source contract: the
	// publisher materialises a team's sources at launch, the server verifies
	// a source the same way at registration.
	pluginFetcher := newPluginSourceFetcher(stores, sealer)
	// One readings ledger shared by the publisher's credential walk and the
	// admin route that clears a credential's readings, and one trust bound
	// for the walk — resolved once, so a malformed value refuses the boot
	// here rather than degrading silently at the first launch.
	usageCapStore := usagecap.NewMongoStore(st.DB())
	usageCapTrust, err := usagecap.TrustFromEnv()
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	// Refuse at publish a run no credential tier can fund, instead of
	// queueing one that fails at its first LLM call. Off by default: the
	// runner may still fund a run from its pod's ambient env.
	requireLLMCredential, err := envBoolStrict("ITERION_CLOUD_REQUIRE_LLM_CREDENTIAL")
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	pub, err := cloudpublisher.New(cloudpublisher.Config{
		RunnerPools:                stores.runnerPools,
		RequireLLMCredential:       requireLLMCredential,
		NATS:                       natsConn,
		Store:                      st,
		MongoColl:                  st.RunsCollection(),
		Logger:                     logger,
		Metrics:                    mreg,
		ApiKeys:                    stores.apiKeys,
		GenericSecrets:             stores.genericSecrets,
		BotBindings:                stores.botBindings,
		RunSecrets:                 stores.runSecrets,
		Sealer:                     sealer,
		OAuthForfait:               stores.oauth,
		RotatedOAuthKinds:          rotatedOAuthKinds(cfg),
		ForgeConnections:           stores.forgeConn,
		Identity:                   authStack.identityStore,
		PlatformCredentialAudience: platformCredAudience,
		PluginSources:              newPluginSourceResolver(stores, pluginFetcher, logger),
		CredPool:                   credBroker,
		// The fleet's shared meter: a forfait the provider has refused is
		// skipped at launch so the run falls through to the next
		// credential tier instead of parking for a reset it could have
		// avoided.
		UsageCaps:     usageCapStore,
		UsageCapTrust: usageCapTrust,
		// A forfait whose stored readings are stale but say "closed" is
		// re-measured at the provider before the walk decides on it.
		UsageProbe: cloudpublisher.AnthropicForfaitProbe(8 * time.Second),
		// The operator's cap posture, consulted by the walk over the same
		// readings: the runner's pre-flight parks on a hard cap before any
		// node runs, so a capped credential must be passed over like a
		// refused one or the tiers stop being a fallback chain. Own
		// resolver instance — the admin PUT invalidates the server's, this
		// one converges within the resolver's TTL bound.
		// The reservations that LOWER the cap above for every bot they do not
		// name; the band between the two ceilings is what stays available to
		// the reserved workload after the others have been passed over.
		BudgetFloor: budgetFloorResolver,
		CapPolicy: func() usagecap.PolicySource {
			envPol, envErr := usagecap.FromEnv()
			if envErr != nil {
				logger.Warn("server: publisher cap policy disabled — env policy invalid: %v", envErr)
				return nil
			}
			return usagecap.NewResolver(stores.usageCapSettings, envPol,
				usagecap.WithWarnLogger(logger.Warn))
		}(),
		// The SAME resolver instance the server's admin PUT invalidates —
		// publish-time pinning sees a mutation immediately on this replica.
		// The run's effective price-feed table (ADR-163): folded at every
		// launch and resume from the feed stores above (platform, org and
		// team documents); nil when no feed answers and the operator table
		// is the floor.
		PriceFeedEffective: server.PublisherPriceFeedEffective(stores.priceFeedConfigs, stores.priceFeedStates, logger.Warn),
		// The run policy (ADR-183): folded at every launch from the
		// run_policies levels, stamped on the run for its runner.
		RunPolicyEffective: server.PublisherRunPolicyEffective(server.MongoRunPolicyStores(st.DB()), logger.Warn),
		SandboxImage: func(ctx context.Context) string {
			return sandboxResolver.Get(ctx).EffectiveImage()
		},
	})
	if err != nil {
		return fmt.Errorf("server: build cloud publisher: %w", err)
	}

	// Mongo change-stream source so the WS handler streams runner-pod
	// events AND run_logs chunks (the local broker/buffer would only
	// see this process's writes). ADR-053.
	streamSrc := runstream.NewMongoResolved(func(ctx context.Context, id string) (runstream.MongoSelection, error) {
		return st.ResolveStreamSelection(ctx, id)
	}, logger).WithMetrics(mreg)

	// The kill switch is the operator's own posture: read through envtrust,
	// a value a project `.env` planted — what an older binary's loader could
	// leave in a child, the current loaders refusing the grade at the plant
	// — answers nothing, and the empty read parses to false (auth ON).
	disableAuth, _ := strconv.ParseBool(envtrust.Inherited("ITERION_DISABLE_AUTH"))

	if err := bootstrapAdmin(rootCtx, cfg, authStack.identityStore, authStack.authSvc, disableAuth, logger); err != nil {
		return err
	}

	registry := buildOIDCRegistry(cfg)

	if disableAuth {
		logger.Warn("server: ITERION_DISABLE_AUTH set — /api/* endpoints are unauthenticated; do not expose the server publicly")
	}

	// Run-health alerting: webhook (Slack/Discord) + always-on browser
	// toast sink. Deep links use the externally-reachable PublicURL so
	// webhook recipients get a clickable /runs/<id> link. The desktop
	// sink is nil here (cloud pods have no Wails runtime).
	alertSettings := &runview.AlertSettings{
		WebhookURL:   cfg.Alerts.Webhook.URL,
		StallTimeout: cfg.Alerts.StallTimeout,
		BaseURL:      cfg.Auth.PublicURL,
	}

	// User notifications (web push): the shared event spine (NATSBus over
	// the queue's connection — disjoint subject trees on one link) carries
	// the runner pods' run-outcome events to exactly one server replica
	// (queue-group delivery); the Mongo stores hold browser subscriptions,
	// per-user prefs and the sent-episode dedup claims; the sweep seam
	// reconciles episodes the lossy bus dropped. Enabled iff the VAPID
	// keypair is configured (ITERION_WEBPUSH_*).
	// The NATS events bus is the process-wide trigger-event spine: the
	// board trigger evaluator AND the usernotify dispatcher both ride it,
	// so it is built unconditionally (not only when web-push is on).
	var eventsBus eventbus.Bus
	eventsBus, err = eventbus.NewNATSBus(natsConn.NATS(), eventbus.NATSOptions{Logger: logger})
	if err != nil {
		return fmt.Errorf("server: build events bus: %w", err)
	}
	// The operator's remembered model choice, per (team, user, scope key).
	// Ungated: a model preference is convenience, not a feature flag, and a
	// cloud operator who cannot keep one is back to re-picking every session.
	modelPrefStore := modelprefs.NewMongoStore(st.DB())
	if sErr := modelPrefStore.EnsureSchema(rootCtx); sErr != nil {
		return fmt.Errorf("server: ensure model prefs schema: %w", sErr)
	}

	var pushSubs usernotifywebpush.SubscriptionStore
	var notifPrefs usernotify.PrefsStore
	// The episode-claim store + terminal-run window scan serve BOTH
	// notification families — user web push (gated on VAPID keys below)
	// and the operator-alert dispatcher (gated on the alerts webhook URL)
	// — so they are built whenever the Mongo store is, not only when web
	// push is on.
	sentStore := usernotify.NewMongoSentStore(st.DB())
	if sErr := sentStore.EnsureSchema(rootCtx); sErr != nil {
		return fmt.Errorf("server: ensure sent notifications schema: %w", sErr)
	}
	notifSent := sentStore
	notifiableRuns := func(ctx context.Context, since, before time.Time, limit int) ([]usernotify.RunRef, error) {
		refs, lErr := st.ListNotifiableRuns(ctx, since, before, limit)
		if lErr != nil {
			return nil, lErr
		}
		out := make([]usernotify.RunRef, 0, len(refs))
		for _, ref := range refs {
			out = append(out, usernotify.RunRef{
				ID: ref.ID, Status: ref.Status, InteractionID: ref.Checkpoint.InteractionID,
				UpdatedAt: ref.UpdatedAt, UsageWall: ref.UsageParkWall(),
			})
		}
		return out, nil
	}
	if cfg.WebPush.Enabled() {
		subsStore := usernotifywebpush.NewMongoSubscriptionStore(st.DB())
		prefsStore := usernotify.NewMongoPrefsStore(st.DB())
		for name, ensure := range map[string]func(context.Context) error{
			"push subscriptions": subsStore.EnsureSchema,
			"notification prefs": prefsStore.EnsureSchema,
		} {
			if sErr := ensure(rootCtx); sErr != nil {
				return fmt.Errorf("server: ensure %s schema: %w", name, sErr)
			}
		}
		pushSubs, notifPrefs = subsStore, prefsStore
	}

	// The studio Home "Bots" panel lists first-class bots via /api/examples
	// (an on-disk ExamplesDir walk). In cloud mode the bot catalog ships at
	// the ITERION_BOTS_PATH dir — the same source /api/v1/bots uses — so point
	// ExamplesDir at it; otherwise /api/examples falls back to the 3
	// binary-embedded recipes and the Home shows only feature-dev +
	// whole/branch-improve-loop instead of the full team.
	botsPaths := botsPathsFromEnv()
	examplesDir := ""
	if len(botsPaths) > 0 {
		examplesDir = botsPaths[0]
	}

	// Valkey/Redis for distributed ephemeral state (forge CSRF, board-MCP
	// tokens, auth rate-limit). Required when running >1 replica; nil → the
	// in-memory stores. A configured-but-unreachable Valkey fails startup.
	var redisClient *valkey.Client
	if cfg.Redis.Enabled() {
		redisClient, err = valkey.New(valkey.Options{
			URL:              cfg.Redis.URL,
			SentinelAddrs:    cfg.Redis.SentinelAddrs,
			MasterName:       cfg.Redis.MasterName,
			Password:         cfg.Redis.Password,
			SentinelPassword: cfg.Redis.SentinelPassword,
		})
		if err != nil {
			return fmt.Errorf("server: valkey: %w", err)
		}
		pingCtx, cancelPing := context.WithTimeout(rootCtx, 5*time.Second)
		if err := redisClient.Ping(pingCtx); err != nil {
			cancelPing()
			return fmt.Errorf("server: valkey unreachable: %w", err)
		}
		cancelPing()
		logger.Info("valkey: connected (distributed state enabled)")
	}

	// Org purge sweeper: nightly hard-purge of orgs whose soft-delete grace has
	// elapsed — every run of every team with its blobs through the run store,
	// then all team-scoped data across the cloud collections, then the
	// identity cascade. Elected on one replica by the server's lease
	// (idempotent: PurgeOrg no-ops once the org is gone, and a deferred or
	// failed pass leaves the org pending for the next). The run batch is the
	// operator's bound on one pass; the force list is the escape hatch for an
	// org a run withholds for good.
	var orgPurgeSweeper *orgsweep.Sweeper
	if authStack.authSvc != nil {
		runBatch, err := orgsweep.RunBatchFromEnv()
		if err != nil {
			return err
		}
		forceSweep := orgsweep.ForceSweepFromEnv()
		for id := range forceSweep {
			logger.Warn("orgsweep: %s names org %s — its purge sweeps past the runs it cannot delete, abandoning their objects in the bucket", orgsweep.ForceSweepEnv, id)
		}
		orgPurgeSweeper = &orgsweep.Sweeper{
			Purger: &orgsweep.Purger{
				DB:         st.DB(),
				Store:      authStack.identityStore,
				Cascade:    authStack.authSvc.DeleteOrgCascade,
				Logger:     logger,
				Runs:       st,
				RunBatch:   runBatch,
				ForceSweep: forceSweep,
			},
			HourUTC: 2,
			Logger:  logger,
		}
	}

	// The un-leased claim horizon is a startup dial: read it before the
	// coordinator's sweeps run, refuse a bad value rather than start a
	// watchdog measuring against a horizon nobody intended.
	if horizon, err := boardmongo.ConfigureUnleasedClaimHorizonFromEnv(); err != nil {
		return err
	} else if horizon != boardmongo.DefaultUnleasedClaimHorizon {
		logger.Info("board watchdog: un-leased claim horizon set to %s (%s)", horizon, boardmongo.UnleasedClaimHorizonEnv)
	}

	legalSurface, err := loadLegalSurface(cfg, logger)
	if err != nil {
		return err
	}
	orgDefaults, err := orgLimitDefaultsFromEnv()
	if err != nil {
		return err
	}
	// The connector ingress lane's dials: a value that does not parse
	// refuses to start the server rather than read as the default — the
	// operator stated a bound.
	intakeRetention, err := intake.RetentionFromEnv(os.Getenv)
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	intakeBacklogMax, err := intake.BacklogMaxFromEnv(os.Getenv)
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}

	srv := server.New(server.Config{
		Port:        serverOpts.port,
		Bind:        serverOpts.bind,
		Bots:        server.BotsConfig{Paths: botsPaths},
		ExamplesDir: examplesDir,
		WorkDir:     serverOpts.dir,
		Store:       st,
		// The launch guard's cross-clock comparison type-asserts ServerNow
		// on what THIS factory returns. No compile pin covers this seam —
		// a decorator wrapped around the returned closure compiles fine
		// (cloudBoardFor's inner pin only checks the bare factory). The
		// real net is runtime: boardNow warns on any non-FS board without
		// a server clock, so a wrapper degrades LOUDLY, never silently.
		CloudBoardFor:         cloudBoardFor(st),
		IssueTenantResolver:   issueTenantResolver(st),
		CloudBoardCoordinator: boardmongo.NewCoordinator(st.DB()),
		TriggerStore:          trigger.NewMongoSubscriptionStore(st.DB()),
		ScheduledBots:         cloudsched.NewMongoStore(st.DB()),
		OrgPurgeSweeper:       orgPurgeSweeper,
		Alerts:                alertSettings,
		LaunchPublisher:       pub,
		StreamSource:          streamSrc,
		Mode:                  string(iterconfig.ModeCloud),
		RunnerEpoch:           selfEpoch,
		HighWaterEpoch:        highWaterEpoch,
		Superseded:            natsConn.Superseded(),
		FleetRegistry:         natsConn,
		ClaimRunnerEpoch: func() (uint64, bool, error) {
			wasSuperseded := natsConn.Superseded()
			// Join before the claim, which stays the last fallible boot
			// step; a generation already superseded at Connect never
			// serves launches, so it never joins.
			if !wasSuperseded {
				if err := membership.join(rootCtx); err != nil {
					return 0, false, err
				}
			}
			if err := natsConn.ClaimRunnerEpoch(rootCtx); err != nil {
				return 0, false, err
			}
			self, highWater := natsConn.RunnerEpoch()
			superseded := natsConn.Superseded()
			if superseded {
				membership.leave()
			}
			if superseded && !wasSuperseded {
				mreg.RolloutEpochRegression.WithLabelValues("server").Inc()
				logger.WithFields(map[string]any{"self_epoch": self, "high_water_epoch": highWater}).Error("server: epoch superseded while bootstrapping — entering diagnostic-only mode")
			}
			// Seed only after the final claim. An older process may have looked
			// current at Connect and become superseded while wiring; letting it
			// seed earlier could downgrade the hosted catalog after the new image
			// had already populated it.
			if !superseded && stores.marketplace != nil {
				if n, seedErr := cli.SeedMarketplaceDefault(rootCtx, stores.marketplace, serverOpts.dir); seedErr != nil {
					logger.Warn("cloud: marketplace seed failed: %v", seedErr)
				} else if n > 0 {
					logger.Info("cloud: seeded %d built-in bot(s) into the marketplace", n)
				}
			}
			return highWater, superseded, nil
		},
		AuthService:      authStack.authSvc,
		AuthSigner:       authStack.signer,
		OIDCRegistry:     registry,
		OIDCStates:       stores.oidcState,
		DesktopTickets:   stores.desktopTickets,
		WSTickets:        stores.wsTickets,
		OrgSSO:           stores.orgSSO,
		OrgDomains:       stores.orgDomain,
		ApiKeys:          stores.apiKeys,
		GenericSecrets:   stores.genericSecrets,
		BotBindings:      stores.botBindings,
		ForgeConnections: stores.forgeConn,
		Connections:      stores.connections,
		// The cloud catalog (#2757): the platform tier over the baked floor.
		// The TEAM tier is per-tenant, so it composes where a tenant is known
		// — ConnectorPackageStore below, which every tenant-known site reads
		// (the facade per grant, the connection CRUD, the connector webhook
		// lane). This static view serves only what names no tenant.
		ConnectorCatalog:            connection.NewLayeredCatalog(connection.PlatformCatalog(stores.connectorPkgs), connection.BakedCatalog()),
		ConnectorPackageStore:       stores.connectorPkgs,
		ForgeIntegrations:           stores.forgeIntegration,
		BoardBindings:               stores.boardBinding,
		ProvisionApprovals:          stores.forgeApprovals,
		ForgeOAuthApps:              stores.forgeOAuthApp,
		ForgeGitHubApp:              forgeGitHubAppFromEnv(),
		DisableForgeBrandAvatar:     forgeBrandAvatarDisabled(),
		PluginSources:               stores.pluginSources,
		PluginSourceFetcher:         pluginFetcher,
		BotSources:                  stores.botSources,
		BotRolesSettings:            stores.botRoles,
		PriceFeedConfigs:            stores.priceFeedConfigs,
		PriceFeedStates:             stores.priceFeedStates,
		RunnerPoolsSettings:         stores.runnerPools,
		BotVarsSettings:             stores.botVars,
		MaintenanceSettings:         stores.maintenance,
		BotVarsResolver:             botVarsResolver,
		SandboxSettings:             stores.sandboxCfg,
		SandboxResolver:             sandboxResolver,
		BudgetFloorSettings:         stores.budgetFloor,
		BudgetFloorResolver:         budgetFloorResolver,
		PlatformCredentialsSettings: stores.platformCreds,
		PlatformCredentialsResolver: platformCredAudience,
		WebhookConfigs:              stores.webhooks.Configs,
		WebhookDeliveries:           stores.webhooks.Deliveries,
		WebhookCounter:              stores.webhooks.Counter,
		WebhookDeferred:             stores.webhooks.Deferred,
		ConnectorIntakes:            intake.NewMongoStore(st.DB()),
		ConnectorPollers:            poller.NewMongoStore(st.DB()),
		ConnectorIntakeRetention:    intakeRetention,
		ConnectorIntakeBacklogMax:   intakeBacklogMax,
		ConfigShares:                stores.configShares,
		OrgUsage:                    stores.orgUsage,
		CredUsage:                   stores.credUsage,
		OrgDefaults:                 orgDefaults,
		CredPoolBroker:              credBroker,
		CredPoolPools:               stores.credPools,
		CredPoolAttachments:         stores.credAttachments,
		PoolUsageProbe:              cloudpublisher.AnthropicForfaitProbe(8 * time.Second),
		CredPoolPledges:             stores.credPledges,
		CredPoolLeases:              stores.credLeases,
		CredPoolLedger:              stores.credLedger,
		Audit:                       stores.audit,
		UsageCapSettings:            stores.usageCapSettings,
		UsageCaps:                   usageCapStore,
		Marketplace:                 stores.marketplace,
		Redis:                       redisClient,
		PATs:                        stores.pat,
		PATMaxTTL:                   patMaxTTLFromEnv(logger),
		Queue:                       natsConn,
		EventsBus:                   eventsBus,
		PushSubscriptions:           pushSubs,
		NotificationPrefs:           notifPrefs,
		NotificationSent:            notifSent,
		NotifiableRuns:              notifiableRuns,
		AlertsWebhookURL:            cfg.Alerts.Webhook.URL,
		WebPushVAPIDPublicKey:       cfg.WebPush.VAPIDPublicKey,
		WebPushVAPIDPrivateKey:      cfg.WebPush.VAPIDPrivateKey,
		WebPushSubscriber:           cfg.WebPush.Subscriber,
		WebPushMaxSubscriptions:     cfg.WebPush.MaxSubscriptions,
		MemoryStore:                 stores.memory,
		RunSecrets:                  stores.runSecrets,
		Sealer:                      sealer,
		OAuthForfait:                stores.oauth,
		OAuthPending:                stores.oauthPending,
		AnthropicOAuthClientID:      cfg.Auth.OAuthForfait.AnthropicClientID,
		CodexOAuthClientID:          cfg.Auth.OAuthForfait.CodexClientID,
		AccessTTL:                   cfg.Auth.AccessTTL,
		RefreshTTL:                  cfg.Auth.RefreshTTL,
		PublicURL:                   cfg.Auth.PublicURL,
		CanonicalRedirect:           cfg.Auth.CanonicalRedirect,
		Legal:                       legalSurface,
		SignupMode:                  cfg.Auth.SignupMode,
		CookieDomain:                cfg.Auth.CookieDomain,
		CookieSecure:                cfg.Auth.CookieSecure,
		TrustedProxyCIDRs:           cfg.Auth.TrustedProxyCIDRs,
		TrustedProxyHops:            cfg.Auth.TrustedProxyHops,
		ForwardedHeader:             cfg.Auth.ForwardedHeader,
		DisableAuth:                 disableAuth,
		Metrics:                     mreg,
		ModelPrefs:                  modelPrefStore,
		RunWatches:                  runwatch.NewMongoStore(st.DB()),
		// /readyz pings each dependency under a 1s deadline. Only Mongo is
		// CRITICAL (it is the store — without it the pod serves nothing
		// real): the others are reported as "degraded" in the probe body
		// and left at 200. Every replica pings the same backends, so
		// gating readiness on all of them turns a 15s NATS/S3 blip into a
		// fleet-wide outage — all pods leave the Service at once and the
		// ingress 503s even the routes that never touch them.
		ReadinessChecks: map[string]server.ReadinessCheck{
			"mongo": {Ping: st.Ping, Critical: true},
			"nats":  {Ping: natsConn.Ping},
			"s3":    {Ping: bc.Ping},
			"valkey": {Ping: func(ctx context.Context) error {
				if redisClient == nil {
					return nil // not configured → not a dependency
				}
				return redisClient.Ping(ctx)
			}},
		},
		// Lame-duck window: /readyz answers 503 for this long before the
		// listener closes, so the endpoints controller can pull the pod
		// out of the Service first (no connection-refused on a deploy or
		// an HPA scale-down).
		ShutdownDelay: cfg.Server.ShutdownDelay,
	}, logger)

	// Every boot reader of the deployment's own credentials is done: none of
	// them stays in the environment the rest of the process, its workflows
	// and their children see.
	if err := iterconfig.ScrubPlatformSecrets(); err != nil {
		return fmt.Errorf("server: %w", err)
	}
	// The sovereign-pool reconciler (#2029): the server owns the per-pool
	// topology — immediate pass + a tick, idempotent, self-healing; two
	// replicas reconcile the same registry side by side.
	go srv.RunRunnerPoolReconciler(rootCtx, natsq.NewPoolTopology(natsConn), 30*time.Second, logger.Warn)
	return runServerLoop(rootCtx, srv, mreg, cfg.Metrics.Port, cfg.Server.ShutdownTeardown, logger)
}

// cloudStores bundles every Mongo-backed store the cloud server wires
// into its single server.Config{} literal. Holding them as one value
// keeps runServer's body readable: the construction + schema-ensure
// loop lives in buildCloudStores, and the caller just feeds the
// resulting fields back into the Config.
type cloudStores struct {
	apiKeys          *secrets.MongoApiKeyStore
	genericSecrets   *secrets.MongoGenericSecretStore
	runSecrets       *secrets.MongoRunSecretsStore
	oauth            *secrets.MongoOAuthStore
	oauthPending     *secrets.MongoOAuthPendingStore
	botBindings      *secrets.MongoBotSecretBindingStore
	webhooks         *webhooks.MongoStores
	configShares     *configshare.MongoStore
	forgeConn        *connection.MongoForgeStore
	connections      *connection.MongoStore
	connectorPkgs    *connection.MongoPackageStore
	forgeIntegration *forge.MongoRepoIntegrationStore
	boardBinding     *forge.MongoBoardBindingStore
	forgeApprovals   *forge.MongoProvisionApprovalStore
	forgeOAuthApp    *forge.MongoOAuthAppStore
	pluginSources    *pluginsource.MongoStore
	botSources       *botsource.MongoStore
	orgSSO           *orgsso.MongoStore
	orgDomain        *orgsso.MongoDomainStore
	oidcState        *oidc.MongoStateStore
	desktopTickets   *desktopsso.MongoStore
	wsTickets        *wsticket.MongoStore
	orgUsage         *orgusage.MongoCounter
	credUsage        *credusage.MongoCounter
	credPools        *credpool.MongoPoolStore
	credPledges      *credpool.MongoPledgeStore
	credAttachments  *credpool.MongoAttachmentStore
	credLeases       *credpool.MongoLeaseStore
	credLedger       *credpool.MongoLedger
	audit            *audit.MongoStore
	usageCapSettings *usagecap.MongoSettingsStore
	botRoles         *platformcfg.MongoStore[platformcfg.BotRoles]
	priceFeedConfigs pricefeed.ConfigStore
	priceFeedStates  pricefeed.StateStore
	runnerPools      *platformcfg.MongoStore[platformcfg.RunnerPools]
	sandboxCfg       *platformcfg.MongoStore[platformcfg.Sandbox]
	botVars          *platformcfg.MongoStore[platformcfg.BotVars]
	maintenance      *platformcfg.MongoStore[platformcfg.Maintenance]
	platformCreds    *platformcfg.MongoStore[platformcfg.PlatformCredentials]
	budgetFloor      *platformcfg.MongoStore[budgetfloor.Policy]
	marketplace      marketplace.Store
	pat              *pat.MongoStore
	memory           *mongostore.MongoMemoryStore
}

// buildCloudStores constructs every Mongo-backed store the cloud
// server depends on and runs EnsureSchema on them in a single
// table-driven loop. Construction order is preserved exactly so the
// resulting EnsureSchema sequence matches the historical inline
// blocks (api_keys → generic_secrets → … → pat → memory). Marketplace
// is opt-in via ITERION_CLOUD_MARKETPLACE and is appended to the
// table only when enabled.
func buildCloudStores(ctx context.Context, st *mongostore.Store, logger *iterlog.Logger) (*cloudStores, error) {
	s := &cloudStores{
		apiKeys:          secrets.NewMongoApiKeyStore(st.DB()),
		genericSecrets:   secrets.NewMongoGenericSecretStore(st.DB()),
		runSecrets:       secrets.NewMongoRunSecretsStore(st.DB()),
		oauth:            secrets.NewMongoOAuthStore(st.DB()),
		oauthPending:     secrets.NewMongoOAuthPendingStore(st.DB()),
		botBindings:      secrets.NewMongoBotSecretBindingStore(st.DB()),
		webhooks:         webhooks.NewMongoStores(st.DB()),
		configShares:     configshare.NewMongoStore(st.DB()),
		forgeConn:        connection.NewMongoForgeStore(st.DB()),
		connections:      connection.NewMongoStore(st.DB()),
		connectorPkgs:    connection.NewMongoPackageStore(st.DB()),
		forgeIntegration: forge.NewMongoRepoIntegrationStore(st.DB()),
		boardBinding:     forge.NewMongoBoardBindingStore(st.DB()),
		forgeApprovals:   forge.NewMongoProvisionApprovalStore(st.DB()),
		forgeOAuthApp:    forge.NewMongoOAuthAppStore(st.DB()),
		pluginSources:    pluginsource.NewMongoStore(st.DB()),
		botSources:       botsource.NewMongoStore(st.DB()),
		botRoles:         platformcfg.NewMongoBotRoles(st.DB()),
		priceFeedConfigs: pricefeed.NewMongoConfigStore(st.DB()),
		priceFeedStates:  pricefeed.NewMongoStateStore(st.DB()),
		runnerPools:      platformcfg.NewMongoRunnerPools(st.DB()),
		sandboxCfg:       platformcfg.NewMongoSandbox(st.DB()),
		botVars:          platformcfg.NewMongoBotVars(st.DB()),
		maintenance:      platformcfg.NewMongoMaintenance(st.DB()),
		platformCreds:    platformcfg.NewMongoPlatformCredentials(st.DB()),
		budgetFloor:      platformcfg.NewMongoBudgetFloor(st.DB()),
		orgSSO:           orgsso.NewMongoStore(st.DB()),
		orgDomain:        orgsso.NewMongoDomainStore(st.DB()),
		// Mongo-backed OIDC state store: PendingAuth must survive across replicas
		// (an OIDC /start on pod A and /callback on pod B), which the per-process
		// memory store can't guarantee in HA.
		oidcState:        oidc.NewMongoStateStore(st.DB(), 10*time.Minute),
		desktopTickets:   desktopsso.NewMongoStore(st.DB(), 2*time.Minute),
		wsTickets:        wsticket.NewMongoStore(st.DB(), time.Minute),
		orgUsage:         orgusage.NewMongoCounter(st.DB()),
		credUsage:        credusage.NewMongoCounter(st.DB()),
		credPools:        credpool.NewMongoPoolStore(st.DB()),
		credAttachments:  credpool.NewMongoAttachmentStore(st.DB()),
		credPledges:      credpool.NewMongoPledgeStore(st.DB()),
		credLeases:       credpool.NewMongoLeaseStore(st.DB()),
		credLedger:       credpool.NewMongoLedger(st.DB()).WithLogger(logger),
		audit:            audit.NewMongoStore(st.DB()),
		usageCapSettings: usagecap.NewMongoSettingsStore(st.DB()),
		pat:              pat.NewMongoStore(st.DB()),
		memory:           mongostore.NewMongoMemoryStore(st.DB()).WithLogger(logger),
	}

	// Hosted marketplace (Mongo-backed) — opt-in for cloud via
	// ITERION_CLOUD_MARKETPLACE. When enabled it serves the public browse
	// view (account ids and moderation metadata projected away for
	// non-owners — marketplace.ForViewer), authenticated submissions that
	// land pending moderation, and the moderation queue; the install and
	// uninstall paths stay local-only (see pkg/server/marketplace_routes.go).
	// It also sets marketplace_enabled. Local self-host wires a JSONStore
	// unconditionally in pkg/cli/studio.go.
	marketplaceEnabled, _ := strconv.ParseBool(os.Getenv("ITERION_CLOUD_MARKETPLACE"))

	schemas := []schemaEnsurer{
		{"api_keys", s.apiKeys.EnsureSchema},
		{"generic_secrets", s.genericSecrets.EnsureSchema},
		{"run_secrets", s.runSecrets.EnsureSchema},
		{"oauth", s.oauth.EnsureSchema},
		{"oauth_pending", s.oauthPending.EnsureSchema},
		{"bot_secret_bindings", s.botBindings.EnsureSchema},
		{"webhooks", func(c context.Context) error { return webhooks.EnsureSchema(c, st.DB()) }},
		{"forge_connections", s.forgeConn.EnsureSchema},
		{"connections", s.connections.EnsureSchema},
		{"connector_packages", s.connectorPkgs.EnsureSchema},
		{"repo_integrations", s.forgeIntegration.EnsureSchema},
		{"forge_board_bindings", s.boardBinding.EnsureSchema},
		{"forge_provision_approvals", s.forgeApprovals.EnsureSchema},
		{"forge_oauth_apps", s.forgeOAuthApp.EnsureSchema},
		{"plugin_sources", s.pluginSources.EnsureSchema},
		{"bot_sources", s.botSources.EnsureSchema},
		{"org_sso_providers", s.orgSSO.EnsureSchema},
		{"org_verified_domains", s.orgDomain.EnsureSchema},
		{"oidc_states", s.oidcState.EnsureSchema},
		{"desktop_sso_tickets", s.desktopTickets.EnsureSchema},
		{"ws_tickets", s.wsTickets.EnsureSchema},
		{"org_usage", func(c context.Context) error { return orgusage.EnsureSchema(c, st.DB()) }},
		{"credential_usage", func(c context.Context) error { return credusage.EnsureSchema(c, st.DB()) }},
		{"cred_pool", func(c context.Context) error { return credpool.EnsureSchema(c, st.DB()) }},
		{"audit", func(c context.Context) error { return audit.EnsureSchema(c, st.DB()) }},
		{"board", func(c context.Context) error { return boardmongo.EnsureSchema(c, st.DB()) }},
		{"trigger_subscriptions", func(c context.Context) error { return trigger.NewMongoSubscriptionStore(st.DB()).EnsureSchema(c) }},
		{"connector_intake", func(c context.Context) error { return intake.EnsureSchema(c, st.DB()) }},
		{"connector_poller", func(c context.Context) error { return poller.EnsureSchema(c, st.DB()) }},
		{"assistant_run_watches", func(c context.Context) error { return runwatch.NewMongoStore(st.DB()).EnsureSchema(c) }},
		{"scheduled_bots", func(c context.Context) error { return cloudsched.EnsureSchema(c, st.DB()) }},
		{"config_shares", func(c context.Context) error { return configshare.EnsureSchema(c, st.DB()) }},
		// The server READS and WRITES the usage-cap records (the admin
		// settings routes and the cap gate), so it owes their indexes too:
		// before this line only the runner ensured them, and a deployment
		// whose runner had never booted served the cap surface on an
		// unindexed collection.
		{"usage_caps", func(c context.Context) error { return usagecap.EnsureSchema(c, st.DB()) }},
	}
	if marketplaceEnabled {
		schemas = append(schemas, schemaEnsurer{"marketplace", func(c context.Context) error { return marketplace.EnsureSchema(c, st.DB()) }})
	}
	schemas = append(schemas,
		schemaEnsurer{"pat", func(c context.Context) error { return pat.EnsureSchema(c, st.DB()) }},
		schemaEnsurer{"memory", s.memory.EnsureSchema},
	)

	if err := runSchemaEnsurers(ctx, schemas); err != nil {
		return nil, err
	}
	if marketplaceEnabled {
		s.marketplace = marketplace.NewMongoStore(st.DB())
	}
	return s, nil
}

// newPluginSourceFetcher builds the fetcher for team-scoped, git-hosted
// plugins (ADR-080), shared by the launch-time resolver and the registration
// endpoint's verification so both materialise a source the same way. The
// cache dir is deliberately ephemeral: the durable authority is the Mongo
// record, so a cold pod re-derives its checkouts instead of depending on
// pod-local state that a restart would silently lose.
//
// The read credential is used strictly BY REFERENCE — the secret id travels on
// the source record, the value is unsealed here and handed to the fetcher,
// which passes it to git via an askpass helper (never argv, never a log line).
func newPluginSourceFetcher(stores *cloudStores, sealer secrets.Sealer) *pluginsource.Fetcher {
	if stores == nil || stores.pluginSources == nil || sealer == nil {
		return nil
	}
	return &pluginsource.Fetcher{
		CacheDir: filepath.Join(os.TempDir(), "iterion-plugin-sources"),
		CredentialFor: func(ctx context.Context, s pluginsource.PluginSource) (string, error) {
			if s.SecretID == "" {
				return "", nil // public repository
			}
			gs, err := stores.genericSecrets.Get(store.WithTenant(ctx, s.TenantID), s.SecretID)
			if err != nil {
				return "", err
			}
			plain, err := secrets.OpenGenericSecret(sealer, gs.ID, gs.SealedSecret)
			if err != nil {
				return "", err
			}
			return string(plain), nil
		},
	}
}

// newPluginSourceResolver is the launch-time half: the store plus the shared
// fetcher. Nil when plugin sources are not wired, which keeps the publisher on
// its local-only behaviour.
func newPluginSourceResolver(stores *cloudStores, fetcher *pluginsource.Fetcher, logger *iterlog.Logger) *pluginsource.Resolver {
	if stores == nil || stores.pluginSources == nil || fetcher == nil {
		return nil
	}
	return &pluginsource.Resolver{
		Store:   stores.pluginSources,
		Fetcher: fetcher,
		Warnf:   logger.Warn,
	}
}

// schemaEnsurer pairs a Mongo collection label (used in the
// "server: ensure <label> schema" error wrapping) with the
// EnsureSchema callable. buildCloudStores + buildAuthStack walk a
// slice of these in a single loop so each schema-ensure line stays a
// one-liner.
type schemaEnsurer struct {
	label string
	fn    func(context.Context) error
}

// runSchemaEnsurers walks a slice of schemaEnsurer entries, applying
// the standard "server: ensure <label> schema: %w" error wrapping on
// the first failure. Stops on the first error.
func runSchemaEnsurers(ctx context.Context, ensurers []schemaEnsurer) error {
	for _, e := range ensurers {
		if err := e.fn(ctx); err != nil {
			return fmt.Errorf("server: ensure %s schema: %w", e.label, err)
		}
	}
	return nil
}

// authStack holds the auth-side dependencies built after the cloud
// stores: the identity/session stores, the JWT signer, and the
// assembled auth.Service. Returned as a bundle so runServer can feed
// individual fields back into server.Config without juggling a long
// argument list.
type authStack struct {
	identityStore *identity.MongoStore
	sessions      *iterauth.MongoSessionStore
	signer        *iterauth.JWTSigner
	resetStore    *iterauth.MongoPasswordResetStore
	emailChanges  *iterauth.MongoEmailChangeStore
	authSvc       *iterauth.Service
}

// buildAuthStack wires the identity store, sessions store, JWT
// signer, mailer, password-reset store, and the assembled
// auth.Service. The construction + schema-ensure order matches the
// historical inline sequence (identity → sessions → password_resets).
// Mailer construction is delegated to buildMailer (SMTP when
// ITERION_SMTP_HOST is set, else the log fallback).
func buildAuthStack(ctx context.Context, cfg iterconfig.Config, st *mongostore.Store, stores *cloudStores, logger *iterlog.Logger) (*authStack, error) {
	a := &authStack{
		identityStore: identity.NewMongoStore(st.DB()),
		sessions:      iterauth.NewMongoSessionStore(st.DB()),
		resetStore:    iterauth.NewMongoPasswordResetStore(st.DB()),
		emailChanges:  iterauth.NewMongoEmailChangeStore(st.DB()),
	}

	if err := runSchemaEnsurers(ctx, []schemaEnsurer{
		{"identity", a.identityStore.EnsureSchema},
		{"sessions", a.sessions.EnsureSchema},
	}); err != nil {
		return nil, err
	}

	signer, err := iterauth.NewJWTSigner(cfg.Auth.JWTSecret, cfg.Auth.AccessTTL)
	if err != nil {
		return nil, fmt.Errorf("server: build jwt signer: %w", err)
	}
	a.signer = signer

	// SMTP: ITERION_SMTP_HOST switches the real mailer on; otherwise the log
	// fallback keeps flows testable and server_info reports email_enabled=false
	// so the SPA hides forgot-password.
	mailer, err := buildMailer(logger)
	if err != nil {
		return nil, err
	}
	if err := runSchemaEnsurers(ctx, []schemaEnsurer{
		{"password_resets", a.resetStore.EnsureSchema},
		{"email_changes", a.emailChanges.EnsureSchema},
	}); err != nil {
		return nil, err
	}

	svc, err := iterauth.NewService(iterauth.Config{
		Store:                    a.identityStore,
		Sessions:                 a.sessions,
		Signer:                   signer,
		SignupMode:               iterauth.SignupMode(cfg.Auth.SignupMode),
		GitHubUngrantedPolicy:    iterauth.GitHubUngrantedPolicy(cfg.Auth.OIDC.GitHubUngrantedPolicy),
		RefreshTTL:               cfg.Auth.RefreshTTL,
		RefreshReuseGrace:        &cfg.Auth.RefreshReuseGrace,
		Logger:                   logger,
		Resets:                   a.resetStore,
		EmailChanges:             a.emailChanges,
		BootstrapAdminEmail:      cfg.Auth.BootstrapAdminEmail,
		Mailer:                   mailer,
		PublicURL:                cfg.Auth.PublicURL,
		OrgSSO:                   stores.orgSSO,
		Domains:                  stores.orgDomain,
		TrustedAutoLinkProviders: cfg.Auth.TrustedAutoLinkProviders,
	})
	if err != nil {
		return nil, fmt.Errorf("server: build auth service: %w", err)
	}
	a.authSvc = svc
	return a, nil
}

// patMaxTTLFromEnv parses ITERION_PAT_MAX_TTL (a Go duration, e.g.
// "2160h" = 90 days) into the platform-wide cap applied to every
// personal access token. Unset or invalid values return 0 (no cap);
// an invalid value is logged so the operator notices.
func patMaxTTLFromEnv(logger *iterlog.Logger) time.Duration {
	v := os.Getenv("ITERION_PAT_MAX_TTL")
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		logger.Warn("server: invalid ITERION_PAT_MAX_TTL %q ignored", v)
		return 0
	}
	return d
}

// botsPathsFromEnv reads ITERION_BOTS_PATH — the colon-separated list
// of directories the inbound-webhook bot resolver searches for
// recipes. The official image ships the catalog at /opt/iterion/bots
// and sets this; an empty value means studio still discovers bots via
// WorkDir but webhook-driven launches won't find anything.
func botsPathsFromEnv() []string {
	bp := os.Getenv("ITERION_BOTS_PATH")
	if bp == "" {
		return nil
	}
	return filepath.SplitList(bp)
}

// runServerLoop starts the dedicated Prometheus metrics listener and
// the main HTTP server, then blocks until SIGINT/SIGTERM (via the
// parent rootCtx) or the server returns an error. On signal it runs a
// graceful shutdown bounded by teardown; on listen error it propagates
// the error upstream. Metrics startup is synchronous so a port-conflict
// surfaces at boot, not later.
func runServerLoop(rootCtx context.Context, srv *server.Server, mreg *metrics.Registry, metricsPort int, teardown time.Duration, logger *iterlog.Logger) error {
	// Prometheus metrics on a dedicated port (plan §F T-40). Bound
	// synchronously so a port-conflict surfaces at boot, not later.
	metricsAddr := fmt.Sprintf(":%d", metricsPort)
	metricsSrv, err := mreg.StartServer(metricsAddr, logger)
	if err != nil {
		return fmt.Errorf("server: start metrics: %w", err)
	}
	defer func() { _ = metrics.ShutdownServer(metricsSrv) }()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case <-rootCtx.Done():
		// The teardown budget sits ON TOP of the lame-duck delay the
		// server waits out first — otherwise the delay would eat the
		// window in-flight requests need. k8s
		// terminationGracePeriodSeconds must cover the sum (the chart
		// comments the arithmetic).
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), srv.ShutdownDelay()+teardown)
		defer shutdownCancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// bootstrapAdminDrift is the declarative reconcile's arithmetic: the fields
// of `existing` that disagree with the declared secret, and nothing else — a
// restart that finds the admin aligned writes nothing. The patch carries NO
// precondition, deliberately: the declared secret is the authority, which
// makes this the explicit re-enable path a disabled bootstrap admin recovers
// through. The declared password is hashed only when the stored credential
// does not already match it.
func bootstrapAdminDrift(existing identity.User, declaredPW string) (identity.UserPatch, error) {
	var patch identity.UserPatch
	if !existing.IsSuperAdmin {
		super := true
		patch.IsSuperAdmin = &super
	}
	if existing.Status != identity.UserStatusActive {
		active := identity.UserStatusActive
		patch.Status = &active
	}
	if ok, _ := iterauth.VerifyPassword(declaredPW, existing.PasswordHash); !ok {
		hash, err := iterauth.HashPassword(declaredPW)
		if err != nil {
			return identity.UserPatch{}, fmt.Errorf("server: hash bootstrap password: %w", err)
		}
		patch.PasswordHash = &hash
	}
	return patch, nil
}

// bootstrapAdmin reconciles the configured super-admin per the
// ITERION_BOOTSTRAP_ADMIN_* policy. No-op when no email is configured or auth
// is disabled. A declared password (ITERION_BOOTSTRAP_ADMIN_PASSWORD, a k8s
// secret) is AUTHORITATIVE and reconciled idempotently; an un-activated admin
// gets a fresh temp password re-issued; an empty users collection gets the
// admin created. Passwords are never logged on the declarative path.
func bootstrapAdmin(ctx context.Context, cfg iterconfig.Config, identityStore *identity.MongoStore, authSvc *iterauth.Service, disableAuth bool, logger *iterlog.Logger) error {
	email := cfg.Auth.BootstrapAdminEmail
	if email == "" || disableAuth {
		return nil
	}
	declaredPW := strings.TrimSpace(cfg.Auth.BootstrapAdminPassword)
	existing, getErr := identityStore.GetUserByEmail(ctx, email)
	switch {
	case getErr == nil:
		switch {
		case declaredPW != "":
			// Declarative admin: the secret is AUTHORITATIVE — ensure an active
			// super-admin whose password matches it, resetting only on drift so
			// idempotent restarts are no-ops. The password is never logged.
			patch, err := bootstrapAdminDrift(existing, declaredPW)
			if err != nil {
				return err
			}
			if patch.PasswordHash != nil {
				logger.Info("server: BOOTSTRAP super-admin %s password reconciled to ITERION_BOOTSTRAP_ADMIN_PASSWORD", email)
			}
			if !patch.Empty() {
				if _, err := identityStore.PatchUser(ctx, existing.ID, patch); err != nil {
					return fmt.Errorf("server: reconcile bootstrap admin: %w", err)
				}
			}
		case existing.Status == identity.UserStatusPendingPasswordChange:
			// No declared password and the admin was never activated. Re-issue
			// a fresh temp password so an operator who lost the first one (e.g.
			// the pod restarted before it was captured) can recover by
			// restarting. An already-active admin's password is never reset.
			pw, err := randomBootstrapPassword()
			if err != nil {
				return fmt.Errorf("server: bootstrap password: %w", err)
			}
			hash, err := iterauth.HashPassword(pw)
			if err != nil {
				return fmt.Errorf("server: hash bootstrap password: %w", err)
			}
			// The credential alone: the account stays pending_password_change
			// and keeps every other field this read predates.
			if _, err := identityStore.PatchUser(ctx, existing.ID, identity.UserPatch{PasswordHash: &hash}); err != nil {
				return fmt.Errorf("server: re-issue bootstrap admin: %w", err)
			}
			logger.Warn("server: BOOTSTRAP super-admin %s still pending — re-issued temp_password=%s (rotate via POST /api/auth/password/change, or set ITERION_BOOTSTRAP_ADMIN_PASSWORD)", email, pw)
		}
		// getErr == nil && active && no declared password → no-op.
	case errors.Is(getErr, identity.ErrNotFound):
		// First boot with an empty users collection → create the admin.
		count, err := identityStore.UserCount(ctx)
		if err != nil {
			return fmt.Errorf("server: user count: %w", err)
		}
		if count == 0 {
			if declaredPW != "" {
				// Declarative: create an ACTIVE super-admin with the secret
				// password — no temp-password dance, GitOps-friendly.
				if _, _, err := authSvc.CreateUserAndPersonalTeam(ctx, email, "Bootstrap admin", declaredPW, true, identity.UserStatusActive); err != nil {
					return fmt.Errorf("server: bootstrap admin: %w", err)
				}
				logger.Info("server: BOOTSTRAP super-admin created (active) from ITERION_BOOTSTRAP_ADMIN_PASSWORD — email=%s", email)
			} else {
				pw, err := randomBootstrapPassword()
				if err != nil {
					return fmt.Errorf("server: bootstrap password: %w", err)
				}
				if _, _, err := authSvc.CreateUserAndPersonalTeam(ctx, email, "Bootstrap admin", pw, true, identity.UserStatusPendingPasswordChange); err != nil {
					return fmt.Errorf("server: bootstrap admin: %w", err)
				}
				logger.Warn("server: BOOTSTRAP super-admin created — email=%s temp_password=%s (rotate via POST /api/auth/password/change, or set ITERION_BOOTSTRAP_ADMIN_PASSWORD)", email, pw)
			}
		}
	case getErr != nil:
		return fmt.Errorf("server: bootstrap admin lookup: %w", getErr)
	}
	return nil
}

// buildMailer returns an SMTP mailer when ITERION_SMTP_HOST is set, else a
// log-only fallback (which keeps auth flows testable and reports
// email_enabled=false to the SPA).
func buildMailer(logger *iterlog.Logger) (mail.Mailer, error) {
	host := os.Getenv("ITERION_SMTP_HOST")
	if host == "" {
		return &mail.LogMailer{Logger: logger}, nil
	}
	port, _ := strconv.Atoi(os.Getenv("ITERION_SMTP_PORT"))
	startTLS := true
	if v := os.Getenv("ITERION_SMTP_STARTTLS"); v != "" {
		startTLS, _ = strconv.ParseBool(v)
	}
	smtpMailer, err := mail.NewSMTP(mail.Config{
		Host:     host,
		Port:     port,
		Username: os.Getenv("ITERION_SMTP_USERNAME"),
		Password: os.Getenv("ITERION_SMTP_PASSWORD"),
		From:     os.Getenv("ITERION_SMTP_FROM"),
		StartTLS: startTLS,
		Logger:   logger,
	})
	if err != nil {
		return nil, fmt.Errorf("server: smtp config: %w", err)
	}
	logger.Info("server: SMTP mailer enabled (host=%s)", host)
	return smtpMailer, nil
}

// buildOIDCRegistry wires the enabled OIDC connectors (Google, GitHub,
// generic) into a fresh registry.
func buildOIDCRegistry(cfg iterconfig.Config) *oidc.Registry {
	registry := oidc.NewRegistry()
	if cfg.Auth.OIDC.Google.Enabled {
		registry.Register(oidc.NewGoogleConnector(cfg.Auth.OIDC.Google.ClientID, cfg.Auth.OIDC.Google.ClientSecret, cfg.Auth.OIDC.Google.DisplayName))
	}
	if cfg.Auth.OIDC.GitHub.Enabled {
		registry.Register(oidc.NewGitHubConnector(cfg.Auth.OIDC.GitHub.ClientID, cfg.Auth.OIDC.GitHub.ClientSecret, cfg.Auth.OIDC.GitHub.DisplayName))
	}
	if cfg.Auth.OIDC.Generic.Enabled {
		registry.Register(oidc.NewGenericConnector(cfg.Auth.OIDC.Generic.IssuerURL, cfg.Auth.OIDC.Generic.ClientID, cfg.Auth.OIDC.Generic.ClientSecret, cfg.Auth.OIDC.Generic.DisplayName, cfg.Auth.OIDC.Generic.Scopes))
	}
	return registry
}

// envBoolStrict reads a boolean env knob: unset or empty is false, and a
// value strconv cannot parse refuses the boot rather than reading as off.
func envBoolStrict(name string) (bool, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s=%q: want a boolean (1/0, true/false)", name, v)
	}
	return b, nil
}

// rotatedOAuthKinds names the forfait kinds this server's refresh worker
// rotates, mirroring its gate (pkg/server's oauthRefreshWorker): no worker
// at all without a client id for either kind; claude_code only with its
// own; codex whenever the worker runs, its credential naming its client.
func rotatedOAuthKinds(cfg iterconfig.Config) []secrets.OAuthKind {
	anthropic := cfg.Auth.OAuthForfait.AnthropicClientID
	codex := cfg.Auth.OAuthForfait.CodexClientID
	if anthropic == "" && codex == "" {
		return nil
	}
	kinds := []secrets.OAuthKind{secrets.OAuthKindCodex}
	if anthropic != "" {
		kinds = append(kinds, secrets.OAuthKindClaudeCode)
	}
	return kinds
}

// loadLegalSurface reads the operator's legal surface (ADR-160) ONCE, before
// the server exists: a deployment that names a dir it cannot read, or a file
// that names no document, refuses to start rather than publish half a
// surface. A cloud deployment that publishes no document at all starts —
// the texts are the operator's to write, never the code's to refuse — but
// says so at WARN, because a public service owes its visitors a legal
// notice, a privacy policy and an accessibility statement.
func loadLegalSurface(cfg iterconfig.Config, logger *iterlog.Logger) (legal.Surface, error) {
	docs, err := legal.Load(cfg.Legal.DocumentsDir)
	if err != nil {
		return legal.Surface{}, fmt.Errorf("server: ITERION_LEGAL_DOCUMENTS_DIR: %w", err)
	}
	switch {
	case len(docs) > 0:
		logger.Info("server: %d legal document(s) published from %s", len(docs), cfg.Legal.DocumentsDir)
	case cfg.Mode == iterconfig.ModeCloud:
		logger.Warn("server: no legal document published (ITERION_LEGAL_DOCUMENTS_DIR unset or empty) — a public deployment owes its visitors a legal notice, a privacy policy and an accessibility statement (config.legal.* in the chart, ADR-160)")
	}
	return legal.Surface{
		Documents:     docs,
		ContactEmail:  strings.TrimSpace(cfg.Legal.ContactEmail),
		Accessibility: cfg.Legal.Accessibility(),
	}, nil
}
