package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/dispatcher/native"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/knowledge"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// The auto-fix lane launches a code-mutating bot with no human in the loop, on
// money the team pays. Every one of its refusals is therefore load-bearing, and
// a refusal that silently stops working is indistinguishable from the lane
// simply not firing — so they are pinned here rather than trusted to the
// walk-through.
//
// The happy path is exercised by the integration-shaped test at the bottom; the
// table above it is the set of ways it must NOT fire.
func TestAutofixRefusesWhatItMust(t *testing.T) {
	const (
		team   = "t1"
		repo   = "acme/widgets"
		prURL  = "https://github.com/acme/widgets/pull/7"
		head   = "cafe1234cafe1234cafe1234cafe1234cafe1234"
		gateNm = "iterion/review"
	)

	type world struct {
		s        *Server
		launched *int
	}
	build := func(t *testing.T, tune func(*Server, *forge.RepoIntegration, *webhooks.Config)) world {
		t.Helper()
		s := newWebhookTestServer(t)
		s.cfg.WorkDir = writeConsumerBotFixture(t, "fixer-bot", "prior_review")

		rs, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		s.cfg.Store = rs

		conns := connection.NewMemoryForgeStore()
		conn := forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub}
		if err := conns.Create(context.Background(), conn); err != nil {
			t.Fatal(err)
		}
		s.forgeConnections = conns
		s.forgePublishTokens = NewForgePublishTokenRegistry()
		s.forgePublishTokens.Register("run-token", ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo})

		ints := forge.NewMemoryRepoIntegrationStore()
		integ := forge.RepoIntegration{
			ID: "i1", TenantID: team, ConnectionID: "c1", RepoFullName: repo,
			BotIDs: []string{"fixer-bot"}, WebhookID: "w1", AutoFixOnGateFailure: true,
			LaunchVars: map[string]string{gateContextVar: gateNm},
		}
		cfg := webhooks.Config{ID: "w1", TenantID: team, Enabled: true, BotIDs: []string{"fixer-bot"}}
		if tune != nil {
			tune(s, &integ, &cfg)
		}
		if err := ints.Create(context.Background(), integ); err != nil {
			t.Fatal(err)
		}
		s.forgeIntegrations = ints
		if err := s.webhookConfigs.Create(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}

		s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
			return stubGateClient{head: head, state: forge.CommitStateFailure, ctxName: gateNm}, nil
		}

		launched := 0
		s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
			launched++
			return "run-fixer", nil
		}
		return world{s: s, launched: &launched}
	}

	// seedRun writes the reviewing run the event will point at.
	seedRun := func(t *testing.T, s *Server, botID string, inputs map[string]any) string {
		t.Helper()
		id, err := store.GenerateRunID()
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.cfg.Store.CreateRun(context.Background(), id, botID, inputs)
		if err != nil {
			t.Fatal(err)
		}
		// CreateRun's third argument is the WORKFLOW name; the bot id is a
		// separate field the launch path sets, and the resolver matches on it.
		run.BotID = botID
		run.Status = store.RunStatusFinished
		if err := s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}

	gatingInputs := map[string]any{
		"pr_url": prURL, "gate_context": gateNm, "head_sha": head,
		forgePublishVarToken: "run-token",
	}

	cases := []struct {
		name    string
		inputs  map[string]any
		botID   string
		tune    func(*Server, *forge.RepoIntegration, *webhooks.Config)
		because string
	}{
		{
			name: "the repo did not opt in", inputs: gatingInputs, botID: "reviewer-bot",
			tune:    func(_ *Server, i *forge.RepoIntegration, _ *webhooks.Config) { i.AutoFixOnGateFailure = false },
			because: "off is the default, and a repo that never asked must never get an unattended code-mutating run",
		},
		{
			name:    "the run pinned no gate context",
			inputs:  map[string]any{"pr_url": prURL, "head_sha": head, forgePublishVarToken: "run-token"},
			botID:   "reviewer-bot",
			because: "with no pinned context there is no check to read a verdict from",
		},
		{
			name:    "the run names no revision",
			inputs:  map[string]any{"pr_url": prURL, "gate_context": gateNm, forgePublishVarToken: "run-token"},
			botID:   "reviewer-bot",
			because: "a run that cannot say which commit it judged cannot justify acting on any",
		},
		{
			name:    "the run holds no publish grant",
			inputs:  map[string]any{"pr_url": prURL, "gate_context": gateNm, "head_sha": head},
			botID:   "reviewer-bot",
			because: "the grant is what bounds this to a repo the team actually connected",
		},
		{
			// Mutation witnessed: the pullRequestGrant call in autofixForRunID
			// replaced by the raw lookup → the fixer launches → red.
			name: "the run's grant is bound to no pull request",
			inputs: map[string]any{
				"pr_url": prURL, "gate_context": gateNm, "head_sha": head,
				forgePublishVarToken: "schedule-token",
			},
			botID: "reviewer-bot",
			tune: func(s *Server, _ *forge.RepoIntegration, _ *webhooks.Config) {
				// The record scheduledRunGrant mints (#3130).
				if err := s.forgePublishTokens.Register("schedule-token", ForgePublishGrant{
					TeamID: team, ConnectionID: "c1", Repo: repo,
					Capabilities: []string{publishCapDispatchWorkflow}, NoPullRequest: true,
				}); err != nil {
					panic(err)
				}
			},
			because: "a scheduled run's grant bounds no launch onto a pull request, whatever pr_url its vars carry",
		},
		{
			name: "the pr_url points outside the grant's repo",
			inputs: map[string]any{
				"pr_url": "https://github.com/attacker/elsewhere/pull/1", "gate_context": gateNm,
				"head_sha": head, forgePublishVarToken: "run-token",
			},
			botID:   "reviewer-bot",
			because: "pr_url is a caller-chosen launch var; unchecked it would aim a mutating bot at any repo the connection reaches",
		},
		{
			// Mutation witnessed: the webhookLiveness check in the auto-fix
			// lane removed → the fixer launches → red (both cases).
			name: "the webhook is disabled", inputs: gatingInputs, botID: "reviewer-bot",
			tune:    func(_ *Server, _ *forge.RepoIntegration, c *webhooks.Config) { c.Enabled = false },
			because: "a disabled webhook launches nothing at ingress, so no lane may launch through it (#4024)",
		},
		{
			name: "the webhook's provisioning epoch is retired", inputs: gatingInputs, botID: "reviewer-bot",
			tune:    func(_ *Server, _ *forge.RepoIntegration, c *webhooks.Config) { c.ProvisionIntegrationID = "i-retired" },
			because: "a retired epoch launches nothing at ingress, so no lane may launch through it (#4024)",
		},
		{
			name: "the fixer is not permitted on the webhook", inputs: gatingInputs, botID: "reviewer-bot",
			tune:    func(_ *Server, _ *forge.RepoIntegration, c *webhooks.Config) { c.BotIDs = []string{"someone-else"} },
			because: "the webhook's bot scope is the same admission every other lane applies",
		},
		{
			name: "the finished run IS the fixer", inputs: gatingInputs, botID: "fixer-bot",
			because: "a bot re-triggering itself on its own red verdict is a loop, refused on its face",
		},
		{
			// Found adversarially: gate_context comes from the RUN's inputs,
			// which whoever launched it chose. Unchecked, any red status on the
			// head whose name some run had used — a failing CI build, a
			// coverage bot — would launch a code-pushing agent.
			name: "the red status is not the check the repo pinned",
			inputs: map[string]any{
				"pr_url": prURL, "gate_context": "ci/build", "head_sha": head,
				forgePublishVarToken: "run-token",
			},
			botID:   "reviewer-bot",
			because: "only the repo's own required check may drive an unattended push",
		},
		{
			name: "the repo pinned no gate context at all", inputs: gatingInputs, botID: "reviewer-bot",
			tune:    func(_ *Server, i *forge.RepoIntegration, _ *webhooks.Config) { i.LaunchVars = nil },
			because: "a repo that pinned none has made no check required, so there is no gate to react to",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := build(t, c.tune)
			runID := seedRun(t, w.s, c.botID, c.inputs)
			_ = w.s.autofixForRun(context.Background(), trigger.Event{
				Source: trigger.SourceRun, Kind: trigger.KindRunFinished,
				Subject: trigger.Subject{ID: runID},
			})
			if *w.launched != 0 {
				t.Errorf("launched a fixer anyway — %s", c.because)
			}
		})
	}

	// The reconciler's synthetic failure means "the review DIED", not "the
	// review found problems". There are no findings behind it, so launching a
	// fixer would push code against an instruction to fix nothing — recovery
	// for a dead review is the relaunch lane's job (re-run the REVIEWER).
	t.Run("a synthetic interruption is not a verdict to fix", func(t *testing.T) {
		w := build(t, nil)
		// After build: the fixture pins its own gate client last.
		w.s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
			return stubGateClient{head: head, state: forge.CommitStateFailure, ctxName: gateNm,
				desc: gateInterruptedDescription}, nil
		}
		runID := seedRun(t, w.s, "reviewer-bot", gatingInputs)
		_ = w.s.autofixForRun(context.Background(), trigger.Event{
			Source: trigger.SourceRun, Kind: trigger.KindRunFinished,
			Subject: trigger.Subject{ID: runID},
		})
		if *w.launched != 0 {
			t.Error("launched a fixer on a review that never happened")
		}
	})

	// Fork guard — the autofix push pair (base CloneURL + pr.SourceBranch)
	// does not name one repository on a fork. #642 class fix (B2): the
	// autofix lane resolves the same forge.PullRef the command lane does,
	// so it inherits the SameRepoAs check. Empty HeadRepoFullName
	// (deleted-fork payloads) MUST refuse too.
	t.Run("a fork PR never gets an unattended fix", func(t *testing.T) {
		w := build(t, nil)
		w.s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
			return stubGateClient{head: head, state: forge.CommitStateFailure, ctxName: gateNm,
				headRepo: "mallory/widgets"}, nil
		}
		runID := seedRun(t, w.s, "reviewer-bot", gatingInputs)
		_ = w.s.autofixForRun(context.Background(), trigger.Event{
			Source: trigger.SourceRun, Kind: trigger.KindRunFinished,
			Subject: trigger.Subject{ID: runID},
		})
		if *w.launched != 0 {
			t.Fatal("autofix launched on a fork PR — the fixer would push LLM commits to the base repo")
		}
	})
	t.Run("an empty head repo fails closed too", func(t *testing.T) {
		w := build(t, nil)
		w.s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
			return emptyHeadGateClient{stubGateClient{head: head, state: forge.CommitStateFailure, ctxName: gateNm}}, nil
		}
		runID := seedRun(t, w.s, "reviewer-bot", gatingInputs)
		_ = w.s.autofixForRun(context.Background(), trigger.Event{
			Source: trigger.SourceRun, Kind: trigger.KindRunFinished,
			Subject: trigger.Subject{ID: runID},
		})
		if *w.launched != 0 {
			t.Fatal("autofix launched with an empty HeadRepoFullName — deleted-fork payloads must fail closed")
		}
	})

	// A resumable failure whose retry is ARMED is not a dead run: the sweeper
	// will resume it and the gate it left is about to change. (One with no
	// retry armed is final — same distinction the reconciler applies.)
	t.Run("an armed retry is not a verdict", func(t *testing.T) {
		w := build(t, nil)
		id, err := store.GenerateRunID()
		if err != nil {
			t.Fatal(err)
		}
		run, err := w.s.cfg.Store.CreateRun(context.Background(), id, "reviewer-bot", gatingInputs)
		if err != nil {
			t.Fatal(err)
		}
		run.BotID = "reviewer-bot"
		run.Status = store.RunStatusFailedResumable
		at := time.Now().UTC().Add(time.Hour)
		run.RetryState = &store.RunRetryState{RetryAfter: &at, Reason: "usage_window"}
		if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		_ = w.s.autofixForRun(context.Background(), trigger.Event{
			Source: trigger.SourceRun, Kind: trigger.KindRunFailed,
			Subject: trigger.Subject{ID: run.ID},
		})
		if *w.launched != 0 {
			t.Error("acted on a run that is expected to resume and post its own verdict")
		}
	})

	// The per-head claim bounds a fixer that STOPS pushing. One that keeps
	// pushing without converging moves the head every pass, which frees a fresh
	// claim each time — so a ceiling per PR is the only thing that ends it, and
	// the org cost cap (the other backstop) defaults to unlimited.
	t.Run("a PR that never converges stops being auto-fixed", func(t *testing.T) {
		w := build(t, nil)
		for i := 0; i < maxAutofixAttemptsPerPR; i++ {
			if err := w.s.webhookDeliveries.Insert(context.Background(), webhooks.Delivery{
				ID: "spent-" + string(rune('a'+i)), TenantID: team, WebhookID: "w1",
				IdempotencyKey: "k" + string(rune('a'+i)), Status: webhooks.StatusLaunched,
				EventKind: autofixEventKind, ProjectPath: repo, SubjectID: "pr:7", RunID: "r",
			}); err != nil {
				t.Fatal(err)
			}
		}
		runID := seedRun(t, w.s, "reviewer-bot", gatingInputs)
		_ = w.s.autofixForRun(context.Background(), trigger.Event{
			Source: trigger.SourceRun, Kind: trigger.KindRunFinished,
			Subject: trigger.Subject{ID: runID},
		})
		if *w.launched != 0 {
			t.Errorf("a %dth unattended pass fired on a PR that has not converged", maxAutofixAttemptsPerPR+1)
		}
	})

	// The ceiling is a whole-audit count, not a recent-window scan: 300
	// unrelated deliveries on the same busy webhook must not push the spent
	// attempts out of a page and silently re-arm the bound.
	t.Run("the ceiling survives a busy audit", func(t *testing.T) {
		w := build(t, nil)
		for i := 0; i < maxAutofixAttemptsPerPR; i++ {
			if err := w.s.webhookDeliveries.Insert(context.Background(), webhooks.Delivery{
				ID: "spent-busy-" + string(rune('a'+i)), TenantID: team, WebhookID: "w1",
				IdempotencyKey: "kb" + string(rune('a'+i)), Status: webhooks.StatusLaunched,
				EventKind: autofixEventKind, ProjectPath: repo, SubjectID: "pr:7", RunID: "r",
			}); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 300; i++ {
			if err := w.s.webhookDeliveries.Insert(context.Background(), webhooks.Delivery{
				ID: fmt.Sprintf("noise-%d", i), TenantID: team, WebhookID: "w1",
				IdempotencyKey: fmt.Sprintf("noise-%d", i), Status: webhooks.StatusLaunched,
				EventKind: "merge_request", ProjectPath: repo, RunID: "r",
			}); err != nil {
				t.Fatal(err)
			}
		}
		runID := seedRun(t, w.s, "reviewer-bot", gatingInputs)
		_ = w.s.autofixForRun(context.Background(), trigger.Event{
			Source: trigger.SourceRun, Kind: trigger.KindRunFinished,
			Subject: trigger.Subject{ID: runID},
		})
		if *w.launched != 0 {
			t.Error("noise deliveries re-armed the per-PR ceiling — the count must be exact over the whole audit")
		}
	})

	// The sweep net offers EVERY run in the notifiable window, cancelled rows
	// included — the event path never carried them (kind filter), so the
	// status gate is what keeps an operator's stop from becoming a code push.
	t.Run("a cancelled run never fixes", func(t *testing.T) {
		w := build(t, nil)
		id, err := store.GenerateRunID()
		if err != nil {
			t.Fatal(err)
		}
		run, err := w.s.cfg.Store.CreateRun(context.Background(), id, "reviewer-bot", gatingInputs)
		if err != nil {
			t.Fatal(err)
		}
		run.BotID = "reviewer-bot"
		run.Status = store.RunStatusCancelled
		if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		w.s.autofixOffer(context.Background(), run.ID)
		if *w.launched != 0 {
			t.Error("the sweep offer launched a fixer off a cancelled run — an operator's stop is not a verdict")
		}
	})

	// A settled head must cost ZERO forge round-trips on re-offer: the sweep
	// net re-offers every gating run ~once a minute for an hour, against the
	// same App quota the merge-gate reconciler lives on — without the early
	// claim probe the net starves the gate it backs.
	t.Run("a settled head costs no forge traffic", func(t *testing.T) {
		w := build(t, nil)
		counter := &countingGateClient{inner: stubGateClient{head: head, state: forge.CommitStateFailure, ctxName: gateNm}}
		w.s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
			return counter, nil
		}
		if err := w.s.webhookDeliveries.Insert(context.Background(), webhooks.Delivery{
			ID: "settled", TenantID: team, WebhookID: "w1",
			IdempotencyKey: autofixIdemKey(team, repo, 7, head),
			Status:         webhooks.StatusLaunched, RunID: "r-done",
		}); err != nil {
			t.Fatal(err)
		}
		runID := seedRun(t, w.s, "reviewer-bot", gatingInputs)
		for i := 0; i < 5; i++ {
			w.s.autofixOffer(context.Background(), runID)
		}
		if *w.launched != 0 {
			t.Fatal("a settled head launched again")
		}
		if counter.calls != 0 {
			t.Fatalf("%d forge calls for a settled head, want 0 — the sweep amplifies this ~57× per hour", counter.calls)
		}
	})

	// The per-head claim is what bounds the loop: the fixer pushes, the head
	// moves, and only then is another attempt available. Without it a red gate
	// that nobody fixes relaunches on every re-review, forever, on real money.
	t.Run("one attempt per head sha", func(t *testing.T) {
		w := build(t, nil)
		idem := knowledge.ChecksumHex([]byte("autofix|" + team + "|" + repo + "|7|" + head))
		if err := w.s.webhookDeliveries.Insert(context.Background(), webhooks.Delivery{
			ID: "d1", TenantID: team, WebhookID: "w1", IdempotencyKey: idem, Status: webhooks.StatusLaunched,
		}); err != nil {
			t.Fatal(err)
		}
		got, err := w.s.webhookDeliveries.GetByIdempotencyKey(context.Background(), idem)
		if err != nil || got.ID != "d1" {
			t.Fatalf("the claim key must be readable back, got %+v (%v)", got, err)
		}
		runID := seedRun(t, w.s, "reviewer-bot", gatingInputs)
		_ = w.s.autofixForRun(context.Background(), trigger.Event{
			Source: trigger.SourceRun, Kind: trigger.KindRunFinished,
			Subject: trigger.Subject{ID: runID},
		})
		if *w.launched != 0 {
			t.Error("a second attempt fired on a head that already had one — the loop is unbounded")
		}
	})

	// A fixer launch that cannot START (a queue blip, a deploy window, a broken
	// plugin source) is a different loop from the one the per-PR ceiling
	// bounds: that ceiling counts LAUNCHED passes, and a launch_error row is
	// retryable by design, so every sweep offer re-attempted the same failure
	// (2026-08-26: ~90 minutes of it). The failure budget on the claim row
	// bounds it — retried on a backoff, escalated to the board once spent,
	// then left alone.
	t.Run("a fixer launch that keeps failing is retried on a backoff, escalated once, then left alone", func(t *testing.T) {
		w := build(t, nil)
		at := time.Date(2026, 8, 26, 16, 9, 0, 0, time.UTC)
		w.s.gateClock = func() time.Time { return at }
		fails := 0
		w.s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
			fails++
			return "", errors.New("cloudpublisher: publish: nats: no responders available")
		}
		board, err := native.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w.s.cfg.CloudBoardFor = func(string) native.BoardStore { return board }
		rc := &fakeReviewClient{}
		w.s.forgeReviewClientFor = func(context.Context, forge.Connection) (forge.ReviewClient, error) {
			return rc, nil
		}
		runID := seedRun(t, w.s, "reviewer-bot", gatingInputs)
		offer := func() { w.s.autofixOffer(context.Background(), runID) }
		cards := func() int {
			t.Helper()
			got, err := board.List(native.ListFilter{Labels: []string{gateAutofixLabel}})
			if err != nil {
				t.Fatal(err)
			}
			return len(got)
		}

		offer()
		if fails != 1 {
			t.Fatalf("launch attempts after the first offer = %d, want 1", fails)
		}
		offer()
		offer()
		if fails != 1 {
			t.Fatalf("re-attempted inside the backoff: %d launch attempts, want still 1", fails)
		}
		at = at.Add(5*time.Minute + time.Second)
		offer()
		if fails != 2 {
			t.Fatalf("launch attempts once the first backoff elapsed = %d, want 2", fails)
		}
		if n := cards(); n != 0 {
			t.Fatalf("escalated before the budget was spent (%d card(s))", n)
		}
		at = at.Add(10*time.Minute + time.Second)
		offer()
		if fails != 3 {
			t.Fatalf("launch attempts once the second backoff elapsed = %d, want 3", fails)
		}
		if n := cards(); n != 1 || rc.calls != 1 {
			t.Fatalf("after the third failure: cards=%d comments=%d, want 1/1", n, rc.calls)
		}
		got, _ := board.List(native.ListFilter{Labels: []string{gateAutofixLabel}})
		if !strings.Contains(got[0].Body, "3 times") || !strings.Contains(got[0].Body, "no responders") {
			t.Fatalf("the card must say how many times and why:\n%s", got[0].Body)
		}
		for i := 0; i < 3; i++ {
			at = at.Add(time.Hour)
			offer()
		}
		if fails != 3 || cards() != 1 || rc.calls != 1 {
			t.Fatalf("after exhaustion: attempts=%d cards=%d comments=%d, want 3/1/1 — the lane must stop", fails, cards(), rc.calls)
		}
	})
}

// The table above only means something if the lane CAN fire: an assertion that
// nothing launched is satisfied just as well by a lane that never works. This is
// the positive control, and it runs the same builder as every refusal case.
func TestAutofixLaunchesTheFixerOnARedGate(t *testing.T) {
	const (
		team  = "t1"
		repo  = "acme/widgets"
		prURL = "https://github.com/acme/widgets/pull/7"
		head  = "cafe1234cafe1234cafe1234cafe1234cafe1234"
	)
	s := newWebhookTestServer(t)
	s.cfg.WorkDir = writeConsumerBotFixture(t, "fixer-bot", "prior_review")
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.Store = rs
	conns := connection.NewMemoryForgeStore()
	if err := conns.Create(context.Background(), forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub}); err != nil {
		t.Fatal(err)
	}
	s.forgeConnections = conns
	s.forgePublishTokens = NewForgePublishTokenRegistry()
	s.forgePublishTokens.Register("run-token", ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo})
	ints := forge.NewMemoryRepoIntegrationStore()
	if err := ints.Create(context.Background(), forge.RepoIntegration{
		ID: "i1", TenantID: team, ConnectionID: "c1", RepoFullName: repo,
		BotIDs: []string{"fixer-bot"}, WebhookID: "w1", AutoFixOnGateFailure: true,
		LaunchVars: map[string]string{gateContextVar: "iterion/review"},
	}); err != nil {
		t.Fatal(err)
	}
	s.forgeIntegrations = ints
	if err := s.webhookConfigs.Create(context.Background(), webhooks.Config{
		ID: "w1", TenantID: team, Enabled: true, BotIDs: []string{"fixer-bot"},
	}); err != nil {
		t.Fatal(err)
	}
	s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
		return stubGateClient{head: head, state: forge.CommitStateFailure, ctxName: "iterion/review"}, nil
	}

	var gotBot string
	var gotVars map[string]string
	var gotCtx context.Context
	s.webhookLaunchBot = func(ctx context.Context, botID string, vars map[string]string, _, _, _ string, _, _ map[string]string) (string, error) {
		gotBot, gotVars, gotCtx = botID, vars, ctx
		return "run-fixer", nil
	}

	id, err := store.GenerateRunID()
	if err != nil {
		t.Fatal(err)
	}
	run, err := rs.CreateRun(context.Background(), id, "reviewer-bot", map[string]any{
		"pr_url": prURL, "gate_context": "iterion/review", "head_sha": head,
		forgePublishVarToken: "run-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	run.BotID = "reviewer-bot"
	run.Status = store.RunStatusFinished
	if err := rs.SaveRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}

	if err := s.autofixForRun(context.Background(), trigger.Event{
		Source: trigger.SourceRun, Kind: trigger.KindRunFinished,
		Subject: trigger.Subject{ID: run.ID},
	}); err != nil {
		t.Fatalf("handler returned %v", err)
	}
	if gotBot != "fixer-bot" {
		t.Fatalf("launched %q, want the bot that declares it consumes a review", gotBot)
	}
	// A bus handler is not an HTTP request: it carries neither identity unless
	// this lane stamps both. The auth half gates admission; the STORE half is
	// what every tenant-scoped query asserts on, and a launch missing it does
	// not fail — it trips the tenancy guard deep inside SaveRun and takes the
	// process down. The stub below this seam is exactly where that was
	// invisible, so the contract is asserted on the ctx handed across it.
	if tenant, ok := store.TenantFromContext(gotCtx); !ok || tenant != "t1" {
		t.Errorf("launch ctx carries no store tenant (got %q, ok=%v) — the launch would reach Mongo untenanted", tenant, ok)
	}
	if id, ok := auth.FromContext(gotCtx); !ok || id.TeamID != "t1" {
		t.Errorf("launch ctx carries no auth identity (got %+v, ok=%v) — the admission gate has nothing to meter", id, ok)
	}
	// It must reach the fixer knowing WHICH revision it is answering for, or the
	// verdict it posts at the end cannot be pinned to one.
	if gotVars["head_sha"] != head || gotVars["pr_url"] != prURL {
		t.Errorf("the launch lacks its PR context: %v", gotVars)
	}
	// And the claim must exist afterwards, or the next re-review fires again.
	idem := knowledge.ChecksumHex([]byte("autofix|" + team + "|" + repo + "|7|" + head))
	if _, err := s.webhookDeliveries.GetByIdempotencyKey(context.Background(), idem); err != nil {
		t.Errorf("no per-head claim was recorded (%v) — the loop would be unbounded", err)
	}
}

// TestAutofixOnGitLabResolvesTheHeadRepo drives the lane through the REAL
// GitLab client — no gate-client stub. The fail-closed fork guard reads
// forge.PullRef.HeadRepoFullName, which only the provider adapter can supply,
// so a stub that fills it in certifies nothing about GitLab. A same-project MR
// must launch the fixer on the MR's source branch; a fork MR must be refused —
// the MR payload names no source project path, so its head is unproven, which
// is the right answer for a lane that pushes to the base repo.
func TestAutofixOnGitLabResolvesTheHeadRepo(t *testing.T) {
	const (
		team   = "t1"
		repo   = "acme/widgets"
		head   = "cafe1234cafe1234cafe1234cafe1234cafe1234"
		gateNm = "iterion/review"
	)
	cases := []struct {
		name          string
		sourceProject int
		wantLaunch    bool
	}{
		{"a same-project MR launches the fixer", 3, true},
		{"a fork MR is refused — its head repo cannot be proven", 5, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch p := r.URL.EscapedPath(); {
				case strings.HasSuffix(p, "/projects/acme%2Fwidgets/merge_requests/7"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"iid": 7, "title": "feat: x", "state": "opened", "sha": head,
						"source_branch": "feat/x", "target_branch": "main",
						"source_project_id": c.sourceProject, "target_project_id": 3,
						"web_url": "https://gl/acme/widgets/-/merge_requests/7",
						"author":  map[string]any{"username": "alice"},
					})
				case strings.HasSuffix(p, "/projects/acme%2Fwidgets/repository/commits/"+head+"/statuses"):
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"id": 1, "status": "failed", "name": gateNm, "description": "2 findings"},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(gl.Close)
			prURL := gl.URL + "/acme/widgets/-/merge_requests/7"

			s := newWebhookTestServer(t)
			s.cfg.WorkDir = writeConsumerBotFixture(t, "fixer-bot", "prior_review")
			rs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s.cfg.Store = rs
			conn := forge.Connection{
				ID: "c-gl", TenantID: team, Provider: forge.ProviderGitLab, Kind: forge.KindPAT,
				Status: forge.StatusActive, ForgeBaseURL: gl.URL, Purpose: forge.PurposeRuntime, CreatedAt: time.Now(),
			}
			sealed, err := connection.SealForgePAT(s.sealer, conn.ID, "glpat-connection")
			if err != nil {
				t.Fatal(err)
			}
			conn.SealedPayload = sealed
			conns := connection.NewMemoryForgeStore()
			if err := conns.Create(context.Background(), conn); err != nil {
				t.Fatal(err)
			}
			s.forgeConnections = conns
			s.forgePublishTokens = NewForgePublishTokenRegistry()
			s.forgePublishTokens.Register("run-token", ForgePublishGrant{TeamID: team, ConnectionID: conn.ID, Repo: repo})
			ints := forge.NewMemoryRepoIntegrationStore()
			if err := ints.Create(context.Background(), forge.RepoIntegration{
				ID: "i1", TenantID: team, ConnectionID: conn.ID, RepoFullName: repo,
				BotIDs: []string{"fixer-bot"}, WebhookID: "w1", AutoFixOnGateFailure: true,
				LaunchVars: map[string]string{gateContextVar: gateNm},
			}); err != nil {
				t.Fatal(err)
			}
			s.forgeIntegrations = ints
			if err := s.webhookConfigs.Create(context.Background(), webhooks.Config{
				ID: "w1", TenantID: team, Enabled: true, BotIDs: []string{"fixer-bot"},
			}); err != nil {
				t.Fatal(err)
			}

			var launches int
			var gotBot, gotRepoURL, gotRef string
			s.webhookLaunchBot = func(_ context.Context, botID string, _ map[string]string, repoURL, repoRef, _ string, _, _ map[string]string) (string, error) {
				launches++
				gotBot, gotRepoURL, gotRef = botID, repoURL, repoRef
				return "run-fixer", nil
			}

			id, err := store.GenerateRunID()
			if err != nil {
				t.Fatal(err)
			}
			run, err := rs.CreateRun(context.Background(), id, "reviewer-bot", map[string]any{
				"pr_url": prURL, "gate_context": gateNm, "head_sha": head,
				forgePublishVarToken: "run-token",
			})
			if err != nil {
				t.Fatal(err)
			}
			run.BotID = "reviewer-bot"
			run.Status = store.RunStatusFinished
			if err := rs.SaveRun(context.Background(), run); err != nil {
				t.Fatal(err)
			}
			if err := s.autofixForRun(context.Background(), trigger.Event{
				Source: trigger.SourceRun, Kind: trigger.KindRunFinished,
				Subject: trigger.Subject{ID: run.ID},
			}); err != nil {
				t.Fatalf("handler returned %v", err)
			}
			if !c.wantLaunch {
				if launches != 0 {
					t.Fatalf("launched %s on a fork MR — the fixer would push to a base-repo ref", gotBot)
				}
				return
			}
			if launches != 1 {
				t.Fatalf("a same-project GitLab MR with a red gate must launch the fixer once, got %d launches — the head repo the fork guard reads was not resolved by the adapter", launches)
			}
			if gotBot != "fixer-bot" || gotRepoURL != forge.CloneURLFor(gl.URL, repo) || gotRef != "feat/x" {
				t.Fatalf("launched %s on %s@%s, want fixer-bot on %s@feat/x", gotBot, gotRepoURL, gotRef, forge.CloneURLFor(gl.URL, repo))
			}
		})
	}
}

// stubGateClient answers with one commit status on one head.
// countingGateClient counts forge round-trips (the early-claim probe's
// whole point is that a settled head makes none).
type countingGateClient struct {
	inner stubGateClient
	calls int
}

func (c *countingGateClient) GetPullRequest(ctx context.Context, repo string, number int) (forge.PullRef, error) {
	c.calls++
	return c.inner.GetPullRequest(ctx, repo, number)
}
func (c *countingGateClient) SetCommitStatus(ctx context.Context, repo, sha string, st forge.CommitStatus) error {
	c.calls++
	return c.inner.SetCommitStatus(ctx, repo, sha, st)
}
func (c *countingGateClient) ListCommitStatuses(ctx context.Context, repo, sha string) ([]forge.CommitStatus, error) {
	c.calls++
	return c.inner.ListCommitStatuses(ctx, repo, sha)
}

type stubGateClient struct {
	head    string
	state   forge.CommitState
	ctxName string
	desc    string
	// headRepo overrides the PullRef.HeadRepoFullName the stub returns.
	// Empty defaults to the base repo the endpoint was called with (i.e. a
	// same-repo PR), so pre-B2 fixtures stay same-repo without edits.
	headRepo string
}

func (c stubGateClient) GetPullRequest(_ context.Context, base string, number int) (forge.PullRef, error) {
	head := c.headRepo
	if head == "" {
		head = base
	}
	return forge.PullRef{
		Number: number, State: "open", HeadSHA: c.head,
		SourceBranch: "feat/x", TargetBranch: "main",
		HeadRepoFullName: head,
	}, nil
}
func (c stubGateClient) SetCommitStatus(context.Context, string, string, forge.CommitStatus) error {
	return nil
}
func (c stubGateClient) ListCommitStatuses(context.Context, string, string) ([]forge.CommitStatus, error) {
	return []forge.CommitStatus{{Context: c.ctxName, State: c.state, Description: c.desc}}, nil
}

// emptyHeadGateClient answers GetPullRequest with HeadRepoFullName="" — the
// deleted-fork payload shape (both GitHub and Forgejo emit `head.repo: null`
// when the head repo no longer exists, and the parser leaves it empty).
type emptyHeadGateClient struct{ stubGateClient }

func (c emptyHeadGateClient) GetPullRequest(_ context.Context, _ string, number int) (forge.PullRef, error) {
	return forge.PullRef{
		Number: number, State: "open", HeadSHA: c.head,
		SourceBranch: "feat/x", TargetBranch: "main",
		// HeadRepoFullName deliberately empty.
	}, nil
}

// TestReviewFixerIsDerivedNotNamed: the lane must pick the fixer from what a bot
// DECLARES it consumes, never from a bot id in the engine. A repo that enables a
// different fixer gets that one.
func TestReviewFixerIsDerivedNotNamed(t *testing.T) {
	s := newWebhookTestServer(t)
	s.cfg.WorkDir = writeConsumerBotFixture(t, "some-other-fixer", "prior_review")

	if got := s.reviewFixerFor(context.Background(), forge.RepoIntegration{BotIDs: []string{"some-other-fixer"}}); got != "some-other-fixer" {
		t.Errorf("reviewFixerFor = %q, want the bot that declares it consumes a review", got)
	}
	// A bot the repo has not enabled is not a candidate, however it is declared.
	if got := s.reviewFixerFor(context.Background(), forge.RepoIntegration{BotIDs: []string{"unrelated"}}); got != "" {
		t.Errorf("reviewFixerFor = %q, want none — that bot is not enabled on the repo", got)
	}
	if got := s.reviewFixerFor(context.Background(), forge.RepoIntegration{}); got != "" {
		t.Errorf("reviewFixerFor = %q, want none", got)
	}
}

// TestGateStatusOnSeparatesUnreadableFromAbsent pins the distinction the two
// callers assume opposite things from: a provider that cannot list statuses at
// all makes the reconciler abstain from overwriting, and makes this lane
// abstain from launching. Collapsing it into "absent" would flip both.
func TestGateStatusOnSeparatesUnreadableFromAbsent(t *testing.T) {
	ctx := context.Background()

	_, readable, err := gateStatusOn(ctx, noListGateClient{}, "acme/widgets", "abc", "iterion/review")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if readable {
		t.Error("a client that cannot list statuses must not report a readable gate")
	}
	// Readable but absent is a different fact: nothing has posted yet.
	empty := stubGateClient{head: "abc", ctxName: "other/check", state: forge.CommitStateSuccess}
	st, readable, err := gateStatusOn(ctx, empty, "acme/widgets", "abc", "iterion/review")
	if err != nil || !readable || st.State != "" {
		t.Errorf("gateStatusOn = (%q, %v, %v), want the zero state, readable, no error", st.State, readable, err)
	}
}

type noListGateClient struct{}

func (noListGateClient) GetPullRequest(context.Context, string, int) (forge.PullRef, error) {
	return forge.PullRef{}, nil
}
func (noListGateClient) SetCommitStatus(context.Context, string, string, forge.CommitStatus) error {
	return nil
}
