package unparse

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
)

// namesReferencedNotDeclared are the string fields written bare that
// checkNames does not hold, each for its reason. A field written bare that
// is in neither checkNames nor this list fails the test below.
var namesReferencedNotDeclared = map[string]bool{
	// References to a name declared elsewhere — held at its declaration;
	// the studio picks them from what exists.
	"Edge.From":              true,
	"Edge.To":                true,
	"UseDecl.Group":          true,
	"LLMDecl.Input":          true,
	"HumanDecl.Input":        true,
	"HumanDecl.Output":       true,
	"ToolNodeDecl.Input":     true,
	"ToolNodeDecl.Output":    true,
	"ComputeDecl.Input":      true,
	"SubbotDecl.Output":      true,
	"WaitDecl.Output":        true,
	"SupervisorDecl.Watches": true,
	"LLMDecl.Output":         true,
	"ComputeDecl.Output":     true,
	"AwaitAnswersDecl.From":  true,
	"WorkflowDecl.Entry":     true,
	"WorkflowDecl.Contract":  true,
	// A pool's members are keyed by the name its capacity is written under
	// (ResourcesBlock.Capacities, checked); the members are quoted.
	"ResourcesBlock.Members": true,
	// A path, refused by the parser as a path (E045), not as a name.
	"ImportDecl.Path": true,
	// Enumerated values the studio offers as a closed list, refused by the
	// parser with a message that names the property and the values.
	"SecretField.As":                   true,
	"SandboxBlock.Mode":                true,
	"WorkflowDecl.Worktree":            true,
	"HumanDecl.Posture":                true,
	"HumanDecl.MergeStrategy":          true,
	"LLMDecl.ReasoningEffort":          true,
	"FallbackDecl.On":                  true,
	"FallbackDecl.Action":              true,
	"ToolNodeDecl.Language":            true,
	"WorkflowDecl.RepoDevbox":          true,
	"WorkflowDecl.Permission":          true,
	"WorkflowDecl.WorkspaceCheckpoint": true,
	"WorkflowDecl.AmbientContext":      true,
	// Expressions, refused with an expression error that names the field.
	"LoopClause.MaxIterationsExpr": true,
}

// The class, not the sites: every string a bot in the tree carries is set,
// in turn, to a name with a space. Whatever the writer puts down bare and
// the re-read then tears apart must be refused by checkNames, by name —
// never as the re-read's parse errors. A field added to the AST and written
// bare without a check fails here.
func TestVerify_EveryBareNameIsSaidByName(t *testing.T) {
	if testing.Short() {
		t.Skip("walks every string field of the tree's bots")
	}
	root := filepath.Join("..", "..", "..")
	var files []string
	for _, dir := range []string{"examples", "bots"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".bot") {
				files = append(files, p)
			}
			return nil
		})
	}
	if len(files) == 0 {
		t.Fatal("no .bot file found under examples/ or bots/")
	}
	// A field is tried in each of its contexts (forEachString) at three of
	// its occurrences: one tears the text if the writer puts it down bare,
	// and three keep the walk fast. The seeds
	// come first: they carry the fields no bot of the tree fills.
	seen, tried := map[string]bool{}, map[string]int{}
	sources := map[string]string{}
	for i, src := range nameSeeds {
		sources[fmt.Sprintf("seed%d.bot", i)] = src
		files = append([]string{fmt.Sprintf("seed%d.bot", i)}, files...)
	}
	for _, path := range files {
		src, ok := []byte(sources[path]), sources[path] != ""
		if !ok {
			var err error
			if src, err = os.ReadFile(path); err != nil {
				t.Fatal(err)
			}
		}
		res, err := parser.Parse(path, string(src))
		if err != nil || res.File == nil || hasParseError(res.Diagnostics) {
			continue
		}
		f := res.File
		// No bot of the tree is refused for its names: the check holds only
		// what the syntax cannot read, never what a working bot writes.
		if err := checkNames(f); err != nil {
			t.Errorf("%s: a working bot is refused: %v", path, err)
			continue
		}
		if Verify(f, Unparse(f)) != nil {
			continue // a bot the writer cannot hold as it is says nothing here
		}
		forEachString(reflect.ValueOf(f), "", func(field string, v stringSlot) {
			if namesReferencedNotDeclared[baseField(field)] || seen[field] || v.get() == "" || tried[field] >= 3 {
				return
			}
			tried[field]++
			old := v.get()
			v.set("x y")
			err := Verify(f, Unparse(f))
			v.set(old)
			if err != nil && strings.Contains(err.Error(), "does not parse") {
				seen[field] = true
				t.Errorf("%s: %s = %q tears the text and is not said by name: %v", filepath.Base(path), field, "x y", err)
			}
		})
	}
}

func hasParseError(ds []parser.Diagnostic) bool {
	for _, d := range ds {
		if d.Severity == parser.SeverityError {
			return true
		}
	}
	return false
}

// nameSeeds are bots that carry the name fields no bot of the tree fills,
// walked before the tree's: lists and maps of names, a group's nodes.
var nameSeeds = []string{namesListsSeed, groupNamesSeed}

// groupNamesSeed carries a group whose body declares every node kind and
// its own edges, used under a prefix.
const groupNamesSeed = `schema io:
  text: string
  ok: bool

group g(label):
  agent a:
    model: "m"
    input: io
    output: io
  judge j:
    model: "m"
    input: io
    output: io
  compute c:
    expr:
      text: "'x'"
      ok: "true"
    output: io
  a -> j
  j -> c

use g as r1 with {
  label: "x",
}

workflow main:
  entry: r1.a
  r1.c -> done when ok
  r1.c -> fail
`

// stringSlot reads and writes one string of the tree: a field, a slice's
// element, or a map's key (re-keying the entry).
type stringSlot struct {
	get func() string
	set func(string)
}

// forEachString calls fn on every settable string reachable from v — a
// field or slice element, and a string-keyed map's keys — skipping spans
// and comments. A map's values are not walked: none is written bare. A
// string is named by its context, the types that hold it from the file
// down, then Type.Field: WorkflowDecl>Edge>WithEntry.Key and
// EmitDecl>WithEntry.Key are two fields, each probed on its own. A type
// shared by several declarations is written, and checked, by each
// declaration's own code, and a group's nodes are read by rules of their
// own (no reserved target): a probe capped per Type.Field would try a
// shared type in its first context only.
func forEachString(v reflect.Value, field string, fn func(string, stringSlot)) {
	walkStrings(v, field, "", fn)
}

// baseField is a field's name without its context, the Type.Field
// namesReferencedNotDeclared lists it under.
func baseField(field string) string {
	return field[strings.LastIndex(field, contextSep)+1:]
}

const contextSep = ">"

func walkStrings(v reflect.Value, field, ctx string, fn func(string, stringSlot)) {
	switch v.Kind() {
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return
		}
		key := func(s string) reflect.Value { return reflect.ValueOf(s).Convert(v.Type().Key()) }
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		for _, k := range keys {
			// Re-keying onto another entry's key displaces that entry; it is
			// put back on the next move, so restoring the key restores the map.
			cur := k.String()
			var displacedKey string
			var displaced reflect.Value
			fn(field, stringSlot{
				get: func() string { return cur },
				set: func(n string) {
					if n == cur {
						return
					}
					val := v.MapIndex(key(cur))
					v.SetMapIndex(key(cur), reflect.Value{})
					if displaced.IsValid() {
						v.SetMapIndex(key(displacedKey), displaced)
						displaced = reflect.Value{}
					}
					if old := v.MapIndex(key(n)); old.IsValid() {
						displacedKey, displaced = n, old
					}
					v.SetMapIndex(key(n), val)
					cur = n
				},
			})
		}
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			walkStrings(v.Elem(), field, ctx, fn)
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			walkStrings(v.Index(i), field, ctx, fn)
		}
	case reflect.Struct:
		t := v.Type()
		if t == reflect.TypeOf(ast.Span{}) || t == reflect.TypeOf(ast.Comment{}) {
			return
		}
		inner := ctx
		if t != reflect.TypeOf(ast.File{}) {
			inner = ctx + t.Name() + contextSep
		}
		for i := 0; i < v.NumField(); i++ {
			sf := t.Field(i)
			if !sf.IsExported() {
				continue
			}
			name := ctx + t.Name() + "." + sf.Name
			if sf.Anonymous {
				name = field
			}
			walkStrings(v.Field(i), name, inner, fn)
		}
	case reflect.String:
		if v.CanSet() {
			fn(field, stringSlot{get: v.String, set: v.SetString})
		}
	}
}
