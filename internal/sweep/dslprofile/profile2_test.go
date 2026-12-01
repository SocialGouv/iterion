package dslprofile

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/gittest"
	"github.com/SocialGouv/iterion/internal/sweepwalk"
	"github.com/SocialGouv/iterion/pkg/dsl/docfences"
	"github.com/SocialGouv/iterion/pkg/dsl/migrate"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
	gitlib "github.com/SocialGouv/iterion/pkg/git"
)

// wantProfile is the syntax profile the repository's own DSL is written in.
// A header naming a newer profile passes: it is not the headerless form this
// guard keeps out.
const wantProfile = 2

// allowlistFile names the paths that stay headerless for now, one per line
// with its reason.
const allowlistFile = "testdata/headerless.txt"

// The floors say a walk that reads fewer files judged less than the tree
// holds: 189 tracked .bot files and 157 fences, 55 of them programs, when
// the guard landed.
const (
	minBotFiles      = 150
	minFences        = 100
	minProgramFences = 40
)

var (
	workflowDecl = regexp.MustCompile(`(?m)^workflow\s`)
	promptDecl   = regexp.MustCompile(`(?m)^prompt\s`)
)

// headerless reports whether a `.bot` source lacks a `dsl:` header at or
// above wantProfile on its first significant line: absent, malformed, or
// naming profile 1.
func headerless(src string) bool {
	return parser.ReadPreamble(parser.NormalizeSource(src)).Profile < wantProfile
}

// isProgram reports whether a fence is one a reader copies as a whole
// program: untagged (it must parse and compile alone), or declaring a
// workflow whatever its tag.
func isProgram(f docfences.Fence) bool {
	return f.Info == "" || workflowDecl.MatchString(f.Body)
}

// readsDifferently reports whether a fence's text means something else
// under profile 1 than under profile 2: the migration of its body changes
// more than the header (a quoted literal re-spelled, a directive removed),
// or a prompt of it keeps a paragraph break profile 1 drops.
//
// A wrapped fragment (`fragment:edges`, `fragment:workflow`,
// `fragment:<kind>`) is not a file the migration reads, and neither is a body
// the parser refuses (an `invalid` anti-example): for those the reading is
// textual and errs toward the header — a backslash anywhere, or a prompt
// declaration, asks for it.
func readsDifferently(f docfences.Fence) bool {
	if !strings.HasPrefix(f.Info, "fragment:") {
		if res, err := migrate.Bytes(f.File, []byte(f.Body), migrate.Options{To: wantProfile}); err == nil {
			if len(res.Prompts) > 0 {
				return true
			}
			for _, c := range res.Changes {
				if c.Kind != "header" {
					return true
				}
			}
			return false
		}
	}
	return strings.Contains(f.Body, `\`) || promptDecl.MatchString(f.Body)
}

// fenceTag spells a fence's opening as the page writes it.
func fenceTag(f docfences.Fence) string {
	return strings.TrimSpace("`iter "+f.Info) + "`"
}

// fenceTally counts what the fence walk judged, for its floors.
type fenceTally struct{ fences, programs int }

// judgeFences returns what is wrong with the ```iter fences of one page,
// one line per fence: a program without the header, or a fragment that
// reads differently in profile 2 without it.
func judgeFences(path string, tally *fenceTally) ([]string, error) {
	fences, err := docfences.Extract(path, "iter")
	if err != nil {
		return nil, err
	}
	var found []string
	for _, f := range fences {
		tally.fences++
		program := isProgram(f)
		if program {
			tally.programs++
		}
		if parser.ReadPreamble(parser.NormalizeSource(f.Body)).Profile >= wantProfile {
			continue
		}
		switch {
		case program:
			found = append(found, fmt.Sprintf("line %d: the %s fence is a program without `dsl: %d` as its first line", f.Line, fenceTag(f), wantProfile))
		case readsDifferently(f):
			found = append(found, fmt.Sprintf("line %d: the %s fragment reads differently in profile %d (a backslash literal or a prompt's blank line) and carries no `dsl: %d`", f.Line, fenceTag(f), wantProfile, wantProfile))
		}
	}
	return found, nil
}

// trackedFiles lists the repository-relative paths git tracks under root
// that match one pathspec, vendored modules left out.
func trackedFiles(t *testing.T, root, pathspec string) []string {
	t.Helper()
	out, err := gittest.Cmd(root, gitlib.NoRunHooks("ls-files", "-z", "--", pathspec, ":(exclude)vendor/")...).Output()
	if err != nil {
		t.Fatalf("git ls-files %s in %s: %v", pathspec, root, err)
	}
	var files []string
	for _, rel := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if rel != "" {
			files = append(files, rel)
		}
	}
	return files
}

// readAllowlist parses the allowlist: `<path> <reason>` per line, `#`
// comments and blank lines skipped. A line without a reason, or a path named
// twice, is a defect of the list.
func readAllowlist(text string) (map[string]string, error) {
	allow := map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		path, reason, _ := strings.Cut(line, " ")
		reason = strings.TrimSpace(reason)
		if reason == "" {
			return nil, fmt.Errorf("%s:%d: %q names no reason", allowlistFile, i+1, path)
		}
		if _, dup := allow[path]; dup {
			return nil, fmt.Errorf("%s:%d: %q is listed twice", allowlistFile, i+1, path)
		}
		allow[path] = reason
	}
	return allow, nil
}

// verdict holds what the walk found against the allowlist: a finding on a
// path the list does not name, and an entry whose path has no finding
// (stale: the path was fixed, moved or removed).
func verdict(found map[string][]string, allow map[string]string) (unlisted, stale []string) {
	for path, what := range found {
		if _, ok := allow[path]; !ok {
			for _, w := range what {
				unlisted = append(unlisted, path+": "+w)
			}
		}
	}
	for path := range allow {
		if len(found[path]) == 0 {
			stale = append(stale, path)
		}
	}
	sort.Strings(unlisted)
	sort.Strings(stale)
	return unlisted, stale
}

// TestTheRepositoryDSLIsWrittenInProfile2 is the guard: every tracked .bot
// file opens with `dsl: 2`, and every ```iter fence of the tracked markdown
// is written in profile 2 — a program carries the header, a fragment
// carries it when its text reads differently without it. A path of
// testdata/headerless.txt is exempt for its reason, and an entry the tree
// no longer needs fails the guard.
func TestTheRepositoryDSLIsWrittenInProfile2(t *testing.T) {
	root := sweepwalk.ModuleRoot(t)
	found := map[string][]string{}

	bots := trackedFiles(t, root, "*.bot")
	if len(bots) < minBotFiles {
		t.Fatalf("git lists %d tracked .bot files, want at least %d — the walk judges less than the tree holds, so its silence means nothing", len(bots), minBotFiles)
	}
	witness := false
	for _, rel := range bots {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if rel == "e2e/testdata/exhaustive_dsl_coverage.bot" {
			witness = true
		}
		if headerless(string(src)) {
			found[rel] = append(found[rel], fmt.Sprintf("no `dsl: %d` header on the first significant line — rewrite it with `iterion dsl migrate --to %d %s`", wantProfile, wantProfile, rel))
		}
	}
	if !witness {
		t.Fatal("witness: e2e/testdata/exhaustive_dsl_coverage.bot is not among the tracked .bot files the walk read")
	}

	var tally fenceTally
	for _, rel := range trackedFiles(t, root, "*.md") {
		full := filepath.Join(root, filepath.FromSlash(rel))
		raw, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if !docfences.HasFence(raw, "iter") {
			continue
		}
		what, err := judgeFences(full, &tally)
		if err != nil {
			t.Fatalf("read the fences of %s: %v", rel, err)
		}
		found[rel] = append(found[rel], what...)
	}
	if tally.fences < minFences || tally.programs < minProgramFences {
		t.Fatalf("the walk judged %d ```iter fences, %d of them programs, want at least %d and %d — it judges less than the tree holds", tally.fences, tally.programs, minFences, minProgramFences)
	}
	t.Logf("judged %d .bot files and %d ```iter fences (%d programs)", len(bots), tally.fences, tally.programs)

	raw, err := os.ReadFile(allowlistFile)
	if err != nil {
		t.Fatalf("read %s: %v", allowlistFile, err)
	}
	allow, err := readAllowlist(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	unlisted, stale := verdict(found, allow)
	if len(unlisted) > 0 {
		t.Errorf("%d place(s) of the repository's DSL are not written in profile %d — add the header (`iterion dsl migrate --to %d` rewrites a .bot and keeps its literals' values), or name the path in %s with its reason:\n  %s",
			len(unlisted), wantProfile, wantProfile, allowlistFile, strings.Join(unlisted, "\n  "))
	}
	if len(stale) > 0 {
		t.Errorf("%d entr(ies) of %s exempt a path that has nothing left to exempt — remove them, so the list only shrinks:\n  %s",
			len(stale), allowlistFile, strings.Join(stale, "\n  "))
	}
}

// TestTheHeaderReadingRefusesEveryFormButProfile2 holds the .bot predicate
// alone: absent, profile 1 and malformed headers are refused, a header after
// the comment preamble passes.
func TestTheHeaderReadingRefusesEveryFormButProfile2(t *testing.T) {
	for _, c := range []struct {
		name, src string
		want      bool
	}{
		{"absent", "## a bot\nagent a:\n  model: \"m\"\n", true},
		{"profile 1", "dsl: 1\n\nagent a:\n  model: \"m\"\n", true},
		{"malformed", "dsl: two\n\nagent a:\n  model: \"m\"\n", true},
		{"below a declaration", "agent a:\n  model: \"m\"\ndsl: 2\n", true},
		{"after the comments", "## ---\n## name: x\n## ---\n\ndsl: 2\n\nagent a:\n  model: \"m\"\n", false},
		{"with a BOM and CRLF", "\ufeffdsl: 2\r\n\r\nagent a:\r\n  model: \"m\"\r\n", false},
	} {
		if got := headerless(c.src); got != c.want {
			t.Errorf("%s: headerless = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestTheFenceReadingNamesEachFenceItMustHead holds the fence predicate on a
// page of its own, one fence per rule, so each rule is seen refusing alone.
func TestTheFenceReadingNamesEachFenceItMustHead(t *testing.T) {
	page := strings.Join([]string{
		"```iter", // line 1: untagged program, no header
		"agent a:",
		"  model: \"m\"",
		"workflow w:",
		"  entry: a",
		"  a -> done",
		"```",
		"```iter fragment", // line 8: fragment declaring a workflow
		"workflow w:",
		"  entry: a",
		"  a -> done",
		"```",
		"```iter fragment", // line 13: backslash literal
		"vars:",
		"  config: json = \"{\\\"k\\\":1}\"",
		"```",
		"```iter fragment", // line 17: prompt with a paragraph break
		"prompt p:",
		"  first",
		"",
		"  second",
		"```",
		"```iter fragment:agent", // line 23: wrapped, backslash
		"system: \"a\\nb\"",
		"```",
		"```iter fragment", // line 26: reads the same in both profiles
		"vars:",
		"  n: int = 3",
		"```",
		"```iter", // line 30: headed program
		"dsl: 2",
		"",
		"agent a:",
		"  model: \"m\"",
		"workflow w:",
		"  entry: a",
		"  a -> done",
		"```",
		"",
	}, "\n")
	path := filepath.Join(t.TempDir(), "page.md")
	if err := os.WriteFile(path, []byte(page), 0o644); err != nil {
		t.Fatal(err)
	}
	var tally fenceTally
	found, err := judgeFences(path, &tally)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, f := range found {
		line, _, _ := strings.Cut(f, ":")
		lines = append(lines, line)
	}
	want := []string{"line 1", "line 8", "line 13", "line 17", "line 23"}
	if strings.Join(lines, ",") != strings.Join(want, ",") {
		t.Errorf("fences named = %v, want %v\n  %s", lines, want, strings.Join(found, "\n  "))
	}
	if tally.fences != 7 || tally.programs != 3 {
		t.Errorf("tally = %+v, want 7 fences of which 3 programs", tally)
	}
}

// TestTheVerdictRefusesAnUnlistedPathAndAStaleEntry holds the allowlist
// half alone: a finding on an unlisted path is reported, a listed one is
// not, and an entry with no finding left is stale.
func TestTheVerdictRefusesAnUnlistedPathAndAStaleEntry(t *testing.T) {
	found := map[string][]string{
		"a.bot":   {"no header"},
		"page.md": {"line 3: program"},
		"ok.md":   nil,
	}
	allow := map[string]string{"page.md": "kept for now", "gone.bot": "fixed since"}
	unlisted, stale := verdict(found, allow)
	if strings.Join(unlisted, ";") != "a.bot: no header" {
		t.Errorf("unlisted = %v, want only a.bot", unlisted)
	}
	if strings.Join(stale, ";") != "gone.bot" {
		t.Errorf("stale = %v, want only gone.bot", stale)
	}
	if _, err := readAllowlist("x.bot\n"); err == nil {
		t.Error("an entry without a reason was accepted")
	}
	if _, err := readAllowlist("x.bot r\nx.bot r\n"); err == nil {
		t.Error("a path listed twice was accepted")
	}
}
