package ciguard

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The dead-code gate (scripts/ci/deadcode, #3555) is a ratchet: its baseline
// may only shrink. Its own tests judge the helper; this guard judges how the
// repository CALLS it, because the one edit that turns a ratchet into a mute
// is in the Taskfile, not in the helper — a gate task that passes -prune
// rewrites the baseline and then reports green over a fixed entry, and one
// that passes -report judges a saved file instead of the tree.

const deadcodeGateCommand = "go run -mod=vendor ./scripts/ci/deadcode"

// TestTheDeadcodeGateJudgesTheTreeWithoutRewritingIt holds the `deadcode`
// task to the bare helper — no flag that prunes or substitutes the report —
// and its single failure path.
func TestTheDeadcodeGateJudgesTheTreeWithoutRewritingIt(t *testing.T) {
	t.Parallel()
	shape, ok := taskfileShapes(t)["deadcode"]
	if !ok {
		t.Fatalf("%s defines no `deadcode` task", taskfilePath)
	}
	if !shape.oneFailurePath {
		t.Fatalf("the `deadcode` task cannot fail in one place only: %s", shape.why())
	}
	if shape.command != deadcodeGateCommand {
		t.Fatalf("the `deadcode` task runs %q, want %q: a flag here (-prune rewrites the baseline, -report judges a saved file) turns the gate into something other than a verdict on the tree",
			shape.command, deadcodeGateCommand)
	}
}

// TestTheDeadcodeGateIsAMemberOfCheckAndOfTheLocalGate holds both callers:
// `task check` calls it directly, and the gate map lists it, so
// `task ci:gate` runs it whatever the row's `required` says.
func TestTheDeadcodeGateIsAMemberOfCheckAndOfTheLocalGate(t *testing.T) {
	t.Parallel()
	var doc struct {
		Tasks map[string]struct {
			Cmds []yaml.Node `yaml:"cmds"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(mustRead(t, taskfilePath), &doc); err != nil {
		t.Fatalf("parse %s: %v", taskfilePath, err)
	}
	var calls []string
	for _, c := range doc.Tasks["check"].Cmds {
		if name, ok := taskCallName(t, "check", c, false); ok {
			calls = append(calls, name)
		}
	}
	if !slices.Contains(calls, "deadcode") {
		t.Errorf("`task check` calls %v and not `deadcode`", calls)
	}
	if slices.Contains(calls, "deadcode:prune") {
		t.Errorf("`task check` calls `deadcode:prune`, which rewrites the baseline it then judges")
	}

	m := readGateMap(t)
	var rows []string
	for name, job := range m.Jobs {
		if slices.Contains(job.Members, "deadcode") {
			rows = append(rows, name)
		}
		if slices.Contains(job.Members, "deadcode:prune") {
			t.Errorf("gate map row %q runs `deadcode:prune`, which rewrites the baseline it then judges", name)
		}
	}
	if len(rows) == 0 {
		t.Fatalf("no row of %s names `deadcode` as a member: `task ci:gate` would never run it", gateMapPath)
	}
	for _, name := range rows {
		if !strings.Contains(m.Jobs[name].Residual, "deadcode") {
			t.Errorf("gate map row %q runs `deadcode`, which its CI job does not run yet, and its residual does not say so", name)
		}
	}
}
