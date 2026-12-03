package docsguard

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/backend/backendcaps"
)

// ADR-178 makes claw the only harness: claude_code is a frozen bridge until
// v9 and the five other CLI delegates retire in v8. The teaching pages used to
// say otherwise — claw and claude_code feature-paritary, the CLI delegates
// "recommended" — and a revert, a stale merge or a page copied from an old one
// would bring the sentence back with nobody deciding it.
//
// This guard is a best-effort tripwire, not a proof. It reads a short, exact
// list of phrases that taught the retired doctrine (retiredHarnessPhrases),
// over a fixed set of teaching pages, and fails on one found outside an
// allowlist whose every entry says why it may keep the phrase. A sentence
// that teaches the old doctrine in other words passes; chasing every spelling
// is what text guards that churn forever do, and review is the net for the
// rest. What the guard does decide: none of these phrases comes back
// unnoticed, and no allowlist entry outlives the phrase it excused.
//
// A page is read with markdown emphasis and code spans dropped (`*`, `` ` ``),
// blockquote markers stripped, its whitespace collapsed and its case folded,
// so a phrase wrapped over two lines or set in bold is still the phrase.

// retiredHarnessPhrases are the phrases, in their normalized form, and what
// each taught.
var retiredHarnessPhrases = []struct{ phrase, taught string }{
	{"feature-paritary", "claw and claude_code as feature-paritary peers"},
	{"interchangeable on the same node", "claw and claude_code as interchangeable on one node"},
	{"parity doctrine", "the claw ↔ claude_code parity doctrine by its name"},
	{"claw ↔ claude_code", "claw and claude_code as a pair of peers"},
	{"claude_code ↔ claw", "claw and claude_code as a pair of peers"},
	{"in-process twin", "claw as the twin of a CLI delegate"},
	{"default implementation harness", "claude_code as the default harness"},
	{"recommended cli", "a CLI delegate as the recommended backend"},
	{"recommended coding-agent", "a CLI delegate as the recommended backend"},
	{"recommended external cli", "a CLI delegate as the recommended backend"},
}

// retiredHarnessAllowlist names the paths that may keep a phrase, and why. A
// key ending in "/" is a directory; any other key is one file, and must still
// hold a phrase — an entry whose phrase is gone is dropped, not kept "just in
// case".
var retiredHarnessAllowlist = map[string]string{
	"docs/adr/":                  "dated decision records: ADR-178 quotes the doctrine it retires, and a record keeps the words of its day",
	"docs/changelog/":            "generated release history: each entry is the changelog of its release",
	"docs/bot-runs/review-pr.md": "a dated run report quoting the doctrine as the run read it",
}

// retiredHarnessRoots are the teaching surfaces the guard reads: the docs
// tree, the agent instruction files, the DSL skill and the repo skills.
var retiredHarnessRoots = []string{"docs", "skills", "README.md", "AGENTS.md", "CLAUDE.md", "SKILL.md"}

var retiredHarnessEmphasis = strings.NewReplacer("`", "", "*", "")

// retiredHarnessNormalize folds a page into the form the phrases are written
// in.
func retiredHarnessNormalize(md string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimLeft(strings.TrimSpace(line), "> ")
	}
	text := retiredHarnessEmphasis.Replace(strings.Join(lines, " "))
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}

// retiredHarnessHits returns the phrases md holds.
func retiredHarnessHits(md string) []string {
	text := retiredHarnessNormalize(md)
	var hits []string
	for _, p := range retiredHarnessPhrases {
		if strings.Contains(text, p.phrase) {
			hits = append(hits, p.phrase)
		}
	}
	return hits
}

// retiredHarnessAllowed is the allowlist key that excuses path, if any.
func retiredHarnessAllowed(path string) (string, bool) {
	for key := range retiredHarnessAllowlist {
		if path == key || (strings.HasSuffix(key, "/") && strings.HasPrefix(path, key)) {
			return key, true
		}
	}
	return "", false
}

// retiredHarnessPages lists the markdown pages under the roots, as
// slash-separated paths from the repository root.
func retiredHarnessPages(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..")
	var pages []string
	for _, r := range retiredHarnessRoots {
		start := filepath.Join(root, r)
		info, err := os.Stat(start)
		if err != nil {
			t.Fatalf("%s: %v — a teaching surface the guard reads moved; move the root with it", r, err)
		}
		if !info.IsDir() {
			pages = append(pages, r)
			continue
		}
		err = filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".vitepress") {
				return filepath.SkipDir
			}
			if !d.IsDir() && strings.HasSuffix(p, ".md") {
				rel, err := filepath.Rel(root, p)
				if err != nil {
					return err
				}
				pages = append(pages, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walking %s: %v", r, err)
		}
	}
	sort.Strings(pages)
	return pages
}

func TestNoTeachingPageTeachesTheRetiredHarnessDoctrine(t *testing.T) {
	// The matcher must read the sentence it exists to refuse, as docs/backends.md
	// wrapped it, or every page below is unchecked.
	old := "These two are not alternatives at different tiers — they are meant to be\n" +
		"**feature-paritary and interchangeable on the same node**. `claude_code` is\n" +
		"the more stable, mature harness today; `claw` is the in-process twin that\n"
	if got := retiredHarnessHits(old); !slices.Equal(got, []string{"feature-paritary", "interchangeable on the same node", "in-process twin"}) {
		t.Fatalf("the matcher reads %q in the parity sentence it exists to refuse — every page below is unchecked", got)
	}
	if got := retiredHarnessHits("> it does not extend the claw ↔ claude_code parity\n> doctrine to the five"); !slices.Equal(got, []string{"parity doctrine", "claw ↔ claude_code"}) {
		t.Fatalf("a phrase wrapped across blockquote lines is not read whole: %q", got)
	}
	if got := retiredHarnessHits("`claw` is the only harness; `claude_code` is a frozen bridge."); len(got) != 0 {
		t.Fatalf("the doctrine ADR-178 states reads as the retired one: %q", got)
	}

	used := map[string]bool{}
	for _, page := range retiredHarnessPages(t) {
		hits := retiredHarnessHits(forgeProseSource(t, strings.Split(page, "/")...))
		if len(hits) == 0 {
			continue
		}
		if key, ok := retiredHarnessAllowed(page); ok {
			used[key] = true
			continue
		}
		for _, hit := range hits {
			taught := ""
			for _, p := range retiredHarnessPhrases {
				if p.phrase == hit {
					taught = p.taught
				}
			}
			t.Errorf("%s: %q teaches %s — ADR-178 makes claw the only harness, claude_code a frozen bridge until v9 and the five other CLI delegates deprecated; say that, or allowlist the page with the reason it may keep the words", page, hit, taught)
		}
	}
	for key, why := range retiredHarnessAllowlist {
		if why == "" {
			t.Errorf("allowlist entry %q gives no reason", key)
		}
		if !strings.HasSuffix(key, "/") && !used[key] {
			t.Errorf("allowlist entry %q no longer holds a retired phrase — drop the entry", key)
		}
	}
}

// retiredHarnessBackendName is a backend name as the pages quote it.
var retiredHarnessBackendName = regexp.MustCompile("`([a-z_]+)`")

// retiredHarnessBackendList reads the backtick-quoted names of the line of
// src that holds marker, after the marker and up to the end of that sentence.
func retiredHarnessBackendList(t *testing.T, page, src, marker string) map[string]bool {
	t.Helper()
	for _, line := range strings.Split(src, "\n") {
		_, after, ok := strings.Cut(line, marker)
		if !ok {
			continue
		}
		if end := strings.IndexAny(after, ".)"); end >= 0 {
			after = after[:end]
		}
		names := map[string]bool{}
		for _, m := range retiredHarnessBackendName.FindAllStringSubmatch(after, -1) {
			names[m[1]] = true
		}
		if len(names) == 0 {
			t.Fatalf("%s: %q lists no backend", page, marker)
		}
		return names
	}
	t.Fatalf("%s no longer says %q — the list of backends that serve `session: persist` moved; move the guard with it", page, marker)
	return nil
}

// TestThePersistBackendListsMatchTheRegistry holds the two pages that teach
// which backends serve `session: persist` to the registry cells the runtime
// reads (ClawExecutor.SessionResumeCapability offers persist where
// backendcaps.Offers does): a backend the registry serves and a page omits,
// or one a page names and the registry does not serve, fails — both ways.
func TestThePersistBackendListsMatchTheRegistry(t *testing.T) {
	served := backendcaps.Set(backendcaps.SessionPersist, backendcaps.Shipped, backendcaps.Partial)
	if !served["claw"] {
		t.Fatalf("the registry no longer serves session: persist on claw — the harness lost a capability; the pages below cannot be checked against that")
	}
	for _, page := range []struct{ path, marker string }{
		{"SKILL.md", "Supported backends: "},
		{"docs/dsl.md", "(supported backends: "},
	} {
		listed := retiredHarnessBackendList(t, page.path, forgeProseSource(t, strings.Split(page.path, "/")...), page.marker)
		for name := range served {
			if !listed[name] {
				t.Errorf("%s: the registry serves session: persist on %q, which the page omits", page.path, name)
			}
		}
		for name := range listed {
			if !served[name] {
				t.Errorf("%s: names %q for session: persist, which the registry does not serve (%s)", page.path, name, backendcaps.Verdict(name, backendcaps.SessionPersist))
			}
		}
	}
}
