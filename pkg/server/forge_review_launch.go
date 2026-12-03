package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// ---------------------------------------------------------------------------
// Review launch through the publish surface (ADR-177, the operator's
// decision of 2026-12-01 on F8).
//
// A posture bot opens remediation pull requests with the iterion App's own
// identity, and the bot that judges dependency PRs (Vetty) is wired to
// Renovate and Dependabot authors only, behind the guard that ignores the
// App's own events. Neither filter is widened. Instead the run that opened
// the PR asks the server, explicitly, to launch the review:
// POST /api/v1/forge/launch-review, bearer = its grant token (X-Iterion-Run).
//
// The grant carries publishCapReviewLaunch only when the run's manifest
// declares forge.review_bots, on a repo-bound schedule's tick. The server
// launches the named bot only if:
//   - the bot is listed in the manifest and enabled on the repository's
//     integration, with a rule that claims pull-request events;
//   - the run's schedule row still binds the grant (scheduleRowOf);
//   - the PR is open, on the grant's repository (not a fork), authored by
//     the connection's own App identity, on a branch under
//     iterion/<the run's bot>/, created after the run started, and at the
//     head the request names;
//   - the run was not itself launched by a review launch.
//
// The launch goes through the same tail a pull-request webhook takes
// (forgePREventTargets + launchWebhookTarget), so the launched run gets the
// same vars, gate context and publish grant. Its idempotency key is the
// pull-request webhook lane's own: one run of the bot per head, whichever
// automatic door fired it. A human command keys on its comment and is a
// deliberate re-review.
// ---------------------------------------------------------------------------

const forgeLaunchReviewPath = "/api/v1/forge/launch-review"

// reviewLaunchEventKind names the review launch on its delivery row.
const reviewLaunchEventKind = "review_launch"

// reviewLaunchedByVar rides the launched run's vars and names the run that
// asked for it. The launched workflow drops it as undeclared, but run.Inputs
// keeps it: it is the provenance, and the chain guard reads it.
const reviewLaunchedByVar = "review_launched_by"

// reviewLaunchMaxVar is the schedule-row var capping the launches one run's
// grant may make. Each launch is a full review run (hours and several USD on
// a large repository), so one run cannot fan out more than this many.
const (
	reviewLaunchMaxVar     = bundle.ReviewLaunchMaxVar
	defaultMaxReviewLaunch = 5
)

const (
	reviewRefusedNoToken      = "review_launch_no_grant_token"
	reviewRefusedUnknownGrant = "review_launch_grant_unknown"
	reviewRefusedNotEnabled   = "review_launch_not_enabled_on_server"
	reviewRefusedBadRequest   = "review_launch_bad_request"
	reviewRefusedNoCapability = "review_launch_no_capability"
	reviewRefusedRepo         = "review_launch_repo_outside_grant"
	reviewRefusedRun          = "review_launch_run_not_grant_holder"
	reviewRefusedRunOver      = "review_launch_run_over"
	reviewRefusedNoConnection = "review_launch_connection_missing"
	reviewRefusedUnsupported  = "review_launch_unsupported"
	reviewUnavailable         = "review_launch_unavailable"
	reviewRefusedBot          = "review_launch_bot_outside_grant"
	reviewRefusedNotBound     = "review_launch_schedule_row"
	reviewRefusedCapInvalid   = "review_launch_cap_invalid"
	reviewRefusedBotDisabled  = "review_launch_bot_not_enabled"
	reviewRefusedChain        = "review_launch_chain"
	reviewRefusedPRUnreadable = "review_launch_pr_unreadable"
	reviewRefusedPR           = "review_launch_pr_not_eligible"
	reviewRefusedHeadMoved    = "review_launch_head_moved"
	reviewRefusedRepeat       = "review_launch_repeat"
	reviewRefusedCapReached   = "review_launch_cap_reached"
	reviewLaunchNotStarted    = "review_launch_not_started"
	reviewLaunchUncertain     = "review_launch_uncertain"
	reviewLaunchUnreleased    = "review_launch_claim_unreleased"
	reviewLaunchDuplicate     = "review_launch_duplicate"
	reviewLaunchInFlight      = "review_launch_in_flight"
	reviewLaunchStranded      = "review_launch_stranded"
	auditActionReviewLaunch   = "forge.review.launch"
)

var reviewLaunchCodes = grantCallCodes{
	what: "review launch", noToken: reviewRefusedNoToken, unknownGrant: reviewRefusedUnknownGrant,
	notEnabled: reviewRefusedNotEnabled, badRequest: reviewRefusedBadRequest, noCapability: reviewRefusedNoCapability,
	repo: reviewRefusedRepo, run: reviewRefusedRun, runOver: reviewRefusedRunOver, noConnection: reviewRefusedNoConnection,
	unsupported: reviewRefusedUnsupported, unavailable: reviewUnavailable, supported: reviewLaunchSupported,
}

// reviewLaunchSupported is the predicate for the review launch: a GitHub App
// connection, the only kind whose own identity (<slug>[bot]) proves who
// opened the pull request.
func reviewLaunchSupported(conn forge.Connection) error {
	if conn.Provider != forge.ProviderGitHub || conn.Kind != forge.KindGitHubApp || strings.TrimSpace(conn.AppSlug) == "" {
		return fmt.Errorf("the review launch serves GitHub App connections only, whose App identity proves who opened the pull request (connection %s is %s/%s)", conn.ID, conn.Provider, conn.Kind)
	}
	return nil
}

// grantReviewLaunch is one review launch claimed on a grant.
type grantReviewLaunch struct {
	PR      int       `json:"pr"`
	HeadSHA string    `json:"head_sha"`
	Bot     string    `json:"bot"`
	RunID   string    `json:"run_id"`
	At      time.Time `json:"at"`
}

type launchReviewRequest struct {
	RunID    string `json:"run_id"`
	Repo     string `json:"repo"`
	PRNumber int    `json:"pr_number"`
	HeadSHA  string `json:"head_sha"`
	Bot      string `json:"bot"`
}

type launchReviewResponse struct {
	Launched bool   `json:"launched"`
	Code     string `json:"code,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Repo     string `json:"repo,omitempty"`
	PRNumber int    `json:"pr_number,omitempty"`
	HeadSHA  string `json:"head_sha,omitempty"`
	Bot      string `json:"bot,omitempty"`
	// RunID is the launched run, or the run already reviewing that head.
	RunID string `json:"run_id,omitempty"`
}

// handleForgeLaunchReview is POST /api/v1/forge/launch-review.
func (s *Server) handleForgeLaunchReview(w http.ResponseWriter, r *http.Request) {
	var req launchReviewRequest
	token := strings.TrimSpace(r.Header.Get("X-Iterion-Run"))
	answer := func(status int, out launchReviewResponse) {
		if status >= 500 {
			writeJSONStatus(w, status, map[string]any{"error_code": out.Code, "error": out.Reason, "retryable": false})
			return
		}
		writeJSONStatus(w, status, out)
	}
	refuse := func(status int, code, reason string) {
		s.logWarn("forge review launch: %s on %s#%d by run %q refused (%s): %s", req.Bot, req.Repo, req.PRNumber, req.RunID, code, reason)
		answer(status, launchReviewResponse{Code: code, Reason: reason, Repo: req.Repo, PRNumber: req.PRNumber, HeadSHA: req.HeadSHA, Bot: req.Bot})
	}
	if token == "" || s.forgePublishTokens == nil {
		_, ref := s.authorizeScheduleGrantCall(r, token, "", "", publishCapReviewLaunch, reviewLaunchCodes)
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		refuse(http.StatusBadRequest, reviewRefusedBadRequest, "invalid request body (want exactly {run_id, repo, pr_number, head_sha, bot}): "+err.Error())
		return
	}
	req.RunID, req.Repo, req.HeadSHA, req.Bot = strings.TrimSpace(req.RunID), strings.TrimSpace(req.Repo), strings.TrimSpace(req.HeadSHA), strings.TrimSpace(req.Bot)
	call, ref := s.authorizeScheduleGrantCall(r, token, req.RunID, req.Repo, publishCapReviewLaunch, reviewLaunchCodes)
	if ref != nil {
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	if req.PRNumber <= 0 || !validHeadSHA(req.HeadSHA) || req.Bot == "" {
		refuse(http.StatusBadRequest, reviewRefusedBadRequest, "pr_number (positive), head_sha (a commit id) and bot are required")
		return
	}
	g := call.grant
	if !slices.Contains(g.ReviewBots, req.Bot) {
		refuse(http.StatusForbidden, reviewRefusedBot, fmt.Sprintf("bot %q is not among the grant's review bots %v (the manifest's forge.review_bots)", req.Bot, g.ReviewBots))
		return
	}
	if by := runInputString(call.run, reviewLaunchedByVar); by != "" {
		refuse(http.StatusForbidden, reviewRefusedChain, "run "+call.run.ID+" was itself launched by a review launch (from run "+by+"): a review launch never chains")
		return
	}
	row, rref := s.scheduleRowOf(r.Context(), call, reviewRefusedNotBound, reviewUnavailable)
	if rref != nil {
		refuse(rref.status, rref.code, rref.reason)
		return
	}
	limit, cref := rowCap(row, reviewLaunchMaxVar, defaultMaxReviewLaunch, reviewRefusedCapInvalid)
	if cref != nil {
		refuse(cref.status, cref.code, cref.reason)
		return
	}
	cfg, rule, status, code, reason := s.reviewLaunchRule(r.Context(), g, req.Bot)
	if code != "" {
		refuse(status, code, reason)
		return
	}
	pr, status, code, reason := s.reviewLaunchPR(r.Context(), call, req)
	if code != "" {
		refuse(status, code, reason)
		return
	}
	if code, reason := s.claimReviewLaunch(call.token, call.run.ID, req, limit); code != "" {
		refuse(http.StatusConflict, code, reason)
		return
	}

	out := launchReviewResponse{Repo: g.Repo, PRNumber: pr.Number, HeadSHA: pr.HeadSHA, Bot: req.Bot}
	res := s.launchReviewTarget(r.Context(), call, cfg, rule, pr)
	status = http.StatusOK
	switch res.Status {
	case webhooks.StatusLaunched:
		out.Launched, out.RunID = true, res.RunID
	case webhooks.StatusDuplicate:
		// The head already has a claim row under this key (the pull-request
		// webhook or an earlier launch): one run per head. This call started
		// nothing, so its claim is given back: the run another door started
		// takes no slot of this grant's cap. A review is a run, though: a row
		// that names none is a launch still in flight (ask again later), or
		// past acceptedLaunchWindow a stranded one (it died on the way, or
		// its run is unknown), never a review.
		out.RunID = res.RunID
		switch {
		case res.RunID != "":
			out.Code = reviewLaunchDuplicate
			out.Reason = "this head is already being reviewed, or was, by " + req.Bot + " (run " + res.RunID + ")"
		case !res.claimedAt.IsZero() && s.gateNow().Sub(res.claimedAt) < acceptedLaunchWindow:
			status, out.Code = http.StatusConflict, reviewLaunchInFlight
			out.Reason = fmt.Sprintf("a launch of %s on this head is claimed since %s and names no run yet: ask again later", req.Bot, res.claimedAt.Format(time.RFC3339))
		default:
			status, out.Code = http.StatusConflict, reviewLaunchStranded
			out.Reason = fmt.Sprintf("an earlier launch of %s on this head names no run and is no longer in flight (it died on the way, or its run is unknown): no automatic door relaunches this head; a person can", req.Bot)
		}
		if err := s.releaseReviewLaunch(call.token, req); err != nil {
			out.Reason += fmt.Sprintf("; this call's claim could not be released (%v), so it keeps a slot of the cap and this head answers %s through this grant", err, reviewRefusedRepeat)
			if res.RunID == "" {
				// "Ask again later" would now answer repeat: say that instead.
				status, out.Code = http.StatusServiceUnavailable, reviewLaunchUnreleased
			}
		}
	default:
		if res.mayHaveStarted {
			// The launch failed after its run may have started (a persisted
			// document, a publish that may have landed): that run may review,
			// so the claim keeps its slot and this head is not relaunched
			// through this grant. The delivery row holds the same fact, so no
			// other door relaunches it either.
			status, out.Code = http.StatusBadGateway, reviewLaunchUncertain
			out.Reason = "the launch failed after its run may have started, so the claim keeps its slot: " + res.Error
			break
		}
		// Nothing was launched (an admission denial, a filtered target, a
		// launch error proven to start nothing): the claim is released, so
		// the next call may retry.
		status, out.Code = http.StatusUnprocessableEntity, reviewLaunchNotStarted
		out.Reason = fmt.Sprintf("the launch did not start a run (%s): %s", res.Status, res.Error)
		if res.httpStatus >= 500 || res.Status == webhooks.StatusLaunchError {
			status = http.StatusBadGateway
		}
		if err := s.releaseReviewLaunch(call.token, req); err != nil {
			// Nothing started, but this head now answers repeat through this
			// grant: the answer says so instead of a retriable code.
			status, out.Code = http.StatusServiceUnavailable, reviewLaunchUnreleased
			out.Reason += fmt.Sprintf("; the claim could not be released (%v), so this head answers %s through this grant", err, reviewRefusedRepeat)
		}
	}
	s.auditSystem(g.TeamID, "forge-review-launch", auditActionReviewLaunch, "run", call.run.ID, map[string]any{
		"repo": g.Repo, "pr": pr.Number, "head": pr.HeadSHA, "bot": req.Bot, "launched": out.Launched,
		"code": out.Code, "launched_run": out.RunID, "schedule": g.ScheduleID,
	})
	if out.Launched {
		s.infof("forge review launch: run %s launched %s on %s#%d@%s → run %s", call.run.ID, req.Bot, g.Repo, pr.Number, shortSHA(pr.HeadSHA), out.RunID)
	}
	answer(status, out)
}

// reviewLaunchRule resolves the bot's webhook config and its rule on the
// grant's integration: the bot must be enabled there, allowed by the
// webhook, and its rule must claim pull-request events. The rule's AUTHOR
// filters are not consulted: this lane is the explicit, authenticated
// exception to them.
func (s *Server) reviewLaunchRule(ctx context.Context, g ForgePublishGrant, bot string) (webhooks.Config, webhooks.BotRule, int, string, string) {
	fail := func(status int, code, reason string) (webhooks.Config, webhooks.BotRule, int, string, string) {
		return webhooks.Config{}, webhooks.BotRule{}, status, code, reason
	}
	if s.forgeIntegrations == nil || s.webhookConfigs == nil {
		return fail(http.StatusServiceUnavailable, reviewUnavailable, "the forge integration layer is not wired")
	}
	integ, err := s.forgeIntegrations.Get(store.WithoutTenantFilter(ctx), g.RepoIntegrationID)
	if err != nil {
		return fail(http.StatusServiceUnavailable, reviewUnavailable, "repo integration "+g.RepoIntegrationID+" could not be read: "+err.Error())
	}
	if integ.TenantID != g.TeamID || !strings.EqualFold(integ.RepoFullName, g.Repo) {
		return fail(http.StatusForbidden, reviewRefusedNotBound, "repo integration "+g.RepoIntegrationID+" is no longer the grant's repository")
	}
	enabled := false
	for _, id := range integ.BotIDs {
		if strings.EqualFold(id, bot) {
			enabled = true
		}
	}
	if !enabled {
		return fail(http.StatusForbidden, reviewRefusedBotDisabled, fmt.Sprintf("bot %q is not enabled on %s", bot, g.Repo))
	}
	cfg, err := s.webhookConfigs.Get(store.WithoutTenantFilter(ctx), integ.WebhookID)
	if err != nil {
		return fail(http.StatusServiceUnavailable, reviewUnavailable, "the integration's webhook "+integ.WebhookID+" could not be read: "+err.Error())
	}
	// The webhook's own liveness, as ingress reads it: a disabled or retired
	// webhook launches nothing through this door either.
	if status, why := s.webhookLiveness(ctx, cfg); status != 0 {
		code := reviewRefusedBotDisabled
		if status >= 500 {
			code = reviewUnavailable
		}
		return fail(status, code, "the integration's webhook does not launch: "+why)
	}
	if cfg.TenantID != g.TeamID || !cfg.AllowsBot(bot) {
		return fail(http.StatusForbidden, reviewRefusedBotDisabled, fmt.Sprintf("the integration's webhook does not launch %q", bot))
	}
	if !cfg.HasBotRules() {
		// A config with no bot_rules launches the ONE bot it elects for a
		// pull request, under a key without the bot (forgeIdemKey): any
		// other bot would take that bot's key on the head, and the elected
		// reviewer would read its own launch as a duplicate.
		if rules := s.resolveForgeEventBots(cfg, bundle.ForgeEventPullRequest, ""); len(rules) != 1 || rules[0].BotID != bot {
			return fail(http.StatusForbidden, reviewRefusedBotDisabled, fmt.Sprintf("bot %q is not the bot the integration's webhook launches on pull requests of %s (a config without bot_rules launches one)", bot, g.Repo))
		}
		return cfg, webhooks.BotRule{BotID: bot}, 0, "", ""
	}
	for _, rule := range cfg.BotRules {
		if rule.BotID == bot && rule.MatchesEvent(bundle.ForgeEventPullRequest) {
			return cfg, rule, 0, "", ""
		}
	}
	return fail(http.StatusForbidden, reviewRefusedBotDisabled, fmt.Sprintf("bot %q claims no pull-request event on %s", bot, g.Repo))
}

// reviewLaunchPR reads the pull request and checks it is one this run may
// hand to a review: open, on the grant's repository, opened by the
// connection's App identity, on a branch under iterion/<the run's bot>/,
// created after the run started, at the head the request names.
func (s *Server) reviewLaunchPR(ctx context.Context, call securityAlertsCall, req launchReviewRequest) (forge.PullRef, int, string, string) {
	fail := func(status int, code, reason string) (forge.PullRef, int, string, string) {
		return forge.PullRef{}, status, code, reason
	}
	gc, err := s.gateClientFor(ctx, call.conn, call.grant.Repo)
	if err != nil || gc == nil {
		return fail(http.StatusBadGateway, reviewRefusedPRUnreadable, fmt.Sprintf("no forge client for %s: %v", call.grant.Repo, err))
	}
	pr, err := gc.GetPullRequest(ctx, call.grant.Repo, req.PRNumber)
	if err != nil {
		return fail(http.StatusBadGateway, reviewRefusedPRUnreadable, fmt.Sprintf("pull request %s#%d could not be read: %v", call.grant.Repo, req.PRNumber, err))
	}
	appLogin := strings.TrimSpace(call.conn.AppSlug) + "[bot]"
	prefix := "iterion/" + call.grant.Bot + "/"
	switch {
	case pr.State != "open":
		return fail(http.StatusForbidden, reviewRefusedPR, fmt.Sprintf("pull request #%d is %s, not open", pr.Number, pr.State))
	case forkGuardRefusalFor(pr, call.grant.Repo) != "":
		return fail(http.StatusForbidden, reviewRefusedPR, "pull request #"+fmt.Sprint(pr.Number)+": "+forkGuardRefusalFor(pr, call.grant.Repo))
	case !strings.EqualFold(pr.Author, appLogin):
		return fail(http.StatusForbidden, reviewRefusedPR, fmt.Sprintf("pull request #%d was opened by %q, not by the App identity %q this run opens pull requests with", pr.Number, pr.Author, appLogin))
	case !strings.HasPrefix(pr.SourceBranch, prefix):
		return fail(http.StatusForbidden, reviewRefusedPR, fmt.Sprintf("pull request #%d's branch %q is not under %s", pr.Number, pr.SourceBranch, prefix))
	case pr.CreatedAt.IsZero() || pr.CreatedAt.Before(call.run.CreatedAt):
		return fail(http.StatusForbidden, reviewRefusedPR, fmt.Sprintf("pull request #%d was created at %s, before run %s started (%s): a run launches reviews of the pull requests it opened",
			pr.Number, pr.CreatedAt.Format(time.RFC3339), call.run.ID, call.run.CreatedAt.Format(time.RFC3339)))
	case !strings.EqualFold(pr.HeadSHA, req.HeadSHA):
		return fail(http.StatusConflict, reviewRefusedHeadMoved, fmt.Sprintf("pull request #%d is at %s, not %s: the head moved", pr.Number, shortSHA(pr.HeadSHA), shortSHA(req.HeadSHA)))
	}
	return pr, 0, "", ""
}

// launchReviewTarget launches rule's bot on pr through the pull-request
// webhook lane's own tail, with the webhook lane's idempotency key.
func (s *Server) launchReviewTarget(ctx context.Context, call securityAlertsCall, cfg webhooks.Config, rule webhooks.BotRule, pr forge.PullRef) webhookLaunchResult {
	g := call.grant
	idemBase := fmt.Sprintf("gh|%s|%s|%s|%d|%s", cfg.TenantID, cfg.ID, g.Repo, pr.Number, pr.HeadSHA)
	extra := map[string]string{
		"pr_author": pr.Author, "source_branch": pr.SourceBranch, "head_sha": pr.HeadSHA,
		reviewLaunchedByVar: call.run.ID,
	}
	targets := forgePREventTargets(cfg, []webhooks.BotRule{rule}, idemBase, pr.URL, pr.TargetBranch, strings.TrimSpace(pr.Title),
		forge.CloneURLFor(call.conn.BaseURL(), g.Repo), pr.SourceBranch, extra, launchProvenance{})
	actor := "reviewlaunch:" + call.run.ID
	launchCtx := auth.WithIdentity(ctx, auth.Identity{UserID: actor, TeamID: g.TeamID, Role: identity.RoleMember, Kind: auth.KindWebhook})
	launchCtx = store.WithIdentity(launchCtx, g.TeamID, actor)
	meta := webhookEventMeta{
		Kind: reviewLaunchEventKind, Action: "requested", ProjectPath: g.Repo,
		SubjectID: fmt.Sprintf("pr:%d", pr.Number), SubjectURL: pr.URL, SubjectSHA: pr.HeadSHA,
	}
	return s.launchWebhookTarget(launchCtx, nil, cfg, meta, targets[0], "", "")
}

// claimReviewLaunch records one launch on the grant, before the launch is
// attempted. A (pull request, head, bot) already claimed is a repeat, and a
// grant at its cap claims nothing more. A launch that starts no run releases
// it (releaseReviewLaunch).
func (s *Server) claimReviewLaunch(token, runID string, req launchReviewRequest, limit int) (code, reason string) {
	found, err := s.forgePublishTokens.update(token, func(g *ForgePublishGrant) {
		code, reason = "", ""
		for _, l := range g.ReviewLaunches {
			if l.PR == req.PRNumber && strings.EqualFold(l.HeadSHA, req.HeadSHA) && l.Bot == req.Bot {
				code, reason = reviewRefusedRepeat, fmt.Sprintf("%s was already launched on #%d@%s through this grant, by run %s", req.Bot, req.PRNumber, shortSHA(req.HeadSHA), l.RunID)
				return
			}
		}
		if len(g.ReviewLaunches) >= limit {
			code, reason = reviewRefusedCapReached, fmt.Sprintf("this grant reached its cap of %d review launches (the schedule row's %s)", limit, reviewLaunchMaxVar)
			return
		}
		g.ReviewLaunches = append(g.ReviewLaunches, grantReviewLaunch{PR: req.PRNumber, HeadSHA: req.HeadSHA, Bot: req.Bot, RunID: runID, At: time.Now().UTC()})
	})
	switch {
	case err != nil:
		return reviewUnavailable, "the launch claim could not be recorded on the grant: " + err.Error()
	case !found:
		return reviewRefusedUnknownGrant, "the grant expired or was revoked"
	}
	return code, reason
}

// releaseReviewLaunch drops the claim on (pull request, head, bot) for a
// launch that started no run. A release the store cannot record keeps the
// claim (a slot, and a repeat for the head): the error goes back to the
// caller, which says so.
func (s *Server) releaseReviewLaunch(token string, req launchReviewRequest) error {
	_, err := s.forgePublishTokens.update(token, func(g *ForgePublishGrant) {
		g.ReviewLaunches = slices.DeleteFunc(g.ReviewLaunches, func(l grantReviewLaunch) bool {
			return l.PR == req.PRNumber && strings.EqualFold(l.HeadSHA, req.HeadSHA) && l.Bot == req.Bot
		})
	})
	if err != nil {
		s.logWarn("forge review launch: the claim on #%d@%s could not be released, it keeps its cap slot: %v", req.PRNumber, shortSHA(req.HeadSHA), err)
	}
	return err
}

// validHeadSHA reports whether sha spells a full commit id (40 or 64 hex).
func validHeadSHA(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	for _, r := range sha {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}
