package backendcaps

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// ADR-178 freezes claude_code as a declared subscription bridge until its
// retirement in v9: it gains no capability. Its capability cells are the
// literal table below, compared with the embedded registry on every cell's
// name, axis, verdict, scoped verdicts and subject. Evidence paths and detail
// prose are not frozen — they follow the code — and neither is the `proof`
// block, which records what was measured, not what is wired.
//
// The registry golden (TestRegistryGolden) has an update flag; this table has
// none on purpose. A cell that moves is an edit of this table, read in review
// against the freeze rule: a cell may move toward `typed-refused` (a gap
// refused instead of left silent) or down (the upstream CLI dropped it), never
// up. A cell new to the row passes only as `typed-refused` in every verdict it
// carries: a capability claw gains enters claude_code refused, as the parity
// rule asks, and any other new cell is a capability the bridge gains.
var frozenClaudeCodeCells = map[string]string{
	"auto-memory":              "memory|shipped",
	"auto-memory-prompt":       "memory|inert",
	"bundle-skills":            "bundle-skills|unknown",
	"codemode":                 "codemode|typed-refused",
	"command-override":         "workspace-commands|shipped",
	"detection":                "detection|shipped",
	"fork":                     "fork|shipped",
	"image-presence":           "image/presence|shipped|runner=shipped,sandbox=shipped|claude",
	"interaction-async":        "interaction|shipped",
	"interaction-sync":         "interaction|shipped",
	"mcp-forwarding":           "MCP|shipped",
	"metering":                 "metering|unknown",
	"native-tool-roster":       "allowed-tools|partial",
	"permission-ask":           "permission|shipped",
	"permission-deny":          "permission|shipped",
	"permission-external-hook": "permission|inert",
	"provider-chain":           "provider|shipped",
	"proxy-ssrf":               "proxy/SSRF|unknown",
	"reasoning-effort":         "reasoning-effort|shipped",
	"session-id-resume":        "resume|shipped",
	"session-persist":          "session|shipped",
	"subagents":                "subagents|shipped",
	"tool-list":                "allowed-tools|partial",
	"tool-resolution":          "allowed-tools|inert",
	"workspace-commands":       "workspace-commands|shipped",
}

// frozenCellKey renders the frozen facets of a cell in the table's form:
// axis|verdict, then the scoped verdicts and the subject when the cell has
// them.
func frozenCellKey(c Cell) string {
	key := c.Axis + "|" + c.Verdict
	if len(c.Scoped) == 0 && c.Subject == "" {
		return key
	}
	scoped := make([]string, 0, len(c.Scoped))
	for _, scope := range slices.Sorted(maps.Keys(c.Scoped)) {
		scoped = append(scoped, scope+"="+c.Scoped[scope])
	}
	return key + "|" + strings.Join(scoped, ",") + "|" + c.Subject
}

// refusedEverywhere reports whether every verdict of c, scoped ones included,
// is typed-refused.
func refusedEverywhere(c Cell) bool {
	if c.Verdict != TypedRefused {
		return false
	}
	for _, v := range c.Scoped {
		if v != TypedRefused {
			return false
		}
	}
	return true
}

// claudeCodeFreezeViolations compares one backend row with the frozen table.
func claudeCodeFreezeViolations(row Backend, frozen map[string]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range row.Cells {
		if seen[c.Name] {
			out = append(out, fmt.Sprintf("cell %q appears twice in the %s row", c.Name, row.Name))
			continue
		}
		seen[c.Name] = true
		want, ok := frozen[c.Name]
		switch got := frozenCellKey(c); {
		case !ok && refusedEverywhere(c):
		case !ok:
			out = append(out, fmt.Sprintf("cell %q (%s) is new on %s — a new cell is allowed only as typed-refused", c.Name, got, row.Name))
		case got != want:
			out = append(out, fmt.Sprintf("cell %q moved on %s: frozen %s, registry %s", c.Name, row.Name, want, got))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(frozen)) {
		if !seen[name] {
			out = append(out, fmt.Sprintf("cell %q left the %s row", name, row.Name))
		}
	}
	return out
}

func TestTheClaudeCodeRowIsFrozen(t *testing.T) {
	var row *Backend
	for i := range inventory.Backends {
		if inventory.Backends[i].Name == ClaudeCode {
			row = &inventory.Backends[i]
		}
	}
	if row == nil {
		t.Fatalf("registry.json has no %s row: if the bridge retired (ADR-178, v9), retire this guard with it", ClaudeCode)
	}
	if len(row.Cells) == 0 {
		t.Fatalf("the %s row has no cells — the registry decode broke, and every comparison below would pass on nothing", ClaudeCode)
	}
	for _, v := range claudeCodeFreezeViolations(*row, frozenClaudeCodeCells) {
		t.Errorf("%s\n\tADR-178 freezes claude_code: no capability is added, a gap is refused with a typed diagnostic. A cell enters the row only as typed-refused, and moves only toward typed-refused or down, by an edit of frozenClaudeCodeCells read in review — never by regenerating the golden", v)
	}
}

// The comparison must see each way a row can move; a stub row exercises it.
func TestTheClaudeCodeFreezeSeesEveryMove(t *testing.T) {
	frozen := map[string]string{"a": "x|shipped", "b": "y|unknown"}
	for _, tc := range []struct {
		name  string
		cells []Cell
		want  string
	}{
		{"verdict up", []Cell{{Name: "a", Axis: "x", Verdict: "shipped"}, {Name: "b", Axis: "y", Verdict: "shipped"}}, `cell "b" moved`},
		{"axis", []Cell{{Name: "a", Axis: "z", Verdict: "shipped"}, {Name: "b", Axis: "y", Verdict: "unknown"}}, `cell "a" moved`},
		{"new cell", []Cell{{Name: "a", Axis: "x", Verdict: "shipped"}, {Name: "b", Axis: "y", Verdict: "unknown"}, {Name: "c", Axis: "z", Verdict: "shipped"}}, `cell "c" (z|shipped) is new`},
		{"cell gone", []Cell{{Name: "a", Axis: "x", Verdict: "shipped"}}, `cell "b" left`},
		{"scoped", []Cell{{Name: "a", Axis: "x", Verdict: "shipped", Scoped: map[string]string{"runner": "shipped"}}, {Name: "b", Axis: "y", Verdict: "unknown"}}, `cell "a" moved`},
		{"duplicate", []Cell{{Name: "a", Axis: "x", Verdict: "shipped"}, {Name: "a", Axis: "x", Verdict: "shipped"}, {Name: "b", Axis: "y", Verdict: "unknown"}}, `appears twice`},
		{"new cell with a scope above typed-refused", []Cell{{Name: "a", Axis: "x", Verdict: "shipped"}, {Name: "b", Axis: "y", Verdict: "unknown"}, {Name: "c", Axis: "z", Verdict: TypedRefused, Scoped: map[string]string{"runner": "shipped"}}}, `cell "c" (z|typed-refused|runner=shipped|) is new`},
	} {
		got := claudeCodeFreezeViolations(Backend{Name: "stub", Cells: tc.cells}, frozen)
		if len(got) != 1 || !strings.Contains(got[0], tc.want) {
			t.Errorf("%s: violations %q, want one containing %q", tc.name, got, tc.want)
		}
	}
	unchanged := []Cell{{Name: "a", Axis: "x", Verdict: "shipped", Evidence: []string{"moved.go:1"}, Detail: "rewritten"}, {Name: "b", Axis: "y", Verdict: "unknown"}}
	if got := claudeCodeFreezeViolations(Backend{Name: "stub", Cells: unchanged}, frozen); len(got) != 0 {
		t.Errorf("evidence and detail follow the code and are not frozen, got %q", got)
	}
	// The parity rule refuses on claude_code what claw gains: that cell enters
	// the row as typed-refused and is not a move.
	refused := append(slices.Clone(unchanged), Cell{Name: "c", Axis: "z", Verdict: TypedRefused})
	if got := claudeCodeFreezeViolations(Backend{Name: "stub", Cells: refused}, frozen); len(got) != 0 {
		t.Errorf("a new cell refused with a typed diagnostic is the freeze rule's own answer, got %q", got)
	}
}
