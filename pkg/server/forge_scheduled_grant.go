package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/forge"
	forgegithub "github.com/SocialGouv/iterion/pkg/forge/github"
	"github.com/SocialGouv/iterion/pkg/store"
)

// scheduledGrantCapabilities is THE map from a manifest to the capabilities
// a repo-bound schedule's grant may carry, sorted:
//
//   - actions at write: publishCapDispatchWorkflow;
//   - security_alerts at read or above: publishCapSecurityAlertsRead;
//   - security_alerts at write or above: publishCapSecurityAlertsDismiss too;
//   - forge.review_bots non-empty: publishCapReviewLaunch.
//
// The merge-gate scopes (approvals, merge, reviewers) mint nothing here: a
// schedule names no pull request to cast them on. A nil manifest mints none.
func scheduledGrantCapabilities(m *bundle.Manifest) []string {
	var caps []string
	if declaresWorkflowDispatch(m) {
		caps = append(caps, publishCapDispatchWorkflow)
	}
	if m != nil && m.Forge != nil {
		switch m.Forge.TokenScopes[bundle.ForgeScopeSecurityAlerts] {
		case "read":
			caps = append(caps, publishCapSecurityAlertsRead)
		case "write", "admin":
			caps = append(caps, publishCapSecurityAlertsRead, publishCapSecurityAlertsDismiss)
		}
		if len(m.Forge.ReviewBots) > 0 {
			caps = append(caps, publishCapReviewLaunch)
		}
	}
	slices.Sort(caps)
	return caps
}

// scheduledRunGrant mints the publish grant of a repo-bound schedule's run,
// for a bot whose manifest declares a schedule-lane capability
// (scheduledGrantCapabilities): the workflow dispatch, the security-alert
// read and dismissal. m is the manifest of the bundle the tick launches
// (launchBot.Manifest, the tier that supplied the source), never a second
// lookup: a team row that shadows a catalogue slug without declaring a scope
// gets nothing. Every other scheduled launch mints nothing, as before.
//
// The grant is bound to the schedule's integration (its team, connection
// and repository) and to the schedule row itself (ScheduleID,
// RepoIntegrationID: the dismissal endpoint re-reads the row's mode pin at
// every call). It carries only the capabilities above. A dispatch capability
// is bound to the one workflow file the row names (dispatchWorkflowVar).
// The grant is bound to no pull request (NoPullRequest): a schedule names
// none, so the review, the merge-gate commit status, the verdict gestures,
// the pull-request read, the delivery preflight and the server's gate repairs
// all refuse it, typed, before any forge call (pullRequestGrant).
// vars is never mutated: a copy carries the grant.
//
// What it does in the non-minting cases:
//   - A dispatch bot whose schedule names no integration, or whose row
//     names no workflow, launches without a grant: the bot answers
//     NO_WORKFLOW or its own typed code, and the log says why.
//   - A security-alert bot whose schedule names no integration is refused
//     typed (securityAdmissionError). So is one whose connection cannot
//     serve alerts or whose installation does not grant what the row's mode
//     needs, all before the run starts (securityAlertsAdmission), so the
//     tick records why on the schedule.
//   - The operator's kill switch (forge_publish_mutations set to anything
//     but "true", in the integration's launch policy read through
//     repoLaunchPolicy, or on the row) strips every mutating capability
//     and leaves the alert read standing. A grant left with no capability
//     is not minted.
func (s *Server) scheduledRunGrant(ctx context.Context, sb cloudsched.ScheduledBot, m *bundle.Manifest, vars map[string]string) (map[string]string, mintedGrant, error) {
	if s.forgePublishTokens == nil || s.forgeConnections == nil {
		return vars, "", nil
	}
	caps := scheduledGrantCapabilities(m)
	if len(caps) == 0 {
		return vars, "", nil
	}
	security := slices.Contains(caps, publishCapSecurityAlertsRead)
	if sb.RepoIntegrationID == "" {
		if security {
			return vars, "", &securityAdmissionError{Code: securityAdmissionNoIntegration,
				Reason: fmt.Sprintf("schedule %s (%s) declares the %s scope but pins no repo integration: alerts are read and dismissed for the integration's repository only",
					sb.ID, sb.BotID, bundle.ForgeScopeSecurityAlerts)}
		}
		s.logWarn("forge grant: schedule %s (%s) declares %v but pins no repo integration — no grant minted, the run can neither dispatch nor launch a review", sb.ID, sb.BotID, caps)
		return vars, "", nil
	}
	workflow := strings.TrimSpace(vars[dispatchWorkflowVar])
	if slices.Contains(caps, publishCapDispatchWorkflow) && workflow == "" {
		s.infof("forge dispatch: schedule %s (%s) names no %s var — no dispatch capability minted, the run ends NO_WORKFLOW", sb.ID, sb.BotID, dispatchWorkflowVar)
		caps = slices.DeleteFunc(caps, func(c string) bool { return c == publishCapDispatchWorkflow })
		if len(caps) == 0 {
			return vars, "", nil
		}
	}
	if s.forgeIntegrations == nil {
		return vars, "", fmt.Errorf("schedule %s pins repo integration %s but the forge layer is not wired", sb.ID, sb.RepoIntegrationID)
	}
	integ, err := s.forgeIntegrations.Get(store.WithoutTenantFilter(ctx), sb.RepoIntegrationID)
	if err != nil {
		return vars, "", fmt.Errorf("schedule %s: resolve repo integration %s for the run grant: %w", sb.ID, sb.RepoIntegrationID, err)
	}
	if integ.TenantID != sb.TenantID {
		return vars, "", fmt.Errorf("schedule %s: repo integration %s belongs to another tenant", sb.ID, sb.RepoIntegrationID)
	}
	conn, err := s.forgeConnections.Get(store.WithoutTenantFilter(ctx), integ.TenantID, integ.ConnectionID)
	if err != nil {
		return vars, "", fmt.Errorf("schedule %s: resolve forge connection %s for the run grant: %w", sb.ID, integ.ConnectionID, err)
	}
	policy := s.repoLaunchPolicy(ctx, integ, sb.BotID)
	for _, pin := range []string{policy[publishMutationKillSwitchVar], vars[publishMutationKillSwitchVar]} {
		if ks := strings.TrimSpace(pin); ks != "" && ks != "true" {
			kept := withoutMutatingCapabilities(caps)
			s.infof("forge grant: schedule %s on %s: capabilities %v stripped to %v by operator pin %s=%q",
				sb.ID, integ.RepoFullName, caps, kept, publishMutationKillSwitchVar, ks)
			caps = kept
			break
		}
	}
	if len(caps) == 0 {
		return vars, "", nil
	}
	if !slices.Contains(caps, publishCapDispatchWorkflow) {
		workflow = ""
	}
	if security {
		needWrite := slices.Contains(caps, publishCapSecurityAlertsDismiss) &&
			strings.TrimSpace(vars[securityAlertsModeVar]) == securityAlertsModeEnforce
		if err := s.securityAlertsAdmission(ctx, conn, integ.RepoFullName, needWrite); err != nil {
			return vars, "", err
		}
	}
	base := s.publicBaseURL(nil)
	if base == "" {
		return vars, "", fmt.Errorf("schedule %s: no public base URL (set PublicURL) — the endpoints the run calls cannot be named", sb.ID)
	}
	out := maps.Clone(vars)
	if out == nil {
		out = map[string]string{}
	}
	var reviewBots []string
	if slices.Contains(caps, publishCapReviewLaunch) {
		reviewBots = slices.Clone(m.Forge.ReviewBots)
	}
	return s.registerRunGrant(ForgePublishGrant{
		TeamID: sb.TenantID, Bot: strings.TrimSpace(sb.BotID), ConnectionID: conn.ID, Repo: integ.RepoFullName,
		Capabilities:      caps,
		DispatchWorkflow:  workflow,
		NoPullRequest:     true,
		ScheduleID:        sb.ID,
		RepoIntegrationID: sb.RepoIntegrationID,
		ReviewBots:        reviewBots,
	}, hostOfURL(conn.BaseURL()), out, base)
}

// The typed codes a security-alert admission refuses a tick with.
const (
	securityAdmissionNoIntegration = "security_alerts_no_integration"
	securityAdmissionUnsupported   = "security_alerts_unsupported"
	securityAdmissionPermission    = "security_alerts_permission_missing"
	securityAdmissionCredential    = "security_alerts_credential_unavailable"
)

// securityAdmissionError is a scheduled launch refused before the run starts
// because the security-alert surface could not serve it. The tick records it
// on the schedule, as it records a launch-gate denial.
type securityAdmissionError struct {
	Code   string
	Reason string
}

func (e *securityAdmissionError) Error() string {
	return "security alerts admission refused (" + e.Code + "): " + e.Reason
}

// securityAlertsAdmission decides, before a security-alert bot's run
// starts, that the surface can serve it: a connection the server reads
// alerts through, and an installation that grants what the run's mode
// needs (the read, plus both dismissal sets when the row pins enforce),
// proven by a real mint narrowed to the repository. The strict check
// refuses an unknown grant, a permission short of its level and a withdrawn
// one (securityAlertsGranted). A refusal is typed, never a run that fails
// with a 403 deep in a node.
func (s *Server) securityAlertsAdmission(ctx context.Context, conn forge.Connection, repo string, needWrite bool) error {
	if err := securityAlertsSupported(conn); err != nil {
		return &securityAdmissionError{Code: securityAdmissionUnsupported, Reason: err.Error()}
	}
	sets := []map[string]string{forgegithub.SecurityAlertsReadInstallationPermissions()}
	if needWrite {
		sets = append(sets,
			forgegithub.SecurityAlertDismissInstallationPermissions(forge.AlertSourceCodeScanning),
			forgegithub.SecurityAlertDismissInstallationPermissions(forge.AlertSourceDependabot))
	}
	for _, perms := range sets {
		if _, err := s.mintSecurityAlertsToken(ctx, conn, repo, perms); err != nil {
			code := securityAdmissionCredential
			if errors.Is(err, forge.ErrPermissionsNotGranted) {
				code = securityAdmissionPermission
			}
			return &securityAdmissionError{Code: code, Reason: err.Error()}
		}
	}
	return nil
}
