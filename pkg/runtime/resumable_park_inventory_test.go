package runtime

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The park hook (WithOnResumablePark) is complete only while EVERY write of
// failed_resumable the engine makes fires it. This file inventories those
// writes from what defines them, not from a hand list of the engine's paths:
//
//   - R1: a store method that hands RunStatusFailedResumable to a write-shaped
//     position (a call argument, a document's value) — inventoried from the
//     source of both store twins — called from this package;
//   - R2: a call to setupFailureStatus, the classifier that decides a setup
//     failure is resumable: whoever classifies and records parks;
//   - R3: this package handing RunStatusFailedResumable as a value to a call
//     or a literal (a comparison, a case, a status set or a return is a read).
//
// Each R1 and R3 site must sit in a function that fires the hook itself. An
// R2 site may fire it through the helper that records the outcome. A new
// writer under another store method name, or a new call to one of them, is
// red until it fires the hook or is excepted with its reason.

const resumableStatusName = "RunStatusFailedResumable"

// resumableParkExceptions lists the inventoried store methods this package
// calls that cannot park a run: each names the status in a filter only. An
// entry that excuses nothing is an error, like a missing one.
var resumableParkExceptions = map[string]string{}

// resumableParkWriteAlone lists the one function that writes a park without
// firing the hook in its own body: the write a caller takes when it must
// announce the park (run_failed) before the hook runs. Every call to it is
// an R1 site, so each of its callers fires the hook itself. An entry that
// writes no park is an error.
var resumableParkWriteAlone = map[string]string{
	"Engine.writeResumablePark": "the park's write alone; its caller announces the park, then fires the hook",
}

// handsResumableStatus reports whether n evaluates to the status as a value
// handed to something: the identifier, or wrapped in a one-argument call
// such as string(…).
func handsResumableStatus(n ast.Node) bool {
	switch x := n.(type) {
	case *ast.Ident:
		return x.Name == resumableStatusName
	case *ast.SelectorExpr:
		return x.Sel != nil && x.Sel.Name == resumableStatusName
	case *ast.ParenExpr:
		return handsResumableStatus(x.X)
	case *ast.CallExpr:
		return len(x.Args) == 1 && handsResumableStatus(x.Args[0])
	}
	return false
}

func receiverTypeName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 || recv.List[0].Type == nil {
		return ""
	}
	t := recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if idx, ok := t.(*ast.IndexExpr); ok {
		t = idx.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// calleeName is the rightmost name of a call's callee: the method for a
// selector, the function for an identifier.
func calleeName(fun ast.Expr) string {
	switch x := fun.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

// storeWritersOfResumableStatus inventories, from the source of both store
// twins, every exported store method that hands the status to a call or to
// a document's value. A method on the status type itself, an unexported
// helper this package cannot call, a comparison, a case or a status set
// inventories nothing. The first value maps each writer to the site that
// made it one; the second, each directory to the writers it holds, so a
// twin the inventory stopped reading is seen.
func storeWritersOfResumableStatus(t *testing.T, fset *token.FileSet) (map[string]string, map[string]map[string]bool) {
	t.Helper()
	writers := map[string]string{}
	perDir := map[string]map[string]bool{}
	for _, dir := range []string{"../store", "../store/mongo"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		methods, found := 0, 0
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
			if err != nil {
				t.Fatalf("parse %s/%s: %v", dir, name, err)
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv == nil || fn.Body == nil || !fn.Name.IsExported() || receiverTypeName(fn.Recv) == "RunStatus" {
					continue
				}
				methods++
				site := ""
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.CallExpr:
						for _, arg := range x.Args {
							if site == "" && handsResumableStatus(arg) {
								site = fmt.Sprintf("%s: %s hands %s to %s", dir, fset.Position(x.Pos()), resumableStatusName, calleeName(x.Fun))
							}
						}
					case *ast.CompositeLit:
						for _, elt := range x.Elts {
							if kv, ok := elt.(*ast.KeyValueExpr); ok && site == "" && handsResumableStatus(kv.Value) {
								site = fmt.Sprintf("%s: %s sets a document field to %s", dir, fset.Position(kv.Pos()), resumableStatusName)
							}
						}
					}
					return true
				})
				if site != "" {
					found++
					writers[fn.Name.Name] = site
				}
			}
		}
		if methods == 0 || found == 0 {
			t.Fatalf("the inventory found %d store method(s), %d writer(s), under %s — it reads the wrong directory", methods, found, dir)
		}
		perDir[dir] = map[string]bool{}
		for name, site := range writers {
			if strings.HasPrefix(site, dir+": ") {
				perDir[dir][name] = true
			}
		}
	}
	// The inventory must find the writers this package is known to call;
	// empty, it would excuse every site.
	for _, known := range []string{"FailRunResumable", "FailOwnedToolApproval", "ParkResumePauseHandoff"} {
		if writers[known] == "" {
			t.Fatalf("the store inventory does not list %s, which this package calls to park a run — the inventory is broken", known)
		}
	}
	// Both twins are read: each holds a writer this package calls.
	for _, twin := range []struct{ dir, writer string }{{"../store", "FailRunResumable"}, {"../store/mongo", "FailOwnedToolApproval"}} {
		if !perDir[twin.dir][twin.writer] {
			t.Fatalf("the inventory reads no %s writer under %s — it stopped reading that store twin", twin.writer, twin.dir)
		}
	}
	return writers, perDir
}

// parkFunction is one function of this package: a declaration, or a literal
// by its position. direct says it fires the hook from its own body.
type parkFunction struct {
	name   string
	direct bool
	calls  []string
}

// firesAndCalls reports whether a body fires the hook from its own code,
// outside any function literal it contains, and the names it calls.
func firesAndCalls(body *ast.BlockStmt) (bool, []string) {
	direct, called := false, []string{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			callee := calleeName(x.Fun)
			called = append(called, callee)
			if callee == "resumablePark" || callee == "onResumablePark" {
				direct = true
			}
		}
		return true
	})
	return direct, called
}

// auditResumableParks walks this package's non-test files and returns every
// site that writes, or can write, the status from a function that does not
// fire the hook.
func auditResumableParks(t *testing.T, fset *token.FileSet, writers map[string]string) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the package directory: %v", err)
	}
	var files []*ast.File
	functions := map[string]*parkFunction{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, file)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ref := &parkFunction{name: fn.Name.Name}
			if fn.Recv != nil {
				ref.name = receiverTypeName(fn.Recv) + "." + fn.Name.Name
			}
			ref.direct, ref.calls = firesAndCalls(fn.Body)
			functions[ref.name] = ref
		}
	}
	// A call names a method by its name alone: index the functions so.
	byCallee := map[string][]*parkFunction{}
	for _, ref := range functions {
		name := ref.name
		if dot := strings.LastIndex(ref.name, "."); dot >= 0 && ref.name != "Engine.writeResumablePark" {
			name = ref.name[dot+1:]
		}
		byCallee[name] = append(byCallee[name], ref)
	}
	for name := range resumableParkWriteAlone {
		if dot := strings.LastIndex(name, "."); dot >= 0 {
			if short := name[dot+1:]; byCallee[short] == nil {
				byCallee[short] = byCallee[name]
			}
		}
	}
	// A function that classifies a setup failure may record it through a
	// helper: for R2 sites only, firing is read through the package's calls.
	through := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for _, ref := range functions {
			if ref.direct || through[ref.name] {
				continue
			}
			for _, callee := range ref.calls {
				fires := false
				for _, other := range byCallee[callee] {
					if other.direct || through[other.name] {
						fires = true
					}
				}
				if fires {
					through[ref.name], changed = true, true
					break
				}
			}
		}
	}
	// A write alone is a park writer to every caller of it.
	writeAlone := map[string]bool{}
	for name := range resumableParkWriteAlone {
		if dot := strings.LastIndex(name, "."); dot >= 0 {
			writeAlone[name[dot+1:]] = true
		}
	}

	var violations []string
	seen := map[string]int{}
	excepted := map[string]bool{}
	exemptSeen := map[string]bool{}
	var walk func(fn *parkFunction, body *ast.BlockStmt)
	walk = func(fn *parkFunction, body *ast.BlockStmt) {
		// reads holds the positions of the status when it is read, not
		// handed on. A parent is visited before its children, so a parent
		// that only reads marks them first.
		reads := map[token.Pos]bool{}
		markReads := func(n ast.Node) {
			ast.Inspect(n, func(sub ast.Node) bool {
				switch x := sub.(type) {
				case *ast.Ident:
					if x.Name == resumableStatusName {
						reads[x.Pos()] = true
					}
				case *ast.SelectorExpr:
					if x.Sel != nil && x.Sel.Name == resumableStatusName {
						reads[x.Sel.Pos()] = true
					}
				}
				return true
			})
		}
		require := func(site ast.Node, what string, direct bool) {
			seen[what]++
			if resumableParkWriteAlone[fn.name] != "" {
				// Written alone: its callers are held to the hook by their
				// own call to it.
				if what == "parks through the store's FailRunResumable" {
					exemptSeen[fn.name] = true
				}
				return
			}
			if fn.direct || (!direct && through[fn.name]) {
				return
			}
			violations = append(violations, fmt.Sprintf("%s: %s %s and does not fire the park hook — call resumablePark after the write, with the code written and the error returned", fset.Position(site.Pos()), fn.name, what))
		}
		ast.Inspect(body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				pos := fset.Position(x.Pos())
				literal := &parkFunction{name: fmt.Sprintf("a function literal at %s", pos)}
				literal.direct, _ = firesAndCalls(x.Body)
				// A literal fires from its own code or not at all: nothing
				// calls a helper in its name.
				walk(literal, x.Body)
				return false
			case *ast.CallExpr:
				callee := calleeName(x.Fun)
				if callee == "resumablePark" || callee == "onResumablePark" {
					return true
				}
				if writers[callee] != "" || writeAlone[callee] {
					if resumableParkExceptions[callee] != "" {
						excepted[callee] = true
					} else {
						require(x, "parks through the store's "+callee, true)
					}
				}
				if callee == "setupFailureStatus" {
					require(x, "classifies a failure with "+callee, false)
				}
				for _, arg := range x.Args {
					if handsResumableStatus(arg) {
						require(x, "hands "+resumableStatusName+" to "+callee, true)
					}
				}
			case *ast.ReturnStmt:
				for _, res := range x.Results {
					if handsResumableStatus(res) {
						markReads(res)
					}
				}
			case *ast.BinaryExpr:
				if x.Op == token.EQL || x.Op == token.NEQ {
					markReads(x.X)
					markReads(x.Y)
				}
			case *ast.CaseClause:
				for _, e := range x.List {
					markReads(e)
				}
			case *ast.CompositeLit:
				if _, isSet := x.Type.(*ast.ArrayType); isSet {
					for _, elt := range x.Elts {
						markReads(elt)
					}
				}
			case *ast.Ident:
				if x.Name == resumableStatusName && !reads[x.Pos()] {
					require(x, "takes "+resumableStatusName+" as a value", true)
				}
			case *ast.SelectorExpr:
				if x.Sel != nil && x.Sel.Name == resumableStatusName && !reads[x.Sel.Pos()] {
					require(x, "takes "+resumableStatusName+" as a value", true)
				}
			}
			return true
		})
	}
	for _, ref := range functions {
		if body := functionBody(files, ref.name); body != nil {
			walk(ref, body)
		}
	}
	// The audit must see the sites it exists for.
	for what, want := range map[string]int{"FailRunResumable": 1, "FailOwnedToolApproval": 1, "ParkResumePauseHandoff": 1, "writeResumablePark": 2} {
		if seen["parks through the store's "+what] != want {
			t.Errorf("the audit saw %d site(s) parking through %s, want %d — it no longer reads this package", seen["parks through the store's "+what], what, want)
		}
	}
	for name := range resumableParkExceptions {
		if !excepted[name] {
			t.Errorf("resumableParkExceptions excuses %s, which this package does not call or which parks — drop the entry", name)
		}
	}
	for name := range resumableParkWriteAlone {
		if !exemptSeen[name] {
			t.Errorf("resumableParkWriteAlone exempts %s, which writes no park through FailRunResumable — drop the entry", name)
		}
	}
	sort.Strings(violations)
	return violations
}

// functionBody answers the body of the named function declaration. A name
// shared by two receivers answers the first: the audit reads each body
// anyway, under the same name.
func functionBody(files []*ast.File, name string) *ast.BlockStmt {
	for _, file := range files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				declName := fn.Name.Name
				if fn.Recv != nil {
					declName = receiverTypeName(fn.Recv) + "." + fn.Name.Name
				}
				if declName == name {
					return fn.Body
				}
			}
		}
	}
	return nil
}

// Every write of failed_resumable the engine makes fires the park hook.
// Red on a writer that skips it, under a store method already inventoried
// or under a new one, and on an inventory that no longer reads the stores.
func TestEveryEngineParkFiresTheHook(t *testing.T) {
	fset := token.NewFileSet()
	writers, _ := storeWritersOfResumableStatus(t, fset)
	for _, violation := range auditResumableParks(t, fset, writers) {
		t.Error(violation)
	}
	if t.Failed() {
		names := make([]string, 0, len(writers))
		for name := range writers {
			names = append(names, name)
		}
		sort.Strings(names)
		t.Logf("store methods that can park a run: %s", strings.Join(names, ", "))
	}
}

// The inventory is read from the source: each listed method is listed for a
// site that names the status, and a method on the status type is not a
// store writer.
func TestStoreWritersOfResumableStatus_AreReadFromTheSource(t *testing.T) {
	fset := token.NewFileSet()
	writers, _ := storeWritersOfResumableStatus(t, fset)
	for name, site := range writers {
		if !strings.Contains(site, resumableStatusName) || (!strings.Contains(site, " hands ") && !strings.Contains(site, " sets a document field ")) {
			t.Errorf("%s is inventoried at %q, want a site that names the status it hands or sets", name, site)
		}
	}
	if _, ok := writers["CanAutoResume"]; ok {
		t.Error("CanAutoResume, a method on RunStatus, is inventoried as a store writer")
	}
}
