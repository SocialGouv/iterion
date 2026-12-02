package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/runpolicy"
)

// The run-policy control surface (ADR-183): one document per level of the
// cascade — the platform (super-admin), an org (org admin), a team (team
// admin) and a bot in its team (team admin). The publisher folds them at
// every launch (PublisherRunPolicyEffective). This file is their only
// validated write path.
//
// CAS: every write may carry the updated_at it read; a stale one loses as a
// 409 rather than silently overwrite a concurrent editor (the routing-policy
// precedent).
func (s *Server) registerRunPolicyRoutes() {
	s.mux.Handle("GET /api/admin/run-policy", s.requireSuperAdmin(http.HandlerFunc(s.handleGetPlatformRunPolicy)))
	s.mux.Handle("PUT /api/admin/run-policy", s.requireSuperAdmin(http.HandlerFunc(s.handlePutPlatformRunPolicy)))
	s.mux.Handle("GET /api/orgs/{id}/run-policy", s.requireAuth(http.HandlerFunc(s.handleGetOrgRunPolicy)))
	s.mux.Handle("PUT /api/orgs/{id}/run-policy", s.requireAuth(http.HandlerFunc(s.handlePutOrgRunPolicy)))
	s.mux.Handle("GET /api/teams/{id}/run-policy", s.requireAuth(http.HandlerFunc(s.handleGetTeamRunPolicy)))
	s.mux.Handle("PUT /api/teams/{id}/run-policy", s.requireAuth(http.HandlerFunc(s.handlePutTeamRunPolicy)))
	s.mux.Handle("GET /api/teams/{id}/bots/{bot}/run-policy", s.requireAuth(http.HandlerFunc(s.handleGetBotRunPolicy)))
	s.mux.Handle("PUT /api/teams/{id}/bots/{bot}/run-policy", s.requireAuth(http.HandlerFunc(s.handlePutBotRunPolicy)))
}

// runPolicyView answers every run-policy route: the level's own record (null
// when the level stores none) and what a run launched at this level would
// resolve, with the level that won each field.
type runPolicyView struct {
	Scope     string            `json:"scope"` // "platform" | "org" | "team" | "bot"
	ScopeID   string            `json:"scope_id"`
	Policy    *runpolicy.Policy `json:"policy"`
	UpdatedAt *time.Time        `json:"updated_at,omitempty"`
	UpdatedBy string            `json:"updated_by,omitempty"`
	Effective runPolicyResolved `json:"effective"`
}

// runPolicyResolved is a resolution on the wire.
type runPolicyResolved struct {
	HumanPauseWarm string            `json:"human_pause_warm"`
	Sources        map[string]string `json:"sources"`
}

// runPolicyPutReq is the PUT body. Policy is REQUIRED: an object replaces the
// level's policy, null clears the level so it inherits again.
type runPolicyPutReq struct {
	Policy            json.RawMessage `json:"policy"`
	ExpectedUpdatedAt *time.Time      `json:"expected_updated_at,omitempty"`
}

// runPolicyScope names one level and the ids its fold reads.
type runPolicyScope struct {
	kind, scopeID         string
	orgID, teamID, botID  string
	auditTenant, auditAct string
}

func (s *Server) handleGetPlatformRunPolicy(w http.ResponseWriter, r *http.Request) {
	s.writeRunPolicyView(w, r, runPolicyScope{kind: runpolicy.SourcePlatform, scopeID: runpolicy.ScopePlatform})
}

func (s *Server) handlePutPlatformRunPolicy(w http.ResponseWriter, r *http.Request) {
	s.putRunPolicy(w, r, runPolicyScope{kind: runpolicy.SourcePlatform, scopeID: runpolicy.ScopePlatform, auditAct: "platform.run_policy.updated"})
}

func (s *Server) handleGetOrgRunPolicy(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canViewOrg(r.Context(), id, orgID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "not a member of this org")
		return
	}
	s.writeRunPolicyView(w, r, runPolicyScope{kind: runpolicy.SourceOrg, scopeID: runpolicy.OrgScopeID(orgID), orgID: orgID})
}

func (s *Server) handlePutOrgRunPolicy(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "org admin or owner required")
		return
	}
	s.putRunPolicy(w, r, runPolicyScope{kind: runpolicy.SourceOrg, scopeID: runpolicy.OrgScopeID(orgID), orgID: orgID, auditTenant: orgID, auditAct: "org.run_policy.updated"})
}

func (s *Server) handleGetTeamRunPolicy(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "not a member of this team")
		return
	}
	sc, ok := s.teamRunPolicyScope(w, r, runpolicy.SourceTeam, teamID, "")
	if ok {
		s.writeRunPolicyView(w, r, sc)
	}
}

func (s *Server) handlePutTeamRunPolicy(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "team admin (or org admin) required")
		return
	}
	sc, ok := s.teamRunPolicyScope(w, r, runpolicy.SourceTeam, teamID, "")
	if ok {
		sc.auditAct = "team.run_policy.updated"
		s.putRunPolicy(w, r, sc)
	}
}

func (s *Server) handleGetBotRunPolicy(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "not a member of this team")
		return
	}
	sc, ok := s.teamRunPolicyScope(w, r, runpolicy.SourceBot, teamID, r.PathValue("bot"))
	if ok {
		s.writeRunPolicyView(w, r, sc)
	}
}

func (s *Server) handlePutBotRunPolicy(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "team admin (or org admin) required")
		return
	}
	sc, ok := s.teamRunPolicyScope(w, r, runpolicy.SourceBot, teamID, r.PathValue("bot"))
	if ok {
		sc.auditAct = "bot.run_policy.updated"
		s.putRunPolicy(w, r, sc)
	}
}

// teamRunPolicyScope builds a team or bot level: its document id, and the org
// its fold reads above the team. A team the identity store cannot read is a
// 500 naming it — the effective view would otherwise skip the org level.
func (s *Server) teamRunPolicyScope(w http.ResponseWriter, r *http.Request, kind, teamID, botID string) (runPolicyScope, bool) {
	sc := runPolicyScope{kind: kind, teamID: teamID, botID: botID, auditTenant: teamID, scopeID: runpolicy.TeamScopeID(teamID)}
	if kind == runpolicy.SourceBot {
		if botID == "" {
			s.httpErrorFor(w, r, http.StatusBadRequest, "bot is required")
			return sc, false
		}
		sc.scopeID = runpolicy.BotScopeID(teamID, botID)
	}
	if as := s.authStore(); as != nil {
		t, err := as.GetTeam(r.Context(), teamID)
		if err != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "run policy: read team %s: %v", teamID, err)
			return sc, false
		}
		sc.orgID = t.OrgID
	}
	return sc, true
}

// writeRunPolicyView answers the view of one level. A deployment without the
// run-policy store (local mode) answers the level unset and the default
// effective policy: nothing is stored there, and the UI stays renderable.
func (s *Server) writeRunPolicyView(w http.ResponseWriter, r *http.Request, sc runPolicyScope) {
	view := runPolicyView{Scope: sc.kind, ScopeID: sc.scopeID}
	storeFor := s.runPolicyStoreFor
	if storeFor == nil {
		storeFor = func(string) platformcfg.Store[platformcfg.RunPolicyRecord] {
			return platformcfg.NewMemoryStore[platformcfg.RunPolicyRecord]()
		}
	}
	rec, err := storeFor(sc.scopeID).Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	if rec != nil {
		stamp := rec.UpdatedAt
		view.Policy = rec.Policy
		view.UpdatedAt = &stamp
		view.UpdatedBy = rec.UpdatedBy
	}
	res, err := resolveRunPolicy(r.Context(), storeFor, sc.orgID, sc.teamID, sc.botID)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	view.Effective = runPolicyResolved{HumanPauseWarm: res.HumanPauseWarm.String(), Sources: res.Sources}
	s.writeJSONFor(w, r, view)
}

// putRunPolicy validates and stores, or clears, one level's policy.
func (s *Server) putRunPolicy(w http.ResponseWriter, r *http.Request, sc runPolicyScope) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.runPolicyStoreFor == nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "run-policy store unavailable on this deployment")
		return
	}
	var req runPolicyPutReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	if len(req.Policy) == 0 {
		s.httpErrorFor(w, r, http.StatusBadRequest, "policy is required (an object to replace, null to clear)")
		return
	}
	st := s.runPolicyStoreFor(sc.scopeID)
	prev := time.Time{}
	old, err := st.Get(r.Context())
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	if old != nil {
		prev = old.UpdatedAt
	}
	if req.ExpectedUpdatedAt != nil && !req.ExpectedUpdatedAt.Equal(prev) {
		s.httpErrorFor(w, r, http.StatusConflict, "run policy changed concurrently — re-read and retry")
		return
	}
	cleared := string(bytes.TrimSpace(req.Policy)) == "null"
	meta := map[string]any{"cleared": cleared, "had_policy": old != nil}
	if cleared {
		del, ok := st.(platformcfg.CASDeleter)
		if !ok {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "run-policy store cannot clear")
			return
		}
		wrote, err := del.DeleteIfUnchanged(r.Context(), prev)
		if err != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
			return
		}
		if !wrote {
			s.httpErrorFor(w, r, http.StatusConflict, "run policy changed concurrently — re-read and retry")
			return
		}
	} else {
		dec := json.NewDecoder(bytes.NewReader(req.Policy))
		dec.DisallowUnknownFields()
		var p runpolicy.Policy
		if err := dec.Decode(&p); err != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "invalid policy: %v", err)
			return
		}
		if err := p.Validate(); err != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
			return
		}
		if p.HumanPauseWarm != nil {
			meta[runpolicy.FieldHumanPauseWarm] = *p.HumanPauseWarm
		}
		rec := platformcfg.RunPolicyRecord{Policy: &p, UpdatedBy: s.requestUserID(r)}
		cas, ok := st.(platformcfg.CASStore[platformcfg.RunPolicyRecord])
		if !ok {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "run-policy store cannot compare-and-set")
			return
		}
		wrote, err := cas.PutIfUnchanged(r.Context(), rec, prev)
		if err != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
			return
		}
		if !wrote {
			s.httpErrorFor(w, r, http.StatusConflict, "run policy changed concurrently — re-read and retry")
			return
		}
	}
	switch sc.kind {
	case runpolicy.SourcePlatform:
		s.auditPlatform(r, "", sc.auditAct, "run_policy", sc.scopeID, meta)
	case runpolicy.SourceOrg:
		s.auditOrg(r, sc.auditTenant, sc.auditAct, "run_policy", sc.scopeID, meta)
	default:
		s.auditTenant(r, sc.auditTenant, sc.auditAct, "run_policy", sc.scopeID, meta)
	}
	s.writeRunPolicyView(w, r, sc)
}
