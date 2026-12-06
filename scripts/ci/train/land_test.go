package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeGitHub squashes on the fixture's bare origin the way GitHub does: the
// three-way merge of the pull request's head onto main, one parent, main
// advanced — and refuses a head that is not the pinned one. Like gh, its
// Merge returns nil without merging a pull request already in a merge queue.
type fakeGitHub struct {
	t        *testing.T
	f        *fixture
	prs      map[int]PR
	queue    []int
	merged   map[int]string // PR → its merge commit
	merges   []int
	bodies   map[int]string
	comments map[int]string
	cancels  []string
	// autoMerge armed per pull request; disabled records DisableAutoMerge.
	autoMerge map[int]bool
	disabled  []int
	// disarmNoop makes DisableAutoMerge exit 0 and leave it armed.
	disarmNoop bool
	// queued pull requests make Merge a silent no-op, as gh does for a pull
	// request already in a merge queue.
	queued map[int]bool
	// tamper lands a commit whose tree is not the merge.
	tamper bool
	// interleave lands another commit on main just before the squash.
	interleave bool
	// afterMerge runs right after a squash lands (a release pushed then).
	afterMerge func(n int)
	// headLag[n] reads keep returning the old head after a branch update.
	headLag map[int]int
	seen    map[int]string
	// failReadAfterMerge makes PullRequest fail once n merged.
	failReadAfterMerge map[int]bool
	// onRead runs at every PullRequest read (a push slipped in mid-landing).
	onRead func(n int)
	// errAfterMerge makes Merge squash, then report an error (a 502 after
	// the mutation went through).
	errAfterMerge map[int]bool
	// refuseWithPush: another push lands on main and GitHub refuses the
	// merge ("Base branch was modified") without merging.
	refuseWithPush map[int]bool
	// lateMerge: GitHub answers a timeout, then finishes the merge before
	// its next read of the pull request.
	lateMerge    map[int]bool
	pendingMerge map[int]string
	pendingReads map[int]int
	// mergedReadLag: main carries n's squash, but GitHub's read-back still
	// says not merged.
	mergedReadLag map[int]bool
	// refuseBreakRemote: GitHub refuses, and main can no longer be read.
	refuseBreakRemote map[int]bool
	// statuses holds the commit statuses per sha; every pull request's head
	// starts with a green revi/review. statusReads records each sha read.
	statuses    map[string][]CommitStatus
	statusReads []string
}

func newFakeGitHub(t *testing.T, f *fixture, prs []PR) *fakeGitHub {
	g := &fakeGitHub{t: t, f: f, prs: map[int]PR{}, merged: map[int]string{}, bodies: map[int]string{}, comments: map[int]string{},
		autoMerge: map[int]bool{}, queued: map[int]bool{}, headLag: map[int]int{}, seen: map[int]string{}, failReadAfterMerge: map[int]bool{}, errAfterMerge: map[int]bool{},
		refuseWithPush: map[int]bool{}, lateMerge: map[int]bool{}, pendingMerge: map[int]string{}, refuseBreakRemote: map[int]bool{},
		pendingReads: map[int]int{}, mergedReadLag: map[int]bool{}, statuses: map[string][]CommitStatus{}}
	for _, pr := range prs {
		g.prs[pr.Number] = pr
		g.statuses[pr.HeadSHA] = []CommitStatus{{ID: 1, Context: reviContext, State: "success"}}
	}
	return g
}

func (g *fakeGitHub) CommitStatuses(_ context.Context, sha string) ([]CommitStatus, error) {
	g.statusReads = append(g.statusReads, sha)
	return slices.Clone(g.statuses[sha]), nil
}

func (g *fakeGitHub) originGit(args ...string) (string, error) {
	out, err := (&gitRunner{}).run(context.Background(), g.f.origin, args...)
	return strings.TrimSpace(out), err
}

func (g *fakeGitHub) PullRequest(_ context.Context, n int) (PR, error) {
	pr, ok := g.prs[n]
	if !ok {
		return PR{}, fmt.Errorf("no pull request #%d", n)
	}
	if g.onRead != nil {
		g.onRead(n)
	}
	if head, ok := g.pendingMerge[n]; ok && g.pendingReads[n] >= 2 {
		delete(g.pendingMerge, n)
		if err := g.squash(n, head, "late merge", ""); err != nil {
			return PR{}, err
		}
	}
	if _, done := g.merged[n]; done && g.failReadAfterMerge[n] {
		return PR{}, errors.New("HTTP 502")
	}
	head, err := g.originGit("rev-parse", "refs/heads/"+pr.HeadRef)
	if err != nil {
		return PR{}, err
	}
	if prev, ok := g.seen[n]; ok && prev != head && g.headLag[n] > 0 {
		g.headLag[n]--
		head = prev
	} else {
		g.seen[n] = head
	}
	pr.HeadSHA = head
	pr.AutoMerge = g.autoMerge[n]
	if _, ok := g.pendingMerge[n]; ok {
		g.pendingReads[n]++
	}
	if mc, done := g.merged[n]; done && !g.mergedReadLag[n] {
		pr.State, pr.Merged, pr.MergeCommit = "merged", true, mc
	}
	return pr, nil
}

func (g *fakeGitHub) CommitMessages(_ context.Context, n int) ([]string, error) {
	return []string{fmt.Sprintf("change %d\n\nCo-Authored-By: Someone <s@example.com>", n), "fixup\n\nco-authored-by: someone <S@example.com>"}, nil
}

// QueueEntries: the queue the test set, plus — once a merge happened — the
// pull requests that entered the queue mid-landing.
func (g *fakeGitHub) QueueEntries(context.Context) ([]int, error) {
	q := slices.Clone(g.queue)
	if len(g.merges) > 0 {
		for n, in := range g.queued {
			if in {
				q = append(q, n)
			}
		}
	}
	return q, nil
}

func (g *fakeGitHub) DisableAutoMerge(_ context.Context, n int) error {
	if !g.disarmNoop {
		g.autoMerge[n] = false
	}
	g.disabled = append(g.disabled, n)
	return nil
}

func (g *fakeGitHub) pushOnMain(subject string) {
	g.t.Helper()
	main, err := g.originGit("rev-parse", "refs/heads/main")
	if err != nil {
		g.t.Fatal(err)
	}
	tree, err := g.originGit("rev-parse", main+"^{tree}")
	if err != nil {
		g.t.Fatal(err)
	}
	c, err := g.originGit("commit-tree", tree, "-p", main, "-m", subject)
	if err != nil {
		g.t.Fatal(err)
	}
	if _, err := g.originGit("update-ref", "refs/heads/main", c, main); err != nil {
		g.t.Fatal(err)
	}
}

func (g *fakeGitHub) Merge(ctx context.Context, n int, headSHA, subject, body string) error {
	if g.queued[n] {
		return nil
	}
	switch {
	case g.refuseWithPush[n]:
		g.pushOnMain("chore(release): v9.9.9")
		return errors.New("GraphQL: Base branch was modified. Review and try the merge again. (mergePullRequest)")
	case g.lateMerge[n]:
		g.pendingMerge[n] = headSHA
		return errors.New("GraphQL: timeout (mergePullRequest)")
	case g.refuseBreakRemote[n]:
		mustGit(g.t, g.f.dir, "remote", "set-url", "origin", "/nonexistent/origin.git")
		return errors.New("GraphQL: Head branch was modified. Review and try the merge again. (mergePullRequest)")
	}
	return g.mergeNow(ctx, n, headSHA, subject, body)
}

// squash applies the merge on origin the way GitHub does.
func (g *fakeGitHub) squash(n int, headSHA, subject, body string) error {
	main, err := g.originGit("rev-parse", "refs/heads/main")
	if err != nil {
		return err
	}
	tree, err := g.originGit("merge-tree", "--write-tree", "--no-messages", main, headSHA)
	if err != nil {
		return fmt.Errorf("#%d is not mergeable: %w", n, err)
	}
	commit, err := g.originGit("commit-tree", strings.SplitN(tree, "\n", 2)[0], "-p", main, "-m", subject+"\n\n"+body)
	if err != nil {
		return err
	}
	if _, err := g.originGit("update-ref", "refs/heads/main", commit, main); err != nil {
		return err
	}
	g.merged[n] = commit
	g.merges = append(g.merges, n)
	return nil
}

func (g *fakeGitHub) mergeNow(ctx context.Context, n int, headSHA, subject, body string) error {
	pr, err := g.PullRequest(ctx, n)
	if err != nil {
		return err
	}
	if pr.HeadSHA != headSHA {
		return fmt.Errorf("head of #%d is %s, not %s", n, pr.HeadSHA, headSHA)
	}
	if g.interleave {
		g.pushOnMain("chore: release")
	}
	main, err := g.originGit("rev-parse", "refs/heads/main")
	if err != nil {
		return err
	}
	tree, err := g.originGit("merge-tree", "--write-tree", "--no-messages", main, headSHA)
	if err != nil {
		return fmt.Errorf("#%d is not mergeable: %w", n, err)
	}
	tree = strings.SplitN(tree, "\n", 2)[0]
	if g.tamper {
		if tree, err = g.originGit("rev-parse", main+"^{tree}"); err != nil {
			return err
		}
	}
	commit, err := g.originGit("commit-tree", tree, "-p", main, "-m", subject+"\n\n"+body)
	if err != nil {
		return err
	}
	if _, err := g.originGit("update-ref", "refs/heads/main", commit, main); err != nil {
		return err
	}
	g.merged[n] = commit
	g.merges = append(g.merges, n)
	g.bodies[n] = body
	if g.afterMerge != nil {
		g.afterMerge(n)
	}
	if g.errAfterMerge[n] {
		return errors.New("HTTP 502: Bad Gateway")
	}
	return nil
}

func (g *fakeGitHub) CancelPullRequestRuns(_ context.Context, sha string) (int, error) {
	g.cancels = append(g.cancels, sha)
	return 1, nil
}

func (g *fakeGitHub) Comment(_ context.Context, n int, body string) error {
	g.comments[n] = body
	return nil
}

func greenLot(t *testing.T, f *fixture, prs []PR) *Report {
	t.Helper()
	rep, err := f.train(&markerGate{}).Run(context.Background(), f.base, prs)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Verdict != verdictGreen {
		t.Fatalf("fixture lot is %s, want green", rep.Verdict)
	}
	return rep
}

func lander(f *fixture, gh GitHub) *Lander {
	// MergeWait is short so the paths that end "not merged" stay fast; their
	// outcome does not depend on it. A test whose merge DOES arrive after
	// some reads raises it: a wall-clock bound shorter than a loaded runner's
	// reads is a flake, not a check. HeadWait only bounds a success path.
	return &Lander{Dir: f.dir, Remote: "origin", Git: &gitRunner{}, GH: gh, Log: io.Discard, HeadPoll: time.Millisecond, HeadWait: time.Minute, MergeWait: 50 * time.Millisecond}
}

func originMain(t *testing.T, f *fixture) (commit, tree string) {
	t.Helper()
	return mustGit(t, f.origin, "rev-parse", "refs/heads/main"), mustGit(t, f.origin, "rev-parse", "refs/heads/main^{tree}")
}

func threePRs(f *fixture) []PR {
	return []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"}), f.pr(3, map[string]string{"d.txt": "d\n"})}
}

func TestLandMergesEachPullRequestOntoTheGatedTree(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := threePRs(f)
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	if err := lander(f, gh).Land(context.Background(), rep); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(gh.merges) != "[1 2 3]" || len(rep.Landed) != 3 {
		t.Fatalf("merges %v, landed %d — want 1, 2, 3 in order", gh.merges, len(rep.Landed))
	}
	_, tree := originMain(t, f)
	if tree != rep.Steps[2].Tree {
		t.Fatalf("main's tree %s, want the gated %s", tree, rep.Steps[2].Tree)
	}
	for i, l := range rep.Landed {
		if !l.Verified || l.Tree != rep.Steps[i].Tree || l.Merge != gh.merged[l.PR] || l.UpdatedBranch {
			t.Errorf("landing %d: %+v, want verified on the gated tree, merge = GitHub's merge commit, no branch update", i, l)
		}
	}
	body := gh.bodies[2]
	if !strings.Contains(body, "Landing-Train: t-test") || strings.Count(strings.ToLower(body), "co-authored-by: someone <s@example.com>") != 3 {
		t.Fatalf("squash body:\n%s\nwant the train trailer and the co-author once in the last paragraph (plus the two bullets)", body)
	}
	last := body[strings.LastIndex(body, "\n\n")+2:]
	if !strings.HasPrefix(last, "Landing-Train:") || strings.Count(strings.ToLower(last), "co-authored-by") != 1 {
		t.Fatalf("last paragraph %q: want Landing-Train then one deduplicated co-author", last)
	}
	if len(gh.comments) != 3 || len(gh.cancels) != 3 || rep.Witnessed == "" {
		t.Fatalf("comments %d, cancels %v, witness %q — want one comment and one cancel per pull request, and the witness hint", len(gh.comments), gh.cancels, rep.Witnessed)
	}
}

// An earlier landing that stopped before landing anything leaves its reason
// in the report. The landing that then succeeds leaves none: a lot that
// landed carries no stale stop beside it.
func TestLandLeavesNoStaleStopNextToALotThatLanded(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := threePRs(f)
	rep := greenLot(t, f, prs)
	rep.Unlanded = "stopped before #1: its auto-merge was re-armed"
	if err := lander(f, newFakeGitHub(t, f, prs)).Land(context.Background(), rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Landed) != 3 || rep.Unlanded != "" {
		t.Fatalf("landed %d, unlanded %q — want the lot landed and the earlier stop gone", len(rep.Landed), rep.Unlanded)
	}
}

func TestLandCarriesTheTrainsResolutionOntoTheBranch(t *testing.T) {
	f := newFixture(t, map[string]string{"docs/a.md": "a\n", "docs/z.md": "z\n"})
	prs := []PR{f.pr(1, map[string]string{"docs/b.md": "b\n"}), f.pr(2, map[string]string{"docs/c.md": "c\n"})}
	rep := greenLot(t, f, prs)
	if len(rep.Steps[1].Regenerated) == 0 {
		t.Fatal("fixture: #2's step regenerated nothing, the test needs a golden conflict")
	}
	gh := newFakeGitHub(t, f, prs)
	gh.headLag[2] = 3 // GitHub reports the update a few reads late
	if err := lander(f, gh).Land(context.Background(), rep); err != nil {
		t.Fatal(err)
	}
	_, tree := originMain(t, f)
	if tree != rep.Steps[1].Tree {
		t.Fatalf("main's tree %s, want the gated %s", tree, rep.Steps[1].Tree)
	}
	if !rep.Landed[1].UpdatedBranch || rep.Landed[0].UpdatedBranch {
		t.Fatalf("landings %+v: want only #2's branch updated", rep.Landed)
	}
	branch := mustGit(t, f.origin, "rev-parse", "refs/heads/pr-2")
	if branch == prs[1].HeadSHA {
		t.Fatal("#2's branch was not updated")
	}
	if _, code, _ := (&gitRunner{}).runCode(context.Background(), f.origin, "merge-base", "--is-ancestor", prs[1].HeadSHA, branch); code != 0 {
		t.Fatal("#2's updated branch does not descend from its head")
	}
	// Both the author's head and the update are swept for runs.
	if !slices.Contains(gh.cancels, prs[1].HeadSHA) || !slices.Contains(gh.cancels, branch) {
		t.Fatalf("cancels %v, want #2's head and its update", gh.cancels)
	}
}

func TestLandRefusesBeforeTouchingAnything(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *fixture, gh *fakeGitHub, rep *Report, prs []PR)
		want  string
	}{
		{"main moved", func(t *testing.T, f *fixture, gh *fakeGitHub, _ *Report, _ []PR) { gh.pushOnMain("chore: release") }, "main moved"},
		{"queue busy", func(_ *testing.T, _ *fixture, gh *fakeGitHub, _ *Report, _ []PR) { gh.queue = []int{42} }, "merge queue"},
		{"head moved", func(t *testing.T, f *fixture, _ *fakeGitHub, _ *Report, prs []PR) {
			mustGit(t, f.seed, "checkout", "--quiet", "-B", "pr-2", prs[1].HeadSHA)
			writeFiles(t, f.seed, map[string]string{"late.txt": "x\n"})
			mustGit(t, f.seed, "add", "-A")
			mustGit(t, f.seed, "commit", "--quiet", "-m", "late push")
			mustGit(t, f.seed, "push", "--quiet", "--force", "origin", "HEAD:refs/heads/pr-2")
		}, "#2 moved"},
		{"retargeted", func(_ *testing.T, _ *fixture, gh *fakeGitHub, _ *Report, _ []PR) {
			pr := gh.prs[2]
			pr.BaseRef = "release"
			gh.prs[2] = pr
		}, "#2 targets"},
		{"turned draft", func(_ *testing.T, _ *fixture, gh *fakeGitHub, _ *Report, _ []PR) {
			pr := gh.prs[1]
			pr.Draft = true
			gh.prs[1] = pr
		}, "#1 is a draft"},
		{"closed", func(_ *testing.T, _ *fixture, gh *fakeGitHub, _ *Report, _ []PR) {
			pr := gh.prs[1]
			pr.State = "closed"
			gh.prs[1] = pr
		}, "#1 is closed"},
		{"not green", func(_ *testing.T, _ *fixture, _ *fakeGitHub, rep *Report, _ []PR) { rep.Verdict = verdictRed }, "not green"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, map[string]string{"a.txt": "a\n"})
			prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
			rep := greenLot(t, f, prs)
			gh := newFakeGitHub(t, f, prs)
			tc.setup(t, f, gh, rep, prs)
			before, _ := originMain(t, f)
			err := lander(f, gh).Land(context.Background(), rep)
			if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, errPartial) {
				t.Fatalf("err %v, want a refusal containing %q, not a partial landing", err, tc.want)
			}
			after, _ := originMain(t, f)
			if len(gh.merges) != 0 || after != before || len(gh.comments) != 0 {
				t.Fatalf("merges %v, comments %d, main %s → %s: a refusal must touch nothing", gh.merges, len(gh.comments), short(before), short(after))
			}
		})
	}
}

func TestLandDisarmsAutoMergeOnTheLot(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := threePRs(f)
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.autoMerge[2] = true
	if err := lander(f, gh).Land(context.Background(), rep); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(gh.disabled) != "[2]" || fmt.Sprint(gh.merges) != "[1 2 3]" {
		t.Fatalf("disarmed %v, merges %v — want #2 disarmed before the lot lands", gh.disabled, gh.merges)
	}
}

func TestLandDisarmVerification(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := threePRs(f)
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.autoMerge[3] = true
	gh.disarmNoop = true
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "still armed") || len(gh.merges) != 0 {
		t.Fatalf("err %v, merges %v — want a refusal before any merge when disarming did not take", err, gh.merges)
	}
}

// gh exits 0 for a pull request already in a merge queue: the landing must
// read the pull request back, never trust the exit code.
func TestLandStopsWhenGhMergesNothing(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := threePRs(f)
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.queued[2] = true
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "#2: gh exited 0, it does not read merged") || !strings.Contains(err.Error(), "sits in the merge queue") || !strings.Contains(err.Error(), "nothing of it landed") || !errors.Is(err, errPartial) {
		t.Fatalf("err %v, want #2 named as not merged, as a partial landing", err)
	}
	if len(rep.Landed) != 1 || rep.Landed[0].PR != 1 || !rep.Landed[0].Verified || fmt.Sprint(gh.merges) != "[1]" {
		t.Fatalf("landed %+v, merges %v — want only #1, verified", rep.Landed, gh.merges)
	}
}

// A release pushed right after a squash: the landed commit is still named
// exactly, and the next pull request is NOT merged onto a tree nobody gated.
func TestLandStopsBeforeMergingOnceMainMoves(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := threePRs(f)
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.afterMerge = func(n int) {
		if n == 1 {
			gh.pushOnMain("chore: release v9.9.9")
		}
	}
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "stopped before #2") || !strings.Contains(err.Error(), "chore: release v9.9.9") || !errors.Is(err, errPartial) {
		t.Fatalf("err %v, want the landing stopped before #2, naming the release", err)
	}
	if fmt.Sprint(gh.merges) != "[1]" || len(rep.Landed) != 1 || rep.Landed[0].Merge != gh.merged[1] || !rep.Landed[0].Verified {
		t.Fatalf("merges %v, landed %+v — want #1 recorded as GitHub's merge commit %s, verified, and nothing else merged", gh.merges, rep.Landed, short(gh.merged[1]))
	}
	if len(gh.comments) != 1 {
		t.Fatalf("comments %v, want #1's landing comment even though the lot stopped", gh.comments)
	}
}

// A push that slips in between the check and GitHub's squash is caught after
// the fact and named for what it is: an ungated tree on main.
func TestLandNamesAnUngatedTreeWhenSomethingSlipsIn(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.interleave = true
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "landed on main between") || !strings.Contains(err.Error(), "UNGATED") {
		t.Fatalf("err %v, want the foreign commit named and the tree called ungated", err)
	}
	if fmt.Sprint(gh.merges) != "[1]" {
		t.Fatalf("merges %v, want the landing stopped after #1", gh.merges)
	}
}

func TestLandStopsWhenMainDoesNotCarryTheGatedTree(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.tamper = true
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "carries an UNGATED tree") {
		t.Fatalf("err %v, want the tree mismatch named", err)
	}
	if fmt.Sprint(gh.merges) != "[1]" || !strings.Contains(rep.Unlanded, "#1") || rep.Landed[0].Verified {
		t.Fatalf("merges %v, unlanded %q, landed %+v — want the landing stopped right after #1, recorded unverified", gh.merges, rep.Unlanded, rep.Landed)
	}
}

// A push inside the window between the first look at main and the merge —
// here while the merge's own re-read runs — must stop the lot before the
// squash, for the first pull request as for the others.
func TestLandChecksMainRightBeforeEachMerge(t *testing.T) {
	for _, at := range []int{1, 2} {
		f := newFixture(t, map[string]string{"a.txt": "a\n"})
		prs := threePRs(f)
		rep := greenLot(t, f, prs)
		gh := newFakeGitHub(t, f, prs)
		reads := map[int]int{}
		gh.onRead = func(n int) {
			reads[n]++
			// Pre-flight reads each pull request once; the second read of
			// #at is the re-read right before its merge.
			if n == at && reads[n] == 2 {
				gh.pushOnMain("chore: release v9.9.9")
			}
		}
		err := lander(f, gh).Land(context.Background(), rep)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("stopped before #%d: main moved", at)) {
			t.Fatalf("push before #%d's merge: err %v, want the lot stopped before #%d", at, err, at)
		}
		if len(gh.merges) != at-1 {
			t.Fatalf("push before #%d's merge: merges %v — want only the %d before it", at, gh.merges, at-1)
		}
		if strings.Contains(err.Error(), "UNGATED") {
			t.Fatalf("push before #%d's merge: an ungated tree landed: %v", at, err)
		}
	}
}

// gh can report a failure after the merge went through: GitHub's merged
// state, read back, makes it an ordinary landing — verified, and the lot
// goes on.
func TestLandRecordsAMergeThatWentThroughBehindAnError(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.errAfterMerge[1] = true
	if err := lander(f, gh).Land(context.Background(), rep); err != nil {
		t.Fatalf("a merge GitHub completed behind a 502 stopped the lot: %v", err)
	}
	if len(rep.Landed) != 2 || rep.Landed[0].Merge != gh.merged[1] || !rep.Landed[0].Verified {
		t.Fatalf("landed %+v — want #1 verified as %s and the lot complete", rep.Landed, short(gh.merged[1]))
	}
}

// GitHub refuses a merge because another push landed on main meanwhile:
// nothing is credited to the pull request — it is UNCERTAIN, uncommented,
// its runs untouched, and the exit says main changed.
func TestLandNeverCreditsAForeignPushToARefusedMerge(t *testing.T) {
	for _, at := range []int{1, 2} {
		f := newFixture(t, map[string]string{"a.txt": "a\n"})
		prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
		rep := greenLot(t, f, prs)
		gh := newFakeGitHub(t, f, prs)
		gh.refuseWithPush[at] = true
		err := lander(f, gh).Land(context.Background(), rep)
		if err == nil || !errors.Is(err, errPartial) || !strings.Contains(err.Error(), fmt.Sprintf("#%d is UNCERTAIN", at)) || !strings.Contains(err.Error(), "chore(release): v9.9.9") {
			t.Fatalf("at=%d: err %v, want #%d uncertain with the foreign push named, partial", at, err, at)
		}
		for _, l := range rep.Landed {
			if l.PR == at {
				t.Fatalf("at=%d: #%d recorded as landed: %+v", at, at, rep.Landed)
			}
		}
		if !slices.Contains(rep.Uncertain, at) {
			t.Fatalf("at=%d: uncertain %v, want #%d", at, rep.Uncertain, at)
		}
		if _, commented := gh.comments[at]; commented {
			t.Fatalf("at=%d: a comment was posted on the unmerged #%d", at, at)
		}
		if slices.Contains(gh.cancels, prs[at-1].HeadSHA) {
			t.Fatalf("at=%d: #%d's runs were cancelled", at, at)
		}
	}
}

func TestLandWaitsForAMergeGitHubFinishesAfterATimeout(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.lateMerge[1] = true
	l := lander(f, gh)
	// The merge arrives on the third read, whatever the clock: the wait only
	// has to outlast those reads on a loaded runner.
	l.MergeWait = time.Minute
	if err := l.Land(context.Background(), rep); err != nil {
		t.Fatalf("a merge GitHub finished after a timeout stopped the landing: %v", err)
	}
	if len(rep.Landed) != 1 || rep.Landed[0].Merge != gh.merged[1] || !rep.Landed[0].Verified {
		t.Fatalf("landed %+v, want #1 verified as %s", rep.Landed, short(gh.merged[1]))
	}
}

// GitHub never reports the merge although main moved to what looks like
// the squash: nothing is inferred from main's shape — UNCERTAIN.
func TestLandInfersNothingFromMainsShape(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.errAfterMerge[1] = true
	gh.mergedReadLag[1] = true
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !errors.Is(err, errPartial) || !strings.Contains(err.Error(), "#1 is UNCERTAIN") {
		t.Fatalf("err %v, want #1 uncertain", err)
	}
	if len(rep.Landed) != 0 || !slices.Equal(rep.Uncertain, []int{1}) {
		t.Fatalf("landed %+v uncertain %v — want nothing credited from main's shape", rep.Landed, rep.Uncertain)
	}
	// lot.json keeps the review the uncertain landing rested on.
	if want := "#1 is UNCERTAIN (the review it would land on: revi/review success on " + short(prs[0].HeadSHA) + ")"; !strings.Contains(rep.Unlanded, want) {
		t.Fatalf("unlanded %q, want %q", rep.Unlanded, want)
	}
}

// An ungated squash GitHub made behind an error is still a landing GitHub
// reports — and the verification names its tree.
func TestLandNamesAnUngatedSquashBehindAnError(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.errAfterMerge[1] = true
	gh.tamper = true
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !errors.Is(err, errPartial) || !strings.Contains(err.Error(), "UNGATED") {
		t.Fatalf("err %v, want the ungated tree named", err)
	}
}

func TestLandRefusesToRelandAnUncertainReport(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	rep.Uncertain = []int{1}
	gh := newFakeGitHub(t, f, prs)
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "1 uncertain") || len(gh.merges) != 0 {
		t.Fatalf("err %v, merges %v — want an uncertain report refused", err, gh.merges)
	}
}

func TestLandKeepsAnUnreadableOutcomeOutOfTheLandings(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.refuseBreakRemote[1] = true
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !errors.Is(err, errPartial) || !strings.Contains(err.Error(), "UNCERTAIN") {
		t.Fatalf("err %v, want an uncertain, partial stop", err)
	}
	if len(rep.Landed) != 0 || !slices.Equal(rep.Uncertain, []int{1}) || len(gh.comments) != 0 || len(gh.cancels) != 0 {
		t.Fatalf("landed %+v, uncertain %v, comments %d, cancels %v — want #1 uncertain only, no side effect", rep.Landed, rep.Uncertain, len(gh.comments), gh.cancels)
	}
}

func TestLandRecordsTheBranchUpdateWhereverItStops(t *testing.T) {
	f := newFixture(t, map[string]string{"docs/a.md": "a\n", "docs/z.md": "z\n"})
	prs := []PR{f.pr(1, map[string]string{"docs/b.md": "b\n"}), f.pr(2, map[string]string{"docs/c.md": "c\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	reads := 0
	gh.onRead = func(n int) {
		if n != 2 {
			return
		}
		reads++
		// pre-flight 1, the re-read before the push 2, then the reads after
		// the push: push on main at the first of those, once the branch
		// update is done.
		if b := mustGit(t, f.origin, "rev-parse", "refs/heads/pr-2"); b != prs[1].HeadSHA && reads == 3 {
			gh.pushOnMain("chore(release): v9.9.9")
		}
	}
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "stopped before #2") || !strings.Contains(err.Error(), "branches already carrying the train's resolution: #2") {
		t.Fatalf("err %v, want the stop to name #2's rewritten branch", err)
	}
	if len(rep.BranchUpdates) != 1 || rep.BranchUpdates[0].PR != 2 || rep.BranchUpdates[0].From != prs[1].HeadSHA {
		t.Fatalf("branch updates %+v, want #2's push recorded", rep.BranchUpdates)
	}
}

func TestLandSucceedsWhenAReleaseFollowsTheLastLanding(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.afterMerge = func(n int) {
		if n == 2 {
			gh.pushOnMain("chore: release v9.9.9")
		}
	}
	if err := lander(f, gh).Land(context.Background(), rep); err != nil {
		t.Fatalf("a release after the last landing failed the landing: %v", err)
	}
	if rep.Witnessed == "" || len(rep.Landed) != 2 {
		t.Fatalf("witness %q, landed %d — want the full landing recorded", rep.Witnessed, len(rep.Landed))
	}
}

func TestLandRecordsAMergeItCouldNotVerify(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.failReadAfterMerge[1] = true
	saves := 0
	l := lander(f, gh)
	l.Save = func(*Report) error { saves++; return nil }
	err := l.Land(context.Background(), rep)
	if err == nil || !errors.Is(err, errPartial) || !strings.Contains(err.Error(), "reading it back failed") || !strings.Contains(err.Error(), "#1 is UNCERTAIN") {
		t.Fatalf("err %v, want a partial landing that says the read-back failed and #1 is uncertain", err)
	}
	if len(rep.Landed) != 0 || !slices.Equal(rep.Uncertain, []int{1}) || saves == 0 {
		t.Fatalf("landed %+v, uncertain %v, saves %d — want #1 recorded as uncertain, and saved", rep.Landed, rep.Uncertain, saves)
	}
}

func TestLandDryRunPushesAndMergesNothing(t *testing.T) {
	f := newFixture(t, map[string]string{"docs/a.md": "a\n", "docs/z.md": "z\n"})
	prs := []PR{f.pr(1, map[string]string{"docs/b.md": "b\n"}), f.pr(2, map[string]string{"docs/c.md": "c\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.autoMerge[1] = true
	before, _ := originMain(t, f)
	l := lander(f, gh)
	l.DryRun = true
	if err := l.Land(context.Background(), rep); err != nil {
		t.Fatal(err)
	}
	after, _ := originMain(t, f)
	if len(gh.merges) != 0 || after != before || mustGit(t, f.origin, "rev-parse", "refs/heads/pr-2") != prs[1].HeadSHA || len(rep.Landed) != 0 || len(gh.disabled) != 0 || len(gh.comments) != 0 {
		t.Fatalf("a dry run changed something: merges %v, disarmed %v, comments %d, main %s → %s", gh.merges, gh.disabled, len(gh.comments), short(before), short(after))
	}
}

func TestLandReportsAMergeRefusedByGitHub(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	gh := &refusingMerge{fakeGitHub: newFakeGitHub(t, f, prs)}
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "gh failed: GraphQL: Pull request is not mergeable") || !strings.Contains(err.Error(), "nothing of it landed") || errors.Is(err, errPartial) {
		t.Fatalf("err %v, want the refusal named, and not as a partial landing (nothing reached main)", err)
	}
}

type refusingMerge struct{ *fakeGitHub }

func (r *refusingMerge) Merge(context.Context, int, string, string, string) error {
	return errors.New("GraphQL: Pull request is not mergeable")
}

func TestLockLandingIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "land.lock")
	a, err := lockLanding(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockLanding(path); err == nil || !strings.Contains(err.Error(), "another land") {
		t.Fatalf("second lock: %v, want a refusal", err)
	}
	a.Close()
	b, err := lockLanding(path)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	b.Close()
}

// goldenConflictLot is two pull requests whose second step the train
// regenerated: landing #2 pushes the train's resolution onto its branch.
func goldenConflictLot(t *testing.T) (*fixture, []PR) {
	t.Helper()
	f := newFixture(t, map[string]string{"docs/a.md": "a\n", "docs/z.md": "z\n"})
	return f, []PR{f.pr(1, map[string]string{"docs/b.md": "b\n"}), f.pr(2, map[string]string{"docs/c.md": "c\n"})}
}

// A pull request with no review evidence on its gated head refuses the
// whole landing before anything moves: no merge, no branch pushed, no
// auto-merge disarmed, no comment.
func TestLandRefusesAPullRequestWithoutReviewEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []CommitStatus
		body     string // #2's description
		want     string
	}{
		{"no status", nil, "", "revi/review absent"},
		{"pending", []CommitStatus{{ID: 7, Context: reviContext, State: "pending"}}, "", "revi/review pending"},
		{"failure", []CommitStatus{{ID: 7, Context: reviContext, State: "failure"}, {ID: 8, Context: "vetty/review", State: "success"}}, "", "revi/review failure"},
		{"zero rounds", nil, "Fixes a typo.\n\nAdversarial-Rounds: 0 (trivial: typo)\nAdversarial-Model: claude-opus-5", "revi/review absent"},
		{"one round", nil, "Fixes a bug.\n\nAdversarial-Rounds: 1\nAdversarial-Model: claude-opus-5-5", "revi/review absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, prs := goldenConflictLot(t)
			rep := greenLot(t, f, prs)
			if len(rep.Steps[1].Regenerated) == 0 {
				t.Fatal("fixture: #2's step regenerated nothing, the test needs a branch update to refuse before")
			}
			gh := newFakeGitHub(t, f, prs)
			gh.statuses[prs[1].HeadSHA] = tc.statuses
			pr := gh.prs[2]
			pr.Body = tc.body
			gh.prs[2] = pr
			gh.autoMerge[1] = true
			before, _ := originMain(t, f)
			err := lander(f, gh).Land(context.Background(), rep)
			if err == nil || !strings.Contains(err.Error(), "no review evidence for #2 ("+tc.want) || strings.Contains(err.Error(), "#1 (") || errors.Is(err, errPartial) {
				t.Fatalf("err %v, want a refusal naming #2 alone (%s), not a partial landing", err, tc.want)
			}
			after, _ := originMain(t, f)
			branch := mustGit(t, f.origin, "rev-parse", "refs/heads/pr-2")
			if len(gh.merges) != 0 || after != before || len(gh.comments) != 0 || len(gh.disabled) != 0 || branch != prs[1].HeadSHA || len(rep.BranchUpdates) != 0 {
				t.Fatalf("merges %v, comments %d, disarmed %v, main %s → %s, #2's branch %s (gated %s): a refusal must touch nothing", gh.merges, len(gh.comments), gh.disabled, short(before), short(after), short(branch), short(prs[1].HeadSHA))
			}
		})
	}
}

// A local adversarial loop recorded in the description is evidence
// enough, whatever Revi says.
func TestLandAcceptsALoopRecordedInTheDescription(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.statuses[prs[0].HeadSHA] = []CommitStatus{{ID: 3, Context: reviContext, State: "failure"}}
	pr := gh.prs[1]
	pr.Body = "Adds b.\n\nAdversarial-Rounds: 2 local (announced 2, ceiling 4)\nAdversarial-Model: claude-opus-5\n"
	gh.prs[1] = pr
	if err := lander(f, gh).Land(context.Background(), rep); err != nil {
		t.Fatalf("a loop recorded in the description was refused: %v", err)
	}
	want := "local adversarial loop, 2 round(s), model claude-opus-5"
	if len(rep.Landed) != 1 || rep.Landed[0].Review != want || !strings.Contains(gh.bodies[1], "review: "+want+")") {
		t.Fatalf("landed %+v, body:\n%s\nwant the local loop and its model recorded as the evidence", rep.Landed, gh.bodies[1])
	}
}

// The train's resolution pushed onto #2's branch carries no status: the
// landing rests on the evidence of the author's head the train gated, and
// never reads a status anywhere else. That head's status is read again right
// before each merge, and for #2 also before the train pushes its resolution.
func TestLandReadsReviewOnTheGatedHeadAcrossABranchUpdate(t *testing.T) {
	f, prs := goldenConflictLot(t)
	rep := greenLot(t, f, prs)
	if len(rep.Steps[1].Regenerated) == 0 {
		t.Fatal("fixture: #2's step regenerated nothing, the test needs a golden conflict")
	}
	gh := newFakeGitHub(t, f, prs)
	if err := lander(f, gh).Land(context.Background(), rep); err != nil {
		t.Fatalf("a branch update lost the gated head's review evidence: %v", err)
	}
	if len(rep.Landed) != 2 || !rep.Landed[1].UpdatedBranch || rep.Landed[1].Review != "revi/review success on "+short(prs[1].HeadSHA) {
		t.Fatalf("landed %+v, want #2 landed through a branch update on the evidence of %s", rep.Landed, short(prs[1].HeadSHA))
	}
	if want := []string{prs[0].HeadSHA, prs[1].HeadSHA, prs[0].HeadSHA, prs[1].HeadSHA, prs[1].HeadSHA}; !slices.Equal(gh.statusReads, want) {
		t.Fatalf("statuses read on %v, want the gated heads at pre-flight, #1's again before its merge, #2's before its branch update and before its merge: %v", gh.statusReads, want)
	}
}

// The override lands a pull request without evidence and writes the reason
// into its Landing-Train line; the reviewed one keeps its own evidence.
func TestLandOverrideLandsAndRecordsTheReason(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.statuses[prs[1].HeadSHA] = []CommitStatus{{ID: 4, Context: reviContext, State: "failure"}}
	l := lander(f, gh)
	l.ReviewOverride = "  incident fix:\n Revi down  "
	if err := l.Land(context.Background(), rep); err != nil {
		t.Fatalf("an override did not land: %v", err)
	}
	want := "review: OVERRIDE (incident fix: Revi down), revi/review failure on " + short(prs[1].HeadSHA) + ", no local loop in its description)"
	if fmt.Sprint(gh.merges) != "[1 2]" || !strings.Contains(gh.bodies[2], want) || !strings.HasPrefix(rep.Landed[1].Review, "OVERRIDE (incident fix: Revi down)") {
		t.Fatalf("merges %v, #2's body:\n%s\nlanding %+v — want #2 landed with %q", gh.merges, gh.bodies[2], rep.Landed, want)
	}
	if !strings.Contains(gh.bodies[1], "review: revi/review success on "+short(prs[0].HeadSHA)+")") || strings.Contains(gh.bodies[1], "OVERRIDE") {
		t.Fatalf("#1's body:\n%s\nwant its own green Revi, no override", gh.bodies[1])
	}
	// The comment on the pull request names the override too.
	if !strings.Contains(gh.comments[2], "review: OVERRIDE (incident fix: Revi down)") || strings.Contains(gh.comments[1], "OVERRIDE") || !strings.Contains(gh.comments[1], "review: revi/review success on "+short(prs[0].HeadSHA)) {
		t.Fatalf("comments %v — want #2's naming the override, #1's its green Revi", gh.comments)
	}
}

// The evidence is read at pre-flight and again right before each merge: a
// record removed from #2's description, or a newer Revi failure on #2's gated
// head, after #1 landed stops the landing before #2 — a partial landing that
// says so — unless the operator's override covers it, which #2's landing
// then records.
func TestLandRereadsTheEvidenceRightBeforeEachMerge(t *testing.T) {
	record := "Adds c.\n\nAdversarial-Rounds: 2\nAdversarial-Model: claude-opus-5-5"
	for _, tc := range []struct {
		name     string
		body     string         // #2's description at pre-flight
		statuses []CommitStatus // on #2's gated head at pre-flight
		change   func(gh *fakeGitHub, head string)
		override string
	}{
		{"record removed", record, []CommitStatus{{ID: 3, Context: reviContext, State: "failure"}}, func(gh *fakeGitHub, _ string) {
			pr := gh.prs[2]
			pr.Body = "Adds c."
			gh.prs[2] = pr
		}, ""},
		{"newer Revi failure", "Adds c.", []CommitStatus{{ID: 3, Context: reviContext, State: "success"}}, func(gh *fakeGitHub, head string) {
			gh.statuses[head] = append(gh.statuses[head], CommitStatus{ID: 9, Context: reviContext, State: "failure"})
		}, ""},
		{"newer Revi failure, overridden", "Adds c.", []CommitStatus{{ID: 3, Context: reviContext, State: "success"}}, func(gh *fakeGitHub, head string) {
			gh.statuses[head] = append(gh.statuses[head], CommitStatus{ID: 9, Context: reviContext, State: "failure"})
		}, "revi flaky"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, map[string]string{"a.txt": "a\n"})
			prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
			prs[1].Body = tc.body
			rep := greenLot(t, f, prs)
			gh := newFakeGitHub(t, f, prs)
			gh.statuses[prs[1].HeadSHA] = tc.statuses
			gh.afterMerge = func(n int) {
				if n == 1 {
					tc.change(gh, prs[1].HeadSHA)
				}
			}
			l := lander(f, gh)
			l.ReviewOverride = tc.override
			err := l.Land(context.Background(), rep)
			if tc.override != "" {
				if err != nil || fmt.Sprint(gh.merges) != "[1 2]" || !strings.HasPrefix(rep.Landed[1].Review, "OVERRIDE (revi flaky), revi/review failure on "+short(prs[1].HeadSHA)) {
					t.Fatalf("err %v, merges %v, landed %+v — want #2 landed on the override, recorded", err, gh.merges, rep.Landed)
				}
				return
			}
			if err == nil || !errors.Is(err, errPartial) || !strings.Contains(err.Error(), "stopped before #2: its review evidence no longer holds") || fmt.Sprint(gh.merges) != "[1]" {
				t.Fatalf("err %v, merges %v — want #2 stopped before its merge, the landing partial", err, gh.merges)
			}
			if len(rep.Landed) != 1 || !strings.Contains(rep.Unlanded, "no longer holds") {
				t.Fatalf("landed %+v, unlanded %q — want #1 alone landed and the stop recorded", rep.Landed, rep.Unlanded)
			}
		})
	}
}

// A status read that fails is an error, never "no review".
func TestLandStopsOnAnUnreadableReview(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	gh := &failingStatuses{fakeGitHub: newFakeGitHub(t, f, prs)}
	l := lander(f, gh)
	l.ReviewOverride = "would cover a missing review, not an unread one"
	err := l.Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "reading its review evidence") || !strings.Contains(err.Error(), "HTTP 502") || len(gh.merges) != 0 {
		t.Fatalf("err %v, merges %v — want the failed read named and nothing merged", err, gh.merges)
	}
}

type failingStatuses struct{ *fakeGitHub }

func (f *failingStatuses) CommitStatuses(context.Context, string) ([]CommitStatus, error) {
	return nil, errors.New("HTTP 502: Bad Gateway")
}

// Revi's state is its newest status, the greatest id, whatever the order
// GitHub lists them in — both orders are tried.
func TestNewestStateIsTheGreatestID(t *testing.T) {
	for _, tc := range []struct {
		statuses []CommitStatus
		want     string
	}{
		{[]CommitStatus{{ID: 5, Context: reviContext, State: "success"}, {ID: 9, Context: reviContext, State: "failure"}, {ID: 12, Context: "vetty/review", State: "success"}}, "failure"},
		{[]CommitStatus{{ID: 9, Context: reviContext, State: "success"}, {ID: 5, Context: reviContext, State: "failure"}, {ID: 12, Context: "vetty/review", State: "failure"}}, "success"},
		{[]CommitStatus{{ID: 12, Context: "vetty/review", State: "success"}}, ""},
		{nil, ""},
	} {
		for _, order := range []string{"listed", "reversed"} {
			s := slices.Clone(tc.statuses)
			if order == "reversed" {
				slices.Reverse(s)
			}
			if got := newestState(s, reviContext); got != tc.want {
				t.Errorf("%s %+v: %q, want %q", order, s, got, tc.want)
			}
		}
	}
}

func TestLoopRecord(t *testing.T) {
	for _, tc := range []struct {
		msg    string
		want   int
		models []string
	}{
		{"fix: x\n\nAdversarial-Rounds: 3 local (announced 3, ceiling 5)\nAdversarial-Model: claude-opus-5[1m]", 3, []string{"claude-opus-5[1m]"}},
		{"* feat: a\n\n  Adversarial-Rounds: 1\n  Adversarial-Model: gpt-6-sol\n\n* fix: b\n\nCo-Authored-By: x <x@example.com>", 1, []string{"gpt-6-sol"}},
		{"- adversarial-rounds: 4\n- adversarial-model: kimi", 4, []string{"kimi"}},
		{"Adversarial-Rounds: 0 (trivial: typo)\nAdversarial-Model: claude-opus-5", 0, nil},
		{"Adversarial-Rounds: 3 local", 0, nil},
		{"Adversarial-Model: claude-opus-5", 0, nil},
		{"Adversarial-Rounds: 0 (trivial)\nAdversarial-Rounds: 2\nAdversarial-Model: m", 2, []string{"m"}},
		{"the doc says Adversarial-Rounds: 2 and Adversarial-Model: m inline", 0, nil},
		// The one-line forms merged pull request descriptions use.
		{"Summary.\n\nAdversarial-Rounds: 2 · Adversarial-Model: claude-opus-5-5", 2, []string{"claude-opus-5-5"}},
		{"- Adversarial-Rounds: 2. Adversarial-Model: claude-opus-5-5.", 2, []string{"claude-opus-5-5"}},
		// Markdown a description writes the record in.
		{"> Adversarial-Rounds: 2\n> Adversarial-Model: claude-opus-5-5", 2, []string{"claude-opus-5-5"}},
		{"**Adversarial-Rounds:** 2\n**Adversarial-Model:** claude-opus-5-5", 2, []string{"claude-opus-5-5"}},
		{"1. Adversarial-Rounds: 2\n2. Adversarial-Model: claude-opus-5-5", 2, []string{"claude-opus-5-5"}},
		{"Adversarial-Rounds: 2\n**Adversarial-Model:**", 0, nil},
		{"See 1. Adversarial-Rounds: 2 in the notes. Adversarial-Model: m", 0, nil},
		// The model must sit beside the rounds: same line, or the line just
		// before or after; a model key further away is prose.
		{"Adversarial-Model: claude-opus-5-5\nAdversarial-Rounds: 2", 2, []string{"claude-opus-5-5"}},
		{"Adversarial-Rounds: 2\r\nAdversarial-Model: claude-opus-5-5\r\n", 2, []string{"claude-opus-5-5"}},
		{"Adversarial-Rounds: 2\n\n\nAdversarial-Model: claude-opus-5-5", 0, nil},
		{"- Adversarial-Rounds: 2 is now the floor for a train landing.\n\nThe door also reads the `Adversarial-Model:` trailer.", 0, nil},
		// A model of none names nobody, however it is decorated, and the
		// placeholder the refusal writes names nobody either.
		{"Adversarial-Rounds: 2\nAdversarial-Model: none", 0, nil},
		{"Adversarial-Rounds: 2 · Adversarial-Model: N/A", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: -", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: none.", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: `none`", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: (none)", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: —", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: –", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: <model>", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: <model-id>", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: <your model>", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: `<model>`", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: TBD", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: model", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: Unknown", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: pending", 0, nil},
		// A model whose name holds one of those words still names one.
		{"Adversarial-Rounds: 2\nAdversarial-Model: model-x-unknown", 2, []string{"model-x-unknown"}},
		{"Adversarial-Rounds: 2\nAdversarial-Model: ?", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: --", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: ~", 0, nil},
		{"Adversarial-Rounds: 2\nAdversarial-Model: …", 0, nil},
		// A decorated model still names one, without its decoration.
		{"Adversarial-Rounds: 2\nAdversarial-Model: `claude-opus-5-5`", 2, []string{"claude-opus-5-5"}},
		// The colon after the bold, the layout descriptions also write.
		{"**Adversarial-Rounds**: 2\n**Adversarial-Model**: claude-opus-5-5", 2, []string{"claude-opus-5-5"}},
		{"**Adversarial-Rounds**: 2 · **Adversarial-Model**: claude-opus-5-5", 2, []string{"claude-opus-5-5"}},
		// A rounds line that wraps, or a blank line between the two, is one
		// record (#3334, #3348).
		{"Adversarial-Rounds: 3 local rounds (4 reviewers, then the fix diff\nre-attacked by one)\nAdversarial-Model: claude-opus-5-5 (effort xhigh)", 3, []string{"claude-opus-5-5"}},
		{"Adversarial-Rounds: 2\n\nAdversarial-Model: claude-opus-5-5", 2, []string{"claude-opus-5-5"}},
		// Every model beside the record is named, once.
		{"Adversarial-Model: gpt-6-sol\nAdversarial-Rounds: 2\nAdversarial-Model: claude-opus-5-5\nAdversarial-Model: gpt-6-sol", 2, []string{"gpt-6-sol", "claude-opus-5-5"}},
		// On another line the model key must open its line: mid-line it is prose.
		{"Adversarial-Rounds: 2\nWe then asked Adversarial-Model: claude-opus-5-5 to run it.", 0, nil},
	} {
		if got, models := loopRecord(tc.msg); got != tc.want || !slices.Equal(models, tc.models) {
			t.Errorf("loopRecord(%q) = %d %q, want %d %q", tc.msg, got, models, tc.want, tc.models)
		}
	}
}

type commitSpec struct {
	files map[string]string
	msg   string
}

// branchPR builds pull request n's branch from the commit from, one commit
// per spec, pushes it and returns the pull request. Call it before greenLot,
// which clones the train's tree.
func branchPR(t *testing.T, f *fixture, n int, from string, commits ...commitSpec) PR {
	t.Helper()
	branch := fmt.Sprintf("pr-%d", n)
	mustGit(t, f.seed, "checkout", "--quiet", "-B", branch, from)
	var names []string
	for _, c := range commits {
		writeFiles(t, f.seed, c.files)
		mustGit(t, f.seed, "add", "-A")
		mustGit(t, f.seed, "commit", "--quiet", "-m", c.msg)
		for p := range c.files {
			names = append(names, p)
		}
	}
	mustGit(t, f.seed, "push", "--quiet", "--force", "origin", "HEAD:refs/heads/"+branch)
	return PR{Number: n, Title: fmt.Sprintf("change %d", n), State: "open", BaseRef: "main", HeadRef: branch, HeadSHA: mustGit(t, f.seed, "rev-parse", "HEAD"), Files: names}
}

// advanceMain lands commit on main the way a squash does and makes it the
// fixture's base.
func advanceMain(t *testing.T, f *fixture, msg string, merge func()) {
	t.Helper()
	mustGit(t, f.seed, "checkout", "--quiet", "-B", "main", f.base)
	merge()
	mustGit(t, f.seed, "commit", "--quiet", "-m", msg)
	mustGit(t, f.seed, "push", "--quiet", "origin", "HEAD:refs/heads/main")
	f.base = mustGit(t, f.seed, "rev-parse", "HEAD")
}

const recordLines = "Adversarial-Rounds: 3 local (announced 3, ceiling 5)\nAdversarial-Model: claude-opus-5"

// A loop record in a commit message never counts, wherever the commit
// comes from — the head commit itself, a pull request squashed under a
// stacked branch, a cherry-pick of a main commit — while the same record
// in the description does. Revi is red on every head.
func TestLandCountsTheLoopRecordOnlyInTheDescription(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, f *fixture) PR
	}{
		{"the head commit", func(t *testing.T, f *fixture) PR {
			return branchPR(t, f, 2, f.base, commitSpec{map[string]string{"x.txt": "x\n"}, "feat: A\n\n" + recordLines})
		}},
		{"stacked on a squash-merged pull request", func(t *testing.T, f *fixture) PR {
			a := branchPR(t, f, 1, f.base,
				commitSpec{map[string]string{"x.txt": "x\n"}, "feat: A, part 1\n\n" + recordLines},
				commitSpec{map[string]string{"y.txt": "y\n"}, "feat: A, part 2\n\n" + recordLines})
			advanceMain(t, f, "feat: A (#1)", func() { mustGit(t, f.seed, "merge", "--quiet", "--squash", a.HeadRef) })
			return branchPR(t, f, 2, a.HeadSHA, commitSpec{map[string]string{"evil.txt": "unreviewed\n"}, "feat: B, never reviewed"})
		}},
		{"a cherry-pick of a main commit", func(t *testing.T, f *fixture) PR {
			old := f.base
			advanceMain(t, f, "feat: M (#7)\n\n"+recordLines, func() { writeFiles(t, f.seed, map[string]string{"m.txt": "m\n"}); mustGit(t, f.seed, "add", "-A") })
			pr := branchPR(t, f, 2, old, commitSpec{map[string]string{"evil.txt": "unreviewed\n"}, "feat: B, never reviewed"})
			mustGit(t, f.seed, "cherry-pick", f.base)
			mustGit(t, f.seed, "push", "--quiet", "--force", "origin", "HEAD:refs/heads/"+pr.HeadRef)
			pr.HeadSHA = mustGit(t, f.seed, "rev-parse", "HEAD")
			return pr
		}},
	} {
		for _, inDescription := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/record in the description %v", tc.name, inDescription), func(t *testing.T) {
				f := newFixture(t, map[string]string{"a.txt": "a\n"})
				pr := tc.build(t, f)
				if inDescription {
					pr.Body = "Adds B.\n\n" + recordLines
				}
				prs := []PR{pr}
				rep := greenLot(t, f, prs)
				gh := newFakeGitHub(t, f, prs)
				gh.statuses[pr.HeadSHA] = []CommitStatus{{ID: 1, Context: reviContext, State: "success"}, {ID: 9, Context: reviContext, State: "failure"}}
				err := lander(f, gh).Land(context.Background(), rep)
				if !inDescription {
					if err == nil || !strings.Contains(err.Error(), "no review evidence for #2 (revi/review failure on "+short(pr.HeadSHA)+", no local loop in its description)") || !strings.Contains(err.Error(), "copy it into the pull request's description") || len(gh.merges) != 0 {
						t.Fatalf("err %v, merges %v, landed %+v — want #2 refused: a commit's record does not count and Revi is red", err, gh.merges, rep.Landed)
					}
					return
				}
				if err != nil || len(rep.Landed) != 1 || rep.Landed[0].Review != "local adversarial loop, 3 round(s), model claude-opus-5" {
					t.Fatalf("err %v, landed %+v — want #2 landed on the description's record", err, rep.Landed)
				}
			})
		}
	}
}

// `-override-review -dry-run` must not read "-dry-run" as the reason and
// land for real: the value is refused before any train is read.
func TestLandRefusesAnOverrideReasonThatLooksLikeAFlag(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, reason := range []string{"-dry-run", "-id"} {
		err := dispatch(context.Background(), []string{"land", "-override-review", reason, "-id", "t-test"}, io.Discard, io.Discard)
		var ee exitError
		if !errors.As(err, &ee) || ee.code != 2 || !strings.Contains(err.Error(), fmt.Sprintf("invalid value %q for flag -override-review: %q looks like a flag", reason, reason)) {
			t.Fatalf("reason %s: err %v, want a usage error (exit 2) naming the flag-like reason", reason, err)
		}
	}
}

// #2 needs the train's resolution on its branch, and its evidence lapses
// while #1 lands — its record removed, or a newer Revi failure on its gated
// head: the landing stops before #2 with #2's branch untouched, since the
// evidence is read again before the train writes to the branch.
func TestLandStopsALapsedReviewBeforeTouchingTheBranch(t *testing.T) {
	record := "Adds c.\n\nAdversarial-Rounds: 2\nAdversarial-Model: claude-opus-5-5"
	for _, tc := range []struct {
		name     string
		body     string
		statuses []CommitStatus
		change   func(gh *fakeGitHub, head string)
		want     string
	}{
		{"record removed", record, []CommitStatus{{ID: 3, Context: reviContext, State: "failure"}}, func(gh *fakeGitHub, _ string) {
			pr := gh.prs[2]
			pr.Body = "Adds c."
			gh.prs[2] = pr
		}, "no longer holds (revi/review failure on %s, no local loop in its description; at pre-flight: local adversarial loop, 2 round(s), model claude-opus-5-5)"},
		{"newer Revi failure", "Adds c.", []CommitStatus{{ID: 3, Context: reviContext, State: "success"}}, func(gh *fakeGitHub, head string) {
			gh.statuses[head] = append(gh.statuses[head], CommitStatus{ID: 9, Context: reviContext, State: "failure"})
		}, "no longer holds (revi/review failure on %s, no local loop in its description; at pre-flight: revi/review success on %[1]s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, prs := goldenConflictLot(t)
			prs[1].Body = tc.body
			rep := greenLot(t, f, prs)
			if len(rep.Steps[1].Regenerated) == 0 {
				t.Fatal("fixture: #2's step regenerated nothing, the test needs a branch update")
			}
			gh := newFakeGitHub(t, f, prs)
			gh.statuses[prs[1].HeadSHA] = tc.statuses
			gh.afterMerge = func(n int) {
				if n == 1 {
					tc.change(gh, prs[1].HeadSHA)
				}
			}
			err := lander(f, gh).Land(context.Background(), rep)
			want := "stopped before #2: its review evidence " + fmt.Sprintf(tc.want, short(prs[1].HeadSHA))
			if err == nil || !errors.Is(err, errPartial) || !strings.Contains(err.Error(), want) || fmt.Sprint(gh.merges) != "[1]" {
				t.Fatalf("err %v, merges %v — want #2 stopped before its merge: %q", err, gh.merges, want)
			}
			if branch := mustGit(t, f.origin, "rev-parse", "refs/heads/pr-2"); len(rep.BranchUpdates) != 0 || branch != prs[1].HeadSHA {
				t.Fatalf("branch updates %+v, #2's branch %s (gated %s) — want the branch untouched by a landing that stops", rep.BranchUpdates, short(branch), short(prs[1].HeadSHA))
			}
		})
	}
}

// After the train pushed its resolution onto #2's branch, the review read
// right before the merge is still on the gated head: a failure there since
// the push stops the landing — no stale green carried across the update.
func TestLandReadsTheGatedHeadAfterTheBranchUpdate(t *testing.T) {
	f, prs := goldenConflictLot(t)
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.onRead = func(n int) {
		if n != 2 || len(gh.statuses[prs[1].HeadSHA]) > 1 {
			return
		}
		if b := mustGit(t, f.origin, "rev-parse", "refs/heads/pr-2"); b != prs[1].HeadSHA {
			gh.statuses[prs[1].HeadSHA] = append(gh.statuses[prs[1].HeadSHA], CommitStatus{ID: 9, Context: reviContext, State: "failure"})
		}
	}
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !errors.Is(err, errPartial) || !strings.Contains(err.Error(), "stopped before #2: its review evidence no longer holds (revi/review failure on "+short(prs[1].HeadSHA)) || fmt.Sprint(gh.merges) != "[1]" {
		t.Fatalf("err %v, merges %v, landed %+v — want #2 stopped on the failure on its gated head", err, gh.merges, rep.Landed)
	}
	if len(rep.BranchUpdates) != 1 {
		t.Fatalf("branch updates %+v, want the failure to arrive after #2's push", rep.BranchUpdates)
	}
}

// #2 carries both a loop record and Revi green on its gated head; its record
// is edited out after the pre-flight, across a branch update: Revi green,
// read again, still lands it.
func TestLandKeepsRevisGreenWhenTheRecordGoes(t *testing.T) {
	f, prs := goldenConflictLot(t)
	prs[1].Body = "Adds c.\n\nAdversarial-Rounds: 2\nAdversarial-Model: claude-opus-5-5"
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	gh.afterMerge = func(n int) {
		if n == 1 {
			pr := gh.prs[2]
			pr.Body = "Adds c."
			gh.prs[2] = pr
		}
	}
	if err := lander(f, gh).Land(context.Background(), rep); err != nil {
		t.Fatalf("a pull request with Revi green on its gated head was refused once its record went: %v", err)
	}
	if len(rep.Landed) != 2 || !rep.Landed[1].UpdatedBranch || rep.Landed[1].Review != "revi/review success on "+short(prs[1].HeadSHA) {
		t.Fatalf("landed %+v, want #2 landed through its branch update on Revi green", rep.Landed)
	}
}

// -override-review given twice is refused, whatever the values: the flag
// package keeps the last one, so `-override-review -dry-run -override-review
// "revi down"` would check only "revi down". A reason carrying one of land's
// own flags as a word is refused too; a reason opening with a dash and a
// space is text.
func TestLandOverrideReasonIsOneReasonGivenOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-override-review", "revi down", "-override-review", "incident", "-id", "t-test"}, `given twice ("revi down", then "incident")`},
		{[]string{"-override-review", "-dry-run", "-override-review", "revi down", "-id", "t-test"}, `"-dry-run" looks like a flag`},
		{[]string{"-override-review", "revi down -dry-run", "-id", "t-test"}, "carries -dry-run, a flag of land"},
		{[]string{"-override-review", "revi down --id=t2", "-id", "t-test"}, "carries --id=t2, a flag of land"},
	} {
		err := dispatch(context.Background(), append([]string{"land"}, tc.args...), io.Discard, io.Discard)
		var ee exitError
		if !errors.As(err, &ee) || ee.code != 2 || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("land %q: err %v, want a usage error (exit 2) saying %q", tc.args, err, tc.want)
		}
	}
	// A dash and a space opens text, not a flag: land goes on and reads the
	// train (absent here).
	err := dispatch(context.Background(), []string{"land", "-override-review", "- revi down, see #1", "-id", "t-test"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "lot.json") || strings.Contains(err.Error(), "override-review") {
		t.Fatalf("err %v, want the reason accepted and the missing lot.json named", err)
	}
}

// Flag parsing stops at the first word that is not a flag: an unquoted
// reason of several words leaves the rest, -dry-run included, unread. land
// refuses anything left over rather than land for real.
func TestLandRefusesPositionalArguments(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	err := dispatch(context.Background(), []string{"land", "-id", "t-test", "-override-review", "revi", "down", "-dry-run"}, io.Discard, io.Discard)
	var ee exitError
	if !errors.As(err, &ee) || ee.code != 2 || !strings.Contains(err.Error(), `got ["down" "-dry-run"]`) || !strings.Contains(err.Error(), "quote") {
		t.Fatalf("err %v, want a usage error (exit 2) naming the leftover words and asking to quote the reason", err)
	}
}

// TestARefusalSaysARecordDidNotRead: a description that carries a loop record
// the door cannot read is refused with a message saying so and how to write
// it, not with "no local loop", which would send the author looking for a
// record that is there.
func TestARefusalSaysARecordDidNotRead(t *testing.T) {
	l := &Lander{GH: &fakeGitHub{t: t, statuses: map[string][]CommitStatus{}}}
	for _, tc := range []struct{ description, want string }{
		{"Fix.\n\nAdversarial-Rounds: 2\n\n\n\nAdversarial-Model: claude-opus-5-5", "a loop record in its description that does not read"},
		{"Fix, no loop.", "no local loop in its description"},
		{"Fix.\n\nAdversarial-Rounds: 1\nAdversarial-Model: claude-opus-5-5", "a local loop of 1 round in its description: a single round is below the parity bar"},
	} {
		r, err := l.readReview(context.Background(), "abc1234567890", tc.description)
		if err != nil || r.ok || !strings.Contains(r.text, tc.want) {
			t.Errorf("readReview(%q) = %+v, %v; want a refusal saying %q", tc.description, r, err, tc.want)
		}
	}
}

// The door counts a description record from two rounds, the parity bar: a
// single round is refused unless Revi is green on the gated head.
func TestASingleRoundIsBelowTheBar(t *testing.T) {
	const head = "abc1234567890"
	gh := &fakeGitHub{t: t, statuses: map[string][]CommitStatus{}}
	l := &Lander{GH: gh}
	one := "Fix.\n\nAdversarial-Rounds: 1\nAdversarial-Model: claude-opus-5-5"
	if r, err := l.readReview(context.Background(), head, one); err != nil || r.ok {
		t.Fatalf("a one-round record with no Revi: %+v, %v — want it refused", r, err)
	}
	gh.statuses[head] = []CommitStatus{{ID: 2, Context: reviContext, State: "success"}}
	if r, err := l.readReview(context.Background(), head, one); err != nil || !r.ok || r.text != "revi/review success on "+short(head) {
		t.Fatalf("a one-round record with Revi green: %+v, %v — want it landing on Revi", r, err)
	}
	two := "Fix.\n\nAdversarial-Rounds: 2\nAdversarial-Model: claude-opus-5-5"
	gh.statuses[head] = nil
	if r, err := l.readReview(context.Background(), head, two); err != nil || !r.ok || r.text != "local adversarial loop, 2 round(s), model claude-opus-5-5" {
		t.Fatalf("a two-round record: %+v, %v — want it counted, its model named", r, err)
	}
}

// A landing that stopped before landing anything can be run again; the run
// that lands the lot leaves no stop reason behind in lot.json.
func TestLandClearsTheReasonOfAStopThatLandedNothing(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"}), f.pr(2, map[string]string{"c.txt": "c\n"})}
	rep := greenLot(t, f, prs)
	gh := newFakeGitHub(t, f, prs)
	reads := 0
	gh.onRead = func(n int) {
		if n == 1 {
			reads++
			// pre-flight 1, the re-read right before #1's merge 2.
			gh.autoMerge[1] = reads == 2
		}
	}
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "stopped before #1: its auto-merge was re-armed") || len(rep.Landed) != 0 || rep.Unlanded == "" {
		t.Fatalf("err %v, landed %+v, unlanded %q — want a stop before #1 that landed nothing, recorded", err, rep.Landed, rep.Unlanded)
	}
	gh.onRead = nil
	gh.autoMerge[1] = false
	if err := lander(f, gh).Land(context.Background(), rep); err != nil {
		t.Fatalf("the second landing: %v", err)
	}
	if len(rep.Landed) != 2 || rep.Unlanded != "" {
		t.Fatalf("landed %d, unlanded %q — want the lot landed and no stop reason left", len(rep.Landed), rep.Unlanded)
	}
}

// Before the train writes its resolution to a branch, the pull request is
// read again as before its merge: one closed, retargeted, pushed or re-armed
// since the pre-flight stops the landing with the branch untouched.
func TestLandChecksThePullRequestBeforePushingItsBranch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(gh *fakeGitHub)
		want   string
	}{
		{"closed", func(gh *fakeGitHub) { pr := gh.prs[2]; pr.State = "closed"; gh.prs[2] = pr }, "it is now closed"},
		{"draft", func(gh *fakeGitHub) { pr := gh.prs[2]; pr.Draft = true; gh.prs[2] = pr }, "it is now open (draft true)"},
		{"retargeted", func(gh *fakeGitHub) { pr := gh.prs[2]; pr.BaseRef = "release/v7"; gh.prs[2] = pr }, `it now targets "release/v7"`},
		{"re-armed", func(gh *fakeGitHub) { gh.autoMerge[2] = true }, "its auto-merge was re-armed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, prs := goldenConflictLot(t)
			rep := greenLot(t, f, prs)
			if len(rep.Steps[1].Regenerated) == 0 {
				t.Fatal("fixture: #2's step regenerated nothing, the test needs a branch update")
			}
			gh := newFakeGitHub(t, f, prs)
			gh.afterMerge = func(n int) {
				if n == 1 {
					tc.change(gh)
				}
			}
			err := lander(f, gh).Land(context.Background(), rep)
			if err == nil || !strings.Contains(err.Error(), "stopped before #2: "+tc.want) {
				t.Fatalf("err %v, want a stop before #2 saying %q", err, tc.want)
			}
			if branch := mustGit(t, f.origin, "rev-parse", "refs/heads/pr-2"); branch != prs[1].HeadSHA || len(rep.BranchUpdates) != 0 {
				t.Fatalf("#2's branch %s (gated %s), updates %+v — want it untouched", short(branch), short(prs[1].HeadSHA), rep.BranchUpdates)
			}
		})
	}
}

// With the override covering a review that lapsed on the branch-update path,
// the evidence is read twice (before the push, before the merge): only the
// read the landing records logs the override.
func TestLandLogsTheOverrideOnceAcrossABranchUpdate(t *testing.T) {
	f, prs := goldenConflictLot(t)
	rep := greenLot(t, f, prs)
	if len(rep.Steps[1].Regenerated) == 0 {
		t.Fatal("fixture: #2's step regenerated nothing, the test needs a branch update")
	}
	gh := newFakeGitHub(t, f, prs)
	gh.afterMerge = func(n int) {
		if n == 1 {
			gh.statuses[prs[1].HeadSHA] = append(gh.statuses[prs[1].HeadSHA], CommitStatus{ID: 9, Context: reviContext, State: "failure"})
		}
	}
	var log strings.Builder
	l := lander(f, gh)
	l.Log = &log
	l.ReviewOverride = "revi flaky"
	if err := l.Land(context.Background(), rep); err != nil {
		t.Fatalf("the override did not land: %v", err)
	}
	if got := strings.Count(log.String(), "#2: its review evidence no longer holds"); got != 1 {
		t.Fatalf("the override was logged %d time(s), want once:\n%s", got, log.String())
	}
}

// git can report a push the remote accepted — the connection dropped after
// the ref moved. The branch is read back: one that carries the resolution is
// recorded as updated, so the stop names it; a push that truly failed is not.
func TestLandReadsTheBranchBackAfterAFailedPush(t *testing.T) {
	for _, tc := range []struct {
		name    string
		script  string // the receive-pack the train's push runs
		updated bool
	}{
		{"accepted, then reported failed", "#!/bin/sh\ngit receive-pack \"$@\"\nexit 1\n", true},
		{"refused", "#!/bin/sh\nexit 1\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, prs := goldenConflictLot(t)
			rep := greenLot(t, f, prs)
			if len(rep.Steps[1].Regenerated) == 0 {
				t.Fatal("fixture: #2's step regenerated nothing, the test needs a branch update")
			}
			wrapper := filepath.Join(t.TempDir(), "receive-pack.sh")
			writeFiles(t, filepath.Dir(wrapper), map[string]string{filepath.Base(wrapper): tc.script})
			mustGit(t, f.dir, "config", "remote.origin.receivepack", "sh "+wrapper)
			gh := newFakeGitHub(t, f, prs)
			err := lander(f, gh).Land(context.Background(), rep)
			branch := mustGit(t, f.origin, "rev-parse", "refs/heads/pr-2")
			if err == nil || !strings.Contains(err.Error(), "stopped before #2") || fmt.Sprint(gh.merges) != "[1]" {
				t.Fatalf("err %v, merges %v — want a stop before #2's merge", err, gh.merges)
			}
			if !tc.updated {
				if branch != prs[1].HeadSHA || len(rep.BranchUpdates) != 0 || strings.Contains(err.Error(), "went through") {
					t.Fatalf("branch %s, updates %+v, err %v — want a refused push recorded as nothing", short(branch), rep.BranchUpdates, err)
				}
				return
			}
			if branch == prs[1].HeadSHA {
				t.Fatal("fixture: the wrapper's push did not move the branch")
			}
			if len(rep.BranchUpdates) != 1 || rep.BranchUpdates[0].To != branch || !strings.Contains(err.Error(), "the push went through") || !strings.Contains(err.Error(), "branches already carrying the train's resolution: #2") {
				t.Fatalf("updates %+v, err %v — want the accepted push recorded and named", rep.BranchUpdates, err)
			}
		})
	}
}
