package e2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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
	run        int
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
			list := w.analyses
			if list == nil {
				list = []map[string]any{} // the server always answers a list
			}
			reply(200, map[string]any{"analyses": list, "count": len(list)})
		case "alerts":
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
		if w.dismissAns != nil {
			status, ans := w.dismissAns(items)
			reply(status, ans)
			return
		}
		res := make([]map[string]any, 0, len(items))
		for _, it := range items {
			res = append(res, map[string]any{"source": it["source"], "number": it["number"], "dismissed": true})
		}
		reply(200, map[string]any{"results": res})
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
			reply(200, list)
		case http.MethodPost:
			issue := map[string]any{"number": float64(len(w.issues) + 1), "title": body["title"], "body": body["body"],
				"html_url": "https://github.example/" + ypRepo + "/issues/1"}
			w.issues = append(w.issues, issue)
			reply(201, issue)
		case http.MethodPatch:
			w.issues[0]["body"] = body["body"]
			reply(200, w.issues[0])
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
	step("dismiss", nil)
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
// map gives for its id, fixture_or_false_positive / used in tests otherwise.
func classifyAs(m map[string][2]string) func([]any) []any {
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
			out = append(out, map[string]any{"id": id, "class": c[0], "reason": "because", "dismiss_reason": reason, "evidence": "read " + id})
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
		w.board = []map[string]any{{"title": "filed elsewhere", "body": "…\n\n<!-- yellow-card:code_scanning:2 -->"}}
		w.posture(nil, classifyAs(map[string][2]string{"code_scanning:2": {"unknown", ""}}))
		if len(w.board) != 1 {
			t.Fatalf("board = %v, want the existing issue only", w.board)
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
