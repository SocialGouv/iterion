package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

const (
	repo = "SocialGouv/iterion"
	head = "4a7e2c1d9b0f"
)

// fakeGitHub serves recorded runs, jobs and pull requests, and records reruns.
type fakeGitHub struct {
	runs    map[int64]Run
	jobs    map[int64][]Job
	prs     map[int]PullRequest
	reruns  []int64
	failRun error
}

func (f *fakeGitHub) Run(_ context.Context, id int64) (Run, error) {
	if f.failRun != nil {
		return Run{}, f.failRun
	}
	r, ok := f.runs[id]
	if !ok {
		return Run{}, errors.New("no such run")
	}
	return r, nil
}

func (f *fakeGitHub) Jobs(_ context.Context, id int64) ([]Job, error) { return f.jobs[id], nil }

func (f *fakeGitHub) HeadRuns(_ context.Context, sha string) ([]Run, error) {
	var out []Run
	for _, r := range f.runs {
		if r.HeadSHA == sha && r.Event == "pull_request" {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeGitHub) PullRequest(_ context.Context, n int) (PullRequest, error) {
	pr, ok := f.prs[n]
	if !ok {
		return PullRequest{}, errors.New("no such pull request")
	}
	return pr, nil
}

func (f *fakeGitHub) Rerun(_ context.Context, id int64) error {
	f.reruns = append(f.reruns, id)
	return nil
}

func prRun(id int64, conclusion string, attempt int) Run {
	r := Run{ID: id, Attempt: attempt, Status: "completed", Conclusion: conclusion, Event: "pull_request", HeadSHA: head, Path: testsWorkflow}
	r.HeadRepository.FullName = repo
	r.PullRequests = append(r.PullRequests, struct {
		Number int `json:"number"`
	}{4032})
	return r
}

// refusedJobs is a refused run: every leg skipped, `test` red by policy.
var refusedJobs = []Job{{"brand", "success"}, {"test-unit", "skipped"}, {"studio", "skipped"}, {"test", "failure"}, {"race", "failure"}, {"vendor-check", "skipped"}}

// labelledCancelledJobs is a labelled run cancelled once its legs had started.
var labelledCancelledJobs = []Job{{"brand", "cancelled"}, {"test-unit (0)", "cancelled"}, {"test-unit (1)", "cancelled"}, {"test-unit (2)", "cancelled"}, {"studio", "cancelled"}, {"test", "cancelled"}}

func openPR(labels ...string) PullRequest {
	pr := PullRequest{Number: 4032, State: "open"}
	pr.User.Type = "User"
	pr.Head.SHA = head
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{repo}
	for _, l := range labels {
		pr.Labels = append(pr.Labels, struct {
			Name string `json:"name"`
		}{l})
	}
	return pr
}

// staleRefusal is #4032 on 2026-12-02: the `labeled` run 101 was created
// first, the `opened` run 102 second; 102 cancelled 101 and refused.
func staleRefusal() *fakeGitHub {
	return &fakeGitHub{
		runs: map[int64]Run{101: prRun(101, "cancelled", 1), 102: prRun(102, "failure", 1)},
		jobs: map[int64][]Job{101: labelledCancelledJobs, 102: refusedJobs},
		prs:  map[int]PullRequest{4032: openPR("ci:run", "epic:ci-diet")},
	}
}

func TestAStaleRefusalRerunsTheLabelledRunItCancelled(t *testing.T) {
	for _, label := range []string{"ci:run", "ci:full"} {
		gh := staleRefusal()
		gh.prs[4032] = openPR(label)
		d, err := decide(context.Background(), gh, repo, 102)
		if err != nil {
			t.Fatal(err)
		}
		if d.Rerun != 101 || !strings.Contains(d.Reason, "rerun 101") {
			t.Fatalf("with %s: decision %+v, want run 101 rerun", label, d)
		}
	}
}

func TestTheNewestStartedCancelledRunIsTheOneRerun(t *testing.T) {
	gh := staleRefusal()
	gh.runs[99] = prRun(99, "cancelled", 1)
	gh.jobs[99] = labelledCancelledJobs
	gh.runs[100] = prRun(100, "cancelled", 1)
	gh.jobs[100] = refusedJobs // an older refusal, cancelled too
	d, err := decide(context.Background(), gh, repo, 102)
	if err != nil {
		t.Fatal(err)
	}
	if d.Rerun != 101 {
		t.Fatalf("decision %+v, want the newest labelled run, 101, not 99 nor the refused 100", d)
	}
}

// Each case is a refusal, or a run, that must be left alone.
func TestARefusalThatStandsIsLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*fakeGitHub)
		judge int64
		want  string
	}{
		{"the pull request does not carry the label", func(f *fakeGitHub) { f.prs[4032] = openPR("epic:ci-diet") }, 102, "the refusal stands"},
		{"the head moved", func(f *fakeGitHub) { pr := openPR("ci:run"); pr.Head.SHA = "ffff0000aaaa"; f.prs[4032] = pr }, 102, "head moved"},
		{"a newer run decides", func(f *fakeGitHub) { f.runs[103] = prRun(103, "success", 1) }, 102, "newer than 102"},
		{"a run is in flight", func(f *fakeGitHub) {
			r := f.runs[101]
			r.Status, r.Conclusion, r.Attempt = "in_progress", "", 2
			f.runs[101] = r
		}, 102, "is in_progress"},
		{"the labelled run was rerun already", func(f *fakeGitHub) { r := f.runs[101]; r.Attempt = 2; f.runs[101] = r }, 102, "remove and re-add the label"},
		{"only refusals were cancelled", func(f *fakeGitHub) { f.jobs[101] = refusedJobs }, 102, "remove and re-add the label"},
		{"red by its legs, not by the policy", func(f *fakeGitHub) {
			f.jobs[102] = []Job{{"test-unit (0)", "failure"}, {"test-unit (1)", "success"}, {"test", "failure"}}
		}, 102, "not by the policy"},
		{"green", func(f *fakeGitHub) { r := f.runs[102]; r.Conclusion = "success"; f.runs[102] = r }, 102, "not a refusal"},
		{"a push run", func(f *fakeGitHub) { r := f.runs[102]; r.Event = "push"; f.runs[102] = r }, 102, "a push run"},
		{"another workflow", func(f *fakeGitHub) { r := f.runs[102]; r.Path = ".github/workflows/brand.yml"; f.runs[102] = r }, 102, "not a run of"},
		{"a fork's run", func(f *fakeGitHub) { r := f.runs[102]; r.HeadRepository.FullName = "someone/iterion"; f.runs[102] = r }, 102, "a fork's pull request"},
		{"a bot's pull request", func(f *fakeGitHub) { pr := openPR("ci:run"); pr.User.Type = "Bot"; f.prs[4032] = pr }, 102, "a bot's"},
		{"a closed pull request", func(f *fakeGitHub) { pr := openPR("ci:run"); pr.State = "closed"; f.prs[4032] = pr }, 102, "is closed"},
		{"a deleted head branch", func(f *fakeGitHub) { pr := openPR("ci:run"); pr.Head.Repo = nil; f.prs[4032] = pr }, 102, "not a branch of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := staleRefusal()
			tc.edit(gh)
			d, err := decide(context.Background(), gh, repo, tc.judge)
			if err != nil {
				t.Fatal(err)
			}
			if d.Rerun != 0 || !strings.Contains(d.Reason, tc.want) {
				t.Fatalf("decision %+v, want nothing rerun, the reason saying %q", d, tc.want)
			}
		})
	}
}

func TestAnAPIFailureIsAnErrorNotADecision(t *testing.T) {
	gh := staleRefusal()
	gh.failRun = errors.New("HTTP 502")
	if _, err := decide(context.Background(), gh, repo, 102); err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("err %v, want the API failure", err)
	}
}

func TestRunMakesTheRerunUnlessDry(t *testing.T) {
	for _, dry := range []bool{false, true} {
		gh := staleRefusal()
		var out bytes.Buffer
		args := []string{"-run-id", "102", "-repo", repo}
		if dry {
			args = append(args, "-dry-run")
		}
		if err := run(context.Background(), args, &out, func(string) GitHub { return gh }); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 1, true: 0}[dry]; len(gh.reruns) != want {
			t.Fatalf("dry=%v: reruns %v, want %d", dry, gh.reruns, want)
		}
		if !strings.Contains(out.String(), "rerun 101") {
			t.Fatalf("dry=%v: output %q does not name the rerun", dry, out.String())
		}
	}
}

func TestRunRefusesAMissingRunIDOrRepository(t *testing.T) {
	gh := staleRefusal()
	for _, args := range [][]string{{"-repo", repo}, {"-run-id", "102", "-repo", "iterion"}} {
		if err := run(context.Background(), args, &bytes.Buffer{}, func(string) GitHub { return gh }); err == nil {
			t.Errorf("args %v: no error", args)
		}
	}
	if len(gh.reruns) != 0 {
		t.Fatalf("reruns %v on refused arguments", gh.reruns)
	}
}
