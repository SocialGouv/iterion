package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/credpool"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

func workspaceConfigGet(t *testing.T, f *botSetupFixture, id auth.Identity, query string) (workspaceConfiguration, int, string) {
	t.Helper()
	w := f.get(t, id, "/api/teams/t1/bots/reviewer/workspace/configuration?"+query, map[string]string{"id": "t1", "bot_id": "reviewer"}, f.s.handleBotWorkspaceConfiguration)
	var out workspaceConfiguration
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out, w.Code, w.Body.String()
}

func configurationFixture(t *testing.T) (*botSetupFixture, *credentialPreviewPublisher) {
	t.Helper()
	f := newBotSetupFixture(t)
	seedTeamMember(t, f.s, t.Context(), "workspace-admin", identity.RoleAdmin)
	for _, item := range []struct{ id, repo string }{{"one", "org/one"}, {"two", "org/two"}} {
		f.integrate(t, "t1", item.id, "conn-"+item.id, item.repo, "reviewer")
		cfg := webhooks.Config{ID: "wh-" + item.id, TenantID: "t1", ProvisionIntegrationID: item.id, ProjectAllowlist: []string{item.repo}, BotIDs: []string{"reviewer"}, Enabled: true, TokenLast4: "NEVER-EXPOSE-SUFFIX", LaunchVars: map[string]string{"mode": "private-default", "inherited_only": "private-source-value"}, OperatorLaunchVars: map[string]string{"mode": item.id, "empty": ""}, KeyOverrides: map[string]string{"openai": "pin-" + item.id}}
		if err := f.hooks.Create(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pub := &credentialPreviewPublisher{}
	f.s.runs = newTestRunviewService(t, "", runview.WithStore(rs), runview.WithLaunchPublisher(pub))
	return f, pub
}

func TestWorkspaceConfiguration_ExactSourceAndPermissionProjection(t *testing.T) {
	f, pub := configurationFixture(t)
	admin := auth.Identity{UserID: "workspace-admin", TeamID: "t1", Role: identity.RoleAdmin}
	out, code, body := workspaceConfigGet(t, f, admin, "target=one")
	if code != 200 || !out.DefaultsVisible || len(out.Settings) != 3 {
		t.Fatalf("configuration %d: %s", code, body)
	}
	rows := map[string]workspaceSetting{}
	for _, r := range out.Settings {
		rows[r.Name] = r
	}
	if rows["mode"].Value == nil || *rows["mode"].Value != "one" || *rows["mode"].Inherited != "private-default" || rows["empty"].Override == nil || *rows["empty"].Override != "" {
		t.Fatal("wrong inheritance or empty override semantics")
	}
	if out.Funding == nil || pub.preview.OwnerID != "webhook:wh-one" || pub.preview.Launch.KeyOverrides["openai"] != "pin-one" {
		t.Fatal("funding lost exact webhook identity")
	}
	want := applyWebhookVarLayers(map[string]string{}, mustConfig(t, f, "wh-one"), store.RunTrustDefault)
	if !reflect.DeepEqual(pub.preview.Launch.Vars, want) {
		t.Fatal("settings and funding use different launch layers")
	}
	if strings.Contains(body, "NEVER-EXPOSE") || strings.Contains(body, "pin-one") {
		t.Fatal("raw config or key pin escaped projection")
	}
	viewer, code, body := workspaceConfigGet(t, f, f.viewer, "target=two")
	if code != 200 || viewer.DefaultsVisible || viewer.CanManage || len(viewer.Settings) != 2 || strings.Contains(body, "private-source-value") || strings.Contains(body, "private-default") {
		t.Fatalf("source permissions lost: %d", code)
	}
	if pub.preview.OwnerID != "webhook:wh-two" || pub.preview.Launch.KeyOverrides["openai"] != "pin-two" {
		t.Fatal("cross-installation funding")
	}
}

func mustConfig(t *testing.T, f *botSetupFixture, id string) webhooks.Config {
	t.Helper()
	c, err := f.hooks.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestWorkspaceConfiguration_LegacyAuthorityUsesExactInstallationWithoutWriting(t *testing.T) {
	f, pub := configurationFixture(t)
	cfg := mustConfig(t, f, "wh-one")
	cfg.ProvisionIntegrationID = ""
	if err := f.hooks.Update(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	before := mustConfig(t, f, "wh-one")
	if status, _ := f.s.webhookLiveness(t.Context(), before); status != 0 {
		t.Fatalf("fixture is not a live legacy webhook: %d", status)
	}
	out, code, body := workspaceConfigGet(t, f, f.viewer, "target=one")
	if code != 200 || out.Target != "one" || out.Funding == nil || out.SourceVersion != before.Version {
		t.Fatalf("legacy observation %d: %s", code, body)
	}
	if pub.preview.OwnerID != "webhook:wh-one" || pub.preview.Launch.KeyOverrides["openai"] != "pin-one" || pub.preview.Launch.Vars["mode"] != "one" {
		t.Fatal("legacy observation lost exact installation settings or funding")
	}
	if !reflect.DeepEqual(before, mustConfig(t, f, "wh-one")) {
		t.Fatal("reading configuration mutated the legacy webhook")
	}
	if strings.Contains(body, "NEVER-EXPOSE") || strings.Contains(body, "pin-one") || strings.Contains(body, "private-default") {
		t.Fatal("legacy observation bypassed credential or authoring projection")
	}
}

type workspaceWrongIDConfig struct{ webhooks.ConfigStore }

func (s workspaceWrongIDConfig) Get(ctx context.Context, id string) (webhooks.Config, error) {
	cfg, err := s.ConfigStore.Get(ctx, id)
	cfg.ID = "different-id"
	return cfg, err
}

func TestWorkspaceConfiguration_LegacyRejectsWrongReadIdentity(t *testing.T) {
	f, pub := configurationFixture(t)
	cfg := mustConfig(t, f, "wh-one")
	cfg.ProvisionIntegrationID = ""
	if err := f.hooks.Update(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	f.s.webhookConfigs = workspaceWrongIDConfig{f.hooks}
	if _, code, _ := workspaceConfigGet(t, f, f.viewer, "target=one"); code != 503 {
		t.Fatalf("wrong read identity accepted: HTTP%d", code)
	}
	if pub.preview.OwnerID != "" {
		t.Fatal("funding evaluated wrong read identity")
	}
}

func TestWorkspaceConfiguration_RefusesStaleEpochForeignAndNonViewer(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "bound"
		if legacy {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				mutate func(*webhooks.Config)
			}{
				{"frozen", func(c *webhooks.Config) { c.ProvisionFrozen = true }},
				{"wrong epoch", func(c *webhooks.Config) { c.ProvisionIntegrationID = "two" }},
				{"foreign", func(c *webhooks.Config) { c.TenantID = "t2" }},
				{"different repo", func(c *webhooks.Config) { c.ProjectAllowlist = []string{"org/two"} }},
				{"multiple repos", func(c *webhooks.Config) { c.ProjectAllowlist = []string{"org/one", "org/two"} }},
				{"wildcard repo", func(c *webhooks.Config) { c.ProjectAllowlist = []string{"org/*"} }},
				{"different bot", func(c *webhooks.Config) { c.BotIDs = []string{"other"} }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f, pub := configurationFixture(t)
					c := mustConfig(t, f, "wh-one")
					if legacy {
						c.ProvisionIntegrationID = ""
					}
					tc.mutate(&c)
					if err := f.hooks.Update(t.Context(), c); err != nil {
						t.Fatal(err)
					}
					if _, code, _ := workspaceConfigGet(t, f, f.viewer, "target=one"); code != 503 {
						t.Fatalf("bad context=%d", code)
					}
					if pub.preview.OwnerID != "" {
						t.Fatal("funding evaluated unauthorized context")
					}
				})
			}
		})
	}
	f, _ := configurationFixture(t)
	for _, id := range []auth.Identity{{UserID: "stranger", TeamID: "t9", Role: identity.RoleViewer}, {UserID: "curator", TeamID: "t1", Role: identity.RoleConfigEditor}} {
		if _, code, _ := workspaceConfigGet(t, f, id, "target=one"); code != 403 {
			t.Fatalf("unauthorized=%d", code)
		}
	}
	if _, code, _ := workspaceConfigGet(t, f, f.viewer, "target=removed"); code != 404 {
		t.Fatalf("stale installation=%d", code)
	}
}

func TestWorkspaceConfiguration_IssueNoRepositoryAndForkAreNotPersonalPreview(t *testing.T) {
	f, pub := configurationFixture(t)
	row, err := f.ints.Get(t.Context(), "one")
	if err != nil {
		t.Fatal(err)
	}
	row.BotTriggers = map[string]forge.BotTrigger{"reviewer": {LaunchVars: map[string]string{"mode": "issue-only"}}, "other": {LaunchVars: map[string]string{"hidden": "other-bot"}}}
	if err := f.ints.Update(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	out, code, body := workspaceConfigGet(t, f, f.viewer, "target=one&source=issue")
	if code != 200 || len(out.Settings) != 1 || *out.Settings[0].Override != "issue-only" || out.Settings[0].Value != nil || out.Funding != nil || out.FundingNotice == "" || strings.Contains(body, "other-bot") {
		t.Fatal("issue declaration presented as wrong effective lane")
	}
	if pub.preview.OwnerID != "" {
		t.Fatal("issue substituted webhook/personal funding")
	}
	out, code, _ = workspaceConfigGet(t, f, f.viewer, "target=none")
	if code != 200 || out.Target != "none" || out.Funding != nil || out.FundingNotice == "" {
		t.Fatal("no-repo funding invented")
	}
	c := mustConfig(t, f, "wh-one")
	c.ForkLane = true
	if err := f.hooks.Update(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	out, code, _ = workspaceConfigGet(t, f, auth.Identity{UserID: "workspace-admin", TeamID: "t1", Role: identity.RoleAdmin}, "target=one")
	if code != 200 {
		t.Fatal(code)
	}
	for _, r := range out.Settings {
		if r.Value != nil || r.Source != "withheld for fork launch" {
			t.Fatal("fork applied repository vars")
		}
	}
}

type changingWorkspaceConfig struct {
	webhooks.ConfigStore
	reads  int
	change func(*webhooks.Config)
}

func (s *changingWorkspaceConfig) Get(ctx context.Context, id string) (webhooks.Config, error) {
	cfg, err := s.ConfigStore.Get(ctx, id)
	if err != nil {
		return cfg, err
	}
	s.reads++
	if s.reads >= 2 {
		cfg.Version++
		s.change(&cfg)
	}
	return cfg, nil
}

func TestWorkspaceConfiguration_DoesNotMixWebhookVersions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*webhooks.Config)
	}{
		{"same installation config edit", func(c *webhooks.Config) {
			c.OperatorLaunchVars = map[string]string{"mode": "edited"}
			c.KeyOverrides = map[string]string{"openai": "new-pin"}
		}},
		{"source moves to another installation", func(c *webhooks.Config) {
			c.ProvisionIntegrationID = "two"
			c.ProjectAllowlist = []string{"org/two"}
			c.KeyOverrides = map[string]string{"openai": "pin-two"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, pub := configurationFixture(t)
			changing := &changingWorkspaceConfig{ConfigStore: f.hooks, change: tc.change}
			f.s.webhookConfigs = changing
			out, code, _ := workspaceConfigGet(t, f, f.viewer, "target=one")
			if code != 200 || out.Funding == nil {
				t.Fatalf("expected observation with funding, HTTP%d", code)
			}
			{
				var mode string
				for _, r := range out.Settings {
					if r.Name == "mode" && r.Value != nil {
						mode = *r.Value
					}
				}
				if changing.reads != 1 || pub.preview.Launch.Vars["mode"] != mode || pub.preview.Launch.KeyOverrides["openai"] != "pin-one" {
					t.Fatalf("mixed snapshot accepted: reads=%d settings mode=%q preview mode=%q preview pin=%q", changing.reads, mode, pub.preview.Launch.Vars["mode"], pub.preview.Launch.KeyOverrides["openai"])
				}
			}
		})
	}
}

type changingWorkspaceRouting struct {
	platformcfg.Store[platformcfg.RoutingPolicyRecord]
	reads int
}

func (s *changingWorkspaceRouting) Get(context.Context) (*platformcfg.RoutingPolicyRecord, error) {
	s.reads++
	order := "claw+zai_key"
	if s.reads >= 3 {
		order = "claw+anthropic_key"
	}
	return &platformcfg.RoutingPolicyRecord{Policy: &llmroute.Policy{PairOrder: []string{order}}}, nil
}
func TestWorkspaceConfiguration_FundingUsesDisplayedRouting(t *testing.T) {
	f, pub := configurationFixture(t)
	factory, _ := routingPolicyStores()
	changing := &changingWorkspaceRouting{Store: factory(platformcfg.TeamRoutingPolicyID("t1"))}
	f.s.routingPolicyStoreFor = func(id string) platformcfg.Store[platformcfg.RoutingPolicyRecord] {
		if id == platformcfg.TeamRoutingPolicyID("t1") {
			return changing
		}
		return factory(id)
	}
	out, code, _ := workspaceConfigGet(t, f, f.viewer, "target=one")
	if code != 200 || out.Funding == nil || out.Routing == nil || pub.preview.LLMRoutePolicy == nil {
		t.Fatalf("fixture incomplete HTTP%d", code)
	}
	if !reflect.DeepEqual(out.Routing.PairOrder, pub.preview.LLMRoutePolicy.PairOrder) {
		t.Fatalf("routing drift after %d reads: displayed=%v funded=%v", changing.reads, out.Routing.PairOrder, pub.preview.LLMRoutePolicy.PairOrder)
	}
}

type workspaceUnavailableRouting struct {
	platformcfg.Store[platformcfg.RoutingPolicyRecord]
	reads int
}

func (s *workspaceUnavailableRouting) Get(context.Context) (*platformcfg.RoutingPolicyRecord, error) {
	s.reads++
	return nil, errors.New("synthetic routing outage")
}

type workspaceUnavailablePool struct {
	credpool.AttachmentStore
	reads int
}

func (s *workspaceUnavailablePool) Get(context.Context, string) (credpool.Attachment, error) {
	s.reads++
	return credpool.Attachment{}, errors.New("synthetic pool outage")
}

func TestWorkspaceConfiguration_ResolvedNilDoesNotReresolve(t *testing.T) {
	f, pub := configurationFixture(t)
	cfg := mustConfig(t, f, "wh-one")
	badRoute := &workspaceUnavailableRouting{}
	f.s.routingPolicyStoreFor = func(string) platformcfg.Store[platformcfg.RoutingPolicyRecord] { return badRoute }
	badPool := &workspaceUnavailablePool{}
	f.s.credPool = &credpool.Broker{}
	f.s.credPoolAttachments = badPool
	req := runview.CredentialPreviewRequest{BotID: "reviewer", Source: runview.CredentialPreviewSource{Kind: "webhook", ID: cfg.ID}}
	_, status, err := f.s.previewCredentialsWithObservation(t.Context(), f.viewer, "t1", req, &credentialPreviewObservation{Webhook: cfg})
	if err != nil || status != 200 || pub.preview.OwnerID != "webhook:wh-one" || badRoute.reads != 0 || badPool.reads != 0 || pub.preview.LLMRoutePolicy != nil || pub.preview.PoolAttachment != nil {
		t.Fatalf("resolved nil not preserved: status=%d err=%v routeReads=%d poolReads=%d", status, err, badRoute.reads, badPool.reads)
	}
	// The public path carries no observation and must still consult/fail its real resolver.
	pub.preview = runview.CredentialPreviewSpec{}
	_, status, err = f.s.previewCredentials(t.Context(), f.viewer, "t1", req)
	if err == nil || status != 422 || badRoute.reads != 1 || pub.preview.OwnerID != "" {
		t.Fatalf("public preview bypassed resolution: status=%d err=%v reads=%d", status, err, badRoute.reads)
	}
}

func TestWorkspaceConfiguration_PolicyFailureCannotPublishFunding(t *testing.T) {
	for _, kind := range []string{"routing", "pool"} {
		t.Run(kind, func(t *testing.T) {
			f, pub := configurationFixture(t)
			if kind == "routing" {
				bad := &workspaceUnavailableRouting{}
				f.s.routingPolicyStoreFor = func(string) platformcfg.Store[platformcfg.RoutingPolicyRecord] { return bad }
			} else {
				f.s.credPool = &credpool.Broker{}
				f.s.credPoolAttachments = &workspaceUnavailablePool{}
			}
			out, code, _ := workspaceConfigGet(t, f, f.viewer, "target=one")
			if code != 200 || out.Funding != nil || out.FundingNotice == "" || pub.preview.OwnerID != "" {
				t.Fatalf("failed %s produced funding: HTTP%d", kind, code)
			}
		})
	}
}

func TestWorkspaceConfiguration_ObservationIdentityStillChecked(t *testing.T) {
	for _, foreign := range []string{"tenant", "hook"} {
		t.Run(foreign, func(t *testing.T) {
			f, pub := configurationFixture(t)
			cfg := mustConfig(t, f, "wh-one")
			if foreign == "tenant" {
				cfg.TenantID = "t2"
			} else {
				cfg.ID = "wh-two"
			}
			_, status, err := f.s.previewCredentialsWithObservation(t.Context(), f.viewer, "t1", runview.CredentialPreviewRequest{BotID: "reviewer", Source: runview.CredentialPreviewSource{Kind: "webhook", ID: "wh-one"}}, &credentialPreviewObservation{Webhook: cfg})
			if err == nil || status != 404 || pub.preview.OwnerID != "" {
				t.Fatalf("foreign %s accepted: HTTP%d", foreign, status)
			}
		})
	}
}
