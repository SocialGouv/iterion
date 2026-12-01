package ciguard

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/SocialGouv/iterion/internal/treeskip"
)

// The iterion_exact qualification lane (ADR-181 D9, run-value-formats.md
// "Qualification lane") runs the protocol-1 incarnation suites under the tag
// that admits protocol 1. It must not pass vacuously, and four things here
// keep it honest:
//   - TestNoInlineAdmissionSkip: a test skips on protocol-1 admission only
//     through the shared helpers, which fail instead of skipping under the tag;
//   - TestExactLanePackagesAreComplete: the lane lists every package whose
//     tests are admission-gated, derived from the tree;
//   - TestExactLaneTasksKeepTheirShape: the lane tasks keep the tag, the
//     package list and the census;
//   - TestExactLaneSkipCensus: the lane's go test stream holds no admission or
//     infrastructure skip, and every listed package reported.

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
// admission or on the lane tag: storetest's helpers, and pkg/store's internal
// twin (pkg/store's own tests cannot import storetest).
var sanctionedLaneSkips = map[string]bool{
	"pkg/store/storetest/incarnation.go RequireIncarnation":    true,
	"pkg/store/storetest/incarnation.go MissingInfrastructure": true,
	"pkg/store/exact_capability_test.go requireIncarnation":    true,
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
// missing service the lane must provide.
var laneSkipReason = regexp.MustCompile(`(?i)` + admissionWords + `|ITERION_TEST_(MONGO|NATS)_URI|\bmongo|\bnats\b|jetstream|replica[- ]?set`)

// goSource is one Go file of the tree, repository-relative.
type goSource struct {
	rel string
	src []byte
}

// treeGoFiles returns every Go file of the tree whose bytes satisfy keep,
// pruning the trees treeskip names (vendor, sibling worktrees, testdata).
func treeGoFiles(t *testing.T, keep func([]byte) bool) []goSource {
	t.Helper()
	var out []goSource
	err := filepath.WalkDir(repoRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != repoRoot && treeskip.Dir(d.Name()) {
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
		rel, err := filepath.Rel(repoRoot, p)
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

// TestNoInlineAdmissionSkip refuses a skip conditioned on protocol-1
// admission anywhere but the sanctioned helpers. An inline skip keeps
// skipping when an iterion_exact build regresses to refusing protocol 1, so
// the lane would read green over suites that never ran; the helpers fail
// there instead.
func TestNoInlineAdmissionSkip(t *testing.T) {
	sources := treeGoFiles(t, func(src []byte) bool { return bytes.Contains(src, []byte("Skip")) })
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

// exactLaneTasks reads the lane tasks from the Taskfile.
type exactLaneTask struct {
	Vars map[string]string `yaml:"vars"`
	Cmds []yaml.Node       `yaml:"cmds"`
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

// tagsIterionExact reports whether a build constraint expression names the
// iterion_exact tag.
func tagsIterionExact(x constraint.Expr) bool {
	switch e := x.(type) {
	case *constraint.TagExpr:
		return e.Tag == "iterion_exact"
	case *constraint.NotExpr:
		return tagsIterionExact(e.X)
	case *constraint.AndExpr:
		return tagsIterionExact(e.X) || tagsIterionExact(e.Y)
	case *constraint.OrExpr:
		return tagsIterionExact(e.X) || tagsIterionExact(e.Y)
	}
	return false
}

// TestExactLanePackagesAreComplete derives the lane's packages from the tree
// — every package with a Go file that references a lane helper or carries an
// iterion_exact build constraint — and holds the Taskfile's list to it, both
// ways: a missing package is a suite the lane never runs, an extra one a list
// nobody derived.
func TestExactLanePackagesAreComplete(t *testing.T) {
	sources := treeGoFiles(t, func(src []byte) bool {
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
	derived := map[string]bool{}
	for _, s := range sources {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(repoRoot, s.rel), s.src, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", s.rel, err)
		}
		gated := referencesAny(f, exactLaneHelpers)
		for _, group := range f.Comments {
			if group.Pos() > f.Package {
				break
			}
			for _, c := range group.List {
				if !constraint.IsGoBuild(c.Text) {
					continue
				}
				expr, err := constraint.Parse(c.Text)
				if err != nil {
					t.Fatalf("%s: build constraint %q: %v", s.rel, c.Text, err)
				}
				gated = gated || tagsIterionExact(expr)
			}
		}
		if gated {
			derived["./"+filepath.ToSlash(filepath.Dir(s.rel))] = true
		}
	}
	if !derived["./pkg/store"] || !derived["./pkg/store/storetest"] {
		t.Fatalf("derived %v without pkg/store or pkg/store/storetest: the derivation is broken", derived)
	}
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
			"go test -tags iterion_exact -count=1 -json {{.EXACT_RACE}} -timeout \"${ITERION_TEST_TIMEOUT:-1200s}\" {{." + exactLanePackagesVar + "}} >",
			"go test -tags iterion_exact -count=1 -json {{.EXACT_RACE}} -timeout \"${ITERION_TEST_TIMEOUT:-1800s}\" {{." + exactLaneAloneVar + "}} >",
			"-run '^TestExactLaneSkipCensus$' ./internal/ciguard", "-exact-census=\"$out/lane.json,$out/alone.json\" -exact-census-lane",
			"^--- PASS: TestExactLaneSkipCensus ",
		},
		"test:exact":      {"task: " + exactLaneRunTask},
		"test:exact:race": {"task: " + exactLaneRunTask, "EXACT_RACE: -race"},
		"test:exact:mongo": {
			"set +e", "-tags=iterion_exact", "scripts/ci/mongo-conformance.sh", "go tool test2json",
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

// testEvent is one line of a go test -json stream.
type testEvent struct {
	Action  string
	Package string
	Test    string
	Output  string
}

// laneCensus is what a set of lane streams held.
type laneCensus struct {
	tests      int
	results    map[string]string // package → its final pass or fail
	noTests    []string          // lane packages reported as "no test files"
	laneSkips  []string          // admission or infrastructure skips
	otherSkips []string
}

// censusStreams reads go test -json streams and classifies every skipped
// test by its reason. Output and actions are gathered per test before any
// verdict, so the order of the stream's lines decides nothing.
func censusStreams(streams ...io.Reader) (laneCensus, error) {
	type testRecord struct {
		pkg, test string
		output    strings.Builder
		skipped   bool
	}
	records := map[string]*testRecord{}
	var order []string
	c := laneCensus{results: map[string]string{}}
	for _, r := range streams {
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
			key := ev.Package + "\x00" + ev.Test
			rec, ok := records[key]
			if !ok {
				rec = &testRecord{pkg: ev.Package, test: ev.Test}
				records[key] = rec
				order = append(order, key)
			}
			switch ev.Action {
			case "output":
				rec.output.WriteString(ev.Output)
			case "skip":
				rec.skipped = true
			}
		}
		if err := sc.Err(); err != nil {
			return laneCensus{}, err
		}
	}
	sort.Strings(order)
	for _, key := range order {
		rec := records[key]
		c.tests++
		if !rec.skipped {
			continue
		}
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

// TestExactLaneSkipCensus is the lane's skip census (ADR-181 D9): the
// test:exact tasks run it over their streams. It refuses any admission or
// infrastructure skip, and with -exact-census-lane a lane package that
// reported nothing or holds no test.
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
	t.Logf("census: %d tests, %d admission or infrastructure skips, %d other skips", c.tests, len(c.laneSkips), len(c.otherSkips))
	for _, s := range c.otherSkips {
		t.Logf("skip outside the census: %s", s)
	}
	if c.tests == 0 {
		t.Error("the lane streams hold no test")
	}
	if len(c.laneSkips) > 0 {
		t.Errorf("the iterion_exact lane skipped %d admission or infrastructure tests; it must run them:\n  %s", len(c.laneSkips), strings.Join(c.laneSkips, "\n  "))
	}
	if *exactCensusLane {
		for _, p := range exactLanePackages(t) {
			path := exactLaneModule + strings.TrimPrefix(p, ".")
			if _, ok := c.results[path]; !ok {
				t.Errorf("lane package %s reported no result", path)
			}
			if slices.Contains(c.noTests, path) {
				t.Errorf("lane package %s has no test files", path)
			}
		}
	}
}

// TestExactLaneSkipCensusClassifies pins the census on a synthetic stream,
// read forward and reversed: an admission skip and a service skip are
// refused, a platform skip is not, and a missing package is seen.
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
		`{"Action":"pass","Package":"m/a","Test":"TestRan"}`,
		`{"Action":"pass","Package":"m/a"}`,
		`{"Action":"skip","Package":"m/empty"}`,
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
		if c.results["m/a"] != "pass" || !slices.Contains(c.noTests, "m/empty") || c.tests != 4 {
			t.Errorf("%s: results %v, no tests %v, tests %d", name, c.results, c.noTests, c.tests)
		}
	}
	if _, err := censusStreams(strings.NewReader("ok  \tm/a\t0.1s\n")); err == nil {
		t.Error("a plain-text line passed as a go test -json stream")
	}
}
