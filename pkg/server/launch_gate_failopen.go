package server

// The admission gate's fail-open arms (ADR-175 D5): each names a check the
// gate could not make because a store or the limiter errored, and that it
// passed (ADR-033); a later check may still refuse the launch. They are the
// arm label of iterion_launch_gate_fail_open_total; the registry creates
// every child at 0 from the list it restates (pkg/cloud/metrics), which a
// test pins to these.
//
// ADR-162 decision 5 closes, for an untrusted subject (a fork run), the arms
// that would admit it UNMETERED: team_read and org_read at admission,
// allow_run and team_ceiling refuse it instead, and a refusal is not
// counted. The other arms leave the launch metered, so they pass an
// untrusted subject too, and count it.
const (
	// gateFailOpenTeamRead: the team could not be read. At admission the
	// launch runs ungated — no suspend, quota, concurrency, rate or metering
	// check at all; at a webhook target's concurrency recheck, after
	// admission metered it, the recheck is skipped.
	gateFailOpenTeamRead = "team_read"
	// gateFailOpenOrgRead: the org could not be read — a store error, or a
	// team naming an org that no longer exists — so its suspend check and
	// its caps are skipped and the run is metered on the team's key with the
	// platform defaults.
	gateFailOpenOrgRead = "org_read"
	// gateFailOpenBudgetFloorRead: a check applied the budget-floor policy
	// while no read of it had landed on this replica, so it held no
	// reservation back or applied no repository quota (Server.applied).
	gateFailOpenBudgetFloorRead = "budget_floor_read"
	// gateFailOpenRepoUsage: the repository's monthly usage could not be
	// read, so its quota is unchecked.
	gateFailOpenRepoUsage = "repo_usage"
	// gateFailOpenActiveCount: the team's active runs could not be counted,
	// so its concurrency cap is unchecked.
	gateFailOpenActiveCount = "active_count"
	// gateFailOpenRateLimiter: the limiter behind the team's launch rate did
	// not answer, so the rate is unchecked.
	gateFailOpenRateLimiter = "rate_limiter"
	// gateFailOpenAllowRun: the monthly counter errored, so the launch is
	// neither checked against the monthly caps nor metered.
	gateFailOpenAllowRun = "allow_run"
	// gateFailOpenTeamCeiling: the team's monthly counter errored, so the
	// launch is neither checked against the team's ceilings nor counted on
	// the team; the org's caps still apply.
	gateFailOpenTeamCeiling = "team_ceiling"
)

// countGateFailOpen records one check a launch passed on an error. The log
// line stays with each arm, which knows what it skipped.
func (s *Server) countGateFailOpen(arm string) {
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.LaunchGateFailOpenTotal.WithLabelValues(arm).Inc()
	}
}
