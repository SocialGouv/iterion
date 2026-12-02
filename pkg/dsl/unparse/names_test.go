package unparse

import (
	"errors"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
)

const namesSeed = `schema io:
  text: string

agent review:
  model: "m"
  input: io
  output: io

workflow main:
  entry: review
  review -> review as fix_loop(3)
  review -> done
`

func parseNamesSeed(t *testing.T) *ast.File {
	t.Helper()
	res, err := parser.Parse("seed.bot", namesSeed)
	if err != nil || res.File == nil {
		t.Fatalf("seed does not parse: %v", err)
	}
	for _, d := range res.Diagnostics {
		if d.Severity == parser.SeverityError {
			t.Fatalf("seed does not parse: %v", d)
		}
	}
	return res.File
}

// A name a studio field took with a space, a hyphen or a quote has no
// written form: the save is refused naming it and where, with a spelling
// that works — not with the re-read's parse errors at columns of a line the
// author never wrote.
func TestVerify_RefusesANameTheSyntaxDoesNotRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(f *ast.File)
		want []string
	}{
		{"a loop name with a space", func(f *ast.File) { f.Workflows[0].Edges[0].Loop.Name = "fix loop" },
			[]string{`workflow main, edge review -> review, loop "fix loop"`, `"fix_loop"`}},
		{"an agent name with a hyphen", func(f *ast.File) { f.Agents[0].Name = "code-review" },
			[]string{`agent "code-review"`, `"code_review"`}},
		{"a schema field with a space", func(f *ast.File) { f.Schemas[0].Fields[0].Name = "user text" },
			[]string{`schema io field "user text"`, `"user_text"`}},
		{"a workflow name starting with a digit", func(f *ast.File) { f.Workflows[0].Name = "2nd" },
			[]string{`workflow "2nd"`, `"_2nd"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := parseNamesSeed(t)
			tc.edit(f)
			err := Verify(f, Unparse(f))
			if err == nil {
				t.Fatal("Verify accepted a name the syntax does not read")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("Verify = %v\nwant it to say %s", err, w)
				}
			}
			if strings.Contains(err.Error(), "does not parse") {
				t.Errorf("Verify fell through to the re-read's parse errors: %v", err)
			}
		})
	}
}

// The parser refuses a reserved target (done, fail) as the name of a
// top-level declaration only: inside a group body the node is prefixed by
// its use (r1.done), the program parses and compiles, and the writer must
// write it back rather than refuse a bot the parser reads.
func TestVerify_KeepsAGroupNodeNamedAfterAReservedTarget(t *testing.T) {
	for _, kind := range []string{"agent", "judge", "compute"} {
		for _, name := range []string{"done", "fail"} {
			t.Run(kind+" "+name, func(t *testing.T) {
				body := "    model: \"m\"\n    input: io\n    output: io\n"
				if kind == "compute" {
					body = "    expr:\n      text: \"'x'\"\n    output: io\n"
				}
				src := "schema io:\n  text: string\n\ngroup g:\n  " + kind + " " + name + ":\n" + body +
					"\nuse g as r1\n\nworkflow main:\n  entry: r1." + name + "\n  r1." + name + " -> done\n"
				res, err := parser.Parse("group.bot", src)
				if err != nil || res.File == nil {
					t.Fatalf("group bot does not parse: %v", err)
				}
				for _, d := range res.Diagnostics {
					if d.Severity == parser.SeverityError {
						t.Fatalf("the parser refuses the group bot, so this case no longer holds: %v\n%s", d, src)
					}
				}
				if err := Verify(res.File, Unparse(res.File)); err != nil {
					t.Fatalf("Verify refused a group %s named %q the parser reads: %v", kind, name, err)
				}
			})
		}
	}
}

// A refusal states the character rule only for a name that breaks it: a
// reserved target or a clause word is letters already, and the rule would
// send the author looking for a character that is not there.
func TestNameError_StatesTheCharacterRuleOnlyWhenBroken(t *testing.T) {
	const rule = "a name is letters, digits and _"
	f := parseNamesSeed(t)
	f.Agents[0].Name = "done"
	err := Verify(f, Unparse(f))
	if err == nil || !strings.Contains(err.Error(), "reserved target") {
		t.Fatalf("Verify = %v, want the reserved target said by name", err)
	}
	if strings.Contains(err.Error(), rule) {
		t.Errorf("a reserved target's refusal states the character rule: %v", err)
	}
	f = parseNamesSeed(t)
	f.Agents[0].Name = "code-review"
	if err := Verify(f, Unparse(f)); err == nil || !strings.Contains(err.Error(), rule) {
		t.Errorf("Verify = %v, want the character rule stated for a name that breaks it", err)
	}
}

// A name in any letters the lexer reads — not only ASCII — is a name.
func TestVerify_KeepsUnicodeNames(t *testing.T) {
	f := parseNamesSeed(t)
	f.Workflows[0].Edges[0].Loop.Name = "цикл_правок"
	if err := Verify(f, Unparse(f)); err != nil {
		t.Fatalf("Verify refused a unicode loop name: %v", err)
	}
}

func TestSuggestName(t *testing.T) {
	for in, want := range map[string]string{
		"fix loop":    "fix_loop",
		"user-input":  "user_input",
		`"quoted"`:    "_quoted_",
		"2nd":         "_2nd",
		"ok_name":     "ok_name",
		"":            "_",
		"цикл правок": "цикл_правок",
	} {
		if got := suggestName(in); got != want {
			t.Errorf("suggestName(%q) = %q, want %q", in, got, want)
		}
	}
}

// namesListsSeed carries every list and map of names the writer puts down
// bare: a resources block's names, nodes' needs, mcp servers and disable
// lists, sandbox env keys and build args.
const namesListsSeed = `schema io:
  text: string

agent review:
  model: "m"
  input: io
  output: io
  needs: [gpu]
  mcp:
    inherit: true
    servers: [github]
    disable: [codex]
  sandbox:
    build:
      dockerfile: "Containerfile"
      args:
        BASE_IMAGE: "alpine"

router pick:
  mode: fan_out_all
  needs: [gpu]

tool lint:
  command: "make lint"
  needs: [gpu]

subbot child:
  source: "./child.bot"
  needs: [gpu]
  output: io

workflow main:
  entry: review
  mcp:
    autoload_project: true
    servers: [github]
    disable: [codex]
  resources:
    gpu: 2
  sandbox:
    image: "alpine"
    env:
      HOME_DIR: "/root"
  review -> pick
  pick -> lint
  lint -> child
  child -> done
`

// A list or map of names the studio takes as free text (a resource's name,
// a node's needs, an mcp block's servers) is written bare: a name with a
// hyphen or a space is refused by name and where, not as the re-read's
// parse errors.
func TestVerify_RefusesAListedNameTheSyntaxDoesNotRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(f *ast.File)
		want string
	}{
		{"a resource name", func(f *ast.File) {
			r := f.Workflows[0].Resources
			r.Capacities["gpu-a100"] = r.Capacities["gpu"]
			delete(r.Capacities, "gpu")
		}, `workflow main resource "gpu-a100"`},
		{"an agent's needs", func(f *ast.File) { f.Agents[0].Needs[0] = "gpu a100" }, `agent review needs "gpu a100"`},
		{"a router's needs", func(f *ast.File) { f.Routers[0].Needs[0] = "gpu-a100" }, `router pick needs "gpu-a100"`},
		{"a tool's needs", func(f *ast.File) { f.Tools[0].Needs[0] = "gpu-a100" }, `tool lint needs "gpu-a100"`},
		{"a subbot's needs", func(f *ast.File) { f.Subbots[0].Needs[0] = "gpu-a100" }, `subbot child needs "gpu-a100"`},
		{"an agent's mcp servers", func(f *ast.File) { f.Agents[0].MCP.Servers[0] = "github-mcp" }, `agent review mcp servers "github-mcp"`},
		{"an agent's mcp disable", func(f *ast.File) { f.Agents[0].MCP.Disable[0] = "chrome devtools" }, `agent review mcp disable "chrome devtools"`},
		{"the workflow's mcp servers", func(f *ast.File) { f.Workflows[0].MCP.Servers[0] = "github-mcp" }, `workflow main mcp servers "github-mcp"`},
		{"the workflow's mcp disable", func(f *ast.File) { f.Workflows[0].MCP.Disable[0] = "a.b" }, `workflow main mcp disable "a.b"`},
		{"a sandbox env key", func(f *ast.File) {
			env := f.Workflows[0].Sandbox.Env
			env["HOME-DIR"] = env["HOME_DIR"]
			delete(env, "HOME_DIR")
		}, `workflow main sandbox env key "HOME-DIR"`},
		{"a sandbox build arg", func(f *ast.File) {
			args := f.Agents[0].Sandbox.Build.Args
			args["BASE IMAGE"] = args["BASE_IMAGE"]
			delete(args, "BASE_IMAGE")
		}, `agent review sandbox build arg "BASE IMAGE"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := parser.Parse("lists.bot", namesListsSeed)
			if err != nil || res.File == nil || hasParseError(res.Diagnostics) {
				t.Fatalf("seed does not parse: %v %v", err, res.Diagnostics)
			}
			f := res.File
			if err := Verify(f, Unparse(f)); err != nil {
				t.Fatalf("the seed is not held by the writer: %v", err)
			}
			tc.edit(f)
			err = Verify(f, Unparse(f))
			var ne *NameError
			if !errors.As(err, &ne) {
				t.Fatalf("Verify = %v, want a *NameError", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Verify = %v\nwant it to say %s", err, tc.want)
			}
		})
	}
}
