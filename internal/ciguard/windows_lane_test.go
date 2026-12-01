package ciguard

import (
	"go/build/constraint"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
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

// windowsFile matches a file name Go compiles only for GOOS=windows: the
// `_windows` suffix, optionally followed by an architecture, then `_test`.
var windowsFile = regexp.MustCompile(`_windows(_[a-z0-9]+)?(_test)?\.go$`)

type windowsWorkflow struct {
	On struct {
		PullRequest struct {
			Types []string `yaml:"types"`
			Paths []string `yaml:"paths"`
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
	Jobs map[string]struct {
		If              string `yaml:"if"`
		RunsOn          string `yaml:"runs-on"`
		TimeoutMinutes  int    `yaml:"timeout-minutes"`
		ContinueOnError any    `yaml:"continue-on-error"`
		Steps           []struct {
			Name            string `yaml:"name"`
			Run             string `yaml:"run"`
			ContinueOnError any    `yaml:"continue-on-error"`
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
// or from a fork — and on the same activity types, so labelling `ci:run`
// starts both. Every other event runs it. A lane that drifted would either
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
				Types []string `yaml:"types"`
			} `yaml:"pull_request"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(mustRead(t, workflowPaths[0]), &tests); err != nil {
		t.Fatalf("parse %s: %v", workflowPaths[0], err)
	}
	if len(tests.On.PullRequest.Types) == 0 || !slices.Equal(wf.On.PullRequest.Types, tests.On.PullRequest.Types) {
		t.Errorf("%s fires on pull_request types %v, %s on %v: labelling a pull request would start one and not the other", windowsWorkflowPath, wf.On.PullRequest.Types, workflowPaths[0], tests.On.PullRequest.Types)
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

// windowsLaneRuns parses every `go test` command of the Windows lane.
func windowsLaneRuns(t *testing.T, wf windowsWorkflow) []laneRun {
	t.Helper()
	var runs []laneRun
	for name, job := range wf.Jobs {
		for _, st := range job.Steps {
			for _, cmd := range shellCommands(st.Run) {
				if !goTestCommand.MatchString(cmd) {
					continue
				}
				r := laneRun{job: name, tags: map[string]bool{}}
				fields := strings.Fields(cmd)
				for i, f := range fields {
					switch {
					case f == "-tags" && i+1 < len(fields):
						for tag := range strings.SplitSeq(fields[i+1], ",") {
							r.tags[tag] = true
						}
					case strings.HasPrefix(f, "-tags="):
						for tag := range strings.SplitSeq(strings.TrimPrefix(f, "-tags="), ",") {
							r.tags[tag] = true
						}
					case strings.HasPrefix(f, "./"):
						r.patterns = append(r.patterns, strings.TrimPrefix(f, "./"))
					}
				}
				if len(r.patterns) == 0 {
					t.Fatalf("%s job %q runs `go test` with no ./package argument: %s", windowsWorkflowPath, name, cmd)
				}
				runs = append(runs, r)
			}
		}
	}
	if len(runs) == 0 {
		t.Fatalf("%s runs no `go test`", windowsWorkflowPath)
	}
	return runs
}

// windowsFiles walks the main module and returns every file Go compiles only
// for Windows, slash-separated and relative to the module root. It skips
// what `./...` skips — vendor, testdata, directories whose name starts with
// `.` or `_`, nested modules — and node_modules.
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
		if windowsFile.MatchString(d.Name()) {
			rel, err := filepath.Rel(repoRoot, p)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", repoRoot, err)
	}
	sort.Strings(files)
	return files
}

// buildsOnWindows reports whether the file's `//go:build` constraint holds
// on windows/amd64 — the runner the lane uses — with the given tags.
func buildsOnWindows(t *testing.T, file string, tags map[string]bool) bool {
	t.Helper()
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
		return expr.Eval(func(tag string) bool {
			return tag == "windows" || tag == "amd64" || tag == "gc" || strings.HasPrefix(tag, "go1.") || tags[tag]
		})
	}
	return true
}

// TestWindowsLaneCompilesEveryWindowsFile derives from the tree every file Go
// compiles only for Windows and requires the lane to test its package with
// the tags its `//go:build` line needs: the desktop's Windows files build
// under `-tags desktop` alone, and a run without it tests main_stub.go and
// nothing else. A package that gains its first `_windows.go` file joins the
// lane in the same change, or this test names it. It also holds every
// package the lane tests under both `paths` filters, which must be equal and
// include the workflow itself and the module's dependencies.
func TestWindowsLaneCompilesEveryWindowsFile(t *testing.T) {
	wf := readWindowsWorkflow(t)
	runs := windowsLaneRuns(t, wf)

	files := windowsFiles(t)
	if !slices.Contains(files, "pkg/store/lock_windows.go") || !slices.Contains(files, "cmd/iterion-desktop/daemon_spawn_windows.go") {
		t.Fatalf("the walk found %v, without pkg/store/lock_windows.go or cmd/iterion-desktop/daemon_spawn_windows.go — it has gone blind", files)
	}
	for _, file := range files {
		dir := path.Dir(file)
		compiled := false
		var coveredBy []string
		for _, r := range runs {
			if !r.covers(dir) {
				continue
			}
			coveredBy = append(coveredBy, r.job)
			if buildsOnWindows(t, file, r.tags) {
				compiled = true
			}
		}
		switch {
		case len(coveredBy) == 0:
			t.Errorf("%s is Windows-specific code, and no `go test` of %s tests its package ./%s", file, windowsWorkflowPath, dir)
		case !compiled:
			t.Errorf("%s: jobs %v test ./%s without the build tags its `//go:build` line needs on windows/amd64, so the file is never compiled there", file, coveredBy, dir)
		}
	}

	pr, push := wf.On.PullRequest.Paths, wf.On.Push.Paths
	if !slices.Equal(pr, push) {
		t.Errorf("%s filters pull_request on %v and push on %v: a change one witnesses the other would not", windowsWorkflowPath, pr, push)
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
// a newer push to a pull request cancels the older run while a run on `main`
// always concludes, every job is bounded in time, a nightly witnesses the
// changes the `paths` filter does not see, and the docs name who reads it.
func TestWindowsLaneStaysAdvisoryAndBudgeted(t *testing.T) {
	wf := readWindowsWorkflow(t)
	for name, job := range wf.Jobs {
		if requiredChecks[name] {
			t.Errorf("%s job %q shares its name with the required check %q: the lane is advisory", windowsWorkflowPath, name, name)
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
	if !strings.Contains(wf.Concurrency.Group, "github.event.pull_request.number") {
		t.Errorf("%s concurrency group %q is not keyed by pull request", windowsWorkflowPath, wf.Concurrency.Group)
	}
	if !slices.Equal(wf.On.Push.Branches, []string{"main"}) {
		t.Errorf("%s pushes on %v, want [main]", windowsWorkflowPath, wf.On.Push.Branches)
	}
	if len(wf.On.Schedule) == 0 {
		t.Errorf("%s has no schedule: a change outside its paths filter would never meet Windows", windowsWorkflowPath)
	}

	section := mdSection(t, windowsLaneDocPath, "## The Windows lane")
	for _, want := range []string{"windows.yml", "advisory", "Windows track owner", "`ci:run`"} {
		if !strings.Contains(section, want) {
			t.Errorf("%s § The Windows lane does not say %q:\n%s", windowsLaneDocPath, want, section)
		}
	}
}
