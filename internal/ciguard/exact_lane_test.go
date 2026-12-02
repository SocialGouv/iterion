package ciguard

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"text/template"

	"gopkg.in/yaml.v3"

	"github.com/SocialGouv/iterion/internal/treeskip"
)

// The iterion_exact qualification lane (ADR-181 D9,
// docs/agents/engine/exact-qualification-lane.md) runs the protocol-1
// incarnation suites under the tag that admits protocol 1. It must not pass
// vacuously, and these guards keep it honest:
//   - TestNoInlineAdmissionSkip: outside the shared helpers, which fail
//     instead of skipping under the tag, no skip whose argument or enclosing
//     condition reads protocol-1 admission, or whose reason names it;
//   - TestExactLanePackagesAreComplete: the lane lists every package whose
//     tests are admission-gated, derived from the tree, and no gated test sits
//     in a file the lane's build excludes;
//   - TestExactLaneTasksKeepTheirShape, and the block tests that run each
//     task's shell with a stub go: the tag, the package list, the census, an
//     exit that is 0 only when the tests and the census both pass, and a
//     failure listing that names every failed package;
//   - TestExactLaneSkipCensus: the lane's go test stream holds no admission or
//     infrastructure skip and no test that never ended, and every listed
//     package ran a test;
//   - TestExactBuildCompiles: the tag-only files compile, in every go test.

const (
	exactLaneRunTask     = "test:exact:run"
	exactLanePackagesVar = "EXACT_PACKAGES"
	// exactLaneAloneVar lists the packages the lane runs in a second
	// invocation, alone on the services (the Mongo store harness).
	exactLaneAloneVar = "EXACT_ALONE_PACKAGES"
	exactLaneModule   = "github.com/SocialGouv/iterion"
)

var (
	exactCensusFiles = flag.String("exact-census", "", "comma-separated go test -json streams of the iterion_exact lane to census (the test:exact tasks pass them)")
	exactCensusLane  = flag.Bool("exact-census-lane", false, "with -exact-census: also require a result for every package of the lane's list")
)

// exactLaneHelpers gate a test on protocol-1 admission or on a lane service.
// A package whose Go files reference one belongs in the lane.
var exactLaneHelpers = map[string]bool{
	"RequireIncarnation":    true,
	"requireIncarnation":    true,
	"MissingInfrastructure": true,
}

// sanctionedLaneSkips are the only functions that may skip on protocol-1
// admission or on the lane tag: storetest.MissingInfrastructure, and the
// cores of storetest.RequireIncarnation and of its pkg/store twin
// requireIncarnation (pkg/store's own tests cannot import storetest).
var sanctionedLaneSkips = map[string]bool{
	"pkg/store/storetest/incarnation.go requireIncarnationOn":  true,
	"pkg/store/storetest/incarnation.go MissingInfrastructure": true,
	"pkg/store/exact_capability_test.go requireIncarnationOn":  true,
}

// admissionIdents name protocol-1 admission. A skip whose argument, or whose
// enclosing if or case condition, reads one of them is an admission skip.
var admissionIdents = map[string]bool{
	"RequireRunDataStorage":   true,
	"ErrRunDataCapability":    true,
	"IncarnationRunData":      true,
	"QualifyIncarnation":      true,
	"ErrIncarnationDormant":   true,
	"ExactQualificationBuild": true,
	"exactQualificationBuild": true,
}

// admissionWords flags a skip reason that names protocol-1 admission,
// whatever its condition reads. A bare "admission" is not enough: the
// capacity park's re-admission is another subject.
const admissionWords = `incarnation|protocol[- ]?(one|1)\b|run[- ]data capability|iterion_exact|\badmission (is )?(off|closed|disabled|not enabled)`

var admissionReason = regexp.MustCompile(`(?i)` + admissionWords)

// laneSkipReason classifies a skip the census refuses: admission, or a
// missing service the lane must provide: the reason names the service's
// variable, fixture, harness, URI or topology, or says Mongo is required or
// unavailable. The bare word Mongo is not enough: a design skip such as
// pkg/trigger's "the race window is the Mongo twin's" misses no service.
var laneSkipReason = regexp.MustCompile(`(?i)` + admissionWords + `|ITERION_TEST_(MONGO|NATS)_URI|mongo (fixture|conformance|harness)` +
	`|requires? (a |the )?mongo|\bno mongo|\bmongo(db)? (is )?(unavailable|unreachable|not (set|available|reachable|running))` +
	`|\bmongodb(\+srv)?://|\bnats\b|jetstream|replica[- ]?set`)

// goSource is one Go file of the tree, repository-relative.
type goSource struct {
	rel string
	src []byte
}

// treeGoFiles returns every Go file under root whose bytes satisfy keep,
// pruning the trees treeskip names (vendor, sibling worktrees, testdata).
func treeGoFiles(t *testing.T, root string, keep func([]byte) bool) []goSource {
	t.Helper()
	var out []goSource
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && treeskip.Dir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if !keep(src) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		out = append(out, goSource{rel: filepath.ToSlash(rel), src: src})
		return nil
	})
	if err != nil {
		t.Fatalf("walk the tree: %v", err)
	}
	return out
}

// referencesAny reports whether n mentions an identifier of names.
func referencesAny(n ast.Node, names ...map[string]bool) bool {
	if n == nil {
		return false
	}
	found := false
	ast.Inspect(n, func(m ast.Node) bool {
		if found {
			return false
		}
		if id, ok := m.(*ast.Ident); ok {
			for _, set := range names {
				if set[id.Name] {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// admissionTaint returns the local names assigned from an expression that
// reads protocol-1 admission (`ok := store.RequireRunDataStorage(p) == nil`),
// to a fixpoint. An if, switch or for header's own assignment is scoped to
// its statement and judged there, so it taints nothing.
func admissionTaint(body ast.Node) map[string]bool {
	tainted := map[string]bool{}
	reads := func(n ast.Node) bool { return referencesAny(n, admissionIdents, tainted) }
	mark := func(changed *bool, ids ...ast.Expr) {
		for _, e := range ids {
			if id, ok := e.(*ast.Ident); ok && id.Name != "_" && !tainted[id.Name] {
				tainted[id.Name] = true
				*changed = true
			}
		}
	}
	for changed := true; changed; {
		changed = false
		var visit func(ast.Node) bool
		visit = func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.IfStmt:
				for _, part := range []ast.Node{s.Cond, s.Body, s.Else} {
					if part != nil {
						ast.Inspect(part, visit)
					}
				}
				return false
			case *ast.SwitchStmt:
				ast.Inspect(s.Body, visit)
				return false
			case *ast.ForStmt:
				ast.Inspect(s.Body, visit)
				return false
			case *ast.RangeStmt:
				if reads(s.X) {
					mark(&changed, s.Key, s.Value)
				}
			case *ast.AssignStmt:
				if slices.ContainsFunc(s.Rhs, func(e ast.Expr) bool { return reads(e) }) {
					mark(&changed, s.Lhs...)
				}
			case *ast.ValueSpec:
				if slices.ContainsFunc(s.Values, func(e ast.Expr) bool { return reads(e) }) {
					for _, id := range s.Names {
						mark(&changed, id)
					}
				}
			}
			return true
		}
		ast.Inspect(body, visit)
	}
	return tainted
}

// isSkipCall matches x.Skip(...), x.Skipf(...) and x.SkipNow() on any
// receiver (t, tb, b).
func isSkipCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && (sel.Sel.Name == "Skip" || sel.Sel.Name == "Skipf" || sel.Sel.Name == "SkipNow")
}

// admissionSkipWhy explains why the skip call at the top of stack is an
// admission skip, or returns "".
func admissionSkipWhy(call *ast.CallExpr, stack []ast.Node, tainted map[string]bool) string {
	for _, arg := range call.Args {
		if referencesAny(arg, admissionIdents, tainted) {
			return "its argument reads protocol-1 admission"
		}
		if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING && admissionReason.MatchString(lit.Value) {
			return "its reason names admission: " + lit.Value
		}
	}
	for i := len(stack) - 2; i >= 0; i-- {
		switch s := stack[i].(type) {
		case *ast.IfStmt:
			if referencesAny(s.Init, admissionIdents, tainted) || referencesAny(s.Cond, admissionIdents, tainted) {
				return "an enclosing if reads protocol-1 admission"
			}
		case *ast.SwitchStmt:
			if referencesAny(s.Init, admissionIdents, tainted) || referencesAny(s.Tag, admissionIdents, tainted) {
				return "an enclosing switch reads protocol-1 admission"
			}
		case *ast.CaseClause:
			if slices.ContainsFunc(s.List, func(e ast.Expr) bool { return referencesAny(e, admissionIdents, tainted) }) {
				return "an enclosing case reads protocol-1 admission"
			}
		}
	}
	return ""
}

// admissionSkip is one skip conditioned on protocol-1 admission.
type admissionSkip struct {
	fn, pos, why string
}

// inlineAdmissionSkips returns every skip of f conditioned on protocol-1
// admission or on the lane tag, sanctioned helpers included (the caller
// filters them).
func inlineAdmissionSkips(fset *token.FileSet, f *ast.File) []admissionSkip {
	var out []admissionSkip
	scan := func(name string, body ast.Node) {
		tainted := admissionTaint(body)
		var stack []ast.Node
		ast.Inspect(body, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			if call, ok := n.(*ast.CallExpr); ok && isSkipCall(call) {
				if why := admissionSkipWhy(call, stack, tainted); why != "" {
					out = append(out, admissionSkip{fn: name, pos: fset.Position(call.Pos()).String(), why: why})
				}
			}
			return true
		})
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body != nil {
				scan(d.Name.Name, d.Body)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for i, v := range vs.Values {
						if i < len(vs.Names) {
							scan(vs.Names[i].Name, v)
						}
					}
				}
			}
		}
	}
	return out
}

// TestNoInlineAdmissionSkip refuses, anywhere but the sanctioned helpers, a
// skip the detector (inlineAdmissionSkips) ties to protocol-1 admission: its
// argument or an enclosing if, switch or case condition reads an admission
// identifier, directly or through a local assigned from one, or its reason
// names admission. It reads syntax only: a predicate declared in another
// function, an early return, a skip through a method value or a helper, and a
// skip keyed on a refused birth escape it. An inline skip keeps skipping when
// an iterion_exact build regresses to refusing protocol 1, so the lane would
// read green over suites that never ran; the helpers fail there instead.
func TestNoInlineAdmissionSkip(t *testing.T) {
	sources := treeGoFiles(t, repoRoot, func(src []byte) bool { return bytes.Contains(src, []byte("Skip")) })
	if len(sources) < 100 {
		t.Fatalf("only %d Go files mention Skip: the walk is broken", len(sources))
	}
	seen := map[string]bool{}
	var inline []string
	for _, s := range sources {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(repoRoot, s.rel), s.src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", s.rel, err)
		}
		for _, skip := range inlineAdmissionSkips(fset, f) {
			key := s.rel + " " + skip.fn
			if sanctionedLaneSkips[key] {
				seen[key] = true
				continue
			}
			inline = append(inline, fmt.Sprintf("%s (in %s): %s", skip.pos, skip.fn, skip.why))
		}
	}
	sort.Strings(inline)
	if len(inline) > 0 {
		t.Errorf("inline admission skips (call storetest.RequireIncarnation, or requireIncarnation inside pkg/store, instead):\n  %s", strings.Join(inline, "\n  "))
	}
	for key := range sanctionedLaneSkips {
		if !seen[key] {
			t.Errorf("sanctioned helper %q no longer skips on admission: the entry is stale, or the helper moved", key)
		}
	}
}

// TestInlineAdmissionSkipDetectorBites pins the shapes the detector must see,
// and one it must not, so the guard above cannot pass by seeing nothing.
func TestInlineAdmissionSkipDetectorBites(t *testing.T) {
	src := `package p
func direct(t *testing.T) {
	if err := store.RequireRunDataStorage(store.IncarnationRunData); err != nil {
		t.Skip("x")
	}
}
func afterBirth(t *testing.T) {
	r, e := st.CreateRunWithValueFormat(ctx, spec)
	if protocol == 1 && errors.Is(e, store.ErrRunDataCapability) {
		t.Skip("y")
	}
	_ = r
}
func tainted(t *testing.T) {
	ok := store.RequireRunDataStorage(1) == nil
	if !ok {
		t.Skip("z")
	}
}
func worded(t *testing.T) {
	for _, p := range protocols {
		if p == 1 {
			t.Skip("admission OFF")
		}
	}
}
func tagged(t *testing.T) {
	if !store.ExactQualificationBuild() {
		t.Skip("later")
	}
}
func cased(t *testing.T) {
	switch {
	case errors.Is(err, store.ErrRunDataCapability):
		t.SkipNow()
	}
}
func closure(t *testing.T) {
	if p == store.IncarnationRunData {
		t.Run("x", func(t *testing.T) { t.Skipf("%v", p) })
	}
}
func benign(t *testing.T) {
	if e := os.Symlink(a, b); e != nil {
		t.Skip(e)
	}
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, s := range inlineAdmissionSkips(fset, f) {
		got[s.fn] = true
	}
	for _, fn := range []string{"direct", "afterBirth", "tainted", "worded", "tagged", "cased", "closure"} {
		if !got[fn] {
			t.Errorf("the detector misses the admission skip of %s", fn)
		}
	}
	if got["benign"] {
		t.Error("the detector flags a symlink skip that reads no admission")
	}
}

// TestExactBuildCompiles compiles, with the iterion_exact tag and their tests
// included, the packages holding a file only the lane's build compiles. The
// lane needs services and no gate runs it; this test runs in every `go test`
// of the tree, so a tag-only file that stops compiling fails here.
func TestExactBuildCompiles(t *testing.T) {
	d := deriveExactLane(t, repoRoot, exactLaneExcludedFiles)
	pkgs := slices.Sorted(maps.Keys(d.tagOnly))
	if len(pkgs) == 0 {
		t.Fatal("no package holds a file only the lane's build compiles: the derivation is broken")
	}
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the compile witness runs the go command: %v", err)
	}
	args := append([]string{"test", "-tags", "iterion_exact", "-count=1", "-run", "^$"}, pkgs...)
	cmd := exec.Command(gobin, args...) // #nosec G204 -- the go command on fixed flags and derived package paths
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// exactLaneTasks reads the lane tasks from the Taskfile.
type exactLaneTask struct {
	Vars          map[string]string `yaml:"vars"`
	Preconditions []struct {
		Sh  string `yaml:"sh"`
		Msg string `yaml:"msg"`
	} `yaml:"preconditions"`
	Cmds []yaml.Node `yaml:"cmds"`
}

func readExactLaneTasks(t *testing.T) map[string]exactLaneTask {
	t.Helper()
	var doc struct {
		Tasks map[string]yaml.Node `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(mustRead(t, taskfilePath), &doc); err != nil {
		t.Fatalf("parse %s: %v", taskfilePath, err)
	}
	out := map[string]exactLaneTask{}
	for name, node := range doc.Tasks {
		if name != "test:exact" && !strings.HasPrefix(name, "test:exact:") {
			continue
		}
		var task exactLaneTask
		if err := node.Decode(&task); err != nil {
			t.Fatalf("decode task %s: %v", name, err)
		}
		out[name] = task
	}
	return out
}

// exactLanePackages returns the lane's packages as the Taskfile holds them:
// both invocations' lists, in order.
func exactLanePackages(t *testing.T) []string {
	t.Helper()
	run, ok := readExactLaneTasks(t)[exactLaneRunTask]
	if !ok {
		t.Fatalf("%s has no %s task", taskfilePath, exactLaneRunTask)
	}
	var pkgs []string
	for _, name := range []string{exactLanePackagesVar, exactLaneAloneVar} {
		list := strings.Fields(run.Vars[name])
		if len(list) == 0 {
			t.Fatalf("%s lists no %s", exactLaneRunTask, name)
		}
		pkgs = append(pkgs, list...)
	}
	return pkgs
}

// taskText flattens a task's commands to the text the shell runs or the
// calls it makes, for shape assertions.
func taskText(t *testing.T, task exactLaneTask) string {
	t.Helper()
	var b strings.Builder
	for _, c := range task.Cmds {
		out, err := yaml.Marshal(&c)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(out)
	}
	return b.String()
}

// exactLaneExcludedFiles reference a lane helper in a file the lane's build
// never compiles. Each entry names why no lane runs it; any other such file is
// a gated test that runs in no build of the lane.
var exactLaneExcludedFiles = map[string]string{
	"pkg/store/stream_filesystem_lock_windows_test.go": "Windows only: the lane runs on linux only, and windows.yml compiles it without the tag, where it skips",
}

// exactBuildContext is the build `task test` (no tag) or the lane (the
// iterion_exact tag) compiles on CI's platform: linux/amd64, cgo, gc.
func exactBuildContext(tags ...string) build.Context {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.Compiler = "linux", "amd64", true, "gc"
	ctx.BuildTags = tags
	return ctx
}

// exactLaneDerivation is what a tree says about the lane.
type exactLaneDerivation struct {
	// packages: every package with a Go file the lane's build compiles that
	// references a lane helper, or a file only the lane's build compiles.
	packages map[string]bool
	// tagOnly: the packages holding a file only the lane's build compiles.
	tagOnly map[string]bool
	// hidden: files that reference a lane helper and that the lane's build
	// excludes, outside the excluded list; stale: entries of that list that
	// no longer name such a file.
	hidden, stale []string
}

// deriveExactLane walks root and evaluates every candidate file, its file
// name's GOOS/GOARCH and its //go:build line, in the default build and in the
// lane's build (go/build MatchFile). excludedFiles holds the lane-excluded
// files allowed to call a lane helper, by root-relative path.
func deriveExactLane(t *testing.T, root string, excludedFiles map[string]string) exactLaneDerivation {
	t.Helper()
	sources := treeGoFiles(t, root, func(src []byte) bool {
		if bytes.Contains(src, []byte("iterion_exact")) {
			return true
		}
		for name := range exactLaneHelpers {
			if bytes.Contains(src, []byte(name)) {
				return true
			}
		}
		return false
	})
	lane, plain := exactBuildContext("iterion_exact"), exactBuildContext()
	d := exactLaneDerivation{packages: map[string]bool{}, tagOnly: map[string]bool{}}
	excluded := map[string]bool{}
	for _, s := range sources {
		path := filepath.Join(root, filepath.FromSlash(s.rel))
		f, err := parser.ParseFile(token.NewFileSet(), path, s.src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", s.rel, err)
		}
		dir, name := filepath.Split(path)
		inLane, err := lane.MatchFile(dir, name)
		if err != nil {
			t.Fatalf("%s in the lane's build: %v", s.rel, err)
		}
		inPlain, err := plain.MatchFile(dir, name)
		if err != nil {
			t.Fatalf("%s in the default build: %v", s.rel, err)
		}
		pkg := "./" + filepath.ToSlash(filepath.Dir(s.rel))
		gated := referencesAny(f, exactLaneHelpers)
		switch {
		case gated && !inLane:
			if _, ok := excludedFiles[s.rel]; ok {
				excluded[s.rel] = true
			} else {
				d.hidden = append(d.hidden, s.rel)
			}
		case inLane && !inPlain:
			d.packages[pkg] = true
			d.tagOnly[pkg] = true
		case gated:
			d.packages[pkg] = true
		}
	}
	for rel := range excludedFiles {
		if !excluded[rel] {
			d.stale = append(d.stale, rel)
		}
	}
	sort.Strings(d.hidden)
	sort.Strings(d.stale)
	return d
}

// TestExactLaneDerivationBites pins deriveExactLane on a fixture tree: a
// helper behind a constraint the lane's build excludes is hidden, and a
// negated tag alone gates nothing.
func TestExactLaneDerivationBites(t *testing.T) {
	root := t.TempDir()
	call := "import \"testing\"\n\nfunc TestX(t *testing.T) { RequireIncarnation(t) }\n"
	writeFiles(t, root, map[string]string{
		"plain/x_test.go":           "package plain\n\n" + call,
		"hidden/x_test.go":          "//go:build !iterion_exact\n\npackage hidden\n\n" + call,
		"windows/x_windows_test.go": "package windows\n\n" + call,
		"allowed/x_windows_test.go": "package allowed\n\n" + call,
		"negated/x.go":              "//go:build !iterion_exact\n\npackage negated\n",
		"tagged/x.go":               "//go:build iterion_exact\n\npackage tagged\n",
		"either/x.go":               "//go:build iterion_exact || !iterion_exact\n\npackage either\n",
	})
	d := deriveExactLane(t, root, map[string]string{
		"allowed/x_windows_test.go": "fixture",
		"gone/x_test.go":            "fixture",
	})
	if want := []string{"hidden/x_test.go", "windows/x_windows_test.go"}; !slices.Equal(d.hidden, want) {
		t.Errorf("hidden %v, want %v", d.hidden, want)
	}
	if want := []string{"gone/x_test.go"}; !slices.Equal(d.stale, want) {
		t.Errorf("stale %v, want %v", d.stale, want)
	}
	if want := map[string]bool{"./plain": true, "./tagged": true}; !maps.Equal(d.packages, want) {
		t.Errorf("packages %v, want %v", d.packages, want)
	}
	if want := map[string]bool{"./tagged": true}; !maps.Equal(d.tagOnly, want) {
		t.Errorf("tag-only %v, want %v", d.tagOnly, want)
	}
}

// TestExactLanePackagesAreComplete derives the lane's packages from the tree
// (deriveExactLane) and holds the Taskfile's list to it, both ways: a missing
// package is a suite the lane never runs, an extra one a list nobody derived.
// A lane helper in a file the lane's build excludes is refused too: that test
// skips in the default build and is compiled by no lane build.
func TestExactLanePackagesAreComplete(t *testing.T) {
	d := deriveExactLane(t, repoRoot, exactLaneExcludedFiles)
	if !d.packages["./pkg/store"] || !d.packages["./pkg/store/storetest"] || !d.tagOnly["./pkg/store"] {
		t.Fatalf("derived %v (tag-only %v) without pkg/store, its tag-only files or pkg/store/storetest: the derivation is broken", d.packages, d.tagOnly)
	}
	if len(d.hidden) > 0 {
		t.Errorf("files that call a lane helper but that the lane's build (linux/amd64, -tags iterion_exact) excludes — their tests run in no lane build; drop the constraint, or move the test: %v", d.hidden)
	}
	if len(d.stale) > 0 {
		t.Errorf("exactLaneExcludedFiles entries that no longer name a lane-excluded file calling a lane helper: %v", d.stale)
	}
	derived := d.packages
	listed := map[string]bool{}
	for _, p := range exactLanePackages(t) {
		if listed[p] {
			t.Errorf("%s and %s list %s twice", exactLanePackagesVar, exactLaneAloneVar, p)
		}
		listed[p] = true
	}
	var missing, extra []string
	for p := range derived {
		if !listed[p] {
			missing = append(missing, p)
		}
	}
	for p := range listed {
		if !derived[p] {
			extra = append(extra, p)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("packages with admission-gated or iterion_exact tests that neither %s nor %s (task %s) lists — the lane never runs them: %v", exactLanePackagesVar, exactLaneAloneVar, exactLaneRunTask, missing)
	}
	if len(extra) > 0 {
		t.Errorf("%s or %s (task %s) lists packages with no admission-gated or iterion_exact test: %v", exactLanePackagesVar, exactLaneAloneVar, exactLaneRunTask, extra)
	}
}

// TestExactLaneTasksKeepTheirShape pins what makes each lane task a lane: the
// tag, the package list, the stream the census reads and the census itself.
func TestExactLaneTasksKeepTheirShape(t *testing.T) {
	tasks := readExactLaneTasks(t)
	want := map[string][]string{
		exactLaneRunTask: {
			"set +e",
			"go test -tags iterion_exact -count=1 -json {{if eq .EXACT_RACE \"-race\"}}-race{{end}} -timeout \"${ITERION_TEST_TIMEOUT:-1200s}\" {{." + exactLanePackagesVar + "}} >",
			"go test -tags iterion_exact -count=1 -json {{if eq .EXACT_RACE \"-race\"}}-race{{end}} -timeout \"${ITERION_TEST_TIMEOUT:-1800s}\" {{." + exactLaneAloneVar + "}} >",
			"-run '^TestExactLaneSkipCensus$' ./internal/ciguard", "-exact-census=\"$out/lane.json,$out/alone.json\" -exact-census-lane",
			"^--- PASS: TestExactLaneSkipCensus ",
		},
		"test:exact":      {"task: " + exactLaneRunTask},
		"test:exact:race": {"task: " + exactLaneRunTask, "EXACT_RACE: -race"},
		"test:exact:mongo": {
			"set +e", `GOFLAGS="${GOFLAGS:+$GOFLAGS }-tags=iterion_exact -json"`, "scripts/ci/mongo-conformance.sh",
			"-run '^TestExactLaneSkipCensus$' ./internal/ciguard", "^--- PASS: TestExactLaneSkipCensus ",
		},
	}
	for name, fragments := range want {
		task, ok := tasks[name]
		if !ok {
			t.Errorf("%s has no task %s", taskfilePath, name)
			continue
		}
		text := taskText(t, task)
		for _, frag := range fragments {
			if !strings.Contains(text, frag) {
				t.Errorf("task %s lost %q:\n%s", name, frag, text)
			}
		}
	}
}

// laneStubGo stands in for go in a lane task's block: it logs each call to
// $STUB_CALLS and answers as the scenario's variables say; the shared and
// the alone invocation print $STUB_SHARED_STREAM's and $STUB_ALONE_STREAM's
// file when it is set.
const laneStubGo = `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$STUB_CALLS"
case " $* " in
  *" env GOFLAGS "*) printf '%s\n' "$GOFLAGS"; exit 0 ;;
  *" ./internal/ciguard "*) printf '%s\n' "$STUB_CENSUS_OUTPUT"; exit "$STUB_CENSUS_EXIT" ;;
  *" ./alone "*)
    if [ -n "${STUB_ALONE_STREAM:-}" ]; then cat "$STUB_ALONE_STREAM"; else printf '{"Action":"pass","Package":"alone"}\n'; fi
    exit "$STUB_ALONE_EXIT" ;;
  *" ./shared "*)
    if [ -n "${STUB_SHARED_STREAM:-}" ]; then cat "$STUB_SHARED_STREAM"; else printf '{"Action":"pass","Package":"shared"}\n'; fi
    exit "$STUB_SHARED_EXIT" ;;
esac
echo "stub go: unexpected call: $*" >&2
exit 97
`

// laneStubConformance stands in for scripts/ci/mongo-conformance.sh: it logs
// the GOFLAGS it runs under, writes two invocation logs unless STUB_NO_LOG is
// set (log N a copy of $STUB_LOG_STREAM_N's file when it is set), and exits
// as the scenario says.
const laneStubConformance = `printf 'GOFLAGS=%s\n' "$GOFLAGS" >> "$STUB_CALLS"
if [ -z "${STUB_NO_LOG:-}" ]; then
  for i in 1 2; do
    log="$ITERION_CI_GATE_EVIDENCE/mongo-conformance.$i.log"
    stream_var="STUB_LOG_STREAM_$i"
    if [ -n "${!stream_var:-}" ]; then
      cat "${!stream_var}" > "$log"
    else
      printf '{"Action":"pass","Package":"m/p%s","Test":"TestX"}\n' "$i" > "$log"
    fi
  done
fi
exit "$STUB_CONFORMANCE_EXIT"
`

// laneScenario runs one lane task's command block, rendered with vars, under
// bash with the stub go first on PATH, and returns its exit code, the calls
// the stubs logged and the block's own output.
func laneScenario(t *testing.T, task exactLaneTask, vars map[string]string, env ...string) (int, string, string) {
	t.Helper()
	if len(task.Cmds) != 1 || task.Cmds[0].Kind != yaml.ScalarNode {
		t.Fatalf("a lane task runs one shell block, got %d commands", len(task.Cmds))
	}
	tmpl, err := template.New("block").Option("missingkey=error").Parse(task.Cmds[0].Value)
	if err != nil {
		t.Fatalf("parse the block's template: %v", err)
	}
	var block strings.Builder
	if err := tmpl.Execute(&block, vars); err != nil {
		t.Fatalf("render the block: %v", err)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("the lane blocks run under bash: %v", err)
	}
	dir, stubs := t.TempDir(), t.TempDir()
	writeFiles(t, dir, map[string]string{"scripts/ci/mongo-conformance.sh": laneStubConformance})
	if err := os.WriteFile(filepath.Join(stubs, "go"), []byte(laneStubGo), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	cmd := exec.Command(bash, "--noprofile", "--norc", "-e", "-c", block.String())
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + stubs + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir(), "LC_ALL=C", "STUB_CALLS=" + calls,
	}, env...)
	out, err := cmd.CombinedOutput()
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("run the block: %v", err)
	}
	logged, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("stub go: unexpected call")) {
		t.Fatalf("the block made a go call the stub does not know:\n%s", out)
	}
	return code, string(logged), string(out)
}

const (
	censusPass   = "--- PASS: TestExactLaneSkipCensus (0.01s)\nPASS"
	censusFail   = "--- FAIL: TestExactLaneSkipCensus (0.01s)\nFAIL"
	censusSkip   = "--- SKIP: TestExactLaneSkipCensus (0.00s)\nPASS"
	censusSilent = "testing: warning: no tests to run\nPASS"
)

// TestExactLaneRunBlockExitsOnBothVerdicts runs test:exact:run's block with a
// stub go: it exits 0 only when both invocations pass and the census prints
// its own PASS line, and it hands the census both streams.
func TestExactLaneRunBlockExitsOnBothVerdicts(t *testing.T) {
	task := readExactLaneTasks(t)[exactLaneRunTask]
	vars := map[string]string{"EXACT_RACE": "", exactLanePackagesVar: "./shared", exactLaneAloneVar: "./alone"}
	for _, sc := range []struct {
		name                 string
		shared, alone, cexit string
		census               string
		green                bool
	}{
		{"green", "0", "0", "0", censusPass, true},
		{"shared red", "1", "0", "0", censusPass, false},
		{"alone red", "0", "1", "0", censusPass, false},
		{"census red", "0", "0", "1", censusFail, false},
		{"census skipped", "0", "0", "0", censusSkip, false},
		{"census ran nothing", "0", "0", "0", censusSilent, false},
	} {
		code, calls, _ := laneScenario(t, task, vars, "STUB_SHARED_EXIT="+sc.shared, "STUB_ALONE_EXIT="+sc.alone,
			"STUB_CENSUS_EXIT="+sc.cexit, "STUB_CENSUS_OUTPUT="+sc.census)
		if (code == 0) != sc.green {
			t.Errorf("%s: the block exits %d, want green=%v; calls:\n%s", sc.name, code, sc.green, calls)
		}
		if sc.green {
			for _, want := range []string{
				"test -tags iterion_exact -count=1 -json -timeout 1200s ./shared",
				"test -tags iterion_exact -count=1 -json -timeout 1800s ./alone",
				"/lane.json,", "/alone.json -exact-census-lane",
			} {
				if !strings.Contains(calls, want) {
					t.Errorf("%s: no call holds %q:\n%s", sc.name, want, calls)
				}
			}
		}
	}
}

// TestExactLaneMongoBlockExitsOnBothVerdicts runs test:exact:mongo's block
// with a stub conformance member and a stub go: it exits 0 only when the
// member passes and the census prints its own PASS line, 2 when the member
// refused; the member's invocations run with the tag and -json, and the
// census reads every invocation's own stream (the stub go refuses any other
// call, test2json included).
func TestExactLaneMongoBlockExitsOnBothVerdicts(t *testing.T) {
	task := readExactLaneTasks(t)["test:exact:mongo"]
	for _, sc := range []struct {
		name, conformance, cexit, census string
		noLog                            bool
		want                             func(int) bool
	}{
		{"green", "0", "0", censusPass, false, func(c int) bool { return c == 0 }},
		{"conformance red", "1", "0", censusPass, false, func(c int) bool { return c != 0 }},
		{"member refused", "2", "0", censusPass, false, func(c int) bool { return c == 2 }},
		{"census red", "0", "1", censusFail, false, func(c int) bool { return c != 0 }},
		{"census skipped", "0", "0", censusSkip, false, func(c int) bool { return c != 0 }},
		{"census ran nothing", "0", "0", censusSilent, false, func(c int) bool { return c != 0 }},
		{"no invocation log", "0", "0", censusPass, true, func(c int) bool { return c != 0 }},
	} {
		env := []string{"GOFLAGS=-mod=vendor", "STUB_CONFORMANCE_EXIT=" + sc.conformance, "STUB_CENSUS_EXIT=" + sc.cexit, "STUB_CENSUS_OUTPUT=" + sc.census}
		if sc.noLog {
			env = append(env, "STUB_NO_LOG=1")
		}
		code, calls, _ := laneScenario(t, task, nil, env...)
		if !sc.want(code) {
			t.Errorf("%s: the block exits %d; calls:\n%s", sc.name, code, calls)
		}
		if sc.name == "green" {
			if !strings.Contains(calls, "GOFLAGS=-mod=vendor -tags=iterion_exact -json\n") {
				t.Errorf("%s: the member does not run under GOFLAGS=-mod=vendor -tags=iterion_exact -json:\n%s", sc.name, calls)
			}
			if !regexp.MustCompile(`(?m)-exact-census=\S+/mongo-conformance\.1\.log,\S+/mongo-conformance\.2\.log$`).MatchString(calls) {
				t.Errorf("%s: the census does not read both invocations' own streams:\n%s", sc.name, calls)
			}
		}
	}
}

// laneFailureStream is a red go test -json stream: its events are go1.26's,
// trimmed of times and stack frames. m/g fails to build, m/p fails a test,
// m/h panics in init, m/x exits from TestMain and m/tm times out: only m/p
// has a failing test, which logs a line holding "panic: " past its start. In
// m/tm, TestHang hangs beside the parallel TestQuick, which passes, and
// test2json tags the timeout panic with TestQuick, the last test it framed.
// m/ok passes, with a test that prints a line starting with "panic: ".
const laneFailureStream = `{"ImportPath":"m/g [m/g.test]","Action":"build-output","Output":"# m/g [m/g.test]\n"}
{"ImportPath":"m/g [m/g.test]","Action":"build-output","Output":"g/g_test.go:5:28: undefined: undefinedThing\n"}
{"ImportPath":"m/g [m/g.test]","Action":"build-fail"}
{"Action":"output","Package":"m/g","Output":"FAIL\tm/g [build failed]\n"}
{"Action":"fail","Package":"m/g","Elapsed":0,"FailedBuild":"m/g [m/g.test]"}
{"Action":"output","Package":"m/p","Test":"TestP","Output":"    p_test.go:4: the handler recovered panic: lease lost\n"}
{"Action":"output","Package":"m/p","Test":"TestP","Output":"    p_test.go:5: plain failure\n"}
{"Action":"output","Package":"m/p","Test":"TestP","Output":"--- FAIL: TestP (0.00s)\n"}
{"Action":"fail","Package":"m/p","Test":"TestP","Elapsed":0}
{"Action":"output","Package":"m/p","Output":"FAIL\tm/p\t0.006s\n"}
{"Action":"fail","Package":"m/p","Elapsed":0.006}
{"Action":"output","Package":"m/h","Output":"panic: boom in init\n"}
{"Action":"output","Package":"m/h","Output":"goroutine 1 [running]:\n"}
{"Action":"output","Package":"m/x","Output":"exit status 3\n"}
{"Action":"output","Package":"m/x","Output":"FAIL\tm/x\t0.006s\n"}
{"Action":"fail","Package":"m/x","Elapsed":0.006}
{"Action":"output","Package":"m/h","Output":"FAIL\tm/h\t0.007s\n"}
{"Action":"fail","Package":"m/h","Elapsed":0.007}
{"Action":"run","Package":"m/tm","Test":"TestHang"}
{"Action":"pause","Package":"m/tm","Test":"TestHang"}
{"Action":"run","Package":"m/tm","Test":"TestQuick"}
{"Action":"pause","Package":"m/tm","Test":"TestQuick"}
{"Action":"cont","Package":"m/tm","Test":"TestHang"}
{"Action":"cont","Package":"m/tm","Test":"TestQuick"}
{"Action":"output","Package":"m/tm","Test":"TestQuick","Output":"--- PASS: TestQuick (0.00s)\n"}
{"Action":"output","Package":"m/tm","Test":"TestQuick","Output":"panic: test timed out after 2s\n"}
{"Action":"output","Package":"m/tm","Test":"TestQuick","Output":"\trunning tests:\n"}
{"Action":"output","Package":"m/tm","Test":"TestQuick","Output":"\t\tTestHang (2s)\n"}
{"Action":"pass","Package":"m/tm","Test":"TestQuick"}
{"Action":"output","Package":"m/tm","Output":"FAIL\tm/tm\t2.005s\n"}
{"Action":"fail","Package":"m/tm","Elapsed":2.006}
{"Action":"output","Package":"m/ok","Test":"TestOK","Output":"panic: printed by a passing test\n"}
{"Action":"output","Package":"m/ok","Test":"TestOK","Output":"--- PASS: TestOK (0.00s)\n"}
{"Action":"pass","Package":"m/ok","Test":"TestOK","Elapsed":0}
{"Action":"output","Package":"m/ok","Output":"ok  \tm/ok\t0.004s\n"}
{"Action":"pass","Package":"m/ok","Elapsed":0.005}
`

// laneSecondFailureStream is the other red invocation's go test -json
// stream, as the conformance member logs it with its stderr merged in: the
// go command's warning comes first, then a bare JSON number, a line that
// parses as JSON and is no event. m/a dies of a runtime fatal error, and
// m/ok fails a test in this invocation.
const laneSecondFailureStream = `go: warning: "./empty/..." matched no packages
42
{"Action":"run","Package":"m/a","Test":"TestMapWrites"}
{"Action":"output","Package":"m/a","Test":"TestMapWrites","Output":"fatal error: concurrent map writes\n"}
{"Action":"output","Package":"m/a","Test":"TestMapWrites","Output":"goroutine 27 [running]:\n"}
{"Action":"output","Package":"m/a","Output":"FAIL\tm/a\t0.011s\n"}
{"Action":"fail","Package":"m/a","Elapsed":0.011}
{"Action":"output","Package":"m/ok","Test":"TestOther","Output":"--- FAIL: TestOther (0.00s)\n"}
{"Action":"fail","Package":"m/ok","Test":"TestOther","Elapsed":0}
{"Action":"output","Package":"m/ok","Output":"FAIL\tm/ok\t0.004s\n"}
{"Action":"fail","Package":"m/ok","Elapsed":0.004}
`

// TestExactLaneFailureListingNamesEveryCulprit runs each lane task's block
// over two red -json streams, one per invocation: its failure listing names
// every failed package of both, the one that failed to build, panicked in
// init, exited from TestMain, timed out or died of a runtime fatal error
// included, with the build error, the panic and the fatal error. It reads
// past a line that is not JSON and a JSON line that is no object, names no
// test beside a panic, and lists a panic line only from a package that failed
// in the same stream, and only when the line starts with it.
func TestExactLaneFailureListingNamesEveryCulprit(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("jq is required by the lane blocks' failure listing; it is declared in devbox.json, so run through `devbox run --`: %v", err)
	}
	first, second := filepath.Join(t.TempDir(), "red.json"), filepath.Join(t.TempDir(), "red2.json")
	for path, stream := range map[string]string{first: laneFailureStream, second: laneSecondFailureStream} {
		if err := os.WriteFile(path, []byte(stream), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"  FAIL m/g [build failed]",
		"  m/g [m/g.test]: g/g_test.go:5:28: undefined: undefinedThing",
		"  FAIL m/p TestP",
		"  FAIL m/h",
		"  m/h: panic: boom in init",
		"  FAIL m/x",
		"  FAIL m/tm",
		"  m/tm: panic: test timed out after 2s",
		"  FAIL m/a",
		"  m/a: fatal error: concurrent map writes",
		"  FAIL m/ok TestOther",
	}
	refused := map[string]string{
		"TestQuick":                 "names TestQuick, which passed, as the test of m/tm's timeout panic",
		"printed by a passing test": "lists a panic line of m/ok from the stream where m/ok passed",
		"lease lost":                "lists a log line of m/p that holds \"panic: \" past its start",
	}
	tasks := readExactLaneTasks(t)
	for _, sc := range []struct {
		task string
		vars map[string]string
		env  []string
	}{
		{exactLaneRunTask, map[string]string{"EXACT_RACE": "", exactLanePackagesVar: "./shared", exactLaneAloneVar: "./alone"},
			[]string{"STUB_SHARED_EXIT=1", "STUB_ALONE_EXIT=1", "STUB_SHARED_STREAM=" + first, "STUB_ALONE_STREAM=" + second}},
		{"test:exact:mongo", nil, []string{"STUB_CONFORMANCE_EXIT=1", "STUB_LOG_STREAM_1=" + second, "STUB_LOG_STREAM_2=" + first}},
	} {
		env := append([]string{"STUB_CENSUS_EXIT=0", "STUB_CENSUS_OUTPUT=" + censusPass}, sc.env...)
		code, _, out := laneScenario(t, tasks[sc.task], sc.vars, env...)
		if code == 0 {
			t.Errorf("task %s exits 0 over a red stream:\n%s", sc.task, out)
		}
		lines := strings.Split(out, "\n")
		for _, line := range want {
			if !slices.Contains(lines, line) {
				t.Errorf("task %s: the failure listing has no line %q:\n%s", sc.task, line, out)
			}
		}
		for frag, why := range refused {
			if strings.Contains(out, frag) {
				t.Errorf("task %s: the failure listing %s:\n%s", sc.task, why, out)
			}
		}
	}
}

// TestExactLaneRefusesTestFiltersInGOFLAGS runs each lane task's GOFLAGS
// precondition with a stub go: a GOFLAGS that selects or shortens tests is
// refused, any other passes.
func TestExactLaneRefusesTestFiltersInGOFLAGS(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("the preconditions run under a POSIX shell: %v", err)
	}
	stubs := t.TempDir()
	if err := os.WriteFile(filepath.Join(stubs, "go"), []byte(laneStubGo), 0o755); err != nil {
		t.Fatal(err)
	}
	tasks := readExactLaneTasks(t)
	for _, name := range []string{exactLaneRunTask, "test:exact:mongo"} {
		var checks []string
		for _, p := range tasks[name].Preconditions {
			if strings.Contains(p.Sh, "go env GOFLAGS") {
				checks = append(checks, p.Sh)
			}
		}
		if len(checks) != 1 {
			t.Errorf("task %s holds %d GOFLAGS preconditions, want 1", name, len(checks))
			continue
		}
		for flags, refused := range map[string]bool{
			"": false, "-mod=vendor": false, "-mod=vendor -tags=x -timeout=5m": false, "-count=1 -shuffle=on": false,
			"-run=^TestA$": true, "-mod=vendor -skip=B": true, "-short": true, "-short=true": true,
			"--run=X": true, "-test.run=X": true, "-list=.": true, "-mod=vendor -test.short": true,
			// The go command splits GOFLAGS with quotes: a field may open
			// with one, and a field starts right after a closing one.
			"'-ldflags=-s -w'": false, `"-mod=vendor" '-tags=x'`: false,
			"'-skip=B'": true, `"-test.run=X"`: true, "-mod=vendor '-short'": true,
			"'-count=1''-skip=B'": true, "'-count=1'-skip=B": true, `"-count=1"'-test.list=.'`: true,
		} {
			cmd := exec.Command(bash, "--noprofile", "--norc", "-c", checks[0])
			cmd.Env = []string{"PATH=" + stubs + string(os.PathListSeparator) + os.Getenv("PATH"), "GOFLAGS=" + flags, "STUB_CALLS=" + filepath.Join(t.TempDir(), "calls"), "LC_ALL=C"}
			out, err := cmd.CombinedOutput()
			if _, isExit := err.(*exec.ExitError); err != nil && !isExit {
				t.Fatalf("run the precondition: %v", err)
			}
			if (err != nil) != refused {
				t.Errorf("task %s, GOFLAGS=%q: precondition error %v, want refused=%v; %s", name, flags, err, refused, out)
			}
		}
	}
}

// TestExactLaneRefusesAnyOtherEXACT_RACE pins both guards on EXACT_RACE,
// which test:exact:run takes from test:exact:race and from the caller's
// environment or command line: its precondition refuses any value but none,
// empty or -race, and its block renders the literal -race and never the
// value, so neither guard leans on the other.
func TestExactLaneRefusesAnyOtherEXACT_RACE(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("the preconditions run under a POSIX shell: %v", err)
	}
	task := readExactLaneTasks(t)[exactLaneRunTask]
	var checks []string
	for _, p := range task.Preconditions {
		if strings.Contains(p.Sh, ".EXACT_RACE") {
			checks = append(checks, p.Sh)
		}
	}
	if len(checks) != 1 {
		t.Fatalf("task %s holds %d EXACT_RACE preconditions, want 1", exactLaneRunTask, len(checks))
	}
	tmpl, err := template.New("precondition").Parse(checks[0])
	if err != nil {
		t.Fatalf("parse the precondition's template: %v", err)
	}
	for _, sc := range []struct {
		name    string
		vars    map[string]any
		refused bool
	}{
		{"unset", map[string]any{}, false},
		{"empty", map[string]any{"EXACT_RACE": ""}, false},
		{"race", map[string]any{"EXACT_RACE": "-race"}, false},
		{"skip", map[string]any{"EXACT_RACE": "-skip=^TestWriterFence"}, true},
		{"run", map[string]any{"EXACT_RACE": "-run=^TestA$"}, true},
		{"race and skip", map[string]any{"EXACT_RACE": "-race -skip=X"}, true},
		{"short", map[string]any{"EXACT_RACE": "-short"}, true},
		{"quote", map[string]any{"EXACT_RACE": `" ]; true; [ "`}, true},
	} {
		var rendered strings.Builder
		if err := tmpl.Execute(&rendered, sc.vars); err != nil {
			t.Fatalf("%s: render the precondition: %v", sc.name, err)
		}
		if strings.Contains(rendered.String(), "skip") || strings.Contains(rendered.String(), "run=") {
			t.Errorf("%s: the precondition hands the value to the shell: %q", sc.name, rendered.String())
		}
		cmd := exec.Command(bash, "--noprofile", "--norc", "-c", rendered.String())
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
		out, err := cmd.CombinedOutput()
		if _, isExit := err.(*exec.ExitError); err != nil && !isExit {
			t.Fatalf("%s: run the precondition: %v", sc.name, err)
		}
		if (err != nil) != sc.refused {
			t.Errorf("%s: EXACT_RACE=%v: precondition error %v, want refused=%v; %s", sc.name, sc.vars["EXACT_RACE"], err, sc.refused, out)
		}
	}
	for value, want := range map[string]string{"": "-json -timeout", "-race": "-json -race -timeout", "-skip=X": "-json -timeout"} {
		vars := map[string]string{"EXACT_RACE": value, exactLanePackagesVar: "./shared", exactLaneAloneVar: "./alone"}
		_, calls, _ := laneScenario(t, task, vars, "STUB_SHARED_EXIT=0", "STUB_ALONE_EXIT=0",
			"STUB_CENSUS_EXIT=0", "STUB_CENSUS_OUTPUT="+censusPass)
		if strings.Contains(calls, "-skip") {
			t.Errorf("EXACT_RACE=%q reaches the lane's go test calls:\n%s", value, calls)
		}
		for _, call := range []string{want + " 1200s ./shared", want + " 1800s ./alone"} {
			if !strings.Contains(calls, "test -tags iterion_exact -count=1 "+call) {
				t.Errorf("EXACT_RACE=%q: no go test call holds %q:\n%s", value, call, calls)
			}
		}
	}
}

// testEvent is one line of a go test -json stream.
type testEvent struct {
	Action  string
	Package string
	Test    string
	Output  string
}

// laneCensus is what a set of lane streams held.
type laneCensus struct {
	tests      int               // tests that ended: pass, fail or skip
	ran        map[string]int    // package → its tests that passed or failed
	unfinished []string          // tests that started and never ended
	results    map[string]string // package → its final pass or fail
	noTests    []string          // packages reported as "no test files"
	laneSkips  []string          // admission or infrastructure skips
	otherSkips []string
}

// endRank orders a test's end actions: a record that holds several keeps the
// highest, so a skip is never hidden by a pass or a fail of the same record,
// whatever their order.
var endRank = map[string]int{"pass": 1, "fail": 2, "skip": 3}

// censusStreams reads go test -json streams and classifies every skipped
// test by its reason. A record is one test of one package in one stream:
// the same name in another package, or in another invocation, is another
// record. Output and actions are gathered per record before any verdict, and
// a record keeps its highest-ranked end (endRank), so the order of the lines
// decides nothing.
func censusStreams(streams ...io.Reader) (laneCensus, error) {
	type testRecord struct {
		pkg, test string
		output    strings.Builder
		ended     string // the record's highest-ranked pass, fail or skip
	}
	records := map[string]*testRecord{}
	var order []string
	c := laneCensus{results: map[string]string{}, ran: map[string]int{}}
	for i, r := range streams {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 1<<20), 1<<26)
		for sc.Scan() {
			line := sc.Bytes()
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var ev testEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return laneCensus{}, fmt.Errorf("not a go test -json line: %q: %w", line, err)
			}
			if ev.Test == "" {
				switch ev.Action {
				case "pass", "fail":
					c.results[ev.Package] = ev.Action
				case "skip":
					c.noTests = append(c.noTests, ev.Package)
				}
				continue
			}
			key := fmt.Sprintf("%06d\x00%s\x00%s", i, ev.Package, ev.Test)
			rec, ok := records[key]
			if !ok {
				rec = &testRecord{pkg: ev.Package, test: ev.Test}
				records[key] = rec
				order = append(order, key)
			}
			switch ev.Action {
			case "output":
				rec.output.WriteString(ev.Output)
			case "pass", "fail", "skip":
				if endRank[ev.Action] > endRank[rec.ended] {
					rec.ended = ev.Action
				}
			}
		}
		if err := sc.Err(); err != nil {
			return laneCensus{}, err
		}
	}
	sort.Strings(order)
	for _, key := range order {
		rec := records[key]
		switch rec.ended {
		case "":
			c.unfinished = append(c.unfinished, rec.pkg+" "+rec.test)
			continue
		case "pass", "fail":
			c.tests++
			c.ran[rec.pkg]++
			continue
		}
		c.tests++
		var reason []string
		for _, l := range strings.Split(rec.output.String(), "\n") {
			l = strings.TrimSpace(l)
			if l == "" || strings.HasPrefix(l, "=== ") || strings.HasPrefix(l, "--- ") {
				continue
			}
			reason = append(reason, l)
		}
		entry := fmt.Sprintf("%s %s: %s", rec.pkg, rec.test, strings.Join(reason, " | "))
		if laneSkipReason.MatchString(strings.Join(reason, "\n")) {
			c.laneSkips = append(c.laneSkips, entry)
		} else {
			c.otherSkips = append(c.otherSkips, entry)
		}
	}
	return c, nil
}

// refusals returns what the census refuses: no ended test, a test that
// started and never ended (its package crashed or timed out, so nothing
// vouches for it), an admission or infrastructure skip, and for each of
// lanePackages (import paths) no result, no test files, or no test that
// passed or failed.
func (c laneCensus) refusals(lanePackages []string) []string {
	var out []string
	if c.tests == 0 {
		out = append(out, "the lane streams hold no test that ended")
	}
	if len(c.unfinished) > 0 {
		out = append(out, fmt.Sprintf("%d tests started and never ended (their package crashed or timed out):\n  %s", len(c.unfinished), strings.Join(c.unfinished, "\n  ")))
	}
	if len(c.laneSkips) > 0 {
		out = append(out, fmt.Sprintf("the iterion_exact lane skipped %d admission or infrastructure tests; it must run them:\n  %s", len(c.laneSkips), strings.Join(c.laneSkips, "\n  ")))
	}
	for _, path := range lanePackages {
		switch _, reported := c.results[path]; {
		case slices.Contains(c.noTests, path):
			out = append(out, fmt.Sprintf("lane package %s has no test files", path))
		case !reported:
			out = append(out, fmt.Sprintf("lane package %s reported no result", path))
		case c.ran[path] == 0:
			out = append(out, fmt.Sprintf("lane package %s ran no test to pass or fail (a -run, -skip or -short filter?)", path))
		}
	}
	return out
}

// TestExactLaneSkipCensus is the lane's skip census (ADR-181 D9): the
// test:exact tasks run it over their streams and accept only its PASS line.
// It fails on every refusal of laneCensus.refusals, the per-package ones for
// the lane's list with -exact-census-lane.
func TestExactLaneSkipCensus(t *testing.T) {
	if *exactCensusFiles == "" {
		t.Skip("no lane stream to census: the test:exact tasks pass -exact-census")
	}
	var streams []io.Reader
	for _, path := range strings.Split(*exactCensusFiles, ",") {
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("open lane stream: %v", err)
		}
		defer f.Close()
		streams = append(streams, f)
	}
	c, err := censusStreams(streams...)
	if err != nil {
		t.Fatalf("census: %v", err)
	}
	t.Logf("census: %d tests ended, %d started and never ended, %d admission or infrastructure skips, %d other skips", c.tests, len(c.unfinished), len(c.laneSkips), len(c.otherSkips))
	for _, s := range c.otherSkips {
		t.Logf("skip outside the census: %s", s)
	}
	var lane []string
	if *exactCensusLane {
		for _, p := range exactLanePackages(t) {
			lane = append(lane, exactLaneModule+strings.TrimPrefix(p, "."))
		}
	}
	for _, r := range c.refusals(lane) {
		t.Error(r)
	}
}

// TestExactLaneSkipCensusClassifies pins the census on a synthetic stream,
// read forward and reversed: an admission skip and a service skip are
// refused, a platform skip is not, a test that never ended is refused, and
// a lane package that is absent, has no test files or ran no test is seen.
func TestExactLaneSkipCensusClassifies(t *testing.T) {
	lines := []string{
		`{"Action":"run","Package":"m/a","Test":"TestAdmission"}`,
		`{"Action":"output","Package":"m/a","Test":"TestAdmission","Output":"=== RUN   TestAdmission\n"}`,
		`{"Action":"output","Package":"m/a","Test":"TestAdmission","Output":"    a_test.go:9: incarnation admission remains disabled\n"}`,
		`{"Action":"skip","Package":"m/a","Test":"TestAdmission"}`,
		`{"Action":"output","Package":"m/a","Test":"TestService/mongo","Output":"    b_test.go:3: ITERION_TEST_NATS_URI unset\n"}`,
		`{"Action":"skip","Package":"m/a","Test":"TestService/mongo"}`,
		`{"Action":"output","Package":"m/a","Test":"TestPlatform/mongo","Output":"=== RUN   TestPlatform/mongo\n"}`,
		`{"Action":"output","Package":"m/a","Test":"TestPlatform/mongo","Output":"    c_test.go:5: symlinks unsupported on this filesystem\n"}`,
		`{"Action":"output","Package":"m/a","Test":"TestPlatform/mongo","Output":"--- SKIP: TestPlatform/mongo (0.00s)\n"}`,
		`{"Action":"skip","Package":"m/a","Test":"TestPlatform/mongo"}`,
		`{"Action":"run","Package":"m/a","Test":"TestRan"}`,
		`{"Action":"pass","Package":"m/a","Test":"TestRan"}`,
		`{"Action":"run","Package":"m/a","Test":"TestStarted"}`,
		`{"Action":"pause","Package":"m/a","Test":"TestStarted"}`,
		`{"Action":"pass","Package":"m/a"}`,
		`{"Action":"skip","Package":"m/empty"}`,
		`{"Action":"output","Package":"m/none","Output":"testing: warning: no tests to run\n"}`,
		`{"Action":"pass","Package":"m/none"}`,
	}
	reversed := slices.Clone(lines)
	slices.Reverse(reversed)
	for name, stream := range map[string][]string{"forward": lines, "reversed": reversed} {
		c, err := censusStreams(strings.NewReader(strings.Join(stream, "\n")))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(c.laneSkips) != 2 || !strings.Contains(strings.Join(c.laneSkips, "\n"), "TestAdmission") || !strings.Contains(strings.Join(c.laneSkips, "\n"), "TestService/mongo") {
			t.Errorf("%s: lane skips %q, want TestAdmission and TestService/mongo", name, c.laneSkips)
		}
		if len(c.otherSkips) != 1 || !strings.Contains(c.otherSkips[0], "TestPlatform/mongo") {
			t.Errorf("%s: other skips %q, want the platform skip alone (its test name holds mongo, its reason does not)", name, c.otherSkips)
		}
		if c.results["m/a"] != "pass" || !slices.Contains(c.noTests, "m/empty") || c.tests != 4 || c.ran["m/a"] != 1 || c.ran["m/none"] != 0 {
			t.Errorf("%s: results %v, no tests %v, tests %d, ran %v", name, c.results, c.noTests, c.tests, c.ran)
		}
		if want := []string{"m/a TestStarted"}; !slices.Equal(c.unfinished, want) {
			t.Errorf("%s: unfinished %v, want %v", name, c.unfinished, want)
		}
		got := strings.Join(c.refusals([]string{"m/a", "m/empty", "m/none", "m/absent"}), "\n")
		for _, want := range []string{
			"1 tests started and never ended", "skipped 2 admission or infrastructure tests",
			"m/empty has no test files", "m/none ran no test to pass or fail", "m/absent reported no result",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: refusals lack %q:\n%s", name, want, got)
			}
		}
		if strings.Contains(got, "package m/a ") {
			t.Errorf("%s: m/a ran a test, yet a refusal names it:\n%s", name, got)
		}
	}
	clean, err := censusStreams(strings.NewReader(strings.Join([]string{
		`{"Action":"run","Package":"m/a","Test":"TestRan"}`,
		`{"Action":"pass","Package":"m/a","Test":"TestRan"}`,
		`{"Action":"pass","Package":"m/a"}`,
	}, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	if r := clean.refusals([]string{"m/a"}); len(r) != 0 {
		t.Errorf("a clean stream is refused: %q", r)
	}
	if _, err := censusStreams(strings.NewReader("ok  \tm/a\t0.1s\n")); err == nil {
		t.Error("a plain-text line passed as a go test -json stream")
	}
}

// TestExactLaneSkipReasonNamesAMissingService pins laneSkipReason both ways:
// a reason naming admission or a missing service is the lane's, a design skip
// that merely names the Mongo twin is not.
func TestExactLaneSkipReasonNamesAMissingService(t *testing.T) {
	for reason, lane := range map[string]bool{
		"incarnation admission remains disabled":                                                                true,
		"iterion_exact lane: ITERION_TEST_NATS_URI is unset; the service suite does not run":                    true,
		"ITERION_TEST_MONGO_URI not set; requires Mongo conformance harness":                                    true,
		"requires ITERION_TEST_MONGO_URI and ITERION_TEST_NATS_URI; run mongo-conformance dual-service witness": true,
		"Mongo fixture required":                                                true,
		"isolated Mongo fixture required":                                       true,
		"requires Mongo conformance fixture":                                    true,
		"[service] requires Mongo":                                              true,
		"MongoDB is unreachable":                                                true,
		"mongo unavailable":                                                     true,
		"no Mongo to run against":                                               true,
		"dial mongodb://127.0.0.1:27018: connection refused":                    true,
		"server selection error: ReplicaSetNoPrimary":                           true,
		"nats: no servers available for connection":                             true,
		"the JetStream stream is absent":                                        true,
		"the race window is the Mongo twin's: the others decide under one lock": false,
		"the insert-then-read window is the Mongo twin's":                       false,
		"symlinks unsupported on this filesystem":                               false,
		"backend does not implement WatcherCursorStore":                         false,
	} {
		if got := laneSkipReason.MatchString(reason); got != lane {
			t.Errorf("laneSkipReason(%q) = %v, want %v", reason, got, lane)
		}
	}
}

// TestExactLaneSkipCensusKeepsEveryRecord pins what one census record is: a
// test of one package in one stream. A skip is never hidden by a pass of the
// same record, of the same name in another package, of an unnamed package, or
// in another stream, and a test that never ended is never hidden by the same
// test ending in another stream, whatever the order of lines and streams.
func TestExactLaneSkipCensusKeepsEveryRecord(t *testing.T) {
	skip := func(pkg string) []string {
		return []string{
			fmt.Sprintf(`{"Action":"output","Package":%q,"Test":"TestLease","Output":"    l_test.go:9: ITERION_TEST_NATS_URI unset\n"}`, pkg),
			fmt.Sprintf(`{"Action":"skip","Package":%q,"Test":"TestLease"}`, pkg),
		}
	}
	pass := func(pkg string) []string {
		return []string{fmt.Sprintf(`{"Action":"run","Package":%q,"Test":"TestLease"}`, pkg), fmt.Sprintf(`{"Action":"pass","Package":%q,"Test":"TestLease"}`, pkg)}
	}
	started := func(pkg string) []string {
		return []string{fmt.Sprintf(`{"Action":"run","Package":%q,"Test":"TestLease"}`, pkg)}
	}
	for _, sc := range []struct {
		name                 string
		streams              [][]string
		tests, laneSkips, un int
	}{
		{"a skip and a pass of one record", [][]string{append(skip("m/a"), pass("m/a")...)}, 1, 1, 0},
		{"a skip and a pass of one record, unnamed package", [][]string{append(skip(""), pass("")...)}, 1, 1, 0},
		{"a skip and a pass of one name in two packages", [][]string{append(skip("m/a"), pass("m/b")...)}, 2, 1, 0},
		{"a skip and a pass of one test in two streams", [][]string{skip("m/a"), pass("m/a")}, 2, 1, 0},
		{"a skip and a pass of one test in two streams, unnamed package", [][]string{skip(""), pass("")}, 2, 1, 0},
		{"an unfinished test and a pass of it in two streams", [][]string{started("m/a"), pass("m/a")}, 1, 0, 1},
	} {
		for _, reversed := range []bool{false, true} {
			var readers []io.Reader
			for _, lines := range sc.streams {
				lines = slices.Clone(lines)
				if reversed {
					slices.Reverse(lines)
				}
				readers = append(readers, strings.NewReader(strings.Join(lines, "\n")))
			}
			if reversed {
				slices.Reverse(readers)
			}
			c, err := censusStreams(readers...)
			if err != nil {
				t.Fatalf("%s: %v", sc.name, err)
			}
			if c.tests != sc.tests || len(c.laneSkips) != sc.laneSkips || len(c.unfinished) != sc.un {
				t.Errorf("%s (reversed %v): %d tests ended, lane skips %q, unfinished %q; want %d, %d, %d", sc.name, reversed, c.tests, c.laneSkips, c.unfinished, sc.tests, sc.laneSkips, sc.un)
			}
			if r := c.refusals(nil); len(r) == 0 {
				t.Errorf("%s (reversed %v): the census refuses nothing", sc.name, reversed)
			}
		}
	}
}
