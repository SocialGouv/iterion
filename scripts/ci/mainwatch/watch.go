package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// watchedPath is the workflow whose main runs main-watch judges.
	watchedPath = ".github/workflows/tests.yml"
	// label marks every issue main-watch opens; the issues are found again
	// through their markers, the label is for people.
	label = "main-watch"
	// flakeEpic is the CI-health epic every flake ticket is filed under.
	flakeEpic = 1410
	// revertDelay is how long main stays red before its only suspect
	// is reverted.
	revertDelay = 4 * time.Hour
	// quarantineFile is scripts/ci/testquarantine's list.
	quarantineFile = "scripts/ci/test-quarantine.tsv"
	// branchPrefix names every branch main-watch pushes; a pull request from
	// one of them is main-watch's own change and is never reverted.
	branchPrefix = "main-watch/"
	// selfLogin is the author of every issue and comment main-watch writes
	// (the job's GITHUB_TOKEN). Anyone can open an issue or comment on this
	// public repository, so a marker is read only in text by this author.
	// Another workflow of this repository posting a stranger's text with its
	// own GITHUB_TOKEN would still relay a marker.
	selfLogin = "github-actions[bot]"
)

// ownIssue says whether main-watch wrote the issue, so its markers count.
func ownIssue(is Issue) bool { return is.User.Login == selfLogin }

// ownComments returns the bodies of the comments main-watch wrote.
func ownComments(cs []Comment) []string {
	var out []string
	for _, c := range cs {
		if c.User.Login == selfLogin {
			out = append(out, c.Body)
		}
	}
	return out
}

// maintainer says whether a person with write access to the repository
// filed the issue: only their `flaky:` titles name a flake ticket.
func maintainer(is Issue) bool {
	switch is.AuthorAssociation {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	}
	return false
}

// Git reverts one commit of main onto a new branch and pushes it.
type Git interface {
	Revert(ctx context.Context, sha, branch string) error
}

// errRevertDoesNotApply is a revert git refused (a conflict with what landed
// since): a person resolves it, main-watch does not.
var errRevertDoesNotApply = errors.New("the revert does not apply cleanly on main")

// Watcher holds main-watch's decisions. Every GitHub and git effect goes
// through GH and Git, so a dry run swaps the writes and nothing else.
type Watcher struct {
	GH   GitHub
	Git  Git
	Repo string
	Out  io.Writer
	Now  func() time.Time
	// SelfURL is this main-watch run, linked from everything it writes.
	SelfURL string
	// Workflow is the watched workflow's source as main holds it.
	Workflow []byte
	// ValidateQuarantine runs scripts/ci/testquarantine's own guards on a
	// candidate list.
	ValidateQuarantine func(list []byte) error

	labelled bool
}

// ensureLabel makes sure the label exists before the first issue this
// Watcher opens.
func (w *Watcher) ensureLabel(ctx context.Context) error {
	if w.labelled {
		return nil
	}
	if err := w.GH.EnsureLabel(ctx, label, "b60205", "Opened by the main-watch workflow"); err != nil {
		return err
	}
	w.labelled = true
	return nil
}

func (w *Watcher) say(format string, a ...any) {
	fmt.Fprintf(w.Out, format+"\n", a...)
}

// eligible is the trust boundary every run crosses before main-watch reads
// it as main's verdict: the watched workflow, on main, from this repository,
// started by a push or the schedule. A pull request from a fork whose branch
// is also called `main` passes a `branch=main` filter and fails here.
func (w *Watcher) eligible(r Run) error {
	switch {
	case r.Path != watchedPath:
		return fmt.Errorf("run %d is of %s, not %s", r.ID, r.Path, watchedPath)
	case r.HeadBranch != "main":
		return fmt.Errorf("run %d is on %q, not main", r.ID, r.HeadBranch)
	case r.HeadRepository.FullName != w.Repo:
		return fmt.Errorf("run %d comes from %q, not %s", r.ID, r.HeadRepository.FullName, w.Repo)
	case r.Event != "push" && r.Event != "schedule":
		return fmt.Errorf("run %d was started by %q: main-watch judges push and schedule runs only", r.ID, r.Event)
	}
	return nil
}

// HandleRun judges one run of the watched workflow by its id, then ticks the
// revert clock: each push or schedule run of main that completes (the runs
// main-watch.yml's workflow_run event admits) moves the clock, so a red
// episode's revert never waits on the schedule alone; a dispatch run starts
// no main-watch run. A failed judgement never skips the tick.
func (w *Watcher) HandleRun(ctx context.Context, id int64) error {
	run, err := w.GH.Run(ctx, id)
	if err != nil {
		return err
	}
	if err := w.eligible(run); err != nil {
		return fmt.Errorf("refused: %w", err)
	}
	return errors.Join(w.handle(ctx, run), w.tick(ctx, run))
}

func (w *Watcher) handle(ctx context.Context, run Run) error {
	if run.Status != "completed" {
		w.say("run %d attempt %d is %s: nothing to judge until it completes", run.ID, run.Attempt, run.Status)
		return nil
	}
	switch run.Conclusion {
	case "success":
		if run.Attempt > 1 {
			first, err := w.GH.Attempt(ctx, run.ID, 1)
			if err != nil {
				return err
			}
			if red(first.Conclusion) {
				unproven, err := w.unproven(ctx, run)
				if err != nil {
					return err
				}
				if len(unproven) > 0 {
					return w.regression(ctx, run, unproven)
				}
				// The run concluded green whatever its flake pass did: a
				// failed pass never keeps the red episode or its revert open.
				return errors.Join(w.flake(ctx, run), w.green(ctx, run))
			}
		}
		return w.green(ctx, run)
	case "failure", "timed_out":
		if run.Attempt == 1 {
			newer, found, err := w.newerRun(ctx, run)
			if err != nil {
				return err
			}
			if found {
				w.say("run %d (%s) failed on its first attempt and is not main's newest run: main's newer run %d (#%d, %s, %s) judges main. main-watch does not rerun it, since a rerun joins the watched workflow's concurrency group and could cancel the newer run", run.ID, short(run.HeadSHA), newer.ID, newer.RunNumber, newer.Event, newer.Status)
				return nil
			}
			w.say("run %d (%s) failed on its first attempt: rerunning its failed jobs once", run.ID, short(run.HeadSHA))
			return w.GH.RerunFailedJobs(ctx, run.ID)
		}
		return w.regression(ctx, run, nil)
	default:
		if run.Conclusion == "cancelled" && run.Attempt > 1 {
			first, err := w.GH.Attempt(ctx, run.ID, 1)
			if err != nil {
				return err
			}
			if red(first.Conclusion) {
				w.say("run %d (%s): its rerun was cancelled (a newer push on main cancels it through the watched workflow's concurrency group, or a person did); main-watch does not rerun it again, the newer run judges main, and this run's flake or regression signal is lost", run.ID, short(run.HeadSHA))
				return nil
			}
		}
		w.say("run %d concluded %q: no verdict on main, nothing to do", run.ID, run.Conclusion)
		return nil
	}
}

func red(conclusion string) bool { return conclusion == "failure" || conclusion == "timed_out" }

// unproven lists the jobs a run's first attempt saw fail (failed, timed out,
// or cancelled past their timeout, as failures reads them) that its latest
// attempt did not pass: skipped, absent, or concluded anything but success.
// A green rerun proves a failure a flake only through the job that saw it
// pass, and a skipped job passes nothing: a rerun that came back on the light
// layer skips the heavy legs, and the aggregators forgive a skipped leg there,
// so the run concludes green with the failed job never run again. GitHub lists
// every job of the run under each attempt, once per name, the jobs a rerun
// did not run again included, and a matrix job its condition skipped once
// under its bare name. A run on its first attempt has no rerun: nil.
func (w *Watcher) unproven(ctx context.Context, run Run) ([]Job, error) {
	if run.Attempt <= 1 {
		return nil, nil
	}
	first, err := w.GH.Jobs(ctx, run.ID, 1)
	if err != nil {
		return nil, err
	}
	latest, err := w.GH.Jobs(ctx, run.ID, run.Attempt)
	if err != nil {
		return nil, err
	}
	again := map[string]Job{}
	for _, j := range latest {
		again[j.Name] = j
	}
	var out []Job
	for _, j := range first {
		if !red(j.Conclusion) && j.Conclusion != "cancelled" {
			continue
		}
		rerun, listed := again[j.Name]
		switch {
		case listed && rerun.Conclusion != "success":
			out = append(out, rerun)
		case !listed:
			// A matrix job its job-level condition skipped is listed once,
			// under its bare name, without its legs.
			if bare, ok := again[matrixBase(j.Name)]; ok && bare.Conclusion != "success" {
				out = append(out, Job{Name: j.Name, Conclusion: bare.Conclusion, HTMLURL: bare.HTMLURL})
			} else {
				out = append(out, Job{Name: j.Name})
			}
		}
	}
	slices.SortFunc(out, func(a, b Job) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// matrixBase is a matrix leg's job name without its matrix values: `name`
// for `name (2)`. A name without them is returned as is.
func matrixBase(name string) string {
	if i := strings.LastIndex(name, " ("); i > 0 && strings.HasSuffix(name, ")") {
		return name[:i]
	}
	return name
}

// notPassed names the jobs unproven returned, each with how the latest
// attempt left it.
func notPassed(jobs []Job, attempt int) string {
	parts := make([]string, len(jobs))
	for i, j := range jobs {
		how := j.Conclusion
		if how == "" {
			how = fmt.Sprintf("absent from attempt %d", attempt)
		}
		parts[i] = fmt.Sprintf("`%s` (%s)", j.Name, how)
	}
	return strings.Join(parts, ", ")
}

// jobFailure is one failing test and the job that saw it. A job that hung
// with no failing test in its log is one jobFailure with no package, and Hang
// says what the log shows.
type jobFailure struct {
	Failure
	Job  Job
	Hang string
}

var orphanTest = regexp.MustCompile(`Terminate orphan process: pid \(\d+\) \((\S+\.test)\)`)

// hangOf describes a job cancelled past its timeout, naming the test binary
// the runner killed as an orphan when the log shows one.
func hangOf(log string) string {
	if m := orphanTest.FindStringSubmatch(log); m != nil {
		return fmt.Sprintf("the job exceeded its timeout (a hang); `%s` was still running", m[1])
	}
	return "the job exceeded its timeout (a hang)"
}

// failures reads the failures of one red attempt from its jobs' logs: the
// failed and timed-out jobs, and the cancelled ones. GitHub concludes a job
// past its timeout-minutes as cancelled, and the watched workflow's matrices
// do not fail fast, so a cancelled job of a red attempt hung.
func (w *Watcher) failures(ctx context.Context, run Run, attempt int) ([]jobFailure, error) {
	jobs, err := w.GH.Jobs(ctx, run.ID, attempt)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(jobs, func(a, b Job) int { return strings.Compare(a.Name, b.Name) })
	var out []jobFailure
	for _, j := range jobs {
		if !red(j.Conclusion) && j.Conclusion != "cancelled" {
			continue
		}
		log, err := w.GH.JobLog(ctx, j.ID)
		if err != nil {
			return nil, err
		}
		fs := parseFailures(log)
		for _, f := range fs {
			out = append(out, jobFailure{Failure: f, Job: j})
		}
		if len(fs) == 0 && j.Conclusion == "cancelled" {
			out = append(out, jobFailure{Job: j, Hang: hangOf(log)})
		}
	}
	slices.SortStableFunc(out, func(a, b jobFailure) int {
		if c := strings.Compare(a.Package, b.Package); c != 0 {
			return c
		}
		return strings.Compare(a.Test, b.Test)
	})
	return out, nil
}

// filed is one failing test of a flake run and what main-watch made of it.
type filed struct {
	jobFailure
	ticket Issue
	own    bool   // main-watch filed the ticket
	row    string // the quarantine row, empty when none is added
	why    string // why no row is added
}

// flake files what a red-then-green run leaves behind: a ticket per failing
// test and one pull request adding the quarantine rows.
//
// Every step is resumable, so a pass that failed half-way is finished by the
// next one: tickets are found again by their marker, the pull request is
// found by its head branch before anything is pushed (a merged or closed one
// gets no commit), the branch's list is read before the rows are committed,
// the pull request is armed only if it was never armed nor queued (a loss of
// arming is a person's, GitHub's or the queue's, and main-watch does not
// overrule it; the sweep tells the tickets of a loss that comes later), a
// ticket comment is skipped once its run marker is there, and main-watch's
// own tickets missing from the CI-health epic are filed under it.
func (w *Watcher) flake(ctx context.Context, run Run) error {
	branch := fmt.Sprintf("%squarantine-run-%d", branchPrefix, run.ID)
	fails, err := w.failures(ctx, run, 1)
	if err != nil {
		return err
	}
	if len(fails) == 0 {
		w.say("run %d: attempt 1 failed with no go test FAIL line and attempt %d is green: an infrastructure failure, nothing to quarantine", run.ID, run.Attempt)
		return nil
	}
	gating, err := quarantinedJobs(w.Workflow)
	if err != nil {
		return err
	}
	mainSHA, err := w.GH.MainSHA(ctx)
	if err != nil {
		return err
	}
	list, blob, err := w.GH.File(ctx, quarantineFile, mainSHA)
	if err != nil {
		return err
	}
	listed := quarantinedRows(list)
	issues, err := w.GH.OpenIssues(ctx)
	if err != nil {
		return err
	}
	var all []filed
	var rows []string
	for _, f := range fails {
		if f.Hang != "" {
			w.say("run %d: job %s hung (%s): no test to quarantine", run.ID, f.Job.Name, f.Hang)
			continue
		}
		if f.Test == "" {
			w.say("run %d: %s failed outside any test in job %s: no test to quarantine", run.ID, f.Package, f.Job.Name)
			continue
		}
		ticket, own, err := w.flakeTicket(ctx, issues, run, f)
		if err != nil {
			return err
		}
		issues = append(issues, ticket)
		fl := filed{jobFailure: f, ticket: ticket, own: own}
		path := quarantinePath(f.Test)
		job, isGating := gatingJobOf(f.Job.Name, gating)
		switch {
		case !isGating:
			fl.why = fmt.Sprintf("job `%s` does not skip the quarantine list, so a row would not take the test out of it", f.Job.Name)
		case job.OffScaleSet:
			fl.why = fmt.Sprintf("job `%s` runs off the scale set (`%s`), for an environment the nightly quarantine witness, which runs there with checkout and Go only, does not have: a row would turn the nightly red instead of curing the flake", f.Job.Name, scaleSet)
		case listed[f.Package+"\t"+path]:
			fl.why = "the test is already quarantined"
		default:
			fl.row = fmt.Sprintf("%s\t%s\t#%d", f.Package, path, ticket.Number)
			listed[f.Package+"\t"+path] = true
			rows = append(rows, fl.row)
		}
		all = append(all, fl)
	}
	var pr *PullRequest
	prNote := ""
	// lostMarker, set when the quarantine pull request lost its arming,
	// marks the ticket comments that say so: the sweep does not tell it again.
	lostMarker := ""
	if len(rows) > 0 {
		opened, found, err := w.GH.PullRequestFrom(ctx, branch)
		if err != nil {
			return err
		}
		switch {
		case found && opened.MergedAt != nil:
			prNote = "merged"
			pr = &opened
			w.say("run %d: %s is merged, its flakes are filed", run.ID, opened.HTMLURL)
		case found && opened.State == "closed":
			w.say("run %d: %s was closed unmerged: main-watch does not reopen it nor push to its branch", run.ID, opened.HTMLURL)
			for i := range all {
				if all[i].row != "" {
					all[i].why = fmt.Sprintf("its quarantine pull request %s was closed unmerged", opened.HTMLURL)
					all[i].row = ""
				}
			}
		default:
			if opened, err = w.quarantinePR(ctx, run, branch, mainSHA, list, blob, rows, all, opened, found); err != nil {
				return err
			}
			pr = &opened
			a, err := w.armQuarantine(ctx, run, opened)
			if err != nil {
				return err
			}
			prNote = a.note
			if a.lost() {
				lostMarker = unarmedMarker(opened.Number, a.events) + "\n"
			}
		}
	}
	// One comment per ticket, listing every failure of this run it owns: two
	// failing subtests of one test share their ticket.
	var order []int
	byTicket := map[int][]filed{}
	for _, fl := range all {
		if _, seen := byTicket[fl.ticket.Number]; !seen {
			order = append(order, fl.ticket.Number)
		}
		byTicket[fl.ticket.Number] = append(byTicket[fl.ticket.Number], fl)
	}
	for _, n := range order {
		owned := byTicket[n]
		comments, err := w.GH.Comments(ctx, n)
		if err != nil {
			return err
		}
		if handled(owned[0].ticket, comments, run) {
			continue
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Failed on main in run %s (commit %s), then passed on attempt %d:\n\n", run.HTMLURL, short(run.HeadSHA), run.Attempt)
		for _, fl := range owned {
			fmt.Fprintf(&b, "- `%s` in job [%s](%s): ", fl.Test, fl.Job.Name, fl.Job.HTMLURL)
			if fl.row != "" && pr != nil {
				fmt.Fprintf(&b, "quarantined by %s (%s), row `%s`\n", pr.HTMLURL, prNote, strings.ReplaceAll(fl.row, "\t", " "))
			} else {
				fmt.Fprintf(&b, "not quarantined: %s\n", fl.why)
			}
		}
		fmt.Fprintf(&b, "\nmain-watch: %s\n%s\n", w.SelfURL, runMarker(run))
		if slices.ContainsFunc(owned, func(fl filed) bool { return fl.row != "" }) {
			b.WriteString(lostMarker)
		}
		if err := w.GH.Comment(ctx, n, b.String()); err != nil {
			return err
		}
	}
	var own []Issue
	for _, fl := range all {
		if fl.own && !slices.ContainsFunc(own, func(is Issue) bool { return is.Number == fl.ticket.Number }) {
			own = append(own, fl.ticket)
		}
	}
	return w.fileUnderEpic(ctx, run, own)
}

// fileUnderEpic files main-watch's own flake tickets under the CI-health
// epic, those already there aside: a filing that failed on an earlier pass
// is made by the next one.
func (w *Watcher) fileUnderEpic(ctx context.Context, run Run, tickets []Issue) error {
	if len(tickets) == 0 {
		return nil
	}
	subs, err := w.GH.SubIssues(ctx, flakeEpic)
	if err != nil {
		return err
	}
	for _, is := range tickets {
		if slices.ContainsFunc(subs, func(s Issue) bool { return s.ID == is.ID }) {
			continue
		}
		if err := w.GH.AddSubIssue(ctx, flakeEpic, is.ID); err != nil {
			return fmt.Errorf("file #%d under epic #%d: %w", is.Number, flakeEpic, err)
		}
		w.say("run %d: filed #%d under epic #%d", run.ID, is.Number, flakeEpic)
	}
	return nil
}

// quarantinePR commits the rows the branch lacks, creating the branch from
// main when no earlier pass did, and opens the pull request when none is
// found. It runs only when no pull request from the branch is merged or
// closed.
func (w *Watcher) quarantinePR(ctx context.Context, run Run, branch, mainSHA string, list []byte, blob string, rows []string, all []filed, opened PullRequest, found bool) (PullRequest, error) {
	msg := fmt.Sprintf("test(quarantine): quarantine %d flaky test(s) seen on main run %d", len(rows), run.ID)
	exists, err := w.GH.BranchExists(ctx, branch)
	if err != nil {
		return PullRequest{}, err
	}
	base, baseBlob := list, blob
	if exists {
		// An earlier pass created the branch; its commit may be missing.
		base, baseBlob, err = w.GH.File(ctx, quarantineFile, branch)
		if err != nil {
			return PullRequest{}, err
		}
	}
	onBranch := quarantinedRows(base)
	var missing []string
	for _, r := range rows {
		f := strings.SplitN(r, "\t", 3)
		if !onBranch[f[0]+"\t"+f[1]] {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		next := appendRows(base, missing)
		if err := w.ValidateQuarantine(next); err != nil {
			return PullRequest{}, fmt.Errorf("the quarantine list with %d new row(s) is refused: %w", len(missing), err)
		}
		if !exists {
			if err := w.GH.CreateBranch(ctx, branch, mainSHA); err != nil {
				return PullRequest{}, err
			}
		}
		if err := w.GH.PutFile(ctx, branch, quarantineFile, msg, next, baseBlob); err != nil {
			return PullRequest{}, err
		}
	}
	if found {
		return opened, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Run %s failed on main, then passed when its failed jobs were rerun: these tests flake. Each row takes one out of the gating jobs into the nightly quarantine witness, under its ticket.\n\n", run.HTMLURL)
	for _, fl := range all {
		if fl.row != "" {
			fmt.Fprintf(&b, "- `%s` `%s` — #%d (job [%s](%s))\n", fl.Package, quarantinePath(fl.Test), fl.ticket.Number, fl.Job.Name, fl.Job.HTMLURL)
		}
	}
	fmt.Fprintf(&b, "\nOpened by main-watch: %s\n", w.SelfURL)
	return w.GH.CreatePullRequest(ctx, branch, msg, b.String())
}

// arming is where a pull request's auto-merge stands.
type arming struct {
	// live: auto-merge is armed, or the merge queue holds the pull request
	// (GitHub clears auto_merge once the queue takes one).
	live bool
	// never: the timeline holds no arming, queue entry nor disable.
	never bool
	// note says where the arming stands, for a ticket.
	note string
	// says says it for the log, naming the pull request.
	says string
	// events counts the timeline items read: a loss of arming is keyed by
	// it, so a loss after a person armed the pull request again is a new one.
	events int
}

// armingOf reads where an open pull request's auto-merge stands: the pull
// request's auto_merge, then the last step of its auto-merge timeline.
func (w *Watcher) armingOf(ctx context.Context, pr PullRequest) (arming, error) {
	if pr.AutoMerge != nil {
		return arming{live: true, note: "auto-merge armed", says: pr.HTMLURL + " has auto-merge armed"}, nil
	}
	history, err := w.GH.AutoMergeHistory(ctx, pr.Number)
	if err != nil {
		return arming{}, err
	}
	if len(history) == 0 {
		return arming{never: true, note: "auto-merge never armed", says: pr.HTMLURL + " was never armed"}, nil
	}
	last := history[len(history)-1]
	by := "GitHub or a person the timeline does not name"
	if last.Actor != "" {
		by = "`" + last.Actor + "`"
	}
	if last.Reason != "" {
		by += " (" + last.Reason + ")"
	}
	a := arming{events: len(history)}
	switch last.Kind {
	case AddedToQueue:
		a.live = true
		a.says = fmt.Sprintf("%s was added to the merge queue by %s", pr.HTMLURL, by)
		a.note = "in the merge queue, added by " + by
	case AutoMergeDisabled:
		a.says = fmt.Sprintf("the auto-merge of %s was disabled by %s", pr.HTMLURL, by)
		a.note = "auto-merge disabled by " + by + ", main-watch leaves it to a person"
	case RemovedFromQueue:
		a.says = fmt.Sprintf("%s was removed from the merge queue by %s", pr.HTMLURL, by)
		a.note = "removed from the merge queue by " + by + ", main-watch leaves it to a person"
	default:
		a.says = fmt.Sprintf("%s was armed once and is no longer, the timeline names no disable", pr.HTMLURL)
		a.note = "auto-merge armed once and no longer armed, main-watch leaves it to a person"
	}
	return a, nil
}

// lost says whether a pull request was armed or queued once and is neither
// any more.
func (a arming) lost() bool { return !a.live && !a.never }

// armQuarantine arms the open quarantine pull request's auto-merge and
// returns where its arming stands. Only a pull request that was never armed
// nor queued is armed: main-watch arms it once, so any later loss of arming
// (a disable, a removal from the merge queue) is someone else's decision, or
// the queue's, and stands.
func (w *Watcher) armQuarantine(ctx context.Context, run Run, pr PullRequest) (arming, error) {
	a, err := w.armingOf(ctx, pr)
	if err != nil {
		return arming{}, err
	}
	switch {
	case a.never:
		if err := w.GH.EnableAutoMerge(ctx, pr); err != nil {
			return arming{}, err
		}
		return arming{live: true, note: "auto-merge armed"}, nil
	case pr.AutoMerge != nil:
		w.say("run %d: %s exists with auto-merge armed, its flakes are already filed", run.ID, pr.HTMLURL)
	default:
		w.say("run %d: %s: main-watch does not re-arm it", run.ID, a.says)
	}
	return a, nil
}

var flakeMarker = regexp.MustCompile(`<!-- main-watch:flake (\S+) (\S+) -->`)

// modulePath prefixes every package of this repository; a ticket title
// names a package by the rest of its path.
const modulePath = "github.com/SocialGouv/iterion/"

// titleNames says whether a maintainer's `flaky:` title names a failure's
// package and top-level test, each as a whole token (backquotes and
// punctuation around it aside): a top-level test name alone is shared by many
// packages. The package is its module-relative path or its import path.
func titleNames(title, pkg, top string) bool {
	rel := strings.TrimPrefix(pkg, modulePath)
	var hasPkg, hasTest bool
	for _, tok := range strings.Fields(title) {
		tok = strings.Trim(tok, "`'\"()[],;:")
		hasPkg = hasPkg || tok == rel || tok == pkg
		hasTest = hasTest || tok == top
	}
	return hasPkg && hasTest
}

// flakeTicket finds the open ticket of a flaking test — one main-watch filed
// (its marker names the package and the test) or one a maintainer filed (a
// `flaky:` title naming the package and the top-level test) — or files it.
// own says main-watch filed the ticket: flake files those under the CI-health
// epic. Several matches resolve to the lowest number: the oldest ticket.
func (w *Watcher) flakeTicket(ctx context.Context, issues []Issue, run Run, f jobFailure) (ticket Issue, own bool, err error) {
	top := strings.SplitN(f.Test, "/", 2)[0]
	var byMarker, byTitle []Issue
	for _, is := range issues {
		if m := flakeMarker.FindStringSubmatch(is.Body); m != nil && ownIssue(is) && m[1] == f.Package && m[2] == f.Test {
			byMarker = append(byMarker, is)
		} else if strings.HasPrefix(is.Title, "flaky:") && maintainer(is) && titleNames(is.Title, f.Package, top) {
			byTitle = append(byTitle, is)
		}
	}
	lowest := func(is []Issue) Issue {
		return slices.MinFunc(is, func(a, b Issue) int { return a.Number - b.Number })
	}
	if len(byMarker) > 0 {
		return lowest(byMarker), true, nil
	}
	if len(byTitle) > 0 {
		return lowest(byTitle), false, nil
	}
	if err := w.ensureLabel(ctx); err != nil {
		return Issue{}, false, err
	}
	title := fmt.Sprintf("flaky: %s %s", strings.TrimPrefix(f.Package, modulePath), f.Test)
	body := fmt.Sprintf("main-watch saw `%s` (`%s`) fail on main in job [%s](%s) of run %s (commit %s), then pass when the failed jobs were rerun.\n\n"+
		"Fix the test, remove its row from `%s` in the same change, and close this issue: the nightly quarantine witness reddens on a row whose ticket is closed.\n\n"+
		"Opened by main-watch: %s\n\n<!-- main-watch:flake %s %s -->\n",
		f.Test, f.Package, f.Job.Name, f.Job.HTMLURL, run.HTMLURL, short(run.HeadSHA), quarantineFile, w.SelfURL, f.Package, f.Test)
	is, err := w.GH.CreateIssue(ctx, title, body, []string{label})
	if err != nil {
		return Issue{}, false, err
	}
	w.say("run %d: filed #%d for %s %s", run.ID, is.Number, f.Package, f.Test)
	return is, true, nil
}

// redState is what a main-red ticket records for the revert check, in its
// body's marker: the facts it needs travel with the ticket.
type redState struct {
	Run      int64     `json:"run"`
	SHA      string    `json:"sha"`
	Since    time.Time `json:"since"`
	GreenSHA string    `json:"green_sha,omitempty"`
	Suspects []int     `json:"suspects"`
	// Unattributed lists, by short sha, the commits of the suspect range
	// that name no pull request (a release, a direct push): each one is a
	// change no revert of a suspect undoes.
	Unattributed []string `json:"unattributed,omitempty"`
	Revertable   bool     `json:"revertable"`
	// Weight is the red run's: weightLight or weightHeavy. A marker without
	// it reads as heavy, the reading that never closes an episode early.
	Weight string `json:"weight,omitempty"`
	// Unproven says the red run's rerun concluded green without passing a
	// job its first attempt failed: no change is known to have turned main
	// red, so the episode is never reverted.
	Unproven bool `json:"unproven,omitempty"`
}

// unprovenBlame is why an unproven episode is never reverted.
const unprovenBlame = "this run concluded green and its failures are not proven, so no change is known to have turned main red."

const (
	weightLight = "light"
	weightHeavy = "heavy"
)

// raceShard names a leg of the watched workflow's heavy layer: the job-name
// predicate scripts/ci/heavy-gate.sh counts, which internal/ciguard ties to
// the workflow's race-shard job.
var raceShard = regexp.MustCompile(`^race-shard \([0-9]+\)$`)

// heavyRan says whether a run attempt ran the heavy layer: at least one
// `race-shard (N)` leg that did not skip. A light run lists its skipped
// matrix job once, unexpanded, as `race-shard`, which names no leg. This is
// heavy-gate.sh's predicate: what it decides heavy, main-watch reads heavy.
func heavyRan(jobs []Job) bool {
	return slices.ContainsFunc(jobs, func(j Job) bool {
		return raceShard.MatchString(j.Name) && j.Conclusion != "skipped"
	})
}

// heavy says whether run's latest attempt ran the heavy layer.
func (w *Watcher) heavy(ctx context.Context, run Run) (bool, error) {
	return w.heavyAt(ctx, run, run.Attempt)
}

// heavyAt says whether one attempt of run ran the heavy layer.
func (w *Watcher) heavyAt(ctx context.Context, run Run, attempt int) (bool, error) {
	jobs, err := w.GH.Jobs(ctx, run.ID, attempt)
	if err != nil {
		return false, fmt.Errorf("weigh run %d attempt %d: %w", run.ID, attempt, err)
	}
	return heavyRan(jobs), nil
}

// heavyRedMarker records, in a comment main-watch writes on a light
// episode's ticket, that a heavy run stayed red in it: from then on the
// episode is heavy.
const heavyRedMarker = "<!-- main-watch:heavy-red -->"

// markedHeavy says whether a red episode's ticket reads heavy: its red run
// was heavy (or its marker predates the weight), or a comment main-watch
// wrote carries the heavy-red marker.
func markedHeavy(st redState, own []string) bool {
	return st.Weight != weightLight || slices.ContainsFunc(own, func(c string) bool { return strings.Contains(c, heavyRedMarker) })
}

// episodeHeavy says whether only a heavy green run clears a red episode: its
// ticket reads heavy (markedHeavy), or main's runs show a heavy run that
// stayed red in it since (heavyRedSince), so a heavy-red marker whose comment
// failed to post is not lost while main's run listing still holds that run.
// A light green run never ran the heavy legs, so it proves nothing about a
// heavy failure. runs is main's witness runs, listed here when nil.
func (w *Watcher) episodeHeavy(ctx context.Context, st redState, own []string, runs []Run) (bool, error) {
	if markedHeavy(st, own) {
		return true, nil
	}
	if runs == nil {
		var err error
		if runs, err = w.witnessRuns(ctx); err != nil {
			return false, err
		}
	}
	return w.heavyRedSince(ctx, runs, st)
}

// heavyRedSince says whether main's runs show a heavy run that stayed red in
// a light episode since its red run: a run of main started no earlier than the
// ticket's red run whose rerun stayed red, or whose first attempt was red and
// whose green rerun left unproven a job it failed, and whose failing attempt
// ran the heavy layer — the runs regression records with the heavy-red marker. The
// ticket's own red run is not set apart: the ticket weighed it light. A run
// red on its first attempt only (never rerun: a newer run judges main) is not
// one: its red is not confirmed.
func (w *Watcher) heavyRedSince(ctx context.Context, runs []Run, st redState) (bool, error) {
	for _, r := range runs {
		if r.CreatedAt.Before(st.Since) || r.Attempt <= 1 {
			continue
		}
		attempt := r.Attempt
		switch {
		case red(r.Conclusion):
		case r.Conclusion == "success":
			first, err := w.GH.Attempt(ctx, r.ID, 1)
			if err != nil {
				return false, fmt.Errorf("weigh run %d: %w", r.ID, err)
			}
			if !red(first.Conclusion) {
				continue
			}
			left, err := w.unproven(ctx, r)
			if err != nil {
				return false, fmt.Errorf("weigh run %d: %w", r.ID, err)
			}
			if len(left) == 0 {
				continue
			}
			attempt = 1
		default:
			continue
		}
		isHeavy, err := w.heavyAt(ctx, r, attempt)
		if err != nil {
			return false, err
		}
		if isHeavy {
			return true, nil
		}
	}
	return false, nil
}

// heavySuspects is why a light episode's ticket names no suspect of a heavy
// failure.
const heavySuspects = "the suspects of a heavy failure reach back to the last heavy green run, which this ticket does not name"

// upgradeNote says, in the comment that makes a light episode heavy, where
// its revert step stands: a proposal main-watch opened (its ticket's opened
// marker, or the open or merged pull request from a suspect's revert branch
// when the record failed), a refusal, or no step yet. From then on the clock
// proposes nothing new: it watches a recorded proposal, records an unrecorded
// one, and refuses an episode that has none.
func (w *Watcher) upgradeNote(ctx context.Context, st redState, own []string) (string, error) {
	n, err := w.openedProposal(ctx, st, own)
	if err != nil {
		return "", err
	}
	switch {
	case n != 0:
		return fmt.Sprintf("main-watch already opened #%d, the revert proposal of this episode's light suspect, and opens no other: %s, so that suspect alone is not known to be the heavy failure's culprit.", n, heavySuspects), nil
	case slices.ContainsFunc(own, func(c string) bool { return strings.Contains(c, revertRefusedMarker) }):
		return "The revert step already ran and proposed no revert, and main-watch proposes none for this episode: " + heavySuspects + ".", nil
	}
	return "main-watch proposes no revert for this episode: " + heavySuspects + ".", nil
}

// openedProposal returns the number of the revert proposal main-watch opened
// for a red episode, or 0: the one an opened marker on its ticket names, else
// the open or merged pull request from a suspect's revert branch, which a
// record that failed leaves unnamed.
func (w *Watcher) openedProposal(ctx context.Context, st redState, own []string) (int, error) {
	for _, c := range own {
		if m := revertMarker.FindStringSubmatch(c); m != nil && m[1] != "" {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				return 0, fmt.Errorf("revert marker %q: %w", m[0], err)
			}
			return n, nil
		}
	}
	pr, _, found, err := w.standingRevert(ctx, st)
	if err != nil || !found {
		return 0, err
	}
	return pr.Number, nil
}

// standingRevert returns the revert proposal of a single-suspect red episode
// that still stands — open, or merged by a person — read from its suspect's
// revert branch, with that suspect. The revert step opens a branch only for an
// episode of one suspect, so an episode of several reads none: a proposal on
// one of their branches was opened for another episode.
func (w *Watcher) standingRevert(ctx context.Context, st redState) (PullRequest, int, bool, error) {
	if len(st.Suspects) != 1 {
		return PullRequest{}, 0, false, nil
	}
	for _, s := range st.Suspects {
		pr, found, err := w.GH.PullRequestFrom(ctx, revertBranch(s))
		if err != nil {
			return PullRequest{}, 0, false, err
		}
		if found && (pr.MergedAt != nil || pr.State == "open") {
			return pr, s, true, nil
		}
	}
	return PullRequest{}, 0, false, nil
}

func weightOf(heavy bool) string {
	if heavy {
		return weightHeavy
	}
	return weightLight
}

var redMarker = regexp.MustCompile(`<!-- main-watch:red (\{.*?\}) -->`)

// redTicket returns the open main-red ticket main-watch filed and its state,
// or ok=false. Two open ones (a lost race) resolve to the lowest number.
func redTicket(issues []Issue) (Issue, redState, bool, error) {
	var found []Issue
	for _, is := range issues {
		if ownIssue(is) && redMarker.MatchString(is.Body) {
			found = append(found, is)
		}
	}
	if len(found) == 0 {
		return Issue{}, redState{}, false, nil
	}
	is := slices.MinFunc(found, func(a, b Issue) int { return a.Number - b.Number })
	st, err := redStateOf(is)
	if err != nil {
		return Issue{}, redState{}, false, err
	}
	return is, st, true, nil
}

// redStateOf reads the state a main-red ticket main-watch filed records in
// its marker.
func redStateOf(is Issue) (redState, error) {
	var st redState
	if err := json.Unmarshal([]byte(redMarker.FindStringSubmatch(is.Body)[1]), &st); err != nil {
		return redState{}, fmt.Errorf("main-red ticket #%d: unreadable marker: %w", is.Number, err)
	}
	return st, nil
}

func runMarker(run Run) string {
	return fmt.Sprintf("<!-- main-watch:run %d/%d -->", run.ID, run.Attempt)
}

// handled says whether an issue already records this run attempt, in its
// body or a comment main-watch wrote.
func handled(is Issue, comments []Comment, run Run) bool {
	m := runMarker(run)
	if ownIssue(is) && strings.Contains(is.Body, m) {
		return true
	}
	for _, c := range ownComments(comments) {
		if strings.Contains(c, m) {
			return true
		}
	}
	return false
}

// regression files a run that stayed red on its rerun, or whose green rerun
// left unproven the jobs its first attempt failed: a main-red ticket naming
// the failing tests and the suspects, or a comment on the one open. A run with
// unproven jobs names the failures of its first attempt, the only one that
// saw them.
func (w *Watcher) regression(ctx context.Context, run Run, unproven []Job) error {
	attempt := run.Attempt
	why := "failed on main and again on its rerun: a regression, not a flake"
	still := "after its rerun"
	if len(unproven) > 0 {
		attempt = 1
		still = fmt.Sprintf("attempt %d concluded green without passing %s, which attempt 1 failed", run.Attempt, notPassed(unproven, run.Attempt))
		why = fmt.Sprintf("failed on main on attempt 1, and its %s: the failures are not proven flakes, so main-watch treats them as a regression", still)
	}
	issues, err := w.GH.OpenIssues(ctx)
	if err != nil {
		return err
	}
	ticket, st, open, err := redTicket(issues)
	if err != nil {
		return err
	}
	if open {
		comments, err := w.GH.Comments(ctx, ticket.Number)
		if err != nil {
			return err
		}
		if handled(ticket, comments, run) {
			w.say("run %d: already recorded on #%d", run.ID, ticket.Number)
			return nil
		}
		fails, err := w.failures(ctx, run, attempt)
		if err != nil {
			return err
		}
		upgrade := ""
		// The marker alone decides here: the runs-read upgrade (heavyRedSince)
		// would count this very run, and the marker is what this comment writes.
		if !markedHeavy(st, ownComments(comments)) {
			isHeavy, err := w.heavyAt(ctx, run, attempt)
			if err != nil {
				return err
			}
			if isHeavy {
				note, err := w.upgradeNote(ctx, st, ownComments(comments))
				if err != nil {
					return err
				}
				upgrade = "This run ran the heavy layer: from now on only a green run that runs it too closes this ticket. " + note + "\n" + heavyRedMarker + "\n"
			}
		}
		body := fmt.Sprintf("Still red on run %s (commit %s), %s.\n\n%s\nmain-watch: %s\n%s\n%s", run.HTMLURL, short(run.HeadSHA), still, failureList(fails), w.SelfURL, runMarker(run), upgrade)
		w.say("run %d: main still red, recorded on #%d", run.ID, ticket.Number)
		return w.GH.Comment(ctx, ticket.Number, body)
	}
	fails, err := w.failures(ctx, run, attempt)
	if err != nil {
		return err
	}
	isHeavy, err := w.heavyAt(ctx, run, attempt)
	if err != nil {
		return err
	}
	st = redState{Run: run.ID, SHA: run.HeadSHA, Since: run.CreatedAt, Suspects: []int{}, Weight: weightOf(isHeavy)}
	// A heavy red's suspects start from the last green run that ran the
	// heavy layer too: a light green run since never ran the failing legs.
	kind := "green run"
	if isHeavy {
		kind = "heavy green run"
	}
	var suspects string
	green, found, err := w.lastGreen(ctx, run, isHeavy)
	if err != nil {
		return err
	}
	if found {
		commits, err := w.GH.Compare(ctx, green.HeadSHA, run.HeadSHA)
		if err != nil {
			return err
		}
		st.GreenSHA = green.HeadSHA
		st.Suspects = suspectPRs(commits)
		st.Unattributed = unattributed(commits)
		suspects = fmt.Sprintf("Merged since the last %s %s (commit %s):", kind, green.HTMLURL, short(green.HeadSHA))
		for _, n := range st.Suspects {
			suspects += fmt.Sprintf(" #%d", n)
		}
		if len(st.Suspects) == 0 {
			suspects += " no pull request"
		}
		if len(st.Unattributed) > 0 {
			suspects += fmt.Sprintf(". Commits naming no pull request: %s", strings.Join(st.Unattributed, ", "))
		}
	} else {
		suspects = fmt.Sprintf("No %s of main among the last completed ones: the suspects are unknown.", kind)
	}
	testsNamed := slices.ContainsFunc(fails, func(f jobFailure) bool { return f.Package != "" })
	hung := slices.ContainsFunc(fails, func(f jobFailure) bool { return f.Hang != "" })
	blame := blameOf(found, testsNamed, hung, st)
	// A run whose rerun concluded green never proves a change turned main
	// red: its episode is never reverted, whatever a later run shows.
	if len(unproven) > 0 {
		st.Unproven = true
		blame = unprovenBlame
	}
	st.Revertable = blame == ""
	revert := ""
	if st.Revertable {
		revert = fmt.Sprintf("If main is still red %s after this run started, main-watch proposes a revert of #%d, the only change merged since the last %s: a pull request it does not arm, which a person merges or closes.", revertDelay, st.Suspects[0], kind)
	} else {
		revert = "main-watch will NOT revert anything: " + blame
	}
	closes := "This ticket closes itself on the next green run of main."
	if isHeavy {
		closes = "This run ran the heavy layer: this ticket closes itself on the next green run of main that runs it too. A light green run, which skips the heavy legs, does not close it."
	}
	state, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := w.ensureLabel(ctx); err != nil {
		return err
	}
	title := fmt.Sprintf("main red: 🧪 Tests failing on main since %s", short(run.HeadSHA))
	body := fmt.Sprintf("Run %s %s.\n\n%s\n%s\n\n%s\n\n%s\n\nOpened by main-watch: %s\n\n<!-- main-watch:red %s -->\n%s\n",
		run.HTMLURL, why, failureList(fails), suspects, revert, closes, w.SelfURL, state, runMarker(run))
	is, err := w.GH.CreateIssue(ctx, title, body, []string{label})
	if err != nil {
		return err
	}
	w.say("run %d: main red, filed #%d (suspects %v)", run.ID, is.Number, st.Suspects)
	return nil
}

func failureList(fails []jobFailure) string {
	if len(fails) == 0 {
		return "No go test FAIL line in the failed jobs' logs: an infrastructure or workflow failure.\n"
	}
	var b strings.Builder
	b.WriteString("Failing:\n")
	for _, f := range fails {
		if f.Hang != "" {
			fmt.Fprintf(&b, "- job [%s](%s) hung: %s\n", f.Job.Name, f.Job.HTMLURL, f.Hang)
			continue
		}
		test := f.Test
		if test == "" {
			test = "(the package itself: build, setup or a panic outside a test)"
		}
		fmt.Fprintf(&b, "- `%s` `%s` — job [%s](%s)\n", f.Package, test, f.Job.Name, f.Job.HTMLURL)
	}
	return b.String()
}

// blameOf says why a red episode's revert would be a guess, or "" when the
// blame is unambiguous: a failing test is named and the suspect range holds
// exactly one pull request and no other commit. Several suspects are never
// ranked against each other (the most recent merge is not the likeliest
// culprit: a train lands several pull requests at once, and a heavy red spans
// every merge since the last heavy run), so main-watch hands them to a person.
func blameOf(found, testsNamed, hung bool, st redState) string {
	switch {
	case !testsNamed && hung:
		return "a job hung and no failing test or package is named in the logs, so main-watch cannot tell which change to blame."
	case !testsNamed:
		return "no failing test or package is named in the logs (an infrastructure failure, twice), so no change is to blame."
	case !found:
		return "no suspect pull request is known."
	}
	return rangeBlame(st)
}

// rangeBlame says why a suspect range names no single culprit, or "" when it
// holds exactly one pull request and no commit outside one.
func rangeBlame(st redState) string {
	switch {
	case len(st.Unattributed) > 0:
		return fmt.Sprintf("the range since the last green run holds commit(s) %s, naming no pull request (a release or a direct push), so reverting a suspect may not undo the change that turned main red.", strings.Join(st.Unattributed, ", "))
	case len(st.Suspects) == 0:
		return "no suspect pull request is known."
	case len(st.Suspects) > 1:
		return fmt.Sprintf("%d pull requests landed since the last green run (%s), and main-watch cannot tell which one turned main red.", len(st.Suspects), suspectList(st.Suspects))
	}
	return ""
}

var prRef = regexp.MustCompile(`\(#([1-9][0-9]*)\)\s*$`)

// unattributed lists, by short sha, the commits of a range whose subject
// names no pull request.
func unattributed(commits []Commit) []string {
	var out []string
	for _, c := range commits {
		if !prRef.MatchString(strings.SplitN(c.Message, "\n", 2)[0]) {
			out = append(out, short(c.SHA))
		}
	}
	return out
}

// suspectPRs lists the pull requests a range of main's commits landed, each
// once, from the `(#N)` a squash merge appends to its subject line. Commits
// without one (a release, a direct push) name no pull request.
func suspectPRs(commits []Commit) []int {
	var out []int
	for _, c := range commits {
		subject := strings.SplitN(c.Message, "\n", 2)[0]
		if m := prRef.FindStringSubmatch(subject); m != nil {
			n, err := strconv.Atoi(m[1])
			if err == nil && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	slices.Sort(out)
	return out
}

// mainRuns lists the eligible runs of main, whatever their status, newest
// first by run number — the workflow's own monotonic counter, never the
// listing's order.
func (w *Watcher) mainRuns(ctx context.Context) ([]Run, error) {
	all, err := w.GH.MainRuns(ctx)
	if err != nil {
		return nil, err
	}
	var out []Run
	for _, r := range all {
		if w.eligible(r) == nil {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b Run) int { return b.RunNumber - a.RunNumber })
	return out, nil
}

// witness says whether a run of main, listed by GH.MainRuns, is one main-watch
// reads as a verdict on main: an eligible run, or a green workflow_dispatch
// run of the watched workflow on main from this repository. scripts/ci/
// heavy-gate.sh counts a green dispatch run as a green heavy run, so
// main-watch reads one too — as a green verdict once its rerun, if any,
// passed every job its first attempt failed (provenGreen), which heavy-gate
// does not check. A dispatch run is only read: never rerun, never filed, and
// its red is no verdict (no rerun ever judged it).
func (w *Watcher) witness(r Run) bool {
	if w.eligible(r) == nil {
		return true
	}
	dispatched := r
	dispatched.Event = "push"
	return r.Event == "workflow_dispatch" && w.eligible(dispatched) == nil && r.Conclusion == "success"
}

// witnessRuns lists the runs of main witness accepts, whatever their
// status, newest first by run number: the workflow's run number counts every
// event's runs.
func (w *Watcher) witnessRuns(ctx context.Context) ([]Run, error) {
	all, err := w.GH.MainRuns(ctx)
	if err != nil {
		return nil, err
	}
	var out []Run
	for _, r := range all {
		if w.witness(r) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b Run) int { return b.RunNumber - a.RunNumber })
	return out, nil
}

// provenGreen says whether a green run is a green verdict: its latest
// attempt passed every job its first attempt failed (unproven lists none).
func (w *Watcher) provenGreen(ctx context.Context, r Run) (bool, error) {
	if r.Conclusion != "success" {
		return false, nil
	}
	left, err := w.unproven(ctx, r)
	if err != nil {
		return false, err
	}
	return len(left) == 0, nil
}

// newerRun returns the newest eligible run of main started after run,
// whatever its status: when there is one, run is not main's newest and is
// never rerun, whatever the watched workflow's concurrency keying.
func (w *Watcher) newerRun(ctx context.Context, run Run) (Run, bool, error) {
	runs, err := w.mainRuns(ctx)
	if err != nil {
		return Run{}, false, err
	}
	if len(runs) > 0 && runs[0].RunNumber > run.RunNumber {
		return runs[0], true, nil
	}
	return Run{}, false, nil
}

// verdict says whether a run's latest attempt says something about main:
// completed green or red, not cancelled, skipped or still running.
func verdict(r Run) bool {
	return r.Status == "completed" && (r.Conclusion == "success" || red(r.Conclusion))
}

// lastGreen is the newest green verdict on main started before run (a green
// run whose rerun left a failed job unproven is none); with heavyOnly, the
// newest one that ran the heavy layer.
func (w *Watcher) lastGreen(ctx context.Context, run Run, heavyOnly bool) (Run, bool, error) {
	runs, err := w.witnessRuns(ctx)
	if err != nil {
		return Run{}, false, err
	}
	for _, r := range runs {
		if !verdict(r) || r.Conclusion != "success" || r.RunNumber >= run.RunNumber {
			continue
		}
		proven, err := w.provenGreen(ctx, r)
		if err != nil {
			return Run{}, false, err
		}
		if !proven {
			continue
		}
		if heavyOnly {
			isHeavy, err := w.heavy(ctx, r)
			if err != nil {
				return Run{}, false, err
			}
			if !isHeavy {
				continue
			}
		}
		return r, true, nil
	}
	return Run{}, false, nil
}

// episodeVerdict is the newest run of runs that speaks for a red episode:
// the newest that completed green or red, and for a heavy episode the newest
// of those that ran the heavy layer — a light run since says nothing about
// the heavy legs. A green run whose rerun left a failed job unproven is no
// verdict. A red run whose jobs cannot be read is passed over, said in the
// log; a green one stops the clock this pass (an error): passing over it could
// read an older red as main's state while main is green.
func (w *Watcher) episodeVerdict(ctx context.Context, runs []Run, heavyOnly bool) (Run, bool, error) {
	light := 0
	for _, r := range runs {
		if !verdict(r) {
			continue
		}
		if r.Conclusion == "success" {
			proven, err := w.provenGreen(ctx, r)
			if err != nil {
				return Run{}, false, fmt.Errorf("the clock stops this pass: green run %d cannot be proven: %w", r.ID, err)
			}
			if !proven {
				w.say("run %d passed over: green, but its rerun did not pass every job its first attempt failed, so main is not known green", r.ID)
				continue
			}
		}
		if heavyOnly {
			isHeavy, err := w.heavy(ctx, r)
			if err != nil && r.Conclusion == "success" {
				return Run{}, false, fmt.Errorf("the clock stops this pass: green run %d cannot be weighed: %w", r.ID, err)
			}
			if err != nil {
				w.say("run %d passed over: %v", r.ID, err)
				continue
			}
			if !isHeavy {
				light++
				continue
			}
		}
		if light > 0 {
			w.say("%d newer light run(s) of main passed over: they skip the heavy layer, so they say nothing about a heavy red episode", light)
		}
		return r, true, nil
	}
	return Run{}, false, nil
}

// green closes the open main-red ticket when a run started no earlier than
// the red one it records comes back green — for a heavy episode, a run that
// ran the heavy layer — and first closes every revert pull request of the
// episode still open, armed or not, but one main-watch closed before and a
// person reopened: main is green without it. A green rerun
// that left unproven a job its first attempt failed closes nothing: main is
// not known green.
func (w *Watcher) green(ctx context.Context, run Run) error {
	issues, err := w.GH.OpenIssues(ctx)
	if err != nil {
		return err
	}
	ticket, st, open, err := redTicket(issues)
	if err != nil || !open {
		return err
	}
	if run.CreatedAt.Before(st.Since) {
		w.say("run %d is green but started before the red run %d of #%d: main is not known green", run.ID, st.Run, ticket.Number)
		return nil
	}
	unproven, err := w.unproven(ctx, run)
	if err != nil {
		return err
	}
	if len(unproven) > 0 {
		w.say("run %d is green but its attempt %d did not pass %s, which attempt 1 did not pass either (failed, timed out or cancelled): main is not known green, #%d stays open", run.ID, run.Attempt, notPassed(unproven, run.Attempt), ticket.Number)
		return nil
	}
	comments, err := w.GH.Comments(ctx, ticket.Number)
	if err != nil {
		return err
	}
	heavyOnly, err := w.episodeHeavy(ctx, st, ownComments(comments), nil)
	if err != nil {
		return err
	}
	if heavyOnly {
		isHeavy, err := w.heavy(ctx, run)
		if err != nil {
			return err
		}
		if !isHeavy {
			w.say("run %d is green but light: it skipped the heavy layer, so it does not clear the heavy red episode #%d; a green run that runs the heavy layer does", run.ID, ticket.Number)
			return nil
		}
	}
	reverts, err := w.episodeReverts(ctx, ticket, st, comments)
	if err != nil {
		return err
	}
	reverted := ""
	for _, n := range reverts {
		pr, err := w.GH.PullRequest(ctx, n)
		if err != nil {
			return err
		}
		switch {
		case pr.MergedAt != nil:
			reverted += fmt.Sprintf(" The revert %s is already merged.", pr.HTMLURL)
		case pr.State != "open":
			reverted += fmt.Sprintf(" The revert %s is already closed.", pr.HTMLURL)
		default:
			reopened, err := w.reopened(ctx, pr)
			if err != nil {
				return err
			}
			if reopened {
				w.say("run %d: %s: main-watch closed it once and a person reopened it: main-watch leaves it open", run.ID, pr.HTMLURL)
				reverted += fmt.Sprintf(" The revert %s, which a person reopened after main-watch closed it, stays open.", pr.HTMLURL)
				continue
			}
			if err := w.GH.ClosePullRequest(ctx, n); err != nil {
				return err
			}
			if err := w.GH.Comment(ctx, n, fmt.Sprintf("main is green again without this revert: run %s (commit %s). main-watch closes it; the reverted change stays. %s\n\nmain-watch: %s\n%s\n", run.HTMLURL, short(run.HeadSHA), reopenStays, w.SelfURL, revertClosedMarker)); err != nil {
				return err
			}
			w.say("run %d: main green again, closed the revert %s", run.ID, pr.HTMLURL)
			reverted += fmt.Sprintf(" Closed the revert %s, no longer needed.", pr.HTMLURL)
		}
	}
	body := fmt.Sprintf("main is green again: run %s (commit %s).%s Closing.\n\nmain-watch: %s\n%s\n", run.HTMLURL, short(run.HeadSHA), reverted, w.SelfURL, runMarker(run))
	if err := w.GH.Comment(ctx, ticket.Number, body); err != nil {
		return err
	}
	w.say("run %d: main green again, closing #%d", run.ID, ticket.Number)
	return w.GH.CloseIssue(ctx, ticket.Number)
}

// episodeReverts lists, by number, the revert pull requests of a red
// episode: those its ticket's markers name, and those opened from the revert
// branch of one of its suspects (the only branches revert pushes), which a
// marker that failed to post leaves unnamed.
func (w *Watcher) episodeReverts(ctx context.Context, ticket Issue, st redState, comments []Comment) ([]int, error) {
	var out []int
	for _, c := range ownComments(comments) {
		m := revertMarker.FindStringSubmatch(c)
		if m == nil || m[1] == "" {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, fmt.Errorf("#%d: revert marker %q: %w", ticket.Number, m[0], err)
		}
		out = append(out, n)
	}
	for _, s := range st.Suspects {
		pr, found, err := w.GH.PullRequestFrom(ctx, revertBranch(s))
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, pr.Number)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// rangeIsOnly says why the range from the episode's last green run to its red
// run is not exactly the suspect's merge commit, or "" when it is.
func (w *Watcher) rangeIsOnly(ctx context.Context, st redState, suspect PullRequest) (string, error) {
	if st.GreenSHA == "" {
		return "the ticket records no green run, so the range of changes is unknown.", nil
	}
	commits, err := w.GH.Compare(ctx, st.GreenSHA, st.SHA)
	if err != nil {
		return "", err
	}
	shas := make([]string, len(commits))
	for i, c := range commits {
		shas[i] = short(c.SHA)
	}
	if len(commits) != 1 || commits[0].SHA != suspect.MergeCommitSHA {
		return fmt.Sprintf("the range %s..%s holds %d commit(s) (%s), not exactly #%d's merge commit %s, so reverting #%d may not undo the change that turned main red.", short(st.GreenSHA), short(st.SHA), len(commits), strings.Join(shas, ", "), suspect.Number, short(suspect.MergeCommitSHA), suspect.Number), nil
	}
	return "", nil
}

// revertBranch is the branch revert pushes to undo a suspect.
func revertBranch(suspect int) string {
	return revertPrefix + strconv.Itoa(suspect)
}

// revertMarker records the revert step of a red episode: opened (with the
// revert pull request's number) or refused.
var revertMarker = regexp.MustCompile(`<!-- main-watch:revert-(?:opened #([1-9][0-9]*)|refused) -->`)

// revertRefusedMarker records a revert step that proposed no revert.
const revertRefusedMarker = "<!-- main-watch:revert-refused -->"

func revertOpenedMarker(n int) string {
	return fmt.Sprintf("<!-- main-watch:revert-opened #%d -->", n)
}

// unarmedMarker records, on a ticket or on the pull request itself, that
// pull request n lost its arming when its auto-merge timeline held events
// items: a later loss, after a person armed it again, lengthens the timeline
// and is a new one.
func unarmedMarker(n, events int) string {
	return fmt.Sprintf("<!-- main-watch:unarmed #%d/%d -->", n, events)
}

// Sweep is the scheduled pass. It judges main's newest run (a workflow_run
// event main-watch missed is caught here, and judging a run twice changes
// nothing), then ticks the revert clock and closes the revert proposals no
// open ticket claims on a green main. It then watches the open quarantine
// pull requests: a failure of either part never skips the other.
func (w *Watcher) Sweep(ctx context.Context) error {
	return errors.Join(w.sweepMain(ctx), w.watchQuarantines(ctx))
}

// sweepMain judges main's newest eligible run, then ticks the revert clock
// and closes the revert proposals no open ticket claims on a green main: a
// failed step never skips the next.
func (w *Watcher) sweepMain(ctx context.Context) error {
	runs, err := w.witnessRuns(ctx)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(runs, func(r Run) bool { return w.eligible(r) == nil })
	if at < 0 {
		w.say("no run of %s on main", watchedPath)
		return nil
	}
	return errors.Join(w.handle(ctx, runs[at]), w.clock(ctx, runs, runs[at]), w.closeUnclaimedReverts(ctx, runs))
}

// tick runs the revert clock after the judgement of one run, so every
// completed push or schedule run of the watched workflow on main moves the
// clock, whether or not the schedule fires; then it closes the revert
// proposals no open ticket claims on a green main.
func (w *Watcher) tick(ctx context.Context, judged Run) error {
	runs, err := w.witnessRuns(ctx)
	if err != nil {
		return err
	}
	return errors.Join(w.clock(ctx, runs, judged), w.closeUnclaimedReverts(ctx, runs))
}

// revertPrefix names the branches of main-watch's revert proposals.
const revertPrefix = branchPrefix + "revert-"

// closeUnclaimedReverts closes every open revert proposal of this repository
// that no open main-red ticket claims — by an opened marker in a comment
// main-watch wrote on the ticket, or as the revert branch of one of its
// suspects — and that main-watch never closed before (a person who reopens
// one decides), once main is green: its newest verdict and its newest heavy
// verdict are both proven green runs, read by strictVerdict, which passes
// over no run it cannot read nor a green run left unproven: no ticket's
// red-run date guards this path. Both are read because the weight of the
// episode that opened an unclaimed proposal is not known. green closes the
// proposals of the ticket it closes; a ticket a person closed by hand leaves
// its proposal to this pass.
func (w *Watcher) closeUnclaimedReverts(ctx context.Context, runs []Run) error {
	prs, err := w.GH.OpenPullRequests(ctx)
	if err != nil {
		return err
	}
	var proposals []PullRequest
	for _, pr := range prs {
		if strings.HasPrefix(pr.Head.Ref, revertPrefix) && pr.Head.Repo != nil && pr.Head.Repo.FullName == w.Repo {
			proposals = append(proposals, pr)
		}
	}
	if len(proposals) == 0 {
		return nil
	}
	numbers, branches, err := w.claimedReverts(ctx)
	if err != nil {
		return err
	}
	proposals = slices.DeleteFunc(proposals, func(pr PullRequest) bool { return numbers[pr.Number] || branches[pr.Head.Ref] })
	var unclaimed []PullRequest
	for _, pr := range proposals {
		reopened, err := w.reopened(ctx, pr)
		if err != nil {
			return err
		}
		if reopened {
			w.say("%s: main-watch closed it once and a person reopened it: main-watch leaves it open", pr.HTMLURL)
			continue
		}
		unclaimed = append(unclaimed, pr)
	}
	proposals = unclaimed
	if len(proposals) == 0 {
		return nil
	}
	latest, why, err := w.strictVerdict(ctx, runs, false)
	if err != nil {
		return fmt.Errorf("%d revert proposal(s) no open ticket claims stay open this pass: %w", len(proposals), err)
	}
	if why == "" && latest.Conclusion != "success" {
		why = fmt.Sprintf("main's newest run %d is red", latest.ID)
	}
	if why != "" {
		w.say("%d revert proposal(s) no open ticket claims stay open: %s", len(proposals), why)
		return nil
	}
	latestHeavy, why, err := w.strictVerdict(ctx, runs, true)
	if err != nil {
		return fmt.Errorf("%d revert proposal(s) no open ticket claims stay open this pass: %w", len(proposals), err)
	}
	if why == "" && latestHeavy.Conclusion != "success" {
		why = fmt.Sprintf("main's newest heavy run %d is red", latestHeavy.ID)
	}
	if why != "" {
		w.say("%d revert proposal(s) no open ticket claims stay open: %s", len(proposals), why)
		return nil
	}
	green := fmt.Sprintf("main's newest run %s (commit %s), which ran the heavy layer, is green", latest.HTMLURL, short(latest.HeadSHA))
	if latestHeavy.ID != latest.ID {
		green = fmt.Sprintf("main's newest run %s (commit %s) and its newest heavy run %s (commit %s) are green", latest.HTMLURL, short(latest.HeadSHA), latestHeavy.HTMLURL, short(latestHeavy.HeadSHA))
	}
	for _, pr := range proposals {
		if err := w.GH.ClosePullRequest(ctx, pr.Number); err != nil {
			return err
		}
		if err := w.GH.Comment(ctx, pr.Number, fmt.Sprintf("main is green again without this revert: %s, and no open `main red` ticket claims this proposal. main-watch closes it; the reverted change stays. %s\n\nmain-watch: %s\n%s\n", green, reopenStays, w.SelfURL, revertClosedMarker)); err != nil {
			return err
		}
		w.say("closed the revert %s: main green, no open ticket claims it", pr.HTMLURL)
	}
	return nil
}

// revertClosedMarker records, on a revert proposal, that main-watch closed
// it: a person who reopens it decides, and main-watch does not close it again.
const revertClosedMarker = "<!-- main-watch:revert-closed -->"

// reopened says whether main-watch closed an open revert proposal once: a
// person reopened it, and it is theirs.
func (w *Watcher) reopened(ctx context.Context, pr PullRequest) (bool, error) {
	comments, err := w.GH.Comments(ctx, pr.Number)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(ownComments(comments), func(c string) bool { return strings.Contains(c, revertClosedMarker) }), nil
}

// reopenStays tells a person what reopening a proposal main-watch closed does.
const reopenStays = "If a person reopens it, main-watch leaves it open."

// strictVerdict is the newest run of runs that is main's verdict, read for
// closing a proposal no ticket guards: the newest that completed green or red,
// and with heavyOnly the newest of those that ran the heavy layer. Unlike
// episodeVerdict it passes over nothing it cannot read: a run whose jobs it
// cannot read, red or green, is an error, and a green run whose rerun left a
// failed job unproven ends the search with no verdict (why says so), whatever
// layer its latest attempt ran. why is empty when a verdict is found.
func (w *Watcher) strictVerdict(ctx context.Context, runs []Run, heavyOnly bool) (Run, string, error) {
	for _, r := range runs {
		if !verdict(r) {
			continue
		}
		if r.Conclusion == "success" {
			proven, err := w.provenGreen(ctx, r)
			if err != nil {
				return Run{}, "", fmt.Errorf("green run %d cannot be proven: %w", r.ID, err)
			}
			if !proven {
				return Run{}, fmt.Sprintf("run %d is green, but its rerun did not pass every job its first attempt failed, so main is not known green", r.ID), nil
			}
		}
		if heavyOnly {
			isHeavy, err := w.heavy(ctx, r)
			if err != nil {
				return Run{}, "", fmt.Errorf("run %d cannot be weighed: %w", r.ID, err)
			}
			if !isHeavy {
				continue
			}
		}
		return r, "", nil
	}
	if heavyOnly {
		return Run{}, "main's run listing holds no heavy run that completed green or red", nil
	}
	return Run{}, "main's run listing holds no run that completed green or red", nil
}

// claimedReverts reads the revert proposals the open main-red tickets
// main-watch filed claim: by number, those an opened marker in a comment
// main-watch wrote names; by branch, the revert branches of their suspects.
func (w *Watcher) claimedReverts(ctx context.Context) (map[int]bool, map[string]bool, error) {
	issues, err := w.GH.OpenIssues(ctx)
	if err != nil {
		return nil, nil, err
	}
	numbers, branches := map[int]bool{}, map[string]bool{}
	for _, is := range issues {
		if !ownIssue(is) || !redMarker.MatchString(is.Body) {
			continue
		}
		st, err := redStateOf(is)
		if err != nil {
			return nil, nil, err
		}
		for _, s := range st.Suspects {
			branches[revertBranch(s)] = true
		}
		comments, err := w.GH.Comments(ctx, is.Number)
		if err != nil {
			return nil, nil, err
		}
		for _, c := range ownComments(comments) {
			m := revertMarker.FindStringSubmatch(c)
			if m == nil || m[1] == "" {
				continue
			}
			n, err := strconv.Atoi(m[1])
			if err != nil {
				return nil, nil, fmt.Errorf("#%d: revert marker %q: %w", is.Number, m[0], err)
			}
			numbers[n] = true
		}
	}
	return numbers, branches, nil
}

// clock is the revert clock of the open red episode. It reads the episode's
// verdict, the newest run that speaks for it (episodeVerdict): green closes
// the episode, red past revertDelay reverts, and once the revert step ran it
// watches the revert's arming. judged is the run handle just judged: its
// green verdict is already handled.
func (w *Watcher) clock(ctx context.Context, runs []Run, judged Run) error {
	issues, err := w.GH.OpenIssues(ctx)
	if err != nil {
		return err
	}
	ticket, st, open, err := redTicket(issues)
	if err != nil || !open {
		return err
	}
	comments, err := w.GH.Comments(ctx, ticket.Number)
	if err != nil {
		return err
	}
	own := ownComments(comments)
	heavyOnly, err := w.episodeHeavy(ctx, st, own, runs)
	if err != nil {
		return err
	}
	latest, found, err := w.episodeVerdict(ctx, runs, heavyOnly)
	if err != nil {
		return err
	}
	if !found {
		kind := "run"
		if heavyOnly {
			kind = "heavy run"
		}
		w.say("#%d: no %s of %s on main completed green or red", ticket.Number, kind, watchedPath)
		return nil
	}
	if latest.Conclusion == "success" {
		if latest.ID == judged.ID {
			return nil // handle judged this green run
		}
		return w.green(ctx, latest)
	}
	if slices.ContainsFunc(own, revertMarker.MatchString) {
		w.say("#%d: the revert step already ran for this red episode", ticket.Number)
		return w.watchReverts(ctx, ticket, own)
	}
	if age := w.Now().Sub(st.Since); age < revertDelay {
		w.say("#%d: main red for %s, the revert waits until %s", ticket.Number, age.Round(time.Minute), revertDelay)
		return nil
	}
	// A light episode is upgraded by a heavy run that stayed red in it: the
	// marker its comment carries, or that run read from main's runs
	// (heavyRedSince), so the rule holds when the marker's comment failed to
	// post, as long as main's run listing still holds that run.
	upgraded := st.Weight == weightLight && heavyOnly
	return w.revert(ctx, ticket, st, upgraded)
}

// watchReverts tells the red ticket, once per loss, that an open revert its
// markers name lost its arming after the ticket recorded it: the merge
// queue drops a pull request on its own (failed checks, a conflict), and
// main-watch never arms a revert again.
func (w *Watcher) watchReverts(ctx context.Context, ticket Issue, own []string) error {
	for _, c := range own {
		m := revertMarker.FindStringSubmatch(c)
		if m == nil || m[1] == "" {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return fmt.Errorf("#%d: revert marker %q: %w", ticket.Number, m[0], err)
		}
		pr, err := w.GH.PullRequest(ctx, n)
		if err != nil {
			return err
		}
		if pr.State != "open" || pr.MergedAt != nil {
			continue
		}
		a, err := w.armingOf(ctx, pr)
		if err != nil {
			return err
		}
		if !a.lost() {
			continue
		}
		if err := w.tellLost(ctx, "The revert", "main-watch never arms a revert proposal", pr, a, []int{ticket.Number}); err != nil {
			return err
		}
	}
	return nil
}

// quarantinePrefix names the branches of main-watch's quarantine pull
// requests.
const quarantinePrefix = branchPrefix + "quarantine-run-"

// watchQuarantines reads every open quarantine pull request main-watch
// opened: one never armed (its flake pass failed to arm it, and no later
// pass of its run comes) is armed; one that lost its arming is told, once
// per loss, on the open tickets of its rows, and never armed again.
func (w *Watcher) watchQuarantines(ctx context.Context) error {
	prs, err := w.GH.OpenPullRequests(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, pr := range prs {
		if !strings.HasPrefix(pr.Head.Ref, quarantinePrefix) || pr.Head.Repo == nil || pr.Head.Repo.FullName != w.Repo {
			continue
		}
		errs = append(errs, w.watchQuarantine(ctx, pr))
	}
	return errors.Join(errs...)
}

func (w *Watcher) watchQuarantine(ctx context.Context, pr PullRequest) error {
	a, err := w.armingOf(ctx, pr)
	if err != nil {
		return err
	}
	if a.never {
		if err := w.GH.EnableAutoMerge(ctx, pr); err != nil {
			return fmt.Errorf("arm the quarantine %s: %w", pr.HTMLURL, err)
		}
		w.say("%s was never armed: armed", pr.HTMLURL)
		return nil
	}
	if !a.lost() {
		return nil
	}
	tickets, err := w.quarantineTickets(ctx, pr)
	if err != nil {
		return err
	}
	if len(tickets) == 0 {
		return w.tellLostOnItself(ctx, pr, a)
	}
	return w.tellLost(ctx, "The quarantine pull request", "main-watch does not arm it again", pr, a, tickets)
}

// tellLostOnItself tells a quarantine pull request that adds no row under an
// open ticket (its tickets are closed, or main already lists its rows), once
// per loss, that it lost its arming: no ticket is left to tell, and the
// nightly quarantine witness reddens on a row whose ticket is closed, so it
// asks for the pull request to be closed.
func (w *Watcher) tellLostOnItself(ctx context.Context, pr PullRequest, a arming) error {
	marker := unarmedMarker(pr.Number, a.events)
	comments, err := w.GH.Comments(ctx, pr.Number)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(ownComments(comments), func(c string) bool { return strings.Contains(c, marker) }) {
		return nil
	}
	body := fmt.Sprintf("This quarantine pull request is no longer armed: %s. It adds no row under an open ticket, so main-watch tells no ticket and does not arm it again: close it.\n\nmain-watch: %s\n%s\n", a.note, w.SelfURL, marker)
	if err := w.GH.Comment(ctx, pr.Number, body); err != nil {
		return err
	}
	w.say("%s: %s, and it adds no row under an open ticket: told the pull request", pr.HTMLURL, a.says)
	return nil
}

// quarantineTickets lists the open tickets of the rows a quarantine pull
// request adds: the rows on its branch that main's list lacks. A row main
// dropped after the branch was cut is on the branch too, but its ticket is
// closed (the list removes a row in the change that closes its ticket), so
// keeping open tickets only leaves it out.
func (w *Watcher) quarantineTickets(ctx context.Context, pr PullRequest) ([]int, error) {
	mainSHA, err := w.GH.MainSHA(ctx)
	if err != nil {
		return nil, err
	}
	onMain, _, err := w.GH.File(ctx, quarantineFile, mainSHA)
	if err != nil {
		return nil, err
	}
	onBranch, _, err := w.GH.File(ctx, quarantineFile, pr.Head.Ref)
	if err != nil {
		return nil, err
	}
	issues, err := w.GH.OpenIssues(ctx)
	if err != nil {
		return nil, err
	}
	open := map[int]bool{}
	for _, is := range issues {
		open[is.Number] = true
	}
	listed := quarantinedRows(onMain)
	var out []int
	for _, line := range strings.Split(string(onBranch), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 2 || listed[f[0]+"\t"+f[1]] {
			continue
		}
		if len(f) < 3 {
			return nil, fmt.Errorf("%s on %s: row %q names no ticket", quarantineFile, pr.Head.Ref, line)
		}
		n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(f[2]), "#"))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%s on %s: row %q: ticket %q is not #N", quarantineFile, pr.Head.Ref, line, f[2])
		}
		if !open[n] {
			continue
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// tellLost tells each ticket, once per loss, that pr lost its arming as a
// reads it; rearm says what main-watch does about the arming.
func (w *Watcher) tellLost(ctx context.Context, what, rearm string, pr PullRequest, a arming, tickets []int) error {
	marker := unarmedMarker(pr.Number, a.events)
	for _, n := range tickets {
		comments, err := w.GH.Comments(ctx, n)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(ownComments(comments), func(c string) bool { return strings.Contains(c, marker) }) {
			continue
		}
		body := fmt.Sprintf("%s %s is no longer armed: %s. %s: merge it, arm it again, or close it.\n\nmain-watch: %s\n%s\n", what, pr.HTMLURL, a.note, rearm, w.SelfURL, marker)
		if err := w.GH.Comment(ctx, n, body); err != nil {
			return err
		}
		w.say("#%d: told %s lost its arming: %s", n, pr.HTMLURL, a.says)
	}
	return nil
}

func (w *Watcher) refuseRevert(ctx context.Context, ticket Issue, reason string) error {
	w.say("#%d: no revert: %s", ticket.Number, reason)
	body := fmt.Sprintf("main has been red for more than %s and main-watch does NOT revert: %s A person takes it from here.\n\nmain-watch: %s\n%s\n", revertDelay, reason, w.SelfURL, revertRefusedMarker)
	return w.GH.Comment(ctx, ticket.Number, body)
}

// mainWatchChange says whether a pull request is a revert or one of
// main-watch's own: neither is ever reverted, so a red revert cannot start a
// revert loop.
func mainWatchChange(pr PullRequest) bool {
	t := strings.ToLower(pr.Title)
	return strings.HasPrefix(pr.Head.Ref, branchPrefix) || strings.HasPrefix(t, "revert") || strings.HasPrefix(pr.Head.Ref, "revert-")
}

// upgradedBlame is why a light episode a heavy run kept red gets no revert
// proposal.
const upgradedBlame = "a heavy run stayed red in this light episode, and the suspects of a heavy failure reach back to the last heavy green run, which this ticket does not name: its light suspect alone is not known to be the culprit."

// revert proposes the revert of a red episode's lone suspect: it opens the
// revert pull request and never arms it, a person merges or closes it. One
// commit in the range does not prove it the culprit (an environment red, a
// date, an external service also turn main red), so the merge is a person's
// judgement. upgraded says a heavy run stayed red in a light episode. It
// refuses, on the ticket, every episode whose blame is not one pull request
// proven to be the whole range since the last green run of its weight.
func (w *Watcher) revert(ctx context.Context, ticket Issue, st redState, upgraded bool) error {
	// An earlier pass that opened the revert proposal of this single-suspect
	// episode, then failed to record it, left its pull request: the record is
	// finished, as the pull request stands (open, or merged by a person, its
	// branch then deleted), before any refusal reason is read — a heavy run
	// that kept the light episode red since does not take back a proposal that
	// is open for a person, and a refusal beside it would say no revert exists.
	// An episode of several suspects reads no branch here (standingRevert).
	if prev, suspect, found, err := w.standingRevert(ctx, st); err != nil {
		return err
	} else if found {
		return w.recordRevert(ctx, ticket, PullRequest{Number: suspect}, prev)
	}
	switch {
	case st.Unproven:
		return w.refuseRevert(ctx, ticket, unprovenBlame)
	case st.Weight == "":
		return w.refuseRevert(ctx, ticket, "this ticket records no weight (it predates main-watch weighing runs), so its suspects may start from a light green run, short of a heavy red's range.")
	case upgraded:
		return w.refuseRevert(ctx, ticket, upgradedBlame)
	case !st.Revertable:
		return w.refuseRevert(ctx, ticket, "the red run named no failing test, or its suspects name no single culprit.")
	}
	// The ticket's own verdict is read again here, so a ticket filed before
	// the single-culprit rule never reverts a guess either.
	if why := rangeBlame(st); why != "" {
		return w.refuseRevert(ctx, ticket, why)
	}
	var merged []PullRequest
	var notPRs []int
	for _, n := range st.Suspects {
		pr, err := w.GH.PullRequest(ctx, n)
		if he := (*httpError)(nil); errors.As(err, &he) && he.Status == http.StatusNotFound {
			notPRs = append(notPRs, n)
			continue
		}
		if err != nil {
			return err
		}
		if pr.MergedAt != nil && pr.MergeCommitSHA != "" {
			merged = append(merged, pr)
		}
	}
	// A `(#N)` naming an issue is a commit that landed outside a pull
	// request: no pull request's revert undoes it.
	if len(notPRs) > 0 {
		verb := "is not a pull request"
		if len(notPRs) > 1 {
			verb = "are not pull requests"
		}
		return w.refuseRevert(ctx, ticket, fmt.Sprintf("%s %s: a commit landed outside one, and main-watch cannot revert it.", suspectList(notPRs), verb))
	}
	if len(merged) == 0 {
		return w.refuseRevert(ctx, ticket, "none of the suspects is a merged pull request.")
	}
	suspect := merged[0]
	if mainWatchChange(suspect) {
		return w.refuseRevert(ctx, ticket, fmt.Sprintf("the only suspect #%d is itself a revert or a main-watch change.", suspect.Number))
	}
	// A `(#N)` in a subject is a claim anyone pushing to main can write: the
	// range is read again from git, and the suspect is reverted only when it
	// is that range's one commit.
	if why, err := w.rangeIsOnly(ctx, st, suspect); err != nil {
		return err
	} else if why != "" {
		return w.refuseRevert(ctx, ticket, why)
	}
	branch := revertBranch(suspect.Number)
	// standingRevert found no open or merged pull request from the branch, so
	// one found here was closed unmerged: declined by a person.
	prev, found, err := w.GH.PullRequestFrom(ctx, branch)
	if err != nil {
		return err
	}
	if found {
		return w.refuseRevert(ctx, ticket, fmt.Sprintf("the earlier revert of #%d, %s, was closed unmerged.", suspect.Number, prev.HTMLURL))
	}
	exists, err := w.GH.BranchExists(ctx, branch)
	if err != nil {
		return err
	}
	if exists {
		return w.refuseRevert(ctx, ticket, fmt.Sprintf("branch %s already exists: an earlier revert attempt of #%d did not finish.", branch, suspect.Number))
	}
	if err := w.Git.Revert(ctx, suspect.MergeCommitSHA, branch); err != nil {
		if errors.Is(err, errRevertDoesNotApply) {
			return w.refuseRevert(ctx, ticket, fmt.Sprintf("reverting #%d (%s): %v.", suspect.Number, short(suspect.MergeCommitSHA), err))
		}
		return err
	}
	title := "revert: " + suspect.Title
	kind := "green run"
	if st.Weight == weightHeavy {
		kind = "heavy green run"
	}
	body := fmt.Sprintf("Reverts #%d (%s).\n\nA revert PROPOSAL: main-watch does not arm it, a person merges it or closes it. main has been red for more than %s (#%d, first red run %d on %s), and #%d is the only change that landed since the last %s: the range %s..%s holds its merge commit alone. One commit in the range does not prove it the culprit: an environment red, a date or an external service also turns main red. Check that #%d can affect the failing tests before merging. To keep #%d, close this pull request and fix main. %s\n\nOpened by main-watch: %s\n",
		suspect.Number, short(suspect.MergeCommitSHA), revertDelay, ticket.Number, st.Run, short(st.SHA), suspect.Number, kind, short(st.GreenSHA), short(st.SHA), suspect.Number, suspect.Number, closesOnGreen(ticket.Number, suspect.Number), w.SelfURL)
	pr, err := w.GH.CreatePullRequest(ctx, branch, title, body)
	if err != nil {
		return err
	}
	// A proposal whose record fails is found again through its branch: by
	// the next sweep, which finishes the record, and by green, so a lost
	// marker never leaves it open on a green main.
	return w.recordRevert(ctx, ticket, suspect, pr)
}

// recordRevert records a revert proposal on the ticket, with the marker that
// ends the revert step, as pr stands, and tells the suspect: merged (a
// person merged it), or open, for a person to merge or close.
func (w *Watcher) recordRevert(ctx context.Context, ticket Issue, suspect, pr PullRequest) error {
	if pr.MergedAt != nil {
		if err := w.GH.Comment(ctx, ticket.Number, fmt.Sprintf("The revert %s of #%d, the only suspect, is merged.\n\nmain-watch: %s\n%s\n", pr.HTMLURL, suspect.Number, w.SelfURL, revertOpenedMarker(pr.Number))); err != nil {
			return err
		}
		if err := w.GH.Comment(ctx, suspect.Number, fmt.Sprintf("main has been red for more than %s since this pull request landed (#%d): main-watch proposed its revert, and the revert %s is merged.\n\nmain-watch: %s\n", revertDelay, ticket.Number, pr.HTMLURL, w.SelfURL)); err != nil {
			return err
		}
		w.say("#%d: recorded %s reverting #%d, merged", ticket.Number, pr.HTMLURL, suspect.Number)
		return nil
	}
	if err := w.GH.Comment(ctx, ticket.Number, fmt.Sprintf("Opened %s, a revert proposal of #%d, the only suspect. main-watch does not arm it: a person merges it, or closes it and fixes main. One commit in the range does not prove it the culprit: check that #%d can affect the failing tests before merging. %s\n\nmain-watch: %s\n%s\n", pr.HTMLURL, suspect.Number, suspect.Number, closesOnGreen(ticket.Number, suspect.Number), w.SelfURL, revertOpenedMarker(pr.Number))); err != nil {
		return err
	}
	if err := w.GH.Comment(ctx, suspect.Number, fmt.Sprintf("main has been red for more than %s since this pull request landed (#%d): main-watch proposes its revert, %s, and does not arm it: a person merges it or closes it. If a fix turns main green first, main-watch closes the revert.\n\nmain-watch: %s\n", revertDelay, ticket.Number, pr.HTMLURL, w.SelfURL)); err != nil {
		return err
	}
	w.say("#%d: proposed %s reverting #%d; main-watch does not arm it", ticket.Number, pr.HTMLURL, suspect.Number)
	return nil
}

// closesOnGreen says when main-watch closes a revert proposal it leaves open:
// green closes the proposals of the ticket it closes, and
// closeUnclaimedReverts those no open ticket claims.
func closesOnGreen(ticket, suspect int) string {
	return fmt.Sprintf("While it is open, main-watch closes it once main is green again: on the green run that closes #%d, or another open `main red` ticket that names #%d among its suspects or records this proposal; once no open ticket does, when main's newest run and its newest heavy run are both green.", ticket, suspect)
}

func suspectList(ns []int) string {
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = "#" + strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}

// quarantinedRows indexes the list's rows by `package<TAB>test`.
func quarantinedRows(list []byte) map[string]bool {
	rows := map[string]bool{}
	for _, line := range strings.Split(string(list), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) >= 2 {
			rows[f[0]+"\t"+f[1]] = true
		}
	}
	return rows
}

func appendRows(list []byte, rows []string) []byte {
	out := string(list)
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return []byte(out + strings.Join(rows, "\n") + "\n")
}

func short(sha string) string {
	if len(sha) > 9 {
		return sha[:9]
	}
	return sha
}
