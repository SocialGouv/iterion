// Package removed declares what the v8 pruning release removes: one registry
// of retired names, each with the release that removes it, its remedy and the
// anchor of its section on docs/migrations/v8.md.
//
// The registry only declares. A surface that refuses a retired name — the
// compiler, the launch validators, the CLI, the environment readers, the
// catalogue — looks the name up here and renders its typed refusal from the
// entry, so the refusal, the remedy and the migration page say the same
// thing. Each area owns one table in this package (backends.go for the
// backends); All is their union.
//
// The package is a leaf: it imports nothing from iterion, so every layer may
// import it, the DSL compiler included.
package removed

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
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

// kindSections maps each kind to the anchor of its section on the migration
// page. A kind with no entry yet keeps its section: the page says what is
// planned there and which ticket carries it.
var kindSections = map[Kind]string{
	KindBackend:  "backends",
	KindDSL:      "dsl-constructs",
	KindClawTool: "claw-tools",
	KindEnv:      "environment-variables",
	KindBot:      "bots",
	KindCode:     "diagnostic-codes",
	KindCLIFlag:  "cli-flags",
}

// Kinds lists every kind, in the order the migration page presents them.
func Kinds() []Kind {
	return []Kind{KindBackend, KindDSL, KindClawTool, KindEnv, KindBot, KindCode, KindCLIFlag}
}

// Section is the anchor of the kind's section on the migration page, empty
// for a value that is not one of Kinds.
func (k Kind) Section() string { return kindSections[k] }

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

// releaseRe is a bare X.Y.Z release, each number without a leading zero.
var releaseRe = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// Check judges a registry against the anchors of the migration page and
// returns every breach, joined, or nil. The contract:
//
//   - every kind's section and the summary resolve on the page;
//   - every entry has a known kind, a name, a bare X.Y.Z release and a
//     remedy — a row without a replacement is a refusal that tells its reader
//     nothing to do;
//   - every entry's anchor resolves to a heading of the page;
//   - no two entries share an anchor, and no two declare the same name under
//     the same kind: a refusal names one section, and a name has one remedy.
func Check(entries []Removed, pageAnchors map[string]bool) error {
	var errs []error
	for _, k := range Kinds() {
		if !pageAnchors[k.Section()] {
			errs = append(errs, fmt.Errorf("kind %q: its section #%s does not resolve on %s", k, k.Section(), PagePath))
		}
	}
	if !pageAnchors[SummaryAnchor] {
		errs = append(errs, fmt.Errorf("the summary #%s does not resolve on %s", SummaryAnchor, PagePath))
	}

	anchors := map[string]string{}
	names := map[string]bool{}
	for i, r := range entries {
		id := fmt.Sprintf("entry %d (%s %q)", i, r.Kind, r.Name)
		if r.Kind.Section() == "" {
			errs = append(errs, fmt.Errorf("%s: unknown kind %q", id, r.Kind))
		}
		if strings.TrimSpace(r.Name) == "" {
			errs = append(errs, fmt.Errorf("%s: no name", id))
		}
		if !releaseRe.MatchString(r.RemovedIn) {
			errs = append(errs, fmt.Errorf("%s: removed_in %q is not a bare X.Y.Z release", id, r.RemovedIn))
		}
		if strings.TrimSpace(r.Remedy) == "" {
			errs = append(errs, fmt.Errorf("%s: no remedy", id))
		}
		switch {
		case r.Anchor == "":
			errs = append(errs, fmt.Errorf("%s: no anchor", id))
		case !pageAnchors[r.Anchor]:
			errs = append(errs, fmt.Errorf("%s: anchor #%s does not resolve on %s", id, r.Anchor, PagePath))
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
