package server

import (
	"context"
	"encoding/json"
	"github.com/SocialGouv/iterion/pkg/orgusage"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/configshare"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Only the model/queue boundary is replaced. The source really compiles and
// passes launch admission; all reads use the durable filesystem RunStore.
type editorialTestPublisher struct {
	tierPublisher
	t     *testing.T
	runs  *store.FilesystemRunStore
	calls int
}

// Capture the indexed store boundary through the real HTTP route. The empty
// window represents a team with no assistant runs, even if it has other bots.
type editorialWindowProbe struct {
	store.RunStore
	window store.RunWindow
	tenant string
}

func (p *editorialWindowProbe) Unwrap() store.RunStore { return p.RunStore }

// ObserveRunWindow is the indexed listing's seam (store.RunWindowObservingStore):
// the probe answers it itself, so the route is seen narrowing before it loads.
func (p *editorialWindowProbe) ObserveRunWindow(ctx context.Context, w store.RunWindow) ([]store.ListedRun, []store.SkippedRun, error) {
	p.window = w
	p.tenant, _ = store.TenantFromContext(ctx)
	return nil, nil, nil
}

func (p *editorialTestPublisher) SubmitLaunch(ctx context.Context, id string, spec runview.LaunchSpec, wf *ir.Workflow, _ *runview.CompiledSource) (runview.LaunchSubmission, error) {
	p.calls++
	if wf.Permission != "deny" || len(wf.PermissionAllow) != 0 || wf.AutoMemory != "off" || spec.AmbientContext != "none" || spec.RepoURL != "" || spec.ProjectPath != "" || spec.Permission != "deny" {
		p.t.Fatal("assistant isolation lost")
	}
	if spec.Source != editorialAssistantSource || wf.Name != editorialAssistantWorkflow || len(wf.Nodes) != 3 || wf.Nodes["editorial"] == nil || wf.Nodes["done"] == nil {
		p.t.Fatal("not the sealed single-agent program")
	}
	inputs := map[string]any{}
	for k, v := range spec.Vars {
		inputs[k] = v
	}
	run, err := p.runs.CreateRun(ctx, id, wf.Name, inputs)
	if err != nil {
		return runview.LaunchSubmission{}, err
	}
	run.TenantID, _ = store.TenantFromContext(ctx)
	run.OwnerID, _ = store.OwnerFromContext(ctx)
	run.WorkflowSource = spec.Source
	run.BotID = spec.BotID
	run.Status = store.RunStatusFinished
	var data editorialContext
	_ = json.Unmarshal([]byte(spec.Vars["context_json"]), &data)
	editorial := data.Draft
	if data.Operation == "propose" {
		editorial = "Des exemples concrets pour l’équipe."
	}
	run.Checkpoint = &store.Checkpoint{Outputs: map[string]map[string]any{"editorial": {"explanation": "Cibler les exemples utiles.", "editorial": editorial, "before": "Résumé général de cet extrait.", "after": "Conséquences concrètes pour l’équipe.", "private_internal": "must not escape"}}}
	err = p.runs.SaveRun(ctx, run)
	return runview.LaunchSubmission{Status: store.RunStatusFinished}, err
}

func TestEditorialConversationHTTP(t *testing.T) {
	testEditorialConversationHTTP(t, identity.RoleConfigEditor)
}

func TestCuratorEditorialConversationHTTP(t *testing.T) {
	testEditorialConversationHTTP(t, identity.RoleConfigCurator)
}

func testEditorialConversationHTTP(t *testing.T, role identity.Role) {
	f := teamTokenMintFixture(t)
	s := f.s
	ctx := context.Background()
	seedTeam(t, s, "t1", "pilot")
	user, err := f.svc.Register(ctx, "editorial@example.test", "editorial-test-password-9", "", "", "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	membership := identity.Membership{UserID: user.User.ID, TeamID: "t1", Role: role}
	if err = s.authStore().UpsertMembership(ctx, membership); err != nil {
		t.Fatal(err)
	}
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pub := &editorialTestPublisher{t: t, runs: rs}
	s.runs = newTestRunviewService(t, "", runview.WithStore(rs), runview.WithLaunchPublisher(pub))
	s.registerRunRoutes()
	file := &pilotFile{path: filepath.Join(t.TempDir(), "feed-watch.json")}
	if err = os.WriteFile(file.path, []byte(shareTestConfig), 0600); err != nil {
		t.Fatal(err)
	}
	s.configShareFC = func(context.Context, *configshare.Share) (forge.FileClient, error) { return file, nil }
	sh := &configshare.Share{ID: "vigie", TenantID: "t1", BotID: "feed-watch", Label: "Accessibilité", Category: "a11y", ConfigPath: "feed-watch.json", RepoURL: "https://github.com/pilot/fixture", RepoRef: "main", Enabled: true, AllowedPaths: []string{"categories.a11y.editorial"}, VisiblePaths: []string{"categories.a11y.editorial"}}
	if err = s.configShares.Create(ctx, sh); err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	activeTeam := "t1"
	call := func(method, path string, body any, status int) []byte {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, f.srv.URL+path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", f.srv.URL)
		if activeTeam != "" {
			req.Header.Set("X-Iterion-Team", activeTeam)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		if res.StatusCode != status {
			t.Fatalf("%s %s: %d want %d: %s", method, path, res.StatusCode, status, data)
		}
		return data
	}
	call("POST", "/api/auth/login", map[string]string{"email": "editorial@example.test", "password": "editorial-test-password-9"}, 200)
	if role == identity.RoleConfigCurator {
		activeTeam = ""
		call("POST", "/api/auth/me/team/t1", nil, 200)
		activeTeam = "t1"
		call("GET", "/api/teams/t1/config-editor/shares", nil, 200)
		for _, path := range []string{"/api/runs", "/api/bots", "/api/teams/t1", "/api/teams/t1/members"} {
			call("GET", path, nil, 403)
		}
		call("GET", "/api/auth/me", nil, 200)
		// Account credentials do not turn the curator into an operator.
		var minted struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(call("POST", "/api/me/tokens", map[string]any{"name": "curator fixture", "expires_in_days": 1}, 201), &minted); err != nil || minted.Token == "" {
			t.Fatal("mint curator credential")
		}
		for path, want := range map[string]int{"/api/teams/t1/config-editor/shares": 200, "/api/runs": 403, "/api/bots": 403} {
			req, _ := http.NewRequest("GET", f.srv.URL+path, nil)
			req.Header.Set("Authorization", "Bearer "+minted.Token)
			res, err := (&http.Client{}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != want {
				t.Fatalf("curator PAT %s: %d want %d", path, res.StatusCode, want)
			}
		}

	}
	const base = "/api/teams/t1/config-editor/shares/vigie/editorial"
	indexed := &editorialWindowProbe{RunStore: rs}
	scanService := s.runs
	s.runs = newTestRunviewService(t, "", runview.WithStore(indexed))
	call("GET", base, nil, 200)
	if indexed.window.Workflow != editorialAssistantWorkflow || indexed.tenant != "t1" {
		t.Fatalf("indexed listing must narrow before loading: workflow=%q tenant=%q", indexed.window.Workflow, indexed.tenant)
	}
	s.runs = scanService
	current, _ := file.read()
	request := editorialInput{Operation: "propose", SHA: current.SHA, Draft: "Initiale", Message: "Plus concret", RequestID: "request-0001"}
	launch := func(input editorialInput) string {
		t.Helper()
		var result struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(call("POST", base, input, 200), &result)
		if result.ID == "" {
			t.Fatal("missing id")
		}
		return result.ID
	}
	id := launch(request)
	if other := launch(request); other != id || pub.calls != 1 {
		t.Fatalf("retry relaunched: %s %s %d", id, other, pub.calls)
	}
	raw := call("GET", base, nil, 200)
	if !strings.Contains(string(raw), "Des exemples concrets") || strings.Contains(string(raw), "private_internal") {
		t.Fatalf("wrong projection: %s", raw)
	}
	call("POST", base+"/"+id+"/approve", nil, 409)
	request.Operation = "preview"
	request.Draft = "Des exemples concrets pour l’équipe."
	request.Message = ""
	request.Sample = "Une source décrit une amélioration d’accessibilité."
	request.RequestID = "request-0002"
	request.ParentID = id
	preview := launch(request)
	// Same execution output, wrong owner/source/tenant must not authorize it.
	run, _ := rs.LoadRun(ctx, preview)
	owner := run.OwnerID
	for _, mutation := range []string{"owner", "source", "tenant", "share"} {
		bad := *run
		bad.Inputs = map[string]any{}
		for k, v := range run.Inputs {
			bad.Inputs[k] = v
		}
		switch mutation {
		case "owner":
			bad.OwnerID = "somebody-else"
		case "source":
			bad.WorkflowSource = "workflow arbitrary"
		case "tenant":
			bad.TenantID = "other-team"
		case "share":
			bad.Inputs["share_id"] = "other-share"
		}
		if editorialRunMatches(&bad, sh, owner) {
			t.Fatalf("accepted forged %s", mutation)
		}
	}
	// Exercise the HTTP route with durable forged provenance and a retargeted share.
	originalRef := sh.RepoRef
	sh.RepoRef = "retargeted-but-same-content"
	if err := s.configShares.Update(ctx, sh); err != nil {
		t.Fatal(err)
	}
	call("POST", base+"/"+preview+"/approve", nil, 404)
	retargetList := call("GET", base, nil, 200)
	if strings.Contains(string(retargetList), preview) {
		t.Fatal("retarget reveals previous preview")
	}
	sh.RepoRef = originalRef
	if err := s.configShares.Update(ctx, sh); err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{"owner", "tenant", "source", "scope"} {
		current, err := rs.LoadRun(ctx, preview)
		if err != nil {
			t.Fatal(err)
		}
		oldOwner, oldTenant, oldSource, oldScope := current.OwnerID, current.TenantID, current.WorkflowSource, current.Inputs["scope_digest"]
		switch mutation {
		case "owner":
			current.OwnerID = "other"
		case "tenant":
			current.TenantID = "other"
		case "source":
			current.WorkflowSource = "foreign"
		case "scope":
			current.Inputs["scope_digest"] = "foreign"
		}
		if err := rs.SaveRun(ctx, current); err != nil {
			t.Fatal(err)
		}
		call("POST", base+"/"+preview+"/approve", nil, 404)
		hidden := call("GET", base, nil, 200)
		if strings.Contains(string(hidden), preview) {
			t.Fatalf("forged %s leaked", mutation)
		}
		current, err = rs.LoadRun(ctx, preview)
		if err != nil {
			t.Fatal(err)
		}
		current.OwnerID, current.TenantID, current.WorkflowSource, current.Inputs["scope_digest"] = oldOwner, oldTenant, oldSource, oldScope
		if err := rs.SaveRun(ctx, current); err != nil {
			t.Fatal(err)
		}
	}
	// A deletion-in-progress is refused by the observation door even while a bare load succeeds.
	marker := filepath.Join(rs.Root(), "runs", preview, ".deleted")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.LoadRun(ctx, preview); err != nil {
		t.Fatalf("fixture bare load: %v", err)
	}
	call("POST", base+"/"+preview+"/approve", nil, 404)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	// Editing while a preview is in flight can never force a new base SHA.
	call("POST", base+"/"+preview+"/approve", map[string]string{"draft": "smuggled"}, 200)
	saved, _ := file.read()
	if !strings.Contains(string(saved.Content), request.Draft) || strings.Contains(string(saved.Content), "smuggled") {
		t.Fatal("approval did not use preview's exact draft")
	}
	call("POST", base+"/"+preview+"/approve", nil, 409)
	receipt := call("GET", base, nil, 200)
	if !strings.Contains(string(receipt), saved.SHA) {
		t.Fatalf("missing approval audit: %s", receipt)
	}
	call("POST", base, request, 409)
	sh.ReadOnly = true
	_ = s.configShares.Update(ctx, sh)
	call("POST", base, request, 403)
	call("POST", base+"/"+preview+"/approve", nil, 403)
	sh.ReadOnly = false
	sh.AllowedPaths = []string{"categories.a11y.feeds"}
	_ = s.configShares.Update(ctx, sh)
	call("GET", base, nil, 403)
	sh.AllowedPaths = []string{"categories.a11y.editorial"}
	_ = s.configShares.Update(ctx, sh)
	// Generic run creation remains forbidden to the very same cookie session.
	call("POST", "/api/runs", map[string]string{"source": editorialAssistantSource, "file_path": "editorial_assistant.bot"}, 403)
	// Visiting this share from a personal active workspace must still charge
	// and gate the TARGET organization, never the active workspace's org.
	activeTeam = ""
	seedGate(t, s, gateSpec{id: "t1", orgStatus: identity.TeamStatusSuspended})
	request.SHA = saved.SHA
	request.RequestID = "request-suspended"
	callsBefore := pub.calls
	call("POST", base, request, 403)
	if pub.calls != callsBefore {
		t.Fatal("suspended target launched")
	}
	org, err := s.authStore().GetOrg(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	org.Status = identity.TeamStatusActive
	org.MonthlyRunQuota = 1
	if err = s.authStore().UpdateOrg(ctx, org); err != nil {
		t.Fatal(err)
	}
	counter := orgusage.NewMemoryCounter()
	s.orgUsage = counter
	request.RequestID = "request-target-meter"
	launch(request)
	usage, err := counter.Usage(ctx, orgusage.OrgSubject("t1"), time.Now().UTC())
	if err != nil || usage.Runs != 1 {
		t.Fatalf("target org usage = %#v %v", usage, err)
	}
	request.RequestID = "request-target-exhausted"
	call("POST", base, request, 402)
	activeTeam = "t1"
	membership.Role = identity.RoleViewer
	_ = s.authStore().UpsertMembership(ctx, membership)
	call("GET", base, nil, 403)
	call("POST", base+"/"+preview+"/approve", nil, 403)
	if os.Getenv("ITERION_EDITORIAL_PILOT_SERVE") == "1" {
		membership.Role = role
		if err := s.authStore().UpsertMembership(ctx, membership); err != nil {
			t.Fatal(err)
		}
		org.MonthlyRunQuota = 0
		if err := s.authStore().UpdateOrg(ctx, org); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file.path, []byte(shareTestConfig), 0600); err != nil {
			t.Fatal(err)
		}
		// Start the browser journey with a fresh thread, not the earlier HTTP
		// test's approved/revoked turns. Give its source satellite real data.
		ids, err := rs.ListRuns(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if err := rs.DeleteRun(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		sh.AllowedPaths = []string{"categories.a11y.editorial", "categories.a11y.feeds"}
		sh.VisiblePaths = sh.AllowedPaths
		if err := s.configShares.Update(ctx, sh); err != nil {
			t.Fatal(err)
		}
		serveConfigEditorFixture(t, s, "ITERION_EDITORIAL_PILOT_SERVE")
	}

}
