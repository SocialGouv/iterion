package removed_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/docsguard"
	"github.com/SocialGouv/iterion/pkg/removed"
)

// repoRoot is the repository root seen from this package's directory.
var repoRoot = filepath.Join("..", "..")

// pageAnchors reads the migration page and returns the anchors GitHub
// generates for it — docsguard's rule, the one the repository's link checker
// holds every `#fragment` to.
func pageAnchors(t *testing.T) map[string]bool {
	t.Helper()
	path := filepath.Join(repoRoot, filepath.FromSlash(removed.PagePath))
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the migration page: %v", err)
	}
	return docsguard.Parse(removed.PagePath, content).Anchors
}

func TestTheRegistryHoldsAgainstTheMigrationPage(t *testing.T) {
	if err := removed.Check(removed.All(), pageAnchors(t)); err != nil {
		t.Fatalf("the registry breaks its contract with %s:\n%v", removed.PagePath, err)
	}
}

// validAnchors is a page that carries every section the contract asks for
// and the anchor of validEntry.
func validAnchors() map[string]bool {
	anchors := map[string]bool{removed.SummaryAnchor: true, "backend-alpha": true, "backend-beta": true}
	for _, k := range removed.Kinds() {
		anchors[k.Section()] = true
	}
	return anchors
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
	if err := removed.Check([]removed.Removed{validEntry()}, validAnchors()); err != nil {
		t.Fatalf("the baseline must pass for the cases below to mean anything: %v", err)
	}

	cases := []struct {
		name    string
		entries func() []removed.Removed
		anchors func() map[string]bool
		want    string
	}{
		{
			name: "an anchor missing from the page",
			entries: func() []removed.Removed {
				e := validEntry()
				e.Anchor = "backend-gone"
				return []removed.Removed{e}
			},
			want: "anchor #backend-gone does not resolve",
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
			want: "anchor #backend-alpha is already",
		},
		{
			name: "one name declared twice under one kind",
			entries: func() []removed.Removed {
				b := validEntry()
				b.Anchor = "backend-beta"
				return []removed.Removed{validEntry(), b}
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
			name: "a kind whose section is missing from the page",
			anchors: func() map[string]bool {
				a := validAnchors()
				delete(a, removed.KindCLIFlag.Section())
				return a
			},
			want: `kind "cli-flag": its section #cli-flags does not resolve`,
		},
		{
			name: "a page without its summary",
			anchors: func() map[string]bool {
				a := validAnchors()
				delete(a, removed.SummaryAnchor)
				return a
			},
			want: "the summary #summary does not resolve",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := []removed.Removed{validEntry()}
			if tc.entries != nil {
				entries = tc.entries()
			}
			anchors := validAnchors()
			if tc.anchors != nil {
				anchors = tc.anchors()
			}
			err := removed.Check(entries, anchors)
			if err == nil {
				t.Fatalf("Check passed; want a refusal containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Check refused with %q; want it to contain %q", err, tc.want)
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
// of iterion here would put that layer under this package.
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
			if path == "github.com/SocialGouv/iterion" || strings.HasPrefix(path, "github.com/SocialGouv/iterion/") {
				t.Errorf("%s imports %s: the registry is a leaf and imports nothing from iterion", name, path)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no non-test file read: the leaf check judged nothing")
	}
}
