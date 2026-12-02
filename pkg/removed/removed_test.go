package removed_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/docsguard"
	"github.com/SocialGouv/iterion/pkg/removed"
)

// repoRoot is the repository root seen from this package's directory.
var repoRoot = filepath.Join("..", "..")

// pageHeadings reads the migration page and returns its headings in page
// order, with the anchors GitHub generates for them — docsguard's rule, the
// one the repository's link checker holds every `#fragment` to.
func pageHeadings(t *testing.T) []removed.Heading {
	t.Helper()
	path := filepath.Join(repoRoot, filepath.FromSlash(removed.PagePath))
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the migration page: %v", err)
	}
	headings, err := headingsOf(content)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return headings
}

// htmlCommentRe is an HTML comment on one line: GitHub does not render it, so
// a name written only there is not on the heading a reader sees.
var htmlCommentRe = regexp.MustCompile(`<!--.*?-->`)

// headingsOf returns the headings of a migration page's markdown as Check
// reads them. docsguard keeps every line that looks like a heading, an
// indented code block's included, so that a link checker never reports a
// live anchor as broken; Check needs the converse, a heading GitHub renders,
// so a heading indented four spaces or more (code outside a list, and the
// page nests no heading in a list) and one inside a list marker are refused,
// and the text Check reads has its HTML comments removed.
func headingsOf(content []byte) ([]removed.Heading, error) {
	var out []removed.Heading
	for _, h := range docsguard.Parse(removed.PagePath, content).Headings {
		text := strings.TrimLeft(h.Raw, " ")
		if indent := len(h.Raw) - len(text); indent >= 4 {
			return nil, fmt.Errorf("%s:%d: heading %q is indented %d spaces, an indented code block GitHub renders as code; the registry guard reads headings at the margin only", removed.PagePath, h.Line, h.Raw, indent)
		}
		level := len(text) - len(strings.TrimLeft(text, "#"))
		if level == 0 {
			return nil, fmt.Errorf("%s:%d: heading %q is not an ATX heading; the registry guard levels `#` headings only", removed.PagePath, h.Line, h.Raw)
		}
		out = append(out, removed.Heading{Level: level, Text: htmlCommentRe.ReplaceAllString(text, ""), Anchor: h.Anchor})
	}
	return out, nil
}

func TestTheRegistryHoldsAgainstTheMigrationPage(t *testing.T) {
	if err := removed.Check(removed.All(), pageHeadings(t)); err != nil {
		t.Fatalf("the registry breaks its contract with %s:\n%v", removed.PagePath, err)
	}
}

// The page presents the kinds' sections in Kinds order, the order Kinds and
// kindSections document.
func TestThePagePresentsTheKindsInKindsOrder(t *testing.T) {
	var want []string
	sections := map[string]bool{}
	for _, k := range removed.Kinds() {
		want = append(want, k.Section())
		sections[k.Section()] = true
	}
	var got []string
	for _, h := range pageHeadings(t) {
		if h.Level == 2 && sections[h.Anchor] {
			got = append(got, h.Anchor)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s presents the kind sections as %q; Kinds orders them %q", removed.PagePath, got, want)
	}
}

// A heading GitHub does not render as one, or a name only an HTML comment
// carries, is no section a refusal can send its reader to: the guard reads
// the page as GitHub renders it.
func TestTheGuardReadsTheHeadingsGitHubRenders(t *testing.T) {
	content, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(removed.PagePath)))
	if err != nil {
		t.Fatalf("read the migration page: %v", err)
	}
	const codex = "\n### Backend `codex`\n"
	if strings.Count(string(content), codex) != 1 {
		t.Fatalf("%s carries %q %d times, want once: the cases below edit that heading", removed.PagePath, codex, strings.Count(string(content), codex))
	}
	edit := func(heading string) []byte {
		return []byte(strings.Replace(string(content), codex, "\n"+heading+"\n", 1))
	}

	t.Run("a heading in an indented code block", func(t *testing.T) {
		_, err := headingsOf(edit("    ### Backend `codex`"))
		if err == nil || !strings.Contains(err.Error(), "is indented 4 spaces, an indented code block") {
			t.Fatalf("headingsOf = %v; want the indented heading refused", err)
		}
	})
	t.Run("a name only an HTML comment carries", func(t *testing.T) {
		page, err := headingsOf(edit("### Backend codex <!-- `codex` -->"))
		if err != nil {
			t.Fatalf("headingsOf: %v", err)
		}
		err = removed.Check(removed.All(), page)
		if err == nil || !strings.Contains(err.Error(), `does not name "codex" in inline code`) {
			t.Fatalf("Check = %v; want the heading refused for not naming codex", err)
		}
	})
}

// validPage is a page that carries the summary, every kind's section, a
// sub-heading for validEntry and one for a second backend.
func validPage() []removed.Heading {
	page := []removed.Heading{
		{Level: 1, Text: "# Migrating to v8", Anchor: "migrating-to-v8"},
		{Level: 2, Text: "## Summary", Anchor: removed.SummaryAnchor},
	}
	for _, k := range removed.Kinds() {
		page = append(page, removed.Heading{Level: 2, Text: "## " + string(k), Anchor: k.Section()})
		if k == removed.KindBackend {
			page = append(page,
				removed.Heading{Level: 3, Text: "### Backend `alpha`", Anchor: "backend-alpha"},
				removed.Heading{Level: 3, Text: "### Backend `beta`", Anchor: "backend-beta"},
			)
		}
	}
	return append(page, removed.Heading{Level: 2, Text: "## Named losses", Anchor: "named-losses"},
		removed.Heading{Level: 3, Text: "### The loss of `alpha`", Anchor: "the-loss-of-alpha"})
}

// retitled returns page with the heading of anchor given text.
func retitled(page []removed.Heading, anchor, text string) []removed.Heading {
	for i := range page {
		if page[i].Anchor == anchor {
			page[i].Text = text
		}
	}
	return page
}

func validEntry() removed.Removed {
	return removed.Removed{
		Kind:      removed.KindBackend,
		Name:      "alpha",
		RemovedIn: removed.V8,
		Remedy:    "Use backend claw.",
		Anchor:    "backend-alpha",
	}
}

// Each case breaks the contract in exactly one way on top of a registry and
// a page that pass, so each refusal is witnessed alone: a check that another
// rule happens to cover does not keep this test green.
func TestCheckRefusesEachBreachOnItsOwn(t *testing.T) {
	if err := removed.Check([]removed.Removed{validEntry()}, validPage()); err != nil {
		t.Fatalf("the baseline must pass for the cases below to mean anything: %v", err)
	}

	cases := []struct {
		name    string
		entries func() []removed.Removed
		page    func() []removed.Heading
		want    string
	}{
		{
			name: "an anchor missing from the page",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Anchor = "backend-gone"
				return []removed.Removed{e}
			},
			want: "anchor #backend-gone is no heading",
		},
		{
			name: "an entry with no anchor",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Anchor = ""
				return []removed.Removed{e}
			},
			want: "no anchor",
		},
		{
			name: "a row without a remedy",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Remedy = ""
				return []removed.Removed{e}
			},
			want: "no remedy",
		},
		{
			name: "a remedy of blanks",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Remedy = " \t\n"
				return []removed.Removed{e}
			},
			want: "no remedy",
		},
		{
			name: "two entries sharing an anchor",
			entries: func() []removed.Removed {
				b := validEntry()
				b.Name = "beta"
				return []removed.Removed{validEntry(), b}
			},
			page: func() []removed.Heading {
				return retitled(validPage(), "backend-alpha", "### Backends `alpha` and `beta`")
			},
			want: "anchor #backend-alpha is already",
		},
		{
			name: "one name declared twice under one kind",
			entries: func() []removed.Removed {
				b := validEntry()
				b.Anchor = "backend-beta"
				return []removed.Removed{validEntry(), b}
			},
			page: func() []removed.Heading {
				return retitled(validPage(), "backend-beta", "### Backend `alpha`, again")
			},
			want: "declared twice",
		},
		{
			name: "an unknown kind",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Kind = "plugin"
				return []removed.Removed{e}
			},
			want: `unknown kind "plugin"`,
		},
		{
			name: "an entry with no name",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Name = " "
				return []removed.Removed{e}
			},
			page: func() []removed.Heading {
				return retitled(validPage(), "backend-alpha", "### Backend ` `")
			},
			want: "no name",
		},
		{
			name: "a release that is not a bare X.Y.Z",
			entries: func() []removed.Removed {
				e := validEntry()
				e.RemovedIn = "v8.0.0"
				return []removed.Removed{e}
			},
			want: `removed_in "v8.0.0" is not a bare X.Y.Z release`,
		},
		{
			name: "an anchor at the summary",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Anchor = removed.SummaryAnchor
				return []removed.Removed{e}
			},
			want: "anchor #summary is a whole section",
		},
		{
			name: "an anchor at its kind's own section",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Anchor = removed.KindBackend.Section()
				return []removed.Removed{e}
			},
			want: "anchor #backends is a whole section",
		},
		{
			name: "an anchor under another section",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Anchor = "the-loss-of-alpha"
				return []removed.Removed{e}
			},
			want: "anchor #the-loss-of-alpha sits under #named-losses, not under its kind's section #backends",
		},
		{
			name: "an anchor under another kind's section",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Kind = removed.KindDSL
				return []removed.Removed{e}
			},
			want: "anchor #backend-alpha sits under #backends, not under its kind's section #dsl-constructs",
		},
		{
			name: "an anchor at another entry's heading",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Anchor = "backend-beta"
				return []removed.Removed{e}
			},
			want: "does not name \"alpha\" in inline code",
		},
		{
			name: "a name padded with blanks",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Name = " alpha "
				return []removed.Removed{e}
			},
			page: func() []removed.Heading {
				return retitled(validPage(), "backend-alpha", "### Backend ` alpha `")
			},
			want: "name holds U+0020",
		},
		{
			name: "a name holding an invisible character",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Name = "al\u200bpha"
				return []removed.Removed{e}
			},
			page: func() []removed.Heading {
				return retitled(validPage(), "backend-alpha", "### Backend `al\u200bpha`")
			},
			want: "name holds U+200B",
		},
		{
			name: "a release before v8",
			entries: func() []removed.Removed {
				e := validEntry()
				e.RemovedIn = "7.44.0"
				return []removed.Removed{e}
			},
			want: "removed_in 7.44.0 is before 8.0.0",
		},
		{
			name: "a kind whose section is missing from the page",
			page: func() []removed.Heading {
				return slices.DeleteFunc(validPage(), func(h removed.Heading) bool {
					return h.Anchor == removed.KindCLIFlag.Section()
				})
			},
			want: `kind "cli-flag": its section #cli-flags is not a level-2 heading`,
		},
		{
			name: "a kind whose section is not a level-2 heading",
			page: func() []removed.Heading {
				page := validPage()
				for i := range page {
					if page[i].Anchor == removed.KindCLIFlag.Section() {
						page[i].Level = 3
					}
				}
				return page
			},
			want: `kind "cli-flag": its section #cli-flags is not a level-2 heading`,
		},
		{
			name: "a heading that names the entry outside inline code",
			page: func() []removed.Heading {
				return retitled(validPage(), "backend-alpha", "### Backend alpha")
			},
			want: "does not name \"alpha\" in inline code",
		},
		{
			name: "a level-1 heading between the kind's section and the entry",
			page: func() []removed.Heading {
				page := validPage()
				i := slices.IndexFunc(page, func(h removed.Heading) bool { return h.Anchor == "backend-alpha" })
				return slices.Insert(page, i, removed.Heading{Level: 1, Text: "# Appendix", Anchor: "appendix"})
			},
			want: "anchor #backend-alpha sits under #, not under its kind's section #backends",
		},
		{
			name: "a name holding a NUL",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Name = "al\x00pha"
				return []removed.Removed{e}
			},
			page: func() []removed.Heading {
				return retitled(validPage(), "backend-alpha", "### Backend `al\x00pha`")
			},
			want: "name holds U+0000",
		},
		{
			name: "a name holding a DEL",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Name = "al\x7fpha"
				return []removed.Removed{e}
			},
			page: func() []removed.Heading {
				return retitled(validPage(), "backend-alpha", "### Backend `al\x7fpha`")
			},
			want: "name holds U+007F",
		},
		{
			name: "a kind whose section is a level-1 heading",
			page: func() []removed.Heading {
				page := validPage()
				for i := range page {
					if page[i].Anchor == removed.KindCLIFlag.Section() {
						page[i].Level = 1
					}
				}
				return page
			},
			want: `kind "cli-flag": its section #cli-flags is not a level-2 heading`,
		},
		{
			name: "a page without its summary",
			page: func() []removed.Heading {
				return slices.DeleteFunc(validPage(), func(h removed.Heading) bool {
					return h.Anchor == removed.SummaryAnchor
				})
			},
			want: "the summary #summary is not a level-2 heading",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := []removed.Removed{validEntry()}
			if tc.entries != nil {
				entries = tc.entries()
			}
			page := validPage()
			if tc.page != nil {
				page = tc.page()
			}
			err := removed.Check(entries, page)
			if err == nil {
				t.Fatalf("Check passed; want a refusal containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Check refused with %q; want it to contain %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Fatalf("Check refused in more than one way, so the case does not witness its rule alone:\n%v", err)
			}
		})
	}
}

// ADR-178 retires exactly these five backends in v8; claude_code is frozen
// and leaves in v9. A name added or dropped here is a decision, read in
// review against the record.
func TestTheBackendTableIsADR178sTierA(t *testing.T) {
	var names []string
	for _, r := range removed.All() {
		if r.Kind != removed.KindBackend {
			continue
		}
		names = append(names, r.Name)
		if r.RemovedIn != removed.V8 {
			t.Errorf("backend %q: removed_in %q, want %q", r.Name, r.RemovedIn, removed.V8)
		}
		if !strings.Contains(r.Remedy, "backend claw") {
			t.Errorf("backend %q: remedy %q does not name backend claw", r.Name, r.Remedy)
		}
	}
	want := []string{"codex", "pi", "kimi", "grok", "opencode"}
	if !slices.Equal(names, want) {
		t.Fatalf("backend entries = %q, want ADR-178's Tier A %q", names, want)
	}
	if _, ok := removed.Lookup(removed.KindBackend, "claude_code"); ok {
		t.Fatalf("claude_code is declared removed; ADR-178 keeps it through v8")
	}
}

func TestEveryEntryLinksItsSectionOnTheMigrationPage(t *testing.T) {
	const want = "https://github.com/SocialGouv/iterion/blob/main/docs/migrations/v8.md#"
	all := removed.All()
	if len(all) == 0 {
		t.Fatal("the registry declares nothing")
	}
	for _, r := range all {
		if got := r.Link(); got != want+r.Anchor {
			t.Errorf("%s %q links %q, want %q", r.Kind, r.Name, got, want+r.Anchor)
		}
		got, ok := removed.Lookup(r.Kind, r.Name)
		if !ok || got != r {
			t.Errorf("Lookup(%s, %q) = %+v, %v; want the entry itself", r.Kind, r.Name, got, ok)
		}
	}
	if _, ok := removed.Lookup(removed.KindDSL, "codex"); ok {
		t.Error("Lookup matched a name under another kind")
	}
}

func TestAllReturnsACopy(t *testing.T) {
	first := removed.All()
	want := first[0].Remedy
	first[0].Remedy = want + " (edited)"
	if got := removed.All()[0].Remedy; got != want {
		t.Fatalf("editing the slice All returned edited the registry: remedy %q, want %q", got, want)
	}
}

// The registry is read by every layer, the DSL compiler included; an import
// of iterion here would put that layer under this package, and a third-party
// import would hand every layer a dependency it did not choose.
func TestThePackageIsALeaf(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("list the package files: %v", err)
	}
	seen := 0
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		seen++
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("%s: unquote %s: %v", name, imp.Path.Value, err)
			}
			// A standard-library path has no dot in its first element; every
			// module path, iterion's included, has one.
			if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports %s: the registry is a leaf and imports only the standard library", name, path)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no non-test file read: the leaf check judged nothing")
	}
}

// Every Kind constant the package declares is one of Kinds, so it has a
// section the page must carry: a constant left out of the list would be a
// kind whose entries Check refuses as unknown and whose section nothing
// holds.
func TestEveryKindConstantIsListed(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "removed.go", nil, 0)
	if err != nil {
		t.Fatalf("parse removed.go: %v", err)
	}
	var declared []removed.Kind
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Kind" {
				continue
			}
			for _, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok {
					t.Fatalf("a Kind constant is not a string literal: %T", v)
				}
				k, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote %s: %v", lit.Value, err)
				}
				declared = append(declared, removed.Kind(k))
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("no Kind constant found: the check judged nothing")
	}
	listed := removed.Kinds()
	sections := map[string]removed.Kind{}
	for _, k := range listed {
		sec := k.Section()
		if sec == "" {
			t.Errorf("kind %q is listed without a section", k)
		}
		if prev, dup := sections[sec]; dup {
			t.Errorf("kinds %q and %q share the section #%s", prev, k, sec)
		}
		sections[sec] = k
	}
	for _, k := range declared {
		if !slices.Contains(listed, k) {
			t.Errorf("Kind constant %q is not one of Kinds(): it has no section on the migration page", k)
		}
	}
	if len(listed) != len(declared) {
		t.Errorf("Kinds() lists %d kinds, the package declares %d", len(listed), len(declared))
	}
}
