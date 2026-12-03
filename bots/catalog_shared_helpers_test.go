// The catalogue reading this package shares with the sweeps under
// internal/sweep lives in internal/catalogtest; the helpers below are the
// ones only this package's tests read.

package bots

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/catalogtest"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
)

// secretShape is a declaration as the run materialises and guards it: every
// field but the name and the description, the host and sink lists as sets.
func secretShape(s *ir.Secret) ir.Secret {
	c := *s
	c.Name, c.Description = "", ""
	c.Hosts, c.Sinks = sortedSet(s.Hosts), sortedSet(s.Sinks)
	return c
}

// stripSkillsDeclarations removes everything the MODEL never reads, so that
// what remains is prompt text and only prompt text:
//
//   - the `skills: [...]` declaration itself — mirroring a file is not
//     telling the agent the file exists;
//   - every `##` comment. `##` is the DSL's comment marker: the lexer eats
//     the line, so a skill "documented" beside its declaration is invisible
//     to the model. Caught by mutation-testing this very check, which passed
//     against a prompt roster I had deleted because a comment still named
//     the skill.
func stripSkillsDeclarations(src string) string {
	var b strings.Builder
	for _, line := range strings.Split(src, "\n") {
		if catalogtest.SkillsListRe.MatchString(line) {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "##") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// TestCatalogBotsParseAndCompileClean is the CI floor that every shipped
// catalog workflow (bundles under bots/ + loose .bot files under examples/)
// must PARSE and COMPILE without a single error-severity diagnostic.
//
// This is the guard that was missing when bots/review-pr/main.bot shipped with
// `agent emit:` — a node named after the reserved `emit` node-type keyword
// (ADR-051), which the parser rejects with E002. That bot passed CI because the
// two tests that DO load every catalog bot both bail on a parse/compile failure
// ("another test's job") without ever failing:
//   - internal/sweep/catalogcorpus/bundle_consistency_test.go: `if pr.File == nil { continue }`
//   - internal/sweep/catalogcorpus/catalog_typing_test.go: only inspects four typing codes
//
// So a non-parseable bot sailed through CI and only surfaced in prod as a 502
// on the review-pr webhook (`launch failed: parse error … expected agent
// name`). This test IS that job: a catalog bot that a fresh `iterion validate`
// would reject must fail here, at build time, not at launch time.
//
// It asserts exactly what the launch path requires: parser.Parse must produce
// a File with no error diagnostics, and ir.Compile must produce a Workflow with
// no error diagnostics. Warnings are out of scope (the typing/consistency tests
// own those).
// teamBotFiles lists every workflow of the catalog's bundles, not only each
// bot's main.bot: a sibling workflow (extend.bot, reanchor.bot,
// sync-harness.bot) launches by the same path and must pass the same gates.
//
// It reads the bundle ROOT of catalogRoots, so the bundles this hands to the
// guards that read them alone and the bundles catalogWorkflowFiles walks can
// never be spelled apart — and the root's floor is asserted here too. Measured
// with a second spelling of the same glob: narrowing this one alone left FOUR
// of its seven readers green over zero bundle workflow files — the
// author-quoted-ref guard (an injectable template shape), the typing
// regressions and the two universality guards — while the other three
// reddened only on an emptiness check of their own.
func teamBotFiles(t *testing.T) []string {
	return catalogtest.CatalogRootFiles(t, catalogtest.BundleRoot)
}

// bundleManifestRoot is every bundle manifest under bots/, floored on its own
// discovery: the persona walk (catalog_naming_test.go) reads the catalogue
// through it.
var bundleManifestRoot = catalogtest.CatalogRoot{Glob: "*/manifest.yaml", Least: 30, What: "every bundle manifest under bots/"}

func sortedSet(xs []string) []string {
	if len(xs) == 0 {
		return nil
	}
	out := slices.Clone(xs)
	sort.Strings(out)
	return slices.Compact(out)
}
