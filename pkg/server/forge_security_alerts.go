package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/forge"
	forgegithub "github.com/SocialGouv/iterion/pkg/forge/github"
	"github.com/SocialGouv/iterion/pkg/store"
)

// ---------------------------------------------------------------------------
// Security alerts through the deterministic publish surface (ADR-177).
//
// A bot that declares the security_alerts scope, launched by a repo-bound
// schedule, carries the alert capabilities on its run's publish grant
// (scheduledGrantCapabilities) and calls the server, bearer = the grant token
// (X-Iterion-Run):
//
//   - POST /api/v1/forge/security-alerts reads the grant repository's alerts
//     (code scanning, Dependabot) and its code-scanning analyses, on the
//     default branch only;
//   - POST /api/v1/forge/dismiss-alerts dismisses alerts, item by item,
//     under the server's policy (dismissAlertPolicy).
//
// Both take the run id in their body, like the dispatch, because the run
// that presents the grant is checked: trust, tenancy, liveness. The server
// answers with a GitHub App installation token minted for that one call,
// narrowed to the one repository and the one permission. The run's own forge
// token never carries security_events or vulnerability_alerts, so an agent
// in the pod cannot read or dismiss an alert outside this surface, whatever
// an alert's text tells it.
//
// The dismissal's authority is the schedule row that launched the run,
// re-read at every call: its `security_alerts_mode` var must be "enforce", which only a team
// admin can write. A bot cannot dismiss on its own say-so, and an operator
// who flips the row back to dry_run or deletes it stops the next call.
// ---------------------------------------------------------------------------

const (
	forgeSecurityAlertsPath = "/api/v1/forge/security-alerts"
	forgeDismissAlertsPath  = "/api/v1/forge/dismiss-alerts"
)

// The schedule-row vars the dismissal endpoint reads, and their values. They
// live on the row, written by a team admin through the schedule routes, and
// the manifest cannot default them to anything that acts
// (bundle.validateSecurityAlertsModeDefault).
const (
	securityAlertsModeVar          = bundle.SecurityAlertsModeVar
	securityAlertsModeEnforce      = bundle.SecurityAlertsModeEnforce
	securityAlertsMaxDismissalsVar = bundle.SecurityAlertsMaxDismissalsVar
	// defaultMaxDismissals is the per-grant dismissal cap when the row sets
	// none. One run cannot hide more than this many alerts, whatever its
	// triage decided, unless the operator raises the row's max_dismissals.
	defaultMaxDismissals = 25
	// maxDismissItemsPerCall bounds one request body. A batch above the cap
	// is refused whole rather than half-applied in request order.
	maxDismissItemsPerCall = 100
	// maxDismissNoteLen bounds the bot's own words in the comment the
	// server writes on the alert, which also names the bot and the run.
	maxDismissNoteLen = 160
)

// The typed codes the two endpoints answer with, read by a bot from `code`
// (a 4xx body) or `error_code` (a 5xx one), grepped in a log, asserted by a
// test. grantUntrustedRunReason and grantTenantMismatchReason are
// runOwnsGrant's own words, reused.
const (
	alertsRefusedNoToken      = "security_alerts_no_grant_token"
	alertsRefusedUnknownGrant = "security_alerts_grant_unknown"
	alertsRefusedNotEnabled   = "security_alerts_not_enabled_on_server"
	alertsRefusedBadRequest   = "security_alerts_bad_request"
	alertsRefusedNoCapability = "security_alerts_no_capability"
	alertsRefusedRepo         = "security_alerts_repo_outside_grant"
	alertsRefusedRun          = "security_alerts_run_not_grant_holder"
	alertsRefusedRunOver      = "security_alerts_run_over"
	alertsRefusedNoConnection = "security_alerts_connection_missing"
	alertsRefusedUnsupported  = "security_alerts_unsupported"
	alertsRefusedPermission   = "security_alerts_permission_missing"
	alertsRefusedCredential   = "security_alerts_credential_unavailable"
	alertsRefusedNotFound     = "security_alerts_alert_not_found"
	// alertsNotOnDefaultBranch is a code-scanning alert with no instance on
	// the default branch: not part of the posture this surface serves.
	alertsNotOnDefaultBranch = "security_alerts_alert_not_on_default_branch"
	// alertsProducerDisabled is a channel fact: the producer is not switched
	// on for the repository. A posture bot reports it; it is not a failure of
	// the read.
	alertsProducerDisabled = "security_alerts_producer_disabled"
	alertsRateLimited      = "security_alerts_rate_limited"
	alertsIncompleteRead   = "security_alerts_incomplete_read"
	alertsForgeError       = "security_alerts_forge_error"
	alertsUnavailable      = "security_alerts_unavailable"

	// Dismissal, request level.
	dismissRefusedNotEnforce = "security_alerts_not_enforce"
	dismissRefusedCapInvalid = "security_alerts_cap_invalid"
	dismissRefusedTooMany    = "security_alerts_too_many_items"
	// Dismissal, item level.
	dismissItemReasonRefused   = "security_alerts_reason_refused"
	dismissItemRepeat          = "security_alerts_repeat"
	dismissItemCapReached      = "security_alerts_cap_reached"
	dismissItemNotOpen         = "security_alerts_not_open"
	dismissItemSeverityUnknown = "security_alerts_severity_unknown"
	dismissItemCritical        = "security_alerts_severity_critical"
	dismissItemSeverityChanged = "security_alerts_severity_changed"
	dismissItemRefusedByForge  = "security_alerts_refused_by_forge"
	dismissItemUnconfirmed     = "security_alerts_unconfirmed"
	dismissItemClaimUnreleased = "security_alerts_claim_unreleased"
)

const (
	auditActionSecurityAlertsRead    = "forge.security_alerts.read"
	auditActionSecurityAlertAttempt  = "forge.security_alert.dismiss_attempt"
	auditActionSecurityAlertDismiss  = "forge.security_alert.dismiss"
	auditActorSecurityAlerts         = "forge-security-alerts"
	securityAlertsKindAlerts         = "alerts"
	securityAlertsKindAlert          = "alert"
	securityAlertsKindAnalyses       = "analyses"
	securityAnalysesDefaultLookback  = 30 * 24 * time.Hour
	securityAnalysesMaxLookback      = 366 * 24 * time.Hour
	securityAlertsAuditActorFallback = "security-alerts"
)

// errSecurityAlertsUnsupported marks a connection the server reads no alerts
// through: another provider, or a GitHub connection that is not a GitHub App.
var errSecurityAlertsUnsupported = forge.ErrSecurityAlertsUnsupported

// dismissAlertPolicy holds the reasons the server dismisses with, per
// source. A subset of what each API accepts (forge.ValidDismissReason): the
// reasons that state a FACT about the finding (it is a false positive, it
// is in test code, the advisory is wrong, the code is not used). The reasons
// that ACCEPT a risk ("won't fix", "tolerable_risk", "no_bandwidth") or
// defer it ("fix_started") are product decisions ADR-177 escalates to a
// person, so no bot gets them through this surface.
var dismissAlertPolicy = map[forge.SecurityAlertSource][]string{
	forge.AlertSourceCodeScanning: {"false positive", "used in tests"},
	forge.AlertSourceDependabot:   {"inaccurate", "not_used"},
}

// grantAlertDismissal is one dismissal claimed on a grant: which alert, by
// which run, when.
type grantAlertDismissal struct {
	Source string    `json:"source"`
	Number int       `json:"number"`
	RunID  string    `json:"run_id"`
	At     time.Time `json:"at"`
}

// securityAlertsRefusal is a request-level refusal: the HTTP status, the
// typed code, the reason.
type securityAlertsRefusal struct {
	status int
	code   string
	reason string
}

// securityAlertsCall is what a request authenticated as: the grant, its
// token, the run presenting it, the connection to read through.
type securityAlertsCall struct {
	token string
	grant ForgePublishGrant
	run   *store.Run
	conn  forge.Connection
}

// grantCallCodes are the typed codes one schedule-grant surface answers its
// shared checks with, and the predicate deciding which connections it serves.
type grantCallCodes struct {
	what                                                        string
	noToken, unknownGrant, notEnabled, badRequest, noCapability string
	repo, run, runOver, noConnection, unsupported, unavailable  string
	supported                                                   func(forge.Connection) error
}

// securityAlertsCodes are the alert endpoints' codes.
var securityAlertsCodes = grantCallCodes{
	what: "security alerts", noToken: alertsRefusedNoToken, unknownGrant: alertsRefusedUnknownGrant,
	notEnabled: alertsRefusedNotEnabled, badRequest: alertsRefusedBadRequest, noCapability: alertsRefusedNoCapability,
	repo: alertsRefusedRepo, run: alertsRefusedRun, runOver: alertsRefusedRunOver, noConnection: alertsRefusedNoConnection,
	unsupported: alertsRefusedUnsupported, unavailable: alertsUnavailable, supported: securityAlertsSupported,
}

// authorizeSecurityAlertsCall runs the checks both alert endpoints share
// (authorizeScheduleGrantCall) with the alert endpoints' codes.
func (s *Server) authorizeSecurityAlertsCall(r *http.Request, token, runID, repo, capability string) (securityAlertsCall, *securityAlertsRefusal) {
	return s.authorizeScheduleGrantCall(r, token, runID, repo, capability, securityAlertsCodes)
}

// authorizeScheduleGrantCall runs the checks every schedule-grant surface
// shares, in the dispatch endpoint's order: the bearer, the capability, the
// repository, the run (it holds this very grant, may present it, is still
// running), the connection (a provider this surface serves). Every refusal is
// decided before the forge is asked.
func (s *Server) authorizeScheduleGrantCall(r *http.Request, token, runID, repo, capability string, c grantCallCodes) (securityAlertsCall, *securityAlertsRefusal) {
	refuse := func(status int, code, reason string) (securityAlertsCall, *securityAlertsRefusal) {
		return securityAlertsCall{}, &securityAlertsRefusal{status: status, code: code, reason: reason}
	}
	if token == "" {
		return refuse(http.StatusUnauthorized, c.noToken, "missing X-Iterion-Run header (the run's forge_publish_token)")
	}
	if s.forgePublishTokens == nil || s.forgeConnections == nil {
		return refuse(http.StatusNotFound, c.notEnabled, c.what+" is not enabled on this server (no forge connections wired)")
	}
	grant, ok := s.forgePublishTokens.lookup(token)
	if !ok {
		return refuse(http.StatusUnauthorized, c.unknownGrant, "unknown or expired run token")
	}
	if runID == "" || repo == "" {
		return refuse(http.StatusBadRequest, c.badRequest, "run_id and repo are required")
	}
	if !slices.Contains(grant.Capabilities, capability) {
		return refuse(http.StatusForbidden, c.noCapability,
			"the publish grant lacks capability "+capability+": it is minted only for a repo-bound schedule's run of a bot whose manifest declares it")
	}
	if !strings.EqualFold(repo, grant.Repo) {
		return refuse(http.StatusForbidden, c.repo, fmt.Sprintf("the run token is scoped to repository %q, not %q", grant.Repo, repo))
	}
	if s.cfg.Store == nil {
		return refuse(http.StatusServiceUnavailable, c.unavailable, "no run store is wired, so the run presenting the grant cannot be verified")
	}
	run, err := s.cfg.Store.LoadRun(store.WithoutTenantFilter(r.Context()), runID)
	if err != nil && !errors.Is(err, store.ErrRunNotFound) {
		return refuse(http.StatusServiceUnavailable, c.unavailable, "the run presenting the grant could not be read: "+err.Error())
	}
	if err != nil || run == nil || !sameGrantToken(runInputString(run, forgePublishVarToken), token) {
		return refuse(http.StatusForbidden, c.run, "run "+runID+" does not hold this publish grant")
	}
	if !s.runOwnsGrant(run, grant, c.what) {
		code := grantTenantMismatchReason
		if !run.Trust.Trusted() {
			code = grantUntrustedRunReason
		}
		return refuse(http.StatusForbidden, code, "the run may not present this grant: a run whose workspace holds code the tenant did not write, or of another tenant, never acts through it")
	}
	if runIsOver(run, false) {
		return refuse(http.StatusForbidden, c.runOver,
			fmt.Sprintf("run %s is over (%s): a grant outlives its run for the gate repairs, never for this call", run.ID, run.Status))
	}
	conn, err := s.forgeConnections.Get(r.Context(), grant.TeamID, grant.ConnectionID)
	if err != nil {
		return refuse(http.StatusNotFound, c.noConnection, "the grant's forge connection "+grant.ConnectionID+" could not be read: "+err.Error())
	}
	if err := c.supported(conn); err != nil {
		return refuse(http.StatusUnprocessableEntity, c.unsupported, err.Error())
	}
	return securityAlertsCall{token: token, grant: grant, run: run, conn: conn}, nil
}

// securityAlertsSupported is THE predicate deciding which connections the
// server reads and dismisses alerts through: a GitHub App connection. GitLab
// and Forgejo have no alert path in iterion yet, and a GitHub OAuth or PAT
// connection cannot mint the narrow per-call token. A provider gaining one
// brings its per-call credential with it (securityAlertClientFor).
func securityAlertsSupported(conn forge.Connection) error {
	if conn.Provider != forge.ProviderGitHub {
		return fmt.Errorf("%w: provider %s has no security-alert path in iterion", errSecurityAlertsUnsupported, conn.Provider)
	}
	if conn.Kind != forge.KindGitHubApp {
		return fmt.Errorf("%w: connection %s is a %s connection; alerts are read and dismissed with a token minted per call from a GitHub App connection", errSecurityAlertsUnsupported, conn.ID, conn.Kind)
	}
	return nil
}

type securityAlertsRequest struct {
	RunID string `json:"run_id"`
	Repo  string `json:"repo"`
	// Kind is "alerts" (a list), "alert" (one, by number) or "analyses".
	Kind string `json:"kind"`
	// Source is "code_scanning" or "dependabot" (kinds alerts and alert).
	Source string `json:"source,omitempty"`
	// States filters a list: open (the default), fixed, dismissed,
	// auto_dismissed (Dependabot only).
	States []string `json:"states,omitempty"`
	// UpdatedSince is a list's cursor: alerts last updated before it are not
	// read.
	UpdatedSince *time.Time `json:"updated_since,omitempty"`
	// Number is the alert of kind "alert".
	Number int `json:"number,omitempty"`
	// CreatedSince bounds an analyses walk (default 30 days back, at most a
	// year).
	CreatedSince *time.Time `json:"created_since,omitempty"`
	// MaxPages bounds a walk (forge.DefaultAlertMaxPages when zero, at most
	// forge.MaxAlertPages). A list longer than the bound answers
	// incomplete_read, never a truncated list.
	MaxPages int `json:"max_pages,omitempty"`
}

type securityAlertsResponse struct {
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	Repo   string `json:"repo,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Source string `json:"source,omitempty"`
	// Alerts is the list of kind "alerts": present, possibly empty, on a
	// success. A read is complete or it is refused, so an empty list means
	// the forge has none.
	// They are pointers so an empty list is written as [] on a success and
	// the key is absent on a refusal (omitempty would drop an empty slice).
	Alerts   *[]forge.SecurityAlert    `json:"alerts,omitempty"`
	Alert    *forge.SecurityAlert      `json:"alert,omitempty"`
	Analyses *[]forge.SecurityAnalysis `json:"analyses,omitempty"`
	// Count is the number of alerts or analyses read, always set on a
	// success, so an empty list is said rather than inferred from an
	// absent key.
	Count  *int      `json:"count,omitempty"`
	ReadAt time.Time `json:"read_at,omitzero"`
}

// handleForgeSecurityAlerts is POST /api/v1/forge/security-alerts.
func (s *Server) handleForgeSecurityAlerts(w http.ResponseWriter, r *http.Request) {
	var req securityAlertsRequest
	token := strings.TrimSpace(r.Header.Get("X-Iterion-Run"))
	answer := func(status int, out securityAlertsResponse) {
		if status >= 500 {
			writeJSONStatus(w, status, map[string]any{"error_code": out.Code, "error": out.Reason, "retryable": status == http.StatusServiceUnavailable})
			return
		}
		writeJSONStatus(w, status, out)
	}
	refuse := func(status int, code, reason string) {
		s.logWarn("forge security alerts: %s read by run %q on %q refused (%s): %s", req.Kind, req.RunID, req.Repo, code, reason)
		answer(status, securityAlertsResponse{Code: code, Reason: reason, Repo: req.Repo, Kind: req.Kind, Source: req.Source})
	}
	if token == "" || s.forgePublishTokens == nil {
		// Refuse before reading a body the server has no grant to judge.
		_, ref := s.authorizeSecurityAlertsCall(r, token, "", "", publishCapSecurityAlertsRead)
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		refuse(http.StatusBadRequest, alertsRefusedBadRequest,
			"invalid request body (want {run_id, repo, kind, source?, states?, updated_since?, number?, created_since?, max_pages?}; alerts are read on the default branch only): "+err.Error())
		return
	}
	req.RunID, req.Repo, req.Kind, req.Source = strings.TrimSpace(req.RunID), strings.TrimSpace(req.Repo), strings.TrimSpace(req.Kind), strings.TrimSpace(req.Source)
	call, ref := s.authorizeSecurityAlertsCall(r, token, req.RunID, req.Repo, publishCapSecurityAlertsRead)
	if ref != nil {
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	source := forge.SecurityAlertSource(req.Source)
	now := time.Now().UTC()
	switch req.Kind {
	case securityAlertsKindAlerts, securityAlertsKindAlert:
		if !source.Valid() {
			refuse(http.StatusBadRequest, alertsRefusedBadRequest, fmt.Sprintf("source must be %q or %q", forge.AlertSourceCodeScanning, forge.AlertSourceDependabot))
			return
		}
		if req.Kind == securityAlertsKindAlert && req.Number <= 0 {
			refuse(http.StatusBadRequest, alertsRefusedBadRequest, "kind alert needs a positive number")
			return
		}
	case securityAlertsKindAnalyses:
		if req.Source != "" && source != forge.AlertSourceCodeScanning {
			refuse(http.StatusBadRequest, alertsRefusedBadRequest, "analyses are code scanning's: source is code_scanning or empty")
			return
		}
	default:
		refuse(http.StatusBadRequest, alertsRefusedBadRequest, fmt.Sprintf("kind must be %q, %q or %q", securityAlertsKindAlerts, securityAlertsKindAlert, securityAlertsKindAnalyses))
		return
	}
	if req.MaxPages < 0 || req.MaxPages > forge.MaxAlertPages {
		refuse(http.StatusBadRequest, alertsRefusedBadRequest, fmt.Sprintf("max_pages must be within 0..%d", forge.MaxAlertPages))
		return
	}

	out := securityAlertsResponse{Repo: call.grant.Repo, Kind: req.Kind, Source: req.Source}
	status := http.StatusOK
	client, err := s.securityAlertClientFor(r.Context(), call.conn, call.grant.Repo, forgegithub.SecurityAlertsReadInstallationPermissions())
	if err != nil {
		status, out.Code, out.Reason = securityAlertsMintFailure(err)
	} else {
		switch req.Kind {
		case securityAlertsKindAlerts:
			q := forge.AlertQuery{Source: source, States: req.States, MaxPages: req.MaxPages}
			if req.UpdatedSince != nil {
				q.UpdatedSince = *req.UpdatedSince
			}
			var alerts []forge.SecurityAlert
			alerts, err = client.ListSecurityAlerts(r.Context(), call.grant.Repo, q)
			if err == nil {
				if alerts == nil {
					alerts = []forge.SecurityAlert{}
				}
				out.Alerts, out.Count = &alerts, intPtr(len(alerts))
			}
		case securityAlertsKindAlert:
			var a forge.SecurityAlert
			a, err = client.GetSecurityAlert(r.Context(), call.grant.Repo, source, req.Number)
			if err == nil {
				out.Alert, out.Count = &a, intPtr(1)
			}
		case securityAlertsKindAnalyses:
			since := now.Add(-securityAnalysesDefaultLookback)
			if req.CreatedSince != nil {
				since = req.CreatedSince.UTC()
			}
			if now.Sub(since) > securityAnalysesMaxLookback || since.After(now) {
				refuse(http.StatusBadRequest, alertsRefusedBadRequest, "created_since must be in the past year")
				return
			}
			var analyses []forge.SecurityAnalysis
			analyses, err = client.ListSecurityAnalyses(r.Context(), call.grant.Repo, forge.AnalysisQuery{CreatedSince: since, MaxPages: req.MaxPages})
			if err == nil {
				if analyses == nil {
					analyses = []forge.SecurityAnalysis{}
				}
				out.Analyses, out.Count = &analyses, intPtr(len(analyses))
			}
		}
		if err != nil {
			status, out.Code, out.Reason = securityAlertsReadFailure(err)
		} else {
			out.ReadAt = now
		}
	}
	count := 0
	if out.Count != nil {
		count = *out.Count
	}
	s.auditSystem(call.grant.TeamID, auditActorSecurityAlerts, auditActionSecurityAlertsRead, "run", call.run.ID, map[string]any{
		"repo": call.grant.Repo, "kind": req.Kind, "source": req.Source, "count": count, "code": out.Code, "bot": call.grant.Bot,
	})
	if out.Code != "" {
		s.logWarn("forge security alerts: run %s: %s read on %s failed (%s): %s", call.run.ID, req.Kind, call.grant.Repo, out.Code, out.Reason)
	}
	answer(status, out)
}

// securityAlertsMintFailure types a per-call credential that could not be
// minted.
func securityAlertsMintFailure(err error) (int, string, string) {
	switch {
	case errors.Is(err, forge.ErrPermissionsNotGranted):
		return http.StatusForbidden, alertsRefusedPermission, err.Error()
	case errors.Is(err, errSecurityAlertsUnsupported):
		return http.StatusUnprocessableEntity, alertsRefusedUnsupported, err.Error()
	default:
		return http.StatusBadGateway, alertsRefusedCredential, err.Error()
	}
}

// securityAlertsReadFailure types a read the forge did not serve.
func securityAlertsReadFailure(err error) (int, string, string) {
	var perm *forge.PermissionError
	var st *forge.StatusError
	switch {
	case errors.Is(err, forge.ErrIncompleteRead):
		return http.StatusBadGateway, alertsIncompleteRead, err.Error()
	case errors.Is(err, forge.ErrAlertsNotEnabled):
		return http.StatusUnprocessableEntity, alertsProducerDisabled, err.Error()
	case errors.Is(err, forge.ErrAlertNotOnDefaultBranch):
		return http.StatusUnprocessableEntity, alertsNotOnDefaultBranch, err.Error()
	case errors.As(err, &perm), errors.Is(err, forge.ErrPermissionsNotGranted):
		return http.StatusForbidden, alertsRefusedPermission, err.Error()
	case errors.As(err, &st) && st.Limit:
		return http.StatusTooManyRequests, alertsRateLimited, err.Error()
	case errors.Is(err, forge.ErrNotFound):
		return http.StatusNotFound, alertsRefusedNotFound, err.Error()
	default:
		return http.StatusBadGateway, alertsForgeError, err.Error()
	}
}

type dismissAlertsRequest struct {
	RunID      string             `json:"run_id"`
	Repo       string             `json:"repo"`
	Dismissals []dismissAlertItem `json:"dismissals"`
}

type dismissAlertItem struct {
	Source string `json:"source"`
	Number int    `json:"number"`
	// Reason is the provider's reason value, within dismissAlertPolicy.
	Reason string `json:"reason"`
	// ExpectedSeverity is the security severity the bot read when it judged
	// the alert (forge.SecurityAlert.SecuritySeverity). The server re-reads
	// the alert and refuses when it no longer matches: the bot judged
	// something else.
	ExpectedSeverity string `json:"expected_severity"`
	// Note is the bot's one-line rationale, recorded in the comment the
	// server writes on the alert after the bot's name and the run link.
	// Untrusted text: control characters are dropped and it is capped
	// (maxDismissNoteLen).
	Note string `json:"note,omitempty"`
}

type dismissAlertResult struct {
	Source    string `json:"source"`
	Number    int    `json:"number"`
	Dismissed bool   `json:"dismissed"`
	Code      string `json:"code,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// Severity is the security severity the server read before acting.
	Severity string `json:"severity,omitempty"`
	// HTMLURL is the alert's page, so the bot's report links what it hid.
	HTMLURL string `json:"html_url,omitempty"`
}

type dismissAlertsResponse struct {
	Code    string               `json:"code,omitempty"`
	Reason  string               `json:"reason,omitempty"`
	Repo    string               `json:"repo,omitempty"`
	Mode    string               `json:"mode,omitempty"`
	Cap     int                  `json:"cap,omitempty"`
	Results []dismissAlertResult `json:"results,omitempty"`
}

// handleForgeDismissAlerts is POST /api/v1/forge/dismiss-alerts.
//
// Request-level refusals (the grant, the run, the mode, the cap) answer a
// 4xx/5xx with a typed code and no result. Once the request is admitted, the
// answer is 200 with one typed result per item, in request order: an item is
// dismissed, or refused with its own code. A dismissal is never retried by
// the server, because an item whose outcome is unknown (unconfirmed) must be
// re-read, not dismissed again.
func (s *Server) handleForgeDismissAlerts(w http.ResponseWriter, r *http.Request) {
	var req dismissAlertsRequest
	token := strings.TrimSpace(r.Header.Get("X-Iterion-Run"))
	answer := func(status int, out dismissAlertsResponse) {
		if status >= 500 {
			writeJSONStatus(w, status, map[string]any{"error_code": out.Code, "error": out.Reason, "retryable": false})
			return
		}
		writeJSONStatus(w, status, out)
	}
	refuse := func(status int, code, reason string) {
		s.logWarn("forge security alerts: dismissal by run %q on %q refused (%s): %s", req.RunID, req.Repo, code, reason)
		answer(status, dismissAlertsResponse{Code: code, Reason: reason, Repo: req.Repo})
	}
	if token == "" || s.forgePublishTokens == nil {
		_, ref := s.authorizeSecurityAlertsCall(r, token, "", "", publishCapSecurityAlertsDismiss)
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		refuse(http.StatusBadRequest, alertsRefusedBadRequest,
			"invalid request body (want {run_id, repo, dismissals: [{source, number, reason, expected_severity, note?}]}): "+err.Error())
		return
	}
	req.RunID, req.Repo = strings.TrimSpace(req.RunID), strings.TrimSpace(req.Repo)
	call, ref := s.authorizeSecurityAlertsCall(r, token, req.RunID, req.Repo, publishCapSecurityAlertsDismiss)
	if ref != nil {
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	if len(req.Dismissals) == 0 {
		refuse(http.StatusBadRequest, alertsRefusedBadRequest, "dismissals is empty")
		return
	}
	if len(req.Dismissals) > maxDismissItemsPerCall {
		refuse(http.StatusBadRequest, dismissRefusedTooMany, fmt.Sprintf("%d dismissals in one call; at most %d", len(req.Dismissals), maxDismissItemsPerCall))
		return
	}
	// The authority: the schedule row that launched this run, read now.
	limit, mref := s.dismissalAuthority(r.Context(), call)
	if mref != nil {
		refuse(mref.status, mref.code, mref.reason)
		return
	}

	out := dismissAlertsResponse{Repo: call.grant.Repo, Mode: securityAlertsModeEnforce, Cap: limit}
	clients := map[forge.SecurityAlertSource]forge.SecurityAlertClient{}
	for _, item := range req.Dismissals {
		res := s.dismissOneAlert(r.Context(), call, item, limit, clients)
		out.Results = append(out.Results, res)
	}
	answer(http.StatusOK, out)
}

// dismissalAuthority reads the dismissal's authority: the schedule row the
// grant was minted for (scheduleRowOf), pinned to mode=enforce now. It
// answers the per-grant cap the row sets.
func (s *Server) dismissalAuthority(ctx context.Context, call securityAlertsCall) (int, *securityAlertsRefusal) {
	row, ref := s.scheduleRowOf(ctx, call, dismissRefusedNotEnforce, alertsUnavailable)
	if ref != nil {
		return 0, ref
	}
	g := call.grant
	if mode := strings.TrimSpace(row.Vars[securityAlertsModeVar]); mode != securityAlertsModeEnforce {
		return 0, &securityAlertsRefusal{status: http.StatusForbidden, code: dismissRefusedNotEnforce, reason: fmt.Sprintf(
			"schedule row %s pins %s=%q: dismissals are proposed, not made, until a team admin sets %s=%s on the row",
			g.ScheduleID, securityAlertsModeVar, mode, securityAlertsModeVar, securityAlertsModeEnforce)}
	}
	return rowCap(row, securityAlertsMaxDismissalsVar, defaultMaxDismissals, dismissRefusedCapInvalid)
}

// scheduleRowOf reads, now, the schedule row a schedule grant was minted
// for. The row must be the one that launched the run, still bound to the
// grant's team, integration and bot, and enabled. Every other answer refuses
// with refusedCode (403), or unavailableCode (503) when the store cannot
// answer. It is the authority every schedule-grant gesture re-reads at the
// call, never a value frozen at the tick.
func (s *Server) scheduleRowOf(ctx context.Context, call securityAlertsCall, refusedCode, unavailableCode string) (cloudsched.ScheduledBot, *securityAlertsRefusal) {
	refuse := func(reason string) (cloudsched.ScheduledBot, *securityAlertsRefusal) {
		return cloudsched.ScheduledBot{}, &securityAlertsRefusal{status: http.StatusForbidden, code: refusedCode, reason: reason}
	}
	g := call.grant
	if g.ScheduleID == "" {
		return refuse("the grant names no schedule row: only a repo-bound schedule's run may act through it, under its row")
	}
	if call.run.Source == nil || call.run.Source.ScheduleID != g.ScheduleID {
		return refuse("run " + call.run.ID + " was not launched by the schedule row the grant was minted for")
	}
	if s.cfg.ScheduledBots == nil {
		return cloudsched.ScheduledBot{}, &securityAlertsRefusal{status: http.StatusServiceUnavailable, code: unavailableCode, reason: "no schedule store is wired, so the schedule row cannot be read"}
	}
	row, err := s.cfg.ScheduledBots.Get(store.WithoutTenantFilter(ctx), g.ScheduleID)
	switch {
	case errors.Is(err, cloudsched.ErrNotFound):
		return refuse("schedule row " + g.ScheduleID + " no longer exists: its pins went with it")
	case err != nil:
		return cloudsched.ScheduledBot{}, &securityAlertsRefusal{status: http.StatusServiceUnavailable, code: unavailableCode, reason: "schedule row " + g.ScheduleID + " could not be read: " + err.Error()}
	}
	if row.TenantID != g.TeamID || row.RepoIntegrationID != g.RepoIntegrationID || strings.TrimSpace(row.BotID) != g.Bot {
		return refuse("schedule row " + g.ScheduleID + " is no longer this grant's (its team, integration or bot changed)")
	}
	if row.Disabled {
		return refuse("schedule row " + g.ScheduleID + " is disabled")
	}
	return row, nil
}

// rowCap reads a non-negative integer cap from a schedule row's var name,
// def when the row sets none; an invalid value refuses with invalidCode.
func rowCap(row cloudsched.ScheduledBot, name string, def int, invalidCode string) (int, *securityAlertsRefusal) {
	raw := strings.TrimSpace(row.Vars[name])
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, &securityAlertsRefusal{status: http.StatusForbidden, code: invalidCode,
			reason: fmt.Sprintf("schedule row %s pins %s=%q, not a non-negative integer", row.ID, name, raw)}
	}
	return n, nil
}

// dismissOneAlert decides and, when admitted, makes one dismissal. Its
// order: the server's reason policy; the claim on the grant (repeat, cap),
// recorded before the forge is asked; the re-read of the alert (open, a
// security severity that is known, not critical, and the one the bot read);
// then the dismissal, audited before and after.
func (s *Server) dismissOneAlert(ctx context.Context, call securityAlertsCall, item dismissAlertItem, limit int, clients map[forge.SecurityAlertSource]forge.SecurityAlertClient) dismissAlertResult {
	source := forge.SecurityAlertSource(strings.TrimSpace(item.Source))
	res := dismissAlertResult{Source: string(source), Number: item.Number}
	// claimed is true once the claim is recorded. A refusal decided after it
	// (every refuse below the claim, all before the PATCH) releases the claim:
	// nothing reached the forge, so the item may be retried (after a
	// re-triage, a transient failure) and does not count against the cap. The
	// PATCH's own outcome never goes through refuse, so an attempted dismissal
	// keeps its claim: an unconfirmed one must never be retried through the
	// same grant.
	claimed := false
	refuse := func(code, reason string) dismissAlertResult {
		if claimed {
			if err := s.releaseAlertDismissal(call.token, source, item.Number); err != nil {
				// The refusal stands, but the item now answers repeat through
				// this grant: the answer says so instead of a retriable code.
				code, reason = dismissItemClaimUnreleased, fmt.Sprintf("%s (%s); the claim could not be released (%v), so this item answers %s through this grant",
					reason, code, err, dismissItemRepeat)
			}
		}
		res.Code, res.Reason = code, reason
		s.logWarn("forge security alerts: run %s: %s #%d on %s not dismissed (%s): %s", call.run.ID, source, item.Number, call.grant.Repo, code, reason)
		return res
	}
	if !source.Valid() || item.Number <= 0 {
		return refuse(alertsRefusedBadRequest, "an item needs a source (code_scanning or dependabot) and a positive number")
	}
	if !slices.Contains(dismissAlertPolicy[source], item.Reason) {
		return refuse(dismissItemReasonRefused, fmt.Sprintf("reason %q is not one the server dismisses %s alerts with (%s): a reason that accepts or defers a risk is a product decision, escalated to a person",
			item.Reason, source, strings.Join(dismissAlertPolicy[source], ", ")))
	}
	if code, reason := s.claimAlertDismissal(call.token, call.run.ID, source, item.Number, limit); code != "" {
		return refuse(code, reason)
	}
	claimed = true
	client, ok := clients[source]
	if !ok {
		c, err := s.securityAlertClientFor(ctx, call.conn, call.grant.Repo, forgegithub.SecurityAlertDismissInstallationPermissions(source))
		if err != nil {
			_, code, reason := securityAlertsMintFailure(err)
			return refuse(code, reason)
		}
		clients[source], client = c, c
	}
	current, err := client.GetSecurityAlert(ctx, call.grant.Repo, source, item.Number)
	if err != nil {
		_, code, reason := securityAlertsReadFailure(err)
		return refuse(code, "the alert could not be re-read before dismissal: "+reason)
	}
	res.Severity, res.HTMLURL = current.SecuritySeverity, current.HTMLURL
	switch {
	case current.State != forge.AlertStateOpen:
		return refuse(dismissItemNotOpen, fmt.Sprintf("the alert is %s, not open", current.State))
	case current.SecuritySeverity == forge.SeverityUnknown:
		return refuse(dismissItemSeverityUnknown, "the alert carries no security severity: what the server cannot rate, it does not hide (escalate it)")
	case current.SecuritySeverity == forge.SeverityCritical:
		return refuse(dismissItemCritical, "the alert is critical: a critical alert is never dismissed by a bot (escalate it)")
	case current.SecuritySeverity != forge.NormalizeSecuritySeverity(item.ExpectedSeverity):
		return refuse(dismissItemSeverityChanged, fmt.Sprintf("the alert is %s now, the bot judged it %q: re-triage it", current.SecuritySeverity, item.ExpectedSeverity))
	}
	comment := s.dismissComment(call, item.Note)
	meta := map[string]any{
		"repo": call.grant.Repo, "source": string(source), "number": item.Number, "reason": item.Reason,
		"severity": current.SecuritySeverity, "bot": call.grant.Bot, "schedule": call.grant.ScheduleID,
	}
	s.auditSystem(call.grant.TeamID, auditActorSecurityAlerts, auditActionSecurityAlertAttempt, "run", call.run.ID, meta)
	// From here on the result is written directly, never through refuse: the
	// PATCH is attempted, so the claim stays whatever the forge answers.
	_, derr := client.DismissSecurityAlert(ctx, call.grant.Repo, forge.AlertDismissal{Source: source, Number: item.Number, Reason: item.Reason, Comment: comment})
	switch {
	case derr == nil:
		res.Dismissed = true
	case errors.Is(derr, forge.ErrAlertNotDismissed):
		res.Code, res.Reason = dismissItemRefusedByForge, derr.Error()
	default:
		res.Code, res.Reason = dismissItemUnconfirmed, "the forge did not confirm the dismissal, so whether the alert is dismissed is unknown; re-read it: "+derr.Error()
	}
	after := map[string]any{}
	for k, v := range meta {
		after[k] = v
	}
	after["dismissed"], after["code"] = res.Dismissed, res.Code
	s.auditSystem(call.grant.TeamID, auditActorSecurityAlerts, auditActionSecurityAlertDismiss, "run", call.run.ID, after)
	if res.Dismissed {
		s.infof("forge security alerts: run %s dismissed %s #%d on %s (%s)", call.run.ID, source, item.Number, call.grant.Repo, item.Reason)
	} else {
		s.logWarn("forge security alerts: run %s: %s #%d on %s: %s: %s", call.run.ID, source, item.Number, call.grant.Repo, res.Code, res.Reason)
	}
	return res
}

// dismissComment is the comment the server writes on a dismissed alert: who
// dismissed it (the bot and its run), then the bot's note, cleaned and
// capped, within the forge's limit.
func (s *Server) dismissComment(call securityAlertsCall, note string) string {
	bot := call.grant.Bot
	if bot == "" {
		bot = securityAlertsAuditActorFallback
	}
	head := "Dismissed by iterion bot " + bot
	if u := gateRunURL(strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/"), call.run.ID); u != "" {
		head += " (run " + u + ")"
	} else {
		head += " (run " + call.run.ID + ")"
	}
	note = cleanDismissNote(note)
	comment := head
	if note != "" {
		comment += ": " + note
	}
	if utf8.RuneCountInString(comment) > forge.MaxDismissCommentLen {
		r := []rune(comment)
		comment = string(r[:forge.MaxDismissCommentLen-1]) + "…"
	}
	return comment
}

// cleanDismissNote keeps a bot's note printable and short: control
// characters (newlines included) become spaces, runs of spaces collapse,
// and the note is capped at maxDismissNoteLen.
func cleanDismissNote(note string) string {
	var b strings.Builder
	space := false
	for _, r := range note {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		b.WriteRune(r)
		space = false
	}
	out := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(out) > maxDismissNoteLen {
		r := []rune(out)
		out = string(r[:maxDismissNoteLen-1]) + "…"
	}
	return out
}

// claimAlertDismissal records one dismissal on the grant, atomically under
// the grant store's update, before the forge is asked. An alert already
// claimed through this grant is a repeat, and a grant at its cap claims
// nothing more. A refusal decided before the PATCH releases the claim
// (releaseAlertDismissal). Once the PATCH is attempted the claim stays,
// whatever the forge answers: an unconfirmed dismissal must not be retried
// through the same grant.
func (s *Server) claimAlertDismissal(token, runID string, source forge.SecurityAlertSource, number, limit int) (code, reason string) {
	found, err := s.forgePublishTokens.update(token, func(g *ForgePublishGrant) {
		// Reset on every call: the Valkey update re-runs fn when the grant
		// changed under it.
		code, reason = "", ""
		for _, d := range g.AlertDismissals {
			if d.Source == string(source) && d.Number == number {
				code, reason = dismissItemRepeat, fmt.Sprintf("%s #%d was already claimed for dismissal through this grant, by run %s at %s", source, number, d.RunID, d.At.Format(time.RFC3339))
				return
			}
		}
		if len(g.AlertDismissals) >= limit {
			code, reason = dismissItemCapReached, fmt.Sprintf("this grant reached its cap of %d dismissals (the schedule row's %s)", limit, securityAlertsMaxDismissalsVar)
			return
		}
		g.AlertDismissals = append(g.AlertDismissals, grantAlertDismissal{Source: string(source), Number: number, RunID: runID, At: time.Now().UTC()})
	})
	switch {
	case err != nil:
		return alertsUnavailable, "the dismissal claim could not be recorded on the grant: " + err.Error()
	case !found:
		return alertsRefusedUnknownGrant, "the grant expired or was revoked"
	}
	return code, reason
}

// releaseAlertDismissal drops the claim this grant holds on (source,
// number), for a dismissal refused before the forge was asked. A release the
// store cannot record leaves the claim in place: the item then answers repeat
// through this grant, so the error goes back to the caller, which says so.
func (s *Server) releaseAlertDismissal(token string, source forge.SecurityAlertSource, number int) error {
	_, err := s.forgePublishTokens.update(token, func(g *ForgePublishGrant) {
		g.AlertDismissals = slices.DeleteFunc(g.AlertDismissals, func(d grantAlertDismissal) bool {
			return d.Source == string(source) && d.Number == number
		})
	})
	if err != nil {
		s.logWarn("forge security alerts: the claim on %s #%d could not be released, it keeps its cap slot: %v", source, number, err)
	}
	return err
}

// securityAlertClientFor resolves the security-alert capability for
// (conn, repo), backed by a GitHub App installation token minted for this
// one call with perms, narrowed to the one repository. Tests swap the
// minting through forgeSecurityAlertsTokenMinter.
func (s *Server) securityAlertClientFor(ctx context.Context, conn forge.Connection, repo string, perms map[string]string) (forge.SecurityAlertClient, error) {
	if err := securityAlertsSupported(conn); err != nil {
		return nil, err
	}
	tok, err := s.mintSecurityAlertsToken(ctx, conn, repo, perms)
	if err != nil {
		return nil, err
	}
	return &forgegithub.AdminClient{
		HTTP:    forge.InstallationClient(s.forgeHTTPClient(), conn.InstallationID),
		APIBase: forgegithub.APIBaseFor(conn.BaseURL()),
		Token:   tok,
	}, nil
}

// mintSecurityAlertsToken mints the per-call token: perms, narrowed to the
// one repository. An installation known to lack them (the stored grant, then
// the live one, re-read: securityAlertsGranted) fails before the mint with the
// remedy named.
func (s *Server) mintSecurityAlertsToken(ctx context.Context, conn forge.Connection, repo string, perms map[string]string) (string, error) {
	if len(perms) == 0 {
		return "", errors.New("forge security alerts: no permission set to mint")
	}
	if err := s.securityAlertsGranted(ctx, conn, perms); err != nil {
		return "", err
	}
	name := shortRepoName(repo)
	if name == "" {
		return "", fmt.Errorf("forge security alerts: %q names no repository", repo)
	}
	cfg, _, err := s.githubAppConfigForConnection(ctx, conn)
	if err != nil {
		return "", err
	}
	tok, _, err := forgegithub.MintInstallationToken(ctx, s.forgeHTTPClient(),
		forgegithub.APIBaseFor(conn.BaseURL()), cfg, conn.InstallationID, time.Now().UTC(),
		&forgegithub.InstallationTokenOptions{Repositories: []string{name}, Permissions: perms})
	return tok, err
}

// securityAlertsGranted is the strict pre-mint check of an alert token: the
// installation must be KNOWN to grant every permission of perms at its level
// or above. The stored grant answers when it holds. Otherwise the live grant
// is re-read and synced onto the connection. Unlike installationGrants (and
// Senti's MissingSecurityPermissions, whose contract stays), an unknown
// grant set is a refusal here: a dismissal is not attempted on a hope.
func (s *Server) securityAlertsGranted(ctx context.Context, conn forge.Connection, perms map[string]string) error {
	if securityPermsHeld(conn.GrantedPermissions, perms) {
		return nil
	}
	cfg, _, err := s.githubAppConfigForConnection(ctx, conn)
	if err != nil {
		return err
	}
	inst, err := forgegithub.InstallationInfo(ctx, s.forgeHTTPClient(),
		forgegithub.APIBaseFor(conn.BaseURL()), cfg, conn.InstallationID, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("forge security alerts: the installation's live grant could not be read, and an unread grant is not a grant: %w", err)
	}
	s.syncGrantedPermissions(ctx, conn, inst.Permissions, inst.Login)
	if len(inst.Permissions) == 0 {
		return fmt.Errorf("%w: the installation of connection %s reports no permissions, so the security-alert grant is unknown: approve 'Code scanning alerts' and 'Dependabot alerts' on the installation, then retry (docs/forge-security-alerts.md)", forge.ErrPermissionsNotGranted, conn.ID)
	}
	if !securityPermsHeld(inst.Permissions, perms) {
		org := conn.InstallationAccount
		if org == "" {
			org = conn.AccountLogin
		}
		return fmt.Errorf("%w: the installation for %q grants %s, short of %s (its live grant was re-read): add 'Code scanning alerts' and 'Dependabot alerts' at the needed level on the GitHub App, have an org admin approve the pending request, then retry (docs/forge-security-alerts.md)",
			forge.ErrPermissionsNotGranted, org, describePerms(inst.Permissions, perms), describePerms(perms, perms))
	}
	return nil
}

// securityPermsHeld reports whether granted holds every permission of need
// at its level or above (write covers read).
func securityPermsHeld(granted, need map[string]string) bool {
	for name, level := range need {
		if permRank(granted[name]) < permRank(level) {
			return false
		}
	}
	return true
}

func permRank(level string) int {
	switch level {
	case "admin":
		return 3
	case "write":
		return 2
	case "read":
		return 1
	default:
		return 0
	}
}

// describePerms spells the levels set holds for the names of need, sorted,
// for a refusal ("security_events:read, vulnerability_alerts:none").
func describePerms(set, need map[string]string) string {
	names := make([]string, 0, len(need))
	for name := range need {
		names = append(names, name)
	}
	slices.Sort(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		level := set[name]
		if level == "" {
			level = "none"
		}
		parts = append(parts, name+":"+level)
	}
	return strings.Join(parts, ", ")
}

func intPtr(n int) *int { return &n }
