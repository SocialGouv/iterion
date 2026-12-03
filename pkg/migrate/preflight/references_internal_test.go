package preflight

import (
	"fmt"
	"slices"
	"testing"
)

// The server returns a collection's groups in an order nothing promises:
// the rows, and so the fingerprint, are the same in both orders, and every
// record without a run id is one dangling row.
func TestFoldRunRefsIsTheSameInBothGroupOrders(t *testing.T) {
	groups := []runRefGroup{
		{RunID: nil, N: 2},
		{RunID: "live-run", N: 1},
		{RunID: "", N: 3},
		{RunID: "gone-run", N: 4},
		{RunID: int32(7), N: 5},
	}
	live := map[string]bool{"live-run": true}
	forward := fmt.Sprint(foldRunRefs(groups, live))
	reversed := slices.Clone(groups)
	slices.Reverse(reversed)
	if backward := fmt.Sprint(foldRunRefs(reversed, live)); backward != forward {
		t.Fatalf("the group order reached the rows:\n forward %s\nbackward %s", forward, backward)
	}
	want := fmt.Sprint([]runRefRow{
		{runID: noRunID, n: 10, dangling: true},
		{runID: "gone-run", n: 4, dangling: true},
		{runID: "live-run", n: 1},
	})
	if forward != want {
		t.Fatalf("rows = %s, want %s", forward, want)
	}
}

// A missing and an empty space_id are two server groups that decode to one
// space: they fold into one row whatever order the server returns them in.
func TestFoldMemoryGroupsIsTheSameInBothGroupOrders(t *testing.T) {
	groups := []memoryGroup{
		{SpaceID: "", N: 1, Revisions: 1, Bytes: 4},
		{SpaceID: "sp-b", N: 2, Revisions: 3, Bytes: 5},
		{SpaceID: "", N: 2, Revisions: 2, Bytes: 6},
		{SpaceID: "sp-a", N: 1, Revisions: 1, Bytes: 1},
	}
	forward := fmt.Sprint(foldMemoryGroups(groups))
	reversed := slices.Clone(groups)
	slices.Reverse(reversed)
	if backward := fmt.Sprint(foldMemoryGroups(reversed)); backward != forward {
		t.Fatalf("the group order reached the rows:\n forward %s\nbackward %s", forward, backward)
	}
	want := fmt.Sprint([]memoryGroup{
		{SpaceID: "", N: 3, Revisions: 3, Bytes: 10},
		{SpaceID: "sp-a", N: 1, Revisions: 1, Bytes: 1},
		{SpaceID: "sp-b", N: 2, Revisions: 3, Bytes: 5},
	})
	if forward != want {
		t.Fatalf("rows = %s, want %s", forward, want)
	}
}
