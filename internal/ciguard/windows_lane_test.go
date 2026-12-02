package ciguard

import (
	"cmp"
	"fmt"
	"go/build"
	"go/build/constraint"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The Windows lane (#3580): an advisory workflow that runs the Go tests of
// every package carrying Windows-specific code on windows-latest. These
// guards hold the three things a reader of the workflow cannot check by eye:
// it asks for CI exactly as tests.yml does, it reaches every file Windows
// compiles differently, and its triggers stay inside the CI budget.
const (
	windowsWorkflowPath = "../../.github/workflows/windows.yml"
	windowsLaneDocPath  = "../../docs/development.md"
)

// onDemandOpen is how tests.yml's pull-request-CI-on-demand clause (#3738)
// opens; the clause is the balanced parenthesised group that starts here.
const onDemandOpen = "(github.event_name != 'pull_request' ||"

// shippedArchs are the architectures release.yml builds for linux, darwin
// and windows alike; the lane's runner is windows/amd64.
var shippedArchs = []string{"amd64", "arm64"}

// windowsLaneExempt names the packages whose Windows-only code the lane does
// not test, each with its reason. An entry whose package no longer carries
// Windows-only code fails the guard.
var windowsLaneExempt = map[string]string{
	"e2e": "the heavy end-to-end layer, which builds and drives the binary; its one Windows-only file is the no-rusage stub of a test helper",
}

type windowsWorkflow struct {
	On struct {
		PullRequest struct {
			Types          []string `yaml:"types"`
			Branches       []string `yaml:"branches"`
			BranchesIgnore []string `yaml:"branches-ignore"`
			Paths          []string `yaml:"paths"`
		} `yaml:"pull_request"`
		Push struct {
			Branches []string `yaml:"branches"`
			Paths    []string `yaml:"paths"`
		} `yaml:"push"`
		Schedule []struct {
			Cron string `yaml:"cron"`
		} `yaml:"schedule"`
	} `yaml:"on"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress string `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Defaults struct {
		Run struct {
			Shell string `yaml:"shell"`
		} `yaml:"run"`
	} `yaml:"defaults"`
	Env  map[string]string `yaml:"env"`
	Jobs map[string]struct {
		Name            string            `yaml:"name"`
		If              string            `yaml:"if"`
		RunsOn          string            `yaml:"runs-on"`
		TimeoutMinutes  int               `yaml:"timeout-minutes"`
		Needs           any               `yaml:"needs"`
		Defaults        any               `yaml:"defaults"`
		Env             map[string]string `yaml:"env"`
		ContinueOnError any               `yaml:"continue-on-error"`
		Steps           []struct {
			Name            string            `yaml:"name"`
			If              string            `yaml:"if"`
			Uses            string            `yaml:"uses"`
			Run             string            `yaml:"run"`
			Shell           string            `yaml:"shell"`
			Env             map[string]string `yaml:"env"`
			ContinueOnError any               `yaml:"continue-on-error"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func readWindowsWorkflow(t *testing.T) windowsWorkflow {
	t.Helper()
	var wf windowsWorkflow
	if err := yaml.Unmarshal(mustRead(t, windowsWorkflowPath), &wf); err != nil {
		t.Fatalf("parse %s: %v", windowsWorkflowPath, err)
	}
	if len(wf.Jobs) == 0 {
		t.Fatalf("%s declares no job", windowsWorkflowPath)
	}
	return wf
}

// balancedGroup returns the parenthesised group of s that opens at start.
func balancedGroup(s string, start int) (string, bool) {
	depth := 0
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	return "", false
}

// testsOnDemandClause reads tests.yml and returns the one on-demand clause
// its jobs carry, refusing a file whose jobs spell it two ways.
func testsOnDemandClause(t *testing.T) string {
	t.Helper()
	var tests struct {
		Jobs map[string]struct {
			If string `yaml:"if"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(mustRead(t, workflowPaths[0]), &tests); err != nil {
		t.Fatalf("parse %s: %v", workflowPaths[0], err)
	}
	spellings := map[string][]string{}
	for name, job := range tests.Jobs {
		at := strings.Index(job.If, onDemandOpen)
		if at < 0 {
			continue
		}
		clause, ok := balancedGroup(job.If, at)
		if !ok {
			t.Fatalf("%s job %q: the on-demand clause in `if:` %q never closes", workflowPaths[0], name, job.If)
		}
		spellings[clause] = append(spellings[clause], name)
	}
	if len(spellings) != 1 {
		t.Fatalf("%s spells the pull-request-CI-on-demand clause %d ways (%v), want exactly one", workflowPaths[0], len(spellings), spellings)
	}
	for clause, jobs := range spellings {
		if len(jobs) < 3 {
			t.Fatalf("%s: only %v carry the on-demand clause — the reading has gone blind", workflowPaths[0], jobs)
		}
		return clause
	}
	panic("unreachable")
}

// TestWindowsLaneAsksForCIAsTestsDoes pins the Windows lane's pull request
// predicate to tests.yml's (#3738): a pull request runs the lane exactly when
// it runs the light layer — labelled `ci:run` or `ci:full`, opened by a bot,
// or from a fork — on the same activity types, so labelling `ci:run`
// starts both, and on the same base-branch filters, so a pull request to
// `main` meets both. Every other event runs it. A lane that drifted would either
// spend a Windows runner on every session push or stay silent on the pull
// request that asked for CI.
func TestWindowsLaneAsksForCIAsTestsDoes(t *testing.T) {
	clause := testsOnDemandClause(t)
	want := "${{ " + clause + " }}"
	wf := readWindowsWorkflow(t)
	for name, job := range wf.Jobs {
		if job.If != want {
			t.Errorf("%s job %q runs on `if:` %q, want tests.yml's on-demand clause byte for byte: %q", windowsWorkflowPath, name, job.If, want)
		}
	}

	var tests struct {
		On struct {
			PullRequest struct {
				Types          []string `yaml:"types"`
				Branches       []string `yaml:"branches"`
				BranchesIgnore []string `yaml:"branches-ignore"`
			} `yaml:"pull_request"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(mustRead(t, workflowPaths[0]), &tests); err != nil {
		t.Fatalf("parse %s: %v", workflowPaths[0], err)
	}
	if len(tests.On.PullRequest.Types) == 0 || !slices.Equal(wf.On.PullRequest.Types, tests.On.PullRequest.Types) {
		t.Errorf("%s fires on pull_request types %v, %s on %v: labelling a pull request would start one and not the other", windowsWorkflowPath, wf.On.PullRequest.Types, workflowPaths[0], tests.On.PullRequest.Types)
	}
	lane, light := wf.On.PullRequest, tests.On.PullRequest
	if !slices.Equal(lane.Branches, light.Branches) || !slices.Equal(lane.BranchesIgnore, light.BranchesIgnore) {
		t.Errorf("%s filters pull_request on branches %v and branches-ignore %v, %s on %v and %v: a pull request to a base one filter drops would run one and not the other", windowsWorkflowPath, lane.Branches, lane.BranchesIgnore, workflowPaths[0], light.Branches, light.BranchesIgnore)
	}
}

// TestEveryGoTestInEveryWorkflowSkipsTheTestCache holds ADR-105's first
// decision on every workflow, not only tests.yml
// (TestEveryGoTestInTheWorkflowSkipsTheTestCache): a GitHub-hosted job such
// as the Windows lane restores a Go build cache, and without -count=1 a
// result cached by an earlier run is replayed as a pass.
func TestEveryGoTestInEveryWorkflowSkipsTheTestCache(t *testing.T) {
	found := map[string]int{}
	for _, path := range discoveryWorkflows(t) {
		var wf workflowSteps
		if err := yaml.Unmarshal(mustRead(t, path), &wf); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for job, j := range wf.Jobs {
			for _, st := range j.Steps {
				for _, cmd := range shellCommands(st.Run) {
					if !goTestCommand.MatchString(cmd) {
						continue
					}
					found[filepath.Base(path)]++
					if !strings.Contains(cmd, "-count=1") {
						t.Errorf("%s job %q, step %q runs `go test` without -count=1 — a result cached by another run would be replayed as a pass:\n  %s", path, job, st.Name, cmd)
					}
				}
			}
		}
	}
	if found["tests.yml"] < 5 || found[filepath.Base(windowsWorkflowPath)] < 2 {
		t.Fatalf("found `go test` commands %v — the workflows no longer have the shape this guard reads", found)
	}
}

// laneRun is one `go test` command of the Windows lane: the package patterns
// it names, relative to the module root and slash-separated, and its build
// tags.
type laneRun struct {
	job      string
	patterns []string
	tags     map[string]bool
}

// covers reports whether the run tests the package in dir.
func (r laneRun) covers(dir string) bool {
	for _, p := range r.patterns {
		if base, ok := strings.CutSuffix(p, "/..."); ok {
			if dir == base || strings.HasPrefix(dir, base+"/") {
				return true
			}
		} else if dir == p {
			return true
		}
	}
	return false
}

// laneStepAfterAnother is the `if:` of a lane step that runs `go test` after
// another one in its job: it runs even when the earlier step failed, so one
// red tree never hides the next.
const laneStepAfterAnother = "${{ !cancelled() }}"

// laneEnvAllowed are the environment variables the lane's workflow, jobs and
// steps may declare. Every other one is refused: GOFLAGS carries -run or
// -skip into every `go test` without appearing on its command line, and
// GOENV, GOTOOLCHAIN or PATH change which settings or which Go a step runs.
var laneEnvAllowed = map[string]bool{"CGO_ENABLED": true}

// laneSetupActions are the actions a lane job may use, by reference prefix:
// any other action could write the job's environment, GOFLAGS among it,
// before its tests run.
var laneSetupActions = []string{"actions/checkout@", "actions/setup-go@"}

// laneFakeSkip is what the fake Go prints for the quarantine list.
const laneFakeSkip = "^(TestQuarantined)$"

// laneFakeGo stands in for Go when a lane step is executed: `go run` of
// scripts/ci/testquarantine records its arguments, prints laneFakeSkip and
// exits $QUARANTINE_EXIT; `go test` records its arguments and $GOFLAGS and
// exits $TEST_EXIT; every other Go command fails, so a step that rewrites
// Go's settings (`go env -w GOFLAGS=…`) does not pass.
const laneFakeGo = `#!/bin/sh
case "$1" in
  run)
    case "$*" in
      *./scripts/ci/testquarantine*)
        printf '%s\n' "$@" > "$QUARANTINE_ARGS"
        printf '%s\n' '` + laneFakeSkip + `'
        exit "$QUARANTINE_EXIT"
        ;;
    esac
    exit 92
    ;;
  test)
    shift
    { printf '%s\n' "$@"; printf 'GOFLAGS=%s\n' "$GOFLAGS"; printf '%s\n' '--end--'; } >> "$TEST_ARGS"
    exit "$TEST_EXIT"
    ;;
esac
exit 93
`

// laneExec is what one execution of a lane step showed.
type laneExec struct {
	err    error
	output string
	// tests holds the arguments after `test` of each `go test`, and goflags
	// the $GOFLAGS each one ran under.
	tests   [][]string
	goflags []string
	// quarantine holds the arguments of the testquarantine `go run`, nil
	// when the step never ran it.
	quarantine []string
	// envWrites is what the step appended to $GITHUB_ENV and $GITHUB_PATH,
	// which reach the job's later steps.
	envWrites string
}

// execLaneStep runs a lane step's script the way GitHub's `shell: bash` does
// (`bash --noprofile --norc -eo pipefail`), in a scratch directory, with the
// environment the workflow, its job and the step declare and laneFakeGo
// first on PATH: what it observes is the argv and environment the shell
// hands to `go test`, and the step's exit status for a given `go test` exit.
func execLaneStep(t *testing.T, bash, script string, env map[string]string, testExit, quarantineExit string) laneExec {
	t.Helper()
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	if err := os.WriteFile(at("go"), []byte(laneFakeGo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(at("step.sh"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, "--noprofile", "--norc", "-eo", "pipefail", at("step.sh"))
	cmd.Dir = dir
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env,
		"PATH="+dir+string(os.PathListSeparator)+"/usr/bin:/bin",
		"HOME="+dir,
		"GITHUB_ENV="+at("github-env"),
		"GITHUB_PATH="+at("github-path"),
		"TEST_ARGS="+at("test-args"),
		"QUARANTINE_ARGS="+at("quarantine-args"),
		"TEST_EXIT="+testExit,
		"QUARANTINE_EXIT="+quarantineExit,
	)
	out, err := cmd.CombinedOutput()
	ex := laneExec{err: err, output: string(out)}
	readIfAny := func(name string) string {
		raw, err := os.ReadFile(at(name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(raw)
	}
	for block := range strings.SplitSeq(readIfAny("test-args"), "--end--\n") {
		if block == "" {
			continue
		}
		lines := strings.Split(strings.TrimSuffix(block, "\n"), "\n")
		last := lines[len(lines)-1]
		flags, ok := strings.CutPrefix(last, "GOFLAGS=")
		if !ok {
			t.Fatalf("the fake go recorded %q without its GOFLAGS line", block)
		}
		ex.tests = append(ex.tests, lines[:len(lines)-1])
		ex.goflags = append(ex.goflags, flags)
	}
	if q := readIfAny("quarantine-args"); q != "" {
		ex.quarantine = strings.Split(strings.TrimSuffix(q, "\n"), "\n")
	}
	ex.envWrites = readIfAny("github-env") + readIfAny("github-path")
	return ex
}

// checkLaneEnv refuses an `env:` key of the lane outside laneEnvAllowed.
func checkLaneEnv(t *testing.T, where string, env map[string]string) {
	t.Helper()
	for key := range env {
		if !laneEnvAllowed[key] {
			t.Errorf("%s: %s declares `env: %s`, outside the variables the lane allows (laneEnvAllowed): an environment variable such as GOFLAGS filters every `go test` without appearing on its command line", windowsWorkflowPath, where, key)
		}
	}
}

// windowsLaneRuns EXECUTES every `run:` step of the Windows lane with a fake
// Go (execLaneStep) and returns the `go test` each one ran. It refuses what
// would make the lane test less than it names:
//   - a `needs:`, which skips a job when the job it waits on fails;
//   - a step condition other than none on a job's first `run:` step and
//     laneStepAfterAnother on the steps after it;
//   - a shell other than the workflow's bash default, an action outside
//     laneSetupActions, an `env:` key outside laneEnvAllowed, a write to
//     $GITHUB_ENV or $GITHUB_PATH, a $GOFLAGS set at `go test`, or any Go
//     command but the quarantine read and `go test` — each a channel that
//     filters the tests off their command line;
//   - a `run:` step that runs other than exactly one `go test`, succeeds when
//     its `go test` fails (`set +e`, an EXIT trap, `|| true`), fails when it
//     passes, or reaches `go test` when the quarantine list is refused;
//   - a quarantine not read from scripts/ci/test-quarantine.tsv in -skip
//     mode, or a -skip other than the value that read printed;
//   - and any `go test` argument but -mod=vendor, -count=1 (required),
//     -timeout, -tags, that -skip and ./package paths: a test filter (-run,
//     -test.run), a listing (-list) or a compile-only flag (-c, -o, -exec)
//     alike.
func windowsLaneRuns(t *testing.T, wf windowsWorkflow) []laneRun {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("the Windows lane guard executes the lane's steps with bash: %v", err)
	}
	if wf.Defaults.Run.Shell != "bash" {
		t.Errorf("%s runs its steps with the default shell %q, want bash: this guard executes them with bash", windowsWorkflowPath, wf.Defaults.Run.Shell)
	}
	checkLaneEnv(t, "the workflow", wf.Env)
	var runs []laneRun
	for name, job := range wf.Jobs {
		if job.Needs != nil {
			t.Errorf("%s job %q declares `needs: %v`: a lane job waiting on another is skipped when that one fails, so one red tree would hide the next", windowsWorkflowPath, name, job.Needs)
		}
		if job.Defaults != nil {
			t.Errorf("%s job %q declares `defaults:`, which can change the shell this guard executes its steps with", windowsWorkflowPath, name)
		}
		checkLaneEnv(t, "job "+name, job.Env)
		runSteps := 0
		for _, st := range job.Steps {
			where := fmt.Sprintf("job %q step %q", name, cmp.Or(st.Name, st.Uses))
			checkLaneEnv(t, where, st.Env)
			if st.Run == "" {
				if !slices.ContainsFunc(laneSetupActions, func(a string) bool { return strings.HasPrefix(st.Uses, a) }) {
					t.Errorf("%s %s uses %q, outside the actions the lane allows (laneSetupActions): an action can write the job's environment, GOFLAGS among it", windowsWorkflowPath, where, st.Uses)
				}
				continue
			}
			if st.Shell != "" {
				t.Errorf("%s %s sets `shell: %s`: this guard executes the lane's steps with the workflow's bash", windowsWorkflowPath, where, st.Shell)
			}
			want := ""
			if runSteps > 0 {
				want = laneStepAfterAnother
			}
			runSteps++
			if st.If != want {
				t.Errorf("%s %s runs on `if:` %q, want %q: a step condition would skip a tree the lane names", windowsWorkflowPath, where, st.If, want)
			}
			env := maps.Clone(wf.Env)
			if env == nil {
				env = map[string]string{}
			}
			maps.Copy(env, job.Env)
			maps.Copy(env, st.Env)

			pass := execLaneStep(t, bash, st.Run, env, "0", "0")
			if pass.err != nil {
				t.Errorf("%s %s fails though its `go test` passes (%v): a command after it would hide a package or a test:\n%s", windowsWorkflowPath, where, pass.err, pass.output)
				continue
			}
			if pass.envWrites != "" {
				t.Errorf("%s %s writes %q to $GITHUB_ENV or $GITHUB_PATH, which reaches the job's later steps unseen by this guard", windowsWorkflowPath, where, pass.envWrites)
			}
			if len(pass.tests) != 1 {
				t.Errorf("%s %s runs %d `go test` commands, want exactly one: under `set -e` a failing one ends the step before the next runs", windowsWorkflowPath, where, len(pass.tests))
				continue
			}
			if at := slices.Index(pass.quarantine, "-list"); at < 0 || at+1 == len(pass.quarantine) || pass.quarantine[at+1] != quarantineList || !slices.Contains(pass.quarantine, "-skip") {
				t.Errorf("%s %s does not read the quarantine from %s in -skip mode (testquarantine ran with %q)", windowsWorkflowPath, where, quarantineList, pass.quarantine)
			}
			if pass.goflags[0] != "" {
				t.Errorf("%s %s runs `go test` under GOFLAGS=%q, which filters it off its command line", windowsWorkflowPath, where, pass.goflags[0])
			}
			argv := pass.tests[0]
			r := laneRun{job: name, tags: map[string]bool{}}
			counted := false
			for i := 0; i < len(argv); i++ {
				f := argv[i]
				switch {
				case f == "-count=1":
					counted = true
				case f == "-mod=vendor":
				case f == "-timeout" && i+1 < len(argv):
					i++
				case f == "-skip" && i+1 < len(argv) && argv[i+1] == laneFakeSkip:
					i++
				case f == "-tags" && i+1 < len(argv):
					i++
					for tag := range strings.SplitSeq(argv[i], ",") {
						r.tags[tag] = true
					}
				case strings.HasPrefix(f, "-tags="):
					for tag := range strings.SplitSeq(strings.TrimPrefix(f, "-tags="), ",") {
						r.tags[tag] = true
					}
				case strings.HasPrefix(f, "./"):
					r.patterns = append(r.patterns, strings.TrimPrefix(f, "./"))
				default:
					t.Errorf("%s %s runs `go test` with %q, outside the arguments the lane allows (windowsLaneRuns): a filter, a listing, a compile-only flag or a -skip other than the quarantine tests less than the packages it names: go test %q", windowsWorkflowPath, where, f, argv)
				}
			}
			if !counted {
				t.Errorf("%s %s runs `go test` without -count=1: a result cached by another run would be replayed as a pass: go test %q", windowsWorkflowPath, where, argv)
			}
			if len(r.patterns) == 0 {
				t.Fatalf("%s %s runs `go test` with no ./package argument: go test %q", windowsWorkflowPath, where, argv)
			}

			if fail := execLaneStep(t, bash, st.Run, env, "1", "0"); fail.err == nil {
				t.Errorf("%s %s succeeds when its `go test` fails: a red tree would read green:\n%s", windowsWorkflowPath, where, fail.output)
			}
			if refused := execLaneStep(t, bash, st.Run, env, "0", "7"); refused.err == nil || len(refused.tests) != 0 {
				t.Errorf("%s %s runs `go test` (%d times, step error %v) after the quarantine list was refused: an empty -skip would put every flake back", windowsWorkflowPath, where, len(refused.tests), refused.err)
			}
			runs = append(runs, r)
		}
	}
	if len(runs) == 0 {
		t.Fatalf("%s runs no `go test`", windowsWorkflowPath)
	}
	return runs
}

// windowsFiles walks the main module and returns every file Go compiles for
// Windows and not for Linux (windowsOnly), slash-separated and relative to
// the module root.
// It skips what `./...` skips — vendor, testdata, directories whose name
// starts with `.` or `_`, nested modules — and node_modules.
func windowsFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(repoRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p == repoRoot {
				return nil
			}
			name := d.Name()
			if name == "vendor" || name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, p)
		if err != nil {
			return err
		}
		if file := filepath.ToSlash(rel); windowsOnly(t, file) {
			files = append(files, file)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", repoRoot, err)
	}
	sort.Strings(files)
	return files
}

// osArchTags are the build tags go/build sets from GOOS, GOARCH and the
// toolchain rather than from -tags.
var osArchTags = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true, "freebsd": true, "hurd": true, "illumos": true, "ios": true, "js": true, "linux": true, "nacl": true, "netbsd": true, "openbsd": true, "plan9": true, "solaris": true, "wasip1": true, "windows": true, "zos": true,
	"386": true, "amd64": true, "amd64p32": true, "arm": true, "armbe": true, "arm64": true, "arm64be": true, "loong64": true, "mips": true, "mipsle": true, "mips64": true, "mips64le": true, "mips64p32": true, "mips64p32le": true, "ppc": true, "ppc64": true, "ppc64le": true, "riscv": true, "riscv64": true, "s390": true, "s390x": true, "sparc": true, "sparc64": true, "wasm": true,
	"unix": true, "cgo": true, "gc": true, "gccgo": true,
}

// buildLineTags returns the -tags-settable tags the file's `//go:build` line
// names, without the GOOS, GOARCH, toolchain and release tags.
func buildLineTags(t *testing.T, file string) []string {
	t.Helper()
	seen := map[string]bool{}
	for line := range strings.SplitSeq(string(mustRead(t, filepath.Join(repoRoot, file))), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			break
		}
		if !constraint.IsGoBuild(line) {
			continue
		}
		expr, err := constraint.Parse(line)
		if err != nil {
			t.Fatalf("%s: %q: %v", file, line, err)
		}
		expr.Eval(func(tag string) bool {
			if !osArchTags[tag] && !strings.HasPrefix(tag, "go1.") {
				seen[tag] = true
			}
			return false
		})
	}
	tags := make([]string, 0, len(seen))
	for tag := range seen {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}

// compiles reports whether `go build` with the given -tags, CGO disabled as
// in the lane, includes the file on goos/goarch: go/build's own reading of
// its name suffixes and its `//go:build` line.
func compiles(t *testing.T, file, goos, goarch string, tags []string) bool {
	t.Helper()
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.BuildTags = goos, goarch, false, tags
	ok, err := ctx.MatchFile(filepath.Join(repoRoot, filepath.FromSlash(path.Dir(file))), path.Base(file))
	if err != nil {
		t.Fatalf("match %s for %s/%s: %v", file, goos, goarch, err)
	}
	return ok
}

// windowsOnly reports whether Go compiles the file for Windows and not for
// Linux on some shipped architecture under some setting of the tags its
// `//go:build` line names: a `_windows` name, a `!unix` constraint, a
// `desktop && windows` constraint, and a `!linux` file alike. A `!linux`
// file Darwin also compiles belongs to the class: no workflow runs Go tests
// on Darwin, so the Windows lane is the only CI that executes it.
func windowsOnly(t *testing.T, file string) bool {
	t.Helper()
	tags := buildLineTags(t, file)
	if len(tags) > 16 {
		t.Fatalf("%s: its `//go:build` line names %d tags %v, more than this guard enumerates", file, len(tags), tags)
	}
	for set := range 1 << len(tags) {
		var on []string
		for i, tag := range tags {
			if set&(1<<i) != 0 {
				on = append(on, tag)
			}
		}
		for _, arch := range shippedArchs {
			if compiles(t, file, "windows", arch, on) && !compiles(t, file, "linux", arch, on) {
				return true
			}
		}
	}
	return false
}

// laneTags lists the run's build tags for go/build.
func (r laneRun) laneTags() []string {
	tags := make([]string, 0, len(r.tags))
	for tag := range r.tags {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}

// TestWindowsLaneCompilesEveryWindowsFile derives from the tree every file Go
// compiles for Windows and not for Linux (windowsOnly) and requires the lane
// to test its package on windows/amd64 with the tags the file needs: the
// desktop's Windows files build under `-tags desktop` alone, and a run without
// it tests main_stub.go and nothing else. A package that gains its first
// Windows-only file joins the lane in the same change, or is exempted by name
// with a reason, or this test names it. It also holds every package the lane
// tests under both `paths` filters, which must be equal, carry no negation,
// and include the workflow itself and the module's dependencies.
func TestWindowsLaneCompilesEveryWindowsFile(t *testing.T) {
	wf := readWindowsWorkflow(t)
	runs := windowsLaneRuns(t, wf)

	files := windowsFiles(t)
	for _, want := range []string{"pkg/store/lock_windows.go", "cmd/iterion-desktop/daemon_spawn_windows.go", "pkg/store/openat_other.go"} {
		if !slices.Contains(files, want) {
			t.Fatalf("the walk found %v, without %s — it has gone blind", files, want)
		}
	}
	exemptSeen := map[string]bool{}
	for _, file := range files {
		dir := path.Dir(file)
		if _, ok := windowsLaneExempt[dir]; ok {
			exemptSeen[dir] = true
			continue
		}
		compiled := false
		var coveredBy []string
		for _, r := range runs {
			if !r.covers(dir) {
				continue
			}
			coveredBy = append(coveredBy, r.job)
			if compiles(t, file, "windows", "amd64", r.laneTags()) {
				compiled = true
			}
		}
		switch {
		case len(coveredBy) == 0:
			t.Errorf("%s is Windows-specific code, and no `go test` of %s tests its package ./%s", file, windowsWorkflowPath, dir)
		case !compiled:
			t.Errorf("%s: jobs %v test ./%s, and no run compiles the file on windows/amd64 with its build tags", file, coveredBy, dir)
		}
	}
	for dir, reason := range windowsLaneExempt {
		if !exemptSeen[dir] {
			t.Errorf("windowsLaneExempt names ./%s (%s), which carries no Windows-only code any more", dir, reason)
		}
	}

	pr, push := wf.On.PullRequest.Paths, wf.On.Push.Paths
	if !slices.Equal(pr, push) {
		t.Errorf("%s filters pull_request on %v and push on %v: a change one witnesses the other would not", windowsWorkflowPath, pr, push)
	}
	for _, p := range pr {
		if strings.HasPrefix(p, "!") {
			t.Errorf("%s: the paths filter carries the negation %q, which would keep a change to a package of the lane from running it", windowsWorkflowPath, p)
		}
	}
	for _, want := range []string{".github/workflows/windows.yml", "go.mod", "go.sum"} {
		if !slices.Contains(pr, want) {
			t.Errorf("%s: the paths filter %v omits %s", windowsWorkflowPath, pr, want)
		}
	}
	for _, r := range runs {
		for _, p := range r.patterns {
			dir := strings.TrimSuffix(p, "/...")
			if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(dir))); err != nil {
				t.Errorf("%s job %q tests ./%s, which does not exist: %v", windowsWorkflowPath, r.job, p, err)
			}
			if !pathsFilterMatches(pr, dir+"/x.go") {
				t.Errorf("%s job %q tests ./%s, and no `paths` entry of %v matches a change under %s/ — a pull request touching it would not run the lane", windowsWorkflowPath, r.job, p, pr, dir)
			}
		}
	}
}

// pathsFilterMatches reports whether one of the filter's patterns matches
// file, for the two shapes the Windows lane writes: `dir/**` and an exact
// path.
func pathsFilterMatches(filter []string, file string) bool {
	for _, p := range filter {
		if base, ok := strings.CutSuffix(p, "/**"); ok {
			if strings.HasPrefix(file, base+"/") {
				return true
			}
		} else if p == file {
			return true
		}
	}
	return false
}

// TestWindowsLaneStaysAdvisoryAndBudgeted holds the lane's place in the CI
// budget (the organisation shares 20 hosted jobs): it is no required check,
// it is advisory by not being required rather than by `continue-on-error`
// (which paints a failing step green and leaves its reader nothing to read),
// a newer push to a pull request cancels the older run while a run in
// progress on `main` concludes, the nightly never shares a concurrency group
// with a push, every job is bounded in time, a nightly witnesses the changes
// the `paths` filter does not see, and the docs name who reads it.
func TestWindowsLaneStaysAdvisoryAndBudgeted(t *testing.T) {
	wf := readWindowsWorkflow(t)
	for id, job := range wf.Jobs {
		name := cmp.Or(job.Name, id)
		for _, context := range []string{id, name} {
			if requiredChecks[context] || heldChecks[context] {
				t.Errorf("%s job %q reports the check %q, a context the ruleset requires or held: the lane is advisory", windowsWorkflowPath, id, context)
			}
		}
		if job.RunsOn != "windows-latest" {
			t.Errorf("%s job %q runs on %q, want windows-latest", windowsWorkflowPath, name, job.RunsOn)
		}
		if job.TimeoutMinutes <= 0 || job.TimeoutMinutes > 90 {
			t.Errorf("%s job %q has timeout-minutes %d, want a bound in (0, 90]", windowsWorkflowPath, name, job.TimeoutMinutes)
		}
		if job.ContinueOnError != nil {
			t.Errorf("%s job %q sets continue-on-error: a red lane must read red", windowsWorkflowPath, name)
		}
		for _, st := range job.Steps {
			if st.ContinueOnError != nil {
				t.Errorf("%s job %q step %q sets continue-on-error: a red lane must read red", windowsWorkflowPath, name, st.Name)
			}
		}
	}
	if got, want := wf.Concurrency.CancelInProgress, "${{ github.event_name == 'pull_request' }}"; got != want {
		t.Errorf("%s concurrency cancel-in-progress is %q, want %q", windowsWorkflowPath, got, want)
	}
	for _, key := range []string{"github.event.pull_request.number", "github.event_name"} {
		if !strings.Contains(wf.Concurrency.Group, key) {
			t.Errorf("%s concurrency group %q is not keyed by %s: a pending run waits in one group per event, and a newer one replaces it", windowsWorkflowPath, wf.Concurrency.Group, key)
		}
	}
	if !slices.Equal(wf.On.Push.Branches, []string{"main"}) {
		t.Errorf("%s pushes on %v, want [main]", windowsWorkflowPath, wf.On.Push.Branches)
	}
	if len(wf.On.Schedule) == 0 {
		t.Errorf("%s has no schedule: a change outside its paths filter would never meet Windows", windowsWorkflowPath)
	}

	section := mdSection(t, windowsLaneDocPath, "## The Windows lane")
	for _, want := range []string{"windows.yml", "advisory", "Windows track owner", "`ci:run`", "baseline"} {
		if !strings.Contains(section, want) {
			t.Errorf("%s § The Windows lane does not say %q:\n%s", windowsLaneDocPath, want, section)
		}
	}
	// windows-unported runs no test: every package's test binary fails to
	// build, so the docs name each package whose Windows code it leaves
	// untested.
	unported := 0
	for _, r := range windowsLaneRuns(t, wf) {
		if r.job != windowsLaneUnportedJob {
			continue
		}
		for _, p := range r.patterns {
			unported++
			if !strings.Contains(section, "`"+p+"`") {
				t.Errorf("%s § The Windows lane does not name `%s`, which %s job %q holds: its tests do not build for Windows, so its Windows code is untested", windowsLaneDocPath, p, windowsWorkflowPath, windowsLaneUnportedJob)
			}
		}
	}
	if unported == 0 {
		t.Fatalf("%s job %q tests no package — the reading has gone blind", windowsWorkflowPath, windowsLaneUnportedJob)
	}
}

// windowsLaneUnportedJob is the lane job that holds the packages whose test
// binary does not compile for Windows.
const windowsLaneUnportedJob = "windows-unported"
