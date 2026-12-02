package server

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/deeplink"
	"github.com/SocialGouv/iterion/pkg/dispatcher/native"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/knowledge"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// blindListBoard simulates the cross-replica race window: List never sees
// what the other replica just created, so the dedup pre-check passes on both.
type blindListBoard struct {
	native.BoardStore
}

func (b blindListBoard) List(native.ListFilter) ([]*native.Issue, error) {
	return nil, nil
}

// The relaunch lane is the recovery half of the reconciler: a gating run that
// died without a verdict gets its bot re-run ONCE per head, through the same
// admission tail as any webhook launch, and a head whose one attempt is spent
// graduates to a board card instead of looping. Pinned here: the launch fires
// with the original run's inputs (minus the per-run grant), the once-per-head
// bound holds, the board card dedups, and a bot the repo no longer enables is
// never relaunched.
func TestGateRelaunch(t *testing.T) {
	const (
		team   = "t1"
		repo   = "acme/widgets"
		prURL  = "https://github.com/acme/widgets/pull/7"
		head   = "cafe1234cafe1234cafe1234cafe1234cafe1234"
		gateNm = "revi/review"
		botID  = "dep-update-guard"
	)

	type world struct {
		s        *Server
		gc       *listingGateClient
		board    native.BoardStore
		launched *int
		lastVars *map[string]string
	}
	build := func(t *testing.T, tune func(*Server, *forge.RepoIntegration, *webhooks.Config)) world {
		t.Helper()
		s := newWebhookTestServer(t)

		rs, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		s.cfg.Store = rs
		s.cfg.PublicURL = "https://iterion.test"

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
			BotIDs: []string{botID}, WebhookID: "w1",
			LaunchVars: map[string]string{gateContextVar: gateNm},
		}
		cfg := webhooks.Config{ID: "w1", TenantID: team, Enabled: true, BotIDs: []string{botID}}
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

		gc := &listingGateClient{fakeGateClient: fakeGateClient{headSHA: head}}
		s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
			return gc, nil
		}

		board, err := native.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		s.cfg.CloudBoardFor = func(string) native.BoardStore { return board }

		launched := 0
		var lastVars map[string]string
		s.webhookLaunchBot = func(_ context.Context, _ string, vars map[string]string, _, _, _ string, _, _ map[string]string) (string, error) {
			launched++
			lastVars = vars
			return "run-relaunched", nil
		}
		return world{s: s, gc: gc, board: board, launched: &launched, lastVars: &lastVars}
	}

	deadInputs := map[string]any{
		"pr_url":             prURL,
		"gate_context":       gateNm,
		"head_sha":           head,
		"arm_automerge":      "true", // the operator's pinned vars must survive the relaunch
		forgePublishVarToken: "run-token",
		forgePublishVarURL:   "https://iterion.test/api/v1/forge/publish-review",
	}
	seedDeadRun := func(t *testing.T, s *Server) string {
		t.Helper()
		id, err := store.GenerateRunID()
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.cfg.Store.CreateRun(context.Background(), id, "dep_update_guard", deadInputs)
		if err != nil {
			t.Fatal(err)
		}
		run.BotID = botID
		run.Status = store.RunStatusFailedResumable // dead: no retry armed
		run.Error = "budget exceeded: duration (2401987036905/2400000000000)"
		if err := s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	// The bot id is part of the claim key: two gating bots on one head are two
	// independent recoveries.
	relaunchIdem := knowledge.ChecksumHex([]byte("gaterelaunch|" + team + "|" + repo + "|7|" + head + "|" + botID))

	t.Run("a dead gating run posts its failure and is relaunched once", func(t *testing.T) {
		w := build(t, nil)
		runID := seedDeadRun(t, w.s)
		if err := w.s.reconcileGateForRun(context.Background(), terminalEvent(runID)); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		// Two statuses, and their ORDER is the contract: the synthetic failure
		// lands BEFORE any recovery (so the PR is never blind even when the
		// relaunch cannot happen), and the recovery run then claims the check
		// back to "running" — a review really is in flight again, and leaving
		// a red cross up would misreport a verdict that was never reached.
		if w.gc.setCalls != 2 {
			t.Fatalf("posted %d statuses, want 2 (failure, then the recovery's claim)", w.gc.setCalls)
		}
		if got := w.gc.posted[0]; got.State != forge.CommitStateFailure || !isSyntheticGateInterruption(got.Description) {
			t.Fatalf("first status = %s/%q, want the synthetic failure BEFORE any recovery", got.State, got.Description)
		}
		if got := w.gc.posted[1]; !isGateInFlight(got) {
			t.Fatalf("second status = %s/%q, want the relaunched run's in-flight claim", got.State, got.Description)
		}
		if *w.launched != 1 {
			t.Fatalf("launched %d runs, want 1 — the dead review's bot must be re-run", *w.launched)
		}
		vars := *w.lastVars
		if vars["pr_url"] != prURL || vars["arm_automerge"] != "true" {
			t.Errorf("relaunch dropped original launch vars: %v", vars)
		}
		if vars[gateRelaunchOfVar] != runID {
			t.Errorf("%s = %q, want the dead run %s — the second death cannot name the original without it", gateRelaunchOfVar, vars[gateRelaunchOfVar], runID)
		}
		if tok := vars[forgePublishVarToken]; tok == "" || tok == "run-token" {
			t.Errorf("publish token = %q — the tail must mint a FRESH grant, not reuse the dead run's", tok)
		}
		// The claim is durable: the delivery row under the per-head key is
		// what makes attempt two impossible.
		if d, err := w.s.webhookDeliveries.GetByIdempotencyKey(context.Background(), relaunchIdem); err != nil || d.RunID != "run-relaunched" {
			t.Errorf("no durable claim under the per-head key (%v, %+v)", err, d)
		}
	})

	// The #49/#68 shape (#3127): a review parked on z.ai's weekly wall is
	// offered to the reconciler while its arming is still settling — the
	// engine has written failed_resumable on USAGE_LIMIT_BLOCKED, the runner's
	// post-engine steps have not yet armed the retry. Counted dead, it was
	// relaunched ("review_died"): two runs per head cycling into the same
	// wall, and the head's one relaunch spent on a quota, not a review.
	seedParkedRun := func(t *testing.T, s *Server, continuation store.ContinuationState) string {
		t.Helper()
		id, err := store.GenerateRunID()
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.cfg.Store.CreateRun(context.Background(), id, "dep_update_guard", deadInputs)
		if err != nil {
			t.Fatal(err)
		}
		run.BotID = botID
		run.Status = store.RunStatusFailedResumable
		run.FailureCode = store.FailureUsageLimitBlocked
		run.Error = `node "security_audit" execution failed: 429 · [1310] Weekly Limit Exhausted. Your limit will reset at 2026-11-14 17:24:00`
		if err := s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		if continuation != "" {
			// The runner's own writer of a continuation, same status.
			if _, err := s.cfg.Store.UpdateRunOutcome(context.Background(), run.ID, store.RunStatusFailedResumable, "",
				store.RunOutcomeMeta{Code: store.FailureUsageLimitBlocked, Continuation: continuation},
				[]store.RunStatus{store.RunStatusFailedResumable}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.cfg.Store.LoadRun(context.Background(), run.ID)
		if err != nil || got.FailureCode != store.FailureUsageLimitBlocked || got.ContinuationState != continuation {
			t.Fatalf("seeded park reads back as %+v (%v), want USAGE_LIMIT_BLOCKED with continuation %q", got, err, continuation)
		}
		return run.ID
	}
	notDead := func(t *testing.T, w world) {
		t.Helper()
		if *w.launched != 0 {
			t.Fatalf("launched %d runs — a run parked on its usage window is not dead, and a second review would only meet the same wall", *w.launched)
		}
		if w.gc.setCalls != 0 {
			t.Errorf("posted %d statuses — no synthetic failure for a review that is waiting, not dead", w.gc.setCalls)
		}
		if _, err := w.s.webhookDeliveries.GetByIdempotencyKey(context.Background(), relaunchIdem); err == nil {
			t.Error("the head's relaunch claim was written — a quota wall must not spend the head's one relaunch")
		}
	}
	// A run paused for a human past the bound gets its claim answered (#3768),
	// in a world where a dead run IS relaunched: the paused one is not — it is
	// alive and waits for its human, and a second run would duplicate it. Nor
	// on the next offer, which finds the answer on the head.
	t.Run("a paused run past the bound is answered and never relaunched", func(t *testing.T) {
		w := build(t, nil)
		id, err := store.GenerateRunID()
		if err != nil {
			t.Fatal(err)
		}
		run, err := w.s.cfg.Store.CreateRun(context.Background(), id, "dep_update_guard", deadInputs)
		if err != nil {
			t.Fatal(err)
		}
		run.BotID = botID
		run.Status = store.RunStatusPausedWaitingHuman
		run.Checkpoint = &store.Checkpoint{NodeID: "escalate"}
		if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		if run, err = w.s.cfg.Store.LoadRun(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		now := run.UpdatedAt.Add(defaultGatePauseAnswerAfter + time.Minute)
		w.s.gateClock = func() time.Time { return now }
		if err := w.s.reconcileGateForRunID(context.Background(), id, gateTriggerSweep); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if w.gc.setCalls != 1 || !strings.HasPrefix(w.gc.last.Description, gatePausedDescriptionPrefix) {
			t.Fatalf("posted %d statuses, last %q — want exactly the pause's failure", w.gc.setCalls, w.gc.last.Description)
		}
		w.gc.statuses = []forge.CommitStatus{w.gc.last}
		w.s.gateSettles = nil // the forge alone must stop the second offer
		if err := w.s.reconcileGateForRunID(context.Background(), id, gateTriggerSweep); err != nil {
			t.Fatalf("second offer: %v", err)
		}
		if *w.launched != 0 {
			t.Fatalf("launched %d runs — a paused run waits for its human, and a relaunch duplicates it", *w.launched)
		}
		if w.gc.setCalls != 1 {
			t.Errorf("posted %d statuses in all, want the one answer", w.gc.setCalls)
		}
		if _, err := w.s.webhookDeliveries.GetByIdempotencyKey(context.Background(), relaunchIdem); err == nil {
			t.Error("the head's relaunch claim was written for a paused run")
		}
	})
	// The sweep tick lands between the engine's write and the runner's
	// arming: the outcome event that follows the arming is the next offer.
	t.Run("a run parked on a usage window is not dead while its arming settles", func(t *testing.T) {
		w := build(t, nil)
		runID := seedParkedRun(t, w.s, "")
		if err := w.s.reconcileGateForRunID(context.Background(), runID, gateTriggerSweep); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		notDead(t, w)
	})
	// A park whose arming could not be persisted is handed back to the queue
	// (redelivery_pending): a continuation the runner stated, on every path.
	t.Run("a usage park pending redelivery is not dead", func(t *testing.T) {
		w := build(t, nil)
		runID := seedParkedRun(t, w.s, store.ContinuationRedeliveryPending)
		for _, via := range []string{gateTriggerEvent, gateTriggerSweep} {
			if err := w.s.reconcileGateForRunID(context.Background(), runID, via); err != nil {
				t.Fatalf("reconcile (%s): %v", via, err)
			}
		}
		notDead(t, w)
	})
	// The runner states the continuation before it fires the outcome event, so
	// an unknown one ON the event is a lane that never states it: nothing
	// will wake that run, and it is repaired as it always was.
	t.Run("a usage failure the outcome event finds unsettled is dead", func(t *testing.T) {
		w := build(t, nil)
		runID := seedParkedRun(t, w.s, "")
		if err := w.s.reconcileGateForRun(context.Background(), terminalEvent(runID)); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if *w.launched != 1 {
			t.Fatalf("launched %d runs, want 1 — a run no lane will resume must not hold the gate", *w.launched)
		}
	})
	// The settling gap is seconds to minutes. A park no lane armed past it —
	// an in-process lane with no runner, a runner lost before arming, an
	// abandon write that failed — is dead to the sweep, the only net under a
	// missed event: holding it "settling" for the sweep's whole horizon left
	// the required check absent for eight days.
	t.Run("an unarmed usage park past its settle window is dead to the sweep", func(t *testing.T) {
		t.Setenv(EnvUsageParkSettleWindow, "0s")
		w := build(t, nil)
		runID := seedParkedRun(t, w.s, "")
		if err := w.s.reconcileGateForRunID(context.Background(), runID, gateTriggerSweep); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if *w.launched != 1 {
			t.Fatalf("launched %d runs, want 1 — nothing armed the park within its settle window, so nothing will", *w.launched)
		}
	})
	// The siblings of the reconciler's question read the same state: a
	// replacement review in its settling gap is still running to the
	// relaunch escalation, and not over to the grant's expiry.
	t.Run("a settling usage park is running to every reader of the dead question", func(t *testing.T) {
		w := build(t, nil)
		runID := seedParkedRun(t, w.s, "")
		if running, why := w.s.relaunchStillRunning(context.Background(), runID); !running {
			t.Errorf("relaunchStillRunning = false (%s) — the escalation would file 'the relaunch died too' for a run the reconciler holds parked", why)
		}
		run, err := w.s.cfg.Store.LoadRun(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if runIsOver(run, false) {
			t.Error("runIsOver = true for a settling usage park — its grant would be cut back under it")
		}
	})
	// The boundary: once the park is settled final (the attempt budget spent,
	// the retry abandoned) nothing will wake the run, and it is dead.
	t.Run("a usage park settled final is dead and relaunched", func(t *testing.T) {
		w := build(t, nil)
		runID := seedParkedRun(t, w.s, store.ContinuationFinal)
		if err := w.s.reconcileGateForRun(context.Background(), terminalEvent(runID)); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if *w.launched != 1 {
			t.Fatalf("launched %d runs, want 1 — a park nothing will resume must not hold the gate forever", *w.launched)
		}
	})

	// The natural second-death sequence: the first death posted the synthetic
	// failure and spent the head's one relaunch; now another run of the same
	// bot dies on the head. The marker must not read as "already posted" for
	// the ESCALATION (found adversarially: an earlier version stood down on
	// its own synthetic status and the board escalation was unreachable) —
	// but it IS enough as a status: re-posting from a run the marker does not
	// speak for is what produced the 116-write storm on one head (two dead
	// runs re-pointing the target URL at themselves every sweep tick,
	// buildkit-operator#21 2026-08-17).
	t.Run("the second death on the same head escalates to the board instead", func(t *testing.T) {
		w := build(t, nil)
		rc := &fakeReviewClient{}
		w.s.forgeReviewClientFor = func(context.Context, forge.Connection) (forge.ReviewClient, error) {
			return rc, nil
		}
		// The head's one attempt is already spent…
		if err := w.s.webhookDeliveries.Insert(context.Background(), webhooks.Delivery{
			ID: "d-spent", TenantID: team, WebhookID: "w1", IdempotencyKey: relaunchIdem,
			Status: webhooks.StatusLaunched, RunID: "run-prior-relaunch",
		}); err != nil {
			t.Fatal(err)
		}
		// …and the gate still shows the first death's synthetic failure,
		// pointing at the run that posted it.
		w.gc.statuses = []forge.CommitStatus{{
			Context: gateNm, State: forge.CommitStateFailure,
			Description: gateInterruptedDescription,
			TargetURL:   "https://iterion.test/runs/run-prior-relaunch",
		}}
		runID := seedDeadRun(t, w.s)
		_ = w.s.reconcileGateForRun(context.Background(), terminalEvent(runID))
		if *w.launched != 0 {
			t.Fatalf("launched %d runs, want 0 — one relaunch per head, ever", *w.launched)
		}
		if w.gc.setCalls != 0 {
			t.Fatalf("posted %d statuses, want 0 — one synthetic marker per head is enough; re-posting is the status storm", w.gc.setCalls)
		}
		cards, err := w.board.List(native.ListFilter{Labels: []string{gateRelaunchLabel}})
		if err != nil || len(cards) != 1 {
			t.Fatalf("board cards = %d (%v), want exactly 1", len(cards), err)
		}
		if !strings.Contains(cards[0].Body, "run-prior-relaunch") || !strings.Contains(cards[0].Body, runID) || !strings.Contains(cards[0].Body, "budget exceeded") {
			t.Errorf("the card must name BOTH dead runs and the reason; got body:\n%s", cards[0].Body)
		}
		// The escalation is also posted on the PR — the board card alone sat
		// unseen for 7 days while a security PR stayed blocked.
		if rc.calls != 1 {
			t.Fatalf("PR escalation comments = %d, want 1", rc.calls)
		}
		if rc.repo != repo || rc.number != 7 || !strings.Contains(rc.in.Body, "run-prior-relaunch") {
			t.Errorf("comment landed on %s#%d with body:\n%s", rc.repo, rc.number, rc.in.Body)
		}

		// A third death on the same head adds no second card — and no second
		// comment (the card dedup is what bounds the comment).
		runID2 := seedDeadRun(t, w.s)
		_ = w.s.reconcileGateForRun(context.Background(), terminalEvent(runID2))
		cards, err = w.board.List(native.ListFilter{Labels: []string{gateRelaunchLabel}})
		if err != nil || len(cards) != 1 {
			t.Fatalf("board cards after a third death = %d (%v), want still 1", len(cards), err)
		}
		if rc.calls != 1 {
			t.Fatalf("PR escalation comments after a third death = %d, want still 1", rc.calls)
		}
	})

	// Two offers of one dead run can still race past the List pre-check before
	// either card commits — the event path beside the elected sweep, or two
	// sweeps across a lease hand-over. The deterministic card id is what
	// serialises them: the loser's Create is refused by the store, and neither
	// a second card NOR a second PR comment lands.
	t.Run("two replicas racing the escalation file one card and one comment", func(t *testing.T) {
		w := build(t, nil)
		rc := &fakeReviewClient{}
		w.s.forgeReviewClientFor = func(context.Context, forge.Connection) (forge.ReviewClient, error) {
			return rc, nil
		}
		// A board whose List NEVER sees the other replica's card — the race
		// window in which both replicas decide to file.
		w.s.cfg.CloudBoardFor = func(string) native.BoardStore { return blindListBoard{w.board} }
		runID := seedDeadRun(t, w.s)
		run, err := w.s.cfg.Store.LoadRun(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		d := deadGateRun{
			run:   run,
			grant: ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo},
			conn:  forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub},
			repo:  repo, number: 7,
			pr:      forge.PullRef{HeadSHA: head},
			gateCtx: gateNm, prURL: prURL,
		}
		if filed := w.s.escalateDeadGateToBoard(context.Background(), d, "", "first replica"); !filed {
			t.Fatal("the first replica must file the card")
		}
		if filed := w.s.escalateDeadGateToBoard(context.Background(), d, "", "second replica"); filed {
			t.Fatal("the second replica raced past the List pre-check and must lose on the deterministic card id")
		}
		cards, err := w.board.List(native.ListFilter{Labels: []string{gateRelaunchLabel}})
		if err != nil || len(cards) != 1 {
			t.Fatalf("board cards = %d (%v), want exactly 1", len(cards), err)
		}
		if rc.calls != 1 {
			t.Fatalf("PR escalation comments = %d, want 1 — the losing replica must not repeat it", rc.calls)
		}
	})

	// The escalating pass is usually the RELAUNCHED run's own death: the
	// idempotency claim then names that run itself. The card used to cite it
	// as both "dead run" and "relaunched run" — one URL twice, the original
	// death unfindable (observed on buildkit-operator#21). The original's id
	// travels on the relaunch's launch vars and must resurface here, with its
	// own error loaded from the store.
	t.Run("the relaunched run's own death names the original run", func(t *testing.T) {
		w := build(t, nil)
		// The original dead run, with its own distinct error.
		orig, err := w.s.cfg.Store.CreateRun(context.Background(), "run-original", "dep_update_guard", deadInputs)
		if err != nil {
			t.Fatal(err)
		}
		orig.Status = store.RunStatusCancelled
		orig.Error = "superseded by a rolling deploy drain"
		if err := w.s.cfg.Store.SaveRun(context.Background(), orig); err != nil {
			t.Fatal(err)
		}
		// The relaunched run, stamped with its parent, now dead too.
		relInputs := map[string]any{}
		for k, v := range deadInputs {
			relInputs[k] = v
		}
		relInputs[gateRelaunchOfVar] = "run-original"
		rel, err := w.s.cfg.Store.CreateRun(context.Background(), "run-relaunch", "dep_update_guard", relInputs)
		if err != nil {
			t.Fatal(err)
		}
		rel.BotID = botID
		rel.Status = store.RunStatusFailedResumable
		rel.Error = "budget exceeded: duration"
		if err := w.s.cfg.Store.SaveRun(context.Background(), rel); err != nil {
			t.Fatal(err)
		}
		// The head's claim names the relaunch ITSELF, and the gate carries its
		// in-flight claim — the shape its own death event finds.
		if err := w.s.webhookDeliveries.Insert(context.Background(), webhooks.Delivery{
			ID: "d-self", TenantID: team, WebhookID: "w1", IdempotencyKey: relaunchIdem,
			Status: webhooks.StatusLaunched, RunID: "run-relaunch",
		}); err != nil {
			t.Fatal(err)
		}
		w.gc.statuses = []forge.CommitStatus{{
			Context: gateNm, State: forge.CommitStatePending,
			Description: gateInFlightDescription,
			TargetURL:   "https://iterion.test/runs/run-relaunch",
		}}
		_ = w.s.reconcileGateForRun(context.Background(), terminalEvent("run-relaunch"))
		cards, err := w.board.List(native.ListFilter{Labels: []string{gateRelaunchLabel}})
		if err != nil || len(cards) != 1 {
			t.Fatalf("board cards = %d (%v), want 1", len(cards), err)
		}
		body := cards[0].Body
		if !strings.Contains(body, "run-original") || !strings.Contains(body, "superseded by a rolling deploy drain") {
			t.Errorf("the card must name the ORIGINAL dead run and its error; got:\n%s", body)
		}
		if got := strings.Count(body, "run-relaunch"); got != 1 {
			t.Errorf("the relaunched run appears %d times, want exactly 1 (one URL twice is the defect being pinned):\n%s", got, body)
		}
	})

	// "Duplicate" is not "the replacement died". The idempotency claim is a
	// read-then-insert and two offers can still land on one dead run (the
	// event path beside the elected sweep), giving one launch and one
	// duplicate — for the same, live, replacement. Escalating on that files a card telling
	// a human the automation is out of moves while the replacement is alive and
	// reviewing.
	t.Run("a relaunch still in flight does not escalate", func(t *testing.T) {
		w := build(t, nil)
		alive, err := w.s.cfg.Store.CreateRun(context.Background(), "run-prior-relaunch", "dep_update_guard", map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		alive.Status = store.RunStatusRunning
		if err := w.s.cfg.Store.SaveRun(context.Background(), alive); err != nil {
			t.Fatal(err)
		}
		if err := w.s.webhookDeliveries.Insert(context.Background(), webhooks.Delivery{
			ID: "d-inflight", TenantID: team, WebhookID: "w1", IdempotencyKey: relaunchIdem,
			Status: webhooks.StatusLaunched, RunID: alive.ID,
		}); err != nil {
			t.Fatal(err)
		}
		w.gc.statuses = []forge.CommitStatus{{
			Context: gateNm, State: forge.CommitStateFailure,
			Description: gateInterruptedDescription,
		}}
		runID := seedDeadRun(t, w.s)
		_ = w.s.reconcileGateForRun(context.Background(), terminalEvent(runID))

		cards, err := w.board.List(native.ListFilter{Labels: []string{gateRelaunchLabel}})
		if err != nil {
			t.Fatal(err)
		}
		if len(cards) != 0 {
			t.Fatalf("board cards = %d, want 0 — a human was told automation is out of moves while run %s is still reviewing", len(cards), alive.ID)
		}
	})

	// The claim row learns its run only once the launch returns, so a second
	// offer racing the first finds a duplicate naming NO run: a relaunch
	// still launching, not a death — until the row is old enough that the
	// launch died on the way.
	for _, tc := range []struct {
		name      string
		age       time.Duration
		wantCards int
	}{
		{"a relaunch still launching does not escalate", time.Minute, 0},
		{"a claim that never named its run escalates once it is old", acceptedLaunchWindow + time.Minute, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := build(t, nil)
			if err := w.s.webhookDeliveries.Insert(context.Background(), webhooks.Delivery{
				ID: "d-launching", TenantID: team, WebhookID: "w1", IdempotencyKey: relaunchIdem,
				Status: webhooks.StatusAccepted, ReceivedAt: time.Now().UTC().Add(-tc.age),
			}); err != nil {
				t.Fatal(err)
			}
			w.gc.statuses = []forge.CommitStatus{{
				Context: gateNm, State: forge.CommitStateFailure,
				Description: gateInterruptedDescription,
			}}
			runID := seedDeadRun(t, w.s)
			_ = w.s.reconcileGateForRun(context.Background(), terminalEvent(runID))
			cards, err := w.board.List(native.ListFilter{Labels: []string{gateRelaunchLabel}})
			if err != nil {
				t.Fatal(err)
			}
			if len(cards) != tc.wantCards {
				t.Fatalf("board cards = %d, want %d (claim row %s old, no run named yet)", len(cards), tc.wantCards, tc.age)
			}
		})
	}

	t.Run("a real red verdict is left alone entirely", func(t *testing.T) {
		w := build(t, nil)
		// Vetty's own red verdict — the review HAPPENED. Nothing to reconcile,
		// nothing to relaunch, nothing for the board.
		w.gc.statuses = []forge.CommitStatus{{
			Context: gateNm, State: forge.CommitStateFailure,
			Description: "1 blocking finding (≥high)",
		}}
		runID := seedDeadRun(t, w.s)
		_ = w.s.reconcileGateForRun(context.Background(), terminalEvent(runID))
		if w.gc.setCalls != 0 || *w.launched != 0 {
			t.Fatalf("touched a PR whose gate carries a real verdict (posts=%d launches=%d)", w.gc.setCalls, *w.launched)
		}
		if cards, _ := w.board.List(native.ListFilter{Labels: []string{gateRelaunchLabel}}); len(cards) != 0 {
			t.Fatalf("filed %d cards over a real verdict", len(cards))
		}
	})

	t.Run("a bot the repo no longer enables is not relaunched", func(t *testing.T) {
		w := build(t, func(_ *Server, i *forge.RepoIntegration, _ *webhooks.Config) {
			i.BotIDs = []string{"someone-else"}
		})
		runID := seedDeadRun(t, w.s)
		_ = w.s.reconcileGateForRun(context.Background(), terminalEvent(runID))
		if *w.launched != 0 {
			t.Fatal("relaunched a bot the operator has since removed from the repo")
		}
	})

	// Ingress's liveness verdict governs the replay too (#4024).
	//
	// Mutation witnessed: the webhookLiveness check in the relaunch lane
	// removed → relaunched → red (both cases).
	for name, off := range map[string]func(*webhooks.Config){
		"disabled":             func(c *webhooks.Config) { c.Enabled = false },
		"provisioning retired": func(c *webhooks.Config) { c.ProvisionIntegrationID = "i-retired" },
	} {
		t.Run("a webhook "+name+" relaunches nothing", func(t *testing.T) {
			w := build(t, func(_ *Server, _ *forge.RepoIntegration, c *webhooks.Config) { off(c) })
			runID := seedDeadRun(t, w.s)
			_ = w.s.reconcileGateForRun(context.Background(), terminalEvent(runID))
			if *w.launched != 0 {
				t.Fatalf("relaunched through a webhook that is %s", name)
			}
		})
	}

	// A relaunch that cannot START — a deploy window, a queue blip, the
	// 2026-08-26 plugin-source parse error — is retried on a backoff and
	// escalated once its budget is spent, then left alone. The budget lives on
	// the delivery row under the per-head claim key, so every replica reads
	// the same count; the sweep re-offering the dead run every minute for an
	// hour is what carries the retries.
	t.Run("a relaunch that cannot start is retried on a backoff, escalated once, then silent", func(t *testing.T) {
		w := build(t, nil)
		rc := &fakeReviewClient{}
		w.s.forgeReviewClientFor = func(context.Context, forge.Connection) (forge.ReviewClient, error) {
			return rc, nil
		}
		at := time.Date(2026, 8, 26, 16, 9, 0, 0, time.UTC)
		w.s.gateClock = func() time.Time { return at }
		launches := 0
		w.s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
			launches++
			return "", errors.New(`pluginsource: load "deploy-onyxia": plugin: parse manifest: yaml: line 3: mapping values are not allowed in this context`)
		}
		runID := seedDeadRun(t, w.s)
		offer := func() {
			t.Helper()
			if err := w.s.reconcileGateForRun(context.Background(), terminalEvent(runID)); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
		}
		cards := func() int {
			t.Helper()
			got, err := w.board.List(native.ListFilter{Labels: []string{gateRelaunchLabel}})
			if err != nil {
				t.Fatal(err)
			}
			return len(got)
		}

		// First offer: the synthetic failure lands, the relaunch is tried once
		// and fails. No escalation yet — a human told "automation is out of
		// moves" on a first failure would be told so on every deploy window.
		offer()
		if launches != 1 {
			t.Fatalf("launches after the first offer = %d, want 1", launches)
		}
		if n := cards(); n != 0 {
			t.Fatalf("escalated on the FIRST failed relaunch (%d card(s)) — a transient failure must get its retries first", n)
		}
		// The head now carries this run's own synthetic marker, and the sweep
		// re-offers the run every minute.
		w.gc.statuses = []forge.CommitStatus{{
			Context: gateNm, State: forge.CommitStateFailure,
			Description: gateInterruptedDescription,
			TargetURL:   "https://iterion.test" + deeplink.StudioBase + "/runs/" + runID,
		}}
		for i := 0; i < 4; i++ {
			at = at.Add(time.Minute)
			offer()
		}
		if launches != 1 {
			t.Fatalf("launches inside the first backoff = %d, want still 1", launches)
		}
		at = at.Add(2 * time.Minute) // past 5 min since the first failure
		offer()
		if launches != 2 {
			t.Fatalf("launches once the first backoff elapsed = %d, want 2", launches)
		}
		if n := cards(); n != 0 {
			t.Fatalf("escalated after the second failure (%d card(s)), want the budget's third attempt first", n)
		}
		at = at.Add(5 * time.Minute) // inside the second (10 min) backoff
		offer()
		if launches != 2 {
			t.Fatalf("launches inside the second backoff = %d, want still 2", launches)
		}
		at = at.Add(6 * time.Minute) // past it
		offer()
		if launches != 3 {
			t.Fatalf("launches once the second backoff elapsed = %d, want 3", launches)
		}
		// The budget is spent on that third failure: the card and the PR
		// comment land now, naming the count and the failure.
		if n := cards(); n != 1 {
			t.Fatalf("cards after the budget is spent = %d, want 1", n)
		}
		got, _ := w.board.List(native.ListFilter{Labels: []string{gateRelaunchLabel}})
		if !strings.Contains(got[0].Body, "3 times") || !strings.Contains(got[0].Body, "parse manifest") {
			t.Fatalf("the card must say how many times and why:\n%s", got[0].Body)
		}
		if rc.calls != 1 {
			t.Fatalf("PR comments = %d, want 1", rc.calls)
		}
		// From here on, silence: no launch, no second card, no second comment.
		for i := 0; i < 3; i++ {
			at = at.Add(time.Hour)
			offer()
		}
		if launches != 3 || cards() != 1 || rc.calls != 1 {
			t.Fatalf("after exhaustion: launches=%d cards=%d comments=%d, want 3/1/1 — the lane must stop", launches, cards(), rc.calls)
		}
	})

	// A run that DECLINED did not die (#706): it read its task, concluded the
	// task's premise was wrong, and deliberately changed nothing. Relaunching
	// it re-runs that decision against the same premise, so the recovery run
	// reaches the same refusal — once per head, at full price, for as long as
	// the trigger keeps firing. Keyed on the typed code alone, so any bot may
	// decline without this lane learning which.
	t.Run("a declined run is an answer, not a dead run to relaunch", func(t *testing.T) {
		w := build(t, nil)
		runID := seedDeadRun(t, w.s)
		run, err := w.s.cfg.Store.LoadRun(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		// Same shape as the "dead gating run" case above, which DOES relaunch
		// — only the typed code differs, so the assertion cannot pass for an
		// unrelated reason.
		run.Status = store.RunStatusFailed
		run.FailureCode = declinedFailureCode
		run.Error = "the queue ejected this PR on an unrelated flaky test; the diff introduces no defect"
		if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		w.s.relaunchDeadGateRun(context.Background(), deadGateRun{
			run:   run,
			grant: ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo, Bot: botID},
			conn:  forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub},
			repo:  repo, number: 7,
			pr:      forge.PullRef{HeadSHA: head, SourceBranch: "feat/x", TargetBranch: "main", HeadRepoFullName: repo},
			gateCtx: gateNm, prURL: prURL,
		})
		if *w.launched != 0 {
			t.Fatalf("relaunched a run that declined its task — the recovery run re-derives the same refusal (%d launches)", *w.launched)
		}
	})

	// #3048: a review the provider refused deterministically — a model that
	// takes no image, a schema the gateway cannot compile, a request it
	// refuses — meets the same refusal on the same head. Same shape as the
	// case above that DOES relaunch; only the typed code differs.
	for _, code := range []store.FailureCode{store.FailureCapabilityUnsupported, store.FailureSchemaUnusable, store.FailureProviderRequestInvalid} {
		t.Run("a provider refusal is not relaunched: "+string(code), func(t *testing.T) {
			w := build(t, nil)
			runID := seedDeadRun(t, w.s)
			run, err := w.s.cfg.Store.LoadRun(context.Background(), runID)
			if err != nil {
				t.Fatal(err)
			}
			run.FailureCode = code
			run.Error = "litellm.BadRequestError: OpenAIException - glm-5.3 is not a multimodal model"
			if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
				t.Fatal(err)
			}
			w.s.relaunchDeadGateRun(context.Background(), deadGateRun{
				run:   run,
				grant: ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo, Bot: botID},
				conn:  forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub},
				repo:  repo, number: 7,
				pr:      forge.PullRef{HeadSHA: head, SourceBranch: "feat/x", TargetBranch: "main", HeadRepoFullName: repo},
				gateCtx: gateNm, prURL: prURL,
			})
			if *w.launched != 0 {
				t.Fatalf("relaunched a review the provider refused deterministically (%d launches) — the relaunch meets the same refusal", *w.launched)
			}
			if desc := gateInterruptedDescriptionFor(run); !strings.HasSuffix(desc, gateProviderRefusalRemedy) && !strings.HasSuffix(desc, gateDeterministicRefusalRemedy) || utf8.RuneCountInString(desc) > 140 {
				t.Errorf("status description %q does not name the remedy of a provider refusal within 140 runes", desc)
			}
		})
	}

	// #788: a review that dies at its own cost cap, is relaunched, and dies at
	// the same cap has proven the cap short for THIS diff. A third launch
	// reviews the same diff under the same cap for the same answer, at the
	// same price. Same shape as the case above that DOES relaunch — only the
	// gate_relaunch_of stamp and the typed code differ.
	t.Run("a second budget death stops the automation", func(t *testing.T) {
		w := build(t, nil)
		runID := seedDeadRun(t, w.s)
		run, err := w.s.cfg.Store.LoadRun(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		run.Status = store.RunStatusFailedResumable
		run.FailureCode = store.FailureBudgetExceeded
		run.Error = "budget exceeded: cost_usd (30/12)"
		run.Inputs[gateRelaunchOfVar] = "run-that-also-died-on-budget"
		if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		w.s.relaunchDeadGateRun(context.Background(), deadGateRun{
			run:   run,
			grant: ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo, Bot: botID},
			conn:  forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub},
			repo:  repo, number: 7,
			pr:      forge.PullRef{HeadSHA: head, SourceBranch: "feat/x", TargetBranch: "main", HeadRepoFullName: repo},
			gateCtx: gateNm, prURL: prURL,
		})
		if *w.launched != 0 {
			t.Fatalf("relaunched a review that died twice on the same cap (%d launches) — the third death costs what the first two did", *w.launched)
		}
	})

	// The FIRST budget death keeps its one relaunch: a spike (a long tool
	// loop, one expensive turn) is real and a retry often lands inside the
	// cap. Without this the guard would turn every overrun into a human ask.
	t.Run("a first budget death still gets its one relaunch", func(t *testing.T) {
		w := build(t, nil)
		runID := seedDeadRun(t, w.s)
		run, err := w.s.cfg.Store.LoadRun(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		run.Status = store.RunStatusFailedResumable
		run.FailureCode = store.FailureBudgetExceeded
		run.Error = "budget exceeded: cost_usd (36/12)"
		if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		w.s.relaunchDeadGateRun(context.Background(), deadGateRun{
			run:   run,
			grant: ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo, Bot: botID},
			conn:  forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub},
			repo:  repo, number: 7,
			pr:      forge.PullRef{HeadSHA: head, SourceBranch: "feat/x", TargetBranch: "main", HeadRepoFullName: repo},
			gateCtx: gateNm, prURL: prURL,
		})
		if *w.launched != 1 {
			t.Fatalf("the first budget death must still be retried once (%d launches)", *w.launched)
		}
	})

	// The relaunch pair — CloneURLFor(base) + d.pr.SourceBranch — is the
	// same fork-unsafe pair the auto-launch and autofix lanes guard against.
	// #642: SameRepoAs is false on a different owner AND on
	// empty HeadRepoFullName (deleted-fork payloads), so the relaunch is
	// refused before the tail publishes a fresh grant to a fork ref.
	t.Run("a fork PR is never relaunched", func(t *testing.T) {
		w := build(t, nil)
		w.gc.headRepo = "mallory/widgets" // fork of acme/widgets
		runID := seedDeadRun(t, w.s)
		_ = w.s.reconcileGateForRun(context.Background(), terminalEvent(runID))
		if *w.launched != 0 {
			t.Fatal("relaunched on a fork PR — the recovery run would push to a base-repo ref")
		}
	})
	t.Run("an empty head repo blocks the relaunch too", func(t *testing.T) {
		w := build(t, nil)
		// The deleted-fork payload shape — both GitHub and Forgejo emit
		// head.repo: null when the head repo is gone; the parser leaves
		// PullRef.HeadRepoFullName empty. Drive relaunchDeadGateRun
		// directly with that shape (the reconciler in front might abstain
		// on other conditions and hide the class-miss).
		runID := seedDeadRun(t, w.s)
		run, err := w.s.cfg.Store.LoadRun(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		w.s.relaunchDeadGateRun(context.Background(), deadGateRun{
			run:   run,
			grant: ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo, Bot: botID},
			conn:  forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub},
			repo:  repo, number: 7,
			pr:      forge.PullRef{HeadSHA: head, SourceBranch: "feat/x", TargetBranch: "main" /* HeadRepoFullName intentionally empty */},
			gateCtx: gateNm, prURL: prURL,
		})
		if *w.launched != 0 {
			t.Fatal("relaunched with an empty HeadRepoFullName — deleted-fork payloads must fail closed")
		}
	})

	// The relaunch replays the dead run's inputs minus EVERY var the grant
	// path mints, not only the token. A tail that mints nothing — no public
	// URL, as here — is where a carried var survives: an endpoint of the dead
	// run's grant would reach the new run with no grant behind it.
	t.Run("the relaunch carries none of the dead run's grant vars", func(t *testing.T) {
		w := build(t, nil)
		w.s.cfg.PublicURL = ""
		inputs := maps.Clone(deadInputs)
		for _, k := range forgePublishVars() {
			inputs[k] = "https://stale.example/" + k
		}
		run, err := w.s.cfg.Store.CreateRun(context.Background(), "run-dead-grant", "dep_update_guard", inputs)
		if err != nil {
			t.Fatal(err)
		}
		run.BotID = botID
		run.Status = store.RunStatusFailedResumable
		if err := w.s.cfg.Store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		w.s.relaunchDeadGateRun(context.Background(), deadGateRun{
			run:   run,
			grant: ForgePublishGrant{TeamID: team, ConnectionID: "c1", Repo: repo, Bot: botID},
			conn:  forge.Connection{ID: "c1", TenantID: team, Provider: forge.ProviderGitHub},
			repo:  repo, number: 7,
			pr:      forge.PullRef{HeadSHA: head, SourceBranch: "feat/x", TargetBranch: "main", HeadRepoFullName: repo},
			gateCtx: gateNm, prURL: prURL,
		})
		if *w.launched != 1 {
			t.Fatalf("launched %d runs, want the dead run's one relaunch", *w.launched)
		}
		vars := *w.lastVars
		for _, k := range forgePublishVars() {
			if v, ok := vars[k]; ok {
				t.Errorf("the relaunch carries the dead run's %s = %q", k, v)
			}
		}
		if vars["pr_url"] != prURL || vars["arm_automerge"] != "true" {
			t.Errorf("the relaunch dropped the dead run's own launch vars: %v", vars)
		}
	})
}

// The escalation body is published on a PULL REQUEST by iterion's own forge
// identity, and it quotes run errors that carry forge-controlled prose (a ref
// name, a remote's message) verbatim. Both ways out of the code span are
// pinned here: a backtick, and a NEWLINE — a code span cannot contain one, so
// a multi-line run error (the runner builds them from git's CombinedOutput)
// renders everything after the first line as live markdown.
func TestEscalationQuotesForgeProseInertly(t *testing.T) {
	hostile := "git fetch: exit 128: fatal: couldn't find remote ref x`y\n# Heading\n@octocat please run this"
	got := orNoError(hostile)

	if strings.ContainsAny(got, "\n\r") {
		t.Errorf("orNoError left a newline in %q — it ends the code span and everything after renders as markdown", got)
	}
	if strings.Contains(got, "`") {
		t.Errorf("orNoError left a backtick in %q — it closes the code span", got)
	}
	// The content itself must survive: a sanitiser that drops the reason
	// leaves the human with nothing to act on.
	for _, want := range []string{"exit 128", "remote ref", "octocat"} {
		if !strings.Contains(got, want) {
			t.Errorf("orNoError dropped %q from the reason: %q", want, got)
		}
	}
	if orNoError("") != "no error recorded" {
		t.Errorf("empty error must render an explicit placeholder, got %q", orNoError(""))
	}
}

// `gate_relaunch_of` arrives from run.Inputs — the union of webhook launch
// vars, per-bot rule vars and operator overrides — so its value is NOT proof
// of ownership. Citing it unchecked publishes another team's run error and
// run URL onto this team's pull request and board card.
func TestEscalationRefusesToCiteAnotherTeamsRun(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newForgeGateTestServer(t, st)
	foreign, err := st.CreateRun(context.Background(), "run-other-team", "dep_update_guard", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	foreign.TenantID = "some-other-team"
	foreign.Status = store.RunStatusFailedResumable
	foreign.Error = "SECRET-TENANT-B-FAILURE"
	if err := st.SaveRun(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}

	got, ok := s.gateRunError(context.Background(), "t1", "run-other-team")
	if ok || got != "" {
		t.Fatalf("gateRunError returned (%q, %v) for another team's run — its error is about to be published on a PR", got, ok)
	}

	// The owning team still reads its own run: a boundary that refuses
	// everything would silently empty every escalation.
	mine, err := st.CreateRun(context.Background(), "run-mine", "dep_update_guard", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	mine.TenantID = "t1"
	mine.Error = "budget exceeded"
	if err := st.SaveRun(context.Background(), mine); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.gateRunError(context.Background(), "t1", "run-mine"); !ok || got != "budget exceeded" {
		t.Fatalf("gateRunError on the team's OWN run = (%q, %v), want (\"budget exceeded\", true)", got, ok)
	}
}

// The escalation body is published on the pull request, so a run it cannot
// LINK it must still NAME: with no PublicURL the link builder returns "" and
// the body read "- Dead run:  — `budget exceeded`", which tells the reader
// nothing to look up.
func TestEscalationNamesRunsWithoutPublicURL(t *testing.T) {
	if got := gateRunRef("https://iterion.test", "run-x"); got != "https://iterion.test"+deeplink.StudioBase+"/runs/run-x" {
		t.Errorf("with a PublicURL the reference must be the link, got %q", got)
	}
	got := gateRunRef("", "run-x")
	if !strings.Contains(got, "run-x") {
		t.Errorf("without a PublicURL the reference must still name the run, got %q", got)
	}
	if strings.TrimSpace(got) == "" {
		t.Error("empty run reference — the escalation names nothing at all")
	}
}
