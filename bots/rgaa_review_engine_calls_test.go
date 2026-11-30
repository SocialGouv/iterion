package bots

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The engine calls Inclusion makes, driven by its REAL node bodies against a
// recording stand-in of the ultra11y CLI. The stand-in answers with the
// shapes SocialGouv/ultra11y#240 publishes (`scope`, `reviewPath`,
// `review.json`); the real engine is exercised by
// rgaa_review_engine_contract_test.go once the pin carries that release.
// What this file pins is the bot's side of the contract: the arguments it
// passes — `verify --manual … --since <base_sha>` above all, the flag that
// makes the adjudication cost a pull request rather than an audit — and what
// it does with each answer.

// rgaaReviewStubEngine is the recording stand-in. It logs every argv to
// $STUB_LOG and writes what each command writes.
const rgaaReviewStubEngine = `const fs = require("fs"), path = require("path");
const a = process.argv.slice(2);
if (a[0] === "--version") { if (process.env.STUB_MARKER) fs.writeFileSync(process.env.STUB_MARKER, "ran"); console.log("9.6.6"); process.exit(0); }
fs.appendFileSync(process.env.STUB_LOG, JSON.stringify(a) + "\n");
const flag = (n) => { const i = a.indexOf(n); return i >= 0 ? a[i + 1] : undefined; };
const out = flag("--out");
if (a[0] === "audit") {
  fs.writeFileSync(path.join(out, "audit-latest.json"), JSON.stringify({ kind: "pack-audit", standard: "rgaa", findings: [], scope: {}, core: { scope: { files: Number(process.env.STUB_FILES || "1") } } }));
  console.log("{}");
  process.exit(0);
}
if (a[0] === "verify" && a.includes("--manual")) {
  const dir = path.join(out, "adjudicate");
  fs.mkdirSync(dir, { recursive: true });
  const ids = ["1.1", "6.1", "8.9"];
  const items = ids.map((id) => ({ criteriaId: id, evidence: [{ file: "src/App.tsx", line: 1, snippet: "<img>" }] }));
  const p = (f) => path.join(out, f);
  fs.writeFileSync(p("ADJUDICATE.md"), "# worklist\n");
  fs.writeFileSync(p("ADJUDICATE.contract.md"), "contract\n");
  fs.writeFileSync(p("ADJUDICATE.todo.json"), JSON.stringify({ items: items }));
  const scope = { diff: { since: flag("--since"), changed: ["src/App.tsx"] } };
  fs.writeFileSync(p("ADJUDICATE.verdicts.json"), JSON.stringify({ standard: "rgaa", scope: scope, contract: { verdicts: ["C", "NC", "NA", "manual"] }, items: [] }));
  for (const id of ids) fs.writeFileSync(path.join(dir, id + ".md"), "brief " + id + "\n");
  const doc = { mdPath: p("ADJUDICATE.md"), todoPath: p("ADJUDICATE.todo.json"), itemsDir: dir, verdictsPath: p("ADJUDICATE.verdicts.json"), count: ids.length, items: items };
  if (process.env.STUB_MODE !== "legacy") {
    fs.writeFileSync(p("review.json"), JSON.stringify({ tool: "ultra11y", kind: "review", schemaVersion: 1, standard: "rgaa", since: flag("--since"), changed: ["src/App.tsx"], findings: [{ criterion: "1.1", criteria: ["1.1"], file: "src/App.tsx", line: 1, severity: "majeur", message: "Image sans alternative.", remediation: "Ajouter alt.", ruleId: "img-alt-missing" }] }));
    doc.scope = Object.assign({}, scope, { kept: ids.length, dropped: 103, keptCriteria: ids, droppedCriteria: [] });
    doc.reviewPath = p("review.json");
  }
  console.log(JSON.stringify(doc));
  process.exit(0);
}
if (a[0] === "verify" && a.includes("--apply")) {
  const rej = (process.env.STUB_REJECT || "").split(",").filter(Boolean);
  const adj = JSON.parse(fs.readFileSync(flag("--apply"), "utf8"));
  fs.writeFileSync(path.join(out, "applied.json"), JSON.stringify(adj));
  fs.writeFileSync(flag("--in"), fs.readFileSync(flag("--in"), "utf8") + " ");
  console.log(JSON.stringify({ ok: rej.length === 0, applied: adj.items.length - rej.length, rejectedCriteria: rej, issues: [] }));
  process.exit(rej.length ? 1 : 0);
}
console.error("stub: unexpected argv " + JSON.stringify(a));
process.exit(2);
`

type rgaaReviewStub struct {
	run, ws, log, entry string
	scripts             map[string]string
}

// rgaaReviewStubRun prepares a run directory the way `prepare` does, then
// points its engine manifest at the stand-in.
func rgaaReviewStubRun(t *testing.T) *rgaaReviewStub {
	t.Helper()
	rgaaReviewNeeds(t, "node", "git")
	tmp := t.TempDir()
	s := &rgaaReviewStub{ws: t.TempDir(), log: filepath.Join(tmp, "argv.log"), entry: filepath.Join(tmp, "ultra11y.cjs"), scripts: rgaaReviewScripts(t)}
	if err := os.WriteFile(s.entry, []byte(rgaaReviewStubEngine), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tmp, "executed")
	pin := rgaaReadPin(t)
	// prepare refuses the stand-in by fingerprint — without running it — and
	// leaves the run's helper library behind.
	r := rgaaRunNode(t, s.scripts, "prepare", tmp, []string{"ULTRA11Y_BIN=" + s.entry, "STUB_MARKER=" + marker}, map[string]any{
		"input.run_dir": filepath.Join(tmp, "runs"), "run.id": "r1",
		"input.engine_version": pin.Version, "input.engine_sha256": pin.SHA256, "input.engine_size": pin.Size,
	})
	rgaaRefused(t, "prepare", r, "ENGINE_HASH_MISMATCH")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("prepare executed an engine whose fingerprint is not the pin's")
	}
	s.run = filepath.Join(tmp, "runs", "r1")
	raw, err := os.ReadFile(s.entry)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	rgaaWriteJSON(t, filepath.Join(s.run, "bin", "engine.json"), map[string]any{"entry": s.entry, "source": "test", "version": pin.Version, "size": len(raw), "sha256": hex.EncodeToString(sum[:])})
	return s
}

func (s *rgaaReviewStub) node(t *testing.T, node string, env []string, values map[string]any) rgaaNodeResult {
	t.Helper()
	return rgaaRunNode(t, s.scripts, node, s.ws, append([]string{"STUB_LOG=" + s.log}, env...), values)
}

// calls returns every argv the stand-in received, in order.
func (s *rgaaReviewStub) calls(t *testing.T) [][]string {
	t.Helper()
	f, err := os.Open(s.log)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out [][]string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var argv []string
		if err := json.Unmarshal(sc.Bytes(), &argv); err != nil {
			t.Fatal(err)
		}
		out = append(out, argv)
	}
	return out
}

func (s *rgaaReviewStub) audit(t *testing.T, env ...string) map[string]any {
	t.Helper()
	return rgaaOK(t, "static_audit", s.node(t, "static_audit", env, map[string]any{
		"input.run_dir": s.run, "input.workspace_dir": s.ws, "input.base_sha": "0123456789abcdef0123456789abcdef01234567",
		"input.ui_files": []string{"src/App.tsx", "src/theme.scss"}, "input.exclude_globs": "**/node_modules/**", "input.force_jsx": false,
	}))
}

func (s *rgaaReviewStub) worklist(t *testing.T, maxCriteria int, env ...string) rgaaNodeResult {
	t.Helper()
	return s.node(t, "worklist", env, map[string]any{
		"input.run_dir": s.run, "input.workspace_dir": s.ws, "input.base_sha": "0123456789abcdef0123456789abcdef01234567", "input.max_criteria": maxCriteria,
	})
}

func TestRgaaReviewEngineCalls(t *testing.T) {
	const base = "0123456789abcdef0123456789abcdef01234567"

	t.Run("static_audit audits the changed interface files since the base", func(t *testing.T) {
		s := rgaaReviewStubRun(t)
		out := s.audit(t)
		if rgaaInt(out["files"]) != 1 {
			t.Fatalf("static_audit output %v", out)
		}
		want := []string{"audit", "src/App.tsx", "src/theme.scss", "--since", base, "--graph", "--exclude", "**/node_modules/**", "--out", s.run, "--json", "--standard", "rgaa", "--lang", "fr"}
		if got := s.calls(t); len(got) != 1 || !slices.Equal(got[0], want) {
			t.Fatalf("engine argv %q, want %q", got, want)
		}
	})

	t.Run("worklist asks verify --manual for the diff only, and reads its scope", func(t *testing.T) {
		s := rgaaReviewStubRun(t)
		s.audit(t)
		out := rgaaOK(t, "worklist", s.worklist(t, 25))
		calls := s.calls(t)
		want := []string{"verify", "--manual", "--in", filepath.Join(s.run, "audit-latest.json"), "--since", base, "--out", s.run, "--no-web", "--json", "--standard", "rgaa", "--lang", "fr"}
		if len(calls) != 2 || !slices.Equal(calls[1], want) {
			t.Fatalf("worklist argv %q, want %q", calls[len(calls)-1], want)
		}
		if rgaaInt(out["kept"]) != 3 || rgaaInt(out["dropped"]) != 103 || rgaaInt(out["asked"]) != 3 || rgaaInt(out["review_count"]) != 1 {
			t.Fatalf("worklist output %v", out)
		}
		briefs := rgaaReviewStrings(out["brief_paths"])
		if len(briefs) != 3 || !strings.HasSuffix(briefs[0], filepath.Join("adjudicate", "1.1.md")) {
			t.Fatalf("brief paths %v", briefs)
		}
		for _, p := range append(briefs, rgaaReviewStrings(out["item_paths"])...) {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("the agent is handed a path that does not exist: %v", err)
			}
		}
	})

	t.Run("max_criteria bounds what the agent is asked; the rest stays open", func(t *testing.T) {
		s := rgaaReviewStubRun(t)
		s.audit(t)
		out := rgaaOK(t, "worklist", s.worklist(t, 2))
		if rgaaInt(out["asked"]) != 2 || !slices.Equal(rgaaReviewStrings(out["open_ids"]), []string{"8.9"}) {
			t.Fatalf("worklist output %v", out)
		}
	})

	t.Run("an engine that predates the diff scope is refused, not paid for", func(t *testing.T) {
		s := rgaaReviewStubRun(t)
		s.audit(t)
		r := rgaaRefused(t, "worklist", s.worklist(t, 25, "STUB_MODE=legacy"), "ENGINE_CONTRACT")
		if reason, _ := r["reason"].(string); !strings.Contains(reason, "ultra11y.pin") || !strings.Contains(reason, "SocialGouv/ultra11y#240") {
			t.Fatalf("the refusal must name the pin to bump and the engine change, got %q", reason)
		}
		if rgaaInt(r["asked"]) != 0 {
			t.Fatalf("a refused worklist asked %v criteria", r["asked"])
		}
	})

	t.Run("fold holds the verdicts to the gate, applies them once, and returns the accepted NCs", func(t *testing.T) {
		s := rgaaReviewStubRun(t)
		s.audit(t)
		rgaaOK(t, "worklist", s.worklist(t, 25))
		verdicts := []any{
			map[string]any{"criteriaId": "1.1", "verdict": "nc", "justification": "", "findings": []any{map[string]any{"file": "src/App.tsx", "line": 1, "message": "Image porteuse d'information sans alternative.", "normativeRef": "1.1", "severity": "bloquant"}}},
			// A citation outside the criterion's own evidence: sent back.
			map[string]any{"criteriaId": "6.1", "verdict": "C", "justification": "ok", "citations": []any{map[string]any{"file": "src/Other.tsx", "line": 9}}},
			map[string]any{"criteriaId": "8.9", "verdict": "manual", "reason": "needs-rendered-dom", "justification": "rendu"},
			// Not in the worklist: dropped.
			map[string]any{"criteriaId": "11.1", "verdict": "C", "justification": "x"},
		}
		out := rgaaOK(t, "fold", s.node(t, "fold", nil, map[string]any{"input.run_dir": s.run, "input.workspace_dir": s.ws, "input.verdicts": verdicts}))
		calls := s.calls(t)
		adj := filepath.Join(s.run, "adjudication.json")
		want := []string{"verify", "--apply", adj, "--in", filepath.Join(s.run, "audit-latest.json"), "--out", s.run, "--json", "--standard", "rgaa", "--lang", "fr"}
		if !slices.Equal(calls[len(calls)-1], want) {
			t.Fatalf("fold argv %q, want %q", calls[len(calls)-1], want)
		}
		var applied struct {
			Scope map[string]any   `json:"scope"`
			Items []map[string]any `json:"items"`
		}
		rgaaReadJSON(t, filepath.Join(s.run, "applied.json"), &applied)
		if applied.Scope == nil {
			t.Error("the adjudication lost the worklist's scope: the fold would re-derive the evidence over the whole repository")
		}
		var ids []string
		for _, it := range applied.Items {
			ids = append(ids, it["criteriaId"].(string))
		}
		if !slices.Equal(ids, []string{"1.1", "8.9"}) {
			t.Fatalf("folded %v, want [1.1 8.9] (6.1 cited outside its evidence, 11.1 was never asked)", ids)
		}
		if applied.Items[0]["verdict"] != "NC" {
			t.Errorf("the verdict is written in the engine's own spelling, got %v", applied.Items[0]["verdict"])
		}
		af := asAnySlice(out["agent_findings"])
		if len(af) != 1 || af[0].(map[string]any)["severity"] != "bloquant" || af[0].(map[string]any)["ruleId"] != "agent:1.1" {
			t.Fatalf("agent findings %v", af)
		}
		if !slices.Equal(rgaaReviewStrings(out["open_ids"]), []string{"6.1", "8.9"}) {
			t.Fatalf("open ids %v, want [6.1 8.9]", out["open_ids"])
		}

		// A resume re-emits the recorded fold instead of folding twice.
		again := rgaaOK(t, "fold", s.node(t, "fold", nil, map[string]any{"input.run_dir": s.run, "input.workspace_dir": s.ws, "input.verdicts": verdicts}))
		if n := len(s.calls(t)); n != len(calls) {
			t.Fatalf("a resumed fold called the engine again (%d calls, was %d)", n, len(calls))
		}
		if rgaaInt(again["applied"]) != rgaaInt(out["applied"]) {
			t.Fatalf("a resumed fold answered %v, the fold answered %v", again, out)
		}
	})

	t.Run("a verdict the engine refuses posts no finding", func(t *testing.T) {
		s := rgaaReviewStubRun(t)
		s.audit(t)
		rgaaOK(t, "worklist", s.worklist(t, 25))
		verdicts := `[{"criteriaId":"1.1","verdict":"NC","findings":[{"file":"src/App.tsx","line":1,"message":"x","normativeRef":"1.1"}]}]`
		out := rgaaOK(t, "fold", s.node(t, "fold", []string{"STUB_REJECT=1.1"}, map[string]any{"input.run_dir": s.run, "input.workspace_dir": s.ws, "input.verdicts": verdicts}))
		if len(asAnySlice(out["agent_findings"])) != 0 || rgaaInt(out["rejected"]) != 1 {
			t.Fatalf("a refused NC reached the review: %v", out)
		}
	})

	t.Run("the audit changed outside the engine's fold: refused", func(t *testing.T) {
		s := rgaaReviewStubRun(t)
		s.audit(t)
		if err := os.WriteFile(filepath.Join(s.run, "audit-latest.json"), []byte(`{"tampered":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		rgaaRefused(t, "worklist", s.worklist(t, 25), "AUDIT_INTEGRITY")
	})
}
