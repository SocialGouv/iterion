package bots

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/internal/gittest"
)

// TestRgaaReviewEngineContract runs Inclusion's real node bodies, in the
// order the workflow chains them, on the REAL pinned engine (ULTRA11Y_BIN,
// as the rgaa-audit contract tests resolve it: skipped locally without it,
// failed in CI): a pull request that changes one TSX component of the
// rgaa-audit fixture site. It pins what the stand-in of
// rgaa_review_engine_calls_test.go assumes — that the engine scopes its
// worklist to the diff (`verify --manual --since`, SocialGouv/ultra11y#240),
// writes review.json with findings on the changed file, and folds the
// agent's verdicts under the same scope.
//
// It runs twice: with the site at the repository root (package_dir "."),
// and as a monorepo package (packages/app, beside a sibling package the
// same pull request changes too) — the engine then runs in the package,
// names the changed component from there, and the publish anchors it back
// on its repository path.
func TestRgaaReviewEngineContract(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	bin, pin := rgaaResolveEngine(t)
	scripts := rgaaReviewScripts(t)

	for _, pkg := range []string{".", "packages/app"} {
		t.Run("package_dir="+pkg, func(t *testing.T) {
			// The pull request: the fixture site on main, one component
			// changed on a branch.
			site := rgaaCopyFixtureSite(t)
			ws := site
			if pkg != "." {
				ws = t.TempDir()
				if err := os.MkdirAll(filepath.Join(ws, "packages"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(site, filepath.Join(ws, pkg)); err != nil {
					t.Fatal(err)
				}
				rgaaReviewWrite(t, ws, "packages/mail/src/Mail.tsx", "export const Mail = () => <p>mail</p>;\n")
			}
			git := func(args ...string) string { t.Helper(); return gittest.Run(t, ws, args...) }
			git("init", "--quiet", "-b", "main")
			git("add", "-A")
			git("commit", "--quiet", "-m", "base")
			git("checkout", "--quiet", "-b", "feature")
			widget := filepath.Join(ws, pkg, "src", "Widget.tsx")
			raw, err := os.ReadFile(widget)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(string(raw), "<section>", "<section>\n      <img src=\"/logo.png\" />\n      <a href=\"/plus\">ici</a>", 1)
			if err := os.WriteFile(widget, []byte(changed), 0o644); err != nil {
				t.Fatal(err)
			}
			if pkg != "." {
				rgaaReviewWrite(t, ws, "packages/mail/src/Mail.tsx", "export const Mail = () => <img src=\"/mail.png\" />;\n")
			}
			git("commit", "--quiet", "-am", "widget")

			tmp := t.TempDir()
			run := func(node string, env []string, values map[string]any) map[string]any {
				t.Helper()
				start := time.Now()
				r := rgaaRunNode(t, scripts, node, ws, env, values)
				t.Logf("%s: %s", node, time.Since(start).Round(time.Millisecond))
				if r.Code != 0 {
					t.Fatalf("node %s died (exit %d):\n%s", node, r.Code, r.Stderr)
				}
				return r.Out
			}

			pre := run("diff_precheck", nil, map[string]any{"vars.workspace_dir": ws, "vars.base_ref": "main", "vars.package_dir": pkg, "vars.force_jsx": false})
			if got := rgaaReviewStrings(pre["ui_files"]); pre["state"] != "review" || len(got) != 1 || got[0] != "src/Widget.tsx" {
				t.Fatalf("diff_precheck: %v (want the changed component alone, named from the package)", pre)
			}
			prep := rgaaOK(t, "prepare", rgaaRunNode(t, scripts, "prepare", ws, []string{"ULTRA11Y_BIN=" + bin}, map[string]any{
				"input.run_dir": filepath.Join(tmp, "runs"), "run.id": "contract",
				"input.engine_version": pin.Version, "input.engine_sha256": pin.SHA256, "input.engine_size": pin.Size,
			}))
			runDir, _ := prep["run_dir"].(string)
			audit := rgaaOK(t, "static_audit", rgaaRunNode(t, scripts, "static_audit", ws, nil, map[string]any{
				"input.run_dir": runDir, "input.workspace_dir": ws, "input.package_dir": pre["package_dir"], "input.base_sha": pre["base_sha"],
				"input.ui_files": pre["ui_files"], "input.exclude_globs": "**/node_modules/**", "input.force_jsx": false,
			}))
			if rgaaInt(audit["files"]) < 1 {
				t.Fatalf("static_audit audited nothing: %v", audit)
			}
			wl := rgaaOK(t, "worklist", rgaaRunNode(t, scripts, "worklist", ws, nil, map[string]any{
				"input.run_dir": runDir, "input.workspace_dir": ws, "input.package_dir": pre["package_dir"], "input.base_sha": pre["base_sha"], "input.max_criteria": 25,
			}))
			if rgaaInt(wl["review_count"]) < 1 {
				t.Fatalf("review.json carries no engine finding on the changed component: %v", wl)
			}
			for _, f := range asAnySlice(wl["review_findings"]) {
				if file := f.(map[string]any)["file"]; file != "src/Widget.tsx" {
					t.Errorf("review.json anchors a finding outside the diff, or not from the package: %v", f)
				}
			}
			if rgaaInt(wl["kept"]) < rgaaInt(wl["asked"]) || rgaaInt(wl["dropped"]) < 1 {
				t.Fatalf("the worklist was not scoped to the diff (kept %v, dropped %v, asked %v)", wl["kept"], wl["dropped"], wl["asked"])
			}
			t.Logf("worklist: kept %v, dropped %v, asked %v, engine findings %v", wl["kept"], wl["dropped"], wl["asked"], wl["review_count"])

			agentFindings, openIDs, rejected := any("[]"), wl["open_ids"], any(0)
			if ids := rgaaReviewStrings(wl["ids"]); len(ids) > 0 {
				// Fixture verdicts standing in for the agent: every kept
				// criterion manual, which the gate accepts without evidence of
				// its own.
				var verdicts []any
				for _, id := range ids {
					verdicts = append(verdicts, map[string]any{"criteriaId": id, "verdict": "manual", "reason": "undecidable", "justification": "Indécidable sur le seul source du diff."})
				}
				fold := rgaaOK(t, "fold", rgaaRunNode(t, scripts, "fold", ws, nil, map[string]any{"input.run_dir": runDir, "input.workspace_dir": ws, "input.package_dir": pre["package_dir"], "input.verdicts": verdicts}))
				if rgaaInt(fold["rejected"]) != 0 {
					t.Fatalf("the fold refused manual verdicts under the diff scope: %v", fold)
				}
				agentFindings, openIDs, rejected = fold["agent_findings"], fold["open_ids"], fold["rejected"]
			}

			values := rgaaReviewPublishValues(ws, pre["reviewed_sha"].(string))
			values["input.scope_files"] = pre["ui_count"]
			values["input.package_dir"] = pre["package_dir"]
			values["input.ui_files"] = pre["ui_files"]
			values["input.changed_lines"] = pre["changed_lines"]
			values["input.engine_findings"] = wl["review_findings"]
			values["input.agent_findings"] = agentFindings
			values["input.open_ids"] = openIDs
			values["input.kept"], values["input.dropped"], values["input.asked"], values["input.rejected"] = wl["kept"], wl["dropped"], wl["asked"], rejected
			got, _ := rgaaReviewPublish(t, values)
			if got == nil || len(got.Comments) < 1 {
				t.Fatalf("the engine's findings on the changed lines were not posted inline: %+v", got)
			}
			want := filepath.ToSlash(filepath.Join(pkg, "src", "Widget.tsx"))
			for _, c := range got.Comments {
				if c["path"] != want {
					t.Errorf("inline comment anchored on %v, want the repository path %s", c["path"], want)
				}
			}
			if !strings.Contains(got.Summary, "non-conformité") {
				t.Errorf("summary %s", got.Summary)
			}
		})
	}
}

func TestRgaaReviewEngineFilenameContract(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	bin, pin := rgaaResolveEngine(t)
	scripts := rgaaReviewScripts(t)
	for _, tc := range []struct {
		name           string
		force, refused bool
	}{
		{"Café.tsx", false, false}, {"--Widget.tsx", false, false}, {"App.js", true, false}, {"App.custom", true, false},
		{"App.xhtml", false, false}, {"tab\tname.tsx", false, true}, {" leading.tsx", false, true}, {"Widget", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, git := rgaaReviewRepo(t)
			rgaaReviewWrite(t, ws, tc.name, "<img src=\"/bad.png\" />\n")
			rgaaReviewWrite(t, ws, "Good.tsx", "<p>clean</p>\n")
			git("add", "-A")
			git("commit", "--quiet", "-m", "new interface")
			pre := rgaaRunNode(t, scripts, "diff_precheck", ws, nil, map[string]any{"vars.workspace_dir": ws, "vars.base_ref": "main", "vars.package_dir": ".", "vars.force_jsx": tc.force})
			if tc.refused {
				if pre.Out["state"] != "unresolved" {
					t.Fatalf("unrepresentable path approved: %+v", pre)
				}
				return
			}
			if pre.Code != 0 || pre.Out["state"] != "review" {
				t.Fatalf("precheck: %+v", pre)
			}
			prep := rgaaOK(t, "prepare", rgaaRunNode(t, scripts, "prepare", ws, []string{"ULTRA11Y_BIN=" + bin}, map[string]any{
				"input.run_dir": t.TempDir(), "run.id": "filename", "input.engine_version": pin.Version, "input.engine_sha256": pin.SHA256, "input.engine_size": pin.Size,
			}))
			audit := rgaaOK(t, "static_audit", rgaaRunNode(t, scripts, "static_audit", ws, nil, map[string]any{
				"input.run_dir": prep["run_dir"], "input.workspace_dir": ws, "input.package_dir": ".", "input.base_sha": pre.Out["base_sha"], "input.ui_files": pre.Out["ui_files"], "input.exclude_globs": "", "input.force_jsx": tc.force,
			}))
			if rgaaInt(audit["files"]) != 2 || rgaaInt(audit["findings"]) < 1 {
				t.Fatalf("engine silently skipped candidate: %v", audit)
			}
			wl := rgaaOK(t, "worklist", rgaaRunNode(t, scripts, "worklist", ws, nil, map[string]any{
				"input.run_dir": prep["run_dir"], "input.workspace_dir": ws, "input.package_dir": ".", "input.base_sha": pre.Out["base_sha"], "input.max_criteria": 0,
			}))
			if rgaaInt(wl["review_count"]) < 1 {
				t.Fatalf("worklist lost finding: %v", wl)
			}
		})
	}
}

func TestRgaaReviewDeletionAndBinaryDiffNeverClaimClean(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	bin, pin := rgaaResolveEngine(t)
	scripts := rgaaReviewScripts(t)
	for _, binary := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleted attribute", true: "binary attribute"}[binary], func(t *testing.T) {
			ws, git := rgaaReviewRepo(t)
			valid := "export const App = () => (\n<img\n src=\"logo.png\"\n alt=\"Company\"\n/>\n);\n"
			rgaaReviewWrite(t, ws, "src/App.tsx", valid)
			git("add", "-A")
			git("commit", "--quiet", "-m", "valid base")
			base := git("rev-parse", "HEAD")
			rgaaReviewWrite(t, ws, "src/App.tsx", strings.Replace(valid, " alt=\"Company\"\n", "", 1))
			if binary {
				rgaaReviewWrite(t, ws, ".gitattributes", "*.tsx binary\n")
				rgaaReviewWrite(t, ws, "src/App.tsx", "export const App = () => <img src=\"logo.png\"/>;\n")
			}
			git("add", "-A")
			git("commit", "--quiet", "-m", "regression")
			pre := rgaaReviewPrecheck(t, ws, base)
			prep := rgaaOK(t, "prepare", rgaaRunNode(t, scripts, "prepare", ws, []string{"ULTRA11Y_BIN=" + bin}, map[string]any{
				"input.run_dir": t.TempDir(), "run.id": "deleted", "input.engine_version": pin.Version, "input.engine_sha256": pin.SHA256, "input.engine_size": pin.Size,
			}))
			rgaaOK(t, "static_audit", rgaaRunNode(t, scripts, "static_audit", ws, nil, map[string]any{
				"input.run_dir": prep["run_dir"], "input.workspace_dir": ws, "input.package_dir": ".", "input.base_sha": base, "input.ui_files": pre["ui_files"], "input.exclude_globs": "", "input.force_jsx": false,
			}))
			wl := rgaaOK(t, "worklist", rgaaRunNode(t, scripts, "worklist", ws, nil, map[string]any{
				"input.run_dir": prep["run_dir"], "input.workspace_dir": ws, "input.package_dir": ".", "input.base_sha": base, "input.max_criteria": 0,
			}))
			values := rgaaReviewPublishValues(ws, git("rev-parse", "HEAD"))
			values["input.changed_lines"] = pre["changed_lines"]
			values["input.engine_findings"] = wl["review_findings"]
			got, out := rgaaReviewPublish(t, values)
			if got == nil || rgaaInt(got.Gate["blocking_count"]) < 1 || strings.Contains(got.Summary, "aucune non-conformité") || (!binary && !strings.Contains(got.Summary, "alternative textuelle")) {
				t.Fatalf("new defect hidden: payload=%+v out=%v", got, out)
			}
			if binary && (len(got.Comments) != 1 || !strings.Contains(got.Comments[0]["body"].(string), "alternative textuelle")) {
				t.Fatalf("Git binary attribute hid text changes: %+v", got)
			}
			if !binary && (len(got.Comments) != 0 || !strings.Contains(got.Summary, "attribution à cette PR non établie") || rgaaInt(out["total_findings"]) != 0) {
				t.Fatalf("deletion needs attribution, not a clean review or auto-fix: %+v %v", got, out)
			}
		})
	}
}
