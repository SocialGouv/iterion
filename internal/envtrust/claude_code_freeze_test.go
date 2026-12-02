package envtrust

import (
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/sweepwalk"
)

// ADR-178 freezes claude_code as a declared subscription bridge until its
// retirement in v9: it gains no capability and no knob. The knobs are the
// ITERION_CLAUDE_CODE_* names, and the two literal sets below pin them:
//
//   - frozenClaudeCodeKnobs, every such name the engine's production source
//     spells as a string literal under pkg, cmd and internal — the reads
//     pkg/platformcfg's TestEveryEngineEnvNameIsClassified holds to a
//     classification. operator.go is left out of the walk: it is the
//     classification itself, and a table read into the inventory it is
//     judged against would keep every name it lists alive;
//   - frozenOperatorGradeClaudeCodeKnobs, the subset this package's operator
//     inventory refuses as a bot var (operatorInfraNames). The 7 others are
//     the writable bot vars pkg/platformcfg lists.
//
// A new knob, a dropped one or a name moving into the operator inventory is
// an edit of these sets, read in review against the freeze rule. There is no
// update flag. When the bridge retires (v9), the names leave with it and the
// sets go empty with them.
//
// The family is defined by its prefix. A knob the bridge reads under another
// name, or a name the source builds at run time, is outside these sets: the
// freeze holds it in review, not here.
var frozenClaudeCodeKnobs = []string{
	"ITERION_CLAUDE_CODE_BACKGROUND_ANSWER_WAIT",
	"ITERION_CLAUDE_CODE_BACKGROUND_AUTOTURN_GRACE",
	"ITERION_CLAUDE_CODE_BACKGROUND_FINALIZE_TIMEOUT",
	"ITERION_CLAUDE_CODE_BACKGROUND_IDLE_SETTLE",
	"ITERION_CLAUDE_CODE_BACKGROUND_LIFECYCLE",
	"ITERION_CLAUDE_CODE_BACKGROUND_RESULT_WAIT",
	"ITERION_CLAUDE_CODE_BACKGROUND_TASKS",
	"ITERION_CLAUDE_CODE_BACKGROUND_WAIT",
	"ITERION_CLAUDE_CODE_CLOSE_GRACE",
	"ITERION_CLAUDE_CODE_CLOSE_TERM",
	"ITERION_CLAUDE_CODE_DISALLOW_ORCHESTRATION_TOOLS",
	"ITERION_CLAUDE_CODE_MAX_TOOL_ERRORS",
	"ITERION_CLAUDE_CODE_NO_PROGRESS_TIMEOUT",
	"ITERION_CLAUDE_CODE_ORCH_RECOVERY_TIMEOUT",
	"ITERION_CLAUDE_CODE_ORCH_STALL_TIMEOUT",
	"ITERION_CLAUDE_CODE_SETTING_SOURCES",
	"ITERION_CLAUDE_CODE_STREAM_COLD_TIMEOUT",
	"ITERION_CLAUDE_CODE_STREAM_IDLE_TIMEOUT",
	"ITERION_CLAUDE_CODE_STRICT_MCP",
	"ITERION_CLAUDE_CODE_THINKING_DISPLAY",
}

var frozenOperatorGradeClaudeCodeKnobs = []string{
	"ITERION_CLAUDE_CODE_BACKGROUND_ANSWER_WAIT",
	"ITERION_CLAUDE_CODE_BACKGROUND_AUTOTURN_GRACE",
	"ITERION_CLAUDE_CODE_BACKGROUND_FINALIZE_TIMEOUT",
	"ITERION_CLAUDE_CODE_BACKGROUND_IDLE_SETTLE",
	"ITERION_CLAUDE_CODE_BACKGROUND_LIFECYCLE",
	"ITERION_CLAUDE_CODE_BACKGROUND_RESULT_WAIT",
	"ITERION_CLAUDE_CODE_BACKGROUND_TASKS",
	"ITERION_CLAUDE_CODE_BACKGROUND_WAIT",
	"ITERION_CLAUDE_CODE_DISALLOW_ORCHESTRATION_TOOLS",
	"ITERION_CLAUDE_CODE_MAX_TOOL_ERRORS",
	"ITERION_CLAUDE_CODE_NO_PROGRESS_TIMEOUT",
	"ITERION_CLAUDE_CODE_SETTING_SOURCES",
	"ITERION_CLAUDE_CODE_STRICT_MCP",
}

const claudeCodeKnobPrefix = "ITERION_CLAUDE_CODE_"

// claudeCodeKnobLiteral is a name spelled as an interpreted or raw string
// literal, alone or as the head of a NAME=value pair. A `${NAME:-…}` inside a
// comment is documentation, not a read.
var claudeCodeKnobLiteral = regexp.MustCompile("[\"`](" + claudeCodeKnobPrefix + "[A-Z0-9_]+)[\"`=]")

// claudeCodeKnobSourceRoots are the trees whose production source reads the
// engine's environment.
var claudeCodeKnobSourceRoots = []string{"pkg/", "cmd/", "internal/"}

// claudeCodeKnobClassification is the operator inventory's file, skipped by
// the walk.
const claudeCodeKnobClassification = "internal/envtrust/operator.go"

// setDiff returns the names of got missing from want, and of want missing
// from got, each sorted.
func setDiff(got, want []string) (added, removed []string) {
	g, w := map[string]bool{}, map[string]bool{}
	for _, n := range got {
		g[n] = true
	}
	for _, n := range want {
		w[n] = true
	}
	for _, n := range slices.Sorted(maps.Keys(g)) {
		if !w[n] {
			added = append(added, n)
		}
	}
	for _, n := range slices.Sorted(maps.Keys(w)) {
		if !g[n] {
			removed = append(removed, n)
		}
	}
	return added, removed
}

func TestTheClaudeCodeKnobFamilyIsFrozen(t *testing.T) {
	if !claudeCodeKnobLiteral.MatchString(`os.Getenv("ITERION_CLAUDE_CODE_STRICT_MCP")`) ||
		!claudeCodeKnobLiteral.MatchString(`"ITERION_CLAUDE_CODE_BACKGROUND_TASKS=1"`) ||
		!claudeCodeKnobLiteral.MatchString("os.Getenv(`ITERION_CLAUDE_CODE_STRICT_MCP`)") ||
		claudeCodeKnobLiteral.MatchString(`// model: "${ITERION_CLAUDE_CODE_MODEL:-x}"`) {
		t.Fatalf("the literal matcher no longer reads a knob the way the engine spells one — the family below is unchecked")
	}
	root := sweepwalk.ModuleRoot(t)
	seen := map[string]bool{}
	files, skipped := 0, 0
	sweepwalk.GoFiles(t, root, func(rel, path string) {
		if strings.HasSuffix(rel, "_test.go") || !slices.ContainsFunc(claudeCodeKnobSourceRoots, func(p string) bool { return strings.HasPrefix(rel, p) }) {
			return
		}
		if rel == claudeCodeKnobClassification {
			skipped++
			return
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		files++
		for _, m := range claudeCodeKnobLiteral.FindAllStringSubmatch(string(src), -1) {
			seen[m[1]] = true
		}
	})
	if files == 0 {
		t.Fatalf("no production Go file read under %v from %s — the walk moved and the family below went unchecked", claudeCodeKnobSourceRoots, root)
	}
	if skipped != 1 {
		t.Fatalf("the walk skipped %s %d times, want once — the classification file moved, and wherever it went it would certify its own names as read", claudeCodeKnobClassification, skipped)
	}
	added, removed := setDiff(slices.Collect(maps.Keys(seen)), frozenClaudeCodeKnobs)
	for _, n := range added {
		t.Errorf("%s is a new claude_code knob: ADR-178 freezes claude_code (no new knob until it retires in v9) — answer the need on claw, or edit frozenClaudeCodeKnobs in review with the reason", n)
	}
	for _, n := range removed {
		t.Errorf("%s is no longer spelled by the engine's source: drop it from frozenClaudeCodeKnobs, in review", n)
	}
}

func TestNoNewClaudeCodeKnobIsOperatorGrade(t *testing.T) {
	var classified []string
	for name := range operatorInfraNames {
		if strings.HasPrefix(name, claudeCodeKnobPrefix) {
			classified = append(classified, name)
		}
	}
	added, removed := setDiff(classified, frozenOperatorGradeClaudeCodeKnobs)
	for _, n := range added {
		t.Errorf("%s is newly classified in operator.go: ADR-178 freezes the claude_code knob family — a new name is an edit of frozenOperatorGradeClaudeCodeKnobs and frozenClaudeCodeKnobs, in review", n)
	}
	for _, n := range removed {
		t.Errorf("%s left operator.go's inventory: a frozen knob a stored bot var could now set — restore it, or edit frozenOperatorGradeClaudeCodeKnobs in review with the reason", n)
	}
	// A prefix entry would classify the whole family at once, and every name
	// a later change spells under it with it.
	for _, p := range operatorInfraPrefixes {
		if strings.HasPrefix(claudeCodeKnobPrefix, p) || strings.HasPrefix(p, claudeCodeKnobPrefix) {
			t.Errorf("operatorInfraPrefixes holds %q, which classifies %s* names wholesale: the frozen family is classified name by name", p, claudeCodeKnobPrefix)
		}
	}
	for _, n := range frozenOperatorGradeClaudeCodeKnobs {
		if !slices.Contains(frozenClaudeCodeKnobs, n) {
			t.Errorf("%s is pinned operator-grade but absent from frozenClaudeCodeKnobs: the two sets disagree", n)
		}
	}
}
