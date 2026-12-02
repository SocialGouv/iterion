package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/botregistry"
	"github.com/SocialGouv/iterion/pkg/botsetup"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/identity"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// setupBotMain requires two secrets (api_key, slack) and leaves one optional.
const setupBotMain = "secrets:\n" +
	"  api_key:\n" +
	"    as: file\n" +
	"  slack:\n" +
	"    as: file\n" +
	"  maybe:\n" +
	"    as: file\n" +
	"    optional: true\n" +
	"\n" + testBotMain

// setupLLMBotMain is one agent node: a workflow that calls a model.
const setupLLMBotMain = "prompt ask:\n" +
	"  Say whether the sky is blue.\n" +
	"\n" +
	"schema answer:\n" +
	"  ok: bool\n" +
	"\n" +
	"agent talk:\n" +
	"  model: \"anthropic/claude-sonnet-4-6\"\n" +
	"  output: answer\n" +
	"  user: ask\n" +
	"\n" +
	"workflow main:\n" +
	"  entry: talk\n" +
	"  talk -> done\n"

// setupBotManifest declares a command invocation (so the bot needs a
// repository) and a schedule.
const setupBotManifest = "name: reviewer\n" +
	"description: reviews\n" +
	"invocations:\n" +
	"  - kind: command\n" +
	"    command: { name: reviewit, scope: any }\n" +
	"  - kind: schedule\n" +
	"    schedule: { suggested_cron: \"0 5 * * 1\" }\n"

type botSetupFixture struct {
	s *Server
	// viewer is a t1 viewer whose ACTIVE team is t2.
	viewer auth.Identity
	ints   *forge.MemoryRepoIntegrationStore
	conns  *connection.MemoryForgeStore
	subs   *trigger.MemorySubscriptionStore
	scheds *cloudsched.MemoryStore
	hooks  *webhooks.MemoryConfigStore
	binds  *secrets.MemoryBotSecretBindingStore
	gens   *secrets.MemoryGenericSecretStore
}

func newBotSetupFixture(t *testing.T) *botSetupFixture {
	t.Helper()
	s, _, _ := newBotSourceTestServer(t)
	seedTeam(t, s, "t2", "other")
	ctx := context.Background()
	if _, err := s.authStore().CreateUser(ctx, identity.User{ID: "multi", Email: "multi@x", Status: identity.UserStatusActive}); err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{"t1", "t2"} {
		if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: "multi", TeamID: team, Role: identity.RoleViewer}); err != nil {
			t.Fatal(err)
		}
	}
	f := &botSetupFixture{
		s:      s,
		viewer: auth.Identity{UserID: "multi", TeamID: "t2", Role: identity.RoleViewer},
		ints:   forge.NewMemoryRepoIntegrationStore(),
		conns:  connection.NewMemoryForgeStore(),
		subs:   trigger.NewMemorySubscriptionStore(),
		scheds: cloudsched.NewMemoryStore(),
		hooks:  webhooks.NewMemoryConfigStore(),
		binds:  secrets.NewMemoryBotSecretBindingStore(),
		gens:   secrets.NewMemoryGenericSecretStore(),
	}
	s.forgeIntegrations = f.ints
	s.forgeConnections = f.conns
	s.cfg.TriggerStore = f.subs
	s.scheduledBots = f.scheds
	s.webhookConfigs = f.hooks
	s.botBindings = f.binds
	s.genericSecrets = f.gens
	if _, err := s.botSources.Create(store.WithTenant(ctx, "t1"), botsource.BotSource{
		TenantID: "t1", Slug: "reviewer",
		Files: map[string]string{botsource.MainBotFile: setupBotMain, bundle.ManifestFile: setupBotManifest},
	}); err != nil {
		t.Fatalf("seed the team bot: %v", err)
	}
	return f
}

func (f *botSetupFixture) get(t *testing.T, id auth.Identity, path string, values map[string]string, h http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil).WithContext(auth.WithIdentity(context.Background(), id))
	for k, v := range values {
		r.SetPathValue(k, v)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func (f *botSetupFixture) setup(t *testing.T, id auth.Identity, bot string) (botsetup.BotSetup, *httptest.ResponseRecorder) {
	t.Helper()
	w := f.get(t, id, "/api/teams/t1/bots/"+bot+"/setup", map[string]string{"id": "t1", "bot_id": bot}, f.s.handleBotSetup)
	var out botsetup.BotSetup
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode setup: %v: %s", err, w.Body.String())
		}
	}
	return out, w
}

func (f *botSetupFixture) summary(t *testing.T, id auth.Identity) (botsetup.BotSetupSummary, *httptest.ResponseRecorder) {
	t.Helper()
	w := f.get(t, id, "/api/teams/t1/bots/setup-summary", map[string]string{"id": "t1"}, f.s.handleBotSetupSummary)
	var out botsetup.BotSetupSummary
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode summary: %v: %s", err, w.Body.String())
		}
	}
	return out, w
}

func (f *botSetupFixture) connect(t *testing.T, tenant, id string, status connection.Status) {
	t.Helper()
	if err := f.conns.Create(store.WithTenant(context.Background(), tenant), connection.ForgeConnection{ID: id, TenantID: tenant, Provider: connection.ProviderGitHub, Status: status}); err != nil {
		t.Fatal(err)
	}
}

func (f *botSetupFixture) integrate(t *testing.T, tenant, id, conn, repo string, bots ...string) {
	t.Helper()
	if err := f.ints.Create(context.Background(), forge.RepoIntegration{ID: id, TenantID: tenant, ConnectionID: conn, Provider: forge.ProviderGitHub, RepoFullName: repo, BotIDs: bots, WebhookID: "wh-" + id}); err != nil {
		t.Fatal(err)
	}
}

func TestBotSetup_ANonMemberIsRefused(t *testing.T) {
	f := newBotSetupFixture(t)
	stranger := auth.Identity{UserID: "stranger", TeamID: "t9", Role: identity.RoleViewer}
	if _, w := f.setup(t, stranger, "reviewer"); w.Code != http.StatusForbidden {
		t.Fatalf("a non-member's setup = %d: %s, want 403", w.Code, w.Body.String())
	}
	if _, w := f.summary(t, stranger); w.Code != http.StatusForbidden {
		t.Fatalf("a non-member's summary = %d: %s, want 403", w.Code, w.Body.String())
	}
}

func TestBotSetup_AnUnknownBotIs404(t *testing.T) {
	f := newBotSetupFixture(t)
	if _, w := f.setup(t, f.viewer, "no-such-bot"); w.Code != http.StatusNotFound {
		t.Fatalf("an unknown bot = %d: %s, want 404", w.Code, w.Body.String())
	}
}

// The team is the one in the path, never the caller's active team: an
// integration the active team (t2) holds for the same bot name does not
// appear on t1's setup, and t1's does.
func TestBotSetup_ReadsTheTeamInThePathAndNotAnotherTeamsIntegrations(t *testing.T) {
	f := newBotSetupFixture(t)
	f.connect(t, "t2", "c-other", connection.StatusActive)
	f.integrate(t, "t2", "ri-other", "c-other", "evil/leak", "reviewer")

	got, w := f.setup(t, f.viewer, "reviewer")
	if w.Code != http.StatusOK {
		t.Fatalf("setup = %d: %s", w.Code, w.Body.String())
	}
	if got.TeamID != "t1" || got.Origin != "tenant" {
		t.Fatalf("setup answered team %q origin %q, want t1/tenant", got.TeamID, got.Origin)
	}
	for _, r := range got.Repositories.Repos {
		if r.RepoFullName == "evil/leak" {
			t.Fatalf("another team's integration leaked into t1's setup: %+v", got.Repositories.Repos)
		}
	}
	if got.Repositories.State != botsetup.StateMissing || got.Repositories.ForgeConnections != 0 {
		t.Fatalf("repositories = %+v, want missing with no t1 connection", got.Repositories)
	}

	f.connect(t, "t1", "c1", connection.StatusActive)
	f.integrate(t, "t1", "ri1", "c1", "acme/api", "reviewer")
	got, _ = f.setup(t, f.viewer, "reviewer")
	if len(got.Repositories.Repos) != 1 || got.Repositories.Repos[0].RepoFullName != "acme/api" || got.Repositories.State != botsetup.StateOK {
		t.Fatalf("repositories = %+v, want acme/api alone and ok", got.Repositories)
	}
	if got.Repositories.Repos[0].WebURL != "https://github.com/acme/api" {
		t.Errorf("web_url = %q, want the repository's browser URL", got.Repositories.Repos[0].WebURL)
	}
}

func TestBotSetup_AFailingStoreMakesOnlyItsStepUnknown(t *testing.T) {
	f := newBotSetupFixture(t)
	f.s.forgeIntegrations = failingIntegrations{f.ints}
	got, w := f.setup(t, f.viewer, "reviewer")
	if w.Code != http.StatusOK {
		t.Fatalf("setup = %d: %s, want 200 — one failing store fails one step", w.Code, w.Body.String())
	}
	if got.Repositories.State != botsetup.StateUnknown || !strings.Contains(got.Repositories.Error, "store unavailable") {
		t.Fatalf("repositories = %+v, want unknown with the store's error", got.Repositories)
	}
	if got.Source.State != botsetup.StateOK {
		t.Errorf("source = %+v, want ok: the failing store is not its", got.Source)
	}
	if got.Overall == botsetup.StateOK || got.AttentionCount == 0 {
		t.Errorf("overall %q count %d, want the unknown step counted", got.Overall, got.AttentionCount)
	}

	sum, w := f.summary(t, f.viewer)
	if w.Code != http.StatusOK {
		t.Fatalf("summary = %d: %s", w.Code, w.Body.String())
	}
	if e := sum.Bots["reviewer"]; e.Overall == botsetup.StateOK {
		t.Errorf("summary chip = %+v, want the unknown repositories counted", e)
	}
}

func TestBotSetup_StepStatesFollowTheContract(t *testing.T) {
	f := newBotSetupFixture(t)
	ctx := store.WithTenant(context.Background(), "t1")

	// Nothing wired: repositories and triggers missing, secrets missing.
	got, w := f.setup(t, f.viewer, "reviewer")
	if w.Code != http.StatusOK {
		t.Fatalf("setup = %d: %s", w.Code, w.Body.String())
	}
	if !got.Repositories.NeedsRepo || got.Repositories.State != botsetup.StateMissing {
		t.Errorf("repositories = %+v, want needs_repo and missing", got.Repositories)
	}
	if !slices.Equal(got.Triggers.Declared, []string{"command", "schedule"}) || got.Triggers.State != botsetup.StateMissing {
		t.Errorf("triggers = %+v, want command+schedule declared and missing", got.Triggers)
	}
	if !slices.Equal(got.Secrets.Required, []string{"api_key", "slack"}) || got.Secrets.State != botsetup.StateMissing || !slices.Equal(got.Secrets.Unbound, []string{"api_key", "slack"}) {
		t.Errorf("secrets = %+v, want api_key and slack required and unbound", got.Secrets)
	}
	if got.Funding.State != botsetup.StateNA || got.FirstRun.State != botsetup.StateNA {
		t.Errorf("funding %q first_run %q, want n/a on a server without runs", got.Funding.State, got.FirstRun.State)
	}
	if got.Source.Slug != "reviewer" || got.Source.Version != 1 || got.Source.Editable {
		t.Errorf("source = %+v, want slug reviewer v1, not editable by a viewer", got.Source)
	}

	// A binding to a live secret, a team secret of the other name, and a
	// binding whose secret is gone.
	if err := f.gens.Create(ctx, secrets.GenericSecret{ID: "sec-gh", ScopeTeamID: "t1", Name: "gh-token"}); err != nil {
		t.Fatal(err)
	}
	if err := f.gens.Create(ctx, secrets.GenericSecret{ID: "sec-slack", ScopeTeamID: "t1", Name: "slack"}); err != nil {
		t.Fatal(err)
	}
	if err := f.binds.Create(ctx, secrets.BotSecretBinding{ID: "b1", TenantID: "t1", BotID: "reviewer", SecretID: "sec-gh", SecretNameForWorkflow: "api_key"}); err != nil {
		t.Fatal(err)
	}
	if err := f.binds.Create(ctx, secrets.BotSecretBinding{ID: "b2", TenantID: "t1", BotID: "reviewer", SecretID: "sec-gone", SecretNameForWorkflow: "old"}); err != nil {
		t.Fatal(err)
	}
	// A repository on an expired connection, a failing schedule.
	f.connect(t, "t1", "c1", connection.StatusNeedsReauth)
	f.integrate(t, "t1", "ri1", "c1", "acme/api", "reviewer")
	if err := f.scheds.Create(ctx, cloudsched.ScheduledBot{ID: "s1", TenantID: "t1", BotID: "reviewer", Cron: "0 9 * * 1-5", LastError: "quota exhausted", RepoIntegrationID: "ri1"}); err != nil {
		t.Fatal(err)
	}
	got, _ = f.setup(t, f.viewer, "reviewer")
	if got.Repositories.State != botsetup.StateAttention || got.Repositories.Repos[0].ConnectionStatus != string(connection.StatusNeedsReauth) {
		t.Errorf("repositories = %+v, want attention on a connection that needs re-auth", got.Repositories)
	}
	if got.Triggers.State != botsetup.StateAttention || len(got.Triggers.Schedules) != 1 || got.Triggers.Schedules[0].RepoFullName != "acme/api" {
		t.Errorf("triggers = %+v, want attention on the failing schedule, labelled acme/api", got.Triggers)
	}
	wantBound := []botsetup.SetupBoundSecret{{Name: "api_key", SecretName: "gh-token", BindingID: "b1"}, {Name: "slack", SecretName: "slack"}}
	if !slices.Equal(got.Secrets.Bound, wantBound) || len(got.Secrets.Unbound) != 0 || !slices.Equal(got.Secrets.Dangling, []string{"old"}) || got.Secrets.State != botsetup.StateAttention {
		t.Errorf("secrets = %+v, want both bound by name, the dangling binding named, attention", got.Secrets)
	}

	// Healthy: connection active, schedule healthy, dangling binding gone.
	if err := f.binds.Delete(ctx, "b2"); err != nil {
		t.Fatal(err)
	}
	if err := f.conns.Update(ctx, connection.ForgeConnection{ID: "c1", TenantID: "t1", Provider: connection.ProviderGitHub, Status: connection.StatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := f.scheds.Delete(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := f.scheds.Create(ctx, cloudsched.ScheduledBot{ID: "s2", TenantID: "t1", BotID: "reviewer", Cron: "0 9 * * 1-5", RepoIntegrationID: "ri1"}); err != nil {
		t.Fatal(err)
	}
	got, _ = f.setup(t, f.viewer, "reviewer")
	// The optional secret nothing resolves keeps the step at attention: the
	// steps reading it would skip.
	if got.Secrets.State != botsetup.StateAttention || !slices.Equal(got.Secrets.Optional, []string{"maybe"}) || !slices.Equal(got.Secrets.UnboundOptional, []string{"maybe"}) {
		t.Errorf("secrets = %+v, want attention naming the unbound optional secret", got.Secrets)
	}
	if err := f.gens.Create(ctx, secrets.GenericSecret{ID: "sec-maybe", ScopeTeamID: "t1", Name: "maybe"}); err != nil {
		t.Fatal(err)
	}
	got, _ = f.setup(t, f.viewer, "reviewer")
	if len(got.Secrets.UnboundOptional) != 0 || len(got.Secrets.Bound) != 3 {
		t.Errorf("secrets = %+v, want the optional secret bound by name beside the two required", got.Secrets)
	}
	for name, st := range map[string]botsetup.State{"repositories": got.Repositories.State, "triggers": got.Triggers.State, "secrets": got.Secrets.State} {
		if st != botsetup.StateOK {
			t.Errorf("%s = %q, want ok once healthy", name, st)
		}
	}
	// A disabled webhook naming the bot is attention.
	if err := f.hooks.Create(ctx, webhooks.Config{ID: "w1", TenantID: "t1", Name: "hook", Enabled: false, BotIDs: []string{"reviewer"}, ProjectAllowlist: []string{"acme/api"}}); err != nil {
		t.Fatal(err)
	}
	got, w = f.setup(t, f.viewer, "reviewer")
	if got.Triggers.State != botsetup.StateAttention || len(got.Triggers.Webhooks) != 1 || got.Triggers.Webhooks[0].RepoFullName != "acme/api" {
		t.Errorf("triggers = %+v, want attention on the disabled webhook", got.Triggers)
	}
	for _, leak := range []string{"hook_url", "token_last4", "hmac", "webhook_secret"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Errorf("the setup answer carries %s: %s", leak, w.Body.String())
		}
	}
}

func TestBotSetup_FirstRunReadsTheNewestRunOfTheWindow(t *testing.T) {
	f := newBotSetupFixture(t)
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.s.runs = newTestRunviewService(t, "", runview.WithStore(rs))

	got, _ := f.setup(t, f.viewer, "reviewer")
	if got.FirstRun.State != botsetup.StateMissing || got.FirstRun.LastRun != nil || got.FirstRun.WindowDays != 30 {
		t.Fatalf("first_run = %+v, want missing with no run", got.FirstRun)
	}
	if got.Funding.State != botsetup.StateNA || got.Funding.Summary != "Calls no model" {
		t.Errorf("funding = %+v, want n/a for a workflow of tool nodes only", got.Funding)
	}
	// A bot that calls a model is never "calls no model", whatever the
	// preview answers: here the run service has no launch publisher.
	if _, err := f.s.botSources.Create(store.WithTenant(t.Context(), "t1"), botsource.BotSource{TenantID: "t1", Slug: "talker", Files: map[string]string{botsource.MainBotFile: setupLLMBotMain}}); err != nil {
		t.Fatal(err)
	}
	talker, _ := f.setup(t, f.viewer, "talker")
	if talker.Funding.Summary == "Calls no model" {
		t.Errorf("funding = %+v for a bot with an agent node, want anything but \"calls no model\"", talker.Funding)
	}

	run, err := rs.CreateRun(t.Context(), "run-1", "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	run.BundleName = "reviewer"
	run.Status = store.RunStatusFailed
	if err := rs.SaveRun(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	got, _ = f.setup(t, f.viewer, "reviewer")
	if got.FirstRun.State != botsetup.StateAttention || got.FirstRun.LastRun == nil || got.FirstRun.LastRun.ID != "run-1" {
		t.Fatalf("first_run = %+v, want attention on the failed run-1", got.FirstRun)
	}
	sum, _ := f.summary(t, f.viewer)
	if e := sum.Bots["reviewer"]; e.Overall == botsetup.StateOK {
		t.Errorf("summary chip = %+v, want the failed run counted", e)
	}
	time.Sleep(time.Millisecond)
	run2, err := rs.CreateRun(t.Context(), "run-2", "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	run2.BundleName = "reviewer"
	run2.Status = store.RunStatusFinished
	if err := rs.SaveRun(t.Context(), run2); err != nil {
		t.Fatal(err)
	}
	got, _ = f.setup(t, f.viewer, "reviewer")
	if got.FirstRun.State != botsetup.StateOK || got.FirstRun.LastRun.ID != "run-2" {
		t.Fatalf("first_run = %+v, want ok on the newest run-2", got.FirstRun)
	}
}

func TestBotSetupSummary_MarksConfiguredAndPartial(t *testing.T) {
	f := newBotSetupFixture(t)
	ctx := store.WithTenant(context.Background(), "t1")
	if _, err := f.s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: "idle", Files: map[string]string{botsource.MainBotFile: testBotMain}}); err != nil {
		t.Fatal(err)
	}
	f.connect(t, "t1", "c1", connection.StatusActive)
	f.integrate(t, "t1", "ri1", "c1", "acme/api", "reviewer")
	// Another team's wiring of a bot t1 never touched gives t1 no chip.
	f.connect(t, "t2", "c2", connection.StatusActive)
	f.integrate(t, "t2", "ri2", "c2", "evil/leak", "stranger-bot")

	sum, w := f.summary(t, f.viewer)
	if w.Code != http.StatusOK {
		t.Fatalf("summary = %d: %s", w.Code, w.Body.String())
	}
	if sum.TeamID != "t1" {
		t.Fatalf("summary team = %q, want the path's t1", sum.TeamID)
	}
	reviewer, ok := sum.Bots["reviewer"]
	if !ok || !reviewer.Configured || !slices.Equal(reviewer.Partial, []string{"secrets", "funding"}) {
		t.Fatalf("reviewer chip = %+v (present %v), want configured with secrets and funding partial", reviewer, ok)
	}
	idle, ok := sum.Bots["idle"]
	if !ok || idle.Configured {
		t.Fatalf("idle chip = %+v (present %v), want a team bot listed as not configured", idle, ok)
	}
	if _, ok := sum.Bots["stranger-bot"]; ok {
		t.Fatalf("another team's bot has a chip in t1: %+v", sum.Bots)
	}
}

func TestBotSetup_FundingProjectsThePersonalPreview(t *testing.T) {
	t.Parallel()
	funded := runview.CredentialPreview{
		Wires:      []runview.CredentialPreviewWire{{Wire: "anthropic", CandidateIDs: []string{"k1"}}},
		Candidates: []runview.CredentialPreviewCandidate{{ID: "k1", Wire: "anthropic", Provider: "anthropic", FundsProvider: "anthropic", Label: "team-prod", Tier: "team", Selected: true}},
		Warnings:   []string{personalPreviewWarning},
	}
	var out botsetup.FundingStep
	projectFunding(&out, funded)
	if out.State != botsetup.StateOK || out.CredentialLabel != "team-prod" || out.CredentialTier != "team" || len(out.Warnings) != 0 {
		t.Errorf("a funded preview = %+v, want ok on team-prod with the preview's own notice left out", out)
	}

	out = botsetup.FundingStep{DailyCapReached: true}
	projectFunding(&out, funded)
	if out.State != botsetup.StateAttention {
		t.Errorf("a reached daily cap = %q, want attention", out.State)
	}

	// Warnings are carried, not raised: some are standing disclaimers every
	// preview answers with, and a funded bot must read ok.
	warned := funded
	warned.Warnings = append([]string{"Runner environment credentials and required workflow secrets are outside this preview."}, funded.Warnings...)
	out = botsetup.FundingStep{}
	projectFunding(&out, warned)
	if out.State != botsetup.StateOK || len(out.Warnings) != 1 {
		t.Errorf("a funded preview with a disclaimer = %+v, want ok carrying the one warning", out)
	}

	// A selected credential exhausted until its window reopens blocks a
	// launch now: attention.
	reopens := time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC)
	exhausted := funded
	exhausted.Candidates = []runview.CredentialPreviewCandidate{{ID: "k1", Wire: "anthropic", Provider: "anthropic", FundsProvider: "anthropic", Label: "team-prod", Tier: "team", Selected: true, ReopensAt: &reopens}}
	out = botsetup.FundingStep{}
	projectFunding(&out, exhausted)
	if out.State != botsetup.StateAttention || !strings.Contains(out.Summary, "2026-12-02T06:00:00Z") {
		t.Errorf("an exhausted credential = %+v, want attention naming when it reopens", out)
	}

	// No selected candidate: the preview builds no wire, and the runner's
	// environment may still fund the run — attention, with what to add.
	unfound := runview.CredentialPreview{
		Pool:     runview.CredentialPreviewPool{Considered: true, Reason: "no_enabled_pool", Wants: []string{"oauth:claude_code", "api_key:anthropic"}},
		Warnings: []string{"No database credential is predicted; runner environment availability is unknown."},
	}
	out = botsetup.FundingStep{}
	projectFunding(&out, unfound)
	if out.State != botsetup.StateAttention || out.CredentialLabel != "" || !slices.Equal(out.Wants, []string{"oauth:claude_code", "api_key:anthropic"}) || out.Reason == "" {
		t.Errorf("a preview that found no credential = %+v, want attention with the kinds the launch wants and a reason", out)
	}

	// The launch gate's refusal travels as a fact: missing, its reason kept.
	refused := unfound
	refused.Refusal = &runview.CredentialPreviewRefusal{Reason: "no credential funds provider anthropic"}
	out = botsetup.FundingStep{}
	projectFunding(&out, refused)
	if out.State != botsetup.StateMissing || !strings.Contains(out.Reason, "anthropic") || strings.Contains(out.Summary, "unless") {
		t.Errorf("a refused launch = %+v, want missing carrying the refusal", out)
	}
	refused.Refusal = &runview.CredentialPreviewRefusal{Reason: "no credential funds provider anthropic", Conditional: true}
	out = botsetup.FundingStep{}
	projectFunding(&out, refused)
	if out.State != botsetup.StateMissing || !strings.Contains(out.Summary, "unless") {
		t.Errorf("a conditionally refused launch = %+v, want missing saying an unreadable tier may still fund it", out)
	}
}

func TestBotSetup_SourceAndNotApplicableStates(t *testing.T) {
	f := newBotSetupFixture(t)
	ctx := store.WithTenant(context.Background(), "t1")
	if _, err := f.s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: "idle", Files: map[string]string{botsource.MainBotFile: testBotMain}}); err != nil {
		t.Fatal(err)
	}
	got, w := f.setup(t, f.viewer, "idle")
	if w.Code != http.StatusOK {
		t.Fatalf("setup = %d: %s", w.Code, w.Body.String())
	}
	if got.Source.State != botsetup.StateOK || got.Repositories.State != botsetup.StateNA || got.Triggers.State != botsetup.StateNA || got.Secrets.State != botsetup.StateNA {
		t.Fatalf("a bot that declares nothing = source %q repos %q triggers %q secrets %q, want ok and three n/a", got.Source.State, got.Repositories.State, got.Triggers.State, got.Secrets.State)
	}

	if _, err := f.s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: "warned", Files: map[string]string{
		botsource.MainBotFile: testBotMain,
		bundle.ManifestFile:   "name: warned\ndescription: d\ninvocations:\n  - kind: command\n    args_var: nope\n    command: { name: warnit, scope: any }\n",
	}}); err != nil {
		t.Fatal(err)
	}
	got, _ = f.setup(t, f.viewer, "warned")
	if got.Source.State != botsetup.StateAttention || len(got.Source.InvocationWarnings) == 0 {
		t.Fatalf("source = %+v, want attention on the invocation warning", got.Source)
	}
}

// saveSetupRun persists a run of the cloud shape: the bot id the launch
// resolved and the stored tier that served it.
func saveSetupRun(t *testing.T, rs store.RunStore, id string, mutate func(*store.Run)) {
	t.Helper()
	run, err := rs.CreateRun(t.Context(), id, "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = store.RunStatusFinished
	mutate(run)
	if err := rs.SaveRun(t.Context(), run); err != nil {
		t.Fatal(err)
	}
}

// A run counts for the bot that ran, by the identity the launch stamped —
// never by the manifest name a fork shares with its original, and a
// manifest-less team bot's run counts too.
func TestBotSetup_FirstRunMatchesTheBotIdentityNotTheManifestName(t *testing.T) {
	f := newBotSetupFixture(t)
	ctx := store.WithTenant(context.Background(), "t1")
	// A fork: slug my-reviewer, manifest name reviewer — the fixture's
	// "reviewer" team bot never runs.
	if _, err := f.s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: "my-reviewer", Files: map[string]string{
		botsource.MainBotFile: testBotMain, bundle.ManifestFile: "name: reviewer\ndescription: d\n",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: "solo", Files: map[string]string{botsource.MainBotFile: testBotMain}}); err != nil {
		t.Fatal(err)
	}
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
	saveSetupRun(t, rs, "run-fork", func(r *store.Run) {
		r.TenantID, r.BotID, r.BotSourceTenant, r.BotSourceTier, r.BundleName = "t1", "my-reviewer", "t1", store.BotSourceTierTeam, "reviewer"
	})
	saveSetupRun(t, rs, "run-solo", func(r *store.Run) {
		r.TenantID, r.BotID, r.BotSourceTenant, r.BotSourceTier = "t1", "solo", "t1", store.BotSourceTierTeam
	})
	// The baked catalog twin of "reviewer" ran: not the team bot's run.
	saveSetupRun(t, rs, "run-baked", func(r *store.Run) {
		r.TenantID, r.BotID, r.BotSourceTier, r.BundleName = "t1", "reviewer", store.BotSourceTierBaked, "reviewer"
	})

	fork, _ := f.setup(t, f.viewer, "my-reviewer")
	if fork.FirstRun.State != botsetup.StateOK || fork.FirstRun.LastRun == nil || fork.FirstRun.LastRun.ID != "run-fork" {
		t.Errorf("my-reviewer first_run = %+v, want ok on run-fork", fork.FirstRun)
	}
	original, _ := f.setup(t, f.viewer, "reviewer")
	if original.FirstRun.State != botsetup.StateMissing || original.FirstRun.LastRun != nil {
		t.Errorf("reviewer first_run = %+v, want missing: the fork and the baked twin ran, not this team bot", original.FirstRun)
	}
	solo, _ := f.setup(t, f.viewer, "solo")
	if solo.FirstRun.State != botsetup.StateOK || solo.FirstRun.LastRun == nil || solo.FirstRun.LastRun.ID != "run-solo" {
		t.Errorf("solo first_run = %+v, want ok on run-solo", solo.FirstRun)
	}

	sum, _ := f.summary(t, f.viewer)
	for bot, want := range map[string]botsetup.State{"my-reviewer": botsetup.StateOK, "solo": botsetup.StateOK, "reviewer": botsetup.StateMissing} {
		if got := sum.Bots[bot].Overall; got != want {
			t.Errorf("summary chip %s = %+v, want overall %s", bot, sum.Bots[bot], want)
		}
	}
}

type panickingIntegrations struct {
	forge.RepoIntegrationStore
}

func (panickingIntegrations) ListByTenant(context.Context, string) ([]forge.RepoIntegration, error) {
	panic("setup probe: a store driver panicked")
}

// A step whose reads panic answers unknown with "internal error"; the
// request and the process carry on, and so does the summary.
func TestBotSetup_APanickingStepIsUnknownAndTheProcessLives(t *testing.T) {
	f := newBotSetupFixture(t)
	f.s.forgeIntegrations = panickingIntegrations{f.ints}
	got, w := f.setup(t, f.viewer, "reviewer")
	if w.Code != http.StatusOK {
		t.Fatalf("setup = %d: %s, want 200", w.Code, w.Body.String())
	}
	if got.Repositories.State != botsetup.StateUnknown || got.Repositories.Error != "internal error" {
		t.Fatalf("repositories = %+v, want unknown with \"internal error\"", got.Repositories)
	}
	if strings.Contains(w.Body.String(), "setup probe") {
		t.Errorf("the panic value reached the answer: %s", w.Body.String())
	}
	if got.Source.State != botsetup.StateOK {
		t.Errorf("source = %+v, want ok: the panic is the repositories step's", got.Source)
	}
	if _, w := f.summary(t, f.viewer); w.Code != http.StatusOK {
		t.Fatalf("summary = %d: %s, want 200", w.Code, w.Body.String())
	}
}

// The shared compile recovers its own panic: every caller reads the error,
// none re-panics.
func TestBotSetup_APanickingCompileAnswersEveryCallerAnError(t *testing.T) {
	t.Parallel()
	calls := 0
	compiled := onceSetupCompile(func() (*ir.Workflow, error) {
		calls++
		panic("setup probe: the compiler panicked")
	})
	for i := 0; i < 2; i++ {
		if wf, err := compiled(); wf != nil || !errors.Is(err, errSetupStepPanicked) {
			t.Fatalf("call %d = %v, %v; want nil and errSetupStepPanicked", i, wf, err)
		}
	}
	if calls != 1 {
		t.Errorf("compile ran %d times, want once", calls)
	}
}

// A step failure answers its error with absolute paths reduced to their last
// element, and is logged as a warning — except when the request was
// cancelled: nothing failed, and nothing is reported.
func TestBotSetup_AStepFailureIsRedactedAndACancelledRequestIsNotReported(t *testing.T) {
	f := newBotSetupFixture(t)
	out := &lockedBuffer{}
	f.s.logger = iterlog.New(iterlog.LevelWarn, out)

	err := errors.New("compile: /tmp/iterion-bot-123/main.bot:3:1: unexpected token")
	st := f.s.setupStepFailed(context.Background(), botsetup.StepSecrets, "t1", "reviewer", err)
	if st.State != botsetup.StateUnknown || strings.Contains(st.Error, "/tmp") || !strings.Contains(st.Error, "main.bot:3:1: unexpected token") {
		t.Errorf("status = %+v, want unknown naming main.bot without its directory", st)
	}
	if !strings.Contains(out.String(), "could not be read") {
		t.Errorf("a failed step was not logged as a warning: %q", out.String())
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	before := out.String()
	st = f.s.setupStepFailed(cancelled, botsetup.StepSecrets, "t1", "reviewer", context.Canceled)
	if st.State != botsetup.StateUnknown {
		t.Errorf("status = %+v, want unknown", st)
	}
	if out.String() != before {
		t.Errorf("a cancelled request was logged as a failure: %q", strings.TrimPrefix(out.String(), before))
	}
}

// A stored bot that no longer parses: the compile error names the bot's file,
// never the temp directory the server materialized it in.
func TestBotSetup_ACompileErrorDoesNotCarryServerPaths(t *testing.T) {
	f := newBotSetupFixture(t)
	if _, err := f.s.botSources.Create(store.WithTenant(context.Background(), "t1"), botsource.BotSource{TenantID: "t1", Slug: "stale", Files: map[string]string{
		botsource.MainBotFile: "workflow main:\n  entry: [\n",
	}}); err != nil {
		t.Fatal(err)
	}
	got, w := f.setup(t, f.viewer, "stale")
	if got.Secrets.State != botsetup.StateUnknown || !strings.Contains(got.Secrets.Error, "main.bot:2:10") {
		t.Fatalf("secrets = %+v, want unknown naming main.bot", got.Secrets)
	}
	for _, leak := range []string{"iterion-launch-bot-", os.TempDir()} {
		if strings.Contains(w.Body.String(), leak) {
			t.Errorf("the setup answer carries %q: %s", leak, w.Body.String())
		}
	}
}

// cronBot seeds a team bot that declares one schedule invocation.
func (f *botSetupFixture) cronBot(t *testing.T) {
	t.Helper()
	if _, err := f.s.botSources.Create(store.WithTenant(context.Background(), "t1"), botsource.BotSource{TenantID: "t1", Slug: "cronbot", Files: map[string]string{
		botsource.MainBotFile: testBotMain,
		bundle.ManifestFile:   "name: cronbot\ndescription: d\ninvocations:\n  - kind: schedule\n    schedule: { suggested_cron: \"0 5 * * 1\" }\n",
	}}); err != nil {
		t.Fatal(err)
	}
}

// Only enabled wiring wires: a disabled schedule, subscription or webhook is
// named and never reads ok, on the setup and on the summary chip.
func TestBotSetup_DisabledWiringIsNotWired(t *testing.T) {
	f := newBotSetupFixture(t)
	f.cronBot(t)
	ctx := store.WithTenant(context.Background(), "t1")
	check := func(label string, want botsetup.State, wantIn string) {
		t.Helper()
		got, _ := f.setup(t, f.viewer, "cronbot")
		if got.Triggers.State != want || !strings.Contains(got.Triggers.Summary, wantIn) {
			t.Errorf("%s: triggers = %+v, want %s naming %q", label, got.Triggers.Status, want, wantIn)
		}
		sum, _ := f.summary(t, f.viewer)
		if want != botsetup.StateOK && sum.Bots["cronbot"].Overall == botsetup.StateOK {
			t.Errorf("%s: summary chip = %+v, want not ok", label, sum.Bots["cronbot"])
		}
	}
	if err := f.scheds.Create(ctx, cloudsched.ScheduledBot{ID: "s-off", TenantID: "t1", BotID: "cronbot", Cron: "0 5 * * 1", Disabled: true}); err != nil {
		t.Fatal(err)
	}
	check("a disabled schedule alone", botsetup.StateMissing, "1 schedule disabled")
	if err := f.scheds.Delete(ctx, "s-off"); err != nil {
		t.Fatal(err)
	}
	if err := f.subs.Create(ctx, trigger.Subscription{ID: "sub-off", TenantID: "t1", BotID: "cronbot", Invocation: bundle.InvocationKindSchedule, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	check("a disabled subscription alone", botsetup.StateMissing, "1 subscription disabled")
	if err := f.scheds.Create(ctx, cloudsched.ScheduledBot{ID: "s-on", TenantID: "t1", BotID: "cronbot", Cron: "0 5 * * 1"}); err != nil {
		t.Fatal(err)
	}
	check("an enabled schedule beside a disabled subscription", botsetup.StateAttention, "1 subscription disabled")
	if err := f.subs.Delete(ctx, "sub-off"); err != nil {
		t.Fatal(err)
	}
	check("an enabled schedule", botsetup.StateOK, "1 wired")
}

// blockingIntegrations is a hung driver: it ignores its context and answers
// only once release is closed.
type blockingIntegrations struct {
	forge.RepoIntegrationStore
	release chan struct{}
}

func (b blockingIntegrations) ListByTenant(context.Context, string) ([]forge.RepoIntegration, error) {
	<-b.release
	return nil, errors.New("released")
}

// The triggers step reads no integration: a hung integrations store leaves
// the repositories step unknown and the triggers step decided. A keepalive
// schedule carries its interval and no cron.
func TestBotSetup_TriggersDoNotWaitOnTheIntegrationsRead(t *testing.T) {
	f := newBotSetupFixture(t)
	f.cronBot(t)
	if err := f.scheds.Create(store.WithTenant(context.Background(), "t1"), cloudsched.ScheduledBot{ID: "s-keep", TenantID: "t1", BotID: "cronbot", IntervalSeconds: 30}); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.s.forgeIntegrations = blockingIntegrations{f.ints, release}
	got, _ := f.setup(t, f.viewer, "cronbot")
	if got.Repositories.State != botsetup.StateUnknown {
		t.Fatalf("repositories = %+v, want unknown on the hung store", got.Repositories.Status)
	}
	if got.Triggers.State != botsetup.StateOK || len(got.Triggers.Schedules) != 1 {
		t.Fatalf("triggers = %+v, want ok on the enabled schedule", got.Triggers)
	}
	if sc := got.Triggers.Schedules[0]; sc.IntervalSeconds != 30 || sc.Cron != "" {
		t.Errorf("schedule = %+v, want interval_seconds 30 and no cron", sc)
	}
}

// Funding is ok only when every provider the launch attributes is funded,
// and only the selected candidates serving those providers speak for it.
func TestBotSetup_FundingReadsEveryAttributedProvider(t *testing.T) {
	t.Parallel()
	reopens := time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		preview   runview.CredentialPreview
		state     botsetup.State
		label     string
		summaryIn string
	}{{
		name: "a selected key for a provider the run does not call, the one it calls unfunded",
		preview: runview.CredentialPreview{
			Providers:  []string{"anthropic"},
			Unfunded:   []string{"anthropic"},
			Candidates: []runview.CredentialPreviewCandidate{{ID: "o", Wire: "openai", Provider: "openai", FundsProvider: "openai", Label: "oai", Tier: "team", Selected: true}},
		},
		state: botsetup.StateAttention, summaryIn: "No credential found",
	}, {
		name: "one of two attributed providers unfunded",
		preview: runview.CredentialPreview{
			Providers:  []string{"anthropic", "openai"},
			Unfunded:   []string{"openai"},
			Candidates: []runview.CredentialPreviewCandidate{{ID: "a", Wire: "anthropic", Provider: "anthropic", FundsProvider: "anthropic", Label: "ant", Tier: "team", Selected: true}},
		},
		state: botsetup.StateAttention, label: "ant", summaryIn: "No credential for openai",
	}, {
		name: "the label comes from a provider the run calls",
		preview: runview.CredentialPreview{
			Providers: []string{"anthropic"},
			Candidates: []runview.CredentialPreviewCandidate{
				{ID: "o", Wire: "openai", Provider: "openai", FundsProvider: "openai", Label: "oai", Tier: "team", Selected: true},
				{ID: "a", Wire: "anthropic", Provider: "anthropic", FundsProvider: "anthropic", Label: "ant", Tier: "team", Selected: true},
			},
		},
		state: botsetup.StateOK, label: "ant", summaryIn: `anthropic "ant"`,
	}, {
		name: "the second selected candidate the run calls is exhausted",
		preview: runview.CredentialPreview{
			Providers: []string{"anthropic", "openai"},
			Candidates: []runview.CredentialPreviewCandidate{
				{ID: "a", Wire: "anthropic", Provider: "anthropic", FundsProvider: "anthropic", Label: "ant", Tier: "team", Selected: true},
				{ID: "o", Wire: "openai", Provider: "openai", FundsProvider: "openai", Label: "oai", Tier: "team", Selected: true, ReopensAt: &reopens},
			},
		},
		state: botsetup.StateAttention, label: "ant", summaryIn: `openai "oai" exhausted until 2026-12-02T06:00:00Z`,
	}, {
		// The preview's own shape for a bot funded by a Claude forfait
		// alone: the candidate's kind is claude_code, the provider it funds
		// anthropic.
		name: "an OAuth forfait funds the provider its kind serves",
		preview: runview.CredentialPreview{
			Providers:  []string{"anthropic"},
			Candidates: []runview.CredentialPreviewCandidate{{ID: "f", Tier: "user", Source: "oauth", Wire: "anthropic", Provider: "claude_code", FundsProvider: "anthropic", Label: "claude_code subscription", Selected: true}},
		},
		state: botsetup.StateOK, label: "claude_code subscription", summaryIn: `claude_code "claude_code subscription"`,
	}, {
		name: "an exhausted forfait next to a key for another provider",
		preview: runview.CredentialPreview{
			Providers: []string{"anthropic"},
			Candidates: []runview.CredentialPreviewCandidate{
				{ID: "o", Wire: "openai", Provider: "openai", FundsProvider: "openai", Label: "oai", Tier: "team", Selected: true},
				{ID: "f", Tier: "user", Source: "oauth", Wire: "anthropic", Provider: "claude_code", FundsProvider: "anthropic", Label: "forfait", Selected: true, ReopensAt: &reopens},
			},
		},
		state: botsetup.StateAttention, label: "forfait", summaryIn: `claude_code "forfait" exhausted until 2026-12-02T06:00:00Z`,
	}, {
		name: "a pool OAuth entry funds the provider its kind serves",
		preview: runview.CredentialPreview{
			Providers:  []string{"anthropic"},
			Candidates: []runview.CredentialPreviewCandidate{{ID: "p", Tier: "pool", Source: "oauth", Wire: "anthropic", Provider: "claude_code", FundsProvider: "anthropic", Label: "Shared pool credential", Selected: true}},
		},
		state: botsetup.StateOK, label: "Shared pool credential", summaryIn: `"Shared pool credential"`,
	}, {
		// A forfait under the untrusted posture funds nothing: the preview
		// selects it and stamps no provider.
		name: "a selected candidate that funds nothing does not speak",
		preview: runview.CredentialPreview{
			Providers:  []string{"anthropic"},
			Unfunded:   []string{"anthropic"},
			Candidates: []runview.CredentialPreviewCandidate{{ID: "f", Tier: "user", Source: "oauth", Wire: "anthropic", Provider: "claude_code", Label: "forfait", Selected: true}},
		},
		state: botsetup.StateAttention, summaryIn: "No credential found",
	}}
	for _, tc := range cases {
		var out botsetup.FundingStep
		projectFunding(&out, tc.preview)
		if out.State != tc.state || out.CredentialLabel != tc.label || !strings.Contains(out.Summary, tc.summaryIn) {
			t.Errorf("%s: funding = %+v, want %s labelled %q naming %q", tc.name, out, tc.state, tc.label, tc.summaryIn)
		}
	}
}

// A name a webhook's secret override pins — a GitLab project-token
// connection's forge_token is pinned there and nowhere else — is bound for
// that webhook's deliveries, as the launch resolver binds it; never unbound.
func TestBotSetup_AWebhookSecretOverrideBindsTheNameForItsDeliveries(t *testing.T) {
	f := newBotSetupFixture(t)
	ctx := store.WithTenant(context.Background(), "t1")
	if _, err := f.s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: "forgebot", Files: map[string]string{
		botsource.MainBotFile: "secrets:\n  forge_token:\n    as: file\n\n" + testBotMain,
		bundle.ManifestFile:   "name: forgebot\ndescription: d\ninvocations:\n  - kind: command\n    command: { name: fixit, scope: any }\n",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := f.gens.Create(ctx, secrets.GenericSecret{ID: "managed-proj-tok", ScopeTeamID: "t1", Name: "forge-gitlab-acme-api-project-bot"}); err != nil {
		t.Fatal(err)
	}
	cfg := webhooks.Config{ID: "w-prov", TenantID: "t1", Name: "gitlab acme/api", Enabled: true, BotIDs: []string{"forgebot"}, DefaultBotID: "forgebot",
		ProjectAllowlist: []string{"acme/api"}, SecretOverrides: map[string]string{"forge_token": "managed-proj-tok"}, ProvisionedBy: "forge:c1"}
	if err := f.hooks.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	res, _, err := secrets.ResolveGenericWithBindingsReport(ctx, f.gens, f.binds, "t1", webhookActor(cfg.ID), "forgebot", []string{"forge_token"}, cfg.SecretOverrides, nil, nil)
	if err != nil || res["forge_token"].SourceScope != "webhook-override" {
		t.Fatalf("the launch resolver = %+v, %v; want forge_token from the webhook override — the premise", res, err)
	}
	got, _ := f.setup(t, f.viewer, "forgebot")
	want := []botsetup.SetupBoundSecret{{Name: "forge_token", SecretName: "forge-gitlab-acme-api-project-bot", WebhookID: "w-prov", WebhookName: "gitlab acme/api"}}
	if len(got.Secrets.Unbound) != 0 || !slices.Equal(got.Secrets.Bound, want) {
		t.Errorf("secrets = %+v, want forge_token bound for the deliveries of w-prov", got.Secrets)
	}
	// Bound for that webhook's deliveries alone, as a personal-only name is
	// bound for its owner's launches alone: attention, naming the webhook.
	if got.Secrets.State != botsetup.StateAttention || got.Secrets.Summary != "1 secret is bound only for deliveries of webhook gitlab acme/api" {
		t.Errorf("secrets status = %+v, want attention naming the webhook", got.Secrets.Status)
	}
	wantOverride := []botsetup.SetupSecretOverride{{Name: "forge_token", SecretName: "forge-gitlab-acme-api-project-bot", WebhookID: "w-prov", WebhookName: "gitlab acme/api"}}
	if !slices.Equal(got.Secrets.Overrides, wantOverride) {
		t.Errorf("overrides = %+v, want the webhook's override listed", got.Secrets.Overrides)
	}
}

// A binding counts only when it points at a team secret of this team, the
// launch resolver's rule: a binding to the caller's personal secret is
// dropped by the launch, so it dangles, with its id.
func TestBotSetup_ABindingToAPersonalSecretDangles(t *testing.T) {
	f := newBotSetupFixture(t)
	ctx := store.WithTenant(context.Background(), "t1")
	if _, err := f.s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: "pbot", Files: map[string]string{
		botsource.MainBotFile: "secrets:\n  api_key:\n    as: file\n\n" + testBotMain,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := f.gens.Create(ctx, secrets.GenericSecret{ID: "mine", ScopeTeamID: "t1", ScopeUserID: f.viewer.UserID, Name: "my-personal-key"}); err != nil {
		t.Fatal(err)
	}
	if err := f.binds.Create(ctx, secrets.BotSecretBinding{ID: "legacy", TenantID: "t1", BotID: "pbot", SecretID: "mine", SecretNameForWorkflow: "api_key"}); err != nil {
		t.Fatal(err)
	}
	res, _, err := secrets.ResolveGenericWithBindingsReport(ctx, f.gens, f.binds, "t1", f.viewer.UserID, "pbot", []string{"api_key"}, nil, nil, nil)
	if _, ok := res["api_key"]; ok || err != nil {
		t.Fatalf("the launch resolver resolved api_key (%v) — the premise is that it drops the binding", err)
	}
	got, _ := f.setup(t, f.viewer, "pbot")
	if got.Secrets.State != botsetup.StateMissing || !slices.Equal(got.Secrets.Unbound, []string{"api_key"}) {
		t.Errorf("secrets = %+v, want api_key unbound and missing", got.Secrets)
	}
	if want := []botsetup.SetupDanglingBinding{{Name: "api_key", BindingID: "legacy"}}; !slices.Equal(got.Secrets.DanglingBindings, want) || !slices.Equal(got.Secrets.Dangling, []string{"api_key"}) {
		t.Errorf("dangling = %v / %+v, want the binding named with its id", got.Secrets.Dangling, got.Secrets.DanglingBindings)
	}
}

// Only an ENABLED webhook's override binds a name: a disabled webhook
// delivers nothing, so a name only its override resolves is unbound.
func TestBotSetup_ADisabledWebhooksOverrideBindsNothing(t *testing.T) {
	t.Parallel()
	visible := []secrets.GenericSecret{{ID: "sec-1", Name: "deploy_key_prod", ScopeTeamID: "t1"}}
	hook := webhooks.Config{ID: "wh-1", Name: "gitlab-acme", BotIDs: []string{"deployer"}, SecretOverrides: map[string]string{"deploy_key": "sec-1"}}

	out := botsetup.SecretsStep{Required: []string{"deploy_key"}}
	st := secretsStatus(out, matchSecrets(&out, visible, nil, launchOverridesOf([]webhooks.Config{hook}, nil), nil, "t1", "u1"))
	if st.State != botsetup.StateMissing || !slices.Equal(out.Unbound, []string{"deploy_key"}) || len(out.Overrides) != 0 {
		t.Errorf("a disabled webhook's override: status %+v, unbound %v, overrides %+v; want missing, deploy_key unbound, no override", st, out.Unbound, out.Overrides)
	}

	hook.Enabled = true
	out = botsetup.SecretsStep{Required: []string{"deploy_key"}}
	st = secretsStatus(out, matchSecrets(&out, visible, nil, launchOverridesOf([]webhooks.Config{hook}, nil), nil, "t1", "u1"))
	if st.State != botsetup.StateAttention || st.Summary != "1 secret is bound only for deliveries of webhook gitlab-acme" || len(out.Unbound) != 0 {
		t.Errorf("an enabled webhook's override: status %+v, unbound %v; want attention naming gitlab-acme", st, out.Unbound)
	}
}

// A binding to a secret that still exists but is not a team secret of this
// team — the caller's personal secret — is not "a deleted secret": the
// summary says what is true of every dangling binding.
func TestBotSetup_TheDanglingSummarySaysWhatIsTrue(t *testing.T) {
	t.Parallel()
	visible := []secrets.GenericSecret{{ID: "p1", Name: "tok", ScopeTeamID: "t1", ScopeUserID: "u1"}, {ID: "t1s", Name: "tok", ScopeTeamID: "t1"}}
	bindings := []secrets.BotSecretBinding{{ID: "b1", SecretID: "p1", SecretNameForWorkflow: "tok"}}
	out := botsetup.SecretsStep{Required: []string{"tok"}}
	st := secretsStatus(out, matchSecrets(&out, visible, bindings, nil, nil, "t1", "u1"))
	if st.State != botsetup.StateAttention || st.Summary != "1 binding names no team secret of this team — the launch drops it" {
		t.Errorf("status = %+v, want attention saying the binding names no team secret of this team", st)
	}
}

// A stored row Materialize refuses — a path past the bounds a row stored
// before them carries, written here around Validate as such a row was — is
// never silent: the bots list carries it as a diagnostic with its reason, and
// the setup source step shows that reason.
func TestBotSetup_AnUnmaterializableRowSurfacesItsReason(t *testing.T) {
	s, _, _ := newBotSourceTestServer(t)
	deep := botsource.BotSource{TenantID: "t1", Slug: "deep", Files: map[string]string{botsource.MainBotFile: testBotMain, strings.Repeat("d/", 16) + "x.md": "x\n"}}
	good := botsource.BotSource{TenantID: "t1", Slug: "good", Files: map[string]string{botsource.MainBotFile: testBotMain}}
	if err := deep.Validate(); err == nil {
		t.Fatal("the deep row passes Validate — the premise is a row stored before the bound")
	}
	entries, diags := s.materializeBotEntriesWithDiagnostics([]botsource.BotSource{good, deep})
	if len(entries) != 1 || entries[0].Name != "good" {
		t.Fatalf("entries = %+v, want good alone", entries)
	}
	if len(diags) != 1 || diags[0].Path != "deep" || diags[0].Kind != botregistry.DiscoveryErrorBundle || !strings.Contains(diags[0].Error, "(MaxPathSegments)") {
		t.Fatalf("diagnostics = %+v, want deep listed with its path-bound reason", diags)
	}
	if _, err := s.storedLaunchBot(deep, "tenant"); err == nil || !strings.Contains(err.Error(), "(MaxPathSegments)") {
		t.Fatalf("storedLaunchBot = %v, want the launch refused with the path-bound reason", err)
	}
	src := sourceStep(s.setupBotOfRow(deep), true)
	if src.State != botsetup.StateAttention || !strings.Contains(src.SchemaError, "(MaxPathSegments)") {
		t.Fatalf("source step = %+v, want attention carrying the path-bound reason", src)
	}
}

// A per-repository-bot integration serving the bot: its provisioned webhook
// overrides forge_token with the repository's minted credential, and a launch
// on that repository — repo-targeted, or a repo-bound schedule's tick — pins
// the same credential (forge.Orchestrator.ManagedSecretFor). The name is bound
// for the bot's repository launches and does not lower the step. Any other
// name only that webhook overrides stays bound for its deliveries alone, and
// an integration whose enable minted no bot pins nothing.
func TestBotSetup_ARepositoryLaunchPinsTheForgeTokenItsWebhookOverrides(t *testing.T) {
	f := newBotSetupFixture(t)
	ctx := store.WithTenant(context.Background(), "t1")
	if _, err := f.s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: "forgebot", Files: map[string]string{
		botsource.MainBotFile: "secrets:\n  forge_token:\n    as: file\n  deploy_key:\n    as: file\n\n" + testBotMain,
		bundle.ManifestFile:   "name: forgebot\ndescription: d\ninvocations:\n  - kind: command\n    command: { name: fixit, scope: any }\n",
	}}); err != nil {
		t.Fatal(err)
	}
	for _, sec := range []secrets.GenericSecret{
		{ID: "managed-proj-tok", ScopeTeamID: "t1", Name: "forge-gitlab-acme-api-project-bot"},
		{ID: "deploy-sec", ScopeTeamID: "t1", Name: "deploy-key-prod"},
	} {
		if err := f.gens.Create(ctx, sec); err != nil {
			t.Fatal(err)
		}
	}
	conn := connection.ForgeConnection{ID: "c1", TenantID: "t1", Provider: connection.ProviderGitLab, BotIdentity: connection.BotIdentityProjectToken, Status: connection.StatusActive}
	if err := f.conns.Create(ctx, conn); err != nil {
		t.Fatal(err)
	}
	ri := forge.RepoIntegration{ID: "ri-api", TenantID: "t1", ConnectionID: "c1", Provider: forge.ProviderGitLab, RepoFullName: "acme/api", BotIDs: []string{"forgebot"}, WebhookID: "w-prov"}
	if err := f.ints.Create(ctx, ri); err != nil {
		t.Fatal(err)
	}
	cfg := webhooks.Config{ID: "w-prov", TenantID: "t1", Name: "gitlab acme/api", Enabled: true, BotIDs: []string{"forgebot"}, DefaultBotID: "forgebot",
		ProjectAllowlist: []string{"acme/api"}, SecretOverrides: map[string]string{"forge_token": "managed-proj-tok", "deploy_key": "deploy-sec"}, ProvisionedBy: "forge:c1"}
	if err := f.hooks.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	orch := &forge.Orchestrator{Integrations: f.ints}

	// No minted bot: the repository launch is refused, so only the webhook
	// binds forge_token.
	if _, err := orch.ManagedSecretFor(ctx, &conn, "acme/api", "u1"); !errors.Is(err, forge.ErrRepoNotEnabled) {
		t.Fatalf("ManagedSecretFor without a minted bot = %v, want ErrRepoNotEnabled — the premise", err)
	}
	got, _ := f.setup(t, f.viewer, "forgebot")
	if got.Secrets.State != botsetup.StateAttention || got.Secrets.Summary != "2 secrets are bound only for deliveries of webhook gitlab acme/api" {
		t.Fatalf("secrets without a minted bot = %+v, want both names bound for the webhook's deliveries alone", got.Secrets.Status)
	}

	ri.ProjectBot = &forge.ProjectBot{}
	ri.ManagedSecretID = "managed-proj-tok"
	if err := f.ints.Update(ctx, ri); err != nil {
		t.Fatal(err)
	}
	secID, err := orch.ManagedSecretFor(ctx, &conn, "acme/api", "u1")
	if err != nil || secID != "managed-proj-tok" {
		t.Fatalf("ManagedSecretFor = %q, %v; want the repository's minted credential — the premise", secID, err)
	}
	got, _ = f.setup(t, f.viewer, "forgebot")
	if got.Secrets.State != botsetup.StateAttention || got.Secrets.Summary != "1 secret is bound only for deliveries of webhook gitlab acme/api" {
		t.Errorf("secrets status = %+v, want deploy_key alone bound for the webhook's deliveries", got.Secrets.Status)
	}
	want := []botsetup.SetupBoundSecret{
		{Name: "deploy_key", SecretName: "deploy-key-prod", WebhookID: "w-prov", WebhookName: "gitlab acme/api"},
		{Name: "forge_token", SecretName: "forge-gitlab-acme-api-project-bot", RepoIntegrationID: "ri-api", RepoFullName: "acme/api"},
	}
	if len(got.Secrets.Unbound) != 0 || !slices.Equal(got.Secrets.Bound, want) {
		t.Errorf("bound = %+v, want forge_token pinned by the repository launch and deploy_key by the webhook", got.Secrets.Bound)
	}

	// The webhook's override of deploy_key gone, forge_token alone is
	// declared bound by the repository launch: ok.
	cfg.SecretOverrides = map[string]string{"forge_token": "managed-proj-tok"}
	if err := f.hooks.Update(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := f.gens.Create(ctx, secrets.GenericSecret{ID: "team-deploy", ScopeTeamID: "t1", Name: "deploy_key"}); err != nil {
		t.Fatal(err)
	}
	got, _ = f.setup(t, f.viewer, "forgebot")
	if got.Secrets.State != botsetup.StateOK {
		t.Errorf("secrets status = %+v, want ok: every launch on the repository pins forge_token", got.Secrets.Status)
	}
}

// An enabled trigger subscription's secret override reaches the launch
// resolver's tier 0 as a webhook's does: the name is bound for that
// subscription's launches alone. A disabled subscription launches nothing.
func TestBotSetup_ASubscriptionOverrideBindsTheNameForItsLaunches(t *testing.T) {
	f := newBotSetupFixture(t)
	ctx := store.WithTenant(context.Background(), "t1")
	if _, err := f.s.botSources.Create(ctx, botsource.BotSource{TenantID: "t1", Slug: "deployer", Files: map[string]string{
		botsource.MainBotFile: "secrets:\n  deploy_key:\n    as: file\n\n" + testBotMain,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := f.gens.Create(ctx, secrets.GenericSecret{ID: "sec-1", ScopeTeamID: "t1", Name: "deploy_key_prod"}); err != nil {
		t.Fatal(err)
	}
	sub := trigger.Subscription{ID: "sub-deploy", TenantID: "t1", BotID: "deployer", Invocation: bundle.InvocationKindSchedule, Enabled: false,
		SecretOverrides: map[string]string{"deploy_key": "sec-1"}}
	if err := f.subs.Create(ctx, sub); err != nil {
		t.Fatal(err)
	}
	res, _, err := secrets.ResolveGenericWithBindingsReport(ctx, f.gens, f.binds, "t1", "", "deployer", []string{"deploy_key"}, sub.SecretOverrides, nil, nil)
	if err != nil || res["deploy_key"].SourceScope != "webhook-override" {
		t.Fatalf("the launch resolver = %+v, %v; want deploy_key from the subscription's override — the premise", res, err)
	}
	got, _ := f.setup(t, f.viewer, "deployer")
	if got.Secrets.State != botsetup.StateMissing || !slices.Equal(got.Secrets.Unbound, []string{"deploy_key"}) {
		t.Errorf("a disabled subscription's override: secrets = %+v, want deploy_key unbound", got.Secrets)
	}

	sub.Enabled = true
	if err := f.subs.Update(ctx, sub); err != nil {
		t.Fatal(err)
	}
	got, _ = f.setup(t, f.viewer, "deployer")
	if got.Secrets.State != botsetup.StateAttention || got.Secrets.Summary != "1 secret is bound only for launches of subscription sub-deploy" {
		t.Errorf("secrets status = %+v, want attention naming the subscription", got.Secrets.Status)
	}
	if want := []botsetup.SetupBoundSecret{{Name: "deploy_key", SecretName: "deploy_key_prod", SubscriptionID: "sub-deploy"}}; !slices.Equal(got.Secrets.Bound, want) {
		t.Errorf("bound = %+v, want deploy_key bound for the subscription's launches", got.Secrets.Bound)
	}
	if want := []botsetup.SetupSecretOverride{{Name: "deploy_key", SecretName: "deploy_key_prod", SubscriptionID: "sub-deploy"}}; !slices.Equal(got.Secrets.Overrides, want) {
		t.Errorf("overrides = %+v, want the subscription's override listed", got.Secrets.Overrides)
	}
}
