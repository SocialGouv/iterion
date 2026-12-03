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

// deadcodeTaskKeys is everything the `deadcode` task definition may carry.
// Every other go-task key changes whether or where the command runs, or what
// its exit means: `if`, `status`, `sources` and `platforms` skip it with exit
// 0, `ignore_error` swallows its failure, `dir`, `env` and `vars` move or
// reconfigure the analysis it certifies.
var deadcodeTaskKeys = map[string]bool{"desc": true, "cmds": true}

// checkTaskKeys is everything the `check` task definition may carry, for the
// same reason one level up: `if`, `sources` and `ignore_error` on `check`
// let it exit 0 with the dead-code gate red or never run.
var checkTaskKeys = map[string]bool{"desc": true, "cmds": true}

// taskfileTaskNodes reads each task definition as its raw mapping, so a key
// no typed shape declares is still seen.
func taskfileTaskNodes(t *testing.T) map[string]yaml.Node {
	t.Helper()
	var doc struct {
		Tasks map[string]yaml.Node `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(mustRead(t, taskfilePath), &doc); err != nil {
		t.Fatalf("parse %s: %v", taskfilePath, err)
	}
	return doc.Tasks
}

// mappingKeys lists the keys of a YAML mapping, in file order.
func mappingKeys(n yaml.Node) []string {
	var keys []string
	for i := 0; i+1 < len(n.Content); i += 2 {
		keys = append(keys, n.Content[i].Value)
	}
	return keys
}

// TestTheDeadcodeGateJudgesTheTreeWithoutRewritingIt holds the `deadcode`
// task to the bare helper — no flag that prunes or substitutes the report —
// its single failure path, and no task key that skips the command or
// swallows its exit.
func TestTheDeadcodeGateJudgesTheTreeWithoutRewritingIt(t *testing.T) {
	t.Parallel()
	shape, ok := taskfileShapes(t)["deadcode"]
	if !ok {
		t.Fatalf("%s defines no `deadcode` task", taskfilePath)
	}
	if !shape.oneFailurePath {
		t.Fatalf("the `deadcode` task cannot fail in one place only: %s", shape.why())
	}
	def := taskfileTaskNodes(t)["deadcode"]
	if def.Kind != yaml.MappingNode {
		t.Fatalf("the `deadcode` task is a YAML %v, want a mapping of desc and cmds", def.Kind)
	}
	for _, k := range mappingKeys(def) {
		if !deadcodeTaskKeys[k] {
			t.Fatalf("the `deadcode` task carries `%s:`: only desc and cmds are allowed, because any other key can skip the analysis, swallow its failure or change what it judges", k)
		}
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
	def := taskfileTaskNodes(t)["check"]
	if def.Kind != yaml.MappingNode {
		t.Fatalf("the `check` task is a YAML %v, want a mapping of desc and cmds", def.Kind)
	}
	for _, k := range mappingKeys(def) {
		if !checkTaskKeys[k] {
			t.Errorf("the `check` task carries `%s:`: only desc and cmds are allowed, because any other key can skip `check` or let it exit 0 with `deadcode` red", k)
		}
	}
	var calls []string
	for _, c := range doc.Tasks["check"].Cmds {
		name, ok := taskCallName(t, "check", c, false)
		if !ok {
			continue
		}
		calls = append(calls, name)
		if name != "deadcode" {
			continue
		}
		// A key beside `task` conditions the call: `if` skips it, and
		// `ignore_error` lets `check` go on and exit 0 after it failed.
		for _, k := range mappingKeys(c) {
			if k != "task" {
				t.Errorf("`task check` calls `deadcode` with `%s:`: the call carries `task` alone, or `check` can pass without the gate having passed", k)
			}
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

// TestTheTaskfileRunsEveryTaskCallAgain refuses a Taskfile-level `run:` other
// than `always`. Under `once` or `when_changed`, go-task answers a repeated
// call to `deadcode` with the outcome of none: a first call made with
// `ignore_error` from another task swallows the failure, and the direct call
// from `check` then returns success without running the analysis.
func TestTheTaskfileRunsEveryTaskCallAgain(t *testing.T) {
	t.Parallel()
	var doc struct {
		Run *string `yaml:"run"`
	}
	if err := yaml.Unmarshal(mustRead(t, taskfilePath), &doc); err != nil {
		t.Fatalf("parse %s: %v", taskfilePath, err)
	}
	if doc.Run != nil && *doc.Run != "always" {
		t.Fatalf("%s sets `run: %s` for every task: a repeated call to `deadcode` would then succeed without running, so `task check` could pass over a red gate", taskfilePath, *doc.Run)
	}
}
