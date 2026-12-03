package catalogcorpus

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/SocialGouv/iterion/internal/catalogtest"
	"github.com/SocialGouv/iterion/pkg/bundle"
)

func TestCatalogSkillReferencesResolve(t *testing.T) {
	// Every shipped workflow, not only each entry: a skills: list resolves
	// against the DECLARING file's directory, so a subbot child and a bundle
	// sibling owe the gate exactly what a main.bot owes — and the guard that
	// globbed mains alone passed over every child's declarations. The
	// corpus table is floored per root, where the globs had an emptiness
	// check.
	all := catalogWorkflowFiles(t)

	checked := 0
	for _, botPath := range all {
		src, err := catalogtest.BotUnitSource(botPath)
		if err != nil {
			t.Fatalf("read %s: %v", botPath, err)
		}
		bundleDir := filepath.Dir(botPath)

		deps := catalogtest.DeclaredSkillDependencies(t, bundleDir)
		for _, declared := range catalogtest.DeclaredSkills(string(src)) {
			switch answerForSkillReference(declared, catalogtest.OperatorAttachedSkills, deps) {
			case skillOperatorAttached:
				continue
			case skillDeclaredDependency:
				// The bytes are the producer's and land at this exact path
				// at install time; what this bundle owes is a declaration
				// that resolves, which TestCatalogSkillDependenciesResolve
				// judges for every bundle at once.
				checked++
				continue
			}
			checked++
			path := filepath.Join(bundleDir, "skills", declared+".md")
			body, err := os.ReadFile(path)
			if err != nil {
				t.Errorf("%s declares skill %q, but %s does not exist.\n"+
					"A skills: entry that resolves to no file is silent: the runtime "+
					"mirrors nothing and the agent's Skill tool finds nothing.",
					botPath, declared, path)
				continue
			}
			// The mirrored skill is addressed by its FRONTMATTER name, so a
			// file whose name disagrees with its filename is reachable under
			// neither reliably.
			m := catalogtest.SkillFrontmatterNameRe.FindSubmatch(body)
			if m == nil {
				t.Errorf("%s: skill file %s has no `name:` frontmatter", botPath, path)
				continue
			}
			if got := string(m[1]); got != declared {
				t.Errorf("%s declares skill %q but %s carries `name: %s` — "+
					"filename and frontmatter must agree", botPath, declared, path, got)
			}
		}
	}

	if checked == 0 {
		t.Fatal("matched no skills: declaration at all — the regexp or the DSL changed")
	}
	t.Logf("checked %d skill reference(s) across %d catalog bot(s)", checked, len(all))
}

// skillAnswer is what answers a node's `skills:` name. Only one of the three
// is a file in THIS bundle; reading the other two as a missing document is
// how a deliberate choice turns into a false failure.
type skillAnswer int

const (
	// skillShipped: the bundle carries the document itself, which is what
	// the walk below verifies.
	skillShipped skillAnswer = iota
	// skillOperatorAttached: the operator supplies it from their library
	// (ADR-059's third tier), per the allowlist's reasoned entries.
	skillOperatorAttached
	// skillDeclaredDependency: `dependencies.skills` names it and the
	// install materializes the producer's bytes at skills/<name>.md
	// (ADR-144 clause 2).
	skillDeclaredDependency
)

// answerForSkillReference classifies one reference. The operator exception
// comes FIRST: a dependency on an attached name is refused outright by
// refuseUnresolvableSkillDependencies, and classifying it as a dependency
// here would hide that refusal behind an acceptance.
func answerForSkillReference(name string, attached map[string]string, deps map[string]bundle.SkillDependency) skillAnswer {
	if _, isAttached := attached[name]; isAttached {
		return skillOperatorAttached
	}
	if _, shared := deps[name]; shared {
		return skillDeclaredDependency
	}
	return skillShipped
}

// TestASkillReferenceIsAnsweredByOneOfThreeThings pins the classification the
// walk reads. A declared dependency accepted as a missing file would redden
// the gate for a bundle that correctly stopped carrying a copy; an
// operator-attached name read as a dependency would hide the refusal that
// says a catalog bot may not depend on it.
func TestASkillReferenceIsAnsweredByOneOfThreeThings(t *testing.T) {
	deps := map[string]bundle.SkillDependency{
		"verify-build":  {Name: "verify-build", From: "app-dev"},
		"deploy-target": {Name: "deploy-target", From: "app-dev"},
	}
	for name, tc := range map[string]struct {
		ref  string
		want skillAnswer
	}{
		"a shipped document":            {"copi-conversation", skillShipped},
		"a declared dependency":         {"verify-build", skillDeclaredDependency},
		"an operator-attached name":     {"deploy-target", skillOperatorAttached},
		"an operator name with no deps": {"deploy-onyxia-sspcloud", skillOperatorAttached},
	} {
		t.Run(name, func(t *testing.T) {
			if got := answerForSkillReference(tc.ref, catalogtest.OperatorAttachedSkills, deps); got != tc.want {
				t.Fatalf("answerForSkillReference(%q) = %d, want %d", tc.ref, got, tc.want)
			}
		})
	}
}
