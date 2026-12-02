// Package orgusage meters per-org (tenant) monthly run launches and
// LLM spend, and enforces the launch-time caps. It is the billing
// source of truth in cloud mode: Prometheus counters stay global (no
// tenant labels — cardinality discipline), while these Mongo-backed
// counters answer "how much did this org consume this month".
//
// The shape deliberately mirrors pkg/webhooks' Counter (same CAS
// strategy, same month-bucketed document ids) so operators reasoning
// about one quota system can reason about the other.
package orgusage

import (
	"context"
	"math"
	"strings"
	"time"
)

// MonthlyUsage is the read view of one org's current-month counters.
type MonthlyUsage struct {
	// Month is the UTC bucket key, e.g. "2026-06".
	Month string `json:"month"`
	// Runs counts run launches accepted this month (REST + webhook +
	// resume all consume the same budget — a resume re-enters the
	// engine and spends like a launch).
	Runs int `json:"runs"`
	// CostUSD is the metered LLM spend accumulated by runners. Claw
	// (in-process) nodes are metered precisely; delegate backends
	// contribute the figure their CLI reported, or a token estimate
	// when it reports none (a subscription session bills nothing per
	// call). A node whose model the price table cannot price adds
	// nothing — treat this as a floor, not an exact invoice.
	CostUSD float64 `json:"cost_usd"`
	// InputTokens / OutputTokens are DIRECTIONAL — a split that was
	// actually observed. AggregateTokens holds what a CLI delegate
	// reported as one unsplittable total. Zero means "not observed",
	// never "none spent", and a true total is the sum of the three.
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	AggregateTokens int64 `json:"aggregate_tokens"`
}

// DenyReason qualifies an AllowRun refusal so the launch gate can map
// it onto the right stable denial token.
type DenyReason string

const (
	// DenyNone — the launch is allowed (and metered).
	DenyNone DenyReason = ""
	// DenyRuns — the monthly run quota is exhausted.
	DenyRuns DenyReason = "runs"
	// DenyCost — the month's accumulated LLM spend has reached the cap.
	DenyCost DenyReason = "cost"
)

// Counter is the per-org monthly metering + enforcement surface.
// Implementations: MongoCounter (production, atomic CAS) and
// MemoryCounter (tests/local). Keep semantics in lock-step.
type Counter interface {
	// AllowRun atomically increments the month's launched-run counter
	// and checks BOTH launch-time caps against the post-increment
	// document in one round trip: maxRuns on the run count and
	// maxCostMillis on the accumulated spend (each 0 = no cap; with no
	// caps the increment still happens — that is the metering). A
	// denied call rolls the increment back and reports which cap hit.
	// The cost check is a soft cap by nature (a run's future spend is
	// unknowable) — in-flight runs finish, new launches are denied.
	AllowRun(ctx context.Context, subject Subject, when time.Time, maxRuns int, maxCostMillis int64) (DenyReason, error)
	// AddSpend accumulates post-hoc LLM cost/token usage for the
	// month. Never gates — AllowRun enforces the cap pre-launch.
	AddSpend(ctx context.Context, subject Subject, when time.Time, costUSD float64, inputTokens, outputTokens, aggregateTokens int64) error
	// ReleaseRun undoes one AllowRun admission whose launch was
	// ultimately abandoned without any run being created (e.g. the
	// loser of two concurrent duplicate webhook deliveries). Decrements
	// the month's run counter; a missing month document is a no-op.
	ReleaseRun(ctx context.Context, subject Subject, when time.Time) error
	// Usage returns the month's counters for the org. A month with no
	// activity returns the zero value (Month still filled).
	Usage(ctx context.Context, subject Subject, when time.Time) (MonthlyUsage, error)
	// PurgeSubject deletes every month of one subject: the counter of a
	// team that no longer exists. Purging a subject with no document is
	// not an error.
	PurgeSubject(ctx context.Context, subject Subject) error
}

// RetentionDays bounds how long monthly usage documents are retained
// (Mongo TTL). 400 days keeps a full year of history plus margin for
// an annual billing cycle.
const RetentionDays = 400

// monthKey buckets a timestamp into its UTC month.
func monthKey(when time.Time) string { return when.UTC().Format("2006-01") }

// monthStart returns the first instant of the timestamp's UTC month —
// stored on each document so the TTL index can evict old months.
func monthStart(when time.Time) time.Time {
	u := when.UTC()
	return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// Subject is the metering identity a Counter buckets by month. It carries
// its own KIND, because this counter meters two unrelated things and a bare
// id cannot say which: an organisation's billing budget, and one external
// contributor's abuse bound on the fork review lane. Two kinds sharing an
// unqualified key would let a tenant whose id happens to equal a user id
// spend the other's budget.
//
// Build one with OrgSubject or ForkAuthorSubject — never by hand, and never
// by passing a bare id: usageKey only appends the month.
type Subject string

// OrgSubject is the billing budget of one organisation (or, for a
// pre-backfill row with no org, of one team). Its spelling is FROZEN: it
// reproduces the document id this package used before Subject existed, so
// every live monthly document keeps being found. A change here silently
// resets every org's quota to zero mid-month.
func OrgSubject(orgOrTeamID string) Subject { return Subject("org|" + orgOrTeamID) }

// ForkAuthorSubject is the per-contributor bound of the opt-in fork review
// lane: the budget spent reviewing outside contributions is the BASE org's,
// so it is metered per author as well as per org.
//
// Keyed on the forge's NUMERIC user id, not the login, and the caller is
// responsible for that: a login is renameable — free, instant and unlimited
// on GitHub — so a login-keyed bound resets itself on demand. The tenant is
// part of the identity because the same contributor on two base repos of two
// orgs spends two different budgets — and it must be the SAME id the org's
// own budget is metered on (the org id, team id only for a pre-backfill row),
// because pkg/cloud/orgsweep purges this collection by that second segment.
func ForkAuthorSubject(tenantID, provider, authorID string) Subject {
	// The separator is escaped in every segment: unescaped, ("", "|", "x")
	// and ("|", "", "x") build the SAME key, which merges two contributors'
	// budgets — one of them would spend the other's. Cross-kind confusion is
	// impossible by construction ("org|" can never prefix "forkauthor|"), but
	// within the kind all three segments are caller-supplied and only one of
	// them is a forge's numeric id. OrgSubject deliberately does NOT escape:
	// its spelling is frozen by live documents.
	//
	// The ESCAPE CHARACTER is escaped first, or the escaping is not
	// injective: with only "|" replaced, a segment holding the literal
	// "%7C" and one holding "|" produce the same key — the collision moves
	// rather than closes. Percent first, then the separator.
	return Subject("forkauthor|" + escapeSegment(tenantID) + "|" + escapeSegment(provider) + "|" + escapeSegment(authorID))
}

// TeamSubject is one team's share of its org's month (ADR-175 D2): the
// counter a team ceiling is checked against, charged beside the org's. It
// is composed from the team's OWN org link (identity.Team.OrgID, the value
// the queue message carries as OrgID), never from a read of the org
// document, so the gate, which charges runs, and the runner, which charges
// dollars, name the same document without either telling the other.
//
// ok is false when either id is empty: a team linked to no org meters its
// whole budget on OrgSubject(teamID), and has no ceiling under it.
//
// Both segments are escaped like ForkAuthorSubject's, and the org id comes
// second, so pkg/cloud/orgsweep's purge by org id reaches it.
func TeamSubject(orgID, teamID string) (subject Subject, ok bool) {
	if orgID == "" || teamID == "" {
		return "", false
	}
	return Subject("team|" + escapeSegment(orgID) + "|" + escapeSegment(teamID)), true
}

// escapeSegment makes a caller-supplied segment unable to forge a
// separator: the escape character first, then the separator, or a segment
// holding the literal "%7C" and one holding "|" would build the same key.
func escapeSegment(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "%", "%25"), "|", "%7C")
}

// usageKey is the document id for one subject-month.
func usageKey(subject Subject, when time.Time) string {
	return string(subject) + "|" + monthKey(when)
}

// CostToMillis converts a USD amount to integer thousandths so the
// Mongo $inc stays integral (float $inc would accumulate drift) and
// the launch gate can express Team.MonthlyCostCapUSD in the counter's
// native unit.
func CostToMillis(usd float64) int64 {
	if usd <= 0 {
		return 0
	}
	return int64(math.Round(usd * 1000))
}

// CostCapMillis converts a dollar CAP into the millidollars the counter
// enforces, and reports false when the conversion cannot carry it as a cap.
// AllowRun applies a cost cap only when maxCostMillis > 0, so CostToMillis of
// a value below half a millidollar (0) or past what int64 millidollars hold
// (+Inf, 1e300 — Go's float-to-int conversion is then implementation-defined,
// negative on amd64) reads as NO cap: an implicit "unbounded". NaN and
// non-positive values report false too. A setting whose positive value is a
// perimeter refuses what this refuses rather than open it in silence.
func CostCapMillis(usd float64) (int64, bool) {
	if !(usd > 0) {
		return 0, false
	}
	m := math.Round(usd * 1000)
	if m < 1 || m >= math.MaxInt64 {
		return 0, false
	}
	return int64(m), true
}

// millisToCost converts back for the read view.
func millisToCost(m int64) float64 { return float64(m) / 1000 }
