package bots

import (
	"strings"
	"testing"
)

// TestRgaaReviewStaleAnchorStillPublishes is review-pr's stale-anchor
// contract on Inclusion's publish step: when the worktree HEAD moved since
// the engine computed the anchors, the inline comments are dropped into the
// summary — and the review and its status STILL publish. Only two real,
// differing shas fire the guard; anything it cannot read as a sha leaves the
// review untouched.
func TestRgaaReviewStaleAnchorStillPublishes(t *testing.T) {
	rgaaReviewNeeds(t, "node", "git")
	ws, git := rgaaReviewRepo(t)
	rgaaReviewWrite(t, ws, "src/App.tsx", "export const App = () => <main><img src=\"a.png\" /></main>;\n")
	git("add", "-A")
	git("commit", "--quiet", "-m", "one")
	parent := git("rev-parse", "HEAD")
	rgaaReviewWrite(t, ws, "src/App.tsx", "export const App = () => <main><img src=\"b.png\" /></main>;\n")
	git("add", "-A")
	git("commit", "--quiet", "-m", "two")
	head := git("rev-parse", "HEAD")

	run := func(t *testing.T, reviewed string) (*rgaaReviewPublished, map[string]any) {
		t.Helper()
		values := rgaaReviewPublishValues(ws, reviewed)
		values["input.engine_findings"] = []any{
			map[string]any{"criterion": "1.1", "criteria": []any{"1.1"}, "file": "src/App.tsx", "line": 1, "severity": "majeur", "message": "Image sans alternative textuelle.", "remediation": "Ajouter alt.", "ruleId": "img-alt-missing"},
		}
		return rgaaReviewPublish(t, values)
	}

	t.Run("tree moved: drops the anchors, still publishes the status", func(t *testing.T) {
		got, out := run(t, parent)
		if got == nil {
			t.Fatal("no publish at all — the pull request is left with no answer")
		}
		if got.Gate == nil {
			t.Error("published without a status payload")
		}
		if len(got.Comments) != 0 {
			t.Errorf("posted %d inline comment(s) anchored to a tree that moved", len(got.Comments))
		}
		if !strings.Contains(got.Summary, "Le HEAD a changé depuis la revue") {
			t.Errorf("the summary must say why the anchors are gone: %s", got.Summary)
		}
		if !strings.Contains(got.Summary, "Constats sans ancrage dans le diff") || !strings.Contains(got.Summary, "src/App.tsx:1") {
			t.Errorf("stale findings must remain readable in the summary: %s", got.Summary)
		}
		if out["published"] != true {
			t.Errorf("published = %v, want true", out["published"])
		}
	})

	t.Run("tree unchanged: keeps the anchors", func(t *testing.T) {
		got, _ := run(t, head)
		if got == nil || len(got.Comments) != 1 {
			t.Fatalf("a review of the current head must post its inline comment, got %+v", got)
		}
	})

	for _, tc := range []struct{ name, sha string }{
		{"empty", ""},
		{"not hex", "not-a-sha-at-all"},
	} {
		t.Run("unreadable sha ("+tc.name+"): publishes normally", func(t *testing.T) {
			got, _ := run(t, tc.sha)
			if got == nil {
				t.Fatal("swallowed the review over a value the guard could not evaluate")
			}
			if len(got.Comments) == 0 {
				t.Error("dropped the inline comments over a value the guard could not evaluate")
			}
			if _, pinned := got.Gate["audited_sha"]; pinned {
				t.Errorf("pinned the status to %q, which is no sha", got.Gate["audited_sha"])
			}
		})
	}
}
