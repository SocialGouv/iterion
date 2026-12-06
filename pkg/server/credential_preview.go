package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/credpool"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	"github.com/SocialGouv/iterion/pkg/reviewtopology"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// personalPreviewWarning is the notice every personal-lane preview carries.
// It describes the preview, not the bot, so the bot setup read model leaves it
// out of the funding step's warnings.
const personalPreviewWarning = "Personal preview uses this bot’s configured model routes, without per-launch Studio or CLI overrides."

func (s *Server) registerCredentialPreviewRoutes() {
	s.mux.Handle("POST /api/teams/{id}/credentials/preview", s.requireAuth(http.HandlerFunc(s.handleCredentialPreview)))
}

// handleCredentialPreview authorizes the target team before resolving any
// source, then derives the exact owner and key pins from that source. Config
// Get is deliberately global, so its tenant must be checked explicitly.
func (s *Server) handleCredentialPreview(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "not a member of this team")
		return
	}
	var req runview.CredentialPreviewRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid credential preview request")
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		httpError(w, http.StatusBadRequest, "invalid credential preview request")
		return
	}
	out, status, err := s.previewCredentials(r.Context(), id, teamID, req)
	if err != nil {
		httpError(w, status, "%s", err.Error())
		return
	}
	writeJSON(w, out)
}

// previewCredentials answers the credentials a launch of req.BotID in teamID
// would spend. The caller has already authorized id on teamID. The returned
// status is the HTTP status a failure maps to; it is meaningful only when the
// error is non-nil.
func (s *Server) previewCredentials(ctx context.Context, id auth.Identity, teamID string, req runview.CredentialPreviewRequest) (runview.CredentialPreview, int, error) {
	return s.previewCredentialsWithObservation(ctx, id, teamID, req, nil)
}

// A workspace observation reuses its authorized webhook and resolved policies.
// This keeps the displayed settings and funding on the same read, even when
// an operator edits the source between resolutions. Nil policies are resolved
// results too. Public previews resolve their own source and policies as before.
type credentialPreviewObservation struct {
	Webhook webhooks.Config
	Routing *store.RunLLMRoutePolicy
	Pool    *store.RunPoolAttachment
}

func (s *Server) previewCredentialsWithObservation(ctx context.Context, id auth.Identity, teamID string, req runview.CredentialPreviewRequest, observation *credentialPreviewObservation) (runview.CredentialPreview, int, error) {
	req.BotID = strings.TrimSpace(req.BotID)
	spec := runview.CredentialPreviewSpec{Context: runview.CredentialPreviewContext{TeamID: teamID, Source: req.Source}, OwnerID: id.UserID}
	// The run-level permission knob rides to the preview's screen, so it
	// answers the launch the caller is about to shape — whose request
	// carries the same field. Unwired, an "off" escape hatch would refuse
	// a legal launch and an intended "deny" would bless one the launch
	// refuses.
	spec.Launch.Permission = strings.TrimSpace(req.Permission)
	// The launch itself 400s an invalid codemode spelling; the preview —
	// the surface that answers for that launch — refuses the same input
	// instead of judging a value the launch will never accept.
	if !ir.ValidCodemode(req.Codemode) {
		return runview.CredentialPreview{}, http.StatusBadRequest, fmt.Errorf("codemode: %q is not a codemode value (on|off, empty inherits the DSL)", req.Codemode)
	}
	// The codemode launch choice rides to the preview's warnings, the same
	// way the permission knob rides to its screen: the preview answers for
	// the launch the caller is about to shape, whose request carries the
	// same field. An unparsable duration refuses the preview with a 400,
	// naming the field — the same contract as the launch's own parse.
	codemodeBounds, err := req.CodemodeBounds.ToBounds()
	if err != nil {
		return runview.CredentialPreview{}, http.StatusBadRequest, err
	}
	spec.Launch.Codemode = req.Codemode
	spec.Launch.CodemodeBounds = codemodeBounds
	// The review-mode knob rides the same way: `paired` puts the second
	// reviewer on the run's topology, so a preview without it would walk a
	// plan the launch never takes. It resolves through the SAME injection
	// the launch applies (the retired spellings map there), and the concrete
	// mode is written into the vars the walk reads — the topology lives on
	// the vars, not on a field beside them.
	spec.Launch.ReviewMode = strings.TrimSpace(req.ReviewMode)
	if spec.Launch.Vars == nil {
		spec.Launch.Vars = map[string]string{}
	}
	if spec.Launch.ReviewMode != "" {
		spec.Launch.Vars["review_mode"] = reviewtopology.Resolve(spec.Launch.ReviewMode)
	}
	disabled := false
	previewRepo := ""
	var previewPoolLayers []credpool.BindingLayer
	// The routing layers the launch folds above the stored scopes: the
	// caller's run level on the personal lane, the config's routing block
	// on the webhook lane.
	var routeLayers []llmroute.Layer
	switch req.Source.Kind {
	case "personal":
		if req.Source.ID != "" {
			return runview.CredentialPreview{}, http.StatusBadRequest, errors.New("personal source does not accept an id")
		}
		// The caller's vars ride as the personal lane's own --var-style
		// values: the operator owns them (ADR-129 §4 rule 2 trusts the
		// CLI's --var names), so the preview reads the routing fields the
		// way the launch it mirrors would. The webhook kind resolves its
		// vars from the config layers and the delivery payload — caller
		// values are not part of that launch shape and are refused, never
		// silently dropped.
		spec.Launch.Vars = req.Vars
		spec.Launch.TrustedVarNames = trustedVarNames(req.Vars)
		// The caller's run level meets the write gate the launch it
		// mirrors applies to the same field: a block the launch refuses
		// previews as refused, never as a whitelist.
		if err := validateRequestRouting("llm_routing", req.LLMRouting); err != nil {
			return runview.CredentialPreview{}, http.StatusBadRequest, err
		}
		if req.LLMRouting != nil {
			routeLayers = append(routeLayers, llmroute.Layer{Source: llmroute.SourceRun, Launcher: true, Policy: *req.LLMRouting})
		}
	case "webhook":
		if req.Source.ID == "" {
			return runview.CredentialPreview{}, http.StatusBadRequest, errors.New("webhook source requires an id")
		}
		if s.webhookConfigs == nil {
			return runview.CredentialPreview{}, http.StatusNotFound, errors.New("webhook not found")
		}
		// The id rides the REQUEST BODY here rather than the path, and the
		// clause is the by-id CRUD's own (readWebhookForTenant): an absent
		// and a foreign config answer the same 404. A read that failed is
		// NOT a refusal — it answers 503, which is why this lane reads the
		// error rather than the CRUD's collapsed form.
		var cfg webhooks.Config
		var err error
		if observation != nil {
			if observation.Webhook.TenantID != teamID || observation.Webhook.ID != req.Source.ID {
				return runview.CredentialPreview{}, http.StatusNotFound, errors.New("webhook not found")
			}
			cfg = observation.Webhook
		} else {
			cfg, err = s.readWebhookForTenant(ctx, teamID, req.Source.ID)
		}
		if errors.Is(err, webhooks.ErrNotFound) {
			return runview.CredentialPreview{}, http.StatusNotFound, errors.New("webhook not found")
		}
		if err != nil {
			return runview.CredentialPreview{}, http.StatusServiceUnavailable, errors.New("webhook metadata unavailable")
		}
		if req.BotID == "" {
			req.BotID = cfg.SelectBot()
		}
		if req.BotID == "" {
			return runview.CredentialPreview{}, http.StatusBadRequest, errors.New("bot_id is required for an ambiguous webhook")
		}
		if !cfg.AllowsBot(req.BotID) {
			return runview.CredentialPreview{}, http.StatusBadRequest, errors.New("bot_id is not allowed by this webhook")
		}
		spec.OwnerID = webhookActor(cfg.ID)
		spec.Launch.KeyOverrides = cfg.KeyOverrides
		// The webhook's routing and pool blocks fold as the launch's
		// (launchWebhookBot): the routing block as the webhook layer, the
		// pool block as the binding layer. A caller's run-level routing is
		// no part of that launch, refused like its vars.
		if req.LLMRouting != nil {
			return runview.CredentialPreview{}, http.StatusBadRequest, errors.New("webhook source routes by the config's routing block; a caller-supplied llm_routing is not part of that launch")
		}
		routeLayers = append(routeLayers, llmroute.Layer{Source: llmroute.SourceWebhook, Policy: cfg.RoutingPolicy()})
		previewPoolLayers = poolLayersOf(&cfg)
		// The repository the webhook serves rides the preview's context as
		// it rides the launch's: a key restricted to repositories previews
		// as withheld for any other, and as withheld when the webhook
		// serves several (the launch would name one; the preview cannot).
		// Only a LITERAL entry is a repository: the allowlist is a pattern
		// list (webhooks.MatchProject — "*", "group/*"), and a pattern
		// stamped as the repository would preview a key restricted to
		// "group/api" as withheld while every delivery spends it.
		// Trimmed as webhooks.MatchProject reads it, so the preview and the
		// delivery agree on the entry.
		if len(cfg.ProjectAllowlist) == 1 {
			if entry := strings.TrimSpace(cfg.ProjectAllowlist[0]); !strings.Contains(entry, "*") {
				previewRepo = entry
			}
		}
		if len(req.Vars) > 0 {
			return runview.CredentialPreview{}, http.StatusBadRequest, errors.New("webhook source resolves its vars from the config layers and the delivery payload; a caller-supplied vars map is not part of that launch")
		}
		if strings.TrimSpace(req.ReviewMode) != "" {
			return runview.CredentialPreview{}, http.StatusBadRequest, errors.New("webhook source takes its review topology from the integration's own vars; a caller-supplied review_mode is not part of that launch")
		}
		// A fork-lane config launches untrusted targets only (the gesture),
		// so its preview answers for THAT launch: compiled under the fork's
		// trust, no var layer and no trusted name (decision 4), stamped on
		// the lane's pool — the funding verdict the launch gate refuses on
		// before metering (fork_run_unfunded) is the one printed here.
		trust := store.RunTrustDefault
		if cfg.ForkLane {
			trust = store.RunTrustFork
		}
		spec.Launch.Trust = trust
		spec.Launch.ForkLanePool = forkLanePoolFor(cfg, trust)
		spec.Launch.Vars = applyWebhookVarLayers(map[string]string{}, cfg, trust)
		// The launch trusts the config's OPERATOR layer for the routing
		// pre-flights (webhooks_gitlab.go's webhook lane); the preview
		// answers for the same launch, so it trusts the same names — a
		// var-derived cell the launch narrows must not preview as undecided.
		spec.Launch.TrustedVarNames = trustedVarNamesFor(trust, cfg.OperatorLaunchVars)
		// The webhook lanes launch warn-and-proceed on an undeclared input
		// (AllowUnknownInputs); the preview mirrors its lane, the personal
		// one mirrors the CLI's default refusal.
		spec.Launch.AllowUnknownInputs = true
		disabled = !cfg.Enabled
	default:
		return runview.CredentialPreview{}, http.StatusBadRequest, errors.New("source.kind must be personal or webhook")
	}
	if req.BotID == "" {
		return runview.CredentialPreview{}, http.StatusBadRequest, errors.New("bot_id is required")
	}
	if s.runs == nil {
		return runview.CredentialPreview{}, http.StatusServiceUnavailable, runview.ErrCredentialPreviewUnavailable
	}
	ctx = secrets.WithLaunchRepo(store.WithTenant(ctx, teamID), previewRepo)
	// Raw resolution reads the existing tiered source. Publishing a cloud bot
	// snapshot would be a durable write and has no place in a preview.
	lb, err := s.resolveBotTieredRaw(ctx, teamID, req.BotID, "")
	if err != nil {
		return runview.CredentialPreview{}, http.StatusUnprocessableEntity, errors.New("bot cannot be resolved for preview")
	}
	if lb == nil {
		return runview.CredentialPreview{}, http.StatusNotFound, errors.New("bot not found")
	}
	defer lb.Cleanup()
	spec.Context.BotID = lb.BotID
	spec.Launch.BotID = lb.BotID
	spec.Launch.BotManifestName = lb.manifestName()
	spec.Launch.FilePath = lb.Path
	spec.Launch.Source = lb.Source
	spec.Launch.BundleDir = lb.BundleDir
	// Catalog source needs its bundle prompts too, using the same path-based
	// promotion as launch compilation. Stored sources carry their materialized
	// bundle directory from the tiered resolver.
	if lb.Origin == "catalog" {
		spec.Launch.Source = ""
	}
	// The preview's whitelist must answer what the LAUNCH will seal: the
	// policy resolved exactly as the launch site resolves it — the lane's
	// own layer (the caller's run level as the HEAD Launcher layer, or the
	// webhook's routing block), the bot's manifest layer and the team
	// beneath (a ("","") resolution would drop them and preview a policy
	// the launch never folds).
	if observation != nil {
		spec.LLMRoutePolicy = observation.Routing
		spec.PoolAttachment = observation.Pool
	} else {
		routePolicy, routeErr := s.resolveRunLLMRoutePolicy(ctx, spec.Context.TeamID, spec.Context.BotID, routeLayers...)
		if routeErr != nil {
			return runview.CredentialPreview{}, http.StatusUnprocessableEntity, routeErr
		}
		spec.LLMRoutePolicy = routePolicy
		// Resolve the pool exactly as the launch site does, refusals included.
		poolAttachment, poolErr := s.resolveRunPoolAttachment(ctx, spec.Context.TeamID, spec.Context.BotID, previewPoolLayers...)
		if poolErr != nil {
			return runview.CredentialPreview{}, http.StatusUnprocessableEntity, poolErr
		}
		spec.PoolAttachment = poolAttachment
	}
	out, err := s.runs.PreviewCredentials(ctx, spec)
	if errors.Is(err, runview.ErrCredentialPreviewUnavailable) {
		return runview.CredentialPreview{}, http.StatusServiceUnavailable, runview.ErrCredentialPreviewUnavailable
	}
	if err != nil {
		return runview.CredentialPreview{}, http.StatusUnprocessableEntity, fmt.Errorf("credential preview could not be evaluated: %w", err)
	}
	if req.Source.Kind == "personal" {
		out.Warnings = append(out.Warnings, personalPreviewWarning)
	} else {
		out.Warnings = append(out.Warnings, "Webhook delivery variables are not synthesized. The current credential resolver uses compiled model routes and explicit model overrides, not delivery vars.")
	}
	if disabled {
		out.Warnings = append(out.Warnings, "This webhook is disabled; these credentials would apply if it were enabled.")
	}
	return out, http.StatusOK, nil
}
