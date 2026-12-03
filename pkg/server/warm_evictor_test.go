package server

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/queue"
	natsq "github.com/SocialGouv/iterion/pkg/queue/nats"
	"github.com/SocialGouv/iterion/pkg/store"
)

// evictorRig is a warm evictor over a filesystem store whose runs are held
// warm, with the queue's backlog and the warm subject faked.
type evictorRig struct {
	t       *testing.T
	st      *store.FilesystemRunStore
	backlog map[string]uint64
	mu      sync.Mutex
	parked  []string
	ev      *warmEvictor
	now     time.Time
}

func newEvictorRig(t *testing.T) *evictorRig {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	g := &evictorRig{t: t, st: st, backlog: map[string]uint64{}, now: time.Now().UTC().Truncate(time.Millisecond)}
	g.ev = &warmEvictor{
		holds:   st,
		pools:   func(context.Context) ([]string, error) { return []string{"", "gpu"}, nil },
		backlog: func(_ context.Context, pool string) (uint64, error) { return g.backlog[pool], nil },
		send: func(_ context.Context, runID string, cmd queue.WarmCommand, admitted store.LeaseIdentity, _ time.Duration) (queue.WarmReply, error) {
			if cmd.Kind != queue.WarmPark || cmd.Reason != "evicted" {
				t.Errorf("sent %+v, want an eviction park", cmd)
			}
			g.mu.Lock()
			g.parked = append(g.parked, runID)
			g.mu.Unlock()
			return queue.WarmReply{Outcome: queue.WarmParked}, nil
		},
		now:     func() time.Time { return g.now },
		infof:   func(string, ...any) {},
		warnf:   func(string, ...any) {},
		pending: map[string]warmEviction{},
	}
	return g
}

// hold pauses runID at a gate and holds it warm since since, in pool.
func (g *evictorRig) hold(runID, pool string, since time.Time) {
	g.t.Helper()
	ctx := context.Background()
	if _, err := g.st.CreateRun(ctx, runID, "wf", nil); err != nil {
		g.t.Fatal(err)
	}
	if err := g.st.UpdateRunStatus(ctx, runID, store.RunStatusRunning, ""); err != nil {
		g.t.Fatal(err)
	}
	if err := g.st.PauseRun(ctx, runID, &store.Checkpoint{NodeID: "gate", InteractionID: "i-" + runID}); err != nil {
		g.t.Fatal(err)
	}
	if ok, err := g.st.SetWarmHold(ctx, runID, store.WarmHold{Since: since, Until: since.Add(time.Hour), NodeID: "gate", InteractionID: "i-" + runID, Pool: pool, PauseSeq: 3}); err != nil || !ok {
		g.t.Fatalf("hold %s: %v %v", runID, ok, err)
	}
}

func (g *evictorRig) release(runID string, since time.Time) {
	g.t.Helper()
	if err := g.st.ClearWarmHold(context.Background(), runID, since); err != nil {
		g.t.Fatal(err)
	}
}

func (g *evictorRig) parkedRuns() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.parked...)
}

// A waiting launch parks the OLDEST hold of its pool — whatever order the
// holds were taken in — and one at a time: the next only once the first's
// park has landed and the launch still waits.
func TestWarmEvictor_parksTheOldestHoldOneAtATime(t *testing.T) {
	for _, order := range []string{"oldest first", "youngest first"} {
		t.Run(order, func(t *testing.T) {
			g := newEvictorRig(t)
			old, young := g.now.Add(-10*time.Minute), g.now.Add(-time.Minute)
			if order == "oldest first" {
				g.hold("run-a-old", "", old)
				g.hold("run-z-young", "", young)
			} else {
				g.hold("run-z-young", "", young)
				g.hold("run-a-old", "", old)
			}
			// Named so the id order agrees with neither: the age decides.
			g.backlog[""] = 1
			ctx := context.Background()
			g.ev.pass(ctx)
			if got := g.parkedRuns(); len(got) != 1 || got[0] != "run-a-old" {
				t.Fatalf("parked %v, want the oldest hold", got)
			}
			g.ev.pass(ctx)
			if got := g.parkedRuns(); len(got) != 1 {
				t.Fatalf("parked %v while the first park had not landed — two slots for one waiting launch", got)
			}
			g.release("run-a-old", old)
			g.ev.pass(ctx)
			if got := g.parkedRuns(); len(got) != 2 || got[1] != "run-z-young" {
				t.Fatalf("parked %v, want the next oldest once the first landed and the launch still waits", got)
			}
		})
	}
}

// No backlog, no eviction; a pool's backlog evicts only its own holds.
func TestWarmEvictor_aPoolWithoutABacklogKeepsItsHolds(t *testing.T) {
	g := newEvictorRig(t)
	g.hold("run-default", "", g.now.Add(-time.Minute))
	g.hold("run-gpu", "gpu", g.now.Add(-2*time.Minute))
	g.ev.pass(context.Background())
	if got := g.parkedRuns(); len(got) != 0 {
		t.Fatalf("parked %v with no launch waiting", got)
	}
	g.backlog["gpu"] = 3
	g.ev.pass(context.Background())
	if got := g.parkedRuns(); len(got) != 1 || got[0] != "run-gpu" {
		t.Fatalf("parked %v, want only the gpu pool's hold", got)
	}
}

// A backlog the queue cannot report evicts nothing: an unknown is not a
// waiting launch.
func TestWarmEvictor_anUnreadableBacklogEvictsNothing(t *testing.T) {
	g := newEvictorRig(t)
	g.hold("run-a", "", g.now.Add(-time.Minute))
	g.ev.backlog = func(context.Context, string) (uint64, error) { return 9, errors.New("consumer info unreachable") }
	g.ev.pass(context.Background())
	if got := g.parkedRuns(); len(got) != 0 {
		t.Fatalf("parked %v on an unreadable backlog", got)
	}
}

// A hold no runner answers for (its runner died) frees no runner: the next
// oldest hold is parked in the same pass, and the dead one never jams the
// pool. A refusal is passed over the same way.
func TestWarmEvictor_aDeadOrRefusingHolderYieldsToTheNextOldest(t *testing.T) {
	for _, dead := range []struct {
		name  string
		reply queue.WarmReply
		err   error
	}{{"no holder", queue.WarmReply{}, natsq.ErrWarmNoHolder}, {"refused", queue.WarmReply{Outcome: queue.WarmRefused}, nil}} {
		t.Run(dead.name, func(t *testing.T) {
			g := newEvictorRig(t)
			g.hold("run-a-ghost", "", g.now.Add(-10*time.Minute))
			g.hold("run-b-live", "", g.now.Add(-time.Minute))
			g.backlog[""] = 1
			send := g.ev.send
			g.ev.send = func(ctx context.Context, runID string, cmd queue.WarmCommand, id store.LeaseIdentity, to time.Duration) (queue.WarmReply, error) {
				if _, err := send(ctx, runID, cmd, id, to); err != nil {
					return queue.WarmReply{}, err
				}
				if runID == "run-a-ghost" {
					return dead.reply, dead.err
				}
				return queue.WarmReply{Outcome: queue.WarmParked}, nil
			}
			g.ev.pass(context.Background())
			if got := g.parkedRuns(); len(got) != 2 || got[1] != "run-b-live" || g.ev.pending[""].runID != "run-b-live" {
				t.Fatalf("asked %v, pending %q — want the live hold parked behind the dead one", got, g.ev.pending[""].runID)
			}
		})
	}
}

// An eviction lands when its runner lets the run's lease go — after its
// post-engine steps, before the fetch that takes the waiting delivery — not
// when its hold clears: no second runner for the same waiting launch.
func TestWarmEvictor_waitsForTheEvictedRunsLeaseBeforeTheNext(t *testing.T) {
	g := newEvictorRig(t)
	old := g.now.Add(-10 * time.Minute)
	g.hold("run-a-old", "", old)
	g.hold("run-b-young", "", g.now.Add(-time.Minute))
	g.backlog[""] = 1
	locked := true
	g.ev.locked = func(context.Context, string) (bool, error) { return locked, nil }
	ctx := context.Background()
	g.ev.pass(ctx)
	g.release("run-a-old", old)
	g.ev.pass(ctx)
	if got := g.parkedRuns(); len(got) != 1 {
		t.Fatalf("parked %v while the evicted run's lease was still held", got)
	}
	locked = false
	g.ev.pass(ctx)
	if got := g.parkedRuns(); len(got) != 2 || got[1] != "run-b-young" {
		t.Fatalf("parked %v, want the next once the lease is free and the launch still waits", got)
	}
}

// The evicted run, answered and resumed, holds its lease again in its NEXT
// delivery — and may even be held warm again under a new hold. Neither keeps
// the pool's other holds from eviction past warmEvictLandBound.
func TestWarmEvictor_anEvictedRunsNextDeliveryDoesNotJamThePool(t *testing.T) {
	g := newEvictorRig(t)
	old := g.now.Add(-10 * time.Minute)
	g.hold("run-a-old", "", old)
	g.hold("run-b-young", "", g.now.Add(-time.Minute))
	g.backlog[""] = 1
	g.ev.locked = func(_ context.Context, runID string) (bool, error) { return runID == "run-a-old", nil }
	ctx := context.Background()
	g.ev.pass(ctx)
	g.release("run-a-old", old)
	g.ev.pass(ctx)
	if got := g.parkedRuns(); len(got) != 1 {
		t.Fatalf("parked %v within the landing bound", got)
	}
	g.now = g.now.Add(warmEvictLandBound + time.Second)
	g.ev.pass(ctx)
	if got := g.parkedRuns(); len(got) != 2 || got[1] != "run-b-young" {
		t.Fatalf("parked %v, want the pool's next hold once the bound passed", got)
	}
}

// A park its holder never heard leaves the hold live until its until: past
// the landing bound the pool is judged again, never jammed for the window.
func TestWarmEvictor_aLostParkIsAskedAgainPastTheBound(t *testing.T) {
	g := newEvictorRig(t)
	g.hold("run-a-old", "", g.now.Add(-10*time.Minute))
	g.backlog[""] = 1
	ctx := context.Background()
	g.ev.pass(ctx)
	g.ev.pass(ctx)
	if got := g.parkedRuns(); len(got) != 1 {
		t.Fatalf("asked %v within the bound", got)
	}
	g.now = g.now.Add(warmEvictLandBound + time.Second)
	g.ev.pass(ctx)
	if got := g.parkedRuns(); len(got) != 2 || got[1] != "run-a-old" {
		t.Fatalf("asked %v, want the lost park asked again past the bound", got)
	}
}

// A park its holder heard (its subject closed) while its runner still banks
// past the bound is still landing: re-asked, it answers no holder under a held
// lease, and the pool's next hold is NOT parked for the same waiting launch.
func TestWarmEvictor_aSlowParkPastTheBoundIsStillLanding(t *testing.T) {
	g := newEvictorRig(t)
	g.hold("run-a-old", "", g.now.Add(-10*time.Minute))
	g.hold("run-z-young", "", g.now.Add(-time.Minute))
	g.backlog[""] = 1
	heard := false
	send := g.ev.send
	g.ev.send = func(ctx context.Context, runID string, cmd queue.WarmCommand, id store.LeaseIdentity, to time.Duration) (queue.WarmReply, error) {
		if _, err := send(ctx, runID, cmd, id, to); err != nil {
			return queue.WarmReply{}, err
		}
		if runID == "run-a-old" && heard {
			return queue.WarmReply{}, natsq.ErrWarmNoHolder
		}
		heard = true
		return queue.WarmReply{Outcome: queue.WarmParked}, nil
	}
	g.ev.locked = func(_ context.Context, runID string) (bool, error) { return runID == "run-a-old", nil }
	ctx := context.Background()
	g.ev.pass(ctx)
	g.now = g.now.Add(warmEvictLandBound + time.Second)
	g.ev.pass(ctx)
	for _, r := range g.parkedRuns() {
		if r == "run-z-young" {
			t.Fatalf("asked %v: a second runner freed for one waiting launch", g.parkedRuns())
		}
	}
}
