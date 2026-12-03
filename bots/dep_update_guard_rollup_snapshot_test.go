package bots

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// rollupOffsetProg runs the check_rollup of a required-checks block — the
// code under test — against a stub that pages the way GitHub does (#3829):
// the cursor is an offset ("o<n>"), a page is 100 contexts, cut from the list
// as it stands at THAT request. A case names the successive states of the
// list, request k being served from states[min(k, len-1)], so a list
// re-sorted between two page requests is reproduced exactly. totalCount is
// the state's length unless the case sets `total`. It prints each verdict
// ("null" when the rollup is unreadable) and how many requests the read sent.
const rollupOffsetProg = `
out = []
for case in json.load(open(sys.argv[1])):
    states, served = case["states"], [0]
    def gql(q, v, states=states, case=case, served=served):
        state = states[min(served[0], len(states) - 1)]
        served[0] += 1
        after = v.get("after")
        if after is None:
            offset = 0
        elif isinstance(after, str) and after.startswith("o") and after[1:].isdigit():
            offset = int(after[1:])
        else:
            raise RuntimeError("the stub never handed out the cursor %r" % (after,))
        more = offset + 100 < len(state)
        info = {"hasNextPage": more, "endCursor": "o%d" % (offset + 100) if more else None}
        total = case.get("total") or len(state)
        return {"repository": {"pullRequest": {"commits": {"nodes": [{"commit": {"oid": OID,
            "statusCheckRollup": {"contexts": {"totalCount": total, "pageInfo": info,
                "nodes": state[offset:offset + 100]}}}}]}}}}
    out.append({"verdict": json.dumps(check_rollup(gql, "SocialGouv", "iterion", 3803, PIN)), "requests": served[0]})
print(json.dumps(out))
`

// offsetCase is one rollup read through rollupOffsetProg.
type offsetCase struct {
	States [][]map[string]any `json:"states"`
	Total  int                `json:"total,omitempty"`
}

type offsetResult struct {
	Verdict  string `json:"verdict"`
	Requests int    `json:"requests"`
}

func rollupOffsetVerdicts(t *testing.T, node string, cases []offsetCase) []offsetResult {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	const open, closing = "# >>> vetty-required-checks/v1", "# <<< vetty-required-checks/v1"
	prog := "import json, sys\n" + sentinelBlock(t, node, open, closing) + "\n" +
		fmt.Sprintf("OID, PIN = %q, %q\n", rollupOid, rollupPin) + rollupOffsetProg
	dir := t.TempDir()
	progPath, inPath := filepath.Join(dir, "rollup.py"), filepath.Join(dir, "cases.json")
	in, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(progPath, []byte(prog), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inPath, in, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command("python3", "-I", progPath, inPath).CombinedOutput()
	if err != nil {
		t.Fatalf("check_rollup of %s: %v\n%s", node, err, raw)
	}
	var got []offsetResult
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("check_rollup of %s printed %q: %v", node, raw, err)
	}
	if len(got) != len(cases) {
		t.Fatalf("check_rollup of %s answered %d reads of %d", node, len(got), len(cases))
	}
	return got
}

// snapshotRollup is a rollup of n contexts: green optional checks, each its
// own run, `revi/review` as a passing required StatusContext at index
// status, and `test` — required and FAILING — at index failing.
func snapshotRollup(n, status, failing int) []map[string]any {
	out := make([]map[string]any, 0, n)
	for i := range n {
		switch i {
		case status:
			out = append(out, map[string]any{"__typename": "StatusContext", "context": "revi/review", "state": "SUCCESS", "isRequired": true})
		case failing:
			out = append(out, checkRunAt(map[string]any{"name": "test", "status": "COMPLETED", "conclusion": "FAILURE", "isRequired": true},
				at{actionsApp, "2026-11-26T18:47:02Z", 124125697108, "2026-11-26T18:47:05Z", 140112069999}))
		default:
			out = append(out, greenCheck(i))
		}
	}
	return out
}

func greenCheck(i int) map[string]any {
	return checkRunAt(map[string]any{"name": fmt.Sprintf("check-%03d", i), "status": "COMPLETED", "conclusion": "SUCCESS", "isRequired": false},
		at{actionsApp, "2026-11-26T18:47:02Z", 124125697108, "2026-11-26T18:47:05Z", 140112060000 + int64(i)})
}

func without(nodes []map[string]any, i int) []map[string]any {
	return slices.Delete(slices.Clone(nodes), i, i+1)
}

func inserted(nodes []map[string]any, i int, n map[string]any) []map[string]any {
	return slices.Insert(slices.Clone(nodes), i, n)
}

// TestDepUpdateGuardRollupPagedReadIsASnapshot: GitHub pages the rollup by
// offset into a list it re-sorts on every request, so between two page
// requests a context can slide across the boundary and be skipped — here the
// failing required `test`. Each case below skips it in a way only one of the
// rules catches, so each rule is seen to matter on its own:
//
//   - a context removed and another added between the pages: the count holds
//     and nothing repeats, only a second pass differs (mutation: read once);
//   - a list that oscillates, so the second pass reproduces the skew, while
//     `revi/review` sits on both pages (mutation: let a StatusContext repeat);
//   - a context removed while the list oscillates: the pages state different
//     totals (mutation: drop the per-page totalCount check);
//   - a last page shorter than the stated total (mutation: drop the length
//     check).
//
// The controls read a stable two-page rollup whole, and a one-page rollup
// with a single request, never re-read.
func TestDepUpdateGuardRollupPagedReadIsASnapshot(t *testing.T) {
	const failing = `[["test"], [], ["revi/review"]]`
	a := snapshotRollup(120, 99, 100) // revi/review last on page 1, test first on page 2
	// A context leaves page 1 and one arrives on page 2: test slides onto
	// page 1 after it was read, and nothing repeats.
	moved := inserted(without(a, 10), 110, greenCheck(500))
	// test re-sorted onto page 1, which pushes revi/review onto page 2.
	resorted := inserted(without(a, 100), 50, a[100])
	cases := []struct {
		name     string
		read     offsetCase
		want     string
		requests int
	}{
		{"a stable two-page rollup is read whole, twice", offsetCase{States: [][]map[string]any{a}}, failing, 4},
		{"a one-page rollup is read once", offsetCase{States: [][]map[string]any{snapshotRollup(50, 0, 1)}}, failing, 1},
		{"a context removed and one added between the pages", offsetCase{States: [][]map[string]any{a, moved}}, "null", 4},
		{"an oscillating re-sort that repeats a status", offsetCase{States: [][]map[string]any{a, resorted, a, resorted}}, "null", 4},
		{"a context removed while the list oscillates", offsetCase{States: [][]map[string]any{a, without(a, 0), a, without(a, 0)}}, "null", 2},
		{"a last page shorter than the stated total", offsetCase{States: [][]map[string]any{a}, Total: 121}, "null", 2},
	}
	reads := make([]offsetCase, len(cases))
	for i, c := range cases {
		reads[i] = c.read
	}
	for _, node := range rollupNodes {
		got := rollupOffsetVerdicts(t, node, reads)
		for i, c := range cases {
			if got[i].Verdict != c.want || got[i].Requests != c.requests {
				t.Errorf("%s: %s reads %s in %d request(s), want %s in %d", node, c.name, got[i].Verdict, got[i].Requests, c.want, c.requests)
			}
		}
	}
}
