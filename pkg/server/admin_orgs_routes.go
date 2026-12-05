package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/knowledge"
	"github.com/SocialGouv/iterion/pkg/orgusage"
	"github.com/SocialGouv/iterion/pkg/store"
)

// registerAdminOrgRoutes wires the super-admin Organization console.
// Every route is super-admin only and operates on the top-level
// identity.Org (members/SSO/billing/quotas); team-scoped resources live
// under /api/teams/{id}. The org-admin self-serve mirror of these views
// lives in orgs_routes.go.
func (s *Server) registerAdminOrgRoutes() {
	s.mux.Handle("GET /api/admin/orgs", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminListOrgs)))
	s.mux.Handle("POST /api/admin/orgs", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminCreateOrg)))
	s.mux.Handle("GET /api/admin/orgs/{id}", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminGetOrg)))
	s.mux.Handle("PATCH /api/admin/orgs/{id}", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminUpdateOrg)))
	s.mux.Handle("DELETE /api/admin/orgs/{id}", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminDeleteOrg)))
	s.mux.Handle("POST /api/admin/orgs/{id}/restore", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminRestoreOrg)))
	s.mux.Handle("POST /api/admin/orgs/{id}/status", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminSetOrgStatus)))
	s.mux.Handle("GET /api/admin/orgs/{id}/usage", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminOrgUsage)))
	// Super-admin drill-down: the teams inside one org.
	s.mux.Handle("GET /api/admin/orgs/{id}/teams", s.requireSuperAdmin(http.HandlerFunc(s.handleAdminOrgTeams)))
}

// ---- views / requests ----

type orgView struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Slug              string  `json:"slug"`
	Status            string  `json:"status"`
	Personal          bool    `json:"personal,omitempty"`
	MonthlyRunQuota   int     `json:"monthly_run_quota,omitempty"`
	MemoryQuotaBytes  int64   `json:"memory_quota_bytes,omitempty"`
	MonthlyCostCapUSD float64 `json:"monthly_cost_cap_usd,omitempty"`
	SuspendReason     string  `json:"suspend_reason,omitempty"`
	CreatedAt         string  `json:"created_at,omitempty"`
	// PurgeAfter (RFC3339) is set when Status == pending_deletion: the instant
	// the nightly sweeper may hard-purge the org. Lets the UI show the grace
	// window + a Cancel action.
	PurgeAfter string `json:"purge_after,omitempty"`
}

func toOrgView(o identity.Org) orgView {
	v := orgView{
		ID:                o.ID,
		Name:              o.Name,
		Slug:              o.Slug,
		Status:            string(o.EffectiveStatus()),
		Personal:          o.Personal,
		MonthlyRunQuota:   o.MonthlyRunQuota,
		MemoryQuotaBytes:  o.MemoryQuotaBytes,
		MonthlyCostCapUSD: o.MonthlyCostCapUSD,
		SuspendReason:     o.SuspendReason,
		CreatedAt:         o.CreatedAt.Format(time.RFC3339),
	}
	if o.PurgeAfter != nil {
		v.PurgeAfter = o.PurgeAfter.Format(time.RFC3339)
	}
	return v
}

// teamSummaryView is the lightweight team row used by the org teams
// drill-down (super-admin) and the org self-serve teams list.
type teamSummaryView struct {
	ID string `json:"id"`
	// OrgID names the team's parent. Without it a client that resolved a
	// team by id had to find the owning org in its OWN membership tree —
	// which answers nothing for a caller who is not a member, exactly the
	// caller this row exists to serve.
	OrgID             string `json:"org_id,omitempty"`
	Name              string `json:"name"`
	Slug              string `json:"slug"`
	Status            string `json:"status"`
	Personal          bool   `json:"personal,omitempty"`
	MaxConcurrentRuns int    `json:"max_concurrent_runs,omitempty"`
	LaunchRatePerMin  int    `json:"launch_rate_per_min,omitempty"`
	// The platform's override of the two executor caps above (#3753): when
	// set, it is the cap, whatever the team's own value.
	MaxConcurrentRunsOverride int `json:"max_concurrent_runs_override,omitempty"`
	LaunchRatePerMinOverride  int `json:"launch_rate_per_min_override,omitempty"`
	// MonthlyRunQuota and MonthlyCostCapUSD are the team's ceilings under
	// its org's month (ADR-175 D2), as stored: 0 none, -1 explicitly none.
	MonthlyRunQuota   int     `json:"monthly_run_quota,omitempty"`
	MonthlyCostCapUSD float64 `json:"monthly_cost_cap_usd,omitempty"`
	// RunnerPool is the team's sovereign-pool mapping (#2029) — a boundary
	// an operator sets through the admin route; reading it back is how the
	// write is confirmed and audited.
	RunnerPool string `json:"runner_pool,omitempty"`
	// LLMFallback is the team's credential-fallback policy — the same
	// boundary class: read back to confirm and audit the write.
	LLMFallback string `json:"llm_fallback,omitempty"`
	// RunVisibility is the run sharing axis (ADR-148) — read back to
	// confirm and audit the write.
	RunVisibility string `json:"run_visibility,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`
}

func toTeamSummaryView(t identity.Team) teamSummaryView {
	return teamSummaryView{
		ID:                t.ID,
		OrgID:             t.OrgID,
		Name:              t.Name,
		Slug:              t.Slug,
		Status:            string(t.EffectiveStatus()),
		Personal:          t.Personal,
		MaxConcurrentRuns: t.MaxConcurrentRuns,
		LaunchRatePerMin:  t.LaunchRatePerMin,

		MaxConcurrentRunsOverride: t.MaxConcurrentRunsOverride,
		LaunchRatePerMinOverride:  t.LaunchRatePerMinOverride,
		MonthlyRunQuota:           t.MonthlyRunQuota,
		MonthlyCostCapUSD:         t.MonthlyCostCapUSD,
		RunnerPool:                t.RunnerPool,
		LLMFallback:               t.LLMFallback,
		RunVisibility:             t.RunVisibility,
		CreatedAt:                 t.CreatedAt.Format(time.RFC3339),
	}
}

// orgUsageView is the consumption snapshot for one org — served to
// super-admins (/api/admin/orgs/{id}/usage) and to the org's own
// members (/api/orgs/{id}/usage). The monthly run/cost counters are
// org-keyed; the resource counts (api keys, secrets, bindings,
// webhooks, memory) are summed across every team in the org. Fields
// read zero when the corresponding store isn't wired (local mode).
type orgUsageView struct {
	Org     orgView `json:"org"`
	Members int     `json:"members"`
	Teams   int     `json:"teams"`
	// EffectiveMemoryQuotaBytes resolves the org override (or the
	// platform default) so the console shows the real ceiling.
	EffectiveMemoryQuotaBytes int64 `json:"effective_memory_quota_bytes"`
	MonthlyRunQuota           int   `json:"monthly_run_quota"`

	// Current-month metering (orgusage counter, keyed by org).
	RunsThisMonth    int     `json:"runs_this_month"`
	CostUSDThisMonth float64 `json:"cost_usd_this_month"`
	InputTokens      int64   `json:"input_tokens_this_month"`
	OutputTokens     int64   `json:"output_tokens_this_month"`
	// A CLI delegate's unsplittable total, kept out of the directional
	// pair so neither is claimed on evidence that does not exist (#992).
	AggregateTokens int64 `json:"aggregate_tokens_this_month"`
	// Caps as enforced by the launch gate (org override or platform
	// default; 0 = unlimited).
	MonthlyCostCapUSD float64 `json:"monthly_cost_cap_usd,omitempty"`

	// Live + auxiliary counters (summed across the org's teams).
	ActiveRuns            int   `json:"active_runs"`
	WebhookCallsThisMonth int   `json:"webhook_calls_this_month"`
	MemoryUsedBytes       int64 `json:"memory_used_bytes"`
	APIKeyCount           int   `json:"api_key_count"`
	GenericSecretCount    int   `json:"generic_secret_count"`
	BotBindingCount       int   `json:"bot_binding_count"`
	WebhookCount          int   `json:"webhook_count"`

	// TeamUsage is each team's month against its own ceilings (ADR-175
	// D2), in the order the store lists the org's teams (by creation).
	TeamUsage []teamUsageView `json:"team_usage"`
	// TeamsError says the org's teams could not be listed: Teams, the
	// per-team sums and TeamUsage are then incomplete, not empty.
	TeamsError string `json:"teams_error,omitempty"`
	// ReadErrors names the org's own reads that failed — its members, its
	// month, its webhook calls — in a stable order: the field it feeds is
	// then partial, not zero. A team's reads that failed are on that
	// team's row (teamUsageView.CountErrors).
	ReadErrors []string `json:"read_errors,omitempty"`
}

// teamUsageView is one team's month as the gate charges it on the team's
// subject — runs at admission, dollars and tokens by the runner — beside
// the ceilings the gate enforces on it. Without it an org admin sets a
// team's ceiling blind.
type teamUsageView struct {
	TeamID           string  `json:"team_id"`
	Name             string  `json:"name"`
	RunsThisMonth    int     `json:"runs_this_month"`
	CostUSDThisMonth float64 `json:"cost_usd_this_month"`
	InputTokens      int64   `json:"input_tokens_this_month"`
	OutputTokens     int64   `json:"output_tokens_this_month"`
	AggregateTokens  int64   `json:"aggregate_tokens_this_month"`
	// MonthlyRunQuota and MonthlyCostCapUSD are the team's own ceilings as
	// the gate resolves them; 0 is none of its own, the org's limit alone.
	MonthlyRunQuota   int     `json:"monthly_run_quota"`
	MonthlyCostCapUSD float64 `json:"monthly_cost_cap_usd"`
	// UsageError says the team's month could not be read: the counters
	// above are then unknown, not zero.
	UsageError string `json:"usage_error,omitempty"`
	// CountErrors names the team's other reads that failed — its active
	// runs, memory, api keys, secrets, bot bindings, webhooks — in a
	// stable order: the org's sums they feed are then partial, not zero.
	// They ride the row, so they reach only whom the row reaches.
	CountErrors []string `json:"count_errors,omitempty"`
}

type createOrgReq struct {
	Name       string `json:"name"`
	Slug       string `json:"slug,omitempty"`
	OwnerEmail string `json:"owner_email,omitempty"`
}

type updateOrgReq struct {
	Name              *string  `json:"name,omitempty"`
	Slug              *string  `json:"slug,omitempty"`
	MonthlyRunQuota   *int     `json:"monthly_run_quota,omitempty"`
	MemoryQuotaBytes  *int64   `json:"memory_quota_bytes,omitempty"`
	MonthlyCostCapUSD *float64 `json:"monthly_cost_cap_usd,omitempty"`
	// ForkAuthorRunQuota / ForkAuthorCostCapUSD: the fork review lane's
	// per-contributor bound. A NEGATIVE value (-1) is the explicit
	// `unbounded` escape hatch; 0 inherits the platform default; positive
	// is the cap. See applyForkAuthorBound.
	ForkAuthorRunQuota   *int     `json:"fork_author_run_quota,omitempty"`
	ForkAuthorCostCapUSD *float64 `json:"fork_author_cost_cap_usd,omitempty"`
}

type setOrgStatusReq struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// effectiveOrgMemoryQuota resolves the org's memory ceiling: the
// explicit per-org override when set, else the platform default.
func effectiveOrgMemoryQuota(o identity.Org) int64 {
	if o.MemoryQuotaBytes > 0 {
		return o.MemoryQuotaBytes
	}
	return knowledge.DefaultOrgAggregateQuota
}

// authStoreOrFail returns the identity store, writing a 500 and
// reporting ok=false when it isn't wired (so super-admin handlers don't
// each repeat the nil check).
func (s *Server) authStoreOrFail(w http.ResponseWriter) (identity.Store, bool) {
	st := s.authStore()
	if st == nil {
		httpError(w, http.StatusInternalServerError, "identity store unavailable")
		return nil, false
	}
	return st, true
}

// orgStoreAndOrgFromPath resolves the identity store and loads the org
// named by the request's "id" path value, writing the appropriate error
// response and returning ok=false on either failure.
func (s *Server) orgStoreAndOrgFromPath(w http.ResponseWriter, r *http.Request) (identity.Store, identity.Org, bool) {
	store, ok := s.authStoreOrFail(w)
	if !ok {
		return nil, identity.Org{}, false
	}
	o, err := store.GetOrg(r.Context(), r.PathValue("id"))
	if err != nil {
		httpError(w, mapAuthErrorStatus(err), "%s", err.Error())
		return nil, identity.Org{}, false
	}
	return store, o, true
}

// applyNonNegative copies *p into *dst when p is non-nil, rejecting
// negative values with a 400. Returns true on success (including the
// p==nil no-op), false if it already wrote an error response.
func applyNonNegative[T int | int64 | float64](w http.ResponseWriter, p *T, dst *T, field string) bool {
	if p == nil {
		return true
	}
	if *p < 0 {
		httpError(w, http.StatusBadRequest, "%s must be >= 0", field)
		return false
	}
	*dst = *p
	return true
}

// applyTenantLimit writes one tenant limit in the resolver's convention
// (ADR-175 D0): a NEGATIVE value is the explicit `unbounded` escape hatch,
// normalised to -1; 0 inherits the next layer; a positive value is the
// limit. It is the writer of every org and team limit field, the fork
// lane's bound included (ADR-162 Q4).
func applyTenantLimit[T int | float64](w http.ResponseWriter, p *T, dst *T, field string) bool {
	if p == nil {
		return true
	}
	if *p < 0 {
		*dst = -1
		return true
	}
	*dst = *p
	return true
}

// applyTenantCostLimit is applyTenantLimit for a dollar limit, which also
// refuses — 400, nothing written — a positive value the counter cannot
// enforce as a cap (orgusage.CostCapMillis): one that rounds to no
// millidollar, or one past int64 millidollars, reaches AllowRun as "no cap",
// a second spelling of the `unbounded` hatch the operator did not write.
func applyTenantCostLimit(w http.ResponseWriter, p *float64, dst *float64, field string) bool {
	if p != nil && *p > 0 {
		if _, ok := orgusage.CostCapMillis(*p); !ok {
			httpError(w, http.StatusBadRequest, "%s %v is not a cap the usage counter can enforce (it rounds to no millidollar, or past what it holds) — set at least 0.001, 0 to inherit, or -1 for unbounded", field, *p)
			return false
		}
	}
	return applyTenantLimit(w, p, dst, field)
}

// ---- handlers ----

func (s *Server) handleAdminListOrgs(w http.ResponseWriter, r *http.Request) {
	store, ok := s.authStoreOrFail(w)
	if !ok {
		return
	}
	orgs, err := store.ListOrgs(r.Context(), identity.Page{Limit: 500})
	if err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	views := make([]orgView, 0, len(orgs))
	for _, o := range orgs {
		views = append(views, toOrgView(o))
	}
	writeJSON(w, struct {
		Orgs []orgView `json:"orgs"`
	}{Orgs: views})
}

func (s *Server) handleAdminCreateOrg(w http.ResponseWriter, r *http.Request) {
	if s.authSvc == nil {
		httpError(w, http.StatusInternalServerError, "auth not configured")
		return
	}
	id, _ := auth.FromContext(r.Context())
	var req createOrgReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Name == "" {
		httpError(w, http.StatusBadRequest, "name required")
		return
	}
	ownerID := id.UserID
	if req.OwnerEmail != "" {
		u, err := s.authStore().GetUserByEmail(r.Context(), req.OwnerEmail)
		if err != nil {
			httpError(w, mapAuthErrorStatus(err), "owner: %s", err.Error())
			return
		}
		ownerID = u.ID
	}
	o, err := s.authSvc.CreateOrgFor(r.Context(), ownerID, req.Name, req.Slug)
	if err != nil {
		httpError(w, mapAuthErrorStatus(err), "%s", err.Error())
		return
	}
	s.auditPlatform(r, o.ID, "org.created", "org", o.ID, map[string]any{"name": o.Name, "owner": ownerID})
	writeJSON(w, toOrgView(o))
}

// orgDeletionGrace is how long a soft-deleted org sits restorable before the
// nightly sweeper hard-purges it.
const orgDeletionGrace = 24 * time.Hour

// handleAdminDeleteOrg SOFT-deletes an org: it is marked pending_deletion and
// blocked immediately, then the nightly sweeper hard-purges it (org + teams +
// memberships + all team-scoped data) once the 24h grace elapses. Restorable
// until then via the restore route. Super-admin only; refuses the caller's
// active org so a switch is required first (no self-lockout).
func (s *Server) handleAdminDeleteOrg(w http.ResponseWriter, r *http.Request) {
	if s.authSvc == nil {
		httpError(w, http.StatusInternalServerError, "auth not configured")
		return
	}
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if orgID == id.OrgID {
		httpError(w, http.StatusConflict, "cannot delete your active organization — switch to another org first")
		return
	}
	o, err := s.authSvc.MarkOrgForDeletion(r.Context(), orgID, orgDeletionGrace)
	if err != nil {
		httpError(w, mapAuthErrorStatus(err), "%s", err.Error())
		return
	}
	s.auditPlatform(r, orgID, "org.deletion_scheduled", "org", orgID, map[string]any{
		"name": o.Name, "purge_after": o.PurgeAfter,
	})
	writeJSON(w, toOrgView(o))
}

// handleAdminRestoreOrg cancels a pending org deletion (within the grace
// window), returning it to active. Super-admin only.
func (s *Server) handleAdminRestoreOrg(w http.ResponseWriter, r *http.Request) {
	if s.authSvc == nil {
		httpError(w, http.StatusInternalServerError, "auth not configured")
		return
	}
	orgID := r.PathValue("id")
	o, err := s.authSvc.RestoreOrg(r.Context(), orgID)
	if err != nil {
		httpError(w, mapAuthErrorStatus(err), "%s", err.Error())
		return
	}
	s.auditPlatform(r, orgID, "org.deletion_canceled", "org", orgID, map[string]any{"name": o.Name})
	writeJSON(w, toOrgView(o))
}

func (s *Server) handleAdminGetOrg(w http.ResponseWriter, r *http.Request) {
	_, o, ok := s.orgStoreAndOrgFromPath(w, r)
	if !ok {
		return
	}
	writeJSON(w, toOrgView(o))
}

func (s *Server) handleAdminUpdateOrg(w http.ResponseWriter, r *http.Request) {
	store, o, ok := s.orgStoreAndOrgFromPath(w, r)
	if !ok {
		return
	}
	var req updateOrgReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Name != nil {
		o.Name = *req.Name
	}
	if req.Slug != nil {
		o.Slug = *req.Slug
	}
	// The org's limits read the resolver's convention (ADR-175 D0): -1 is
	// the explicit `unbounded` escape hatch, distinct from 0, which inherits
	// the platform default. For the fork review lane's per-contributor
	// bound (ADR-162 Q4) the distinction is a perimeter: the bound guards
	// against an outside party, so "unset" can never mean "open".
	if !applyTenantLimit(w, req.MonthlyRunQuota, &o.MonthlyRunQuota, "monthly_run_quota") {
		return
	}
	if !applyNonNegative(w, req.MemoryQuotaBytes, &o.MemoryQuotaBytes, "memory_quota_bytes") {
		return
	}
	if !applyTenantCostLimit(w, req.MonthlyCostCapUSD, &o.MonthlyCostCapUSD, "monthly_cost_cap_usd") {
		return
	}
	if !applyTenantLimit(w, req.ForkAuthorRunQuota, &o.ForkAuthorRunQuota, "fork_author_run_quota") {
		return
	}
	if !applyTenantCostLimit(w, req.ForkAuthorCostCapUSD, &o.ForkAuthorCostCapUSD, "fork_author_cost_cap_usd") {
		return
	}
	o.UpdatedAt = time.Now().UTC()
	if err := store.UpdateOrg(r.Context(), o); err != nil {
		httpError(w, mapAuthErrorStatus(err), "%s", err.Error())
		return
	}
	// Propagate a memory-quota change to the counter the CAS actually
	// enforces. The memory store is keyed per-team-tenant, so the org's
	// ceiling is pushed onto each of its teams. No-op for the FS store.
	if req.MemoryQuotaBytes != nil {
		if setter, ok := s.memoryStore().(tenantMemoryQuotaSetter); ok {
			quota := effectiveOrgMemoryQuota(o)
			teams, err := store.ListTeamsByOrg(r.Context(), o.ID)
			if err != nil {
				s.httpErrorFor(w, r, http.StatusInternalServerError, "admin: list teams to propagate memory quota for org %s: %v", o.ID, err)
				return
			}
			for _, t := range teams {
				if err := setter.SetTenantQuota(r.Context(), t.ID, quota); err != nil {
					s.httpErrorFor(w, r, http.StatusInternalServerError, "admin: propagate memory quota for org %s team %s: %v", o.ID, t.ID, err)
					return
				}
			}
		}
	}
	s.auditPlatform(r, o.ID, "org.updated", "org", o.ID, map[string]any{
		"monthly_run_quota": o.MonthlyRunQuota, "memory_quota_bytes": o.MemoryQuotaBytes,
		"monthly_cost_cap_usd":  o.MonthlyCostCapUSD,
		"fork_author_run_quota": o.ForkAuthorRunQuota, "fork_author_cost_cap_usd": o.ForkAuthorCostCapUSD,
	})
	writeJSON(w, toOrgView(o))
}

// tenantMemoryQuotaSetter is the capability the cloud (Mongo) memory
// store implements so the org console can push a quota change onto the
// enforced counter. The FS store does not implement it.
type tenantMemoryQuotaSetter interface {
	SetTenantQuota(ctx context.Context, tenantID string, quotaBytes int64) error
}

func (s *Server) handleAdminSetOrgStatus(w http.ResponseWriter, r *http.Request) {
	store, o, ok := s.orgStoreAndOrgFromPath(w, r)
	if !ok {
		return
	}
	id, _ := auth.FromContext(r.Context())
	var req setOrgStatusReq
	if !decodeJSON(w, r, &req) {
		return
	}
	st := identity.TeamStatus(req.Status)
	if !identity.ValidTeamStatus(st) {
		httpError(w, http.StatusBadRequest, "invalid status (active|suspended|read_only)")
		return
	}
	o.Status = st
	if st == identity.TeamStatusSuspended {
		now := time.Now().UTC()
		o.SuspendedAt = &now
		o.SuspendedBy = id.UserID
		o.SuspendReason = req.Reason
	} else {
		o.SuspendedAt = nil
		o.SuspendedBy = ""
		o.SuspendReason = ""
	}
	o.UpdatedAt = time.Now().UTC()
	if err := store.UpdateOrg(r.Context(), o); err != nil {
		httpError(w, mapAuthErrorStatus(err), "%s", err.Error())
		return
	}
	if s.logger != nil {
		s.logger.Info("admin: org %s status -> %s by %s", o.ID, st, id.UserID)
	}
	s.auditPlatform(r, o.ID, "org.status_changed", "org", o.ID, map[string]any{"status": string(st), "reason": req.Reason})
	writeJSON(w, toOrgView(o))
}

func (s *Server) handleAdminOrgUsage(w http.ResponseWriter, r *http.Request) {
	store, o, ok := s.orgStoreAndOrgFromPath(w, r)
	if !ok {
		return
	}
	writeJSON(w, s.buildOrgUsageView(r.Context(), store, o))
}

func (s *Server) handleAdminOrgTeams(w http.ResponseWriter, r *http.Request) {
	store, ok := s.authStoreOrFail(w)
	if !ok {
		return
	}
	teams, err := store.ListTeamsByOrg(r.Context(), r.PathValue("id"))
	if err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	views := make([]teamSummaryView, 0, len(teams))
	for _, t := range teams {
		views = append(views, toTeamSummaryView(t))
	}
	writeJSON(w, struct {
		Teams []teamSummaryView `json:"teams"`
	}{Teams: views})
}

// tenantMemoryUsageReader is the capability the cloud memory store
// implements for the per-tenant consumption readout. The FS store
// doesn't (local mode has no per-tenant aggregate).
type tenantMemoryUsageReader interface {
	TenantUsedBytes(ctx context.Context, tenantID string) (int64, error)
}

// buildOrgUsageView assembles the usage snapshot for one org. The
// monthly run/cost counters are ORG-keyed (the single source of truth);
// the resource counts are summed across every team in the org. Each
// sub-read is best-effort and never fails the whole view: a store not
// wired leaves its field at zero, and a read that fails is named — the
// org's in ReadErrors, a team's on its row (UsageError, CountErrors),
// TeamsError for the listing — so a partial view never reads as a
// complete one.
func (s *Server) buildOrgUsageView(ctx context.Context, st identity.Store, o identity.Org) orgUsageView {
	teams, teamsErr := st.ListTeamsByOrg(ctx, o.ID)
	orgMembers, membersErr := st.ListOrgMembershipsByOrg(ctx, o.ID)
	v := orgUsageView{
		Org:                       toOrgView(o),
		Members:                   len(orgMembers),
		Teams:                     len(teams),
		EffectiveMemoryQuotaBytes: effectiveOrgMemoryQuota(o),
		MonthlyRunQuota:           s.resolveLimit(limitOrgMonthlyRuns, o, identity.Team{}).runs(),
		MonthlyCostCapUSD:         s.resolveLimit(limitOrgMonthlyCostUSD, o, identity.Team{}).usd(),
	}
	if teamsErr != nil {
		v.TeamsError = fmt.Sprintf("the org's teams could not be listed: %v", teamsErr)
	}
	if membersErr != nil {
		v.ReadErrors = append(v.ReadErrors, fmt.Sprintf("the org's members could not be listed: %v", membersErr))
	}
	now := time.Now().UTC()

	// Org-keyed monthly counters: one read, keyed by org.ID.
	if s.orgUsage != nil {
		if u, err := s.orgUsage.Usage(ctx, orgusage.OrgSubject(o.ID), now); err != nil {
			v.ReadErrors = append(v.ReadErrors, fmt.Sprintf("the org's month could not be read: %v", err))
		} else {
			v.RunsThisMonth = u.Runs
			v.CostUSDThisMonth = u.CostUSD
			v.InputTokens = u.InputTokens
			v.AggregateTokens = u.AggregateTokens
			v.OutputTokens = u.OutputTokens
		}
	}
	if s.webhookCounter != nil {
		if n, err := s.webhookCounter.OrgCount(ctx, o.ID, now); err != nil {
			v.ReadErrors = append(v.ReadErrors, fmt.Sprintf("the org's webhook calls could not be read: %v", err))
		} else {
			v.WebhookCallsThisMonth = n
		}
	}

	// Team-scoped resource counts: fan out per team and sum. Each
	// goroutine writes a distinct accumulator slot to avoid shared
	// mutation; we reduce after Wait.
	id, _ := auth.FromContext(ctx)
	type teamCounts struct {
		active, apiKeys, genericSecrets, botBindings, webhooks int
		memoryUsed                                             int64
		errs                                                   []string
	}
	counts := make([]teamCounts, len(teams))
	v.TeamUsage = make([]teamUsageView, len(teams))
	g, _ := errgroup.WithContext(ctx)
	for i := range teams {
		i := i
		t := teams[i]
		tctx := store.WithIdentity(ctx, t.ID, id.UserID)
		g.Go(func() error {
			v.TeamUsage[i] = s.teamUsage(ctx, o, t, now)
			c := &counts[i]
			failed := func(what string, err error) {
				c.errs = append(c.errs, fmt.Sprintf("%s could not be read: %v", what, err))
			}
			if counter, ok := s.cfg.Store.(activeRunCounter); ok {
				if n, err := counter.CountActiveRunsByTenant(tctx, t.ID); err != nil {
					failed("active runs", err)
				} else {
					c.active = n
				}
			}
			if reader, ok := s.memoryStore().(tenantMemoryUsageReader); ok {
				if n, err := reader.TenantUsedBytes(tctx, t.ID); err != nil {
					failed("memory used", err)
				} else {
					c.memoryUsed = n
				}
			}
			if s.apiKeys != nil {
				if keys, err := s.apiKeys.ListByTeam(tctx, t.ID, ""); err != nil {
					failed("api keys", err)
				} else {
					c.apiKeys = len(keys)
				}
			}
			if s.genericSecrets != nil {
				if secs, err := s.genericSecrets.ListByTeam(tctx, t.ID, ""); err != nil {
					failed("secrets", err)
				} else {
					c.genericSecrets = len(secs)
				}
			}
			if s.botBindings != nil {
				if bs, err := s.botBindings.ListByTenant(tctx, t.ID); err != nil {
					failed("bot bindings", err)
				} else {
					c.botBindings = len(bs)
				}
			}
			if s.webhookConfigs != nil {
				if whs, err := s.webhookConfigs.ListByTenant(tctx, t.ID); err != nil {
					failed("webhooks", err)
				} else {
					c.webhooks = len(whs)
				}
			}
			return nil
		})
	}
	_ = g.Wait()
	for i, c := range counts {
		v.TeamUsage[i].CountErrors = c.errs
		v.ActiveRuns += c.active
		v.APIKeyCount += c.apiKeys
		v.GenericSecretCount += c.genericSecrets
		v.BotBindingCount += c.botBindings
		v.WebhookCount += c.webhooks
		v.MemoryUsedBytes += c.memoryUsed
	}
	return v
}

// teamUsage reads team t's month on the subject the gate charges
// (orgusage.TeamSubject) and resolves its ceilings as the gate does. A
// failed read is reported on the row, never served as a zero month.
func (s *Server) teamUsage(ctx context.Context, o identity.Org, t identity.Team, now time.Time) teamUsageView {
	tu := teamUsageView{
		TeamID:            t.ID,
		Name:              t.Name,
		MonthlyRunQuota:   s.resolveLimit(limitTeamMonthlyRuns, o, t).runs(),
		MonthlyCostCapUSD: s.resolveLimit(limitTeamMonthlyCostUSD, o, t).usd(),
	}
	subject, ok := orgusage.TeamSubject(t.OrgID, t.ID)
	if !ok || s.orgUsage == nil {
		return tu
	}
	u, err := s.orgUsage.Usage(ctx, subject, now)
	if err != nil {
		tu.UsageError = fmt.Sprintf("the team's month could not be read: %v", err)
		return tu
	}
	tu.RunsThisMonth = u.Runs
	tu.CostUSDThisMonth = u.CostUSD
	tu.InputTokens = u.InputTokens
	tu.OutputTokens = u.OutputTokens
	tu.AggregateTokens = u.AggregateTokens
	return tu
}
