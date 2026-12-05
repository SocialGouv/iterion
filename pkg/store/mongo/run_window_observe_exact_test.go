//go:build iterion_exact

package mongo

import (
	"errors"
	"slices"
	"testing"

	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestObserveRunWindowListsExactRunsWithTheirObservation is ADR-181 D8 on a
// mixed window: legacy runs born before the grant and Exact runs born after
// it, the latter refused by a bare listing read. Every run is a record —
// none is filed as skipped — and each Exact record carries the observation of
// its protocol-1 header, under which a delayed read of the run reaches it.
func TestObserveRunWindowListsExactRunsWithTheirObservation(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
	for _, id := range []string{"legacy-a", "legacy-b"} {
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
	}
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	births := map[string]string{}
	for _, id := range []string{"exact-a", "exact-b"} {
		p, err := store.PrepareRunInvocation(ctx, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: id, WorkflowName: "wf"}})
		if err != nil {
			t.Fatal(err)
		}
		requireMongoBoundBirth(t, s, p, id, "", store.ExactValueFormat, store.IncarnationRunData)
		births[id] = p.Run.BirthID
		if _, err := s.LoadRunForListing(ctx, id); !errors.Is(err, store.ErrRunDataBindingRequired) {
			t.Fatalf("fixture: a bare listing read of the Exact run %s = %v, want ErrRunDataBindingRequired", id, err)
		}
	}
	for _, limit := range []int{0, 1, 3} {
		listed, skipped, err := s.ObserveRunWindow(ctx, store.RunWindow{Limit: limit})
		if err != nil {
			t.Fatalf("ObserveRunWindow(limit %d): %v", limit, err)
		}
		if len(skipped) != 0 {
			t.Fatalf("ObserveRunWindow(limit %d) skipped %+v: an Exact run is listed with its observation, never skipped", limit, skipped)
		}
		want := 4
		if limit > 0 {
			want = limit
		}
		if len(listed) != want {
			t.Fatalf("ObserveRunWindow(limit %d) listed %d records, want %d", limit, len(listed), want)
		}
		for _, l := range listed {
			requireListedObservation(t, ctx, s, l)
		}
	}
	listed, _, err := s.ObserveRunWindow(ctx, store.RunWindow{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, l := range listed {
		ids = append(ids, l.Run.ID)
		if birth, exact := births[l.Run.ID]; exact {
			if h := l.Binding().Header(); h.Protocol != store.IncarnationRunData || h.Format != store.ExactValueFormat || h.BirthID != birth {
				t.Errorf("Exact record %s carries the observation %+v, want format 2 × protocol 1 birth %q", l.Run.ID, h, birth)
			}
		}
	}
	slices.Sort(ids)
	if want := []string{"exact-a", "exact-b", "legacy-a", "legacy-b"}; !slices.Equal(ids, want) {
		t.Fatalf("ObserveRunWindow listed %v, want %v", ids, want)
	}
}
