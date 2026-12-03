package store

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// birthHop is one step of a creation path toward the birth policy: the call
// the declaration's body makes, and the inventory entry that call lands in.
// An empty next ends the path: call is then a policy consult, or, for a
// decorator, the creation method of the store it wraps, which the inventory
// holds on its own.
type birthHop struct {
	call      string
	next      string
	decorates bool
}

// birthPolicyConsults are the calls that read the birth policy inside the
// birth (ADR-181 D2).
var birthPolicyConsults = map[string]bool{"ResolveBirth": true, "RequireLegacyBirth": true, "BirthPolicyOf": true}

// birthCreationNames name the declarations that birth a run: a method or
// function so named, outside tests, is a creation path. Publish counts when
// one of its parameters is a RunCreateSpec.
var birthCreationNames = map[string]bool{"CreateRun": true, "CreateChildRun": true, "CreateQueuedRun": true, "CreateRunWithValueFormat": true, "SaveRun": true, "SaveParkedLaunchRun": true, "Publish": true}

const (
	fsCreate      = "pkg/store/run_create_fs.go FilesystemRunStore.CreateRunWithValueFormat"
	fsNewRun      = "pkg/store/run_create_fs.go FilesystemRunStore.newRunFromSpec"
	fsWriteLocked = "pkg/store/store_run.go FilesystemRunStore.writeRunLockedContext"
	fsWriteTail   = "pkg/store/store_run.go FilesystemRunStore.writeRunLockedWithNextEpoch"
	mongoCreate   = "pkg/store/mongo/run_create.go Store.CreateRunWithValueFormat"
	mongoSave     = "pkg/store/mongo/runs.go Store.saveRun"
)

// birthPaths is the committed birth inventory (ADR-181 D5a): every creation
// path of the module, and every step between one and the birth policy,
// keyed "<file> <Receiver.>Name". TestEveryBirthPathConsultsThePolicy holds
// it to the tree both ways.
var birthPaths = map[string]birthHop{
	"pkg/store/store_run.go FilesystemRunStore.CreateRun":       {call: "CreateRunWithValueFormat", next: fsCreate},
	"pkg/store/store_run.go FilesystemRunStore.CreateChildRun":  {call: "CreateRunWithValueFormat", next: fsCreate},
	"pkg/store/store_run.go FilesystemRunStore.CreateQueuedRun": {call: "CreateRunWithValueFormat", next: fsCreate},
	fsCreate: {call: "newRunFromSpec", next: fsNewRun},
	fsNewRun: {call: "ResolveBirth"},
	"pkg/store/run_birth_fs.go filesystemRunBirth.Publish": {call: "newRunFromSpec", next: fsNewRun},
	"pkg/store/store_run.go FilesystemRunStore.SaveRun":    {call: "writeRunLockedContext", next: fsWriteLocked},
	fsWriteLocked: {call: "writeRunLockedWithNextEpoch", next: fsWriteTail},
	fsWriteTail:   {call: "RequireLegacyBirth"},
	"pkg/store/run_create.go CreateRunWithValueFormat": {call: "RequireLegacyBirth"},
	"pkg/store/mongo/runs.go Store.CreateRun":          {call: "CreateRunWithValueFormat", next: mongoCreate},
	"pkg/store/mongo/runs.go Store.CreateChildRun":     {call: "CreateRunWithValueFormat", next: mongoCreate},
	mongoCreate: {call: "ResolveBirth"},
	"pkg/store/mongo/run_birth.go runBirth.Publish":                   {call: "CreateRunWithValueFormat", next: mongoCreate},
	"pkg/store/mongo/runs.go Store.SaveRun":                           {call: "saveRun", next: mongoSave},
	mongoSave:                                                         {call: "RequireLegacyBirth"},
	"pkg/store/mongo/capacity_transit.go Store.SaveParkedLaunchRun":   {call: "saveRun", next: mongoSave},
	"pkg/dispatcher/heartbeat_store.go heartbeatStore.CreateChildRun": {call: "CreateChildRun", decorates: true},
}

// birthPrimitiveExempt names the declarations that write a run document
// through a birth primitive (birthPrimitive) and birth no run, each with
// why. Every other declaration holding a primitive is in birthPaths.
var birthPrimitiveExempt = map[string]string{
	"pkg/store/store_run.go FilesystemRunStore.writeRunNewContext": "the exclusive-create primitive itself: its callers are creation paths",
	"pkg/store/mongo/value_records.go Store.withValueRecordWrite":  "a placeholder inserted and deleted in one transaction: no run is born",
	"pkg/store/mongo/value_delete.go Store.beginValueDeletion":     "the tombstone of a run with no document: it records a deletion, no live run",
}

// TestEveryBirthPathConsultsThePolicy is the creation boundary's guard
// (ADR-181 D5a). It parses every non-test Go file of the module, of every
// build tag, and finds each creation path: a declaration named as one
// (birthCreationNames), or one whose body writes a run document through a
// birth primitive (birthPrimitive). It refuses a creation path missing from
// birthPaths (birthPrimitiveExempt excepted), an entry of either table that
// names no declaration, an exemption that holds no primitive, and a path
// whose bodies do not make their recorded calls down to a policy consult. It
// reads syntax: a consult behind a condition counts, and a run document
// written through a path held in a variable, an upsert option or insert
// model built in another declaration, or a helper the primitives do not
// name, escapes it.
func TestEveryBirthPathConsultsThePolicy(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root %s: %v", root, err)
	}
	if problems := checkBirthPaths(t, root, birthPaths, birthPrimitiveExempt); len(problems) > 0 {
		t.Errorf("birth inventory (birthPaths) and the tree disagree:\n  %s", strings.Join(problems, "\n  "))
	}
}

// TestBirthPathGuardBites runs the guard over a fixture tree: a creation
// path that never reaches a consult, one the inventory misses, a declaration
// under another name that writes a run document through each birth
// primitive (a staged run directory published whole in a file that names no
// other primitive, an upsert option and models held in variables included),
// an entry that names nothing and an exemption that holds no primitive are
// each reported; a read of the run document, a rename that moves it or its
// directory away, a file written under the run directory, an update without
// upsert, an upsert on another collection and an exempt primitive are not.
func TestBirthPathGuardBites(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := `package x

type S struct{}
type Spec struct{}
type RunCreateSpec struct{}

func (s *S) CreateRun() { s.create() }
func (s *S) create()    { ResolveBirth() }
func (s *S) SaveRun()   { s.write() }
func (s *S) write()     {}
func (s *S) CreateChildRun() {}
func (s *S) Publish(RunCreateSpec) { s.create() }
func (s *S) Publish2(Spec) {}
func ResolveBirth() {}

func (s *S) Import()      { s.writeRunNewContext(nil, nil) }
func (s *S) Stage()       { WriteFileAtomicNew(filepath.Join(s.stage, "run.json"), nil, 0) }
func (s *S) Rewrite()     { writeFileAtomic(s.runJSONPath("r"), nil, 0) }
func (s *S) Insert()      { s.runs.InsertOne(nil, nil) }
func (s *S) Upsert()      { s.primaryRuns().UpdateOne(nil, nil, nil, options.UpdateOne().SetUpsert(true)) }
func (s *S) Placeholder() { s.runs.InsertOne(nil, nil) }
func (s *S) Read()        { os.ReadFile(s.runJSONPath("r")) }
func (s *S) Touch()       { s.runs.UpdateOne(nil, nil, nil) }
func (s *S) Turns()       { s.runTurns.ReplaceOne(nil, nil, nil, options.Replace().SetUpsert(true)) }
func (s *S) Stale()       {}
func (s *S) Restore()     { os.Rename(s.tmp, s.runJSONPath("r")) }
func (s *S) Linked()      { os.Link(s.tmp, filepath.Join(s.stage, "run.json")) }
func (s *S) Pointed()     { os.Symlink(s.tmp, s.runJSONPath("r")) }
func (s *S) Archive()     { os.Rename(s.runJSONPath("r"), s.backup) }
func (s *S) Evict()       { os.Rename(s.runDir("r"), s.trash) }
func (s *S) Scratch()     { WriteFileAtomic(filepath.Join(s.runDir("r"), "scratch.json"), nil, 0) }
func (s *S) Opts() {
	o := options.UpdateOne().SetUpsert(true)
	s.runs.UpdateOne(nil, nil, nil, o)
}
func (s *S) Bulk() {
	models := []mongo.WriteModel{mongo.NewReplaceOneModel().SetUpsert(true)}
	s.runs.BulkWrite(nil, models)
}
func (s *S) BulkInsert() {
	models := []mongo.WriteModel{mongo.NewInsertOneModel()}
	s.runs.BulkWrite(nil, models)
}
`
	if err := os.MkdirAll(filepath.Join(root, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "x", "x.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "x", "adopt.go"), []byte("package x\n\nfunc (s *S) Adopt() { RenameNoReplace(s.stage, s.runDir(\"r\")) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "x", "x_test.go"), []byte("package x\n\nfunc (s *S) CreateQueuedRun() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inventory := map[string]birthHop{
		"x/x.go S.CreateRun": {call: "create", next: "x/x.go S.create"},
		"x/x.go S.create":    {call: "ResolveBirth"},
		"x/x.go S.SaveRun":   {call: "write", next: "x/x.go S.write"},
		"x/x.go S.write":     {call: "RequireLegacyBirth"},
		"x/x.go S.Gone":      {call: "ResolveBirth"},
	}
	exempt := map[string]string{
		"x/x.go S.Placeholder": "inserted and deleted in one transaction",
		"x/x.go S.Stale":       "holds no primitive",
		"x/x.go S.Vanished":    "names nothing",
	}
	got := checkBirthPaths(t, root, inventory, exempt)
	for _, want := range []string{
		"x/x.go S.write does not call RequireLegacyBirth",
		"x/x.go S.CreateChildRun is a creation path missing from the inventory",
		"x/x.go S.Publish is a creation path missing from the inventory",
		"x/x.go S.Import is a creation path missing from the inventory",
		"x/x.go S.Stage is a creation path missing from the inventory",
		"x/x.go S.Rewrite is a creation path missing from the inventory",
		"x/x.go S.Insert is a creation path missing from the inventory",
		"x/x.go S.Upsert is a creation path missing from the inventory",
		"x/adopt.go S.Adopt is a creation path missing from the inventory",
		"x/x.go S.Restore is a creation path missing from the inventory",
		"x/x.go S.Linked is a creation path missing from the inventory",
		"x/x.go S.Pointed is a creation path missing from the inventory",
		"x/x.go S.Opts is a creation path missing from the inventory",
		"x/x.go S.Bulk is a creation path missing from the inventory",
		"x/x.go S.BulkInsert is a creation path missing from the inventory",
		"x/x.go S.Gone names no declaration",
		"x/x.go S.Stale is exempt and holds no birth primitive",
		"x/x.go S.Vanished is exempt and names no declaration",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("guard missed %q; reported %q", want, got)
		}
	}
	for _, unwanted := range []string{"S.CreateRun ", "S.create ", "Publish2", "CreateQueuedRun", "S.Placeholder ", "S.Read ", "S.Touch ", "S.Turns ", "S.Archive ", "S.Evict ", "S.Scratch "} {
		for _, p := range got {
			if strings.Contains(p+" ", unwanted) {
				t.Errorf("guard reported %q", p)
			}
		}
	}
}

// checkBirthPaths reports where inventory, exempt and the tree under root
// disagree.
func checkBirthPaths(t *testing.T, root string, inventory map[string]birthHop, exempt map[string]string) []string {
	t.Helper()
	decls := map[string]*ast.FuncDecl{}
	creations := map[string]bool{}
	primitives := map[string]bool{}
	files := map[string]bool{}
	for key := range inventory {
		file, _, _ := strings.Cut(key, " ")
		files[file] = true
	}
	for key := range exempt {
		file, _, _ := strings.Cut(key, " ")
		files[file] = true
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !files[rel] && !mentionsBirthCreation(src) {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			key := rel + " " + funcDeclName(fd)
			decls[key] = fd
			if birthCreationNames[fd.Name.Name] && (fd.Name.Name != "Publish" || takesRunCreateSpec(fd)) {
				creations[key] = true
			}
			if holdsBirthPrimitive(fd.Body) {
				primitives[key] = true
				if _, ok := exempt[key]; !ok {
					creations[key] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var problems []string
	for key := range creations {
		if _, ok := inventory[key]; !ok {
			problems = append(problems, key+" is a creation path missing from the inventory")
		}
	}
	for key := range exempt {
		switch {
		case decls[key] == nil:
			problems = append(problems, key+" is exempt and names no declaration")
		case !primitives[key]:
			problems = append(problems, key+" is exempt and holds no birth primitive")
		}
	}
	for key, hop := range inventory {
		fd, ok := decls[key]
		if !ok {
			problems = append(problems, key+" names no declaration")
			continue
		}
		if !callsName(fd.Body, hop.call) {
			problems = append(problems, fmt.Sprintf("%s does not call %s", key, hop.call))
		}
		switch {
		case hop.next != "":
			if _, ok := inventory[hop.next]; !ok {
				problems = append(problems, fmt.Sprintf("%s steps to %s, which the inventory does not hold", key, hop.next))
			}
		case hop.decorates:
			if !birthCreationNames[hop.call] {
				problems = append(problems, fmt.Sprintf("%s decorates through %s, which is no creation method", key, hop.call))
			}
		case !birthPolicyConsults[hop.call]:
			problems = append(problems, fmt.Sprintf("%s ends its path at %s, which does not consult the birth policy", key, hop.call))
		}
		seen := map[string]bool{key: true}
		for next := hop.next; next != ""; next = inventory[next].next {
			if seen[next] {
				problems = append(problems, key+" steps into a cycle at "+next)
				break
			}
			seen[next] = true
		}
	}
	slices.Sort(problems)
	return problems
}

// mentionsBirthCreation is a cheap prefilter: a file that names no creation
// method and no birth primitive declares no creation path.
func mentionsBirthCreation(src []byte) bool {
	for name := range birthCreationNames {
		if bytes.Contains(src, []byte(") "+name+"(")) || bytes.Contains(src, []byte("func "+name+"(")) {
			return true
		}
	}
	for _, word := range []string{"writeRunNewContext", "runJSONPath", `"run.json"`, "runDir(", "InsertOne", "InsertMany", "SetUpsert"} {
		if bytes.Contains(src, []byte(word)) {
			return true
		}
	}
	return false
}

// runDocumentWrites are the file writes that, given the run document's path,
// create or replace it.
var runDocumentWrites = map[string]bool{"WriteFileAtomicNew": true, "writeFileAtomic": true, "WriteFileAtomic": true, "WriteFile": true, "OpenFile": true, "Create": true}

// runDocumentMoves are the calls that make their second argument, the
// destination, out of an existing path: given the run document or the run
// directory as destination, they create or replace it.
var runDocumentMoves = map[string]bool{"Rename": true, "RenameNoReplace": true, "Link": true, "Symlink": true}

// runsCollectionInserts and runsCollectionUpserts are the writes on the runs
// collection that can create a run document: an insert always, the others
// in a declaration that builds an upsert option, and BulkWrite also in one
// that builds an insert model.
var (
	runsCollectionInserts = map[string]bool{"InsertOne": true, "InsertMany": true}
	runsCollectionUpserts = map[string]bool{"UpdateOne": true, "UpdateMany": true, "ReplaceOne": true, "FindOneAndUpdate": true, "FindOneAndReplace": true, "BulkWrite": true}
)

// holdsBirthPrimitive reports whether body calls a birth primitive
// (birthPrimitive).
func holdsBirthPrimitive(body *ast.BlockStmt) bool {
	upserts, inserts := callsName(body, "SetUpsert"), callsName(body, "NewInsertOneModel")
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && !found {
			found = birthPrimitive(call, upserts, inserts)
		}
		return !found
	})
	return found
}

// birthPrimitive reports whether call writes a run document in a way that
// can birth one: the filesystem's exclusive create (writeRunNewContext), a
// file write whose arguments name the run document (a runJSONPath call or a
// "run.json" literal), a move whose destination names it or is a runDir call
// (a staged run directory published whole), an insert into the runs
// collection, or a write on it in a declaration that builds an upsert option
// (upserts) or, for BulkWrite, an insert model (inserts). The runs collection
// is any receiver that mentions runs or primaryRuns (s.runs, a clone of it, a
// local named runs).
func birthPrimitive(call *ast.CallExpr, upserts, inserts bool) bool {
	name := calleeName(call)
	switch {
	case name == "writeRunNewContext":
		return true
	case runDocumentWrites[name]:
		return slices.ContainsFunc(call.Args, namesRunDocument)
	case runDocumentMoves[name]:
		return len(call.Args) == 2 && (namesRunDocument(call.Args[1]) || isCallTo(call.Args[1], "runDir"))
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || !mentionsRunsCollection(sel.X) {
		return false
	}
	if runsCollectionInserts[name] {
		return true
	}
	return runsCollectionUpserts[name] && (upserts || name == "BulkWrite" && inserts)
}

// isCallTo reports whether expr is itself a call to a function or method
// named name.
func isCallTo(expr ast.Expr, name string) bool {
	call, ok := expr.(*ast.CallExpr)
	return ok && calleeName(call) == name
}

// calleeName is the name a call invokes: the identifier or the selector.
func calleeName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}

// namesRunDocument reports whether expr names the run document's path: it
// calls runJSONPath or holds the literal "run.json".
func namesRunDocument(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.CallExpr:
			found = found || calleeName(v) == "runJSONPath"
		case *ast.BasicLit:
			found = found || v.Kind == token.STRING && v.Value == `"run.json"`
		}
		return !found
	})
	return found
}

// mentionsRunsCollection reports whether expr mentions an identifier named
// runs or primaryRuns.
func mentionsRunsCollection(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && (id.Name == "runs" || id.Name == "primaryRuns") {
			found = true
		}
		return !found
	})
	return found
}

// funcDeclName is "Receiver.Name" for a method and "Name" for a function.
func funcDeclName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	t := fd.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if idx, ok := t.(*ast.IndexExpr); ok {
		t = idx.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

// takesRunCreateSpec reports whether one of fd's parameters is a
// RunCreateSpec, local or qualified.
func takesRunCreateSpec(fd *ast.FuncDecl) bool {
	for _, p := range fd.Type.Params.List {
		switch v := p.Type.(type) {
		case *ast.Ident:
			if v.Name == "RunCreateSpec" {
				return true
			}
		case *ast.SelectorExpr:
			if v.Sel.Name == "RunCreateSpec" {
				return true
			}
		}
	}
	return false
}

// callsName reports whether body calls a function or method named name.
func callsName(body *ast.BlockStmt, name string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			found = fun.Name == name
		case *ast.SelectorExpr:
			found = fun.Sel.Name == name
		}
		return !found
	})
	return found
}
