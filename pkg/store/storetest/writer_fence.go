package storetest

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// FenceFunc is the protocol capability fence: the one function that refuses a
// run whose data binding claims a protocol the binary cannot store.
const FenceFunc = "RequireRunDataStorage"

// readerVerbs are the leading words of a store method that only observes run
// data. Every other run-scoped method of a store interface is a mutator.
var readerVerbs = []string{
	"Check", "Count", "Get", "Latest", "List", "Load", "Observe", "Open",
	"Presign", "Read", "Resolve", "Scan", "Verify",
}

// readerNames are run-scoped observers whose name does not start with a verb.
var readerNames = map[string]bool{
	"PIDFilePath":               true,
	"QueuedInboxVersion":        true,
	"QueuedInboxVersionContext": true,
	"RunLogSize":                true,
}

// Impl names a concrete store type: the directory of its package and the
// receiver type name.
type Impl struct {
	Dir      string
	Receiver string
}

// WriterFenceExempt are the mutators that write no data of the run they name.
// An entry that is no longer a derived mutator fails as stale; reaching the
// fence does not (ReserveCredSlot reads other runs' documents).
var WriterFenceExempt = map[string]string{
	"AddSpend":           "writes the daily spend ledger keyed by date; the run ID is an attribution key, the run is not read or written",
	"BeginRunBirth":      "reserves a new birth outside the run; the reservation's Publish checks the RunCreateSpec protocol before publishing (TestWriterFenceBirthPublication)",
	"LockRun":            "takes the advisory run lock, a coordination record that carries no run data",
	"ReassertCredSlot":   "writes the credential-slot ledger keyed by fingerprint; the run is a holder name in that row",
	"ReserveCredSlot":    "writes the credential-slot ledger keyed by fingerprint; the run is a holder name in that row",
	"ReleaseCredSlot":    "writes the credential-slot ledger keyed by fingerprint; the run is a holder name in that row",
	"RecordRetryFailure": "writes the retry circuit keyed by its circuit key; the run ID is an attribution label",
}

// WriterFenceMongoGaps are Mongo mutators that update the run document under
// a filter that never reads the data protocol, so a run whose binding claims
// protocol 1 is written. Each entry must stay true (the method still does not
// reach the fence) and is removed with the fix; the runtime twin reports what
// they write.
var WriterFenceMongoGaps = map[string]string{
	"ClaimToolApprovalResume":  "status/version/claim CAS on the run document without a data-header read",
	"GrantOwnedToolPermission": "permission_grants $set on the run document without a data-header read",
	"SpendToolApproval":        "spent_tool_approvals $addToSet on the run document without a data-header read",
}

// WriterFenceNotRunScoped are the methods NotRunScopedMethods answers: the
// exported non-observer methods of the pkg/store interfaces that
// FilesystemRunStore or mongo.Store declare and that name no run, so the
// derivation cannot tell whether they write run data. Each entry says what
// the method touches. A method missing here fails the writer-fence test, and
// an entry NotRunScopedMethods no longer answers fails as stale. The entries
// that write a protocol-1 run today are recorded per store beside their
// runtime twin (fsWriterFenceCrossRunGaps, mongoWriterFenceCrossRunGaps).
var WriterFenceNotRunScoped = map[string]string{
	"AtomicExactBirth":      "answers the store's platform capability for an exact birth (BirthPolicyOf); writes nothing",
	"Capabilities":          "answers the backend's capability set; writes nothing",
	"Close":                 "mongo.Store closes its client; writes nothing",
	"ContextIdentity":       "names the store namespace; writes nothing",
	"DiscardStagedUpload":   "removes one pre-launch staged upload by upload ID; the record names no run",
	"EnsureRouterWatermark": "writes the deployment-wide router activation instant once, keyed by no run",
	"IRBlobBackend":         "names the IR blob backend; writes nothing",
	"PruneDeletionMarkers":  "reaps every tombstone older than its cutoff; the filesystem reap checks an unbound header by value format only (checkDeletionHeaderLocked), so it removes a protocol-1 run whose run.json survived beside its marker",
	"PutIRBlob":             "writes ir/<logicalID>.json, and logicalID is the run ID or one of its -bundle- IDs (IRBlobStore), so it writes the named run's legacy IR key space; mongo.Store reads no data header first, and FreezeProgram calls it for a started run, so it writes a protocol-1 run's IR",
	"ReapStagedUploads":     "removes the pre-launch staged uploads older than its cutoff; their records name no run",
	"ReattributeRunNotes":   "the erasure rewrites the matching author in the notes of every run, whatever its data protocol, so it rewrites a protocol-1 run's notes on both stores",
	"RecordRetrySuccess":    "resets the retry circuit keyed by its circuit key",
	"RetryCircuitOpen":      "reads the retry circuit keyed by its circuit key; writes nothing",
	"Root":                  "answers the store root path; writes nothing",
	"SetSpendOverride":      "writes the daily spend ledger keyed by date",
	"StageUpload":           "writes one pre-launch staged upload by upload ID; the record names no run",
}

// RunDataMutator is one exported store method that writes data of the run it
// names. Interfaces lists every pkg/store interface that declares it.
type RunDataMutator struct {
	Name       string
	Interfaces []string
}

// RunDataMutators derives the run-data mutator set from the interface types
// declared in the pkg/store directory storeDir, never from a hand list. A
// method is run-scoped when one of its parameters names a run: a string
// parameter named id, runID or parentRunID, a value of a pkg/store struct
// type that carries a RunID field, or a Run / RunCreateSpec (which carry the
// run ID in their own ID field). An interface that leaves its parameters
// unnamed is read through the parameter names of the impls that implement the
// method. A run-scoped method is a mutator unless its name is an observer's
// (readerVerbs, readerNames).
func RunDataMutators(storeDir string, impls ...Impl) ([]RunDataMutator, error) {
	mutators, _, err := classifyStoreMethods(storeDir, impls...)
	return mutators, err
}

// NotRunScopedMethods answers the other side of RunDataMutators: every
// exported method of a pkg/store interface that one of impls declares, whose
// name is not an observer's and that no interface declares run-scoped. The
// derivation cannot see what such a method writes, so the writer-fence test
// requires each one in WriterFenceNotRunScoped.
func NotRunScopedMethods(storeDir string, impls ...Impl) ([]RunDataMutator, error) {
	_, unscoped, err := classifyStoreMethods(storeDir, impls...)
	return unscoped, err
}

func classifyStoreMethods(storeDir string, impls ...Impl) (mutators, unscoped []RunDataMutator, err error) {
	files, _, err := parseDir(storeDir)
	if err != nil {
		return nil, nil, err
	}
	implSignatures := map[string][]*ast.FuncType{}
	for _, impl := range impls {
		implFiles, _, err := parseDir(impl.Dir)
		if err != nil {
			return nil, nil, err
		}
		for _, f := range implFiles {
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if ok && fd.Recv != nil && len(fd.Recv.List) == 1 && baseTypeName(fd.Recv.List[0].Type) == impl.Receiver {
					implSignatures[fd.Name.Name] = append(implSignatures[fd.Name.Name], fd.Type)
				}
			}
		}
	}
	runRecords := map[string]bool{"Run": true, "RunCreateSpec": true}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				for _, field := range st.Fields.List {
					for _, n := range field.Names {
						if n.Name == "RunID" {
							runRecords[ts.Name.Name] = true
						}
					}
				}
			}
		}
	}
	byName := map[string]*RunDataMutator{}
	others := map[string]*RunDataMutator{}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || !ts.Name.IsExported() {
					continue
				}
				it, ok := ts.Type.(*ast.InterfaceType)
				if !ok {
					continue
				}
				for _, m := range it.Methods.List {
					ft, ok := m.Type.(*ast.FuncType)
					if !ok || len(m.Names) == 0 {
						continue
					}
					name := m.Names[0].Name
					if !ast.IsExported(name) || isReader(name) {
						continue
					}
					scoped := runScoped(ft, runRecords)
					for _, sig := range implSignatures[name] {
						scoped = scoped || runScoped(sig, runRecords)
					}
					set := byName
					if !scoped {
						if len(implSignatures[name]) == 0 {
							continue
						}
						set = others
					}
					entry := set[name]
					if entry == nil {
						entry = &RunDataMutator{Name: name}
						set[name] = entry
					}
					entry.Interfaces = append(entry.Interfaces, ts.Name.Name)
				}
			}
		}
	}
	for name := range byName {
		delete(others, name)
	}
	return sortedMethods(byName), sortedMethods(others), nil
}

func sortedMethods(byName map[string]*RunDataMutator) []RunDataMutator {
	out := make([]RunDataMutator, 0, len(byName))
	for _, m := range byName {
		slices.Sort(m.Interfaces)
		out = append(out, *m)
	}
	slices.SortFunc(out, func(a, b RunDataMutator) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func isReader(name string) bool {
	if readerNames[name] {
		return true
	}
	for _, verb := range readerVerbs {
		rest, ok := strings.CutPrefix(name, verb)
		if ok && (rest == "" || (rest[0] >= 'A' && rest[0] <= 'Z')) {
			return true
		}
	}
	return false
}

func runScoped(ft *ast.FuncType, runRecords map[string]bool) bool {
	if ft.Params == nil {
		return false
	}
	for _, p := range ft.Params.List {
		typeName := baseTypeName(p.Type)
		if runRecords[typeName] {
			return true
		}
		if typeName != "string" {
			continue
		}
		for _, n := range p.Names {
			switch n.Name {
			case "id", "runID", "parentRunID":
				return true
			}
		}
	}
	return false
}

// baseTypeName strips pointers and a package qualifier: *store.Run -> Run.
func baseTypeName(e ast.Expr) string {
	for {
		switch v := e.(type) {
		case *ast.StarExpr:
			e = v.X
		case *ast.SelectorExpr:
			return v.Sel.Name
		case *ast.Ident:
			return v.Name
		default:
			return ""
		}
	}
}

// FenceReach answers, for the package in pkgDir, which methods of the
// concrete type receiver reach a call of the capability fence. The call graph
// is syntactic and per package. A selector call resolves through the static
// type the declaration gives its operand: the receiver and the parameters of
// the enclosing function, and one field step from them (b.store.Publish
// resolves through runBirth's store field). A call of an unexported method on
// any other value resolves to every method of that name in the package; a
// bare identifier resolves to the package function of that name (a call or a
// function value). Calls into pkg/store through the qualifier storeQualifier
// count when the pkg/store function reaches the fence itself (storeReach,
// from a FenceReach over pkg/store); pass "" when pkgDir is pkg/store.
// It returns the verdict of every exported method of receiver and of every
// package-level function.
func FenceReach(pkgDir, receiver, storeQualifier string, storeReach map[string]bool) (methods, funcs map[string]bool, err error) {
	files, _, err := parseDir(pkgDir)
	if err != nil {
		return nil, nil, err
	}
	type fn struct {
		recvType string
		env      map[string]string
		body     *ast.BlockStmt
	}
	decls := map[string]fn{}
	methodsByName := map[string][]string{}
	fields := map[string]map[string]string{}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				fields[ts.Name.Name] = map[string]string{}
				for _, field := range st.Fields.List {
					for _, n := range field.Names {
						fields[ts.Name.Name][n.Name] = baseTypeName(field.Type)
					}
				}
			}
		}
	}
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			key := fd.Name.Name
			entry := fn{env: map[string]string{}, body: fd.Body}
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				entry.recvType = baseTypeName(fd.Recv.List[0].Type)
				for _, n := range fd.Recv.List[0].Names {
					entry.env[n.Name] = entry.recvType
				}
				key = entry.recvType + "." + fd.Name.Name
				methodsByName[fd.Name.Name] = append(methodsByName[fd.Name.Name], key)
			}
			for _, p := range fd.Type.Params.List {
				if _, qualified := p.Type.(*ast.SelectorExpr); qualified {
					continue
				}
				for _, n := range p.Names {
					entry.env[n.Name] = baseTypeName(p.Type)
				}
			}
			if _, dup := decls[key]; dup {
				return nil, nil, fmt.Errorf("storetest: %s declared twice for one build context in %s", key, pkgDir)
			}
			decls[key] = entry
		}
	}
	edges := map[string][]string{}
	fenced := map[string]bool{}
	if storeQualifier == "" {
		fenced[FenceFunc] = true
	}
	for key, f := range decls {
		// operandType is the package-local type of x, when the declaration
		// gives it: a receiver or parameter, or one of their fields.
		operandType := func(x ast.Expr) string {
			switch v := x.(type) {
			case *ast.Ident:
				return f.env[v.Name]
			case *ast.SelectorExpr:
				if id, ok := v.X.(*ast.Ident); ok {
					return fields[f.env[id.Name]][v.Sel.Name]
				}
			}
			return ""
		}
		var visit func(n ast.Node) bool
		visit = func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.SelectorExpr:
				if x, ok := v.X.(*ast.Ident); ok && storeQualifier != "" && x.Name == storeQualifier {
					if v.Sel.Name == FenceFunc || storeReach[v.Sel.Name] {
						fenced[key] = true
					}
					return false
				}
				if t := operandType(v.X); t != "" {
					if _, ok := decls[t+"."+v.Sel.Name]; ok {
						edges[key] = append(edges[key], t+"."+v.Sel.Name)
					}
				} else if !v.Sel.IsExported() {
					edges[key] = append(edges[key], methodsByName[v.Sel.Name]...)
				}
				ast.Inspect(v.X, visit)
				return false
			case *ast.Ident:
				if storeQualifier == "" && v.Name == FenceFunc {
					fenced[key] = true
				}
				if _, ok := decls[v.Name]; ok {
					edges[key] = append(edges[key], v.Name)
				}
			}
			return true
		}
		ast.Inspect(f.body, visit)
	}
	for changed := true; changed; {
		changed = false
		for key, targets := range edges {
			if fenced[key] {
				continue
			}
			for _, t := range targets {
				if fenced[t] {
					fenced[key] = true
					changed = true
					break
				}
			}
		}
	}
	methods, funcs = map[string]bool{}, map[string]bool{}
	for key := range decls {
		if !strings.Contains(key, ".") {
			funcs[key] = fenced[key]
			continue
		}
		name, ok := strings.CutPrefix(key, receiver+".")
		if ok && ast.IsExported(name) {
			methods[name] = fenced[key]
		}
	}
	return methods, funcs, nil
}

// parseDir parses the non-test Go files of dir that the current build context
// selects, so a platform twin (lock_unix.go / lock_windows.go) is judged on
// the platform the test runs on.
func parseDir(dir string) ([]*ast.File, *token.FileSet, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		match, err := build.Default.MatchFile(dir, name)
		if err != nil {
			return nil, nil, err
		}
		if !match {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("storetest: no Go files in %s", dir)
	}
	return files, fset, nil
}
