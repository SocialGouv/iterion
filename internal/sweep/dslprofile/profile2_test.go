package dslprofile

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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
// with the number of findings it exempts there and its reason.
const allowlistFile = "testdata/headerless.txt"

// The floors say a walk that reads fewer files judged less than the tree
// holds. They sit well below the tree's counts, which the test logs
// ("judged N .bot files and M DSL fences (P programs)"), so adding or
// removing a file does not move them.
const (
	minBotFiles      = 150
	minFences        = 100
	minProgramFences = 40
)

// fenceLangs are the fence languages that hold DSL: `iter`, the one the
// docs harness (pkg/dsl/ir) compiles, and `bot` and `iterion`, which
// renderers show as DSL too.
var fenceLangs = []string{"iter", "bot", "iterion"}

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
// program: an untagged ```iter fence (the docs harness parses and compiles
// it alone), or any fence declaring a workflow whatever its language or tag.
func isProgram(lang string, f docfences.Fence) bool {
	return (lang == "iter" && f.Info == "") || workflowDecl.MatchString(f.Body)
}

// wrapFragment assembles a `fragment:edges`, `fragment:workflow` or
// `fragment:<kind>` fence the way the docs harness does
// (pkg/dsl/ir/docs_snippets_test.go): its body indented under a synthetic
// declaration, a leading `dsl:` line kept above it. ok is false for any
// other fence.
func wrapFragment(f docfences.Fence) (src string, ok bool) {
	kind, wrapped := strings.CutPrefix(f.Info, "fragment:")
	if !wrapped {
		return "", false
	}
	header, body := "", f.Body
	lines := strings.Split(body, "\n")
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "dsl:") {
			header = t + "\n"
			body = strings.Join(append(lines[:i:i], lines[i+1:]...), "\n")
		}
		break
	}
	var decl string
	switch kind {
	case "edges":
		decl = "workflow _snippet:\n  entry: " + firstEdgeSource(body)
	case "workflow":
		decl = "workflow _snippet:"
	default:
		decl = kind + " _snippet:"
	}
	var b strings.Builder
	b.WriteString(header + decl + "\n")
	for _, l := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			b.WriteString("  " + l)
		}
		b.WriteString("\n")
	}
	return b.String(), true
}

// firstEdgeSource returns the source node of the first edge line, for the
// synthetic `entry:` of an edges fragment.
func firstEdgeSource(body string) string {
	for _, l := range strings.Split(body, "\n") {
		s := strings.TrimSpace(l)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if i := strings.Index(s, "->"); i > 0 {
			return strings.TrimSpace(s[:i])
		}
	}
	return "_entry"
}

// readsDifferently reports whether a fence's text means something else
// under profile 1 than under profile 2: the migration of its body changes
// more than the header (a quoted literal re-spelled, a directive removed),
// or a prompt of it keeps a paragraph break profile 1 drops.
//
// A wrapped fragment (`fragment:edges`, `fragment:workflow`,
// `fragment:<kind>`) is migrated as the harness assembles it, so the body of
// a `fragment:prompt` fence is read as a prompt body. A text the migration
// refuses (an `invalid` anti-example, a fragment that does not parse) is read
// textually and errs toward the header: a backslash anywhere, or a prompt
// declaration, asks for it.
func readsDifferently(f docfences.Fence) bool {
	src := f.Body
	if wrapped, ok := wrapFragment(f); ok {
		src = wrapped
	}
	if res, err := migrate.Bytes(f.File, []byte(src), migrate.Options{To: wantProfile}); err == nil {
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
	return strings.Contains(f.Body, `\`) || promptDecl.MatchString(f.Body)
}

// fenceTag spells a fence's opening as the page writes it.
func fenceTag(lang string, f docfences.Fence) string {
	return strings.TrimSpace("`"+lang+" "+f.Info) + "`"
}

// hasDSLFence reports whether a page holds a fence of any of fenceLangs.
func hasDSLFence(raw []byte) bool {
	for _, lang := range fenceLangs {
		if docfences.HasFence(raw, lang) {
			return true
		}
	}
	return false
}

// fenceTally counts what the fence walk judged, for its floors.
type fenceTally struct{ fences, programs int }

// judgeFences returns what is wrong with the DSL fences of one page (every
// language of fenceLangs), one line per fence: a program without the
// header, or a fragment that reads differently in profile 2 without it.
func judgeFences(path string, tally *fenceTally) ([]string, error) {
	var found []string
	for _, lang := range fenceLangs {
		fences, err := docfences.Extract(path, lang)
		if err != nil {
			return nil, err
		}
		for _, f := range fences {
			tally.fences++
			program := isProgram(lang, f)
			if program {
				tally.programs++
			}
			if parser.ReadPreamble(parser.NormalizeSource(f.Body)).Profile >= wantProfile {
				continue
			}
			switch {
			case program:
				found = append(found, fmt.Sprintf("line %d: the %s fence is a program without `dsl: %d` as its first line", f.Line, fenceTag(lang, f), wantProfile))
			case readsDifferently(f):
				found = append(found, fmt.Sprintf("line %d: the %s fragment reads differently in profile %d (a backslash literal or a prompt's blank line) and carries no `dsl: %d`", f.Line, fenceTag(lang, f), wantProfile, wantProfile))
			}
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return findingLine(found[i]) < findingLine(found[j]) })
	return found, nil
}

// findingLine reads the line number a fence finding opens with.
func findingLine(finding string) int {
	var n int
	fmt.Sscanf(finding, "line %d:", &n)
	return n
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

// exemption is one allowlist entry: how many findings it exempts on its
// path, and why.
type exemption struct {
	count  int
	reason string
}

// readAllowlist parses the allowlist: `<path> <count> <reason>` per line,
// `#` comments and blank lines skipped. A line without a positive count or
// a reason, or a path named twice, is a defect of the list.
func readAllowlist(text string) (map[string]exemption, error) {
	allow := map[string]exemption{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		path, rest, _ := strings.Cut(line, " ")
		count, reason, _ := strings.Cut(strings.TrimSpace(rest), " ")
		n, err := strconv.Atoi(count)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("%s:%d: %q names no positive count of findings (got %q)", allowlistFile, i+1, path, count)
		}
		reason = strings.TrimSpace(reason)
		if reason == "" {
			return nil, fmt.Errorf("%s:%d: %q names no reason", allowlistFile, i+1, path)
		}
		if _, dup := allow[path]; dup {
			return nil, fmt.Errorf("%s:%d: %q is listed twice", allowlistFile, i+1, path)
		}
		allow[path] = exemption{count: n, reason: reason}
	}
	return allow, nil
}

// verdict holds what the walk found against the allowlist: every finding of
// a path the list does not name, or of a path holding more findings than
// its entry exempts; and an entry whose path holds fewer findings than it
// exempts (stale: a place was fixed, moved or removed).
func verdict(found map[string][]string, allow map[string]exemption) (unlisted, stale []string) {
	for path, what := range found {
		ex, ok := allow[path]
		if ok && len(what) <= ex.count {
			continue
		}
		note := ""
		if ok {
			note = fmt.Sprintf(" (%d findings, the entry exempts %d)", len(what), ex.count)
		}
		for _, w := range what {
			unlisted = append(unlisted, path+": "+w+note)
		}
	}
	for path, ex := range allow {
		if n := len(found[path]); n < ex.count {
			stale = append(stale, fmt.Sprintf("%s exempts %d, the path holds %d", path, ex.count, n))
		}
	}
	sort.Strings(unlisted)
	sort.Strings(stale)
	return unlisted, stale
}

// TestTheRepositoryDSLIsWrittenInProfile2 is the guard: every tracked .bot
// file opens with `dsl: 2`, and every ```iter, ```bot or ```iterion fence of
// the tracked markdown is written in profile 2 — a program carries the
// header, a fragment carries it when its text reads differently without it.
// A path of testdata/headerless.txt is exempt for as many findings as its
// entry counts, and an entry exempting more than its path holds fails the
// guard.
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
		if !hasDSLFence(raw) {
			continue
		}
		what, err := judgeFences(full, &tally)
		if err != nil {
			t.Fatalf("read the fences of %s: %v", rel, err)
		}
		found[rel] = append(found[rel], what...)
	}
	if tally.fences < minFences || tally.programs < minProgramFences {
		t.Fatalf("the walk judged %d DSL fences, %d of them programs, want at least %d and %d — it judges less than the tree holds", tally.fences, tally.programs, minFences, minProgramFences)
	}
	t.Logf("judged %d .bot files and %d DSL fences (%d programs)", len(bots), tally.fences, tally.programs)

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
		t.Errorf("%d entr(ies) of %s exempt more than their path holds — lower or remove them, so the list only shrinks:\n  %s",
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
		"```iter fragment:prompt", // line 39: wrapped prompt body, paragraph break
		"first paragraph",
		"",
		"second paragraph",
		"```",
		"```iter invalid", // line 44: refused by the parser, prompt with a paragraph break
		"prompt p:",
		"  first",
		"",
		"  second",
		"agent :",
		"```",
		"```iter fragment:prompt", // line 51: wrapped prompt body, one paragraph
		"only one paragraph",
		"```",
		"```bot", // line 54: a `bot` fence declaring a workflow, no header
		"agent a:",
		"  model: \"m\"",
		"workflow w:",
		"  entry: a",
		"  a -> done",
		"```",
		"```iterion", // line 61: an `iterion` fence, backslash literal
		"vars:",
		"  config: json = \"{\\\"k\\\":1}\"",
		"```",
		"```bot", // line 65: an untagged `bot` fence that reads the same: neither a program nor different
		"agent a:",
		"  model: \"m\"",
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
	want := []string{"line 1", "line 8", "line 13", "line 17", "line 23", "line 39", "line 44", "line 54", "line 61"}
	if strings.Join(lines, ",") != strings.Join(want, ",") {
		t.Errorf("fences named = %v, want %v\n  %s", lines, want, strings.Join(found, "\n  "))
	}
	if tally.fences != 13 || tally.programs != 4 {
		t.Errorf("tally = %+v, want 13 fences of which 4 programs", tally)
	}
}

// TestTheVerdictRefusesAnUnlistedPathAndAStaleEntry holds the allowlist
// half alone: a finding on an unlisted path is reported, a listed path is
// exempt up to its entry's count and reported past it, and an entry
// exempting more than its path holds is stale.
func TestTheVerdictRefusesAnUnlistedPathAndAStaleEntry(t *testing.T) {
	found := map[string][]string{
		"a.bot":    {"no header"},
		"page.md":  {"line 3: program"},
		"grown.md": {"line 3: program", "line 9: program"},
		"ok.md":    nil,
	}
	allow := map[string]exemption{
		"page.md":  {1, "kept for now"},
		"grown.md": {1, "kept for now"},
		"gone.bot": {1, "fixed since"},
		"less.md":  {2, "one fixed since"},
	}
	found["less.md"] = []string{"line 4: program"}
	unlisted, stale := verdict(found, allow)
	wantUnlisted := "a.bot: no header;" +
		"grown.md: line 3: program (2 findings, the entry exempts 1);" +
		"grown.md: line 9: program (2 findings, the entry exempts 1)"
	if got := strings.Join(unlisted, ";"); got != wantUnlisted {
		t.Errorf("unlisted = %q, want %q", got, wantUnlisted)
	}
	wantStale := "gone.bot exempts 1, the path holds 0;less.md exempts 2, the path holds 1"
	if got := strings.Join(stale, ";"); got != wantStale {
		t.Errorf("stale = %q, want %q", got, wantStale)
	}
	for _, bad := range []string{"x.bot\n", "x.bot reason only\n", "x.bot 0 r\n", "x.bot 1\n", "x.bot 1 r\nx.bot 1 r\n"} {
		if _, err := readAllowlist(bad); err == nil {
			t.Errorf("allowlist %q was accepted", bad)
		}
	}
	allowed, err := readAllowlist("# c\n\nx.bot 2 two places, kept\n")
	if err != nil || allowed["x.bot"] != (exemption{2, "two places, kept"}) {
		t.Errorf("readAllowlist = %+v, %v", allowed, err)
	}
}
