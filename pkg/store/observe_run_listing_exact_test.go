//go:build iterion_exact

package store

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (GrantExactBirthsInTest).

const exactListingPR = "https://forge.example/org/repo/pull/7"

// exactListingFixture births, on one filesystem store, legacy runs before the
// exact-births grant and Exact runs after it: a parent and its child of each
// kind, every one stamped for each reverse query (a source card and a
// schedule, a watched card, a PR URL input, an alive status spending the
// credential "fp"). A bare LoadRun refuses the Exact ones.
func exactListingFixture(t *testing.T) (s *FilesystemRunStore, legacy, exact []string) {
	t.Helper()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	inputs := map[string]any{"pr_url": exactListingPR}
	if _, err := s.CreateRun(ctx, "legacy-parent", "wf", inputs); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateChildRun(ctx, "legacy-child", "wf", "legacy-parent", inputs); err != nil {
		t.Fatal(err)
	}
	grantExactBirths(t)
	setExactBirthsLedger(t, s, ExactBirthsApplied)
	parent, err := PrepareRunInvocation(ctx, s, NewRunInvocation{Spec: RunCreateSpec{ID: "exact-parent", WorkflowName: "wf", Inputs: inputs}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRunInvocation(parent.Context, s, NewRunInvocation{Spec: RunCreateSpec{ID: "exact-child", WorkflowName: "wf", ParentRunID: "exact-parent", Inputs: inputs}}); err != nil {
		t.Fatal(err)
	}
	legacy = []string{"legacy-parent", "legacy-child"}
	exact = []string{"exact-parent", "exact-child"}
	for _, id := range append(slices.Clone(legacy), exact...) {
		bound, run, err := ObserveRun(ctx, s, id)
		if err != nil {
			t.Fatalf("fixture: read %s: %v", id, err)
		}
		run.Source = &RunSource{IssueID: "card", ScheduleID: "sched"}
		run.WatchedIssueIDs = []string{"card"}
		run.Status = RunStatusRunning
		run.CredFingerprints = []string{"fp"}
		if err := s.SaveRun(bound, run); err != nil {
			t.Fatalf("fixture: stamp %s: %v", id, err)
		}
	}
	for _, id := range exact {
		if _, err := s.LoadRun(ctx, id); !errors.Is(err, ErrRunDataBindingRequired) {
			t.Fatalf("fixture: a bare LoadRun of the Exact run %s = %v, want ErrRunDataBindingRequired", id, err)
		}
		_, run, err := ObserveRun(ctx, s, id)
		if err != nil || run.DataProtocol != IncarnationRunData || run.FormatVersion != int(ExactValueFormat) {
			t.Fatalf("fixture: run %s is not an Exact birth: %+v, %v", id, run, err)
		}
	}
	return s, legacy, exact
}

// TestFilesystemReverseQueriesListExactRuns is ADR-181 D8 on the filesystem
// reverse-query scan: over a mixed legacy/Exact store every query lists the
// Exact runs it matches — none is skipped as a record the scan cannot read —
// and the strict views read every run instead of failing on an Exact one.
func TestFilesystemReverseQueriesListExactRuns(t *testing.T) {
	s, legacy, exact := exactListingFixture(t)
	ctx := context.Background()
	all := append(slices.Clone(legacy), exact...)
	sorted := func(ids []string) []string {
		out := slices.Clone(ids)
		slices.Sort(out)
		return out
	}
	for _, q := range []struct {
		name string
		list func() ([]string, error)
		want []string
	}{
		{"ListChildRuns(legacy-parent)", func() ([]string, error) { return s.ListChildRuns(ctx, "legacy-parent") }, []string{"legacy-child"}},
		{"ListChildRuns(exact-parent)", func() ([]string, error) { return s.ListChildRuns(ctx, "exact-parent") }, []string{"exact-child"}},
		{"ListRunsBySourceIssue", func() ([]string, error) { return s.ListRunsBySourceIssue(ctx, "card") }, all},
		{"ListRunsBySchedule", func() ([]string, error) { return s.ListRunsBySchedule(ctx, "sched") }, all},
		{"ListDeliverableWatchers", func() ([]string, error) { return s.ListDeliverableWatchers(ctx) }, all},
		{"ListRunsForPR (strict)", func() ([]string, error) { return s.ListRunsForPR(ctx, exactListingPR) }, all},
		{"ListAliveRunsForCapacity (strict)", func() ([]string, error) {
			runs, err := s.ListAliveRunsForCapacity(ctx)
			ids := make([]string, 0, len(runs))
			for _, r := range runs {
				ids = append(ids, r.ID)
			}
			return ids, err
		}, all},
	} {
		got, err := q.list()
		if err != nil {
			t.Errorf("%s over a mixed legacy/Exact store: %v", q.name, err)
			continue
		}
		if !slices.Equal(sorted(got), sorted(q.want)) {
			t.Errorf("%s = %v, want %v: an Exact run is read through the door, never skipped", q.name, got, q.want)
		}
	}
	if n, err := s.CountAliveRunsWithCredFingerprint(ctx, "fp", ""); err != nil || n != len(all) {
		t.Errorf("CountAliveRunsWithCredFingerprint = %d, %v; want %d, the Exact spenders counted", n, err, len(all))
	}
}
