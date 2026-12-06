package server

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Values are launch declarations, not secret bindings or a past run snapshot.
// A missing value is deliberately different from an explicit empty override.
type workspaceSetting struct {
	Name      string  `json:"name"`
	Value     *string `json:"value,omitempty"`
	Inherited *string `json:"inherited,omitempty"`
	Override  *string `json:"override,omitempty"`
	Source    string  `json:"source"`
}

type workspaceConfiguration struct {
	TeamID           string                     `json:"team_id"`
	Bot              string                     `json:"bot"`
	Target           string                     `json:"target"`
	Source           string                     `json:"source"`
	ObservedAt       time.Time                  `json:"observed_at"`
	WebhookEnabled   *bool                      `json:"webhook_enabled,omitempty"`
	SourceVersion    int64                      `json:"source_version,omitempty"`
	CanManage        bool                       `json:"can_manage"`
	DefaultsVisible  bool                       `json:"defaults_visible"`
	Settings         []workspaceSetting         `json:"settings"`
	Routing          *store.RunLLMRoutePolicy   `json:"routing,omitempty"`
	InheritedRouting *store.RunLLMRoutePolicy   `json:"inherited_routing,omitempty"`
	Pool             *store.RunPoolAttachment   `json:"pool,omitempty"`
	Funding          *runview.CredentialPreview `json:"funding,omitempty"`
	FundingNotice    string                     `json:"funding_notice,omitempty"`
	Notices          []string                   `json:"notices"`
}

func (s *Server) handleBotWorkspaceConfiguration(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	team := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, team) {
		s.httpErrorFor(w, r, http.StatusForbidden, "team viewer required")
		return
	}
	ctx := teamPathTenantCtx(r)
	bot, found, err := s.resolveSetupBot(ctx, team, r.PathValue("bot_id"))
	if err != nil {
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "bot context unavailable")
		return
	}
	if !found {
		s.httpErrorFor(w, r, http.StatusNotFound, "bot context not found")
		return
	}
	target := r.URL.Query().Get("target")
	if target == "" {
		target = "all"
	}
	_, selected, status, err := s.workspaceInstallations(ctx, team, bot.entry.Name, target)
	if err != nil {
		s.httpErrorFor(w, r, status, "%s", err)
		return
	}
	source := r.URL.Query().Get("source")
	if source == "" {
		source = "webhook"
	}
	if source != "webhook" && source != "issue" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "source must be webhook or issue")
		return
	}
	out := workspaceConfiguration{TeamID: team, Bot: bot.entry.Name, Target: target, Source: source, ObservedAt: time.Now().UTC(), CanManage: s.canManageTeam(ctx, id, team), DefaultsVisible: s.canEditBots(ctx, id, team), Settings: []workspaceSetting{}, Notices: []string{}}
	if selected == nil {
		out.FundingNotice = "Select a repository installation to preview its webhook funding. A personal preview is not a schedule preview."
		out.Notices = append(out.Notices, "Bot-wide settings are shared across contexts. Schedule-specific values and funding remain on the schedule's own surface.")
		s.writeJSONFor(w, r, out)
		return
	}
	if source == "issue" {
		// Spine and legacy issue lanes differ from the PR/command webhook lane.
		// Show the declaration's actual scope, never fold it through the wrong lane.
		for name, value := range selected.BotTriggers[bot.entry.Name].LaunchVars {
			out.Settings = append(out.Settings, workspaceSetting{Name: name, Override: &value, Source: "issue declaration"})
		}
		slices.SortFunc(out.Settings, func(a, b workspaceSetting) int { return strings.Compare(a.Name, b.Name) })
		out.Notices = append(out.Notices, "Stored issue-trigger overrides for this bot only. These are declarations, not effective values: the active subscription and invocation also participate.")
		out.FundingNotice = "Issue-lane funding preview is unavailable. Webhook or personal funding is not substituted."
		s.writeJSONFor(w, r, out)
		return
	}
	if s.webhookConfigs == nil {
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "installation webhook context unavailable")
		return
	}
	cfg, err := s.readWebhookForTenant(ctx, team, selected.WebhookID)
	// Legacy active webhooks predate the reverse authority marker, as in
	// webhookLiveness. The selected installation still names this exact config;
	// a present marker must agree. Reading never migrates or re-provisions it.
	authorityMatches := cfg.ProvisionIntegrationID == "" || cfg.ProvisionIntegrationID == selected.ID
	if err != nil || selected.WebhookID == "" || cfg.ID != selected.WebhookID || !authorityMatches || cfg.ProvisionFrozen || !cfg.AllowsBot(bot.entry.Name) || len(cfg.ProjectAllowlist) != 1 || strings.TrimSpace(cfg.ProjectAllowlist[0]) != selected.RepoFullName {
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "installation webhook context unavailable")
		return
	}
	out.WebhookEnabled = &cfg.Enabled
	out.SourceVersion = cfg.Version
	// Only the exact installation's retained, tenant-checked webhook is read.
	// It is the launch's source of truth; provisioning declarations can lag it.
	if !maps.Equal(selected.LaunchVars, cfg.OperatorLaunchVars) {
		out.Notices = append(out.Notices, "Saved installation overrides differ from the webhook's current projection. Values below describe the webhook; review installation settings before editing.")
	}
	trust := store.RunTrustDefault
	if cfg.ForkLane {
		trust = store.RunTrustFork
	}
	values := applyWebhookVarLayers(map[string]string{}, cfg, trust)
	names := map[string]bool{}
	for name := range cfg.OperatorLaunchVars {
		names[name] = true
	}
	if out.DefaultsVisible {
		for name := range cfg.LaunchVars {
			names[name] = true
		}
	}
	for name := range names {
		row := workspaceSetting{Name: name, Source: "inherited webhook default"}
		if value, ok := cfg.LaunchVars[name]; ok && out.DefaultsVisible {
			row.Inherited = &value
		}
		if value, ok := cfg.OperatorLaunchVars[name]; ok {
			row.Override = &value
			row.Source = "installation override"
		}
		if value, ok := values[name]; ok && (out.DefaultsVisible || row.Override != nil) {
			row.Value = &value
		}
		if !trust.Trusted() {
			row.Source = "withheld for fork launch"
		}
		out.Settings = append(out.Settings, row)
	}
	slices.SortFunc(out.Settings, func(a, b workspaceSetting) int { return strings.Compare(a.Name, b.Name) })
	out.Notices = append(out.Notices, "Configured webhook values before delivery-specific inputs and workflow default evaluation. Installation overrides affect every bot sharing this installation. PR/command invocations may add their own context; issue and schedule lanes are separate.")
	out.InheritedRouting, err = s.resolveRunLLMRoutePolicy(ctx, team, bot.entry.Name)
	if err != nil {
		out.Notices = append(out.Notices, "Inherited routing could not be resolved.")
	}
	out.Routing, err = s.resolveRunLLMRoutePolicy(ctx, team, bot.entry.Name, llmroute.Layer{Source: llmroute.SourceWebhook, Policy: cfg.RoutingPolicy()})
	if err != nil {
		out.Notices = append(out.Notices, "Effective webhook routing could not be resolved; no fallback policy is presented.")
	}
	routingReady := err == nil
	out.Pool, err = s.resolveRunPoolAttachment(ctx, team, bot.entry.Name, poolLayersOf(&cfg)...)
	if err != nil {
		out.Notices = append(out.Notices, "Pool attachment could not be resolved.")
	}
	if !routingReady || err != nil {
		out.FundingNotice = "Funding preview is unavailable because routing or pool attachment could not be resolved."
		s.writeJSONFor(w, r, out)
		return
	}
	preview, _, err := s.previewCredentialsWithObservation(ctx, id, team, runview.CredentialPreviewRequest{BotID: bot.entry.Name, Source: runview.CredentialPreviewSource{Kind: "webhook", ID: cfg.ID}}, &credentialPreviewObservation{Webhook: cfg, Routing: out.Routing, Pool: out.Pool})
	if err != nil {
		out.FundingNotice = "Funding preview is unavailable for this webhook. No credential selection is inferred."
	} else {
		out.Funding = &preview
	}
	s.writeJSONFor(w, r, out)
}
