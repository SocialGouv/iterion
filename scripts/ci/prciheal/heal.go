// Command prciheal reruns a pull request's labelled 🧪 Tests run that a stale
// refusal superseded (#3807).
//
// tests.yml judges pull request CI on the labels of the event that started
// each run. A push followed by a label, or `gh pr create --label`, gives two
// runs on one head about a second apart, in no guaranteed order, and the
// later one cancels the other through the pull request's concurrency group.
// When the unlabelled snapshot is created last, it cancels the labelled run
// and refuses: the pull request carries `ci:run` and ends red.
//
// prciheal judges one completed run. When that run is such a refusal, the
// pull request still carries `ci:run` or `ci:full` on the same head, nothing
// newer runs there, and an older run of that head was cancelled after its
// legs had started, it reruns that older run. A rerun replays the labelled
// event, so it runs the light layer. Every check run the rerun creates is
// newer than the refusal's: the refusal completed before this judge started.
// That keeps the order tests.yml's refusal relies on, where the newest check
// run of a name is the one GitHub reads.
//
// Every other case is left alone, with the reason printed. Only a first
// attempt is rerun, so a heal never loops.
package main

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// testsWorkflow is the workflow whose runs prciheal judges.
const testsWorkflow = ".github/workflows/tests.yml"

// askLabels are the labels through which a session's pull request asks for
// CI: tests.yml's PR_CI rule runs the light layer for either.
var askLabels = []string{"ci:run", "ci:full"}

// Run is one workflow run as the Actions API reports its latest attempt.
type Run struct {
	ID             int64     `json:"id"`
	Attempt        int       `json:"run_attempt"`
	Status         string    `json:"status"`
	Conclusion     string    `json:"conclusion"`
	Event          string    `json:"event"`
	HeadSHA        string    `json:"head_sha"`
	Path           string    `json:"path"`
	HTMLURL        string    `json:"html_url"`
	CreatedAt      time.Time `json:"created_at"`
	HeadRepository struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	PullRequests []struct {
		Number int `json:"number"`
	} `json:"pull_requests"`
}

// Job is one job of a run's latest attempt.
type Job struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}

// PullRequest carries what the heal reads of a pull request.
type PullRequest struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	User   struct {
		Type string `json:"type"`
	} `json:"user"`
	Head struct {
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// GitHub is what the heal reads and the one write it makes.
type GitHub interface {
	Run(ctx context.Context, id int64) (Run, error)
	// Jobs lists the jobs of a run's latest attempt.
	Jobs(ctx context.Context, runID int64) ([]Job, error)
	// HeadRuns lists the pull request runs of testsWorkflow on one head sha.
	HeadRuns(ctx context.Context, sha string) ([]Run, error)
	PullRequest(ctx context.Context, number int) (PullRequest, error)
	// Rerun reruns every job of a completed run.
	Rerun(ctx context.Context, runID int64) error
}

// Decision is what the judge concluded about one run.
type Decision struct {
	// Rerun is the run to rerun, 0 when nothing is to be done.
	Rerun int64
	// Reason says why, in one line.
	Reason string
}

// decide judges the completed run id of repo.
func decide(ctx context.Context, gh GitHub, repo string, id int64) (Decision, error) {
	r, err := gh.Run(ctx, id)
	if err != nil {
		return Decision{}, err
	}
	switch {
	case !strings.HasPrefix(r.Path, testsWorkflow):
		return none("run %d is not a run of %s (%s)", id, testsWorkflow, r.Path), nil
	case r.Event != "pull_request":
		return none("run %d is a %s run, not a pull request's", id, r.Event), nil
	case r.HeadRepository.FullName != repo:
		return none("run %d runs %s's code, not %s's: a fork's pull request is never refused", id, r.HeadRepository.FullName, repo), nil
	case r.Status != "completed" || r.Conclusion != "failure":
		return none("run %d is %s/%s, not a refusal", id, r.Status, r.Conclusion), nil
	case len(r.PullRequests) != 1:
		return none("run %d names %d pull requests, want one", id, len(r.PullRequests)), nil
	}
	jobs, err := gh.Jobs(ctx, id)
	if err != nil {
		return Decision{}, err
	}
	if !refused(jobs) {
		return none("run %d is red, but not by the policy: its legs ran", id), nil
	}
	number := r.PullRequests[0].Number
	pr, err := gh.PullRequest(ctx, number)
	if err != nil {
		return Decision{}, err
	}
	switch {
	case pr.State != "open":
		return none("#%d is %s", number, pr.State), nil
	case pr.User.Type == "Bot":
		return none("#%d is a bot's: its runs are never refused", number), nil
	case pr.Head.Repo == nil || pr.Head.Repo.FullName != repo:
		return none("#%d's head is not a branch of %s", number, repo), nil
	case pr.Head.SHA != r.HeadSHA:
		return none("#%d's head moved from %s to %s: the newer head's run decides", number, short(r.HeadSHA), short(pr.Head.SHA)), nil
	case !asksForCI(pr):
		return none("#%d carries neither %s: the refusal stands", number, strings.Join(askLabels, " nor ")), nil
	}
	runs, err := gh.HeadRuns(ctx, r.HeadSHA)
	if err != nil {
		return Decision{}, err
	}
	var superseded []Run
	for _, o := range runs {
		switch {
		case o.ID == r.ID:
		case o.Status != "completed":
			return none("run %d is %s on %s: it decides", o.ID, o.Status, short(r.HeadSHA)), nil
		case o.ID > r.ID:
			return none("run %d, newer than %d on %s, decides", o.ID, r.ID, short(r.HeadSHA)), nil
		case o.Conclusion == "cancelled" && o.Attempt == 1:
			superseded = append(superseded, o)
		}
	}
	slices.SortFunc(superseded, func(a, b Run) int { return cmp.Compare(b.ID, a.ID) })
	for _, o := range superseded {
		jobs, err := gh.Jobs(ctx, o.ID)
		if err != nil {
			return Decision{}, err
		}
		if ranLegs(jobs) {
			return Decision{Rerun: o.ID, Reason: fmt.Sprintf("run %d refused #%d from a snapshot without %s, yet the pull request carries it; it cancelled run %d, whose legs had started: rerun %d", r.ID, number, strings.Join(askLabels, " or "), o.ID, o.ID)}, nil
		}
	}
	return none("run %d refused #%d, which carries the label, but no cancelled first attempt on %s had started its legs: remove and re-add the label", r.ID, number, short(r.HeadSHA)), nil
}

// refused reports a refusal by the policy: `test` failed and every
// `test-unit` leg skipped. A run whose legs ran is red for another reason.
func refused(jobs []Job) bool {
	test, legs := false, 0
	for _, j := range jobs {
		switch {
		case j.Name == "test":
			test = j.Conclusion == "failure"
		case isUnitLeg(j.Name):
			if j.Conclusion != "skipped" {
				return false
			}
			legs++
		}
	}
	return test && legs > 0
}

// ranLegs reports a run judged eligible: a `test-unit` leg was not skipped.
// A labelled run cancelled early still shows its legs cancelled, never
// skipped; a refused one shows them skipped.
func ranLegs(jobs []Job) bool {
	for _, j := range jobs {
		if isUnitLeg(j.Name) && j.Conclusion != "skipped" {
			return true
		}
	}
	return false
}

// isUnitLeg names tests.yml's `test-unit` job: `test-unit` while its matrix
// is unexpanded (a skip), `test-unit (n)` once expanded.
func isUnitLeg(name string) bool {
	return name == "test-unit" || strings.HasPrefix(name, "test-unit (")
}

func asksForCI(pr PullRequest) bool {
	for _, l := range pr.Labels {
		if slices.Contains(askLabels, l.Name) {
			return true
		}
	}
	return false
}

func none(format string, a ...any) Decision {
	return Decision{Reason: fmt.Sprintf(format, a...)}
}

func short(sha string) string {
	if len(sha) > 9 {
		return sha[:9]
	}
	return sha
}
