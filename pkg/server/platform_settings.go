package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/budgetfloor"
	"github.com/SocialGouv/iterion/pkg/llmroute"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/usagecap"
)

// Platform runtime-settings families beyond the usage caps: bot_roles and
// sandbox (pkg/platformcfg). Same doctrine — env/const = deployment
// default, DB record = runtime override, effective on every replica within
// the resolver TTL, super-admin API/CLI as the write surface.

// effectiveBotRoles is the resolved role→bot-id set every webhook consumer
// reads. The hardcoded constants remain the DEFAULTS; a platform record
// overrides field-by-field.
type effectiveBotRoles struct {
	Reviewer     string `json:"reviewer"`
	ReviConverse string `json:"revi_converse"`
	Brancher     string `json:"brancher"`
	Implementer  string `json:"implementer"`
}

// roleBots resolves the effective role bindings. Every site that used to
// read a role constant goes through here — re-pointing a role at another
// bot is a settings write, not a rollout. (The consts are referenced only
// as defaults; the symbol-sweep test enforces it.)
func (s *Server) roleBots() effectiveBotRoles {
	out := effectiveBotRoles{
		Reviewer:     defaultWebhookBotReviewPR,
		ReviConverse: defaultWebhookBotReviConverse,
		Brancher:     branchImproveBotID,
		Implementer:  featureDevBotID,
	}
	// The resolver's own fetchTimeout bounds the read; a request deadline
	// would add nothing but ctx-threading through every webhook helper.
	rec := s.botRoles.Get(context.Background())
	if rec == nil {
		return out
	}
	if rec.Reviewer != nil {
		out.Reviewer = *rec.Reviewer
	}
	if rec.ReviConverse != nil {
		out.ReviConverse = *rec.ReviConverse
	}
	if rec.Brancher != nil {
		out.Brancher = *rec.Brancher
	}
	if rec.Implementer != nil {
		out.Implementer = *rec.Implementer
	}
	return out
}

// effectiveSandboxImageSetting resolves the platform sandbox default-image
// override ("" = inherit env/built-in). Consumed by the cloud publisher,
// which pins the value on the RunMessage so redelivery reruns identically.
func (s *Server) effectiveSandboxImageSetting(ctx context.Context) string {
	return s.sandboxCfg.Get(ctx).EffectiveImage()
}

// registerAdminSettingsFamilyRoutes wires the bot_roles + sandbox families'
// admin surfaces, mirroring the usage-caps routes.
func (s *Server) registerAdminSettingsFamilyRoutes() {
	if s.authSvc == nil {
		return
	}
	// Every signed-in user reads the fence's notice; only a super-admin
	// reads its author or writes it. It lives under the tenant-free /api/me/
	// prefix so a caller with no active team (the restricted shell, a
	// team-less super-admin) reads it too: the handler reads the platform
	// record, never a tenant store. Registered without a store too: no
	// store is the disarmed default admission applies.
	s.mux.Handle("GET /api/me/maintenance", s.requireAuth(http.HandlerFunc(s.handleGetMaintenanceNotice)))
	if s.maintenanceStore != nil {
		s.mux.Handle("GET /api/admin/settings/maintenance", s.requireSuperAdmin(http.HandlerFunc(s.handleGetMaintenance)))
		s.mux.Handle("PUT /api/admin/settings/maintenance", s.requireSuperAdmin(http.HandlerFunc(s.handlePutMaintenance)))
	}
	if s.botRolesStore != nil {
		s.mux.Handle("GET /api/admin/settings/bot-roles", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminGetBotRoles)))
		s.mux.Handle("PUT /api/admin/settings/bot-roles", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminPutBotRoles)))
	}
	if s.sandboxCfgStore != nil {
		s.mux.Handle("GET /api/admin/settings/sandbox", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminGetSandboxSettings)))
		s.mux.Handle("PUT /api/admin/settings/sandbox", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminPutSandboxSettings)))
	}
	if s.botVarsStore != nil {
		s.mux.Handle("GET /api/admin/settings/bot-vars", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminGetBotVars)))
		s.mux.Handle("PUT /api/admin/settings/bot-vars", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminPutBotVars)))
	}
	if s.platformCredsStore != nil {
		s.mux.Handle("GET /api/admin/settings/platform-credentials", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminGetPlatformCredentials)))
		s.mux.Handle("PUT /api/admin/settings/platform-credentials", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminPutPlatformCredentials)))
	}
	if s.budgetFloorStore != nil {
		s.mux.Handle("GET /api/admin/settings/budget-floor", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminGetBudgetFloor)))
		s.mux.Handle("PUT /api/admin/settings/budget-floor", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminPutBudgetFloor)))
	}
}

func (s *Server) handleAdminGetBudgetFloor(w http.ResponseWriter, r *http.Request) {
	rec, err := s.budgetFloorStore.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	var pol budgetfloor.Policy
	origin := "default"
	if rec != nil {
		pol = *rec
		if len(pol.Reservations) > 0 || len(pol.RepoQuotas) > 0 {
			origin = "db"
		}
	}
	s.writeJSONFor(w, r, map[string]any{
		"stored": pol,
		"origin": origin,
		// The reserved bot ids, sorted — what an operator scans for before
		// asking why a bot is being held back.
		"reserved_bots": pol.Bots(),
		// Written back on every read AND on the PUT (which ends here), because
		// the default axis is the one that can be inert.
		"warnings": s.budgetFloorWarnings(r.Context(), pol),
	})
}

// budgetFloorWarnings names the two ways a window reserve does something other
// than what its author read into it. Both are invisible from the stored
// document, because both depend on a cap that lives in a DIFFERENT settings
// family, and the window axis is the default — so this is the axis an
// operator is most likely to get wrong without hearing about it.
//
//   - It holds NOTHING. capPolicyFor lowers a window only where usagecap
//     already enforces one, deliberately — a floor may not invent a ceiling,
//     nor re-arm a guard the kill switch disarmed. So a 20% reserve on a
//     deployment that never set ITERION_USAGE_CAP_* (or whose mode is `off`)
//     stores fine and changes nothing.
//   - It holds EVERYTHING. Reserves summing to the deployment's own cap leave
//     unreserved work no band at all, and that is not a lowered ceiling but an
//     outright refusal of every launch the reservations do not name (the
//     heldOut path). Policy.Validate cannot catch it: it knows the 100%
//     window, never this deployment's cap — which is also why the two can
//     drift apart later, when an admin lowers the cap under reserves that were
//     already written.
//
// The second is the more dangerous of the two and was the silent one: the
// inert case does nothing, this one refuses everything. It is reported here
// because this is where both become knowable at once — the reserve and the
// cap in the same call.
//
// Advisory only. The write is already stored and both shapes are legitimate
// in transit: refusing them would forbid "configure the floor, then arm the
// cap", and equally "hold the whole window for now, widen the cap next".
//
// Degraded reads are silent: an unreadable settings record means the warning
// cannot be computed, never that the cap is absent.
func (s *Server) budgetFloorWarnings(ctx context.Context, pol budgetfloor.Policy) []string {
	windows := []budgetfloor.Window{budgetfloor.WindowFiveHour, budgetfloor.WindowWeek}
	var wanted []budgetfloor.Window
	for _, w := range windows {
		if pol.OtherReserved("", w) > 0 {
			// "" is reserved by nobody, so this reads the total held on the
			// window — the same call the walk makes for an unnamed bot.
			wanted = append(wanted, w)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	// The same env-then-record resolution the usage-caps view answers with
	// (usageCapsViewNow), re-derived rather than shared because that one
	// builds a whole HTTP view off an *http.Request. If the two ever
	// disagree, this warning is the one that is wrong.
	envPol, err := usagecap.FromEnv()
	if err != nil {
		return nil
	}
	eff := envPol
	if s.usageCapSettings != nil {
		rec, err := s.usageCapSettings.GetSettings(ctx)
		if err != nil {
			return nil
		}
		eff = rec.Apply(envPol)
	}
	var out []string
	for _, w := range wanted {
		wp := eff.FiveHour
		if w == budgetfloor.WindowWeek {
			wp = eff.Week
		}
		held := pol.OtherReserved("", w)
		switch {
		case !wp.Enabled():
			out = append(out, fmt.Sprintf(
				"the %s reserve holds nothing: this deployment enforces no %s usage cap (set ITERION_USAGE_CAP_* or `iterion remote admin caps set`, strictly below the provider's own wall — a reserve lowers that cap, it cannot create one)",
				w, w))
		case float64(held) >= wp.MaxPercent:
			// The same comparison WindowCeiling makes, so the warning and the
			// walk cannot disagree about which side of the line a policy sits
			// on. Said in terms of the consequence, not the arithmetic: what
			// the operator needs to know is that unreserved work no longer
			// launches on this window at all.
			out = append(out, fmt.Sprintf(
				"the %s reserves hold %d%% of a %.0f%% cap, which leaves unreserved work no band at all: every bot no reservation names is refused this credential outright, not merely sooner (lower the reserves, or raise the %s usage cap above them)",
				w, held, wp.MaxPercent, w))
		}
	}
	return out
}

// handleAdminPutBudgetFloor REPLACES the policy, unlike its merge-semantics
// siblings. A reservation set is read as a whole — "these workloads hold
// these bands" — and merging per key would make removing one reservation
// impossible without a null-for-every-field dance.
//
// Which is exactly why the write is CONDITIONAL. The read-modify-write is the
// CLIENT's here (the CLI does GET → edit one entry → PUT), so the document it
// sends carries every OTHER reservation as the client last read them: a blind
// ReplaceOne would silently delete whatever a second admin wrote in between.
// The record's `updated_at` travels back as the compare token, and a lost race
// is a loud 409 the CLI answers by re-reading and re-applying its own edit.
// The first write of a deployment carries no token and needs none.
func (s *Server) handleAdminPutBudgetFloor(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var pol budgetfloor.Policy
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&pol); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	// The client supplies the token it READ, never the one to store: the
	// store stamps that itself on the way in.
	prev := pol.UpdatedAt
	pol.UpdatedAt = time.Time{}
	// Validated BEFORE it is stored: a policy whose reservations sum past the
	// window, or whose repository takes a share of something unshareable, is
	// refused where the operator can still fix it — not resolved to a silent
	// zero at the gate hours later.
	if err := pol.Validate(); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	if cas, ok := s.budgetFloorStore.(platformcfg.CASStore[budgetfloor.Policy]); ok {
		wrote, err := cas.PutIfUnchanged(r.Context(), pol, prev)
		if err != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
			return
		}
		if !wrote {
			s.httpErrorFor(w, r, http.StatusConflict,
				"the budget floor changed since it was read — re-read it and re-apply the edit (`iterion remote admin budget-floor` retries this by itself)")
			return
		}
	} else if err := s.budgetFloorStore.Put(r.Context(), pol); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	// Reach this replica's own gates now instead of at the TTL — the same
	// courtesy the other families extend.
	s.budgetFloor.Invalidate()
	s.auditPlatform(r, "", "platform.settings.budget_floor.updated", "platform_settings", platformcfg.FamilyBudgetFloor, map[string]any{
		"reserved_bots": pol.Bots(),
		"repo_quotas":   len(pol.RepoQuotas),
	})
	s.handleAdminGetBudgetFloor(w, r)
}

func (s *Server) handleAdminGetPlatformCredentials(w http.ResponseWriter, r *http.Request) {
	rec, err := s.platformCredsStore.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	origin := "default"
	if rec != nil && (rec.Enforce != nil || len(rec.Teams) > 0 || len(rec.Orgs) > 0 || rec.KeysFirst != nil || rec.FacadeDefault != nil || rec.Routing != nil) {
		origin = "db"
	}
	var routing *llmroute.Policy
	if rec != nil {
		routing = rec.Routing
	}
	// The effective answer refuses on an unreadable layer (a hand-edited
	// record): a GET that silently rendered "defaults" while every launch
	// refuses would hide the very misconfiguration the operator came to
	// look at.
	routingEffective, routeErr := s.resolveRunLLMRoutePolicy(r.Context(), "", "")
	if routeErr != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", routeErr)
		return
	}
	s.writeJSONFor(w, r, platformCredentialsSettingsView{
		Stored:                 rec,
		Enforced:               rec.Enforced(),
		Origin:                 origin,
		KeysFirstEffective:     rec.PrefersKeys(),
		FacadeDefaultEffective: string(rec.Facade()),
		Routing:                routing,
		RoutingEffective:       routingEffective,
		RoutingEffectiveScope:  "platform",
	})
}

// handleAdminPutPlatformCredentials applies MERGE semantics like its
// siblings: a field absent from the body keeps its stored state, an
// explicit null clears it.
//
// Validate refuses enforcing an audience that names nobody — a state
// reachable by accident (enable enforcement, forget the lists) whose
// symptom is every credential-less run failing at its first LLM call.
func (s *Server) handleAdminPutPlatformCredentials(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var patch struct {
		Enforce *bool     `json:"enforce,omitempty"`
		Teams   *[]string `json:"teams,omitempty"`
		Orgs    *[]string `json:"orgs,omitempty"`
		// true/false set it; "" or null clears it back to the env default.
		KeysFirst json.RawMessage `json:"keys_first,omitempty"`
		// "" clears the override back to the env default.
		FacadeDefault *string `json:"facade_default,omitempty"`
		// A routing object REPLACES the stored block wholesale (the fold's
		// levels are whole records, not merges); null clears it back to the
		// env dials. Absent leaves it alone. llmroute.Validate refuses a
		// block the fold cannot read.
		Routing json.RawMessage `json:"routing,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patch); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	if patch.Enforce == nil && patch.Teams == nil && patch.Orgs == nil && patch.KeysFirst == nil && patch.FacadeDefault == nil && patch.Routing == nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "empty patch: name at least one field (enforce|teams|orgs|keys_first|facade_default|routing)")
		return
	}
	rec, err := s.platformCredsStore.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	if rec == nil {
		rec = &platformcfg.PlatformCredentials{}
	}
	if patch.Enforce != nil {
		rec.Enforce = patch.Enforce
	}
	if patch.Teams != nil {
		rec.Teams = *patch.Teams
	}
	if patch.Orgs != nil {
		rec.Orgs = *patch.Orgs
	}
	if patch.KeysFirst != nil {
		switch strings.TrimSpace(string(patch.KeysFirst)) {
		case "true", "false":
			v := strings.TrimSpace(string(patch.KeysFirst)) == "true"
			rec.KeysFirst = &v
		case "null", `""`:
			rec.KeysFirst = nil
		default:
			s.httpErrorFor(w, r, http.StatusBadRequest, "keys_first wants true, false, or \"\" / null to clear it back to %s", platformcfg.EnvKeysFirst)
			return
		}
	}
	if patch.FacadeDefault != nil {
		if v := strings.ToLower(strings.TrimSpace(*patch.FacadeDefault)); v == "" {
			rec.FacadeDefault = nil
		} else {
			rec.FacadeDefault = &v
		}
	}
	if len(patch.Routing) > 0 {
		// The platform level holds the lock primitive, so its posture is
		// routingLocksAllowed — the ONE decoder does the strictness, the
		// validation and the three-way rule for every write surface.
		routing, spoke, rerr := decodeRoutingBlock(patch.Routing, routingLocksAllowed)
		if rerr != nil {
			s.httpErrorFor(w, r, rerr.status, "%s", rerr.err.Error())
			return
		}
		if spoke {
			rec.Routing = routing
		}
	}
	if err := rec.Validate(); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	rec.UpdatedBy = s.requestUserID(r)
	if err := s.platformCredsStore.Put(r.Context(), *rec); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	if s.platformCreds != nil {
		s.platformCreds.Invalidate()
	}
	s.auditPlatform(r, "", "platform.settings.platform_credentials.updated", "platform_settings", platformcfg.FamilyPlatformCredentials, map[string]any{
		"enforce": rec.Enforced(), "teams": rec.Teams, "orgs": rec.Orgs, "keys_first": rec.PrefersKeys(), "facade_default": string(rec.Facade()),
		"routing_set":                rec.Routing != nil,
		"routing_refused_pinned_key": rec.RefusedPinned(),
		"routing_strict":             rec.Routing != nil && rec.Routing.Strict != nil && *rec.Routing.Strict,
	})
	s.handleAdminGetPlatformCredentials(w, r)
}

func (s *Server) handleAdminGetBotRoles(w http.ResponseWriter, r *http.Request) {
	rec, err := s.botRolesStore.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	origin := "default"
	if rec != nil && (rec.Reviewer != nil || rec.ReviConverse != nil || rec.Brancher != nil || rec.Implementer != nil) {
		origin = "db"
	}
	s.writeJSONFor(w, r, botRolesSettingsView{
		Stored:    rec,
		Effective: s.roleBots(),
		Origin:    origin,
	})
}

// handleAdminPutBotRoles applies MERGE semantics like the caps route: a
// field absent from the body keeps its stored state; an explicit null
// clears the override.
func (s *Server) handleAdminPutBotRoles(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var patch map[string]*string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patch); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	if len(patch) == 0 {
		// `null` / `{}` decode to an empty map; writing a record for them
		// would flip origin to "db" and forge an audit row for a no-op.
		s.httpErrorFor(w, r, http.StatusBadRequest, "empty patch: name at least one field (reviewer|revi_converse|brancher|implementer, null to clear)")
		return
	}
	rec, err := s.botRolesStore.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	if rec == nil {
		rec = &platformcfg.BotRoles{}
	}
	for field, v := range patch {
		switch field {
		case "reviewer":
			rec.Reviewer = v
		case "revi_converse":
			rec.ReviConverse = v
		case "brancher":
			rec.Brancher = v
		case "implementer":
			rec.Implementer = v
		default:
			s.httpErrorFor(w, r, http.StatusBadRequest, "unknown field %q (want reviewer|revi_converse|brancher|implementer)", field)
			return
		}
	}
	if err := rec.Validate(); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	rec.UpdatedBy = s.requestUserID(r)
	if err := s.botRolesStore.Put(r.Context(), *rec); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	s.botRoles.Invalidate()
	s.auditPlatform(r, "", "platform.settings.bot_roles.updated", "platform_settings", platformcfg.FamilyBotRoles, map[string]any{
		"reviewer": strPtrOr(rec.Reviewer, ""), "revi_converse": strPtrOr(rec.ReviConverse, ""),
		"brancher": strPtrOr(rec.Brancher, ""), "implementer": strPtrOr(rec.Implementer, ""),
	})
	s.handleAdminGetBotRoles(w, r)
}

func (s *Server) handleAdminGetSandboxSettings(w http.ResponseWriter, r *http.Request) {
	rec, err := s.sandboxCfgStore.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	origin := "default"
	if rec != nil && rec.DefaultImage != nil {
		origin = "db"
	}
	s.writeJSONFor(w, r, sandboxSettingsView{
		Stored:                rec,
		EffectiveDefaultImage: s.effectiveSandboxImageSetting(r.Context()),
		Origin:                origin,
		Warning:               rec.DigestWarning(),
	})
}

func (s *Server) handleAdminPutSandboxSettings(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var patch map[string]*string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patch); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	if len(patch) == 0 {
		s.httpErrorFor(w, r, http.StatusBadRequest, "empty patch: name default_image (null to clear)")
		return
	}
	rec, err := s.sandboxCfgStore.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	if rec == nil {
		rec = &platformcfg.Sandbox{}
	}
	for field, v := range patch {
		switch field {
		case "default_image":
			rec.DefaultImage = v
		default:
			s.httpErrorFor(w, r, http.StatusBadRequest, "unknown field %q (want default_image)", field)
			return
		}
	}
	if err := rec.Validate(); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	rec.UpdatedBy = s.requestUserID(r)
	if err := s.sandboxCfgStore.Put(r.Context(), *rec); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	s.sandboxCfg.Invalidate()
	if warning := rec.DigestWarning(); warning != "" {
		// Accepted, not refused: the setting is the operator's explicit
		// choice, and the chart's render guard cannot see it.
		s.logger.Warn("platform settings: %s", warning)
	}
	s.auditPlatform(r, "", "platform.settings.sandbox.updated", "platform_settings", platformcfg.FamilySandbox, map[string]any{
		"default_image": strPtrOr(rec.DefaultImage, ""),
	})
	s.handleAdminGetSandboxSettings(w, r)
}

func strPtrOr(v *string, def string) string {
	if v == nil {
		return def
	}
	return *v
}

func (s *Server) handleAdminGetBotVars(w http.ResponseWriter, r *http.Request) {
	rec, err := s.botVarsStore.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	origin := "default"
	var refused map[string]string
	if rec != nil && len(rec.Vars) > 0 {
		origin = "db"
		refused = rec.RefusedEntries()
	}
	s.writeJSONFor(w, r, botVarsSettingsView{
		Stored:  rec,
		Origin:  origin,
		Refused: refused,
		// The bound every replica converges within after a write — the
		// operator-facing answer to "when does my var take effect".
		PropagationBoundSeconds: int(platformcfg.DefaultTTL.Seconds()),
	})
}

// handleAdminPutBotVars applies MERGE semantics per key, like the caps
// route does per field: a string sets the override, an explicit null
// removes the key, a key absent from the body keeps its stored state.
func (s *Server) handleAdminPutBotVars(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var patch map[string]*string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patch); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	if len(patch) == 0 {
		s.httpErrorFor(w, r, http.StatusBadRequest, "empty patch: name at least one ITERION_* var (null to clear)")
		return
	}
	rec, err := s.botVarsStore.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	var prevUpdatedAt time.Time
	if rec != nil {
		prevUpdatedAt = rec.UpdatedAt
	}
	if rec == nil {
		rec = &platformcfg.BotVars{}
	}
	// Work on a COPY of the map: the store may hand back a record that
	// shares it (MemoryStore does), and a patch that fails validation
	// below must leave the stored record untouched.
	vars := make(map[string]string, len(rec.Vars))
	for k, v := range rec.Vars {
		vars[k] = v
	}
	prevKeys := len(vars)
	rec.Vars = vars
	// Audit meta carries old→new per touched key. Validate refuses
	// credential-SHAPED NAMES, but nothing can vouch for the VALUE an
	// operator chooses to store under an innocent name: values live in
	// clear in the settings doc, this audit trail and every GET — the
	// CLI help says so, and the surface is super-admin-only.
	changes := map[string]any{}
	var set []string
	for name, v := range patch {
		old := rec.Vars[name]
		if v == nil {
			if _, had := rec.Vars[name]; !had {
				// Clearing a key that was never set: refuse loudly rather
				// than audit a no-op — the operator probably misspelled it.
				s.httpErrorFor(w, r, http.StatusBadRequest, "%s is not set — nothing to clear", name)
				return
			}
			delete(rec.Vars, name)
			changes[name] = map[string]string{"old": old, "new": ""}
			continue
		}
		rec.Vars[name] = *v
		changes[name] = map[string]string{"old": old, "new": *v}
		set = append(set, name)
	}
	if err := rec.ValidateWrite(prevKeys, set); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
		return
	}
	rec.UpdatedBy = s.requestUserID(r)
	// Conditional write: two replicas merging concurrently must not
	// silently drop each other's keys through a blind ReplaceOne. A lost
	// race is a loud 409 — the operator re-runs the command against the
	// fresh state.
	if cas, ok := s.botVarsStore.(platformcfg.CASStore[platformcfg.BotVars]); ok {
		wrote, err := cas.PutIfUnchanged(r.Context(), *rec, prevUpdatedAt)
		if err != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
			return
		}
		if !wrote {
			s.httpErrorFor(w, r, http.StatusConflict, "bot vars changed concurrently — re-read and retry")
			return
		}
	} else if err := s.botVarsStore.Put(r.Context(), *rec); err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	s.botVars.Invalidate()
	s.auditPlatform(r, "", "platform.settings.bot_vars.updated", "platform_settings", platformcfg.FamilyBotVars, changes)
	s.handleAdminGetBotVars(w, r)
}

// ---- settings-family response views ----
//
// Named so the OpenAPI generator (openapi_schema.go) emits typed schemas the
// studio client consumes; they replace the anonymous map[string]any these GET
// handlers used to write. Every family answers the same shape: the stored
// override record (null when none), the resolved effective value, and the
// origin ("default" | "db").

// botRolesSettingsView is GET /api/admin/settings/bot-roles.
type botRolesSettingsView struct {
	Stored    *platformcfg.BotRoles `json:"stored"`
	Effective effectiveBotRoles     `json:"effective"`
	Origin    string                `json:"origin"`
}

// sandboxSettingsView is GET /api/admin/settings/sandbox.
type sandboxSettingsView struct {
	Stored                *platformcfg.Sandbox `json:"stored"`
	EffectiveDefaultImage string               `json:"effective_default_image"`
	Origin                string               `json:"origin"`
	// Warning names a stored override that is not a digest reference: the
	// setting sits outside the chart's image.requireDigest guard, so the
	// hazard is said here, in the response the CLI prints, and never refused.
	Warning string `json:"warning,omitempty"`
}

// botVarsSettingsView is GET /api/admin/settings/bot-vars.
type botVarsSettingsView struct {
	Stored *platformcfg.BotVars `json:"stored"`
	Origin string               `json:"origin"`
	// Refused names each stored entry the current rule refuses (written by
	// an older server or by hand), with the reason: it is NOT applied — the
	// pod env and the .bot default answer instead — until it is removed or
	// replaced by a valid value.
	Refused map[string]string `json:"refused,omitempty"`
	// PropagationBoundSeconds is the worst-case delay before every replica
	// enforces a write (the resolver TTL).
	PropagationBoundSeconds int `json:"propagation_bound_seconds"`
}

// platformCredentialsSettingsView is GET /api/admin/settings/platform-credentials.
type platformCredentialsSettingsView struct {
	Stored   *platformcfg.PlatformCredentials `json:"stored"`
	Enforced bool                             `json:"enforced"`
	Origin   string                           `json:"origin"`
	// The shared-tier ordering the next launch applies: the stored value,
	// else the env default (ITERION_PLATFORM_KEYS_FIRST /
	// ITERION_PLATFORM_FACADE_DEFAULT), else the built-in one.
	KeysFirstEffective     bool   `json:"keys_first_effective"`
	FacadeDefaultEffective string `json:"facade_default_effective"`
	// Routing is the stored platform level of the adaptive-routing policy
	// (nil = the level says nothing). RoutingEffective is what the NEXT
	// launch resolves from it — the record's values, else the env dials,
	// else the built-in defaults, with each field's provenance.
	Routing          *llmroute.Policy         `json:"routing,omitempty"`
	RoutingEffective *store.RunLLMRoutePolicy `json:"routing_effective,omitempty"`
	// RoutingEffectiveScope names what RoutingEffective answers once
	// lower levels exist: the PLATFORM chain only (platform → env →
	// default, the fold called with no tenant). It is never a tenant's
	// effective policy — a team's answer runs through its org and team
	// records at launch.
	RoutingEffectiveScope string `json:"routing_effective_scope"`
}
