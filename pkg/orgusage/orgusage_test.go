package orgusage

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// runCounterSuite exercises Counter semantics shared by both
// implementations so the memory variant stays in lock-step with Mongo.
func runCounterSuite(t *testing.T, c Counter) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)

	t.Run("unlimited still meters", func(t *testing.T) {
		for i := 0; i < 3; i++ {
			deny, err := c.AllowRun(ctx, OrgSubject("t-unlimited"), now, 0, 0)
			if err != nil || deny != DenyNone {
				t.Fatalf("AllowRun #%d: deny=%v err=%v", i, deny, err)
			}
		}
		u, err := c.Usage(ctx, OrgSubject("t-unlimited"), now)
		if err != nil {
			t.Fatalf("Usage: %v", err)
		}
		if u.Runs != 3 {
			t.Fatalf("Runs = %d, want 3", u.Runs)
		}
	})

	t.Run("cap denies without consuming", func(t *testing.T) {
		for i := 0; i < 2; i++ {
			if deny, err := c.AllowRun(ctx, OrgSubject("t-capped"), now, 2, 0); err != nil || deny != DenyNone {
				t.Fatalf("AllowRun #%d: deny=%v err=%v", i, deny, err)
			}
		}
		deny, err := c.AllowRun(ctx, OrgSubject("t-capped"), now, 2, 0)
		if err != nil {
			t.Fatalf("AllowRun denied: %v", err)
		}
		if deny != DenyRuns {
			t.Fatalf("deny = %v, want DenyRuns past the cap", deny)
		}
		u, _ := c.Usage(ctx, OrgSubject("t-capped"), now)
		if u.Runs != 2 {
			t.Fatalf("denied call consumed quota: Runs = %d, want 2", u.Runs)
		}
	})

	t.Run("months are disjoint buckets", func(t *testing.T) {
		if deny, _ := c.AllowRun(ctx, OrgSubject("t-months"), now, 1, 0); deny != DenyNone {
			t.Fatal("first month launch denied")
		}
		nextMonth := now.AddDate(0, 1, 0)
		deny, err := c.AllowRun(ctx, OrgSubject("t-months"), nextMonth, 1, 0)
		if err != nil || deny != DenyNone {
			t.Fatalf("next month launch: deny=%v err=%v", deny, err)
		}
		u, _ := c.Usage(ctx, OrgSubject("t-months"), now)
		if u.Runs != 1 {
			t.Fatalf("first month Runs = %d, want 1", u.Runs)
		}
	})

	t.Run("tenants are isolated", func(t *testing.T) {
		if deny, _ := c.AllowRun(ctx, OrgSubject("t-a"), now, 1, 0); deny != DenyNone {
			t.Fatal("t-a launch denied")
		}
		if deny, _ := c.AllowRun(ctx, OrgSubject("t-b"), now, 1, 0); deny != DenyNone {
			t.Fatal("t-b denied by t-a's consumption")
		}
	})

	t.Run("spend accumulates", func(t *testing.T) {
		if err := c.AddSpend(ctx, OrgSubject("t-spend"), now, 1.234, 1000, 200, 0); err != nil {
			t.Fatalf("AddSpend: %v", err)
		}
		if err := c.AddSpend(ctx, OrgSubject("t-spend"), now, 0.766, 500, 100, 0); err != nil {
			t.Fatalf("AddSpend: %v", err)
		}
		// Zero-valued spend must be a no-op, not an error.
		if err := c.AddSpend(ctx, OrgSubject("t-spend"), now, 0, 0, 0, 0); err != nil {
			t.Fatalf("AddSpend zero: %v", err)
		}
		u, err := c.Usage(ctx, OrgSubject("t-spend"), now)
		if err != nil {
			t.Fatalf("Usage: %v", err)
		}
		if u.CostUSD != 2.0 {
			t.Fatalf("CostUSD = %v, want 2.0", u.CostUSD)
		}
		if u.InputTokens != 1500 || u.OutputTokens != 300 {
			t.Fatalf("tokens = %d/%d, want 1500/300", u.InputTokens, u.OutputTokens)
		}
	})

	t.Run("empty month reads zero", func(t *testing.T) {
		u, err := c.Usage(ctx, OrgSubject("t-never-seen"), now)
		if err != nil {
			t.Fatalf("Usage: %v", err)
		}
		if u.Runs != 0 || u.CostUSD != 0 {
			t.Fatalf("expected zero usage, got %+v", u)
		}
		if u.Month != "2026-06" {
			t.Fatalf("Month = %q, want 2026-06", u.Month)
		}
	})

	t.Run("cost cap denies new launches", func(t *testing.T) {
		if err := c.AddSpend(ctx, OrgSubject("t-costcap"), now, 5.0, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
		deny, err := c.AllowRun(ctx, OrgSubject("t-costcap"), now, 0, CostToMillis(5.0))
		if err != nil {
			t.Fatalf("AllowRun: %v", err)
		}
		if deny != DenyCost {
			t.Fatalf("deny = %v, want DenyCost at the cap", deny)
		}
		// The denied launch must not have consumed a run increment.
		u, _ := c.Usage(ctx, OrgSubject("t-costcap"), now)
		if u.Runs != 0 {
			t.Fatalf("Runs = %d, want 0 after cost-cap denial", u.Runs)
		}
		// Under the cap → allowed.
		deny, _ = c.AllowRun(ctx, OrgSubject("t-costcap"), now, 0, CostToMillis(10.0))
		if deny != DenyNone {
			t.Fatalf("deny = %v, want allowed under a higher cap", deny)
		}
	})

	t.Run("concurrent launches never overshoot the cap", func(t *testing.T) {
		const cap = 10
		const callers = 40
		var wg sync.WaitGroup
		var mu sync.Mutex
		allowed := 0
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				deny, err := c.AllowRun(ctx, OrgSubject("t-race"), now, cap, 0)
				if err != nil {
					t.Errorf("AllowRun: %v", err)
					return
				}
				if deny == DenyNone {
					mu.Lock()
					allowed++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if allowed > cap {
			t.Fatalf("allowed %d launches past cap %d", allowed, cap)
		}
		u, _ := c.Usage(ctx, OrgSubject("t-race"), now)
		if u.Runs > cap {
			t.Fatalf("metered Runs = %d past cap %d", u.Runs, cap)
		}
	})

	// The fork review lane's per-contributor bound rides the SAME counter
	// as the org budget, on its own SUBJECT kind (ADR-162 decision 5): the
	// bound must hold and charge through both twins exactly as the org's
	// does — a Memory-only bound would meter nothing in production, a
	// Mongo-only one nothing in tests.
	t.Run("the fork author bound meters beside the org's", func(t *testing.T) {
		org := OrgSubject("t-fork-org")
		author := ForkAuthorSubject("t-fork-org", "github", "4242")
		// The org admits two launches while the author's own cap is one:
		// the SECOND is denied on the author's subject and consumes
		// neither budget.
		if deny, err := c.AllowRun(ctx, org, now, 0, 0); err != nil || deny != DenyNone {
			t.Fatalf("org AllowRun: deny=%v err=%v", deny, err)
		}
		if deny, err := c.AllowRun(ctx, author, now, 1, 0); err != nil || deny != DenyNone {
			t.Fatalf("author AllowRun #1: deny=%v err=%v", deny, err)
		}
		deny, err := c.AllowRun(ctx, author, now, 1, 0)
		if err != nil {
			t.Fatalf("author AllowRun #2: %v", err)
		}
		if deny != DenyRuns {
			t.Fatalf("author deny = %v, want DenyRuns past the per-contributor cap", deny)
		}
		if u, _ := c.Usage(ctx, author, now); u.Runs != 1 {
			t.Fatalf("author runs = %d, want 1 — a denied call consumes nothing", u.Runs)
		}
		// The runner's second charge lands on the author's subject and
		// trips the dollar cap for the NEXT launch, exactly as the org's
		// does.
		if err := c.AddSpend(ctx, author, now, 2.5, 10, 5, 0); err != nil {
			t.Fatalf("AddSpend: %v", err)
		}
		// maxRuns above the author's spent count so the DOLLAR cap is the
		// one that trips — the run cap already has its own row above.
		if deny, err := c.AllowRun(ctx, author, now, 5, CostToMillis(2)); err != nil || deny != DenyCost {
			t.Fatalf("author AllowRun past the dollar cap: deny=%v err=%v (want DenyCost)", deny, err)
		}
		if u, _ := c.Usage(ctx, author, now); u.Runs != 1 {
			t.Fatalf("author runs = %d after a dollar denial, want 1", u.Runs)
		}
		// ReleaseRun hands the author's unit back with the org's — the
		// admission handle's rollback releases BOTH counters.
		if err := c.ReleaseRun(ctx, author, now); err != nil {
			t.Fatalf("ReleaseRun: %v", err)
		}
		if u, _ := c.Usage(ctx, author, now); u.Runs != 0 {
			t.Fatalf("author runs = %d after a release, want 0", u.Runs)
		}
		// And the two subjects never collide: the org's budget is untouched
		// by the author's denials and charges.
		if u, _ := c.Usage(ctx, org, now); u.Runs != 1 || u.CostUSD != 0 {
			t.Fatalf("org usage = %+v, want the one admitted run and no spend leak", u)
		}
	})
}

// runPurgeSuite is the PurgeSubject half of the shared suite: every month
// of the purged subject goes, and nothing else does — not another kind on
// the same ids, not a subject the purged one is a prefix of.
func runPurgeSuite(t *testing.T, c Counter) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)
	team, _ := TeamSubject("o-purge", "t-1")
	longer, _ := TeamSubject("o-purge", "t-10")
	org := OrgSubject("o-purge")
	for _, s := range []Subject{team, longer, org} {
		for _, when := range []time.Time{now, now.AddDate(0, 1, 0)} {
			if deny, err := c.AllowRun(ctx, s, when, 0, 0); err != nil || deny != DenyNone {
				t.Fatalf("AllowRun %s: deny=%v err=%v", s, deny, err)
			}
		}
	}
	if err := c.PurgeSubject(ctx, team); err != nil {
		t.Fatalf("PurgeSubject: %v", err)
	}
	for _, when := range []time.Time{now, now.AddDate(0, 1, 0)} {
		if u, _ := c.Usage(ctx, team, when); u.Runs != 0 {
			t.Fatalf("purged subject still holds %d runs in %s", u.Runs, monthKey(when))
		}
		for _, kept := range []Subject{longer, org} {
			if u, _ := c.Usage(ctx, kept, when); u.Runs != 1 {
				t.Fatalf("%s holds %d runs in %s after purging %s, want 1 — the purge reached a subject it does not name", kept, u.Runs, monthKey(when), team)
			}
		}
	}
	if err := c.PurgeSubject(ctx, team); err != nil {
		t.Fatalf("purging a subject with no document: %v", err)
	}
}

func TestMemoryCounter(t *testing.T) {
	runPurgeSuite(t, NewMemoryCounter())
	runCounterSuite(t, NewMemoryCounter())
}

func TestCostMillisRoundTrip(t *testing.T) {
	cases := []struct {
		usd  float64
		want int64
	}{
		{0, 0}, {-1, 0}, {0.0004, 0}, {0.0005, 1}, {1.234, 1234}, {2.7185, 2719},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%v", c.usd), func(t *testing.T) {
			if got := CostToMillis(c.usd); got != c.want {
				t.Fatalf("CostToMillis(%v) = %d, want %d", c.usd, got, c.want)
			}
		})
	}
}
