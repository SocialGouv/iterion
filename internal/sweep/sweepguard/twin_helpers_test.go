package sweepguard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/astexpr"
	"github.com/SocialGouv/iterion/internal/sweepwalk"
)

// twinRoots are the trees whose test files the twin guard reads: the sweep
// packages and the source packages their tests came out of.
var twinRoots = []string{"bots", "pkg", "internal/sweep"}

// twinFloor is the smallest function, method or type, in bytes of source
// text, the guard judges. Below it two packages write the same few tokens
// without one being a copy of the other: every twin the tree held under 100
// bytes was an idiom — a pointer helper (`func boolPtr(b bool) *bool`, 40
// bytes), an interface assertion, a no-op method of a fake (`Close`, `Flush`,
// 63–77 bytes), a TestMain that only wraps m.Run (63–77 bytes), a
// `String()` or `Unlock()` of a fake (97–99 bytes). A package-level list,
// set or regexp is judged at ANY size (holdsRule): a 63-byte regexp decides
// what a guard covers as much as a long one.
const twinFloor = 100

// minTwinFiles is a floor under the number of _test.go files the walk reads
// (5 162 when this guard landed); below it the walk went blind and its
// silence means nothing.
const minTwinFiles = 4000

// twinSite is one top-level declaration: where it sits and its name.
type twinSite struct {
	pkg  string // repository-relative package directory, then the package clause
	file string // repository-relative file
	name string // a method reads (Recv).Name
}

// TestNoTestHelperIsCopiedAcrossPackages refuses a top-level declaration of a
// _test.go file — a function, a method, a type, or a package-level var or
// const with a value — whose source text is byte-identical to one in a test
// file of a DIFFERENT package under bots/, pkg/ or internal/sweep/. A
// directory's external test package (package x_test) is a package of its
// own: it sees what package x's test files export (export_test.go), so a
// copy between the two is a twin too. Two copies in one package can only be
// files of exclusive build constraints, which no build compiles together.
//
// A test helper cannot be imported across packages, so a copy is the only
// way two packages share one, and a list or rule edited in one copy changes
// what one guard covers while its twin keeps certifying the old answer.
// Shared test logic lives in one non-test package that both sides import
// (internal/routescan, internal/sweepwalk, internal/catalogtest,
// internal/clitest, internal/enginefixture). The twins the tree held outside
// the internal/sweep moves when this guard landed are listed in acceptedTwins;
// the list only shrinks.
func TestNoTestHelperIsCopiedAcrossPackages(t *testing.T) {
	root := sweepwalk.ModuleRoot(t)
	bySource := map[string][]twinSite{}
	files := 0
	for _, sub := range twinRoots {
		subRoot := filepath.Join(root, filepath.FromSlash(sub))
		sweepwalk.GoFiles(t, subRoot, func(rel, p string) {
			if !strings.HasSuffix(rel, "_test.go") || strings.Contains("/"+rel, "/testdata/") {
				return
			}
			rel = sub + "/" + rel
			src, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read %s: %v", rel, err)
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", rel, err)
			}
			files++
			text := func(n ast.Node) string {
				return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
			}
			add := func(name, body string, rule bool) {
				if len(body) < twinFloor && !rule {
					return
				}
				bySource[body] = append(bySource[body], twinSite{pkg: path.Dir(rel) + " " + f.Name.Name, file: rel, name: name})
			}
			for _, decl := range f.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					name := d.Name.Name
					if d.Recv != nil && len(d.Recv.List) == 1 {
						name = "(" + astexpr.Text(d.Recv.List[0].Type) + ")." + name
					}
					add(name, text(d), false)
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							add(s.Name.Name, text(s), false)
						case *ast.ValueSpec:
							if len(s.Values) == 0 {
								continue
							}
							add(s.Names[0].Name, text(s), holdsRule(s))
						}
					}
				}
			}
		})
	}
	if files < minTwinFiles {
		t.Fatalf("the walk read %d _test.go files under %v, want at least %d — it went blind, so no verdict below means anything", files, twinRoots, minTwinFiles)
	}
	t.Logf("read %d _test.go files under %v", files, twinRoots)

	accepted := map[string]bool{}
	for _, key := range acceptedTwins {
		accepted[key] = true
	}
	seen := map[string]bool{}
	var twins []string
	for source, sites := range bySource {
		pkgs := map[string]bool{}
		for _, s := range sites {
			pkgs[s.pkg] = true
		}
		if len(pkgs) < 2 {
			continue
		}
		where := make([]string, 0, len(sites))
		for _, s := range sites {
			where = append(where, s.file+":"+s.name)
		}
		sort.Strings(where)
		key := strings.Join(where, " == ")
		if accepted[key] {
			seen[key] = true
			continue
		}
		twins = append(twins, key+" ("+strconv.Itoa(len(source))+" bytes)")
	}
	sort.Strings(twins)
	if len(twins) > 0 {
		t.Errorf("%d test declaration(s) are byte-identical across packages — move the helper or list into one non-test package that both sides import, and delete the copies:\n  %s",
			len(twins), strings.Join(twins, "\n  "))
	}
	var stale []string
	for _, key := range acceptedTwins {
		if !seen[key] {
			stale = append(stale, key)
		}
	}
	if len(stale) > 0 {
		t.Errorf("%d acceptedTwins entr(ies) no longer match a twin of the tree — the copies were merged, moved or changed: drop the entry, and when an edit made one copy differ, check the two still agree (that drift is what this guard exists for):\n  %s",
			len(stale), strings.Join(stale, "\n  "))
	}
}

// holdsRule reports whether a package-level var or const holds a list, a
// set, a map or a regexp: a value that decides what a guard covers, judged
// at any size.
func holdsRule(s *ast.ValueSpec) bool {
	for _, v := range s.Values {
		switch e := v.(type) {
		case *ast.CompositeLit:
			return true
		case *ast.CallExpr:
			if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "regexp" {
					return true
				}
			}
		}
	}
	return false
}
