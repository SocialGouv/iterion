package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/budgetfloor"
	cloudmetrics "github.com/SocialGouv/iterion/pkg/cloud/metrics"
	"github.com/SocialGouv/iterion/pkg/credusage"
	"github.com/SocialGouv/iterion/pkg/identity"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/orgusage"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// errGateStoreDown is the outage every degraded read below answers: a store
// error, never a definite answer such as ErrNotFound.
var errGateStoreDown = errors.New("store down")

// breakableIdentityStore answers the team or the org read with errGateStoreDown
// once its switch is on, so a test seeds through the real store first;
// emptyOrg answers the org read with an Org that carries no id and no error.
type breakableIdentityStore struct {
	identity.Store
	team, org, emptyOrg *atomic.Bool
}

func (b breakableIdentityStore) GetTeam(ctx context.Context, id string) (identity.Team, error) {
	if b.team.Load() {
		return identity.Team{}, errGateStoreDown
	}
	return b.Store.GetTeam(ctx, id)
}

func (b breakableIdentityStore) GetOrg(ctx context.Context, id string) (identity.Org, error) {
	if b.org.Load() {
		return identity.Org{}, errGateStoreDown
	}
	if b.emptyOrg != nil && b.emptyOrg.Load() {
		return identity.Org{MonthlyRunQuota: 1}, nil
	}
	return b.Store.GetOrg(ctx, id)
}

// erroringActiveStore cannot count a tenant's active runs.
type erroringActiveStore struct{ store.RunStore }

func (erroringActiveStore) CountActiveRunsByTenant(context.Context, string) (int, error) {
	return 0, errGateStoreDown
}

// erroringRepoUsage cannot list a repository's month.
type erroringRepoUsage struct{ credusage.Counter }

func (erroringRepoUsage) ListByRepo(context.Context, time.Time, string) ([]credusage.MonthlyUsage, error) {
	return nil, errGateStoreDown
}

// unansweringLimiter is a rate limiter whose backend never answers.
type unansweringLimiter struct{ allows, refunds int }

func (u *unansweringLimiter) allow(string, authBucketCfg) (bool, time.Duration, error) {
	u.allows++
	return false, 0, errGateStoreDown
}

func (u *unansweringLimiter) refund(string, authBucketCfg) { u.refunds++ }

// failOpenServer seeds org o1 and its team t1 — distinct ids, so a charge on
// the team's key is told apart from one on the org's — behind an identity
// store whose reads the returned switches break, with a fresh metrics
// registry, a monthly counter, a launch rate and a concurrency cap, and a
// log the test can read.
func failOpenServer(t *testing.T) (s *Server, teamDown, orgDown *atomic.Bool, ctx context.Context, logs *bytes.Buffer) {
	t.Helper()
	return failOpenServerWith(t, nil)
}

// failOpenServerWith is failOpenServer whose org read answers an id-less
// Org with no error while emptyOrg is on.
func failOpenServerWith(t *testing.T, emptyOrg *atomic.Bool) (s *Server, teamDown, orgDown *atomic.Bool, ctx context.Context, logs *bytes.Buffer) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(key), 15*time.Minute)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	teamDown, orgDown = &atomic.Bool{}, &atomic.Bool{}
	mem := identity.NewMemoryStore()
	svc, err := auth.NewService(auth.Config{
		Store:      breakableIdentityStore{Store: mem, team: teamDown, org: orgDown, emptyOrg: emptyOrg},
		Sessions:   auth.NewMemorySessionStore(),
		Signer:     signer,
		SignupMode: auth.SignupOpen,
		RefreshTTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("auth service: %v", err)
	}
	logs = &bytes.Buffer{}
	s = New(Config{Metrics: cloudmetrics.New()}, iterlog.New(iterlog.LevelWarn, logs))
	s.authSvc = svc
	s.orgUsage = orgusage.NewMemoryCounter()
	s.authLimiter = newAuthRateLimiter()
	now := time.Now()
	if _, err := mem.CreateOrg(context.Background(), identity.Org{ID: "o1", Name: "o1", Slug: "o1", CreatedAt: now}); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := mem.CreateTeam(context.Background(), identity.Team{
		ID: "t1", OrgID: "o1", Name: "t1", Slug: "t1", CreatedAt: now,
		MaxConcurrentRuns: 5, LaunchRatePerMin: 5,
	}); err != nil {
		t.Fatalf("seed team: %v", err)
	}
	ctx = auth.WithIdentity(context.Background(), auth.Identity{
		UserID: "u1", TeamID: "t1", OrgID: "o1", Role: identity.RoleMember,
	})
	return s, teamDown, orgDown, ctx, logs
}

// failOpenCounts is every arm's count on s's registry.
func failOpenCounts(t *testing.T, s *Server) map[string]float64 {
	t.Helper()
	return servedChildren(t, s.cfg.Metrics.LaunchGateFailOpenTotal, "arm")
}

// chargedRuns is the runs charged this month on subject.
func chargedRuns(t *testing.T, s *Server, subject orgusage.Subject) int {
	t.Helper()
	u, err := s.orgUsage.Usage(context.Background(), subject, time.Now().UTC())
	if err != nil {
		t.Fatalf("usage of %s: %v", subject, err)
	}
	return u.Runs
}

// Each fail-open arm, broken on its own, admits a trusted launch and counts
// exactly that arm: one store or limiter error, one increment, on the arm
// that names the check it skipped. Red when an arm's increment is removed
// (its count stays 0) or lands on another arm.
func TestGateFailOpen_EachArmIsCountedOnItsOwn(t *testing.T) {
	cases := []struct {
		arm     string
		subj    launchSubject
		breakIt func(t *testing.T, s *Server, teamDown, orgDown *atomic.Bool)
		check   func(t *testing.T, s *Server, adm *launchAdmission, logs string)
	}{
		{
			arm: gateFailOpenTeamRead,
			breakIt: func(t *testing.T, s *Server, teamDown, _ *atomic.Bool) {
				teamDown.Store(true)
			},
		},
		{
			arm: gateFailOpenOrgRead,
			breakIt: func(t *testing.T, s *Server, _, orgDown *atomic.Bool) {
				orgDown.Store(true)
			},
			check: func(t *testing.T, s *Server, _ *launchAdmission, logs string) {
				// What it charged: the team's key, not the org's.
				if got := chargedRuns(t, s, orgusage.OrgSubject("t1")); got != 1 {
					t.Errorf("runs on the team's key = %d, want 1", got)
				}
				if got := chargedRuns(t, s, orgusage.OrgSubject("o1")); got != 0 {
					t.Errorf("runs on the unreadable org's key = %d, want 0", got)
				}
				if !strings.Contains(logs, "org o1 of team t1 unreadable") || !strings.Contains(logs, string(orgusage.OrgSubject("t1"))) {
					t.Errorf("the log does not name the unreadable org and the key charged instead:\n%s", logs)
				}
			},
		},
		{
			// Applied by the repository quota: a repository, a meter.
			arm:  gateFailOpenBudgetFloorRead,
			subj: launchSubject{Repo: "o/r"},
			breakIt: func(t *testing.T, s *Server, _, _ *atomic.Bool) {
				s.budgetFloor = unreadFloor()
				s.credUsage = credusage.NewMemoryCounter()
			},
		},
		{
			arm:  gateFailOpenRepoUsage,
			subj: launchSubject{Repo: "o/r"},
			breakIt: func(t *testing.T, s *Server, _, _ *atomic.Bool) {
				withFloor(t, s, budgetfloor.Policy{RepoQuotas: []budgetfloor.RepoQuota{{Repo: "o/r", MonthlyUSD: 10}}})
				s.credUsage = erroringRepoUsage{}
			},
		},
		{
			arm: gateFailOpenActiveCount,
			breakIt: func(t *testing.T, s *Server, _, _ *atomic.Bool) {
				s.cfg.Store = erroringActiveStore{}
			},
		},
		{
			arm: gateFailOpenRateLimiter,
			breakIt: func(t *testing.T, s *Server, _, _ *atomic.Bool) {
				s.authLimiter = &unansweringLimiter{}
			},
			check: func(t *testing.T, s *Server, adm *launchAdmission, _ string) {
				// No token was taken, so the admission must hold none to
				// give back.
				if adm == nil || adm.rateKey != "" {
					t.Errorf("admission = %+v, want one holding no rate key", adm)
				}
				adm.rollback(nil)
				if u := s.authLimiter.(*unansweringLimiter); u.refunds != 0 {
					t.Errorf("the rollback refunded %d token(s) the limiter never gave", u.refunds)
				}
				if got := servedChildren(t, s.cfg.Metrics.RateLimitFailOpenTotal, "bucket")["orglaunch"]; got != 1 {
					t.Errorf("iterion_ratelimit_fail_open_total{bucket=orglaunch} = %v, want 1", got)
				}
			},
		},
		{
			arm: gateFailOpenAllowRun,
			breakIt: func(t *testing.T, s *Server, _, _ *atomic.Bool) {
				s.orgUsage = &failingSubjects{MemoryCounter: orgusage.NewMemoryCounter(), prefix: "org|"}
			},
			check: func(t *testing.T, s *Server, adm *launchAdmission, _ string) {
				// The team's charge, taken before the org's errored, stands
				// on the handle, so an abandoned launch hands it back.
				team, _ := orgusage.TeamSubject("o1", "t1")
				if adm == nil || len(adm.charged) != 1 || adm.charged[0] != team {
					t.Fatalf("handle = %+v, want it to hold the team's charge alone", adm)
				}
			},
		},
		{
			arm: gateFailOpenTeamCeiling,
			breakIt: func(t *testing.T, s *Server, _, _ *atomic.Bool) {
				s.orgUsage = &failingSubjects{MemoryCounter: orgusage.NewMemoryCounter(), prefix: "team|"}
			},
			check: func(t *testing.T, s *Server, adm *launchAdmission, logs string) {
				if adm == nil || len(adm.charged) != 1 || adm.charged[0] != orgusage.OrgSubject("o1") {
					t.Fatalf("handle = %+v, want the org charged and the team not", adm)
				}
				if !strings.Contains(logs, "team ceiling metering for team|o1|t1") {
					t.Errorf("no log names the unchecked team ceiling: %s", logs)
				}
			},
		},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		seen[tc.arm] = true
		t.Run(tc.arm, func(t *testing.T) {
			s, teamDown, orgDown, ctx, logs := failOpenServer(t)
			tc.breakIt(t, s, teamDown, orgDown)
			adm, d := s.gateLaunch(ctx, tc.subj)
			if d != nil {
				t.Fatalf("a trusted launch past a %s error was refused: %+v", tc.arm, d)
			}
			for arm, n := range failOpenCounts(t, s) {
				want := 0.0
				if arm == tc.arm {
					want = 1
				}
				if n != want {
					t.Errorf("iterion_launch_gate_fail_open_total{arm=%s} = %v, want %v", arm, n, want)
				}
			}
			if tc.check != nil {
				tc.check(t, s, adm, logs.String())
			}
		})
	}
	for arm := range failOpenCounts(t, &Server{cfg: Config{Metrics: cloudmetrics.New()}}) {
		if !seen[arm] {
			t.Errorf("the arm %s has no case here", arm)
		}
	}
}

// failingSubjects is a MemoryCounter whose AllowRun errors for every
// subject starting with prefix, so one charge of a launch can fail alone.
type failingSubjects struct {
	*orgusage.MemoryCounter
	prefix string
}

func (c *failingSubjects) AllowRun(ctx context.Context, s orgusage.Subject, when time.Time, maxRuns int, maxCost int64) (orgusage.DenyReason, error) {
	if strings.HasPrefix(string(s), c.prefix) {
		return orgusage.DenyNone, errGateStoreDown
	}
	return c.MemoryCounter.AllowRun(ctx, s, when, maxRuns, maxCost)
}

// unreadFloor is a budget-floor resolver whose every read fails.
func unreadFloor() *platformcfg.Resolver[budgetfloor.Policy] {
	return platformcfg.NewResolverFunc(func(context.Context) (*budgetfloor.Policy, error) {
		return nil, errGateStoreDown
	}, nil)
}

// An unread budget-floor policy is counted by each check that applies it,
// and only there: the repository quota, the concurrency cap's slot reserve,
// the monthly cost cap's dollar reserve — each past the guard that makes the
// policy irrelevant to it. A launch no check applies it to counts nothing,
// and neither does a super-admin's repository quota, which it bypasses. Red
// when the count moves back to the read (counted with nothing to apply) or
// off a consumer.
func TestGateFailOpen_AnUnreadFloorIsCountedWhereItIsApplied(t *testing.T) {
	floorCount := func(t *testing.T, s *Server) float64 {
		t.Helper()
		return failOpenCounts(t, s)[gateFailOpenBudgetFloorRead]
	}
	t.Run("no check applies it", func(t *testing.T) {
		s, _, _, ctx, _ := failOpenServer(t)
		s.budgetFloor = unreadFloor()
		if _, d := s.gateLaunch(ctx, launchSubject{}); d != nil {
			t.Fatalf("refused: %+v", d)
		}
		if got := floorCount(t, s); got != 0 {
			t.Errorf("budget_floor_read = %v with no repository, no counter and no cost cap, want 0", got)
		}
	})
	t.Run("the concurrency cap and the cost cap each apply it", func(t *testing.T) {
		s, _, _, ctx, _ := failOpenServer(t)
		s.budgetFloor = unreadFloor()
		s.cfg.Store = fakeActiveStore{}
		s.orgDefaults.MonthlyCostCapUSD = 100
		if _, d := s.gateLaunch(ctx, launchSubject{}); d != nil {
			t.Fatalf("refused: %+v", d)
		}
		if got := floorCount(t, s); got != 2 {
			t.Errorf("budget_floor_read = %v, want 2 (the slot reserve and the dollar reserve)", got)
		}
	})
	t.Run("a super-admin's repository quota does not", func(t *testing.T) {
		s, _, _, _, _ := failOpenServer(t)
		s.budgetFloor = unreadFloor()
		s.credUsage = credusage.NewMemoryCounter()
		if d := s.gateRepoQuota(superAdminCtx(), s.budgetFloorPolicy(superAdminCtx()), launchSubject{Repo: "o/r"}, time.Now().UTC()); d != nil {
			t.Fatalf("refused: %+v", d)
		}
		if got := floorCount(t, s); got != 0 {
			t.Errorf("budget_floor_read = %v for a bypassing super-admin, want 0", got)
		}
	})
}

// A webhook target's concurrency recheck re-reads the team; a failed read
// keeps gateLaunch's degraded-read policy — admitted — and is logged and
// counted on team_read like the gate's own. Red when the recheck admits
// silently again.
func TestGateFailOpen_TheWebhookConcurrencyRecheckCountsAnUnreadTeam(t *testing.T) {
	s, teamDown, _, ctx, logs := failOpenServer(t)
	s.cfg.Store = fakeActiveStore{active: 5}
	if d := s.webhookLaunchConcurrency(ctx, webhooks.Config{TenantID: "t1"}, "", ""); d == nil || d.reason != denyConcurrencyCap {
		t.Fatalf("healthy recheck at the cap = %+v, want %s", d, denyConcurrencyCap)
	}
	teamDown.Store(true)
	if d := s.webhookLaunchConcurrency(ctx, webhooks.Config{TenantID: "t1"}, "", ""); d != nil {
		t.Fatalf("a recheck past an unreadable team was refused: %+v", d)
	}
	if got := failOpenCounts(t, s)[gateFailOpenTeamRead]; got != 1 {
		t.Errorf("team_read = %v, want 1", got)
	}
	if !strings.Contains(logs.String(), "team t1 unreadable at the webhook target's concurrency recheck") {
		t.Errorf("the recheck's fail-open is not logged:\n%s", logs.String())
	}
	// A team the store answers is GONE is not a degraded read: refused, as
	// gateLaunch refuses it, and not counted.
	teamDown.Store(false)
	if d := s.webhookLaunchConcurrency(ctx, webhooks.Config{TenantID: "deleted-team"}, "", ""); d == nil || d.reason != denyNoWorkspace {
		t.Fatalf("recheck of a deleted team = %+v, want %s", d, denyNoWorkspace)
	}
	if got := failOpenCounts(t, s)[gateFailOpenTeamRead]; got != 1 {
		t.Errorf("team_read = %v after a deleted team, want still 1", got)
	}
}

// An org read that answers an Org with no id and no error is an unreadable
// org too: the fork lane refuses it, a trusted launch counts org_read and is
// metered on the team's key — never on the org's caps the id-less record
// carries. Red when the guard on the empty id is removed.
func TestGateFailOpen_AnIdLessOrgIsAnUnreadableOrg(t *testing.T) {
	emptyOrg := &atomic.Bool{}
	s, _, _, ctx, _ := failOpenServerWith(t, emptyOrg)
	emptyOrg.Store(true)
	if _, d := s.gateLaunch(ctx, forkGateSubject()); d == nil || d.reason != denyForkOrgUnreadable {
		t.Fatalf("fork launch past an id-less org = %+v, want %s", d, denyForkOrgUnreadable)
	}
	for range 2 {
		if _, d := s.gateLaunch(ctx, launchSubject{}); d != nil {
			t.Fatalf("a trusted launch past an id-less org was refused: %+v", d)
		}
	}
	if got := failOpenCounts(t, s)[gateFailOpenOrgRead]; got != 2 {
		t.Errorf("org_read = %v, want 2", got)
	}
	if got := chargedRuns(t, s, orgusage.OrgSubject("t1")); got != 2 {
		t.Errorf("runs on the team's key = %d, want 2", got)
	}
}

// A healthy gate counts nothing, admitted or refused: a refusal is a check
// made, not one skipped.
func TestGateFailOpen_AHealthyGateCountsNothing(t *testing.T) {
	s, _, _, ctx, _ := failOpenServer(t)
	s.cfg.Store = fakeActiveStore{active: 5}
	if _, d := s.gateLaunch(ctx, launchSubject{}); d == nil || d.reason != denyConcurrencyCap {
		t.Fatalf("denial = %+v, want %s", d, denyConcurrencyCap)
	}
	s.cfg.Store = fakeActiveStore{active: 0}
	if _, d := s.gateLaunch(ctx, launchSubject{}); d != nil {
		t.Fatalf("a launch under every cap was refused: %+v", d)
	}
	for arm, n := range failOpenCounts(t, s) {
		if n != 0 {
			t.Errorf("iterion_launch_gate_fail_open_total{arm=%s} = %v on a healthy gate, want 0", arm, n)
		}
	}
}

// An untrusted subject is refused where a trusted one fails open (ADR-162
// decision 5), and a refusal is not a fail-open: nothing is counted.
func TestGateFailOpen_AnUntrustedRefusalIsNotCounted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reason  string
		breakIt func(teamDown, orgDown *atomic.Bool)
	}{
		{"team read", denyForkTeamUnreadable, func(teamDown, _ *atomic.Bool) { teamDown.Store(true) }},
		{"org read", denyForkOrgUnreadable, func(_, orgDown *atomic.Bool) { orgDown.Store(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, teamDown, orgDown, ctx, _ := failOpenServer(t)
			tc.breakIt(teamDown, orgDown)
			if _, d := s.gateLaunch(ctx, forkGateSubject()); d == nil || d.reason != tc.reason {
				t.Fatalf("denial = %+v, want %s", d, tc.reason)
			}
			for arm, n := range failOpenCounts(t, s) {
				if n != 0 {
					t.Errorf("iterion_launch_gate_fail_open_total{arm=%s} = %v after a refusal, want 0", arm, n)
				}
			}
		})
	}
}

// rateLimit counts each refusal on its bucket's denied series and each
// limiter error on its bucket's fail-open series, admits on the error, and
// logs a bucket's errors once a minute rather than once a request.
func TestRateLimit_CountsDenialsAndFailOpensByBucket(t *testing.T) {
	logs := &bytes.Buffer{}
	s := New(Config{Metrics: cloudmetrics.New()}, iterlog.New(iterlog.LevelWarn, logs))
	s.authLimiter = newAuthRateLimiter()
	one := authBucketCfg{rate: 1.0 / 3600, burst: 1}
	if ok, _, failedOpen := s.rateLimit("login", "login:ip", one); !ok || failedOpen {
		t.Fatalf("first token = (%v, failedOpen %v), want granted", ok, failedOpen)
	}
	if ok, _, _ := s.rateLimit("login", "login:ip", one); ok {
		t.Fatal("second token of a burst of one was granted")
	}
	if got := servedChildren(t, s.cfg.Metrics.RateLimitDeniedTotal, "bucket")["login"]; got != 1 {
		t.Errorf("iterion_ratelimit_denied_total{bucket=login} = %v, want 1", got)
	}

	s.authLimiter = &unansweringLimiter{}
	for range 3 {
		if ok, _, failedOpen := s.rateLimit("login", "login:ip", one); !ok || !failedOpen {
			t.Fatalf("an unanswered limiter = (%v, failedOpen %v), want admitted and failed open", ok, failedOpen)
		}
	}
	if ok, _, failedOpen := s.rateLimit("wh", "wh:x", one); !ok || !failedOpen {
		t.Fatalf("an unanswered limiter = (%v, failedOpen %v), want admitted and failed open", ok, failedOpen)
	}
	failOpen := servedChildren(t, s.cfg.Metrics.RateLimitFailOpenTotal, "bucket")
	if failOpen["login"] != 3 || failOpen["wh"] != 1 {
		t.Errorf("iterion_ratelimit_fail_open_total = login %v, wh %v; want 3 and 1", failOpen["login"], failOpen["wh"])
	}
	if got := servedChildren(t, s.cfg.Metrics.RateLimitDeniedTotal, "bucket")["login"]; got != 1 {
		t.Errorf("a failed-open request was counted as denied: login = %v, want 1", got)
	}
	if n := strings.Count(logs.String(), "rate limit: bucket login:"); n != 1 {
		t.Errorf("bucket login logged %d lines for 3 errors within a minute, want 1:\n%s", n, logs.String())
	}
	if n := strings.Count(logs.String(), "rate limit: bucket wh:"); n != 1 {
		t.Errorf("bucket wh logged %d lines, want its own 1:\n%s", n, logs.String())
	}
}

// The throttle releases a bucket's next line once its minute has passed, and
// that line names the errors the silence held.
func TestRateLimitErrLog_NamesWhatItHeldBack(t *testing.T) {
	var l rateLimitErrLog
	t0 := time.Now()
	if log, held := l.due("login", t0); !log || held != 0 {
		t.Fatalf("first error = (%v, %d), want logged, none held", log, held)
	}
	for i := range 2 {
		if log, _ := l.due("login", t0.Add(time.Duration(i+1)*time.Second)); log {
			t.Fatal("an error within the minute was logged")
		}
	}
	if log, held := l.due("login", t0.Add(rateLimitErrLogEvery)); !log || held != 2 {
		t.Fatalf("after the minute = (%v, %d), want logged, 2 held", log, held)
	}
}

// A route behind limitRoute is served, not refused, when the limiter does
// not answer, and the miss is counted on the route's bucket.
func TestLimitRoute_AnUnansweredLimiterAdmitsAndCounts(t *testing.T) {
	s := New(Config{Metrics: cloudmetrics.New()}, iterlog.New(iterlog.LevelError, nil))
	s.authLimiter = &unansweringLimiter{}
	served := false
	h := s.limitRoute("login", loginRouteBucket, func(*http.Request) string { return "email:a@b" })(func(w http.ResponseWriter, _ *http.Request) {
		served = true
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", nil))
	if !served || rec.Code != http.StatusOK {
		t.Fatalf("served = %v, status %d; want the handler reached", served, rec.Code)
	}
	if got := servedChildren(t, s.cfg.Metrics.RateLimitFailOpenTotal, "bucket")["login"]; got != 2 {
		t.Errorf("iterion_ratelimit_fail_open_total{bucket=login} = %v, want 2 (the IP tier and the account tier)", got)
	}
}
