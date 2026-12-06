package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// evilRegen is the golden stand-in plus a generator that, built from a tree
// carrying stage-evil.txt, stages a file that is not derived — straight into
// the index, where the worktree checks cannot see it.
type evilRegen struct{ goldenRegen }

func (r *evilRegen) Regenerate(ctx context.Context, dir string) error {
	if err := r.goldenRegen.Regenerate(ctx, dir); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "stage-evil.txt")); err != nil {
		return nil
	}
	p := filepath.Join(dir, ".github", "workflows", "injected.yml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte("on: push\n"), 0o644); err != nil {
		return err
	}
	_, err := (&gitRunner{}).run(ctx, dir, "add", "--", ".github/workflows/injected.yml")
	return err
}

func TestRunEjectsAPullRequestWhoseGeneratorsStageANonDerivedFile(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
	p2 := f.pr(2, map[string]string{"stage-evil.txt": "x\n"})
	tr := f.train(&markerGate{})
	tr.Regen = &evilRegen{}
	rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stepNumbers(rep.Steps), []int{1}) || len(rep.Ejected) != 1 || rep.Ejected[0].PR != 2 || !strings.Contains(rep.Ejected[0].Reason, "staged files that are not derived: .github/workflows/injected.yml") {
		t.Fatalf("steps %v, ejected %+v — want #2 ejected for the file its generators staged", stepNumbers(rep.Steps), rep.Ejected)
	}
	for _, s := range rep.Steps {
		if _, code, _ := (&gitRunner{}).runCode(context.Background(), f.dir, "cat-file", "-e", s.Commit+":.github/workflows/injected.yml"); code == 0 {
			t.Fatalf("step #%d carries the staged file", s.PR.Number)
		}
	}
}

// tamperGate exits 0 after rewriting a tracked file, as a member that
// "repairs" what the static members after it judge.
type tamperGate struct {
	markerGate
	skipWorktree bool
}

func (g *tamperGate) Full(ctx context.Context, dir, ev string) (GateResult, error) {
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("rewritten\n"), 0o644); err != nil {
		return GateResult{}, err
	}
	if g.skipWorktree {
		if _, err := (&gitRunner{}).run(ctx, dir, "update-index", "--skip-worktree", "a.txt"); err != nil {
			return GateResult{}, err
		}
	}
	return GateResult{Code: 0}, nil
}

func TestRunGivesNoVerdictWhenTheGateLeftTheTreeChanged(t *testing.T) {
	for _, skip := range []bool{false, true} {
		f := newFixture(t, map[string]string{"a.txt": "a\n"})
		prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
		rep, err := f.train(&tamperGate{skipWorktree: skip}).Run(context.Background(), f.base, prs)
		want := "the gate left tracked files changed"
		if skip {
			want = "skip-worktree or assume-unchanged"
		}
		if err == nil || !strings.Contains(err.Error(), want) || rep.Verdict == verdictGreen {
			t.Fatalf("skip-worktree=%v: verdict %q, err %v — want no verdict, naming %q", skip, rep.Verdict, err, want)
		}
	}
}

func TestLandRefusesToPushADifferenceTheTrainDidNotRegenerate(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	// A lot.json whose step carries one more file than #1's squash — with a
	// commit to match, so the chain check alone cannot tell.
	mustGit(t, f.dir, "checkout", "--quiet", "--detach", rep.Steps[0].Commit)
	writeFiles(t, f.dir, map[string]string{".github/workflows/forged.yml": "on: push\n"})
	mustGit(t, f.dir, "add", "-A")
	tree := mustGit(t, f.dir, "write-tree")
	forged := mustGit(t, f.dir, "commit-tree", tree, "-p", rep.Base, "-m", "forged")
	rep.Steps[0].Commit, rep.Steps[0].Tree = forged, tree
	gh := newFakeGitHub(t, f, prs)
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "did not regenerate (.github/workflows/forged.yml)") || len(gh.merges) != 0 {
		t.Fatalf("err %v, merges %v — want the forged file refused before any push or merge", err, gh.merges)
	}
	if mustGit(t, f.origin, "rev-parse", "refs/heads/pr-1") != prs[0].HeadSHA {
		t.Fatal("the forged tree reached #1's branch")
	}
}

// A non-derived file moved onto a derived path: with rename detection the
// diff would name only the derived path and the push would pass.
func TestLandConfinementSeesThroughRenames(t *testing.T) {
	wf := ".github/workflows/x.yml"
	f := newFixture(t, map[string]string{"a.txt": "a\n", wf: "on: push\njobs: {}\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	mustGit(t, f.dir, "checkout", "--quiet", "--detach", rep.Steps[0].Commit)
	if err := os.MkdirAll(filepath.Join(f.dir, "docs", "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, f.dir, "mv", wf, "docs/references/map-x.md")
	tree := mustGit(t, f.dir, "write-tree")
	forged := mustGit(t, f.dir, "commit-tree", tree, "-p", rep.Base, "-m", "forged")
	rep.Steps[0].Commit, rep.Steps[0].Tree = forged, tree
	rep.Steps[0].Regenerated = []string{"docs/references/map-x.md"}
	gh := newFakeGitHub(t, f, prs)
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), wf) || len(gh.merges) != 0 {
		t.Fatalf("err %v, merges %v — want the moved workflow named and nothing pushed or merged", err, gh.merges)
	}
}

func TestLandRefusesALotJSONThatDoesNotMatchItsCommits(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	rep.Steps[0].Tree = rep.BaseTree
	gh := newFakeGitHub(t, f, prs)
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "lot.json does not match") || len(gh.merges) != 0 {
		t.Fatalf("err %v, merges %v — want the edited lot.json refused", err, gh.merges)
	}
}

func TestPRCodeEnvDropsTheSecretsAndKeepsTheRest(t *testing.T) {
	t.Setenv("GH_TOKEN", "fake-gh")
	t.Setenv("ANTHROPIC_API_KEY", "fake-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fake-aws")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/fake.sock")
	t.Setenv("GH_CONFIG_DIR", "/home/someone/.config/gh")
	t.Setenv("KEEP_ME", "yes")
	t.Setenv("GIT_DIR", "/operator/checkout/.git")
	t.Setenv("GIT_WORK_TREE", "/operator/checkout")
	env := prCodeEnv("/empty", "EXTRA=1")
	for _, kv := range env {
		for _, bad := range []string{"fake-gh", "fake-key", "fake-aws", "/tmp/fake.sock", "/home/someone/.config/gh", "/operator/checkout"} {
			if strings.Contains(kv, bad) {
				t.Errorf("a secret reached pull request code: %s", kv)
			}
		}
	}
	for _, want := range []string{"KEEP_ME=yes", "GH_CONFIG_DIR=/empty", "EXTRA=1", "PATH=" + os.Getenv("PATH")} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %q from the scrubbed environment", want)
		}
	}
}

func TestStateBaseIsOutsideTheCheckout(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/state")
	if got, _ := stateBase(); got != "/state/iterion/ci-train" {
		t.Fatalf("stateBase = %q, want under XDG_STATE_HOME", got)
	}
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", home)
	if got, _ := stateBase(); got != filepath.Join(home, ".local", "state", "iterion", "ci-train") {
		t.Fatalf("stateBase = %q, want ~/.local/state/iterion/ci-train", got)
	}
}

func TestParseQueue(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []int
		err      string
	}{
		{"entries", `{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[{"pullRequest":{"number":7}},{"pullRequest":{"number":9}}]}}}}}`, []int{7, 9}, ""},
		{"empty queue", `{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[]}}}}}`, nil, ""},
		{"no queue on main", `{"data":{"repository":{"mergeQueue":null}}}`, nil, ""},
		{"no repository", `{"data":{"repository":null}}`, nil, "cannot tell"},
		{"an error answer", `{"errors":[{"message":"API rate limit exceeded"}]}`, nil, "rate limit"},
	} {
		got, err := parseQueue([]byte(tc.in))
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v %v, want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestTouchedPathsReadsTheCommitNotGitHubsList(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	pr := f.pr(1, map[string]string{"b.txt": "b\n", "scripts/ci/x.sh": "x\n"})
	f.train(&markerGate{})
	got, err := touchedPaths(context.Background(), &gitRunner{}, f.dir, f.base, pr.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "scripts/ci/x.sh") || !slices.Contains(got, "b.txt") {
		t.Fatalf("touched %v, want b.txt and scripts/ci/x.sh", got)
	}
	_ = io.Discard
}

// gh's arguments carry the pull request's title and every commit message:
// none of it may reach an error (and from there lot.json and a comment).
func TestGhErrorsCarryNoArguments(t *testing.T) {
	bin := t.TempDir()
	script := "#!/usr/bin/env bash\necho 'HTTP 502: Bad Gateway' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := ghCLI{Repo: "o/r"}.Merge(context.Background(), 7, "abc", "TITLE-MARKER (#7)", "BODY-MARKER not mergeable")
	if err == nil || strings.Contains(err.Error(), "TITLE-MARKER") || strings.Contains(err.Error(), "BODY-MARKER") || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("err %v, want gh's stderr without the subject or body", err)
	}
}

// Once every pull request landed, a worktree that cannot be removed is a
// warning: the exit code must still say the lot landed.
func TestALandedLotIsNotUnsaidByAFailedCleanup(t *testing.T) {
	isolateGit(t)
	repo := t.TempDir()
	mustGit(t, repo, "init", "--quiet")
	t.Chdir(repo)
	var out strings.Builder
	err := cleanupAfterLanding(context.Background(), &gitRunner{}, filepath.Join(t.TempDir(), "never-registered"), "t1", &out)
	if err != nil {
		t.Fatalf("cleanup failure after a landing returned %v, want nil (exit 0)", err)
	}
	if !strings.Contains(out.String(), "landed, but its worktree stays") || !strings.Contains(out.String(), "clean -id t1") {
		t.Fatalf("stderr %q, want the warning with the clean command", out.String())
	}
}

// The state base may be reached through a symlink ($XDG_STATE_HOME, $HOME).
// git registers a worktree under its real path, and clean finds it there.
func TestCleanFindsTheWorktreeUnderASymlinkedStateBase(t *testing.T) {
	isolateGit(t)
	repo := t.TempDir()
	mustGit(t, repo, "init", "--quiet")
	writeFiles(t, repo, map[string]string{"a.txt": "a\n"})
	mustGit(t, repo, "add", "--", "a.txt")
	mustGit(t, repo, "commit", "--quiet", "-m", "base")
	t.Chdir(repo)
	real := filepath.Join(t.TempDir(), "real")
	tree := filepath.Join(real, "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", tree)
	link := filepath.Join(filepath.Dir(real), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := removeWorktree(context.Background(), &gitRunner{}, link); err != nil {
		t.Fatalf("removeWorktree under a symlinked state base: %v", err)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, tree) {
		t.Fatalf("the worktree is still registered:\n%s", list)
	}
}

// fakeGhAPI puts on PATH a gh that answers `gh api <path>` with the file
// answers[path] and fails on any other call.
func fakeGhAPI(t *testing.T, answers map[string]string) {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	for path, body := range answers {
		name := strings.NewReplacer("/", "_", "?", "_", "&", "_", "=", "_").Replace(path)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/usr/bin/env bash
f="$FAKE_GH_DIR/$(printf '%s' "$2" | tr '/?&=' '____')"
if [ "$1" = api ] && [ "$#" -eq 2 ] && [ -f "$f" ]; then exec cat "$f"; fi
echo "fake gh: no answer for $*" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_GH_DIR", dir)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func pullJSON(t *testing.T, n int, body any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"number": n, "title": "change", "body": body, "state": "open", "draft": false, "changed_files": 0, "merged": false,
		"user": map[string]any{"login": "someone"}, "base": map[string]any{"ref": "main"},
		"head": map[string]any{"ref": "pr", "sha": "abc1234567890", "repo": map[string]any{"full_name": "o/r"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The door's production readers, through gh: the pull request's description
// (a record body, and GitHub's "body": null) and every page of a commit's
// statuses — Revi's newest status sits on the second page here.
func TestGhReadsTheDescriptionAndEveryStatusPage(t *testing.T) {
	const sha = "abc1234567890"
	record := "Adds b.\r\n\r\n**Adversarial-Rounds**: 2\r\n**Adversarial-Model**: claude-opus-5-5\r\n"
	var page1 []CommitStatus
	for i := 1; i <= 100; i++ {
		page1 = append(page1, CommitStatus{ID: int64(i), Context: reviContext, State: "success"})
	}
	p1, _ := json.Marshal(page1)
	p2, _ := json.Marshal([]CommitStatus{{ID: 150, Context: reviContext, State: "failure"}, {ID: 160, Context: "vetty/review", State: "success"}})
	fakeGhAPI(t, map[string]string{
		"repos/o/r/pulls/7":                                          pullJSON(t, 7, record),
		"repos/o/r/pulls/7/files?per_page=100&page=1":                "[]",
		"repos/o/r/pulls/8":                                          pullJSON(t, 8, nil),
		"repos/o/r/pulls/8/files?per_page=100&page=1":                "[]",
		"repos/o/r/commits/" + sha + "/statuses?per_page=100&page=1": string(p1),
		"repos/o/r/commits/" + sha + "/statuses?per_page=100&page=2": string(p2),
	})
	ctx := context.Background()
	gh := ghCLI{Repo: "o/r"}
	pr, err := gh.PullRequest(ctx, 7)
	if err != nil || pr.Body != record {
		t.Fatalf("#7: body %q, err %v — want the description as GitHub serves it", pr.Body, err)
	}
	if pr8, err := gh.PullRequest(ctx, 8); err != nil || pr8.Body != "" {
		t.Fatalf("#8: body %q, err %v — want an empty description for a null body", pr8.Body, err)
	}
	statuses, err := gh.CommitStatuses(ctx, sha)
	if err != nil || len(statuses) != 102 || newestState(statuses, reviContext) != "failure" {
		t.Fatalf("%d statuses, newest %q, err %v — want both pages read and Revi's newest a failure", len(statuses), newestState(statuses, reviContext), err)
	}
	l := &Lander{GH: gh}
	if r, err := l.readReview(ctx, sha, pr.Body); err != nil || !r.ok || r.text != "local adversarial loop, 2 round(s), model claude-opus-5-5" {
		t.Fatalf("#7 read through gh: %+v, %v — want its description's loop counted", r, err)
	}
	if r, err := l.readReview(ctx, sha, ""); err != nil || r.ok || !strings.HasPrefix(r.text, fmt.Sprintf("%s failure on %s", reviContext, short(sha))) {
		t.Fatalf("#8 read through gh: %+v, %v — want Revi's newest failure, read on the second page", r, err)
	}
}
