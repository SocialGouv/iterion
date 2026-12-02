package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// The review-launch witnesses (ADR-177, #3997): a posture bot's run asks the
// server to launch the dependency judge on a pull request it opened. Each one
// drives the production route and auth exemption, the real schedule-lane
// mint, the real webhook launch tail (claim, idempotency, admission), with
// the forge's pull-request read and the run launch faked at their seams.

// prGateClient serves one pull request.
type prGateClient struct {
	mu sync.Mutex
	pr forge.PullRef
}

func (c *prGateClient) GetPullRequest(_ context.Context, _ string, n int) (forge.PullRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n != c.pr.Number {
		return forge.PullRef{}, &forge.NotFoundError{Op: "get pull request"}
	}
	return c.pr, nil
}

func (c *prGateClient) SetCommitStatus(context.Context, string, string, forge.CommitStatus) error {
	return nil
}

type reviewLaunchRecord struct {
	Bot  string
	Vars map[string]string
}

type reviewWorld struct {
	s        *Server
	gc       *prGateClient
	scheds   *cloudsched.MemoryStore
	token    string
	mu       sync.Mutex
	launches []reviewLaunchRecord
}

const reviewHead = "0123456789abcdef0123456789abcdef01234567"

func newReviewWorld(t *testing.T) *reviewWorld {
	t.Helper()
	s := newWebhookTestServer(t)
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.Store = rs
	s.cfg.PublicURL = "https://iterion.example"
	conns := connection.NewMemoryForgeStore()
	if err := conns.Create(context.Background(), forge.Connection{
		ID: "c1", TenantID: "t1", Provider: forge.ProviderGitHub, Kind: forge.KindGitHubApp,
		Status: forge.StatusActive, ForgeBaseURL: "https://github.example", AppSlug: "iterion-forge-x",
	}); err != nil {
		t.Fatal(err)
	}
	s.forgeConnections = conns
	s.forgePublishTokens = NewForgePublishTokenRegistry()
	ints := forge.NewMemoryRepoIntegrationStore()
	if err := ints.Create(context.Background(), forge.RepoIntegration{
		ID: "i1", TenantID: "t1", ConnectionID: "c1", RepoFullName: "acme/widgets",
		BotIDs: []string{"security-posture", "dep-update-guard"}, WebhookID: "w1",
	}); err != nil {
		t.Fatal(err)
	}
	s.forgeIntegrations = ints
	// The judge's own rule admits Renovate's pull requests only: the review
	// launch must reach it without that filter being widened.
	if err := s.webhookConfigs.Create(context.Background(), webhooks.Config{
		ID: "w1", TenantID: "t1", Provider: webhooks.ProviderGitHub, Enabled: true, BotIDs: []string{"security-posture", "dep-update-guard"},
		BotRules: []webhooks.BotRule{{BotID: "dep-update-guard", Events: []string{bundle.ForgeEventPullRequest}, AuthorAllowlist: []string{"renovate[bot]"}}},
	}); err != nil {
		t.Fatal(err)
	}
	scheds := cloudsched.NewMemoryStore()
	s.cfg.ScheduledBots = scheds
	row := cloudsched.ScheduledBot{ID: "sch-1", TenantID: "t1", BotID: "security-posture", RepoIntegrationID: "i1", Cron: "17 6 * * 1"}
	if err := scheds.Create(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	w := &reviewWorld{s: s, scheds: scheds}
	s.webhookLaunchBot = func(_ context.Context, botID string, vars map[string]string, _, _, _ string, _, _ map[string]string) (string, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.launches = append(w.launches, reviewLaunchRecord{Bot: botID, Vars: vars})
		return fmt.Sprintf("run-judge-%d", len(w.launches)), nil
	}
	m := &bundle.Manifest{Forge: &bundle.ForgeRequirements{
		TokenScopes: map[string]string{"pull_requests": "write"}, ReviewBots: []string{"dep-update-guard"},
	}}
	vars, minted, err := s.scheduledRunGrant(context.Background(), row, m, map[string]string{})
	if err != nil || minted == "" {
		t.Fatalf("scheduledRunGrant = (%q, %v), want a grant", minted, err)
	}
	if vars[forgePublishVarReview] != "https://iterion.example"+forgeLaunchReviewPath {
		t.Fatalf("minted review endpoint %q", vars[forgePublishVarReview])
	}
	w.token = string(minted)
	w.holdRun(t, "run-1", "sch-1", vars, store.RunTrustDefault)
	run, _ := rs.LoadRun(context.Background(), "run-1")
	w.gc = &prGateClient{pr: forge.PullRef{
		Number: 12, Title: "fix(deps): bump x", State: "open", URL: "https://github.example/acme/widgets/pull/12",
		SourceBranch: "iterion/security-posture/go-x-1a2b3c4d", TargetBranch: "main", HeadSHA: reviewHead,
		Author: "iterion-forge-x[bot]", HeadRepoFullName: "acme/widgets", CreatedAt: run.CreatedAt.Add(time.Minute),
	}}
	s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) { return w.gc, nil }
	return w
}

func (w *reviewWorld) holdRun(t *testing.T, runID, scheduleID string, vars map[string]string, trust store.RunTrust) {
	t.Helper()
	inputs := map[string]any{}
	for k, v := range vars {
		inputs[k] = v
	}
	run, err := w.s.cfg.Store.CreateRun(context.Background(), runID, "security_posture", inputs)
	if err != nil {
		t.Fatal(err)
	}
	run.Trust = trust
	run.Source = &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: scheduleID}
	if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
}

func (w *reviewWorld) launch(t *testing.T, body any) (int, launchReviewResponse, string) {
	t.Helper()
	raw, ok := body.(string)
	if !ok {
		b, _ := json.Marshal(body)
		raw = string(b)
	}
	r := httptest.NewRequest(http.MethodPost, forgeLaunchReviewPath, strings.NewReader(raw))
	r.Header.Set("X-Iterion-Run", w.token)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	// newWebhookTestServer registers the forge routes before this world wires
	// its forge fields, so the handler is called directly; the auth
	// exemption the production route relies on is asserted on its own.
	if !isPublicPath(forgeLaunchReviewPath) {
		t.Fatalf("%s is not exempt from the operator-JWT gate: a run carries no JWT", forgeLaunchReviewPath)
	}
	w.s.handleForgeLaunchReview(rec, r)
	var out launchReviewResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code >= 500 {
		// A 5xx body is reduced to its error_code at the HTTP boundary.
		var five struct {
			Code string `json:"error_code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &five)
		out.Code = five.Code
	}
	return rec.Code, out, rec.Body.String()
}

func (w *reviewWorld) req(head string) launchReviewRequest {
	return launchReviewRequest{RunID: "run-1", Repo: "acme/widgets", PRNumber: 12, HeadSHA: head, Bot: "dep-update-guard"}
}

func (w *reviewWorld) launched() []reviewLaunchRecord {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]reviewLaunchRecord(nil), w.launches...)
}

// The whole lane: the run's request launches the judge on its pull request
// through the webhook tail, with the PR vars a webhook would hand it and
// the launching run named, although the judge's own rule admits Renovate's
// pull requests only. The same head launches once, a new head again.
//
// Mutations witnessed: the head-SHA idempotency base changed to omit the
// head → red on the new head; reviewLaunchedByVar dropped from extra → red
// on the provenance.
func TestReviewLaunch_TheRunLaunchesTheJudgeOncePerHead(t *testing.T) {
	w := newReviewWorld(t)
	code, out, raw := w.launch(t, w.req(reviewHead))
	if code != http.StatusOK || !out.Launched || out.RunID != "run-judge-1" {
		t.Fatalf("launch = %d %s, want launched run-judge-1", code, raw)
	}
	l := w.launched()
	if len(l) != 1 || l[0].Bot != "dep-update-guard" {
		t.Fatalf("launches = %+v, want one of dep-update-guard", l)
	}
	v := l[0].Vars
	if v["pr_url"] != "https://github.example/acme/widgets/pull/12" || v["head_sha"] != reviewHead || v["source_branch"] != "iterion/security-posture/go-x-1a2b3c4d" || v[reviewLaunchedByVar] != "run-1" {
		t.Fatalf("launched vars = %v, want the PR's url, head, branch, and the launching run", v)
	}

	code, out, raw = w.launch(t, w.req(reviewHead))
	if code != http.StatusConflict || out.Code != reviewRefusedRepeat {
		t.Fatalf("second launch on the same head = %d %s, want 409 %s", code, raw, reviewRefusedRepeat)
	}
	next := strings.Repeat("b", 40)
	w.gc.mu.Lock()
	w.gc.pr.HeadSHA = next
	w.gc.mu.Unlock()
	if code, out, raw := w.launch(t, w.req(next)); code != http.StatusOK || !out.Launched {
		t.Fatalf("launch on a new head = %d %s, want launched", code, raw)
	}
	if n := len(w.launched()); n != 2 {
		t.Fatalf("%d launches, want 2 (one per head)", n)
	}
}

// Another door already reviewing the head (a webhook, a command): the
// webhook lane's idempotency key answers it, and the launch says so.
func TestReviewLaunch_AHeadAlreadyReviewedIsADuplicate(t *testing.T) {
	w := newReviewWorld(t)
	if code, out, raw := w.launch(t, w.req(reviewHead)); code != http.StatusOK || !out.Launched {
		t.Fatalf("launch = %d %s", code, raw)
	}
	// A second grant of the same row (the next tick) asks for the same head.
	row, _ := w.scheds.Get(context.Background(), "sch-1")
	m := &bundle.Manifest{Forge: &bundle.ForgeRequirements{ReviewBots: []string{"dep-update-guard"}}}
	vars, minted, err := w.s.scheduledRunGrant(context.Background(), row, m, map[string]string{})
	if err != nil || minted == "" {
		t.Fatal(err)
	}
	w.holdRun(t, "run-2", "sch-1", vars, store.RunTrustDefault)
	w.token = string(minted)
	req := w.req(reviewHead)
	req.RunID = "run-2"
	code, out, raw := w.launch(t, req)
	if code != http.StatusOK || out.Launched || out.Code != reviewLaunchDuplicate || out.RunID != "run-judge-1" {
		t.Fatalf("second door = %d %s, want 200 %s naming run-judge-1", code, raw, reviewLaunchDuplicate)
	}
	if n := len(w.launched()); n != 1 {
		t.Fatalf("%d launches, want 1", n)
	}
	// The duplicate started nothing: it takes no slot of run-2's grant.
	if g, _ := w.s.forgePublishTokens.lookup(w.token); len(g.ReviewLaunches) != 0 {
		t.Fatalf("run-2's claims = %+v, want none after a duplicate", g.ReviewLaunches)
	}
}

// Each refusal alone, before anything is launched.
//
// Mutations witnessed (one per row): the bot-list check removed → red on
// "bot not declared"; the author check removed → red on "another author";
// the branch prefix check removed → red on "another branch"; the
// created-after check removed → red on "older pull request"; the head check
// removed → red on "head moved"; the fork guard removed → red on "fork";
// the chain guard removed → red on "chain"; the enabled check removed → red
// on "judge disabled"; the PR-event rule check removed → red on "rule claims
// no PR".
func TestReviewLaunch_EachRefusalAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, w *reviewWorld, req *launchReviewRequest)
		code string
	}{
		{name: "bot not declared", code: reviewRefusedBot, edit: func(_ *testing.T, _ *reviewWorld, req *launchReviewRequest) { req.Bot = "review-pr" }},
		{name: "another author", code: reviewRefusedPR, edit: func(_ *testing.T, w *reviewWorld, _ *launchReviewRequest) { w.gc.pr.Author = "someone" }},
		{name: "another branch", code: reviewRefusedPR, edit: func(_ *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			w.gc.pr.SourceBranch = "iterion/docs-refresh/x"
		}},
		{name: "older pull request", code: reviewRefusedPR, edit: func(_ *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			w.gc.pr.CreatedAt = w.gc.pr.CreatedAt.Add(-time.Hour)
		}},
		{name: "closed", code: reviewRefusedPR, edit: func(_ *testing.T, w *reviewWorld, _ *launchReviewRequest) { w.gc.pr.State = "closed" }},
		{name: "fork", code: reviewRefusedPR, edit: func(_ *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			w.gc.pr.HeadRepoFullName = "mallory/widgets"
		}},
		{name: "head moved", code: reviewRefusedHeadMoved, edit: func(_ *testing.T, w *reviewWorld, _ *launchReviewRequest) { w.gc.pr.HeadSHA = strings.Repeat("c", 40) }},
		{name: "chain", code: reviewRefusedChain, edit: func(t *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			run, _ := w.s.cfg.Store.LoadRun(context.Background(), "run-1")
			run.Inputs[reviewLaunchedByVar] = "run-0"
			if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "judge disabled", code: reviewRefusedBotDisabled, edit: func(t *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			integ, _ := w.s.forgeIntegrations.Get(context.Background(), "i1")
			integ.BotIDs = []string{"security-posture"}
			if err := w.s.forgeIntegrations.Update(context.Background(), integ); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "rule claims no PR", code: reviewRefusedBotDisabled, edit: func(t *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			cfg, _ := w.s.webhookConfigs.Get(context.Background(), "w1")
			cfg.BotRules[0].Events = []string{bundle.ForgeEventPullRequestComment}
			if err := w.s.webhookConfigs.Update(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "webhook disabled", code: reviewRefusedBotDisabled, edit: func(t *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			cfg, _ := w.s.webhookConfigs.Get(context.Background(), "w1")
			cfg.Enabled = false
			if err := w.s.webhookConfigs.Update(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
		}},
		// A config with no bot_rules launches ONE bot on a pull request (its
		// SelectBot), under a key without the bot: a launch of any other bot
		// would take that bot's key on the head.
		{name: "legacy config elects another bot", code: reviewRefusedBotDisabled, edit: func(t *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			cfg, _ := w.s.webhookConfigs.Get(context.Background(), "w1")
			cfg.BotRules, cfg.DefaultBotID = nil, "code-reviewer"
			cfg.BotIDs = append(cfg.BotIDs, "code-reviewer")
			if err := w.s.webhookConfigs.Update(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "row deleted", code: reviewRefusedNotBound, edit: func(t *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			if err := w.scheds.Delete(context.Background(), "sch-1"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "invalid cap", code: reviewRefusedCapInvalid, edit: func(t *testing.T, w *reviewWorld, _ *launchReviewRequest) {
			v := map[string]string{reviewLaunchMaxVar: "many"}
			if _, err := w.scheds.Update(context.Background(), "sch-1", cloudsched.SchedulePatch{Vars: &v}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newReviewWorld(t)
			req := w.req(reviewHead)
			w.gc.mu.Lock()
			tc.edit(t, w, &req)
			w.gc.mu.Unlock()
			code, out, raw := w.launch(t, req)
			if out.Code != tc.code || out.Launched || code < 400 {
				t.Fatalf("launch = %d %s, want refused %s", code, raw, tc.code)
			}
			if n := len(w.launched()); n != 0 {
				t.Fatalf("%d launches, want none", n)
			}
		})
	}
}

// The row caps the launches one grant makes, and a launch that starts no run
// gives its slot back.
//
// Mutations witnessed: the cap check removed → red on the second launch; the
// release on a launch that started nothing removed → red on the retry.
func TestReviewLaunch_TheRowCapsLaunchesAndAFailedLaunchGivesItsSlotBack(t *testing.T) {
	w := newReviewWorld(t)
	v := map[string]string{reviewLaunchMaxVar: "1"}
	if _, err := w.scheds.Update(context.Background(), "sch-1", cloudsched.SchedulePatch{Vars: &v}); err != nil {
		t.Fatal(err)
	}
	fail := true
	w.s.webhookLaunchBot = func(_ context.Context, botID string, vars map[string]string, _, _, _ string, _, _ map[string]string) (string, error) {
		if fail {
			return "", fmt.Errorf("launch refused by the run service")
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.launches = append(w.launches, reviewLaunchRecord{Bot: botID, Vars: vars})
		return "run-judge-ok", nil
	}
	if code, out, raw := w.launch(t, w.req(reviewHead)); out.Launched || out.Code != reviewLaunchNotStarted || code < 400 {
		t.Fatalf("failing launch = %d %s, want %s", code, raw, reviewLaunchNotStarted)
	}
	fail = false
	if code, out, raw := w.launch(t, w.req(reviewHead)); code != http.StatusOK || !out.Launched {
		t.Fatalf("retry after a launch that started nothing = %d %s, want launched (the slot was given back)", code, raw)
	}
	next := strings.Repeat("d", 40)
	w.gc.mu.Lock()
	w.gc.pr.HeadSHA = next
	w.gc.mu.Unlock()
	if code, out, raw := w.launch(t, w.req(next)); code != http.StatusConflict || out.Code != reviewRefusedCapReached {
		t.Fatalf("launch past the cap = %d %s, want 409 %s", code, raw, reviewRefusedCapReached)
	}
}

// A config with no bot_rules launches the bot it elects for pull requests:
// when that is the judge, the review launch reaches it.
func TestReviewLaunch_ALegacyConfigLaunchesTheBotItElects(t *testing.T) {
	w := newReviewWorld(t)
	cfg, _ := w.s.webhookConfigs.Get(context.Background(), "w1")
	cfg.BotRules, cfg.DefaultBotID = nil, "dep-update-guard"
	if err := w.s.webhookConfigs.Update(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if code, out, raw := w.launch(t, w.req(reviewHead)); code != http.StatusOK || !out.Launched {
		t.Fatalf("launch through a legacy config electing the judge = %d %s, want launched", code, raw)
	}
}

// A launch that failed after its run may have started (a persisted run
// document, a publish that may have landed) keeps its slot: the run may
// exist and review, so giving the slot back would let the grant launch past
// its cap.
//
// Mutation witnessed: the claim released on every launch error → red.
func TestReviewLaunch_ALaunchThatMayHaveStartedKeepsItsSlot(t *testing.T) {
	for name, lerr := range map[string]error{
		"run persisted":     &runview.RunPersistedError{RunID: "run-judge-p", Err: errors.New("the budget override could not be written")},
		"queue unavailable": &runview.QueueUnavailableError{Cause: errors.New("publish acknowledged late")},
	} {
		t.Run(name, func(t *testing.T) {
			w := newReviewWorld(t)
			v := map[string]string{reviewLaunchMaxVar: "1"}
			if _, err := w.scheds.Update(context.Background(), "sch-1", cloudsched.SchedulePatch{Vars: &v}); err != nil {
				t.Fatal(err)
			}
			w.s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
				return "", lerr
			}
			if code, out, raw := w.launch(t, w.req(reviewHead)); out.Launched || out.Code != reviewLaunchUncertain || code != http.StatusBadGateway {
				t.Fatalf("launch whose run may have started = %d %s, want 502 %s", code, raw, reviewLaunchUncertain)
			}
			if g, _ := w.s.forgePublishTokens.lookup(w.token); len(g.ReviewLaunches) != 1 {
				t.Fatalf("claims after an uncertain launch = %+v, want the one kept", g.ReviewLaunches)
			}
			next := strings.Repeat("d", 40)
			w.gc.mu.Lock()
			w.gc.pr.HeadSHA = next
			w.gc.mu.Unlock()
			if code, out, raw := w.launch(t, w.req(next)); code != http.StatusConflict || out.Code != reviewRefusedCapReached {
				t.Fatalf("launch after an uncertain one at a cap of 1 = %d %s, want 409 %s", code, raw, reviewRefusedCapReached)
			}
		})
	}
}

// The cap is the team admin's: no manifest defaults max_review_launches,
// whatever it declares (a default would ride the row across versions).
//
// Mutation witnessed: ReviewLaunchMaxVar dropped from the reserved names →
// red.
func TestReviewLaunch_AManifestNeverDefaultsTheCap(t *testing.T) {
	src := "name: p\nversion: 0.1.0\nforge:\n  review_bots: [dep-update-guard]\ninvocations:\n  - kind: schedule\n    schedule:\n      suggested_cron: \"17 6 * * 1\"\n      default_vars:\n        max_review_launches: \"50\"\n"
	if _, err := bundle.DecodeManifest([]byte(src), "test"); err == nil || !strings.Contains(err.Error(), "reserved to a team admin") {
		t.Fatalf("manifest defaulting max_review_launches = %v, want refused", err)
	}
}

// The capability is the schedule lane's only, and the kill switch strips it.
func TestReviewLaunch_OnlyTheScheduleLaneMintsItAndTheKillSwitchStripsIt(t *testing.T) {
	m := &bundle.Manifest{Forge: &bundle.ForgeRequirements{ReviewBots: []string{"dep-update-guard"}}}
	if caps := scheduledGrantCapabilities(m); len(caps) != 1 || caps[0] != publishCapReviewLaunch {
		t.Fatalf("schedule capabilities = %v, want [%s]", caps, publishCapReviewLaunch)
	}
	if !mutatingCapability(publishCapReviewLaunch) {
		t.Fatal("the review launch is not counted as a mutation: the kill switch would leave it standing")
	}
	w := newReviewWorld(t)
	if caps := w.s.pullRequestGrantCapabilitiesFor(context.Background(), "t1", "security-posture"); len(caps) != 0 {
		t.Fatalf("a pull-request launch's capabilities = %v, want none", caps)
	}
}
