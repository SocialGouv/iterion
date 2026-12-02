package unparse

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
)

// parserKeywords is every word the lexer reads as a keyword rather than an
// identifier, derived from the parser's own token table: a token type whose
// spelling lexes back to that type and is not an identifier.
func parserKeywords(t *testing.T) []string {
	t.Helper()
	var out []string
	for tt := parser.TokenType(0); tt < 4096; tt++ {
		s := tt.String()
		if strings.HasPrefix(s, "TokenType(") || tt == parser.TokenIdent || !isBareIdent(s) {
			continue
		}
		toks := parser.NewLexer("", s).All()
		if len(toks) > 0 && toks[0].Type == tt {
			out = append(out, s)
		}
	}
	if len(out) < 50 {
		t.Fatalf("derived only %d keywords from the parser's token table: the derivation is broken", len(out))
	}
	sort.Strings(out)
	return out
}

// nameCorpus is the names the property is tried on: every keyword, and the
// shapes that sit on the edge of the lexer's identifier rule.
func nameCorpus(t *testing.T) []string {
	edge := []string{
		"a", "_", "_1", "a1", "Review", "fix_loop",
		"цикл_правок", "名前", "x٣", "ǅx", "ʰa", "ß", "ﬁ",
		"", "2nd", "١a", "a b", "a\tb", "a-b", "a.b", "a:b", "a#b", "a'b", `"q"`, "{{a}}", "a{b",
		"e\u0301", "e\u0301\u0301x", "é", "Ⅻ", "x²", "\u00a0a", "a\u200b", "a\u0301",
		strings.Repeat("n", parser.MaxIdentifierRunes),
		strings.Repeat("n", parser.MaxIdentifierRunes+1),
	}
	return append(edge, parserWords(t)...)
}

// parserWords is every keyword (parserKeywords) and every word the parser
// matches by its text — a string literal of its source shaped like a name:
// `foreach` after `as`, `in` in an iteration, a property a block matches by
// spelling. Each may be read by the grammar at a name's place.
func parserWords(t *testing.T) []string {
	t.Helper()
	words := map[string]bool{}
	for _, k := range parserKeywords(t) {
		words[k] = true
	}
	srcs, err := filepath.Glob(filepath.Join("..", "parser", "*.go"))
	if err != nil || len(srcs) == 0 {
		t.Fatalf("no parser source found: %v", err)
	}
	fset := token.NewFileSet()
	for _, path := range srcs {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var sc scanner.Scanner
		sc.Init(fset.AddFile(path, -1, len(src)), src, nil, 0)
		for {
			_, tok, lit := sc.Scan()
			if tok == token.EOF {
				break
			}
			if tok != token.STRING {
				continue
			}
			if v, err := strconv.Unquote(lit); err == nil && isBareIdent(v) {
				words[v] = true
			}
		}
	}
	if !words["foreach"] || !words["in"] {
		t.Fatalf("the parser's contextual words were not found: the scan is broken")
	}
	out := make([]string, 0, len(words))
	for w := range words {
		out = append(out, w)
	}
	sort.Strings(out)
	return out
}

// treeBots is the name seeds (nameSeeds), then every bot under examples/
// and bots/ that parses clean and that the writer holds as it is, smallest
// first.
func treeBots(t *testing.T) []*ast.File {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	type sized struct {
		path string
		size int64
	}
	var paths []sized
	for _, dir := range []string{"examples", "bots"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".bot") {
				if fi, err := d.Info(); err == nil {
					paths = append(paths, sized{p, fi.Size()})
				}
			}
			return nil
		})
	}
	sort.Slice(paths, func(i, j int) bool { return paths[i].size < paths[j].size })
	var out []*ast.File
	for i, src := range nameSeeds {
		res, err := parser.Parse(fmt.Sprintf("seed%d.bot", i), src)
		if err != nil || res.File == nil || hasParseError(res.Diagnostics) {
			t.Fatalf("name seed %d does not parse: %v %v", i, err, res.Diagnostics)
		}
		if err := Verify(res.File, Unparse(res.File)); err != nil {
			t.Fatalf("name seed %d is not held by the writer: %v", i, err)
		}
		out = append(out, res.File)
	}
	for _, p := range paths {
		src, err := os.ReadFile(p.path)
		if err != nil {
			t.Fatal(err)
		}
		res, err := parser.Parse(p.path, string(src))
		if err != nil || res.File == nil || hasParseError(res.Diagnostics) {
			continue
		}
		if Verify(res.File, Unparse(res.File)) != nil {
			continue
		}
		out = append(out, res.File)
	}
	if len(out) == 0 {
		t.Fatal("no bot of the tree is held by the writer")
	}
	return out
}

// The rule the writer refuses by is the parser's rule, at every place a name
// is written: for every name field (one Verify refuses "x y" at, by name)
// and every name of the corpus, a name Verify keeps reads back as the same
// program, and a name it refuses is one the re-read cannot read as written —
// never a name the syntax reads, never a parse error said in its stead.
func TestVerify_TheNameRuleIsTheParsersRule(t *testing.T) {
	if testing.Short() {
		t.Skip("tries every name of the corpus at every name field of the tree's bots")
	}
	corpus := nameCorpus(t)
	// A field is probed in each of its contexts (forEachString) at three of
	// its occurrences, as in TestVerify_EveryBareNameIsSaidByName: a field
	// written quoted is not a name field, and probing it in every bot of
	// the tree only costs time.
	seen, tried := map[string]bool{}, map[string]int{}
	fields := 0
	for _, f := range treeBots(t) {
		forEachString(reflect.ValueOf(f), "", func(field string, v stringSlot) {
			if seen[field] || namesReferencedNotDeclared[baseField(field)] || v.get() == "" || tried[field] >= 3 {
				return
			}
			tried[field]++
			old := v.get()
			defer v.set(old)
			v.set("x y")
			var probe *NameError
			if !errors.As(Verify(f, Unparse(f)), &probe) {
				return // not a name field: written quoted, or not written
			}
			seen[field] = true
			fields++
			for _, name := range corpus {
				v.set(name)
				text := Unparse(f)
				err := Verify(f, text)
				var ne *NameError
				switch {
				case err == nil:
				case errors.As(err, &ne):
					if ne.Name != name {
						t.Errorf("%s = %s: refused under another name %s", field, quoteShort(name), quoteShort(ne.Name))
					}
					// Refused: the re-read must indeed not read it back.
					if reread(canonicalPrompts(f), text) == nil {
						t.Errorf("%s = %s: refused, yet the text reads back as the same program", field, quoteShort(name))
					}
				case baseField(field) == "FallbackDecl.Name" && name == "":
					// A route with no name is refused by checkFallbackNames,
					// in its own words.
				default:
					t.Errorf("%s = %s: not refused by name, the re-read refuses it: %v", field, quoteShort(name), err)
				}
			}
		})
	}
	if fields < 20 {
		t.Fatalf("found only %d name fields in the tree's bots: the walk is broken", fields)
	}
}

// quoteShort quotes s for a failure message, a long name by its excerpt.
func quoteShort(s string) string {
	if len(s) > 40 {
		return fmt.Sprintf("%q…(%d bytes)", s[:20], len(s))
	}
	return fmt.Sprintf("%q", s)
}

var updateNameFixture = flag.Bool("update-name-fixture", false, "rewrite testdata/dsl_names.json from the parser's verdicts")

const nameFixturePath = "testdata/dsl_names.json"

const regenerateNameFixture = "go test ./pkg/dsl/unparse -run TestTheNameFixtureIsTheParsersVerdict -update-name-fixture"

// nameFixture is the parser's verdict the studio's rule is asserted
// against: whether each name of the corpus reads back as a schema field's
// name; the names a declaration may not take (an agent's, a prompt's, …:
// the reserved targets); and the words an edge clause reads itself at a
// name's place.
type nameFixture struct {
	MaxRunes int                 `json:"max_runes"`
	Names    []nameVerdict       `json:"names"`
	Reserved map[string][]string `json:"reserved"`
}

type nameVerdict struct {
	Name  string `json:"name"`
	Reads bool   `json:"reads"`
}

const nameFixtureSeed = `schema io:
  text: string
  ok: bool

agent review:
  model: "m"
  input: io
  output: io

workflow main:
  entry: review
  review -> review as fix_loop(3)
  review -> done when ok
`

// The studio's name rule (studio/src/lib/dslName.ts) is asserted against
// testdata/dsl_names.json, and the fixture here against the parser: for
// every name of the corpus, whether a declaration written under it reads
// back as the same program; for the edge clauses, which names the rule
// takes and the clause still does not read back. The writer's check must
// give the same verdicts, so the studio, the writer and the parser hold one
// rule. Regenerate with
// go test ./pkg/dsl/unparse -run TestTheNameFixtureIsTheParsersVerdict -update-name-fixture
func TestTheNameFixtureIsTheParsersVerdict(t *testing.T) {
	res, err := parser.Parse("seed.bot", nameFixtureSeed)
	if err != nil || res.File == nil || hasParseError(res.Diagnostics) {
		t.Fatalf("seed does not parse: %v %v", err, res.Diagnostics)
	}
	f := res.File
	if err := Verify(f, Unparse(f)); err != nil {
		t.Fatalf("the seed is not held by the writer: %v", err)
	}
	reads := func() bool { return reread(canonicalPrompts(f), Unparse(f)) == nil }
	refused := func(name string) bool {
		var ne *NameError
		return errors.As(checkNames(f), &ne) && ne.Name == name
	}
	want := nameFixture{MaxRunes: parser.MaxIdentifierRunes, Reserved: map[string][]string{}}
	field := &f.Schemas[0].Fields[0].Name
	for _, name := range nameCorpus(t) {
		*field = name
		r := reads()
		if r != isBareIdent(name) || r == refused(name) {
			t.Errorf("name %s: the parser reads it back %v, the writer's rule says %v, its check refuses it %v", quoteShort(name), r, isBareIdent(name), refused(name))
		}
		want.Names = append(want.Names, nameVerdict{Name: name, Reads: r})
	}
	*field = "text"
	edges := f.Workflows[0].Edges
	for _, pos := range []struct {
		key string
		set func(string)
	}{
		{"declaration", func(n string) { f.Agents[0].Name = n }},
		{"loop", func(n string) { edges[0].Loop.Name = n }},
		{"when", func(n string) { edges[1].When.Condition = n }},
	} {
		want.Reserved[pos.key] = []string{}
		for _, name := range nameCorpus(t) {
			if !isBareIdent(name) {
				continue
			}
			pos.set(name)
			r := reads()
			if r == refused(name) {
				t.Errorf("%s %s: the parser reads it back %v, the writer's check refuses it %v", pos.key, quoteShort(name), r, refused(name))
			}
			if !r {
				want.Reserved[pos.key] = append(want.Reserved[pos.key], name)
			}
		}
		pos.set(map[string]string{"declaration": "review", "loop": "fix_loop", "when": "ok"}[pos.key])
	}
	body, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, '\n')
	if *updateNameFixture {
		if err := os.WriteFile(nameFixturePath, body, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(nameFixturePath)
	if err != nil {
		t.Fatalf("%v (regenerate with: %s)", err, regenerateNameFixture)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("%s is not the parser's verdict on the corpus (a parser word or name rule changed): regenerate with: %s", nameFixturePath, regenerateNameFixture)
	}
}

// A name past the lexer's cap is refused like any other, typed, and the
// refusal names it by excerpt: the message of a megabyte name is not a
// megabyte (the parser bounds its own diagnostics the same way, #2779).
func TestVerify_ALongNameIsRefusedBounded(t *testing.T) {
	f := parseNamesSeed(t)
	long := strings.Repeat("n", 1<<20)
	f.Agents[0].Name = long
	err := Verify(f, Unparse(f))
	var ne *NameError
	if !errors.As(err, &ne) {
		t.Fatalf("Verify = %v, want a *NameError", err)
	}
	if ne.Name != long || !strings.Contains(ne.Reason, "runes") {
		t.Errorf("refused under %d bytes for %q, want the name whole and its length as the reason", len(ne.Name), ne.Reason)
	}
	if n := len(err.Error()); n > 1024 {
		t.Errorf("the refusal runs %d bytes: it carries the name whole", n)
	}
	if !isBareIdent(ne.Suggestion) {
		t.Errorf("the suggestion (%d bytes) does not read as a name", len(ne.Suggestion))
	}
}

// A contract named after a reserved target is refused in the contract's
// own words, before the re-read's E011.
func TestVerify_AContractNamedAfterAReservedTargetIsRefused(t *testing.T) {
	for _, name := range []string{"done", "fail"} {
		res := parsertest.Parse("x.bot", contractSource)
		if len(res.Diagnostics) != 0 {
			t.Fatalf("fixture: %v", res.Diagnostics)
		}
		res.File.Contracts[0].Name = name
		err := Verify(res.File, Unparse(res.File))
		if err == nil || !strings.Contains(err.Error(), "reserved target") || strings.Contains(err.Error(), "does not parse") {
			t.Errorf("contract %q: Verify = %v, want the reserved target said by name", name, err)
		}
	}
}
