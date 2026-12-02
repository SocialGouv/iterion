// Package unparse converts an ast.File back into .bot DSL text.
package unparse

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/SocialGouv/iterion/pkg/dsl/ast"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
	"github.com/SocialGouv/iterion/pkg/dsl/workflowfile"
)

// Unparse renders an ast.File back to .bot DSL source text, in the syntax
// profile the file declares (ast.File.EffectiveProfile): from profile 2 the
// text opens with the `dsl: N` header and every string has a quoted form
// (standard escapes, no directive); in profile 1 a value no v1 form can
// hold switches the whole file to the strict-escape directive.
func Unparse(f *ast.File) string {
	profile := f.EffectiveProfile()
	if profile > ast.DefaultProfile {
		text, _ := render(f, true, profile)
		return placeComments(sourceFile(f), text, f)
	}
	strict := hasStrictEscapeDirective(ast.AllCommentTexts(f))
	text, needsStrict := render(f, strict, profile)
	if needsStrict && !strict {
		// A value no v1 form can hold (a backtick together with a quote,
		// a backslash, a newline, or any carriage return): the whole file
		// switches to strict-escape mode, where every value has a quoted
		// form.
		text, _ = render(f, true, profile)
	}
	// The comments each declaration carries go back last, into the text
	// the writers produced: they are written around the program, never in
	// it, so nothing the writers do depends on them (comments.go).
	return placeComments(sourceFile(f), text, f)
}

// strictEscapeDirective is the leading comment that opts a profile-1 file
// into standard escape interpretation (parser.ReadPreamble).
const strictEscapeDirective = "strict-escape: on"

// hasStrictEscapeDirective mirrors the lexer's recognition of the directive
// among EVERY comment of the document, not only the file's head: a comment
// is carried by the declaration it was written around, so a directive can
// sit on one, and the writer places it at the head all the same
// (writeDirective). The mode the OUTPUT is read in is what the quoting has
// to match — reading only the head rendered the file unescaped and wrote a
// directive above it.
func hasStrictEscapeDirective(texts []string) bool {
	for _, t := range texts {
		if parser.IsStrictEscapeDirective(t) {
			return true
		}
	}
	return false
}

// render writes f in one quoting mode and reports whether a value needed the
// strict one. The directive's own comment lines are never copied: in
// profile 1 the writer places the directive itself (writeHead), and from
// profile 2 the header replaces it.
//
// A strict render is two passes over the multi-line form (#1612). The first
// writes every value the block scalar carries as one; if a value it cannot
// carry still had to fold onto one line, the whole file is rendered again
// without the form — the writer's output is all-or-nothing, which is what
// canon.Folds reads a spread value as proof of (nothing folded).
func render(f *ast.File, strict bool, profile int) (string, bool) {
	w := &fileWriter{
		b:              buf{strict: strict, block: true, inline: inlineBodies(f.Prompts)},
		profile:        profile,
		skipDirective:  true,
		writeDirective: strict && profile <= ast.DefaultProfile,
	}
	w.writeFile(f)
	if strict && w.b.folded {
		w = &fileWriter{
			b:              buf{strict: strict, inline: inlineBodies(f.Prompts)},
			profile:        profile,
			skipDirective:  true,
			writeDirective: strict && profile <= ast.DefaultProfile,
		}
		w.writeFile(f)
	}
	return w.b.String(), w.b.needsStrict
}

func (w *fileWriter) writeFile(f *ast.File) {
	w.writeHead(f.Comments, f.Imports)
	w.writeVars(f.Vars)
	w.writePresets(f.Presets)
	w.writeAttachments(f.Attachments)
	w.writeSecrets(f.Secrets)
	w.writeMCPServers(f.MCPServers)
	w.writePrompts(declaredPrompts(f.Prompts))
	w.writeSchemas(f.Schemas)
	w.writeContracts(f.Contracts)
	w.writeCursors(f.Cursors)
	w.writeSupervisors(f.Supervisors)
	w.writeAgents(f.Agents)
	w.writeJudges(f.Judges)
	w.writeRouters(f.Routers)
	w.writeHumans(f.Humans)
	w.writeTools(f.Tools)
	w.writeComputes(f.Computes)
	w.writeEmits(f.Emits)
	w.writeWaits(f.Waits)
	w.writeAwaitAnswers(f.AwaitAnswers)
	w.writeFails(f.Fails)
	w.writeSubbots(f.Subbots)
	w.writeGroups(f.Groups)
	w.writeUses(f.Uses)
	w.writeWorkflows(f.Workflows)
}

// buf is the output being written, with the quoting mode every string
// value is rendered for. In v1 mode (the default) a `"…"` literal keeps
// backslashes literally and cannot hold a quote or a newline, so such
// values go to a backtick raw string; a value that also holds a backtick
// has no v1 form at all and flips needsStrict, which makes Unparse render
// the file again in strict-escape mode.
type buf struct {
	strings.Builder
	strict      bool
	needsStrict bool
	// block lets a property writer give a value that holds a newline the
	// block-scalar form (`key: |` and the body indented under it) — the
	// multi-line form #1612 adds. It is on for every render but the
	// all-or-nothing retry (render): one value the form cannot carry turns
	// it off for the whole file.
	block bool
	// folded is set when a value holding a newline was written on ONE line
	// (a strict-escape `"…\n…"`). A strict render that folds anything is
	// discarded and run again with the block form off.
	folded bool
	// blockTail is set just after a block scalar's body was written: the
	// reader absorbs a blank line following the body into the value, so the
	// next blank line the section writers emit is suppressed (WriteByte /
	// WriteString).
	blockTail bool
	// last is the last byte written, what tells "this '\n' opens a blank
	// line" (the buffer already ends a line) from a line's own terminator.
	last byte
	// nested is set on the writer of a group body, whose text is indented
	// after the fact: a raw string spanning lines would have its
	// continuation lines indented too, changing the value, so a value with
	// a newline needs the strict form there — unless the block scalar
	// carries it (its lines are indented uniformly, which the strip prefix
	// undoes).
	nested bool
	// inline is the body of each Inline prompt of the file by name: a
	// property referring to one is written as that text, and the prompt is
	// not written as a declaration.
	inline map[string]string
}

// WriteByte is strings.Builder's, minus one byte: a blank line written
// immediately after a block scalar's body, which the reader would absorb
// into the value. Everything a line's terminator writes follows content, so
// a '\n' arriving when the buffer already ends a line is always such a
// separator.
func (b *buf) WriteByte(c byte) error {
	if b.blockTail {
		b.blockTail = false
		if c == '\n' && b.last == '\n' {
			return nil
		}
	}
	b.last = c
	return b.Builder.WriteByte(c)
}

// Write is strings.Builder's (what fmt.Fprintf reaches) with the same
// suppression as WriteByte.
func (b *buf) Write(p []byte) (int, error) {
	if b.blockTail {
		b.blockTail = false
		if b.last == '\n' {
			p = bytes.TrimPrefix(p, []byte("\n"))
		}
	}
	if len(p) == 0 {
		return 0, nil
	}
	b.last = p[len(p)-1]
	return b.Builder.Write(p)
}

// WriteString is strings.Builder's with the same suppression as WriteByte:
// the leading '\n' of a write that opens with a blank line (" \n  budget:",
// the separator before a workflow's edges) right after a block scalar's
// body.
func (b *buf) WriteString(s string) (int, error) {
	if b.blockTail {
		b.blockTail = false
		if b.last == '\n' {
			s = strings.TrimPrefix(s, "\n")
		}
	}
	if s == "" {
		return 0, nil
	}
	b.last = s[len(s)-1]
	return b.Builder.WriteString(s)
}

// inlineBodies indexes the Inline prompts of a file by name.
func inlineBodies(prompts []*ast.PromptDecl) map[string]string {
	var out map[string]string
	for _, p := range prompts {
		if p.Inline {
			if out == nil {
				out = map[string]string{}
			}
			out[p.Name] = p.Body
		}
	}
	return out
}

// declaredPrompts is the prompts written as `prompt <name>:` declarations —
// every prompt but the Inline ones, which their referencing property writes.
func declaredPrompts(prompts []*ast.PromptDecl) []*ast.PromptDecl {
	out := make([]*ast.PromptDecl, 0, len(prompts))
	for _, p := range prompts {
		if !p.Inline {
			out = append(out, p)
		}
	}
	return out
}

// writePromptRef writes a prompt-reference property: the text itself,
// quoted, for an Inline prompt; the name for a declared one.
func writePromptRef(b *buf, key, name string) {
	if body, ok := b.inline[name]; ok {
		writeQuotedProp(b, key, body)
		return
	}
	writeIdentProp(b, key, name)
}

// QuoteStrict renders v as the `"…"` literal the standard escapes read back
// as exactly v — the one form every value has under profile 2, and the
// form a profile-1 literal holding a backslash is re-spelled in when a file
// migrates.
func QuoteStrict(v string) string {
	return strictQuote(v)
}

// str renders v as a string literal the lexer reads back as exactly v.
func (b *buf) str(v string) string {
	if b.strict {
		if b.block && strings.Contains(v, "\n") && !strings.ContainsAny(v, "`\r") && !b.nested {
			// A raw string reads the same in every mode, strict included,
			// and keeps the value over its lines — the form for a value the
			// block scalar cannot carry (one whose trailing newline the
			// reader would not give back) and for the inline positions (a
			// list, a `with { … }` entry) the block scalar has no form for.
			// Gated on block like the block scalar itself: the all-or-
			// nothing retry renders without either multi-line form.
			return "`" + v + "`"
		}
		if strings.Contains(v, "\n") {
			// The value comes back on one line: render refuses the mix and
			// runs again without the block form, so the file folds as a
			// whole or not at all.
			b.folded = true
		}
		return strictQuote(v)
	}
	if !strings.ContainsAny(v, "\"\\\n\r") {
		return "\"" + v + "\""
	}
	// The lexer folds CRLF to LF before it reads anything, so no v1 form
	// carries a carriage return; only the strict escape does.
	multiLine := strings.ContainsAny(v, "\n\r")
	if !strings.Contains(v, "`") && !strings.Contains(v, "\r") && (!b.nested || !multiLine) {
		return "`" + v + "`"
	}
	b.needsStrict = true
	return strconv.Quote(v) // discarded: the file is rendered again in strict mode
}

// blockScalarable reports whether the `key: |` block scalar reads back as
// exactly v (parser.scanBlockScalar): the reader strips the indent the
// first content line sets — the TOTAL leading spaces of that line as
// written, the writer's indent plus the value's own — and closes every
// line with one newline, so v must hold a newline (else the quoted form is
// the form), end with one, hold no carriage return (the lexer folds CRLF
// before anything is read), open with content (blank lines before the
// first content line are dropped) at column 0 (a first line with its own
// leading spaces would pull the strip prefix past the writer's indent and
// read EVERY line back de-dented), and hold no whitespace-only line (one
// reads as a blank line — its spaces are lost). A value that fails this
// and holds a newline takes the raw string, or — when that cannot hold it
// either — is the fold #1612 refuses by name (canon.ErrRefused).
func blockScalarable(v string) bool {
	if !strings.Contains(v, "\n") || !strings.HasSuffix(v, "\n") ||
		strings.HasPrefix(v, "\n") || strings.ContainsRune(v, '\r') {
		return false
	}
	lines := strings.Split(v, "\n")
	if strings.Trim(lines[0], " \t") == "" {
		return false // a first line of only spaces reads as a dropped blank line
	}
	if leadingSpaces(lines[0]) != 0 {
		return false // the reader's strip prefix is the first line's TOTAL indent
	}
	for _, line := range lines[1 : len(lines)-1] {
		if line != "" && strings.Trim(line, " \t") == "" {
			return false
		}
	}
	return true
}

// leadingSpaces counts the spaces a line opens with — a tab is content, not
// indentation, here exactly as the block-scalar reader counts it.
func leadingSpaces(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}

// blockScalarOK reports whether the writer gives v the block-scalar form at
// a property line: the form is on for this render, the value is one the
// reader gives back exactly, and the mode calls for it — a strict render
// (whose only other multi-line form is the raw string, for values this
// form cannot carry), a group body (whose after-the-fact indentation a raw
// string would not survive), or a profile-1 value the raw string cannot
// hold (one with a backtick: today that flips the whole file to
// strict-escape and folds every other value).
func (b *buf) blockScalarOK(v string) bool {
	if !b.block || !blockScalarable(v) {
		return false
	}
	if b.strict || b.nested {
		return true
	}
	return strings.ContainsRune(v, '`')
}

// writeBlockScalar writes `indent+key: |` and v's lines one indent level
// under it — blank lines written blank, which is how the reader gives them
// back — then marks the tail so the blank line the next section opens with
// is not absorbed into the value.
func (b *buf) writeBlockScalar(indent, key, v string) {
	fmt.Fprintf(b, "%s%s: |\n", indent, key)
	body := indent + "  "
	lines := strings.Split(v, "\n")
	for _, line := range lines[:len(lines)-1] {
		if line == "" {
			b.WriteByte('\n')
			continue
		}
		b.WriteString(body)
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.blockTail = true
}

// strictQuote is the `"…"` form under `## strict-escape: on`: the escapes
// the lexer decodes are \\ \" \n \t \r \0; every other byte is copied
// as is, so only those need escaping.
func strictQuote(v string) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for _, r := range v {
		switch r {
		case '\\':
			sb.WriteString("\\\\")
		case '"':
			sb.WriteString("\\\"")
		case '\n':
			sb.WriteString("\\n")
		case '\r':
			sb.WriteString("\\r")
		case 0:
			sb.WriteString("\\0")
		default:
			sb.WriteRune(r)
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

// writeGroups renders `group NAME(params):` declarations: the members
// through the same writers as top-level nodes, indented one level after
// the fact, then the group's internal edges.
func (w *fileWriter) writeGroups(groups []*ast.GroupDecl) {
	for _, g := range groups {
		w.blankLine()
		if len(g.Params) > 0 {
			fmt.Fprintf(&w.b, "group %s(%s):\n", g.Name, strings.Join(g.Params, ", "))
		} else {
			fmt.Fprintf(&w.b, "group %s:\n", g.Name)
		}
		sub := &fileWriter{b: buf{strict: w.b.strict, block: w.b.block, nested: true, inline: w.b.inline}}
		sub.writeAgents(g.Agents)
		sub.writeJudges(g.Judges)
		sub.writeRouters(g.Routers)
		sub.writeHumans(g.Humans)
		sub.writeTools(g.Tools)
		sub.writeComputes(g.Computes)
		if sub.b.needsStrict {
			w.b.needsStrict = true
		}
		if sub.b.folded {
			w.b.folded = true
		}
		w.b.WriteString(indentBlock(sub.b.String(), "  "))
		// A member ending on a block scalar's body leaves the tail marked:
		// the separator before the group's edges must not land in the value.
		if sub.b.blockTail {
			w.b.blockTail = true
		}
		if len(g.Edges) > 0 {
			w.b.WriteByte('\n')
		}
		for _, e := range g.Edges {
			writeEdge(&w.b, e)
		}
	}
}

// writeUses renders `use GROUP as PREFIX [with { … }]` instantiations.
func (w *fileWriter) writeUses(uses []*ast.UseDecl) {
	for _, u := range uses {
		w.blankLine()
		fmt.Fprintf(&w.b, "use %s as %s", u.Group, u.Prefix)
		if len(u.With) > 0 {
			w.b.WriteString(" with {\n")
			for _, e := range u.With {
				fmt.Fprintf(&w.b, "  %s: %s,\n", e.Key, w.b.str(e.Value))
			}
			w.b.WriteString("}")
		}
		w.b.WriteByte('\n')
	}
}

// indentBlock prefixes every non-blank line of text with indent.
func indentBlock(text, indent string) string {
	var sb strings.Builder
	for _, line := range strings.SplitAfter(text, "\n") {
		if strings.TrimSpace(line) != "" {
			sb.WriteString(indent)
		}
		sb.WriteString(line)
	}
	return sb.String()
}

// fileWriter accumulates Unparse output and tracks blank-line state so
// each top-level section is separated by a single blank line — matching
// the legacy inline `needBlank`/`blankLine` mechanic byte-for-byte.
type fileWriter struct {
	b         buf
	needBlank bool
	// profile is the syntax profile the text is written in; from 2 the
	// head carries the `dsl: N` header.
	profile int
	// skipDirective drops the strict-escape directive from the comment
	// list: writeHead places it itself, or the header replaces it.
	skipDirective bool
	// writeDirective writes the strict-escape directive in the head — a
	// profile-1 file written strict.
	writeDirective bool
}

// ensureBody writes a no-op property under a declaration header that got
// no properties (a node added on the canvas and saved before it is filled
// in): a header with no indented body does not parse, and an empty
// description is what an absent one reads as, so the next save drops it.
func (w *fileWriter) ensureBody(mark int) {
	if w.b.Len() == mark {
		w.b.WriteString("  description: \"\"\n")
	}
}

// endBlock closes a block whose header was written at mark: when no
// property followed, a blank line separates the bare header from what
// comes next, which is how the parser tells an empty block from a body at
// the wrong indentation. An empty block is written, never omitted: the
// text carries the document as the author declared it, and whether an
// empty block changes the program is the compiler's call, not the
// writer's — today a `recovery:` block's presence is read by the
// verified-action checks, the others compile as their absence does.
func endBlock(b *buf, mark int) {
	if b.Len() == mark {
		b.WriteByte('\n')
	}
}

// blankLine emits a separator newline before the next section, unless
// this is the first section to write anything. Mirrors the closure that
// used to live inside Unparse — preserve the contract exactly so
// round-trip output stays byte-identical.
func (w *fileWriter) blankLine() {
	if w.needBlank {
		w.b.WriteByte('\n')
	}
	w.needBlank = true
}

// writeHead writes the file's head in the order its readers expect: the
// frontmatter block first (bundle.ParseFrontmatter wants the fence on the
// first non-blank line), then — a profile-1 file written strict — the
// escape directive, which the lexer reads among the first 32 lines before
// the first line of code, then the other comments, then, from profile 2,
// the `dsl: N` header on the first significant line (parser.ReadPreamble).
func (w *fileWriter) writeHead(comments []*ast.Comment, imports []*ast.ImportDecl) {
	comments = fileHeadComments(comments)
	fm := frontmatterLen(comments)
	// `first` runs through BOTH calls: the frontmatter fence and what
	// follows it are one run, and a paragraph break written under the
	// closing fence belongs to it.
	first := w.writeComments(comments[:fm], true)
	if w.writeDirective {
		w.writeComment(strictEscapeDirective)
		first = false
	}
	w.writeComments(comments[fm:], first)
	if w.profile > ast.DefaultProfile {
		if w.b.Len() > 0 {
			w.b.WriteByte('\n')
		}
		fmt.Fprintf(&w.b, "dsl: %d\n", w.profile)
		w.needBlank = true
	}
	// The imports follow the header (or the comments, in profile 1), one
	// per line, before any declaration — where the parser reads them.
	if len(imports) > 0 {
		if w.profile <= ast.DefaultProfile && w.b.Len() > 0 {
			w.b.WriteByte('\n')
		}
		for _, im := range imports {
			fmt.Fprintf(&w.b, "import %s\n", QuoteStrict(im.Path))
		}
		w.needBlank = true
	}
	if w.b.Len() > 0 {
		// A blank line closes the head. It is what tells the file's own
		// comments from the ones leading its first declaration, which the
		// writer emits right after them: glued together, the next parse
		// would read the whole run as the file's head and the comment
		// that described a declaration would stop travelling with it.
		w.needBlank = true
	}
}

// frontmatterLen is the number of leading comments that form the
// frontmatter block — the opening `---` fence through the closing one — or
// 0 when the comments do not open with one.
func frontmatterLen(comments []*ast.Comment) int {
	if len(comments) == 0 || strings.TrimSpace(comments[0].Text) != workflowfile.FrontmatterFence {
		return 0
	}
	for i := 1; i < len(comments); i++ {
		if strings.TrimSpace(comments[i].Text) == workflowfile.FrontmatterFence {
			return i + 1
		}
	}
	return 0
}

func (w *fileWriter) writeComments(comments []*ast.Comment, first bool) bool {
	for _, c := range comments {
		if w.skipDirective && parser.IsStrictEscapeDirective(c.Text) {
			continue
		}
		if c.Blank && !first {
			// The author's paragraph break inside the run. Never before
			// the first line of it: what separates the run from what
			// comes above is blankLine's business.
			w.b.WriteByte('\n')
		}
		w.writeComment(c.Text)
		first = false
	}
	return first
}

func (w *fileWriter) writeComment(text string) {
	w.blankLine()
	w.needBlank = false // comments don't need blank line between them
	w.b.WriteString(commentLine("", text))
	w.b.WriteByte('\n')
}

func (w *fileWriter) writeVars(vars *ast.VarsBlock) {
	if vars == nil {
		return
	}
	w.blankLine()
	writeVarsBlock(&w.b, vars, "")
}

func (w *fileWriter) writePresets(presets *ast.PresetsBlock) {
	if presets == nil {
		return
	}
	w.blankLine()
	writePresetsBlock(&w.b, presets, "")
}

func (w *fileWriter) writeAttachments(att *ast.AttachmentsBlock) {
	if att == nil {
		return
	}
	w.blankLine()
	writeAttachmentsBlock(&w.b, att, "")
}

func (w *fileWriter) writeSecrets(secrets *ast.SecretsBlock) {
	if secrets == nil {
		return
	}
	w.blankLine()
	writeSecretsBlock(&w.b, secrets, "")
}

func (w *fileWriter) writeMCPServers(servers []*ast.MCPServerDecl) {
	for _, s := range servers {
		w.blankLine()
		fmt.Fprintf(&w.b, "mcp_server %s:\n", s.Name)
		if s.Transport != ast.MCPTransportUnknown {
			writeProp(&w.b, "transport", s.Transport.String())
		}
		if s.Command != "" {
			writeQuotedProp(&w.b, "command", s.Command)
		}
		if len(s.Args) > 0 {
			fmt.Fprintf(&w.b, "  args: [%s]\n", quoteList(&w.b, s.Args))
		}
		if s.URL != "" {
			writeQuotedProp(&w.b, "url", s.URL)
		}
		if s.Auth != nil {
			writeMCPAuthBlock(&w.b, s.Auth)
		}
	}
}

func (w *fileWriter) writePrompts(prompts []*ast.PromptDecl) {
	for _, p := range prompts {
		w.blankLine()
		fmt.Fprintf(&w.b, "prompt %s:\n", p.Name)
		// The body is written in the lexer's canonical form — the only
		// form the text can carry: a blank line under a prompt header is
		// skipped when read, so writing one (or a trailing indented blank)
		// would put on disk a line that says nothing and re-reads as
		// something else than the document. A canvas body with a paragraph
		// break or an Enter after the last line lands as its canonical form,
		// which is what any reader of the file gets. A body the syntax cannot
		// carry at all (parser.CheckPromptBody) lands as its nearest form,
		// de-indented; Verify, which every production caller runs on this
		// text, refuses it by name.
		body := parser.CanonicalPromptBodyIn(w.profile, p.Body)
		if body == "" {
			// A bare header IS the empty prompt; an indented blank line
			// would be neither a body nor a valid empty form.
			continue
		}
		for _, line := range strings.Split(body, "\n") {
			if line == "" {
				// A paragraph break, which only profile 2's canonical form
				// holds: written blank, never indented.
				w.b.WriteByte('\n')
				continue
			}
			w.b.WriteString("  ")
			w.b.WriteString(line)
			w.b.WriteByte('\n')
		}
	}
}

func (w *fileWriter) writeSchemas(schemas []*ast.SchemaDecl) {
	for _, s := range schemas {
		w.blankLine()
		fmt.Fprintf(&w.b, "schema %s:\n", s.Name)
		for _, field := range s.Fields {
			w.b.WriteString("  ")
			w.b.WriteString(field.Name)
			w.b.WriteString(": ")
			w.b.WriteString(field.Type.String())
			writeEnumConstraint(&w.b, field.EnumValues)
			w.b.WriteByte('\n')
		}
	}
}

func (w *fileWriter) writeCursors(cursors []*ast.CursorDecl) {
	for _, c := range cursors {
		w.blankLine()
		writeCursorDecl(&w.b, c)
	}
}

// writeSupervisors renders top-level `supervisor NAME:` declarations.
func (w *fileWriter) writeSupervisors(supervisors []*ast.SupervisorDecl) {
	for _, s := range supervisors {
		w.blankLine()
		fmt.Fprintf(&w.b, "supervisor %s:\n", s.Name)
		if len(s.Watches) > 0 {
			fmt.Fprintf(&w.b, "  watches: [%s]\n", strings.Join(s.Watches, ", "))
		}
		if s.Model != "" {
			writeQuotedProp(&w.b, "model", s.Model)
		}
		if s.System != "" {
			writePromptRef(&w.b, "system", s.System)
		}
		if s.Cooldown != "" {
			writeQuotedProp(&w.b, "cooldown", s.Cooldown)
		}
		if s.MaxEvals != 0 {
			fmt.Fprintf(&w.b, "  max_evals: %d\n", s.MaxEvals)
		}
		if len(s.Monitors) > 0 {
			quoted := make([]string, len(s.Monitors))
			for i, m := range s.Monitors {
				quoted[i] = w.b.str(m)
			}
			fmt.Fprintf(&w.b, "  monitors: [%s]\n", strings.Join(quoted, ", "))
		}
	}
}

func (w *fileWriter) writeAgents(agents []*ast.AgentDecl) {
	for _, a := range agents {
		w.blankLine()
		fmt.Fprintf(&w.b, "agent %s:\n", a.Name)
		mark := w.b.Len()
		if a.Description != "" {
			writeQuotedProp(&w.b, "description", a.Description)
		}
		if a.MCP != nil {
			writeMCPConfigBlock(&w.b, a.MCP, "  ")
		}
		writeAgentFields(&w.b, llmFields{
			Model: a.Model, Backend: a.Backend, Provider: a.Provider, Command: a.Command,
			Input: a.Input, Output: a.Output, Publish: a.Publish, ArtifactLabels: a.ArtifactLabels,
			Deliverables: a.Deliverables,
			System:       a.System, User: a.User, Session: a.Session, SessionSlot: a.SessionSlot,
			Tools: a.Tools, ToolPolicy: a.ToolPolicy, Capabilities: a.Capabilities, Skills: a.Skills,
			ToolMaxSteps: a.ToolMaxSteps, MaxTokens: a.MaxTokens, ReasoningEffort: a.ReasoningEffort,
			Timeout:  a.Timeout,
			Readonly: a.Readonly, FullAccess: a.FullAccess, Images: a.Images, Interaction: a.Interaction, InteractionPrompt: a.InteractionPrompt,
			InteractionModel: a.InteractionModel, Await: a.Await,
			Compress: a.Compress, AutoMemory: a.AutoMemory, AmbientContext: a.AmbientContext, Codemode: codemodeShortMode(a.Codemode), Permission: a.Permission,
			Allow: a.Allow, Ask: a.Ask, Deny: a.Deny, Needs: a.Needs,
		})
		if a.Compaction != nil {
			writeCompaction(&w.b, a.Compaction, "  ", false)
		}
		if a.Memory != nil {
			writeMemory(&w.b, a.Memory, "  ", false)
		}
		writeCodemodeBlock(&w.b, a.Codemode, "  ")
		writeSandboxBlock(&w.b, a.Sandbox, "  ")
		if a.Cursors != nil {
			writeCursorsBlock(&w.b, a.Cursors, "  ")
		}
		writeFallbacksBlock(&w.b, a.Fallbacks, "  ")
		w.ensureBody(mark)
	}
}

func (w *fileWriter) writeJudges(judges []*ast.JudgeDecl) {
	for _, j := range judges {
		w.blankLine()
		fmt.Fprintf(&w.b, "judge %s:\n", j.Name)
		mark := w.b.Len()
		if j.Description != "" {
			writeQuotedProp(&w.b, "description", j.Description)
		}
		if j.MCP != nil {
			writeMCPConfigBlock(&w.b, j.MCP, "  ")
		}
		writeAgentFields(&w.b, llmFields{
			Model: j.Model, Backend: j.Backend, Provider: j.Provider, Command: j.Command,
			Input: j.Input, Output: j.Output, Publish: j.Publish, ArtifactLabels: j.ArtifactLabels,
			Deliverables: j.Deliverables,
			System:       j.System, User: j.User, Session: j.Session, SessionSlot: j.SessionSlot,
			Tools: j.Tools, ToolPolicy: j.ToolPolicy, Capabilities: j.Capabilities, Skills: j.Skills,
			ToolMaxSteps: j.ToolMaxSteps, MaxTokens: j.MaxTokens, ReasoningEffort: j.ReasoningEffort,
			Timeout:  j.Timeout,
			Readonly: j.Readonly, FullAccess: j.FullAccess, Images: j.Images, Interaction: j.Interaction, InteractionPrompt: j.InteractionPrompt,
			InteractionModel: j.InteractionModel, Await: j.Await,
			Compress: j.Compress, AutoMemory: j.AutoMemory, AmbientContext: j.AmbientContext, Codemode: codemodeShortMode(j.Codemode), Permission: j.Permission,
			Allow: j.Allow, Ask: j.Ask, Deny: j.Deny, Needs: j.Needs,
		})
		if j.Compaction != nil {
			writeCompaction(&w.b, j.Compaction, "  ", false)
		}
		if j.Memory != nil {
			writeMemory(&w.b, j.Memory, "  ", false)
		}
		writeCodemodeBlock(&w.b, j.Codemode, "  ")
		writeSandboxBlock(&w.b, j.Sandbox, "  ")
		if j.Cursors != nil {
			writeCursorsBlock(&w.b, j.Cursors, "  ")
		}
		writeFallbacksBlock(&w.b, j.Fallbacks, "  ")
		w.ensureBody(mark)
	}
}

func (w *fileWriter) writeRouters(routers []*ast.RouterDecl) {
	for _, r := range routers {
		w.blankLine()
		fmt.Fprintf(&w.b, "router %s:\n", r.Name)
		if r.Description != "" {
			writeQuotedProp(&w.b, "description", r.Description)
		}
		writeProp(&w.b, "mode", r.Mode.String())
		if r.Mode == ast.RouterLLM {
			if r.Model != "" {
				writeQuotedProp(&w.b, "model", r.Model)
			}
			if r.Backend != "" {
				writeQuotedProp(&w.b, "backend", r.Backend)
			}
			if r.Provider != "" {
				writeQuotedProp(&w.b, "provider", r.Provider)
			}
			if r.System != "" {
				writePromptRef(&w.b, "system", r.System)
			}
			if r.User != "" {
				writePromptRef(&w.b, "user", r.User)
			}
			if r.Multi {
				writeProp(&w.b, "multi", "true")
			}
			if r.ReasoningEffort != "" {
				writeReasoningEffortProp(&w.b, r.ReasoningEffort)
			}
		}
		if r.Mode == ast.RouterFanOutEach {
			if r.Over != "" {
				writeQuotedProp(&w.b, "over", r.Over)
			}
			if r.As != "" {
				writeIdentProp(&w.b, "as", r.As)
			}
			if r.Key != "" {
				writeIdentProp(&w.b, "key", r.Key)
			}
			if r.DependsOn != "" {
				writeIdentProp(&w.b, "depends_on", r.DependsOn)
			}
		}
		if len(r.Needs) > 0 {
			fmt.Fprintf(&w.b, "  needs: [%s]\n", strings.Join(r.Needs, ", "))
		}
	}
}

func (w *fileWriter) writeHumans(humans []*ast.HumanDecl) {
	for _, h := range humans {
		w.blankLine()
		fmt.Fprintf(&w.b, "human %s:\n", h.Name)
		mark := w.b.Len()
		if h.Description != "" {
			writeQuotedProp(&w.b, "description", h.Description)
		}
		if h.Input != "" {
			writeProp(&w.b, "input", h.Input)
		}
		if h.Output != "" {
			writeProp(&w.b, "output", h.Output)
		}
		if h.Publish != "" {
			writeProp(&w.b, "publish", h.Publish)
		}
		writeArtifactLabels(&w.b, h.ArtifactLabels, "  ")
		// Only the ZERO is skipped. A human node with no `interaction:`
		// parses to InteractionNone, which the compiler reads as the
		// node's default (ir/compile.go) — writing that zero back as
		// `interaction: none` made the writer's own output parse to a
		// document it would then write differently. An explicit
		// `interaction: human` is NOT the zero and is not the same
		// thing either: under a workflow-level `interaction:` default it
		// PINS the node to human, and dropping it changed the program.
		if h.Interaction != ast.InteractionNone {
			writeProp(&w.b, "interaction", h.Interaction.String())
		}
		if h.InteractionPrompt != "" {
			writeProp(&w.b, "interaction_prompt", h.InteractionPrompt)
		}
		if h.InteractionModel != "" {
			writeQuotedProp(&w.b, "interaction_model", h.InteractionModel)
		}
		if h.Instructions != "" {
			writePromptRef(&w.b, "instructions", h.Instructions)
		}
		if h.MinAnswers > 0 {
			fmt.Fprintf(&w.b, "  min_answers: %d\n", h.MinAnswers)
		}
		if h.Model != "" {
			writeQuotedProp(&w.b, "model", h.Model)
		}
		if h.System != "" {
			writePromptRef(&w.b, "system", h.System)
		}
		if h.ReviewURL != "" {
			writeQuotedProp(&w.b, "review_url", h.ReviewURL)
		}
		if h.Posture != "" {
			writeProp(&w.b, "posture", h.Posture)
		}
		if h.MergeStrategy != "" {
			writeProp(&w.b, "merge_strategy", h.MergeStrategy)
		}
		if h.MergeInto != "" {
			writeQuotedProp(&w.b, "merge_into", h.MergeInto)
		}
		if h.MaxTurns > 0 {
			fmt.Fprintf(&w.b, "  max_turns: %d\n", h.MaxTurns)
		}
		if h.Await != ast.AwaitNone {
			writeProp(&w.b, "await", h.Await.String())
		}
		w.ensureBody(mark)
	}
}

func (w *fileWriter) writeTools(tools []*ast.ToolNodeDecl) {
	for _, t := range tools {
		w.blankLine()
		fmt.Fprintf(&w.b, "tool %s:\n", t.Name)
		mark := w.b.Len()
		if t.Description != "" {
			writeQuotedProp(&w.b, "description", t.Description)
		}
		if t.Command != "" {
			writeQuotedProp(&w.b, "command", t.Command)
		}
		if t.Script != "" {
			writeQuotedProp(&w.b, "script", t.Script)
		}
		if t.Language != "" {
			writeProp(&w.b, "language", t.Language)
		}
		// Beside the recipe it governs (ADR-130). Dropping this line is the
		// silent failure of the property: the body reads the same, the node
		// no longer declines, and the engine expands text the author
		// declared verbatim with no diff to see.
		if t.EnvExpansion != "" {
			writeProp(&w.b, "env_expansion", t.EnvExpansion)
		}
		// Connector action (ADR-098), written in the order an author reads it:
		// what is called, with what credential, with which arguments.
		// Both through the quoting path, like every other name-shaped field:
		// the AST is also built programmatically (the JSON round trip, the
		// studio editor, a refactoring tool), where nothing stops a space or a
		// dot-less word landing in either. Written bare, `action: "forgejo
		// issue comment"` came back out as three tokens — `Action` truncated
		// to "forgejo" and `issue` read as an unknown tool property — so a
		// save turned one C260 into a mangled node plus a diagnostic about
		// text the author never wrote.
		if t.Action != "" {
			writeActionIDProp(&w.b, "action", t.Action)
		}
		if t.Connection != "" {
			writeIdentProp(&w.b, "connection", t.Connection)
		}
		if len(t.Params) > 0 {
			w.b.WriteString("  params:\n")
			for _, p := range t.Params {
				// The AUTHORED order, not a sorted one: a `.bot` is read and
				// diffed by humans, and reshuffling an author's arguments on
				// every round trip would make every regeneration a diff.
				//
				// The KEY is quoted when it is not an identifier, like the
				// value beside it. A parameter key is the vendor's wire name —
				// `user-id`, `status-types`, 22 of them in the shipped Forgejo
				// package — and written bare it came back out as `user-id: "1"`,
				// which re-parses as a param named `user` with value `id` plus
				// two diagnostics. unparse.Verify then refuses the save naming
				// generated text rather than the field. The AST also arrives
				// from the JSON transport, where nothing constrains the shape.
				writeStrProp(&w.b, "    ", identOrStr(&w.b, p.Key), p.Value)
			}
		}
		// Quoted when they are not a bare scalar, for the same reason
		// `action:` and `connection:` above are: the AST also arrives from the
		// JSON transport, where nothing constrains either field. Written bare,
		// `timeout: {{vars.t}}` re-parsed to the empty string (the value LOST)
		// and `retry: 3 times` truncated to `3` — a save that either changes
		// the value in silence or is refused by unparse.Verify pointing at
		// generated text. `30s` and `3` stay bare: they are what an author
		// writes, and quoting them would move every diff for no change.
		if t.Retry != "" {
			writeScalarTextProp(&w.b, "retry", t.Retry)
		}
		if t.Timeout != "" {
			writeScalarTextProp(&w.b, "timeout", t.Timeout)
		}
		if t.Input != "" {
			writeProp(&w.b, "input", t.Input)
		}
		if t.Output != "" {
			writeProp(&w.b, "output", t.Output)
		}
		if t.Publish != "" {
			writeProp(&w.b, "publish", t.Publish)
		}
		writeArtifactLabels(&w.b, t.ArtifactLabels, "  ")
		writeDeliverables(&w.b, t.Deliverables, "  ")
		if t.Await != ast.AwaitNone {
			writeProp(&w.b, "await", t.Await.String())
		}
		if t.Compress != "" {
			writeProp(&w.b, "compress", t.Compress)
		}
		if t.Permission != "" {
			writeProp(&w.b, "permission", t.Permission)
		}
		if len(t.Needs) > 0 {
			fmt.Fprintf(&w.b, "  needs: [%s]\n", strings.Join(t.Needs, ", "))
		}
		// The declared-list rule of #1801, on a tool node too (ADR-151):
		// nil writes nothing (inherit the workflow's), a declared empty list
		// writes `capabilities: []` — dropping it would turn a declared
		// no-grant back into an inheritance on the round trip.
		if t.Capabilities != nil {
			fmt.Fprintf(&w.b, "  capabilities: [%s]\n", refList(&w.b, t.Capabilities))
		}
		// Verified Action quad (ADR-044).
		if t.Goal != "" {
			writeQuotedProp(&w.b, "goal", t.Goal)
		}
		if t.Postcondition != "" {
			writeQuotedProp(&w.b, "postcondition", t.Postcondition)
		}
		if t.Policy != "" {
			writeProp(&w.b, "policy", t.Policy)
		}
		if t.ParallelSafe {
			writeProp(&w.b, "parallel_safe", "true")
		}
		if t.Recovery != nil {
			writeRecoveryBlock(&w.b, t.Recovery, "  ")
		}
		writeSandboxBlock(&w.b, t.Sandbox, "  ")
		w.ensureBody(mark)
	}
}

// writeRecoveryBlock serialises a tool node's recovery: block (ADR-044).
func writeRecoveryBlock(b *buf, r *ast.RecoveryBlock, indent string) {
	if r == nil {
		return
	}
	fmt.Fprintf(b, "%srecovery:\n", indent)
	defer endBlock(b, b.Len())
	inner := indent + "  "
	if r.MaxRepairAttempts > 0 {
		fmt.Fprintf(b, "%smax_repair_attempts: %d\n", inner, r.MaxRepairAttempts)
	}
	if r.MaxAgentAttempts > 0 {
		fmt.Fprintf(b, "%smax_agent_attempts: %d\n", inner, r.MaxAgentAttempts)
	}
	if r.Model != "" {
		writeStrProp(b, inner, "model", r.Model)
	}
	if len(r.AgentTools) > 0 {
		fmt.Fprintf(b, "%sagent_tools: [%s]\n", inner, refList(b, r.AgentTools))
	}
}

func (w *fileWriter) writeSubbots(subbots []*ast.SubbotDecl) {
	for _, s := range subbots {
		w.blankLine()
		fmt.Fprintf(&w.b, "subbot %s:\n", s.Name)
		mark := w.b.Len()
		if s.Description != "" {
			writeQuotedProp(&w.b, "description", s.Description)
		}
		if s.Source != "" {
			writeQuotedProp(&w.b, "source", s.Source)
		}
		if len(s.With) > 0 {
			w.b.WriteString("  with {\n")
			for _, e := range s.With {
				fmt.Fprintf(&w.b, "    %s: %s,\n", e.Key, w.b.str(e.Value))
			}
			w.b.WriteString("  }\n")
		}
		if s.Output != "" {
			writeProp(&w.b, "output", s.Output)
		}
		if len(s.Needs) > 0 {
			fmt.Fprintf(&w.b, "  needs: [%s]\n", strings.Join(s.Needs, ", "))
		}
		if s.Isolated {
			writeProp(&w.b, "isolated", "true")
		}
		if s.AutoMerge {
			writeProp(&w.b, "auto_merge", "true")
		}
		if s.MergeStrategy != "" {
			writeProp(&w.b, "merge_strategy", s.MergeStrategy)
		}
		if s.MergeInto != "" {
			writeQuotedProp(&w.b, "merge_into", s.MergeInto)
		}
		w.ensureBody(mark)
	}
}

func (w *fileWriter) writeComputes(computes []*ast.ComputeDecl) {
	for _, c := range computes {
		w.blankLine()
		fmt.Fprintf(&w.b, "compute %s:\n", c.Name)
		mark := w.b.Len()
		if c.Description != "" {
			writeQuotedProp(&w.b, "description", c.Description)
		}
		if c.Input != "" {
			writeProp(&w.b, "input", c.Input)
		}
		if c.Output != "" {
			writeProp(&w.b, "output", c.Output)
		}
		if c.Publish != "" {
			writeProp(&w.b, "publish", c.Publish)
		}
		writeArtifactLabels(&w.b, c.ArtifactLabels, "  ")
		if c.Await != ast.AwaitNone {
			writeProp(&w.b, "await", c.Await.String())
		}
		if len(c.Expr) > 0 {
			w.b.WriteString("  expr:\n")
			for _, e := range c.Expr {
				writeStrProp(&w.b, "    ", e.Key, e.Expr)
			}
		}
		w.ensureBody(mark)
	}
}

func (w *fileWriter) writeEmits(emits []*ast.EmitDecl) {
	for _, e := range emits {
		w.blankLine()
		fmt.Fprintf(&w.b, "emit %s:\n", e.Name)
		mark := w.b.Len()
		if e.Description != "" {
			writeQuotedProp(&w.b, "description", e.Description)
		}
		if e.Event != "" {
			writeQuotedProp(&w.b, "event", e.Event)
		}
		if len(e.With) > 0 {
			w.b.WriteString("  with {\n")
			for _, entry := range e.With {
				fmt.Fprintf(&w.b, "    %s: %s,\n", entry.Key, w.b.str(entry.Value))
			}
			w.b.WriteString("  }\n")
		}
		w.ensureBody(mark)
	}
}

func (w *fileWriter) writeWaits(waits []*ast.WaitDecl) {
	for _, wt := range waits {
		w.blankLine()
		fmt.Fprintf(&w.b, "wait %s:\n", wt.Name)
		mark := w.b.Len()
		if wt.Description != "" {
			writeQuotedProp(&w.b, "description", wt.Description)
		}
		if wt.Event != "" {
			writeQuotedProp(&w.b, "event", wt.Event)
		}
		if wt.Timeout != "" {
			writeQuotedProp(&w.b, "timeout", wt.Timeout)
		}
		if wt.Output != "" {
			writeProp(&w.b, "output", wt.Output)
		}
		w.ensureBody(mark)
	}
}

func (w *fileWriter) writeAwaitAnswers(decls []*ast.AwaitAnswersDecl) {
	for _, aa := range decls {
		w.blankLine()
		fmt.Fprintf(&w.b, "await_answers %s:\n", aa.Name)
		mark := w.b.Len()
		if aa.Description != "" {
			writeQuotedProp(&w.b, "description", aa.Description)
		}
		if aa.From != "" {
			writeProp(&w.b, "from", aa.From)
		}
		if aa.Timeout != "" {
			writeQuotedProp(&w.b, "timeout", aa.Timeout)
		}
		w.ensureBody(mark)
	}
}

func (w *fileWriter) writeFails(decls []*ast.FailDecl) {
	for _, fd := range decls {
		w.blankLine()
		fmt.Fprintf(&w.b, "fail %s:\n", fd.Name)
		mark := w.b.Len()
		if fd.Description != "" {
			writeQuotedProp(&w.b, "description", fd.Description)
		}
		if fd.Code != "" {
			// Read as a string or an identifier (expectStringOrIdentLine):
			// bare when it is one name, quoted otherwise.
			writeProp(&w.b, "code", identOrStr(&w.b, fd.Code))
		}
		if fd.Message != "" {
			writeQuotedProp(&w.b, "message", fd.Message)
		}
		if fd.Resumable {
			writeProp(&w.b, "resumable", "true")
		}
		w.ensureBody(mark)
	}
}

func (w *fileWriter) writeWorkflows(workflows []*ast.WorkflowDecl) {
	for _, wf := range workflows {
		w.blankLine()
		fmt.Fprintf(&w.b, "workflow %s:\n", wf.Name)

		// Written when present, empty or not — the same rule as the
		// top-level blocks (an omitted empty block would be deleted from
		// the file by a save of an unrelated field).
		if wf.Vars != nil {
			writeVarsBlock(&w.b, wf.Vars, "  ")
		}
		if wf.Attachments != nil {
			writeAttachmentsBlock(&w.b, wf.Attachments, "  ")
		}
		if wf.BusinessStores != nil {
			w.b.WriteString("  business_stores:\n")
			if len(wf.BusinessStores) == 0 {
				w.b.WriteByte('\n')
			}
			for _, declaration := range wf.BusinessStores {
				fmt.Fprintf(&w.b, "    %s:\n", w.b.str(declaration.ID))
				if declaration.Kind != "" {
					writeStrProp(&w.b, "      ", "kind", declaration.Kind)
				}
				if declaration.Namespace != "" {
					writeStrProp(&w.b, "      ", "namespace", declaration.Namespace)
				}
				if declaration.Required != nil {
					fmt.Fprintf(&w.b, "      required: %t\n", *declaration.Required)
				}
			}
		}
		if wf.MCP != nil {
			writeMCPConfigBlock(&w.b, wf.MCP, "  ")
		}

		if wf.DefaultBackend != "" {
			writeQuotedProp(&w.b, "default_backend", wf.DefaultBackend)
		}

		if wf.Interaction != nil {
			writeProp(&w.b, "interaction", wf.Interaction.String())
		}

		if len(wf.ToolPolicy) > 0 {
			fmt.Fprintf(&w.b, "  tool_policy: [%s]\n", refList(&w.b, wf.ToolPolicy))
		}

		// Declared like a node's (see writeAgentFields): `capabilities: []`
		// is written back so the workflow's explicit empty grant round-trips.
		if wf.Capabilities != nil {
			fmt.Fprintf(&w.b, "  capabilities: [%s]\n", refList(&w.b, wf.Capabilities))
		}
		if len(wf.Skills) > 0 {
			fmt.Fprintf(&w.b, "  skills: [%s]\n", quoteList(&w.b, wf.Skills))
		}

		if wf.Worktree != "" {
			writeProp(&w.b, "worktree", wf.Worktree)
		}

		if wf.Compress != "" {
			writeProp(&w.b, "compress", wf.Compress)
		}

		if wf.AutoMemory != "" {
			writeProp(&w.b, "auto_memory", wf.AutoMemory)
		}

		if wf.AmbientContext != "" {
			writeProp(&w.b, "ambient_context", wf.AmbientContext)
		}

		if m := codemodeShortMode(wf.Codemode); m != "" {
			writeProp(&w.b, "codemode", m)
		}

		if wf.LoopBudgetGuard != "" {
			writeProp(&w.b, "loop_budget_guard", wf.LoopBudgetGuard)
		}

		if wf.RepoDevbox != "" {
			writeProp(&w.b, "repo_devbox", wf.RepoDevbox)
		}

		if wf.WorkspaceCheckpoint != "" {
			writeProp(&w.b, "workspace_checkpoint", wf.WorkspaceCheckpoint)
		}

		if wf.Permission != "" {
			writeProp(&w.b, "permission", wf.Permission)
		}
		if len(wf.Allow) > 0 {
			fmt.Fprintf(&w.b, "  allow: [%s]\n", quoteList(&w.b, wf.Allow))
		}
		if len(wf.Ask) > 0 {
			fmt.Fprintf(&w.b, "  ask: [%s]\n", quoteList(&w.b, wf.Ask))
		}
		if len(wf.Deny) > 0 {
			fmt.Fprintf(&w.b, "  deny: [%s]\n", quoteList(&w.b, wf.Deny))
		}

		writeCodemodeBlock(&w.b, wf.Codemode, "  ")
		writeSandboxBlock(&w.b, wf.Sandbox, "  ")

		if wf.Entry != "" {
			w.b.WriteString("\n")
			fmt.Fprintf(&w.b, "  entry: %s\n", wf.Entry)
		}
		if wf.Contract != "" {
			writeIdentProp(&w.b, "contract", wf.Contract)
		}

		if wf.Budget != nil {
			writeBudget(&w.b, wf.Budget)
		}

		if wf.Resources != nil {
			writeResources(&w.b, wf.Resources)
		}

		if wf.Compaction != nil {
			writeCompaction(&w.b, wf.Compaction, "  ", true)
		}

		for _, e := range wf.Edges {
			w.b.WriteByte('\n')
			writeEdge(&w.b, e)
		}
	}
}

func writeProp(b *buf, key, value string) {
	fmt.Fprintf(b, "  %s: %s\n", key, value)
}

func writeQuotedProp(b *buf, key, value string) {
	writeStrProp(b, "  ", key, value)
}

// writeStrProp emits the `indent+key: value` line, giving a value that
// holds a newline the block-scalar form when the render carries one
// (buf.blockScalarOK) — `key: |` and the body indented under it — instead
// of the one escaped line strict-escape would make of it (#1612).
func writeStrProp(b *buf, indent, key, value string) {
	if b.blockScalarOK(value) {
		b.writeBlockScalar(indent, key, value)
		return
	}
	fmt.Fprintf(b, "%s%s: %s\n", indent, key, b.str(value))
}

// writeIdentProp emits an identifier-shaped property (input, output,
// publish, system, user, …). Iterion's grammar requires these to be
// bare identifiers — but the AST is also constructed programmatically
// (JSON round-trip, refactoring tools) where nothing forbids stuffing
// a space or punctuation into the field. If we wrote those values
// unquoted via writeProp, the round-trip Unparse → Parse would fail
// with a cryptic lexer error far away from the offending field. Quote
// the fallback so the malformed value at least round-trips into a
// TokenString the parser can complain about precisely.
// writeActionIDProp is writeIdentProp for an operation id, which is DOTTED
// (`forgejo.issue.comment`) and so is not a bare identifier. Each segment has
// to be one; anything else is quoted, which the parser reads back as the
// literal id — deliberately, so an author who writes it quoted is not
// corrected for being unambiguous.
func writeActionIDProp(b *buf, key, value string) {
	for _, seg := range strings.Split(value, ".") {
		if !isBareIdent(seg) {
			writeQuotedProp(b, key, value)
			return
		}
	}
	writeProp(b, key, value)
}

func writeIdentProp(b *buf, key, value string) {
	if isBareIdent(value) {
		writeProp(b, key, value)
		return
	}
	writeQuotedProp(b, key, value)
}

// writeScalarTextProp emits a property the parser reads with
// expectScalarText — a bare scalar (`30s`, `3`, `never`) or a quoted string.
// Bare is kept for the shapes that re-read as themselves, so a duration does
// not gain quotes on every save; anything else is quoted, because bare it
// would come back TRUNCATED at the first space or, for a `{{…}}` template,
// not at all.
func writeScalarTextProp(b *buf, key, value string) {
	if isBareScalarText(value) {
		writeProp(b, key, value)
		return
	}
	writeQuotedProp(b, key, value)
}

// isBareScalarText reports whether value re-parses to itself unquoted: an
// identifier, or a number optionally carrying an adjacent unit — the two
// forms expectScalarText reassembles (`30s` reaches it as an int and an
// ident the lexer split at a boundary with no space in it).
func isBareScalarText(s string) bool {
	if isBareIdent(s) {
		return true
	}
	rs := []rune(s)
	i := 0
	for i < len(rs) && unicode.IsDigit(rs[i]) {
		i++
	}
	if i == 0 {
		return false
	}
	if i < len(rs) && rs[i] == '.' {
		j := i + 1
		for j < len(rs) && unicode.IsDigit(rs[j]) {
			j++
		}
		if j == i+1 {
			return false // `3.` is not a float the lexer produces
		}
		i = j
	}
	if i == len(rs) {
		return true
	}
	return isBareIdent(string(rs[i:]))
}

// writeArtifactLabels renders `artifact_labels: [a, b]` — the labels a
// published artifact is tagged with (ADR on artifact labels); a label is
// written bare when it is an identifier and quoted otherwise, and the tool
// list parser reads a quoted element back as the literal name.
func writeArtifactLabels(b *buf, labels []string, indent string) {
	if len(labels) == 0 {
		return
	}
	items := make([]string, len(labels))
	for i, l := range labels {
		items[i] = identOrStr(b, l)
	}
	fmt.Fprintf(b, "%sartifact_labels: [%s]\n", indent, strings.Join(items, ", "))
}

// writeDeliverables renders `deliverables: ["report.md"]` — the files the
// node produces that the run collects. Every element is QUOTED: a path is a
// string in this list, and `out/report.md` is no identifier (the string
// list parser reads a bare word too, but writing a path bare would make the
// round-trip depend on what the path happens to contain).
func writeDeliverables(b *buf, paths []string, indent string) {
	if len(paths) == 0 {
		return
	}
	items := make([]string, len(paths))
	for i, p := range paths {
		items[i] = b.str(p)
	}
	fmt.Fprintf(b, "%sdeliverables: [%s]\n", indent, strings.Join(items, ", "))
}

// identOrStr renders v bare when it is an identifier and as a string
// literal otherwise — for properties the parser reads as either.
func identOrStr(b *buf, v string) string {
	if isBareIdent(v) {
		return v
	}
	return b.str(v)
}

// isBareIdent reports whether the lexer reads s as one identifier — its
// start and part runes and its length cap, nameProblem — so it can be
// written bare.
func isBareIdent(s string) bool {
	return nameProblem(s) == ""
}

// writeReasoningEffortProp emits a reasoning_effort field. Bare enum
// values are written unquoted; env-substituted forms ("${VAR:-max}")
// are quoted so the parser routes them through the TokenString branch
// on a re-parse.
func writeReasoningEffortProp(b *buf, value string) {
	if ir.IsEnvSubstitutedEffort(value) {
		writeQuotedProp(b, "reasoning_effort", value)
		return
	}
	writeProp(b, "reasoning_effort", value)
}

func writeVarsBlock(b *buf, vars *ast.VarsBlock, indent string) {
	fmt.Fprintf(b, "%svars:\n", indent)
	defer endBlock(b, b.Len())
	for _, v := range vars.Fields {
		b.WriteString(indent)
		b.WriteString("  ")
		b.WriteString(v.Name)
		b.WriteString(": ")
		b.WriteString(v.Type.String())
		writeEnumConstraint(b, v.EnumValues)
		writeMatchingConstraint(b, v.Matching)
		if v.Default != nil {
			b.WriteString(" = ")
			writeLiteral(b, v.Default)
		}
		b.WriteByte('\n')
	}
}

// writeMatchingConstraint emits ` [matching: "<re>"]` after a type for a var
// declaration. No-op on an empty pattern, which is the unconstrained state.
func writeMatchingConstraint(b *buf, pattern string) {
	if pattern == "" {
		return
	}
	fmt.Fprintf(b, " [matching: %s]", b.str(pattern))
}

// writeEnumConstraint emits ` [enum: "a", "b"]` after a type for schema
// fields and var declarations alike. No-op on an empty value set.
func writeEnumConstraint(b *buf, vals []string) {
	if len(vals) == 0 {
		return
	}
	b.WriteString(" [enum: ")
	for i, v := range vals {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(b, "%s", b.str(v))
	}
	b.WriteByte(']')
}

func writeSecretsBlock(b *buf, sb *ast.SecretsBlock, indent string) {
	fmt.Fprintf(b, "%ssecrets:\n", indent)
	defer endBlock(b, b.Len())
	for _, s := range sb.Fields {
		// Short form when only a value is set; block form when egress
		// hosts, file materialisation, env wiring, or a description
		// accompany it.
		hasProps := s.As != "" || s.MountPath != "" || s.Env != "" || len(s.Hosts) > 0 || len(s.Sinks) > 0 || s.Description != ""
		if !hasProps && b.blockScalarOK(s.Value) {
			b.writeBlockScalar(indent+"  ", s.Name, s.Value)
			continue
		}
		b.WriteString(indent)
		b.WriteString("  ")
		b.WriteString(s.Name)
		if !hasProps {
			fmt.Fprintf(b, ": %s\n", b.str(s.Value))
			continue
		}
		b.WriteString(":\n")
		if s.Value != "" {
			writeStrProp(b, indent+"    ", "value", s.Value)
		}
		if s.As != "" {
			fmt.Fprintf(b, "%s    as: %s\n", indent, s.As)
		}
		if s.MountPath != "" {
			writeStrProp(b, indent+"    ", "mount_path", s.MountPath)
		}
		if s.Env != "" {
			writeStrProp(b, indent+"    ", "env", s.Env)
		}
		if s.Optional {
			fmt.Fprintf(b, "%s    optional: true\n", indent)
		}
		if len(s.Hosts) > 0 {
			fmt.Fprintf(b, "%s    hosts: [%s]\n", indent, quoteList(b, s.Hosts))
		}
		if len(s.Sinks) > 0 {
			// Sink names are identifiers of a closed vocabulary, read as
			// strings or identifiers (parseStringList): each written bare when
			// it is one name, quoted otherwise, so a name outside the
			// vocabulary reaches the compiler's refusal instead of tearing
			// the list.
			sinks := make([]string, len(s.Sinks))
			for i, k := range s.Sinks {
				sinks[i] = identOrStr(b, k)
			}
			fmt.Fprintf(b, "%s    sinks: [%s]\n", indent, strings.Join(sinks, ", "))
		}
		if s.Description != "" {
			writeStrProp(b, indent+"    ", "description", s.Description)
		}
	}
}

func writePresetsBlock(b *buf, pb *ast.PresetsBlock, indent string) {
	fmt.Fprintf(b, "%spresets:\n", indent)
	defer endBlock(b, b.Len())
	// Sort preset names alphabetically for deterministic output.
	names := make([]string, 0, len(pb.Entries))
	byName := make(map[string]*ast.Preset, len(pb.Entries))
	for _, e := range pb.Entries {
		names = append(names, e.Name)
		byName[e.Name] = e
	}
	sort.Strings(names)
	for _, name := range names {
		e := byName[name]
		fmt.Fprintf(b, "%s  %s:\n", indent, e.Name)
		for _, pv := range e.Values {
			if pv.Value != nil && pv.Value.Kind == ast.LitString && b.blockScalarOK(pv.Value.StrVal) {
				b.writeBlockScalar(indent+"    ", pv.Key, pv.Value.StrVal)
				continue
			}
			fmt.Fprintf(b, "%s    %s: ", indent, pv.Key)
			if pv.Value != nil {
				writeLiteral(b, pv.Value)
			}
			b.WriteByte('\n')
		}
	}
}

func writeAttachmentsBlock(b *buf, ab *ast.AttachmentsBlock, indent string) {
	fmt.Fprintf(b, "%sattachments:\n", indent)
	defer endBlock(b, b.Len())
	for _, f := range ab.Fields {
		// Short form when no extra props are set.
		hasProps := f.Description != "" || len(f.AcceptMIME) > 0 || f.Required != nil
		b.WriteString(indent)
		b.WriteString("  ")
		b.WriteString(f.Name)
		b.WriteString(": ")
		b.WriteString(f.Type.String())
		b.WriteByte('\n')
		if !hasProps {
			continue
		}
		// Block form sub-properties (4-space indent under the field).
		if f.Description != "" {
			writeStrProp(b, indent+"    ", "description", f.Description)
		}
		if len(f.AcceptMIME) > 0 {
			fmt.Fprintf(b, "%s    accept_mime: [%s]\n", indent, quoteList(b, f.AcceptMIME))
		}
		if f.Required != nil {
			fmt.Fprintf(b, "%s    required: %t\n", indent, *f.Required)
		}
	}
}

func writeLiteral(b *buf, lit *ast.Literal) {
	switch lit.Kind {
	case ast.LitString:
		fmt.Fprintf(b, "%s", b.str(lit.StrVal))
	case ast.LitInt:
		fmt.Fprintf(b, "%d", lit.IntVal)
	case ast.LitFloat:
		b.WriteString(floatLiteral(lit))
	case ast.LitBool:
		if lit.BoolVal {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	default:
		b.WriteString(lit.Raw)
	}
}

// A parsed decimal spelling preserves precision and trailing zeros, but Raw
// may be stale after an AST edit. Only reuse it when it still names this value.
var decimalFloat = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)

func floatLiteral(lit *ast.Literal) string {
	if decimalFloat.MatchString(lit.Raw) {
		if value, err := strconv.ParseFloat(lit.Raw, 64); err == nil && math.Float64bits(value) == math.Float64bits(lit.FloatVal) {
			return lit.Raw
		}
	}
	s := strconv.FormatFloat(lit.FloatVal, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func writeMCPAuthBlock(b *buf, auth *ast.MCPAuthDecl) {
	b.WriteString("  auth:\n")
	defer endBlock(b, b.Len())
	if auth.Type != "" {
		writeStrProp(b, "    ", "type", auth.Type)
	}
	if auth.AuthURL != "" {
		writeStrProp(b, "    ", "auth_url", auth.AuthURL)
	}
	if auth.TokenURL != "" {
		writeStrProp(b, "    ", "token_url", auth.TokenURL)
	}
	if auth.RevokeURL != "" {
		writeStrProp(b, "    ", "revoke_url", auth.RevokeURL)
	}
	if auth.ClientID != "" {
		writeStrProp(b, "    ", "client_id", auth.ClientID)
	}
	if len(auth.Scopes) > 0 {
		fmt.Fprintf(b, "    scopes: [%s]\n", quoteList(b, auth.Scopes))
	}
}

func writeMCPConfigBlock(b *buf, cfg *ast.MCPConfigDecl, indent string) {
	fmt.Fprintf(b, "%smcp:\n", indent)
	defer endBlock(b, b.Len())
	if cfg.AutoloadProject != nil {
		fmt.Fprintf(b, "%s  autoload_project: %t\n", indent, *cfg.AutoloadProject)
	}
	if cfg.Inherit != nil {
		fmt.Fprintf(b, "%s  inherit: %t\n", indent, *cfg.Inherit)
	}
	if len(cfg.Servers) > 0 {
		fmt.Fprintf(b, "%s  servers: [%s]\n", indent, strings.Join(cfg.Servers, ", "))
	}
	if len(cfg.Disable) > 0 {
		fmt.Fprintf(b, "%s  disable: [%s]\n", indent, strings.Join(cfg.Disable, ", "))
	}
}

// Reference lists accept dotted names and trailing wildcards, as well as
// strings such as "allow:Read". Quote anything outside the bare grammar with
// the current profile's escaping, while keeping ordinary references readable.
func refList(b *buf, vals []string) string {
	refs := make([]string, len(vals))
	for i, v := range vals {
		if dottedIdent(strings.TrimSuffix(v, ".*")) {
			refs[i] = v
		} else {
			refs[i] = b.str(v)
		}
	}
	return strings.Join(refs, ", ")
}

func quoteList(b *buf, vals []string) string {
	quoted := make([]string, len(vals))
	for i, v := range vals {
		quoted[i] = b.str(v)
	}
	return strings.Join(quoted, ", ")
}

// llmFields bundles the agent/judge node properties shared by both
// declaration kinds. It exists so writeAgentFields takes one named
// argument instead of 22 positional ones — eight of which are
// consecutive strings, where a transposition would compile cleanly but
// silently corrupt the emitted source. Field names mirror ast.AgentDecl
// / ast.JudgeDecl so the call-site literals read as a direct projection.
type llmFields struct {
	Model, Backend, Provider, Command   string
	Input, Output, Publish              string
	ArtifactLabels                      []string
	Deliverables                        []string
	System, User                        string
	Session                             ast.SessionMode
	SessionSlot                         string
	Tools, ToolPolicy                   []string
	Capabilities                        []string
	Skills                              []string
	ToolMaxSteps, MaxTokens             int
	ReasoningEffort                     string
	Timeout                             string
	Readonly                            bool
	FullAccess                          bool
	Images                              []string
	Interaction                         ast.InteractionMode
	InteractionPrompt, InteractionModel string
	Await                               ast.AwaitMode
	Compress                            string
	AutoMemory                          string
	AmbientContext                      string
	Codemode                            string
	Permission                          string
	Allow, Ask, Deny                    []string
	Needs                               []string
}

func writeAgentFields(b *buf, f llmFields) {
	if f.Model != "" {
		writeQuotedProp(b, "model", f.Model)
	}
	if f.Backend != "" {
		writeQuotedProp(b, "backend", f.Backend)
	}
	if f.Provider != "" {
		writeQuotedProp(b, "provider", f.Provider)
	}
	if f.Command != "" {
		writeQuotedProp(b, "command", f.Command)
	}
	if f.Input != "" {
		writeIdentProp(b, "input", f.Input)
	}
	if f.Output != "" {
		writeIdentProp(b, "output", f.Output)
	}
	if f.Publish != "" {
		writeIdentProp(b, "publish", f.Publish)
	}
	writeArtifactLabels(b, f.ArtifactLabels, "  ")
	writeDeliverables(b, f.Deliverables, "  ")
	if f.System != "" {
		writePromptRef(b, "system", f.System)
	}
	if f.User != "" {
		writePromptRef(b, "user", f.User)
	}
	// Only emit session: when it's non-default. The previous if/else
	// emitted it unconditionally — both branches called the same
	// writeProp — which broke parse → unparse → re-parse round-trip
	// stability (every agent/judge would gain a synthetic
	// `session: fresh` line that wasn't in the source).
	if f.Session != ast.SessionFresh {
		writeProp(b, "session", f.Session.String())
	}
	if f.SessionSlot != "" {
		writeIdentProp(b, "session_slot", f.SessionSlot)
	}
	// A DECLARED empty list is written back as `tools: []`: it is the
	// author saying "this node has no tools", and dropping the line would
	// turn it into an undeclared surface — the CLI backends' "no
	// restriction". Only an absent (nil) list writes nothing.
	if f.Tools != nil {
		fmt.Fprintf(b, "  tools: [%s]\n", refList(b, f.Tools))
	}
	if len(f.ToolPolicy) > 0 {
		fmt.Fprintf(b, "  tool_policy: [%s]\n", refList(b, f.ToolPolicy))
	}
	// A DECLARED empty list is written back as `capabilities: []`: it is the
	// author saying "this node holds NO host capability", an explicit empty
	// grant that overrides the workflow's list (#1801) — dropping the line
	// would turn it back into an inheritance. Only an absent (nil) list
	// writes nothing.
	if f.Capabilities != nil {
		fmt.Fprintf(b, "  capabilities: [%s]\n", refList(b, f.Capabilities))
	}
	if len(f.Skills) > 0 {
		fmt.Fprintf(b, "  skills: [%s]\n", quoteList(b, f.Skills))
	}
	if f.ToolMaxSteps > 0 {
		fmt.Fprintf(b, "  tool_max_steps: %d\n", f.ToolMaxSteps)
	}
	if f.MaxTokens > 0 {
		fmt.Fprintf(b, "  max_tokens: %d\n", f.MaxTokens)
	}
	if f.ReasoningEffort != "" {
		writeReasoningEffortProp(b, f.ReasoningEffort)
	}
	if f.Timeout != "" {
		writeQuotedProp(b, "timeout", f.Timeout)
	}
	if f.Readonly {
		writeProp(b, "readonly", "true")
	}
	if f.FullAccess {
		writeProp(b, "full_access", "true")
	}
	if len(f.Images) > 0 {
		fmt.Fprintf(b, "  images: [%s]\n", quoteList(b, f.Images))
	}
	if f.Interaction != ast.InteractionNone {
		writeProp(b, "interaction", f.Interaction.String())
	}
	if f.InteractionPrompt != "" {
		writeProp(b, "interaction_prompt", f.InteractionPrompt)
	}
	if f.InteractionModel != "" {
		writeQuotedProp(b, "interaction_model", f.InteractionModel)
	}
	if f.Await != ast.AwaitNone {
		writeProp(b, "await", f.Await.String())
	}
	if f.Compress != "" {
		writeProp(b, "compress", f.Compress)
	}
	if f.AutoMemory != "" {
		writeProp(b, "auto_memory", f.AutoMemory)
	}
	if f.AmbientContext != "" {
		writeProp(b, "ambient_context", f.AmbientContext)
	}
	if f.Codemode != "" {
		writeProp(b, "codemode", f.Codemode)
	}
	if f.Permission != "" {
		writeProp(b, "permission", f.Permission)
	}
	if len(f.Allow) > 0 {
		fmt.Fprintf(b, "  allow: [%s]\n", quoteList(b, f.Allow))
	}
	if len(f.Ask) > 0 {
		fmt.Fprintf(b, "  ask: [%s]\n", quoteList(b, f.Ask))
	}
	if len(f.Deny) > 0 {
		fmt.Fprintf(b, "  deny: [%s]\n", quoteList(b, f.Deny))
	}
	if len(f.Needs) > 0 {
		fmt.Fprintf(b, "  needs: [%s]\n", strings.Join(f.Needs, ", "))
	}
}

// writeSandboxBlock serializes an [ast.SandboxBlock] back to its
// canonical .bot source. Empty / nil blocks emit nothing. The short
// form (`sandbox: ident`) is used when only Mode is set; otherwise
// the full block form is rendered with each populated field on its
// own line.
//
// Round-trip stability: parser → IR → unparse → parser must produce
// the same AST. Tests in pkg/dsl/unparse/unparse_test.go and
// pkg/dsl/ir/sandbox_test.go pin the contract.
// codemodeShortMode is the mode to write as a one-line `codemode: <mode>`
// property, or "" when there is none to write that way — nothing declared,
// or a block form that writeCodemodeBlock will emit instead.
//
// The split keeps the short form at the POSITION it has always had, between
// `ambient_context:` and `permission:` in the scalar run, so every file that
// says `codemode: on` round-trips byte-identically through `iterion fmt`.
// Writing it among the blocks instead would reorder those files to say the
// same thing — allowed, since fmt only promises the same program, but a
// reordering nobody asked for is a diff reviewers have to read.
//
// A declared `defer` also takes the block form: the short form has no way to
// carry it, and writing the short form there would drop the property.
func codemodeShortMode(cb *ast.CodemodeBlock) string {
	if cb == nil || cb.Bounded() || cb.Defer != "" {
		return ""
	}
	return cb.Mode
}

// writeCodemodeBlock writes the indented `codemode:` block, and nothing at
// all unless a bound or a `defer` is declared — the mode-only case is the
// short form, handled by codemodeShortMode above.
//
// `mode:` is written first and only when it is not the implied `on`: the
// block form implies the capability it bounds, so emitting `mode: on` beside
// bounds would add a line the author did not write and the parser does not
// need. An explicit `off` IS written — it is the one the author must see,
// since it makes the bounds beside it inert (C348). `defer:` is written as
// declared, empty meaning unset: it is not a bound, so there is no implied
// value to omit — what the author wrote is what comes back.
func writeCodemodeBlock(b *buf, cb *ast.CodemodeBlock, indent string) {
	if cb == nil || (!cb.Bounded() && cb.Defer == "") {
		return
	}
	inner := indent + "  "
	fmt.Fprintf(b, "%scodemode:\n", indent)
	if cb.Mode != "" && cb.Mode != "on" {
		fmt.Fprintf(b, "%smode: %s\n", inner, cb.Mode)
	}
	if cb.Defer != "" {
		fmt.Fprintf(b, "%sdefer: %s\n", inner, cb.Defer)
	}
	// The order of the DSL block's own listing, so the written form and the
	// reference read alike.
	if cb.ToolCalls != 0 {
		fmt.Fprintf(b, "%stool_calls: %d\n", inner, cb.ToolCalls)
	}
	if cb.ConcurrentToolCalls != 0 {
		fmt.Fprintf(b, "%sconcurrent_tool_calls: %d\n", inner, cb.ConcurrentToolCalls)
	}
	if cb.Wall != "" {
		writeStrProp(b, inner, "wall", cb.Wall)
	}
	if cb.CPU != "" {
		writeStrProp(b, inner, "cpu", cb.CPU)
	}
	if cb.Memory != 0 {
		fmt.Fprintf(b, "%smemory: %d\n", inner, cb.Memory)
	}
	if cb.ScriptBytes != 0 {
		fmt.Fprintf(b, "%sscript_bytes: %d\n", inner, cb.ScriptBytes)
	}
	if cb.ResultBytes != 0 {
		fmt.Fprintf(b, "%sresult_bytes: %d\n", inner, cb.ResultBytes)
	}
	if cb.ToolResultBytes != 0 {
		fmt.Fprintf(b, "%stool_result_bytes: %d\n", inner, cb.ToolResultBytes)
	}
	if cb.StoreEntries != 0 {
		fmt.Fprintf(b, "%sstore_entries: %d\n", inner, cb.StoreEntries)
	}
	if cb.StoreBytes != 0 {
		fmt.Fprintf(b, "%sstore_bytes: %d\n", inner, cb.StoreBytes)
	}
	if cb.SubagentsTokens != 0 {
		fmt.Fprintf(b, "%ssubagents_tokens: %d\n", inner, cb.SubagentsTokens)
	}
	if cb.SubagentsTokensPerAgent != 0 {
		fmt.Fprintf(b, "%ssubagents_tokens_per_agent: %d\n", inner, cb.SubagentsTokensPerAgent)
	}
	if cb.SubagentsConcurrent != 0 {
		fmt.Fprintf(b, "%ssubagents_concurrent: %d\n", inner, cb.SubagentsConcurrent)
	}
	if cb.SubagentsStepsPerAgent != 0 {
		fmt.Fprintf(b, "%ssubagents_steps_per_agent: %d\n", inner, cb.SubagentsStepsPerAgent)
	}
}

func writeSandboxBlock(b *buf, sb *ast.SandboxBlock, indent string) {
	if sb == nil {
		return
	}
	if sandboxBlockIsShort(sb) {
		// Short form — Mode-only.
		if sb.Mode != "" {
			fmt.Fprintf(b, "%ssandbox: %s\n", indent, sb.Mode)
		}
		return
	}
	fmt.Fprintf(b, "%ssandbox:\n", indent)
	inner := indent + "  "
	if sb.Mode != "" && sb.Mode != "inline" {
		fmt.Fprintf(b, "%smode: %s\n", inner, sb.Mode)
	}
	if sb.Image != "" {
		writeStrProp(b, inner, "image", sb.Image)
	}
	if sb.User != "" {
		writeStrProp(b, inner, "user", sb.User)
	}
	if sb.WorkspaceFolder != "" {
		writeStrProp(b, inner, "workspace_folder", sb.WorkspaceFolder)
	}
	if sb.HostState != "" {
		fmt.Fprintf(b, "%shost_state: %s\n", inner, sb.HostState)
	}
	if sb.PostCreate != "" {
		writeStrProp(b, inner, "post_create", sb.PostCreate)
	}
	if len(sb.Env) > 0 {
		fmt.Fprintf(b, "%senv:\n", inner)
		for _, k := range slices.Sorted(maps.Keys(sb.Env)) {
			writeStrProp(b, inner+"  ", k, sb.Env[k])
		}
	}
	if len(sb.Mounts) > 0 {
		fmt.Fprintf(b, "%smounts: [", inner)
		for i, m := range sb.Mounts {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(b, "%s", b.str(m))
		}
		b.WriteString("]\n")
	}
	if sb.Build != nil {
		writeSandboxBuildBlock(b, sb.Build, inner)
	}
	if sb.Network != nil {
		writeSandboxNetworkBlock(b, sb.Network, inner)
	}
}

// sandboxBlockIsShort reports whether the block can be unparsed as
// the single-line `sandbox: <mode>` form. True when Mode is set and
// no body fields are populated.
func sandboxBlockIsShort(sb *ast.SandboxBlock) bool {
	if sb == nil {
		return false
	}
	if sb.Image != "" || sb.User != "" || sb.WorkspaceFolder != "" || sb.PostCreate != "" || sb.HostState != "" {
		return false
	}
	if len(sb.Env) > 0 || len(sb.Mounts) > 0 {
		return false
	}
	if sb.Network != nil || sb.Build != nil {
		return false
	}
	return true
}

func writeSandboxBuildBlock(b *buf, bb *ast.SandboxBuildBlock, indent string) {
	fmt.Fprintf(b, "%sbuild:\n", indent)
	defer endBlock(b, b.Len())
	inner := indent + "  "
	if bb.Dockerfile != "" {
		writeStrProp(b, inner, "dockerfile", bb.Dockerfile)
	}
	if bb.Context != "" {
		writeStrProp(b, inner, "context", bb.Context)
	}
	if len(bb.Args) > 0 {
		fmt.Fprintf(b, "%sargs:\n", inner)
		for _, k := range slices.Sorted(maps.Keys(bb.Args)) {
			writeStrProp(b, inner+"  ", k, bb.Args[k])
		}
	}
}

func writeSandboxNetworkBlock(b *buf, n *ast.SandboxNetworkBlock, indent string) {
	fmt.Fprintf(b, "%snetwork:\n", indent)
	defer endBlock(b, b.Len())
	inner := indent + "  "
	if n.Mode != "" {
		fmt.Fprintf(b, "%smode: %s\n", inner, n.Mode)
	}
	if n.Preset != "" {
		// Preset names are kebab-case ("iterion-default"), which the lexer
		// reads as ident/-/ident: the parser takes a string or an ident.
		fmt.Fprintf(b, "%spreset: %s\n", inner, identOrStr(b, n.Preset))
	}
	if n.Inherit != "" {
		fmt.Fprintf(b, "%sinherit: %s\n", inner, n.Inherit)
	}
	if len(n.Rules) > 0 {
		fmt.Fprintf(b, "%srules: [", inner)
		for i, r := range n.Rules {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(b, "%s", b.str(r))
		}
		b.WriteString("]\n")
	}
}

func writeCompaction(b *buf, compaction *ast.CompactionBlock, indent string, leadingBlank bool) {
	if leadingBlank {
		b.WriteByte('\n')
	}
	fmt.Fprintf(b, "%scompaction:\n", indent)
	defer endBlock(b, b.Len())
	if compaction.Threshold != nil {
		fmt.Fprintf(b, "%s  threshold: %g\n", indent, *compaction.Threshold)
	}
	if compaction.PreserveRecent != nil {
		fmt.Fprintf(b, "%s  preserve_recent: %d\n", indent, *compaction.PreserveRecent)
	}
}

func writeMemory(b *buf, m *ast.MemoryBlock, indent string, leadingBlank bool) {
	if leadingBlank {
		b.WriteByte('\n')
	}
	fmt.Fprintf(b, "%smemory:\n", indent)
	defer endBlock(b, b.Len())
	if m.Enabled != nil {
		fmt.Fprintf(b, "%s  enabled: %t\n", indent, *m.Enabled)
	}
	if m.Scope != nil {
		writeStrProp(b, indent+"  ", "scope", *m.Scope)
	}
	if len(m.Autoload) > 0 {
		quoted := make([]string, len(m.Autoload))
		for i, s := range m.Autoload {
			quoted[i] = b.str(s)
		}
		fmt.Fprintf(b, "%s  autoload: [%s]\n", indent, strings.Join(quoted, ", "))
	}
	if m.Read != nil {
		fmt.Fprintf(b, "%s  read: %t\n", indent, *m.Read)
	}
	if m.Write != nil {
		fmt.Fprintf(b, "%s  write: %t\n", indent, *m.Write)
	}
	if m.PreCompactInject != nil {
		fmt.Fprintf(b, "%s  pre_compact_inject: %t\n", indent, *m.PreCompactInject)
	}
	if m.ProjectRoot != nil {
		fmt.Fprintf(b, "%s  project_root: %t\n", indent, *m.ProjectRoot)
	}
	if m.Visibility != nil {
		writeStrProp(b, indent+"  ", "visibility", *m.Visibility)
	}
}

// writeCursorDecl renders a top-level `cursor NAME:` declaration.
// Values and Bands are serialized in declaration order so that
// parse → unparse → parse stays stable; the IR compiler is the place
// where reorderings happen.
func writeCursorDecl(b *buf, c *ast.CursorDecl) {
	fmt.Fprintf(b, "cursor %s:\n", c.Name)
	if c.Description != "" {
		writeStrProp(b, "  ", "description", c.Description)
	}
	if len(c.Values) > 0 {
		b.WriteString("  values:\n")
		for _, v := range c.Values {
			writeStrProp(b, "    ", v.Name, v.Prompt)
		}
	}
	if len(c.Bands) > 0 {
		b.WriteString("  bands:\n")
		for _, band := range c.Bands {
			writeStrProp(b, "    ", b.str(band.Range), band.Prompt)
		}
	}
}

// writeCursorsBlock renders an agent/judge `cursors:` activation
// block. Settings preserve declaration order; only the explicit
// `enabled: false` form needs emission — the default true is the
// implicit shape the parser assumes.
func writeCursorsBlock(b *buf, cb *ast.CursorBlock, indent string) {
	fmt.Fprintf(b, "%scursors:\n", indent)
	defer endBlock(b, b.Len())
	if !cb.Enabled {
		fmt.Fprintf(b, "%s  enabled: false\n", indent)
	}
	for _, s := range cb.Settings {
		if b.blockScalarOK(s.Value) {
			b.writeBlockScalar(indent+"  ", s.Key, s.Value)
			continue
		}
		if isCursorValueBareIdent(s.Value) {
			fmt.Fprintf(b, "%s  %s: %s\n", indent, s.Key, s.Value)
		} else {
			fmt.Fprintf(b, "%s  %s: %s\n", indent, s.Key, b.str(s.Value))
		}
	}
}

// writeFallbacksBlock renders an agent/judge `fallbacks:` block
// (ADR-087) as named entries, preserving declaration order — which IS
// the try order.
//
// Omitting this would not merely lose formatting: the studio saves every
// edit through parse → unparse, so an unserialised block is DELETED from
// the .bot the next time anyone touches an unrelated field.
func writeFallbacksBlock(b *buf, fbs []*ast.FallbackDecl, indent string) {
	// A header with no route under it does not parse (a chain with no
	// route is refused by name), and a route with no name cannot be
	// written — so the header goes only when a route will follow it.
	// Verify refuses the nameless route before this is reached on the
	// save path; here the header simply stays out.
	writable := 0
	for _, fb := range fbs {
		if fb != nil && strings.TrimSpace(fb.Name) != "" {
			writable++
		}
	}
	if writable == 0 {
		return
	}
	fmt.Fprintf(b, "%sfallbacks:\n", indent)
	for _, fb := range fbs {
		if fb == nil || strings.TrimSpace(fb.Name) == "" {
			// A route with no name has no `<name>:` header to emit: it
			// would serialise as a bare `  :` the parser rejects
			// (R4a40d3). Skip rather than produce a .bot that cannot
			// re-parse — the studio saves every edit through unparse.
			continue
		}
		fmt.Fprintf(b, "%s  %s:\n", indent, fb.Name)
		if fb.Backend != "" {
			writeStrProp(b, indent+"    ", "backend", fb.Backend)
		}
		if fb.Model != "" {
			writeStrProp(b, indent+"    ", "model", fb.Model)
		}
		if fb.Provider != "" {
			writeStrProp(b, indent+"    ", "provider", fb.Provider)
		}
		if len(fb.On) > 0 {
			fmt.Fprintf(b, "%s    on: [%s]\n", indent, strings.Join(fb.On, ", "))
		}
		if fb.Metered {
			fmt.Fprintf(b, "%s    metered: true\n", indent)
		}
		if fb.Action != "" {
			fmt.Fprintf(b, "%s    action: %s\n", indent, fb.Action)
		}
		if fb.When != "" {
			writeStrProp(b, indent+"    ", "when", fb.When)
		}
	}
}

// isCursorValueBareIdent decides whether a setting value is safe to
// emit unquoted. Bare identifiers (enum names) and numeric forms
// (0.7, 1, .25) qualify; anything containing `${`, whitespace, or
// other punctuation goes through quoting.
func isCursorValueBareIdent(s string) bool {
	if s == "" {
		return false
	}
	if strings.ContainsAny(s, " \t\"${},[]:") {
		return false
	}
	// numeric forms always lex back to a number → safe unquoted
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return true
	}
	return isBareIdent(s)
}

func writeBudget(b *buf, budget *ast.BudgetBlock) {
	b.WriteString("\n  budget:\n")
	defer endBlock(b, b.Len())
	if budget.MaxParallelBranches > 0 {
		fmt.Fprintf(b, "    max_parallel_branches: %d\n", budget.MaxParallelBranches)
	}
	if budget.MaxDuration != "" {
		fmt.Fprintf(b, "    max_duration: %s\n", b.str(budget.MaxDuration))
	}
	if budget.MaxCostUSD > 0 {
		fmt.Fprintf(b, "    max_cost_usd: %g\n", budget.MaxCostUSD)
	}
	if budget.MaxTokens > 0 {
		fmt.Fprintf(b, "    max_tokens: %d\n", budget.MaxTokens)
	}
	if budget.WarnTokens > 0 {
		fmt.Fprintf(b, "    warn_tokens: %d\n", budget.WarnTokens)
	}
	if budget.MaxIterations > 0 {
		fmt.Fprintf(b, "    max_iterations: %d\n", budget.MaxIterations)
	}
	if budget.OnExceeded != "" {
		fmt.Fprintf(b, "    on_exceeded: %s\n", budget.OnExceeded)
	}
}

// writeResources serializes the workflow `resources:` block. Names are
// emitted in sorted order for deterministic, round-trip-stable output.
func writeResources(b *buf, res *ast.ResourcesBlock) {
	if res == nil {
		return
	}
	b.WriteString("\n  resources:\n")
	defer endBlock(b, b.Len())
	names := make([]string, 0, len(res.Capacities))
	for name := range res.Capacities {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		// Lease form round-trips as the quoted string-list it was declared
		// with; counting form as the bare capacity.
		if members := res.Members[name]; len(members) > 0 {
			quoted := make([]string, len(members))
			for i, m := range members {
				quoted[i] = b.str(m)
			}
			fmt.Fprintf(b, "    %s: [%s]\n", name, strings.Join(quoted, ", "))
		} else {
			fmt.Fprintf(b, "    %s: %d\n", name, res.Capacities[name])
		}
	}
}

func writeEdge(b *buf, e *ast.Edge) {
	fmt.Fprintf(b, "  %s -> %s", e.From, e.To)
	if e.IsElse {
		b.WriteString(" else")
	}
	if e.When != nil {
		if e.When.Expr != "" {
			fmt.Fprintf(b, " when %s", b.str(e.When.Expr))
		} else {
			b.WriteString(" when ")
			if e.When.Negated {
				b.WriteString("not ")
			}
			b.WriteString(e.When.Condition)
		}
	}
	if e.Loop != nil {
		switch {
		case e.Loop.Unbounded:
			if e.Loop.FuelCap > 0 {
				fmt.Fprintf(b, " as %s(unbounded %d)", e.Loop.Name, e.Loop.FuelCap)
			} else {
				fmt.Fprintf(b, " as %s(unbounded)", e.Loop.Name)
			}
		case e.Loop.MaxIterationsExpr != "":
			fmt.Fprintf(b, " as %s(%s)", e.Loop.Name, b.str(e.Loop.MaxIterationsExpr))
		default:
			fmt.Fprintf(b, " as %s(%d)", e.Loop.Name, e.Loop.MaxIterations)
		}
		if e.Loop.Guard != "" {
			fmt.Fprintf(b, " guard: %s", e.Loop.Guard)
		}
		if e.Loop.SizedBy != "" {
			fmt.Fprintf(b, " sized_by %s", b.str(e.Loop.SizedBy))
		}
	}
	if e.Foreach != nil {
		fmt.Fprintf(b, " as foreach %s(%s in %s)", e.Foreach.Name, e.Foreach.Item, b.str(e.Foreach.Collection))
	}
	if len(e.With) > 0 {
		if len(e.With) == 1 {
			fmt.Fprintf(b, " with {\n")
			fmt.Fprintf(b, "    %s: %s\n", e.With[0].Key, b.str(e.With[0].Value))
			b.WriteString("  }")
		} else {
			b.WriteString(" with {\n")
			for _, w := range e.With {
				fmt.Fprintf(b, "    %s: %s", w.Key, b.str(w.Value))
				b.WriteByte(',')
				b.WriteByte('\n')
			}
			b.WriteString("  }")
		}
	}
	b.WriteByte('\n')
}
