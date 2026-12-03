package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const mod = "github.com/SocialGouv/iterion"

// fixture writes an allowlist, a baseline and a saved analyser report under a
// test-owned directory and returns options pointing at them.
func fixture(t *testing.T, allow, base, report string) options {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return options{
		allowlist: write("allowlist.tsv", allow),
		baseline:  write("baseline.tsv", base),
		report:    write("report.json", report),
		analyse: func() ([]byte, error) {
			t.Fatal("a saved report was given: the analyser must not run")
			return nil, nil
		},
	}
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var e *exitError
	if !errors.As(err, &e) {
		t.Fatalf("run returned %v, which carries no exit status", err)
	}
	return e.code
}

const allowSDK = "# comment\n" + mod + "/pkg/backend/delegate/pisdk/...\tunwired until L3\n"

// report holds one dead function in an allowlisted package (pisdk) and the
// two functions the green baseline below records.
const report = `[
 {"Name":"pisdk","Path":"` + mod + `/pkg/backend/delegate/pisdk/wire","Funcs":[{"Name":"Dial","Position":{"File":"pkg/backend/delegate/pisdk/wire/dial.go","Line":3,"Col":6},"Generated":false,"Marker":false}]},
 {"Name":"store","Path":"` + mod + `/pkg/store","Funcs":[
   {"Name":"oldHelper","Position":{"File":"pkg/store/a.go","Line":10,"Col":6},"Generated":false,"Marker":false},
   {"Name":"Run.Legacy","Position":{"File":"pkg/store/b.go","Line":20,"Col":15},"Generated":false,"Marker":false}]}
]`

const greenBase = mod + "/pkg/store\tRun.Legacy\n" + mod + "/pkg/store\toldHelper\n"

func TestTheGateAcceptsExactlyTheAllowlistAndTheBaseline(t *testing.T) {
	var out bytes.Buffer
	if err := run(fixture(t, allowSDK, greenBase, report), &out); err != nil {
		t.Fatalf("green fixture refused: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "1 allowlisted, 2 in the baseline, 0 new, 0 fixed, 0 stale") {
		t.Fatalf("summary does not count what it judged:\n%s", out.String())
	}
}

// A function the analyser reports that neither list holds fails the gate.
func TestANewDeadFunctionFailsTheGate(t *testing.T) {
	rep := strings.Replace(report, `"Funcs":[
   {"Name":"oldHelper"`, `"Funcs":[
   {"Name":"BrandNew","Position":{"File":"pkg/store/c.go","Line":1,"Col":6},"Generated":false,"Marker":false},
   {"Name":"oldHelper"`, 1)
	if rep == report {
		t.Fatal("fixture edit did not apply")
	}
	var out bytes.Buffer
	err := run(fixture(t, allowSDK, greenBase, rep), &out)
	if got := exitCode(t, err); got != 1 {
		t.Fatalf("exit %d, want 1 (refused)\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), "NEW dead code: pkg/store/c.go:1:6: "+mod+"/pkg/store.BrandNew") {
		t.Fatalf("the new function is not named:\n%s", out.String())
	}
}

// A baseline entry the analyser no longer reports fails the gate: the
// baseline never keeps hiding a function that was removed or revived.
func TestAFixedBaselineEntryFailsTheGate(t *testing.T) {
	base := greenBase + mod + "/pkg/store\tgoneNow\n"
	var out bytes.Buffer
	err := run(fixture(t, allowSDK, base, report), &out)
	if got := exitCode(t, err); got != 1 {
		t.Fatalf("exit %d, want 1 (refused)\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), "FIXED, still in") || !strings.Contains(out.String(), "/pkg/store.goneNow") {
		t.Fatalf("the fixed entry is not named:\n%s", out.String())
	}
}

// An allowlist entry that excuses nothing fails the gate.
func TestAStaleAllowlistEntryFailsTheGate(t *testing.T) {
	allow := allowSDK + mod + "/pkg/backend/delegate/claudesdk/...\tuntil L9\n"
	var out bytes.Buffer
	err := run(fixture(t, allow, greenBase, report), &out)
	if got := exitCode(t, err); got != 1 {
		t.Fatalf("exit %d, want 1 (refused)\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), "STALE allowlist entry") || !strings.Contains(out.String(), "claudesdk/...") {
		t.Fatalf("the stale entry is not named:\n%s", out.String())
	}
}

// A `/...` pattern covers its tree and nothing that merely shares a prefix.
func TestAnAllowlistPatternDoesNotCoverAPrefixSibling(t *testing.T) {
	rep := strings.Replace(report, "/pkg/backend/delegate/pisdk/wire", "/pkg/backend/delegate/pisdkx", 1)
	var out bytes.Buffer
	err := run(fixture(t, allowSDK, greenBase, rep), &out)
	if got := exitCode(t, err); got != 1 {
		t.Fatalf("exit %d, want 1: pisdk/... must not excuse pisdkx\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), "pisdkx.Dial") {
		t.Fatalf("the sibling's function is not reported as new:\n%s", out.String())
	}
	if (allowEntry{pattern: mod + "/a/..."}).matches(mod+"/a") != true {
		t.Fatal("a `/...` pattern must cover its root package")
	}
	if (allowEntry{pattern: mod + "/a"}).matches(mod+"/a/b") != false {
		t.Fatal("an exact pattern must not cover a sub-package")
	}
}

// -prune removes FIXED entries and nothing else; it never adds the new one,
// and the gate still refuses while that new function exists.
func TestPruneOnlyEverShrinksTheBaseline(t *testing.T) {
	rep := strings.Replace(report, `{"Name":"oldHelper","Position":{"File":"pkg/store/a.go","Line":10,"Col":6},"Generated":false,"Marker":false},`,
		`{"Name":"BrandNew","Position":{"File":"pkg/store/c.go","Line":1,"Col":6},"Generated":false,"Marker":false},`, 1)
	if rep == report {
		t.Fatal("fixture edit did not apply")
	}
	opts := fixture(t, allowSDK, greenBase, rep)
	opts.prune = true
	var out bytes.Buffer
	err := run(opts, &out)
	if got := exitCode(t, err); got != 1 {
		t.Fatalf("exit %d, want 1: the new function still refuses\n%s", got, out.String())
	}
	b, rerr := readBaseline(opts.baseline)
	if rerr != nil {
		t.Fatal(rerr)
	}
	want := []key{{mod + "/pkg/store", "Run.Legacy"}}
	if !slices.Equal(b.keys, want) {
		t.Fatalf("pruned baseline = %v, want %v", b.keys, want)
	}
	if strings.Contains(out.String(), "FIXED") {
		t.Fatalf("a pruned entry is still reported as fixed:\n%s", out.String())
	}

	// Once the new function is gone the pruned baseline is green.
	rep2 := strings.Replace(rep, `{"Name":"BrandNew","Position":{"File":"pkg/store/c.go","Line":1,"Col":6},"Generated":false,"Marker":false},`, "", 1)
	if err := os.WriteFile(opts.report, []byte(rep2), 0o644); err != nil {
		t.Fatal(err)
	}
	opts.prune = false
	out.Reset()
	if err := run(opts, &out); err != nil {
		t.Fatalf("pruned baseline refused a tree it matches: %v\n%s", err, out.String())
	}
}

// Inputs the gate cannot trust are exit 2, never a green.
func TestTheGateRefusesToJudgeWhatItCannotRead(t *testing.T) {
	cases := map[string]struct{ allow, base, rep string }{
		"allowlist entry without a reason": {mod + "/pkg/backend/delegate/pisdk/...\t \n", greenBase, report},
		"allowlist entry with one field":   {mod + "/pkg/backend/delegate/pisdk/...\n", greenBase, report},
		"allowlist wildcard mid-path":      {mod + "/pkg/.../pisdk\treason\n", greenBase, report},
		"allowlist duplicate":              {allowSDK + mod + "/pkg/backend/delegate/pisdk/...\tagain\n", greenBase, report},
		"baseline duplicate":               {allowSDK, greenBase + mod + "/pkg/store\toldHelper\n", report},
		"baseline with three fields":       {allowSDK, mod + "/pkg/store\toldHelper\textra\n", report},
		"baseline inside the allowlist":    {allowSDK, greenBase + mod + "/pkg/backend/delegate/pisdk/wire\tDial\n", report},
		"report is not JSON":               {allowSDK, greenBase, "deadcode: packages contain errors"},
		"report has trailing data":         {allowSDK, greenBase, report + "\n[]"},
		"report has an unknown field":      {allowSDK, greenBase, `[{"Path":"x","Funcs":[{"Name":"f","Surprise":1}]}]`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			err := run(fixture(t, c.allow, c.base, c.rep), &out)
			if got := exitCode(t, err); got != 2 {
				t.Fatalf("exit %d, want 2 (cannot judge): %v\n%s", got, err, out.String())
			}
		})
	}
}

// An analyser that fails is exit 2, and an empty report with empty lists is
// green.
func TestTheAnalyserPathReadsItsExitAndItsEmptyReport(t *testing.T) {
	opts := fixture(t, "", "", "")
	opts.report = ""
	opts.analyse = func() ([]byte, error) { return nil, errors.New("exit status 1") }
	if got := exitCode(t, run(opts, &bytes.Buffer{})); got != 2 {
		t.Fatalf("a failed analyser gave exit %d, want 2", got)
	}
	opts.analyse = func() ([]byte, error) { return []byte("null\n"), nil }
	if err := run(opts, &bytes.Buffer{}); err != nil {
		t.Fatalf("an empty report over empty lists refused: %v", err)
	}
}

// The analysis the gate certifies is the plan's: the pinned tool, test
// executables and generated files included, the three extra build layers,
// the whole module.
func TestTheGateRunsThePinnedAnalysisOverTheWholeModule(t *testing.T) {
	want := []string{"tool", "deadcode", "-test", "-generated", "-tags", "live,integration,clilive", "-json", "./..."}
	if !slices.Equal(toolArgs, want) {
		t.Fatalf("toolArgs = %q, want %q", toolArgs, want)
	}
}

// The committed lists parse, and every allowlist reason says something.
func TestTheCommittedListsAreReadable(t *testing.T) {
	allow, err := readAllowlist("allowlist.tsv")
	if err != nil {
		t.Fatal(err)
	}
	if len(allow) == 0 {
		t.Fatal("allowlist.tsv holds no entry")
	}
	for _, e := range allow {
		if !strings.HasPrefix(e.pattern, mod+"/") {
			t.Errorf("allowlist.tsv:%d: %q is outside the module", e.line, e.pattern)
		}
	}
	base, err := readBaseline("baseline.tsv")
	if err != nil {
		t.Fatal(err)
	}
	if err := allow.refuseOverlap(base); err != nil {
		t.Fatal(err)
	}
	sorted := slices.IsSortedFunc(base.keys, func(a, b key) int { return strings.Compare(a.String(), b.String()) })
	if !sorted {
		t.Error("baseline.tsv is not sorted: a reviewer reads its diff line by line")
	}
	for _, k := range base.keys {
		if !strings.HasPrefix(k.pkg, mod) {
			t.Errorf("baseline entry %q is outside the module", k.String())
		}
	}
}

// committedBaselineEntries pins the length of baseline.tsv. The gate itself
// accepts any line a reviewer lets through, so growing the ratchet is held
// here: a prune lowers this pin with the file, and raising it is the one
// edit the ratchet forbids, made visible in the diff of this test.
const committedBaselineEntries = 77

func TestTheCommittedBaselineLengthIsPinned(t *testing.T) {
	base, err := readBaseline("baseline.tsv")
	if err != nil {
		t.Fatal(err)
	}
	switch n := len(base.keys); {
	case n > committedBaselineEntries:
		t.Fatalf("baseline.tsv holds %d entries, the pin allows %d: the baseline never grows — delete or use the new dead function, or give its package a reasoned allowlist entry", n, committedBaselineEntries)
	case n < committedBaselineEntries:
		t.Fatalf("baseline.tsv holds %d entries, the pin says %d: lower committedBaselineEntries to %d so the ratchet stays tight", n, committedBaselineEntries, n)
	}
}

// An allowlist pattern names a reasoned subtree, never the module or one of
// its top-level directories, exact or with /...: a pattern that wide accepts
// every new dead function under it, and its staleness check fires only once
// the whole tree is clean. A top-level package with no sub-package (bots,
// connectors) is the same tree under either spelling.
func TestNoAllowlistPatternCoversATopLevelTree(t *testing.T) {
	allow, err := readAllowlist("allowlist.tsv")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range allow {
		tree := strings.TrimSuffix(e.pattern, "/...")
		rel, inside := strings.CutPrefix(tree, mod+"/")
		if tree != mod && !inside {
			continue // outside the module: TestTheCommittedListsAreReadable refuses it
		}
		if tree == mod || !strings.Contains(rel, "/") {
			t.Errorf("allowlist.tsv:%d: %q covers the module or a whole top-level tree: name the subtree the reason is about", e.line, e.pattern)
		}
	}
}
