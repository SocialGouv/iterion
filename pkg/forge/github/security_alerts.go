package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/pkg/forge"
)

// The repository permissions GitHub gates the two alert families on.
// "Code scanning alerts" in the App's settings is security_events;
// "Dependabot alerts" is vulnerability_alerts.
const (
	PermissionSecurityEvents      = "security_events"
	PermissionVulnerabilityAlerts = "vulnerability_alerts"
)

// SecurityAlertsReadInstallationPermissions is the grant set minted for ONE
// security-alert read: both alert families at read, plus the metadata
// baseline, which also serves the default-branch read the walk is aimed with.
//
// Like the dispatch set, it is a separate opt-in profile and NEVER part of
// the runtime or management sets. The server mints it per call, narrowed to
// the one repository a publish grant names, and only for a bot whose
// manifest declares the security_alerts scope. The run's own forge token
// never carries it.
func SecurityAlertsReadInstallationPermissions() map[string]string {
	return map[string]string{
		PermissionSecurityEvents:      "read",
		PermissionVulnerabilityAlerts: "read",
		"metadata":                    "read",
	}
}

// SecurityAlertDismissInstallationPermissions is the grant set minted for ONE
// dismissal of an alert of source: that family's permission at write and
// nothing of the other one, plus the metadata baseline. An unknown source
// has no set (nil), so nothing can be minted for it.
func SecurityAlertDismissInstallationPermissions(source forge.SecurityAlertSource) map[string]string {
	switch source {
	case forge.AlertSourceCodeScanning:
		return map[string]string{PermissionSecurityEvents: "write", "metadata": "read"}
	case forge.AlertSourceDependabot:
		return map[string]string{PermissionVulnerabilityAlerts: "write", "metadata": "read"}
	default:
		return nil
	}
}

const alertsPerPage = 100

// ListSecurityAlerts lists one alert family of repo (forge.SecurityAlertClient),
// newest-updated first, walking GitHub's Link pagination to the end, or to
// q.UpdatedSince, or to the page bound.
//
// Code scanning: GET /repos/{repo}/code-scanning/alerts, one walk per
// requested state (the endpoint filters on one state), on q.Ref or the
// default branch as refs/heads/<branch>.
// Dependabot: GET /repos/{repo}/dependabot/alerts, one walk for all requested
// states (the endpoint takes a comma-separated list). It has no ref, because
// a dependency alert is always the default branch's.
func (c *AdminClient) ListSecurityAlerts(ctx context.Context, repo string, q forge.AlertQuery) ([]forge.SecurityAlert, error) {
	states := q.States
	if len(states) == 0 {
		states = []string{forge.AlertStateOpen}
	}
	maxPages, err := alertMaxPages(q.MaxPages)
	if err != nil {
		return nil, err
	}
	switch q.Source {
	case forge.AlertSourceCodeScanning:
		ref, err := c.alertRef(ctx, repo, q.Ref)
		if err != nil {
			return nil, err
		}
		var out []forge.SecurityAlert
		for _, state := range states {
			if !codeScanningState(state) {
				return nil, fmt.Errorf("github: code scanning has no %q state (want open, fixed or dismissed)", state)
			}
			path := "/repos/" + repo + "/code-scanning/alerts?" + url.Values{
				"state": {state}, "ref": {ref}, "sort": {"updated"}, "direction": {"desc"},
				"per_page": {strconv.Itoa(alertsPerPage)},
			}.Encode()
			err := walkPages(ctx, c, path, maxPages, "list code scanning alerts", PermissionSecurityEvents+":read",
				func(w codeScanningAlertWire) bool {
					a := w.normalize()
					if !q.UpdatedSince.IsZero() && a.UpdatedAt.Before(q.UpdatedSince) {
						return false
					}
					out = append(out, a)
					return true
				})
			if err != nil {
				return nil, err
			}
		}
		return out, nil
	case forge.AlertSourceDependabot:
		for _, state := range states {
			if !dependabotState(state) {
				return nil, fmt.Errorf("github: Dependabot has no %q state (want open, fixed, dismissed or auto_dismissed)", state)
			}
		}
		path := "/repos/" + repo + "/dependabot/alerts?" + url.Values{
			"state": {strings.Join(states, ",")}, "sort": {"updated"}, "direction": {"desc"},
			"per_page": {strconv.Itoa(alertsPerPage)},
		}.Encode()
		var out []forge.SecurityAlert
		err := walkPages(ctx, c, path, maxPages, "list Dependabot alerts", PermissionVulnerabilityAlerts+":read",
			func(w dependabotAlertWire) bool {
				a := w.normalize()
				if !q.UpdatedSince.IsZero() && a.UpdatedAt.Before(q.UpdatedSince) {
					return false
				}
				out = append(out, a)
				return true
			})
		if err != nil {
			return nil, err
		}
		return out, nil
	default:
		return nil, fmt.Errorf("github: unknown alert source %q", q.Source)
	}
}

// GetSecurityAlert reads one alert. An alert the forge does not show is a
// *forge.NotFoundError (errors.Is forge.ErrNotFound).
func (c *AdminClient) GetSecurityAlert(ctx context.Context, repo string, source forge.SecurityAlertSource, number int) (forge.SecurityAlert, error) {
	if number <= 0 {
		return forge.SecurityAlert{}, fmt.Errorf("github: alert number %d is not a positive integer", number)
	}
	switch source {
	case forge.AlertSourceCodeScanning:
		var w codeScanningAlertWire
		if err := c.getAlert(ctx, "/repos/"+repo+"/code-scanning/alerts/"+strconv.Itoa(number), "get code scanning alert", PermissionSecurityEvents+":read", &w); err != nil {
			return forge.SecurityAlert{}, err
		}
		if err := c.alertOnDefaultBranch(ctx, repo, number); err != nil {
			return forge.SecurityAlert{}, err
		}
		return w.normalize(), nil
	case forge.AlertSourceDependabot:
		var w dependabotAlertWire
		if err := c.getAlert(ctx, "/repos/"+repo+"/dependabot/alerts/"+strconv.Itoa(number), "get Dependabot alert", PermissionVulnerabilityAlerts+":read", &w); err != nil {
			return forge.SecurityAlert{}, err
		}
		return w.normalize(), nil
	default:
		return forge.SecurityAlert{}, fmt.Errorf("github: unknown alert source %q", source)
	}
}

// alertOnDefaultBranch checks a code-scanning alert has at least one
// instance on the default branch: GET
// /repos/{repo}/code-scanning/alerts/{n}/instances?ref=refs/heads/<default>.
// None is forge.ErrAlertNotOnDefaultBranch.
func (c *AdminClient) alertOnDefaultBranch(ctx context.Context, repo string, number int) error {
	ref, err := c.alertRef(ctx, repo, "")
	if err != nil {
		return err
	}
	var instances []struct {
		Ref string `json:"ref"`
	}
	path := "/repos/" + repo + "/code-scanning/alerts/" + strconv.Itoa(number) + "/instances?" + url.Values{"ref": {ref}, "per_page": {"1"}}.Encode()
	if err := c.getAlert(ctx, path, "list code scanning alert instances", PermissionSecurityEvents+":read", &instances); err != nil {
		return err
	}
	if len(instances) == 0 {
		return fmt.Errorf("%w: github: code scanning alert #%d of %s has no instance on %s", forge.ErrAlertNotOnDefaultBranch, number, repo, ref)
	}
	return nil
}

func (c *AdminClient) getAlert(ctx context.Context, path, op, need string, out any) error {
	code, errBody, err := c.doErr(ctx, http.MethodGet, path, nil, out)
	if err != nil && code == 0 {
		return fmt.Errorf("github: %s: %w", op, err)
	}
	if code/100 != 2 {
		return alertReadRefusal(op, code, errBody, err, need)
	}
	return nil
}

// ListSecurityAnalyses lists the code-scanning uploads on q.Ref (the default
// branch as refs/heads/<branch> when empty), newest first, down to
// q.CreatedSince. A repository where code scanning was never set up is
// forge.ErrAlertsNotEnabled. That is a channel fact, not an empty list.
func (c *AdminClient) ListSecurityAnalyses(ctx context.Context, repo string, q forge.AnalysisQuery) ([]forge.SecurityAnalysis, error) {
	if q.CreatedSince.IsZero() {
		return nil, errors.New("github: an analysis walk needs a CreatedSince bound (the upload history of a busy repository has no end)")
	}
	maxPages, err := alertMaxPages(q.MaxPages)
	if err != nil {
		return nil, err
	}
	ref, err := c.alertRef(ctx, repo, q.Ref)
	if err != nil {
		return nil, err
	}
	path := "/repos/" + repo + "/code-scanning/analyses?" + url.Values{
		"ref": {ref}, "sort": {"created"}, "direction": {"desc"},
		"per_page": {strconv.Itoa(alertsPerPage)},
	}.Encode()
	var out []forge.SecurityAnalysis
	err = walkPages(ctx, c, path, maxPages, "list code scanning analyses", PermissionSecurityEvents+":read",
		func(w analysisWire) bool {
			if w.CreatedAt.Before(q.CreatedSince) {
				return false
			}
			out = append(out, forge.SecurityAnalysis{
				Tool: w.Tool.Name, Category: w.Category, Ref: w.Ref, CommitSHA: w.CommitSHA,
				CreatedAt: w.CreatedAt, Error: strings.TrimSpace(w.Error),
			})
			return true
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DismissSecurityAlert dismisses one alert: PATCH
// /repos/{repo}/code-scanning/alerts/{n} or /dependabot/alerts/{n} with
// {state: dismissed, dismissed_reason, dismissed_comment}.
//
// A reason the source's API does not take, or a comment past the forge's
// limit, is refused before the forge is asked (forge.ErrAlertNotDismissed).
// A 4xx wraps forge.ErrAlertNotDismissed. A 5xx, a transport failure, or a
// 2xx answer whose alert is not dismissed leaves the outcome unknown, and
// the error does not wrap it.
func (c *AdminClient) DismissSecurityAlert(ctx context.Context, repo string, d forge.AlertDismissal) (forge.SecurityAlert, error) {
	if d.Number <= 0 {
		return forge.SecurityAlert{}, fmt.Errorf("%w: github: alert number %d is not a positive integer", forge.ErrAlertNotDismissed, d.Number)
	}
	if !forge.ValidDismissReason(d.Source, d.Reason) {
		return forge.SecurityAlert{}, fmt.Errorf("%w: github: %q is not a dismissal reason of %s alerts", forge.ErrAlertNotDismissed, d.Reason, d.Source)
	}
	if n := utf8.RuneCountInString(d.Comment); n > forge.MaxDismissCommentLen {
		return forge.SecurityAlert{}, fmt.Errorf("%w: github: dismissal comment is %d characters, the forge takes at most %d", forge.ErrAlertNotDismissed, n, forge.MaxDismissCommentLen)
	}
	body := map[string]any{"state": "dismissed", "dismissed_reason": d.Reason}
	if d.Comment != "" {
		body["dismissed_comment"] = d.Comment
	}
	var (
		path, op, need string
		got            forge.SecurityAlert
		code           int
		errBody        []byte
		err            error
	)
	switch d.Source {
	case forge.AlertSourceCodeScanning:
		path, op, need = "/repos/"+repo+"/code-scanning/alerts/"+strconv.Itoa(d.Number), "dismiss code scanning alert", PermissionSecurityEvents+":write"
		var w codeScanningAlertWire
		code, errBody, err = c.doErr(ctx, http.MethodPatch, path, body, &w)
		got = w.normalize()
	case forge.AlertSourceDependabot:
		path, op, need = "/repos/"+repo+"/dependabot/alerts/"+strconv.Itoa(d.Number), "dismiss Dependabot alert", PermissionVulnerabilityAlerts+":write"
		var w dependabotAlertWire
		code, errBody, err = c.doErr(ctx, http.MethodPatch, path, body, &w)
		got = w.normalize()
	default:
		return forge.SecurityAlert{}, fmt.Errorf("%w: github: unknown alert source %q", forge.ErrAlertNotDismissed, d.Source)
	}
	if code == 0 && err != nil {
		// No answer, or a redirected write: the forge may have applied it.
		return forge.SecurityAlert{}, fmt.Errorf("github: %s #%d on %s: %w", op, d.Number, repo, err)
	}
	if code >= 500 {
		return forge.SecurityAlert{}, fmt.Errorf("github: %s #%d on %s: %w", op, d.Number, repo, refusal(op, code, errBody, need))
	}
	if code/100 != 2 {
		cause := refusal(op, code, errBody, need)
		if msg := githubErrorMessage(errBody); msg != "" && code != http.StatusForbidden {
			cause = fmt.Errorf("%w: %s", cause, msg)
		}
		return forge.SecurityAlert{}, fmt.Errorf("%w: %w", forge.ErrAlertNotDismissed, cause)
	}
	if err != nil {
		// A 2xx whose body did not decode: the forge said yes to something,
		// so the outcome is not a refusal.
		return forge.SecurityAlert{}, fmt.Errorf("github: %s #%d on %s: the answer could not be read: %w", op, d.Number, repo, err)
	}
	if got.State != forge.AlertStateDismissed {
		return got, fmt.Errorf("github: %s #%d on %s: the forge answered state %q, not dismissed", op, d.Number, repo, got.State)
	}
	return got, nil
}

// alertRef is the ref a code-scanning walk reads: the caller's, or the
// default branch fully qualified. A short branch name is ambiguous with a
// tag of the same name.
func (c *AdminClient) alertRef(ctx context.Context, repo, ref string) (string, error) {
	if ref = strings.TrimSpace(ref); ref != "" {
		return ref, nil
	}
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	code, errBody, err := c.doErr(ctx, http.MethodGet, "/repos/"+repo, nil, &info)
	if err != nil && code == 0 {
		return "", fmt.Errorf("github: read the default branch of %s: %w", repo, err)
	}
	if code/100 != 2 {
		return "", refusal("get repository (default branch)", code, errBody, "metadata:read")
	}
	branch := strings.TrimSpace(info.DefaultBranch)
	if branch == "" {
		return "", fmt.Errorf("github: %s reports no default branch", repo)
	}
	return "refs/heads/" + branch, nil
}

func alertMaxPages(n int) (int, error) {
	switch {
	case n == 0:
		return forge.DefaultAlertMaxPages, nil
	case n < 0 || n > forge.MaxAlertPages:
		return 0, fmt.Errorf("github: max_pages %d is outside 1..%d", n, forge.MaxAlertPages)
	default:
		return n, nil
	}
}

// walkPages reads a paginated list from path, page after page along the Link
// header's rel="next", decoding each page as a JSON array of T and handing
// every item to visit until visit returns false.
//
// The first page's refusal is typed as the endpoint's (permission, not
// enabled, rate limit, not found). Every failure past the first page, a
// next link off this client's API base, and a walk that would need more than
// maxPages pages are forge.ErrIncompleteRead, with the cause wrapped: what
// was read is dropped, never returned as the whole.
func walkPages[T any](ctx context.Context, c *AdminClient, path string, maxPages int, op, need string, visit func(T) bool) error {
	h := c.http()
	next := strings.TrimRight(c.APIBase, "/") + path
	for page := 1; ; page++ {
		if page > maxPages {
			return fmt.Errorf("%w: github: %s: the list is longer than %d pages; raise max_pages (at most %d) or narrow the walk", forge.ErrIncompleteRead, op, maxPages, forge.MaxAlertPages)
		}
		var items []T
		code, errBody, hdr, err := h.DoFullURL(ctx, http.MethodGet, next, nil, &items)
		if code/100 != 2 || err != nil {
			var cause error
			switch {
			case code == 0:
				cause = fmt.Errorf("github: %s: %w", op, err)
			case code/100 != 2:
				cause = alertReadRefusal(op, code, errBody, err, need)
			default:
				cause = fmt.Errorf("github: %s: %w", op, err)
			}
			if page == 1 {
				return cause
			}
			return fmt.Errorf("%w: github: %s: page %d: %w", forge.ErrIncompleteRead, op, page, cause)
		}
		for _, it := range items {
			if !visit(it) {
				return nil
			}
		}
		link, ok := nextLink(hdr.Get("Link"))
		if !ok {
			return nil
		}
		// A link off the API base is refused by DoFullURL, the transport's
		// one check, before the credential follows it, and fails the next
		// page like any other unserved page.
		next = link
	}
}

// nextLink extracts the rel="next" target of an RFC 8288 Link header.
func nextLink(header string) (string, bool) {
	for _, part := range strings.Split(header, ",") {
		segs := strings.Split(part, ";")
		if len(segs) < 2 {
			continue
		}
		target := strings.TrimSpace(segs[0])
		if !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
			continue
		}
		for _, p := range segs[1:] {
			if strings.EqualFold(strings.ReplaceAll(strings.TrimSpace(p), " ", ""), `rel="next"`) {
				return target[1 : len(target)-1], true
			}
		}
	}
	return "", false
}

// alertReadRefusal types a non-2xx answer of an alert read. A credential
// short of the permission stays the *forge.PermissionError refusal builds.
// A producer that is not switched on (code scanning never set up,
// Dependabot alerts disabled, an archived repository) is
// forge.ErrAlertsNotEnabled. A rate limit stays the transport's typed error,
// renamed to op.
// Anything else maps by status.
func alertReadRefusal(op string, code int, errBody []byte, limitErr error, need string) error {
	msg := strings.ToLower(githubErrorMessage(errBody))
	switch {
	case strings.Contains(msg, "not accessible by"):
		return refusal(op, code, errBody, need)
	case limitErr != nil:
		// The transport returns an error with a non-2xx answer only for a
		// rate limit, already typed (*forge.StatusError, Limit) with its wait.
		return forge.WithOp(limitErr, op)
	case (code == http.StatusForbidden || code == http.StatusNotFound) && alertsNotEnabledMessage(msg):
		return fmt.Errorf("%w: github: %s: %s", forge.ErrAlertsNotEnabled, op, githubErrorMessage(errBody))
	default:
		return refusal(op, code, errBody, need)
	}
}

func alertsNotEnabledMessage(msg string) bool {
	for _, s := range []string{"no analysis found", "not enabled", "must be enabled", "are disabled", "not available for archived"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func codeScanningState(s string) bool {
	return s == forge.AlertStateOpen || s == forge.AlertStateFixed || s == forge.AlertStateDismissed
}

func dependabotState(s string) bool {
	return codeScanningState(s) || s == forge.AlertStateAutoDismissed
}

type codeScanningAlertWire struct {
	Number           int        `json:"number"`
	State            string     `json:"state"`
	HTMLURL          string     `json:"html_url"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        *time.Time `json:"updated_at"`
	FixedAt          *time.Time `json:"fixed_at"`
	DismissedAt      *time.Time `json:"dismissed_at"`
	DismissedReason  *string    `json:"dismissed_reason"`
	DismissedComment *string    `json:"dismissed_comment"`
	Rule             struct {
		ID                    string  `json:"id"`
		SecuritySeverityLevel *string `json:"security_severity_level"`
		Description           string  `json:"description"`
	} `json:"rule"`
	Tool struct {
		Name string `json:"name"`
	} `json:"tool"`
	MostRecentInstance struct {
		Ref      string `json:"ref"`
		Category string `json:"category"`
		Location struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
		} `json:"location"`
		Message struct {
			Text string `json:"text"`
		} `json:"message"`
	} `json:"most_recent_instance"`
}

func (w codeScanningAlertWire) normalize() forge.SecurityAlert {
	a := forge.SecurityAlert{
		Source: forge.AlertSourceCodeScanning, Number: w.Number, State: w.State,
		SecuritySeverity: forge.NormalizeSecuritySeverity(deref(w.Rule.SecuritySeverityLevel)),
		Tool:             w.Tool.Name, Category: w.MostRecentInstance.Category, Ref: w.MostRecentInstance.Ref,
		RuleID: w.Rule.ID, RuleDescription: w.Rule.Description, Summary: w.MostRecentInstance.Message.Text,
		HTMLURL: w.HTMLURL, CreatedAt: w.CreatedAt, UpdatedAt: w.CreatedAt,
		FixedAt: w.FixedAt, DismissedAt: w.DismissedAt,
		DismissedReason: deref(w.DismissedReason), DismissedComment: deref(w.DismissedComment),
	}
	if w.UpdatedAt != nil {
		a.UpdatedAt = *w.UpdatedAt
	}
	if loc := w.MostRecentInstance.Location; loc.Path != "" {
		a.Location = &forge.AlertLocation{Path: loc.Path, StartLine: loc.StartLine, EndLine: loc.EndLine}
	}
	return a
}

type dependabotAlertWire struct {
	Number           int        `json:"number"`
	State            string     `json:"state"`
	HTMLURL          string     `json:"html_url"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	FixedAt          *time.Time `json:"fixed_at"`
	DismissedAt      *time.Time `json:"dismissed_at"`
	DismissedReason  *string    `json:"dismissed_reason"`
	DismissedComment *string    `json:"dismissed_comment"`
	Dependency       struct {
		Package struct {
			Ecosystem string `json:"ecosystem"`
			Name      string `json:"name"`
		} `json:"package"`
		ManifestPath string  `json:"manifest_path"`
		Scope        *string `json:"scope"`
	} `json:"dependency"`
	SecurityAdvisory struct {
		GHSAID   string  `json:"ghsa_id"`
		CVEID    *string `json:"cve_id"`
		Summary  string  `json:"summary"`
		Severity string  `json:"severity"`
	} `json:"security_advisory"`
	SecurityVulnerability struct {
		Severity               string `json:"severity"`
		VulnerableVersionRange string `json:"vulnerable_version_range"`
		FirstPatchedVersion    *struct {
			Identifier string `json:"identifier"`
		} `json:"first_patched_version"`
	} `json:"security_vulnerability"`
}

func (w dependabotAlertWire) normalize() forge.SecurityAlert {
	sev := forge.NormalizeSecuritySeverity(w.SecurityAdvisory.Severity)
	if sev == forge.SeverityUnknown {
		sev = forge.NormalizeSecuritySeverity(w.SecurityVulnerability.Severity)
	}
	a := forge.SecurityAlert{
		Source: forge.AlertSourceDependabot, Number: w.Number, State: w.State, SecuritySeverity: sev,
		RuleID: w.SecurityAdvisory.GHSAID, Summary: w.SecurityAdvisory.Summary,
		HTMLURL: w.HTMLURL, CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt,
		FixedAt: w.FixedAt, DismissedAt: w.DismissedAt,
		DismissedReason: deref(w.DismissedReason), DismissedComment: deref(w.DismissedComment),
		Package: &forge.AlertPackage{
			Ecosystem: w.Dependency.Package.Ecosystem, Name: w.Dependency.Package.Name,
			ManifestPath: w.Dependency.ManifestPath, Scope: deref(w.Dependency.Scope),
			VulnerableRange: w.SecurityVulnerability.VulnerableVersionRange,
		},
	}
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = a.CreatedAt
	}
	if fp := w.SecurityVulnerability.FirstPatchedVersion; fp != nil {
		a.Package.FirstPatched = fp.Identifier
	}
	if id := w.SecurityAdvisory.GHSAID; id != "" {
		a.AdvisoryIDs = append(a.AdvisoryIDs, id)
	}
	if id := deref(w.SecurityAdvisory.CVEID); id != "" {
		a.AdvisoryIDs = append(a.AdvisoryIDs, id)
	}
	return a
}

type analysisWire struct {
	Ref       string    `json:"ref"`
	CommitSHA string    `json:"commit_sha"`
	Category  string    `json:"category"`
	CreatedAt time.Time `json:"created_at"`
	Error     string    `json:"error"`
	Tool      struct {
		Name string `json:"name"`
	} `json:"tool"`
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

var _ forge.SecurityAlertClient = (*AdminClient)(nil)
