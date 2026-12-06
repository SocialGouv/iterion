package e2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/internal/gittest"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
)

// Yellow Card (bots/security-posture, ADR-177 P1a). Each node is the real
// compiled tool program, run against a hermetic world: a bare origin
// repository the state branch is pushed to, a checkout of it, a fake iterion
// server for the security-alert endpoints, a fake GitHub issues API for the
// posture issue, and an in-memory board. The agent node is replaced by the
// classifications a test hands merge_triage; the routing the run follows is
// the compiled graph's, asserted by TestSecurityPosture_TheGraphRoutesAsTheRunAssumes.

const ypRepo = "acme/widgets"

type ypWorld struct {
	t       *testing.T
	wf      *ir.Workflow
	origin  string
	ws      string
	scratch string
	tokFile string
	srv     *httptest.Server

	mu         sync.Mutex
	open       map[string][]map[string]any
	left       map[string][]map[string]any
	analyses   []map[string]any
	failSource string
	dismissed  [][]map[string]any
	dismissAns func(items []map[string]any) (int, map[string]any)
	issues     []map[string]any
	board      []map[string]any
	boardFail  map[string]bool // alert ids whose board filing fails
	disabled   map[string]bool // producers answered security_alerts_producer_disabled
	// dismissHijack closes the connection after the dismiss request is read:
	// the server got it, the answer is lost.
	dismissHijack bool
	// dismissHook runs when a dismiss request arrives, before the answer: what
	// happens elsewhere while the request is out.
	dismissHook func()
	issuesFirst int // issues served on page one (0 = all)
	run           int
}

func float64Of(v any) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case float64:
		return n
	}
	return -1
}

func newYPWorld(t *testing.T) *ypWorld {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	w := &ypWorld{t: t, wf: compileFixture(t, "security-posture/main.bot"),
		open: map[string][]map[string]any{}, left: map[string][]map[string]any{}}
	root := t.TempDir()
	w.origin = filepath.Join(root, "origin.git")
	gittest.Run(t, root, "init", "-q", "--bare", "-b", "main", w.origin)
	seed := filepath.Join(root, "seed")
	gittest.Run(t, root, "clone", "-q", w.origin, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("widgets\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "README.md")
	gittest.Run(t, seed, "commit", "-q", "-m", "base")
	gittest.Run(t, seed, "push", "-q", "origin", "HEAD:main")
	w.ws = filepath.Join(root, "ws")
	gittest.Run(t, root, "clone", "-q", w.origin, w.ws)
	w.scratch = filepath.Join(root, "scratch")
	w.tokFile = filepath.Join(root, "forge_token")
	if err := os.WriteFile(w.tokFile, []byte("ghs_fake\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.srv = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(w.srv.Close)
	return w
}

// setDismissHijack shares the handler's lock: the Python subprocess finishing
// does not synchronize Go's test goroutine with the HTTP handler.
func (w *ypWorld) setDismissHijack(enabled bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dismissHijack = enabled
}

func (w *ypWorld) serve(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	reply := func(status int, v any) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		_ = json.NewEncoder(rw).Encode(v)
	}
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	switch {
	case r.URL.Path == "/alerts":
		if r.Header.Get("X-Iterion-Run") != "tok-run" {
			reply(401, map[string]any{"code": "security_alerts_no_grant_token"})
			return
		}
		src, _ := body["source"].(string)
		switch body["kind"] {
		case "analyses":
			// The server's default lookback is 30 days.
			since := time.Now().Add(-30 * 24 * time.Hour)
			if cs, _ := body["created_since"].(string); cs != "" {
				if t, err := time.Parse(time.RFC3339, cs); err == nil {
					since = t
				}
			}
			list := []map[string]any{}
			for _, an := range w.analyses {
				if c, err := time.Parse(time.RFC3339, an["created_at"].(string)); err == nil && !c.Before(since) {
					list = append(list, an)
				}
			}
			if list == nil {
				list = []map[string]any{} // the server always answers a list
			}
			reply(200, map[string]any{"analyses": list, "count": len(list)})
		case "alerts":
			if w.disabled[src] {
				reply(422, map[string]any{"code": "security_alerts_producer_disabled", "reason": "code scanning is not set up"})
				return
			}
			if src == w.failSource {
				reply(502, map[string]any{"error_code": "security_alerts_incomplete_read", "error": "page 3 was not served"})
				return
			}
			states, _ := body["states"].([]any)
			// The states the GitHub adapter accepts per source
			// (pkg/forge/github/security_alerts.go codeScanningState,
			// dependabotState): code scanning has no auto_dismissed, and
			// the server answers such a read as a forge error.
			for _, st := range states {
				if st == "auto_dismissed" && src == "code_scanning" {
					reply(502, map[string]any{"error_code": "security_alerts_forge_error", "error": `github: Code scanning has no "auto_dismissed" state`})
					return
				}
			}
			list := w.open[src]
			if len(states) > 0 && states[0] != "open" {
				list = w.left[src]
			}
			if list == nil {
				list = []map[string]any{}
			}
			reply(200, map[string]any{"alerts": list, "count": len(list), "read_at": "2026-12-07T06:17:00Z"})
		default:
			reply(400, map[string]any{"code": "security_alerts_bad_request"})
		}
	case r.URL.Path == "/dismiss":
		raw, _ := body["dismissals"].([]any)
		items := make([]map[string]any, 0, len(raw))
		for _, it := range raw {
			m, _ := it.(map[string]any)
			items = append(items, m)
		}
		w.dismissed = append(w.dismissed, items)
		if w.dismissHook != nil {
			w.dismissHook()
		}
		if w.dismissHijack {
			// The request reached the server and the answer is lost.
			if hj, ok := rw.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		status, ans := 200, map[string]any{}
		if w.dismissAns != nil {
			status, ans = w.dismissAns(items)
		} else {
			res := make([]map[string]any, 0, len(items))
			for _, it := range items {
				res = append(res, map[string]any{"source": it["source"], "number": it["number"], "dismissed": true})
			}
			ans["results"] = res
		}
		// The forge's own effect: a dismissed alert leaves the open list.
		if res, ok := ans["results"].([]map[string]any); ok {
			for _, r := range res {
				if r["dismissed"] != true {
					continue
				}
				src, _ := r["source"].(string)
				kept := w.open[src][:0]
				for _, a := range w.open[src] {
					if a["number"] == r["number"] || float64Of(a["number"]) == float64Of(r["number"]) {
						d := map[string]any{}
						for k, v := range a {
							d[k] = v
						}
						d["state"], d["dismissed_reason"] = "dismissed", "used in tests"
						w.left[src] = append(w.left[src], d)
						continue
					}
					kept = append(kept, a)
				}
				w.open[src] = kept
			}
		}
		reply(status, ans)
	case strings.HasPrefix(r.URL.Path, "/gh/repos/"+ypRepo+"/issues"):
		if r.Header.Get("Authorization") != "Bearer ghs_fake" {
			reply(401, map[string]any{"message": "Bad credentials"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			list := w.issues
			if list == nil {
				list = []map[string]any{}
			}
			if w.issuesFirst > 0 && len(list) > w.issuesFirst {
				if r.URL.Query().Get("page") == "2" {
					list = list[w.issuesFirst:]
				} else {
					next := w.srv.URL + r.URL.Path + "?" + r.URL.RawQuery + "&page=2"
					rw.Header().Set("Link", "<"+next+">; rel=\"next\"")
					list = list[:w.issuesFirst]
				}
			}
			reply(200, list)
		case http.MethodPost:
			issue := map[string]any{"number": float64(len(w.issues) + 1), "title": body["title"], "body": body["body"],
				"html_url": "https://github.example/" + ypRepo + "/issues/1"}
			w.issues = append(w.issues, issue)
			reply(201, issue)
		case http.MethodPatch:
			for _, is := range w.issues {
				if strings.HasSuffix(r.URL.Path, "/issues/"+strconv.Itoa(int(float64Of(is["number"])))) {
					is["body"] = body["body"]
					reply(200, is)
					return
				}
			}
			reply(404, map[string]any{"message": "no such issue"})
		}
	default:
		reply(404, map[string]any{"message": "not found: " + r.URL.Path})
	}
}

// vars are the run's vars: the endpoints of the fake server, and the rest
// at the bot's defaults unless a test overrides them.
func (w *ypWorld) vars(over map[string]any) map[string]any {
	v := map[string]any{
		"repo": ypRepo, "state_branch": "iterion/state/security-posture", "max_triage_per_run": 40,
		"expected_channels": []any{}, "stale_after_days": 14, "report_issue_title": "Security posture (Yellow Card)",
		"board_label": "source:security-posture", "security_alerts_mode": "dry_run",
		"forge_publish_token": "", "forge_security_alerts_url": w.srv.URL + "/alerts",
		"forge_dismiss_alerts_url": w.srv.URL + "/dismiss", "scratch_dir": w.scratch,
		"github_api_url": w.srv.URL + "/gh",
	}
	for k, x := range over {
		v[k] = x
	}
	return v
}

// node runs one tool node's compiled program as the engine would: the refs
// rendered as JSON literals, the grant's bearer in the environment.
func (w *ypWorld) node(id string, vars, inputs map[string]any) map[string]any {
	w.t.Helper()
	tool := vwTool(w.t, w.wf, id)
	script := tool.Script
	runID := "run-" + string(rune('0'+w.run))
	for k, v := range map[string]string{"{{run.id}}": runID, "{{run.url}}": "https://iterion.example/runs/" + runID} {
		b, _ := json.Marshal(v)
		script = strings.ReplaceAll(script, k, string(b))
	}
	script = vwSub(w.t, script, inputs, vars, map[string]string{"forge_token": w.tokFile})
	path := filepath.Join(w.t.TempDir(), id+".py")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		w.t.Fatal(err)
	}
	c := exec.Command("python3", "-I", path)
	c.Dir = w.ws
	tok := "tok-run"
	if g, ok := vars["forge_publish_token"].(string); ok && g == "none" {
		tok = ""
	}
	c.Env = append(gittest.Env(), "__ITERION_SECRET_forge_publish_token__="+tok)
	var stdout, stderr strings.Builder
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		w.t.Fatalf("node %s failed: %v\nstderr: %s", id, err, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	out := map[string]any{}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
		w.t.Fatalf("node %s printed no JSON verdict: %q (stderr %s)", id, stdout.String(), stderr.String())
	}
	return out
}

// posture is one run, node by node, along the compiled graph. classify
// stands in for the triage agent; nil means a test asserts no triage ran.
func (w *ypWorld) posture(over map[string]any, classify func(batch []any) []any) map[string]map[string]any {
	w.t.Helper()
	w.run++
	v := w.vars(over)
	out := map[string]map[string]any{}
	step := func(id string, in map[string]any) map[string]any {
		out[id] = w.node(id, v, in)
		return out[id]
	}
	if !truthy(step("preflight", nil)["ok"]) || !truthy(step("load_state", nil)["ok"]) || !truthy(step("lease", nil)["ok"]) {
		return out
	}
	if truthy(step("collect", nil)["degraded"]) {
		step("report", map[string]any{"board": []any{}})
		step("save_state", nil)
		return out
	}
	d := step("delta", nil)
	classifications := []any{}
	if truthy(d["has_batch"]) {
		if classify == nil {
			w.t.Fatalf("run %d triaged a batch of %v although the test expects no triage", w.run, d["batch_size"])
		}
		batch, _ := d["batch"].([]any)
		classifications = classify(batch)
	}
	if !truthy(step("merge_triage", map[string]any{"classifications": classifications})["ok"]) {
		return out
	}
	if truthy(step("dismiss", nil)["lease_lost"]) {
		step("report", map[string]any{"board": []any{}})
		step("save_state", nil)
		return out
	}
	diff := step("escalate_diff", map[string]any{"board": w.board})
	if truthy(diff["has_missing"]) {
		missing, _ := diff["missing"].([]any)
		for _, m := range missing {
			item, _ := m.(map[string]any)
			if id, _ := item["id"].(string); w.boardFail[id] {
				continue // escalate_create failed for this item; the best_effort collector runs on
			}
			w.board = append(w.board, item) // escalate_create, per item
		}
	}
	step("report", map[string]any{"board": w.board}) // escalate_verify's read, or escalate_list's
	step("save_state", nil)
	return out
}

func truthy(v any) bool { b, _ := v.(bool); return b }

// commitOnDefault commits path on the origin's default branch, as a person
// would; the run's checkout (ws) follows only when pull is set.
func (w *ypWorld) commitOnDefault(path, content string, pull bool) {
	w.t.Helper()
	seed := w.t.TempDir()
	gittest.Run(w.t, seed, "clone", "-q", w.origin, "c")
	c := filepath.Join(seed, "c")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(c, path)), 0o700); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c, path), []byte(content), 0o600); err != nil {
		w.t.Fatal(err)
	}
	gittest.Run(w.t, c, "add", path)
	gittest.Run(w.t, c, "commit", "-q", "-m", "change "+path)
	gittest.Run(w.t, c, "push", "-q", "origin", "HEAD:main")
	if pull {
		gittest.Run(w.t, w.ws, "pull", "-q", "origin", "main")
	}
}

// editLease rewrites a run's lease.json in its scratch, as time or a crash
// would leave it.
func (w *ypWorld) editLease(runID string, edit func(map[string]any)) {
	w.t.Helper()
	path := filepath.Join(w.scratch, runID, "lease.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		w.t.Fatal(err)
	}
	lease := map[string]any{}
	if err := json.Unmarshal(raw, &lease); err != nil {
		w.t.Fatal(err)
	}
	edit(lease)
	if raw, err = json.Marshal(lease); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// expireHead rewrites the state branch's head as a lease that ran out: the
// run that holds it is gone.
func (w *ypWorld) expireHead() {
	w.t.Helper()
	seed := w.t.TempDir()
	gittest.Run(w.t, seed, "init", "-q")
	gittest.Run(w.t, seed, "fetch", "-q", w.origin, "iterion/state/security-posture")
	gittest.Run(w.t, seed, "checkout", "-q", "FETCH_HEAD")
	gittest.Run(w.t, seed, "commit", "-q", "--amend", "-m", "Yellow Card: lease gone until 2000-01-01T00:00:00Z")
	gittest.Run(w.t, seed, "push", "-q", "--force", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
}

// upTo runs one run's nodes in order up to merge_triage (classify stands
// for the triage), and returns the run's id and vars.
func (w *ypWorld) upTo(over map[string]any, classify func([]any) []any) (string, map[string]any) {
	w.t.Helper()
	w.run++
	v := w.vars(over)
	for _, id := range []string{"preflight", "load_state", "lease", "collect"} {
		if out := w.node(id, v, nil); id != "collect" && out["ok"] != true {
			w.t.Fatalf("run %d %s = %v", w.run, id, out)
		}
	}
	d := w.node("delta", v, nil)
	classifications := []any{}
	if truthy(d["has_batch"]) {
		batch, _ := d["batch"].([]any)
		classifications = classify(batch)
	}
	if out := w.node("merge_triage", v, map[string]any{"classifications": classifications}); out["ok"] != true {
		w.t.Fatalf("run %d merge_triage = %v", w.run, out)
	}
	return "run-" + string(rune('0'+w.run)), v
}

// finish runs the rest of a run after dismiss: the board, the report, the save.
func (w *ypWorld) finish(v map[string]any) map[string]any {
	w.t.Helper()
	w.node("escalate_diff", v, map[string]any{"board": w.board})
	w.node("report", v, map[string]any{"board": w.board})
	return w.node("save_state", v, nil)
}

// state reads state.json from the origin's state branch.
func (w *ypWorld) state() map[string]any {
	w.t.Helper()
	raw := gittest.Run(w.t, w.origin, "show", "iterion/state/security-posture:state.json")
	st := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		w.t.Fatalf("state.json on the branch is not JSON: %v\n%s", err, raw)
	}
	return st
}

func ypAlert(source string, n int, severity, path string) map[string]any {
	a := map[string]any{"source": source, "number": n, "state": "open", "security_severity": severity,
		"tool":    map[string]string{"code_scanning": "CodeQL", "dependabot": "Dependabot"}[source],
		"rule_id": "rule-" + source, "summary": "finding", "html_url": "https://github.example/a/" + source,
		"created_at": "2026-11-01T00:00:00Z", "updated_at": "2026-11-02T00:00:00Z"}
	if path != "" {
		a["location"] = map[string]any{"path": path, "start_line": 3}
	} else {
		a["package"] = map[string]any{"ecosystem": "npm", "name": "left-pad", "first_patched": "1.3.0"}
	}
	return a
}

// classifyAs answers every batch alert with the class (and the reason) the
// map gives for its id, fixture_or_false_positive / used in tests otherwise,
// citing README.md (a file the repository holds).
func classifyAs(m map[string][2]string) func([]any) []any {
	return citing(m, "README.md")
}

// citing is classifyAs with the cited files given.
func citing(m map[string][2]string, files ...string) func([]any) []any {
	return func(batch []any) []any {
		out := []any{}
		for _, b := range batch {
			id := b.(map[string]any)["id"].(string)
			c, ok := m[id]
			if !ok {
				c = [2]string{"fixture_or_false_positive", "used in tests"}
			}
			reason := c[1]
			if c[0] != "fixture_or_false_positive" {
				reason = ""
			}
			cited := make([]any, 0, len(files))
			for _, f := range files {
				cited = append(cited, f)
			}
			out = append(out, map[string]any{"id": id, "class": c[0], "reason": "because", "dismiss_reason": reason, "evidence": "read " + id, "evidence_files": cited})
		}
		return out
	}
}

// A first run triages everything, proposes the factual dismissal of a
// rated fixture only, escalates the rest, writes the posture issue and
// saves the state on its own branch. dry_run sends nothing to dismiss.
//
// Mutations witnessed: the critical/unrated refusal in merge_triage
// removed → red (cs:2 proposed); the dry_run guard in dismiss removed →
// red (a dismissal sent).
func TestSecurityPosture_AFirstRunProposesEscalatesAndSaves(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/fixture.js"), ypAlert("code_scanning", 2, "critical", "tests/x.js")}
	w.open["dependabot"] = []map[string]any{ypAlert("dependabot", 3, "", ""), ypAlert("dependabot", 4, "medium", "")}
	out := w.posture(nil, classifyAs(map[string][2]string{
		"dependabot:3": {"fixture_or_false_positive", "inaccurate"},
		"dependabot:4": {"real_needs_decision", ""},
	}))
	if out["save_state"]["outcome"] != "done" {
		t.Fatalf("run ended %v, want done (outputs %v)", out["save_state"], out)
	}
	if len(w.dismissed) != 0 {
		t.Fatalf("dry_run sent dismissals: %v", w.dismissed)
	}
	st := w.state()
	props, _ := st["proposals"].(map[string]any)
	if len(props) != 1 || props["code_scanning:1"] == nil {
		t.Fatalf("proposals = %v, want only code_scanning:1 (a critical or unrated fixture is never dismissed)", props)
	}
	if len(w.board) != 3 {
		t.Fatalf("board = %v, want 3 escalations (cs:2 critical, dependabot:3 unrated, dependabot:4 a decision)", w.board)
	}
	if body, _ := w.issues[0]["body"].(string); !strings.Contains(body, "Proposed dismissals") || !strings.Contains(body, "https://iterion.example/runs/run-1") {
		t.Fatalf("posture issue body lacks the proposals or the run link:\n%s", body)
	}
	if st["cursor"] != "2026-12-07T06:17:00Z" || st["schema_version"] != float64(1) {
		t.Fatalf("state cursor/schema = %v/%v", st["cursor"], st["schema_version"])
	}
}

// An unchanged week triages nothing (no LLM call), files no escalation
// twice, and keeps the proposals.
func TestSecurityPosture_AnUnchangedWeekCallsNoLLM(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/fixture.js"), ypAlert("code_scanning", 2, "critical", "src/x.js")}
	w.posture(nil, classifyAs(map[string][2]string{"code_scanning:2": {"unknown", ""}}))
	out := w.posture(nil, nil)
	if out["delta"]["has_batch"] != false || out["save_state"]["outcome"] != "done" {
		t.Fatalf("second run = %v, want no batch and done", out)
	}
	if len(w.board) != 1 {
		t.Fatalf("board = %v, want the one escalation, not filed again", w.board)
	}
	if props, _ := w.state()["proposals"].(map[string]any); props["code_scanning:1"] == nil {
		t.Fatalf("the proposal did not survive the second run: %v", props)
	}
}

// enforce: the proposal goes to the server with the severity the bot
// read; the dismissed alert is recorded and never proposed again. A
// dismissal whose answer was lost is never sent again.
func TestSecurityPosture_EnforceDismissesAndNeverResendsAnUnconfirmed(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js"), ypAlert("code_scanning", 5, "low", "tests/b.js")}
	w.posture(nil, classifyAs(nil))
	w.dismissAns = func(items []map[string]any) (int, map[string]any) {
		return 200, map[string]any{"results": []map[string]any{
			{"source": "code_scanning", "number": 1, "dismissed": true},
			{"source": "code_scanning", "number": 5, "dismissed": false, "code": "security_alerts_unconfirmed"},
		}}
	}
	out := w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if len(w.dismissed) != 1 || len(w.dismissed[0]) != 2 || w.dismissed[0][0]["expected_severity"] != "high" {
		t.Fatalf("dismiss requests = %v, want one with both proposals and their read severity", w.dismissed)
	}
	st := w.state()
	if d, _ := st["dismissed"].(map[string]any); d["code_scanning:1"] == nil {
		t.Fatalf("dismissed = %v, want code_scanning:1", st["dismissed"])
	}
	if u, _ := st["unconfirmed"].(map[string]any); u["code_scanning:5"] == nil {
		t.Fatalf("unconfirmed = %v, want code_scanning:5", st["unconfirmed"])
	}
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if len(w.dismissed) != 1 {
		t.Fatalf("a third run sent %d more dismissal request(s) %v: the dismissed and the unconfirmed are never resent", len(w.dismissed)-1, w.dismissed[1:])
	}
	_ = out
}

// A read the server could not complete decides nothing: no dismissal, no
// escalation, the last observations and cursor kept, the issue says so.
//
// Mutation witnessed: the degraded flag never set in collect → red.
func TestSecurityPosture_ADegradedReadDecidesNothing(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	before := w.state()
	w.open["code_scanning"] = nil
	w.failSource = "dependabot"
	out := w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if out["collect"]["degraded"] != true || out["delta"] != nil || out["save_state"]["outcome"] != "done" {
		t.Fatalf("degraded run = %v, want collect degraded, no delta, the state saved", out)
	}
	after := w.state()
	if len(w.dismissed) != 0 {
		t.Fatalf("a degraded run dismissed: %v", w.dismissed)
	}
	if after["cursor"] != before["cursor"] || len(after["alerts"].(map[string]any)) != 1 {
		t.Fatalf("a degraded run moved the observations: cursor %v -> %v, alerts %v", before["cursor"], after["cursor"], after["alerts"])
	}
	if body, _ := w.issues[0]["body"].(string); !strings.Contains(body, "Degraded collection") {
		t.Fatalf("posture issue does not say the run was degraded:\n%s", body)
	}
}

// A triage answer that does not classify the batch exactly stops the run
// before any action.
func TestSecurityPosture_ATriageMismatchActsOnNothing(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js"), ypAlert("code_scanning", 2, "low", "tests/b.js")}
	out := w.posture(nil, func(batch []any) []any { return classifyAs(nil)(batch[:1]) })
	if out["merge_triage"]["code"] != "TRIAGE_MISMATCH" || out["dismiss"] != nil {
		t.Fatalf("mismatched triage = %v, want TRIAGE_MISMATCH and no dismiss", out["merge_triage"])
	}
}

// The state's guards: a corrupt state.json is refused, never reset; a
// second run started on the same state loses its lease; a state branch
// that is the default branch is refused before anything.
//
// Mutation witnessed: the --force-with-lease dropped from lease → red on
// the lease case.
func TestSecurityPosture_TheStateIsGuarded(t *testing.T) {
	t.Run("corrupt", func(t *testing.T) {
		w := newYPWorld(t)
		seed := t.TempDir()
		gittest.Run(t, seed, "init", "-q", "-b", "s")
		if err := os.WriteFile(filepath.Join(seed, "state.json"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, seed, "add", "state.json")
		gittest.Run(t, seed, "commit", "-q", "-m", "bad")
		gittest.Run(t, seed, "push", "-q", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
		out := w.posture(nil, nil)
		if out["load_state"]["code"] != "STATE_CORRUPT" || out["lease"] != nil {
			t.Fatalf("corrupt state = %v, want STATE_CORRUPT before the lease", out["load_state"])
		}
	})
	t.Run("lease", func(t *testing.T) {
		w := newYPWorld(t)
		w.posture(nil, classifyAs(nil))
		w.run++
		v := w.vars(nil)
		w.node("preflight", v, nil) // run A reads the state...
		w.node("load_state", v, nil)
		ranA := w.run
		w.posture(nil, nil) // ...run B leases and saves meanwhile
		w.run = ranA
		if out := w.node("lease", v, nil); out["code"] != "LEASE_LOST" {
			t.Fatalf("run A's lease after run B moved the branch = %v, want LEASE_LOST", out)
		}
	})
	t.Run("default branch", func(t *testing.T) {
		w := newYPWorld(t)
		out := w.posture(map[string]any{"state_branch": "main"}, nil)
		if out["preflight"]["code"] != "STATE_BRANCH_INVALID" {
			t.Fatalf("state_branch=main = %v, want STATE_BRANCH_INVALID", out["preflight"])
		}
	})
	t.Run("no grant", func(t *testing.T) {
		w := newYPWorld(t)
		out := w.posture(map[string]any{"forge_security_alerts_url": ""}, nil)
		if out["preflight"]["code"] != "NO_SECURITY_GRANT" {
			t.Fatalf("no grant = %v, want NO_SECURITY_GRANT", out["preflight"])
		}
	})
}

// The run above walks the compiled graph's own routes: a degraded
// collection goes to the report, an empty batch skips the agent, a failed
// merge fails typed, and the state is saved whatever the report's fate.
func TestSecurityPosture_TheGraphRoutesAsTheRunAssumes(t *testing.T) {
	wf := compileFixture(t, "security-posture/main.bot")
	has := func(from, to, cond string, negated bool) bool {
		for _, e := range wf.Edges {
			if e.From == from && e.To == to && (cond == "" || e.Condition == cond || strings.Contains(e.ExpressionSrc, cond)) && e.Negated == negated {
				return true
			}
		}
		return false
	}
	for _, c := range []struct {
		from, to, cond string
		negated        bool
	}{
		{"collect", "report", "degraded", false},
		{"collect", "delta", "degraded", true},
		{"delta", "triage", "has_batch", false},
		{"delta", "merge_triage", "has_batch", true},
		{"merge_triage", "triage_mismatch", "ok", true},
		{"dismiss", "report", "lease_lost", false},
		{"dismiss", "escalate_list", "lease_lost", true},
		{"report", "save_state", "", false},
		{"escalate_create", "escalate_verify", "", false},
		{"escalate_verify", "report", "", false},
		{"save_state", "report_not_written", "report_not_written", false},
	} {
		if !has(c.from, c.to, c.cond, c.negated) {
			t.Errorf("no edge %s -> %s on %q (negated=%v)", c.from, c.to, c.cond, c.negated)
		}
	}
	if n, ok := wf.Nodes["escalate_verify"].(*ir.ToolNode); !ok || n.AwaitMode != ir.AwaitBestEffort {
		t.Fatalf("escalate_verify is not a best_effort collector: a failed filing would fail the run before the state is saved")
	}
	if n, ok := wf.Nodes["triage"].(*ir.AgentNode); !ok || strings.Contains(strings.Join(n.Tools, ","), "bash") {
		t.Fatalf("triage is not a read-only agent: %+v", wf.Nodes["triage"])
	}
}

// The escalation dedupe has two guards, each alone: the board already
// holds the alert's issue (the state was lost, or another clone filed it),
// and the state remembers an escalation the board no longer lists (closed
// or moved by a person). Neither files the alert again.
//
// Mutations witnessed: the board-marker dedupe in escalate_diff removed →
// red on "board"; the state's escalated skip in merge_triage removed → red
// on "state".
func TestSecurityPosture_AnEscalationIsFiledOnce(t *testing.T) {
	alerts := []map[string]any{ypAlert("code_scanning", 2, "critical", "src/x.js")}
	t.Run("board", func(t *testing.T) {
		w := newYPWorld(t)
		w.open["code_scanning"] = alerts
		w.board = []map[string]any{{"title": "filed elsewhere", "body": "…\n\n<!-- yellow-card:acme/widgets:code_scanning:2 -->"}}
		w.posture(nil, classifyAs(map[string][2]string{"code_scanning:2": {"unknown", ""}}))
		if len(w.board) != 1 {
			t.Fatalf("board = %v, want the existing issue only", w.board)
		}
	})
	t.Run("another repository", func(t *testing.T) {
		// Two repositories of one team share its board; the same alert
		// number in each is two escalations.
		a := newYPWorld(t)
		a.open["code_scanning"] = alerts
		a.posture(nil, classifyAs(map[string][2]string{"code_scanning:2": {"unknown", ""}}))
		b := newYPWorld(t)
		b.open["code_scanning"] = alerts
		b.board = a.board
		b.posture(map[string]any{"repo": "acme/gadgets"}, classifyAs(map[string][2]string{"code_scanning:2": {"unknown", ""}}))
		if len(b.board) != 2 {
			t.Fatalf("board = %v, want acme/gadgets' escalation filed beside acme/widgets'", b.board)
		}
	})
	t.Run("state", func(t *testing.T) {
		w := newYPWorld(t)
		w.open["code_scanning"] = alerts
		w.posture(nil, classifyAs(map[string][2]string{"code_scanning:2": {"unknown", ""}}))
		w.board = nil                                                                                   // a person closed it; the board no longer lists it
		w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 2, "critical", "src/y.js")} // moved: re-triaged
		w.posture(nil, classifyAs(map[string][2]string{"code_scanning:2": {"unknown", ""}}))
		if len(w.board) != 0 {
			t.Fatalf("board = %v, want nothing filed again: the state remembers the escalation", w.board)
		}
	})
}

// A channel is alive only through uploads the forge accepted: an analysis
// that carries an error says the scanner ran and its result was refused, so
// an expected channel whose recent uploads all errored is never reported
// fresh.
//
// Mutation witnessed: the errored analyses counted in the report → red.
func TestSecurityPosture_AnErroredUploadKeepsNoChannelAlive(t *testing.T) {
	w := newYPWorld(t)
	w.analyses = []map[string]any{
		{"tool": "Trivy", "category": "fs", "created_at": time.Now().UTC().Format(time.RFC3339), "error": "the SARIF upload was rejected"},
		{"tool": "govulncheck", "category": "go", "created_at": time.Now().UTC().Format(time.RFC3339)},
	}
	out := w.posture(map[string]any{"expected_channels": []any{
		map[string]any{"tool": "Trivy"}, map[string]any{"tool": "govulncheck"},
	}}, nil)
	if out["save_state"]["outcome"] != "done" {
		t.Fatalf("run = %v, want done", out)
	}
	body, _ := w.issues[0]["body"].(string)
	if !strings.Contains(body, "| Trivy | * | never observed |") || !strings.Contains(body, "| govulncheck | * | fresh |") {
		t.Fatalf("channel table does not tell the errored Trivy upload from the good govulncheck one:\n%s", body)
	}
}

// A board filing that fails does not fail the run: the collector of the
// filings is best_effort, so the dismissals already made reach the state,
// and the alert whose filing failed is not recorded as escalated, so the
// next run files it.
//
// Mutation witnessed: report recording every escalation instead of the ones
// the board holds → red (the failed filing is never retried).
func TestSecurityPosture_AFailedFilingLosesNoDismissal(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js"), ypAlert("code_scanning", 2, "critical", "src/x.js")}
	w.boardFail = map[string]bool{"code_scanning:2": true}
	out := w.posture(map[string]any{"security_alerts_mode": "enforce"}, classifyAs(map[string][2]string{"code_scanning:2": {"unknown", ""}}))
	if out["save_state"]["outcome"] != "done" {
		t.Fatalf("run with a failed filing = %v, want done", out["save_state"])
	}
	st := w.state()
	if d, _ := st["dismissed"].(map[string]any); d["code_scanning:1"] == nil {
		t.Fatalf("the enforce dismissal was lost with the failed filing: %v", st["dismissed"])
	}
	if e, _ := st["escalated"].(map[string]any); e["code_scanning:2"] != nil {
		t.Fatalf("escalated = %v, want the failed filing NOT recorded", e)
	}
	w.boardFail = nil
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if len(w.board) != 1 {
		t.Fatalf("board after the next run = %v, want the failed filing filed again", w.board)
	}
}

// Codex round 1 on #4054: one witness per finding, each red under the
// mutation that restores its defect (the commit names them).

// 1 + 3. A lease another live run holds stops this run before any effect;
// a first run that died after its lease left a readable empty state, and its
// lease is taken over once it has expired.
func TestSecurityPosture_TheLeaseIsExclusiveAndExpires(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.run++
	v := w.vars(nil)
	for _, id := range []string{"preflight", "load_state", "lease"} { // run 1 dies after its lease
		if out := w.node(id, v, nil); out["ok"] != true {
			t.Fatalf("run 1 %s = %v", id, out)
		}
	}
	out := w.posture(nil, classifyAs(nil))
	if out["load_state"]["ok"] != true || out["lease"]["code"] != "LEASE_LOST" || out["collect"] != nil {
		t.Fatalf("run 2 while run 1 holds the lease = %v, want the state readable and LEASE_LOST before any effect", out)
	}
	seed := t.TempDir()
	gittest.Run(t, seed, "init", "-q")
	gittest.Run(t, seed, "fetch", "-q", w.origin, "iterion/state/security-posture")
	gittest.Run(t, seed, "checkout", "-q", "FETCH_HEAD")
	gittest.Run(t, seed, "commit", "-q", "--amend", "-m", "Yellow Card: lease run-1 until 2000-01-01T00:00:00Z")
	gittest.Run(t, seed, "push", "-q", "--force", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
	if out := w.posture(nil, classifyAs(nil)); out["save_state"]["outcome"] != "done" {
		t.Fatalf("run 3 after the lease expired = %v, want done", out)
	}
}

// 2. A changed alert text is a changed alert: re-triaged before a proposal
// carries over.
func TestSecurityPosture_AChangedTextIsTriagedAgain(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	changed := ypAlert("code_scanning", 1, "high", "tests/a.js")
	changed["summary"] = "confirmed exploitable runtime path in production"
	w.open["code_scanning"] = []map[string]any{changed}
	out := w.posture(nil, classifyAs(map[string][2]string{"code_scanning:1": {"real_needs_decision", ""}}))
	if out["delta"]["batch_size"] != float64(1) {
		t.Fatalf("a changed summary was not re-triaged: delta = %v", out["delta"])
	}
	if props, _ := w.state()["proposals"].(map[string]any); props["code_scanning:1"] != nil {
		t.Fatalf("the stale proposal survived the re-triage: %v", props)
	}
}

// 4. An alert open again after the bot dismissed it was reopened by a
// person: escalated, never proposed or dismissed again.
func TestSecurityPosture_AReopenedAlertIsEscalatedNotDismissedAgain(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, classifyAs(nil))
	if len(w.dismissed) != 1 {
		t.Fatalf("setup: %d dismiss requests, want 1", len(w.dismissed))
	}
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")} // a person reopened it
	out := w.posture(map[string]any{"security_alerts_mode": "enforce"}, classifyAs(nil))
	if out["delta"]["batch_size"] != float64(1) || len(w.dismissed) != 1 || len(w.board) != 1 {
		t.Fatalf("reopened alert: delta %v, %d dismiss requests, board %v — want re-triaged, not dismissed again, escalated", out["delta"], len(w.dismissed), w.board)
	}
}

// 5. A dismiss answer lost after the request left: every item is
// unconfirmed and never sent again.
func TestSecurityPosture_ALostDismissAnswerIsNeverResent(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	w.setDismissHijack(true)
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	w.setDismissHijack(false)
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if len(w.dismissed) != 1 {
		t.Fatalf("%d dismiss requests, want 1: an answer lost after the request left is never resent", len(w.dismissed))
	}
	if u, _ := w.state()["unconfirmed"].(map[string]any); u["code_scanning:1"] == nil {
		t.Fatalf("unconfirmed = %v, want code_scanning:1", u)
	}
}

// 6. A producer switched off keeps its last observations, unverified: they
// neither vanish nor get acted on.
func TestSecurityPosture_ADisabledProducerKeepsItsObservations(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "src/a.js")}
	w.posture(nil, classifyAs(map[string][2]string{"code_scanning:1": {"real_fixable", ""}}))
	w.disabled = map[string]bool{"code_scanning": true}
	w.posture(nil, nil)
	alerts, _ := w.state()["alerts"].(map[string]any)
	if a, _ := alerts["code_scanning:1"].(map[string]any); a == nil || a["unverified"] != true {
		t.Fatalf("alerts after the producer went off = %v, want code_scanning:1 kept, unverified", alerts)
	}
}

// 7. A record the later nodes cannot read is a corrupt state, refused
// before the lease.
func TestSecurityPosture_ACorruptRecordIsRefusedBeforeTheLease(t *testing.T) {
	w := newYPWorld(t)
	seed := t.TempDir()
	gittest.Run(t, seed, "init", "-q", "-b", "s")
	st := `{"schema_version":1,"cursor":"","alerts":{},"classifications":{"code_scanning:1":"x"},"proposals":{},"dismissed":{},"unconfirmed":{},"escalated":{},"runs":[]}`
	if err := os.WriteFile(filepath.Join(seed, "state.json"), []byte(st), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "state.json")
	gittest.Run(t, seed, "commit", "-q", "-m", "Yellow Card: state")
	gittest.Run(t, seed, "push", "-q", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
	out := w.posture(nil, nil)
	if out["load_state"]["code"] != "STATE_CORRUPT" || out["lease"] != nil {
		t.Fatalf("nested corrupt record = %v, want STATE_CORRUPT before the lease", out["load_state"])
	}
}

// 8. The posture issue is found past the first page: rewritten, not
// duplicated.
func TestSecurityPosture_ThePostureIssueIsFoundOnAnyPage(t *testing.T) {
	w := newYPWorld(t)
	for i := 1; i <= 3; i++ {
		w.issues = append(w.issues, map[string]any{"number": float64(100 + i), "title": "other", "body": ""})
	}
	w.issues = append(w.issues, map[string]any{"number": float64(42), "title": "Security posture (Yellow Card)", "body": "old"})
	w.issuesFirst = 3
	w.posture(nil, nil)
	if len(w.issues) != 4 || w.issues[3]["body"] == "old" {
		t.Fatalf("issues = %d, posture body %q: want the issue on page two rewritten, none created", len(w.issues), w.issues[3]["body"])
	}
}

// 9. Freshness is judged on the whole elapsed time, not truncated days.
func TestSecurityPosture_AChannelPastItsLimitIsStale(t *testing.T) {
	w := newYPWorld(t)
	w.analyses = []map[string]any{{"tool": "Trivy", "category": "fs", "created_at": time.Now().UTC().Add(-14*24*time.Hour - 12*time.Hour).Format(time.RFC3339)}}
	w.posture(map[string]any{"expected_channels": []any{map[string]any{"tool": "Trivy"}}}, nil)
	if body, _ := w.issues[0]["body"].(string); !strings.Contains(body, "| Trivy | * | stale (14 d) |") {
		t.Fatalf("a 14.5-day-old channel at a 14-day limit is not stale:\n%s", body)
	}
}

// Bounded round (codex) and Revi round 2 on #4054.

// A second worker of the SAME run (a duplicated delivery) is refused the
// live lease, and an effect is fenced on the lease: a run whose branch moved
// sends no dismissal.
func TestSecurityPosture_TheLeaseFencesEveryEffect(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	w.run++
	v := w.vars(map[string]any{"security_alerts_mode": "enforce"})
	for _, id := range []string{"preflight", "load_state", "lease", "collect", "delta"} {
		w.node(id, v, nil)
	}
	w.node("merge_triage", v, map[string]any{"classifications": []any{}})
	other := w.vars(map[string]any{"security_alerts_mode": "enforce", "scratch_dir": t.TempDir()}) // same run, another pod
	w.node("preflight", other, nil)
	w.node("load_state", other, nil)
	if out := w.node("lease", other, nil); out["code"] != "LEASE_LOST" {
		t.Fatalf("a second worker of the same run took the live lease: %v", out)
	}
	seed := t.TempDir() // the branch moves under the first worker
	gittest.Run(t, seed, "init", "-q")
	gittest.Run(t, seed, "fetch", "-q", w.origin, "iterion/state/security-posture")
	gittest.Run(t, seed, "checkout", "-q", "FETCH_HEAD")
	gittest.Run(t, seed, "commit", "-q", "--allow-empty", "-m", "moved")
	gittest.Run(t, seed, "push", "-q", "--force", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
	if out := w.node("dismiss", v, nil); out["code"] != "LEASE_LOST" || out["lease_lost"] != true || len(w.dismissed) != 0 {
		t.Fatalf("dismiss after the branch moved = %v, %d request(s): want LEASE_LOST, no board work, and nothing sent", out, len(w.dismissed))
	}
}

// An untyped 5xx after the request left is an unknown outcome: unconfirmed,
// never resent.
func TestSecurityPosture_AnUntypedServerErrorIsAnUnknownOutcome(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	w.dismissAns = func([]map[string]any) (int, map[string]any) { return 502, map[string]any{} }
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	w.dismissAns = nil
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if len(w.dismissed) != 1 {
		t.Fatalf("%d dismiss requests, want 1: an untyped 502 is an unknown outcome, never resent", len(w.dismissed))
	}
}

// A record of the right keys but the wrong types is corrupt, refused before
// the lease.
func TestSecurityPosture_AWronglyTypedRecordIsRefusedBeforeTheLease(t *testing.T) {
	w := newYPWorld(t)
	seed := t.TempDir()
	gittest.Run(t, seed, "init", "-q", "-b", "s")
	st := `{"schema_version":1,"cursor":"","alerts":{"code_scanning:1":{"source":[],"number":1,"fingerprint":"x"}},"classifications":{},"proposals":{},"dismissed":{},"unconfirmed":{},"escalated":{},"runs":[]}`
	if err := os.WriteFile(filepath.Join(seed, "state.json"), []byte(st), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "state.json")
	gittest.Run(t, seed, "commit", "-q", "-m", "Yellow Card: state")
	gittest.Run(t, seed, "push", "-q", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
	if out := w.posture(nil, nil); out["load_state"]["code"] != "STATE_CORRUPT" || out["lease"] != nil {
		t.Fatalf("a mistyped record = %v, want STATE_CORRUPT before the lease", out["load_state"])
	}
}

// The analyses are read far enough back to see a channel inside a long
// limit; a malformed expected channel is reported, never a crash.
func TestSecurityPosture_ChannelsReadBackTheirLimitAndRefuseBadEntries(t *testing.T) {
	w := newYPWorld(t)
	w.analyses = []map[string]any{{"tool": "Trivy", "category": "fs", "created_at": time.Now().UTC().Add(-40 * 24 * time.Hour).Format(time.RFC3339)}}
	out := w.posture(map[string]any{"stale_after_days": 90, "expected_channels": []any{map[string]any{"tool": "Trivy"}, "govulncheck"}}, nil)
	if out["save_state"]["outcome"] != "done" {
		t.Fatalf("run = %v, want done", out)
	}
	body, _ := w.issues[0]["body"].(string)
	if !strings.Contains(body, "| Trivy | * | fresh |") || !strings.Contains(body, "invalid channel entry") {
		t.Fatalf("channel table: want the 40-day-old Trivy fresh at a 90-day limit and the bad entry named:\n%s", body)
	}
}

// Last round (codex, bounded 2) on #4054.

// B. The dismissals in flight are on the branch before the request leaves:
// a run that dies after sending, before save_state, leaves a state the next
// run never sends them again from.
func TestSecurityPosture_ARunThatDiesAfterSendingIsNeverResent(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	w.run++
	v := w.vars(map[string]any{"security_alerts_mode": "enforce"})
	for _, id := range []string{"preflight", "load_state", "lease", "collect", "delta"} {
		w.node(id, v, nil)
	}
	w.node("merge_triage", v, map[string]any{"classifications": []any{}})
	w.setDismissHijack(true)
	w.node("dismiss", v, nil) // sent, answer lost, and the run dies here
	w.setDismissHijack(false)
	seed := t.TempDir() // its lease expires
	gittest.Run(t, seed, "init", "-q")
	gittest.Run(t, seed, "fetch", "-q", w.origin, "iterion/state/security-posture")
	gittest.Run(t, seed, "checkout", "-q", "FETCH_HEAD")
	gittest.Run(t, seed, "commit", "-q", "--amend", "-m", "Yellow Card: lease dead until 2000-01-01T00:00:00Z")
	gittest.Run(t, seed, "push", "-q", "--force", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if len(w.dismissed) != 1 {
		t.Fatalf("%d dismiss requests, want 1: the dead run's in-flight dismissal was sent again", len(w.dismissed))
	}
}

// C. A reopened alert beyond the triage cap stays pending, then is triaged
// and escalated on a later run; never escalated on a stale classification.
func TestSecurityPosture_AReopenedAlertBeyondTheCapWaitsItsTurn(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js"), ypAlert("code_scanning", 2, "high", "tests/b.js")}
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, classifyAs(nil))
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js"), ypAlert("code_scanning", 2, "high", "tests/b.js")} // both reopened
	w.posture(map[string]any{"max_triage_per_run": 1}, classifyAs(nil))
	if len(w.board) != 1 {
		t.Fatalf("board after a capped run = %v, want only the triaged reopened alert escalated", w.board)
	}
	w.posture(map[string]any{"max_triage_per_run": 1}, classifyAs(nil))
	if len(w.board) != 2 {
		t.Fatalf("board after the next run = %v, want the second reopened alert escalated in its turn", w.board)
	}
}

// D. A saved proposal without its note is corrupt, refused before the lease.
func TestSecurityPosture_AProposalWithoutItsNoteIsCorrupt(t *testing.T) {
	w := newYPWorld(t)
	seed := t.TempDir()
	gittest.Run(t, seed, "init", "-q", "-b", "s")
	st := `{"schema_version":1,"cursor":"","alerts":{},"classifications":{},"proposals":{"code_scanning:1":{"source":"code_scanning","number":1,"reason":"used in tests","expected_severity":"high"}},"dismissed":{},"unconfirmed":{},"escalated":{},"runs":[]}`
	if err := os.WriteFile(filepath.Join(seed, "state.json"), []byte(st), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "state.json")
	gittest.Run(t, seed, "commit", "-q", "-m", "Yellow Card: state")
	gittest.Run(t, seed, "push", "-q", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
	if out := w.posture(nil, nil); out["load_state"]["code"] != "STATE_CORRUPT" || out["lease"] != nil {
		t.Fatalf("a proposal without its note = %v, want STATE_CORRUPT before the lease", out["load_state"])
	}
}

// A. A second worker of the same run overwrites none of the first's handoff
// files: refused its lease, it leaves the lease holder's work intact.
func TestSecurityPosture_ASecondWorkerOverwritesNothing(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.run++
	v := w.vars(map[string]any{"security_alerts_mode": "enforce"})
	for _, id := range []string{"preflight", "load_state", "lease", "collect"} {
		w.node(id, v, nil)
	}
	d := w.node("delta", v, nil)
	batch, _ := d["batch"].([]any)
	w.node("merge_triage", v, map[string]any{"classifications": classifyAs(nil)(batch)})
	if out := w.node("preflight", v, nil); out["code"] != "WORKER_DUPLICATE" { // a duplicated delivery, same scratch
		t.Fatalf("the second worker's preflight = %v, want WORKER_DUPLICATE before it writes anything", out)
	}
	if out := w.node("dismiss", v, nil); out["sent"] != float64(1) {
		t.Fatalf("the lease holder's dismiss after a refused second worker = %v, want its proposal sent", out)
	}
}

// A saved alert whose severity is not a string is corrupt, before the lease;
// a producer switched off while the other is degraded leaves its kept
// observations unverified.
func TestSecurityPosture_TheLastShapesHold(t *testing.T) {
	w := newYPWorld(t)
	seed := t.TempDir()
	gittest.Run(t, seed, "init", "-q", "-b", "s")
	st := `{"schema_version":1,"cursor":"","alerts":{"code_scanning:1":{"source":"code_scanning","number":1,"fingerprint":"x","severity":["high"],"tool":"CodeQL"}},"classifications":{},"proposals":{},"dismissed":{},"unconfirmed":{},"escalated":{},"runs":[]}`
	if err := os.WriteFile(filepath.Join(seed, "state.json"), []byte(st), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "state.json")
	gittest.Run(t, seed, "commit", "-q", "-m", "Yellow Card: state")
	gittest.Run(t, seed, "push", "-q", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
	if out := w.posture(nil, nil); out["load_state"]["code"] != "STATE_CORRUPT" {
		t.Fatalf("a list severity = %v, want STATE_CORRUPT before the lease", out["load_state"])
	}

	d := newYPWorld(t)
	d.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "src/a.js")}
	d.posture(nil, classifyAs(map[string][2]string{"code_scanning:1": {"real_fixable", ""}}))
	d.disabled = map[string]bool{"code_scanning": true}
	d.failSource = "dependabot"
	d.posture(nil, nil)
	alerts, _ := d.state()["alerts"].(map[string]any)
	if a, _ := alerts["code_scanning:1"].(map[string]any); a == nil || a["unverified"] != true {
		t.Fatalf("a disabled producer's alert on a degraded run = %v, want kept and unverified", alerts)
	}
}

// Enforce hardening (security-posture 0.2.0): the defects the last
// cross-family round and Revi left on the enforce path, one witness each.

// A dismiss the engine runs again after an attempt that died once its
// request left (its scratch still proposes the item) sends nothing twice:
// the branch records the item in flight, and the item stays unconfirmed.
//
// Mutation witnessed: the reconciliation with the branch skipped → red
// (the item sent again).
func TestSecurityPosture_AResumedDismissSendsNothingTwice(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	runID, v := w.upTo(map[string]any{"security_alerts_mode": "enforce"}, nil)
	scratchState := filepath.Join(w.scratch, runID, "state.json")
	before, err := os.ReadFile(scratchState)
	if err != nil {
		t.Fatal(err)
	}
	w.dismissHijack = true
	w.node("dismiss", v, nil) // the request reached the server; the attempt dies before it records the answer
	w.dismissHijack = false
	if err := os.WriteFile(scratchState, before, 0o600); err != nil { // what the dead attempt leaves in scratch
		t.Fatal(err)
	}
	out := w.node("dismiss", v, nil) // the engine runs the node again
	if len(w.dismissed) != 1 || out["sent"] != float64(0) {
		t.Fatalf("the resumed dismiss = %v after %d request(s): want nothing sent again", out, len(w.dismissed))
	}
	if save := w.finish(v); save["outcome"] != "done" {
		t.Fatalf("the resumed run's save = %v", save)
	}
	st := w.state()
	if u, _ := st["unconfirmed"].(map[string]any); u["code_scanning:1"] == nil {
		t.Fatalf("unconfirmed = %v, want code_scanning:1 kept for a person", u)
	}
	if p, _ := st["proposals"].(map[string]any); p["code_scanning:1"] != nil {
		t.Fatalf("proposals = %v, want code_scanning:1 never proposed again", p)
	}
}

// A repeat answer means the server already holds a claim of this run for the
// item, which may have reached the forge: unconfirmed, never sent again.
//
// Mutation witnessed: repeat put back into the proposals → red.
func TestSecurityPosture_ARepeatAnswerStaysUnconfirmed(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	w.dismissAns = func([]map[string]any) (int, map[string]any) {
		return 200, map[string]any{"results": []map[string]any{{"source": "code_scanning", "number": 1, "dismissed": false, "code": "security_alerts_repeat"}}}
	}
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	w.dismissAns = nil
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if len(w.dismissed) != 1 {
		t.Fatalf("%d dismiss requests, want 1: a repeat is an outcome the bot cannot know, never resent", len(w.dismissed))
	}
	if u, _ := w.state()["unconfirmed"].(map[string]any); u["code_scanning:1"] == nil {
		t.Fatalf("unconfirmed = %v, want code_scanning:1", u)
	}
}

// A proposal rests on the files its triage cited, read again before the
// dismissal: a cited file changed on the default branch sends the alert back
// to triage, never to a dismissal.
//
// Mutation witnessed: the cited files' comparison skipped → red (dismissed).
func TestSecurityPosture_AChangedCitedFileIsTriagedAgainNeverDismissed(t *testing.T) {
	w := newYPWorld(t)
	w.commitOnDefault("tests/a.js", "// a fixture, never shipped\n", true)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, citing(nil, "tests/a.js"))
	c, _ := w.state()["classifications"].(map[string]any)["code_scanning:1"].(map[string]any)
	if files, _ := c["evidence_files"].(map[string]any); len(files) != 1 || files["tests/a.js"] == "" {
		t.Fatalf("classification = %v, want the cited file recorded with its blob", c)
	}
	w.commitOnDefault("tests/a.js", "export const shipped = true\n", false) // the file now ships
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if len(w.dismissed) != 0 {
		t.Fatalf("an alert whose cited file changed was dismissed: %v", w.dismissed)
	}
	st := w.state()
	if cl, _ := st["classifications"].(map[string]any); cl["code_scanning:1"] != nil {
		t.Fatalf("classifications = %v, want code_scanning:1 removed (triaged again)", cl)
	}
	if body, _ := w.issues[0]["body"].(string); !strings.Contains(body, "Sent back to triage") {
		t.Fatalf("the posture issue does not say the alert went back to triage:\n%s", body)
	}
	gittest.Run(t, w.ws, "pull", "-q", "origin", "main") // the next run clones the default branch as it is
	if out := w.posture(nil, citing(map[string][2]string{"code_scanning:1": {"real_fixable", ""}}, "tests/a.js")); out["delta"]["batch_size"] != float64(1) {
		t.Fatalf("the next run's delta = %v, want code_scanning:1 triaged again", out["delta"])
	}
}

// The triage names its files: a fixture citing none, or one the default
// branch does not hold, is escalated rather than proposed; a malformed list
// is a triage that does not answer its schema.
//
// Mutations witnessed: the no-file escalation removed → red (proposed); the
// evidence_files check removed → red (merged).
func TestSecurityPosture_ADismissalRestsOnCitedFiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
	}{{"none cited", nil}, {"a file the branch does not hold", []string{"tests/gone.js"}}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newYPWorld(t)
			w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
			w.posture(nil, citing(nil, tc.files...))
			if p, _ := w.state()["proposals"].(map[string]any); len(p) != 0 || len(w.board) != 1 {
				t.Fatalf("proposals %v, board %v: want no proposal and one escalation", p, w.board)
			}
		})
	}
	t.Run("malformed", func(t *testing.T) {
		w := newYPWorld(t)
		w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
		out := w.posture(nil, func(batch []any) []any {
			c := classifyAs(nil)(batch)
			c[0].(map[string]any)["evidence_files"] = "README.md"
			return c
		})
		if out["merge_triage"]["code"] != "TRIAGE_MISMATCH" {
			t.Fatalf("merge_triage = %v, want TRIAGE_MISMATCH on evidence_files that is not a list", out["merge_triage"])
		}
	})
}

// Every push of dismiss renews the lease: once it has pushed, the branch
// carries an expiry two hours ahead, so a run that takes over expired
// leases cannot take it while the request is out — even when the lease this
// worker recorded had run out.
//
// Mutation witnessed: the renewal keeping the recorded expiry → red (taken over).
func TestSecurityPosture_ADismissRenewsItsLeaseBeforeItSends(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	runID, v := w.upTo(map[string]any{"security_alerts_mode": "enforce"}, nil)
	w.editLease(runID, func(l map[string]any) { l["until"] = "2000-01-01T00:00:00Z" })
	if out := w.node("dismiss", v, nil); out["dismissed"] != float64(1) {
		t.Fatalf("dismiss = %v, want the proposal dismissed", out)
	}
	for _, subj := range strings.Split(strings.TrimSpace(gittest.Run(t, w.origin, "log", "-2", "--format=%s", "iterion/state/security-posture")), "\n") {
		_, until, _ := strings.Cut(subj, " until ")
		at, err := time.Parse(time.RFC3339, until)
		if err != nil || time.Until(at) < 90*time.Minute {
			t.Fatalf("pushed lease %q: want an expiry renewed two hours ahead", subj)
		}
	}
	w.run++ // another run, its own scratch
	o := w.vars(nil)
	w.node("preflight", o, nil)
	w.node("load_state", o, nil)
	if out := w.node("lease", o, nil); out["code"] != "LEASE_LOST" {
		t.Fatalf("another run's lease after the renewal = %v, want LEASE_LOST", out)
	}
}

// A worker whose lease ends too soon writes no posture issue: past the
// expiry another run may take the branch over between the check and the write.
//
// Mutation witnessed: the margin check removed → red (the issue written).
func TestSecurityPosture_AWorkerAtTheEndOfItsLeaseWritesNoIssue(t *testing.T) {
	w := newYPWorld(t)
	runID, v := w.upTo(nil, nil)
	w.node("dismiss", v, nil)
	w.editLease(runID, func(l map[string]any) { l["until"] = time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339) })
	w.node("escalate_diff", v, map[string]any{"board": w.board})
	if out := w.node("report", v, map[string]any{"board": w.board}); out["code"] != "LEASE_LOST" || len(w.issues) != 0 {
		t.Fatalf("report five minutes before the lease ends = %v, %d issue(s): want LEASE_LOST and nothing written", out, len(w.issues))
	}
}

// The worker marker is taken over only from a worker proven gone: a
// preflight that died before it finished (its process no longer lives), or a
// worker whose lease ran out. A live one keeps it.
//
// Mutations witnessed: a gone worker never recognized → red (the dead
// preflight blocks the run); the liveness check removed → red (a live
// preflight's marker taken).
func TestSecurityPosture_AWorkerProvenGoneIsTakenOver(t *testing.T) {
	w := newYPWorld(t)
	w.run++
	v := w.vars(nil)
	dir := filepath.Join(w.scratch, "run-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	marker := func(pid int, done bool) {
		raw, _ := json.Marshal(map[string]any{"nonce": "0123456789ab", "pid": pid, "host": host, "done": done})
		if err := os.WriteFile(filepath.Join(dir, "worker"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	marker(os.Getpid(), false) // a preflight still running
	if out := w.node("preflight", v, nil); out["code"] != "WORKER_DUPLICATE" {
		t.Fatalf("preflight beside a live one = %v, want WORKER_DUPLICATE", out)
	}
	marker(dead.Process.Pid, false) // a preflight that died before it finished
	if out := w.node("preflight", v, nil); out["ok"] != true {
		t.Fatalf("preflight after one that died = %v, want the marker taken over", out)
	}
	for _, id := range []string{"load_state", "lease"} {
		if out := w.node(id, v, nil); out["ok"] != true {
			t.Fatalf("%s = %v", id, out)
		}
	}
	if out := w.node("preflight", v, nil); out["code"] != "WORKER_DUPLICATE" { // its lease is live
		t.Fatalf("preflight beside a leased worker = %v, want WORKER_DUPLICATE", out)
	}
	w.editLease("run-1", func(l map[string]any) { l["until"] = time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339) })
	if out := w.node("preflight", v, nil); out["code"] != "WORKER_DUPLICATE" { // its exit grace may still run
		t.Fatalf("preflight ten minutes after a worker's lease ran out = %v, want WORKER_DUPLICATE", out)
	}
	w.editLease("run-1", func(l map[string]any) { l["until"] = "2000-01-01T00:00:00Z" }) // the leased worker is gone
	w.expireHead()
	for _, id := range []string{"preflight", "load_state", "lease"} {
		if out := w.node(id, v, nil); out["ok"] != true {
			t.Fatalf("%s after the leased worker ran out = %v, want the run taken over", id, out)
		}
	}
}

// lease and save_state run again after an attempt whose push landed: the
// push is recognized as this worker's, never a lost lease or a lost save.
//
// Mutations witnessed: the lease's own-push recognition removed → red; the
// save's → red.
func TestSecurityPosture_ANodeRunAgainAfterItsPushKeepsIt(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.run++
	v := w.vars(nil)
	w.node("preflight", v, nil)
	w.node("load_state", v, nil)
	w.node("lease", v, nil)
	if err := os.Remove(filepath.Join(w.scratch, "run-1", "lease.json")); err != nil { // died after the push, before the record
		t.Fatal(err)
	}
	if out := w.node("lease", v, nil); out["ok"] != true {
		t.Fatalf("lease run again after its push landed = %v, want it kept", out)
	}
	w.node("collect", v, nil)
	d := w.node("delta", v, nil)
	batch, _ := d["batch"].([]any)
	w.node("merge_triage", v, map[string]any{"classifications": classifyAs(nil)(batch)})
	w.node("dismiss", v, nil)
	if out := w.finish(v); out["outcome"] != "done" {
		t.Fatalf("save = %v", out)
	}
	if out := w.node("save_state", v, nil); out["outcome"] != "done" { // run again after its push landed
		t.Fatalf("save_state run again = %v, want done", out)
	}
}

// The run's decisions reach the branch before any board work: a board read
// that fails ends the run, and the next run reads every classification back
// (no LLM call).
//
// Mutation witnessed: dismiss's final push removed → red (triaged again).
func TestSecurityPosture_AFailedBoardReadLosesNoClassification(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js"), ypAlert("code_scanning", 2, "medium", "src/b.js")}
	_, v := w.upTo(nil, classifyAs(map[string][2]string{"code_scanning:2": {"real_needs_decision", ""}}))
	w.node("dismiss", v, nil) // then escalate_list fails: the run ends here
	w.expireHead()
	if out := w.posture(nil, nil); out["delta"]["has_batch"] != false || out["save_state"]["outcome"] != "done" {
		t.Fatalf("the next run = %v, want no triage and done", out)
	}
	if p, _ := w.state()["proposals"].(map[string]any); p["code_scanning:1"] == nil || len(w.board) != 1 {
		t.Fatalf("proposals %v, board %v: want the proposal and the escalation of the dead run's triage", p, w.board)
	}
}

// An unconfirmed dismissal is settled by what the forge reports: an alert
// that left as dismissed is recorded dismissed, one that left fixed leaves
// the list; one still open stays for a person.
//
// Mutation witnessed: the reconciliation removed → red (both stay unconfirmed).
func TestSecurityPosture_AnUnconfirmedDismissalIsSettledByTheForge(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js"), ypAlert("code_scanning", 5, "low", "tests/b.js"), ypAlert("code_scanning", 7, "low", "tests/c.js")}
	w.posture(nil, classifyAs(nil))
	w.dismissHijack = true
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	w.dismissHijack = false
	gone := ypAlert("code_scanning", 1, "high", "tests/a.js")
	gone["state"], gone["dismissed_reason"] = "dismissed", "used in tests" // the lost dismissal took
	fixed := ypAlert("code_scanning", 5, "low", "tests/b.js")
	fixed["state"] = "fixed"
	w.left["code_scanning"] = []map[string]any{gone, fixed}
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 7, "low", "tests/c.js")}
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	st := w.state()
	u, _ := st["unconfirmed"].(map[string]any)
	d, _ := st["dismissed"].(map[string]any)
	if len(u) != 1 || u["code_scanning:7"] == nil || d["code_scanning:1"] == nil || d["code_scanning:5"] != nil {
		t.Fatalf("unconfirmed %v, dismissed %v: want cs:1 dismissed, cs:5 gone, cs:7 still unconfirmed", u, d)
	}
	if len(w.dismissed) != 1 {
		t.Fatalf("%d dismiss requests, want 1", len(w.dismissed))
	}
}

// A dismiss run again after an attempt whose push landed but was never
// recorded keeps the lease: the pending commit is its own.
//
// Mutation witnessed: the pending commit not recognized → red (LEASE_LOST).
func TestSecurityPosture_ADismissRunAgainAfterItsPushKeepsTheLease(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	runID, v := w.upTo(nil, classifyAs(nil))
	w.node("dismiss", v, nil)
	parent := strings.TrimSpace(gittest.Run(t, w.origin, "rev-parse", "iterion/state/security-posture~1"))
	w.editLease(runID, func(l map[string]any) { // the push landed, its record did not
		l["pending"] = map[string]any{"sha": l["lease_sha"], "until": l["until"]}
		l["lease_sha"] = parent
	})
	if out := w.node("dismiss", v, nil); out["code"] != "" {
		t.Fatalf("dismiss run again after its push landed = %v, want the lease kept", out)
	}
	if save := w.finish(v); save["outcome"] != "done" {
		t.Fatalf("save = %v", save)
	}
}

// Bounded round (codex) on the enforce hardening.

// 1. A cited path that is not a regular file of the default branch (a
// symlink, whose blob is its target's NAME) is no evidence: escalated, never
// proposed; and a cited file that becomes a symlink goes back to triage.
//
// Mutations witnessed: merge_triage taking any tree entry as evidence → red;
// dismiss taking any tree entry → red.
func TestSecurityPosture_ASymlinkIsNoEvidence(t *testing.T) {
	w := newYPWorld(t)
	w.commitOnDefault("tests/real.js", "// a fixture\n", true)
	seed := t.TempDir()
	gittest.Run(t, seed, "clone", "-q", w.origin, "c")
	c := filepath.Join(seed, "c")
	if err := os.Symlink("real.js", filepath.Join(c, "tests", "link.js")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, c, "add", "tests/link.js")
	gittest.Run(t, c, "commit", "-q", "-m", "link")
	gittest.Run(t, c, "push", "-q", "origin", "HEAD:main")
	gittest.Run(t, w.ws, "pull", "-q", "origin", "main")
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/link.js")}
	w.posture(nil, citing(nil, "tests/link.js"))
	if p, _ := w.state()["proposals"].(map[string]any); len(p) != 0 || len(w.board) != 1 {
		t.Fatalf("a cited symlink: proposals %v, board %v — want escalated, never proposed", p, w.board)
	}

	// A cited regular file replaced by a symlink of the SAME blob (its text was
	// the target's name): the dismissal check refuses it all the same.
	d := newYPWorld(t)
	d.commitOnDefault("tests/real.js", "// a fixture\n", false)
	d.commitOnDefault("tests/twin.js", "real.js", true)
	d.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/twin.js")}
	d.posture(nil, citing(nil, "tests/twin.js"))
	seed = t.TempDir()
	gittest.Run(t, seed, "clone", "-q", d.origin, "c")
	c = filepath.Join(seed, "c")
	if err := os.Remove(filepath.Join(c, "tests", "twin.js")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.js", filepath.Join(c, "tests", "twin.js")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, c, "add", "tests/twin.js")
	gittest.Run(t, c, "commit", "-q", "-m", "twin is a link now")
	gittest.Run(t, c, "push", "-q", "origin", "HEAD:main")
	d.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	if len(d.dismissed) != 0 {
		t.Fatalf("a cited file that became a symlink of the same blob was dismissed: %v", d.dismissed)
	}
}

// 2. The cited files are read on the default branch as it is when the
// dismissal is decided, even when the repository switched its default branch
// since the run began.
//
// Mutation witnessed: the branch preflight read used instead → red.
func TestSecurityPosture_AnEvidenceCheckReadsTheCurrentDefaultBranch(t *testing.T) {
	w := newYPWorld(t)
	w.commitOnDefault("tests/a.js", "// a fixture\n", true)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, citing(nil, "tests/a.js"))
	_, v := w.upTo(map[string]any{"security_alerts_mode": "enforce"}, nil) // preflight read main
	seed := t.TempDir()
	gittest.Run(t, seed, "clone", "-q", w.origin, "c")
	c := filepath.Join(seed, "c")
	if err := os.WriteFile(filepath.Join(c, "tests", "a.js"), []byte("export const shipped = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, c, "commit", "-q", "-am", "ship it")
	gittest.Run(t, c, "push", "-q", "origin", "HEAD:refs/heads/next")
	gittest.Run(t, w.origin, "symbolic-ref", "HEAD", "refs/heads/next") // the default branch is next now
	if out := w.node("dismiss", v, nil); out["sent"] != float64(0) || len(w.dismissed) != 0 {
		t.Fatalf("dismiss after the default branch switched to one where the cited file changed = %v, %d request(s): want nothing sent", out, len(w.dismissed))
	}
}

// 3. The state a run pushes before the board work carries the alerts it saw
// and its cursor: a run that dies after an unconfirmed dismissal leaves a
// state the next run settles from.
//
// Mutation witnessed: the checkpoint without the snapshot → red.
func TestSecurityPosture_ACheckpointCarriesWhatTheRunSaw(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	_, v := w.upTo(map[string]any{"security_alerts_mode": "enforce"}, classifyAs(nil)) // a first run
	w.dismissHijack = true
	w.node("dismiss", v, nil) // the answer is lost, and the run dies before save_state
	w.dismissHijack = false
	w.expireHead()
	gone := ypAlert("code_scanning", 1, "high", "tests/a.js")
	gone["state"], gone["dismissed_reason"] = "dismissed", "used in tests" // the dismissal took
	w.open["code_scanning"] = nil
	w.left["code_scanning"] = []map[string]any{gone}
	w.posture(map[string]any{"security_alerts_mode": "enforce"}, nil)
	st := w.state()
	if u, _ := st["unconfirmed"].(map[string]any); len(u) != 0 {
		t.Fatalf("unconfirmed = %v after the forge reported the alert dismissed: the dead run's checkpoint lost what it saw", u)
	}
}

// 4. A finished preflight whose worker died before its lease holds the
// marker for a bounded time only, then the run is taken over; a fresh one
// keeps it.
//
// Mutation witnessed: a finished preflight's marker never expiring → red.
func TestSecurityPosture_AWorkerDeadBeforeItsLeaseIsTakenOver(t *testing.T) {
	w := newYPWorld(t)
	w.run++
	v := w.vars(nil)
	if out := w.node("preflight", v, nil); out["ok"] != true {
		t.Fatalf("preflight = %v", out)
	}
	if out := w.node("preflight", v, nil); out["code"] != "WORKER_DUPLICATE" { // the first may still be on its way to the lease
		t.Fatalf("a second preflight right after the first = %v, want WORKER_DUPLICATE", out)
	}
	path := filepath.Join(w.scratch, "run-1", "worker")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["at"] = time.Now().UTC().Add(-31 * time.Minute).Format(time.RFC3339) // it never reached its lease
	raw, _ = json.Marshal(m)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := w.node("preflight", v, nil); out["ok"] != true {
		t.Fatalf("preflight after a worker that never leased in 31 minutes = %v, want it taken over", out)
	}
}

// 5. A cited path the shell or git cannot carry (a NUL, a control
// character) is a triage that does not answer its schema, never a crash
// after the lease; a saved one is a corrupt state.
//
// Mutation witnessed: control characters accepted → red.
func TestSecurityPosture_AnUnusablePathIsRefusedNotACrash(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	out := w.posture(nil, citing(nil, "README.md\x00extra"))
	if out["merge_triage"]["code"] != "TRIAGE_MISMATCH" {
		t.Fatalf("merge_triage on a NUL path = %v, want TRIAGE_MISMATCH", out["merge_triage"])
	}
	seed := t.TempDir()
	gittest.Run(t, seed, "init", "-q", "-b", "s")
	st := `{"schema_version":1,"cursor":"","alerts":{},"classifications":{"code_scanning:1":{"class":"unknown","fingerprint":"x","reason":"","evidence":"","evidence_files":{"a\u0001b":"x"}}},"proposals":{},"dismissed":{},"unconfirmed":{},"escalated":{},"runs":[]}`
	if err := os.WriteFile(filepath.Join(seed, "state.json"), []byte(st), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "state.json")
	gittest.Run(t, seed, "commit", "-q", "-m", "Yellow Card: state")
	gittest.Run(t, seed, "push", "-q", "--force", w.origin, "HEAD:refs/heads/iterion/state/security-posture")
	if out := w.posture(nil, classifyAs(nil)); out["load_state"]["code"] != "STATE_CORRUPT" {
		t.Fatalf("a saved control character in a cited path = %v, want STATE_CORRUPT before the lease", out["load_state"])
	}
}

// Revi round on #4092.

// R4165cd. A final checkpoint that fails after dismiss already carries a code
// (here an answer lost while another run moved the branch) still marks the
// lease lost: no board work follows.
//
// Mutation witnessed: lease_lost read back from the code alone → red.
func TestSecurityPosture_ALostCheckpointAfterAnyOutcomeSkipsTheBoard(t *testing.T) {
	w := newYPWorld(t)
	w.open["code_scanning"] = []map[string]any{ypAlert("code_scanning", 1, "high", "tests/a.js")}
	w.posture(nil, classifyAs(nil))
	_, v := w.upTo(map[string]any{"security_alerts_mode": "enforce"}, nil)
	moved := t.TempDir()
	gittest.Run(t, moved, "init", "-q")
	w.dismissHook = func() { // the branch moves while the request is out
		for _, args := range [][]string{
			{"fetch", "-q", w.origin, "iterion/state/security-posture"},
			{"checkout", "-q", "FETCH_HEAD"},
			{"commit", "-q", "--allow-empty", "-m", "moved"},
			{"push", "-q", "--force", w.origin, "HEAD:refs/heads/iterion/state/security-posture"},
		} {
			c := exec.Command("git", args...)
			c.Dir, c.Env = moved, gittest.Env()
			if out, err := c.CombinedOutput(); err != nil {
				panic("moving the branch: " + err.Error() + ": " + string(out))
			}
		}
	}
	w.dismissHijack = true
	out := w.node("dismiss", v, nil)
	if out["code"] != "DISMISS_OUTCOME_UNKNOWN" || out["lease_lost"] != true {
		t.Fatalf("dismiss whose answer was lost and whose checkpoint then failed = %v, want DISMISS_OUTCOME_UNKNOWN with lease_lost (no board work)", out)
	}
}
