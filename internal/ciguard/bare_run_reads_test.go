package ciguard

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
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
//     string;
//   - TestBareRunReadRelaysAreFollowed: a function that hands its caller the
//     run it read bare, as a result or through a callback, is a bare read
//     too, to a fixed point.
//
// A read is counted where its name is referenced. A function that makes a
// bare read and hands the run record to its caller passes the read on: the
// sweep derives it as a RELAY, and every reference to it is a bare read of
// its own, so a new caller of runview.Service.LoadRunCtx is held like a new
// caller of LoadRun. A function hands the record on through a result whose
// type names a carrier, alone or as an element, a struct field or a returned
// function's result (a *store.Run, a []*store.Run, a struct holding one), or
// through a parameter of function type that receives a carrier (a callback,
// written out or named). A carrier is store.Run or a named type of the module
// whose definition names a carrier, to a fixed point (runRecordTypes); an
// interface names none. An exported relay is counted in every package, an
// unexported one in its own package directory.
// A function that returns only something derived from the record (a
// snapshot, a verdict, an ID) or an interface is the reader itself: its own
// line is the debt. So is one that writes the run through a pointer its
// caller passed, or calls a callback held in a struct it was passed: the
// sweep follows no other path through a parameter. A function value is
// counted where it is taken (a method value, a field set to it), not where
// whoever holds it calls it. The door hands back a bound read, and a birth
// (bareRunReadBirths) returns the run it created; any other store method
// that hands on the run it read bare is a relay.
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

const (
	bareRunReadStoreImport = "github.com/SocialGouv/iterion/pkg/store"
	bareRunReadDoorFile    = "pkg/store/observe_run.go"
)

// bareRunReadStoreTypes are the store types by package directory: their
// methods are the store's own reads, below the door.
var bareRunReadStoreTypes = map[string]string{
	"pkg/store":       "FilesystemRunStore",
	"pkg/store/mongo": "Store",
}

// storeMethod reports whether function, as the census writes it, is a method
// of the store type of dir.
func storeMethod(dir, function string) bool {
	typ, ok := bareRunReadStoreTypes[dir]
	return ok && (strings.HasPrefix(function, "(*"+typ+").") || strings.HasPrefix(function, typ+"."))
}

// bareRunReadBirths are the store methods, by package directory and name as
// the census writes it, that make a bare read (the parent of a child birth)
// and return the run they create, not the one they read: they are no relay.
// Any other function returning the run, a store method included, is one, and
// each entry must still be a store method making a bare read.
var bareRunReadBirths = map[string]bool{
	"pkg/store (*FilesystemRunStore).newRunFromSpec":    true,
	"pkg/store/mongo (*Store).CreateRunWithValueFormat": true,
}

// bareRunReadTags are the reasons a census line may give, each with the sites
// it may be given for. The tag opens the reason ("P5e: ..."), so a follow-up
// finds its lines by grep.
var bareRunReadTags = map[string]struct {
	meaning string
	allowed func(file, function string) bool
}{
	"door": {
		meaning: "the door itself: ObserveRun's load under the observed binding, and the load that answers an observation's refusal",
		allowed: func(file, _ string) bool { return file == bareRunReadDoorFile },
	},
	"store": {
		meaning: "a store's own read below the door, made under its caller's context: a method of the store type of pkg/store or pkg/store/mongo, an unexported helper of those packages, or the body of store.LoadRunWithValueFormat; never an exported package function nor a method of another type",
		allowed: func(file, function string) bool {
			dir := path.Dir(file)
			if _, ok := bareRunReadStoreTypes[dir]; !ok {
				return false
			}
			if storeMethod(dir, function) || (file == "pkg/store/value_format.go" && function == "LoadRunWithValueFormat") {
				return true
			}
			return function != "-" && !strings.Contains(function, ".") && !token.IsExported(function)
		},
	},
	"birth": {
		meaning: "the parent read of a child birth (ADR-181 D4) in the birth port both stores share, pkg/store/birth_policy.go: ResolveBirth is exported only so the Mongo store can call it",
		allowed: func(file, _ string) bool { return file == bareRunReadBirthPortFile },
	},
	"test": {
		meaning: "test support compiled into test binaries only: a suite reads back the fixture it wrote",
		allowed: func(file, _ string) bool {
			dir := filepath.Base(filepath.Dir(file))
			return strings.HasSuffix(dir, "test") && dir != "test"
		},
	},
	"P5c": {
		meaning: "queue pickup, migrated by Exact P5c (#3950): pickup binds before its first load",
		allowed: func(string, string) bool { return true },
	},
	"P5d": {
		meaning: "a listing, migrated by Exact P5d (#3951): it captures a per-record observation instead of skipping the record",
		allowed: func(string, string) bool { return true },
	},
	"P5e": {
		meaning: "an API or background reader, migrated by Exact P5e (#3952) through store.ObserveRun, or kept as a delayed operation that carries its binding",
		allowed: func(string, string) bool { return true },
	},
}

const bareRunReadCensusFile = "testdata/bare-run-reads.tsv"

// bareRunReadBirthPortFile is the birth port: the one file the birth tag
// applies to.
const bareRunReadBirthPortFile = "pkg/store/birth_policy.go"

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

// bareRunReadName is a name the sweep counts as a bare read: a base read
// (bareRunReads) or an exported relay in every package (dir ""), an
// unexported relay in its own package directory.
type bareRunReadName struct {
	ident, dir string
}

// bareRunReadSource is one non-test Go file of the module.
type bareRunReadSource struct {
	rel string
	src []byte
}

// bareRunReadSweep is what the sweep found: the sites, and each relay with
// the function ("file function") that makes it one.
type bareRunReadSweep struct {
	sites  map[bareRunReadSite]int
	relays map[bareRunReadName]string
}

// relayOf returns the function that makes read, referenced from file, a
// relay; "" for a base read.
func (sw bareRunReadSweep) relayOf(file, read string) string {
	if origin, ok := sw.relays[bareRunReadName{ident: read, dir: path.Dir(file)}]; ok {
		return origin
	}
	return sw.relays[bareRunReadName{ident: read}]
}

// isRead reports whether a census line may name read: a base read or a relay
// the sweep derived.
func (sw bareRunReadSweep) isRead(read string) bool {
	if _, ok := bareRunReads[read]; ok {
		return true
	}
	for name := range sw.relays {
		if name.ident == read {
			return true
		}
	}
	return false
}

// sweepBareRunReads counts the bare reads of files to a fixed point: it
// counts the base reads, derives the relays among the functions that make
// one, counts the references to those relays, and so on until a round
// derives no new relay. Each round parses only the files that mention a name
// the round counts, so no reference is counted twice.
func sweepBareRunReads(t *testing.T, files []bareRunReadSource) bareRunReadSweep {
	t.Helper()
	types := runRecordTypesOf(t, files)
	sw := bareRunReadSweep{sites: map[bareRunReadSite]int{}, relays: map[bareRunReadName]string{}}
	var pending []bareRunReadName
	for read := range bareRunReads {
		pending = append(pending, bareRunReadName{ident: read})
	}
	for len(pending) > 0 {
		var next []bareRunReadName
		for _, f := range files {
			dir := path.Dir(f.rel)
			names := map[string]bool{}
			for _, n := range pending {
				if (n.dir == "" || n.dir == dir) && bytes.Contains(f.src, []byte(n.ident)) {
					names[n.ident] = true
				}
			}
			if len(names) == 0 {
				continue
			}
			sites, relays := bareRunReadSites(t, f.rel, f.src, names, types)
			for site, n := range sites {
				sw.sites[site] += n
			}
			for _, r := range relays {
				name := bareRunReadName{ident: r.ident}
				if !token.IsExported(r.ident) {
					name.dir = dir
				}
				if _, base := bareRunReads[name.ident]; base && name.dir == "" {
					continue
				}
				if _, known := sw.relays[name]; known {
					continue
				}
				sw.relays[name] = f.rel + " " + r.function
				next = append(next, name)
			}
		}
		pending = next
	}
	return sw
}

func TestBareRunReadsAreOnTheCensus(t *testing.T) {
	raw, err := os.ReadFile(bareRunReadCensusFile)
	if err != nil {
		t.Fatalf("read the census: %v", err)
	}
	var files []bareRunReadSource
	sweepwalk.GoFiles(t, repoRoot, func(rel, p string) {
		if strings.HasSuffix(rel, "_test.go") {
			return
		}
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		files = append(files, bareRunReadSource{rel: rel, src: src})
	})
	sw := sweepBareRunReads(t, files)
	if sw.sites[bareRunReadSite{bareRunReadDoorFile, "ObserveRun", "LoadRun"}] == 0 {
		t.Fatalf("the sweep does not see the door's own load in %s: a sweep that sees nothing passes over anything", bareRunReadDoorFile)
	}
	census, err := parseBareRunReadCensus(bareRunReadCensusFile, raw, sw.isRead)
	if err != nil {
		t.Fatal(err)
	}

	var problems []string
	for birth := range bareRunReadBirths {
		dir, function, _ := strings.Cut(birth, " ")
		found := false
		for site := range sw.sites {
			if path.Dir(site.file) == dir && site.function == function {
				found = true
				break
			}
		}
		if !storeMethod(dir, function) || !found {
			problems = append(problems, fmt.Sprintf("bareRunReadBirths lists %s, which is no store method making a bare read: drop it, so no relay is exempted by a stale name", birth))
		}
	}
	for site, n := range sw.sites {
		entry, listed := census[site]
		read := site.read
		if origin := sw.relayOf(site.file, site.read); origin != "" {
			read += " (a relay: " + origin + " hands its caller the run it read bare)"
		}
		switch {
		case !listed:
			problems = append(problems, fmt.Sprintf("%s makes %d bare %s read(s) and is not on the census: read the run through store.ObserveRun (ADR-181 D8). A read that must stay bare is listed with a reason in %s:\n\t%s\t%d\t<tag>: <reason>", site.file, n, read, bareRunReadCensusFile, site, n))
		case entry.count < n:
			problems = append(problems, fmt.Sprintf("%s:%d: %s makes %d bare %s read(s), the census allows %d: read the new one through store.ObserveRun (ADR-181 D8)", bareRunReadCensusFile, entry.line, site.file+" "+site.function, n, read, entry.count))
		case entry.count > n:
			problems = append(problems, fmt.Sprintf("%s:%d: %s makes %d bare %s read(s) now, the census still allows %d: lower the count, so the census says only what is true", bareRunReadCensusFile, entry.line, site.file+" "+site.function, n, read, entry.count))
		}
	}
	for site, entry := range census {
		if _, ok := sw.sites[site]; !ok {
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
// malformed line, a read isRead does not know, a duplicate site, or a reason
// without a tag its site may carry is refused.
func parseBareRunReadCensus(p string, raw []byte, isRead func(string) bool) (map[bareRunReadSite]bareRunReadEntry, error) {
	census := map[bareRunReadSite]bareRunReadEntry{}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for n := 1; scanner.Scan(); n++ {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 5 {
			return nil, fmt.Errorf("%s:%d: %d tab-separated fields, want file, function, read, count and reason", p, n, len(fields))
		}
		site := bareRunReadSite{fields[0], fields[1], fields[2]}
		if !isRead(site.read) {
			return nil, fmt.Errorf("%s:%d: %q is neither a bare run read (bareRunReads) nor a relay the sweep derived", p, n, site.read)
		}
		count, err := strconv.Atoi(fields[3])
		if err != nil || count < 1 {
			return nil, fmt.Errorf("%s:%d: count %q is not a positive integer", p, n, fields[3])
		}
		tag, reason, ok := strings.Cut(fields[4], ": ")
		spec, known := bareRunReadTags[tag]
		if !ok || !known || strings.TrimSpace(reason) == "" {
			return nil, fmt.Errorf("%s:%d: reason %q does not open with a census tag and a colon (door, store, birth, test, P5c, P5d, P5e)", p, n, fields[4])
		}
		if !spec.allowed(site.file, site.function) {
			return nil, fmt.Errorf("%s:%d: the %s tag (%s) does not apply to %s %s", p, n, tag, spec.meaning, site.file, site.function)
		}
		if _, dup := census[site]; dup {
			return nil, fmt.Errorf("%s:%d: %s is listed twice", p, n, site)
		}
		census[site] = bareRunReadEntry{count: count, reason: fields[4], line: n}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	return census, nil
}

// bareRunReadRelay is a function of a file that makes a bare read and hands
// its caller the run record.
type bareRunReadRelay struct {
	function, ident string
}

// bareRunReadSites counts, per enclosing function, the references a file
// makes to the names of reads: a call, a method value, a method expression or
// a package function named bare. A declaration of that name (a method, an
// interface method, a struct field, a parameter, a local), a composite
// literal key, a comment and a string are not reads. A reference outside any
// function is counted under "-". It also returns the file's functions that
// make such a reference and hand the run record to their caller (handsOnTheRun).
func bareRunReadSites(t *testing.T, rel string, src []byte, reads map[string]bool, types *runRecordTypes) (map[bareRunReadSite]int, []bareRunReadRelay) {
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
	scope := runRecordScopeOf(f, path.Dir(rel), types)
	sites := map[bareRunReadSite]int{}
	var relays []bareRunReadRelay
	count := func(function string, root ast.Node) int {
		found := 0
		ast.Inspect(root, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok || declared[id] || !reads[id.Name] {
				return true
			}
			sites[bareRunReadSite{rel, function, id.Name}]++
			found++
			return true
		})
		return found
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			count("-", decl)
			continue
		}
		name := funcDeclName(fn)
		if count(name, fn) > 0 && handsOnTheRun(rel, name, fn, scope) {
			relays = append(relays, bareRunReadRelay{function: name, ident: fn.Name.Name})
		}
	}
	return sites, relays
}

// handsOnTheRun reports whether fn hands the run record to its caller: a
// result whose type carries it, or a parameter of function type that
// receives it (a callback). The door, whose run is a bound read, and the
// births (bareRunReadBirths), whose run is the one they created, hand on none.
func handsOnTheRun(rel, name string, fn *ast.FuncDecl, scope runRecordScope) bool {
	if (rel == bareRunReadDoorFile && name == "ObserveRun") || bareRunReadBirths[path.Dir(rel)+" "+name] {
		return false
	}
	if fn.Type.Results != nil {
		for _, r := range fn.Type.Results.List {
			if scope.names(r.Type) {
				return true
			}
		}
	}
	for _, p := range fn.Type.Params.List {
		if scope.receives(p.Type) {
			return true
		}
	}
	return false
}

// runRecordTypes are the module's named types that hold the run record, by
// package directory, so a relay is found whatever type hands the run on.
type runRecordTypes struct {
	// carriers are store.Run and every named type whose definition names a
	// carrier (runRecordScope.names), to a fixed point.
	carriers map[string]map[string]bool
	// callbacks are the named function types with a parameter that receives
	// a carrier, to a fixed point.
	callbacks map[string]map[string]bool
	// packages are each directory's package names: the name an import
	// without one binds.
	packages map[string][]string
}

// bareRunReadModule is the module path an import resolves to a directory
// against.
var bareRunReadModule = strings.TrimSuffix(bareRunReadStoreImport, "/pkg/store")

// moduleDir returns the repository directory of an import path of the
// module.
func moduleDir(importPath string) (string, bool) {
	if importPath == bareRunReadModule {
		return ".", true
	}
	rest, ok := strings.CutPrefix(importPath, bareRunReadModule+"/")
	return rest, ok
}

// runRecordTypesOf indexes the named types of files that carry the run
// record and the function types that receive it. A type declared inside a
// function names nothing a signature can return, and is not indexed.
func runRecordTypesOf(t *testing.T, files []bareRunReadSource) *runRecordTypes {
	t.Helper()
	types := &runRecordTypes{
		carriers:  map[string]map[string]bool{path.Dir(bareRunReadDoorFile): {"Run": true}},
		callbacks: map[string]map[string]bool{},
		packages:  map[string][]string{},
	}
	type typeDecl struct {
		dir  string
		file *ast.File
		spec *ast.TypeSpec
	}
	var decls []typeDecl
	for _, src := range files {
		f, err := parser.ParseFile(token.NewFileSet(), src.rel, src.src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", src.rel, err)
		}
		dir := path.Dir(src.rel)
		if !slices.Contains(types.packages[dir], f.Name.Name) {
			types.packages[dir] = append(types.packages[dir], f.Name.Name)
		}
		for _, decl := range f.Decls {
			if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.TYPE {
				for _, spec := range gen.Specs {
					decls = append(decls, typeDecl{dir: dir, file: f, spec: spec.(*ast.TypeSpec)})
				}
			}
		}
	}
	scopes := make([]runRecordScope, len(decls))
	for i, d := range decls {
		scopes[i] = runRecordScopeOf(d.file, d.dir, types)
	}
	mark := func(set map[string]map[string]bool, holds func(runRecordScope, ast.Expr) bool) {
		for changed := true; changed; {
			changed = false
			for i, d := range decls {
				if set[d.dir][d.spec.Name.Name] || !holds(scopes[i], d.spec.Type) {
					continue
				}
				if set[d.dir] == nil {
					set[d.dir] = map[string]bool{}
				}
				set[d.dir][d.spec.Name.Name] = true
				changed = true
			}
		}
	}
	mark(types.carriers, runRecordScope.names)
	mark(types.callbacks, runRecordScope.receives)
	return types
}

// runRecordScope is how a file names the module's types: its own package
// directory, its imports of the module by local name, and its dot imports.
type runRecordScope struct {
	dir     string
	imports map[string]string
	dots    []string
	types   *runRecordTypes
}

func runRecordScopeOf(f *ast.File, dir string, types *runRecordTypes) runRecordScope {
	scope := runRecordScope{dir: dir, imports: map[string]string{}, types: types}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		pkgDir, ok := moduleDir(p)
		if !ok {
			continue
		}
		switch {
		case imp.Name == nil:
			names := types.packages[pkgDir]
			if len(names) == 0 {
				names = []string{path.Base(pkgDir)}
			}
			for _, name := range names {
				scope.imports[name] = pkgDir
			}
		case imp.Name.Name == ".":
			scope.dots = append(scope.dots, pkgDir)
		case imp.Name.Name != "_":
			scope.imports[imp.Name.Name] = pkgDir
		}
	}
	return scope
}

// in reports whether the type name e (an identifier or a qualified
// identifier) resolves to a member of set.
func (s runRecordScope) in(e ast.Expr, set map[string]map[string]bool) bool {
	switch e := e.(type) {
	case *ast.Ident:
		if set[s.dir][e.Name] {
			return true
		}
		for _, dir := range s.dots {
			if set[dir][e.Name] {
				return true
			}
		}
	case *ast.SelectorExpr:
		x, ok := e.X.(*ast.Ident)
		if !ok {
			return false
		}
		dir, imported := s.imports[x.Name]
		return imported && set[dir][e.Sel.Name]
	}
	return false
}

// names reports whether the type expression e names the run record: a
// carrier (store.Run, or a type holding it), alone or as the element of a
// pointer, slice, array, map, channel, generic instantiation, struct field
// or returned function. An interface names a reader, not a run.
func (s runRecordScope) names(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		return s.in(e, s.types.carriers)
	case *ast.StarExpr:
		return s.names(e.X)
	case *ast.ParenExpr:
		return s.names(e.X)
	case *ast.ArrayType:
		return s.names(e.Elt)
	case *ast.Ellipsis:
		return s.names(e.Elt)
	case *ast.MapType:
		return s.names(e.Key) || s.names(e.Value)
	case *ast.ChanType:
		return s.names(e.Value)
	case *ast.IndexExpr:
		return s.names(e.X) || s.names(e.Index)
	case *ast.IndexListExpr:
		if s.names(e.X) {
			return true
		}
		for _, i := range e.Indices {
			if s.names(i) {
				return true
			}
		}
	case *ast.StructType:
		for _, field := range e.Fields.List {
			if s.names(field.Type) {
				return true
			}
		}
	case *ast.FuncType:
		if e.Results != nil {
			for _, r := range e.Results.List {
				if s.names(r.Type) {
					return true
				}
			}
		}
	}
	return false
}

// receives reports whether the type expression e is a function type with a
// parameter that names the run record, written out or named (a callback).
func (s runRecordScope) receives(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		return s.in(e, s.types.callbacks)
	case *ast.ParenExpr:
		return s.receives(e.X)
	case *ast.Ellipsis:
		return s.receives(e.Elt)
	case *ast.FuncType:
		for _, p := range e.Params.List {
			if s.names(p.Type) {
				return true
			}
		}
	}
	return false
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

// baseBareRunReads is the set of base read names, as bareRunReadSites takes it.
func baseBareRunReads() map[string]bool {
	reads := map[string]bool{}
	for read := range bareRunReads {
		reads[read] = true
	}
	return reads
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
		sites, _ := bareRunReadSites(t, "p.go", []byte(c.src), baseBareRunReads(), &runRecordTypes{})
		for site, n := range sites {
			got[site.function+" "+site.read] = n
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: detected %v, want %v", c.name, got, c.want)
		}
	}
}

// TestBareRunReadRelaysAreFollowed pins the relay derivation on a module in
// miniature: a wrapper that hands on the run it read bare (a result whose
// type carries it, in this package or another, or a callback that receives
// it) is counted at each reference, through any chain of wrappers and import
// name, an unexported one only in its own package; a derived result, an
// interface, the door and a birth are no relay, and a store method that is
// no birth is one.
func TestBareRunReadRelaysAreFollowed(t *testing.T) {
	t.Parallel()
	files := []bareRunReadSource{
		{"pkg/store/store.go", []byte(`package store
type Run struct{}
type FilesystemRunStore struct{}
type Prepared struct{ ID string; Run *Run }
type Ref struct{ ID string }
type Reader interface{ LoadRun() (*Run, error) }
func (s *FilesystemRunStore) LoadRun() (*Run, error) { return nil, nil }
func (s *FilesystemRunStore) newRunFromSpec() (*Run, error) { s.LoadRun(); return &Run{}, nil }
func (s *FilesystemRunStore) PeekRun() (*Run, error) { return s.LoadRun() }
func loadParent(s *FilesystemRunStore) (*Run, error) { return s.LoadRun() }
func birth(s *FilesystemRunStore) { loadParent(s); s.newRunFromSpec() }
func Prepare(s *FilesystemRunStore) (Prepared, error) { r, err := s.LoadRun(); return Prepared{Run: r}, err }
func Find(s *FilesystemRunStore) (Ref, error) { s.LoadRun(); return Ref{}, nil }
func Open(s *FilesystemRunStore) (Reader, error) { s.LoadRun(); return s, nil }
`)},
		{"pkg/store/observe_run.go", []byte(`package store
func ObserveRun(s *FilesystemRunStore) (*Run, error) { return s.LoadRun() }
`)},
		{"pkg/runview/runs.go", []byte(`package runview
import "github.com/SocialGouv/iterion/pkg/store"
type Service struct{ rs *store.FilesystemRunStore }
type Resolver func(*store.Run) error
func (s *Service) LoadRunCtx() (*store.Run, error) { return s.rs.LoadRun() }
func (s *Service) Snapshot() (bool, error) { _, err := s.rs.LoadRun(); return true, err }
func (s *Service) list() ([]*store.Run, error) { r, err := s.LoadRunCtx(); return []*store.Run{r}, err }
func (s *Service) Listed() map[string][]*store.Run { s.list(); return nil }
func (s *Service) Resolve(fn Resolver) error { r, _ := s.rs.LoadRun(); return fn(r) }
func (s *Service) Each(fn func(string, *store.Run)) { s.rs.LoadRun() }
func (s *Service) Named(fn func(string) bool) { s.rs.LoadRun() }
`)},
		{"pkg/runner/outcome.go", []byte(`package runner
import "github.com/SocialGouv/iterion/pkg/store"
type outcome struct{ prepared store.Prepared }
func (r *Runner) settle(s *store.FilesystemRunStore) outcome { store.Prepare(s); return outcome{} }
func (r *Runner) loop(s *store.FilesystemRunStore) { r.settle(s); store.Find(s); store.Open(s) }
`)},
		{"pkg/server/h.go", []byte(`package server
import st "github.com/SocialGouv/iterion/pkg/store"
type Server struct{ runs interface{ LoadRunCtx() (*st.Run, error); Listed() map[string][]*st.Run }; runFor func() (*st.Run, error); store *st.FilesystemRunStore }
type call struct{ run *st.Run }
func (s *Server) get() (*st.Run, error) { return s.runs.LoadRunCtx() }
func (s *Server) wire() { s.runFor = s.get }
func (s *Server) h() { s.runs.Listed() }
func (s *Server) other() { list(); loadParent(); s.store.ObserveRun() }
func (s *Server) snap() { s.runs.Snapshot() }
func (s *Server) authorize() (call, bool) { s.runs.LoadRunCtx(); return call{}, true }
func (s *Server) handle() { s.authorize(); s.store.PeekRun(); s.runs.Resolve(nil); s.runs.Each(nil); s.runs.Named(nil) }
`)},
		{"pkg/cli/shapes.go", []byte(`package cli
import (
	. "github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/runview"
)
type Result[T any] struct{ v T }
type rs interface{ LoadRun() (*Run, error) }
func Async(s rs) <-chan *Run { s.LoadRun(); return nil }
func Loader(s rs) func() (*Run, error) { s.LoadRun(); return nil }
func Pick(s rs) Result[*Run] { s.LoadRun(); return Result[*Run]{} }
func Consumer(s rs) func(*Run) { s.LoadRun(); return nil }
func Visit(s rs, fn runview.Resolver) { s.LoadRun() }
func use(s rs) { Async(s); Loader(s); Pick(s); Consumer(s); Visit(s, nil) }
`)},
	}
	sw := sweepBareRunReads(t, files)
	got := map[string]int{}
	for site, n := range sw.sites {
		got[site.file+" "+site.function+" "+site.read] = n
	}
	want := map[string]int{
		"pkg/store/store.go (*FilesystemRunStore).newRunFromSpec LoadRun": 1,
		"pkg/store/store.go (*FilesystemRunStore).PeekRun LoadRun":        1,
		"pkg/store/store.go loadParent LoadRun":                           1,
		"pkg/store/store.go birth loadParent":                             1,
		"pkg/store/store.go Prepare LoadRun":                              1,
		"pkg/store/store.go Find LoadRun":                                 1,
		"pkg/store/store.go Open LoadRun":                                 1,
		"pkg/store/observe_run.go ObserveRun LoadRun":                     1,
		"pkg/runview/runs.go (*Service).LoadRunCtx LoadRun":               1,
		"pkg/runview/runs.go (*Service).Snapshot LoadRun":                 1,
		"pkg/runview/runs.go (*Service).list LoadRunCtx":                  1,
		"pkg/runview/runs.go (*Service).Listed list":                      1,
		"pkg/runview/runs.go (*Service).Resolve LoadRun":                  1,
		"pkg/runview/runs.go (*Service).Each LoadRun":                     1,
		"pkg/runview/runs.go (*Service).Named LoadRun":                    1,
		"pkg/runner/outcome.go (*Runner).settle Prepare":                  1,
		"pkg/runner/outcome.go (*Runner).loop settle":                     1,
		"pkg/server/h.go (*Server).get LoadRunCtx":                        1,
		"pkg/server/h.go (*Server).wire get":                              1,
		"pkg/server/h.go (*Server).h Listed":                              1,
		"pkg/server/h.go (*Server).authorize LoadRunCtx":                  1,
		"pkg/server/h.go (*Server).handle authorize":                      1,
		"pkg/server/h.go (*Server).handle PeekRun":                        1,
		"pkg/server/h.go (*Server).handle Resolve":                        1,
		"pkg/server/h.go (*Server).handle Each":                           1,
		"pkg/cli/shapes.go Async LoadRun":                                 1,
		"pkg/cli/shapes.go Loader LoadRun":                                1,
		"pkg/cli/shapes.go Pick LoadRun":                                  1,
		"pkg/cli/shapes.go Consumer LoadRun":                              1,
		"pkg/cli/shapes.go Visit LoadRun":                                 1,
		"pkg/cli/shapes.go use Async":                                     1,
		"pkg/cli/shapes.go use Loader":                                    1,
		"pkg/cli/shapes.go use Pick":                                      1,
		"pkg/cli/shapes.go use Visit":                                     1,
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("sites %v, want %v", got, want)
	}
	relays := map[string]string{}
	for name, origin := range sw.relays {
		relays[name.ident+"@"+name.dir] = origin
	}
	wantRelays := map[string]string{
		"loadParent@pkg/store": "pkg/store/store.go loadParent",
		"PeekRun@":             "pkg/store/store.go (*FilesystemRunStore).PeekRun",
		"Prepare@":             "pkg/store/store.go Prepare",
		"LoadRunCtx@":          "pkg/runview/runs.go (*Service).LoadRunCtx",
		"list@pkg/runview":     "pkg/runview/runs.go (*Service).list",
		"Listed@":              "pkg/runview/runs.go (*Service).Listed",
		"Resolve@":             "pkg/runview/runs.go (*Service).Resolve",
		"Each@":                "pkg/runview/runs.go (*Service).Each",
		"settle@pkg/runner":    "pkg/runner/outcome.go (*Runner).settle",
		"get@pkg/server":       "pkg/server/h.go (*Server).get",
		"authorize@pkg/server": "pkg/server/h.go (*Server).authorize",
		"Async@":               "pkg/cli/shapes.go Async",
		"Loader@":              "pkg/cli/shapes.go Loader",
		"Pick@":                "pkg/cli/shapes.go Pick",
		"Visit@":               "pkg/cli/shapes.go Visit",
	}
	if fmt.Sprint(relays) != fmt.Sprint(wantRelays) {
		t.Errorf("relays %v, want %v", relays, wantRelays)
	}
}

// TestBareRunReadCensusRefusesAMisleadingLine pins the census parser: a
// reason must open with a tag its site may carry, so a new read cannot be
// filed as the door, a store internal or test support from anywhere.
func TestBareRunReadCensusRefusesAMisleadingLine(t *testing.T) {
	t.Parallel()
	isRead := func(read string) bool { _, ok := bareRunReads[read]; return ok }
	for _, line := range []string{
		"pkg/runview/x.go\tf\tLoadRun\t1\tP5e: a reader\n",
		"pkg/store/x.go\t(*FilesystemRunStore).LoadAttempt\tLoadRun\t1\tstore: a read\n",
		"pkg/store/mongo/x.go\t(*Store).GetIRBlob\tLoadRun\t1\tstore: a read\n",
		"pkg/store/x.go\tnewRunFromSpec\tLoadRun\t1\tstore: a read\n",
		"pkg/store/value_format.go\tLoadRunWithValueFormat\tLoadRun\t1\tstore: a read\n",
		"pkg/store/birth_policy.go\tloadBirthParent\tLoadRun\t1\tbirth: a read\n",
	} {
		if _, err := parseBareRunReadCensus("census", []byte("# comment\n\n"+line), isRead); err != nil {
			t.Errorf("a well-formed line is refused: %v", err)
		}
	}
	ok := "pkg/runview/x.go\tf\tLoadRun\t1\tP5e: a reader\n"
	for name, line := range map[string]string{
		"door outside the door":             "pkg/runview/x.go\tf\tLoadRun\t1\tdoor: a read\n",
		"store outside the store":           "pkg/runview/x.go\tf\tLoadRun\t1\tstore: a read\n",
		"store in test support":             "pkg/store/storetest/x.go\tf\tLoadRun\t1\tstore: a read\n",
		"store on an exported function":     "pkg/store/human_wait.go\tHasBlockingHumanWait\tLoadRun\t1\tstore: a read\n",
		"store on another type's method":    "pkg/store/x.go\t(*Coordinator).f\tLoadRun\t1\tstore: a read\n",
		"store on the other package's type": "pkg/store/mongo/x.go\t(*FilesystemRunStore).f\tLoadRun\t1\tstore: a read\n",
		"store outside any function":        "pkg/store/x.go\t-\tLoadRun\t1\tstore: a read\n",
		"test outside test code":            "pkg/runview/x.go\tf\tLoadRun\t1\ttest: a read\n",
		"birth outside the birth port":      "pkg/store/run_create.go\tResolveBirth\tLoadRun\t1\tbirth: a read\n",
		"unknown tag":                       "pkg/runview/x.go\tf\tLoadRun\t1\tP9: a read\n",
		"untagged reason":                   "pkg/runview/x.go\tf\tLoadRun\t1\ta reader\n",
		"empty reason":                      "pkg/runview/x.go\tf\tLoadRun\t1\tP5e: \n",
		"unknown read":                      "pkg/runview/x.go\tf\tLoadRunGitMeta\t1\tP5e: a reader\n",
		"zero count":                        "pkg/runview/x.go\tf\tLoadRun\t0\tP5e: a reader\n",
		"missing field":                     "pkg/runview/x.go\tf\tLoadRun\tP5e: a reader\n",
		"duplicate site":                    ok + ok,
	} {
		if _, err := parseBareRunReadCensus("census", []byte(line), isRead); err == nil {
			t.Errorf("%s: the census parser accepts %q", name, line)
		}
	}
}
