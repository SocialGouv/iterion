// Package catalogtest is the one reading of the shipped bot catalogue that
// the bots package's behaviour tests and the corpus-wide sweeps under
// internal/sweep (catalogcorpus, catalogclaims, e2ematrix, sandboximages)
// share: how a catalogue bot parses and compiles as a unit, which input
// fields an LLM node's channels deliver, the catalogue roots and their
// floors, the skill-list and UNTRUSTED INPUT BOUNDARY readings, and the lists
// those guards hold as contracts.
//
// It is test-support code, in the style of internal/routescan: entry points
// that can fail take a *testing.T. It is a non-test package because a
// _test.go helper cannot be imported across packages, and a copy would
// certify a twin — a list edited in one copy changes what one guard covers
// while the other keeps passing over the old answer
// (internal/sweep/sweepguard refuses such twins).
//
// Paths are spelled from <module root>/bots: the catalogue roots are globs
// relative to the working directory, and ExampleFragments keys read
// "../examples/…". Every caller runs from there — the bots package by being
// it, the sweep packages through their TestMain.
package catalogtest

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
	"github.com/SocialGouv/iterion/pkg/dsl/types"
	"github.com/SocialGouv/iterion/pkg/dsl/unit"
	"github.com/SocialGouv/iterion/pkg/dsl/unit/unittest"
	"github.com/SocialGouv/iterion/pkg/store"
)

// ParseBotUnit parses a catalog bot as its UNIT — the file and the fragments
// its imports reach (`import "lib/x.bot"`) — and returns what parser.Parse
// returns for a single file, so a test that read main.bot alone reads the
// whole program. A bot in one file parses exactly as before.
func ParseBotUnit(path string) *parser.ParseResult {
	u := unittest.Whole(unit.LoadDir(path))
	return &parser.ParseResult{File: u.Merged, Diagnostics: u.Diagnostics}
}

// BotUnitSource is the text of a catalog bot's unit — main first, then the
// fragments its imports reach — for the tests that read the DSL as text: a
// clause in a prompt, a `skills:` list, a tool's command body. A file that
// is not a unit (a bot in one file, a skill, a manifest, a host source)
// reads byte for byte as os.ReadFile does.
func BotUnitSource(path string) ([]byte, error) {
	u := unittest.Whole(unit.LoadDir(path))
	if len(u.Files) <= 1 {
		return os.ReadFile(path)
	}
	var b bytes.Buffer
	for _, f := range u.Files {
		b.Write(f.Source)
		if !bytes.HasSuffix(f.Source, []byte("\n")) {
			b.WriteByte('\n')
		}
	}
	return b.Bytes(), nil
}

// CompileBotFile compiles one workflow file with its imported fragments, and
// fails closed on BOTH stages. A parse error leaves a partial AST that
// compiles into a workflow missing whatever the parser could not read — nodes
// included — so a guard reading only the compile result would call a bot clean
// because half of it was invisible.
func CompileBotFile(t *testing.T, path string) *ir.Workflow {
	t.Helper()
	pr := ParseBotUnit(path)
	// Any diagnostic, not the error-severity ones: parser.SeverityError is
	// the ZERO value of parser.Severity, so a future warning that forgets to
	// set the field would read as an error — and nothing in the parser
	// constructs a warning today, which makes a severity filter here a no-op
	// that only misleads.
	if len(pr.Diagnostics) > 0 {
		t.Fatalf("%s does not parse: %+v", path, pr.Diagnostics)
	}
	cr := ir.Compile(pr.File)
	if cr.HasErrors() {
		t.Fatalf("%s does not compile: %+v", path, cr.Diagnostics)
	}
	return cr.Workflow
}

// PlanPhaseBots are the campaign bots carrying the cross-model plan
// phase (author → peer critique → author revise → campaign). The list is
// the contract: adding the phase to another bot means adding it here so
// every guard over the phase's wiring covers it too.
var PlanPhaseBots = []string{
	"feature-dev",
	"app-dev",
	"branch-improve-loop",
	"whole-improve-loop",
	"feature-gap-fill",
	"test-coverage",
	"e2e-coverage",
}

// PlanRevisePromptNode is the plan phase's revise node, and the edge target
// whose incoming `with` mappings build its input.
const PlanRevisePromptNode = "plan_revise"

// ReadCopilotContractFile is the unit text of the bot at path, or a failure.
func ReadCopilotContractFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := BotUnitSource(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

// CopilotContractSection cuts source from the contract owner's start marker
// up to (not including) the first end marker after it, failing when either
// is absent.
func CopilotContractSection(t *testing.T, source, start, end string) string {
	t.Helper()
	startAt := strings.Index(source, start)
	if startAt < 0 {
		t.Fatalf("could not find contract owner %q", start)
	}
	endAt := strings.Index(source[startAt+len(start):], end)
	if endAt < 0 {
		t.Fatalf("could not find end %q for contract owner %q", end, start)
	}
	return source[startAt : startAt+len(start)+endAt]
}

// AuthoredDefaults reads no environment: `${VAR:-x}` resolves to x and a
// bare `${VAR}` to "", which is how a catalog guard must read a backend so
// its verdict does not depend on the host it runs on.
func AuthoredDefaults(string) string { return "" }

// ToSet is xs as a membership set.
func ToSet(xs []string) map[string]bool {
	s := make(map[string]bool, len(xs))
	for _, x := range xs {
		s[x] = true
	}
	return s
}

// CatalogRoot is one glob of the shipped corpus, with the floor under that
// root's OWN discovery and what the root holds.
type CatalogRoot struct {
	Glob  string
	Least int
	What  string
}

// BundleRoot is the catalogue's bundles. Named, because the bots package
// hands the same corpus to the guards that read the bundles alone: one root,
// one spelling, so no two enumerators of the catalogue can drift apart.
var BundleRoot = CatalogRoot{Glob: "*/*.bot", Least: 35, What: "the catalogue bundles under bots/, every entrypoint of each — not only main.bot"}

// ExampleFragments are the .bot files under examples/ that are not
// workflows: declaration catalogues meant to be pasted into one
// (internal/sweep/catalogcorpus/examples_cursors_test.go compiles the cursor catalogue inside a workflow).
// Discovery routes them anyway, so each is named in routableNonWorkflows too —
// and dropping it from either list reddens the other.
var ExampleFragments = map[string]bool{"../examples/cursors/cursors.bot": true}

// CatalogRootFiles lists what ONE root contributes to the shipped corpus — its
// glob's matches, the declaration fragments dropped — and fails its caller
// when that is fewer files than the root's floor, naming the root that broke.
//
// It is the one place a root's files are produced, so no enumerator can hand
// them on without the floor: most walks of the catalogue hold no floor of
// their own, and a guard reading a root that matches nothing — a layout
// rename, or a pattern filepath.Glob rejects, which yields no match and no
// error — reports the same green as one reading it whole. A `-run` that
// selects a single guard reddens here too.
//
// The floor reads the KEPT files, not the raw match count: four more
// declaration fragments would otherwise shrink the corpus every guard walks
// while the floor still read the files the glob matched.
func CatalogRootFiles(t *testing.T, root CatalogRoot) []string {
	t.Helper()
	paths, err := filepath.Glob(root.Glob)
	if err != nil {
		t.Fatalf("glob %q (%s): %v", root.Glob, root.What, err)
	}
	kept := make([]string, 0, len(paths))
	for _, p := range paths {
		if !ExampleFragments[p] {
			kept = append(kept, p)
		}
	}
	if len(kept) < root.Least {
		t.Fatalf("root %q (%s) contributes %d workflow file(s), want at least %d: the discovery broke, and every guard built on this root is now passing over a corpus that lost it",
			root.Glob, root.What, len(kept), root.Least)
	}
	return kept
}

// SkillsListRe matches a node's inline skills list. Lists in this DSL are
// inline arrays — a multi-line YAML sequence does not parse (see the
// iterion-dsl-authoring skill), so one line always holds the whole list.
var SkillsListRe = regexp.MustCompile(`^\s+skills:\s*\[([^\]]*)\]`)

// SkillFrontmatterNameRe reads `name:` out of a SKILL.md's frontmatter.
var SkillFrontmatterNameRe = regexp.MustCompile(`(?m)^name:\s*(\S+)\s*$`)

// DeclaredSkills returns every skill name appearing in any `skills: [...]`
// list in a .bot source, de-duplicated.
func DeclaredSkills(src string) []string {
	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(src, "\n") {
		// A `##` comment may legitimately show an example list; only the
		// real declaration counts.
		if strings.HasPrefix(strings.TrimSpace(line), "##") {
			continue
		}
		m := SkillsListRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, raw := range strings.Split(m[1], ",") {
			name := strings.Trim(strings.TrimSpace(raw), `"'`)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// DeclaredSkillDependencies reads one bundle's `dependencies.skills`, keyed
// by the name its own `skills:` lists reference. A bundle with no manifest
// declares none, which is every bundle that carries a copy of every skill it
// references.
func DeclaredSkillDependencies(t *testing.T, bundleDir string) map[string]bundle.SkillDependency {
	t.Helper()
	m, err := bundle.LoadManifest(filepath.Join(bundleDir, "manifest.yaml"))
	if err != nil {
		t.Fatalf("%s: load manifest: %v", bundleDir, err)
	}
	if m == nil {
		return nil
	}
	deps := make(map[string]bundle.SkillDependency, len(m.Dependencies.Skills))
	for _, dep := range m.Dependencies.Skills {
		deps[dep.Name] = dep
	}
	return deps
}

// OperatorAttachedSkills are the skill names a catalog bot's `skills:` list
// may reference without shipping them.
//
// A node's `skills: [...]` list names skills BY NAME, and nothing in the
// toolchain checks that a name resolves: `iterion validate` lints the
// bundle's skill FILES (C231–C234) but never joins them to the lists, and the
// runtime simply mirrors nothing for a name that matches no file. The skill
// guards therefore require every listed name to exist as
// `<bundle>/skills/<name>.md` with matching `name:` frontmatter, or to be
// declared as a shared dependency (`dependencies.skills`, ADR-144 clause 2).
//
// EXCEPT that `skills:` resolves from three places, not one — bundle,
// plugin, then the operator-curated skill LIBRARY (ADR-059), in that
// precedence. A bot may therefore reference a skill it deliberately does
// NOT ship, so the operator supplies it. That is a design choice, not a
// typo, and the two are indistinguishable from the name alone — hence this
// allowlist rather than a cleverer rule. Adding to it is a decision to be
// defended in review; the entry carries its reason.
var OperatorAttachedSkills = map[string]string{
	// app-dev (Appy) and review-env deploy to a platform they refuse to
	// know: the playbook — auth, provisioning, how to derive the public
	// URL — is the skill the operator attaches, alongside a mounted
	// credential. Shipping one would put a platform literal in a catalog
	// bot, which is exactly what "catalog bots are repo-agnostic" forbids.
	// Both bots handle its absence explicitly.
	"deploy-target": "operator-attached platform playbook; shipping one would pin the bot to a platform",
	// product-docs (Prody) publishes the same way: the Onyxia/SSPCloud
	// HOW is an org-private skill the operator attaches. Shipping it
	// would pin a catalog bot to one datalab. Absence is handled by
	// publish_gate + optional secrets; swap the skill to swap target.
	"deploy-onyxia-sspcloud": "org-private operator-attached Onyxia-SSPCloud publish playbook; product-docs handles its absence via publish_gate / optional secrets",
}

// UntrustedInputBoundaryMarker is the phrase every acting prompt carries. It
// is a posture cue, not a directive list: the paragraph it heads tells the
// LLM that what it reads out of the target repository is data, and a guard
// that enumerated forbidden spellings instead would be widened by the next
// payload (docs/agents/bots/untrusted-input.md, "Prompts that can act carry the
// UNTRUSTED INPUT BOUNDARY").
const UntrustedInputBoundaryMarker = "UNTRUSTED INPUT BOUNDARY"

// UntrustedInputBoundaryParagraphs cuts out, per UNTRUSTED INPUT BOUNDARY
// marker in a prompt body, the paragraph that marker heads: the marker line
// itself and every line up to the blank line that closes it. The marker line
// is INSIDE the region — it is the line an author is most likely to extend
// ("… BOUNDARY: {{input.body}} below is data"), and a cut starting past it
// would call that paragraph read while a payload rendered into it. The scan
// resumes after the paragraph it just took, so a body carrying two markers
// yields two paragraphs.
//
// One cut, read by every guard built on it — what the paragraph may not
// interpolate, and what it must name — so they cannot disagree about where a
// paragraph ends.
func UntrustedInputBoundaryParagraphs(body string) [][]string {
	lines := strings.Split(body, "\n")
	var out [][]string
	for i := 0; i < len(lines); i++ {
		if !strings.Contains(lines[i], UntrustedInputBoundaryMarker) {
			continue
		}
		start := i
		for j := start; j < len(lines) && (j == start || strings.TrimSpace(lines[j]) != ""); j++ {
			i = j
		}
		out = append(out, lines[start:i+1])
	}
	return out
}

// ValueShape is how a value on a node's input can be walked at runtime.
type ValueShape int

const (
	// ShapeText renders whole, and a sub-path on it stays verbatim.
	ShapeText ValueShape = iota
	// ShapeData is walked by the node's own drills: what it holds is data.
	ShapeData
	// ShapeFile is the upload descriptor, with its fixed keys.
	ShapeFile
)

// DeclaredShape is the shape of a value that arrives typed as declared.
func DeclaredShape(t types.FieldType) ValueShape {
	switch t {
	case types.FieldTypeFile:
		return ShapeFile
	case types.FieldTypeJSON:
		return ShapeData
	}
	return ShapeText
}

// InputField is one value an LLM node's input carries.
type InputField struct {
	Name string
	// Declared is false for a key an incoming edge maps onto the node that its
	// input schema does not declare.
	Declared bool
	Shape    ValueShape
}

// InputFields lists what a node's input carries: its input schema's fields,
// then, sorted, every other key its incoming edges' `with` maps onto it.
//
// A value's shape follows how it ARRIVES. A mapping that is one whole
// `{{…}}` passes the value through with its type, whatever the field
// declares — a whole output reaches a `string` field as a map — while every
// other mapping delivers a string (ir.MappingArrivesAsText, the runtime's own
// resolveMapping decision). On the entry node the run's launch value is one
// more route, typed as declared. Where several routes write one key the
// NARROWEST shape is taken: the guard must hold on whichever route runs, so a
// drill counts only when every route delivers a value it can walk. A key no
// edge writes keeps its declared shape — whether it holds anything at all is
// the read-side guard's question (TestCatalogInputReadsAreMappedByAnIncomingEdge).
func InputFields(t *testing.T, w *ir.Workflow, node, schemaName string) []InputField {
	t.Helper()
	declared := map[string]types.FieldType{}
	var names []string
	if schemaName != "" {
		s := w.Schemas[schemaName]
		if s == nil {
			t.Fatalf("%s: input schema %q is not in the compiled workflow — a clean compile refuses that (C002)", node, schemaName)
		}
		for _, f := range s.Fields {
			if f == nil {
				continue
			}
			if _, dup := declared[f.Name]; !dup {
				declared[f.Name] = f.Type
				names = append(names, f.Name)
			}
		}
	}
	mapped, text := map[string]bool{}, map[string]bool{}
	var undeclared []string
	for _, e := range w.Edges {
		if e == nil || e.To != node {
			continue
		}
		for _, dm := range e.With {
			if dm == nil {
				continue
			}
			if _, isDeclared := declared[dm.Key]; !isDeclared && !mapped[dm.Key] {
				undeclared = append(undeclared, dm.Key)
			}
			mapped[dm.Key] = true
			if ir.MappingArrivesAsText(dm) {
				text[dm.Key] = true
			}
		}
	}
	sort.Strings(undeclared)
	names = append(names, undeclared...)

	fields := make([]InputField, 0, len(names))
	for _, name := range names {
		ft, isDeclared := declared[name]
		launched := isDeclared && node == w.Entry
		var shape ValueShape
		switch {
		case !mapped[name]:
			shape = DeclaredShape(ft)
		case text[name] || (launched && DeclaredShape(ft) == ShapeText):
			shape = ShapeText
		case isDeclared && ft == types.FieldTypeFile:
			shape = ShapeFile
		default:
			shape = ShapeData
		}
		fields = append(fields, InputField{Name: name, Declared: isDeclared, Shape: shape})
	}
	return fields
}

// Marker is the value a field carries during the render. Delimited on both
// sides, so the marker of `a` is not a substring of the marker of `ab`.
func Marker(field string) string { return "MARKER\u00b7" + field + "\u00b7MARKER" }

// numericSegment is a path segment the resolver reads as an array index.
var numericSegment = regexp.MustCompile(`^[0-9]+$`)

// FileDescriptor is a `file` value as a gate upload delivers it — the
// producers' own descriptor plus the `path` the runtime adds
// (pkg/runtime/attachment_path.go) — each key carrying m. The other shape a
// file value can take, a bare path string, renders whole and never drilled.
func FileDescriptor(m string) map[string]any {
	d := store.AttachmentRecord{}.AnswerDescriptor()
	for k := range d {
		d[k] = m
	}
	d["path"] = m
	return d
}

// MarkerInput builds the input a node is rendered against: each field's
// marker, in the field's shape. A file value is the upload descriptor, so a
// drill renders exactly into the keys the descriptor has; a data value is
// shaped from the node's own drills, so that each finds a map to walk; a text
// value is the bare marker, and a sub-path on it stays verbatim.
func MarkerInput(fields []InputField, refs []*ir.Ref) map[string]any {
	input := map[string]any{}
	drillable := map[string]bool{}
	for _, f := range fields {
		switch f.Shape {
		case ShapeFile:
			input[f.Name] = FileDescriptor(Marker(f.Name))
		case ShapeData:
			input[f.Name] = Marker(f.Name)
			drillable[f.Name] = true
		default:
			input[f.Name] = Marker(f.Name)
		}
	}
	for _, ref := range refs {
		if ref.Kind != ir.RefInput || len(ref.Path) < 2 || !drillable[ref.Path[0]] {
			continue
		}
		name := ref.Path[0]
		// A numeric segment is read as an array index, which the resolver
		// never walks — it walks maps only — so the drill ends there. A json
		// map keyed by digits would render it; where an index is the likely
		// intent, the report beats the benefit of the doubt. A drill that ends
		// at the field itself shapes nothing: the field keeps its marker, which
		// a whole-value render of it then shows.
		sub := ref.Path[1:]
		for i, seg := range sub {
			if numericSegment.MatchString(seg) {
				sub = sub[:i]
				break
			}
		}
		if len(sub) == 0 {
			continue
		}
		// Walk the value, turning each hop into a map; the leaf carries the
		// marker. A leaf that is already a map is kept: rendering it whole
		// still shows the marker inside it.
		m, ok := input[name].(map[string]any)
		if !ok {
			m = map[string]any{}
			input[name] = m
		}
		for i, seg := range sub {
			if i == len(sub)-1 {
				if _, isMap := m[seg].(map[string]any); !isMap {
					m[seg] = Marker(name)
				}
				break
			}
			next, isMap := m[seg].(map[string]any)
			if !isMap {
				next = map[string]any{}
				m[seg] = next
			}
			m = next
		}
	}
	return input
}

// RenderedInputNames is THE reading of "a channel of this node renders it",
// shared by the input-delivery ratchet and by the prose guard
// (internal/sweep/catalogcorpus/prompt_prose_input_refs_test.go): render the
// given bodies through the real resolver with a distinct marker as each
// field's value, and report the fields whose marker comes out. Two guards
// asking the same question ask it of the same renderer, so they cannot
// disagree about one field.
func RenderedInputNames(fields []InputField, bodies []string, refs []*ir.Ref) map[string]bool {
	input := MarkerInput(fields, refs)
	resolver := &model.TemplateResolver{}
	var rendered strings.Builder
	for _, b := range bodies {
		rendered.WriteString(resolver.Resolve(b, input, nil))
		rendered.WriteString("\n")
	}
	out := rendered.String()
	delivered := make(map[string]bool, len(fields))
	for _, f := range fields {
		if strings.Contains(out, Marker(f.Name)) {
			delivered[f.Name] = true
		}
	}
	return delivered
}

// ImagesReachModel reports whether a node's `images:` entries are delivered to
// a model at all. Only the codex backend forwards them. The route read is the
// one the source DECLARES, as the compiler reads it: the node's own
// `backend:`, else the workflow's `default_backend:`, a `${X:-codex}` dial by
// its default — and a `{{vars.x}}` declares nothing, since it leaves the route
// to the launch, so it does not count as codex. A launch-time override (the
// studio's backend picker, `--backend`) is the operator re-routing what the
// source declared, out of scope like a preset fragment. A fallback onto
// another backend drops the entries on that route, so it disqualifies the
// channel too; a route naming no backend runs on the node's (a skip route
// never names one — the compiler refuses it).
func ImagesReachModel(w *ir.Workflow, n ir.LLMNode) bool {
	if ir.SourceNodeBackendName(n.GetLLMFields().Backend, w.DefaultBackend) != "codex" {
		return false
	}
	for _, fb := range n.GetFallbacks() {
		if strings.TrimSpace(fb.Backend) != "" && ir.SourceBackendName(fb.Backend) != "codex" {
			return false
		}
	}
	return true
}

// NodeReading is what one LLM node's channels deliver of its input.
type NodeReading struct {
	Schema string // the node's input schema; "" when it declares none
	// Missing are the input fields no channel delivers: schema fields in
	// declaration order, then undeclared mapped keys.
	Missing []string
	// Undeclared marks the missing keys that are mapped onto the node but
	// declared on no input schema of it.
	Undeclared map[string]bool
}

// MissingInputFields is THE reading, shared by the catalogue sweep and the
// bots fixtures: for one node, the input fields none of its channels deliver
// to the model, decided by rendering those channels with the real resolver.
// ok is false for a node that is not an LLM node, or whose input carries
// nothing the bot put there — no input schema, and no key mapped onto it.
func MissingInputFields(t *testing.T, w *ir.Workflow, node string) (r NodeReading, ok bool) {
	t.Helper()
	n, isLLM := w.Nodes[node].(ir.LLMNode)
	if !isLLM {
		return NodeReading{}, false
	}
	llm := n.GetLLMFields()
	r.Schema = n.GetSchemaFields().InputSchema
	fields := InputFields(t, w, node, r.Schema)
	if len(fields) == 0 {
		return NodeReading{}, false
	}
	// No user prompt: the whole input is serialized, every field arrives.
	if llm.UserPrompt == "" {
		return r, true
	}

	var bodies []string
	var refs []*ir.Ref
	for _, pn := range []string{llm.SystemPrompt, llm.UserPrompt} {
		if p := w.Prompts[pn]; p != nil {
			bodies = append(bodies, p.Body)
			refs = append(refs, p.TemplateRefs...)
		}
	}
	if ImagesReachModel(w, n) {
		for _, img := range llm.Images {
			parsed, err := ir.ParseRefs(img)
			if err != nil {
				t.Fatalf("%s: images entry %q does not parse: %v", node, img, err)
			}
			bodies = append(bodies, img)
			refs = append(refs, parsed...)
		}
	}

	delivered := RenderedInputNames(fields, bodies, refs)

	for _, f := range fields {
		if strings.HasPrefix(f.Name, "_") || delivered[f.Name] {
			continue
		}
		r.Missing = append(r.Missing, f.Name)
		if !f.Declared {
			if r.Undeclared == nil {
				r.Undeclared = map[string]bool{}
			}
			r.Undeclared[f.Name] = true
		}
	}
	return r, true
}

// PromptSurface is one prompt body the runtime resolves against a node's own
// input, named as the mirror guard names it
// (internal/sweep/catalogcorpus/catalog_input_mapping_test.go, inputReadsOf).
type PromptSurface struct {
	Surface string
	Prompt  string
	Body    string
	Refs    []*ir.Ref
}

// The two human surfaces PromptSurfacesOf names.
const (
	SurfaceHumanInstructions = "human instructions"
	SurfaceHumanSystemPrompt = "human system prompt"
)

// PromptSurfacesOf lists a node's prompt surfaces. A tool's command, a
// compute node's expressions and a human node's `review_url` are resolved
// against the same input but are not prompts: no model reads them, so prose
// cannot live there. The human INTERACTION prompt is left out for the reason
// the mirror guard leaves it out — the runtime resolves the question map
// against the run, not against this node's input.
func PromptSurfacesOf(w *ir.Workflow, n ir.Node) []PromptSurface {
	var out []PromptSurface
	add := func(surface, name string) {
		if name == "" {
			return
		}
		p := w.Prompts[name]
		if p == nil {
			return
		}
		out = append(out, PromptSurface{Surface: surface, Prompt: name, Body: p.Body, Refs: p.TemplateRefs})
	}
	switch x := n.(type) {
	case *ir.AgentNode:
		add("agent system prompt", x.SystemPrompt)
		add("agent user prompt", x.UserPrompt)
	case *ir.JudgeNode:
		add("judge system prompt", x.SystemPrompt)
		add("judge user prompt", x.UserPrompt)
	case *ir.RouterNode:
		add("router system prompt", x.SystemPrompt)
		add("router user prompt", x.UserPrompt)
	case *ir.HumanNode:
		add(SurfaceHumanInstructions, x.Instructions)
		add(SurfaceHumanSystemPrompt, x.SystemPrompt)
	}
	return out
}
