// Package removed declares what the v8 pruning release removes: one registry
// of retired names, each with the release that removes it, its remedy and the
// anchor of its section on docs/migrations/v8.md.
//
// The registry only declares. A surface that refuses a retired name — the
// compiler, the launch validators, the CLI, the environment readers, the
// catalogue — looks the name up here and renders its typed refusal from the
// entry: the refusal prints the entry's remedy and links the section of the
// migration page that names the entry. Check holds that section to the
// entry's kind and name; the page's prose of the remedy is kept in step with
// the entry by review. Each area owns one table in this package (backends.go
// for the backends); All is their union.
//
// The package is a leaf: it imports only the standard library, so every
// layer may import it, the DSL compiler included.
package removed

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Kind is the family a retired name belongs to: the surface that reads the
// name, and the section of the migration page that explains its removal.
type Kind string

const (
	// KindBackend is a backend name (`backend:` in the DSL, `--backend`, a
	// pair order, an override cell).
	KindBackend Kind = "backend"
	// KindDSL is a DSL construct: a keyword, a property, a node or edge form.
	KindDSL Kind = "dsl"
	// KindClawTool is a builtin tool of the claw harness.
	KindClawTool Kind = "claw-tool"
	// KindEnv is an environment variable the engine reads.
	KindEnv Kind = "env"
	// KindBot is a bot of the shipped catalogue.
	KindBot Kind = "bot"
	// KindCode is a diagnostic code. A retired code stays reserved: it is
	// never given to a new diagnostic.
	KindCode Kind = "code"
	// KindCLIFlag is a flag of the iterion CLI.
	KindCLIFlag Kind = "cli-flag"
)

// kindSections is every kind with the anchor of its section on the
// migration page, in the order the page presents them. Kinds and Section
// both read it, so a kind is listed exactly when it has a section. A kind
// with no entry yet keeps its section: the page says what is planned there
// and which ticket carries it.
var kindSections = []struct {
	kind    Kind
	section string
}{
	{KindBackend, "backends"},
	{KindDSL, "dsl-constructs"},
	{KindClawTool, "claw-tools"},
	{KindEnv, "environment-variables"},
	{KindBot, "bots"},
	{KindCode, "diagnostic-codes"},
	{KindCLIFlag, "cli-flags"},
}

// Kinds lists every kind, in the order the migration page presents them.
func Kinds() []Kind {
	out := make([]Kind, len(kindSections))
	for i, ks := range kindSections {
		out[i] = ks.kind
	}
	return out
}

// Section is the anchor of the kind's section on the migration page, empty
// for a value that is not one of Kinds.
func (k Kind) Section() string {
	for _, ks := range kindSections {
		if ks.kind == k {
			return ks.section
		}
	}
	return ""
}

// V8 is the release that removes every entry the v8 pruning declares.
const V8 = "8.0.0"

// PagePath is the migration page, relative to the repository root.
const PagePath = "docs/migrations/v8.md"

// PageURL is where a refusal sends its reader: the migration page as GitHub
// serves it, whose heading anchors are the ones Anchor names.
const PageURL = "https://github.com/SocialGouv/iterion/blob/main/" + PagePath

// SummaryAnchor is the section of the migration page the 8.0.0 release body
// carries.
const SummaryAnchor = "summary"

// Removed is one retired name.
type Removed struct {
	// Kind is the family of the name.
	Kind Kind
	// Name is the name as an author, an operator or a stored record spells
	// it: `codex`, `cron_create`, `ITERION_FOO`, `--keep-files`.
	Name string
	// RemovedIn is the release that removes the name, a bare X.Y.Z.
	RemovedIn string
	// Remedy is what to use instead, in one sentence a refusal can print. A
	// removal with no replacement still names what to do: the remedy of a
	// capability that goes away without one says so and where its users go.
	Remedy string
	// Anchor is the heading anchor of the name's section on the migration
	// page, without the leading '#'.
	Anchor string
}

// Link is the URL of the entry's section on the migration page, the link a
// typed refusal of the name prints.
func (r Removed) Link() string { return Link(r.Anchor) }

// Link is the URL of an anchor of the migration page.
func Link(anchor string) string { return PageURL + "#" + anchor }

// All returns every declared entry, every area's table in Kinds order. The
// slice is a copy: a caller cannot edit the registry through it.
func All() []Removed {
	var out []Removed
	out = append(out, backends...)
	return out
}

// Lookup returns the entry declaring name under kind. Names are compared
// exactly: the registry holds the spelling every surface reads.
func Lookup(kind Kind, name string) (Removed, bool) {
	for _, r := range All() {
		if r.Kind == kind && r.Name == name {
			return r, true
		}
	}
	return Removed{}, false
}

// Heading is one heading of the migration page, as Check reads it.
type Heading struct {
	// Level is the heading's depth: 1 for `#`, 2 for `##`, and so on.
	Level int
	// Text is the heading as written, inline code included.
	Text string
	// Anchor is the anchor GitHub generates for the heading.
	Anchor string
}

// releaseRe is a bare X.Y.Z release, each number without a leading zero.
var releaseRe = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// release parses a bare X.Y.Z release; ok is false for anything else.
func release(s string) (v [3]int, ok bool) {
	m := releaseRe.FindStringSubmatch(s)
	if m == nil {
		return v, false
	}
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

// before reports whether release a sorts strictly before release b.
func before(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// nameBreach says what is wrong with a name as a lookup key, or "" when
// nothing is. A surface compares names exactly, so a blank, a control or an
// invisible format character makes an entry no refusal ever matches.
func nameBreach(name string) string {
	if strings.TrimSpace(name) == "" {
		return "no name"
	}
	for _, r := range name {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return fmt.Sprintf("name holds %U, a blank or invisible character no surface spells", r)
		}
	}
	return ""
}

// placed is where a heading sits on the page: its level, its text and the
// anchor of the level-2 section it belongs to.
type placed struct {
	level   int
	text    string
	section string
}

// Check judges a registry against the headings of the migration page, in
// page order, and returns every breach, joined, or nil. The contract:
//
//   - every kind's section and the summary are level-2 headings of the page;
//   - every entry has a known kind; a name with no blank or invisible
//     character; a bare X.Y.Z release no earlier than V8; and a remedy — a
//     row without a replacement is a refusal that tells its reader nothing
//     to do;
//   - every entry's anchor is a heading nested under its own kind's section,
//     never the section itself, whose text names the entry in inline code
//     (`codex`): a refusal links the section that explains that name;
//   - no two entries share an anchor, and no two declare the same name under
//     the same kind: a refusal names one section, and a name has one remedy.
func Check(entries []Removed, page []Heading) error {
	var errs []error
	headings := map[string]placed{}
	section := ""
	for _, h := range page {
		if h.Level <= 2 {
			section = ""
		}
		headings[h.Anchor] = placed{level: h.Level, text: h.Text, section: section}
		if h.Level == 2 {
			section = h.Anchor
		}
	}
	isSection := func(anchor string) bool {
		h, ok := headings[anchor]
		return ok && h.level == 2
	}
	for _, k := range Kinds() {
		if !isSection(k.Section()) {
			errs = append(errs, fmt.Errorf("kind %q: its section #%s is not a level-2 heading of %s", k, k.Section(), PagePath))
		}
	}
	if !isSection(SummaryAnchor) {
		errs = append(errs, fmt.Errorf("the summary #%s is not a level-2 heading of %s", SummaryAnchor, PagePath))
	}

	v8, ok := release(V8)
	if !ok {
		errs = append(errs, fmt.Errorf("V8 %q is not a bare X.Y.Z release", V8))
	}
	anchors := map[string]string{}
	names := map[string]bool{}
	for i, r := range entries {
		id := fmt.Sprintf("entry %d (%s %q)", i, r.Kind, r.Name)
		if r.Kind.Section() == "" {
			errs = append(errs, fmt.Errorf("%s: unknown kind %q", id, r.Kind))
		}
		if b := nameBreach(r.Name); b != "" {
			errs = append(errs, fmt.Errorf("%s: %s", id, b))
		}
		switch v, ok := release(r.RemovedIn); {
		case !ok:
			errs = append(errs, fmt.Errorf("%s: removed_in %q is not a bare X.Y.Z release", id, r.RemovedIn))
		case before(v, v8):
			errs = append(errs, fmt.Errorf("%s: removed_in %s is before %s: the registry declares what v8 removes", id, r.RemovedIn, V8))
		}
		if strings.TrimSpace(r.Remedy) == "" {
			errs = append(errs, fmt.Errorf("%s: no remedy", id))
		}
		h, found := headings[r.Anchor]
		switch {
		case r.Anchor == "":
			errs = append(errs, fmt.Errorf("%s: no anchor", id))
		case !found:
			errs = append(errs, fmt.Errorf("%s: anchor #%s is no heading of %s", id, r.Anchor, PagePath))
		case h.level <= 2:
			errs = append(errs, fmt.Errorf("%s: anchor #%s is a whole section of %s, not the entry's own heading", id, r.Anchor, PagePath))
		case r.Kind.Section() != "" && h.section != r.Kind.Section():
			errs = append(errs, fmt.Errorf("%s: anchor #%s sits under #%s, not under its kind's section #%s", id, r.Anchor, h.section, r.Kind.Section()))
		case !strings.Contains(h.text, "`"+r.Name+"`"):
			errs = append(errs, fmt.Errorf("%s: the heading of #%s, %q, does not name %q in inline code", id, r.Anchor, h.text, r.Name))
		}
		if r.Anchor != "" {
			if prev, dup := anchors[r.Anchor]; dup {
				errs = append(errs, fmt.Errorf("%s: anchor #%s is already %s's", id, r.Anchor, prev))
			}
			anchors[r.Anchor] = id
		}
		key := string(r.Kind) + "\x00" + r.Name
		if names[key] {
			errs = append(errs, fmt.Errorf("%s: declared twice", id))
		}
		names[key] = true
	}
	return errors.Join(errs...)
}
