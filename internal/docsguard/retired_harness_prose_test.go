package docsguard

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/backend/backendcaps"
	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/docfences"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
	"github.com/SocialGouv/iterion/pkg/dsl/types"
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
// A page is read with markdown emphasis and code spans dropped (`*`, `__`,
// a `_` not set between two letters or digits, `` ` ``, `<code>`), an escaped
// `\_` read as `_`, a link read as its text, blockquote markers stripped, a
// word hyphenated across a line break joined, the hyphen variants (U+2010,
// U+2011) read as `-`, the arrow spellings ⇄, ⟷, <->, <=>, &harr;, &#8596;
// and &#x2194; read as a `↔` with no space around it (a no-break space
// included), its whitespace collapsed and its case folded: a phrase wrapped
// over two lines, set in bold or italics or linked is still the phrase.

// retiredHarnessPhrases are the phrases, in their normalized form, and what
// each taught.
var retiredHarnessPhrases = []struct{ phrase, taught string }{
	{"feature-paritary", "claw and claude_code as feature-paritary peers"},
	{"interchangeable on the same node", "claw and claude_code as interchangeable on one node"},
	{"parity doctrine", "the claw ↔ claude_code parity doctrine by its name"},
	{"claw↔claude_code", "claw and claude_code as a pair of peers"},
	{"claude_code↔claw", "claw and claude_code as a pair of peers"},
	{"parity rule above", "the claw ↔ claude_code parity rule as a rule still in force"},
	{"open parity gaps", "the unwired cells of the bridges as gaps to wire"},
	{"claude_code | recommended", "a CLI delegate as the recommended backend"},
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

var (
	retiredHarnessEmphasis = strings.NewReplacer("`", "", "*", "", "__", "", "\\_", "_",
		"<code>", "", "</code>", "",
		"\u2010", "-", "\u2011", "-",
		"⇄", "↔", "⟷", "↔", "<->", "↔", "<=>", "↔", "&harr;", "↔", "&#8596;", "↔", "&#x2194;", "↔")
	retiredHarnessOpenUnderscore  = regexp.MustCompile(`(^|[^\pL\pN])_+`)
	retiredHarnessCloseUnderscore = regexp.MustCompile(`_+([^\pL\pN]|$)`)
	retiredHarnessLink            = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	retiredHarnessArrow           = regexp.MustCompile(`[\s\p{Zs}]*↔[\s\p{Zs}]*`)
	retiredHarnessWordBreak       = regexp.MustCompile(`[\pL\pN]-$`)
)

// retiredHarnessNormalize folds a page into the form the phrases are written
// in.
func retiredHarnessNormalize(md string) string {
	var b strings.Builder
	prevBroken := false
	for _, line := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n") {
		line = retiredHarnessEmphasis.Replace(strings.TrimLeft(strings.TrimSpace(line), "> "))
		line = retiredHarnessOpenUnderscore.ReplaceAllString(line, "$1")
		line = retiredHarnessCloseUnderscore.ReplaceAllString(line, "$1")
		if !prevBroken {
			b.WriteByte(' ')
		}
		b.WriteString(line)
		prevBroken = retiredHarnessWordBreak.MatchString(line)
	}
	text := retiredHarnessLink.ReplaceAllString(b.String(), "$1")
	text = retiredHarnessArrow.ReplaceAllString(text, "↔")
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
	if got := retiredHarnessHits("> it does not extend the claw ↔ claude_code parity\n> doctrine to the five"); !slices.Equal(got, []string{"parity doctrine", "claw↔claude_code"}) {
		t.Fatalf("a phrase wrapped across blockquote lines is not read whole: %q", got)
	}
	for _, spelling := range []string{
		"the roadmap with claude_code⇄claw parity",
		"still state claw↔claude_code parity.",
		"claw <-> claude_code are peers",
		"claw <=> claude_code are peers",
		"claw &harr; claude_code are peers",
		"claw ⟷ claude_code are peers",
		"claw\u00a0↔\u00a0claude_code are peers",
		"claw &#8596; claude_code are peers",
		"claw &#x2194; claude_code are peers",
		"claw ↔ claude\\_code are peers",
		"<code>claw</code> ↔ <code>claude_code</code> are peers",
		"| `claude_code` | _recommended_ |",
		"_claw_ ↔ _claude_code_ are peers",
		"__claw__ ↔ __claude_code__ are peers",
		"[claw](backends.md) ↔ [claude_code](backends.md) are peers",
		"they are feature-\nparitary",
		"they are feature\u2011paritary",
		"| `claude_code` | recommended | Runs the `claude` CLI as a subprocess with full tool access |",
		"the parity rule above (\"wired — or typed-refused — for the other\") is not\nyet honoured",
		"The open parity gaps, in one list:",
	} {
		if got := retiredHarnessHits(spelling); len(got) == 0 {
			t.Fatalf("the matcher reads nothing in %q, a spelling of a retired phrase", spelling)
		}
	}
	if got := retiredHarnessHits("a well-\n- formed list item and a claw\n- claude_code pair"); len(got) != 0 {
		t.Fatalf("a list item after a hyphenated line reads as a retired phrase: %q", got)
	}
	if got := retiredHarnessHits("`claw` is the only harness; `claude_code` is a frozen bridge."); len(got) != 0 {
		t.Fatalf("the doctrine ADR-178 states reads as the retired one: %q", got)
	}
	if got := retiredHarnessHits("The parity\nrule survives the freeze in that form: nothing works silently on one backend\nonly."); len(got) != 0 {
		t.Fatalf("the parity rule ADR-178 keeps in force reads as the retired one: %q", got)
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

// retiredHarnessBackendList reads the backtick-quoted names src lists after
// marker, up to the end of that sentence — across line breaks, so a list
// wrapped over two lines is read whole. A marker src holds twice is refused:
// which of the two lists is the page's answer is not the guard's to guess.
func retiredHarnessBackendList(t *testing.T, page, src, marker string) map[string]bool {
	t.Helper()
	switch n := strings.Count(src, marker); {
	case n == 0:
		t.Fatalf("%s no longer says %q — the list of backends that serve `session: persist` moved; move the guard with it", page, marker)
	case n > 1:
		t.Fatalf("%s says %q %d times — keep one list of the backends that serve `session: persist`", page, marker, n)
	}
	_, after, _ := strings.Cut(src, marker)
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

// retiredHarnessContinuity are the session modes that read the upstream
// node's `_session_id`: they continue a conversation across nodes.
var retiredHarnessContinuity = map[ast.SessionMode]bool{
	types.SessionInherit:            true,
	types.SessionInheritIfAvailable: true,
	types.SessionFork:               true,
}

// retiredHarnessFenceBackend is the backend a node of a fence runs on: its
// own, else its workflow's default_backend, read by the default of a
// `${VAR:-x}` form. Empty is credential detection, which the fence does not
// decide.
func retiredHarnessFenceBackend(own string, file *ast.File) string {
	b := own
	if b == "" {
		for _, w := range file.Workflows {
			if w.DefaultBackend != "" {
				b = w.DefaultBackend
			}
		}
	}
	if inner, ok := strings.CutPrefix(b, "${"); ok {
		if _, def, ok := strings.Cut(strings.TrimSuffix(inner, "}"), ":-"); ok {
			b = def
		}
	}
	return b
}

// retiredHarnessContinuityRefusals returns, for each agent and judge of a
// fence that continues a session on a backend the registry does not serve
// `_session_id` resume on, a line naming the node, and how many nodes the
// fence pins to a backend.
func retiredHarnessContinuityRefusals(file *ast.File) (refusals []string, pinned int) {
	var decls []struct {
		name string
		llm  ast.LLMDecl
	}
	for _, a := range file.Agents {
		decls = append(decls, struct {
			name string
			llm  ast.LLMDecl
		}{a.Name, a.LLMDecl})
	}
	for _, j := range file.Judges {
		decls = append(decls, struct {
			name string
			llm  ast.LLMDecl
		}{j.Name, j.LLMDecl})
	}
	for _, d := range decls {
		backend := retiredHarnessFenceBackend(d.llm.Backend, file)
		if backend == "" {
			continue
		}
		pinned++
		if retiredHarnessContinuity[d.llm.Session] && !backendcaps.Offers(backend, backendcaps.SessionIDResume) {
			refusals = append(refusals, fmt.Sprintf("node %q has session: %s on %q, which the registry does not serve _session_id resume on (%s)", d.name, d.llm.Session, backend, backendcaps.Verdict(backend, backendcaps.SessionIDResume)))
		}
	}
	return refusals, pinned
}

// TestNoDocFenceContinuesASessionTheBackendDoesNotServe holds the `iter`
// fences of the teaching pages to the registry: a node that inherits or forks
// the upstream session on a backend that never hands a `_session_id` on (claw
// keeps a conversation only under `session: persist`) runs a fresh session,
// and a page that shows it teaches a pattern that does not do what it says.
// Standalone fences and `fragment` fences are read; anti-examples and wrapped
// fragments are not programs to copy.
func TestNoDocFenceContinuesASessionTheBackendDoesNotServe(t *testing.T) {
	if backendcaps.Offers("claw", backendcaps.SessionIDResume) {
		t.Fatalf("the registry now serves _session_id resume on claw — this guard's premise is gone; drop it, and the note of docs/references/patterns.md §9 with it")
	}
	fork := "dsl: 2\n\nagent worker:\n  backend: \"claw\"\n  model: \"openai/gpt-5.4-mini\"\n\nagent reader:\n  backend: \"claw\"\n  model: \"openai/gpt-5.4-mini\"\n  session: fork\n"
	pr, err := parser.Parse("self-check.bot", fork)
	if err != nil {
		t.Fatalf("the self-check source does not parse: %v", err)
	}
	if got, _ := retiredHarnessContinuityRefusals(pr.File); len(got) != 1 {
		t.Fatalf("a claw node with session: fork reads as %q — every fence below is unchecked", got)
	}

	root := filepath.Join("..", "..")
	fences, pinned := 0, 0
	for _, page := range retiredHarnessPages(t) {
		found, err := docfences.Extract(filepath.Join(root, filepath.FromSlash(page)), "iter")
		if err != nil {
			t.Fatalf("%s: %v", page, err)
		}
		for _, f := range found {
			if f.Info != "" && f.Info != "fragment" {
				continue
			}
			pr, err := parser.Parse(page, f.Body)
			if err != nil {
				t.Errorf("%s:%d: the fence cannot be read: %v", page, f.Line, err)
				continue
			}
			fences++
			refusals, n := retiredHarnessContinuityRefusals(pr.File)
			pinned += n
			for _, r := range refusals {
				t.Errorf("%s:%d: %s — that node runs a fresh session; on claw, hand the reader what it needs through the upstream output, or show the pattern on the claude_code bridge with a note saying so", page, f.Line, r)
			}
		}
	}
	if fences < 100 || pinned < 20 {
		t.Fatalf("read %d fence(s) and %d node(s) pinned to a backend, want at least 100 and 20: the reading stopped finding the fences it guards", fences, pinned)
	}
}
