package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestTeamAliveRunsTakeNoRunWriteLock: the cutover backstop reads each run as
// a listed record, without the run's write lock, so a writer holding one
// run's lock neither stalls the listing nor fails it after the lock's
// timeout: both alive runs are listed at once.
func TestTeamAliveRunsTakeNoRunWriteLock(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithTenant(context.Background(), "team")
	for _, id := range []string{"a", "b"} {
		run, err := s.CreateRun(ctx, id, "cutover", nil)
		if err != nil {
			t.Fatal(err)
		}
		run.TenantID = "team"
		run.Status = RunStatusRunning
		if err = s.SaveRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	held, err := s.acquireRunWriteLock("b")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Unlock() }()
	start := time.Now()
	ids, err := s.ListAliveRunsForTeam(ctx, "team")
	if elapsed := time.Since(start); err != nil || !slices.Equal(ids, []string{"a", "b"}) || elapsed > 5*time.Second {
		t.Fatalf("ids=%v err=%v after %s, want [a b] at once with b's write lock held", ids, err, elapsed)
	}
}
