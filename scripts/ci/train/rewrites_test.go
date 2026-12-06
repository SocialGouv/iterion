package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// What the gate and its generators leave behind, and what the train makes of
// it: its own mutating member's rewrite, a generator that died of a signal.

const gateMapWithAMutatingMember = "jobs:\n  vendor-check:\n    members: [\"ci:vendor-check\"]\n    mutates: true\n"

// rewritingGate is markerGate plus what ci:vendor-check does when it is red:
// its Full leaves the tracked files paths rewritten. A directory missing for
// a path is created.
type rewritingGate struct {
	markerGate
	paths []string
	// hide is a tracked file the gate edits and hides with a skip-worktree
	// bit: git status no longer lists it. stage has the gate stage what it
	// rewrote: the index then differs from HEAD.
	hide  string
	stage bool
}

func (g *rewritingGate) Full(ctx context.Context, dir, ev string) (GateResult, error) {
	if g.hide != "" {
		if err := os.WriteFile(filepath.Join(dir, g.hide), []byte("hidden\n"), 0o644); err != nil {
			return GateResult{}, err
		}
		if _, err := (&gitRunner{}).run(ctx, dir, "update-index", "--skip-worktree", g.hide); err != nil {
			return GateResult{}, err
		}
	}
	for _, p := range g.paths {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return GateResult{}, err
		}
		f, err := os.OpenFile(full, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return GateResult{}, err
		}
		_, werr := f.WriteString("\n// the gate's own rewrite\n")
		_ = f.Close()
		if werr != nil {
			return GateResult{}, werr
		}
	}
	if g.stage {
		if _, err := (&gitRunner{}).run(ctx, dir, append([]string{"add", "--"}, g.paths...)...); err != nil {
			return GateResult{}, err
		}
	}
	return g.markerGate.Full(ctx, dir, ev)
}

// lotOn runs one pull request over files, with a gate that leaves paths
// rewritten, accepting the members of accept though they are red on main.
func lotOn(t *testing.T, files map[string]string, paths, accept []string) (*Report, error) {
	t.Helper()
	f := newFixture(t, files)
	pr := f.pr(1, map[string]string{"b.txt": "b\n"})
	tr := f.train(&rewritingGate{paths: paths})
	tr.AcceptBaseRed = accept
	return tr.Run(context.Background(), f.base, []PR{pr})
}

// A member red on main and accepted with -accept-base-red can be the mutating
// one. Red, ci:vendor-check leaves go.mod, go.sum and vendor/ rewritten, and
// the pristine check voided the verdict on that rewrite: the flag could never
// land over a red vendor-check. The rewrite is the gate's own doing, and the
// member runs last, so nothing judged the tree it left. Any other change
// still voids the verdict, and the acceptance is still the operator's.
func TestRunLandsOverAnAcceptedBaseRedThatRewroteTheTree(t *testing.T) {
	base := map[string]string{
		"a.txt":                     "a\n",
		"go.mod":                    "module example.com/m\n",
		"vendor/example.com/x/y.go": "package x\n",
		"bad-ci:vendor-check.txt":   "main is red\n",
		".github/ci-gate-map.yaml":  gateMapWithAMutatingMember,
	}
	lot := func(t *testing.T, paths, accept []string) (*Report, error) {
		return lotOn(t, base, paths, accept)
	}
	const vendorPath = "vendor/example.com/x/y.go"
	accepted := []string{"ci:vendor-check"}

	t.Run("the mutating member's own paths", func(t *testing.T) {
		for _, paths := range [][]string{{"go.mod"}, {"go.mod", vendorPath}} {
			rep, err := lot(t, paths, accepted)
			if err != nil || rep.Verdict != verdictGreen || !slices.Equal(rep.BaseRed, []string{"ci:vendor-check"}) {
				t.Fatalf("paths %q: verdict %s, base red %v, err %v — want green over the accepted red of ci:vendor-check", paths, rep.Verdict, rep.BaseRed, err)
			}
			tampered := rep.Rounds[0].Tampered
			if !strings.Contains(tampered, "the gate left tracked files changed") || !strings.Contains(tampered, "ci:vendor-check's own rewrite, red on this round: forgiven") {
				t.Fatalf("paths %q: round 1 tampered %q — want the rewrite named, and forgiven", paths, tampered)
			}
		}
	})
	t.Run("a hidden edit behind the rewrite", func(t *testing.T) {
		// go.mod is the gate's own rewrite. a.txt was edited too, and hidden
		// with a skip-worktree bit: git status lists neither the edit nor
		// the path. Forgiving the one must not forgive the other.
		f := newFixture(t, base)
		pr := f.pr(1, map[string]string{"b.txt": "b\n"})
		tr := f.train(&rewritingGate{paths: []string{"go.mod"}, hide: "a.txt"})
		tr.AcceptBaseRed = accepted
		rep, err := tr.Run(context.Background(), f.base, []PR{pr})
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "skip-worktree or assume-unchanged") {
			t.Fatalf("verdict %s, err %v — want no verdict, naming the hidden edit", rep.Verdict, err)
		}
	})
	t.Run("a staged rewrite", func(t *testing.T) {
		// go.mod alone moved, but the gate staged it: the index is no longer
		// the commit the gate checked out.
		f := newFixture(t, base)
		pr := f.pr(1, map[string]string{"b.txt": "b\n"})
		tr := f.train(&rewritingGate{paths: []string{"go.mod"}, stage: true})
		tr.AcceptBaseRed = accepted
		rep, err := tr.Run(context.Background(), f.base, []PR{pr})
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "the index different from HEAD") {
			t.Fatalf("verdict %s, err %v — want no verdict, naming the moved index", rep.Verdict, err)
		}
	})
	t.Run("another tracked file too", func(t *testing.T) {
		rep, err := lot(t, []string{"go.mod", "a.txt"}, accepted)
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "the gate left tracked files changed") {
			t.Fatalf("verdict %s, err %v — want no verdict on a change that is not the mutating member's", rep.Verdict, err)
		}
		if strings.Contains(fmt.Sprint(err, rep.Rounds[0].Tampered), "forgiven") {
			t.Fatalf("a rewrite outside the mutating member's paths was forgiven:\n%v\n%s", err, rep.Rounds[0].Tampered)
		}
	})
	t.Run("another member's red, not the mutating one's", func(t *testing.T) {
		// docs is red on main and accepted; ci:vendor-check is green. go.mod
		// moved anyway: a member other than the mutating one wrote it.
		other := map[string]string{}
		for k, v := range base {
			other[k] = v
		}
		delete(other, "bad-ci:vendor-check.txt")
		other["bad-docs.txt"] = "main is red\n"
		rep, err := lotOn(t, other, []string{"go.mod"}, []string{"docs"})
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "the gate left tracked files changed") {
			t.Fatalf("verdict %s, err %v — want no verdict: no mutating member went red, so go.mod is not the gate's own doing", rep.Verdict, err)
		}
		if strings.Contains(fmt.Sprint(err, rep.Rounds[0].Tampered), "forgiven") {
			t.Fatalf("a rewrite with no mutating member red was forgiven:\n%v\n%s", err, rep.Rounds[0].Tampered)
		}
	})
	t.Run("a green gate that rewrote go.mod", func(t *testing.T) {
		// No member is red, not even an accepted one, and go.mod moved: the
		// gate judged a tree that is not the one that would land.
		clean := map[string]string{}
		for k, v := range base {
			clean[k] = v
		}
		delete(clean, "bad-ci:vendor-check.txt")
		rep, err := lotOn(t, clean, []string{"go.mod"}, accepted)
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "the gate exited 0, but the gate left tracked files changed") {
			t.Fatalf("verdict %s, err %v — want no verdict on a green gate that rewrote go.mod", rep.Verdict, err)
		}
	})
	t.Run("still the operator's acceptance", func(t *testing.T) {
		rep, err := lot(t, []string{"go.mod"}, nil)
		if err == nil || rep.Verdict != verdictRed || !strings.Contains(err.Error(), "red on main too") || !strings.Contains(err.Error(), "-accept-base-red") {
			t.Fatalf("verdict %s, err %v — want main's red held against the lot without the flag", rep.Verdict, err)
		}
	})
}

// The train's idea of the mutating member and of its paths is the gate's: the
// member is the row the gate map marks mutates, and the paths are those
// ci:vendor-check asks git about.
func TestTheMutatingMemberAndItsPathsAreTheGateS(t *testing.T) {
	root := mustGit(t, ".", "rev-parse", "--show-toplevel")
	members, err := mutatingMembers(root)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(members, []string{"ci:vendor-check"}) {
		t.Fatalf("mutating members = %q, want ci:vendor-check alone", members)
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts", "ci", "vendor-check.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`git diff --exit-code ([^\n&;]+);`).FindStringSubmatch(string(script))
	if m == nil {
		t.Fatalf("scripts/ci/vendor-check.sh: no `git diff --exit-code …` line")
	}
	var paths []string
	for _, p := range strings.Fields(m[1]) {
		paths = append(paths, strings.TrimSuffix(p, "/"))
	}
	slices.Sort(paths)
	want := append([]string(nil), mutatingPaths...)
	for i, p := range want {
		want[i] = strings.TrimSuffix(p, "/")
	}
	slices.Sort(want)
	if !slices.Equal(paths, want) {
		t.Fatalf("ci:vendor-check asks git about %q, the train forgives %q", paths, want)
	}
}

// A generator process that dies of a signal is not a generator that fails on
// the tree, and the train reads no verdict from it. The production generator
// is a `go run`: when its child is the one that died — an out-of-memory kill
// hits the generator binary or a compiler — the go command reports the
// child's death and exits 1, which is told from a failure by its wording.
func TestARegeneratorCommandKilledByASignalSaysSo(t *testing.T) {
	regen := func(command ...string) commandRegen {
		return commandRegen{Commands: [][]string{command}, Log: io.Discard, EmptyDir: t.TempDir()}
	}
	dir := t.TempDir()
	killed := regen("sh", "-c", "kill -9 $$").Regenerate(context.Background(), dir)
	if !killedGenerator(killed) || !strings.Contains(fmt.Sprint(killed), "signal: killed") {
		t.Fatalf("a generator that killed itself: %v (killed: %v) — want a generatorKilled naming the signal", killed, killedGenerator(killed))
	}
	// selfKill is a program that kills itself with a signal; it runs as the
	// child of a real `go run`.
	const selfKill = "package main\n\nimport (\n\t\"os\"\n\t\"syscall\"\n)\n\nfunc main() {\n\tp, _ := os.FindProcess(os.Getpid())\n\t_ = p.Signal(syscall.%s)\n\tselect {}\n}\n"
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("no go command on PATH to run the production generator's shape: %v", err)
	}
	goRun := func(t *testing.T, body string) error {
		t.Helper()
		mod := t.TempDir()
		writeFiles(t, mod, map[string]string{"go.mod": "module selfkill\n\ngo 1.21\n", "main.go": body})
		return commandRegen{Commands: [][]string{{goBin, "run", "."}}, Log: io.Discard, EmptyDir: t.TempDir()}.Regenerate(context.Background(), mod)
	}
	for sig, wording := range map[string]string{"SIGKILL": "signal: killed", "SIGTERM": "signal: terminated"} {
		under := goRun(t, fmt.Sprintf(selfKill, sig))
		if !killedGenerator(under) || !strings.Contains(fmt.Sprint(under), wording) {
			t.Errorf("go run whose child died of %s: %v (killed: %v) — want a generatorKilled: the child is what an out-of-memory kill hits", sig, under, killedGenerator(under))
		}
	}
	// An interrupt is the operator's: the run is ending, the generator did
	// not die on its own.
	if interrupted := goRun(t, fmt.Sprintf(selfKill, "SIGINT")); killedGenerator(interrupted) {
		t.Errorf("a generator the operator interrupted: %v — want an ordinary error", interrupted)
	}
	if exited := goRun(t, "package main\n\nimport \"os\"\n\nfunc main() { os.Exit(7) }\n"); killedGenerator(exited) || !strings.Contains(fmt.Sprint(exited), "exit status 1") {
		t.Errorf("a generator under go run that fails: %v (killed: %v) — want an ordinary failure", exited, killedGenerator(exited))
	}
	// A process the context killed is the run ending too: it is not read as
	// a generator that died on its own. The process itself, through no
	// shell: a shell's child would hold the pipes after the context killed
	// the shell.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	start := time.Now()
	ctxErr := regen("sleep", "30").Regenerate(ctx, dir)
	cancel()
	if ctxErr == nil || killedGenerator(ctxErr) || time.Since(start) > 20*time.Second {
		t.Fatalf("a generator the context killed: %v (killed: %v, after %s) — want an ordinary error, promptly", ctxErr, killedGenerator(ctxErr), time.Since(start).Round(time.Millisecond))
	}
	failed := regen("sh", "-c", "echo broken >&2; exit 7").Regenerate(context.Background(), dir)
	if killedGenerator(failed) || !strings.Contains(fmt.Sprint(failed), "exit status 7") || !strings.Contains(fmt.Sprint(failed), "broken") {
		t.Fatalf("a failing generator: %v (killed: %v) — want an ordinary failure with its output", failed, killedGenerator(failed))
	}
}

// killedRegen is the golden stand-in plus a generator that dies of a signal
// on a tree carrying kill-gen.txt, deaths times in a row: it leaves a stray
// file behind it, as a process killed mid-write does.
type killedRegen struct {
	goldenRegen
	deathsLeft int
	deaths     int
}

func (r *killedRegen) Regenerate(ctx context.Context, dir string) error {
	if r.deathsLeft > 0 {
		if _, err := os.Stat(filepath.Join(dir, "kill-gen.txt")); err == nil {
			r.deathsLeft--
			r.deaths++
			_ = os.WriteFile(filepath.Join(dir, "stray.txt"), []byte("half-written"), 0o644)
			return &generatorKilled{command: "go run ./cmd/iterion map gen", err: fmt.Errorf("signal: killed"), output: "runtime: out of memory"}
		}
	}
	return r.goldenRegen.Regenerate(ctx, dir)
}

// A generator killed by a signal on a pull request's head — an out-of-memory
// kill on a loaded machine — ejected that pull request as if its generators
// failed there. It said nothing about the head: it runs once more on a clean
// checkout, and the pull request rides.
func TestRunDoesNotEjectAPullRequestForAGeneratorKilledOnce(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
	p2 := f.pr(2, map[string]string{"kill-gen.txt": "k\n"})
	regen := &killedRegen{deathsLeft: 1}
	tr := f.train(&markerGate{})
	tr.Regen = regen
	rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
	if err != nil {
		t.Fatal(err)
	}
	if regen.deaths != 1 || rep.Verdict != verdictGreen || !slices.Equal(stepNumbers(rep.Steps), []int{1, 2}) || len(rep.Ejected) != 0 {
		t.Fatalf("deaths %d, verdict %s, steps %v, ejected %+v — want one death and both pull requests riding", regen.deaths, rep.Verdict, stepNumbers(rep.Steps), rep.Ejected)
	}
	// The second run was on a clean checkout: nothing the killed process
	// left is in a gated step.
	for _, s := range rep.Steps {
		if _, code, _ := (&gitRunner{}).runCode(context.Background(), f.dir, "cat-file", "-e", s.Commit+":stray.txt"); code == 0 {
			t.Fatalf("step #%d carries what the killed generator left", s.PR.Number)
		}
	}
}

// Killed twice, the generator still said nothing: the train has no verdict on
// that pull request's derived files, and gives none — it ejects nobody for
// the machine.
func TestRunGivesNoVerdictWhenAGeneratorIsKilledTwice(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
	p2 := f.pr(2, map[string]string{"kill-gen.txt": "k\n"})
	regen := &killedRegen{deathsLeft: 5}
	tr := f.train(&markerGate{})
	tr.Regen = regen
	rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
	if err == nil || !strings.Contains(err.Error(), "killed twice") || !strings.Contains(err.Error(), "no verdict") {
		t.Fatalf("err %v — want no verdict, naming the second death", err)
	}
	if regen.deaths != 2 || len(rep.Ejected) != 0 || rep.Verdict != "" || len(rep.Steps) != 0 {
		t.Fatalf("deaths %d, ejected %+v, verdict %q, steps %v — want two deaths, nobody ejected, no verdict", regen.deaths, rep.Ejected, rep.Verdict, stepNumbers(rep.Steps))
	}
}
