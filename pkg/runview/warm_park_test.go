package runview

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
)

// parkingPublisher is a cloud publisher whose only method a rewind reaches
// is the park of a warm hold.
type parkingPublisher struct {
	LaunchPublisher
	calls int
	park  func(ctx context.Context, runID string) error
}

func (p *parkingPublisher) ParkWarmHold(ctx context.Context, runID string) error {
	p.calls++
	return p.park(ctx, runID)
}

// A rewind of a paused run assumes no engine holds it; one held warm
// (ADR-183) is parked first — the rewind then reads the run the park left —
// and a hold that cannot be parked refuses the rewind by name, before any
// write.
func TestRewind_aRunHeldWarmIsParkedFirst(t *testing.T) {
	cp := &store.Checkpoint{NodeID: "verify", Outputs: outputsOf("survey", "plan", "implement"), InteractionID: "int-42"}
	hold := func(t *testing.T, st store.RunStore, runID string) time.Time {
		t.Helper()
		now := time.Now().UTC().Truncate(time.Millisecond)
		if ok, err := store.AsWarmHoldStore(st).SetWarmHold(context.Background(), runID, store.WarmHold{Since: now, Until: now.Add(15 * time.Minute), NodeID: "verify", InteractionID: "int-42", RunnerID: "runner-a", PauseSeq: 3}); err != nil || !ok {
			t.Fatalf("hold: %v %v", ok, err)
		}
		return now
	}

	t.Run("parked, then rewound", func(t *testing.T) {
		svc, st, runID := seedRun(t, linearBot, cp, store.RunStatusPausedWaitingHuman)
		since := hold(t, st, runID)
		pub := &parkingPublisher{park: func(ctx context.Context, id string) error {
			return store.AsWarmHoldStore(st).ClearWarmHold(ctx, id, since)
		}}
		svc.publisher = pub
		if _, err := svc.Rewind(context.Background(), RewindSpec{RunID: runID, NodeID: "implement"}); err != nil {
			t.Fatalf("Rewind: %v", err)
		}
		if pub.calls != 1 {
			t.Fatalf("parked %d time(s), want once", pub.calls)
		}
	})
	t.Run("a park that does not land refuses", func(t *testing.T) {
		svc, st, runID := seedRun(t, linearBot, cp, store.RunStatusPausedWaitingHuman)
		hold(t, st, runID)
		svc.publisher = &parkingPublisher{park: func(context.Context, string) error {
			return fmt.Errorf("%w: still held", ErrRunHeldWarm)
		}}
		_, err := svc.Rewind(context.Background(), RewindSpec{RunID: runID, NodeID: "implement"})
		if !errors.Is(err, ErrRunHeldWarm) {
			t.Fatalf("Rewind: %v, want ErrRunHeldWarm", err)
		}
		if r, _ := st.LoadRun(context.Background(), runID); r.Checkpoint == nil || r.Checkpoint.NodeID != "verify" || r.Checkpoint.InteractionID != "int-42" {
			t.Fatalf("a refused rewind wrote: %+v", r.Checkpoint)
		}
	})
	t.Run("held again after the park", func(t *testing.T) {
		svc, st, runID := seedRun(t, linearBot, cp, store.RunStatusPausedWaitingHuman)
		since := hold(t, st, runID)
		svc.publisher = &parkingPublisher{park: func(ctx context.Context, id string) error {
			ws := store.AsWarmHoldStore(st)
			if err := ws.ClearWarmHold(ctx, id, since); err != nil {
				return err
			}
			next := since.Add(time.Second)
			_, err := ws.SetWarmHold(ctx, id, store.WarmHold{Since: next, Until: next.Add(time.Hour), NodeID: "verify", InteractionID: "int-42", PauseSeq: 3})
			return err
		}}
		if _, err := svc.Rewind(context.Background(), RewindSpec{RunID: runID, NodeID: "implement"}); !errors.Is(err, ErrRunHeldWarm) {
			t.Fatalf("Rewind under a new live hold: %v, want ErrRunHeldWarm", err)
		}
	})
	t.Run("no publisher that parks", func(t *testing.T) {
		svc, st, runID := seedRun(t, linearBot, cp, store.RunStatusPausedWaitingHuman)
		hold(t, st, runID)
		if _, err := svc.Rewind(context.Background(), RewindSpec{RunID: runID, NodeID: "implement"}); !errors.Is(err, ErrRunHeldWarm) {
			t.Fatalf("Rewind: %v, want ErrRunHeldWarm", err)
		}
	})
	t.Run("not held", func(t *testing.T) {
		svc, _, runID := seedRun(t, linearBot, cp, store.RunStatusPausedWaitingHuman)
		pub := &parkingPublisher{park: func(context.Context, string) error { return errors.New("must not be called") }}
		svc.publisher = pub
		if _, err := svc.Rewind(context.Background(), RewindSpec{RunID: runID, NodeID: "implement"}); err != nil || pub.calls != 0 {
			t.Fatalf("Rewind: %v, parked %d time(s), want a plain rewind", err, pub.calls)
		}
	})
}
