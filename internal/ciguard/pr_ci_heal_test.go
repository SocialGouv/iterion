package ciguard

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// prCIHealPath is the workflow that reruns a pull request's labelled run a
// stale refusal superseded (#3807). It runs on workflow_run with this
// repository's token and `actions: write`, whatever triggered the run it
// judges, so every line of its trust boundary is pinned here.
const prCIHealPath = "../../.github/workflows/pr-ci-heal.yml"

// prCIHealCondition is the job's `if:`, byte for byte: this repository only,
// and for a workflow_run event only a failed pull request run whose code is
// THIS repository's. A fork's run is never refused, so it never needs a heal.
const prCIHealCondition = "github.repository == 'SocialGouv/iterion' && ( github.event_name == 'workflow_dispatch' || ( github.event.workflow_run.event == 'pull_request' && github.event.workflow_run.conclusion == 'failure' && github.event.workflow_run.head_repository.full_name == github.repository))"

type prCIHealWorkflow struct {
	On          map[string]yaml.Node `yaml:"on"`
	Permissions yaml.Node            `yaml:"permissions"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress *bool  `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Jobs map[string]struct {
		If          string            `yaml:"if"`
		Permissions map[string]string `yaml:"permissions"`
		Steps       []struct {
			Name string            `yaml:"name"`
			Uses string            `yaml:"uses"`
			With map[string]string `yaml:"with"`
			Run  string            `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func readPRCIHeal(t *testing.T) prCIHealWorkflow {
	t.Helper()
	var wf prCIHealWorkflow
	if err := yaml.Unmarshal(mustRead(t, prCIHealPath), &wf); err != nil {
		t.Fatalf("parse %s: %v", prCIHealPath, err)
	}
	if len(wf.Jobs) != 1 || len(wf.Jobs["heal"].Steps) == 0 {
		t.Fatalf("%s: want the one job `heal`, got %d job(s)", prCIHealPath, len(wf.Jobs))
	}
	return wf
}

// The triggers are the watched run and a dispatch. A pull-request trigger
// would hand the job's token to an event a stranger controls; the watched
// workflow is named exactly as tests.yml names itself, so a rename there
// cannot leave the heal listening to nothing. A hand-started run is a dry run
// unless asked otherwise.
func TestPRCIHealTriggersAreTheWatchedRunAndADispatch(t *testing.T) {
	wf := readPRCIHeal(t)
	var triggers []string
	for k := range wf.On {
		triggers = append(triggers, k)
	}
	slices.Sort(triggers)
	if want := []string{"workflow_dispatch", "workflow_run"}; !slices.Equal(triggers, want) {
		t.Fatalf("pr-ci-heal triggers = %v, want %v", triggers, want)
	}
	var run struct {
		Workflows []string `yaml:"workflows"`
		Types     []string `yaml:"types"`
		Branches  []string `yaml:"branches"`
	}
	node := wf.On["workflow_run"]
	if err := node.Decode(&run); err != nil {
		t.Fatal(err)
	}
	var tests struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal(mustRead(t, workflowPaths[0]), &tests); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(run.Workflows, []string{tests.Name}) || !slices.Equal(run.Types, []string{"completed"}) || len(run.Branches) != 0 {
		t.Fatalf("workflow_run = %+v, want workflows [%q], types [completed] and no branch filter (a pull request's branch is any)", run, tests.Name)
	}
	var dispatch struct {
		Inputs map[string]struct {
			Default any `yaml:"default"`
		} `yaml:"inputs"`
	}
	node = wf.On["workflow_dispatch"]
	if err := node.Decode(&dispatch); err != nil {
		t.Fatal(err)
	}
	if d := dispatch.Inputs["dry_run"].Default; d != true {
		t.Errorf("a dispatch must default to the dry run (dry_run default %v)", d)
	}
}

// Least privilege: nothing at the workflow level; the job reads the pull
// request and makes one write, a rerun.
func TestPRCIHealHoldsOnlyTheScopesItsRerunNeeds(t *testing.T) {
	wf := readPRCIHeal(t)
	if wf.Permissions.Kind != yaml.MappingNode || len(wf.Permissions.Content) != 0 {
		t.Errorf("pr-ci-heal's workflow-level permissions must be `{}`, got %q", wf.Permissions.Value)
	}
	want := map[string]string{"contents": "read", "actions": "write", "pull-requests": "read"}
	got := wf.Jobs["heal"].Permissions
	if len(got) != len(want) {
		t.Fatalf("job permissions = %v, want exactly %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("job permission %s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

func TestPRCIHealRunsOnlyForThisRepositorysPullRequestRuns(t *testing.T) {
	wf := readPRCIHeal(t)
	if got := strings.Join(strings.Fields(wf.Jobs["heal"].If), " "); got != prCIHealCondition {
		t.Fatalf("pr-ci-heal's job condition is\n  %s\nwant\n  %s", got, prCIHealCondition)
	}
}

// Every checkout is of main without persisted credentials, and nothing the
// watched run carries reaches a `with:`: checking out its head would run a
// branch's code with this job's token.
func TestPRCIHealChecksOutMainNeverTheWatchedHead(t *testing.T) {
	wf := readPRCIHeal(t)
	checkouts := 0
	for _, s := range wf.Jobs["heal"].Steps {
		for k, v := range s.With {
			if strings.Contains(v, "github.event") || strings.Contains(v, "inputs.") {
				t.Errorf("step %q: with.%s = %q reads the event or an input", s.Name, k, v)
			}
		}
		if strings.HasPrefix(s.Uses, "actions/checkout@") {
			checkouts++
			if s.With["ref"] != "main" || s.With["persist-credentials"] != "false" {
				t.Errorf("step %q checks out ref %q with persist-credentials %q, want main and false", s.Name, s.With["ref"], s.With["persist-credentials"])
			}
		}
	}
	if checkouts != 1 {
		t.Fatalf("pr-ci-heal checks out %d times, want once, main", checkouts)
	}
}

// No expression is interpolated into a shell: an input or an event field
// reaches `run:` through `env:` only.
func TestPRCIHealInterpolatesNothingIntoAShell(t *testing.T) {
	wf := readPRCIHeal(t)
	for _, s := range wf.Jobs["heal"].Steps {
		if strings.Contains(s.Run, "${{") {
			t.Errorf("step %q interpolates an expression into its shell:\n%s", s.Name, s.Run)
		}
	}
}

// Two refusals of one head completing together would both find the same
// cancelled run: one judge per head, none cancelled.
func TestPRCIHealJudgesOneHeadAtATime(t *testing.T) {
	c := readPRCIHeal(t).Concurrency
	if !strings.Contains(c.Group, "github.event.workflow_run.head_sha") || c.CancelInProgress == nil || *c.CancelInProgress {
		t.Fatalf("concurrency = group %q, cancel-in-progress %v; want a group keyed on the watched head, never cancelled", c.Group, c.CancelInProgress)
	}
}

// The Heal step is executed with a fake Go per event: what is observed is
// what the shell hands to scripts/ci/prciheal.
func TestPRCIHealJudgesWhatEachEventNames(t *testing.T) {
	wf := readPRCIHeal(t)
	var run string
	for _, s := range wf.Jobs["heal"].Steps {
		if strings.Contains(s.Run, "./scripts/ci/prciheal") {
			run = s.Run
		}
	}
	if run == "" {
		t.Fatal("no step runs ./scripts/ci/prciheal")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	const fakeGo = "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$GO_ARGS\"\n"
	for _, tc := range []struct {
		name string
		env  []string
		want string // the arguments after ./scripts/ci/prciheal; "" = the step must fail
	}{
		{"workflow_run", []string{"EVENT=workflow_run", "WATCHED_RUN_ID=42"}, "-run-id 42"},
		{"dispatch, dry", []string{"EVENT=workflow_dispatch", "INPUT_RUN_ID=7", "INPUT_DRY_RUN=true"}, "-run-id 7 -dry-run"},
		{"dispatch, acting", []string{"EVENT=workflow_dispatch", "INPUT_RUN_ID=7", "INPUT_DRY_RUN=false"}, "-run-id 7"},
		{"an event it was not written for", []string{"EVENT=pull_request_target"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "go"), []byte(fakeGo), 0o755); err != nil {
				t.Fatal(err)
			}
			argsFile := filepath.Join(dir, "args")
			cmd := exec.Command(bash, "--noprofile", "--norc", "-c", run)
			cmd.Dir = t.TempDir()
			cmd.Env = append([]string{"PATH=" + dir + ":/usr/bin:/bin", "GO_ARGS=" + argsFile}, tc.env...)
			out, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err == nil {
					t.Fatalf("the step succeeded on %s:\n%s", tc.name, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("the step failed: %v\n%s", err, out)
			}
			raw, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(strings.Fields(string(raw)), " ")
			if want := "run -mod=vendor ./scripts/ci/prciheal " + tc.want; got != want {
				t.Fatalf("go was called with %q, want %q", got, want)
			}
		})
	}
}
