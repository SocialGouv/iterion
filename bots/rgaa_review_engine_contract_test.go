package bots

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/internal/gittest"
)

// rgaaReviewPredatingPin is the last pinned ultra11y release that predates
// SocialGouv/ultra11y#240 — `verify --manual --since`, its `scope` field and
// `review.json`, the contract Inclusion is written against.
//
// TODO(pin bump): when bots/rgaa-audit/ultra11y.pin moves to the release
// carrying #240, this test stops skipping by itself and runs the real chain
// in CI (ULTRA11Y_BIN, as the rgaa-audit contract tests do). Delete the
// constant and the skip with the bump.
const rgaaReviewPredatingPin = "9.6.6"

// TestRgaaReviewEngineContract runs Inclusion's real node bodies, in the
// order the workflow chains them, on the REAL engine: a pull request that
// changes one TSX component of the rgaa-audit fixture site. It pins what the
// stand-in of rgaa_review_engine_calls_test.go assumes — that the engine
// scopes its worklist to the diff, writes review.json with findings on the
// changed file, and folds the agent's verdicts under the same scope.
//
// On the current pin it SKIPS (the engine predates the contract; the bot
// refuses ENGINE_CONTRACT there, which the stand-in test pins). Set
// ITERION_RGAA_REVIEW_ENGINE to an ultra11y.mjs that carries #240 to run it
// before the bump — its own version and fingerprint stand in for the pin's.
func TestRgaaReviewEngineContract(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	pin := rgaaReadPin(t)
	bin := os.Getenv("ITERION_RGAA_REVIEW_ENGINE")
	if bin == "" {
		if pin.Version == rgaaReviewPredatingPin {
			t.Skipf("TODO(pin bump): the pinned ultra11y %s predates verify --manual --since (SocialGouv/ultra11y#240); bump bots/rgaa-audit/ultra11y.pin to the release carrying it, or set ITERION_RGAA_REVIEW_ENGINE to an engine that does", pin.Version)
		}
		bin, pin = rgaaResolveEngine(t)
	} else {
		raw, err := os.ReadFile(bin)
		if err != nil {
			t.Fatalf("ITERION_RGAA_REVIEW_ENGINE: %v", err)
		}
		sum := sha256.Sum256(raw)
		ctx, cancel := context.WithTimeout(context.Background(), rgaaEngineTimeout)
		defer cancel()
		out, err := exec.CommandContext(ctx, "node", bin, "--version").Output()
		if err != nil {
			t.Fatalf("ITERION_RGAA_REVIEW_ENGINE --version: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		pin = ultra11yPin{Version: lines[len(lines)-1], SHA256: hex.EncodeToString(sum[:]), Size: int64(len(raw))}
	}
	scripts := rgaaReviewScripts(t)

	// The pull request: the fixture site on main, one component changed on a
	// branch.
	ws := rgaaCopyFixtureSite(t)
	git := func(args ...string) string { t.Helper(); return gittest.Run(t, ws, args...) }
	git("init", "--quiet", "-b", "main")
	git("add", "-A")
	git("commit", "--quiet", "-m", "base")
	git("checkout", "--quiet", "-b", "feature")
	widget := filepath.Join(ws, "src", "Widget.tsx")
	raw, err := os.ReadFile(widget)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(raw), "<section>", "<section>\n      <img src=\"/logo.png\" />\n      <a href=\"/plus\">ici</a>", 1)
	if err := os.WriteFile(widget, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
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

	pre := run("diff_precheck", nil, map[string]any{"vars.workspace_dir": ws, "vars.base_ref": "main"})
	if pre["state"] != "review" || !strings.Contains(strings.Join(rgaaReviewStrings(pre["ui_files"]), ","), "src/Widget.tsx") {
		t.Fatalf("diff_precheck: %v", pre)
	}
	prep := rgaaOK(t, "prepare", rgaaRunNode(t, scripts, "prepare", ws, []string{"ULTRA11Y_BIN=" + bin}, map[string]any{
		"input.run_dir": filepath.Join(tmp, "runs"), "run.id": "contract",
		"input.engine_version": pin.Version, "input.engine_sha256": pin.SHA256, "input.engine_size": pin.Size,
	}))
	runDir, _ := prep["run_dir"].(string)
	audit := rgaaOK(t, "static_audit", rgaaRunNode(t, scripts, "static_audit", ws, nil, map[string]any{
		"input.run_dir": runDir, "input.workspace_dir": ws, "input.base_sha": pre["base_sha"],
		"input.ui_files": pre["ui_files"], "input.exclude_globs": "**/node_modules/**", "input.force_jsx": false,
	}))
	if rgaaInt(audit["files"]) < 1 {
		t.Fatalf("static_audit audited nothing: %v", audit)
	}
	wl := rgaaOK(t, "worklist", rgaaRunNode(t, scripts, "worklist", ws, nil, map[string]any{
		"input.run_dir": runDir, "input.workspace_dir": ws, "input.base_sha": pre["base_sha"], "input.max_criteria": 25,
	}))
	if rgaaInt(wl["review_count"]) < 1 {
		t.Fatalf("review.json carries no engine finding on the changed component: %v", wl)
	}
	for _, f := range asAnySlice(wl["review_findings"]) {
		if file := f.(map[string]any)["file"]; file != "src/Widget.tsx" {
			t.Errorf("review.json anchors a finding outside the diff: %v", f)
		}
	}
	if rgaaInt(wl["kept"]) < rgaaInt(wl["asked"]) || rgaaInt(wl["dropped"]) < 1 {
		t.Fatalf("the worklist was not scoped to the diff (kept %v, dropped %v, asked %v)", wl["kept"], wl["dropped"], wl["asked"])
	}
	t.Logf("worklist: kept %v, dropped %v, asked %v, engine findings %v", wl["kept"], wl["dropped"], wl["asked"], wl["review_count"])

	agentFindings, openIDs, rejected := any("[]"), any(wl["open_ids"]), any(0)
	if ids := rgaaReviewStrings(wl["ids"]); len(ids) > 0 {
		// Fixture verdicts standing in for the agent: every kept criterion
		// manual, which the gate accepts without evidence of its own.
		var verdicts []any
		for _, id := range ids {
			verdicts = append(verdicts, map[string]any{"criteriaId": id, "verdict": "manual", "reason": "undecidable", "justification": "Indécidable sur le seul source du diff."})
		}
		fold := rgaaOK(t, "fold", rgaaRunNode(t, scripts, "fold", ws, nil, map[string]any{"input.run_dir": runDir, "input.workspace_dir": ws, "input.verdicts": verdicts}))
		if rgaaInt(fold["rejected"]) != 0 {
			t.Fatalf("the fold refused manual verdicts under the diff scope: %v", fold)
		}
		agentFindings, openIDs, rejected = fold["agent_findings"], fold["open_ids"], fold["rejected"]
	}

	values := rgaaReviewPublishValues(ws, pre["reviewed_sha"].(string))
	values["input.scope_files"] = pre["ui_count"]
	values["input.ui_files"] = pre["ui_files"]
	values["input.engine_findings"] = wl["review_findings"]
	values["input.agent_findings"] = agentFindings
	values["input.open_ids"] = openIDs
	values["input.kept"], values["input.dropped"], values["input.asked"], values["input.rejected"] = wl["kept"], wl["dropped"], wl["asked"], rejected
	got, _ := rgaaReviewPublish(t, values)
	if got == nil || len(got.Comments) < 1 {
		t.Fatalf("the engine's findings on the changed lines were not posted inline: %+v", got)
	}
	if !strings.Contains(got.Summary, "non-conformité") {
		t.Errorf("summary %s", got.Summary)
	}
}

// TestRgaaReviewRefusesTheEngineThatPredatesTheScope runs the chain on the
// PINNED engine while it predates SocialGouv/ultra11y#240: the worklist must
// refuse ENGINE_CONTRACT — never hand an agent the whole repository's
// worklist, which is what that engine answers `verify --manual --since` with.
// TODO(pin bump): it skips by itself once the pin carries #240; delete it
// with rgaaReviewPredatingPin.
func TestRgaaReviewRefusesTheEngineThatPredatesTheScope(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	if pin := rgaaReadPin(t); pin.Version != rgaaReviewPredatingPin {
		t.Skipf("the pin (%s) carries the diff scope; TestRgaaReviewEngineContract runs the chain", pin.Version)
	}
	bin, pin := rgaaResolveEngine(t)
	scripts := rgaaReviewScripts(t)
	ws := rgaaCopyFixtureSite(t)
	git := func(args ...string) string { t.Helper(); return gittest.Run(t, ws, args...) }
	git("init", "--quiet", "-b", "main")
	git("add", "-A")
	git("commit", "--quiet", "-m", "base")
	base := git("rev-parse", "HEAD")
	prep := rgaaOK(t, "prepare", rgaaRunNode(t, scripts, "prepare", ws, []string{"ULTRA11Y_BIN=" + bin}, map[string]any{
		"input.run_dir": filepath.Join(t.TempDir(), "runs"), "run.id": "legacy",
		"input.engine_version": pin.Version, "input.engine_sha256": pin.SHA256, "input.engine_size": pin.Size,
	}))
	runDir, _ := prep["run_dir"].(string)
	rgaaOK(t, "static_audit", rgaaRunNode(t, scripts, "static_audit", ws, nil, map[string]any{
		"input.run_dir": runDir, "input.workspace_dir": ws, "input.base_sha": base,
		"input.ui_files": []string{"src/Widget.tsx"}, "input.exclude_globs": "**/node_modules/**", "input.force_jsx": false,
	}))
	out := rgaaRefused(t, "worklist", rgaaRunNode(t, scripts, "worklist", ws, nil, map[string]any{
		"input.run_dir": runDir, "input.workspace_dir": ws, "input.base_sha": base, "input.max_criteria": 25,
	}), "ENGINE_CONTRACT")
	if rgaaInt(out["asked"]) != 0 {
		t.Fatalf("the refused worklist still asked %v criteria", out["asked"])
	}
}
