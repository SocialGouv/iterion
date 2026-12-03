package storetest

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
)

// RunWarmHoldConformance is shared by the filesystem and Mongo suites: the
// warm hold of a run paused at a human gate (ADR-183).
func RunWarmHoldConformance(t *testing.T, s store.RunStore) {
	t.Helper()
	ws := store.AsWarmHoldStore(s)
	if ws == nil {
		t.Fatal("the store has no warm-hold capability: every pause would park at once")
	}
	ctx := testCtx()
	now := time.Now().UTC().Truncate(time.Millisecond)
	paused := func(t *testing.T, id, interaction string) {
		t.Helper()
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateRunStatus(ctx, id, store.RunStatusRunning, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.PauseRun(ctx, id, &store.Checkpoint{NodeID: "approval", InteractionID: interaction}); err != nil {
			t.Fatal(err)
		}
	}
	holdAt := func(since time.Time, pool, interaction string) store.WarmHold {
		return store.WarmHold{Since: since, Until: since.Add(15 * time.Minute), NodeID: "approval", InteractionID: interaction, Pool: pool, RunnerID: "runner-a", PauseSeq: 7}
	}
	load := func(t *testing.T, id string) *store.Run {
		t.Helper()
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	set := func(t *testing.T, id string, h store.WarmHold) bool {
		t.Helper()
		ok, err := ws.SetWarmHold(ctx, id, h)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	t.Run("WrittenOnlyOnItsOwnPause", func(t *testing.T) {
		const running = "warm-running"
		if _, err := s.CreateRun(ctx, running, "wf", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateRunStatus(ctx, running, store.RunStatusRunning, ""); err != nil {
			t.Fatal(err)
		}
		if set(t, running, holdAt(now, "", "")) {
			t.Fatal("a running run took a warm hold")
		}
		if got := load(t, running); got.WarmHold != nil {
			t.Fatalf("a refused hold was written: %+v", got.WarmHold)
		}

		const id = "warm-own-pause"
		paused(t, id, "i-1")
		if set(t, id, holdAt(now, "", "i-other")) {
			t.Fatal("a hold naming another interaction was written")
		}
		h := holdAt(now, "gpu", "i-1")
		if !set(t, id, h) {
			t.Fatal("the hold of the run's own pause was refused")
		}
		got := load(t, id)
		if !got.WarmHoldLive(now) {
			t.Fatalf("the hold is not live: %+v", got.WarmHold)
		}
		if !got.WarmHold.Since.Equal(h.Since) || !got.WarmHold.Until.Equal(h.Until) || got.WarmHold.NodeID != h.NodeID ||
			got.WarmHold.InteractionID != h.InteractionID || got.WarmHold.Pool != h.Pool || got.WarmHold.RunnerID != h.RunnerID ||
			got.WarmHold.PauseSeq != h.PauseSeq {
			t.Fatalf("the hold did not round-trip: wrote %+v, read %+v", h, *got.WarmHold)
		}
		if got.WarmHoldLive(h.Until) {
			t.Fatal("a hold is still live at its until")
		}
		if _, err := ws.SetWarmHold(ctx, id, store.WarmHold{Since: now, Until: now, NodeID: "approval", PauseSeq: 7}); !errors.Is(err, store.ErrWarmHoldInvalid) {
			t.Fatalf("an empty window was accepted: %v", err)
		}
		nameless := holdAt(now, "", "i-1")
		nameless.PauseSeq = 0
		if _, err := ws.SetWarmHold(ctx, id, nameless); !errors.Is(err, store.ErrWarmHoldInvalid) {
			t.Fatalf("a hold naming no run_paused event was accepted: %v", err)
		}
	})

	t.Run("AStaleSaveCannotEraseIt", func(t *testing.T) {
		const id = "warm-stale-save"
		paused(t, id, "i-1")
		stale := load(t, id)
		if !set(t, id, holdAt(now, "", "i-1")) {
			t.Fatal("hold refused")
		}
		if err := s.SaveRun(ctx, stale); !errors.Is(err, store.ErrRunConflict) {
			t.Fatalf("a stale save could erase the hold: %v", err)
		}
		if load(t, id).WarmHold == nil {
			t.Fatal("the hold is gone")
		}
	})

	t.Run("ATransitionEndsIt", func(t *testing.T) {
		const id = "warm-transition"
		paused(t, id, "i-1")
		if !set(t, id, holdAt(now, "", "i-1")) {
			t.Fatal("hold refused")
		}
		if err := s.UpdateRunStatus(ctx, id, store.RunStatusRunning, ""); err != nil {
			t.Fatal(err)
		}
		if got := load(t, id); got.WarmHold != nil || got.WarmHoldLive(now) {
			t.Fatalf("the hold survived the run leaving its pause: %+v", got.WarmHold)
		}
	})

	t.Run("ASaveOutOfThePauseDropsIt", func(t *testing.T) {
		const id = "warm-save-out"
		paused(t, id, "i-1")
		if !set(t, id, holdAt(now, "", "i-1")) {
			t.Fatal("hold refused")
		}
		r := load(t, id)
		r.Status = store.RunStatusFailedResumable
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		if got := load(t, id); got.WarmHold != nil {
			t.Fatalf("a run saved out of its pause kept its hold: %+v", got.WarmHold)
		}
	})

	t.Run("AColdResumeClaimLeavesItInert", func(t *testing.T) {
		const id = "warm-cold-claim"
		paused(t, id, "i-1")
		if !set(t, id, holdAt(now, "", "i-1")) {
			t.Fatal("hold refused")
		}
		flipper := store.AsRevisionQueuedFlipper(s)
		if flipper == nil {
			t.Fatal("the store cannot flip a paused run to queued by revision")
		}
		r := load(t, id)
		if _, claimed, err := flipper.FlipRevisionToQueued(ctx, id, store.RunStatusPausedWaitingHuman, time.Now(), r.CASVersion); err != nil || !claimed {
			t.Fatalf("cold resume claim: claimed=%v err=%v", claimed, err)
		}
		if load(t, id).WarmHoldLive(now) {
			t.Fatal("a queued run still reads as held warm")
		}
		refs, err := ws.ListWarmHolds(ctx, "", now)
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range refs {
			if ref.RunID == id {
				t.Fatal("a queued run is listed as held warm: the eviction would park a run no runner holds")
			}
		}
	})

	t.Run("ANewPauseStartsWithoutOne", func(t *testing.T) {
		const id = "warm-new-pause"
		paused(t, id, "i-1")
		if !set(t, id, holdAt(now, "", "i-1")) {
			t.Fatal("hold refused")
		}
		if err := s.PauseRun(ctx, id, &store.Checkpoint{NodeID: "approval", InteractionID: "i-2"}); err != nil {
			t.Fatal(err)
		}
		if got := load(t, id); got.WarmHold != nil {
			t.Fatalf("a new pause inherited the previous pause's hold: %+v", got.WarmHold)
		}
	})

	t.Run("ClearRemovesOnlyItsOwnHold", func(t *testing.T) {
		const id = "warm-clear"
		paused(t, id, "i-1")
		h := holdAt(now, "", "i-1")
		if !set(t, id, h) {
			t.Fatal("hold refused")
		}
		if err := ws.ClearWarmHold(ctx, id, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if load(t, id).WarmHold == nil {
			t.Fatal("clearing another hold removed this one")
		}
		if err := ws.ClearWarmHold(ctx, id, h.Since); err != nil {
			t.Fatal(err)
		}
		if got := load(t, id); got.WarmHold != nil {
			t.Fatalf("the hold survived its clear: %+v", got.WarmHold)
		}
		if err := ws.ClearWarmHold(ctx, "warm-no-such-run", now); err != nil {
			t.Fatalf("clearing the hold of a missing run: %v", err)
		}
	})

	t.Run("ListedOldestFirstPerPool", func(t *testing.T) {
		at := now.Add(time.Hour) // after every hold the other cases wrote
		// Written youngest first and named against the age order, so an
		// order that follows the writes or the ids fails; two holds share
		// an instant, so the id decides between them.
		for _, w := range []struct {
			id, pool string
			since    time.Time
		}{
			{"warm-list-a-young", "", at.Add(3 * time.Second)},
			{"warm-list-m-tie-b", "", at.Add(time.Second)},
			{"warm-list-z-old", "", at},
			{"warm-list-m-tie-a", "", at.Add(time.Second)},
			{"warm-list-gpu", "gpu", at},
		} {
			paused(t, w.id, "i-"+w.id)
			if !set(t, w.id, holdAt(w.since, w.pool, "i-"+w.id)) {
				t.Fatalf("hold of %s refused", w.id)
			}
		}
		const expired = "warm-list-expired"
		paused(t, expired, "i-x")
		if !set(t, expired, store.WarmHold{Since: at.Add(-time.Hour), Until: at.Add(-time.Minute), NodeID: "approval", InteractionID: "i-x", PauseSeq: 7}) {
			t.Fatal("hold refused")
		}
		const left = "warm-list-left"
		paused(t, left, "i-l")
		if !set(t, left, holdAt(at, "", "i-l")) {
			t.Fatal("hold refused")
		}
		if err := s.UpdateRunStatus(ctx, left, store.RunStatusRunning, ""); err != nil {
			t.Fatal(err)
		}

		ids := func(t *testing.T, pool string) []string {
			t.Helper()
			refs, err := ws.ListWarmHolds(ctx, pool, at.Add(2*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, r := range refs {
				out = append(out, r.RunID)
			}
			return out
		}
		want := []string{"warm-list-z-old", "warm-list-m-tie-a", "warm-list-m-tie-b", "warm-list-a-young"}
		if got := ids(t, ""); !slices.Equal(got, want) {
			t.Fatalf("default pool holds = %v, want %v (oldest first, the id breaking ties, the expired and the resumed left out)", got, want)
		}
		if got := ids(t, "gpu"); !slices.Equal(got, []string{"warm-list-gpu"}) {
			t.Fatalf("gpu pool holds = %v, want [warm-list-gpu]", got)
		}
	})
}
