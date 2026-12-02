package forge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Security alerts: read what a repository's own scanners already published
// (code scanning, dependency alerts), and dismiss one of them. ADR-177's
// posture bot consumes these instead of re-scanning.
//
// Like WorkflowDispatcher, the server never discovers this capability on a
// connection's client, because that client holds the connection's runtime
// credential, and alerts are never read or dismissed with it. The server
// builds the implementation per provider, with a credential minted for the
// one call and narrowed to the one repository and the one permission
// (pkg/server securityAlertClientFor). Every other connection gets a typed
// ErrSecurityAlertsUnsupported, never a silent empty list. A provider that
// gains alert reads (GitLab's vulnerability report is the next variant)
// implements this interface on its client and brings its per-call
// credential with it.
// ---------------------------------------------------------------------------

// SecurityAlertSource names the producer family an alert comes from. The
// two families are separate APIs with separate permissions, states and
// dismissal reasons, so an alert's identity is (source, number), never the
// number alone.
type SecurityAlertSource string

const (
	// AlertSourceCodeScanning is a code-scanning alert: a SARIF result a CI
	// tool uploaded (govulncheck, Trivy, CodeQL…).
	AlertSourceCodeScanning SecurityAlertSource = "code_scanning"
	// AlertSourceDependabot is a dependency alert the forge raised from
	// the repository's manifests and its advisory database.
	AlertSourceDependabot SecurityAlertSource = "dependabot"
)

// Valid reports whether s is a source this package knows.
func (s SecurityAlertSource) Valid() bool {
	return s == AlertSourceCodeScanning || s == AlertSourceDependabot
}

// The normalized alert states. A provider state with no equivalent is kept
// verbatim, never folded into one of these: a reader that cannot tell
// "fixed" from "gone for another reason" would report a resolution that did
// not happen.
const (
	AlertStateOpen      = "open"
	AlertStateFixed     = "fixed"
	AlertStateDismissed = "dismissed"
	// AlertStateAutoDismissed is a dependency alert the forge's own rules
	// dismissed (Dependabot auto-triage), not a person.
	AlertStateAutoDismissed = "auto_dismissed"
)

// The normalized security severities. SeverityUnknown ("") is a real
// answer, meaning the producer published none. It is never defaulted to
// another level, because a guard that reads "unknown" as "low" would
// dismiss what it cannot judge.
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
	SeverityUnknown  = ""
)

// NormalizeSecuritySeverity maps a provider's security-severity spelling
// onto the normalized set. GraphQL and some advisories say "moderate" for
// medium. Anything else, including an empty value, is SeverityUnknown.
func NormalizeSecuritySeverity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical":
		return SeverityCritical
	case "high":
		return SeverityHigh
	case "medium", "moderate":
		return SeverityMedium
	case "low":
		return SeverityLow
	default:
		return SeverityUnknown
	}
}

// SecurityAlert is one alert, normalized across producers.
type SecurityAlert struct {
	Source SecurityAlertSource `json:"source"`
	Number int                 `json:"number"`
	State  string              `json:"state"`
	// SecuritySeverity is the alert's SECURITY severity (normalized), never
	// the rule's lint level. A code-scanning rule's `severity` (error,
	// warning, note) is not a security rating, and reading it would miss a
	// critical (F18 of the plan review). Empty when the producer published
	// none (SeverityUnknown).
	SecuritySeverity string `json:"security_severity"`
	// Tool and Category name the scanning channel for a code-scanning alert
	// (e.g. "Trivy", "trivy-image-server"). Empty for a dependency alert.
	Tool     string `json:"tool,omitempty"`
	Category string `json:"category,omitempty"`
	// Ref is the git ref the alert's most recent instance was found on.
	Ref string `json:"ref,omitempty"`
	// RuleID / RuleDescription / Summary describe what was found. They are
	// the scanner's or the advisory's words. Readers treat them as
	// untrusted input.
	RuleID          string `json:"rule_id,omitempty"`
	RuleDescription string `json:"rule_description,omitempty"`
	Summary         string `json:"summary,omitempty"`
	// AdvisoryIDs are the advisory identifiers (GHSA, CVE) of a dependency
	// alert, or the CVE a code-scanning rule names, when one does.
	AdvisoryIDs []string `json:"advisory_ids,omitempty"`
	// Location is where a code-scanning alert's most recent instance is.
	Location *AlertLocation `json:"location,omitempty"`
	// Package is the dependency a dependency alert concerns.
	Package *AlertPackage `json:"package,omitempty"`
	// HTMLURL is the alert's page on the forge.
	HTMLURL   string    `json:"html_url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// FixedAt / DismissedAt are set when the alert left the open state that
	// way. DismissedReason is the provider's reason verbatim.
	FixedAt          *time.Time `json:"fixed_at,omitempty"`
	DismissedAt      *time.Time `json:"dismissed_at,omitempty"`
	DismissedReason  string     `json:"dismissed_reason,omitempty"`
	DismissedComment string     `json:"dismissed_comment,omitempty"`
}

// AlertLocation is a code-scanning alert's position.
type AlertLocation struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
}

// AlertPackage is the dependency a dependency alert concerns.
type AlertPackage struct {
	Ecosystem    string `json:"ecosystem"`
	Name         string `json:"name"`
	ManifestPath string `json:"manifest_path,omitempty"`
	// Scope is "runtime" or "development" when the forge knows it.
	Scope string `json:"scope,omitempty"`
	// VulnerableRange is the affected version range, as the advisory spells it.
	VulnerableRange string `json:"vulnerable_range,omitempty"`
	// FirstPatched is the first version that fixes it; empty when no fix is
	// published.
	FirstPatched string `json:"first_patched,omitempty"`
}

// SecurityAnalysis is one upload a scanning channel published: the
// evidence that a channel is alive, and how fresh its view of a ref is.
type SecurityAnalysis struct {
	Tool      string    `json:"tool"`
	Category  string    `json:"category,omitempty"`
	Ref       string    `json:"ref"`
	CommitSHA string    `json:"commit_sha,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// Error is the forge's own error for an upload it could not process,
	// verbatim. A channel whose uploads all error is not alive.
	Error string `json:"error,omitempty"`
}

// AlertQuery selects the alerts to list.
type AlertQuery struct {
	Source SecurityAlertSource
	// States filters on the normalized states. Empty means open only.
	States []string
	// Ref is the branch whose alerts are read (code scanning only; a
	// dependency alert is always the default branch's). Empty means the
	// repository's default branch, read from the forge, never guessed.
	Ref string
	// UpdatedSince stops the walk at the first alert last updated before it
	// (the list is read newest-updated first). Zero means no cursor: every
	// alert in the selected states is read.
	UpdatedSince time.Time
	// MaxPages bounds the walk. A list longer than the bound is
	// ErrIncompleteRead, never a silent truncation. Zero means
	// DefaultAlertMaxPages.
	MaxPages int
}

// AnalysisQuery selects the analyses to list: the uploads on Ref created at
// or after CreatedSince, newest first.
type AnalysisQuery struct {
	Ref          string
	CreatedSince time.Time
	MaxPages     int
}

// DefaultAlertMaxPages bounds an alert or analysis walk when the query names
// no bound: 50 pages of 100. A caller with a larger backlog raises MaxPages
// up to MaxAlertPages, or narrows the walk with a cursor.
const DefaultAlertMaxPages = 50

// MaxAlertPages is the ceiling on MaxPages. Each page is one forge call
// billed to the installation's shared rate limit, so one run cannot spend
// it all on a single list.
const MaxAlertPages = 500

// AlertDismissal is one dismissal to make.
type AlertDismissal struct {
	Source SecurityAlertSource
	Number int
	// Reason is the provider's own reason value (ValidDismissReason).
	Reason string
	// Comment is recorded on the alert, as the forge's limit allows
	// (MaxDismissCommentLen).
	Comment string
}

// MaxDismissCommentLen is the forge's limit on a dismissal comment (GitHub
// refuses a longer one for both alert families).
const MaxDismissCommentLen = 280

// SecurityAlertClient reads and dismisses one repository's security alerts.
// repo is "owner/name".
//
// A read is complete or it fails: a page the forge did not serve, a
// pagination link off the forge's host, or a walk past its bound is
// ErrIncompleteRead, never a partial list. A posture reader takes an absent
// alert for a resolved one, so a partial read would report resolutions that
// did not happen.
//
// A dismissal the forge refused wraps ErrAlertNotDismissed: the alert
// is unchanged. Any other error (no answer, a 5xx) leaves the outcome
// unknown, and the caller must re-read the alert before saying anything
// about it.
//
// GetSecurityAlert reads one alert of the default branch: a code-scanning
// alert with no instance on it is ErrAlertNotOnDefaultBranch, decided on the
// alert's instance list, never on its most recent instance's ref (an alert
// present on the default branch may have last been seen on a pull request).
type SecurityAlertClient interface {
	ListSecurityAlerts(ctx context.Context, repo string, q AlertQuery) ([]SecurityAlert, error)
	GetSecurityAlert(ctx context.Context, repo string, source SecurityAlertSource, number int) (SecurityAlert, error)
	ListSecurityAnalyses(ctx context.Context, repo string, q AnalysisQuery) ([]SecurityAnalysis, error)
	DismissSecurityAlert(ctx context.Context, repo string, d AlertDismissal) (SecurityAlert, error)
}

// ErrSecurityAlertsUnsupported marks a connection with no security-alert
// path in iterion: another provider, or a GitHub connection that is not a
// GitHub App (the only kind a narrow per-call token is minted from).
var ErrSecurityAlertsUnsupported = errors.New("forge: security alerts are not supported on this connection")

// ErrIncompleteRead marks a list the forge did not serve whole. The
// caller keeps its last complete view and treats nothing as resolved.
var ErrIncompleteRead = errors.New("forge: incomplete read")

// ErrAlertNotDismissed marks a dismissal the forge answered with a refusal,
// or one never sent because the request was malformed: the alert is
// unchanged.
var ErrAlertNotDismissed = errors.New("forge: alert not dismissed")

// ErrAlertNotOnDefaultBranch marks a code-scanning alert with no instance
// on the repository's default branch: one only a pull request's or another
// branch's analysis found. A posture reader serves the default branch only
// (ADR-177 §2), and a dismissal is matched by fingerprint, so dismissing it
// would also hide it once its branch merged.
var ErrAlertNotOnDefaultBranch = errors.New("forge: alert has no instance on the default branch")

// ErrAlertsNotEnabled marks a repository where the producer is not
// switched on (code scanning never set up, dependency alerts disabled). A
// posture reader reports it as a channel fact, not as a read error.
var ErrAlertsNotEnabled = errors.New("forge: security alerts are not enabled on this repository")

// The dismissal reasons each producer accepts, verbatim as its API spells
// them.
var (
	codeScanningDismissReasons = []string{"false positive", "won't fix", "used in tests"}
	dependabotDismissReasons   = []string{"fix_started", "inaccurate", "no_bandwidth", "not_used", "tolerable_risk"}
)

// ValidDismissReason reports whether reason is one the source's API
// accepts. Which of them a caller may USE is the caller's policy
// (pkg/server holds the posture bot's): this only says what the forge would
// take.
func ValidDismissReason(source SecurityAlertSource, reason string) bool {
	switch source {
	case AlertSourceCodeScanning:
		return slices.Contains(codeScanningDismissReasons, reason)
	case AlertSourceDependabot:
		return slices.Contains(dependabotDismissReasons, reason)
	default:
		return false
	}
}
