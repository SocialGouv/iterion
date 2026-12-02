package unparse

import (
	"fmt"
	"maps"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/expr"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
)

// NameError is the refusal of a name the writer puts down bare and the .bot
// syntax does not read back as that name. Where places it in the document
// ("workflow main, edge a -> b, loop"), Reason says what the lexer stops
// on, and Suggestion is a spelling that reads.
type NameError struct {
	Where      string
	Name       string
	Reason     string
	Suggestion string
}

// Error names the name by excerpt: a name has no length bound until the
// lexer's, and the refusal of a long one must not carry it whole. The
// character rule is stated only for a name that breaks it: a reserved
// target or a clause word is made of letters already.
func (e *NameError) Error() string {
	rule := ""
	if nameProblem(e.Name) != "" {
		rule = fmt.Sprintf("; a name is letters, digits and _, starting with a letter or _, at most %d runes", parser.MaxIdentifierRunes)
	}
	return fmt.Sprintf("%s %q is not a name the .bot syntax reads: %s%s (rename it, e.g. %q)",
		e.Where, expr.Excerpt(e.Name), e.Reason, rule, expr.Excerpt(e.Suggestion))
}

// nameProblem says why the lexer does not read name as one identifier
// (parser isIdentStart / isIdentPart, MaxIdentifierRunes), "" when it does.
func nameProblem(name string) string {
	if name == "" {
		return "it is empty"
	}
	if n := utf8.RuneCountInString(name); n > parser.MaxIdentifierRunes {
		return fmt.Sprintf("it runs %d runes", n)
	}
	for i, r := range name {
		if i == 0 && unicode.IsDigit(r) {
			return "it starts with a digit"
		}
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return fmt.Sprintf("it holds %q", r)
		}
	}
	return ""
}

// checkNames reports the first name the writer would put down bare that
// the lexer does not read as one identifier: a declaration's name, a schema
// or vars field, a loop or iteration name. Such a name — `fix loop`,
// `user-input`, typed into a studio field that took anything — tears the
// text apart, and the re-read then refuses it at columns of a line the
// author never wrote; this says which name, where, as a *NameError.
func checkNames(f *ast.File) error {
	check := func(what, name string) error {
		if why := nameProblem(name); why != "" {
			return &NameError{Where: what, Name: name, Reason: why, Suggestion: suggestName(name)}
		}
		return nil
	}
	// decl holds the name of a declaration the parser also refuses under a
	// reserved target (parser isReservedName, E011: done, fail).
	decl := func(what, name string) error {
		if err := check(what, name); err != nil {
			return err
		}
		if ast.ReservedTargets[name] {
			return &NameError{Where: what, Name: name, Reason: "it is a reserved target, which no declaration of this kind may be named", Suggestion: name + "_"}
		}
		return nil
	}
	if err := checkVars("vars field", f.Vars, check); err != nil {
		return err
	}
	if f.Secrets != nil {
		for _, s := range f.Secrets.Fields {
			if err := check("secret", s.Name); err != nil {
				return err
			}
		}
	}
	if f.Presets != nil {
		for _, p := range f.Presets.Entries {
			if err := check("preset", p.Name); err != nil {
				return err
			}
			for _, v := range p.Values {
				if err := check("preset "+p.Name+" key", v.Key); err != nil {
					return err
				}
			}
		}
	}
	if err := checkAttachments("attachment", f.Attachments, check); err != nil {
		return err
	}
	for _, d := range f.MCPServers {
		if err := check("mcp_server", d.Name); err != nil {
			return err
		}
	}
	for _, p := range f.Prompts {
		if p.Inline {
			continue // written in its node as a quoted string: no name is written
		}
		if err := decl("prompt", p.Name); err != nil {
			return err
		}
	}
	for _, s := range f.Schemas {
		if err := decl("schema", s.Name); err != nil {
			return err
		}
		for _, fl := range s.Fields {
			if err := check("schema "+s.Name+" field", fl.Name); err != nil {
				return err
			}
		}
	}
	for _, c := range f.Cursors {
		if err := decl("cursor", c.Name); err != nil {
			return err
		}
		for _, v := range c.Values {
			if err := check("cursor "+c.Name+" value", v.Name); err != nil {
				return err
			}
		}
	}
	for _, s := range f.Supervisors {
		if err := decl("supervisor", s.Name); err != nil {
			return err
		}
	}
	if err := checkNodeNames("", f.Agents, f.Judges, f.Routers, f.Humans, f.Tools, f.Computes, check, decl); err != nil {
		return err
	}
	for _, d := range f.Emits {
		if err := decl("emit", d.Name); err != nil {
			return err
		}
		if err := checkWithKeys("emit "+d.Name+" with key", d.With, check); err != nil {
			return err
		}
	}
	for _, d := range f.Waits {
		if err := decl("wait", d.Name); err != nil {
			return err
		}
	}
	for _, d := range f.AwaitAnswers {
		if err := decl("await_answers", d.Name); err != nil {
			return err
		}
	}
	for _, d := range f.Fails {
		if err := decl("fail", d.Name); err != nil {
			return err
		}
	}
	for _, d := range f.Subbots {
		if err := check("subbot", d.Name); err != nil {
			return err
		}
		if err := checkWithKeys("subbot "+d.Name+" with key", d.With, check); err != nil {
			return err
		}
		if err := checkList("subbot "+d.Name+" needs", d.Needs, check); err != nil {
			return err
		}
	}
	for _, g := range f.Groups {
		if err := check("group", g.Name); err != nil {
			return err
		}
		for _, p := range g.Params {
			if err := check("group "+g.Name+" parameter", p); err != nil {
				return err
			}
		}
		// The parser refuses a reserved target only as a top-level
		// declaration's name: a group's node is read under its use's prefix
		// (r1.done), so done and fail are names there.
		if err := checkNodeNames("group "+g.Name+", ", g.Agents, g.Judges, g.Routers, g.Humans, g.Tools, g.Computes, check, check); err != nil {
			return err
		}
		if err := checkEdgeNames("group "+g.Name, g.Edges, check); err != nil {
			return err
		}
	}
	for _, u := range f.Uses {
		if err := check("use "+u.Group+" prefix", u.Prefix); err != nil {
			return err
		}
		if err := checkWithKeys("use "+u.Group+" with key", u.With, check); err != nil {
			return err
		}
	}
	for _, w := range f.Workflows {
		if err := check("workflow", w.Name); err != nil {
			return err
		}
		if err := checkVars("workflow "+w.Name+" vars field", w.Vars, check); err != nil {
			return err
		}
		if err := checkAttachments("workflow "+w.Name+" attachment", w.Attachments, check); err != nil {
			return err
		}
		if err := checkMCPConfig("workflow "+w.Name, w.MCP, check); err != nil {
			return err
		}
		if w.Resources != nil {
			if err := checkList("workflow "+w.Name+" resource", slices.Sorted(maps.Keys(w.Resources.Capacities)), check); err != nil {
				return err
			}
		}
		if err := checkSandbox("workflow "+w.Name, w.Sandbox, check); err != nil {
			return err
		}
		if err := checkEdgeNames("workflow "+w.Name, w.Edges, check); err != nil {
			return err
		}
	}
	return nil
}

func checkVars(what string, v *ast.VarsBlock, check func(string, string) error) error {
	if v == nil {
		return nil
	}
	for _, fl := range v.Fields {
		if err := check(what, fl.Name); err != nil {
			return err
		}
	}
	return nil
}

func checkAttachments(what string, a *ast.AttachmentsBlock, check func(string, string) error) error {
	if a == nil {
		return nil
	}
	for _, fl := range a.Fields {
		if err := check(what, fl.Name); err != nil {
			return err
		}
	}
	return nil
}

// checkLLMNames holds the names an agent or judge writes of its own: its
// fallback routes' and its cursor settings' keys.
func checkLLMNames(node string, d *ast.LLMDecl, check func(string, string) error) error {
	if err := checkPublish(node, d.Publish, check); err != nil {
		return err
	}
	if err := checkList(node+" needs", d.Needs, check); err != nil {
		return err
	}
	if err := checkMCPConfig(node, d.MCP, check); err != nil {
		return err
	}
	if err := checkSandbox(node, d.Sandbox, check); err != nil {
		return err
	}
	if d.SessionSlot != "" {
		if err := check(node+" session_slot", d.SessionSlot); err != nil {
			return err
		}
	}
	for _, fb := range d.Fallbacks {
		if fb == nil || fb.Name == "" {
			continue // said by checkFallbackNames, in its own words
		}
		if err := check(node+" fallback route", fb.Name); err != nil {
			return err
		}
	}
	if d.Cursors != nil {
		for _, s := range d.Cursors.Settings {
			if err := check(node+" cursor setting", s.Key); err != nil {
				return err
			}
			if s.Key == "enabled" {
				// The block's own switch (parser parseCursorsBlock): `enabled:`
				// is read as it, never as a cursor's setting.
				return &NameError{Where: node + " cursor setting", Name: s.Key, Reason: "`enabled:` in a cursors block is the block's own switch", Suggestion: "enabled_"}
			}
		}
	}
	return nil
}

func checkNodeNames(where string, agents []*ast.AgentDecl, judges []*ast.JudgeDecl, routers []*ast.RouterDecl, humans []*ast.HumanDecl, tools []*ast.ToolNodeDecl, computes []*ast.ComputeDecl, check, decl func(string, string) error) error {
	for _, d := range agents {
		if err := decl(where+"agent", d.Name); err != nil {
			return err
		}
		if err := checkLLMNames(where+"agent "+d.Name, &d.LLMDecl, check); err != nil {
			return err
		}
	}
	for _, d := range judges {
		if err := decl(where+"judge", d.Name); err != nil {
			return err
		}
		if err := checkLLMNames(where+"judge "+d.Name, &d.LLMDecl, check); err != nil {
			return err
		}
	}
	for _, d := range routers {
		if err := check(where+"router", d.Name); err != nil {
			return err
		}
		if d.As != "" {
			if err := check(where+"router "+d.Name+" item binding (as)", d.As); err != nil {
				return err
			}
		}
		if err := checkList(where+"router "+d.Name+" needs", d.Needs, check); err != nil {
			return err
		}
	}
	for _, d := range humans {
		if err := check(where+"human", d.Name); err != nil {
			return err
		}
		if err := checkPublish(where+"human "+d.Name, d.Publish, check); err != nil {
			return err
		}
	}
	for _, d := range tools {
		if err := check(where+"tool", d.Name); err != nil {
			return err
		}
		if err := checkPublish(where+"tool "+d.Name, d.Publish, check); err != nil {
			return err
		}
		if err := checkList(where+"tool "+d.Name+" needs", d.Needs, check); err != nil {
			return err
		}
		if err := checkSandbox(where+"tool "+d.Name, d.Sandbox, check); err != nil {
			return err
		}
	}
	for _, d := range computes {
		if err := decl(where+"compute", d.Name); err != nil {
			return err
		}
		if err := checkPublish(where+"compute "+d.Name, d.Publish, check); err != nil {
			return err
		}
		for _, e := range d.Expr {
			if e == nil {
				continue
			}
			if err := check(where+"compute "+d.Name+" expr key", e.Key); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkList holds a list of names written bare: a node's needs (resource
// names), an mcp block's servers and disable lists, a resources block's
// names. The parser reads each element as a name only (parseIdentList,
// parseResourceProp), so quoting is not an option.
func checkList(what string, names []string, check func(string, string) error) error {
	for _, n := range names {
		if err := check(what, n); err != nil {
			return err
		}
	}
	return nil
}

func checkMCPConfig(where string, cfg *ast.MCPConfigDecl, check func(string, string) error) error {
	if cfg == nil {
		return nil
	}
	if err := checkList(where+" mcp servers", cfg.Servers, check); err != nil {
		return err
	}
	return checkList(where+" mcp disable", cfg.Disable, check)
}

// checkSandbox holds the keys of a sandbox's env and build args, written
// bare (their values are quoted) and read back as names (parseStringMapBlock).
func checkSandbox(where string, sb *ast.SandboxBlock, check func(string, string) error) error {
	if sb == nil {
		return nil
	}
	if err := checkList(where+" sandbox env key", slices.Sorted(maps.Keys(sb.Env)), check); err != nil {
		return err
	}
	if sb.Build == nil {
		return nil
	}
	return checkList(where+" sandbox build arg", slices.Sorted(maps.Keys(sb.Build.Args)), check)
}

// checkPublish holds a node's artifact name, written bare and read back as
// {{artifacts.<name>}}; an empty one is absent.
func checkPublish(node, publish string, check func(string, string) error) error {
	if publish == "" {
		return nil
	}
	return check(node+" publish", publish)
}

// checkWithKeys holds the keys of a `with { key: value }` block, written
// bare.
func checkWithKeys(what string, with []*ast.WithEntry, check func(string, string) error) error {
	for _, e := range with {
		if e == nil {
			continue
		}
		if err := check(what, e.Key); err != nil {
			return err
		}
	}
	return nil
}

// checkEdgeNames holds the names an edge line carries of its own: a `when`
// condition's, a loop's and an iteration's. Its endpoints are node names,
// held at their declarations. Two words are read by the edge clause itself
// at a name's place (parser parseEdge, parseWhenClause): a loop named
// `foreach` and a plain `when` condition named `not`; each is refused there.
func checkEdgeNames(where string, edges []*ast.Edge, check func(string, string) error) error {
	for _, e := range edges {
		if e == nil {
			continue
		}
		edge := fmt.Sprintf("%s, edge %s -> %s,", where, e.From, e.To)
		if e.When != nil && e.When.Expr == "" {
			if err := check(edge+" when", e.When.Condition); err != nil {
				return err
			}
			if !e.When.Negated && e.When.Condition == "not" {
				return &NameError{Where: edge + " when", Name: "not", Reason: "`when not` reads as the negation of the name after it", Suggestion: "not_"}
			}
		}
		if e.Loop != nil {
			if err := check(edge+" loop", e.Loop.Name); err != nil {
				return err
			}
			if e.Loop.Name == "foreach" {
				return &NameError{Where: edge + " loop", Name: "foreach", Reason: "`as foreach` opens an iteration, not a loop", Suggestion: "foreach_"}
			}
		}
		if e.Foreach != nil {
			if err := check(edge+" foreach", e.Foreach.Name); err != nil {
				return err
			}
			if err := check(edge+" foreach item", e.Foreach.Item); err != nil {
				return err
			}
		}
		if err := checkWithKeys(edge+" with key", e.With, check); err != nil {
			return err
		}
	}
	return nil
}

// suggestName is name with every character the lexer does not read in a
// name turned into _, a leading digit prefixed with one, and cut to the
// lexer's length: the spelling the refusal offers.
func suggestName(name string) string {
	out := []rune{}
	for _, r := range name {
		if isBareIdent(string(r)) || (len(out) > 0 && isBareIdent("_"+string(r))) {
			out = append(out, r)
			continue
		}
		if len(out) == 0 && isBareIdent("_"+string(r)) {
			out = append(out, '_', r)
			continue
		}
		out = append(out, '_')
	}
	if len(out) == 0 {
		return "_"
	}
	if len(out) > parser.MaxIdentifierRunes {
		out = out[:parser.MaxIdentifierRunes]
	}
	return string(out)
}
