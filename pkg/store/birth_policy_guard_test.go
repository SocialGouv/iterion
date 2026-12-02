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

// TestEveryBirthPathConsultsThePolicy is the creation boundary's guard
// (ADR-181 D5a). It parses every non-test Go file of the module, of every
// build tag, finds each creation path and refuses one missing from
// birthPaths, an entry that names no declaration, and a path whose bodies do
// not make their recorded calls down to a policy consult. It reads syntax: a
// consult behind a condition counts.
func TestEveryBirthPathConsultsThePolicy(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root %s: %v", root, err)
	}
	if problems := checkBirthPaths(t, root, birthPaths); len(problems) > 0 {
		t.Errorf("birth inventory (birthPaths) and the tree disagree:\n  %s", strings.Join(problems, "\n  "))
	}
}

// TestBirthPathGuardBites runs the guard over a fixture tree: a creation
// path that never reaches a consult, one the inventory misses and an entry
// that names nothing are each reported.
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
`
	if err := os.MkdirAll(filepath.Join(root, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "x", "x.go"), []byte(src), 0o644); err != nil {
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
	got := checkBirthPaths(t, root, inventory)
	for _, want := range []string{
		"x/x.go S.write does not call RequireLegacyBirth",
		"x/x.go S.CreateChildRun is a creation path missing from the inventory",
		"x/x.go S.Publish is a creation path missing from the inventory",
		"x/x.go S.Gone names no declaration",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("guard missed %q; reported %q", want, got)
		}
	}
	for _, unwanted := range []string{"S.CreateRun ", "S.create ", "Publish2", "CreateQueuedRun"} {
		for _, p := range got {
			if strings.Contains(p+" ", unwanted) {
				t.Errorf("guard reported %q", p)
			}
		}
	}
}

// checkBirthPaths reports where inventory and the tree under root disagree.
func checkBirthPaths(t *testing.T, root string, inventory map[string]birthHop) []string {
	t.Helper()
	decls := map[string]*ast.FuncDecl{}
	creations := map[string]bool{}
	files := map[string]bool{}
	for key := range inventory {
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
// method declares none.
func mentionsBirthCreation(src []byte) bool {
	for name := range birthCreationNames {
		if bytes.Contains(src, []byte(") "+name+"(")) || bytes.Contains(src, []byte("func "+name+"(")) {
			return true
		}
	}
	return false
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
