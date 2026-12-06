package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/botregistry"
	"github.com/SocialGouv/iterion/pkg/botsetup"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/errtrack"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// The bot setup read model answers, for one bot in one team, what connecting
// it still needs: where it comes from, which repositories it serves, which
// triggers are wired against those it declares, which required secrets
// resolve, what the caller's launch would spend, and whether it ran lately.
// It is a view over the existing stores, never a second source of truth: each
// step reads its stores in its own goroutine under botSetupStepTimeout, and a
// store that fails makes that step unknown without failing the others.

const (
	// botSetupStepTimeout bounds each step's reads.
	botSetupStepTimeout = 5 * time.Second
	// botSetupRunWindowDays is how far back the first-run step looks.
	botSetupRunWindowDays = 30
	// botSetupSummaryRunLimit caps the runs the summary folds per team.
	botSetupSummaryRunLimit = 500
)

// botSetupSummaryPartial are the steps the summary does not evaluate: each
// would need a compile per bot.
var botSetupSummaryPartial = []string{botsetup.StepSecrets, botsetup.StepFunding}

func (s *Server) registerBotSetupRoutes() {
	s.mux.Handle("GET /api/teams/{id}/bots/{bot_id}/setup", s.requireAuth(http.HandlerFunc(s.handleBotSetup)))
	s.mux.Handle("GET /api/teams/{id}/bots/{bot_id}/workspace/configuration", s.requireAuth(http.HandlerFunc(s.handleBotWorkspaceConfiguration)))
	s.mux.Handle("GET /api/teams/{id}/bots/{bot_id}/workspace", s.requireAuth(http.HandlerFunc(s.handleBotWorkspace)))
	s.mux.Handle("GET /api/teams/{id}/bots/setup-summary", s.requireAuth(http.HandlerFunc(s.handleBotSetupSummary)))
}

// setupBot is a bot resolved for the setup read model, on the tier a launch
// in the team would serve it from.
type setupBot struct {
	entry  botregistry.EntryWithSchema
	origin string // tenant | platform | catalog
	// row is the team bot store row when origin is tenant.
	row *botsource.BotSource
	// materializeError says why a team row's metadata could not be read.
	materializeError string
}

// resolveSetupBot resolves name in teamID: the team bot store first, then the
// platform and baked catalog. found is false when no tier knows the bot; an
// error is a tier that did not answer.
func (s *Server) resolveSetupBot(ctx context.Context, teamID, name string) (setupBot, bool, error) {
	if s.botSources != nil {
		row, found, err := s.teamBotRow(ctx, teamID, name)
		if err != nil {
			return setupBot{}, false, fmt.Errorf("bot source %s/%s: %w", teamID, name, err)
		}
		if found {
			return s.setupBotOfRow(row), true, nil
		}
	}
	entry, found, err := s.effectiveFindByName(name)
	if err != nil || !found {
		return setupBot{}, false, err
	}
	return setupBot{entry: entry, origin: s.entryOrigin(entry.Name)}, true, nil
}

// setupBotOfRow materializes a team row's metadata. A row discovery cannot
// describe still resolves — the launch would try it — with its reason kept
// for the source step.
func (s *Server) setupBotOfRow(row botsource.BotSource) setupBot {
	out := setupBot{origin: "tenant", row: &row}
	entries, diags := s.materializeBotEntriesWithDiagnostics([]botsource.BotSource{row})
	if len(entries) == 1 {
		out.entry = entries[0]
		return out
	}
	out.entry.Name = row.Slug
	reasons := make([]string, 0, len(diags))
	for _, d := range diags {
		reasons = append(reasons, redactAbsolutePathsInText(d.Error))
	}
	if len(reasons) == 0 {
		reasons = append(reasons, "metadata could not be materialized: no manifest.yaml alongside more than one workflow, or a manifest this build cannot parse")
	}
	out.materializeError = strings.Join(reasons, "; ")
	return out
}

// sameBot reports whether two bot ids name the same bot: an exact match, or
// the NormalizeName-folded spelling the launcher also accepts.
func sameBot(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return a == b || botregistry.NormalizeName(a) == botregistry.NormalizeName(b)
}

// errSetupStepPanicked is the error of a step whose reads panicked. The panic
// itself is reported where it is recovered; the answer names no internals.
var errSetupStepPanicked = errors.New("internal error")

// awaitSetupStep runs fill in its own goroutine under botSetupStepTimeout and
// returns the function that waits for its result. When the deadline passes
// first, the wait answers failed; the goroutine's late result is dropped into
// a buffered channel nobody reads. A panic in fill is recovered and reported,
// and the step answers failed(errSetupStepPanicked): one broken step never
// takes the process down.
func awaitSetupStep[T any](ctx context.Context, step string, fill func(context.Context) T, failed func(error) T) func() T {
	sctx, cancel := context.WithTimeout(ctx, botSetupStepTimeout)
	ch := make(chan T, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				errtrack.CapturePanicFields(p, map[string]any{"surface": "server.botSetup." + step})
				ch <- failed(errSetupStepPanicked)
			}
		}()
		ch <- fill(sctx)
	}()
	return func() T {
		defer cancel()
		select {
		case v := <-ch:
			return v
		case <-sctx.Done():
			// The waits run one after another, so a step that answered in
			// time may be read after its deadline passed: its answer wins.
			select {
			case v := <-ch:
				return v
			default:
			}
			return failed(fmt.Errorf("%s: %w", step, sctx.Err()))
		}
	}
}

// onceSetupCompile runs compile once for every caller (onceSetupRead).
func onceSetupCompile(compile func() (*ir.Workflow, error)) func() (*ir.Workflow, error) {
	return onceSetupRead("compile", compile)
}

// onceSetupRead runs read once for every step that reads it. A panic in it is
// recovered and reported once, and every caller reads errSetupStepPanicked:
// sync.OnceValues alone re-panics the same value in each caller.
func onceSetupRead[T any](what string, read func() (T, error)) func() (T, error) {
	return sync.OnceValues(func() (v T, err error) {
		defer func() {
			if p := recover(); p != nil {
				errtrack.CapturePanicFields(p, map[string]any{"surface": "server.botSetup." + what})
				var zero T
				v, err = zero, errSetupStepPanicked
			}
		}()
		return read()
	})
}

// setupForgeRead is the team's forge connections and repository
// integrations, read once per setup and shared by the repositories and
// secrets steps.
type setupForgeRead struct {
	conns        []connection.ForgeConnection
	integrations []forge.RepoIntegration
}

// readSetupForge reads the forge stores of teamID. The caller checks they are
// wired.
func (s *Server) readSetupForge(ctx context.Context, teamID string) (setupForgeRead, error) {
	conns, err := s.forgeConnections.ListByTenant(ctx, teamID)
	if err != nil {
		return setupForgeRead{}, fmt.Errorf("list forge connections: %w", err)
	}
	integrations, err := s.forgeIntegrations.ListByTenant(ctx, teamID)
	if err != nil {
		return setupForgeRead{}, fmt.Errorf("list repo integrations: %w", err)
	}
	return setupForgeRead{conns: conns, integrations: integrations}, nil
}

func (s *Server) forgeWired() bool { return s.forgeIntegrations != nil && s.forgeConnections != nil }

// setupStepFailed is the status of a step whose source failed: unknown, with
// the error on the step, its absolute paths reduced to their last element.
// The failure is logged and reported, except when ctx was cancelled — the
// caller went away, and nothing failed — or when it is a recovered panic,
// already reported where it was recovered.
func (s *Server) setupStepFailed(ctx context.Context, step, teamID, bot string, err error) botsetup.Status {
	status := setupUnknown(err)
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		s.logDebug("bot setup %s/%s: step %s not read: the request was cancelled: %v", teamID, bot, step, err)
	case errors.Is(err, errSetupStepPanicked):
		s.logWarn("bot setup %s/%s: step %s panicked", teamID, bot, step)
	default:
		s.logWarn("bot setup %s/%s: step %s could not be read: %v", teamID, bot, step, err)
		errtrack.CaptureError(err, map[string]any{"surface": "server.botSetup", "step": step, "team_id": teamID, "bot": bot})
	}
	return status
}

// setupUnknown is the unknown status err leaves a step in, as the answer
// carries it: absolute paths reduced to their last element.
func setupUnknown(err error) botsetup.Status {
	return botsetup.Status{State: botsetup.StateUnknown, Summary: "Could not be read", Error: redactAbsolutePathsInText(err.Error())}
}

// notWired is the status of a step whose store this server does not wire.
func notWired(why string) botsetup.Status {
	return botsetup.Status{State: botsetup.StateNA, Summary: why}
}

func (s *Server) handleBotSetup(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "not a member of this team")
		return
	}
	name := strings.TrimSpace(r.PathValue("bot_id"))
	if name == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "bot id is required")
		return
	}
	ctx := teamPathTenantCtx(r)
	bot, found, err := s.resolveSetupBot(ctx, teamID, name)
	if err != nil {
		s.logWarn("bot setup %s/%s: bot resolution did not answer: %v", teamID, name, err)
		errtrack.CaptureError(err, map[string]any{"surface": "server.botSetup", "team_id": teamID, "bot": name})
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "bot resolution is unavailable: %v", err)
		return
	}
	if !found {
		s.httpErrorFor(w, r, http.StatusNotFound, "bot %q not found in this team", name)
		return
	}
	s.writeJSONFor(w, r, s.botSetup(ctx, id, teamID, bot))
}

// botSetup reads the six steps of bot in teamID for the caller id.
func (s *Server) botSetup(ctx context.Context, id auth.Identity, teamID string, bot setupBot) botsetup.BotSetup {
	botID := bot.entry.Name
	canEdit := s.canEditBots(ctx, id, teamID)
	out := botsetup.BotSetup{
		TeamID:     teamID,
		Bot:        botID,
		Origin:     bot.origin,
		Viewer:     botsetup.SetupViewer{CanEditBots: canEdit, CanManage: s.canManageTeam(ctx, id, teamID)},
		ObservedAt: time.Now().UTC(),
		Source:     sourceStep(bot, canEdit),
	}
	// The secrets and funding steps both read the compiled workflow: one
	// compile, shared, whichever step asks first.
	compiled := onceSetupCompile(func() (*ir.Workflow, error) {
		return s.compileSetupWorkflow(ctx, teamID, botID)
	})
	// The repositories and secrets steps read the same forge stores, the
	// triggers and secrets steps the same subscriptions: one read each.
	forgeRead := onceSetupRead("forge", func() (setupForgeRead, error) {
		return s.readSetupForge(ctx, teamID)
	})
	subsRead := onceSetupRead("subscriptions", func() ([]trigger.Subscription, error) {
		subs, err := s.cfg.TriggerStore.ListByBot(ctx, teamID, botID)
		if err != nil {
			return nil, fmt.Errorf("list subscriptions: %w", err)
		}
		return subs, nil
	})
	failed := func(step string) func(error) botsetup.Status {
		return func(err error) botsetup.Status { return s.setupStepFailed(ctx, step, teamID, botID, err) }
	}
	repos := awaitSetupStep(ctx, botsetup.StepRepositories, func(ctx context.Context) botsetup.RepositoriesStep {
		return s.repositoriesStep(ctx, teamID, bot.entry, forgeRead)
	}, func(err error) botsetup.RepositoriesStep {
		return botsetup.RepositoriesStep{Status: failed(botsetup.StepRepositories)(err), NeedsRepo: needsRepo(bot.entry)}
	})
	triggers := awaitSetupStep(ctx, botsetup.StepTriggers, func(ctx context.Context) botsetup.TriggersStep {
		return s.triggersStep(ctx, teamID, bot.entry, subsRead)
	}, func(err error) botsetup.TriggersStep {
		return botsetup.TriggersStep{Status: failed(botsetup.StepTriggers)(err), Declared: declaredKinds(bot.entry)}
	})
	secretsStep := awaitSetupStep(ctx, botsetup.StepSecrets, func(ctx context.Context) botsetup.SecretsStep {
		return s.secretsStep(ctx, id, teamID, botID, compiled, forgeRead, subsRead)
	}, func(err error) botsetup.SecretsStep {
		return botsetup.SecretsStep{Status: failed(botsetup.StepSecrets)(err)}
	})
	funding := awaitSetupStep(ctx, botsetup.StepFunding, func(ctx context.Context) botsetup.FundingStep {
		return s.fundingStep(ctx, id, teamID, botID, compiled)
	}, func(err error) botsetup.FundingStep {
		return botsetup.FundingStep{Status: failed(botsetup.StepFunding)(err)}
	})
	firstRun := awaitSetupStep(ctx, botsetup.StepFirstRun, func(ctx context.Context) botsetup.FirstRunStep {
		return s.firstRunStep(ctx, teamID, bot)
	}, func(err error) botsetup.FirstRunStep {
		return botsetup.FirstRunStep{Status: failed(botsetup.StepFirstRun)(err), WindowDays: botSetupRunWindowDays}
	})
	out.Repositories = repos()
	out.Triggers = triggers()
	out.Secrets = secretsStep()
	out.Funding = funding()
	out.FirstRun = firstRun()
	finishTriggers(&out.Triggers, out.Repositories)
	normalizeSetupSlices(&out)
	out.Fold()
	return out
}

// normalizeSetupSlices answers every list as an array, never null, so a
// client reads an empty step the same way whichever path produced it.
func normalizeSetupSlices(out *botsetup.BotSetup) {
	if out.Repositories.Repos == nil {
		out.Repositories.Repos = []botsetup.SetupRepo{}
	}
	if out.Triggers.Declared == nil {
		out.Triggers.Declared = []string{}
	}
	if out.Triggers.Subscriptions == nil {
		out.Triggers.Subscriptions = []botsetup.SetupSubscription{}
	}
	if out.Triggers.Schedules == nil {
		out.Triggers.Schedules = []botsetup.SetupSchedule{}
	}
	if out.Triggers.Webhooks == nil {
		out.Triggers.Webhooks = []botsetup.SetupWebhook{}
	}
	if out.Secrets.Required == nil {
		out.Secrets.Required = []string{}
	}
	if out.Secrets.Optional == nil {
		out.Secrets.Optional = []string{}
	}
	if out.Secrets.UnboundOptional == nil {
		out.Secrets.UnboundOptional = []string{}
	}
	if out.Funding.Wants == nil {
		out.Funding.Wants = []string{}
	}
	if out.Secrets.Bound == nil {
		out.Secrets.Bound = []botsetup.SetupBoundSecret{}
	}
	if out.Secrets.Unbound == nil {
		out.Secrets.Unbound = []string{}
	}
	if out.Secrets.Dangling == nil {
		out.Secrets.Dangling = []string{}
	}
	if out.Secrets.DanglingBindings == nil {
		out.Secrets.DanglingBindings = []botsetup.SetupDanglingBinding{}
	}
	if out.Secrets.Overrides == nil {
		out.Secrets.Overrides = []botsetup.SetupSecretOverride{}
	}
	if out.Funding.Warnings == nil {
		out.Funding.Warnings = []string{}
	}
	if out.Funding.Unfunded == nil {
		out.Funding.Unfunded = []string{}
	}
}

// ---- source ----

func sourceStep(bot setupBot, canEdit bool) botsetup.SourceStep {
	out := botsetup.SourceStep{
		Editable:           bot.origin == "tenant" && canEdit,
		SchemaError:        bot.entry.SchemaError,
		InvocationWarnings: bot.entry.InvocationWarnings,
	}
	if bot.materializeError != "" {
		out.SchemaError = bot.materializeError
	}
	switch bot.origin {
	case "tenant":
		out.Slug = bot.row.Slug
		out.Version = bot.row.Version
		out.Summary = fmt.Sprintf("Team bot v%d", bot.row.Version)
	case "platform":
		out.Summary = "Platform bot"
	default:
		out.Summary = "Catalog bot"
	}
	out.State = botsetup.StateOK
	if out.SchemaError != "" || len(out.InvocationWarnings) > 0 {
		out.State = botsetup.StateAttention
	}
	return out
}

// ---- repositories ----

// needsRepo reports whether the manifest asks for a repository: a forge
// block, or a forge or command invocation.
func needsRepo(e botregistry.EntryWithSchema) bool {
	if e.Forge != nil {
		return true
	}
	for _, inv := range e.Invocations {
		if inv.Kind == bundle.InvocationKindForge || inv.Kind == bundle.InvocationKindCommand {
			return true
		}
	}
	return false
}

func integrationServesBot(ri forge.RepoIntegration, botID string) bool {
	for _, b := range ri.BotIDs {
		if sameBot(b, botID) {
			return true
		}
	}
	return false
}

func (s *Server) repositoriesStep(ctx context.Context, teamID string, e botregistry.EntryWithSchema, forgeRead func() (setupForgeRead, error)) botsetup.RepositoriesStep {
	out := botsetup.RepositoriesStep{NeedsRepo: needsRepo(e)}
	if !s.forgeWired() {
		out.Status = notWired("Forge integrations are not enabled on this server")
		return out
	}
	read, err := forgeRead()
	if err != nil {
		out.Status = s.setupStepFailed(ctx, botsetup.StepRepositories, teamID, e.Name, err)
		return out
	}
	out.ForgeConnections = len(read.conns)
	out.Repos = reposServing(read.integrations, read.conns, e.Name)
	out.Status = repositoriesStatus(out)
	return out
}

// reposServing projects the integrations that serve botID, joined with their
// connection's status.
func reposServing(integrations []forge.RepoIntegration, conns []connection.ForgeConnection, botID string) []botsetup.SetupRepo {
	byID := make(map[string]*connection.ForgeConnection, len(conns))
	for i := range conns {
		byID[conns[i].ID] = &conns[i]
	}
	var repos []botsetup.SetupRepo
	for _, ri := range integrations {
		if !integrationServesBot(ri, botID) {
			continue
		}
		repo := botsetup.SetupRepo{
			ConnectionID:     ri.ConnectionID,
			RepoFullName:     ri.RepoFullName,
			Provider:         string(ri.Provider),
			IntegrationID:    ri.ID,
			ConnectionStatus: "missing",
			ProvisionPending: ri.ProvisionPending,
		}
		if c, ok := byID[ri.ConnectionID]; ok {
			repo.ConnectionStatus = string(c.Status)
			repo.WebURL = forge.WebURLFor(c.BaseURL(), ri.RepoFullName)
		}
		repos = append(repos, repo)
	}
	sort.Slice(repos, func(i, j int) bool {
		if repos[i].RepoFullName != repos[j].RepoFullName {
			return repos[i].RepoFullName < repos[j].RepoFullName
		}
		return repos[i].IntegrationID < repos[j].IntegrationID
	})
	return repos
}

func repositoriesStatus(out botsetup.RepositoriesStep) botsetup.Status {
	switch {
	case len(out.Repos) == 0 && !out.NeedsRepo:
		return botsetup.Status{State: botsetup.StateNA, Summary: "Needs no repository"}
	case len(out.Repos) == 0:
		return botsetup.Status{State: botsetup.StateMissing, Summary: "Not enabled on any repository"}
	}
	unhealthy := 0
	for _, r := range out.Repos {
		if r.ProvisionPending || r.ConnectionStatus != string(connection.StatusActive) {
			unhealthy++
		}
	}
	summary := plural(len(out.Repos), "repository", "repositories")
	if unhealthy > 0 {
		return botsetup.Status{State: botsetup.StateAttention, Summary: fmt.Sprintf("%s, %d need attention", summary, unhealthy)}
	}
	return botsetup.Status{State: botsetup.StateOK, Summary: summary}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// ---- triggers ----

// declaredKinds lists the invocation kinds the manifest declares, each once,
// in manifest order.
func declaredKinds(e botregistry.EntryWithSchema) []string {
	seen := map[bundle.InvocationKind]bool{}
	var kinds []string
	for _, inv := range e.Invocations {
		if inv.Kind == "" || seen[inv.Kind] {
			continue
		}
		seen[inv.Kind] = true
		kinds = append(kinds, string(inv.Kind))
	}
	return kinds
}

// webhookNamesBot reports whether a webhook configuration names botID
// itself. A wildcard configuration names no bot in particular.
func webhookNamesBot(cfg webhooks.Config, botID string) bool {
	if sameBot(cfg.DefaultBotID, botID) {
		return true
	}
	for _, b := range cfg.BotIDs {
		if b != "*" && sameBot(b, botID) {
			return true
		}
	}
	for _, rule := range cfg.BotRules {
		if sameBot(rule.BotID, botID) {
			return true
		}
	}
	return false
}

// webhookRepo is the one repository a webhook serves, when its allowlist
// names a single literal one.
func webhookRepo(cfg webhooks.Config) string {
	if len(cfg.ProjectAllowlist) != 1 {
		return ""
	}
	entry := strings.TrimSpace(cfg.ProjectAllowlist[0])
	if strings.Contains(entry, "*") {
		return ""
	}
	return entry
}

// triggersStep reads what the team wired for the bot. Its state is decided by
// finishTriggers, once the repositories step has answered.
func (s *Server) triggersStep(ctx context.Context, teamID string, e botregistry.EntryWithSchema, subsRead func() ([]trigger.Subscription, error)) botsetup.TriggersStep {
	out := botsetup.TriggersStep{Declared: declaredKinds(e)}
	if s.cfg.TriggerStore == nil && s.scheduledBots == nil && s.webhookConfigs == nil {
		out.Status = notWired("Trigger stores are not enabled on this server")
		return out
	}
	if s.cfg.TriggerStore != nil {
		subs, err := subsRead()
		if err != nil {
			out.Status = s.setupStepFailed(ctx, botsetup.StepTriggers, teamID, e.Name, err)
			return out
		}
		out.Subscriptions = subscriptionsOf(subs)
	}
	if s.scheduledBots != nil {
		schedules, err := s.scheduledBots.ListByTenant(ctx, teamID)
		if err != nil {
			out.Status = s.setupStepFailed(ctx, botsetup.StepTriggers, teamID, e.Name, fmt.Errorf("list schedules: %w", err))
			return out
		}
		out.Schedules = schedulesOf(schedules, e.Name)
	}
	if s.webhookConfigs != nil {
		configs, err := s.webhookConfigs.ListByTenant(ctx, teamID)
		if err != nil {
			out.Status = s.setupStepFailed(ctx, botsetup.StepTriggers, teamID, e.Name, fmt.Errorf("list webhooks: %w", err))
			return out
		}
		out.Webhooks = webhooksOf(configs, e.Name)
	}
	return out
}

func subscriptionsOf(subs []trigger.Subscription) []botsetup.SetupSubscription {
	out := make([]botsetup.SetupSubscription, 0, len(subs))
	for _, sub := range subs {
		out = append(out, botsetup.SetupSubscription{ID: sub.ID, Kind: string(sub.Invocation), Enabled: sub.Enabled})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func schedulesOf(list []cloudsched.ScheduledBot, botID string) []botsetup.SetupSchedule {
	var out []botsetup.SetupSchedule
	for _, sb := range list {
		if !sameBot(sb.BotID, botID) {
			continue
		}
		sched := botsetup.SetupSchedule{
			ID:              sb.ID,
			Cron:            sb.Cron,
			IntervalSeconds: sb.IntervalSeconds,
			Timezone:        "UTC",
			Enabled:         !sb.Disabled,
			IntegrationID:   sb.RepoIntegrationID,
			LastError:       sb.LastError,
		}
		if !sb.Disabled && !sb.NextFireAt.IsZero() {
			next := sb.NextFireAt
			sched.NextRunAt = &next
		}
		out = append(out, sched)
	}
	return out
}

func webhooksOf(configs []webhooks.Config, botID string) []botsetup.SetupWebhook {
	var out []botsetup.SetupWebhook
	for _, cfg := range configs {
		if !webhookNamesBot(cfg, botID) {
			continue
		}
		out = append(out, botsetup.SetupWebhook{
			ID:             cfg.ID,
			Enabled:        cfg.Enabled,
			Name:           cfg.Name,
			RepoFullName:   webhookRepo(cfg),
			LastDeliveryAt: cfg.LastUsedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// finishTriggers decides the triggers step once the repositories step has
// answered: a repository integration also wires the forge and command kinds,
// and it labels the schedules it provisioned with its repository.
func finishTriggers(t *botsetup.TriggersStep, repos botsetup.RepositoriesStep) {
	byIntegration := make(map[string]string, len(repos.Repos))
	for _, r := range repos.Repos {
		byIntegration[r.IntegrationID] = r.RepoFullName
	}
	for i := range t.Schedules {
		if t.Schedules[i].IntegrationID != "" {
			t.Schedules[i].RepoFullName = byIntegration[t.Schedules[i].IntegrationID]
		}
	}
	if t.State != "" {
		return
	}
	t.Status = triggersStatus(*t, len(repos.Repos), repos.State == botsetup.StateUnknown)
}

// triggersStatus decides the triggers step. Only an enabled subscription,
// schedule or webhook, or a repository integration (which has no disabled
// state), wires a trigger; a disabled one is named, and keeps the step from
// ok.
func triggersStatus(t botsetup.TriggersStep, repoCount int, reposUnknown bool) botsetup.Status {
	wired, failing := repoCount, 0
	disabledSubs, disabledSchedules, disabledHooks := 0, 0, 0
	for _, sub := range t.Subscriptions {
		if sub.Enabled {
			wired++
		} else {
			disabledSubs++
		}
	}
	for _, sc := range t.Schedules {
		if !sc.Enabled {
			disabledSchedules++
			continue
		}
		wired++
		if sc.LastError != "" {
			failing++
		}
	}
	for _, wh := range t.Webhooks {
		if wh.Enabled {
			wired++
		} else {
			disabledHooks++
		}
	}
	var issues []string
	if failing > 0 {
		issues = append(issues, plural(failing, "schedule failing", "schedules failing"))
	}
	if disabledSubs > 0 {
		issues = append(issues, plural(disabledSubs, "subscription disabled", "subscriptions disabled"))
	}
	if disabledSchedules > 0 {
		issues = append(issues, plural(disabledSchedules, "schedule disabled", "schedules disabled"))
	}
	if disabledHooks > 0 {
		issues = append(issues, plural(disabledHooks, "webhook disabled", "webhooks disabled"))
	}
	declared := plural(len(t.Declared), "trigger kind", "trigger kinds")
	switch {
	case len(t.Declared) == 0 && wired == 0 && len(issues) == 0 && !reposUnknown:
		return botsetup.Status{State: botsetup.StateNA, Summary: "Declares no trigger"}
	case wired == 0 && reposUnknown:
		return botsetup.Status{State: botsetup.StateUnknown, Summary: "Could not be read", Error: "the repository integrations could not be read, and they wire the forge and command triggers"}
	case wired == 0 && len(t.Declared) > 0 && len(issues) > 0:
		return botsetup.Status{State: botsetup.StateMissing, Summary: fmt.Sprintf("%s declared, none enabled: %s", declared, strings.Join(issues, ", "))}
	case wired == 0 && len(t.Declared) > 0:
		return botsetup.Status{State: botsetup.StateMissing, Summary: fmt.Sprintf("%s declared, none wired", declared)}
	case len(issues) > 0:
		return botsetup.Status{State: botsetup.StateAttention, Summary: strings.Join(issues, ", ")}
	}
	return botsetup.Status{State: botsetup.StateOK, Summary: fmt.Sprintf("%d declared · %s", len(t.Declared), plural(wired, "wired", "wired"))}
}

// ---- secrets ----

// compileSetupBot compiles a resolved bot for analysis, on the tier the
// launch resolution chose: a stored bundle from its materialized directory, a
// catalog bot from its path (so its bundle's prompts resolve).
func compileSetupBot(lb *launchBot) (*ir.Workflow, error) {
	if lb.BundleDir != "" {
		b, err := bundle.OpenDirEntry(lb.BundleDir, lb.BundleEntry)
		if err != nil {
			return nil, fmt.Errorf("open stored bot bundle: %w", err)
		}
		main := bundle.MainBotFile
		if lb.BundleEntry != "" {
			main = lb.BundleEntry
		}
		wf, _, err := runview.CompileBundleWorkflow(filepath.Join(lb.BundleDir, main), b, "", runview.AnalysisTrust)
		return wf, err
	}
	if lb.Origin != "catalog" && lb.Source != "" {
		wf, _, err := runview.CompileWorkflowFromSource(lb.Path, lb.Source, "", runview.AnalysisTrust)
		return wf, err
	}
	wf, _, _, err := runview.CompileSubbotWorkflow(lb.Path, nil, "", runview.AnalysisTrust)
	return wf, err
}

// compileSetupWorkflow compiles the bot under the aggregate DSL read
// admission, for the steps that read its workflow.
func (s *Server) compileSetupWorkflow(ctx context.Context, teamID, botID string) (*ir.Workflow, error) {
	lb, err := s.resolveBotTieredRaw(ctx, teamID, botID, "")
	if err != nil {
		return nil, fmt.Errorf("resolve bot: %w", err)
	}
	if lb == nil {
		return nil, fmt.Errorf("bot %q no longer resolves in this team", botID)
	}
	defer lb.Cleanup()
	if g := s.readAdmission; g != nil {
		release, refused := g.admit(ctx, int64(len(lb.Source)), func(format string, args ...any) {
			s.logger.Info(format, args...)
		})
		if refused {
			return nil, fmt.Errorf("the server's concurrent DSL readings are at their aggregate memory bound — retry in a few seconds (operators: %s)", EnvReadAdmissionMaxBytes)
		}
		defer release()
	}
	wf, err := compileSetupBot(lb)
	if err != nil {
		return nil, fmt.Errorf("compile: %w", err)
	}
	return wf, nil
}

func (s *Server) secretsStep(ctx context.Context, id auth.Identity, teamID, botID string, compiled func() (*ir.Workflow, error), forgeRead func() (setupForgeRead, error), subsRead func() ([]trigger.Subscription, error)) botsetup.SecretsStep {
	var out botsetup.SecretsStep
	wf, err := compiled()
	if err != nil {
		out.Status = s.setupStepFailed(ctx, botsetup.StepSecrets, teamID, botID, err)
		return out
	}
	out.Required = wf.RequiredSecretNames()
	out.Optional = wf.OptionalSecretNames()
	if s.genericSecrets == nil {
		out.Status = notWired("Secrets are not enabled on this server")
		return out
	}
	visible, err := s.genericSecrets.ListByTeam(ctx, teamID, id.UserID)
	if err != nil {
		out.Status = s.setupStepFailed(ctx, botsetup.StepSecrets, teamID, botID, fmt.Errorf("list team secrets: %w", err))
		return out
	}
	var bindings []secrets.BotSecretBinding
	if s.botBindings != nil {
		bindings, err = s.botBindings.ListByTenantBot(ctx, teamID, botID)
		if err != nil {
			out.Status = s.setupStepFailed(ctx, botsetup.StepSecrets, teamID, botID, fmt.Errorf("list bot bindings: %w", err))
			return out
		}
	}
	var hooks []webhooks.Config
	if s.webhookConfigs != nil {
		configs, err := s.webhookConfigs.ListByTenant(ctx, teamID)
		if err != nil {
			out.Status = s.setupStepFailed(ctx, botsetup.StepSecrets, teamID, botID, fmt.Errorf("list webhooks: %w", err))
			return out
		}
		for _, cfg := range configs {
			if webhookNamesBot(cfg, botID) {
				hooks = append(hooks, cfg)
			}
		}
	}
	var subs []trigger.Subscription
	if s.cfg.TriggerStore != nil {
		subs, err = subsRead()
		if err != nil {
			out.Status = s.setupStepFailed(ctx, botsetup.StepSecrets, teamID, botID, err)
			return out
		}
	}
	// Only the forge token is pinned by a launch on a repository: the forge
	// stores are read for it alone.
	var pins []repoLaunchPin
	if s.forgeWired() && (slices.Contains(out.Required, repoLaunchSecretName) || slices.Contains(out.Optional, repoLaunchSecretName)) {
		read, err := forgeRead()
		if err != nil {
			out.Status = s.setupStepFailed(ctx, botsetup.StepSecrets, teamID, botID, err)
			return out
		}
		pins = repoLaunchPins(read, botID)
	}
	narrow := matchSecrets(&out, visible, bindings, launchOverridesOf(hooks, subs), pins, teamID, id.UserID)
	out.Status = secretsStatus(out, narrow)
	return out
}

// bindableTeamSecret is the launch resolver's rule for what a binding or a
// webhook override may point at (secrets.bindableGenericSecretForBotBinding):
// a team secret of this team, never a personal one. Anything else is dropped
// by the launch like a deleted secret.
func bindableTeamSecret(sec secrets.GenericSecret, teamID string) bool {
	return sec.ScopeTeamID == teamID && sec.ScopeUserID == ""
}

// launchOverrides is the secret overrides one enabled launch source hands its
// launches, resolved before any binding or team secret
// (secrets.ResolveGenericWithBindingsReport, tier 0): a webhook's deliveries
// (webhooks_common.go) or a trigger subscription's launches
// (trigger.Evaluator, the connector submitter).
type launchOverrides struct {
	webhookID, webhookName string
	subscriptionID         string
	overrides              map[string]string
}

// launchOverridesOf is the overrides of the ENABLED webhooks and
// subscriptions, webhooks first, each sorted by id: a disabled source
// launches nothing, so its overrides bind no name for any run.
func launchOverridesOf(hooks []webhooks.Config, subs []trigger.Subscription) []launchOverrides {
	var out []launchOverrides
	for _, cfg := range hooks {
		if cfg.Enabled && len(cfg.SecretOverrides) > 0 {
			out = append(out, launchOverrides{webhookID: cfg.ID, webhookName: cfg.Name, overrides: cfg.SecretOverrides})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].webhookID < out[j].webhookID })
	hooksEnd := len(out)
	for _, sub := range subs {
		if sub.Enabled && len(sub.SecretOverrides) > 0 {
			out = append(out, launchOverrides{subscriptionID: sub.ID, overrides: sub.SecretOverrides})
		}
	}
	tail := out[hooksEnd:]
	sort.Slice(tail, func(i, j int) bool { return tail[i].subscriptionID < tail[j].subscriptionID })
	return out
}

// repoLaunchPin is the secret a launch on one repository the bot is enabled
// on pins as repoLaunchSecretName (runs_launch.go, scheduledForgeOverrides).
type repoLaunchPin struct {
	integrationID, repoFullName string
	secretID                    string
}

// repoLaunchPins is, for each repository integration serving botID, the
// forge token forge.Orchestrator.ManagedSecretFor pins for a launch on it
// (forge.RepoLaunchSecretID), sorted by repository then integration id. An
// integration whose launch is refused pins nothing.
func repoLaunchPins(read setupForgeRead, botID string) []repoLaunchPin {
	conns := make(map[string]connection.ForgeConnection, len(read.conns))
	for _, c := range read.conns {
		conns[c.ID] = c
	}
	var pins []repoLaunchPin
	for _, ri := range read.integrations {
		conn, ok := conns[ri.ConnectionID]
		if !ok || !integrationServesBot(ri, botID) {
			continue
		}
		if secID, ok := forge.RepoLaunchSecretID(conn, ri); ok {
			pins = append(pins, repoLaunchPin{integrationID: ri.ID, repoFullName: ri.RepoFullName, secretID: secID})
		}
	}
	sort.Slice(pins, func(i, j int) bool {
		if pins[i].repoFullName != pins[j].repoFullName {
			return pins[i].repoFullName < pins[j].repoFullName
		}
		return pins[i].integrationID < pins[j].integrationID
	})
	return pins
}

// narrowlyBound counts the declared names bound for some launches only.
type narrowlyBound struct {
	// personal names resolve only from the caller's personal secrets: bound
	// for the caller's launches alone.
	personal int
	// webhook names resolve only from an enabled webhook's secret override:
	// bound for that webhook's deliveries alone. webhookNames lists those
	// webhooks, sorted and distinct.
	webhook      int
	webhookNames []string
	// subscription names resolve only from an enabled subscription's secret
	// override: bound for that subscription's launches alone.
	// subscriptionIDs lists those subscriptions, sorted and distinct.
	subscription    int
	subscriptionIDs []string
}

// matchSecrets resolves each declared name the way the launch resolves it,
// by name and without reading a value. A launch source's secret override
// comes first for that source's launches (secrets.ResolveGenericWithBindingsReport,
// tier 0): an enabled webhook's or subscription's overrides, and the forge
// token a launch on a repository the bot is enabled on pins (pins). Every
// launch then reads the caller's personal secret, a binding of the bot to a
// team secret of this team, and a team secret of that name. A name is bound
// for every launch when a binding or a team secret resolves it, and for the
// bot's repository launches when a pin does; a name only the caller's
// personal secret resolves is bound for the caller's launches alone, and a
// name only a webhook's or a subscription's override resolves for that
// source's launches alone: both are counted in the returned narrowlyBound. A
// binding whose secret is gone, or is not a team secret of this team, is
// dangling: the launch drops it.
func matchSecrets(out *botsetup.SecretsStep, visible []secrets.GenericSecret, bindings []secrets.BotSecretBinding, sources []launchOverrides, pins []repoLaunchPin, teamID, userID string) (narrow narrowlyBound) {
	byID := make(map[string]secrets.GenericSecret, len(visible))
	teamByName := map[string]secrets.GenericSecret{}
	personalByName := map[string]bool{}
	for _, sec := range visible {
		byID[sec.ID] = sec
		switch {
		case sec.ScopeUserID == "":
			if _, ok := teamByName[sec.Name]; !ok {
				teamByName[sec.Name] = sec
			}
		case userID != "" && sec.ScopeUserID == userID:
			personalByName[sec.Name] = true
		}
	}
	bindingByName := map[string]secrets.BotSecretBinding{}
	for _, b := range bindings {
		if b.EffectiveKind() != secrets.BindingKindSecret {
			continue
		}
		if sec, ok := byID[b.SecretID]; !ok || !bindableTeamSecret(sec, teamID) {
			out.Dangling = append(out.Dangling, b.SecretNameForWorkflow)
			out.DanglingBindings = append(out.DanglingBindings, botsetup.SetupDanglingBinding{Name: b.SecretNameForWorkflow, BindingID: b.ID})
			continue
		}
		if _, ok := bindingByName[b.SecretNameForWorkflow]; !ok {
			bindingByName[b.SecretNameForWorkflow] = b
		}
	}
	sort.Strings(out.Dangling)
	sort.Slice(out.DanglingBindings, func(i, j int) bool {
		a, b := out.DanglingBindings[i], out.DanglingBindings[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.BindingID < b.BindingID
	})
	declared := map[string]bool{}
	for _, name := range append(append([]string(nil), out.Required...), out.Optional...) {
		declared[name] = true
	}
	// Metadata only: keep the complete candidate set beside Bound (coverage),
	// without decrypting credentials or simulating a particular launch.
	out.Sources = []botsetup.SetupSecretSource{}
	names := make([]string, 0, len(declared))
	for name := range declared {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if b, ok := bindingByName[name]; ok {
			out.Sources = append(out.Sources, botsetup.SetupSecretSource{Name: name, SecretName: byID[b.SecretID].Name, Origin: "binding", BindingID: b.ID})
		}
		if sec, ok := teamByName[name]; ok {
			out.Sources = append(out.Sources, botsetup.SetupSecretSource{Name: name, SecretName: sec.Name, Origin: "team"})
		}
		if personalByName[name] {
			out.Sources = append(out.Sources, botsetup.SetupSecretSource{Name: name, SecretName: name, Origin: "personal"})
		}
	}
	// overrideByName keeps, per name, the first source (sources' order)
	// whose override resolves it to a bindable secret.
	overrideByName := map[string]botsetup.SetupSecretOverride{}
	for _, src := range sources {
		names := make([]string, 0, len(src.overrides))
		for name := range src.overrides {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if !declared[name] {
				continue
			}
			sec, ok := byID[strings.TrimSpace(src.overrides[name])]
			available := ok && bindableTeamSecret(sec, teamID)
			origin := "webhook"
			if src.subscriptionID != "" {
				origin = "subscription"
			}
			candidate := botsetup.SetupSecretSource{Name: name, Origin: origin, WebhookID: src.webhookID, WebhookName: src.webhookName, SubscriptionID: src.subscriptionID, Unavailable: !available}
			if available {
				candidate.SecretName = sec.Name
			}
			out.Sources = append(out.Sources, candidate)
			if !available {
				continue
			}
			o := botsetup.SetupSecretOverride{Name: name, SecretName: sec.Name, WebhookID: src.webhookID, WebhookName: src.webhookName, SubscriptionID: src.subscriptionID}
			out.Overrides = append(out.Overrides, o)
			if _, seen := overrideByName[name]; !seen {
				overrideByName[name] = o
			}
		}
	}
	// pinned is the first repository pin that resolves repoLaunchSecretName
	// to a bindable secret, as an override does.
	var pinned *botsetup.SetupBoundSecret
	for _, p := range pins {
		sec, ok := byID[p.secretID]
		available := ok && bindableTeamSecret(sec, teamID)
		if declared[repoLaunchSecretName] {
			candidate := botsetup.SetupSecretSource{Name: repoLaunchSecretName, Origin: "repository", RepoIntegrationID: p.integrationID, RepoFullName: p.repoFullName, Unavailable: !available}
			if available {
				candidate.SecretName = sec.Name
			}
			out.Sources = append(out.Sources, candidate)
		}
		if available && pinned == nil {
			pinned = &botsetup.SetupBoundSecret{Name: repoLaunchSecretName, SecretName: sec.Name, RepoIntegrationID: p.integrationID, RepoFullName: p.repoFullName}
		}
	}
	// resolve binds name when something resolves it, and counts it in
	// narrow when only the caller's personal secret or only one source's
	// override does.
	webhookNames := map[string]bool{}
	subscriptionIDs := map[string]bool{}
	resolve := func(name string) (bound bool) {
		if b, ok := bindingByName[name]; ok {
			out.Bound = append(out.Bound, botsetup.SetupBoundSecret{Name: name, SecretName: byID[b.SecretID].Name, BindingID: b.ID})
			return true
		}
		if sec, ok := teamByName[name]; ok {
			out.Bound = append(out.Bound, botsetup.SetupBoundSecret{Name: name, SecretName: sec.Name})
			return true
		}
		if pinned != nil && name == pinned.Name {
			out.Bound = append(out.Bound, *pinned)
			return true
		}
		if personalByName[name] {
			out.Bound = append(out.Bound, botsetup.SetupBoundSecret{Name: name, SecretName: name})
			narrow.personal++
			return true
		}
		if o, ok := overrideByName[name]; ok {
			out.Bound = append(out.Bound, botsetup.SetupBoundSecret{Name: name, SecretName: o.SecretName, WebhookID: o.WebhookID, WebhookName: o.WebhookName, SubscriptionID: o.SubscriptionID})
			if o.SubscriptionID != "" {
				narrow.subscription++
				subscriptionIDs[o.SubscriptionID] = true
			} else {
				narrow.webhook++
				webhookNames[cmp.Or(o.WebhookName, o.WebhookID)] = true
			}
			return true
		}
		return false
	}
	for _, name := range out.Required {
		if !resolve(name) {
			out.Unbound = append(out.Unbound, name)
		}
	}
	for _, name := range out.Optional {
		if !resolve(name) {
			out.UnboundOptional = append(out.UnboundOptional, name)
		}
	}
	for name := range webhookNames {
		narrow.webhookNames = append(narrow.webhookNames, name)
	}
	sort.Strings(narrow.webhookNames)
	for id := range subscriptionIDs {
		narrow.subscriptionIDs = append(narrow.subscriptionIDs, id)
	}
	sort.Strings(narrow.subscriptionIDs)
	return narrow
}

func secretsStatus(out botsetup.SecretsStep, narrow narrowlyBound) botsetup.Status {
	declared := len(out.Required) + len(out.Optional)
	switch {
	case declared == 0:
		return botsetup.Status{State: botsetup.StateNA, Summary: "Declares no secret"}
	case len(out.Unbound) > 0:
		return botsetup.Status{State: botsetup.StateMissing, Summary: fmt.Sprintf("%d of %d required secrets unbound", len(out.Unbound), len(out.Required))}
	case len(out.Dangling) > 0:
		return botsetup.Status{State: botsetup.StateAttention, Summary: plural(len(out.Dangling), "binding names no team secret of this team — the launch drops it", "bindings name no team secret of this team — the launch drops them")}
	case narrow.personal > 0:
		return botsetup.Status{State: botsetup.StateAttention, Summary: plural(narrow.personal, "secret resolves only from your personal secrets", "secrets resolve only from your personal secrets")}
	case narrow.webhook > 0:
		return botsetup.Status{State: botsetup.StateAttention, Summary: plural(narrow.webhook, "secret is bound only for deliveries of webhook ", "secrets are bound only for deliveries of webhook ") + strings.Join(narrow.webhookNames, ", ")}
	case narrow.subscription > 0:
		return botsetup.Status{State: botsetup.StateAttention, Summary: plural(narrow.subscription, "secret is bound only for launches of subscription ", "secrets are bound only for launches of subscription ") + strings.Join(narrow.subscriptionIDs, ", ")}
	case len(out.UnboundOptional) > 0:
		return botsetup.Status{State: botsetup.StateAttention, Summary: plural(len(out.UnboundOptional), "optional secret unbound — the steps reading it skip", "optional secrets unbound — the steps reading them skip")}
	}
	return botsetup.Status{State: botsetup.StateOK, Summary: fmt.Sprintf("%d of %d bound", len(out.Bound), declared)}
}

// ---- funding ----

func (s *Server) fundingStep(ctx context.Context, id auth.Identity, teamID, botID string, compiled func() (*ir.Workflow, error)) botsetup.FundingStep {
	out := botsetup.FundingStep{}
	if s.runs == nil {
		out.Status = notWired("Runs are not enabled on this server")
		return out
	}
	wf, err := compiled()
	if err != nil {
		out.Status = s.setupStepFailed(ctx, botsetup.StepFunding, teamID, botID, err)
		return out
	}
	if !wf.UsesLLM() {
		out.Status = botsetup.Status{State: botsetup.StateNA, Summary: "Calls no model"}
		return out
	}
	preview, status, err := s.previewCredentials(ctx, id, teamID, runview.CredentialPreviewRequest{
		Source: runview.CredentialPreviewSource{Kind: "personal"},
		BotID:  botID,
	})
	if err != nil {
		if status == http.StatusServiceUnavailable && errors.Is(err, runview.ErrCredentialPreviewUnavailable) {
			out.Status = notWired("Credential preview is not available on this server")
			return out
		}
		out.Status = s.setupStepFailed(ctx, botsetup.StepFunding, teamID, botID, fmt.Errorf("credential preview: %w", err))
		return out
	}
	capStatus, err := s.runs.DailyCap().Status(ctx)
	if err != nil {
		out.Status = s.setupStepFailed(ctx, botsetup.StepFunding, teamID, botID, fmt.Errorf("daily spend cap: %w", err))
		return out
	}
	out.DailyCapReached = capStatus.Enabled && capStatus.Exceeded && !capStatus.OverrideActive
	projectFunding(&out, preview)
	return out
}

// projectFunding folds a personal credential preview of a bot that calls a
// model into the funding step. A preview's wires are built from its selected
// candidates only, so no wire means no credential was found — never "no
// model": whether the bot calls one is the workflow's answer (UsesLLM), asked
// before the preview. The step is ok only when every provider the launch
// attributes to the run has a selected candidate (the preview's Unfunded is
// empty), and only the selected candidates serving those providers speak for
// it.
func projectFunding(out *botsetup.FundingStep, preview runview.CredentialPreview) {
	for _, w := range preview.Warnings {
		if w != personalPreviewWarning {
			out.Warnings = append(out.Warnings, w)
		}
	}
	out.Wants = append([]string{}, preview.Pool.Wants...)
	out.Unfunded = append([]string{}, preview.Unfunded...)
	used := fundingCandidates(preview)
	if len(used) > 0 {
		out.Provider = used[0].Provider
		out.CredentialLabel = used[0].Label
		out.CredentialTier = used[0].Tier
	}
	const lane = " — what your launch would spend"
	switch {
	case preview.Refusal != nil:
		out.Reason = preview.Refusal.Reason
		summary := "A launch would be refused: no credential funds it"
		if preview.Refusal.Conditional {
			summary = "A launch would be refused unless an unreadable tier funds it"
		}
		out.Status = botsetup.Status{State: botsetup.StateMissing, Summary: summary}
		return
	case len(used) == 0:
		out.Reason = "no team, org or personal credential is found; a run relies on the runner's environment, if it holds one"
		out.Status = botsetup.Status{State: botsetup.StateAttention, Summary: "No credential found" + lane}
		return
	case len(preview.Unfunded) > 0:
		names := strings.Join(preview.Unfunded, ", ")
		out.Reason = "no team, org or personal credential funds " + names + "; the routes naming it rely on the runner's environment, if it holds one"
		out.Status = botsetup.Status{State: botsetup.StateAttention, Summary: "No credential for " + names + lane}
		return
	}
	// The state answers whether a launch is funded. The preview's warnings
	// are carried for reading but do not degrade it: several are standing
	// disclaimers of what a preview cannot see, present on every answer.
	// Attention is kept for what blocks a launch now — the daily cap, or a
	// selected credential exhausted until its window reopens.
	summary := fmt.Sprintf("%s %q%s", used[0].Provider, used[0].Label, lane)
	if out.DailyCapReached {
		out.Status = botsetup.Status{State: botsetup.StateAttention, Summary: summary + " · daily spend cap reached"}
		return
	}
	for _, c := range used {
		if c.ReopensAt != nil {
			out.Status = botsetup.Status{State: botsetup.StateAttention, Summary: fmt.Sprintf("%s %q exhausted until %s", c.Provider, c.Label, c.ReopensAt.UTC().Format(time.RFC3339)) + lane}
			return
		}
	}
	out.Status = botsetup.Status{State: botsetup.StateOK, Summary: summary}
}

// fundingCandidates lists the preview's selected candidates that fund a
// provider the launch attributes to the run, in the preview's order. The
// provider a candidate funds is the one the preview stamps
// (FundsProvider, the launch's own reading: a forfait funds the provider its
// kind serves), never its credential kind. When the launch attributes no
// provider, every selected candidate that funds one is listed: no route says
// which one it spends.
func fundingCandidates(preview runview.CredentialPreview) []runview.CredentialPreviewCandidate {
	attributed := make(map[string]bool, len(preview.Providers))
	for _, p := range preview.Providers {
		attributed[strings.ToLower(p)] = true
	}
	var out []runview.CredentialPreviewCandidate
	for _, c := range preview.Candidates {
		if c.Selected && c.FundsProvider != "" && (len(attributed) == 0 || attributed[c.FundsProvider]) {
			out = append(out, c)
		}
	}
	return out
}

// ---- first run ----

// setupRunOf is the predicate a run of bot in teamID answers, and nothing
// else: a cloud run stamps the bot id the launch resolved and the stored tier
// that served it, so a team bot's run is one its team's row served and a
// platform or catalog bot's is one no team row served. A run without the
// stamp carries the identity the executor derives (runview.ResolveBotID).
func setupRunOf(teamID string, bot setupBot) func(*store.Run) bool {
	botID := bot.entry.Name
	teamRow := bot.origin == "tenant"
	return func(r *store.Run) bool {
		if r.BotID != "" {
			return sameBot(r.BotID, botID) && servedByTeamRow(r, teamID) == teamRow
		}
		return sameBot(runview.ResolveBotID("", r.BundleName, r.FilePath), botID)
	}
}

// servedByTeamRow reports whether teamID's own bot store row served run r:
// its BotSourceTenant, or for a run that recorded only the tier, the team
// tier in the run's own team.
func servedByTeamRow(r *store.Run, teamID string) bool {
	if r.BotSourceTenant != "" {
		return r.BotSourceTenant == teamID
	}
	return r.BotSourceTier == store.BotSourceTierTeam && r.TenantID == teamID
}

func (s *Server) firstRunStep(ctx context.Context, teamID string, bot setupBot) botsetup.FirstRunStep {
	botID := bot.entry.Name
	out := botsetup.FirstRunStep{WindowDays: botSetupRunWindowDays}
	if s.runs == nil {
		out.Status = notWired("Runs are not enabled on this server")
		return out
	}
	runs, err := s.runs.ListRunRecordsCtx(store.WithTenant(ctx, teamID), runview.ListFilter{
		Match: setupRunOf(teamID, bot),
		Since: time.Now().UTC().AddDate(0, 0, -botSetupRunWindowDays),
		Limit: 1,
	})
	if err != nil {
		out.Status = s.setupStepFailed(ctx, botsetup.StepFirstRun, teamID, botID, fmt.Errorf("list runs: %w", err))
		return out
	}
	if len(runs) == 0 {
		out.Status = botsetup.Status{State: botsetup.StateMissing, Summary: fmt.Sprintf("Not run in the last %d days", botSetupRunWindowDays)}
		return out
	}
	out.LastRun = lastRunOf(runs[0])
	out.Status = firstRunStatus(runs[0].Status)
	return out
}

func lastRunOf(r *store.Run) *botsetup.SetupRun {
	return &botsetup.SetupRun{ID: r.ID, Status: string(r.Status), StartedAt: r.CreatedAt, FinishedAt: r.FinishedAt}
}

func firstRunStatus(status store.RunStatus) botsetup.Status {
	switch status {
	case store.RunStatusFailed, store.RunStatusFailedResumable, store.RunStatusCancelled:
		return botsetup.Status{State: botsetup.StateAttention, Summary: "Last run " + string(status)}
	}
	return botsetup.Status{State: botsetup.StateOK, Summary: "Last run " + string(status)}
}

// ---- summary ----

func (s *Server) handleBotSetupSummary(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "not a member of this team")
		return
	}
	ctx := teamPathTenantCtx(r)
	entries, err := s.setupSummaryEntries(ctx, teamID)
	if err != nil {
		s.logWarn("bot setup summary %s: the bot list did not answer: %v", teamID, err)
		errtrack.CaptureError(err, map[string]any{"surface": "server.botSetupSummary", "team_id": teamID})
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "bot list is unavailable: %v", err)
		return
	}
	s.writeJSONFor(w, r, s.botSetupSummary(ctx, teamID, entries))
}

// summaryBot is one bot the summary may describe.
type summaryBot struct {
	setupBot
	tenant bool
}

// setupSummaryEntries lists the bots a team can launch: its own bots over the
// platform and baked catalog.
func (s *Server) setupSummaryEntries(ctx context.Context, teamID string) (map[string]summaryBot, error) {
	out := map[string]summaryBot{}
	catalog, err := s.effectiveEntriesWithSchema()
	if err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	for _, e := range catalog {
		out[e.Name] = summaryBot{setupBot: setupBot{entry: e, origin: s.entryOrigin(e.Name)}}
	}
	if s.botSources != nil {
		rows, err := s.botSources.ListByTenant(ctx, teamID)
		if err != nil {
			return nil, fmt.Errorf("team bot store: %w", err)
		}
		for _, row := range rows {
			bot := s.setupBotOfRow(row)
			out[bot.entry.Name] = summaryBot{setupBot: bot, tenant: true}
		}
	}
	return out, nil
}

// summaryReads is every store read the summary folds, one pass per store.
type summaryReads struct {
	integrations []forge.RepoIntegration
	conns        []connection.ForgeConnection
	subs         []trigger.Subscription
	schedules    []cloudsched.ScheduledBot
	webhooks     []webhooks.Config
	bindings     []secrets.BotSecretBinding
	runs         []*store.Run
	// failed names, per step, the read that failed.
	failed map[string]error
}

type summaryRead struct {
	step string
	err  error
	set  func(*summaryReads)
}

// readSummaryStores reads each store once, in parallel, each under the step
// timeout. A failed read is kept against the step it feeds.
func (s *Server) readSummaryStores(ctx context.Context, teamID string) summaryReads {
	var waits []func() summaryRead
	read := func(step string, fill func(context.Context) summaryRead) {
		waits = append(waits, awaitSetupStep(ctx, step, fill, func(err error) summaryRead {
			return summaryRead{step: step, err: err}
		}))
	}
	if s.forgeIntegrations != nil && s.forgeConnections != nil {
		read(botsetup.StepRepositories, func(ctx context.Context) summaryRead {
			list, err := s.forgeIntegrations.ListByTenant(ctx, teamID)
			if err != nil {
				return summaryRead{step: botsetup.StepRepositories, err: fmt.Errorf("list repo integrations: %w", err)}
			}
			conns, err := s.forgeConnections.ListByTenant(ctx, teamID)
			if err != nil {
				return summaryRead{step: botsetup.StepRepositories, err: fmt.Errorf("list forge connections: %w", err)}
			}
			return summaryRead{step: botsetup.StepRepositories, set: func(r *summaryReads) { r.integrations, r.conns = list, conns }}
		})
	}
	if s.cfg.TriggerStore != nil {
		read(botsetup.StepTriggers, func(ctx context.Context) summaryRead {
			list, err := s.cfg.TriggerStore.ListByTenant(ctx, teamID)
			if err != nil {
				return summaryRead{step: botsetup.StepTriggers, err: fmt.Errorf("list subscriptions: %w", err)}
			}
			return summaryRead{step: botsetup.StepTriggers, set: func(r *summaryReads) { r.subs = list }}
		})
	}
	if s.scheduledBots != nil {
		read(botsetup.StepTriggers, func(ctx context.Context) summaryRead {
			list, err := s.scheduledBots.ListByTenant(ctx, teamID)
			if err != nil {
				return summaryRead{step: botsetup.StepTriggers, err: fmt.Errorf("list schedules: %w", err)}
			}
			return summaryRead{step: botsetup.StepTriggers, set: func(r *summaryReads) { r.schedules = list }}
		})
	}
	if s.webhookConfigs != nil {
		read(botsetup.StepTriggers, func(ctx context.Context) summaryRead {
			list, err := s.webhookConfigs.ListByTenant(ctx, teamID)
			if err != nil {
				return summaryRead{step: botsetup.StepTriggers, err: fmt.Errorf("list webhooks: %w", err)}
			}
			return summaryRead{step: botsetup.StepTriggers, set: func(r *summaryReads) { r.webhooks = list }}
		})
	}
	if s.botBindings != nil {
		read("configured", func(ctx context.Context) summaryRead {
			list, err := s.botBindings.ListByTenant(ctx, teamID)
			if err != nil {
				return summaryRead{step: "configured", err: fmt.Errorf("list bot bindings: %w", err)}
			}
			return summaryRead{step: "configured", set: func(r *summaryReads) { r.bindings = list }}
		})
	}
	if s.runs != nil {
		read(botsetup.StepFirstRun, func(ctx context.Context) summaryRead {
			list, err := s.runs.ListRunRecordsCtx(store.WithTenant(ctx, teamID), runview.ListFilter{
				Since: time.Now().UTC().AddDate(0, 0, -botSetupRunWindowDays),
				Limit: botSetupSummaryRunLimit,
			})
			if err != nil {
				return summaryRead{step: botsetup.StepFirstRun, err: fmt.Errorf("list runs: %w", err)}
			}
			return summaryRead{step: botsetup.StepFirstRun, set: func(r *summaryReads) { r.runs = list }}
		})
	}
	out := summaryReads{failed: map[string]error{}}
	for _, wait := range waits {
		res := wait()
		if res.err != nil {
			if prev, ok := out.failed[res.step]; ok {
				out.failed[res.step] = errors.Join(prev, res.err)
			} else {
				out.failed[res.step] = res.err
			}
			continue
		}
		res.set(&out)
	}
	return out
}

func (s *Server) botSetupSummary(ctx context.Context, teamID string, entries map[string]summaryBot) botsetup.BotSetupSummary {
	reads := s.readSummaryStores(ctx, teamID)
	for step, err := range reads.failed {
		s.setupStepFailed(ctx, step, teamID, "*", err)
	}
	out := botsetup.BotSetupSummary{TeamID: teamID, ObservedAt: time.Now().UTC(), Bots: map[string]botsetup.BotSetupSummaryEntry{}}
	for name, bot := range entries {
		entry, include := s.summaryEntryFor(teamID, bot, reads)
		if include {
			out.Bots[name] = entry
		}
	}
	return out
}

// summaryEntryFor folds one bot's chip. A catalog bot the team wired nothing
// for is left out: it has no chip. A team bot always has one.
func (s *Server) summaryEntryFor(teamID string, bot summaryBot, reads summaryReads) (botsetup.BotSetupSummaryEntry, bool) {
	name := bot.entry.Name
	partial := append([]string(nil), botSetupSummaryPartial...)

	repos := botsetup.RepositoriesStep{NeedsRepo: needsRepo(bot.entry)}
	if err, failed := reads.failed[botsetup.StepRepositories]; failed {
		repos.Status = setupUnknown(err)
	} else {
		repos.Repos = reposServing(reads.integrations, reads.conns, name)
		repos.Status = repositoriesStatus(repos)
	}

	triggers := botsetup.TriggersStep{Declared: declaredKinds(bot.entry)}
	if err, failed := reads.failed[botsetup.StepTriggers]; failed {
		triggers.Status = setupUnknown(err)
	} else {
		for _, sub := range reads.subs {
			if sameBot(sub.BotID, name) {
				triggers.Subscriptions = append(triggers.Subscriptions, botsetup.SetupSubscription{ID: sub.ID, Kind: string(sub.Invocation), Enabled: sub.Enabled})
			}
		}
		triggers.Schedules = schedulesOf(reads.schedules, name)
		triggers.Webhooks = webhooksOf(reads.webhooks, name)
		finishTriggers(&triggers, repos)
	}

	var firstRun botsetup.Status
	if err, failed := reads.failed[botsetup.StepFirstRun]; failed {
		firstRun = setupUnknown(err)
	} else {
		firstRun = summaryFirstRun(reads.runs, setupRunOf(teamID, bot.setupBot))
		if firstRun.State == botsetup.StateMissing && len(reads.runs) >= botSetupSummaryRunLimit {
			// The window holds more runs than the summary read: the bot's
			// may be past the cap, so its absence proves nothing.
			partial = append(partial, botsetup.StepFirstRun)
			firstRun = botsetup.Status{State: botsetup.StateNA}
		}
	}

	bindingCount := 0
	for _, b := range reads.bindings {
		if sameBot(b.BotID, name) {
			bindingCount++
		}
	}
	configured := len(repos.Repos)+len(triggers.Subscriptions)+len(triggers.Schedules)+len(triggers.Webhooks)+bindingCount > 0
	if !configured && !bot.tenant {
		return botsetup.BotSetupSummaryEntry{}, false
	}
	source := sourceStep(bot.setupBot, false).State
	overall, count := botsetup.Fold(source, repos.State, triggers.State, firstRun.State)
	return botsetup.BotSetupSummaryEntry{Overall: overall, AttentionCount: count, Configured: configured, Partial: partial}, true
}

// summaryFirstRun is the first-run verdict over the team's newest runs, for
// the bot whose runs ofBot accepts.
func summaryFirstRun(runs []*store.Run, ofBot func(*store.Run) bool) botsetup.Status {
	var newest *store.Run
	for _, r := range runs {
		if !ofBot(r) {
			continue
		}
		if newest == nil || r.CreatedAt.After(newest.CreatedAt) {
			newest = r
		}
	}
	if newest == nil {
		return botsetup.Status{State: botsetup.StateMissing, Summary: fmt.Sprintf("Not run in the last %d days", botSetupRunWindowDays)}
	}
	return firstRunStatus(newest.Status)
}
