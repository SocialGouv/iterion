package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/knowledge"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/schedgate"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
	"github.com/SocialGouv/iterion/pkg/webhooks/prforge"
)

// maxWebhookBodyBytes caps the inbound payload every provider handler
// reads. The cap is generous (5 MiB) — forge events run smaller, but
// we'd rather a forge that mis-bundles fixtures see a 400 than have us
// OOM on a malformed gigabyte of JSON.
const maxWebhookBodyBytes = 5 << 20

// verifyWebhookHMACBody reads and size-limits the request body, then
// verifies its HMAC signature against cfg's sealed secret. providerLabel is
// used only in the bad-signature warn log ("webhooks: <label> bad HMAC …").
// Shared by every provider that authenticates deliveries with a body HMAC
// (GitHub, Forgejo/Gitea) — signature is the raw header value the caller
// extracted (providers vary in header name / fallback aliases).
//
// On failure it has already written the HTTP response (400 on a body read
// error, 401 on a bad signature); ok is false and the caller must return
// immediately without any further side effect (no delivery row, no launch).
func (s *Server) verifyWebhookHMACBody(w http.ResponseWriter, r *http.Request, cfg webhooks.Config, providerLabel, signature string) (body []byte, payloadHash, srcIP string, ok bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes))
	if err != nil {
		httpError(w, http.StatusBadRequest, "read body: %v", err)
		return nil, "", "", false
	}
	if !webhooks.VerifyHMACSignature(s.sealer, cfg.ID, cfg.HMACSecretSealed, body, signature) {
		if s.logger != nil {
			s.logger.Warn("webhooks: %s bad HMAC for %s from %s", providerLabel, cfg.ID, s.clientIP(r))
		}
		httpError(w, http.StatusUnauthorized, "invalid signature")
		return nil, "", "", false
	}
	return body, knowledge.ChecksumHex(body), s.clientIP(r), true
}

// forgeProjectionSemCap bounds concurrent best-effort forge→board projection
// goroutines. A burst of webhooks would otherwise spawn one 30 s goroutine
// each without limit. Acquisition is non-blocking (see
// scheduleForgeBoardProjection): when the cap is reached the fast-path
// refresh is skipped and the periodic forge→board sweep reconciles the
// board, so correctness is preserved and the request never blocks.
//
// Held on the Server (forgeProjSem, pre-allocated in New) rather than
// as a package var, so per-test state does not leak across independent
// Server instances — the pre-fix package-scoped semaphore made
// `-shuffle=on -count=3` observe slots that survived across tests
// (#1477's follow-up Q4).
const forgeProjectionSemCap = 16

// defaultWebhookBotReviewPR is the bot iterion auto-selects when a
// review-PR-shaped delivery (GitLab MR open/reopen, GitLab Note /revi,
// GitHub PR open, Forgejo PR open) lands on a wildcard webhook with no
// explicit DefaultBotID. Pinning it lets us ship those routes with
// zero-config webhooks. The generic webhook deliberately does NOT use
// this default — it's bot-agnostic by design.
const defaultWebhookBotReviewPR = "review-pr"

// defaultWebhookBotReviConverse is the conversational sibling iterion
// routes to when a `/revi <question>` note carries non-empty args (a
// follow-up question, not a re-review request). See
// docs/forge-conversations.md §A5. When this bot isn't permitted by
// the webhook scope OR isn't resolvable on disk (older deploy without
// the bundle), the handler gracefully falls back to the re-review
// path with the args ignored — matching today's behaviour.
const defaultWebhookBotReviConverse = "revi-converse"

// branchImproveBotID is the branch-improvement bot (Billy). It is NEVER
// auto-launched on a PR-open (that lane is Revi's — a PR-open only ever
// auto-reviews); Billy runs on a PR only on the deliberate `/billy` slash-
// command (handlePRForgeComment / handleGitLabCommandNote, gated on the
// commenter's repo rights) or on the narrow merge-queue auto-heal path
// (NeedsAutoHeal in handlePRForgeReview).
const branchImproveBotID = "branch-improve-loop"

// featureDevBotID is the implementer bot (Featurly) the issue-labeled path
// routes to — a freshly-labeled issue has no diff to review, it needs to be
// TURNED INTO one. See selectIssueLabeledBot.
const featureDevBotID = "feature-dev"

// webhookEventMeta is the provider-agnostic carrier of "what happened
// upstream" the common helpers consume. Every field is optional: a
// provider that doesn't have e.g. a project path leaves it empty and
// the delivery row simply omits it.
type webhookEventMeta struct {
	Kind        string // "merge_request" | "pull_request" | "note" | "generic"
	Action      string // "open" | "reopen" | "comment" | …
	ProjectPath string // "owner/repo" or equivalent
	SubjectID   string // "mr:7" / "pr:42" / "note:99" — stable per-event id
	// ParentSubjectID is the PR/MR a comment subject hangs off ("pr:7"),
	// empty when the subject is the pull request itself or a plain issue.
	// Persisted on the delivery so "every run this pull request launched"
	// is answerable across the comment lanes.
	ParentSubjectID string
	ClosesSubject   bool   // the provider parser proves a PR/MR close or merge
	SubjectURL      string // the subject's own web URL/ref (the issue/MR the comment is on) — back-linked as source_issue_ref for opens_mr commands
	SubjectSHA      string // head SHA, when known
	SenderHandle    string // username for audit (logged only, never in delivery audit row v1)
	// EventUpdatedAt is the FORGE's own timestamp for the subject at this
	// event (GitHub/Forgejo `pull_request.updated_at`, GitLab
	// `object_attributes.updated_at`), verbatim. Not for display: it is
	// the only ordering signal a webhook delivery carries, and forges do
	// not guarantee delivery order — see webhooks.DeferredPayloadIsStale.
	// Empty when the payload omits it.
	EventUpdatedAt string
	// DeliveryID is the forge's own id of this event, the one its
	// redeliveries carry again (forgeDeliveryID). Set by the lanes that
	// read it; persisted as Delivery.ForgeDeliveryID.
	DeliveryID string
}

// applyWebhookVarLayers puts the two webhook-level var layers onto a
// handler-built base, in the only order that keeps them meaning what they say:
//
//   - cfg.LaunchVars is the UNION of every co-enabled bot's manifest vars, so
//     it fills in only where nothing more specific is pinned;
//   - cfg.OperatorLaunchVars is the repo's own choice and always wins.
//
// Every launch lane goes through here. The operator layer is what pins a
// repo's shared gate_context, and a lane that skipped it would post its status
// under the bot's default context — leaving the required one stale, which is
// exactly what a manual /revi is supposed to repair.
//
// An UNTRUSTED target gets NEITHER layer (ADR-162 decision 4): these are the
// base repository's configuration, and the base's configuration may stop a
// fork run, never steer or grant it — a var pinned here decides where the run
// posts, what it reads and which routing gates it narrows, all of which is
// the repo's own choice about its OWN code. The check is the trust the
// TARGET carries, not the config's lane kind, so a lane that later gains an
// untrusted class inherits the floor without a second guard to forget.
func applyWebhookVarLayers(vars map[string]string, cfg webhooks.Config, trust store.RunTrust) map[string]string {
	if !trust.Trusted() {
		return vars
	}
	mergeVarsInto(vars, cfg.LaunchVars)
	mergeVarsInto(vars, cfg.OperatorLaunchVars)
	return vars
}

// trustedVarNames lists the launch-var names whose value the OPERATOR
// decided — the set a lane declares on its LaunchSpec so the launch
// pre-flights may narrow a routing gate through those names (ADR-129 §4,
// rule 2). Sorted: a set, not a sequence. The lanes that fill it are the
// ones whose vars are operator-owned (the webhook config's operator
// layer, a schedule row's vars, the CLI's --var); the delivery-seeded
// lanes (reviewPRVars, fixerPRVars, the fork lane, board dispatch,
// pipeline admission) leave it empty — a payload-written name must leave
// a routing field undecided at the gate, never certify the payload's
// route.
func trustedVarNames(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// trustedVarNamesFor is trustedVarNames with the fork lane's floor: an
// untrusted launch certifies NO routing-narrowing var names, because the
// only names it could certify come from the base repository's operator
// layer — which decision 4 withdraws from an untrusted target entirely.
func trustedVarNamesFor(trust store.RunTrust, m map[string]string) []string {
	if !trust.Trusted() {
		return nil
	}
	return trustedVarNames(m)
}

// suppressedByHoldLabel applies the bot-agnostic hold-label veto shared by
// every AUTO-launch lane (GitHub/Forgejo/GitLab, PR/MR + issue): if the
// triggering entity carries a configured hold label, it records a filtered
// delivery, writes a 200, and returns true so the caller returns without
// launching — whatever bot would have run. Opt-in (empty HoldLabels = off) and
// fail-open (a payload without the label set is never suppressed). The human
// `/command` lanes deliberately do NOT call this — the label pauses automation,
// not a deliberate manual trigger.
func (s *Server) suppressedByHoldLabel(ctx context.Context, w http.ResponseWriter, cfg webhooks.Config, meta webhookEventMeta, labels []string, payloadHash, srcIP string) bool {
	held := webhooks.HeldByLabel(cfg.HoldLabels, labels)
	if held == "" {
		return false
	}
	s.recordTerminalWebhookDelivery(ctx, cfg, meta, webhooks.StatusFiltered, payloadHash, srcIP,
		`held: carries hold label "`+held+`" — automation suppressed (remove the label, or trigger a bot manually via a command)`)
	writeJSONStatus(w, http.StatusOK, map[string]string{"status": webhooks.StatusFiltered})
	return true
}

// failWebhookAuthorization acknowledges a forge error while retaining its cause
// in the delivery audit. The caller must return: an unverified actor cannot
// launch work or receive a forge reply, and repeated 5xx can disable the hook.
func (s *Server) failWebhookAuthorization(ctx context.Context, w http.ResponseWriter, cfg webhooks.Config, meta webhookEventMeta, payloadHash, srcIP, operation string, err error) {
	why := operation + ": " + err.Error()
	if s.logger != nil {
		s.logger.Warn("webhooks: %s %s %s: %s", cfg.Provider, meta.ProjectPath, meta.SubjectID, why)
	}
	s.recordTerminalWebhookDelivery(ctx, cfg, meta, webhooks.StatusLaunchError, payloadHash, srcIP, why)
	writeJSONStatus(w, http.StatusOK, map[string]string{"status": webhooks.StatusLaunchError, "reason": "authorization check failed"})
}

// mergeVarsInto copies every key from src into dst (overwriting on
// collision) and returns dst. A nil src is a no-op. Used by the
// webhook launch-vars builders to layer overlays (context vars,
// operator launch vars) onto a handler-specific base map, each later
// layer winning on key collision.
func mergeVarsInto(dst, src map[string]string) map[string]string {
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// fillVarGaps copies the keys of src that dst does not already carry a VALUE
// for: the "layer UNDER" counterpart to mergeVarsInto's "layer OVER". Naming
// the direction is the point — a var whose precedence is ambiguous is how a
// gate_context ends up resolving differently per lane. A nil src is a no-op.
//
// A key present but blank counts as absent. A cleared studio field or an empty
// bot-arg row is not a decision to suppress the repo's policy, and honouring
// it as one would silently disarm the gate — exactly the failure this layering
// exists to fix.
func fillVarGaps(dst, src map[string]string) map[string]string {
	for k, v := range src {
		if strings.TrimSpace(dst[k]) == "" {
			dst[k] = v
		}
	}
	return dst
}

// withForgeBaseURL stamps the webhook's pinned forge web base on a launch's
// vars as forge_base_url when the config names one (cfg.ForgeBaseURL, the
// instance the bot's token may call back to). A bot that calls its forge
// with its own token — revi-converse's publish_reply — derives the API from
// it instead of the PR URL's origin: the only way to reach a GitLab or a
// Forgejo served under a sub-path. A bot that declares no such var drops it.
// Stamped before the operator's layers, which keep the last word.
func withForgeBaseURL(vars map[string]string, cfg webhooks.Config) map[string]string {
	if base := strings.TrimSpace(cfg.ForgeBaseURL); base != "" {
		vars["forge_base_url"] = base
	}
	return vars
}

// reviewPRVars composes the launch-vars map every forge-specific
// review-PR path produces: the canonical {pr_url, base_ref, scope_notes,
// post_to_board:"false", pr_review_mode:"summary"} base, an optional
// per-handler `extra` overlay (the Note handler injects "re_review":
// "true"), then the operator's `launchVars` LAST so the per-webhook
// pin always wins. `extra` may be nil; `launchVars` may be nil.
//
// GENERIC PR-context vars (bot-agnostic): the MR/PR-open lanes pass
// "source_branch" (the PR head) via `extra` alongside "base_ref" (the PR
// base). Any bot may read them — a review bot to scope its diff, a doc bot
// to amend the PR head. They name PR facts, never a specific bot.
func reviewPRVars(prURL, baseRef, scopeNotes string, launchVars map[string]string, extra map[string]string) map[string]string {
	vars := map[string]string{
		"pr_url":        prURL,
		"base_ref":      baseRef,
		"scope_notes":   scopeNotes,
		"post_to_board": "false",
		// Inline: the publish path is deterministic and server-anchored
		// (the /api/v1/forge/publish-review endpoint falls back to a
		// summary-only review when a forge rejects the inline anchors),
		// so the historical "summary for a lower failure surface" default
		// no longer applies.
		"pr_review_mode": "inline",
		// head_sha is the revision the run is about to review. It is what
		// lets anything downstream prove it is speaking about the commit it
		// read rather than whatever the branch holds later — the gate
		// reconciler refuses to post without it.
		"head_sha": "",
	}
	mergeVarsInto(vars, extra)
	mergeVarsInto(vars, launchVars)
	return vars
}

// fixerPRVars builds the launch vars for a bot asked to FIX a pull request
// rather than review it: it reviews + hardens the PR's branch diff over
// its base. baseRef is the PR's target branch; scopeNotes carries the PR
// title+body (which includes the "Fixes #N" ticket link). open_mr=false — the
// PR already exists, so Billy commits onto the checked-out PR branch rather
// than opening a second MR; push_branch (the PR's source branch) routes those
// commits through the bot's deterministic push-back so they land ON the PR
// instead of stranding in the cloud runner's ephemeral worktree. The webhook's
// LaunchVars win last so an operator can override per repo (e.g. pin
// max_passes or a scratch path).
func fixerPRVars(baseRef, sourceBranch, prURL, scopeNotes string, asPR bool, launchVars map[string]string) map[string]string {
	vars := map[string]string{
		"base_ref":    baseRef,
		"scope_notes": scopeNotes,
		// The PR Billy is hardening — post_pr_feedback comments its review
		// verdict on it so the author reads the conclusion in the forge.
		"pr_url": prURL,
	}
	if asPR {
		// Open a separate PR targeting the contributor's source branch — the
		// author reviews the bot's hardening as an isolated diff. Billy derives
		// its own mr_branch (iterion/improve/<run>) and opens base=source.
		vars["open_mr"] = "true"
		vars["mr_base"] = sourceBranch
	} else {
		// Commit + push directly onto the PR's own source branch (in-place).
		vars["open_mr"] = "false"
		vars["push_branch"] = sourceBranch
	}
	mergeVarsInto(vars, launchVars)
	return vars
}

// stampBranchImprovePushBack gives a branch-improvement command launch
// (/billy on a PR/MR comment) the same push-back semantics as the
// pull_request-event path above: without open_mr/push_branch the bot's
// mr_gate takes neither tail and its commits strand on the cloud runner's
// storage branch — the PR never receives them. Vars already present
// (operator LaunchVars / route ContextVars) win.
func stampBranchImprovePushBack(vars map[string]string, botID, brancherID, sourceBranch string, asPR bool) {
	if botID != brancherID || sourceBranch == "" {
		return
	}
	if _, ok := vars["open_mr"]; ok {
		return
	}
	if _, ok := vars["push_branch"]; ok {
		return
	}
	if asPR {
		vars["open_mr"] = "true"
		vars["mr_base"] = sourceBranch
	} else {
		vars["open_mr"] = "false"
		vars["push_branch"] = sourceBranch
	}
}

// isIterionForgeBotAuthor reports whether the PR/MR author `login` is iterion's
// OWN forge bot — i.e. this PR was opened by another iterion bot (Doki, Willy,
// Featurly…) through the tenant's forge integration. Such PRs already converge
// to near-perfection inside their own loop, so the PR-open auto-review lane must
// NOT launch Revi on them (a manual `/revi` still can). The detection is
// derived from the tenant's provisioned forge connection, NOT a generic `[bot]`
// suffix — Dependabot/Renovate/etc. must stay reviewable:
//   - GitHub / Forgejo App: the App's bot login is exactly `<app_slug>[bot]`
//     (e.g. "iterion-forge-61934180[bot]"), and app_slug is pinned on the
//     Connection the orchestrator provisioned this webhook from.
//   - GitLab / other non-App: iterion authors MRs as the connected bot account,
//     so a match on that connection's AccountLogin is the equivalent signal
//     (gated to GitLab so a GitHub OAuth connection to a HUMAN account can't
//     make that human's own PRs unreviewable).
//
// Fail-safe: any resolution miss (no provisioning marker, no connection store,
// no app slug) returns false — the PR stays on the normal auto-review path.
// Routed through the webhookIterionBotAuthor seam so handler tests need no live
// connection store.
func (s *Server) isIterionForgeBotAuthor(ctx context.Context, cfg webhooks.Config, login string) bool {
	fn := s.webhookIterionBotAuthor
	if fn == nil {
		fn = s.realIterionBotAuthor
	}
	return fn(ctx, cfg, login)
}

// realIterionBotAuthor is the production isIterionForgeBotAuthor: it resolves the
// forge Connection the webhook was provisioned from and compares `login` against
// that connection's bot identity. See isIterionForgeBotAuthor for the contract.
func (s *Server) realIterionBotAuthor(ctx context.Context, cfg webhooks.Config, login string) bool {
	login = strings.TrimSpace(login)
	if login == "" {
		return false
	}
	// Configured identities first, and WITHOUT a connection lookup — the other
	// half of the pair reads them the same way. An identity only the
	// review-request half recognised would launch on the bot's own reviewer
	// write echoing back, which is the loop this guard exists to close.
	for _, l := range iterionBotLogins(cfg, forge.Connection{}) {
		if strings.EqualFold(login, l) {
			return true
		}
	}
	conn, ok := s.webhookForgeConnection(ctx, cfg)
	if !ok {
		return false
	}
	for _, botLogin := range iterionBotLogins(cfg, conn) {
		if strings.EqualFold(login, botLogin) {
			return true
		}
	}
	return false
}

// iterionBotAuthorPredicate gives the same verdict as isIterionForgeBotAuthor
// as a cheap per-login comparator, for call sites that classify MANY logins in
// one delivery (a review-thread walk): the connection store is read once, not
// once per login. The second return reports whether ANY identity resolved —
// on a GitHub PAT/OAuth connection with no configured logins the set is
// legitimately empty (iterionBotLogins gates the account fallback to GitLab),
// and a caller whose safety rests on the classification must fail closed
// rather than read "always false" as "no bot here". Honours the
// webhookIterionBotAuthor test seam.
func (s *Server) iterionBotAuthorPredicate(ctx context.Context, cfg webhooks.Config) (func(string) bool, bool) {
	if s.webhookIterionBotAuthor != nil {
		return func(login string) bool { return s.webhookIterionBotAuthor(ctx, cfg, login) }, true
	}
	logins := iterionBotLogins(cfg, forge.Connection{})
	if conn, ok := s.webhookForgeConnection(ctx, cfg); ok {
		// The full set: iterionBotLogins starts from the configured
		// identities, so this supersedes the zero-connection list.
		logins = iterionBotLogins(cfg, conn)
	}
	return func(login string) bool {
		login = strings.TrimSpace(login)
		if login == "" {
			return false
		}
		for _, l := range logins {
			if strings.EqualFold(login, l) {
				return true
			}
		}
		return false
	}, len(logins) > 0
}

// iterionBotLogins is THE definition of "iterion's own identity on this
// webhook's forge" — the single set both consumers read: the bot-author
// skip (is this event's actor the bot?) and the re-request-review trigger
// (is this reviewer the bot?). One set by construction, because the two
// checks are the two halves of the same loop guard: an identity the
// trigger recognises but the actor check doesn't would let the bot's own
// reviewer-write echo launch a review of itself.
//
//   - GitHub/Forgejo App: the bot login is the app slug suffixed with
//     [bot].
//   - GitLab (non-App): iterion acts as the connection's own account.
//     Gated to GitLab: on GitHub/Forgejo a PAT/OAuth connection may be a
//     HUMAN's personal account — treating it as the bot would make that
//     human's PRs unreviewable on one side and turn an ordinary
//     human-to-human review request into an LLM launch on the other.
func iterionBotLogins(cfg webhooks.Config, conn forge.Connection) []string {
	// Operator-configured identities first: they are the only ones that can
	// name a USER account, which on GitHub is the only thing that can be a
	// requested reviewer. See Config.ReviewRequestLogins for why this is never
	// derived from the connection — and NormalizedReviewRequestLogins for why
	// the trimming is that method's and not this loop's.
	logins := cfg.NormalizedReviewRequestLogins()
	if conn.AppSlug != "" {
		logins = append(logins, conn.AppSlug+"[bot]")
	}
	if cfg.Provider == webhooks.ProviderGitLab {
		switch {
		case cfg.BotLogin != "":
			// The repo's own minted bot posts here, not the connection's
			// account: the person whose OAuth grant bootstrapped the
			// connection must stay a reviewable author, and the bot's own
			// echoes must still be recognised.
			logins = append(logins, cfg.BotLogin)
		case conn.AccountLogin != "":
			logins = append(logins, conn.AccountLogin)
		}
	}
	return logins
}

// webhookForgeConnection resolves the forge Connection an
// orchestrator-provisioned webhook rides — the identity iterion acts as on
// that forge. false for hand-created webhooks (no provisioning marker), a
// missing store, or a resolution miss.
func (s *Server) webhookForgeConnection(ctx context.Context, cfg webhooks.Config) (forge.Connection, bool) {
	if s.forgeConnections == nil {
		return forge.Connection{}, false
	}
	connID := strings.TrimPrefix(cfg.ProvisionedBy, "forge:")
	if connID == "" || connID == cfg.ProvisionedBy {
		return forge.Connection{}, false
	}
	conn, err := s.forgeConnections.Get(store.WithTenant(ctx, cfg.TenantID), cfg.TenantID, connID)
	if err != nil {
		if s.logger != nil {
			s.logger.Debug("webhooks: forge connection %s for webhook %s: %v", connID, cfg.ID, err)
		}
		return forge.Connection{}, false
	}
	return conn, true
}

// isIterionBotReviewRequest reports whether a PR/MR event explicitly asks
// iterion's OWN forge identity for a review — the forge-native "Re-request
// review" button (or adding the bot to the reviewer set): the button form of
// `/revi`, a deliberate on-demand re-review. `requested` is the parser's
// per-provider "does this event request a review from <login>?" predicate,
// probed with the SAME identity set the actor guard reads (iterionBotLogins
// — see its comment for which login counts on which forge).
// Fail-safe like the author check: any resolution miss returns false and the
// delivery stays on the normal filtered path. Routed through the
// webhookIterionBotReviewRequest seam so handler tests need no live
// connection store.
func (s *Server) isIterionBotReviewRequest(ctx context.Context, cfg webhooks.Config, requested func(login string) bool) bool {
	fn := s.webhookIterionBotReviewRequest
	if fn == nil {
		fn = s.realIterionBotReviewRequest
	}
	return fn(ctx, cfg, requested)
}

// realIterionBotReviewRequest is the production isIterionBotReviewRequest:
// it resolves the webhook's connection and probes the parser predicate with
// the SAME identity set the bot-author actor guard reads (iterionBotLogins)
// — never a wider one: an identity only this half recognised would launch
// on the bot's own reviewer-write echo (the actor guard couldn't name it)
// and would treat a human account's review requests as bot triggers.
func (s *Server) realIterionBotReviewRequest(ctx context.Context, cfg webhooks.Config, requested func(login string) bool) bool {
	// A configured identity needs no connection lookup: it is the operator's
	// explicit statement of who the button addresses, and it must arm the lane
	// even when the provisioning marker cannot be resolved.
	for _, l := range iterionBotLogins(cfg, forge.Connection{}) {
		if requested(l) {
			return true
		}
	}
	conn, ok := s.webhookForgeConnection(ctx, cfg)
	if !ok {
		return false
	}
	for _, botLogin := range iterionBotLogins(cfg, conn) {
		if requested(botLogin) {
			return true
		}
	}
	return false
}

// isDependencyBotAuthor reports whether login is an automated dependency-update
// bot (Dependabot / Renovate, including the "renovate[bot]" GitHub-App form and
// common self-hosted names). Case-insensitive.
func isDependencyBotAuthor(login string) bool {
	l := strings.ToLower(strings.TrimSpace(login))
	switch l {
	case "dependabot[bot]", "dependabot", "renovate[bot]", "renovate", "renovate-bot":
		return true
	}
	return strings.HasPrefix(l, "renovate[") || strings.HasPrefix(l, "dependabot[")
}

// resolveForgeEventBots returns every bot to launch for a forge EVENT
// delivery (never a command — those route through CommandMap). Rule-driven
// when the config carries a per-bot routing table; otherwise the legacy
// single-bot fallback, so a pre-BotRules config behaves EXACTLY as before.
//
// It writes no HTTP response. An empty result means nothing matched: the
// caller records a `filtered` delivery + 200 (never a 4xx — a 403 on a forge
// hook is what makes GitHub disable it).
func (s *Server) resolveForgeEventBots(cfg webhooks.Config, event, author string) []webhooks.BotRule {
	if cfg.HasBotRules() {
		return cfg.RulesForEvent(event, author)
	}
	botID := cfg.SelectBot()
	if botID == "" {
		botID = s.roleBots().Reviewer
		if s.logger != nil {
			s.logger.Warn("webhooks: config %s carries no bot_rules — falling back to the pinned review default %q; re-provision the integration to route per bot", cfg.ID, botID)
		}
	}
	if !cfg.AllowsBot(botID) {
		return nil
	}
	return []webhooks.BotRule{{BotID: botID}}
}

// forgeIdemKey derives a delivery's idempotency key for one bot. A fan-out
// delivery produces N runs, so the key MUST carry the bot: otherwise the
// second bot reads the first one's claim as a replay and never launches. A
// legacy (no BotRules) delivery keeps the historical bot-less key byte for
// byte, so an in-flight redelivery across the upgrade still dedupes.
func forgeIdemKey(base, botID string, multi bool) string {
	if !multi {
		return knowledge.ChecksumHex([]byte(base))
	}
	return knowledge.ChecksumHex([]byte(base + "|" + botID))
}

// forgePREventTargets turns the resolved rules into launch targets for a
// PR-shaped delivery. Each target gets a FRESH vars map layered
// base < rule.LaunchVars < cfg.LaunchVars (the operator pin always wins) —
// sharing one map would hand every bot the same publish grant, since
// injectForgePublishVars mutates in place.
func forgePREventTargets(
	cfg webhooks.Config,
	rules []webhooks.BotRule,
	idemBase, prURL, baseRef, scopeNotes, cloneURL, sourceBranch string,
	extra map[string]string,
	prov launchProvenance,
) []forgeLaunchTarget {
	targets := make([]forgeLaunchTarget, 0, len(rules))
	for _, rule := range rules {
		vars := reviewPRVars(prURL, baseRef, scopeNotes, nil, extra)
		// cfg.LaunchVars is the UNION of every co-enabled bot's manifest vars,
		// so it only applies where a rule carries none of its own — layering it
		// over the rule would let one bot's value win for the other, which is
		// exactly what the per-bot table exists to prevent. The operator's own
		// overrides are a separate layer and always win.
		for k, v := range cfg.LaunchVars {
			if _, pinned := rule.LaunchVars[k]; !pinned {
				vars[k] = v
			}
		}
		mergeVarsInto(vars, rule.LaunchVars)
		mergeVarsInto(vars, cfg.OperatorLaunchVars)
		targets = append(targets, forgeLaunchTarget{
			BotID:   rule.BotID,
			IdemKey: forgeIdemKey(idemBase, rule.BotID, cfg.HasBotRules()),
			Vars:    vars,
			RepoURL: cloneURL,
			RepoRef: sourceBranch,
			// The PR-event lane IS the fork review lane's primary path, so
			// this builder needs a seat for what the admission proved — the
			// provenance was threaded through every other launch route and
			// stopped one call short of this one. The zero value is the
			// trusted default, so both of today's callers are unchanged.
			Trust:       prov.Trust,
			ExpectedSHA: prov.ExpectedSHA,
		})
	}
	return targets
}

// selectIssueLabeledBot picks the bot for a freshly-labeled issue. Unlike a
// PR (which carries a diff to REVIEW), an issue must be TURNED INTO one, so
// the reviewer default is wrong here. Precedence: an operator-pinned
// DefaultBotID wins (explicit intent); else the canonical implementer
// (Featurly) when the webhook permits it; else fall back to SelectBot /
// review-pr so a reviewer-only webhook keeps its prior behaviour.
func (s *Server) selectIssueLabeledBot(
	ctx context.Context,
	w http.ResponseWriter,
	cfg webhooks.Config,
	meta webhookEventMeta,
	payloadHash, srcIP string,
) (string, bool) {
	roles := s.roleBots()
	// The election is webhooks.LegacyIssueWinner, the definition the forge
	// subscription planner shares; checkBotPermitted judges the scope itself
	// and owns the refusal's delivery row and 403.
	botID, _ := webhooks.LegacyIssueWinner(cfg, roles.Implementer, roles.Reviewer)
	return s.checkBotPermitted(ctx, w, cfg, meta, botID, payloadHash, srcIP)
}

// checkBotPermitted enforces the webhook's bot allowlist, recording an
// Invalid delivery + writing a 403 (ok=false) when botID is out of scope.
func (s *Server) checkBotPermitted(
	ctx context.Context,
	w http.ResponseWriter,
	cfg webhooks.Config,
	meta webhookEventMeta,
	botID, payloadHash, srcIP string,
) (string, bool) {
	if !cfg.AllowsBot(botID) {
		s.recordTerminalWebhookDelivery(ctx, cfg, meta, webhooks.StatusInvalid, payloadHash, srcIP, "bot not permitted by webhook scope")
		httpError(w, http.StatusForbidden, "bot %q not permitted by this webhook", botID)
		return "", false
	}
	return botID, true
}

// labelBotVisibilityRefusal is the label door's visibility verdict (#2676),
// split from its writer so the spine router can judge a PER-BOT refusal
// beside the bots that still launch: "" when the bot is visible and may
// launch, else the reason — a disabled bot, or a visibility that could not
// be read (a refused overlay starts nothing, fail closed, the card door's
// rule).
func (s *Server) labelBotVisibilityRefusal(ctx context.Context, tenantID, botID string) string {
	visible, err := s.botVisibleForLaunch(ctx, tenantID, botID)
	if err == nil && visible {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("the visibility of bot %q could not be read: %v", botID, err)
	}
	return fmt.Sprintf("bot %q is disabled in the catalogue — a label does not start it", botID)
}

// gateLabelBotVisibility is the legacy writer around
// labelBotVisibilityRefusal: it records the filtered delivery, writes the
// 200 body and reports ok=false when the bot must not launch.
func (s *Server) gateLabelBotVisibility(ctx context.Context, w http.ResponseWriter, cfg webhooks.Config, meta webhookEventMeta, botID, payloadHash, srcIP string) bool {
	reason := s.labelBotVisibilityRefusal(ctx, cfg.TenantID, botID)
	if reason == "" {
		return true
	}
	s.recordTerminalWebhookDelivery(ctx, cfg, meta, webhooks.StatusFiltered, payloadHash, srcIP, reason)
	if s.logger != nil {
		s.logger.Warn("webhooks: %s/%s label launch refused: %s", cfg.Provider, meta.ProjectPath, reason)
	}
	writeJSONStatus(w, http.StatusOK, map[string]string{"status": webhooks.StatusFiltered, "reason": reason})
	return false
}

// newWebhookDelivery builds the common fields of a delivery audit row.
// Provider handlers layer the idempotency key + outcome-specific fields
// (BotID, RunID, Error) on top.
//
// `status` is the initial status: terminal handlers pass StatusInvalid /
// StatusFiltered; the happy path passes StatusAccepted and updates the
// row to StatusLaunched once the launch returns.
func newWebhookDelivery(cfg webhooks.Config, meta webhookEventMeta, status, payloadHash, srcIP string) webhooks.Delivery {
	now := time.Now().UTC()
	return webhooks.Delivery{
		ID:              uuid.NewString(),
		TenantID:        cfg.TenantID,
		WebhookID:       cfg.ID,
		Provider:        cfg.Provider,
		EventKind:       meta.Kind,
		EventAction:     meta.Action,
		ProjectPath:     meta.ProjectPath,
		SubjectID:       meta.SubjectID,
		ParentSubjectID: meta.ParentSubjectID,
		ClosesSubject:   meta.ClosesSubject,
		SubjectSHA:      meta.SubjectSHA,
		PayloadHash:     payloadHash,
		ForgeDeliveryID: meta.DeliveryID,
		Status:          status,
		SourceIP:        srcIP,
		ReceivedAt:      now,
		ReceiptOrder:    now.UnixNano(),
	}
}

// markWebhookOutcome bumps the per-provider delivery counter. The
// status label space is the small fixed Delivery status enum — no
// tenant label (cardinality discipline; Mongo counters are billing).
func (s *Server) markWebhookOutcome(provider webhooks.Provider, status string) {
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.WebhookDeliveriesTotal.WithLabelValues(string(provider), status).Inc()
	}
}

// recordTerminalWebhookDelivery inserts a non-launched audit row with a
// uuid idempotency key — terminal rows must NEVER collide with the
// dedup key (otherwise a real subsequent event under that key would
// look like a replay). Best-effort: an audit-store error doesn't fail
// the inbound request.
func (s *Server) recordTerminalWebhookDelivery(ctx context.Context, cfg webhooks.Config, meta webhookEventMeta, status, payloadHash, srcIP, errMsg string) {
	s.markWebhookOutcome(cfg.Provider, status)
	if s.webhookDeliveries == nil {
		return
	}
	d := newWebhookDelivery(cfg, meta, status, payloadHash, srcIP)
	d.IdempotencyKey = uuid.NewString()
	d.Error = errMsg
	_ = s.webhookDeliveries.Insert(ctx, d)
}

// insertAndLaunchWebhook admits and claims one resolved target, acknowledges
// its delivery ID, then launches on the bounded detached context. The delivery
// row records the eventual result; the HTTP receipt does not predict it.
func (s *Server) insertAndLaunchWebhook(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	cfg webhooks.Config,
	meta webhookEventMeta,
	idemKey string,
	botID string,
	vars map[string]string,
	repoURL string,
	repoRef string,
	payloadHash string,
	srcIP string,
	prov launchProvenance,
) {
	s.acceptWebhookTargets(ctx, w, r, cfg, meta, []forgeLaunchTarget{{
		BotID: botID, IdemKey: idemKey, Vars: vars, RepoURL: repoURL, RepoRef: repoRef,
		Trust: prov.Trust, ExpectedSHA: prov.ExpectedSHA, ForkAuthor: prov.ForkAuthor,
	}}, payloadHash, srcIP)
}

// writeSingleLaunchResult reproduces, byte for byte, the response the
// single-bot tail has always written — the shape provider handlers and the
// studio still parse.
func (s *Server) writeSingleLaunchResult(w http.ResponseWriter, r *http.Request, res webhookLaunchResult) {
	switch {
	case res.denial != nil:
		s.writeLaunchDenial(w, r, res.denial)
	case res.Status == webhooks.StatusDuplicate:
		writeJSONStatus(w, http.StatusOK, map[string]string{
			"status": webhooks.StatusDuplicate, "run_id": res.RunID, "delivery_id": res.DeliveryID,
		})
	case res.Status == webhooks.StatusLaunched:
		writeJSONStatus(w, http.StatusAccepted, map[string]string{
			"status": webhooks.StatusLaunched, "run_id": res.RunID, "delivery_id": res.DeliveryID,
		})
	case res.Status == webhooks.StatusFiltered:
		// A refusal the TAIL decided (lane-kind mismatch, a missing commit
		// pin). It answers exactly what every other filtered outcome on these
		// lanes answers — 200 with the reason — because a 4xx/5xx teaches the
		// forge to disable the hook after repeated failures, and a refusal is
		// a normal verdict, not a delivery it should retry.
		writeJSONStatus(w, http.StatusOK, map[string]string{
			"status": webhooks.StatusFiltered, "error": res.Error,
		})
	case res.Status == webhooks.StatusCarded:
		// A carded claim the ROUTER decided: the card is the launch, the
		// answer names it — the same body the legacy carded writer wrote.
		writeJSONStatus(w, http.StatusAccepted, map[string]string{
			"status": "carded", "bot": res.BotID, "card_id": res.CardID,
		})
	default:
		// Floor the code. httpError with 0 reaches WriteHeader(0), which
		// net/http PANICS on — killing the request goroutine, so the forge
		// sees a dropped connection instead of an answer while the delivery
		// row already reads terminal. Every status the tail can return needs
		// an arm above; this makes the next one that forgets a 500 instead of
		// a crash.
		code := res.httpStatus
		if code == 0 {
			code = http.StatusInternalServerError
		}
		httpError(w, code, "%s", res.Error)
	}
}

// launchProvenance is what a lane knows about the CODE a launch will run,
// carried separately from the vars because nothing in it is the bot's
// business: it decides capabilities, not behaviour. The zero value is the
// trusted default, which is what every lane that existed before the fork
// review lane hands over — so a call site that says nothing keeps saying
// exactly what it said before.
type launchProvenance struct {
	// Trust classifies who wrote the code at (RepoURL, RepoRef).
	Trust store.RunTrust
	// ExpectedSHA pins the commit the admission proved, for a RepoRef whose
	// author can move it between the admission and the runner's fetch.
	ExpectedSHA string
	// ForkAuthor names the OUTSIDE author the fork review gesture admitted,
	// for the per-contributor bound the launch gate meters (decision 5).
	// Nil on every lane but the fork gesture's — an untrusted target that
	// names no author is refused by the gate, never launched unmetered.
	ForkAuthor *webhooks.ForkAuthorRef
}

// forgeLaunchTarget is one resolved (bot, idempotency key, vars) triple of a
// delivery. Vars MUST be a per-bot map: injectForgePublishVars mutates it in
// place, so a map shared across bots would hand every run the same publish
// grant.
type forgeLaunchTarget struct {
	// retryAttempt pins a sweep/manual snapshot: an older offer must not
	// bypass the backoff of a newer failed attempt.
	retryAttempt *int
	// durableRetry is set by intake; internal gate/debounce launches keep their own recovery owner.
	durableRetry bool
	// onLaunched, when set, is called with the launch's result once it
	// completes — the fork review gesture's Q1 note, which needs the run
	// link and posts AFTER the launch, from the booking context the tail
	// already runs it in. Never persisted: a relaunch from the durable retry
	// row (the sweeper, the manual retry — prepareWebhookRetry) rebuilds the
	// target without it and posts no note, and a duplicate fires none.
	onLaunched func(webhookLaunchResult)
	// onClaimDecided, when set, learns how the tail decided this target's
	// claim before anything launches: claimed (the row under IdemKey is this
	// delivery's now — inserted, or a failed claim taken over), or a
	// duplicate of existing, the row that answers it. Never persisted, like
	// onLaunched; an admission refusal decides no claim and fires none.
	onClaimDecided func(claimed bool, existing *webhooks.Delivery)
	// subscriptionID and routedBy are the target's spine attribution
	// (ADR-172): the forge-bound subscription that claimed the event for
	// BotID, and the router that decided it (webhooks.RoutingSpine). Both are
	// empty on a target legacy routed. The tail stamps them on the delivery
	// row and parks them on its retry target, so every rewrite of the row —
	// the sweeper's, a manual retry's, a forge redelivery's — writes them
	// again.
	subscriptionID string
	routedBy       string
	BotID          string
	IdemKey        string
	Vars           map[string]string
	RepoURL        string
	RepoRef        string
	// Trust says who wrote the code at (RepoURL, RepoRef). The zero value is
	// the trusted default, so every target built before the fork lane existed
	// keeps its meaning. launchWebhookTarget cross-checks it against the
	// config's own lane kind before anything is metered — see the
	// disjointness gate there.
	Trust store.RunTrust
	// ExpectedSHA is the commit the admission proved, for a RepoRef the code's
	// author can move (a fork pull request's head). Carried to the runner,
	// which refuses the run when the fetch lands elsewhere.
	ExpectedSHA string
	// ForkAuthor names the outside author a fork gesture admitted, for the
	// per-contributor bound the tail's admission gate meters. Nil on every
	// lane but the fork gesture's.
	ForkAuthor *webhooks.ForkAuthorRef
}

// claimDecided reports the tail's claim decision to the target's observer.
func (t forgeLaunchTarget) claimDecided(claimed bool, existing *webhooks.Delivery) {
	if t.onClaimDecided != nil {
		t.onClaimDecided(claimed, existing)
	}
}

// webhookLaunchResult is one bot's outcome inside a (possibly multi-bot)
// delivery. denial/httpStatus carry what the single-bot shell needs to write
// the historical response verbatim.
type webhookLaunchResult struct {
	BotID      string `json:"bot"`
	Status     string `json:"status"`
	RunID      string `json:"run_id,omitempty"`
	DeliveryID string `json:"delivery_id,omitempty"`
	Error      string `json:"error,omitempty"`
	// SubscriptionID and CardID carry a spine target's attribution in the
	// launches array: the forge-bound subscription that claimed the event,
	// and the card a board target claims (ADR-172 §7).
	SubscriptionID string `json:"subscription_id,omitempty"`
	CardID         string `json:"card_id,omitempty"`

	denial     *launchDenial
	httpStatus int
	// attempts is the claim row's launch count after this call — what the
	// unattended gate lanes read their failure budget from. Zero when no
	// attempt was recorded (a replay, a denial, a delivery-store failure).
	attempts int
	// claimedAt is set on a duplicate whose claim row names no run yet: the
	// first offer claimed the key and is still launching (the row learns its
	// run only once the launch returns), or died mid-launch. It is the row's
	// latest stamp, so a reader can tell the two apart by age.
	claimedAt time.Time
	// mayHaveStarted is set on a launch error after which a run may exist
	// (runview.RunMayHaveStarted): the launch kept its metered slot, and a
	// caller counting launches keeps its own.
	mayHaveStarted bool
}

// duplicateOf fills out as a duplicate of the existing claim row.
func (out *webhookLaunchResult) duplicateOf(existing webhooks.Delivery) {
	out.Status = webhooks.StatusDuplicate
	out.RunID, out.DeliveryID = existing.RunID, existing.ID
	if existing.RunID == "" && existing.Status == webhooks.StatusAccepted {
		out.claimedAt = existing.ClaimStart()
	}
}

// supersededRunIDs selects the runs a fresh delivery has made obsolete, when
// the webhook opts into overlap=supersede.
//
// The key is (webhook, subject, bot) — ONE pull request's runs of ONE bot, not
// the repo's. Two PRs must review concurrently, and two different bots on the
// same PR are doing different jobs; neither supersedes the other.
//
// Cancellation is best-effort: a failed cancel permits the new run only if
// concurrency capacity remains. Otherwise the replacement waits for a slot.
// Every outcome is logged — a superseded run is a real event an operator will
// see in the run list and needs to be able to explain.
func (s *Server) supersededRunIDs(ctx context.Context, cfg webhooks.Config, meta webhookEventMeta, botID string) []string {
	if s.webhookDeliveries == nil || !overlapSupersedes(cfg) || meta.SubjectID == "" || (s.webhookCancelRun == nil && s.runs == nil) {
		return nil
	}
	var ids []string
	recent, err := s.webhookDeliveries.ListByWebhook(ctx, cfg.TenantID, cfg.ID, supersedeLookback)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("webhooks: supersede lookup failed for %s %s: %v", cfg.ID, meta.SubjectID, err)
		}
		return nil
	}
	for _, d := range recent {
		if d.RunID == "" || d.BotID != botID || d.SubjectID != meta.SubjectID {
			continue
		}
		// The PROJECT half of the scope: a subject id ("pr:7") carries no
		// repo, and one webhook config can serve many — without this a
		// push to acme/b#7 would cancel the live review of acme/a#7 (the
		// same cross-repo collision the debounce key and the dead-PR stop
		// already guard against). Skipped only when THIS delivery has no
		// project (a generic-webhook shape), where narrowing would break
		// the historical behaviour rather than fix it.
		if meta.ProjectPath != "" && d.ProjectPath != meta.ProjectPath {
			continue
		}
		if d.Status != webhooks.StatusLaunched {
			continue
		}

		ids = append(ids, d.RunID)
	}
	return ids
}

// Only an admitted replacement may cancel its selected predecessors.
func (s *Server) cancelSupersededRuns(ids []string) {
	cancel := s.webhookCancelRun
	if cancel == nil && s.runs != nil {
		cancel = func(id string) error { return s.runs.CancelWithReason(id, supersededRunReason) }
	}
	if cancel == nil {
		return
	}
	for _, id := range ids {
		if err := cancel(id); err != nil {
			s.warnf("webhooks: supersede cancel %s: %v", id, err)
		}
	}
}

// supersedeLookback bounds the delivery scan behind a supersede check. A PR's
// live runs are necessarily among the most recent deliveries on its webhook,
// and an unbounded scan would put the whole delivery history on the hot path.
const supersedeLookback = 50

// headReviewClaim reports whether the ordinary per-head key space of this
// delivery's head is already claimed by an earlier review launch, and whether
// EVERY fanned-out rule's claim is still in flight — the only state in which
// the click has nothing left to serve. Rb9e7c9: with several bots on the
// event, one live run must not swallow the re-review of a bot whose own run
// finished, nor a retryable launch_error's relaunch — so a single not-live
// rule declines the collapse and the delivery salts. It drives the
// re-request lane's three-way idempotency choice (collapse / salt / claim) —
// see the caller in handlePRForgeReview.
//
// Failure posture: THE BUTTON KEEPS WORKING. Absence of the deliveries store
// reads as unclaimed, a failed RUN lookup as not-live, and a failed STORE
// read (≠ not-found) as claimed-but-not-live — claimed is what routes the
// delivery onto the salted key, so a store hiccup costs at most a duplicate
// review, never a silently deduped no-op (R1545ff; a not-found miss keeps
// the per-head key, whose row the launch tail retries or dedupes exactly).
// A StatusLaunchError row is NOT a claim (mirrors the launch tail: a failed
// launch is retryable via its own key); a StatusAccepted row is a launch in
// progress — in flight by definition, but only within acceptedLaunchWindow
// of its claim (a retry's included): a process dying between the claim and
// the post-launch update strands the row at accepted forever, and reading that
// as live would permanently disarm the button for the head (Rf96744).
func (s *Server) headReviewClaim(ctx context.Context, cfg webhooks.Config, rules []webhooks.BotRule, headBase string) (claimed, live bool) {
	if s.webhookDeliveries == nil {
		return false, false
	}
	live = true
	for _, rule := range rules {
		d, err := s.webhookDeliveries.GetByIdempotencyKey(ctx, forgeIdemKey(headBase, rule.BotID, cfg.HasBotRules()))
		switch {
		case errors.Is(err, webhooks.ErrNotFound):
			live = false
			continue
		case err != nil:
			claimed, live = true, false
			continue
		case d.Status == webhooks.StatusLaunchError:
			live = false
			continue
		}
		claimed = true
		switch {
		case d.Status == webhooks.StatusAccepted && time.Since(d.ClaimStart()) < acceptedLaunchWindow:
			// launch in progress — in flight.
		case d.RunID != "" && s.webhookRunLive(ctx, d.RunID):
			// run still expected to produce its review — in flight.
		default:
			live = false
		}
	}
	return claimed, claimed && live
}

// overlapSupersedes reports whether this webhook's overlap policy resolves to
// supersede — the single predicate shared by the launch tail's cancel pass
// (supersededRunIDs) and the re-request collapse, which DEFERS to it: an
// explicit supersede is the operator saying "newest request wins".
func overlapSupersedes(cfg webhooks.Config) bool {
	if cfg.Overlap == "" {
		return false
	}
	decision, _ := schedgate.EvaluateOverlap([]string{"probe"}, cfg.OverlapPolicy())
	return decision == schedgate.DecisionSupersede
}

// launchBookingContext is the context the launch tail books a claimed row on:
// detached from its caller — a sweep term ending, a request cancelled — since
// the row and the claims are what every later offer reads, and a row left
// without its run reads as a launch still in flight; bounded like any write
// that outlives its caller.
func launchBookingContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), launchBookingTimeout)
}

// launchBookingTimeout bounds the launch tail's bookkeeping: the row update
// and the in-flight claims, forge writes included.
const launchBookingTimeout = 30 * time.Second

// acceptedLaunchWindow bounds how long a StatusAccepted delivery row, aged
// from its claim, reads as "launch in progress" — to the re-request collapse,
// and to the gate relaunch lane (relaunchClaimStale). A live launch resolves
// to launched/launch_error within seconds; a row older than this was stranded
// by a crash: it must not keep collapsing re-requests, and a relaunch it
// stands for is a death.
const acceptedLaunchWindow = 10 * time.Minute

// webhookRunLive resolves the seam: is this run still expected to produce its
// review (queued, running, or paused)? Terminal statuses — and a run the
// store cannot load — read as not-live, so a re-request on them relaunches.
func (s *Server) webhookRunLive(ctx context.Context, runID string) bool {
	if s.webhookRunIsLive != nil {
		return s.webhookRunIsLive(ctx, runID)
	}
	if s.runs == nil {
		return false
	}
	run, err := s.runs.LoadRunCtx(store.WithoutTenantFilter(ctx), runID)
	if err != nil || run == nil {
		return false
	}
	switch run.Status {
	case store.RunStatusQueued, store.RunStatusRunning,
		store.RunStatusPausedWaitingHuman, store.RunStatusPausedOperator:
		return true
	}
	return false
}

// supersededRunReason names the cancel of a run replaced by the
// overlap=supersede lane. Its message is kept short in the store's
// vocabulary: the merge-gate synthetic description quotes it within a
// 60-rune budget.
const supersededRunReason = store.RunEndReasonSuperseded

// scheduleForgeBoardProjection kicks the near-real-time forge→board refresh
// for a repo. Once per DELIVERY, never once per bot: a fan-out would otherwise
// queue N identical projections against the 16-slot semaphore.
//
// The projection is registered through goUntilShutdown (#1345) so a rolling
// deploy joins its in-flight store writes rather than cutting them mid-Mongo
// transaction. Two edges are settled explicitly:
//
//   - Not `context.Background()`: the projection observes SIGTERM through the
//     registered context. The 30s WithTimeout is the happy-path ceiling, not
//     a floor a defective handler can hold shutdown by.
//   - Not the request's ctx: the request response has already been sent and
//     r.Context() cancels then, but we want to complete the write. The
//     goUntilShutdown context is bounded by shutdown, not by the response.
//
// A burst of 16 projections in flight at SIGTERM stays under ONE join budget
// because projectForgeWebhookToBoard respects ctx (Mongo driver returns on
// ctx.Done); if a projection ignored ctx the join budget's warning would
// name "server.forgeBoardProjection" and the periodic sweep would reconcile
// the cards on the next tick.
func (s *Server) scheduleForgeBoardProjection(repo string) {
	if s.cfg.CloudBoardFor == nil || s.forgeIntegrations == nil {
		return
	}
	sem := s.forgeProjSem
	select {
	case sem <- struct{}{}:
		if _, started := s.tryGoUntilShutdown("server.forgeBoardProjection", func(ctx context.Context) {
			defer func() { <-sem }()
			// Shutdown started between the tryGoUntilShutdown registration
			// and this fn running — close(s.shutdown) has fired and the
			// fn's ctx is already cancelled. Skip the doomed
			// ListSyncEnabledForRepo call (it would return a generic
			// "context canceled" and pollute the log) and emit an
			// explicit deferred-to-sweep record instead — #1477
			// follow-up question 2. The periodic forge→board sweep
			// reconciles the card on its next tick.
			if err := ctx.Err(); err != nil {
				if s.logger != nil {
					s.logger.Warn("webhooks: forge→board fast-path projection for %s deferred to the forge→board sweep (shutdown started before dispatch)", repo)
				}
				return
			}
			// 30s happy-path ceiling on top of the shutdown-aware ctx. On
			// SIGTERM this cancels early with the outer ctx; on a slow
			// Mongo it cancels after 30s.
			pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			s.projectForgeWebhookToBoard(pctx, repo)
		}); !started {
			// The shutdown already signalled or joined its background
			// loops; the fn was not called, so the deferred slot release
			// inside it never runs — release it here so the concurrency
			// cap does not leak on a process kept alive by a hung
			// Shutdown. And RECORD the cut delivery (#1345): the
			// deferred-to-sweep warn names the repo so an operator can
			// attribute it; the periodic forge→board sweep reconciles
			// the card on its next tick.
			<-sem
			if s.logger != nil {
				s.logger.Warn("webhooks: forge→board fast-path projection for %s deferred to the forge→board sweep (shutdown started before dispatch)", repo)
			}
		}
	default:
		// Concurrency cap reached — skip the fast path; the periodic
		// forge→board sweep will reconcile this repo's cards.
		if s.logger != nil {
			s.logger.Debug("webhooks: forge→board fast-path projection skipped for %s (concurrency cap); periodic sweep will reconcile", repo)
		}
	}
}

// insertAndLaunchWebhookMulti runs one target per bot and writes ONE
// aggregated receipt. Every target gets an entry; execution confirms capacity
// again after earlier siblings occupy their slots.
func (s *Server) insertAndLaunchWebhookMulti(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	cfg webhooks.Config,
	meta webhookEventMeta,
	targets []forgeLaunchTarget,
	payloadHash string,
	srcIP string,
) {
	s.acceptWebhookTargets(ctx, w, r, cfg, meta, targets, payloadHash, srcIP)
}

// launchWebhookTarget is the per-bot core of the tail: replay check →
// admission → delivery row → publish grant → launch → trigger-spine emit. It
// writes no HTTP response and schedules no board projection, so it composes
// for one bot or N.
func (s *Server) launchWebhookTarget(
	ctx context.Context,
	r *http.Request,
	cfg webhooks.Config,
	meta webhookEventMeta,
	t forgeLaunchTarget,
	payloadHash string,
	srcIP string,
) webhookLaunchResult {
	out, launch := s.prepareWebhookTarget(ctx, r, cfg, meta, t, payloadHash, srcIP)
	if launch == nil {
		return out
	}
	launchCtx, cancel := launchBookingContext(ctx)
	defer cancel()
	return launch(launchCtx)
}

func (s *Server) prepareWebhookTarget(
	ctx context.Context,
	r *http.Request,
	cfg webhooks.Config,
	meta webhookEventMeta,
	t forgeLaunchTarget,
	payloadHash string,
	srcIP string,
) (webhookLaunchResult, func(context.Context) webhookLaunchResult) {
	idemKey, botID, vars := t.IdemKey, t.BotID, t.Vars
	out := webhookLaunchResult{BotID: botID}

	// 0. Lane disjointness, BEFORE anything is metered, recorded or launched.
	//
	// This is the chokepoint and not the top of each provider handler,
	// because three of this function's five callers never cross a handler:
	// the debounce sweep (webhooks_debounce.go), the gate relaunch and the
	// gate auto-fix each rebuild a target from stored state and enter here
	// directly. A check placed in the handlers would be absent from exactly
	// the paths that fire minutes to hours after the event, which is when the
	// config or the pull request has had time to change.
	//
	// Both directions are refused, and both matter. A fork-lane config
	// launching a trusted target would run a repo's own PR with the fork
	// lane's neutering — a silent, confusing degradation. A trusted config
	// launching a fork target is the real hazard: it is how an untrusted tree
	// would reach a publish grant and the tenant's secrets.
	// The precondition lives in webhookProvenanceRefusal, which the durable
	// retry and the board branch of dispatchInvocation cross too — the board
	// branch before it writes any card, since a Ready card is a launch that
	// never reaches this line.
	if reason := webhookProvenanceRefusal(cfg, t.Trust, t.ExpectedSHA); reason != "" {
		s.recordTerminalWebhookDelivery(ctx, cfg, meta, webhooks.StatusFiltered, payloadHash, srcIP, reason)
		if s.logger != nil {
			s.logger.Warn("webhooks: %s/%s %s refused for %s: %s", cfg.Provider, meta.ProjectPath, meta.SubjectID, botID, reason)
		}
		out.Status = webhooks.StatusFiltered
		out.Error = reason
		return out, nil
	}

	// 1. Idempotency replay check — BEFORE metering. gateLaunch performs the
	// per-org quota CAS *increment* (the increment IS the metering), so a
	// forge redelivery of an already-processed event (lost ack, operator
	// "Redeliver") must be caught here or it re-charges the org's monthly
	// run/cost budget and then fails on the insert with nothing launched.
	// Denied events are recorded under a random key (see step 3), never
	// under idemKey, so this lookup misses them and a retry-after-reset
	// still launches.
	//
	// EXCEPTION — a prior LAUNCH FAILURE (StatusLaunchError: no run was ever
	// created, RunID empty) is RETRYABLE, not a terminal duplicate. A
	// transient failure (a temporarily-broken bot, an LLM 5xx, a deploy
	// window) must be relaunchable by a redelivery of the SAME event; else
	// the failure poisons re-review for that exact (repo, PR#, head sha)
	// until a new commit changes the key. We reuse that row (below) instead
	// of short-circuiting.
	var reusePriorFailure *webhooks.Delivery
	if s.webhookDeliveries != nil {
		if existing, err := s.webhookDeliveries.GetByIdempotencyKey(ctx, idemKey); err == nil {
			if t.retryAttempt != nil && existing.Attempts != *t.retryAttempt {
				out.duplicateOf(existing)
				return out, nil
			}
			if existing.Status != webhooks.StatusLaunchError || existing.RunID != "" {
				s.markWebhookOutcome(cfg.Provider, webhooks.StatusDuplicate)
				out.duplicateOf(existing)
				t.claimDecided(false, &existing)
				return out, nil
			}
			ex := existing
			reusePriorFailure = &ex
		} else if !errors.Is(err, webhooks.ErrNotFound) {
			out.Status, out.Error, out.httpStatus = webhooks.StatusLaunchError, err.Error(), http.StatusInternalServerError
			return out, nil
		} else if t.retryAttempt != nil {
			out.Status, out.Error, out.httpStatus = webhooks.StatusLaunchError, "delivery_not_found", http.StatusNotFound
			return out, nil
		}
	}
	if reusePriorFailure != nil && reusePriorFailure.RetryTarget != nil && reusePriorFailure.Attempts >= webhookMaxAttempts() {
		return s.failWebhookRetry(ctx, *reusePriorFailure, "webhook_retry_exhausted", true), nil
	}

	if reusePriorFailure != nil && reusePriorFailure.RetryTarget != nil {
		// A stored retry must not revive closed work or supersede a newer run.
		// Read the durable subject audit, including a close received while the
		// original launch was still in flight. Forge redeliveries share this gate.
		obsolete, err := s.webhookDeliveries.RetryObsolete(ctx, *reusePriorFailure, overlapSupersedes(cfg))
		if err != nil {
			return s.failWebhookRetry(ctx, *reusePriorFailure, fmt.Sprintf("check retry subject: %v", err), false), nil
		}
		if obsolete {
			return s.failWebhookRetry(ctx, *reusePriorFailure, "webhook_retry_obsolete", true), nil
		}
	}

	// Select predecessors without side effects. Admission reads maintenance
	// ONCE, after this lookup, and credits only verified live replacement slots.
	predecessors := s.supersededRunIDs(ctx, cfg, meta, botID)
	// The subject the gate meters carries the target's TRUST and — on the
	// fork lane — the outside author the admission proved (decision 5):
	// the gate meters the per-contributor bound from it, and every arm of
	// it that would admit a launch unmetered refuses an untrusted subject
	// instead of failing open.
	//
	// A fork target carries its funding judge too (webhookForkFunding): the
	// gate refuses, typed and before either counter moves, a fork run its
	// team's own keys cannot fund.
	adm, d := s.gateLaunch(ctx, launchSubject{
		BotID: botID, Repo: meta.ProjectPath, ReplacingRunIDs: predecessors,
		Trust: t.Trust, ForkAuthor: t.ForkAuthor,
		Funding: s.webhookForkFunding(cfg, meta, t),
	})
	// The admission composed the author's metering subject (org id, else
	// team id — the same id the org budget metered on). Stamped back onto
	// the target HERE, at the one point every later carrier reads: the
	// durable retry row below, and the launcher closure, whose LaunchSpec
	// persists it onto the run document and the queue message so the
	// runner's second charge and a resume re-enter the SAME subject.
	if adm != nil && adm.forkSubject != "" && t.ForkAuthor != nil {
		fa := *t.ForkAuthor
		fa.Subject = string(adm.forkSubject)
		t.ForkAuthor = &fa
	}
	if d != nil {
		if reusePriorFailure != nil {
			out = s.failWebhookRetry(ctx, *reusePriorFailure, d.reason, false)
			out.denial = d
			return out, nil
		}
		s.recordTerminalWebhookDelivery(ctx, cfg, meta, webhooks.StatusLaunchError, payloadHash, srcIP, d.reason)
		out.Status = webhooks.StatusLaunchError
		out.Error = d.reason
		out.denial = d
		return out, nil
	}

	// 3. Idempotency insert (durable dedupe backstop for concurrent
	// deliveries of the same event that both passed step 1) — OR reuse a
	// prior failed row (retry of a StatusLaunchError delivery, above).
	delivery := newWebhookDelivery(cfg, meta, webhooks.StatusAccepted, payloadHash, srcIP)
	delivery.IdempotencyKey = idemKey
	delivery.BotID = botID
	// The spine attribution is the target's, on a first claim and on the
	// take-over of a failed row alike: both write the row whole, so it is
	// stamped here from the target, never carried from the stored row.
	delivery.SubscriptionID, delivery.RoutedBy = t.subscriptionID, t.routedBy
	if t.durableRetry {
		delivery.RetryTarget = &webhooks.DeferredTarget{
			BotID: t.BotID, IdemKey: t.IdemKey, Vars: cloneWebhookVars(t.Vars),
			RepoURL: t.RepoURL, RepoRef: t.RepoRef, Trust: t.Trust, ExpectedSHA: t.ExpectedSHA,
			ForkAuthor:     t.ForkAuthor,
			SubscriptionID: t.subscriptionID, RoutedBy: t.routedBy,
		}
		delivery.PublicBase = s.publicBaseURL(r)
	}
	delivery.Attempts = 1
	claimNow := s.gateNow()
	delivery.ClaimedAt = &claimNow
	if reusePriorFailure != nil {
		// Retry: keep the prior row's identity + received-at, count the
		// attempt, clear the error, and CLAIM it (Insert would ErrDuplicate
		// on the idemKey). A claim rather than a plain update because the
		// row was READ in step 1: two redeliveries of the same failed event
		// both find it there, and an unconditional write would let both go
		// on to launch a run for one event — the storm shape a redelivery
		// burst has. The loser answers as a duplicate, exactly as the
		// concurrent-insert loser below does.
		delivery.ID = reusePriorFailure.ID
		delivery.ReceivedAt = reusePriorFailure.ReceivedAt
		delivery.ReceiptOrder = reusePriorFailure.ReceiptOrder
		delivery.Attempts = reusePriorFailure.Attempts + 1
		if s.webhookDeliveries != nil {
			claimed, err := s.webhookDeliveries.ClaimFailedRetry(ctx, delivery, reusePriorFailure.Attempts)
			if err != nil {
				adm.rollback(s.logger)
				out.Status = webhooks.StatusLaunchError
				out.Error = fmt.Sprintf("reset failed delivery: %v", err)
				out.httpStatus = http.StatusInternalServerError
				return out, nil
			}
			if !claimed {
				// Somebody else is retrying this event right now. Release
				// this delivery's metered quota unit — the same reason the
				// Insert loser does — and echo the row that won.
				adm.rollback(s.logger)
				s.markWebhookOutcome(cfg.Provider, webhooks.StatusDuplicate)
				out.Status = webhooks.StatusDuplicate
				out.DeliveryID = reusePriorFailure.ID
				if existing, gerr := s.webhookDeliveries.GetByIdempotencyKey(ctx, idemKey); gerr == nil {
					out.duplicateOf(existing)
					t.claimDecided(false, &existing)
				}
				return out, nil
			}
			t.claimDecided(true, nil)
		}
	} else if s.webhookDeliveries != nil {
		if err := s.webhookDeliveries.Insert(ctx, delivery); err != nil {
			if errors.Is(err, webhooks.ErrDuplicate) {
				// Concurrent-duplicate loser: both deliveries passed the
				// step-1 replay check and both metered a quota unit in
				// step 2, but only the Insert winner launches. Release
				// this delivery's unit or every concurrent forge
				// redelivery over-counts the monthly run quota.
				adm.rollback(s.logger)
				// Read back the prior delivery so the duplicate 200
				// echoes its run_id/delivery_id. A failed read would
				// otherwise emit a misleading 200 with empty IDs —
				// surface it as a 500 instead.
				existing, gerr := s.webhookDeliveries.GetByIdempotencyKey(ctx, idemKey)
				if gerr != nil {
					out.Status = webhooks.StatusLaunchError
					out.Error = fmt.Sprintf("lookup duplicate delivery: %v", gerr)
					out.httpStatus = http.StatusInternalServerError
					return out, nil
				}
				s.markWebhookOutcome(cfg.Provider, webhooks.StatusDuplicate)
				out.duplicateOf(existing)
				t.claimDecided(false, &existing)
				return out, nil
			}
			adm.rollback(s.logger)
			out.Status = webhooks.StatusLaunchError
			out.Error = fmt.Sprintf("record delivery: %v", err)
			out.httpStatus = http.StatusInternalServerError
			return out, nil
		}
		t.claimDecided(true, nil)
	}

	out.Status, out.DeliveryID = webhooks.StatusAccepted, delivery.ID
	return out, func(ctx context.Context) webhookLaunchResult {

		// 3. Launch.
		launch := s.webhookLaunchBot
		if launch == nil {
			// A closure over cfg rather than a bare method reference: the real
			// launcher needs the webhook's own retry policy and the delivery
			// row this launch answers, and threading those as further
			// positional parameters would churn every test fake of this seam.
			launch = s.webhookLauncherFor(cfg, t, delivery.ID, webhookLaunch(r, srcIP))
		}
		// Hand the run any prior review of the same PR, if it asked for one. Done
		// HERE, in the tail every lane funnels through, rather than per provider
		// handler: the two comment lanes had it and nothing else did, so the
		// merge-queue auto-heal — which launches a fixer on a PR a reviewer has
		// almost always already read — started from nothing. The PR context comes
		// from the vars the lane already built, so a lane with no pr_url no-ops.
		s.stampHandoffs(ctx, cfg, botID, vars, handoffQuery{
			PRURL:   vars["pr_url"],
			HeadSHA: vars["head_sha"],
		}, t.Trust)
		// Deterministic forge review publishing: a review-shaped delivery
		// carries a pr_url var — mint a per-run publish grant scoped to the
		// webhook's tenant so the bot's deterministic publish node posts
		// through the server's live forge client (never a workspace token).
		vars, minted, verr := s.injectForgePublishVars(ctx, cfg.TenantID, "", botID, vars, r, t.Trust)
		if verr != nil {
			// Two refusals reach here: a launch pinning another team's publish
			// grant (errForgePublishGrantTenant) — the run would carry a
			// credential that speaks as that team — and the server's own grant
			// capacity (errForgePublishGrantUnavailable). An untrusted workspace
			// is NOT one of them: it loses the grant vars and launches without
			// them, because a grant-less review is what that lane is.
			// The delivery row is already
			// claimed, so it is marked failed like a launch that could not
			// start — a redelivery re-enters, and the operator's pin still
			// refuses until it is corrected.
			failedAt := s.gateNow()
			delivery.Status = webhooks.StatusLaunchError
			delivery.Error = verr.Error()
			delivery.FailedAt = &failedAt
			setWebhookRetry(&delivery, failedAt)
			bookCtx, cancelBook := launchBookingContext(ctx)
			defer cancelBook()
			s.updateWebhookDelivery(bookCtx, delivery)
			s.markWebhookOutcome(cfg.Provider, webhooks.StatusLaunchError)
			adm.rollback(s.logger)
			out.Status = webhooks.StatusLaunchError
			out.Error = verr.Error()
			out.DeliveryID = delivery.ID
			out.attempts = delivery.Attempts
			out.httpStatus = http.StatusUnprocessableEntity
			return out
		}
		s.cancelSupersededRuns(predecessors)
		// meta.ProjectPath is the forge slug already parsed by the provider
		// handler — thread it onto the launch so the run is filterable by
		// repository in the studio.
		var runID string
		var lerr error
		if adm != nil && adm.confirmReplacement != nil {
			// Cancel may fail or merely request asynchronous termination. The
			// predecessor's slot is not ours until the active count permits it.
			d = adm.confirmReplacement(ctx)
			lerr = d.err()
		} else {
			// Fan-out claims before ACK; earlier siblings can occupy capacity
			// between this target's admission and its execution. Recheck the
			// read-only concurrency gate without charging another quota unit.
			d = s.webhookLaunchConcurrency(ctx, cfg, botID, meta.ProjectPath)
			lerr = d.err()
		}
		if lerr == nil {
			runID, lerr = launch(ctx, botID, vars, t.RepoURL, t.RepoRef, meta.ProjectPath, cfg.KeyOverrides, cfg.SecretOverrides)
		}
		bookCtx, cancelBook := launchBookingContext(ctx)
		defer cancelBook()
		if lerr != nil {
			failedAt := s.gateNow()
			delivery.Status = webhooks.StatusLaunchError
			delivery.Error = lerr.Error()
			delivery.RunID = runID
			var persisted *runview.RunPersistedError
			if errors.As(lerr, &persisted) {
				delivery.RunID = persisted.RunID
			}
			if runview.RunMayHaveStarted(lerr) && delivery.RunID == "" {
				delivery.Status = webhooks.StatusLaunchUncertain
			}
			delivery.FailedAt = &failedAt
			setWebhookRetry(&delivery, failedAt)
			s.updateWebhookDelivery(bookCtx, delivery)
			s.markWebhookOutcome(cfg.Provider, webhooks.StatusLaunchError)
			// The metered slot follows the error's own fact, read with
			// RunMayHaveStarted (#1725) — never inferred from err != nil. A
			// launch PROVEN not to have started (a compile refusal, a sealing
			// failure: nothing durable exists) hands the slot back, so a
			// repeatable failure does not burn the org's month one delivery at
			// a time — the idempotency key carries the head SHA, so every push
			// is a fresh charge. A publish that LANDED but reported failure
			// keeps it: cloudpublisher.SubmitLaunch deliberately leaves the row
			// in place (flipped to `failed` with a typed code — a vanished row
			// explains nothing to the studio or to an operator), and refunding
			// the unit of a run that exists or may still be claimed is the
			// under-count the launch gate exists to prevent. The delivery row
			// retains the run ID, or is marked uncertain, so neither can relaunch.
			if !runview.RunMayHaveStarted(lerr) {
				adm.rollback(s.logger)
				s.revokeUnlaunchedGrant(minted)
			}
			out.Status = webhooks.StatusLaunchError
			out.Error = fmt.Sprintf("launch failed: %v", lerr)
			out.mayHaveStarted = runview.RunMayHaveStarted(lerr)
			out.DeliveryID = delivery.ID
			out.attempts = delivery.Attempts
			out.httpStatus = http.StatusBadGateway
			if d != nil {
				out.denial = d
				out.httpStatus = d.status
			}
			return out
		}
		launchedAt := time.Now().UTC()
		delivery.Status = webhooks.StatusLaunched
		delivery.RunID = runID
		delivery.LaunchedAt = &launchedAt
		s.updateWebhookDelivery(bookCtx, delivery)
		s.markWebhookOutcome(cfg.Provider, webhooks.StatusLaunched)

		// Claim the repo's gate context on the revision this run is about to
		// review, so the minutes between the push and the verdict read as
		// "running" instead of as the absence they are indistinguishable from.
		// After the launch, because the marker carries the run's URL.
		// Both of these WRITE to the forge, through the SERVER's connection rather
		// than the run's grant — which is why withdrawing the grant vars does not
		// stop them. An untrusted run must make no forge mutation at all: the
		// pending status it would claim is one it can never answer (it has no
		// grant to publish a verdict with, and the reconciler abstains on a run
		// whose grant is absent), so a required check would stay pending forever
		// and the pull request would be permanently unmergeable. One predicate
		// for both writes, not a copy on each.
		if t.Trust.Trusted() {
			s.markGateInFlight(bookCtx, cfg.TenantID, botID, vars, runID)

			// And, for a FIXER, claim a context of its own. It holds no gate_context
			// — it answers a review rather than gating the merge — so the line above
			// is silent for it, and a fixer rewriting the branch was visible nowhere
			// until it reported. A push in that window collides with its push-back and
			// costs the pass. Separate context on purpose: never the gate's.
			s.markFixInFlight(bookCtx, cfg.TenantID, cfg.TenantID, botID, vars, runID)
		}

		// Mirror the launch onto the trigger spine (observational; carries
		// launched_run_id so the evaluator never re-launches). Unifies forge with
		// board/run/schedule sources; no-op without the spine wired.
		s.emitForgeTriggerEvent(ctx, cfg, meta, botID, vars, t.RepoURL, t.RepoRef, runID)

		if s.logger != nil {
			s.logger.Info("webhooks: %s/%s %s launched %s run=%s", cfg.Provider, meta.ProjectPath, meta.SubjectID, botID, runID)
		}
		out.Status = webhooks.StatusLaunched
		out.RunID, out.DeliveryID = runID, delivery.ID
		return out
	}
}

// prClosedRunReason names the cancel so the run list, and the merge-gate
// synthetic status that quotes run.Error, say WHY. "cancelled by user"
// there once sent operators hunting for a human who did nothing.
// It is the TYPED store.RunEndReasonPRClosed, which is what the runner
// admission reads to drop a redelivered message even when that message carries
// an explicit resume — the runner never imports the webhook layer, so the
// vocabulary lives in the store, not here.
const prClosedRunReason = store.RunEndReasonPRClosed

// forkAuthorSubject returns the composed per-contributor metering subject
// a fork target carries once the admission gate has metered it, "" when the
// target is not a fork one or has not been admitted yet.
func (t forgeLaunchTarget) forkAuthorSubject() string {
	if t.ForkAuthor == nil {
		return ""
	}
	return t.ForkAuthor.Subject
}

// webhookProvenanceRefusal is the ONE precondition every launch from a
// webhook config crosses before anything is metered, recorded or launched —
// the launch tail (prepareWebhookTarget), the durable retry, and the board
// branch of dispatchInvocation before it writes any card (with a coordinator
// the card IS the launch and the tail is never reached; without one the
// tracking card would outlive the tail's refusal). "" admits; otherwise the
// refusal's wording.
//
// Three facts, in order:
//
//   - Lane disjointness, both directions. A fork-lane config launching a
//     trusted target would run a repository's own work with the fork lane's
//     neutering — and a TRUSTED launch on that lane's entries (an issue
//     label, a board card) is the lane serving what it exists not to serve.
//     A trusted config launching a fork target is the real hazard: it is how
//     an untrusted tree would reach a publish grant and the tenant's secrets.
//     Both predicates sit on their own side, and NOT `ForkLane != IsFork()`:
//     that spelling admits an unrecognised trust onto an ordinary lane,
//     because IsFork() is false for it — the reading store.RunTrust forbids
//     ("Never use it to gate a capability — Trusted() is that predicate"). An
//     ordinary lane requires PROVEN trusted; the fork lane requires the one
//     untrusted class this binary can reason about, so a third class added
//     later is served by neither until someone decides what it means.
//   - An untrusted launch carries the commit its admission proved. The
//     runner's comparison is a no-op on an empty pin, so the two facts are
//     only a guarantee together.
//   - A fork-lane config names the runner pool its runs execute on
//     (ADR-162 Q3 and decision 10: only through the publisher, on a runner
//     whose sandbox resolves active). A config stored before the field
//     existed names none, and its fork launch is refused here, before either
//     budget is metered — the publisher would refuse it too, after the gate.
func webhookProvenanceRefusal(cfg webhooks.Config, trust store.RunTrust, expectedSHA string) string {
	if (cfg.ForkLane && !trust.IsFork()) || (!cfg.ForkLane && !trust.Trusted()) {
		return forkLaneMismatchRefusal(cfg.ForkLane, trust)
	}
	if !trust.Trusted() && strings.TrimSpace(expectedSHA) == "" {
		return "untrusted launch carries no admitted commit (trust=" + string(trust) +
			"): the ref it would fetch is one its author can move, and an empty pin disables the runner's comparison entirely"
	}
	if cfg.ForkLane && strings.TrimSpace(cfg.ForkLanePool) == "" {
		return forkLaneNoPoolRefusal
	}
	return ""
}

// forkLanePoolFor is the pool a webhook launch names for its run: the
// fork-lane config's own for an untrusted target, none for a trusted one —
// whose pool is its team's mapping, decided where the run is published. The
// provenance precondition has already refused an untrusted target on an
// ordinary config and a fork-lane config without a pool.
func forkLanePoolFor(cfg webhooks.Config, trust store.RunTrust) string {
	if trust.Trusted() {
		return ""
	}
	return strings.TrimSpace(cfg.ForkLanePool)
}

// forkLaneNoPoolRefusal is the delivery-row reason of a fork launch on a
// fork-lane config that names no runner pool.
const forkLaneNoPoolRefusal = "fork lane names no runner pool — a fork run executes only on the pool its fork-lane config names, whose runners resolve the kubernetes sandbox for every run (ADR-162 decision 10), and this config predates fork_lane_pool, which is set at creation only: delete and recreate the webhook naming the pool"

// forkLaneMismatchRefusal words the launch tail's lane-disjointness refusal.
// It exists as its own helper, beside forkGuardRefusal, because the two
// refuse DIFFERENT things and a reader who confuses them looks in the wrong
// place: forkGuardRefusal answers "this pull request's head is not provably
// in this repository", while this one answers "this target and this
// subscription are not the same KIND of lane".
//
// The two directions get different wording because they need different
// operator actions. A fork target on an ordinary config means something
// admitted an outsider's tree onto a lane that holds the repo's grant and
// secrets — a defect to report, not a setting to change. A trusted target on
// a fork-lane config means a same-repo pull request reached the opt-in lane,
// where the review it would get is deliberately blind and mute; the
// repository's ordinary webhook is what serves it.
func forkLaneMismatchRefusal(cfgForkLane bool, trust store.RunTrust) string {
	if cfgForkLane {
		return "fork-lane mismatch — this subscription is the opt-in fork review lane and the target's workspace is not a fork's (trust=" +
			string(trust) + "): a same-repo pull request is served by the repository's ordinary webhook, which holds the review capabilities this lane deliberately does not"
	}
	return "fork-lane mismatch — the target's workspace holds code this repository did not write (trust=" +
		string(trust) + ") and this subscription is an ordinary lane, which carries the repo's publish grant and secrets: refused before metering, and no configuration lifts it (the opt-in fork lane is a separate subscription)"
}

// forkGuardRefusal is the fork guard of the unattended payload-side lanes
// (PR auto lane, review-thread reply lane). The decision is the payload's
// own SameRepoAsBase predicate — the contract of forge.PullRef.SameRepoAs on
// the API side: a head repo is admitted only when it is PROVEN to be the
// base repo. What this helper adds is the wording for the delivery row, by
// the state it refused, since three states collapse into one decision. The
// /command lanes refuse the same states (same-repo only, silently), so no
// refusal may advertise them as an escape hatch: fork work needs a branch in
// the base repo before any bot runs on it.
// Both sources reach it, so the wording names no source: `head.repo: null`
// on a payload and a source project the credential may not read on an API
// resolution are the same fact — a head repository that EXISTS and was not
// named.
func forkGuardRefusal(sameRepoProven, withheld bool, headRepo string) string {
	switch {
	case sameRepoProven:
		return ""
	case withheld:
		return "head repo withheld — the forge declared one and did not name it — auto-launch blocked: a deleted or blocked fork has exactly this shape, and the launch pair would be <base>.CloneURL + a fork-chosen branch name; the /command lanes refuse it too (same-repo only)"
	case headRepo == "":
		return "head repo not named — auto-launch blocked: same-repo is never assumed, only proven (the launch pair would be <base>.CloneURL + a branch that may live elsewhere); the /command lanes refuse it too (same-repo only)"
	default:
		return "fork PR — auto-launch blocked (untrusted; the /command lanes are same-repo only too, so the fork's work needs a branch in this repo before any bot runs on it)"
	}
}

// forkGuardRefusalFor is forkGuardRefusal for a pull request resolved through
// the forge API, where the head repository may have taken its own request:
// it reads the withheld flag off the ref and quotes the forge's own typed
// refusal, which the payload lanes never hold. A refusal that cannot name why
// the head stayed unproven sends the operator looking in the wrong place.
func forkGuardRefusalFor(pr forge.PullRef, baseRepo string) string {
	reason := forkGuardRefusal(pr.SameRepoAs(baseRepo), pr.HeadRepoWithheld(), pr.HeadRepoFullName)
	if reason != "" && pr.HeadRepoErr != nil {
		reason += " (" + pr.HeadRepoErr.Error() + ")"
	}
	return reason
}

// prRequeuedRunReason names the auto-heal cancel for the same reason: a
// reader finding a stopped fixer run has to learn that the queue took the
// pull request back, not that someone gave up on it.
const prRequeuedRunReason = store.RunEndReasonPRRequeued

// healIdempotencyKey is the identity of ONE auto-heal attempt: this
// webhook, this pull request, this head. Both halves of the loop derive
// the key here rather than formatting it themselves — the launch that
// writes the delivery row and the requeue stop that looks it up must
// agree byte for byte, and two copies of a format string drift.
func healIdempotencyKey(cfg webhooks.Config, p prforge.Parsed) string {
	return knowledge.ChecksumHex([]byte(fmt.Sprintf("heal|%s|%s|%s|%d|%s",
		cfg.TenantID, cfg.ID, p.ProjectPath, p.PRNumber, p.HeadSHA)))
}

// stopHealRunForRequeuedPR cancels the auto-heal run launched for this
// pull request's CURRENT head, once the merge queue has taken the PR back.
//
// The heal's whole job is to return an ejected PR to the queue. When the
// PR is queued again the job is done — and a heal still running is now
// actively harmful, because its delivery tail force-pushes the branch:
// that push cancels the queue build in flight and ejects the PR a second
// time, so the repair becomes the next breakage. Observed in production
// (2026-09-04, iterion#682): a flaky test ejected a green PR, the heal
// launched, the PR was re-enqueued, and only a manual cancel kept the
// fixer's push from killing the queue run that went on to merge it.
//
// Scoped by the heal's own idempotency key, NOT by (project, subject):
// a fixer the developer asked for with `/billy` rides a different key on
// the same PR and must survive — this stop may only reach the run the
// queue ejection itself started. Keyed on the head means a heal that has
// ALREADY pushed (advancing the head, which is what re-enqueues the PR)
// is not matched by the enqueue its own push caused: that run is finishing
// the work this stop exists to let it finish.
func (s *Server) stopHealRunForRequeuedPR(ctx context.Context, cfg webhooks.Config, p prforge.Parsed) int {
	if s.webhookDeliveries == nil || p.PRNumber == 0 || p.HeadSHA == "" {
		return 0
	}
	d, err := s.webhookDeliveries.GetByIdempotencyKey(ctx, healIdempotencyKey(cfg, p))
	if err != nil || d.RunID == "" {
		return 0 // no heal was launched for this head — the ordinary case
	}
	if !s.runIsStoppable(ctx, d.RunID) {
		return 0
	}
	// Disarm before cancelling, like the closed-PR stop: a retry left armed
	// would resume the very run we just stopped.
	if retries := store.AsRunRetryStore(s.cfg.Store); retries != nil {
		// Unconditional (the zero instant): the cause is the run's own
		// future — the pull request was re-queued — so whatever instant the
		// row holds, there is nothing left to wake.
		if _, aerr := retries.AbandonRunRetry(ctx, d.RunID, prRequeuedRunReason.Message(), time.Time{}); aerr != nil && s.logger != nil {
			s.logger.Debug("webhooks: could not disarm the retry of heal run %s on a re-queued PR: %v", d.RunID, aerr)
		}
	}
	cancel := s.webhookCancelRun
	if cancel == nil && s.runs != nil {
		cancel = func(runID string) error { return s.runs.CancelWithReason(runID, prRequeuedRunReason) }
	}
	if cancel == nil {
		return 0
	}
	if cerr := cancel(d.RunID); cerr != nil {
		if s.logger != nil {
			s.logger.Debug("webhooks: re-queue stop could not cancel heal run %s (it may have just settled): %v", d.RunID, cerr)
		}
		return 0
	}
	if s.logger != nil {
		s.logger.Info("webhooks: stopped auto-heal run %s (%s on %s #%d) — its pull request is back in the merge queue", d.RunID, d.BotID, p.ProjectPath, p.PRNumber)
	}
	return 1
}

// stopRunsForDeadPR ends every run still bound to a pull request that just
// closed or merged, and disarms any usage-window retry armed for one.
//
// Two distinct leaks, both observed: a run in FLIGHT keeps spending
// provider quota on a diff nobody will merge, and a run PARKED on a
// provider window is a promise to come back — hours later, to review and
// comment on a dead pull request. Cancelling covers the first; the retry
// disarm covers the second, and it is the one nothing else would do (the
// retry lives in the store, not in the run's process).
//
// Scoped to (project, subject) across EVERY bot, unlike supersededRunIDs
// which is per-bot: supersede replaces one bot's work with newer work of
// the same bot, while a closed PR ends everyone's. The PROJECT half is
// load-bearing — a subject id ("pr:7") carries no repo and one webhook
// config can serve several, so matching the subject alone would cancel a
// same-numbered pull request of another repo.
//
// The scan is the EXACT by-subject query, never the recency-bounded one
// supersede uses: the run this exists to reach is the one parked hours
// ago, i.e. precisely the delivery a 50-row window has already dropped.
//
// Only runs still LIVE are touched. A merged PR's history is mostly
// finished reviews, and disarming a retry that was never armed writes a
// stop reason onto a run that succeeded — a lie the next person debugging
// retries would read as fact.
//
// Best-effort throughout — the close event must answer 200 regardless, or
// the forge starts disabling the hook. Returns how many runs it actually
// stopped, for the delivery audit reason.
func (s *Server) stopRunsForDeadPR(ctx context.Context, cfg webhooks.Config, meta webhookEventMeta) int {
	if meta.SubjectID == "" || meta.ProjectPath == "" {
		return 0
	}
	// Purge any review PARKED for this PR's quiet window (the push
	// debounce): push → merge within the window is the normal case on a
	// repo whose gate goes green on that push, and without this the 20s
	// sweep would fire a full review of a dead pull request three
	// minutes after it merged. Unconditional (whatever generation or
	// lease): a dead PR's parked review must never launch. Here rather
	// than per closed-lane so every provider's close path inherits it.
	if s.webhookDeferred != nil {
		if err := s.webhookDeferred.DeleteBySubject(ctx, deferSubjectKey(cfg, meta)); err != nil && s.logger != nil {
			s.logger.Warn("webhooks: could not purge parked launch for closed %s %s: %v", meta.ProjectPath, meta.SubjectID, err)
		}
	}
	if s.webhookDeliveries == nil {
		return 0
	}
	cancel := s.webhookCancelRun
	if cancel == nil && s.runs != nil {
		cancel = func(runID string) error {
			return s.runs.CancelWithReason(runID, prClosedRunReason)
		}
	}
	retries := store.AsRunRetryStore(s.cfg.Store)
	if cancel == nil && retries == nil {
		return 0
	}
	launched, err := s.webhookDeliveries.ListLaunchedBySubject(ctx, cfg.TenantID, cfg.ID, meta.ProjectPath, meta.SubjectID)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("webhooks: closed-PR stop lookup failed for %s %s %s: %v", cfg.ID, meta.ProjectPath, meta.SubjectID, err)
		}
		return 0
	}
	stopped := 0
	seen := make(map[string]bool, len(launched))
	for _, d := range launched {
		if d.RunID == "" || seen[d.RunID] {
			continue // one PR has several deliveries per run's lifetime
		}
		seen[d.RunID] = true
		if !s.runIsStoppable(ctx, d.RunID) {
			continue
		}
		// Disarm FIRST: a cancel that lands while a retry is still armed
		// leaves the promise standing, and the sweeper would resume the
		// run we just cancelled.
		if retries != nil {
			// Unconditional, for the re-queue path's reason: a closed pull
			// request leaves nothing for any instant to wake.
			if _, aerr := retries.AbandonRunRetry(ctx, d.RunID, prClosedRunReason.Message(), time.Time{}); aerr != nil && s.logger != nil {
				s.logger.Debug("webhooks: could not disarm the retry of run %s on a closed PR: %v", d.RunID, aerr)
			}
		}
		if cancel == nil {
			continue
		}
		if cerr := cancel(d.RunID); cerr != nil {
			if s.logger != nil {
				s.logger.Debug("webhooks: closed-PR stop could not cancel run %s (it may have just settled): %v", d.RunID, cerr)
			}
			continue
		}
		stopped++
		if s.logger != nil {
			s.logger.Info("webhooks: stopped run %s (%s on %s %s) — its pull request closed or merged", d.RunID, d.BotID, meta.ProjectPath, meta.SubjectID)
		}
	}
	return stopped
}

// runIsStoppable reports whether a run is still live enough for the
// closed-PR stop to touch it: running/queued/paused (cancel it) or parked
// with an armed retry (disarm the promise). A settled run is left alone —
// writing a stop reason onto a review that finished hours ago tells the
// next reader something false about it.
//
// Fails OPEN (true) when the run cannot be read: a store blip must not
// strand a live run on a dead pull request, and both actions are no-ops
// on a settled run anyway.
func (s *Server) runIsStoppable(ctx context.Context, runID string) bool {
	if s.cfg.Store == nil {
		return true
	}
	run, err := s.cfg.Store.LoadRun(store.WithoutTenantFilter(ctx), runID)
	if err != nil || run == nil {
		return true
	}
	switch run.Status {
	case store.RunStatusRunning, store.RunStatusQueued,
		store.RunStatusPausedWaitingHuman, store.RunStatusPausedOperator:
		return true
	case store.RunStatusFailedResumable:
		// Only the ones something will actually come back for.
		return runWillResume(run, false, time.Now().UTC())
	default:
		return false
	}
}
