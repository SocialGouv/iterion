package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/audit"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/forge"
	forgegithub "github.com/SocialGouv/iterion/pkg/forge/github"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The security-alert witnesses (ADR-177, #3996). Each one drives the REAL
// path: the real schedule-lane mint (scheduledRunGrant), the real grant
// registry, the real handlers behind the production routes and auth
// exemption, the real GitHub App mint and the real GitHub client, against a
// fake GitHub as strict as the API it stands for. A token minted without the
// family's permission is refused (403), a dismissal reason the family does
// not take is refused (422), a mint asking for a permission the installation
// did not grant is refused (422), and the lists paginate along Link headers.

// fakeAlertsForge is that GitHub.
type fakeAlertsForge struct {
	srv *httptest.Server

	mu sync.Mutex
	// granted is the installation's LIVE approved permission set.
	granted map[string]string
	// repos are the repositories in the installation, short name → default
	// branch.
	repos map[string]string
	// codeScanning / dependabot / analyses hold each repository's records,
	// newest-updated first, as the API serves them.
	codeScanning map[string][]map[string]any
	dependabot   map[string][]map[string]any
	analyses     map[string][]map[string]any
	// instances lists, per repository and alert number, the refs a
	// code-scanning alert has an instance on. An alert absent here has one
	// instance, on its most_recent_instance's ref.
	instances map[string]map[int][]string
	// disabled names a producer that is not switched on: "code_scanning",
	// "dependabot".
	disabled map[string]bool
	// pageSize is how many records one page carries.
	pageSize int
	// pageFault makes that page of any list answer 502.
	pageFault int
	// offHostLink points every next link at elsewhere, another live host
	// that records what reaches it.
	offHostLink bool
	elsewhere   *httptest.Server
	leaked      []string
	// patchFault makes a PATCH fail: "502" after applying it, "422" before.
	patchFault string

	tokens   map[string]mintedTokenRecord
	mints    []mintedTokenRecord
	patches  []alertPatchRecord
	requests []string
}

type alertPatchRecord struct {
	Repo, Family string
	Number       int
	Reason       string
	Comment      string
}

func permRankTest(level string) int {
	switch level {
	case "admin":
		return 3
	case "write":
		return 2
	case "read":
		return 1
	}
	return 0
}

func newFakeAlertsForge(t *testing.T) *fakeAlertsForge {
	t.Helper()
	f := &fakeAlertsForge{
		granted: map[string]string{
			"contents": "write", "pull_requests": "write", "issues": "write", "metadata": "read", "repository_hooks": "write",
			"security_events": "write", "vulnerability_alerts": "write",
		},
		repos:        map[string]string{"widgets": "main", "gadgets": "trunk"},
		codeScanning: map[string][]map[string]any{},
		dependabot:   map[string][]map[string]any{},
		analyses:     map[string][]map[string]any{},
		instances:    map[string]map[int][]string{},
		disabled:     map[string]bool{},
		pageSize:     100,
		tokens:       map[string]mintedTokenRecord{},
	}
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	token := func(r *http.Request) (mintedTokenRecord, bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		rec, ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		return rec, ok
	}
	// gate answers the repository checks every repo endpoint makes, and the
	// permission the endpoint needs: false means it answered.
	gate := func(w http.ResponseWriter, r *http.Request, perm, level string) bool {
		rec, ok := token(r)
		if !ok {
			reply(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})
			return false
		}
		f.mu.Lock()
		_, known := f.repos[r.PathValue("repo")]
		f.mu.Unlock()
		reaches := len(rec.Repositories) == 0 || slices.Contains(rec.Repositories, r.PathValue("repo"))
		if r.PathValue("owner") != "acme" || !known || !reaches {
			reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
			return false
		}
		if permRankTest(rec.Permissions[perm]) < permRankTest(level) {
			reply(w, http.StatusForbidden, map[string]any{"message": "Resource not accessible by integration"})
			return false
		}
		return true
	}
	// page serves records[page] with a Link to the next one.
	page := func(w http.ResponseWriter, r *http.Request, records []map[string]any) {
		n, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if n == 0 {
			n = 1
		}
		f.mu.Lock()
		size, fault, offHost := f.pageSize, f.pageFault, f.offHostLink
		f.mu.Unlock()
		if fault == n {
			reply(w, http.StatusBadGateway, map[string]any{"message": "Server Error"})
			return
		}
		start := (n - 1) * size
		if start > len(records) {
			start = len(records)
		}
		end := min(start+size, len(records))
		if end < len(records) {
			q := r.URL.Query()
			q.Set("page", strconv.Itoa(n+1))
			host := f.srv.URL
			if offHost {
				host = f.elsewhere.URL
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next", <%s%s?page=99>; rel="last"`, host, r.URL.Path, q.Encode(), host, r.URL.Path))
		}
		out := records[start:end]
		if out == nil {
			out = []map[string]any{}
		}
		reply(w, http.StatusOK, out)
	}
	record := func(r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
		f.mu.Unlock()
	}
	byState := func(records []map[string]any, states []string) []map[string]any {
		var out []map[string]any
		for _, a := range records {
			if len(states) == 0 || slices.Contains(states, a["state"].(string)) {
				out = append(out, a)
			}
		}
		return out
	}
	find := func(records []map[string]any, n string) map[string]any {
		for _, a := range records {
			if strconv.Itoa(a["number"].(int)) == n {
				return a
			}
		}
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v3/app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		var body struct {
			Permissions  map[string]string `json:"permissions"`
			Repositories []string          `json:"repositories"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		req := mintedTokenRecord{Permissions: body.Permissions, Repositories: body.Repositories}
		f.mu.Lock()
		f.mints = append(f.mints, req)
		granted, repos := maps.Clone(f.granted), maps.Clone(f.repos)
		f.mu.Unlock()
		for name, level := range req.Permissions {
			if permRankTest(granted[name]) < permRankTest(level) {
				reply(w, http.StatusUnprocessableEntity, map[string]any{"message": "The permissions requested are not granted to this installation."})
				return
			}
		}
		for _, repo := range req.Repositories {
			if _, ok := repos[repo]; !ok {
				reply(w, http.StatusUnprocessableEntity, map[string]any{"message": "There is at least one repository that does not exist or is not accessible to the parent installation."})
				return
			}
		}
		f.mu.Lock()
		tok := fmt.Sprintf("ghs_alerts_%d", len(f.mints))
		f.tokens[tok] = req
		f.mu.Unlock()
		reply(w, http.StatusCreated, map[string]any{"token": tok, "expires_at": "2099-01-01T00:00:00Z", "permissions": req.Permissions})
	})
	mux.HandleFunc("GET /api/v3/app/installations/{id}", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		f.mu.Lock()
		granted := maps.Clone(f.granted)
		f.mu.Unlock()
		reply(w, http.StatusOK, map[string]any{
			"id": 42, "account": map[string]any{"login": "acme"},
			"html_url": "https://github.example/organizations/acme/settings/installations/42", "permissions": granted,
		})
	})
	mux.HandleFunc("GET /api/v3/repos/{owner}/{repo}", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		if !gate(w, r, "metadata", "read") {
			return
		}
		f.mu.Lock()
		branch := f.repos[r.PathValue("repo")]
		f.mu.Unlock()
		reply(w, http.StatusOK, map[string]any{"full_name": "acme/" + r.PathValue("repo"), "default_branch": branch})
	})
	mux.HandleFunc("GET /api/v3/repos/{owner}/{repo}/code-scanning/alerts", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		if !gate(w, r, "security_events", "read") {
			return
		}
		f.mu.Lock()
		disabled := f.disabled["code_scanning"]
		records := byState(f.codeScanning[r.PathValue("repo")], []string{r.URL.Query().Get("state")})
		// Like GitHub, the list serves the alerts with an instance on the
		// requested ref.
		if want := r.URL.Query().Get("ref"); want != "" {
			var onRef []map[string]any
			for _, a := range records {
				refs := f.instances[r.PathValue("repo")][a["number"].(int)]
				if refs == nil {
					refs = []string{a["most_recent_instance"].(map[string]any)["ref"].(string)}
				}
				if slices.Contains(refs, want) {
					onRef = append(onRef, a)
				}
			}
			records = onRef
		}
		f.mu.Unlock()
		if disabled {
			reply(w, http.StatusNotFound, map[string]any{"message": "no analysis found"})
			return
		}
		page(w, r, records)
	})
	mux.HandleFunc("GET /api/v3/repos/{owner}/{repo}/code-scanning/analyses", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		if !gate(w, r, "security_events", "read") {
			return
		}
		f.mu.Lock()
		disabled := f.disabled["code_scanning"]
		records := f.analyses[r.PathValue("repo")]
		f.mu.Unlock()
		if disabled {
			reply(w, http.StatusNotFound, map[string]any{"message": "no analysis found"})
			return
		}
		page(w, r, records)
	})
	mux.HandleFunc("GET /api/v3/repos/{owner}/{repo}/dependabot/alerts", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		if !gate(w, r, "vulnerability_alerts", "read") {
			return
		}
		f.mu.Lock()
		disabled := f.disabled["dependabot"]
		records := byState(f.dependabot[r.PathValue("repo")], strings.Split(r.URL.Query().Get("state"), ","))
		f.mu.Unlock()
		if disabled {
			reply(w, http.StatusForbidden, map[string]any{"message": "Dependabot alerts are disabled for this repository."})
			return
		}
		page(w, r, records)
	})
	mux.HandleFunc("GET /api/v3/repos/{owner}/{repo}/code-scanning/alerts/{n}/instances", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		if !gate(w, r, "security_events", "read") {
			return
		}
		f.mu.Lock()
		a := find(f.codeScanning[r.PathValue("repo")], r.PathValue("n"))
		n, _ := strconv.Atoi(r.PathValue("n"))
		refs := f.instances[r.PathValue("repo")][n]
		if a != nil && refs == nil {
			refs = []string{a["most_recent_instance"].(map[string]any)["ref"].(string)}
		}
		f.mu.Unlock()
		if a == nil {
			reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
			return
		}
		want := r.URL.Query().Get("ref")
		out := []map[string]any{}
		for _, ref := range refs {
			if want == "" || ref == want {
				out = append(out, map[string]any{"ref": ref, "state": a["state"], "analysis_key": "k"})
			}
		}
		page(w, r, out)
	})
	alertRoute := func(family, perm string, reasons []string) {
		pick := func(repo string) []map[string]any {
			if family == "code-scanning" {
				return f.codeScanning[repo]
			}
			return f.dependabot[repo]
		}
		mux.HandleFunc("GET /api/v3/repos/{owner}/{repo}/"+family+"/alerts/{n}", func(w http.ResponseWriter, r *http.Request) {
			record(r)
			if !gate(w, r, perm, "read") {
				return
			}
			f.mu.Lock()
			a := find(pick(r.PathValue("repo")), r.PathValue("n"))
			var out map[string]any
			if a != nil {
				out = maps.Clone(a)
			}
			f.mu.Unlock()
			if out == nil {
				reply(w, http.StatusNotFound, map[string]any{"message": "No alert found for alert number " + r.PathValue("n")})
				return
			}
			reply(w, http.StatusOK, out)
		})
		mux.HandleFunc("PATCH /api/v3/repos/{owner}/{repo}/"+family+"/alerts/{n}", func(w http.ResponseWriter, r *http.Request) {
			record(r)
			if !gate(w, r, perm, "write") {
				return
			}
			var body struct {
				State   string `json:"state"`
				Reason  string `json:"dismissed_reason"`
				Comment string `json:"dismissed_comment"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.State != "dismissed" || !slices.Contains(reasons, body.Reason) || len([]rune(body.Comment)) > 280 {
				reply(w, http.StatusUnprocessableEntity, map[string]any{"message": "Invalid request."})
				return
			}
			f.mu.Lock()
			fault := f.patchFault
			a := find(pick(r.PathValue("repo")), r.PathValue("n"))
			if a == nil {
				f.mu.Unlock()
				reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
				return
			}
			if fault == "422" {
				f.mu.Unlock()
				reply(w, http.StatusUnprocessableEntity, map[string]any{"message": "Alert is already dismissed."})
				return
			}
			n, _ := strconv.Atoi(r.PathValue("n"))
			a["state"], a["dismissed_reason"], a["dismissed_comment"] = "dismissed", body.Reason, body.Comment
			f.patches = append(f.patches, alertPatchRecord{Repo: r.PathValue("repo"), Family: family, Number: n, Reason: body.Reason, Comment: body.Comment})
			out := maps.Clone(a)
			f.mu.Unlock()
			if fault == "502" {
				reply(w, http.StatusBadGateway, map[string]any{"message": "Server Error"})
				return
			}
			reply(w, http.StatusOK, out)
		})
	}
	alertRoute("code-scanning", "security_events", []string{"false positive", "won't fix", "used in tests"})
	alertRoute("dependabot", "vulnerability_alerts", []string{"fix_started", "inaccurate", "no_bandwidth", "not_used", "tolerable_risk"})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	// elsewhere answers like the forge would (an empty last page), so a
	// client that followed a link to it would end its walk "complete".
	f.elsewhere = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.leaked = append(f.leaked, r.Method+" "+r.URL.Path+" auth="+r.Header.Get("Authorization"))
		f.mu.Unlock()
		reply(w, http.StatusOK, []map[string]any{})
	}))
	t.Cleanup(f.elsewhere.Close)
	return f
}

func (f *fakeAlertsForge) snapshot() (mints []mintedTokenRecord, patches []alertPatchRecord, requests []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mintedTokenRecord(nil), f.mints...), append([]alertPatchRecord(nil), f.patches...), append([]string(nil), f.requests...)
}

func (f *fakeAlertsForge) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mints, f.patches, f.requests = nil, nil, nil
}

var alertsEpoch = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

// csAlert is a code-scanning alert as GitHub serves it. Its rule's lint
// `severity` is always "error": a reader that took it for the security
// severity would rate an alert with no security severity as one.
func csAlert(repo string, n int, state, sev string, updated time.Time) map[string]any {
	rule := map[string]any{"id": fmt.Sprintf("CVE-2026-%04d", n), "severity": "error", "description": "a vulnerable dependency", "security_severity_level": nil}
	if sev != "" {
		rule["security_severity_level"] = sev
	}
	return map[string]any{
		"number": n, "state": state, "html_url": fmt.Sprintf("https://github.example/acme/%s/security/code-scanning/%d", repo, n),
		"created_at": updated.Add(-time.Hour).Format(time.RFC3339), "updated_at": updated.Format(time.RFC3339),
		"rule": rule, "tool": map[string]any{"name": "Trivy"},
		"most_recent_instance": map[string]any{"ref": "refs/heads/main", "category": "trivy-fs",
			"location": map[string]any{"path": "go.mod", "start_line": 3}, "message": map[string]any{"text": "vulnerable go module"}},
	}
}

// dbAlert is a Dependabot alert as GitHub serves it.
func dbAlert(repo string, n int, state, sev string, updated time.Time) map[string]any {
	return map[string]any{
		"number": n, "state": state, "html_url": fmt.Sprintf("https://github.example/acme/%s/security/dependabot/%d", repo, n),
		"created_at": updated.Add(-time.Hour).Format(time.RFC3339), "updated_at": updated.Format(time.RFC3339),
		"dependency":        map[string]any{"package": map[string]any{"ecosystem": "npm", "name": "lodash"}, "manifest_path": "package.json", "scope": "runtime"},
		"security_advisory": map[string]any{"ghsa_id": fmt.Sprintf("GHSA-%04d", n), "cve_id": "CVE-2026-1111", "summary": "prototype pollution", "severity": sev},
		"security_vulnerability": map[string]any{"severity": sev, "vulnerable_version_range": "< 4.17.21",
			"first_patched_version": map[string]any{"identifier": "4.17.21"}},
	}
}

// alertsWorld is a cloud-shaped server: a GitHub App connection (installation
// 42 on the fake forge) of team1, two repo integrations on the same
// installation (acme/widgets, acme/gadgets), a schedule store, a run store
// and a public URL, built through New so the routes and the auth exemption
// are the production ones.
type alertsWorld struct {
	s      *Server
	f      *fakeAlertsForge
	runs   store.RunStore
	conns  *connection.MemoryForgeStore
	conn   forge.Connection
	scheds *cloudsched.MemoryStore
}

func newAlertsWorld(t *testing.T) *alertsWorld {
	t.Helper()
	f := newFakeAlertsForge(t)
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	conns := connection.NewMemoryForgeStore()
	scheds := cloudsched.NewMemoryStore()
	s := New(Config{ForgeConnections: conns, Store: rs, PublicURL: "https://iterion.example", ScheduledBots: scheds}, iterlog.New(iterlog.LevelError, nil))
	t.Cleanup(s.hub.Stop)
	s.forgeGitHubApp = ForgeGitHubAppConfig{AppID: 42, PrivateKey: testAppKeyPEM(t), AppSlug: "iterion-forge-x"}
	conn := forge.Connection{
		ID: "conn1", TenantID: "team1", Provider: forge.ProviderGitHub, Kind: forge.KindGitHubApp,
		Status: forge.StatusActive, ForgeBaseURL: f.srv.URL, Purpose: forge.PurposeRuntime,
		InstallationID: 42, InstallationAccount: "acme", AccountLogin: "iterion-forge-x[bot]", AppSlug: "iterion-forge-x",
		GrantedPermissions: maps.Clone(f.granted), CreatedAt: time.Now().UTC(),
	}
	if err := conns.Create(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	s.forgeIntegrations = forge.NewMemoryRepoIntegrationStore()
	for id, repo := range map[string]string{"integ1": "acme/widgets", "integ2": "acme/gadgets"} {
		if err := s.forgeIntegrations.Create(context.Background(), forge.RepoIntegration{
			ID: id, TenantID: "team1", ConnectionID: "conn1", RepoFullName: repo,
		}); err != nil {
			t.Fatal(err)
		}
	}
	f.codeScanning["widgets"] = []map[string]any{
		csAlert("widgets", 1, "open", "high", alertsEpoch),
		csAlert("widgets", 2, "open", "critical", alertsEpoch.Add(-1*time.Hour)),
		csAlert("widgets", 3, "open", "", alertsEpoch.Add(-2*time.Hour)),
		csAlert("widgets", 4, "open", "medium", alertsEpoch.Add(-3*time.Hour)),
		csAlert("widgets", 5, "fixed", "high", alertsEpoch.Add(-48*time.Hour)),
	}
	feature := csAlert("widgets", 6, "open", "high", alertsEpoch.Add(-5*time.Hour))
	feature["most_recent_instance"].(map[string]any)["ref"] = "refs/heads/feature"
	both := csAlert("widgets", 7, "open", "high", alertsEpoch.Add(-6*time.Hour))
	both["most_recent_instance"].(map[string]any)["ref"] = "refs/pull/12/merge"
	f.codeScanning["widgets"] = append(f.codeScanning["widgets"], feature, both)
	f.instances["widgets"] = map[int][]string{6: {"refs/heads/feature"}, 7: {"refs/heads/main", "refs/pull/12/merge"}}
	gadget := csAlert("gadgets", 1, "open", "high", alertsEpoch)
	// gadgets' default branch is trunk: the read must ask for the branch the
	// forge names, never assume main.
	gadget["most_recent_instance"].(map[string]any)["ref"] = "refs/heads/trunk"
	f.codeScanning["gadgets"] = []map[string]any{gadget}
	f.dependabot["widgets"] = []map[string]any{
		dbAlert("widgets", 11, "open", "high", alertsEpoch),
		dbAlert("widgets", 12, "open", "critical", alertsEpoch.Add(-time.Hour)),
	}
	f.analyses["widgets"] = []map[string]any{
		{"ref": "refs/heads/main", "commit_sha": "abc", "category": "trivy-fs", "created_at": alertsEpoch.Format(time.RFC3339), "error": "", "tool": map[string]any{"name": "Trivy"}},
		{"ref": "refs/heads/main", "commit_sha": "abd", "category": "govulncheck", "created_at": alertsEpoch.Add(-40 * 24 * time.Hour).Format(time.RFC3339), "error": "", "tool": map[string]any{"name": "govulncheck"}},
	}
	return &alertsWorld{s: s, f: f, runs: rs, conns: conns, conn: conn, scheds: scheds}
}

// securityManifest is a manifest declaring the security_alerts scope at
// level ("" declares none), as the posture bot's does.
func securityManifest(level string) *bundle.Manifest {
	scopes := map[string]string{"repository": "write", "pull_requests": "write"}
	if level != "" {
		scopes[bundle.ForgeScopeSecurityAlerts] = level
	}
	return &bundle.Manifest{Forge: &bundle.ForgeRequirements{TokenScopes: scopes}}
}

// schedule records a schedule row of bot on integ with vars.
func (w *alertsWorld) schedule(t *testing.T, id, integ string, vars map[string]string) cloudsched.ScheduledBot {
	t.Helper()
	sb := cloudsched.ScheduledBot{ID: id, TenantID: "team1", BotID: "security-posture", RepoIntegrationID: integ, Cron: "17 6 * * 1", Vars: vars}
	if err := w.scheds.Create(context.Background(), sb); err != nil {
		t.Fatal(err)
	}
	return sb
}

// launch is the schedule tick for row sb running m, then the run that
// holds the minted grant, launched by that row, as the tick records it. It
// returns the minted vars.
func (w *alertsWorld) launch(t *testing.T, sb cloudsched.ScheduledBot, m *bundle.Manifest, runID string) map[string]string {
	t.Helper()
	vars, minted, err := w.s.scheduledRunGrant(context.Background(), sb, m, maps.Clone(sb.Vars))
	if err != nil {
		t.Fatalf("scheduledRunGrant: %v", err)
	}
	if minted == "" || vars[forgePublishVarToken] != string(minted) {
		t.Fatalf("no grant minted for %s (vars %v)", sb.ID, vars)
	}
	w.holdRun(t, runID, sb.ID, vars, store.RunTrustDefault)
	return vars
}

func (w *alertsWorld) holdRun(t *testing.T, runID, scheduleID string, vars map[string]string, trust store.RunTrust) {
	t.Helper()
	inputs := map[string]any{}
	for k, v := range vars {
		inputs[k] = v
	}
	run, err := w.runs.CreateRun(context.Background(), runID, "security_posture", inputs)
	if err != nil {
		t.Fatal(err)
	}
	run.Trust = trust
	if scheduleID != "" {
		run.Source = &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: scheduleID}
	}
	if err := w.runs.SaveRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
}

// post sends body to path through the server's FULL handler, as the run's
// tool node does.
func (w *alertsWorld) post(t *testing.T, path, token string, body any) (int, map[string]any, string) {
	t.Helper()
	raw, ok := body.(string)
	if !ok {
		b, _ := json.Marshal(body)
		raw = string(b)
	}
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
	if token != "" {
		r.Header.Set("X-Iterion-Run", token)
	}
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	w.s.Handler().ServeHTTP(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func (w *alertsWorld) readAlerts(t *testing.T, token, runID, repo, source string, extra map[string]any) (int, securityAlertsResponse, string) {
	t.Helper()
	body := map[string]any{"run_id": runID, "repo": repo, "kind": "alerts", "source": source}
	maps.Copy(body, extra)
	code, _, raw := w.post(t, forgeSecurityAlertsPath, token, body)
	var out securityAlertsResponse
	_ = json.Unmarshal([]byte(raw), &out)
	return code, out, raw
}

// alertsOf is a read answer's list, nil when the answer carries none.
func alertsOf(out securityAlertsResponse) []forge.SecurityAlert {
	if out.Alerts == nil {
		return nil
	}
	return *out.Alerts
}

func (w *alertsWorld) dismiss(t *testing.T, token, runID string, items ...dismissAlertItem) (int, dismissAlertsResponse, string) {
	t.Helper()
	code, _, raw := w.post(t, forgeDismissAlertsPath, token, dismissAlertsRequest{RunID: runID, Repo: "acme/widgets", Dismissals: items})
	var out dismissAlertsResponse
	_ = json.Unmarshal([]byte(raw), &out)
	return code, out, raw
}

func (w *alertsWorld) assertNoPatch(t *testing.T) {
	t.Helper()
	if _, patches, _ := w.f.snapshot(); len(patches) != 0 {
		t.Fatalf("the forge applied %+v; the refusal must come before any dismissal", patches)
	}
}

func (w *alertsWorld) assertForgeUntouched(t *testing.T) {
	t.Helper()
	if _, _, requests := w.f.snapshot(); len(requests) != 0 {
		t.Fatalf("the forge was called %v; the refusal must come before any forge call", requests)
	}
}

// enforced is a world whose widgets row pins mode=enforce and whose run
// run-1 holds that row's grant.
func enforced(t *testing.T, rowVars map[string]string) (*alertsWorld, string) {
	t.Helper()
	w := newAlertsWorld(t)
	vars := map[string]string{securityAlertsModeVar: "enforce"}
	maps.Copy(vars, rowVars)
	sb := w.schedule(t, "sch-1", "integ1", vars)
	minted := w.launch(t, sb, securityManifest("write"), "run-1")
	w.f.reset()
	return w, minted[forgePublishVarToken]
}

// ---------------------------------------------------------------------------
// The grant.

// The schedule lane maps the security_alerts scope onto the grant: at write
// both capabilities and both endpoints, at read the read alone; the grant is
// bound to its schedule row and integration and to no pull request; a
// manifest without the scope mints nothing.
//
// Mutations witnessed: scheduledGrantCapabilities minting dismiss at read →
// red on the read case; registerRunGrant always writing the dismiss
// endpoint → red on the read case's absent var.
func TestSecurityAlerts_TheScheduleGrantCarriesTheScopesCapabilities(t *testing.T) {
	w := newAlertsWorld(t)
	sb := w.schedule(t, "sch-w", "integ1", map[string]string{securityAlertsModeVar: "dry_run"})
	vars := w.launch(t, sb, securityManifest("write"), "run-w")
	g, _ := w.s.forgePublishTokens.lookup(vars[forgePublishVarToken])
	if want := []string{publishCapSecurityAlertsDismiss, publishCapSecurityAlertsRead}; !slices.Equal(g.Capabilities, want) {
		t.Fatalf("write-level grant capabilities = %v, want %v", g.Capabilities, want)
	}
	if g.ScheduleID != "sch-w" || g.RepoIntegrationID != "integ1" || !g.NoPullRequest || g.Repo != "acme/widgets" || g.Bot != "security-posture" {
		t.Fatalf("grant = %+v, want bound to sch-w / integ1 / acme/widgets, no pull request", g)
	}
	if vars[forgePublishVarAlerts] != "https://iterion.example"+forgeSecurityAlertsPath || vars[forgePublishVarDismiss] != "https://iterion.example"+forgeDismissAlertsPath {
		t.Fatalf("minted endpoints = %q / %q, want the two security-alert endpoints", vars[forgePublishVarAlerts], vars[forgePublishVarDismiss])
	}
	if _, ok := vars[forgePublishVarDispatch]; ok {
		t.Fatalf("a security grant named the dispatch endpoint %q", vars[forgePublishVarDispatch])
	}

	sb2 := w.schedule(t, "sch-r", "integ1", nil)
	vars = w.launch(t, sb2, securityManifest("read"), "run-r")
	g, _ = w.s.forgePublishTokens.lookup(vars[forgePublishVarToken])
	if !slices.Equal(g.Capabilities, []string{publishCapSecurityAlertsRead}) {
		t.Fatalf("read-level grant capabilities = %v, want only %s", g.Capabilities, publishCapSecurityAlertsRead)
	}
	if _, ok := vars[forgePublishVarDismiss]; ok {
		t.Fatalf("a read-level grant named the dismissal endpoint %q", vars[forgePublishVarDismiss])
	}

	sb3 := w.schedule(t, "sch-none", "integ1", nil)
	out, minted, err := w.s.scheduledRunGrant(context.Background(), sb3, securityManifest(""), map[string]string{})
	if err != nil || minted != "" || out[forgePublishVarToken] != "" {
		t.Fatalf("a manifest without the scope minted (%q, %v, %v), want nothing", minted, out, err)
	}
}

// The operator's kill switch strips the dismissal and leaves the read: a
// disarmed repository's posture bot keeps reporting and hides nothing.
//
// Mutation witnessed: mutatingCapability answering false for the dismissal
// → red on the surviving capability.
func TestSecurityAlerts_TheKillSwitchStripsTheDismissalAndKeepsTheRead(t *testing.T) {
	w := newAlertsWorld(t)
	sb := w.schedule(t, "sch-ks", "integ1", map[string]string{securityAlertsModeVar: "enforce", publishMutationKillSwitchVar: "false"})
	vars := w.launch(t, sb, securityManifest("write"), "run-ks")
	g, _ := w.s.forgePublishTokens.lookup(vars[forgePublishVarToken])
	if !slices.Equal(g.Capabilities, []string{publishCapSecurityAlertsRead}) {
		t.Fatalf("disarmed grant capabilities = %v, want only %s", g.Capabilities, publishCapSecurityAlertsRead)
	}
	if _, ok := vars[forgePublishVarDismiss]; ok {
		t.Fatal("a disarmed grant still names the dismissal endpoint")
	}
	w.f.reset()
	code, out, _ := w.dismiss(t, vars[forgePublishVarToken], "run-ks", dismissAlertItem{Source: "code_scanning", Number: 1, Reason: "false positive", ExpectedSeverity: "high"})
	if code != http.StatusForbidden || out.Code != alertsRefusedNoCapability {
		t.Fatalf("dismissal under the kill switch = %d %+v, want 403 %s", code, out, alertsRefusedNoCapability)
	}
	w.assertForgeUntouched(t)
}

// No run token carries an alert permission: the scope mints grant
// capabilities only, never a permission of a token that reaches a pod.
//
// Mutation witnessed: security_events added to RuntimeInstallationPermissions
// → red.
func TestSecurityAlerts_NoRunTokenProfileCarriesAnAlertPermission(t *testing.T) {
	profiles := map[string]map[string]string{
		"runtime":       forgegithub.RuntimeInstallationPermissions(),
		"delivery":      forgegithub.DeliveryInstallationPermissions(),
		"run CI read":   forgegithub.RunCIReadPermissions(),
		"dispatch":      forgegithub.WorkflowDispatchInstallationPermissions(),
		"security read": forgegithub.SecurityReadInstallationPermissions(),
	}
	for name, perms := range profiles {
		if perms[forgegithub.PermissionSecurityEvents] != "" {
			t.Errorf("the %s profile carries %s: alerts are read and dismissed through the server only", name, forgegithub.PermissionSecurityEvents)
		}
		if name != "security read" && perms[forgegithub.PermissionVulnerabilityAlerts] != "" {
			t.Errorf("the %s profile carries %s", name, forgegithub.PermissionVulnerabilityAlerts)
		}
		if perms[forgegithub.PermissionVulnerabilityAlerts] == "write" {
			t.Errorf("the %s profile carries %s at write", name, forgegithub.PermissionVulnerabilityAlerts)
		}
	}
}

// ---------------------------------------------------------------------------
// The read.

// The read lists the grant repository's alerts with a token minted for that
// one call: exactly the read set, on exactly the grant's repository, on the
// default branch fully qualified, and normalizes the security severity from
// the security level, never from the rule's lint severity.
//
// Mutations witnessed: SecurityAlertsReadInstallationPermissions widened
// (contents:read added) → red on the exact mint; the normalization reading
// rule.severity → red on alert #3's unknown severity.
func TestSecurityAlerts_TheReadMintsAPerCallTokenNarrowedToTheGrantRepository(t *testing.T) {
	w := newAlertsWorld(t)
	sb := w.schedule(t, "sch-1", "integ1", nil)
	vars := w.launch(t, sb, securityManifest("read"), "run-1")
	w.f.reset()

	code, out, raw := w.readAlerts(t, vars[forgePublishVarToken], "run-1", "acme/widgets", "code_scanning", nil)
	if code != http.StatusOK || out.Code != "" || out.Count == nil || *out.Count != 5 {
		t.Fatalf("read = %d %s, want 200 with the 5 open alerts of the default branch (not #6, a feature branch's)", code, raw)
	}
	sev := map[int]string{}
	for _, a := range alertsOf(out) {
		sev[a.Number] = a.SecuritySeverity
	}
	if want := map[int]string{1: "high", 2: "critical", 3: "", 4: "medium", 7: "high"}; !maps.Equal(sev, want) {
		t.Fatalf("severities = %v, want %v (no security level is unknown, whatever the rule's lint severity)", sev, want)
	}
	mints, _, requests := w.f.snapshot()
	if len(mints) != 1 || !maps.Equal(mints[0].Permissions, forgegithub.SecurityAlertsReadInstallationPermissions()) || !slices.Equal(mints[0].Repositories, []string{"widgets"}) {
		t.Fatalf("mints = %+v, want one, exactly the read set on [widgets]", mints)
	}
	if want := map[string]string{"security_events": "read", "vulnerability_alerts": "read", "metadata": "read"}; !maps.Equal(mints[0].Permissions, want) {
		t.Fatalf("read mint = %v, want %v", mints[0].Permissions, want)
	}
	var listed bool
	for _, r := range requests {
		if strings.HasPrefix(r, "GET /api/v3/repos/acme/widgets/code-scanning/alerts?") {
			listed = strings.Contains(r, "ref=refs%2Fheads%2Fmain")
		}
	}
	if !listed {
		t.Fatalf("requests %v: the list must read refs/heads/main, the default branch fully qualified", requests)
	}
}

// Two repositories and two bots on one installation (F2): a grant reads
// its own repository only, refused before any forge call otherwise, and a
// bot that does not declare the scope holds no read capability.
//
// Mutation witnessed: the repo check removed from
// authorizeSecurityAlertsCall → red (gadgets is read).
func TestSecurityAlerts_AGrantReadsItsOwnRepositoryOnly(t *testing.T) {
	w := newAlertsWorld(t)
	sb := w.schedule(t, "sch-1", "integ1", nil)
	vars := w.launch(t, sb, securityManifest("read"), "run-1")
	w.f.reset()
	code, out, _ := w.readAlerts(t, vars[forgePublishVarToken], "run-1", "acme/gadgets", "code_scanning", nil)
	if code != http.StatusForbidden || out.Code != alertsRefusedRepo {
		t.Fatalf("cross-repo read = %d %+v, want 403 %s", code, out, alertsRefusedRepo)
	}
	w.assertForgeUntouched(t)

	// The sibling repository's own posture grant reads its own alerts.
	sb2 := w.schedule(t, "sch-2", "integ2", nil)
	vars2 := w.launch(t, sb2, securityManifest("read"), "run-2")
	if code, out, raw := w.readAlerts(t, vars2[forgePublishVarToken], "run-2", "acme/gadgets", "code_scanning", nil); code != http.StatusOK || out.Count == nil || *out.Count != 1 {
		t.Fatalf("gadgets read = %d %s, want its one alert", code, raw)
	}

	// A dispatch bot on the same integration holds no alert capability.
	dispatch := &bundle.Manifest{Forge: &bundle.ForgeRequirements{TokenScopes: map[string]string{bundle.ForgeScopeActions: "write"}}}
	sb3 := cloudsched.ScheduledBot{ID: "sch-3", TenantID: "team1", BotID: "workflow-kick", RepoIntegrationID: "integ1", Vars: map[string]string{"workflow": "renovate.yml"}}
	dv, minted, err := w.s.scheduledRunGrant(context.Background(), sb3, dispatch, maps.Clone(sb3.Vars))
	if err != nil || minted == "" {
		t.Fatalf("dispatch grant = (%q, %v)", minted, err)
	}
	w.holdRun(t, "run-3", "sch-3", dv, store.RunTrustDefault)
	w.f.reset()
	code, out, _ = w.readAlerts(t, dv[forgePublishVarToken], "run-3", "acme/widgets", "code_scanning", nil)
	if code != http.StatusForbidden || out.Code != alertsRefusedNoCapability {
		t.Fatalf("a dispatch grant reading alerts = %d %+v, want 403 %s", code, out, alertsRefusedNoCapability)
	}
	w.assertForgeUntouched(t)
}

// A list is complete or refused: every page along the Link header, and a
// page the forge did not serve or a next link off its host refuses the
// whole read, never a partial list a posture reader would take for
// resolutions.
//
// Mutations witnessed: walkPages returning nil on a page-2 failure → red on
// the 502 case; DoFullURL's API-base check removed → red on the off-host
// case (the client follows the link, the walk "completes" with 2 alerts, and
// the bearer reaches the other host).
func TestSecurityAlerts_AListIsCompleteOrRefused(t *testing.T) {
	w := newAlertsWorld(t)
	sb := w.schedule(t, "sch-1", "integ1", nil)
	vars := w.launch(t, sb, securityManifest("read"), "run-1")
	tok := vars[forgePublishVarToken]
	w.f.mu.Lock()
	w.f.pageSize = 2
	w.f.mu.Unlock()

	code, out, raw := w.readAlerts(t, tok, "run-1", "acme/widgets", "code_scanning", nil)
	if code != http.StatusOK || out.Count == nil || *out.Count != 5 {
		t.Fatalf("paged read = %d %s, want the 5 open alerts of the default branch across 3 pages", code, raw)
	}

	w.f.mu.Lock()
	w.f.pageFault = 2
	w.f.mu.Unlock()
	code, _, raw = w.readAlerts(t, tok, "run-1", "acme/widgets", "code_scanning", nil)
	var five map[string]any
	_ = json.Unmarshal([]byte(raw), &five)
	if code != http.StatusBadGateway || five["error_code"] != alertsIncompleteRead {
		t.Fatalf("read with page 2 failing = %d %s, want 502 %s", code, raw, alertsIncompleteRead)
	}

	w.f.mu.Lock()
	w.f.pageFault, w.f.offHostLink = 0, true
	w.f.mu.Unlock()
	code, _, raw = w.readAlerts(t, tok, "run-1", "acme/widgets", "code_scanning", nil)
	_ = json.Unmarshal([]byte(raw), &five)
	if code != http.StatusBadGateway || five["error_code"] != alertsIncompleteRead {
		t.Fatalf("read with an off-host next link = %d %s, want 502 %s", code, raw, alertsIncompleteRead)
	}
	w.f.mu.Lock()
	leaked := append([]string(nil), w.f.leaked...)
	w.f.mu.Unlock()
	if len(leaked) != 0 {
		t.Fatalf("the client followed the off-host link: %v", leaked)
	}

	w.f.mu.Lock()
	w.f.offHostLink = false
	w.f.mu.Unlock()
	code, _, raw = w.readAlerts(t, tok, "run-1", "acme/widgets", "code_scanning", map[string]any{"max_pages": 1})
	_ = json.Unmarshal([]byte(raw), &five)
	if code != http.StatusBadGateway || five["error_code"] != alertsIncompleteRead {
		t.Fatalf("read past max_pages = %d %s, want 502 %s", code, raw, alertsIncompleteRead)
	}
}

// The cursor stops the walk at the first alert updated before it, and the
// terminal states are read when asked for: a vanished alert is reconciled
// from what the forge says it became, never assumed fixed.
func TestSecurityAlerts_TheCursorAndTheTerminalStates(t *testing.T) {
	w := newAlertsWorld(t)
	sb := w.schedule(t, "sch-1", "integ1", nil)
	vars := w.launch(t, sb, securityManifest("read"), "run-1")
	tok := vars[forgePublishVarToken]
	code, out, raw := w.readAlerts(t, tok, "run-1", "acme/widgets", "code_scanning", map[string]any{"updated_since": alertsEpoch.Add(-90 * time.Minute)})
	if code != http.StatusOK || out.Count == nil || *out.Count != 2 {
		t.Fatalf("read since -90m = %d %s, want alerts 1 and 2", code, raw)
	}
	code, out, raw = w.readAlerts(t, tok, "run-1", "acme/widgets", "code_scanning", map[string]any{"states": []string{"fixed", "dismissed"}})
	if code != http.StatusOK || out.Count == nil || *out.Count != 1 || alertsOf(out)[0].Number != 5 || alertsOf(out)[0].State != "fixed" {
		t.Fatalf("terminal read = %d %s, want alert 5, fixed", code, raw)
	}
	code, out, raw = w.readAlerts(t, tok, "run-1", "acme/widgets", "dependabot", nil)
	if code != http.StatusOK || out.Count == nil || *out.Count != 2 || alertsOf(out)[0].Package == nil || alertsOf(out)[0].Package.FirstPatched != "4.17.21" {
		t.Fatalf("dependabot read = %d %s, want 2 alerts with their first patched version", code, raw)
	}
}

// A producer that is not switched on is a channel fact, typed apart from a
// failed read; the analyses list says which channels published, and when.
func TestSecurityAlerts_ADisabledProducerAndTheAnalyses(t *testing.T) {
	w := newAlertsWorld(t)
	sb := w.schedule(t, "sch-1", "integ1", nil)
	vars := w.launch(t, sb, securityManifest("read"), "run-1")
	tok := vars[forgePublishVarToken]

	code, _, raw := w.post(t, forgeSecurityAlertsPath, tok, map[string]any{"run_id": "run-1", "repo": "acme/widgets", "kind": "analyses", "created_since": alertsEpoch.Add(-60 * 24 * time.Hour)})
	var an securityAlertsResponse
	_ = json.Unmarshal([]byte(raw), &an)
	if code != http.StatusOK || an.Analyses == nil || len(*an.Analyses) != 2 || (*an.Analyses)[1].Tool != "govulncheck" {
		t.Fatalf("analyses = %d %s, want both uploads", code, raw)
	}

	w.f.mu.Lock()
	w.f.disabled["dependabot"] = true
	w.f.disabled["code_scanning"] = true
	w.f.mu.Unlock()
	for _, source := range []string{"dependabot", "code_scanning"} {
		code, out, raw := w.readAlerts(t, tok, "run-1", "acme/widgets", source, nil)
		if code != http.StatusUnprocessableEntity || out.Code != alertsProducerDisabled {
			t.Fatalf("%s disabled = %d %s, want 422 %s", source, code, raw, alertsProducerDisabled)
		}
	}
}

// ---------------------------------------------------------------------------
// Admission.

// A tick that cannot be served is refused typed before the run starts, and
// before any forge call when the connection itself cannot serve: no
// integration, another provider, a PAT connection.
//
// Mutation witnessed: the securityAlertsSupported call removed from
// securityAlertsAdmission → red on the GitLab case (a mint is attempted).
func TestSecurityAlerts_AdmissionRefusesWhatTheSurfaceCannotServe(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*forge.Connection)
		row  func(*cloudsched.ScheduledBot)
		code string
	}{
		{name: "no integration", row: func(sb *cloudsched.ScheduledBot) { sb.RepoIntegrationID = "" }, code: securityAdmissionNoIntegration},
		{name: "gitlab", edit: func(c *forge.Connection) { c.Provider = forge.ProviderGitLab }, code: securityAdmissionUnsupported},
		{name: "forgejo", edit: func(c *forge.Connection) { c.Provider = forge.ProviderForgejo }, code: securityAdmissionUnsupported},
		{name: "github pat", edit: func(c *forge.Connection) { c.Kind = forge.KindPAT }, code: securityAdmissionUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAlertsWorld(t)
			if tc.edit != nil {
				conn := w.conn
				tc.edit(&conn)
				if err := w.conns.Update(context.Background(), conn); err != nil {
					t.Fatal(err)
				}
			}
			sb := w.schedule(t, "sch-1", "integ1", nil)
			if tc.row != nil {
				tc.row(&sb)
			}
			w.f.reset()
			_, minted, err := w.s.scheduledRunGrant(context.Background(), sb, securityManifest("write"), map[string]string{})
			var adm *securityAdmissionError
			if !errors.As(err, &adm) || adm.Code != tc.code || minted != "" {
				t.Fatalf("tick = (%q, %v), want refused %s", minted, err, tc.code)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// The admission is strict and mode-aware: an unknown grant is refused (not
// attempted), a read-only installation serves a dry_run row and is refused
// an enforce row, a permission withdrawn since it was recorded is refused
// on its live re-read, and a mint the forge refuses is typed.
//
// Mutations witnessed: securityAlertsGranted short-circuiting on an empty
// stored grant (installationGrants' "unknown is fine") → red on "unknown
// grant"'s reason (the mint's generic refusal replaces the remedy);
// needWrite pinned false → red on "read-only + enforce".
func TestSecurityAlerts_AdmissionIsStrictAndModeAware(t *testing.T) {
	readOnly := map[string]string{"contents": "write", "metadata": "read", "security_events": "read", "vulnerability_alerts": "read"}
	for _, tc := range []struct {
		name       string
		stored     map[string]string
		live       map[string]string
		mode       string
		repo       string
		wantCode   string
		wantReason string
	}{
		// Only the strict pre-check says "unknown" and names the remedy: a
		// lenient one would leave it to the mint's generic refusal.
		{name: "unknown grant", stored: map[string]string{}, live: map[string]string{}, mode: "dry_run", wantCode: securityAdmissionPermission, wantReason: "grant is unknown"},
		{name: "read-only + dry_run", stored: readOnly, live: readOnly, mode: "dry_run"},
		{name: "read-only + enforce", stored: readOnly, live: readOnly, mode: "enforce", wantCode: securityAdmissionPermission, wantReason: "add 'Code scanning alerts' and 'Dependabot alerts'"},
		// The stored grant still says write: the mint, the forge's own
		// authority, refuses what the installation no longer grants.
		{name: "withdrawn since recorded", stored: nil, live: map[string]string{"contents": "write", "metadata": "read"}, mode: "dry_run", wantCode: securityAdmissionPermission},
		{name: "repository left the installation", mode: "dry_run", repo: "gone", wantCode: securityAdmissionCredential},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAlertsWorld(t)
			conn := w.conn
			if tc.stored != nil {
				conn.GrantedPermissions = tc.stored
				if len(tc.stored) == 0 {
					// A connection recorded with an empty set: the stored
					// grant holds nothing, so the live one is asked.
					conn.GrantedPermissions = map[string]string{}
				}
			}
			if err := w.conns.Update(context.Background(), conn); err != nil {
				t.Fatal(err)
			}
			if tc.live != nil {
				w.f.mu.Lock()
				w.f.granted = tc.live
				w.f.mu.Unlock()
			}
			if tc.repo != "" {
				if err := w.s.forgeIntegrations.Update(context.Background(), forge.RepoIntegration{ID: "integ1", TenantID: "team1", ConnectionID: "conn1", RepoFullName: "acme/" + tc.repo}); err != nil {
					t.Fatal(err)
				}
			}
			sb := w.schedule(t, "sch-1", "integ1", map[string]string{securityAlertsModeVar: tc.mode})
			_, minted, err := w.s.scheduledRunGrant(context.Background(), sb, securityManifest("write"), maps.Clone(sb.Vars))
			if tc.wantCode == "" {
				if err != nil || minted == "" {
					t.Fatalf("tick = (%q, %v), want admitted", minted, err)
				}
				return
			}
			var adm *securityAdmissionError
			if !errors.As(err, &adm) || adm.Code != tc.wantCode || minted != "" || !strings.Contains(adm.Reason, tc.wantReason) {
				t.Fatalf("tick = (%q, %v), want refused %s naming %q", minted, err, tc.wantCode, tc.wantReason)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The dismissal.

// The whole dismissal, end to end: an enforce row, an admitted item, a
// re-read before acting, a token minted for that one call with exactly the
// family's write permission on exactly the grant's repository, the PATCH with
// the reason and a server-written comment naming the bot and the run, and an
// audit row before and after.
//
// Mutations witnessed: SecurityAlertDismissInstallationPermissions(code
// scanning) asking vulnerability_alerts too → red on the exact mint; the
// post-dismissal auditSystem call removed → red on the audit.
func TestSecurityAlerts_AnEnforceRowDismissesWithANarrowTokenAndAudits(t *testing.T) {
	w, tok := enforced(t, nil)
	st := audit.NewMemoryStore()
	w.s.auditStore = st
	code, out, raw := w.dismiss(t, tok, "run-1",
		dismissAlertItem{Source: "code_scanning", Number: 1, Reason: "used in tests", ExpectedSeverity: "high", Note: "only in testdata/\nfixtures"},
		dismissAlertItem{Source: "dependabot", Number: 11, Reason: "not_used", ExpectedSeverity: "high"})
	if code != http.StatusOK || len(out.Results) != 2 || !out.Results[0].Dismissed || !out.Results[1].Dismissed {
		t.Fatalf("dismissal = %d %s, want both dismissed", code, raw)
	}
	mints, patches, _ := w.f.snapshot()
	wantMints := []map[string]string{
		{"security_events": "write", "metadata": "read"},
		{"vulnerability_alerts": "write", "metadata": "read"},
	}
	if len(mints) != 2 {
		t.Fatalf("mints = %+v, want one per family", mints)
	}
	for i, m := range mints {
		if !maps.Equal(m.Permissions, wantMints[i]) || !slices.Equal(m.Repositories, []string{"widgets"}) {
			t.Fatalf("mint %d = %+v, want exactly %v on [widgets]", i, m, wantMints[i])
		}
	}
	if len(patches) != 2 || patches[0].Reason != "used in tests" || patches[1].Reason != "not_used" {
		t.Fatalf("patches = %+v, want the two reasons", patches)
	}
	if c := patches[0].Comment; !strings.HasPrefix(c, "Dismissed by iterion bot security-posture (run https://iterion.example/") || !strings.HasSuffix(c, ": only in testdata/ fixtures") {
		t.Fatalf("comment = %q, want the bot, the run link and the cleaned note", c)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		before, _ := st.ListByTenant(context.Background(), "team1", audit.Page{Action: auditActionSecurityAlertAttempt})
		after, _ := st.ListByTenant(context.Background(), "team1", audit.Page{Action: auditActionSecurityAlertDismiss})
		var done int
		for _, e := range after {
			if e.TargetID == "run-1" && e.Meta["dismissed"] == true {
				done++
			}
		}
		if len(before) == 2 && done == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit rows: %d attempts, %d dismissals, want 2 and 2", len(before), done)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The mode's authority is the row that launched the run, read at the call:
// a row back on dry_run, a deleted row, a disabled row, a run another row
// launched, and an invalid cap are each refused whole, before any forge call.
//
// Mutations witnessed (one per case): the mode comparison removed → red on
// "row back on dry_run"; the ErrNotFound branch removed (the zero row falls
// to the identity check) → red on "row deleted"'s reason; the identity check
// removed → red on "row rebound to another bot"; the Disabled check removed
// → red on "row disabled"; the run-source comparison removed → red on
// "another row's run".
func TestSecurityAlerts_TheRowIsTheModesAuthorityAtTheCall(t *testing.T) {
	item := dismissAlertItem{Source: "code_scanning", Number: 1, Reason: "false positive", ExpectedSeverity: "high"}
	for _, tc := range []struct {
		name   string
		edit   func(t *testing.T, w *alertsWorld)
		code   string
		reason string
	}{
		{name: "row back on dry_run", code: dismissRefusedNotEnforce, reason: `pins security_alerts_mode="dry_run"`, edit: func(t *testing.T, w *alertsWorld) {
			v := map[string]string{securityAlertsModeVar: "dry_run"}
			if _, err := w.scheds.Update(context.Background(), "sch-1", cloudsched.SchedulePatch{Vars: &v}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "row deleted", code: dismissRefusedNotEnforce, reason: "no longer exists", edit: func(t *testing.T, w *alertsWorld) {
			if err := w.scheds.Delete(context.Background(), "sch-1"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "row disabled", code: dismissRefusedNotEnforce, reason: "is disabled", edit: func(t *testing.T, w *alertsWorld) {
			off := true
			if _, err := w.scheds.Update(context.Background(), "sch-1", cloudsched.SchedulePatch{Disabled: &off}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "another row's run", code: dismissRefusedNotEnforce, reason: "was not launched by", edit: func(t *testing.T, w *alertsWorld) {
			run, err := w.runs.LoadRun(context.Background(), "run-1")
			if err != nil {
				t.Fatal(err)
			}
			run.Source = &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: "sch-other"}
			if err := w.runs.SaveRun(context.Background(), run); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "row rebound to another bot", code: dismissRefusedNotEnforce, reason: "no longer this grant's", edit: func(t *testing.T, w *alertsWorld) {
			if err := w.scheds.Delete(context.Background(), "sch-1"); err != nil {
				t.Fatal(err)
			}
			if err := w.scheds.Create(context.Background(), cloudsched.ScheduledBot{ID: "sch-1", TenantID: "team1", BotID: "other-bot", RepoIntegrationID: "integ1", Cron: "17 6 * * 1", Vars: map[string]string{securityAlertsModeVar: "enforce"}}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "invalid cap", code: dismissRefusedCapInvalid, reason: "not a non-negative integer", edit: func(t *testing.T, w *alertsWorld) {
			v := map[string]string{securityAlertsModeVar: "enforce", securityAlertsMaxDismissalsVar: "lots"}
			if _, err := w.scheds.Update(context.Background(), "sch-1", cloudsched.SchedulePatch{Vars: &v}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, tok := enforced(t, nil)
			tc.edit(t, w)
			code, out, raw := w.dismiss(t, tok, "run-1", item)
			if code != http.StatusForbidden || out.Code != tc.code || len(out.Results) != 0 || !strings.Contains(out.Reason, tc.reason) {
				t.Fatalf("dismissal = %d %s, want 403 %s naming %q, and no result", code, raw, tc.code, tc.reason)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// Each item guard alone: a reason that accepts a risk, a critical alert, an
// alert with no security severity, a severity changed since the bot judged
// it, an alert no longer open. Each is refused with its own code and no
// dismissal is applied.
//
// Mutations witnessed (one per row): "won't fix" added to the code-scanning
// policy → red on "risk-accepting reason"; the critical check removed → red
// on "critical"; the unknown-severity check removed → red on "no security
// severity"; the expected-severity comparison removed → red on "changed";
// the open check removed → red on "not open".
func TestSecurityAlerts_EachItemGuardRefusesAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		item dismissAlertItem
		code string
	}{
		{name: "risk-accepting reason", item: dismissAlertItem{Source: "code_scanning", Number: 1, Reason: "won't fix", ExpectedSeverity: "high"}, code: dismissItemReasonRefused},
		{name: "risk-accepting dependabot reason", item: dismissAlertItem{Source: "dependabot", Number: 11, Reason: "tolerable_risk", ExpectedSeverity: "high"}, code: dismissItemReasonRefused},
		{name: "critical", item: dismissAlertItem{Source: "code_scanning", Number: 2, Reason: "false positive", ExpectedSeverity: "critical"}, code: dismissItemCritical},
		{name: "critical dependabot", item: dismissAlertItem{Source: "dependabot", Number: 12, Reason: "inaccurate", ExpectedSeverity: "critical"}, code: dismissItemCritical},
		{name: "no security severity", item: dismissAlertItem{Source: "code_scanning", Number: 3, Reason: "false positive", ExpectedSeverity: ""}, code: dismissItemSeverityUnknown},
		{name: "changed", item: dismissAlertItem{Source: "code_scanning", Number: 4, Reason: "false positive", ExpectedSeverity: "low"}, code: dismissItemSeverityChanged},
		{name: "not open", item: dismissAlertItem{Source: "code_scanning", Number: 5, Reason: "false positive", ExpectedSeverity: "high"}, code: dismissItemNotOpen},
		{name: "gone", item: dismissAlertItem{Source: "code_scanning", Number: 99, Reason: "false positive", ExpectedSeverity: "high"}, code: alertsRefusedNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, tok := enforced(t, nil)
			code, out, raw := w.dismiss(t, tok, "run-1", tc.item)
			if code != http.StatusOK || len(out.Results) != 1 || out.Results[0].Dismissed || out.Results[0].Code != tc.code {
				t.Fatalf("dismissal = %d %s, want 200 with one result refused %s", code, raw, tc.code)
			}
			w.assertNoPatch(t)
		})
	}
}

// The claims on the grant: an alert is claimed once per grant, and a grant
// stops at the row's cap, both recorded before the forge is asked, on both
// grant stores (the Valkey one is the cloud twin).
//
// Mutations witnessed: the repeat check removed from claimAlertDismissal →
// red on the second call; the cap check removed → red on the cap.
func TestSecurityAlerts_TheGrantClaimsEachAlertOnceUnderTheRowsCap(t *testing.T) {
	for _, valkey := range []bool{false, true} {
		t.Run(fmt.Sprintf("valkey=%v", valkey), func(t *testing.T) {
			w := newAlertsWorld(t)
			if valkey {
				_, rdb := newTestRedis(t)
				w.s.forgePublishTokens = newValkeyForgePublishTokenStore(rdb, nil)
			}
			sb := w.schedule(t, "sch-1", "integ1", map[string]string{securityAlertsModeVar: "enforce", securityAlertsMaxDismissalsVar: "1"})
			vars := w.launch(t, sb, securityManifest("write"), "run-1")
			tok := vars[forgePublishVarToken]
			g, _ := w.s.forgePublishTokens.lookup(tok)
			if g.ScheduleID != "sch-1" || g.RepoIntegrationID != "integ1" {
				t.Fatalf("stored grant = %+v, want its schedule row and integration kept", g)
			}
			code, out, raw := w.dismiss(t, tok, "run-1",
				dismissAlertItem{Source: "code_scanning", Number: 1, Reason: "false positive", ExpectedSeverity: "high"},
				dismissAlertItem{Source: "code_scanning", Number: 4, Reason: "false positive", ExpectedSeverity: "medium"})
			if code != http.StatusOK || len(out.Results) != 2 || !out.Results[0].Dismissed || out.Results[1].Code != dismissItemCapReached {
				t.Fatalf("dismissal = %d %s, want the first dismissed and the second at the cap", code, raw)
			}
			v := map[string]string{securityAlertsModeVar: "enforce", securityAlertsMaxDismissalsVar: "5"}
			if _, err := w.scheds.Update(context.Background(), "sch-1", cloudsched.SchedulePatch{Vars: &v}); err != nil {
				t.Fatal(err)
			}
			_, out, raw = w.dismiss(t, tok, "run-1", dismissAlertItem{Source: "code_scanning", Number: 1, Reason: "false positive", ExpectedSeverity: "high"})
			if len(out.Results) != 1 || out.Results[0].Code != dismissItemRepeat {
				t.Fatalf("second dismissal of #1 = %s, want %s", raw, dismissItemRepeat)
			}
			g, _ = w.s.forgePublishTokens.lookup(tok)
			if len(g.AlertDismissals) != 1 || g.AlertDismissals[0].Number != 1 || g.AlertDismissals[0].RunID != "run-1" {
				t.Fatalf("claims = %+v, want #1 by run-1 only", g.AlertDismissals)
			}
			if _, patches, _ := w.f.snapshot(); len(patches) != 1 {
				t.Fatalf("patches = %+v, want one", patches)
			}
		})
	}
}

// A refusal decided before the PATCH releases its claim: it takes no cap
// slot and does not block a retry after a re-triage. Once the PATCH is
// attempted the claim stays: an unconfirmed dismissal is never retried
// through the grant. On both grant stores.
//
// Mutation witnessed: the release in dismissOneAlert's refuse removed → red
// on the cap scenario (#1 refused cap_reached) and the retry scenario (#4
// refused repeat).
func TestSecurityAlerts_ARefusalBeforeThePatchReleasesItsClaim(t *testing.T) {
	item := func(n int, sev string) dismissAlertItem {
		return dismissAlertItem{Source: "code_scanning", Number: n, Reason: "false positive", ExpectedSeverity: sev}
	}
	world := func(t *testing.T, valkey bool, rowVars map[string]string) (*alertsWorld, string) {
		w := newAlertsWorld(t)
		if valkey {
			_, rdb := newTestRedis(t)
			w.s.forgePublishTokens = newValkeyForgePublishTokenStore(rdb, nil)
		}
		vars := map[string]string{securityAlertsModeVar: "enforce"}
		maps.Copy(vars, rowVars)
		sb := w.schedule(t, "sch-1", "integ1", vars)
		minted := w.launch(t, sb, securityManifest("write"), "run-1")
		w.f.reset()
		return w, minted[forgePublishVarToken]
	}
	for _, valkey := range []bool{false, true} {
		t.Run(fmt.Sprintf("valkey=%v/a refusal takes no cap slot", valkey), func(t *testing.T) {
			w, tok := world(t, valkey, map[string]string{securityAlertsMaxDismissalsVar: "1"})
			_, out, raw := w.dismiss(t, tok, "run-1", item(2, "critical"), item(1, "high"))
			if len(out.Results) != 2 || out.Results[0].Code != dismissItemCritical || !out.Results[1].Dismissed {
				t.Fatalf("dismissal = %s, want #2 refused critical and #1 dismissed under a cap of 1", raw)
			}
		})
		t.Run(fmt.Sprintf("valkey=%v/a re-triaged item is retried", valkey), func(t *testing.T) {
			w, tok := world(t, valkey, nil)
			_, out, raw := w.dismiss(t, tok, "run-1", item(4, "low"))
			if len(out.Results) != 1 || out.Results[0].Code != dismissItemSeverityChanged {
				t.Fatalf("first call = %s, want severity_changed", raw)
			}
			_, out, raw = w.dismiss(t, tok, "run-1", item(4, "medium"))
			if len(out.Results) != 1 || !out.Results[0].Dismissed {
				t.Fatalf("retry after re-triage = %s, want dismissed", raw)
			}
		})
		t.Run(fmt.Sprintf("valkey=%v/an attempted PATCH keeps its claim", valkey), func(t *testing.T) {
			w, tok := world(t, valkey, nil)
			w.f.mu.Lock()
			w.f.patchFault = "502"
			w.f.mu.Unlock()
			_, out, raw := w.dismiss(t, tok, "run-1", item(1, "high"))
			if len(out.Results) != 1 || out.Results[0].Code != dismissItemUnconfirmed {
				t.Fatalf("first call = %s, want unconfirmed", raw)
			}
			_, out, raw = w.dismiss(t, tok, "run-1", item(1, "high"))
			if len(out.Results) != 1 || out.Results[0].Code != dismissItemRepeat {
				t.Fatalf("retry of an unconfirmed dismissal = %s, want repeat", raw)
			}
		})
	}
}

// Alerts are the default branch's (ADR-177 §2): a code-scanning alert with no
// instance on the default branch is neither read one by one nor dismissed,
// while an alert present on it whose most recent instance is on a pull
// request is, since the instance list is the oracle, not the most recent ref.
// An empty list says so with an empty array.
//
// Mutations witnessed: the default-branch instance check removed from
// GetSecurityAlert → red on #6 read and dismissed; the check made a
// most_recent_instance comparison → red on #7 refused; omitempty restored on
// the alerts list → red on the empty array.
func TestSecurityAlerts_AlertsAreTheDefaultBranchs(t *testing.T) {
	w, tok := enforced(t, nil)
	code, _, raw := w.post(t, forgeSecurityAlertsPath, tok, map[string]any{"run_id": "run-1", "repo": "acme/widgets", "kind": "alert", "source": "code_scanning", "number": 6})
	var one securityAlertsResponse
	_ = json.Unmarshal([]byte(raw), &one)
	if code != http.StatusUnprocessableEntity || one.Code != alertsNotOnDefaultBranch {
		t.Fatalf("read of a feature-only alert = %d %s, want 422 %s", code, raw, alertsNotOnDefaultBranch)
	}
	_, out, raw := w.dismiss(t, tok, "run-1",
		dismissAlertItem{Source: "code_scanning", Number: 6, Reason: "false positive", ExpectedSeverity: "high"},
		dismissAlertItem{Source: "code_scanning", Number: 7, Reason: "false positive", ExpectedSeverity: "high"})
	if len(out.Results) != 2 || out.Results[0].Code != alertsNotOnDefaultBranch || !out.Results[1].Dismissed {
		t.Fatalf("dismissal = %s, want #6 refused %s and #7 dismissed", raw, alertsNotOnDefaultBranch)
	}
	if _, patches, _ := w.f.snapshot(); len(patches) != 1 || patches[0].Number != 7 {
		t.Fatalf("patches = %+v, want #7 only", patches)
	}

	w.f.mu.Lock()
	w.f.dependabot["widgets"] = nil
	w.f.mu.Unlock()
	code, _, raw = w.post(t, forgeSecurityAlertsPath, tok, map[string]any{"run_id": "run-1", "repo": "acme/widgets", "kind": "alerts", "source": "dependabot"})
	if code != http.StatusOK || !strings.Contains(raw, `"alerts":[]`) || !strings.Contains(raw, `"count":0`) {
		t.Fatalf("empty list = %d %s, want alerts [] and count 0", code, raw)
	}
}

// What the forge answers decides the result: a refusal is typed as the
// forge's, and a write whose answer was lost is unconfirmed, never
// dismissed and never retried.
func TestSecurityAlerts_TheForgesAnswerDecidesTheResult(t *testing.T) {
	for fault, want := range map[string]string{"422": dismissItemRefusedByForge, "502": dismissItemUnconfirmed} {
		t.Run(fault, func(t *testing.T) {
			w, tok := enforced(t, nil)
			w.f.mu.Lock()
			w.f.patchFault = fault
			w.f.mu.Unlock()
			code, out, raw := w.dismiss(t, tok, "run-1", dismissAlertItem{Source: "code_scanning", Number: 1, Reason: "false positive", ExpectedSeverity: "high"})
			if code != http.StatusOK || len(out.Results) != 1 || out.Results[0].Dismissed || out.Results[0].Code != want {
				t.Fatalf("dismissal with a %s = %d %s, want %s", fault, code, raw, want)
			}
		})
	}
}

// Every request-level answer that is not a result carries its typed code,
// the pre-grant ones included.
//
// Mutations witnessed: the missing-header refusal written untyped
// (httpError) → red; runIsOver skipped → red on "run over".
func TestSecurityAlerts_EveryAnswerIsTyped(t *testing.T) {
	w, tok := enforced(t, nil)
	run2Vars := map[string]string{forgePublishVarToken: tok}
	w.holdRun(t, "run-fork", "sch-1", run2Vars, store.RunTrustFork)
	w.holdRun(t, "run-over", "sch-1", run2Vars, store.RunTrustDefault)
	over, _ := w.runs.LoadRun(context.Background(), "run-over")
	over.Status = store.RunStatusFinished
	if err := w.runs.SaveRun(context.Background(), over); err != nil {
		t.Fatal(err)
	}
	read := `{"run_id":"run-1","repo":"acme/widgets","kind":"alerts","source":"code_scanning"}`
	for _, tc := range []struct {
		name, path, token, body string
		status                  int
		code                    string
	}{
		{"no bearer", forgeSecurityAlertsPath, "", read, http.StatusUnauthorized, alertsRefusedNoToken},
		{"unknown grant", forgeSecurityAlertsPath, "nope", read, http.StatusUnauthorized, alertsRefusedUnknownGrant},
		{"unknown field", forgeSecurityAlertsPath, tok, `{"run_id":"run-1","repo":"acme/widgets","kind":"alerts","source":"code_scanning","ref":"refs/heads/dev"}`, http.StatusBadRequest, alertsRefusedBadRequest},
		{"bad kind", forgeSecurityAlertsPath, tok, `{"run_id":"run-1","repo":"acme/widgets","kind":"everything"}`, http.StatusBadRequest, alertsRefusedBadRequest},
		{"bad source", forgeSecurityAlertsPath, tok, `{"run_id":"run-1","repo":"acme/widgets","kind":"alerts","source":"snyk"}`, http.StatusBadRequest, alertsRefusedBadRequest},
		{"another run", forgeSecurityAlertsPath, tok, `{"run_id":"run-ghost","repo":"acme/widgets","kind":"alerts","source":"code_scanning"}`, http.StatusForbidden, alertsRefusedRun},
		{"untrusted run", forgeSecurityAlertsPath, tok, `{"run_id":"run-fork","repo":"acme/widgets","kind":"alerts","source":"code_scanning"}`, http.StatusForbidden, grantUntrustedRunReason},
		{"run over", forgeSecurityAlertsPath, tok, `{"run_id":"run-over","repo":"acme/widgets","kind":"alerts","source":"code_scanning"}`, http.StatusForbidden, alertsRefusedRunOver},
		{"dismiss no bearer", forgeDismissAlertsPath, "", `{"run_id":"run-1","repo":"acme/widgets","dismissals":[]}`, http.StatusUnauthorized, alertsRefusedNoToken},
		{"dismiss empty", forgeDismissAlertsPath, tok, `{"run_id":"run-1","repo":"acme/widgets","dismissals":[]}`, http.StatusBadRequest, alertsRefusedBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.f.reset()
			code, out, raw := w.post(t, tc.path, tc.token, tc.body)
			if code != tc.status || out["code"] != tc.code {
				t.Fatalf("%s = %d %s, want %d %s", tc.name, code, raw, tc.status, tc.code)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// The manifest cannot switch dismissals on or raise their cap: only the
// schedule row, written by a team admin, does.
//
// The names are reserved in EVERY manifest, scope or not: provisioning
// carries a row's vars across versions, so a default stamped by a version
// that did not declare the scope yet would switch dismissals on when a later
// one adds it (Revi's question on 98b3bb62d). A bot's own generic `mode`
// stays its own.
//
// Mutation witnessed: the scope check restored in front of the loop → red on
// the manifest that declares no scope.
func TestSecurityAlerts_AManifestNeverDefaultsTheModeToEnforce(t *testing.T) {
	head := func(scope bool) string {
		h := "name: p\nversion: 0.1.0\n"
		if scope {
			h += "forge:\n  token_scopes:\n    security_alerts: write\n"
		}
		return h + "invocations:\n  - kind: schedule\n    schedule:\n      suggested_cron: \"17 6 * * 1\"\n      default_vars:\n        "
	}
	for _, scope := range []bool{true, false} {
		for _, defaults := range []string{"security_alerts_mode: enforce", "security_alerts_mode: dry_run", "security_alerts_max_dismissals: \"50\""} {
			if _, err := bundle.DecodeManifest([]byte(head(scope)+defaults+"\n"), "test"); err == nil || !strings.Contains(err.Error(), "reserved to a team admin") {
				t.Fatalf("manifest (scope %v) defaulting %q = %v, want refused", scope, defaults, err)
			}
		}
	}
	if _, err := bundle.DecodeManifest([]byte(head(true)+"mode: enforce\n"), "test"); err != nil {
		t.Fatalf("a bot's own generic mode = %v, want accepted (it is not the dismissal authority)", err)
	}
}

// The comment the server writes stays within the forge's limit and keeps
// the bot's note to one printable line.
func TestSecurityAlerts_TheDismissCommentIsBoundedAndPrintable(t *testing.T) {
	w, _ := enforced(t, nil)
	call := securityAlertsCall{grant: ForgePublishGrant{Bot: "security-posture"}, run: &store.Run{ID: "run-1"}}
	c := w.s.dismissComment(call, strings.Repeat("ab\x07\n", 400))
	if n := len([]rune(c)); n > forge.MaxDismissCommentLen {
		t.Fatalf("comment is %d characters, the forge takes %d", n, forge.MaxDismissCommentLen)
	}
	if strings.ContainsAny(c, "\x07\n") {
		t.Fatalf("comment %q keeps control characters", c)
	}
}
