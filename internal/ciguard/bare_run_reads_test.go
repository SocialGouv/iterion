package ciguard

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/sweepwalk"
)

// The read door (ADR-181 D8, Exact P5b, #3949). store.ObserveRun is the one
// entry point for a fresh read of a run: it observes the run's data header,
// binds it, then loads the run under that binding, so a reader never pairs
// the header of one incarnation with the data of another. A read that loads a
// run record without that binding is a BARE read, and this guard holds every
// bare read of the module's non-test code to a census built from the tree:
//   - TestBareRunReadsAreOnTheCensus: each (file, function, read) site and its
//     count is on testdata/bare-run-reads.tsv with a tagged reason, and each
//     line of the census still names a site of the tree, both ways;
//   - TestBareRunReadDetectorSeesEveryReach: the detector counts calls,
//     method values and bare identifiers, and no declaration, comment or
//     string.
//
// The census is debt with an owner, not a licence. Its tags say who clears
// each entry (bareRunReadTags): the follow-ups of the series migrate their
// callers through the door and drop their lines; a new fresh read goes
// through store.ObserveRun, not onto the census. The test files of the module
// are not judged: a test reads back the fixture it wrote.

// bareRunReads are the reads of a run record that bind nothing, derived from
// the store's read surface: the methods returning a run document and the one
// package function that loads before it binds.
var bareRunReads = map[string]string{
	"LoadRun":                "store.RunStore.LoadRun, and every method of that name that serves it (a decorator, runview.Service.LoadRun)",
	"LoadRunForListing":      "store.RunListingStore.LoadRunForListing: LoadRun without the recorded source",
	"ListRunWindow":          "store.RunWindowListingStore.ListRunWindow: a page of run records in one read",
	"LoadRunWithValueFormat": "store.LoadRunWithValueFormat: loads first, then binds the loaded format",
}

// bareRunReadTags are the reasons a census line may give, each with the paths
// it may be given for. The tag opens the reason ("P5e: ..."), so a follow-up
// finds its lines by grep.
var bareRunReadTags = map[string]struct {
	meaning string
	allowed func(file string) bool
}{
	"door": {
		meaning: "the door itself: ObserveRun's load under the observed binding, and the load that answers an observation's refusal",
		allowed: func(file string) bool { return file == "pkg/store/observe_run.go" },
	},
	"store": {
		meaning: "a store's own read below the door, made under its caller's context: the caller's door binds it",
		allowed: func(file string) bool {
			return strings.HasPrefix(file, "pkg/store/") && !strings.HasPrefix(file, "pkg/store/storetest/")
		},
	},
	"test": {
		meaning: "test support compiled into test binaries only: a suite reads back the fixture it wrote",
		allowed: func(file string) bool {
			dir := filepath.Base(filepath.Dir(file))
			return strings.HasSuffix(dir, "test") && dir != "test"
		},
	},
	"P5c": {
		meaning: "queue pickup, migrated by Exact P5c (#3950): pickup binds before its first load",
		allowed: func(string) bool { return true },
	},
	"P5d": {
		meaning: "a listing, migrated by Exact P5d (#3951): it captures a per-record observation instead of skipping the record",
		allowed: func(string) bool { return true },
	},
	"P5e": {
		meaning: "an API or background reader, migrated by Exact P5e (#3952) through store.ObserveRun, or kept as a delayed operation that carries its binding",
		allowed: func(string) bool { return true },
	},
}

const bareRunReadCensusFile = "testdata/bare-run-reads.tsv"

// bareRunReadSite is one function's bare reads of one kind.
type bareRunReadSite struct {
	file, function, read string
}

func (s bareRunReadSite) String() string {
	return s.file + "\t" + s.function + "\t" + s.read
}

// bareRunReadEntry is one census line.
type bareRunReadEntry struct {
	count  int
	reason string
	line   int
}

func TestBareRunReadsAreOnTheCensus(t *testing.T) {
	raw, err := os.ReadFile(bareRunReadCensusFile)
	if err != nil {
		t.Fatalf("read the census: %v", err)
	}
	census, err := parseBareRunReadCensus(bareRunReadCensusFile, raw)
	if err != nil {
		t.Fatal(err)
	}
	tree := map[bareRunReadSite]int{}
	sweepwalk.GoFiles(t, repoRoot, func(rel, path string) {
		if strings.HasSuffix(rel, "_test.go") {
			return
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if !mentionsBareRunRead(src) {
			return
		}
		for site, n := range bareRunReadSites(t, rel, src) {
			tree[site] += n
		}
	})
	if tree[bareRunReadSite{"pkg/store/observe_run.go", "ObserveRun", "LoadRun"}] == 0 {
		t.Fatal("the sweep does not see the door's own load in pkg/store/observe_run.go: a sweep that sees nothing passes over anything")
	}

	var problems []string
	for site, n := range tree {
		entry, listed := census[site]
		switch {
		case !listed:
			problems = append(problems, fmt.Sprintf("%s makes %d bare %s read(s) and is not on the census: read the run through store.ObserveRun (ADR-181 D8). A read that must stay bare is listed with a reason in %s:\n\t%s\t%d\t<tag>: <reason>", site.file, n, site.read, bareRunReadCensusFile, site, n))
		case entry.count < n:
			problems = append(problems, fmt.Sprintf("%s:%d: %s makes %d bare %s read(s), the census allows %d: read the new one through store.ObserveRun (ADR-181 D8)", bareRunReadCensusFile, entry.line, site.file+" "+site.function, n, site.read, entry.count))
		case entry.count > n:
			problems = append(problems, fmt.Sprintf("%s:%d: %s makes %d bare %s read(s) now, the census still allows %d: lower the count, so the census says only what is true", bareRunReadCensusFile, entry.line, site.file+" "+site.function, n, site.read, entry.count))
		}
	}
	for site, entry := range census {
		if _, ok := tree[site]; !ok {
			problems = append(problems, fmt.Sprintf("%s:%d: %s no longer makes a bare %s read: drop the line, so the census says only what is true", bareRunReadCensusFile, entry.line, site.file+" "+site.function, site.read))
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}

// parseBareRunReadCensus parses the census: comment lines open with #, every
// other line is file, function, read, count and reason, tab-separated. A
// malformed line, an unknown read, a duplicate site, or a reason without a
// tag its file may carry is refused.
func parseBareRunReadCensus(path string, raw []byte) (map[bareRunReadSite]bareRunReadEntry, error) {
	census := map[bareRunReadSite]bareRunReadEntry{}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for n := 1; scanner.Scan(); n++ {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 5 {
			return nil, fmt.Errorf("%s:%d: %d tab-separated fields, want file, function, read, count and reason", path, n, len(fields))
		}
		site := bareRunReadSite{fields[0], fields[1], fields[2]}
		if _, ok := bareRunReads[site.read]; !ok {
			return nil, fmt.Errorf("%s:%d: %q is not a bare run read (bareRunReads)", path, n, site.read)
		}
		count, err := strconv.Atoi(fields[3])
		if err != nil || count < 1 {
			return nil, fmt.Errorf("%s:%d: count %q is not a positive integer", path, n, fields[3])
		}
		tag, reason, ok := strings.Cut(fields[4], ": ")
		spec, known := bareRunReadTags[tag]
		if !ok || !known || strings.TrimSpace(reason) == "" {
			return nil, fmt.Errorf("%s:%d: reason %q does not open with a census tag and a colon (door, store, test, P5c, P5d, P5e)", path, n, fields[4])
		}
		if !spec.allowed(site.file) {
			return nil, fmt.Errorf("%s:%d: the %s tag (%s) does not apply to %s", path, n, tag, spec.meaning, site.file)
		}
		if _, dup := census[site]; dup {
			return nil, fmt.Errorf("%s:%d: %s is listed twice", path, n, site)
		}
		census[site] = bareRunReadEntry{count: count, reason: fields[4], line: n}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return census, nil
}

func mentionsBareRunRead(src []byte) bool {
	for read := range bareRunReads {
		if bytes.Contains(src, []byte(read)) {
			return true
		}
	}
	return false
}

// bareRunReadSites counts, per enclosing function, the references a file
// makes to a bare run read: a call, a method value, a method expression or
// a package function named bare. A declaration of that name (a method, an
// interface method, a struct field, a parameter, a local), a composite
// literal key, a comment and a string are not reads. A reference outside any
// function is counted under "-".
func bareRunReadSites(t *testing.T, rel string, src []byte) map[bareRunReadSite]int {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	declared := map[*ast.Ident]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			declared[n.Name] = true
		case *ast.Field:
			for _, id := range n.Names {
				declared[id] = true
			}
		case *ast.KeyValueExpr:
			if id, ok := n.Key.(*ast.Ident); ok {
				declared[id] = true
			}
		case *ast.TypeSpec:
			declared[n.Name] = true
		case *ast.ValueSpec:
			for _, id := range n.Names {
				declared[id] = true
			}
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE {
				for _, lhs := range n.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						declared[id] = true
					}
				}
			}
		}
		return true
	})
	sites := map[bareRunReadSite]int{}
	count := func(function string, root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok || declared[id] {
				return true
			}
			if _, read := bareRunReads[id.Name]; read {
				sites[bareRunReadSite{rel, function, id.Name}]++
			}
			return true
		})
	}
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			count(funcDeclName(fn), fn)
			continue
		}
		count("-", decl)
	}
	return sites
}

// funcDeclName is a function's name as the census writes it: F, T.M or (*T).M.
func funcDeclName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := fn.Recv.List[0].Type
	star := false
	if s, ok := recv.(*ast.StarExpr); ok {
		star, recv = true, s.X
	}
	switch r := recv.(type) {
	case *ast.IndexExpr:
		recv = r.X
	case *ast.IndexListExpr:
		recv = r.X
	}
	name := "?"
	if id, ok := recv.(*ast.Ident); ok {
		name = id.Name
	}
	if star {
		return "(*" + name + ")." + fn.Name.Name
	}
	return name + "." + fn.Name.Name
}

// TestBareRunReadDetectorSeesEveryReach pins the detector on the shapes a
// read can take, so the census cannot be slipped past by a method value or a
// package function named bare, and does not accuse a declaration, a comment
// or a string.
func TestBareRunReadDetectorSeesEveryReach(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		src  string
		want map[string]int
	}{
		{"direct call", "package p\nfunc f(rs interface{ LoadRun() }) { rs.LoadRun() }\n", map[string]int{"f LoadRun": 1}},
		{"method value", "package p\nfunc f(rs interface{ LoadRun() }) { load := rs.LoadRun; load() }\n", map[string]int{"f LoadRun": 1}},
		{"method value as argument", "package p\nfunc g(fn func()) {}\nfunc f(rs interface{ LoadRunForListing() }) { g(rs.LoadRunForListing) }\n", map[string]int{"f LoadRunForListing": 1}},
		{"package function", "package p\nimport \"x/store\"\nfunc f() { store.LoadRunWithValueFormat() }\n", map[string]int{"f LoadRunWithValueFormat": 1}},
		{"package function named bare", "package store\nfunc LoadRunWithValueFormat() {}\nfunc f() { LoadRunWithValueFormat() }\n", map[string]int{"f LoadRunWithValueFormat": 1}},
		{"method expression", "package p\ntype S struct{}\nfunc (*S) ListRunWindow() {}\nvar g = (*S).ListRunWindow\n", map[string]int{"- ListRunWindow": 1}},
		{"inside a closure", "package p\ntype S struct{ rs interface{ LoadRun() } }\nfunc (s *S) M() { go func() { s.rs.LoadRun() }() }\n", map[string]int{"(*S).M LoadRun": 1}},
		{"local declared then called", "package p\nfunc f(g func()) { LoadRun := g; LoadRun() }\n", map[string]int{"f LoadRun": 1}},
		{"declarations only", "package p\ntype S struct{ LoadRun func() }\ntype I interface{ ListRunWindow() }\nfunc (S) LoadRunForListing() {}\nfunc f(LoadRun func()) {}\nvar _ = S{LoadRun: nil}\n", map[string]int{}},
		{"comment and string only", "package p\n// LoadRun reads the run.\nvar _ = \"rs.LoadRun(ctx)\"\n", map[string]int{}},
		{"other methods", "package p\nfunc f(rs interface{ LoadRunGitMeta(); ObserveRunDataHeader() }) { rs.LoadRunGitMeta(); rs.ObserveRunDataHeader() }\n", map[string]int{}},
	}
	for _, c := range cases {
		got := map[string]int{}
		for site, n := range bareRunReadSites(t, "p.go", []byte(c.src)) {
			got[site.function+" "+site.read] = n
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: detected %v, want %v", c.name, got, c.want)
		}
	}
}

// TestBareRunReadCensusRefusesAMisleadingLine pins the census parser: a
// reason must open with a tag its file may carry, so a new read cannot be
// filed as the door, a store internal or test support from anywhere.
func TestBareRunReadCensusRefusesAMisleadingLine(t *testing.T) {
	t.Parallel()
	ok := "pkg/runview/x.go\tf\tLoadRun\t1\tP5e: a reader\n"
	if _, err := parseBareRunReadCensus("census", []byte("# comment\n\n"+ok)); err != nil {
		t.Fatalf("a well-formed line is refused: %v", err)
	}
	for name, line := range map[string]string{
		"door outside the door":   "pkg/runview/x.go\tf\tLoadRun\t1\tdoor: a read\n",
		"store outside the store": "pkg/runview/x.go\tf\tLoadRun\t1\tstore: a read\n",
		"store in test support":   "pkg/store/storetest/x.go\tf\tLoadRun\t1\tstore: a read\n",
		"test outside test code":  "pkg/runview/x.go\tf\tLoadRun\t1\ttest: a read\n",
		"unknown tag":             "pkg/runview/x.go\tf\tLoadRun\t1\tP9: a read\n",
		"untagged reason":         "pkg/runview/x.go\tf\tLoadRun\t1\ta reader\n",
		"empty reason":            "pkg/runview/x.go\tf\tLoadRun\t1\tP5e: \n",
		"unknown read":            "pkg/runview/x.go\tf\tLoadRunGitMeta\t1\tP5e: a reader\n",
		"zero count":              "pkg/runview/x.go\tf\tLoadRun\t0\tP5e: a reader\n",
		"missing field":           "pkg/runview/x.go\tf\tLoadRun\tP5e: a reader\n",
		"duplicate site":          ok + ok,
	} {
		if _, err := parseBareRunReadCensus("census", []byte(line)); err == nil {
			t.Errorf("%s: the census parser accepts %q", name, line)
		}
	}
}
