package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/budgetfloor"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/orgusage"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// ceilingRig is one org (o1) and one of its teams (t1), with distinct ids
// so a charge keyed on the wrong one shows, metered on a memory counter.
type ceilingRig struct {
	s       *Server
	ctx     context.Context
	counter *orgusage.MemoryCounter
	team    orgusage.Subject
	org     orgusage.Subject
	fork    orgusage.Subject
}

func newCeilingRig(t *testing.T, org identity.Org, team identity.Team) *ceilingRig {
	t.Helper()
	s := newOrgTestServer(t)
	counter := orgusage.NewMemoryCounter()
	s.orgUsage = counter
	now := time.Now()
	org.ID, org.Name, org.Slug, org.CreatedAt = "o1", "o1", "o1", now
	team.ID, team.OrgID, team.Name, team.Slug, team.CreatedAt = "t1", "o1", "t1", "t1", now
	if _, err := s.authStore().CreateOrg(context.Background(), org); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := s.authStore().CreateTeam(context.Background(), team); err != nil {
		t.Fatalf("seed team: %v", err)
	}
	teamSubject, _ := orgusage.TeamSubject("o1", "t1")
	return &ceilingRig{
		s: s,
		ctx: auth.WithIdentity(context.Background(), auth.Identity{
			UserID: "u1", TeamID: "t1", OrgID: "o1", Role: identity.RoleMember,
		}),
		counter: counter,
		team:    teamSubject,
		org:     orgusage.OrgSubject("o1"),
		fork:    orgusage.ForkAuthorSubject("o1", "github", "4242"),
	}
}

func (r *ceilingRig) runs(t *testing.T, s orgusage.Subject) int {
	t.Helper()
	u, err := r.counter.Usage(context.Background(), s, time.Now())
	if err != nil {
		t.Fatalf("usage %s: %v", s, err)
	}
	return u.Runs
}

func (r *ceilingRig) spend(t *testing.T, s orgusage.Subject, usd float64) {
	t.Helper()
	if err := r.counter.AddSpend(context.Background(), s, time.Now(), usd, 0, 0, 0); err != nil {
		t.Fatalf("spend: %v", err)
	}
}

func forkLaunch() launchSubject {
	return launchSubject{
		Trust:      store.RunTrustFork,
		ForkAuthor: &webhooks.ForkAuthorRef{Provider: "github", AuthorID: "4242"},
	}
}

// failingOn is a MemoryCounter whose AllowRun errors on one subject.
type failingOn struct {
	*orgusage.MemoryCounter
	subject orgusage.Subject
}

func (c *failingOn) AllowRun(ctx context.Context, s orgusage.Subject, when time.Time, maxRuns int, maxCost int64) (orgusage.DenyReason, error) {
	if s == c.subject {
		return orgusage.DenyNone, errGateStoreDown
	}
	return c.MemoryCounter.AllowRun(ctx, s, when, maxRuns, maxCost)
}

// ADR-175 D2: every refusal that follows a charge hands back every run the
// launch took — the team's ceiling counter included — and a refusal in the
// team's name costs the org nothing. Each row seeds one run already spent,
// launches once into a refusal, and reads the documents back: the team's
// and the org's run counts must be where they were. Red when a branch
// skips releaseCharges, releases only the org, or charges the org before
// the team.
func TestTeamCeiling_EveryRefusalHandsBackEveryCharge(t *testing.T) {
	cases := []struct {
		name   string
		org    identity.Org
		team   identity.Team
		subj   launchSubject
		before func(t *testing.T, r *ceilingRig)
		reason string
	}{
		{
			name:   "the team's run ceiling",
			team:   identity.Team{MonthlyRunQuota: 1},
			reason: denyTeamMonthlyRunQuota,
		},
		{
			name: "the team's cost ceiling",
			team: identity.Team{MonthlyCostCapUSD: 5},
			before: func(t *testing.T, r *ceilingRig) {
				r.spend(t, r.team, 5)
			},
			reason: denyTeamMonthlyCostCap,
		},
		{
			name:   "the org's run quota, after the team's charge",
			org:    identity.Org{MonthlyRunQuota: 1},
			team:   identity.Team{MonthlyRunQuota: 10},
			reason: denyMonthlyRunQuota,
		},
		{
			name: "the org's cost cap, after the team's charge",
			org:  identity.Org{MonthlyCostCapUSD: 5},
			before: func(t *testing.T, r *ceilingRig) {
				r.spend(t, r.org, 5)
			},
			reason: denyMonthlyCostCap,
		},
		{
			name: "the fork author's run bound, after the team's and the org's",
			org:  identity.Org{ForkAuthorRunQuota: 1},
			subj: forkLaunch(),
			before: func(t *testing.T, r *ceilingRig) {
				if _, err := r.counter.AllowRun(context.Background(), r.fork, time.Now(), 0, 0); err != nil {
					t.Fatal(err)
				}
			},
			reason: denyForkAuthorRuns,
		},
		{
			name: "the fork author's dollar bound, after the team's and the org's",
			org:  identity.Org{ForkAuthorCostCapUSD: 1},
			subj: forkLaunch(),
			before: func(t *testing.T, r *ceilingRig) {
				r.spend(t, r.fork, 1)
			},
			reason: denyForkAuthorCost,
		},
		{
			name: "an untrusted launch whose org metering errors",
			subj: forkLaunch(),
			before: func(t *testing.T, r *ceilingRig) {
				r.s.orgUsage = &failingOn{MemoryCounter: r.counter, subject: r.org}
			},
			reason: denyForkMeteringError,
		},
		{
			name: "an untrusted launch whose author metering errors",
			subj: forkLaunch(),
			before: func(t *testing.T, r *ceilingRig) {
				r.s.orgUsage = &failingOn{MemoryCounter: r.counter, subject: r.fork}
			},
			reason: denyForkMeteringError,
		},
		{
			name: "an untrusted launch whose team metering errors",
			subj: forkLaunch(),
			before: func(t *testing.T, r *ceilingRig) {
				r.s.orgUsage = &failingOn{MemoryCounter: r.counter, subject: r.team}
			},
			reason: denyForkMeteringError,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newCeilingRig(t, tc.org, tc.team)
			// One run already spent on the team and the org.
			for _, s := range []orgusage.Subject{r.team, r.org} {
				if _, err := r.counter.AllowRun(context.Background(), s, time.Now(), 0, 0); err != nil {
					t.Fatal(err)
				}
			}
			if tc.before != nil {
				tc.before(t, r)
			}
			forkBefore := r.runs(t, r.fork)
			adm, d := r.s.gateLaunch(r.ctx, tc.subj)
			if d == nil || d.reason != tc.reason {
				t.Fatalf("denial = %+v (admission %+v), want %s", d, adm, tc.reason)
			}
			if got := r.runs(t, r.team); got != 1 {
				t.Errorf("team ceiling counter = %d runs after the refusal, want 1 — a charge was kept", got)
			}
			if got := r.runs(t, r.org); got != 1 {
				t.Errorf("org counter = %d runs after the refusal, want 1 — a charge was kept", got)
			}
			if got := r.runs(t, r.fork); got != forkBefore {
				t.Errorf("fork author counter = %d runs after the refusal, want %d", got, forkBefore)
			}
		})
	}
}

// A refusal in the team's name is a 402 that names the team's ceiling and
// resets next month.
func TestTeamCeiling_TheRefusalNamesTheTeamsCeiling(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{MonthlyRunQuota: 1})
	if _, d := r.s.gateLaunch(r.ctx, launchSubject{}); d != nil {
		t.Fatalf("first launch refused: %+v", d)
	}
	_, d := r.s.gateLaunch(r.ctx, launchSubject{})
	if d == nil || d.status != http.StatusPaymentRequired || d.reason != denyTeamMonthlyRunQuota ||
		!strings.Contains(d.detail, "team's monthly run ceiling (1)") || !d.resetAt.After(time.Now()) {
		t.Fatalf("denial = %+v, want a 402 naming the team's ceiling of 1, reset next month", d)
	}
}

// An admitted launch's rollback hands back the team's run with the org's
// and the fork author's: the handle owns every charge.
func TestTeamCeiling_RollbackHandsBackTheTeamsRun(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{MonthlyRunQuota: 5})
	adm, d := r.s.gateLaunch(r.ctx, forkLaunch())
	if d != nil {
		t.Fatalf("launch refused: %+v", d)
	}
	for _, s := range []orgusage.Subject{r.team, r.org, r.fork} {
		if got := r.runs(t, s); got != 1 {
			t.Fatalf("%s = %d runs after the admission, want 1", s, got)
		}
	}
	adm.rollback(r.s.gateWarn())
	for _, s := range []orgusage.Subject{r.team, r.org, r.fork} {
		if got := r.runs(t, s); got != 0 {
			t.Errorf("%s = %d runs after the rollback, want 0", s, got)
		}
	}
}

// A ceiling the team did not set never refuses in the team's name: a team
// at 0 (inherit) or -1 (explicitly none) is held by the org's limit alone,
// under the org's token, even when it is the org's only spender.
func TestTeamCeiling_AnUnsetCeilingNeverRefusesInTheTeamsName(t *testing.T) {
	for _, ceiling := range []int{0, -1} {
		r := newCeilingRig(t, identity.Org{MonthlyRunQuota: 1}, identity.Team{MonthlyRunQuota: ceiling})
		if _, d := r.s.gateLaunch(r.ctx, launchSubject{}); d != nil {
			t.Fatalf("ceiling %d: first launch refused: %+v", ceiling, d)
		}
		if _, d := r.s.gateLaunch(r.ctx, launchSubject{}); d == nil || d.reason != denyMonthlyRunQuota {
			t.Fatalf("ceiling %d: denial = %+v, want the org's %s", ceiling, d, denyMonthlyRunQuota)
		}
		if got := r.runs(t, r.team); got != 1 {
			t.Fatalf("ceiling %d: team counter = %d, want the one admitted run metered", ceiling, got)
		}
	}
}

// A dollar floor subtracts from the org's cost cap, never from a team's
// ceiling (ADR-175 D2): with $50 of the org's $200 held for another bot, a
// team at $55 of its $60 ceiling is still admitted. Red when the reserve
// is taken off the team's ceiling (60 − 50 = 10 < 55).
func TestTeamCeiling_TheFloorNeverSubtractsFromATeamCeiling(t *testing.T) {
	r := newCeilingRig(t, identity.Org{MonthlyCostCapUSD: 200}, identity.Team{MonthlyCostCapUSD: 60})
	withFloor(t, r.s, budgetfloor.Policy{Reservations: []budgetfloor.Reservation{
		{BotID: "other", Reserve: budgetfloor.Reserve{MonthlyUSD: 50}},
	}})
	r.spend(t, r.team, 55)
	r.spend(t, r.org, 55)
	if _, d := r.s.gateLaunch(r.ctx, launchSubject{BotID: "mine"}); d != nil {
		t.Fatalf("denial = %+v, want the team admitted under its own $60 ceiling", d)
	}
}

// A team linked to no org meters its whole budget on its own key and has
// no ceiling counter: nothing is charged beside the org key.
func TestTeamCeiling_AnOrglessTeamHasNoCeilingCounter(t *testing.T) {
	s := newOrgTestServer(t)
	counter := orgusage.NewMemoryCounter()
	s.orgUsage = counter
	if _, err := s.authStore().CreateTeam(context.Background(), identity.Team{
		ID: "solo", Name: "solo", Slug: "solo", MonthlyRunQuota: 1, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	ctx := auth.WithIdentity(context.Background(), auth.Identity{UserID: "u1", TeamID: "solo", Role: identity.RoleMember})
	adm, d := s.gateLaunch(ctx, launchSubject{})
	if d != nil {
		t.Fatalf("refused: %+v", d)
	}
	if adm == nil || len(adm.charged) != 1 || adm.charged[0] != orgusage.OrgSubject("solo") {
		t.Fatalf("handle = %+v, want the team's own key charged as the org, alone", adm)
	}
}

// The resolver's truth table (ADR-175 D0): a tenant layer's positive value
// is the limit, its negative value is explicitly unbounded, 0 inherits;
// the env layer's positive value is the limit, anything else is none.
func TestResolveLimit_FoldsTheLayersInOrder(t *testing.T) {
	s := &Server{orgDefaults: OrgLimitDefaults{
		MaxConcurrentRuns: 8, LaunchRatePerMin: 0, MonthlyRunQuota: 100, MonthlyCostCapUSD: 50,
		ForkAuthorRunQuota: 20, ForkAuthorCostCapUSD: 0,
	}}
	cases := []struct {
		name string
		f    limitField
		org  identity.Org
		team identity.Team
		want resolvedLimit
	}{
		{"team value wins", limitTeamConcurrency, identity.Org{}, identity.Team{MaxConcurrentRuns: 3}, resolvedLimit{3, true, limitLayerTeam}},
		{"team 0 inherits the env", limitTeamConcurrency, identity.Org{}, identity.Team{}, resolvedLimit{8, true, limitLayerEnv}},
		{"env 0 is no limit", limitTeamLaunchRate, identity.Org{}, identity.Team{}, resolvedLimit{0, false, limitLayerBuiltin}},
		// #4008: the team's own value never lifts it past an env default,
		// whenever that default was set.
		{"team -1 cannot lift past the env", limitTeamConcurrency, identity.Org{}, identity.Team{MaxConcurrentRuns: -1}, resolvedLimit{8, true, limitLayerEnv}},
		{"team value above the env is held at the env", limitTeamConcurrency, identity.Org{}, identity.Team{MaxConcurrentRuns: math.MaxInt32}, resolvedLimit{8, true, limitLayerEnv}},
		{"team value with no env is the cap", limitTeamLaunchRate, identity.Org{}, identity.Team{LaunchRatePerMin: 1000}, resolvedLimit{1000, true, limitLayerTeam}},
		{"team -1 with no env is unbounded", limitTeamLaunchRate, identity.Org{}, identity.Team{LaunchRatePerMin: -1}, resolvedLimit{0, false, limitLayerTeam}},
		// #3753: the platform's override decides, past the env if it says so.
		{"an override lifts past the env", limitTeamConcurrency, identity.Org{}, identity.Team{MaxConcurrentRuns: 3, MaxConcurrentRunsOverride: 50}, resolvedLimit{50, true, limitLayerOverride}},
		{"an override wins below the team's own value", limitTeamConcurrency, identity.Org{}, identity.Team{MaxConcurrentRuns: 5, MaxConcurrentRunsOverride: 2}, resolvedLimit{2, true, limitLayerOverride}},
		{"an override -1 is unbounded over the env", limitTeamConcurrency, identity.Org{}, identity.Team{MaxConcurrentRunsOverride: -1}, resolvedLimit{0, false, limitLayerOverride}},
		{"the rate override is the rate's", limitTeamLaunchRate, identity.Org{}, identity.Team{LaunchRatePerMin: 5, LaunchRatePerMinOverride: 30, MaxConcurrentRunsOverride: 99}, resolvedLimit{30, true, limitLayerOverride}},
		{"the concurrency override is the concurrency's", limitTeamConcurrency, identity.Org{}, identity.Team{LaunchRatePerMinOverride: 30}, resolvedLimit{8, true, limitLayerEnv}},
		{"org value wins", limitOrgMonthlyRuns, identity.Org{MonthlyRunQuota: 7}, identity.Team{}, resolvedLimit{7, true, limitLayerOrg}},
		{"org -1 is unbounded over the env", limitOrgMonthlyCostUSD, identity.Org{MonthlyCostCapUSD: -1}, identity.Team{}, resolvedLimit{0, false, limitLayerOrg}},
		{"org 0 inherits the env", limitOrgMonthlyCostUSD, identity.Org{}, identity.Team{}, resolvedLimit{50, true, limitLayerEnv}},
		{"the org's monthly field ignores the team's ceiling", limitOrgMonthlyRuns, identity.Org{}, identity.Team{MonthlyRunQuota: 3}, resolvedLimit{100, true, limitLayerEnv}},
		{"a team ceiling is the team's", limitTeamMonthlyRuns, identity.Org{MonthlyRunQuota: 7}, identity.Team{MonthlyRunQuota: 3}, resolvedLimit{3, true, limitLayerTeam}},
		{"an unset team ceiling inherits nothing from the org", limitTeamMonthlyRuns, identity.Org{MonthlyRunQuota: 7}, identity.Team{}, resolvedLimit{0, false, limitLayerBuiltin}},
		{"an unset team cost ceiling inherits nothing from the env", limitTeamMonthlyCostUSD, identity.Org{}, identity.Team{}, resolvedLimit{0, false, limitLayerBuiltin}},
		{"fork bound: org 0 inherits the env", limitForkAuthorRuns, identity.Org{}, identity.Team{}, resolvedLimit{20, true, limitLayerEnv}},
		{"fork bound: org -1 is the hatch", limitForkAuthorRuns, identity.Org{ForkAuthorRunQuota: -1}, identity.Team{}, resolvedLimit{0, false, limitLayerOrg}},
		{"fork bound: env unbounded literal", limitForkAuthorCostUSD, identity.Org{}, identity.Team{}, resolvedLimit{0, false, limitLayerBuiltin}},
	}
	for _, tc := range cases {
		if got := s.resolveLimit(tc.f, tc.org, tc.team); got != tc.want {
			t.Errorf("%s: resolveLimit = %+v, want %+v", tc.name, got, tc.want)
		}
	}
	// A count past what an int holds stays the largest cap, never a
	// wrapped negative that reads as no cap.
	if got := (resolvedLimit{value: math.MaxInt64, bounded: true}).runs(); got != math.MaxInt {
		t.Errorf("runs() of MaxInt64 = %d, want %d", got, math.MaxInt)
	}
}

// Only the resolver reads the platform defaults (ADR-175 D0: "a grep
// proves it"): any other read of Server.orgDefaults in this package is a
// second fold that will drift from the first.
func TestOrgDefaults_AreReadOnlyByTheResolver(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "limit_resolver.go" {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		checked++
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "orgDefaults" {
				t.Errorf("%s reads orgDefaults outside the resolver — fold it through resolveLimit", fset.Position(sel.Pos()))
			}
			return true
		})
	}
	if checked < 10 {
		t.Fatalf("checked %d files, want the package's — the guard read nothing", checked)
	}
}

// The caps route (ADR-175 D0 and D2): a monthly ceiling sits under the
// org's resolved limit, -1 for a ceiling is always allowed, an executor
// cap may not lift the team past the platform ceiling — an explicit
// unbounded included — and a dollar ceiling the counter cannot enforce is
// refused. Each refusal writes nothing.
func TestTeamCaps_TheClampReadsTheResolvedLayerAbove(t *testing.T) {
	cases := []struct {
		name     string
		org      identity.Org
		defaults OrgLimitDefaults
		body     string
		code     int
	}{
		{"a ceiling under the org's quota", identity.Org{MonthlyRunQuota: 100}, OrgLimitDefaults{}, `{"monthly_run_quota":100}`, http.StatusOK},
		{"a ceiling over the org's quota", identity.Org{MonthlyRunQuota: 100}, OrgLimitDefaults{}, `{"monthly_run_quota":101}`, http.StatusUnprocessableEntity},
		{"a ceiling over the env default the org inherits", identity.Org{}, OrgLimitDefaults{MonthlyRunQuota: 50}, `{"monthly_run_quota":51}`, http.StatusUnprocessableEntity},
		{"any ceiling under an explicitly unbounded org", identity.Org{MonthlyRunQuota: -1}, OrgLimitDefaults{MonthlyRunQuota: 50}, `{"monthly_run_quota":5000}`, http.StatusOK},
		{"no ceiling at the team, under a bounded org", identity.Org{MonthlyRunQuota: 100}, OrgLimitDefaults{}, `{"monthly_run_quota":-1}`, http.StatusOK},
		{"a dollar ceiling over the org's cap", identity.Org{MonthlyCostCapUSD: 50}, OrgLimitDefaults{}, `{"monthly_cost_cap_usd":50.01}`, http.StatusUnprocessableEntity},
		{"a dollar ceiling the counter cannot enforce", identity.Org{}, OrgLimitDefaults{}, `{"monthly_cost_cap_usd":0.0001}`, http.StatusBadRequest},
		{"an executor cap at the platform ceiling", identity.Org{}, OrgLimitDefaults{MaxConcurrentRuns: 10}, `{"max_concurrent_runs":10}`, http.StatusOK},
		{"an executor cap over the platform ceiling", identity.Org{}, OrgLimitDefaults{MaxConcurrentRuns: 10}, `{"max_concurrent_runs":11}`, http.StatusUnprocessableEntity},
		{"an explicit unbounded under a platform ceiling", identity.Org{}, OrgLimitDefaults{LaunchRatePerMin: 30}, `{"launch_rate_per_min":-1}`, http.StatusUnprocessableEntity},
		{"an explicit unbounded executor cap with no platform default", identity.Org{}, OrgLimitDefaults{}, `{"max_concurrent_runs":-1}`, http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newOrgTestServer(t)
			s.orgDefaults = tc.defaults
			ctx := context.Background()
			tc.org.ID, tc.org.Name, tc.org.Slug, tc.org.CreatedAt = "o1", "o1", "o1", time.Now()
			if _, err := s.authStore().CreateOrg(ctx, tc.org); err != nil {
				t.Fatal(err)
			}
			if _, err := s.authStore().CreateTeam(ctx, identity.Team{ID: "t1", OrgID: "o1", Name: "t1", Slug: "t1", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := s.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "orgadmin", OrgID: "o1", Role: identity.OrgRoleAdmin}); err != nil {
				t.Fatal(err)
			}
			req := orgReq(orgAdminCtx(), http.MethodPatch, "/api/orgs/o1/teams/t1/caps", tc.body, "o1")
			req.SetPathValue("team_id", "t1")
			w := httptest.NewRecorder()
			s.handleUpdateOrgTeamCaps(w, req)
			if w.Code != tc.code {
				t.Fatalf("code = %d body=%s, want %d", w.Code, w.Body.String(), tc.code)
			}
			got, err := s.authStore().GetTeam(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			wrote := got.MonthlyRunQuota != 0 || got.MonthlyCostCapUSD != 0 || got.MaxConcurrentRuns != 0 || got.LaunchRatePerMin != 0
			if wrote != (tc.code == http.StatusOK) {
				t.Fatalf("stored %+v after a %d — a refusal wrote, or an acceptance did not", got, w.Code)
			}
		})
	}
}

// Deleting a team purges its ceiling counter (ADR-175 D2) once the team is
// gone, and nothing else: the org's counter and a sibling team's stay. A
// purge that fails still answers the deletion, which happened; a deletion
// that fails half-way leaves the live team's month untouched.
func TestDeleteTeam_PurgesItsCeilingCounter(t *testing.T) {
	cases := []struct {
		name       string
		failPurge  bool
		failDelete bool
	}{
		{"purged", false, false},
		{"a failed purge still deletes", true, false},
		{"a failed deletion keeps the month", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newCeilingRig(t, identity.Org{}, identity.Team{})
			ctx := context.Background()
			if _, err := r.s.authStore().CreateTeam(ctx, identity.Team{ID: "t2", OrgID: "o1", Name: "t2", Slug: "t2", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := r.s.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "orgadmin", OrgID: "o1", Role: identity.OrgRoleAdmin}); err != nil {
				t.Fatal(err)
			}
			sibling, _ := orgusage.TeamSubject("o1", "t2")
			for _, s := range []orgusage.Subject{r.team, r.org, sibling} {
				if _, err := r.counter.AllowRun(ctx, s, time.Now(), 0, 0); err != nil {
					t.Fatal(err)
				}
			}
			if tc.failPurge {
				r.s.orgUsage = purgeFails{r.counter}
			}
			if tc.failDelete {
				withIdentityStore(t, r.s, deleteFails{r.s.authStore()})
			}
			req := orgReq(auth.WithIdentity(ctx, auth.Identity{UserID: "orgadmin", TeamID: "t2", OrgID: "o1"}), http.MethodDelete, "/api/teams/t1", "", "t1")
			req.SetPathValue("id", "t1")
			w := httptest.NewRecorder()
			r.s.handleDeleteTeam(w, req)
			_, getErr := r.s.authStore().GetTeam(ctx, "t1")
			wantTeamRuns := 0
			switch {
			case tc.failDelete:
				if w.Code < 400 || getErr != nil {
					t.Fatalf("failed deletion: code=%d body=%s team err=%v, want an error and the team kept", w.Code, w.Body.String(), getErr)
				}
				wantTeamRuns = 1
			default:
				if w.Code >= 300 || getErr == nil {
					t.Fatalf("delete: code=%d body=%s team err=%v, want the team deleted", w.Code, w.Body.String(), getErr)
				}
				if tc.failPurge {
					wantTeamRuns = 1
				}
			}
			if got := r.runs(t, r.team); got != wantTeamRuns {
				t.Fatalf("the team's ceiling counter holds %d runs, want %d", got, wantTeamRuns)
			}
			for _, kept := range []orgusage.Subject{r.org, sibling} {
				if got := r.runs(t, kept); got != 1 {
					t.Fatalf("%s holds %d runs after deleting t1, want 1 — the deletion reached a counter it does not own", kept, got)
				}
			}
		})
	}
}

type purgeFails struct{ *orgusage.MemoryCounter }

func (purgeFails) PurgeSubject(context.Context, orgusage.Subject) error { return errGateStoreDown }

// withIdentityStore rebuilds s's auth service over st.
func withIdentityStore(t *testing.T, s *Server, st identity.Store) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(key), 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := auth.NewService(auth.Config{Store: st, Sessions: auth.NewMemorySessionStore(), Signer: signer, SignupMode: auth.SignupOpen, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	s.authSvc = svc
}

// deleteFails is an identity store whose DeleteTeam errors.
type deleteFails struct{ identity.Store }

func (deleteFails) DeleteTeam(context.Context, string) error { return errGateStoreDown }

// The team's subject is composed from the team's own org link, so its
// ceiling holds when the org document cannot be read (org_read fails
// open): the second launch is refused in the team's name. Red when the
// subject is composed from the org read instead of Team.OrgID.
func TestTeamCeiling_HoldsWhenTheOrgIsUnreadable(t *testing.T) {
	s, _, orgDown, ctx, _ := failOpenServer(t)
	one := 1
	if _, err := s.authStore().PatchTeam(context.Background(), "t1", identity.TeamPatch{MonthlyRunQuota: &one}); err != nil {
		t.Fatal(err)
	}
	orgDown.Store(true)
	if _, d := s.gateLaunch(ctx, launchSubject{}); d != nil {
		t.Fatalf("first launch refused: %+v", d)
	}
	if _, d := s.gateLaunch(ctx, launchSubject{}); d == nil || d.reason != denyTeamMonthlyRunQuota {
		t.Fatalf("denial = %+v, want the team's ceiling to hold with the org unreadable", d)
	}
}

// The org's monthly limits take the explicit unbounded through the
// super-admin route (ADR-175 D0): -1 is stored and lifts the platform
// default, so a second launch passes an env quota of 1; a dollar cap the
// counter cannot enforce is refused.
func TestAdminOrg_MonthlyLimitsTakeTheExplicitUnbounded(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{})
	r.s.orgDefaults = OrgLimitDefaults{MonthlyRunQuota: 1, MonthlyCostCapUSD: 1}
	patch := func(body string) int {
		w := httptest.NewRecorder()
		r.s.handleAdminUpdateOrg(w, orgReq(superAdminCtx(), http.MethodPatch, "/api/admin/orgs/o1", body, "o1"))
		return w.Code
	}
	if code := patch(`{"monthly_cost_cap_usd":0.0001}`); code != http.StatusBadRequest {
		t.Fatalf("an unenforceable dollar cap: code=%d, want 400", code)
	}
	if code := patch(`{"monthly_run_quota":-5,"monthly_cost_cap_usd":-1}`); code != http.StatusOK {
		t.Fatalf("the explicit unbounded: code=%d, want 200", code)
	}
	o, err := r.s.authStore().GetOrg(context.Background(), "o1")
	if err != nil || o.MonthlyRunQuota != -1 || o.MonthlyCostCapUSD != -1 {
		t.Fatalf("stored %+v (%v), want both limits at -1", o, err)
	}
	r.spend(t, r.org, 5)
	for i := 0; i < 2; i++ {
		if _, d := r.s.gateLaunch(r.ctx, launchSubject{}); d != nil {
			t.Fatalf("launch #%d refused under an explicitly unbounded org: %+v", i, d)
		}
	}
}

// The usage view shows the resolved limits: the org's own value, the env
// default it inherits, or 0 for unbounded — an explicit -1 included, which
// must not read as the env default it lifts.
func TestOrgUsageView_ShowsTheResolvedLimits(t *testing.T) {
	s := newOrgTestServer(t)
	s.orgDefaults = OrgLimitDefaults{MonthlyRunQuota: 50, MonthlyCostCapUSD: 20}
	for _, tc := range []struct {
		org     identity.Org
		runs    int
		costUSD float64
	}{
		{identity.Org{ID: "a", MonthlyRunQuota: 7, MonthlyCostCapUSD: 3}, 7, 3},
		{identity.Org{ID: "b"}, 50, 20},
		{identity.Org{ID: "c", MonthlyRunQuota: -1, MonthlyCostCapUSD: -1}, 0, 0},
	} {
		v := s.buildOrgUsageView(context.Background(), s.authStore(), tc.org)
		if v.MonthlyRunQuota != tc.runs || v.MonthlyCostCapUSD != tc.costUSD {
			t.Errorf("org %s: view shows %d runs / $%v, want %d / $%v", tc.org.ID, v.MonthlyRunQuota, v.MonthlyCostCapUSD, tc.runs, tc.costUSD)
		}
	}
}

// failingUsageOn is a MemoryCounter whose Usage errors on one subject.
type failingUsageOn struct {
	*orgusage.MemoryCounter
	subject orgusage.Subject
}

func (c *failingUsageOn) Usage(ctx context.Context, s orgusage.Subject, when time.Time) (orgusage.MonthlyUsage, error) {
	if s == c.subject {
		return orgusage.MonthlyUsage{}, errGateStoreDown
	}
	return c.MemoryCounter.Usage(ctx, s, when)
}

// orgUsageTeams launches twice in team t1 and once in a second team t2 of
// org o1 through the gate, charges $3.25 on t1's subject as the runner
// does, and answers the team_usage rows the org usage route serves an org
// admin. The two teams carry distinct numbers, so a month read on the
// wrong subject — the org's, the other team's — shows.
func orgUsageTeams(t *testing.T, r *ceilingRig) []map[string]any {
	t.Helper()
	ctx := context.Background()
	if _, err := r.s.authStore().CreateTeam(ctx, identity.Team{ID: "t2", OrgID: "o1", Name: "t2", Slug: "t2", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("seed t2: %v", err)
	}
	if err := r.s.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "orgadmin", OrgID: "o1", Role: identity.OrgRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	t2 := auth.WithIdentity(ctx, auth.Identity{UserID: "u2", TeamID: "t2", OrgID: "o1", Role: identity.RoleMember})
	for _, lctx := range []context.Context{r.ctx, r.ctx, t2} {
		if _, d := r.s.gateLaunch(lctx, launchSubject{}); d != nil {
			t.Fatalf("launch refused: %+v", d)
		}
	}
	r.spend(t, r.team, 3.25)
	w := httptest.NewRecorder()
	r.s.handleOrgUsage(w, orgReq(orgAdminCtx(), http.MethodGet, "/api/orgs/o1/usage", "", "o1"))
	var got struct {
		Runs      float64          `json:"runs_this_month"`
		TeamUsage []map[string]any `json:"team_usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
	if got.Runs != 3 {
		t.Fatalf("org runs_this_month = %v, want 3 (both teams' launches)", got.Runs)
	}
	if len(got.TeamUsage) != 2 || got.TeamUsage[0]["team_id"] != "t1" || got.TeamUsage[1]["team_id"] != "t2" {
		t.Fatalf("team_usage = %v, want the rows of t1 then t2", got.TeamUsage)
	}
	return got.TeamUsage
}

// #4022: the org usage view shows each team's month — runs charged at
// admission, dollars charged by the runner — on the subject the gate
// meters, beside the team's own ceilings as the gate resolves them. Red
// when a row reads the org's month or another team's, or drops a ceiling.
func TestOrgUsageView_EachTeamsMonthBesideItsCeilings(t *testing.T) {
	r := newCeilingRig(t, identity.Org{MonthlyRunQuota: 100}, identity.Team{MonthlyRunQuota: 40, MonthlyCostCapUSD: 12.5})
	rows := orgUsageTeams(t, r)
	want := []map[string]any{
		{"runs_this_month": float64(2), "cost_usd_this_month": 3.25, "monthly_run_quota": float64(40), "monthly_cost_cap_usd": 12.5},
		{"runs_this_month": float64(1), "cost_usd_this_month": float64(0), "monthly_run_quota": float64(0), "monthly_cost_cap_usd": float64(0)},
	}
	for i, w := range want {
		for k, v := range w {
			if rows[i][k] != v {
				t.Errorf("%s %s = %v, want %v", rows[i]["team_id"], k, rows[i][k], v)
			}
		}
		if e, ok := rows[i]["usage_error"]; ok {
			t.Errorf("%s usage_error = %v on a healthy read", rows[i]["team_id"], e)
		}
	}
}

// A team whose month cannot be read says so on its row, and the other
// teams' rows still answer: an unreadable month is unknown, never a zero
// an admin would set a ceiling against.
func TestOrgUsageView_AnUnreadableTeamMonthIsReportedNotZero(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{})
	t2Subject, _ := orgusage.TeamSubject("o1", "t2")
	r.s.orgUsage = &failingUsageOn{MemoryCounter: r.counter, subject: t2Subject}
	rows := orgUsageTeams(t, r)
	if rows[0]["runs_this_month"] != float64(2) || rows[0]["usage_error"] != nil {
		t.Errorf("t1 = %v, want its 2 runs and no error: one team's failed read must not blank the others", rows[0])
	}
	if e, _ := rows[1]["usage_error"].(string); !strings.Contains(e, "could not be read") {
		t.Errorf("t2 usage_error = %q, want the failed read named", e)
	}
}

// unlistableTeams is an identity store that cannot list an org's teams.
type unlistableTeams struct{ identity.Store }

func (unlistableTeams) ListTeamsByOrg(context.Context, string) ([]identity.Team, error) {
	return nil, errGateStoreDown
}

// An org whose teams cannot be listed says so: its team count, per-team
// sums and team rows are then partial, not an org with no team.
func TestOrgUsageView_AnUnlistableTeamSetIsReported(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{})
	o, err := r.s.authStore().GetOrg(context.Background(), "o1")
	if err != nil {
		t.Fatal(err)
	}
	v := r.s.buildOrgUsageView(context.Background(), unlistableTeams{r.s.authStore()}, o)
	if !strings.Contains(v.TeamsError, "could not be listed") {
		t.Fatalf("TeamsError = %q, want the failed listing named", v.TeamsError)
	}
}

// #4008, through the org admin's route: an executor cap written while no
// platform default was set is held at the default the platform sets
// afterwards — the stored value no longer keeps the team past it.
func TestTeamCaps_AValueWrittenBeforeADefaultIsHeldAtIt(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{})
	if err := r.s.authStore().UpsertOrgMembership(context.Background(), identity.OrgMembership{UserID: "orgadmin", OrgID: "o1", Role: identity.OrgRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	req := orgReq(orgAdminCtx(), http.MethodPatch, "/api/orgs/o1/teams/t1/caps", `{"max_concurrent_runs":9223372036854775807}`, "o1")
	req.SetPathValue("team_id", "t1")
	w := httptest.NewRecorder()
	r.s.handleUpdateOrgTeamCaps(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("with no default the write is accepted: code=%d body=%s", w.Code, w.Body.String())
	}
	r.s.orgDefaults = OrgLimitDefaults{MaxConcurrentRuns: 10}
	tm, err := r.s.authStore().GetTeam(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	o, err := r.s.authStore().GetOrg(context.Background(), "o1")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.s.resolveLimit(limitTeamConcurrency, o, tm); got != (resolvedLimit{10, true, limitLayerEnv}) {
		t.Fatalf("the gate's concurrency cap = %+v, want the later default 10 — the stored %d must not keep the team past it", got, tm.MaxConcurrentRuns)
	}
}

// Revi on #4090: the org usage route admits any org member and any token
// pinned to one of the org's teams. A team's month is shown to the org's
// admins and to whoever can view that team — never to a sibling team's
// member, nor through a token pinned to another team. Red when the rows are
// not filtered, or filtered by the org standing alone. The same holds for
// a team's reads that failed (Revi on #4100): they ride the team's row.
func TestOrgUsageView_ATeamsMonthIsShownToWhoCanViewTheTeam(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{})
	r.s.apiKeys = unlistableKeysOf{ApiKeyStore: secrets.NewMemoryApiKeyStore(), team: "t2"}
	ctx := context.Background()
	st := r.s.authStore()
	if _, err := st.CreateTeam(ctx, identity.Team{ID: "t2", OrgID: "o1", Name: "t2", Slug: "t2", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, om := range []identity.OrgMembership{
		{UserID: "orgadmin", OrgID: "o1", Role: identity.OrgRoleAdmin},
		{UserID: "m1", OrgID: "o1", Role: identity.OrgRoleMember},
		{UserID: "both", OrgID: "o1", Role: identity.OrgRoleMember},
	} {
		if err := st.UpsertOrgMembership(ctx, om); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []identity.Membership{
		{UserID: "m1", TeamID: "t1", Role: identity.RoleMember},
		{UserID: "both", TeamID: "t1", Role: identity.RoleMember},
		{UserID: "both", TeamID: "t2", Role: identity.RoleMember},
	} {
		if err := st.UpsertMembership(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// rows answers the team ids of the member route's team_usage and the
	// whole body: t2's key listing fails, so its read error is in the body
	// exactly for whom its row is.
	rows := func(id auth.Identity) ([]string, string) {
		t.Helper()
		w := httptest.NewRecorder()
		r.s.handleOrgUsage(w, orgReq(auth.WithIdentity(ctx, id), http.MethodGet, "/api/orgs/o1/usage", "", "o1"))
		var got struct {
			TeamUsage []teamUsageView `json:"team_usage"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: code=%d body=%s err=%v", id.UserID, w.Code, w.Body.String(), err)
		}
		var ids []string
		for _, u := range got.TeamUsage {
			ids = append(ids, u.TeamID)
		}
		return ids, w.Body.String()
	}
	const t2ReadError = "api keys could not be read"
	for _, tc := range []struct {
		name        string
		id          auth.Identity
		want        []string
		seesT2Error bool
	}{
		{"the org admin sees every team", auth.Identity{UserID: "orgadmin"}, []string{"t1", "t2"}, true},
		{"a member of t1 sees t1 alone", auth.Identity{UserID: "m1"}, []string{"t1"}, false},
		{"a member of both teams sees both", auth.Identity{UserID: "both"}, []string{"t1", "t2"}, true},
		{"that member's token pinned to t2 sees t2 alone", auth.Identity{UserID: "both", TeamPin: "t2", OrgPin: "o1"}, []string{"t2"}, true},
		{"that member's token pinned to t1 sees t1 alone", auth.Identity{UserID: "both", TeamPin: "t1", OrgPin: "o1"}, []string{"t1"}, false},
	} {
		got, body := rows(tc.id)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: team_usage rows = %v, want %v", tc.name, got, tc.want)
		}
		if strings.Contains(body, t2ReadError) != tc.seesT2Error {
			t.Errorf("%s: the body names t2's failed read for a caller who does not see t2 = %v, want %v", tc.name, !tc.seesT2Error, tc.seesT2Error)
		}
	}
}

// unreadableMembershipsOf is an identity store that cannot read one user's
// team memberships.
type unreadableMembershipsOf struct {
	identity.Store
	user string
}

func (u unreadableMembershipsOf) GetMembership(ctx context.Context, userID, teamID string) (identity.Membership, error) {
	if userID == u.user {
		return identity.Membership{}, errGateStoreDown
	}
	return u.Store.GetMembership(ctx, userID, teamID)
}

// A row whose visibility could not be checked keeps its team and says so,
// its figures withheld: neither shown on a read nobody made, nor dropped as
// if the team did not exist.
func TestOrgUsageView_AnUncheckableRowWithholdsItsFigures(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{})
	// t1's key listing fails too: its read error rides the row, and is
	// withheld with its figures.
	r.s.apiKeys = unlistableKeysOf{ApiKeyStore: secrets.NewMemoryApiKeyStore(), team: "t1"}
	ctx := context.Background()
	if err := r.s.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "m1", OrgID: "o1", Role: identity.OrgRoleMember}); err != nil {
		t.Fatal(err)
	}
	if _, d := r.s.gateLaunch(r.ctx, launchSubject{}); d != nil {
		t.Fatalf("launch refused: %+v", d)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(key), 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := auth.NewService(auth.Config{Store: unreadableMembershipsOf{Store: r.s.authStore(), user: "m1"},
		Sessions: auth.NewMemorySessionStore(), Signer: signer, SignupMode: auth.SignupOpen, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	r.s.authSvc = svc
	w := httptest.NewRecorder()
	r.s.handleOrgUsage(w, orgReq(auth.WithIdentity(ctx, auth.Identity{UserID: "m1"}), http.MethodGet, "/api/orgs/o1/usage", "", "o1"))
	var got struct {
		TeamUsage []teamUsageView `json:"team_usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
	if len(got.TeamUsage) != 1 || got.TeamUsage[0].TeamID != "t1" {
		t.Fatalf("team_usage = %+v, want t1's row kept", got.TeamUsage)
	}
	if row := got.TeamUsage[0]; row.RunsThisMonth != 0 || !strings.Contains(row.UsageError, "could not be checked") || len(row.CountErrors) != 0 {
		t.Fatalf("t1 = %+v, want its figures and its read errors withheld, the failed check named", row)
	}
}

// unlistableKeysOf is an api-key store that cannot list one team's keys.
type unlistableKeysOf struct {
	secrets.ApiKeyStore
	team string
}

func (u unlistableKeysOf) ListByTeam(ctx context.Context, teamID, userID string) ([]secrets.ApiKey, error) {
	if teamID == u.team {
		return nil, errGateStoreDown
	}
	return u.ApiKeyStore.ListByTeam(ctx, teamID, userID)
}

// unlistableMembers is an identity store that cannot list an org's members.
type unlistableMembers struct{ identity.Store }

func (unlistableMembers) ListOrgMembershipsByOrg(context.Context, string) ([]identity.OrgMembership, error) {
	return nil, errGateStoreDown
}

// Every read the usage view makes that fails is named in read_errors —
// the org's members, its month, a team's count — and a read that answers
// still feeds its field: a partial view never reads as a complete one at
// zero. Red when a failure is swallowed back into a zero.
func TestOrgUsageView_EveryFailedReadIsNamed(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{})
	r.s.orgUsage = &failingUsageOn{MemoryCounter: r.counter, subject: orgusage.OrgSubject("o1")}
	r.s.apiKeys = unlistableKeysOf{ApiKeyStore: secrets.NewMemoryApiKeyStore(), team: "t1"}
	o, err := r.s.authStore().GetOrg(context.Background(), "o1")
	if err != nil {
		t.Fatal(err)
	}
	v := r.s.buildOrgUsageView(context.Background(), unlistableMembers{r.s.authStore()}, o)
	want := []string{
		"the org's members could not be listed",
		"the org's month could not be read",
	}
	if len(v.ReadErrors) != len(want) {
		t.Fatalf("read_errors = %q, want %d entries naming %q", v.ReadErrors, len(want), want)
	}
	for i, w := range want {
		if !strings.HasPrefix(v.ReadErrors[i], w) {
			t.Errorf("read_errors[%d] = %q, want it to start with %q", i, v.ReadErrors[i], w)
		}
	}
	if len(v.TeamUsage) != 1 {
		t.Fatalf("team_usage = %+v, want t1's row", v.TeamUsage)
	}
	row := v.TeamUsage[0]
	if row.UsageError != "" {
		t.Errorf("t1's own month answered and must carry no usage error: %+v", row)
	}
	if len(row.CountErrors) != 1 || !strings.HasPrefix(row.CountErrors[0], "api keys could not be read") {
		t.Errorf("t1 count_errors = %q, want its failed key listing named on its row", row.CountErrors)
	}
}

// The caps route answers the team's ceilings as stored.
func TestTeamCaps_TheAnswerCarriesTheCeilings(t *testing.T) {
	r := newCeilingRig(t, identity.Org{}, identity.Team{})
	if err := r.s.authStore().UpsertOrgMembership(context.Background(), identity.OrgMembership{UserID: "orgadmin", OrgID: "o1", Role: identity.OrgRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	req := orgReq(orgAdminCtx(), http.MethodPatch, "/api/orgs/o1/teams/t1/caps", `{"monthly_run_quota":40,"monthly_cost_cap_usd":12.5}`, "o1")
	req.SetPathValue("team_id", "t1")
	w := httptest.NewRecorder()
	r.s.handleUpdateOrgTeamCaps(w, req)
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
	if got["monthly_run_quota"] != float64(40) || got["monthly_cost_cap_usd"] != 12.5 {
		t.Fatalf("answer = %v, want the ceilings 40 and 12.5", got)
	}
}
