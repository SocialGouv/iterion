package bots

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/gittest"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
)

// rgaa-review (Inclusion) reviews the accessibility of what a pull request
// changes. These tests run the bot's REAL tool bodies — the JavaScript the
// compiled IR carries, rendered the way the runtime renders a `script:`
// (every {{ref}} a JSON literal, rgaaRenderScript) — and pin the three
// promises the review owes the pull request it is posted on:
//
//   - a diff that changes no interface file costs no engine and no model,
//     and still answers with a success status;
//   - a diff that could not be read FAILS CLOSED: zero findings out of zero
//     files read is not an approval (review-pr's TestTheGateRefusesAReview-
//     ThatReadNothing, the same rule);
//   - the publish carries its status even when the anchors went stale.

const rgaaReviewBot = "rgaa-review"

func rgaaReviewNeeds(t *testing.T, bins ...string) {
	t.Helper()
	for _, bin := range bins {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
}

// rgaaReviewScripts returns the script body of every tool node of the bot:
// all of its glue is JavaScript (the slim sandbox image carries node, not
// python).
func rgaaReviewScripts(t *testing.T) map[string]string {
	t.Helper()
	wf := compilePlanPhaseBot(t, rgaaReviewBot)
	out := map[string]string{}
	for id, n := range wf.Nodes {
		tn, ok := n.(*ir.ToolNode)
		if !ok {
			continue
		}
		if strings.TrimSpace(tn.Script) == "" || tn.Language != "js" {
			t.Fatalf("tool node %s is not a js script (language %q)", id, tn.Language)
		}
		out[id] = tn.Script
	}
	return out
}

// rgaaReviewPrecheck runs diff_precheck on ws against base.
func rgaaReviewPrecheck(t *testing.T, ws, base string) map[string]any {
	t.Helper()
	return rgaaReviewPrecheckIn(t, ws, base, ".")
}

// rgaaReviewPrecheckIn runs diff_precheck on ws against base with the engine
// rooted at package_dir pkg.
func rgaaReviewPrecheckIn(t *testing.T, ws, base, pkg string) map[string]any {
	t.Helper()
	r := rgaaRunNode(t, rgaaReviewScripts(t), "diff_precheck", t.TempDir(), nil, map[string]any{
		"vars.workspace_dir": ws,
		"vars.base_ref":      base,
		"vars.package_dir":   pkg,
		"vars.force_jsx":     false,
	})
	if r.Code != 0 {
		t.Fatalf("diff_precheck died (exit %d): %s", r.Code, r.Stderr)
	}
	return r.Out
}

type rgaaReviewPublished struct {
	PRURL    string           `json:"pr_url"`
	Summary  string           `json:"summary"`
	Mode     string           `json:"mode"`
	Comments []map[string]any `json:"comments"`
	Gate     map[string]any   `json:"gate"`
}

// rgaaReviewPublishValues is what publish_review reads on a reviewed diff
// with no finding; a case overrides the keys it is about.
func rgaaReviewPublishValues(ws, head string) map[string]any {
	return map[string]any{
		"vars.workspace_dir":     ws,
		"vars.pr_url":            "https://github.com/acme/widgets/pull/7",
		"vars.forge_publish_url": "",
		"vars.pr_review_mode":    "inline",
		"vars.gate_enabled":      true,
		"vars.gate_severity":     "bloquant",
		"vars.gate_context":      "inclusion/rgaa",
		"run.url":                "https://iterion.example/studio/runs/run-42",
		"run.id":                 "run-42",
		"input.reviewed_sha":     head,
		"input.scope_state":      "review",
		"input.scope_files":      1,
		"input.package_dir":      ".",
		"input.ui_files":         []any{"src/App.tsx"},
		"input.changed_lines":    map[string]any{"src/App.tsx": [][]int{{1, 100}}},
		"input.engine_findings":  []any{},
		"input.agent_findings":   "[]",
		"input.open_ids":         "[]",
		"input.kept":             3,
		"input.dropped":          90,
		"input.asked":            3,
		"input.rejected":         0,
		"input.reason":           "",
		"input.ai_model":         "",
		"input.ai_tokens":        "",
	}
}

// rgaaReviewPublish runs publish_review against a stand-in of the iterion
// forge-publish endpoint and returns what the endpoint received (nil when
// nothing was POSTed) and the node's own output.
func rgaaReviewPublish(t *testing.T, values map[string]any) (*rgaaReviewPublished, map[string]any) {
	t.Helper()
	var got *rgaaReviewPublished
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok := r.Header.Get("X-Iterion-Run"); tok != "run-token" {
			t.Errorf("publish authenticated with %q, want the run's publish grant", tok)
		}
		raw, _ := io.ReadAll(r.Body)
		got = &rgaaReviewPublished{}
		if err := json.Unmarshal(raw, got); err != nil {
			t.Errorf("publish payload is not JSON: %v (%q)", err, raw)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"published": true, "review_url": "https://forge/review/1", "provider": "github",
			"comments_posted": len(got.Comments), "gate_posted": got.Gate != nil, "gate_state": "success", "gate_sha": "abc",
		})
	}))
	defer srv.Close()
	if values["vars.forge_publish_url"] == "" {
		values["vars.forge_publish_url"] = srv.URL + "/api/v1/forge/publish-review"
	}
	r := rgaaRunNode(t, rgaaReviewScripts(t), "publish_review", t.TempDir(), []string{"__ITERION_SECRET_forge_publish_token__=run-token"}, values)
	if r.Code != 0 {
		t.Fatalf("publish_review died (exit %d): %s", r.Code, r.Stderr)
	}
	return got, r.Out
}

// rgaaReviewRepo is a repository whose main branch holds one component and a
// README, checked out on a feature branch that has changed nothing yet.
func rgaaReviewRepo(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	ws := t.TempDir()
	git := func(args ...string) string { t.Helper(); return gittest.Run(t, ws, args...) }
	git("init", "--quiet", "-b", "main")
	rgaaReviewWrite(t, ws, "README.md", "# widgets\n")
	rgaaReviewWrite(t, ws, "src/App.tsx", "export const App = () => <main><h1>Widgets</h1></main>;\n")
	rgaaReviewWrite(t, ws, "legacy.html", "<p>old</p>\n")
	git("add", "-A")
	git("commit", "--quiet", "-m", "base")
	git("checkout", "--quiet", "-b", "feature")
	return ws, git
}

func rgaaReviewWrite(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func rgaaReviewStrings(v any) []string {
	var out []string
	for _, x := range asAnySlice(v) {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

func asAnySlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// TestRgaaReviewPrecheckClassifiesTheDiff: the scope is the diff against the
// merge-base, narrowed to the interface files the checkout still holds, and
// every way of NOT knowing it is the `unresolved` state with the -1 sentinel.
func TestRgaaReviewPrecheckClassifiesTheDiff(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")

	t.Run("an empty diff is nothing to review", func(t *testing.T) {
		ws, _ := rgaaReviewRepo(t)
		out := rgaaReviewPrecheck(t, ws, "main")
		if out["state"] != "nothing" || out["is_empty"] != true || rgaaInt(out["changed_files"]) != 0 {
			t.Fatalf("empty diff read as %v", out)
		}
	})

	t.Run("a diff with no interface file is nothing to review", func(t *testing.T) {
		ws, git := rgaaReviewRepo(t)
		rgaaReviewWrite(t, ws, "README.md", "# widgets, documented\n")
		rgaaReviewWrite(t, ws, "server/main.go", "package main\n")
		git("add", "-A")
		git("commit", "--quiet", "-m", "docs and backend")
		out := rgaaReviewPrecheck(t, ws, "main")
		if out["state"] != "nothing" || rgaaInt(out["changed_files"]) != 2 || rgaaInt(out["ui_count"]) != 0 {
			t.Fatalf("non-interface diff read as %v", out)
		}
	})

	t.Run("interface files are the scope, deletions excluded", func(t *testing.T) {
		ws, git := rgaaReviewRepo(t)
		rgaaReviewWrite(t, ws, "src/App.tsx", "export const App = () => <main><img src=\"x.png\" /></main>;\n")
		rgaaReviewWrite(t, ws, "src/theme.scss", "a { color: #777; }\n")
		rgaaReviewWrite(t, ws, "server/main.go", "package main\n")
		git("rm", "--quiet", "legacy.html")
		git("add", "-A")
		git("commit", "--quiet", "-m", "ui")
		// Uncommitted edits are part of the working-tree scope too.
		rgaaReviewWrite(t, ws, "pages/Contact.vue", "<template><a href=\"/\">ici</a></template>\n")
		git("add", "pages/Contact.vue")
		out := rgaaReviewPrecheck(t, ws, "main")
		want := []string{"pages/Contact.vue", "src/App.tsx", "src/theme.scss"}
		if out["state"] != "review" || !slices.Equal(rgaaReviewStrings(out["ui_files"]), want) || rgaaInt(out["ui_count"]) != 3 {
			t.Fatalf("interface diff read as %v, want ui_files %v", out, want)
		}
		head := git("rev-parse", "HEAD")
		base := git("rev-parse", "main")
		if out["reviewed_sha"] != head || out["base_sha"] != base {
			t.Fatalf("reviewed_sha/base_sha = %v/%v, want %s/%s", out["reviewed_sha"], out["base_sha"], head, base)
		}
	})

	t.Run("a base that does not resolve is unresolved, never empty", func(t *testing.T) {
		ws, _ := rgaaReviewRepo(t)
		out := rgaaReviewPrecheck(t, ws, "no-such-branch")
		if out["state"] != "unresolved" || rgaaInt(out["changed_files"]) != -1 {
			t.Fatalf("unresolvable base read as %v — an unread scope must never look like an empty one", out)
		}
	})

	t.Run("a workspace with no checkout is unresolved", func(t *testing.T) {
		out := rgaaReviewPrecheck(t, t.TempDir(), "main")
		if out["state"] != "unresolved" || rgaaInt(out["changed_files"]) != -1 {
			t.Fatalf("a workspace with no git checkout read as %v", out)
		}
	})
}

// TestRgaaReviewNothingToReviewCallsNoModel: the no-interface and the
// unresolved paths go from diff_precheck straight to the publish step, and
// nothing that path can reach is a model; the only door to the adjudicator is
// a worklist that kept something.
func TestRgaaReviewNothingToReviewCallsNoModel(t *testing.T) {
	wf := compilePlanPhaseBot(t, rgaaReviewBot)
	if wf.Entry != "diff_precheck" {
		t.Fatalf("entry is %q, want diff_precheck — the scope must be known before anything is spent", wf.Entry)
	}
	var shortcut, onward *ir.Edge
	for _, e := range wf.Edges {
		if e.From != "diff_precheck" {
			continue
		}
		switch e.To {
		case "publish_review":
			shortcut = e
		case "prepare":
			onward = e
		case "package_dir_invalid":
			// A typed fail node, before any engine or model:
			// TestRgaaReviewPackageDir pins its guard.
			if _, ok := wf.Nodes[e.To].(*ir.FailNode); !ok {
				t.Errorf("diff_precheck -> %s is not a fail node", e.To)
			}
		default:
			t.Errorf("diff_precheck routes to %s, which this test does not know", e.To)
		}
	}
	if shortcut == nil || !strings.Contains(shortcut.ExpressionSrc, "state != 'review'") {
		t.Fatalf("no diff_precheck -> publish_review edge guarded on the state: %+v", shortcut)
	}
	if onward == nil || !onward.IsElse {
		t.Fatalf("diff_precheck -> prepare must be the else edge, taken only when there is something to review: %+v", onward)
	}
	// Everything reachable from the publish step: none of it may be a model.
	seen := map[string]bool{}
	queue := []string{"publish_review"}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		if _, isLLM := wf.Nodes[n].(ir.LLMNode); isLLM {
			t.Errorf("%s is a model, reachable after the no-review shortcut", n)
		}
		for _, e := range wf.Edges {
			if e.From == n {
				queue = append(queue, e.To)
			}
		}
	}
	// The adjudicator's only door.
	var into []*ir.Edge
	for _, e := range wf.Edges {
		if e.To == "adjudicate" {
			into = append(into, e)
		}
	}
	if len(into) != 1 || into[0].From != "worklist" || !strings.Contains(into[0].ExpressionSrc, "outputs.worklist.asked > 0") {
		t.Fatalf("the adjudicator must be reached only from a worklist that kept a criterion, got %+v", into)
	}

	// And the shortcut answers: a success status, « rien à relire ».
	rgaaReviewNeeds(t, "node", "git")
	ws, git := rgaaReviewRepo(t)
	values := rgaaReviewPublishValues(ws, git("rev-parse", "HEAD"))
	values["input.scope_state"] = "nothing"
	values["input.scope_files"] = 0
	values["input.engine_findings"] = "[]"
	values["input.reason"] = "2 changed file(s), none of them a user interface file"
	got, out := rgaaReviewPublish(t, values)
	if got == nil {
		t.Fatal("nothing was published: the pull request is left with no answer")
	}
	if got.Gate == nil || rgaaInt(got.Gate["blocking_count"]) != 0 || got.Gate["context"] != "inclusion/rgaa" {
		t.Fatalf("a diff with no interface file must post a success status on inclusion/rgaa, got gate %v", got.Gate)
	}
	if !strings.Contains(got.Summary, "rien à relire") || len(got.Comments) != 0 {
		t.Fatalf("summary %q / %d comments, want « rien à relire » and no comment", got.Summary, len(got.Comments))
	}
	if out["published"] != true {
		t.Fatalf("publish output %v", out)
	}
}

// TestRgaaReviewUnresolvedScopeFailsClosed: every shape of "the scope was
// not answered" blocks, with a note saying why — review-pr's rule.
func TestRgaaReviewUnresolvedScopeFailsClosed(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	ws, git := rgaaReviewRepo(t)
	head := git("rev-parse", "HEAD")
	for _, tc := range []struct {
		name  string
		state any
		files any
	}{
		{"the unresolved state", "unresolved", -1},
		{"the -1 sentinel under a review state", "review", -1},
		{"a null render", nil, nil},
		{"a Go nil render", "<nil>", "<nil>"},
		{"nothing at all", "", ""},
		{"prose instead of a count", "review", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := rgaaReviewPublishValues(ws, head)
			values["input.scope_state"] = tc.state
			values["input.scope_files"] = tc.files
			got, _ := rgaaReviewPublish(t, values)
			if got == nil || got.Gate == nil {
				t.Fatal("published no status: an unread pull request must still be answered, red")
			}
			if rgaaInt(got.Gate["blocking_count"]) < 1 {
				t.Errorf("blocking_count = %v on a review that read NO code", got.Gate["blocking_count"])
			}
			note, _ := got.Gate["note"].(string)
			if !strings.Contains(note, "no code was reviewed") {
				t.Errorf("the status must say why it is red, got %q", note)
			}
		})
	}

	t.Run("a resolved scope with no findings passes", func(t *testing.T) {
		got, _ := rgaaReviewPublish(t, rgaaReviewPublishValues(ws, head))
		if got == nil || got.Gate == nil || rgaaInt(got.Gate["blocking_count"]) != 0 {
			t.Fatalf("a clean reviewed diff must post success, got %+v", got)
		}
		if !strings.Contains(got.Summary, "aucune non-conformité RGAA sur les fichiers modifiés") {
			t.Errorf("summary %q", got.Summary)
		}
	})

	t.Run("an unreadable finding set fails closed", func(t *testing.T) {
		values := rgaaReviewPublishValues(ws, head)
		values["input.agent_findings"] = "See the structured findings."
		got, _ := rgaaReviewPublish(t, values)
		if got == nil || got.Gate == nil || rgaaInt(got.Gate["blocking_count"]) < 1 {
			t.Fatalf("an unreadable finding set must block, got %+v", got)
		}
	})
}

// TestRgaaReviewPublishesFindingsAndTheRunLink: the findings become inline
// comments with their criterion and remediation, the summary counts them in
// French and ends with the run that wrote it, and the status reds only from
// gate_severity up.
func TestRgaaReviewPublishesFindingsAndTheRunLink(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	ws, git := rgaaReviewRepo(t)
	values := rgaaReviewPublishValues(ws, git("rev-parse", "HEAD"))
	values["input.engine_findings"] = []any{
		map[string]any{"criterion": "1.1", "criteria": []any{"1.1"}, "file": "src/App.tsx", "line": 3, "severity": "bloquant", "message": "Image sans alternative textuelle.", "remediation": "Ajouter un attribut alt.", "ruleId": "img-alt-missing"},
	}
	values["input.agent_findings"] = `[{"criterion":"6.1","criteria":["6.1"],"file":"src/App.tsx","line":5,"severity":"mineur","message":"Intitulé de lien peu explicite.","remediation":"","ruleId":"agent:6.1"}]`
	values["input.open_ids"] = `["3.2"]`

	got, out := rgaaReviewPublish(t, values)
	if got == nil {
		t.Fatal("nothing published")
	}
	if len(got.Comments) != 2 {
		t.Fatalf("want 2 inline comments, got %+v", got.Comments)
	}
	first, _ := got.Comments[0]["body"].(string)
	if got.Comments[0]["path"] != "src/App.tsx" || rgaaInt(got.Comments[0]["line"]) != 3 || !strings.Contains(first, "**RGAA 1.1**") || !strings.Contains(first, "Ajouter un attribut alt.") {
		t.Errorf("first comment %+v", got.Comments[0])
	}
	if !strings.Contains(got.Summary, "Inclusion — 2 non-conformités RGAA sur les fichiers modifiés.") {
		t.Errorf("summary headline missing: %s", got.Summary)
	}
	if !strings.Contains(got.Summary, "3.2") {
		t.Errorf("the criteria left « à évaluer » must be named: %s", got.Summary)
	}
	if !strings.Contains(got.Summary, "🤖 [iterion](https://iterion.cloud) · run [`run-42`](https://iterion.example/studio/runs/run-42)") {
		t.Errorf("the summary must end with the run link: %s", got.Summary)
	}
	if rgaaInt(got.Gate["blocking_count"]) != 1 || got.Gate["audited_sha"] == nil {
		t.Errorf("gate %v: want 1 blocking (the bloquant one, not the mineur) pinned to the reviewed sha", got.Gate)
	}
	if rgaaInt(out["total_findings"]) != 2 || len(asAnySlice(out["findings"])) != 2 {
		t.Errorf("the hand-off must carry the findings the review posted: %v", out)
	}

	t.Run("a caller-chosen run id never lands raw in the link label", func(t *testing.T) {
		v := rgaaReviewPublishValues(ws, git("rev-parse", "HEAD"))
		v["run.id"] = "x](https:evil.example)"
		got, _ := rgaaReviewPublish(t, v)
		if strings.Contains(got.Summary, "evil.example") {
			t.Errorf("the run id reached the summary: %s", got.Summary)
		}
	})

	t.Run("no pull request: built, not published", func(t *testing.T) {
		v := rgaaReviewPublishValues(ws, git("rev-parse", "HEAD"))
		v["vars.pr_url"] = ""
		got, out := rgaaReviewPublish(t, v)
		if got != nil || out["published"] != false {
			t.Errorf("published without a pull request: %+v %v", got, out)
		}
	})
}

// TestRgaaReviewBudgetIsSizedForOnePullRequest pins the caps the manifest's
// changelog promises: one branch, $5, 45 minutes.
func TestRgaaReviewBudgetIsSizedForOnePullRequest(t *testing.T) {
	wf := compilePlanPhaseBot(t, rgaaReviewBot)
	b := wf.Budget
	if b == nil {
		t.Fatal("no budget block")
	}
	if b.MaxCostUSD != 5 || b.MaxDuration != "45m" || b.MaxParallelBranches != 1 {
		t.Fatalf("budget %+v, want max_cost_usd 5, max_duration 45m, max_parallel_branches 1", *b)
	}
	// One adjudicator, read-only, with only the readers.
	var llm []string
	for id, n := range wf.Nodes {
		if _, ok := n.(ir.LLMNode); ok {
			llm = append(llm, id)
		}
	}
	if !slices.Equal(llm, []string{"adjudicate"}) {
		t.Fatalf("model nodes %v, want exactly [adjudicate]", llm)
	}
}

// TestRgaaReviewPackageDir pins the monorepo contract of `package_dir`: the
// engine runs in the package (its .ultra11yrc.json, its framework), so the
// precheck keeps only the interface files changed under it and names them
// from there; a package_dir that is not a directory inside the workspace is
// the typed refusal PACKAGE_DIR_INVALID; and the publish prefixes every
// finding back, so the inline anchors are repository paths.
func TestRgaaReviewPackageDir(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	ws := t.TempDir()
	git := func(args ...string) string { t.Helper(); return gittest.Run(t, ws, args...) }
	git("init", "--quiet", "-b", "main")
	rgaaReviewWrite(t, ws, "README.md", "# monorepo\n")
	rgaaReviewWrite(t, ws, "packages/app/.ultra11yrc.json", "{}\n")
	rgaaReviewWrite(t, ws, "packages/app/src/App.tsx", "export const App = () => <main><h1>App</h1></main>;\n")
	rgaaReviewWrite(t, ws, "packages/api/src/Mail.tsx", "export const Mail = () => <p>mail</p>;\n")
	git("add", "-A")
	git("commit", "--quiet", "-m", "base")
	git("checkout", "--quiet", "-b", "feature")
	rgaaReviewWrite(t, ws, "packages/app/src/Page.tsx", "export const Page = () => <img src=\"/a.png\" />;\n")
	rgaaReviewWrite(t, ws, "packages/api/src/Mail.tsx", "export const Mail = () => <img src=\"/b.png\" />;\n")
	git("add", "-A")
	git("commit", "--quiet", "-m", "change")

	t.Run("only the package's interface files, named from the package", func(t *testing.T) {
		for _, pkg := range []string{"packages/app", "./packages/app/", "packages//app"} {
			out := rgaaReviewPrecheckIn(t, ws, "main", pkg)
			if out["state"] != "review" || out["package_dir"] != "packages/app" || out["fail_code"] != "" {
				t.Fatalf("package_dir %q: %v", pkg, out)
			}
			if got := rgaaReviewStrings(out["ui_files"]); !slices.Equal(got, []string{"src/Page.tsx"}) {
				t.Fatalf("package_dir %q: ui_files %v, want [src/Page.tsx] (relative to the package, the other package's change left out)", pkg, got)
			}
			if rgaaInt(out["changed_files"]) != 2 || rgaaInt(out["ui_count"]) != 1 {
				t.Fatalf("package_dir %q: counts %v", pkg, out)
			}
		}
	})

	t.Run("the workspace root keeps every interface file, repository-relative", func(t *testing.T) {
		out := rgaaReviewPrecheckIn(t, ws, "main", ".")
		if got := rgaaReviewStrings(out["ui_files"]); out["package_dir"] != "." || !slices.Equal(got, []string{"packages/api/src/Mail.tsx", "packages/app/src/Page.tsx"}) {
			t.Fatalf("package_dir \".\": %v", out)
		}
	})

	t.Run("a package the change does not touch has nothing to review", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Join(ws, "packages", "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		out := rgaaReviewPrecheckIn(t, ws, "main", "packages/docs")
		if reason, _ := out["reason"].(string); out["state"] != "nothing" || !strings.Contains(reason, "under packages/docs") {
			t.Fatalf("an untouched package: %v", out)
		}
	})

	t.Run("a package_dir that is no directory inside the workspace is refused, typed", func(t *testing.T) {
		if err := os.Symlink(t.TempDir(), filepath.Join(ws, "escape")); err != nil {
			t.Fatal(err)
		}
		// "packages/" + "../.." is split so scripts/ci/affected's scan does
		// not take the escape for a read of the repository it climbs to.
		for _, pkg := range []string{"../" + filepath.Base(ws), "packages/" + "../..", "..", ws, "/etc", "packages/missing", "packages/app/src/Page.tsx", "escape"} {
			out := rgaaReviewPrecheckIn(t, ws, "main", pkg)
			if out["state"] != "refused" || out["fail_code"] != "PACKAGE_DIR_INVALID" || len(rgaaReviewStrings(out["ui_files"])) != 0 {
				t.Errorf("package_dir %q was not refused: %v", pkg, out)
			}
		}
	})

	t.Run("the graph routes the refusal to its typed fail node, never to the publish", func(t *testing.T) {
		wf := compilePlanPhaseBot(t, rgaaReviewBot)
		var toFail, toPublish string
		for _, e := range wf.Edges {
			if e.From != "diff_precheck" {
				continue
			}
			switch e.To {
			case "package_dir_invalid":
				toFail = e.ExpressionSrc
			case "publish_review":
				toPublish = e.ExpressionSrc
			}
		}
		if !strings.Contains(toFail, "== 'refused'") || !strings.Contains(toPublish, "!= 'refused'") {
			t.Fatalf("diff_precheck edges: to the fail node %q, to the publish %q", toFail, toPublish)
		}
		if f, ok := wf.Nodes["package_dir_invalid"].(*ir.FailNode); !ok || f.Code != "PACKAGE_DIR_INVALID" {
			t.Fatalf("package_dir_invalid is %#v", wf.Nodes["package_dir_invalid"])
		}
	})

	t.Run("the published anchors are repository paths", func(t *testing.T) {
		values := rgaaReviewPublishValues(ws, git("rev-parse", "HEAD"))
		values["input.package_dir"] = "packages/app"
		values["input.ui_files"] = []any{"src/Page.tsx"}
		values["input.changed_lines"] = map[string]any{"packages/app/src/Page.tsx": [][]int{{1, 100}}}
		values["input.engine_findings"] = []any{
			map[string]any{"criterion": "1.1", "criteria": []any{"1.1"}, "file": "src/Page.tsx", "line": 1, "severity": "bloquant", "message": "Image sans alternative textuelle.", "remediation": "Ajouter un attribut alt.", "ruleId": "img-alt-missing"},
		}
		values["input.agent_findings"] = `[{"criterion":"6.1","criteria":["6.1"],"file":"src/Page.tsx","line":1,"severity":"mineur","message":"Lien peu explicite.","remediation":"","ruleId":"agent:6.1"}]`
		got, out := rgaaReviewPublish(t, values)
		if got == nil || len(got.Comments) != 2 {
			t.Fatalf("want 2 inline comments, got %+v", got)
		}
		for _, c := range got.Comments {
			if c["path"] != "packages/app/src/Page.tsx" {
				t.Errorf("inline comment anchored on %v, want the repository path packages/app/src/Page.tsx", c["path"])
			}
		}
		for _, f := range asAnySlice(out["findings"]) {
			if file := f.(map[string]any)["file"]; file != "packages/app/src/Page.tsx" {
				t.Errorf("the hand-off names %v, want the repository path", file)
			}
		}
	})
}

func TestRgaaReviewScopeSafety(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	for _, name := range []string{"outside.html", "App.xhtml", "App.js", "App.custom"} {
		t.Run(name, func(t *testing.T) {
			ws, git := rgaaReviewRepo(t)
			force := strings.HasSuffix(name, ".js") || strings.HasSuffix(name, ".custom")
			if name == "outside.html" {
				outside := filepath.Join(t.TempDir(), "private.html")
				if err := os.WriteFile(outside, []byte("<img src='private.png'>"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(ws, name)); err != nil {
					t.Fatal(err)
				}
			} else {
				rgaaReviewWrite(t, ws, name, "<img src='bad.png' />\n")
			}
			git("add", "-A")
			git("commit", "--quiet", "-m", "candidate")
			r := rgaaRunNode(t, rgaaReviewScripts(t), "diff_precheck", t.TempDir(), nil, map[string]any{
				"vars.workspace_dir": ws, "vars.base_ref": "main", "vars.package_dir": ".", "vars.force_jsx": force,
			})
			if r.Code != 0 {
				t.Fatalf("precheck died: %s", r.Stderr)
			}
			if name == "outside.html" {
				if r.Out["state"] != "unresolved" {
					t.Fatalf("external content accepted: %v", r.Out)
				}
			} else if r.Out["state"] != "review" || !slices.Equal(rgaaReviewStrings(r.Out["ui_files"]), []string{name}) {
				t.Fatalf("candidate silently skipped: %v", r.Out)
			}
		})
	}
}

func TestRgaaReviewPublishHealthDetectsPartialDelivery(t *testing.T) {
	rgaaReviewNeeds(t, "node")
	for _, tc := range []struct {
		name, fallback string
		sent, posted   int
		want           bool
	}{
		{"partial", "partial", 3, 1, true}, {"unexplained loss", "", 3, 1, true},
		{"all lost", "partial", 3, 0, true}, {"summary", "summary", 3, 0, false}, {"complete", "", 3, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rgaaRunNode(t, rgaaReviewScripts(t), "publish_health", t.TempDir(), nil, map[string]any{
				"input.pr_url": "https://github.com/acme/widgets/pull/7", "input.published": true,
				"input.comments_posted": tc.posted, "input.comments_sent": tc.sent, "input.fallback": tc.fallback,
				"input.body_missing": false, "input.skipped_reason": "", "input.review_url": "https://forge/review/1",
				"input.gate_requested": false, "input.gate_posted": false, "input.gate_skipped_reason": "",
				"input.gate_disposition": "", "vars.forge_publish_url": "https://iterion.example/api/v1/forge/publish-review",
			})
			if r.Code != 0 || r.Out["degraded"] != tc.want {
				t.Fatalf("delivery health: %+v", r)
			}
		})
	}
}

func TestRgaaReviewOnlyPublishesChangedLines(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	ws, git := rgaaReviewRepo(t)
	rgaaReviewWrite(t, ws, "src/App.tsx", "<main>\n<img src='old.png'/>\n<button>Old</button>\n</main>\n")
	git("add", "-A")
	git("commit", "--quiet", "-m", "old debt")
	base := git("rev-parse", "HEAD")
	rgaaReviewWrite(t, ws, "src/App.tsx", "<main>\n<img src='old.png'/>\n<button></button>\n</main>\n")
	git("commit", "--quiet", "-am", "new regression")
	pre := rgaaReviewPrecheck(t, ws, base)
	values := rgaaReviewPublishValues(ws, git("rev-parse", "HEAD"))
	values["input.changed_lines"] = pre["changed_lines"]
	values["input.engine_findings"] = []any{
		map[string]any{"criterion": "1.1", "file": "src/App.tsx", "line": 2, "severity": "bloquant", "message": "old debt"},
		map[string]any{"criterion": "7.1", "file": "src/App.tsx", "line": 3, "severity": "bloquant", "message": "new defect"},
	}
	values["input.agent_findings"] = []any{map[string]any{"criterion": "1.2", "file": "src/App.tsx", "line": 2, "severity": "bloquant", "message": "old agent debt"}}
	got, out := rgaaReviewPublish(t, values)
	if got == nil || len(got.Comments) != 1 || rgaaInt(got.Comments[0]["line"]) != 3 || rgaaInt(got.Gate["blocking_count"]) != 1 || rgaaInt(out["total_findings"]) != 1 {
		t.Fatalf("old debt published/counted: payload=%+v output=%v", got, out)
	}
	values["input.changed_lines"] = nil
	values["vars.forge_publish_url"] = ""
	got, _ = rgaaReviewPublish(t, values)
	if got == nil || len(got.Comments) != 0 || rgaaInt(got.Gate["blocking_count"]) != 1 {
		t.Fatalf("missing line scope approved: %+v", got)
	}
}
