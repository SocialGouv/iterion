package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	redMongoRun = 45578072102 // mongo-conformance timeout + test-e2e (0) infra; suspect #3644
	redRaceRun  = 45604352729 // race-shard (2) + test-e2e (3) tests; suspects #3644 #3655 #3688
	red3675Run  = 45532787663 // race-shard (1): the pkg/server test #3675 tracks
)

func newWatcher(t *testing.T, gh GitHub, git Git) (*Watcher, *bytes.Buffer) {
	t.Helper()
	workflow, err := os.ReadFile("../../../" + watchedPath)
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	return &Watcher{
		GH: gh, Git: git, Repo: "SocialGouv/iterion", Out: out,
		Now:      func() time.Time { return time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC) },
		SelfURL:  "https://github.com/SocialGouv/iterion/actions/runs/1",
		Workflow: workflow,
		ValidateQuarantine: func(list []byte) error {
			t.Fatalf("the quarantine list was validated in a scenario that adds no row:\n%s", list)
			return nil
		},
	}, out
}

// recorded loads a recorded run and restates its latest attempt.
func recorded(t *testing.T, f *fixtureGitHub, id int64, attempt int, conclusion string) Run {
	t.Helper()
	r, err := f.Run(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	r.Attempt, r.Conclusion = attempt, conclusion
	f.runs[id] = r
	return r
}

// failedJobsAgain makes attempt n of a run fail the same jobs as attempt 1.
func failedJobsAgain(t *testing.T, f *fixtureGitHub, id int64, n int) {
	t.Helper()
	js, err := f.Jobs(context.Background(), id, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.jobsOf[fmt.Sprintf("%d/%d", id, n)] = js
}

func TestAFirstRedAttemptIsRerunOnce(t *testing.T) {
	f := newFixture(t)
	f.mainRuns = []Run{recorded(t, f, redMongoRun, 1, "failure")}
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"rerun"}) {
		t.Fatalf("writes = %v, want one rerun", got)
	}
	f.write(fmt.Sprintf("rerun %d", redMongoRun))
}

func TestARedRerunIsARegressionTicketNamingTestsAndSuspects(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redMongoRun, 2, "failure")
	failedJobsAgain(t, f, redMongoRun, 2)
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"label", "issue"}) {
		t.Fatalf("writes = %v, want the label then one issue", got)
	}
	is := f.write("issue")
	for _, want := range []string{
		"main red: 🧪 Tests failing on main since d49ced5d4",
		"`github.com/SocialGouv/iterion/pkg/store/mongo` `TestRunMetadataPublicWireGuard/acquisition/malformed` — job [mongo-conformance]",
		"Merged since the last heavy green run https://github.com/SocialGouv/iterion/actions/runs/45550686629 (commit 8f2068563): #3644",
		"proposes a revert of #3644, the only change merged since the last heavy green run: a pull request it does not arm",
		`"suspects":[3644],"revertable":true,"weight":"heavy"`,
		"A light green run, which skips the heavy legs, does not close it.",
		runMarker(Run{ID: redMongoRun, Attempt: 2}),
	} {
		if !strings.Contains(is, want) {
			t.Errorf("the main-red ticket lacks %q:\n%s", want, is)
		}
	}
	if strings.Contains(is, "test-e2e (0)") {
		t.Errorf("the ticket names test-e2e (0), which died with no FAIL line:\n%s", is)
	}
}

func TestAnInfrastructureOnlyRegressionIsNeverReverted(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redMongoRun, 2, "failure")
	all, _ := f.Jobs(context.Background(), redMongoRun, 1)
	var infra []Job
	for _, j := range all {
		if j.Name != "mongo-conformance" {
			infra = append(infra, j)
		}
	}
	f.jobsOf[fmt.Sprintf("%d/2", redMongoRun)] = infra
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
		t.Fatal(err)
	}
	is := f.write("issue")
	if !strings.Contains(is, `"revertable":false`) || !strings.Contains(is, "will NOT revert") {
		t.Fatalf("an infrastructure-only red ticket must refuse the revert:\n%s", is)
	}
}

func TestARedRunOfAnOpenEpisodeIsACommentOnce(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "failure")
	failedJobsAgain(t, f, redRaceRun, 2)
	f.issues = []Issue{{ID: 1, Number: 7000, Title: "main red", User: own, Body: `<!-- main-watch:red {"run":45578072102,"sha":"d49ced5d4a1e344c5fff0220f250577f53c41efb","since":"2026-11-25T08:38:32Z","suspects":[3644],"revertable":true} -->`}}
	w, _ := newWatcher(t, f, &recordingGit{})
	for range 2 {
		if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment"}) {
		t.Fatalf("writes = %v, want one comment on the open ticket over two passes", got)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "TestSandboxRelay_ABulkyStepStillDeliversItsTokenCounts") {
		t.Errorf("the comment does not name the failing test:\n%s", c)
	}
}

func TestAGreenRerunFilesAFlakeTicketAndAQuarantinePullRequest(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	w, _ := newWatcher(t, f, &recordingGit{})
	var validated []byte
	w.ValidateQuarantine = func(list []byte) error {
		validated = list
		return validateWithTestquarantine("../../..")(list)
	}
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	want := []string{"label", "issue", "issue", "branch", "commit", "pr", "auto-merge", "comment", "comment", "sub-issue", "sub-issue"}
	if got := f.kinds(); !slices.Equal(got, want) {
		t.Fatalf("writes = %v, want %v", got, want)
	}
	rows := []string{
		"github.com/SocialGouv/iterion/e2e\tTestProdWatch_SentryAnOversizedPageFloodsNoChannel\t#7001",
		"github.com/SocialGouv/iterion/pkg/backend/model\tTestSandboxRelay_ABulkyStepStillDeliversItsTokenCounts\t#7002",
	}
	commit := f.write("commit " + quarantineFile + " on main-watch/quarantine-run-45604352729")
	for _, r := range rows {
		if !strings.Contains(commit, r+"\n") {
			t.Errorf("the quarantine commit lacks row %q:\n%s", r, commit)
		}
	}
	if !bytes.HasPrefix(validated, []byte(f.list)) || !strings.HasSuffix(string(validated), rows[0]+"\n"+rows[1]+"\n") {
		t.Errorf("the validated list is not main's list plus the two rows:\n%s", validated)
	}
	f.write("sub-issue 70010 of #1410")
	f.write("sub-issue 70020 of #1410")
	if c := f.write("comment #7001"); !strings.Contains(c, "quarantined by https://github.com/SocialGouv/iterion/pull/8001") {
		t.Errorf("the flake ticket does not link its quarantine pull request:\n%s", c)
	}
}

func TestAFlakeAppendsToTheOpenTicketAPersonFiled(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, red3675Run, 2, "success")
	var human Issue
	if err := f.load("issue-3675.json", &human); err != nil {
		t.Fatal(err)
	}
	f.issues = []Issue{human}
	w, _ := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), red3675Run); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.kinds(), "issue") {
		t.Fatalf("a new ticket was filed beside #3675:\n%s", strings.Join(f.writes, "\n---\n"))
	}
	if c := f.write("commit"); !strings.Contains(c, "github.com/SocialGouv/iterion/pkg/server\tTestAssistantWatchSweep_K3HandoverThroughRetryDeliveries/every_resume_unreachable\t#3675\n") {
		t.Errorf("the row does not name the subtest under #3675:\n%s", c)
	}
	f.write("comment #3675")
}

func TestAFlakeOutsideTheQuarantinedJobsIsTicketedNotQuarantined(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redMongoRun, 2, "success")
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
		t.Fatal(err)
	}
	want := []string{"label", "issue", "comment", "sub-issue"}
	if got := f.kinds(); !slices.Equal(got, want) {
		t.Fatalf("writes = %v, want %v (no branch, no pull request)", got, want)
	}
	if c := f.write("comment"); !strings.Contains(c, "not quarantined: job `mongo-conformance` does not skip the quarantine list") {
		t.Errorf("the ticket comment does not say why there is no row:\n%s", c)
	}
}

func TestAnInfrastructureFlakeIsRerunOnly(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redMongoRun, 2, "success")
	all, _ := f.Jobs(context.Background(), redMongoRun, 1)
	var infra []Job
	for _, j := range all {
		if j.Name != "mongo-conformance" {
			infra = append(infra, j)
		}
	}
	f.jobsOf[fmt.Sprintf("%d/1", redMongoRun)] = infra
	w, out := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("an infrastructure flake wrote %v", f.kinds())
	}
	if !strings.Contains(out.String(), "infrastructure failure, nothing to quarantine") {
		t.Errorf("the decision is not reported:\n%s", out)
	}
}

func TestAFlakeRunAlreadyFiledWritesNothing(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	w, out := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	f.writes = nil
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("a run already filed wrote %v", f.kinds())
	}
	if !strings.Contains(out.String(), "exists with auto-merge armed, its flakes are already filed") {
		t.Errorf("the second pass does not say the run is filed:\n%s", out)
	}
}

// rerunWithout states attempt n of a run as a green rerun of attempt 1's
// failed jobs, except the job called name: it concludes conclusion there, or
// is absent from the attempt when conclusion is empty.
func rerunWithout(t *testing.T, f *fixtureGitHub, id int64, n int, name, conclusion string) {
	t.Helper()
	first, err := f.Jobs(context.Background(), id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(first, func(j Job) bool {
		return j.Name == name && (j.Conclusion == "failure" || j.Conclusion == "cancelled")
	}) {
		t.Fatalf("job %q did not fail nor hang on attempt 1 of run %d", name, id)
	}
	var rerun []Job
	for _, j := range first {
		switch {
		case j.Name == name && conclusion == "":
			continue
		case j.Name == name:
			j.Conclusion = conclusion
		case j.Conclusion == "failure" || j.Conclusion == "timed_out" || j.Conclusion == "cancelled":
			j.Conclusion = "success"
		}
		rerun = append(rerun, j)
	}
	f.jobsOf[fmt.Sprintf("%d/%d", id, n)] = rerun
}

// skippedMatrix lists a matrix job on attempt n as GitHub lists one its
// job-level condition skipped: its legs gone, the job once under its bare
// name, skipped.
func skippedMatrix(f *fixtureGitHub, id int64, n int, base string) {
	key := fmt.Sprintf("%d/%d", id, n)
	js := slices.DeleteFunc(slices.Clone(f.jobsOf[key]), func(j Job) bool { return strings.HasPrefix(j.Name, base+" (") })
	f.jobsOf[key] = append(js, Job{ID: 1, Name: base, Conclusion: "skipped"})
}

// A green rerun proves a failure a flake only through the job that saw it
// pass. A failed job the rerun skipped (a rerun that came back on the light
// layer skips the heavy legs, and the aggregators forgive a skipped leg there)
// or never ran leaves the failure unproven, and so does a hung job the rerun
// skipped: main-watch files it as a regression naming attempt 1's failures,
// and quarantines nothing.
func TestAGreenRerunThatDidNotPassAFailedJobIsARegression(t *testing.T) {
	for name, tc := range map[string]struct {
		job, conclusion, says string
		// bare lists the job's matrix legs on the rerun as GitHub lists a
		// skipped matrix: once, under the job's bare name.
		bare bool
	}{
		"skipped":       {job: "race-shard (2)", says: "`race-shard (2)` (skipped)", bare: true},
		"absent":        {job: "race-shard (2)", says: "`race-shard (2)` (absent from attempt 2)"},
		"hung, skipped": {job: "test-unit (1)", conclusion: "skipped", says: "`test-unit (1)` (skipped)"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			recorded(t, f, redRaceRun, 2, "success")
			rerunWithout(t, f, redRaceRun, 2, tc.job, tc.conclusion)
			if tc.bare {
				skippedMatrix(f, redRaceRun, 2, "race-shard")
			}
			w, _ := newWatcher(t, f, &recordingGit{})
			if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
				t.Fatal(err)
			}
			if got := f.kinds(); !slices.Equal(got, []string{"label", "issue"}) {
				t.Fatalf("writes = %v, want the label then one main-red ticket, no flake ticket nor quarantine", got)
			}
			is := f.write("issue")
			for _, want := range []string{
				"main red: 🧪 Tests failing on main since 294110a7b",
				"attempt 2 concluded green without passing " + tc.says,
				"main-watch will NOT revert anything: this run concluded green",
				`"revertable":false`,
				"`github.com/SocialGouv/iterion/pkg/backend/model` `TestSandboxRelay_ABulkyStepStillDeliversItsTokenCounts` — job [race-shard (2)]",
				runMarker(Run{ID: redRaceRun, Attempt: 2}),
			} {
				if !strings.Contains(is, want) {
					t.Errorf("the main-red ticket lacks %q:\n%s", want, is)
				}
			}
		})
	}
}

// A green rerun that did not pass a failed job is no green verdict: it never
// closes the open red episode, neither when it is judged nor when the sweep
// reads it as main's newest verdict behind a run in progress.
func TestARerunThatSkippedAFailedJobKeepsTheEpisodeOpen(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3644})
	unproven := recorded(t, f, redRaceRun, 2, "success")
	rerunWithout(t, f, redRaceRun, 2, "race-shard (2)", "skipped")
	running := unproven
	running.ID, running.RunNumber, running.Attempt, running.Status, running.Conclusion = 1, unproven.RunNumber+1, 1, "in_progress", ""
	f.mainRuns = []Run{unproven, running}
	w, out := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment"}) {
		t.Fatalf("writes = %v, want one comment on the open ticket", got)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "attempt 2 concluded green without passing `race-shard (2)` (skipped)") {
		t.Errorf("the comment does not say which failed job the rerun did not pass:\n%s", c)
	}
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment"}) {
		t.Fatalf("writes = %v after the sweep, want the episode left open", got)
	}
	if !strings.Contains(out.String(), "main is not known green") {
		t.Errorf("the sweep does not say why it leaves the episode open:\n%s", out)
	}
}

// An episode a green rerun opened, its failures unproven, is never reverted:
// no change is known to have turned main red. Neither a later run red on
// attempt 1 and rerun by the sweep, nor one red on attempt 1 behind a newer
// run in progress (never rerun), reverts a suspect 4 h 30 later, even when the
// only unproven job is a hang and every named test passed on the rerun.
func TestAnUnprovenEpisodeIsNeverReverted(t *testing.T) {
	for name, behindARunInProgress := range map[string]bool{
		"later red rerun by the sweep":       false,
		"later red behind a run in progress": true,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			unproven := recorded(t, f, redRaceRun, 2, "success")
			rerunWithout(t, f, redRaceRun, 2, "test-unit (1)", "skipped")
			git := &recordingGit{}
			w, _ := newWatcher(t, f, git)
			if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
				t.Fatal(err)
			}
			is := f.write("issue")
			for _, want := range []string{`"revertable":false`, "main-watch will NOT revert anything: this run concluded green"} {
				if !strings.Contains(is, want) {
					t.Errorf("the main-red ticket lacks %q:\n%s", want, is)
				}
			}
			later := unproven
			later.ID, later.RunNumber, later.Attempt, later.Status, later.Conclusion = 99, unproven.RunNumber+1, 1, "completed", "failure"
			later.CreatedAt = unproven.CreatedAt.Add(4 * time.Hour)
			f.runs[later.ID] = later
			failed, err := f.Jobs(context.Background(), redRaceRun, 1)
			if err != nil {
				t.Fatal(err)
			}
			f.jobsOf["99/1"] = failed // a heavy red, the episode's verdict
			f.mainRuns = []Run{later, unproven}
			if behindARunInProgress {
				running := later
				running.ID, running.RunNumber, running.Status, running.Conclusion = 100, later.RunNumber+1, "in_progress", ""
				f.mainRuns = append(f.mainRuns, running)
			}
			w.Now = func() time.Time { return unproven.CreatedAt.Add(4*time.Hour + 30*time.Minute) }
			f.writes = nil
			if err := w.HandleRun(context.Background(), later.ID); err != nil {
				t.Fatal(err)
			}
			if err := w.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(git.reverts) != 0 || slices.Contains(f.kinds(), "pr") {
				t.Fatalf("an unproven episode was reverted: reverts %v, writes %v", git.reverts, f.kinds())
			}
		})
	}
}

func TestARunOutsideMainsTrustBoundaryIsRefused(t *testing.T) {
	for name, mutate := range map[string]func(*Run){
		"fork":           func(r *Run) { r.HeadRepository.FullName = "attacker/iterion" },
		"pull request":   func(r *Run) { r.Event = "pull_request" },
		"branch":         func(r *Run) { r.HeadBranch = "feature" },
		"other workflow": func(r *Run) { r.Path = ".github/workflows/docs.yml" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r := recorded(t, f, redMongoRun, 1, "failure")
			mutate(&r)
			f.runs[redMongoRun] = r
			w, _ := newWatcher(t, f, &recordingGit{})
			err := w.HandleRun(context.Background(), redMongoRun)
			if err == nil || !strings.Contains(err.Error(), "refused") {
				t.Fatalf("err = %v, want a refusal", err)
			}
			if len(f.writes) != 0 {
				t.Fatalf("a refused run wrote %v", f.kinds())
			}
		})
	}
}

// redEpisode opens the main-red ticket of redMongoRun, as regression files
// it for a heavy red.
func redEpisode(t *testing.T, f *fixtureGitHub, suspects []int) Issue {
	t.Helper()
	return weighedEpisode(t, f, suspects, weightHeavy)
}

// weighedEpisode is redEpisode with the red run's weight recorded. git's
// range from the ticket's green run to its red one is the suspects' merge
// commits, one each, as the ticket was filed from it.
func weighedEpisode(t *testing.T, f *fixtureGitHub, suspects []int, weight string) Issue {
	t.Helper()
	const green, red = "8f2068563d1024dd13c2cecbcd97f0aeb6c98576", "d49ced5d4a1e344c5fff0220f250577f53c41efb"
	var commits []Commit
	for _, n := range suspects {
		sha := fmt.Sprintf("%040d", n)
		if pr, err := f.PullRequest(context.Background(), n); err == nil && pr.MergeCommitSHA != "" {
			sha = pr.MergeCommitSHA
		}
		commits = append(commits, Commit{SHA: sha, Message: fmt.Sprintf("a change (#%d)", n)})
	}
	f.compares[green+"..."+red] = commits
	st, err := json.Marshal(redState{Run: redMongoRun, SHA: red, Since: time.Date(2026, 11, 25, 8, 38, 32, 0, time.UTC), GreenSHA: green, Suspects: suspects, Revertable: true, Weight: weight})
	if err != nil {
		t.Fatal(err)
	}
	is := Issue{ID: 70000, Number: 7000, Title: "main red", User: own, Body: "<!-- main-watch:red " + string(st) + " -->"}
	f.issues = append(f.issues, is)
	return is
}

// redMain makes main's newest run a red rerun of redRaceRun, heavy.
func redMain(t *testing.T, f *fixtureGitHub) {
	t.Helper()
	r := recorded(t, f, redRaceRun, 2, "failure")
	failedJobsAgain(t, f, redRaceRun, 2)
	f.mainRuns = []Run{r}
	f.comments[7000] = []Comment{ownComment(runMarker(r))}
}

const (
	heavyGreenRun = 45550686629 // the last green run before redMongoRun: heavy
	lightGreenRun = 46250977772 // a light push run: race-shard skipped
)

// lightGreen is the recorded light green run, started after the recorded red
// runs.
func lightGreen(t *testing.T, f *fixtureGitHub) Run {
	t.Helper()
	return recorded(t, f, lightGreenRun, 1, "success")
}

// Four hours on, main-watch PROPOSES the revert of the only suspect: it opens
// the pull request and never arms it, a person merges or closes it.
func TestMainRedForFourHoursProposesTheRevertOfTheOnlySuspect(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(git.reverts, []string{"294110a7b4d4aa276f412b47a15a250e2ae25ec5 main-watch/revert-3688"}) {
		t.Fatalf("reverts = %v, want #3688, the only suspect", git.reverts)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"pr", "comment", "comment"}) {
		t.Fatalf("writes = %v, want the revert proposal opened and recorded, no auto-merge armed", got)
	}
	if pr := f.pulls[8001]; pr.AutoMerge != nil || len(f.history[8001]) != 0 {
		t.Fatalf("revert #8001: auto-merge %v, timeline %v: a proposal is never armed", pr.AutoMerge != nil, f.history[8001])
	}
	pr := f.write("pr main-watch/revert-3688 revert: ci: run race/e2e legs")
	for _, want := range []string{"Reverts #3688", "A revert PROPOSAL: main-watch does not arm it, a person merges it or closes it.", "#3688 is the only change that landed since the last heavy green run: the range 8f2068563..d49ced5d4 holds its merge commit alone.", "While it is open, main-watch closes it on the green run that closes #7000. If a person closes #7000 first, it stays open until a person closes it, or until main-watch closes it on the green run that closes a later `main red` ticket naming #3688 among its suspects.", "One commit in the range does not prove it the culprit: an environment red, a date or an external service also turns main red. Check that #3688 can affect the failing tests before merging."} {
		if !strings.Contains(pr, want) {
			t.Errorf("the revert body lacks %q:\n%s", want, pr)
		}
	}
	f.write("comment #3688")
	if c := f.write("comment #7000"); !revertMarker.MatchString(c) {
		t.Errorf("the ticket does not record the revert:\n%s", c)
	}
	// The episode's revert is spent: the next sweep does nothing.
	f.writes = nil
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 || len(git.reverts) != 1 {
		t.Fatalf("a second sweep wrote %v and reverted %v", f.kinds(), git.reverts)
	}
}

func TestTheRevertWaitsFourHours(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3644})
	redMain(t, f)
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 38, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 || len(git.reverts) != 0 {
		t.Fatalf("3 h 59 into the episode: writes %v, reverts %v", f.kinds(), git.reverts)
	}
}

func TestARevertIsNeverReverted(t *testing.T) {
	for name, pr := range map[string]PullRequest{
		"main-watch branch": {Title: "revert: feat: x", Head: Head{Ref: "main-watch/revert-3644"}},
		"revert title":      {Title: `Revert "feat: x"`, Head: Head{Ref: "someone/undo"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			merged := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
			pr.Number, pr.MergedAt, pr.MergeCommitSHA = 9999, &merged, "abc"
			f.pulls[9999] = pr
			redEpisode(t, f, []int{9999})
			redMain(t, f)
			git := &recordingGit{}
			w, _ := newWatcher(t, f, git)
			w.Now = func() time.Time { return time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC) }
			if err := w.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(git.reverts) != 0 {
				t.Fatalf("reverted %v", git.reverts)
			}
			if c := f.write("comment #7000"); !strings.Contains(c, "#9999 is itself a revert or a main-watch change") || !strings.Contains(c, "<!-- main-watch:revert-refused -->") {
				t.Errorf("refusal:\n%s", c)
			}
		})
	}
}

func TestARevertThatDoesNotApplyIsHandedToAPerson(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3644})
	redMain(t, f)
	git := &recordingGit{err: fmt.Errorf("%w: CONFLICT", errRevertDoesNotApply)}
	w, _ := newWatcher(t, f, git)
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment"}) {
		t.Fatalf("writes = %v, want the refusal only", got)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "does not apply cleanly") {
		t.Errorf("refusal:\n%s", c)
	}
}

func TestAGreenRunClosesTheEpisodeOnlyIfNotOlder(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3644})
	older := recorded(t, f, red3675Run, 1, "success") // started before the red run
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), older.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("an older green run wrote %v", f.kinds())
	}
	recorded(t, f, redRaceRun, 1, "success")
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "close"}) {
		t.Fatalf("writes = %v, want a comment and the close", got)
	}
	f.write("close #7000")
}

func TestTheSweepCatchesAMissedEventOnMainsNewestRun(t *testing.T) {
	f := newFixture(t)
	r := recorded(t, f, redRaceRun, 1, "failure")
	old := recorded(t, f, redMongoRun, 1, "success")
	f.mainRuns = []Run{old, r}
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"rerun"}) {
		t.Fatalf("writes = %v, want the newest run rerun", got)
	}
	f.write(fmt.Sprintf("rerun %d", redRaceRun))
}

// The dry run is the recorded scenario through the dry-run client: the same
// decisions, printed, and not one write reaching the client underneath.
func TestADryRunPrintsTheDecisionAndWritesNothing(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	out := &bytes.Buffer{}
	w, _ := newWatcher(t, newDryRun(f, out), dryGit{out: out})
	w.Out = out
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("a dry run reached the client: %v", f.kinds())
	}
	for _, want := range []string{
		"DRY RUN — would open issue (placeholder #900001) \"flaky: e2e TestProdWatch_SentryAnOversizedPageFloodsNoChannel\"",
		"DRY RUN — would create branch main-watch/quarantine-run-45604352729",
		"| github.com/SocialGouv/iterion/pkg/backend/model\tTestSandboxRelay_ABulkyStepStillDeliversItsTokenCounts\t#900002",
		"DRY RUN — would arm auto-merge (squash) on (placeholder pull request #900003 from main-watch/quarantine-run-45604352729)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dry-run output lacks %q:\n%s", want, out)
		}
	}
}

// A rerun in progress hides nothing: the sweep judges the newest run (here
// still running, so nothing), never an older red one behind it, and reads
// main's state from the newest run with a verdict.
func TestTheSweepNeverRerunsAnOlderRunBehindOneInProgress(t *testing.T) {
	f := newFixture(t)
	running := recorded(t, f, redRaceRun, 2, "")
	running.Status = "in_progress"
	older := recorded(t, f, redMongoRun, 1, "failure")
	f.mainRuns = []Run{older, running}
	w, out := newWatcher(t, f, &recordingGit{})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("the sweep wrote %v behind a run in progress", f.kinds())
	}
	if !strings.Contains(out.String(), "is in_progress: nothing to judge") {
		t.Errorf("the newest run was not the one judged:\n%s", out)
	}
}

func TestTheSweepClosesTheEpisodeOnAGreenVerdictBehindARunInProgress(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3644})
	running := recorded(t, f, redRaceRun, 1, "")
	running.Status = "in_progress"
	green := recorded(t, f, redRaceRun, 1, "success")
	green.ID, green.RunNumber = 1, running.RunNumber-1
	heavy, err := f.Jobs(context.Background(), redRaceRun, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.jobsOf["1/1"] = heavy
	f.mainRuns = []Run{green, running}
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "close"}) {
		t.Fatalf("writes = %v, want the episode closed", got)
	}
}

// A stranger's issue carrying a main-red marker is no episode: whatever
// state it claims (a past start that would trigger a revert, a future one
// that would swallow every regression), main-watch files its own ticket.
func TestAStrangersRedMarkerIsIgnored(t *testing.T) {
	for name, since := range map[string]string{"past": "2020-01-01T00:00:00Z", "future": "2099-01-01T00:00:00Z"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.issues = []Issue{{ID: 95000, Number: 9500, Title: "question about the docs", User: stranger, AuthorAssociation: "NONE",
				Body: `<!-- main-watch:red {"run":1,"sha":"x","since":"` + since + `","suspects":[3655],"revertable":true} -->`}}
			r := recorded(t, f, redRaceRun, 2, "failure")
			failedJobsAgain(t, f, redRaceRun, 2)
			f.mainRuns = []Run{r}
			git := &recordingGit{}
			w, _ := newWatcher(t, f, git)
			w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
			if err := w.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(git.reverts) != 0 {
				t.Fatalf("a stranger's marker drove a revert: %v", git.reverts)
			}
			if got := f.kinds(); !slices.Equal(got, []string{"label", "issue"}) {
				t.Fatalf("writes = %v, want main-watch's own main-red ticket", got)
			}
			f.write("issue #7001 main red")
		})
	}
}

// A stranger's revert-refused comment on the real ticket does not spend the
// episode's revert.
func TestAStrangersRevertMarkerIsIgnored(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	f.comments[7000] = append(f.comments[7000], Comment{Body: "lol <!-- main-watch:revert-refused -->", User: stranger})
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(git.reverts, []string{"294110a7b4d4aa276f412b47a15a250e2ae25ec5 main-watch/revert-3688"}) {
		t.Fatalf("reverts = %v: a stranger's comment cancelled the revert", git.reverts)
	}
}

// A stranger's comment carrying a run marker does not hide the run from the
// ticket.
func TestAStrangersRunMarkerIsIgnored(t *testing.T) {
	f := newFixture(t)
	r := recorded(t, f, redRaceRun, 2, "failure")
	failedJobsAgain(t, f, redRaceRun, 2)
	redEpisode(t, f, []int{3644})
	f.comments[7000] = []Comment{{Body: runMarker(r), User: stranger}}
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment"}) {
		t.Fatalf("writes = %v, want the run recorded on #7000", got)
	}
}

// A stranger's issue carrying a flake marker, or a `flaky:` title, is not the
// flake's ticket: its author could close it and redden the nightly witness.
func TestAStrangersFlakeTicketIsIgnored(t *testing.T) {
	for name, is := range map[string]Issue{
		"marker": {Title: "hello", Body: "<!-- main-watch:flake github.com/SocialGouv/iterion/e2e TestProdWatch_SentryAnOversizedPageFloodsNoChannel -->", User: stranger, AuthorAssociation: "NONE"},
		"title":  {Title: "flaky: TestProdWatch_SentryAnOversizedPageFloodsNoChannel", User: stranger, AuthorAssociation: "CONTRIBUTOR"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			is.ID, is.Number = 95000, 9500
			f.issues = []Issue{is}
			recorded(t, f, redRaceRun, 2, "success")
			w, _ := newWatcher(t, f, &recordingGit{})
			w.ValidateQuarantine = func([]byte) error { return nil }
			if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
				t.Fatal(err)
			}
			if c := f.write("commit"); strings.Contains(c, "#9500") {
				t.Fatalf("a quarantine row names the stranger's #9500:\n%s", c)
			}
			f.write("issue #7001 flaky: e2e TestProdWatch_SentryAnOversizedPageFloodsNoChannel")
		})
	}
}

// A rerun cancelled by a newer push leaves no verdict, and main-watch says
// so rather than staying silent or rerunning again.
func TestACancelledRerunOfARedRunSaysItsSignalIsLost(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "cancelled")
	w, out := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("a cancelled rerun wrote %v", f.kinds())
	}
	if !strings.Contains(out.String(), "its rerun was cancelled") || !strings.Contains(out.String(), "signal is lost") {
		t.Errorf("the lost verdict is not reported:\n%s", out)
	}
}

// A lone `(#N)` suspect that is an issue hands the revert to a person: the
// commit landed outside a pull request, and no pull request's revert undoes it.
func TestASuspectThatIsAnIssueRefusesTheRevert(t *testing.T) {
	f := newFixture(t)
	f.notPulls[3255] = true
	redEpisode(t, f, []int{3255})
	redMain(t, f)
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(git.reverts) != 0 {
		t.Fatalf("reverted %v for a suspect that is not a pull request", git.reverts)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "#3255 is not a pull request") || !strings.Contains(c, "<!-- main-watch:revert-refused -->") {
		t.Errorf("refusal:\n%s", c)
	}
	f.writes = nil
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("a second sweep wrote %v", f.kinds())
	}
}

// openedRevert runs the revert step of a 4 h red episode: #3688's revert is
// pull request 8001.
func openedRevert(t *testing.T) (*fixtureGitHub, *Watcher) {
	t.Helper()
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	w, _ := newWatcher(t, f, &recordingGit{})
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.write("pr main-watch/revert-3688")
	f.writes = nil
	return f, w
}

func TestAGreenMainClosesTheEpisodesOpenRevert(t *testing.T) {
	f, w := openedRevert(t)
	recorded(t, f, redRaceRun, 1, "success")
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "close-pr", "comment", "close"}) {
		t.Fatalf("writes = %v, want the revert told and closed, then the episode", got)
	}
	f.write("close-pr #8001")
	f.write("comment #8001")
	if c := f.write("comment #7000"); !strings.Contains(c, "Closed the revert https://github.com/SocialGouv/iterion/pull/8001") {
		t.Errorf("the ticket does not say the revert was closed:\n%s", c)
	}
}

// A revert step that fails after opening the proposal (here the comment on
// the suspect pull request) leaves it recorded on the ticket: main's next
// green run closes it.
func TestAGreenMainClosesARevertWhoseStepFailedAfterOpening(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	f.failOnce["comment #3688"] = errors.New("POST /repos/SocialGouv/iterion/issues/3688/comments: HTTP 403")
	w, _ := newWatcher(t, f, &recordingGit{})
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err == nil {
		t.Fatal("the sweep hides the failed comment on the suspect")
	}
	if pr := f.pulls[8001]; pr.State != "open" || pr.AutoMerge != nil {
		t.Fatalf("revert #8001 = state %q, armed %v: want it open, not armed, before the failure", pr.State, pr.AutoMerge != nil)
	}
	f.writes = nil
	recorded(t, f, redRaceRun, 1, "success")
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if pr := f.pulls[8001]; pr.State != "closed" {
		t.Fatalf("revert #8001 after main's green run: state %q, armed %v; writes %v", pr.State, pr.AutoMerge != nil, f.kinds())
	}
}

func TestAGreenMainAfterTheRevertMergedClosesOnlyTheTicket(t *testing.T) {
	f, w := openedRevert(t)
	pr := f.pulls[8001]
	merged := time.Date(2026, 11, 25, 13, 30, 0, 0, time.UTC)
	pr.State, pr.MergedAt = "closed", &merged
	f.pulls[8001] = pr
	recorded(t, f, redRaceRun, 1, "success")
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "close"}) {
		t.Fatalf("writes = %v, want the ticket commented and closed only", got)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "is already merged") {
		t.Errorf("the ticket does not say the revert merged:\n%s", c)
	}
}

// A flake pass that fails after any of its writes is finished by the next
// one: rows committed, pull request opened and armed, tickets commented once.
func TestAFlakePassThatFailedHalfWayIsFinishedByTheNext(t *testing.T) {
	for _, kind := range []string{"branch", "commit", "pr", "auto-merge"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			recorded(t, f, redRaceRun, 2, "success")
			f.failOnce[kind] = fmt.Errorf("injected %s failure", kind)
			w, _ := newWatcher(t, f, &recordingGit{})
			w.ValidateQuarantine = func([]byte) error { return nil }
			if err := w.HandleRun(context.Background(), redRaceRun); err == nil || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("pass 1: err = %v, want the injected failure", err)
			}
			if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
				t.Fatalf("pass 2: %v", err)
			}
			branch := "main-watch/quarantine-run-45604352729"
			for _, row := range []string{
				"github.com/SocialGouv/iterion/e2e\tTestProdWatch_SentryAnOversizedPageFloodsNoChannel\t#7001\n",
				"github.com/SocialGouv/iterion/pkg/backend/model\tTestSandboxRelay_ABulkyStepStillDeliversItsTokenCounts\t#7002\n",
			} {
				if strings.Count(f.onBranch[branch], row) != 1 {
					t.Errorf("the branch's list holds row %q %d times:\n%s", row, strings.Count(f.onBranch[branch], row), f.onBranch[branch])
				}
			}
			n, ok := f.byHead[branch]
			if !ok || f.pulls[n].AutoMerge == nil {
				t.Fatalf("pull request from %s: found=%v, auto-merge armed=%v", branch, ok, ok && f.pulls[n].AutoMerge != nil)
			}
			for _, ticket := range []int{7001, 7002} {
				if got := len(f.comments[ticket]); got != 1 {
					t.Errorf("#%d has %d comments, want 1", ticket, got)
				}
			}
			tickets := 0
			for _, k := range f.kinds() {
				if k == "issue" {
					tickets++
				}
			}
			if tickets != 2 {
				t.Errorf("writes = %v, want two tickets in all", f.kinds())
			}
		})
	}
}

// A job past its timeout-minutes concludes cancelled: the ticket names it as
// a hang, never as infrastructure, and refuses the revert.
func TestAHungJobIsNamedInTheRegressionTicket(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "failure")
	all, _ := f.Jobs(context.Background(), redRaceRun, 1)
	var hung []Job
	for _, j := range all {
		if j.Name == "test-unit (1)" {
			hung = append(hung, j)
		}
	}
	if len(hung) != 1 || hung[0].Conclusion != "cancelled" {
		t.Fatalf("the recorded test-unit (1) job: %+v", hung)
	}
	f.jobsOf[fmt.Sprintf("%d/2", redRaceRun)] = hung
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	is := f.write("issue")
	for _, want := range []string{"- job [test-unit (1)]", "hung: the job exceeded its timeout (a hang); `server.test` was still running", `"revertable":false`, "a job hung"} {
		if !strings.Contains(is, want) {
			t.Errorf("the ticket lacks %q:\n%s", want, is)
		}
	}
	if strings.Contains(is, "infrastructure") {
		t.Errorf("the ticket calls a hang infrastructure:\n%s", is)
	}
}

// A quarantine pull request a person closed stays closed.
func TestAClosedQuarantinePullRequestIsNotReopened(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	w, out := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	pr := f.pulls[8001]
	pr.State = "closed"
	f.pulls[8001] = pr
	f.writes = nil
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes = %v after a person closed the quarantine pull request", f.kinds())
	}
	if !strings.Contains(out.String(), "pull/8001 was closed unmerged: main-watch does not reopen it") {
		t.Errorf("the decision is not reported:\n%s", out)
	}
}

// A rerun joins the watched workflow's concurrency group, which may cancel
// the runs in it: rerunning an older red run would cost main's newer run
// (push or nightly, running or done) its verdict. Only main's newest eligible
// run is rerun, and the refusal names the run that judges main instead.
func TestARedRunBehindANewerRunOfMainIsNotRerun(t *testing.T) {
	for _, event := range []string{"push", "schedule"} {
		for _, status := range []string{"in_progress", "completed"} {
			t.Run(event+"/"+status, func(t *testing.T) {
				f := newFixture(t)
				older := recorded(t, f, redMongoRun, 1, "failure")
				newer := older
				newer.ID, newer.RunNumber, newer.Event, newer.Status, newer.Conclusion = 45600000001, older.RunNumber+1, event, status, ""
				if status == "completed" {
					newer.Conclusion = "success"
				}
				f.mainRuns = []Run{older, newer}
				w, out := newWatcher(t, f, &recordingGit{})
				if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
					t.Fatal(err)
				}
				if len(f.writes) != 0 {
					t.Fatalf("an older red run was rerun behind main's newer run: writes = %v", f.kinds())
				}
				if want := fmt.Sprintf("main's newer run %d (#%d", newer.ID, newer.RunNumber); !strings.Contains(out.String(), want) {
					t.Errorf("the refusal does not name the newer run (%q):\n%s", want, out)
				}
			})
		}
	}
}

// The dry run prints the same refusal.
func TestADryRunReportsTheNewerRunThatJudgesMain(t *testing.T) {
	f := newFixture(t)
	older := recorded(t, f, redMongoRun, 1, "failure")
	newer := older
	newer.ID, newer.RunNumber, newer.Status, newer.Conclusion = 45600000001, older.RunNumber+1, "in_progress", ""
	f.mainRuns = []Run{newer, older}
	out := &bytes.Buffer{}
	w, _ := newWatcher(t, newDryRun(f, out), dryGit{out: out})
	w.Out = out
	if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "would rerun") || !strings.Contains(out.String(), "main's newer run 45600000001") {
		t.Fatalf("the dry run does not report the refusal:\n%s", out)
	}
}

// A maintainer's `flaky:` ticket names a test by its top-level name, which
// many packages share: it is the flake's ticket only when its title also
// names the flake's package.
func TestAMaintainersFlakyTicketOfAnotherPackageIsNotReused(t *testing.T) {
	for name, title := range map[string]string{
		"other package": "flaky: pkg/runtime TestAssistantWatchSweep_K3HandoverThroughRetryDeliveries hands over one pass early",
		"no package":    "flaky: TestAssistantWatchSweep_K3HandoverThroughRetryDeliveries hands over one pass early",
		"longer path":   "flaky: pkg/server/sub TestAssistantWatchSweep_K3HandoverThroughRetryDeliveries hands over one pass early",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			recorded(t, f, red3675Run, 2, "success")
			var human Issue
			if err := f.load("issue-3675.json", &human); err != nil {
				t.Fatal(err)
			}
			human.Title = title
			f.issues = []Issue{human}
			w, _ := newWatcher(t, f, &recordingGit{})
			w.ValidateQuarantine = func([]byte) error { return nil }
			if err := w.HandleRun(context.Background(), red3675Run); err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(f.writes, func(s string) bool { return strings.HasPrefix(s, "comment #3675") }) {
				t.Fatalf("the flake was recorded on #3675, whose title names another package:\n%s", strings.Join(f.writes, "\n---\n"))
			}
			f.write("issue #7001 flaky: pkg/server TestAssistantWatchSweep_K3HandoverThroughRetryDeliveries")
		})
	}
}

// The package matches as a whole token, backquoted or by its import path.
func TestAMaintainersFlakyTicketNamingThePackageIsReused(t *testing.T) {
	for name, title := range map[string]string{
		"backquoted":  "flaky: `pkg/server` `TestAssistantWatchSweep_K3HandoverThroughRetryDeliveries` hangs",
		"import path": "flaky: github.com/SocialGouv/iterion/pkg/server TestAssistantWatchSweep_K3HandoverThroughRetryDeliveries",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			recorded(t, f, red3675Run, 2, "success")
			var human Issue
			if err := f.load("issue-3675.json", &human); err != nil {
				t.Fatal(err)
			}
			human.Title = title
			f.issues = []Issue{human}
			w, _ := newWatcher(t, f, &recordingGit{})
			w.ValidateQuarantine = func([]byte) error { return nil }
			if err := w.HandleRun(context.Background(), red3675Run); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(f.kinds(), "issue") {
				t.Fatalf("a new ticket was filed beside #3675:\n%s", strings.Join(f.writes, "\n---\n"))
			}
			f.write("comment #3675")
		})
	}
}

// A person who disables the quarantine pull request's auto-merge has the last
// word: a later pass of the same run neither re-arms it nor writes anything
// else, and says why.
func TestAQuarantineAutoMergeAPersonDisabledIsNotReArmed(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	w, out := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	pr := f.pulls[8001]
	pr.AutoMerge = nil
	f.pulls[8001] = pr
	f.history[8001] = append(f.history[8001], AutoMergeEvent{Kind: AutoMergeDisabled, Actor: "someone"})
	f.writes = nil
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes = %v after a person disabled the auto-merge", f.kinds())
	}
	if !strings.Contains(out.String(), "pull/8001 was disabled by `someone`: main-watch does not re-arm it") {
		t.Errorf("the decision is not reported:\n%s", out)
	}
}

// A flake seen first after its auto-merge was disabled tells the ticket so.
func TestAFlakeTicketSaysTheQuarantineAutoMergeWasDisabled(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	branch := "main-watch/quarantine-run-45604352729"
	pr := PullRequest{Number: 8001, NodeID: "PR_node", Title: "test(quarantine)", State: "open", HTMLURL: "https://github.com/SocialGouv/iterion/pull/8001"}
	pr.Head.Ref = branch
	f.pulls[8001], f.byHead[branch] = pr, 8001
	f.history[8001] = []AutoMergeEvent{{Kind: AutoMergeEnabled, Actor: selfLogin}, {Kind: AutoMergeDisabled, Actor: "someone", Reason: "disabled by a user"}}
	w, _ := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.kinds(), "auto-merge") || slices.Contains(f.kinds(), "pr") {
		t.Fatalf("writes = %v: the existing pull request is reused and left unarmed", f.kinds())
	}
	if c := f.write("comment #7001"); !strings.Contains(c, "(auto-merge disabled by `someone` (disabled by a user), main-watch leaves it to a person)") {
		t.Errorf("the ticket does not say the auto-merge is disabled:\n%s", c)
	}
}

// A quarantine pull request that lost its arming without a disable (here a
// person removed it from the merge queue, the shape of #3680's timeline) is
// not re-armed: once armed, any loss of arming stands.
func TestAQuarantinePullRequestAPersonDequeuedIsNotReArmed(t *testing.T) {
	for name, tc := range map[string]struct {
		after []AutoMergeEvent
		says  string
		note  string
	}{
		"dequeued by a person": {
			after: []AutoMergeEvent{{Kind: AddedToQueue, Actor: "devthejo"}, {Kind: RemovedFromQueue, Actor: "devthejo", Reason: "manual"}},
			says:  "pull/8001 was removed from the merge queue by `devthejo` (manual): main-watch does not re-arm it",
			note:  "(removed from the merge queue by `devthejo` (manual), main-watch leaves it to a person)",
		},
		"in the queue": {
			after: []AutoMergeEvent{{Kind: AddedToQueue, Actor: "devthejo"}},
			says:  "pull/8001 was added to the merge queue by `devthejo`: main-watch does not re-arm it",
			note:  "(in the merge queue, added by `devthejo`)",
		},
		"armed once, no longer": {
			says: "pull/8001 was armed once and is no longer, the timeline names no disable: main-watch does not re-arm it",
			note: "(auto-merge armed once and no longer armed, main-watch leaves it to a person)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			recorded(t, f, redRaceRun, 2, "success")
			w, out := newWatcher(t, f, &recordingGit{})
			w.ValidateQuarantine = func([]byte) error { return nil }
			if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
				t.Fatal(err)
			}
			pr := f.pulls[8001]
			pr.AutoMerge = nil
			f.pulls[8001] = pr
			f.history[8001] = append(f.history[8001], tc.after...)
			f.writes = nil
			if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
				t.Fatal(err)
			}
			if len(f.writes) != 0 {
				t.Fatalf("writes = %v after the quarantine pull request lost its arming", f.kinds())
			}
			if !strings.Contains(out.String(), tc.says) {
				t.Errorf("the decision is not reported as %q:\n%s", tc.says, out)
			}
			// A ticket seen first after the loss says so.
			g := newFixture(t)
			recorded(t, g, redRaceRun, 2, "success")
			g.pulls[8001], g.byHead[pr.Head.Ref] = pr, 8001
			g.history[8001] = slices.Clone(f.history[8001])
			v, _ := newWatcher(t, g, &recordingGit{})
			v.ValidateQuarantine = func([]byte) error { return nil }
			if err := v.HandleRun(context.Background(), redRaceRun); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(g.kinds(), "auto-merge") {
				t.Fatalf("writes = %v: the pull request is re-armed", g.kinds())
			}
			if c := g.write("comment #7001"); !strings.Contains(c, tc.note) {
				t.Errorf("the ticket does not say %q:\n%s", tc.note, c)
			}
		})
	}
}

// A quarantine pull request a person closed, branch deleted, gets nothing
// pushed: the pull request is read before any branch or commit.
func TestAClosedQuarantinePullRequestGetsNoPushEvenWithItsBranchGone(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	w, _ := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	branch := "main-watch/quarantine-run-45604352729"
	pr := f.pulls[8001]
	pr.State = "closed"
	f.pulls[8001] = pr
	delete(f.branches, branch)
	delete(f.onBranch, branch)
	f.writes = nil
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes = %v for a closed quarantine pull request whose branch is gone", f.kinds())
	}
}

// A revert the ticket never recorded (its comment failed) is still found by
// main's next green run, through its branch, closed and named on the ticket.
func TestAGreenMainClosesARevertTheTicketNeverRecorded(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	f.failOnce["comment #7000"] = errors.New("POST /repos/SocialGouv/iterion/issues/7000/comments: HTTP 502")
	w, _ := newWatcher(t, f, &recordingGit{})
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err == nil {
		t.Fatal("the sweep hides the failed record")
	}
	for _, c := range f.comments[7000] {
		if revertMarker.MatchString(c.Body) {
			t.Fatalf("the ticket records the revert despite the injected failure:\n%s", c.Body)
		}
	}
	f.writes = nil
	recorded(t, f, redRaceRun, 1, "success")
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if pr := f.pulls[8001]; pr.State != "closed" {
		t.Fatalf("the unrecorded revert after main's green run: state %q; writes %v", pr.State, f.kinds())
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "Closed the revert https://github.com/SocialGouv/iterion/pull/8001") {
		t.Errorf("the closing comment does not name the revert:\n%s", c)
	}
}

// A revert step whose ticket record failed after the revert was armed is
// finished by the next sweep: the ticket records the revert that is open and
// armed, the suspect is told, and nothing is re-armed nor refused.
func TestARevertWhoseRecordFailedIsRecordedByTheNextSweep(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	f.failOnce["comment #7000"] = errors.New("POST /repos/SocialGouv/iterion/issues/7000/comments: HTTP 502")
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err == nil {
		t.Fatal("the sweep hides the failed record")
	}
	f.writes = nil
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "comment"}) {
		t.Fatalf("writes = %v, want the ticket and the suspect told, nothing armed", got)
	}
	c := f.write("comment #7000")
	if strings.Contains(c, "revert-refused") || !strings.Contains(c, revertOpenedMarker(8001)) || !strings.Contains(c, "Recorded https://github.com/SocialGouv/iterion/pull/8001, an open revert proposal of #3688, the only suspect, that main-watch opened on an earlier pass: for this ticket, whose record of it failed, or for an earlier ticket naming #3688.") || strings.Contains(c, "Opened") {
		t.Errorf("the ticket does not record the revert proposal:\n%s", c)
	}
	if s := f.write("comment #3688"); strings.Contains(s, "not armed") || !strings.Contains(s, "#7000 records https://github.com/SocialGouv/iterion/pull/8001, the open revert proposal of this pull request that main-watch opened earlier, and does not arm it: a person merges it or closes it") || !strings.Contains(s, "While it is open, main-watch closes it on the green run that closes #7000. If a person closes #7000 first, it stays open until a person closes it, or until main-watch closes it on the green run that closes a later `main red` ticket naming #3688 among its suspects.") {
		t.Errorf("the suspect is not told of the revert proposal:\n%s", s)
	}
	if len(git.reverts) != 1 {
		t.Fatalf("reverts = %v, want the first one only", git.reverts)
	}
	f.writes = nil
	if err := w.Sweep(context.Background()); err != nil || len(f.writes) != 0 {
		t.Fatalf("a third sweep: err %v, writes %v", err, f.kinds())
	}
}

// A revert branch whose pull request a person closed, or that has none,
// refuses the revert: the earlier attempt is a person's to judge. A closed
// revert refuses even with its branch deleted: it is never opened again.
func TestARevertBranchWithoutAnOpenPullRequestRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		state  string
		branch bool
		reason string
	}{
		"no pull request":       {branch: true, reason: "already exists"},
		"closed":                {state: "closed", branch: true, reason: "was closed unmerged"},
		"closed, branch delete": {state: "closed", reason: "was closed unmerged"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			redEpisode(t, f, []int{3688})
			redMain(t, f)
			f.branches["main-watch/revert-3688"] = tc.branch
			if tc.state != "" {
				pr := PullRequest{Number: 8001, State: tc.state, HTMLURL: "https://github.com/SocialGouv/iterion/pull/8001"}
				pr.Head.Ref = "main-watch/revert-3688"
				f.pulls[8001], f.byHead[pr.Head.Ref] = pr, 8001
			}
			git := &recordingGit{}
			w, _ := newWatcher(t, f, git)
			w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
			if err := w.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(git.reverts) != 0 {
				t.Fatalf("reverts = %v, want none", git.reverts)
			}
			if c := f.write("comment #7000"); !strings.Contains(c, "revert-refused") || !strings.Contains(c, tc.reason) {
				t.Errorf("the ticket does not refuse with %q:\n%s", tc.reason, c)
			}
		})
	}
}

// revertRecordFailed runs a revert step whose ticket record fails after the
// revert #8001 was opened and armed.
func revertRecordFailed(t *testing.T) (*fixtureGitHub, *Watcher, *recordingGit) {
	t.Helper()
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	f.failOnce["comment #7000"] = errors.New("POST /repos/SocialGouv/iterion/issues/7000/comments: HTTP 502")
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err == nil {
		t.Fatal("the sweep hides the failed record")
	}
	f.writes = nil
	return f, w, git
}

// A revert that merged before the next sweep recorded it is the revert step
// done, its branch kept or deleted on merge: recorded and told, never
// refused, never opened again.
func TestARevertMergedBeforeItsRecordIsRecordedDone(t *testing.T) {
	for name, deleted := range map[string]bool{"branch kept": false, "branch deleted": true} {
		t.Run(name, func(t *testing.T) {
			f, w, git := revertRecordFailed(t)
			pr := f.pulls[8001]
			merged := time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC)
			pr.State, pr.MergedAt, pr.AutoMerge = "closed", &merged, nil
			f.pulls[8001] = pr
			if deleted {
				delete(f.branches, "main-watch/revert-3688")
			}
			if err := w.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(git.reverts) != 1 {
				t.Fatalf("reverts = %v, want the first one only", git.reverts)
			}
			if got := f.kinds(); !slices.Equal(got, []string{"comment", "comment"}) {
				t.Fatalf("writes = %v, want the ticket and the suspect told", got)
			}
			c := f.write("comment #7000")
			if strings.Contains(c, "revert-refused") || !strings.Contains(c, revertOpenedMarker(8001)) || !strings.Contains(c, "is merged") {
				t.Errorf("the ticket does not record the merged revert:\n%s", c)
			}
			if s := f.write("comment #3688"); !strings.Contains(s, "is merged") {
				t.Errorf("the suspect is not told its revert merged:\n%s", s)
			}
		})
	}
}

// The merge queue drops a pull request on its own (failed checks, a
// conflict): a revert proposal a person armed, then the queue dropped, is
// told on the ticket by the next sweep, once, and never armed by main-watch.
func TestARevertTheMergeQueueDroppedIsToldOnce(t *testing.T) {
	f, w := openedRevert(t)
	f.history[8001] = append(f.history[8001], AutoMergeEvent{Kind: AutoMergeEnabled, Actor: "devthejo"}, AutoMergeEvent{Kind: AddedToQueue, Actor: "devthejo"}, AutoMergeEvent{Kind: RemovedFromQueue, Reason: "failed checks"})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment"}) {
		t.Fatalf("writes = %v, want the ticket told only", got)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "removed from the merge queue by GitHub or a person the timeline does not name (failed checks)") || !strings.Contains(c, unarmedMarker(8001, 3)) {
		t.Errorf("the ticket is not told the queue dropped the revert:\n%s", c)
	}
	f.writes = nil
	if err := w.Sweep(context.Background()); err != nil || len(f.writes) != 0 {
		t.Fatalf("a second sweep: err %v, writes %v", err, f.kinds())
	}
}

// flakeQuarantined runs the flake pass of redRaceRun: quarantine pull request
// #8001, armed, rows under tickets #7001 and #7002. Main's runs list nothing,
// so a sweep judges no run and watches the quarantine pull requests only.
func flakeQuarantined(t *testing.T) (*fixtureGitHub, *Watcher, *bytes.Buffer) {
	t.Helper()
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	w, out := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	f.write("pr main-watch/quarantine-run-45604352729")
	f.mainRuns = []Run{}
	f.writes = nil
	return f, w, out
}

// A quarantine pull request the merge queue dropped after the flake pass is
// told on each of its tickets by the next sweep, once, and never re-armed.
func TestTheSweepTellsTheTicketsOfAQuarantineTheMergeQueueDropped(t *testing.T) {
	f, w, _ := flakeQuarantined(t)
	pr := f.pulls[8001]
	pr.AutoMerge = nil
	f.pulls[8001] = pr
	f.history[8001] = append(f.history[8001], AutoMergeEvent{Kind: AddedToQueue, Actor: selfLogin}, AutoMergeEvent{Kind: RemovedFromQueue, Reason: "merge conflict"})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "comment"}) {
		t.Fatalf("writes = %v, want both tickets told, nothing re-armed", got)
	}
	for _, n := range []int{7001, 7002} {
		c := f.write(fmt.Sprintf("comment #%d", n))
		if !strings.Contains(c, "https://github.com/SocialGouv/iterion/pull/8001") || !strings.Contains(c, "removed from the merge queue by GitHub or a person the timeline does not name (merge conflict)") || !strings.Contains(c, unarmedMarker(8001, 3)) {
			t.Errorf("#%d is not told the queue dropped its quarantine:\n%s", n, c)
		}
	}
	f.writes = nil
	if err := w.Sweep(context.Background()); err != nil || len(f.writes) != 0 {
		t.Fatalf("a second sweep: err %v, writes %v", err, f.kinds())
	}
	// Armed again by a person and dropped again: a new loss, told again.
	f.history[8001] = append(f.history[8001], AutoMergeEvent{Kind: AutoMergeEnabled, Actor: "devthejo"}, AutoMergeEvent{Kind: AddedToQueue, Actor: "devthejo"}, AutoMergeEvent{Kind: RemovedFromQueue, Reason: "failed checks"})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "comment"}) {
		t.Fatalf("writes = %v after a second drop, want both tickets told again", got)
	}
}

// A row main dropped after the quarantine branch was cut (its ticket fixed
// and closed) is on the branch but not in the pull request's change: the
// sweep tells the open tickets of the rows the pull request adds, never the
// closed ticket of the stale row.
func TestTheSweepDoesNotTellTheClosedTicketOfARowMainDropped(t *testing.T) {
	f, w, _ := flakeQuarantined(t)
	row := "github.com/SocialGouv/iterion/pkg/runtime/recovery\tTestOwnedExtractionAllowanceAndControl/parent-cancel\t#3588\n"
	branch := "main-watch/quarantine-run-45604352729"
	if !strings.Contains(f.list, row) || !strings.Contains(f.onBranch[branch], row) {
		t.Fatalf("the fixture lacks the #3588 row on main or on the branch")
	}
	f.list = strings.Replace(f.list, row, "", 1)
	f.comments[3588] = []Comment{} // closed: GitHub still answers its comments
	pr := f.pulls[8001]
	pr.AutoMerge = nil
	f.pulls[8001] = pr
	f.history[8001] = append(f.history[8001], AutoMergeEvent{Kind: AddedToQueue, Actor: selfLogin}, AutoMergeEvent{Kind: RemovedFromQueue, Reason: "merge conflict"})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, wr := range f.writes {
		if strings.HasPrefix(wr, "comment #3588") {
			t.Errorf("the closed ticket of a row main dropped is told the quarantine lost its arming:\n%s", wr)
		}
	}
	for _, n := range []int{7001, 7002} {
		if c := f.write(fmt.Sprintf("comment #%d", n)); !strings.Contains(c, unarmedMarker(8001, 3)) {
			t.Errorf("#%d is not told the queue dropped its quarantine:\n%s", n, c)
		}
	}
}

// A row main dropped after the quarantine branch was cut (its test fixed) is
// on the branch, though the pull request does not add it: it was there where
// the branch was cut. Its ticket stays open while it owns other rows, and is
// told nothing: the sweep tells the open tickets of the rows the pull request
// adds, against the branch's merge base, not against main.
func TestTheSweepTellsNoOpenTicketOfARowMainDropped(t *testing.T) {
	f, w, _ := flakeQuarantined(t)
	row := "github.com/SocialGouv/iterion/pkg/runtime/recovery\tTestOwnedExtractionAllowanceAndControl/parent-cancel\t#3588\n"
	branch := "main-watch/quarantine-run-45604352729"
	if !strings.Contains(f.list, row) || !strings.Contains(f.onBranch[branch], row) {
		t.Fatalf("the fixture lacks the #3588 row on main or on the branch")
	}
	f.list = strings.Replace(f.list, row, "", 1)                                                               // main dropped it: the test is fixed
	f.issues = append(f.issues, Issue{Number: 3588, Title: "flake(runtime/recovery): the parent-cancel case"}) // other rows of its own: it stays open
	pr := f.pulls[8001]
	pr.AutoMerge = nil
	f.pulls[8001] = pr
	f.history[8001] = append(f.history[8001], AutoMergeEvent{Kind: AddedToQueue, Actor: selfLogin}, AutoMergeEvent{Kind: RemovedFromQueue, Reason: "merge conflict"})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "comment"}) {
		t.Fatalf("writes = %v, want the two added rows' tickets told, and no other write", got)
	}
	for _, wr := range f.writes {
		if strings.HasPrefix(wr, "comment #3588") {
			t.Errorf("an open ticket whose row main dropped, which the pull request does not add, is told the quarantine lost its arming:\n%s", wr)
		}
	}
	for _, n := range []int{7001, 7002} {
		if c := f.write(fmt.Sprintf("comment #%d", n)); !strings.Contains(c, unarmedMarker(8001, 3)) {
			t.Errorf("#%d is not told the queue dropped its quarantine:\n%s", n, c)
		}
	}
}

// A row the branch adds that main's list holds already — landed through
// another change since the cut — is nothing the pull request adds either:
// its ticket is not told to merge a row main has.
func TestTheSweepTellsNoTicketOfARowTheBranchAddsAndMainAlreadyHolds(t *testing.T) {
	f, w, _ := flakeQuarantined(t)
	branch := "main-watch/quarantine-run-45604352729"
	var row string
	for _, line := range strings.Split(f.onBranch[branch], "\n") {
		if strings.HasSuffix(line, "\t#7002") {
			row = line + "\n"
		}
	}
	if row == "" || strings.Contains(f.list, row) {
		t.Fatalf("the fixture lacks #7002's row on the branch alone:\n%q", row)
	}
	f.list += row // main lists it now
	pr := f.pulls[8001]
	pr.AutoMerge = nil
	f.pulls[8001] = pr
	f.history[8001] = append(f.history[8001], AutoMergeEvent{Kind: AddedToQueue, Actor: selfLogin}, AutoMergeEvent{Kind: RemovedFromQueue, Reason: "merge conflict"})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment"}) {
		t.Fatalf("writes = %v, want #7001 alone told: main already lists #7002's row", got)
	}
	if c := f.write("comment #7001"); !strings.Contains(c, unarmedMarker(8001, 3)) {
		t.Errorf("#7001 is not told the queue dropped its quarantine:\n%s", c)
	}
}

// A quarantine pull request that lost its arming while it adds no row under
// an open ticket is told on itself, once per loss, and on no closed ticket.
func TestTheSweepTellsAQuarantineThatLostItsArmingUnderNoOpenTicketOnItself(t *testing.T) {
	f, w, out := flakeQuarantined(t)
	f.issues = slices.DeleteFunc(f.issues, func(is Issue) bool { return is.Number == 7001 || is.Number == 7002 })
	f.comments[8001] = []Comment{}
	pr := f.pulls[8001]
	pr.AutoMerge = nil
	f.pulls[8001] = pr
	f.history[8001] = append(f.history[8001], AutoMergeEvent{Kind: AddedToQueue, Actor: selfLogin}, AutoMergeEvent{Kind: RemovedFromQueue, Reason: "merge conflict"})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment"}) {
		t.Fatalf("writes = %v, want one comment, on the pull request itself", got)
	}
	c := f.write("comment #8001\n")
	if !strings.Contains(c, unarmedMarker(8001, len(f.history[8001]))) || !strings.Contains(c, "adds no row under an open ticket") || !strings.Contains(c, "close it") {
		t.Errorf("the pull request is not told it lost its arming under no open ticket:\n%s", c)
	}
	if !strings.Contains(out.String(), "it adds no row under an open ticket: told the pull request") {
		t.Errorf("the sweep does not say it told the pull request:\n%s", out.String())
	}
	f.writes = nil
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("a second sweep writes %v, want none: the loss is told", f.kinds())
	}
}

// A loss of arming the flake pass already wrote on the tickets is not told
// again by the sweep.
func TestTheSweepDoesNotRepeatALossTheFlakePassTold(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	branch := "main-watch/quarantine-run-45604352729"
	pr := PullRequest{Number: 8001, NodeID: "PR_node", Title: "test(quarantine)", State: "open", HTMLURL: "https://github.com/SocialGouv/iterion/pull/8001", Head: Head{Ref: branch, Repo: &RepoRef{FullName: "SocialGouv/iterion"}}}
	f.pulls[8001], f.byHead[branch] = pr, 8001
	f.history[8001] = []AutoMergeEvent{{Kind: AutoMergeEnabled, Actor: selfLogin}, {Kind: AddedToQueue, Actor: selfLogin}, {Kind: RemovedFromQueue, Reason: "failed checks"}}
	w, _ := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if c := f.write("comment #7001"); !strings.Contains(c, unarmedMarker(8001, 3)) {
		t.Fatalf("the flake pass does not mark the loss it tells:\n%s", c)
	}
	f.mainRuns = []Run{}
	f.writes = nil
	if err := w.Sweep(context.Background()); err != nil || len(f.writes) != 0 {
		t.Fatalf("the sweep: err %v, writes %v", err, f.kinds())
	}
}

// A quarantine pull request whose arming failed and that no later flake pass
// reaches (its run is no longer main's newest) is armed by the sweep: it was
// never armed, so no one's decision is overruled.
func TestTheSweepArmsAQuarantineNeverArmed(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	f.failOnce["auto-merge"] = errors.New("enable auto-merge on #8001: HTTP 502")
	w, _ := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil {
		t.Fatal("the flake pass hides the failed arming")
	}
	f.mainRuns = []Run{}
	f.writes = nil
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"auto-merge"}) {
		t.Fatalf("writes = %v, want the quarantine armed only", got)
	}
}

// A never-armed quarantine pull request whose arming keeps failing fails
// every sweep, naming the pull request, and writes nothing: the red job is
// the signal, as a lasting failure is not told on tickets.
func TestTheSweepFailsWhileItCannotArmAQuarantineNeverArmed(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	f.failAll["auto-merge"] = errors.New("enable auto-merge on #8001: Pull request is in draft state")
	w, _ := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil {
		t.Fatal("the flake pass hides the failed arming")
	}
	f.mainRuns = []Run{}
	for i := 0; i < 2; i++ {
		f.writes = nil
		err := w.Sweep(context.Background())
		if err == nil || !strings.Contains(err.Error(), "arm the quarantine https://github.com/SocialGouv/iterion/pull/8001") {
			t.Fatalf("sweep %d: err = %v, want the failed arming of #8001", i, err)
		}
		if len(f.writes) != 0 {
			t.Fatalf("sweep %d: writes = %v, want none", i, f.kinds())
		}
	}
}

// A pull request from another repository whose branch carries main-watch's
// quarantine prefix is not main-watch's: the sweep neither arms nor tells it.
func TestTheSweepIgnoresAForeignQuarantineBranch(t *testing.T) {
	f := newFixture(t)
	f.mainRuns = []Run{}
	pr := PullRequest{Number: 8009, State: "open", HTMLURL: "https://github.com/SocialGouv/iterion/pull/8009", Head: Head{Ref: "main-watch/quarantine-run-1", Repo: &RepoRef{FullName: "someone/iterion"}}}
	f.pulls[8009] = pr
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes = %v for a fork's pull request", f.kinds())
	}
}

// A pull request whose head repository GitHub reports as null (a deleted
// fork) is not main-watch's either: the sweep skips it without failing.
func TestTheSweepIgnoresAQuarantineBranchOfADeletedFork(t *testing.T) {
	f := newFixture(t)
	f.mainRuns = []Run{}
	f.pulls[8010] = PullRequest{Number: 8010, State: "open", HTMLURL: "https://github.com/SocialGouv/iterion/pull/8010", Head: Head{Ref: quarantinePrefix + "run-2", Repo: nil}}
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes = %v for a deleted fork's pull request", f.kinds())
	}
}

// A sub-issue filing that failed is made by the next pass: every ticket
// main-watch filed ends up under the CI-health epic, once.
func TestAFailedSubIssueFilingIsRetriedByTheNextPass(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	f.failOnce["sub-issue"] = errors.New("POST /repos/SocialGouv/iterion/issues/1410/sub_issues: HTTP 502")
	w, _ := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("pass 1: err = %v, want the failed filing", err)
	}
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	got := slices.Sorted(slices.Values(f.subs[flakeEpic]))
	if !slices.Equal(got, []int64{70010, 70020}) {
		t.Fatalf("sub-issues of #%d = %v, want both tickets once", flakeEpic, got)
	}
}

// A flake pass that keeps failing (here every sub-issue filing: the epic is
// full, or a person moved the ticket under another epic) still lets a green
// rerun close the red episode and its armed revert.
func TestAFlakePassThatKeepsFailingStillClosesTheRedEpisode(t *testing.T) {
	f, w := openedRevert(t)
	quarantine := PullRequest{Number: 8002, State: "closed", HTMLURL: "https://github.com/SocialGouv/iterion/pull/8002"}
	merged := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	quarantine.MergedAt = &merged
	quarantine.Head.Ref = "main-watch/quarantine-run-45604352729"
	f.pulls[8002], f.byHead[quarantine.Head.Ref] = quarantine, 8002
	f.failAll["sub-issue"] = errors.New("POST /repos/SocialGouv/iterion/issues/1410/sub_issues: HTTP 422: Sub issue may only have one parent")
	recorded(t, f, redRaceRun, 2, "success")
	delete(f.jobsOf, fmt.Sprintf("%d/2", redRaceRun)) // redMain's red rerun: this one is green
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil || !strings.Contains(err.Error(), "HTTP 422") {
		t.Fatalf("pass 1: err = %v, want the failed filing reported", err)
	}
	if pr := f.pulls[8001]; pr.State != "closed" {
		t.Fatalf("pass 1: armed revert #8001 is %q on a green main; writes %v", pr.State, f.kinds())
	}
	f.write("close #7000")
	// The red episode is closed: a second pass still reports the failed
	// filing and leaves the closed ticket alone.
	f.writes = nil
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil || !strings.Contains(err.Error(), "HTTP 422") {
		t.Fatalf("pass 2: err = %v, want the failed filing reported", err)
	}
	if slices.ContainsFunc(f.writes, func(w string) bool {
		return strings.HasPrefix(w, "close #7000") || strings.HasPrefix(w, "comment #7000")
	}) {
		t.Fatalf("pass 2 writes on the closed red ticket #7000: %v", f.writes)
	}
}

// A flake in a gating job off the scale set (test-native-exec) is ticketed
// without a row: the nightly witness runs on the scale set, without the
// environment that job exists for.
func TestAFlakeOffTheScaleSetIsTicketedNotQuarantined(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	js, err := f.Jobs(context.Background(), redRaceRun, 1)
	if err != nil {
		t.Fatal(err)
	}
	js = slices.Clone(js)
	for i := range js {
		if js[i].Name == "race-shard (2)" {
			js[i].Name = "test-native-exec"
		}
	}
	f.jobsOf[fmt.Sprintf("%d/1", redRaceRun)] = js
	w, _ := newWatcher(t, f, &recordingGit{})
	w.ValidateQuarantine = func([]byte) error { return nil }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	commit := f.write("commit")
	if strings.Contains(commit, "TestSandboxRelay_ABulkyStepStillDeliversItsTokenCounts") {
		t.Errorf("a test-native-exec flake got a quarantine row:\n%s", commit)
	}
	if !strings.Contains(commit, "TestProdWatch_SentryAnOversizedPageFloodsNoChannel\t#7001\n") {
		t.Errorf("the scale-set flake lost its row:\n%s", commit)
	}
	if c := f.write("comment #7002"); !strings.Contains(c, "not quarantined: job `test-native-exec` runs off the scale set") {
		t.Errorf("the ticket does not say why there is no row:\n%s", c)
	}
}

// Every write of the GitHub interface is replaced by the dry run: called
// through it, none reaches the client underneath, and each is printed. A
// method added to the interface is a write here until listed as a read, so a
// write without its dry-run twin fails.
func TestTheDryRunReplacesEveryWrite(t *testing.T) {
	reads := map[string]bool{
		"Run": true, "Attempt": true, "Jobs": true, "JobLog": true, "MainRuns": true, "Compare": true, "MergeBase": true,
		"PullRequest": true, "OpenIssues": true, "Comments": true, "MainSHA": true, "File": true,
		"BranchExists": true, "PullRequestFrom": true, "OpenPullRequests": true, "AutoMergeHistory": true, "Reopenings": true, "SubIssues": true,
	}
	f := newFixture(t)
	out := &bytes.Buffer{}
	d := reflect.ValueOf(newDryRun(f, out))
	iface := reflect.TypeFor[GitHub]()
	writes := 0
	for i := range iface.NumMethod() {
		m := iface.Method(i)
		if reads[m.Name] {
			continue
		}
		writes++
		fn := d.MethodByName(m.Name)
		args := make([]reflect.Value, fn.Type().NumIn())
		for j := range args {
			args[j] = reflect.Zero(fn.Type().In(j))
		}
		args[0] = reflect.ValueOf(context.Background())
		before := out.Len()
		res := fn.Call(args)
		if errv := res[len(res)-1]; !errv.IsNil() {
			t.Errorf("dry-run %s: %v", m.Name, errv.Interface())
		}
		if !strings.Contains(out.String()[before:], "DRY RUN — would") {
			t.Errorf("dry-run %s printed nothing", m.Name)
		}
	}
	if len(f.writes) != 0 {
		t.Fatalf("the dry run reached the client: %v", f.kinds())
	}
	if writes == 0 {
		t.Fatal("no write method found on the GitHub interface")
	}
}

// The weight of a run is heavy-gate.sh's predicate: heavy when a
// `race-shard (N)` leg ran, whatever its conclusion; light when every leg
// skipped or none is listed (a light run lists its skipped matrix job once,
// as `race-shard`).
func TestTheRunWeightIsTheHeavyGatePredicate(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		id    int64
		heavy bool
	}{
		{heavyGreenRun, true},
		{45466940149, true},
		{redRaceRun, true}, // two legs failed: they ran
		{lightGreenRun, false},
	} {
		js, err := f.Jobs(context.Background(), tc.id, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got := heavyRan(js); got != tc.heavy {
			t.Errorf("recorded run %d: heavy = %v, want %v", tc.id, got, tc.heavy)
		}
	}
	for name, tc := range map[string]struct {
		jobs  []Job
		heavy bool
	}{
		"every leg skipped":          {[]Job{{Name: "race-shard (0)", Conclusion: "skipped"}, {Name: "race-shard (1)", Conclusion: "skipped"}}, false},
		"the aggregator alone":       {[]Job{{Name: "race", Conclusion: "success"}, {Name: "test-unit (0)", Conclusion: "success"}}, false},
		"a cancelled leg ran":        {[]Job{{Name: "race-shard (0)", Conclusion: "cancelled"}, {Name: "race-shard (1)", Conclusion: "skipped"}}, true},
		"a name that only starts so": {[]Job{{Name: "race-shard-extra (0)", Conclusion: "success"}}, false},
	} {
		if got := heavyRan(tc.jobs); got != tc.heavy {
			t.Errorf("%s: heavy = %v, want %v", name, got, tc.heavy)
		}
	}
}

// A heavy red episode, or one whose ticket predates the weight, is not
// closed by a light green run, which skipped the legs that failed; a heavy
// green run closes it.
func TestALightGreenRunDoesNotCloseAHeavyEpisode(t *testing.T) {
	for name, weight := range map[string]string{"heavy": weightHeavy, "no weight recorded": ""} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			weighedEpisode(t, f, []int{3644}, weight)
			light := lightGreen(t, f)
			f.mainRuns = []Run{light}
			w, out := newWatcher(t, f, &recordingGit{})
			if err := w.HandleRun(context.Background(), lightGreenRun); err != nil {
				t.Fatal(err)
			}
			if len(f.writes) != 0 {
				t.Fatalf("a light green run wrote %v on a heavy episode", f.kinds())
			}
			if !strings.Contains(out.String(), "is green but light") {
				t.Errorf("the refusal is not reported:\n%s", out)
			}
			heavy := recorded(t, f, redRaceRun, 1, "success")
			f.mainRuns = []Run{light, heavy}
			if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
				t.Fatal(err)
			}
			f.write("close #7000")
		})
	}
}

// A light red episode is closed by any green run: every run runs the light
// legs.
func TestALightGreenRunClosesALightEpisode(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3644}, weightLight)
	f.mainRuns = []Run{lightGreen(t, f)}
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), lightGreenRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "close"}) {
		t.Fatalf("writes = %v, want the light episode closed", got)
	}
}

// A heavy run that stays red in a light episode makes it heavy: a light
// green run after it no longer closes the episode.
func TestAHeavyRedInALightEpisodeMakesItHeavy(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3644}, weightLight)
	red := recorded(t, f, redRaceRun, 2, "failure")
	failedJobsAgain(t, f, redRaceRun, 2)
	f.mainRuns = []Run{red}
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, heavyRedMarker) {
		t.Fatalf("the heavy red is not recorded as making the episode heavy:\n%s", c)
	}
	f.writes = nil
	f.mainRuns = []Run{lightGreen(t, f), red}
	if err := w.HandleRun(context.Background(), lightGreenRun); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("a light green run wrote %v on an episode a heavy run kept red", f.kinds())
	}
}

// The revert clock reads a heavy episode from the newest HEAVY run: a newer
// light green run says nothing about the heavy legs, so the clock still
// reverts once the heavy red is four hours old.
func TestTheClockPassesOverALightGreenRunOnAHeavyEpisode(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3688}, weightHeavy)
	redMain(t, f)
	f.mainRuns = []Run{lightGreen(t, f), f.mainRuns[0]}
	git := &recordingGit{}
	w, out := newWatcher(t, f, git)
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(git.reverts, []string{"294110a7b4d4aa276f412b47a15a250e2ae25ec5 main-watch/revert-3688"}) {
		t.Fatalf("reverts = %v behind a newer light green run, want #3688; log:\n%s", git.reverts, out)
	}
}

// A heavy red's suspects start from the last HEAVY green run: a light green
// run in between skipped the legs that fail, so the change that broke them
// may have landed before it.
func TestAHeavyRedsSuspectsStartFromTheLastHeavyGreenRun(t *testing.T) {
	f := newFixture(t)
	red := recorded(t, f, redMongoRun, 2, "failure")
	failedJobsAgain(t, f, redMongoRun, 2)
	var listing struct {
		Runs []Run `json:"workflow_runs"`
	}
	if err := f.load("main-runs.json", &listing); err != nil {
		t.Fatal(err)
	}
	// A light green run between the last heavy green run (#11516) and the red
	// one (#11531), on a commit the comparison from it does not reach #3644.
	light := lightGreen(t, f)
	light.RunNumber, light.HeadSHA = 11520, "1111111111111111111111111111111111111111"
	f.compares[light.HeadSHA+"..."+red.HeadSHA] = []Commit{}
	f.mainRuns = append(listing.Runs, light)
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
		t.Fatal(err)
	}
	is := f.write("issue")
	for _, want := range []string{
		"Merged since the last heavy green run https://github.com/SocialGouv/iterion/actions/runs/45550686629 (commit 8f2068563): #3644",
		`"suspects":[3644],"revertable":true,"weight":"heavy"`,
	} {
		if !strings.Contains(is, want) {
			t.Errorf("the main-red ticket lacks %q:\n%s", want, is)
		}
	}
}

// Several suspects are never ranked: the ticket names them and says no
// revert comes, and a ticket that recorded several as revertable (filed
// before the rule) is refused at the revert step.
func TestSeveralSuspectsAreNeverRevertedByGuess(t *testing.T) {
	t.Run("the ticket", func(t *testing.T) {
		f := newFixture(t)
		recorded(t, f, redRaceRun, 2, "failure")
		failedJobsAgain(t, f, redRaceRun, 2)
		w, _ := newWatcher(t, f, &recordingGit{})
		if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
			t.Fatal(err)
		}
		is := f.write("issue")
		for _, want := range []string{
			`"suspects":[3644,3655,3688],"revertable":false`,
			"main-watch will NOT revert anything: 3 pull requests landed since the last green run (#3644, #3655, #3688)",
		} {
			if !strings.Contains(is, want) {
				t.Errorf("the main-red ticket lacks %q:\n%s", want, is)
			}
		}
	})
	t.Run("the revert step", func(t *testing.T) {
		f := newFixture(t)
		redEpisode(t, f, []int{3644, 3655, 3688})
		redMain(t, f)
		git := &recordingGit{}
		w, _ := newWatcher(t, f, git)
		w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(git.reverts) != 0 {
			t.Fatalf("reverted %v among three suspects", git.reverts)
		}
		if c := f.write("comment #7000"); !strings.Contains(c, "3 pull requests landed since the last green run") || !strings.Contains(c, "<!-- main-watch:revert-refused -->") {
			t.Errorf("refusal:\n%s", c)
		}
	})
}

// A commit of the suspect range that names no pull request (a release, a
// direct push) leaves the blame ambiguous: no revert of the lone suspect
// pull request, on the ticket nor at the revert step.
func TestACommitNamingNoPullRequestBlocksTheRevert(t *testing.T) {
	t.Run("the ticket", func(t *testing.T) {
		f := newFixture(t)
		red := recorded(t, f, redMongoRun, 2, "failure")
		failedJobsAgain(t, f, redMongoRun, 2)
		f.compares["8f2068563d1024dd13c2cecbcd97f0aeb6c98576..."+red.HeadSHA] = []Commit{
			{SHA: "ddb6f4de4000000000000000000000000000000a", Message: "chore: release v7.42.1"},
			{SHA: red.HeadSHA, Message: "feat(models): default z.ai GLM to glm-5.4 (#3644)"},
		}
		w, _ := newWatcher(t, f, &recordingGit{})
		if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
			t.Fatal(err)
		}
		is := f.write("issue")
		for _, want := range []string{
			`"suspects":[3644],"unattributed":["ddb6f4de4"],"revertable":false`,
			"Commits naming no pull request: ddb6f4de4",
			"the range since the last green run holds commit(s) ddb6f4de4, naming no pull request",
		} {
			if !strings.Contains(is, want) {
				t.Errorf("the main-red ticket lacks %q:\n%s", want, is)
			}
		}
	})
	t.Run("the revert step", func(t *testing.T) {
		f := newFixture(t)
		is := redEpisode(t, f, []int{3688})
		is.Body = strings.Replace(is.Body, `"revertable":true`, `"unattributed":["ddb6f4de4"],"revertable":true`, 1)
		f.issues = []Issue{is}
		redMain(t, f)
		git := &recordingGit{}
		w, _ := newWatcher(t, f, git)
		w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(git.reverts) != 0 {
			t.Fatalf("reverted %v beside a commit naming no pull request", git.reverts)
		}
		if c := f.write("comment #7000"); !strings.Contains(c, "ddb6f4de4, naming no pull request") {
			t.Errorf("refusal:\n%s", c)
		}
	})
}

// The judgement of one run (the workflow_run event) ticks the revert clock:
// a red episode four hours old is reverted on the next completed run of
// main, without waiting for the schedule.
func TestJudgingARunTicksTheRevertClock(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	git := &recordingGit{}
	w, out := newWatcher(t, f, git)
	w.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already recorded on #7000") {
		t.Errorf("the run is not judged first:\n%s", out)
	}
	if !slices.Equal(git.reverts, []string{"294110a7b4d4aa276f412b47a15a250e2ae25ec5 main-watch/revert-3688"}) {
		t.Fatalf("reverts = %v after judging a run of a 4 h red episode, want #3688", git.reverts)
	}
}

// fourHoursOn is the clock 4 h after the redEpisode's red run started.
func fourHoursOn() time.Time { return time.Date(2026, 11, 25, 12, 39, 0, 0, time.UTC) }

// mongoRedOn makes redMongoRun's red rerun land on head, with git's range
// from its last heavy green run being commits: the main-red ticket it files
// names the suspects those commits' subjects claim.
func mongoRedOn(t *testing.T, f *fixtureGitHub, head string, commits []Commit) Run {
	t.Helper()
	red := recorded(t, f, redMongoRun, 2, "failure")
	failedJobsAgain(t, f, redMongoRun, 2)
	red.HeadSHA = head
	f.runs[redMongoRun] = red
	f.compares["8f2068563d1024dd13c2cecbcd97f0aeb6c98576..."+head] = commits
	return red
}

// A `(#N)` in a subject is a claim: the revert step reads git's range again
// and reverts the suspect only when the range is exactly its merge commit. A
// direct push naming an older pull request, or a follow-up push naming the
// suspect again, is refused, not reverted.
func TestTheRevertStepRevertsOnlyTheRangesOneMergeCommit(t *testing.T) {
	for name, tc := range map[string]struct {
		head    string
		commits []Commit
		says    string
	}{
		"a direct push naming an older pull request": {
			head:    "abcabcabcabcabcabcabcabcabcabcabcabcabca",
			commits: []Commit{{SHA: "abcabcabcabcabcabcabcabcabcabcabcabcabca", Message: "fix(models): the z.ai fallback the review asked for on (#3644)"}},
			says:    "holds 1 commit(s) (abcabcabc), not exactly #3644's merge commit d49ced5d4",
		},
		"a follow-up push naming the suspect again": {
			head: "cdecdecdecdecdecdecdecdecdecdecdecdecdec",
			commits: []Commit{
				{SHA: "d49ced5d4a1e344c5fff0220f250577f53c41efb", Message: "feat(models): default z.ai GLM to glm-5.4 (#3644)"},
				{SHA: "cdecdecdecdecdecdecdecdecdecdecdecdecdec", Message: "fix(models): restore the fallback order (#3644)"},
			},
			says: "holds 2 commit(s) (d49ced5d4, cdecdecde), not exactly #3644's merge commit d49ced5d4",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			red := mongoRedOn(t, f, tc.head, tc.commits)
			git := &recordingGit{}
			w, _ := newWatcher(t, f, git)
			if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
				t.Fatal(err)
			}
			f.write("issue")
			f.mainRuns = []Run{red}
			f.writes = nil
			w.Now = fourHoursOn
			if err := w.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(git.reverts) != 0 {
				t.Fatalf("reverted %v: the range is not #3644's merge commit alone", git.reverts)
			}
			if c := f.write("comment #7001"); !strings.Contains(c, tc.says) || !strings.Contains(c, "<!-- main-watch:revert-refused -->") {
				t.Errorf("the refusal does not say %q:\n%s", tc.says, c)
			}
		})
	}
}

// A light episode a heavy run kept red is never reverted: its ticket names
// the light failure's suspects, not those of the heavy failure, which reach
// back to the last heavy green run.
func TestAnEpisodeAHeavyRunKeptRedIsNotRevertedOnItsLightBlame(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3688}, weightLight)
	heavyRed := recorded(t, f, redRaceRun, 2, "failure")
	failedJobsAgain(t, f, redRaceRun, 2)
	f.mainRuns = []Run{heavyRed}
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	f.writes = nil
	f.mainRuns = []Run{lightGreen(t, f), heavyRed}
	w.Now = fourHoursOn
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(git.reverts) != 0 {
		t.Fatalf("reverted %v on the light blame of an episode a heavy run kept red", git.reverts)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "a heavy run stayed red in this light episode") {
		t.Errorf("the refusal does not say why:\n%s", c)
	}
}

// dispatchedGreen is a green heavy workflow_dispatch run of main, started an
// hour after the red rerun of redMain, under id.
func dispatchedGreen(t *testing.T, f *fixtureGitHub, red Run, id int64) Run {
	t.Helper()
	d := red
	d.ID, d.Attempt, d.Conclusion = id, 1, "success"
	d.Event, d.RunNumber, d.CreatedAt = "workflow_dispatch", red.RunNumber+1, red.CreatedAt.Add(time.Hour)
	f.runs[id] = d
	heavy, err := f.Jobs(context.Background(), heavyGreenRun, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.jobsOf[fmt.Sprintf("%d/1", id)] = heavy
	return d
}

// heavy-gate.sh counts a green workflow_dispatch run of main as a green heavy
// run, so main-watch reads one as a green verdict: it closes a heavy episode
// the clock would otherwise revert, behind a newer light green run. A
// dispatch run is never judged itself: newer than main's red push run, it
// does not stop its rerun.
func TestAGreenDispatchRunIsAGreenVerdict(t *testing.T) {
	t.Run("it closes a heavy episode", func(t *testing.T) {
		f := newFixture(t)
		weighedEpisode(t, f, []int{3688}, weightHeavy)
		redMain(t, f)
		red := f.mainRuns[0]
		f.mainRuns = []Run{lightGreen(t, f), dispatchedGreen(t, f, red, 999), red}
		git := &recordingGit{}
		w, _ := newWatcher(t, f, git)
		w.Now = fourHoursOn
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(git.reverts) != 0 {
			t.Fatalf("reverted %v behind a green heavy dispatch run", git.reverts)
		}
		f.write("close #7000")
	})
	t.Run("it is never judged", func(t *testing.T) {
		// A green rerun of a red dispatch run, main's newest run: judged, it
		// would be a flake pass. The sweep judges main's newest push run.
		f := newFixture(t)
		red := recorded(t, f, redRaceRun, 1, "failure")
		d := dispatchedGreen(t, f, red, 999)
		first := d
		first.Conclusion = "failure"
		f.attempts["999/1"] = first
		jobs, err := f.Jobs(context.Background(), redRaceRun, 1)
		if err != nil {
			t.Fatal(err)
		}
		f.jobsOf["999/1"] = jobs
		d.Attempt = 2
		f.runs[999] = d
		f.mainRuns = []Run{d, red}
		w, _ := newWatcher(t, f, &recordingGit{})
		w.ValidateQuarantine = func([]byte) error { return nil }
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := f.kinds(); !slices.Equal(got, []string{"rerun"}) {
			t.Fatalf("writes = %v, want main's push run rerun and the dispatch run left alone", got)
		}
		f.write(fmt.Sprintf("rerun %d", redRaceRun))
	})
	t.Run("its red is no verdict", func(t *testing.T) {
		// A red dispatch run newer than a green heavy dispatch run: the green
		// one is the episode's verdict, and the episode closes.
		f := newFixture(t)
		weighedEpisode(t, f, []int{3688}, weightHeavy)
		redMain(t, f)
		red := f.mainRuns[0]
		green := dispatchedGreen(t, f, red, 998)
		d := dispatchedGreen(t, f, green, 999)
		d.Conclusion = "failure"
		f.runs[999] = d
		f.mainRuns = []Run{d, green, red}
		git := &recordingGit{}
		w, _ := newWatcher(t, f, git)
		w.Now = fourHoursOn
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(git.reverts) != 0 {
			t.Fatalf("reverted %v on a red dispatch run newer than a green one", git.reverts)
		}
		f.write("close #7000")
	})
}

// A sweep whose judgement of main's newest run fails still ticks the revert
// clock: the judgement and the clock are independent.
func TestAFailedJudgementInTheSweepStillTicksTheClock(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	bad := f.mainRuns[0]
	bad.ID, bad.RunNumber = 998, bad.RunNumber+1 // attempt 2 red: its jobs are no fixture, its judgement fails
	f.runs[998] = bad
	f.mainRuns = []Run{bad, f.mainRuns[0]}
	git := &recordingGit{}
	w, out := newWatcher(t, f, git)
	w.Now = fourHoursOn
	if err := w.Sweep(context.Background()); err == nil {
		t.Fatal("the sweep hides the failed judgement")
	}
	if !slices.Equal(git.reverts, []string{"294110a7b4d4aa276f412b47a15a250e2ae25ec5 main-watch/revert-3688"}) {
		t.Fatalf("reverts = %v after a failed judgement, want the clock to revert #3688; log:\n%s", git.reverts, out)
	}
}

// The clock passes over a run whose jobs cannot be read, saying so, and reads
// the next one rather than stopping.
func TestTheClockPassesOverARunItCannotWeigh(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	unweighable := f.mainRuns[0]
	unweighable.ID, unweighable.RunNumber, unweighable.Attempt = 997, unweighable.RunNumber+1, 1 // no jobs fixture
	f.runs[997] = unweighable
	f.mainRuns = []Run{unweighable, f.mainRuns[0]}
	git := &recordingGit{}
	w, out := newWatcher(t, f, git)
	w.Now = fourHoursOn
	_ = w.Sweep(context.Background())
	if !slices.Equal(git.reverts, []string{"294110a7b4d4aa276f412b47a15a250e2ae25ec5 main-watch/revert-3688"}) {
		t.Fatalf("reverts = %v, want #3688 read past the unweighable run; log:\n%s", git.reverts, out)
	}
	if !strings.Contains(out.String(), "run 997 passed over: weigh run 997") {
		t.Errorf("the pass-over is not said:\n%s", out)
	}
}

// unprovenGreen is a green rerun (attempt 2) of a heavy run under id, whose
// rerun skipped `race-shard (2)`, which attempt 1 failed: green, but no green
// verdict.
func unprovenGreen(t *testing.T, f *fixtureGitHub, id int64, number int, head string) Run {
	t.Helper()
	r := recorded(t, f, redRaceRun, 2, "success")
	r.ID, r.RunNumber, r.HeadSHA = id, number, head
	f.runs[id] = r
	first := r
	first.Attempt, first.Conclusion = 1, "failure"
	f.attempts[fmt.Sprintf("%d/1", id)] = first
	jobs, err := f.Jobs(context.Background(), redRaceRun, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.jobsOf[fmt.Sprintf("%d/1", id)] = jobs
	rerunWithout(t, f, id, 2, "race-shard (2)", "skipped")
	return r
}

// A green run whose rerun left a failed job unproven is no green verdict for
// the suspect range: a heavy red's suspects start from the last proven heavy
// green run behind it.
func TestAnUnprovenGreenRunDoesNotStartTheSuspectRange(t *testing.T) {
	f := newFixture(t)
	red := recorded(t, f, redMongoRun, 2, "failure")
	failedJobsAgain(t, f, redMongoRun, 2)
	var listing struct {
		Runs []Run `json:"workflow_runs"`
	}
	if err := f.load("main-runs.json", &listing); err != nil {
		t.Fatal(err)
	}
	unproven := unprovenGreen(t, f, 555, 11520, "2222222222222222222222222222222222222222")
	f.compares[unproven.HeadSHA+"..."+red.HeadSHA] = []Commit{}
	f.mainRuns = append(listing.Runs, unproven)
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redMongoRun); err != nil {
		t.Fatal(err)
	}
	if is := f.write("issue"); !strings.Contains(is, "Merged since the last heavy green run https://github.com/SocialGouv/iterion/actions/runs/45550686629 (commit 8f2068563): #3644") {
		t.Errorf("the suspects do not start from the last proven heavy green run:\n%s", is)
	}
}

// Nor is it the episode's verdict: the clock reads past it to the red run
// and reverts once the episode is four hours old.
func TestTheClockReadsPastAnUnprovenGreenRun(t *testing.T) {
	f := newFixture(t)
	redEpisode(t, f, []int{3688})
	redMain(t, f)
	red := f.mainRuns[0]
	f.mainRuns = []Run{unprovenGreen(t, f, 556, red.RunNumber+1, "3333333333333333333333333333333333333333"), red}
	git := &recordingGit{}
	w, out := newWatcher(t, f, git)
	w.Now = fourHoursOn
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(git.reverts, []string{"294110a7b4d4aa276f412b47a15a250e2ae25ec5 main-watch/revert-3688"}) {
		t.Fatalf("reverts = %v behind an unproven green run, want #3688; log:\n%s", git.reverts, out)
	}
}

// The revert step refuses an unproven episode with its own reason, not the
// generic one.
func TestTheRevertStepSaysWhyAnUnprovenEpisodeIsNotReverted(t *testing.T) {
	f := newFixture(t)
	is := redEpisode(t, f, []int{3688})
	is.Body = strings.Replace(is.Body, `"revertable":true`, `"revertable":false,"unproven":true`, 1)
	f.issues = []Issue{is}
	redMain(t, f)
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = fourHoursOn
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(git.reverts) != 0 {
		t.Fatalf("reverted %v on an unproven episode", git.reverts)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, unprovenBlame) {
		t.Errorf("the refusal does not give the unproven reason:\n%s", c)
	}
}

// A green rerun that came back light, skipping the heavy legs attempt 1
// failed, files a HEAVY episode: its failures are attempt 1's, which ran the
// heavy layer, so only a heavy green run closes it.
func TestAnUnprovenTicketIsWeighedByTheAttemptThatFailed(t *testing.T) {
	f := newFixture(t)
	recorded(t, f, redRaceRun, 2, "success")
	rerunWithout(t, f, redRaceRun, 2, "race-shard (2)", "")
	skippedMatrix(f, redRaceRun, 2, "race-shard")
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if is := f.write("issue"); !strings.Contains(is, `"weight":"heavy"`) || !strings.Contains(is, "Merged since the last heavy green run") {
		t.Errorf("the ticket of a light rerun of heavy failures is not heavy:\n%s", is)
	}
}

// A ticket that records no weight predates main-watch weighing runs: its
// suspects may start from a light green run, short of a heavy red's range,
// so it gets no revert proposal.
func TestAWeightlessTicketGetsNoRevertProposal(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3688}, "")
	redMain(t, f)
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = fourHoursOn
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(git.reverts) != 0 {
		t.Fatalf("proposed %v on a weightless ticket", git.reverts)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "this ticket records no weight") || !strings.Contains(c, "<!-- main-watch:revert-refused -->") {
		t.Errorf("the refusal does not say why:\n%s", c)
	}
}

// failingJobs fails the jobs listing of one run for its first fails reads,
// as GitHub's API does transiently.
type failingJobs struct {
	*fixtureGitHub
	id    int64
	fails int
}

func (g *failingJobs) Jobs(ctx context.Context, id int64, n int) ([]Job, error) {
	if id == g.id && g.fails > 0 {
		g.fails--
		return nil, fmt.Errorf("GET /actions/runs/%d/attempts/%d/jobs: HTTP 502", id, n)
	}
	return g.fixtureGitHub.Jobs(ctx, id, n)
}

// A GREEN run whose weight or proof the clock cannot read stops the clock for
// this pass: passing over it would read an older red as main's state while
// main may be green.
func TestAGreenRunTheClockCannotReadStopsTheClock(t *testing.T) {
	for name, attempt := range map[string]int{"its weight": 1, "its proof": 2} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			redEpisode(t, f, []int{3688})
			redMain(t, f)
			red := f.mainRuns[0]
			g := red
			g.ID, g.RunNumber, g.Attempt, g.Conclusion = 996, red.RunNumber+1, attempt, "success"
			g.CreatedAt = red.CreatedAt.Add(time.Hour)
			f.runs[996] = g
			first := g
			first.Attempt, first.Conclusion = 1, "failure"
			f.attempts["996/1"] = first
			heavy, err := f.Jobs(context.Background(), heavyGreenRun, 1)
			if err != nil {
				t.Fatal(err)
			}
			f.jobsOf["996/1"], f.jobsOf["996/2"] = heavy, heavy
			f.mainRuns = []Run{g, red}
			gh := &failingJobs{fixtureGitHub: f, id: 996, fails: 2} // the judgement's read, then the clock's
			git := &recordingGit{}
			w, out := newWatcher(t, gh, git)
			w.Now = fourHoursOn
			if err := w.Sweep(context.Background()); err == nil || !strings.Contains(err.Error(), "the clock stops this pass: green run 996") {
				t.Fatalf("sweep err = %v, want the clock stopped on green run 996; log:\n%s", err, out)
			}
			if len(git.reverts) != 0 {
				t.Fatalf("proposed %v behind a green run the clock could not read", git.reverts)
			}
		})
	}
}

// A heavy run that stays red in a light episode upgrades it even when the
// comment carrying the upgrade marker fails to post: the clock reads the
// heavy red verdict itself and refuses the proposal.
func TestAnUpgradeWhoseMarkerFailedStillRefusesTheProposal(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3688}, weightLight)
	heavyRed := recorded(t, f, redRaceRun, 2, "failure")
	failedJobsAgain(t, f, redRaceRun, 2)
	f.mainRuns = []Run{heavyRed}
	f.failOnce["comment #7000"] = errors.New("POST /repos/SocialGouv/iterion/issues/7000/comments: HTTP 502")
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = fourHoursOn
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil {
		t.Fatal("the judgement hides the failed upgrade comment")
	}
	if len(git.reverts) != 0 {
		t.Fatalf("proposed %v on the light blame of an episode a heavy run kept red", git.reverts)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, upgradedBlame) {
		t.Errorf("the refusal does not give the upgrade reason:\n%s", c)
	}
}

// green()'s own guard: a run whose attempt 1 was cancelled (not red, so the
// flake route never sees it) and whose green rerun skipped `race-shard (2)`,
// which attempt 1 did not pass, does not close the episode.
func TestAGreenRerunOfACancelledAttemptThatSkippedAJobKeepsTheEpisodeOpen(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3644}, weightHeavy)
	r := recorded(t, f, redRaceRun, 2, "success")
	first := r
	first.Attempt, first.Conclusion = 1, "cancelled"
	f.attempts[fmt.Sprintf("%d/1", redRaceRun)] = first
	rerunWithout(t, f, redRaceRun, 2, "race-shard (2)", "skipped")
	r.CreatedAt = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	f.runs[redRaceRun] = r
	f.mainRuns = []Run{r}
	w, out := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.kinds(), "close") {
		t.Fatalf("closed the episode on a green rerun that left race-shard (2) unrun: writes %v", f.kinds())
	}
	if !strings.Contains(out.String(), "which attempt 1 did not pass either (failed, timed out or cancelled): main is not known green") {
		t.Errorf("the guard does not say why:\n%s", out)
	}
}

// The upgrade comment on an episode whose revert step already ran does not
// say no revert comes: the proposal it opened stands for a person.
func TestTheUpgradeCommentAfterAProposalSaysItStands(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3688}, weightLight)
	f.comments[7000] = []Comment{ownComment("Opened https://github.com/SocialGouv/iterion/pull/8001, a revert proposal of #3688.\n" + revertOpenedMarker(8001))}
	f.pulls[8001] = PullRequest{Number: 8001, State: "open", HTMLURL: "https://github.com/SocialGouv/iterion/pull/8001", Head: Head{Ref: "main-watch/revert-3688"}}
	heavyRed := recorded(t, f, redRaceRun, 2, "failure")
	failedJobsAgain(t, f, redRaceRun, 2)
	f.mainRuns = []Run{heavyRed}
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	c := f.write("comment #7000")
	if strings.Contains(c, "proposes no revert") || strings.Contains(c, "proposed no revert") || !strings.Contains(c, "A revert proposal of this ticket's light suspect already exists, #8001, which main-watch opened, and main-watch opens no other") {
		t.Errorf("the upgrade comment misstates the open proposal:\n%s", c)
	}
}

// lightRedRerun is a light run of main that stayed red on its rerun (attempt
// 2), under id and number: the recorded light green run with a `test-unit`
// leg failed on both attempts.
func lightRedRerun(t *testing.T, f *fixtureGitHub, id int64, number int) Run {
	t.Helper()
	r := recorded(t, f, lightGreenRun, 2, "failure")
	r.ID, r.RunNumber = id, number
	f.runs[id] = r
	jobs, err := f.Jobs(context.Background(), lightGreenRun, 1)
	if err != nil {
		t.Fatal(err)
	}
	failed := slices.Clone(jobs)
	at := slices.IndexFunc(failed, func(j Job) bool { return strings.HasPrefix(j.Name, "test-unit") })
	if at < 0 {
		t.Fatal("the recorded light run has no test-unit job")
	}
	failed[at].Conclusion = "failure"
	f.jobsOf[fmt.Sprintf("%d/1", id)] = failed
	f.jobsOf[fmt.Sprintf("%d/2", id)] = failed
	return r
}

// heavyRedRerun restates redRaceRun as a heavy run of main that stayed red on
// its rerun.
func heavyRedRerun(t *testing.T, f *fixtureGitHub) Run {
	t.Helper()
	r := recorded(t, f, redRaceRun, 2, "failure")
	failedJobsAgain(t, f, redRaceRun, 2)
	return r
}

// The upgrade comment of a light episode whose revert step has not run says
// no revert comes, and names no proposal.
func TestTheUpgradeCommentBeforeTheRevertStepSaysNoneComes(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3644}, weightLight)
	f.mainRuns = []Run{heavyRedRerun(t, f)}
	w, _ := newWatcher(t, f, &recordingGit{})
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	c := f.write("comment #7000")
	if !strings.Contains(c, "main-watch proposes no revert for this episode: "+heavySuspects+".") || strings.Contains(c, "already") {
		t.Errorf("the upgrade comment before the revert step misstates it:\n%s", c)
	}
}

// The upgrade comment of a light episode whose revert step refused says no
// proposal exists: the refusal marker is no opened one.
func TestTheUpgradeCommentAfterARefusalSaysNoProposalExists(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3644, 3655, 3688}, weightLight)
	lr := lightRedRerun(t, f, 4242, 99990)
	f.mainRuns = []Run{lr}
	f.comments[7000] = []Comment{ownComment(runMarker(lr))}
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = fourHoursOn
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, revertRefusedMarker) || len(git.reverts) != 0 {
		t.Fatalf("want the revert step refused (3 suspects), got reverts %v:\n%s", git.reverts, c)
	}
	f.writes = nil
	heavy := heavyRedRerun(t, f)
	heavy.RunNumber = 99991
	f.runs[redRaceRun] = heavy
	f.mainRuns = []Run{heavy, lr}
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	c := f.write("comment #7000")
	if !strings.Contains(c, "The revert step already ran and proposed no revert, and main-watch proposes none for this episode") || strings.Contains(c, "already opened") {
		t.Errorf("the upgrade comment after a refusal misstates it:\n%s", c)
	}
}

// A proposal opened by a pass whose record failed, then a heavy red before
// the next pass: the upgrade comment names the open proposal, and the clock
// records it instead of refusing beside it.
func TestAnUpgradeAfterAFailedRecordNamesAndRecordsTheOpenProposal(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3688}, weightLight)
	lr := lightRedRerun(t, f, 4242, 99990)
	f.mainRuns = []Run{lr}
	f.comments[7000] = []Comment{ownComment(runMarker(lr))}
	f.failOnce["comment #7000"] = errors.New("POST /repos/SocialGouv/iterion/issues/7000/comments: HTTP 502")
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = fourHoursOn
	if err := w.Sweep(context.Background()); err == nil {
		t.Fatal("the sweep hides the failed record")
	}
	if pr := f.pulls[8001]; pr.State != "open" || len(git.reverts) != 1 {
		t.Fatalf("want proposal #8001 open and unrecorded, got state %q, reverts %v", pr.State, git.reverts)
	}
	f.writes = nil
	heavy := heavyRedRerun(t, f)
	heavy.RunNumber = 99991
	f.runs[redRaceRun] = heavy
	f.mainRuns = []Run{heavy, lr}
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	var upgrade, refusal, record string
	for _, c := range f.comments[7000] {
		switch {
		case strings.Contains(c.Body, heavyRedMarker):
			upgrade = c.Body
		case strings.Contains(c.Body, revertRefusedMarker):
			refusal = c.Body
		case strings.Contains(c.Body, revertOpenedMarker(8001)):
			record = c.Body
		}
	}
	if !strings.Contains(upgrade, "A revert proposal of this ticket's light suspect already exists, #8001, which main-watch opened, and main-watch opens no other") {
		t.Errorf("the upgrade comment does not name the open proposal:\n%s", upgrade)
	}
	if refusal != "" || record == "" {
		t.Errorf("the clock refused beside the open proposal #8001 instead of recording it:\nrefusal:\n%s\nrecord:\n%s", refusal, record)
	}
	if len(git.reverts) != 1 {
		t.Fatalf("reverts = %v, want the first one only", git.reverts)
	}
}

// A heavy run that stayed red in a light episode makes it heavy even when
// the marker's comment failed to post and a newer light run is main's newest:
// a light red does not bring the proposal back, a light green does not close
// the episode. A heavy run whose green rerun left a failed job unproven counts
// as one that stayed red; it is no verdict either, so the clock, which reads a
// heavy episode from its newest heavy verdict, finds none and waits.
func TestAHeavyRedWhoseMarkerFailedStillWeighsBehindANewerLightRun(t *testing.T) {
	for name, tc := range map[string]struct {
		heavyRed func(t *testing.T, f *fixtureGitHub) Run
		refuses  bool
	}{
		"rerun red": {heavyRed: heavyRedRerun, refuses: true},
		"green rerun, failure unproven": {heavyRed: func(t *testing.T, f *fixtureGitHub) Run {
			return unprovenGreen(t, f, 557, 11552, "4444444444444444444444444444444444444444")
		}},
	} {
		heavyRed := tc.heavyRed
		t.Run(name+", newer light red", func(t *testing.T) {
			f := newFixture(t)
			weighedEpisode(t, f, []int{3688}, weightLight)
			heavy := heavyRed(t, f)
			f.mainRuns = []Run{heavy}
			f.failOnce["comment #7000"] = errors.New("POST /repos/SocialGouv/iterion/issues/7000/comments: HTTP 502")
			git := &recordingGit{}
			w, out := newWatcher(t, f, git)
			if err := w.HandleRun(context.Background(), heavy.ID); err == nil {
				t.Fatal("the judgement hides the failed upgrade comment")
			}
			lr := lightRedRerun(t, f, 4242, 99992)
			f.mainRuns = []Run{lr, heavy}
			f.comments[7000] = append(f.comments[7000], ownComment(runMarker(lr)))
			w.Now = fourHoursOn
			if err := w.HandleRun(context.Background(), lr.ID); err != nil {
				t.Fatal(err)
			}
			if len(git.reverts) != 0 {
				t.Fatalf("proposed %v on the light blame of an episode a heavy run kept red; log:\n%s", git.reverts, out)
			}
			if !tc.refuses {
				if !strings.Contains(out.String(), "no heavy run of .github/workflows/tests.yml on main completed green or red") {
					t.Errorf("the clock does not wait for a heavy verdict:\n%s", out)
				}
				return
			}
			if c := f.write("comment #7000"); !strings.Contains(c, upgradedBlame) {
				t.Errorf("the refusal does not give the upgrade reason:\n%s", c)
			}
		})
		t.Run(name+", newer light green", func(t *testing.T) {
			f := newFixture(t)
			weighedEpisode(t, f, []int{3688}, weightLight)
			heavy := heavyRed(t, f)
			f.mainRuns = []Run{heavy}
			f.failOnce["comment #7000"] = errors.New("POST /repos/SocialGouv/iterion/issues/7000/comments: HTTP 502")
			w, out := newWatcher(t, f, &recordingGit{})
			if err := w.HandleRun(context.Background(), heavy.ID); err == nil {
				t.Fatal("the judgement hides the failed upgrade comment")
			}
			f.writes = nil
			f.mainRuns = []Run{lightGreen(t, f), heavy}
			if err := w.HandleRun(context.Background(), lightGreenRun); err != nil {
				t.Fatal(err)
			}
			if len(f.writes) != 0 {
				t.Fatalf("a light green run wrote %v on an episode a heavy run kept red; log:\n%s", f.kinds(), out)
			}
		})
	}
}

// Only a confirmed heavy red of the episode makes a light episode heavy: a
// heavy run red on its first attempt only (never rerun because a newer run of
// main exists), one whose first attempt was cancelled, one whose rerun passed
// every failed job (a flake), and a heavy red older than the ticket's red run
// do not, and the proposal of the light suspect stands.
func TestOnlyAConfirmedHeavyRedOfTheEpisodeUpgradesALightEpisode(t *testing.T) {
	for name, heavy := range map[string]func(t *testing.T, f *fixtureGitHub) Run{
		"red on attempt 1 only": func(t *testing.T, f *fixtureGitHub) Run {
			return recorded(t, f, redRaceRun, 1, "failure")
		},
		"attempt 1 cancelled, green rerun skipped a job": func(t *testing.T, f *fixtureGitHub) Run {
			r := recorded(t, f, redRaceRun, 2, "success")
			first := r
			first.Attempt, first.Conclusion = 1, "cancelled"
			f.attempts[fmt.Sprintf("%d/1", redRaceRun)] = first
			rerunWithout(t, f, redRaceRun, 2, "race-shard (2)", "skipped")
			return r
		},
		"a flake, its rerun passed every failed job": func(t *testing.T, f *fixtureGitHub) Run {
			return recorded(t, f, redRaceRun, 2, "success")
		},
		"rerun red, before the ticket's red run": func(t *testing.T, f *fixtureGitHub) Run {
			r := recorded(t, f, red3675Run, 2, "failure")
			failedJobsAgain(t, f, red3675Run, 2)
			return r
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			weighedEpisode(t, f, []int{3688}, weightLight)
			lr := lightRedRerun(t, f, 4242, 99990)
			f.mainRuns = []Run{lr, heavy(t, f)}
			f.comments[7000] = []Comment{ownComment(runMarker(lr))}
			git := &recordingGit{}
			w, out := newWatcher(t, f, git)
			w.Now = fourHoursOn
			if err := w.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(git.reverts, []string{"294110a7b4d4aa276f412b47a15a250e2ae25ec5 main-watch/revert-3688"}) {
				t.Fatalf("reverts = %v, want the light suspect #3688 proposed; log:\n%s", git.reverts, out)
			}
			for _, c := range f.comments[7000] {
				if strings.Contains(c.Body, upgradedBlame) || strings.Contains(c.Body, heavyRedMarker) {
					t.Errorf("an unconfirmed heavy red upgraded the episode:\n%s", c.Body)
				}
			}
		})
	}
}

// A proposal a person armed, then disarmed, is told main-watch never arms
// one, not that it does not arm it again.
func TestALostArmingOfAProposalSaysMainWatchNeverArmsOne(t *testing.T) {
	f, w := openedRevert(t)
	f.history[8001] = []AutoMergeEvent{{Kind: AutoMergeEnabled, Actor: "devthejo"}, {Kind: AutoMergeDisabled, Actor: "devthejo"}}
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "main-watch never arms a revert proposal: merge it, arm it again, or close it.") || strings.Contains(c, "does not arm it again") {
		t.Errorf("the ticket is told main-watch would arm the proposal again:\n%s", c)
	}
}

// orphanProposal is an open revert proposal of #3688 no ticket claims.
func orphanProposal(f *fixtureGitHub) {
	f.pulls[8001] = PullRequest{Number: 8001, State: "open", HTMLURL: "https://github.com/SocialGouv/iterion/pull/8001", Head: Head{Ref: "main-watch/revert-3688", Repo: &RepoRef{FullName: "SocialGouv/iterion"}}}
	f.byHead["main-watch/revert-3688"] = 8001
}

// reopenedProposal is the open revert proposal #8001 of #3688 that
// main-watch closed on the green run of an earlier ticket, #6990, and a
// person reopened.
func reopenedProposal(f *fixtureGitHub) {
	orphanProposal(f)
	f.comments[8001] = []Comment{ownComment("main is green again without this revert. main-watch closes it. " + reopenStays + "\n" + revertClosedMarker(6990))}
}

// A proposal main-watch closed for an earlier ticket and a person reopened is
// theirs: a later ticket of the same single suspect never records it as its
// own — its revert step refuses, naming it, or with its own reason; its
// upgrade comment names no proposal — and that ticket's green run leaves it
// open.
func TestAReopenedProposalIsNotALaterEpisodes(t *testing.T) {
	t.Run("revertable ticket", func(t *testing.T) {
		f := newFixture(t)
		weighedEpisode(t, f, []int{3688}, weightHeavy)
		reopenedProposal(f)
		redMain(t, f)
		git := &recordingGit{}
		w, _ := newWatcher(t, f, git)
		w.Now = fourHoursOn
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		c := f.write("comment #7000")
		if !strings.Contains(c, revertRefusedMarker) || !strings.Contains(c, "the earlier revert of #3688, https://github.com/SocialGouv/iterion/pull/8001, is open and carries main-watch's closing marker of a ticket's green run: it is a person's, and main-watch opens no other.") || strings.Contains(c, revertOpenedMarker(8001)) {
			t.Errorf("the ticket does not refuse naming the reopened proposal:\n%s", c)
		}
		if len(git.reverts) != 0 {
			t.Fatalf("reverts = %v", git.reverts)
		}
		f.writes = nil
		f.mainRuns = []Run{recorded(t, f, redRaceRun, 1, "success")}
		if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
			t.Fatal(err)
		}
		if f.pulls[8001].State != "open" || slices.Contains(f.kinds(), "close-pr") {
			t.Fatalf("the later ticket's green closed the reopened #8001: writes %v", f.kinds())
		}
		if c := f.write("comment #7000"); !strings.Contains(c, "The revert https://github.com/SocialGouv/iterion/pull/8001, which main-watch marked closed for another ticket, is open: it stays open for a person.") {
			t.Errorf("the closing comment does not say the reopened proposal stays open:\n%s", c)
		}
	})
	t.Run("ticket not revertable", func(t *testing.T) {
		f := newFixture(t)
		is := weighedEpisode(t, f, []int{3688}, weightHeavy)
		is.Body = strings.Replace(is.Body, `"revertable":true`, `"unattributed":["abcdef012"],"revertable":false`, 1)
		f.issues = []Issue{is}
		reopenedProposal(f)
		redMain(t, f)
		w, _ := newWatcher(t, f, &recordingGit{})
		w.Now = fourHoursOn
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if c := f.write("comment #7000"); !strings.Contains(c, revertRefusedMarker) || strings.Contains(c, revertOpenedMarker(8001)) || strings.Contains(c, "only suspect") {
			t.Errorf("the ticket records the reopened proposal as its own:\n%s", c)
		}
	})
	t.Run("upgrade comment", func(t *testing.T) {
		f := newFixture(t)
		weighedEpisode(t, f, []int{3688}, weightLight)
		reopenedProposal(f)
		f.mainRuns = []Run{heavyRedRerun(t, f)}
		w, _ := newWatcher(t, f, &recordingGit{})
		if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
			t.Fatal(err)
		}
		if c := f.write("comment #7000"); !strings.Contains(c, "main-watch proposes no revert for this episode") || strings.Contains(c, "#8001") {
			t.Errorf("the upgrade comment names the reopened proposal:\n%s", c)
		}
	})
}

// The closing comment, which carries the closed marker, is posted before the
// close: a comment that fails leaves the proposal open and unmarked, and the
// next pass comments and closes it.
func TestAProposalIsClosedOnlyAfterItsClosedMarkerIsPosted(t *testing.T) {
	f, w := openedRevert(t)
	f.mainRuns = []Run{recorded(t, f, redRaceRun, 1, "success")}
	f.failOnce["comment #8001"] = errors.New("POST /repos/SocialGouv/iterion/issues/8001/comments: HTTP 502")
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil {
		t.Fatal("the pass hides the failed closing comment")
	}
	if f.pulls[8001].State != "open" {
		t.Fatalf("#8001 was closed without its closed marker: writes %v", f.kinds())
	}
	f.writes = nil
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "close-pr", "comment", "close"}) {
		t.Fatalf("writes = %v, want the marker posted, the proposal closed, then the ticket", got)
	}
	if c := f.write("comment #8001"); !strings.Contains(c, revertClosedMarker(7000)) || !strings.Contains(c, reopenStays) {
		t.Errorf("the closing comment carries no closed marker:\n%s", c)
	}
}

// A close that fails after its comment is finished by the next pass: the
// marker it finds is this ticket's, so the proposal is closed without a second
// comment, not left open as a person's reopen.
func TestAProposalWhoseCloseFailedIsClosedByTheNextPass(t *testing.T) {
	f, w := openedRevert(t)
	f.mainRuns = []Run{recorded(t, f, redRaceRun, 1, "success")}
	f.failOnce["close-pr"] = errors.New("PATCH /repos/SocialGouv/iterion/pulls/8001: HTTP 502")
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil {
		t.Fatal("the pass hides the failed close")
	}
	f.writes = nil
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"close-pr", "comment", "close"}) {
		t.Fatalf("writes = %v, want #8001 closed without a second comment, then the ticket", got)
	}
	if len(f.comments[8001]) != 1 {
		t.Errorf("#8001 has %d comments, want the one closing comment", len(f.comments[8001]))
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "Closed the revert https://github.com/SocialGouv/iterion/pull/8001") {
		t.Errorf("the ticket does not say the revert was closed:\n%s", c)
	}
}

// A ticket of several suspects never records, as its own, a proposal opened
// for another episode on one suspect's revert branch: its revert step refuses
// it with its own reason, and its upgrade comment names no proposal.
func TestAProposalOfAnotherEpisodeIsNotRecordedOnATicketOfSeveralSuspects(t *testing.T) {
	t.Run("revert step", func(t *testing.T) {
		f := newFixture(t)
		weighedEpisode(t, f, []int{3644, 3655, 3688}, weightHeavy)
		orphanProposal(f)
		redMain(t, f)
		git := &recordingGit{}
		w, _ := newWatcher(t, f, git)
		w.Now = fourHoursOn
		if err := w.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		c := f.write("comment #7000")
		if !strings.Contains(c, revertRefusedMarker) || !strings.Contains(c, "3 pull requests landed since the last green run") || strings.Contains(c, "only suspect") || strings.Contains(c, revertOpenedMarker(8001)) {
			t.Errorf("the ticket of 3 suspects does not refuse with its reason:\n%s", c)
		}
		if len(git.reverts) != 0 || slices.Contains(f.kinds(), "close-pr") {
			t.Fatalf("reverts %v, writes %v", git.reverts, f.kinds())
		}
	})
	t.Run("upgrade comment", func(t *testing.T) {
		f := newFixture(t)
		weighedEpisode(t, f, []int{3644, 3655, 3688}, weightLight)
		orphanProposal(f)
		f.mainRuns = []Run{heavyRedRerun(t, f)}
		w, _ := newWatcher(t, f, &recordingGit{})
		if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
			t.Fatal(err)
		}
		if c := f.write("comment #7000"); !strings.Contains(c, "main-watch proposes no revert for this episode") || strings.Contains(c, "#8001") {
			t.Errorf("the upgrade comment names a proposal of another episode:\n%s", c)
		}
	})
}

// A later ticket that claims a proposal main-watch closed and a person
// reopened does not close it either when main turns green: the ticket closes
// and says the proposal stays open.
func TestAGreenTicketLeavesAProposalAPersonReopenedOpen(t *testing.T) {
	f, w := openedRevert(t)
	f.comments[8001] = []Comment{ownComment("main is green again without this revert.\n" + revertClosedMarker(6990))}
	f.mainRuns = []Run{recorded(t, f, redRaceRun, 1, "success")}
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if f.pulls[8001].State != "open" || slices.Contains(f.kinds(), "close-pr") {
		t.Fatalf("closed the reopened proposal #8001: writes %v", f.kinds())
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "The revert https://github.com/SocialGouv/iterion/pull/8001, which main-watch marked closed for another ticket, is open: it stays open for a person.") {
		t.Errorf("the closing ticket comment does not say the reopened proposal stays open:\n%s", c)
	}
	f.write("close #7000")
}

// A proposal whose ticket a person closed by hand stays open: main-watch
// closes a proposal only on the green run that closes its own ticket, and the
// texts say so.
func TestAProposalWhoseTicketAPersonClosedStaysOpen(t *testing.T) {
	f, w := openedRevert(t)
	f.issues = slices.DeleteFunc(f.issues, func(is Issue) bool { return is.Number == 7000 })
	f.mainRuns = []Run{recorded(t, f, redRaceRun, 1, "success")}
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.pulls[8001].State != "open" || len(f.writes) != 0 {
		t.Fatalf("a proposal whose ticket a person closed: state %q, writes %v", f.pulls[8001].State, f.kinds())
	}
	if c := f.comments[7000][len(f.comments[7000])-1].Body; !strings.Contains(c, "While it is open, main-watch closes it on the green run that closes #7000. If a person closes #7000 first, it stays open until a person closes it, or until main-watch closes it on the green run that closes a later `main red` ticket naming #3688 among its suspects.") {
		t.Errorf("the ticket's record does not say a hand-closed ticket leaves the proposal open:\n%s", c)
	}
}

// A later ticket of the same single suspect, past four hours, records the
// open proposal main-watch opened for an earlier ticket a person closed by
// hand: as one opened on an earlier pass, never as one it opened now, and it
// closes that proposal on its own green run.
func TestALaterTicketRecordsAnEarlierTicketsProposalWithoutClaimingToOpenIt(t *testing.T) {
	f := newFixture(t)
	weighedEpisode(t, f, []int{3688}, weightHeavy)
	orphanProposal(f)
	redMain(t, f)
	git := &recordingGit{}
	w, _ := newWatcher(t, f, git)
	w.Now = fourHoursOn
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(git.reverts) != 0 {
		t.Fatalf("reverts = %v: the open proposal is recorded, not opened again", git.reverts)
	}
	c := f.write("comment #7000")
	if strings.Contains(c, "Opened") || !strings.Contains(c, "Recorded https://github.com/SocialGouv/iterion/pull/8001, an open revert proposal of #3688, the only suspect, that main-watch opened on an earlier pass") || !strings.Contains(c, revertOpenedMarker(8001)) {
		t.Errorf("the ticket's record claims to have opened the proposal:\n%s", c)
	}
	if s := f.write("comment #3688"); strings.Contains(s, "proposes its revert") || !strings.Contains(s, "#7000 records https://github.com/SocialGouv/iterion/pull/8001") {
		t.Errorf("the suspect is told a new proposal:\n%s", s)
	}
	f.writes = nil
	f.mainRuns = []Run{recorded(t, f, redRaceRun, 1, "success")}
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if f.pulls[8001].State != "closed" {
		t.Fatalf("#8001 after the later ticket's green: %q, writes %v", f.pulls[8001].State, f.kinds())
	}
}

// A proposal main-watch closed for its ticket and a person reopened stays
// open, as the closing comment promises, even while the ticket is still open
// (its close failed, or a person reopened it): the closed marker for the
// same ticket is then not an earlier pass whose close failed, since the
// proposal's timeline shows a reopening after it.
func TestAProposalAPersonReopenedAfterTheCloseStaysOpen(t *testing.T) {
	f, w := openedRevert(t)
	f.mainRuns = []Run{recorded(t, f, redRaceRun, 1, "success")}
	f.failOnce["close"] = errors.New("PATCH /repos/SocialGouv/iterion/issues/7000: HTTP 502")
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil {
		t.Fatal("the pass hides the failed ticket close")
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "close-pr", "comment"}) {
		t.Fatalf("writes = %v, want the proposal told and closed, the ticket told, its close failed", got)
	}
	f.reopen(8001)
	f.writes = nil
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"comment", "close"}) {
		t.Fatalf("writes = %v, want the reopened proposal left open, the ticket told and closed", got)
	}
	if f.pulls[8001].State != "open" || len(f.comments[8001]) != 1 {
		t.Errorf("#8001 is %s with %d comments, want it open with the one closing comment", f.pulls[8001].State, len(f.comments[8001]))
	}
	if c := f.write("comment #7000"); !strings.Contains(c, "The revert https://github.com/SocialGouv/iterion/pull/8001, which main-watch closed, was reopened since: it stays open for a person.") {
		t.Errorf("the ticket does not say the reopened proposal stays open:\n%s", c)
	}
}

// A reopening that predates main-watch's closed marker — a person closed and
// reopened the proposal before the green run — says nothing about the close
// after the marker: when that close failed, the next pass closes it.
func TestAReopeningBeforeTheMarkerDoesNotKeepAFailedCloseOpen(t *testing.T) {
	f, w := openedRevert(t)
	f.reopen(8001)
	f.mainRuns = []Run{recorded(t, f, redRaceRun, 1, "success")}
	f.failOnce["close-pr"] = errors.New("PATCH /repos/SocialGouv/iterion/pulls/8001: HTTP 502")
	if err := w.HandleRun(context.Background(), redRaceRun); err == nil {
		t.Fatal("the pass hides the failed close")
	}
	f.writes = nil
	if err := w.HandleRun(context.Background(), redRaceRun); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); !slices.Equal(got, []string{"close-pr", "comment", "close"}) {
		t.Fatalf("writes = %v, want #8001 closed without a second comment, then the ticket", got)
	}
}

// A closed marker main-watch wrote carries its comment's time; one without
// is not read as a close that failed.
func TestAClosedMarkerWithNoTimeIsAnError(t *testing.T) {
	f, w := openedRevert(t)
	f.comments[8001] = append(f.comments[8001], ownComment("closing\n"+revertClosedMarker(7000)))
	f.mainRuns = []Run{recorded(t, f, redRaceRun, 1, "success")}
	err := w.HandleRun(context.Background(), redRaceRun)
	if err == nil || !strings.Contains(err.Error(), "carries no comment time") {
		t.Fatalf("err %v, want the timeless marker refused", err)
	}
	if slices.Contains(f.kinds(), "close-pr") {
		t.Fatalf("writes = %v, want nothing closed", f.kinds())
	}
}
