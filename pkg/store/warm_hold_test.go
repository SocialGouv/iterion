package store

import (
	"errors"
	"testing"
	"time"
)

// A hold is honoured only on a run still paused at its gate and inside its
// window: a store whose transition left the field behind must not make a
// queued, running or finished run read as held warm.
func TestWarmHoldLiveOnlyWhilePausedInsideItsWindow(t *testing.T) {
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	hold := &WarmHold{Since: now.Add(-time.Minute), Until: now.Add(time.Minute), NodeID: "approval", PauseSeq: 3}
	for _, status := range []RunStatus{RunStatusQueued, RunStatusRunning, RunStatusFailedResumable, RunStatusCancelled, RunStatusFinished} {
		if (&Run{Status: status, WarmHold: hold}).WarmHoldLive(now) {
			t.Errorf("a %s run with a hold reads as held warm", status)
		}
	}
	paused := &Run{Status: RunStatusPausedWaitingHuman, WarmHold: hold}
	if !paused.WarmHoldLive(now) {
		t.Fatal("a paused run inside its window does not read as held warm")
	}
	if paused.WarmHoldLive(hold.Until) {
		t.Error("a hold is live at its until")
	}
	if (&Run{Status: RunStatusPausedWaitingHuman}).WarmHoldLive(now) || (*Run)(nil).WarmHoldLive(now) {
		t.Error("a run without a hold reads as held warm")
	}
}

func TestHumanPauseWarmWindowReadsTheSnapshotAndRefusesGarbage(t *testing.T) {
	for _, c := range []struct {
		name string
		run  *Run
		want time.Duration
		err  bool
	}{
		{"no snapshot parks at once", &Run{ID: "r"}, 0, false},
		{"no field parks at once", &Run{ID: "r", RunPolicy: &RunPolicySnapshot{}}, 0, false},
		{"zero parks at once", &Run{ID: "r", RunPolicy: &RunPolicySnapshot{HumanPauseWarm: "0s"}}, 0, false},
		{"fifteen minutes", &Run{ID: "r", RunPolicy: &RunPolicySnapshot{HumanPauseWarm: "15m0s"}}, 15 * time.Minute, false},
		{"garbage is an error", &Run{ID: "r", RunPolicy: &RunPolicySnapshot{HumanPauseWarm: "soon"}}, 0, true},
		{"negative is an error", &Run{ID: "r", RunPolicy: &RunPolicySnapshot{HumanPauseWarm: "-1m"}}, 0, true},
	} {
		got, err := c.run.HumanPauseWarmWindow()
		if (err != nil) != c.err || got != c.want {
			t.Errorf("%s: got (%s, %v), want (%s, error=%v)", c.name, got, err, c.want, c.err)
		}
	}
}

// Mongo keeps milliseconds: a hold written finer than that reads back
// different from what its writer holds, and the writer's own comparison of
// its since would take its hold for another's. Refused at the store's door,
// on every twin, so a filesystem test sees what only Mongo would. A hold
// that names no run_paused event cannot bind an answer to its pause.
func TestValidateWarmHoldRefusesInstantsFinerThanAMillisecondAndANamelessPause(t *testing.T) {
	ms := time.Date(2026, 12, 2, 18, 0, 0, 123_000_000, time.UTC)
	ok := WarmHold{Since: ms, Until: ms.Add(time.Minute), NodeID: "gate", PauseSeq: 3}
	if err := ValidateWarmHold(ok); err != nil {
		t.Fatalf("a millisecond hold refused: %v", err)
	}
	for _, h := range []WarmHold{
		{Since: ms.Add(time.Nanosecond), Until: ms.Add(time.Minute), NodeID: "gate", PauseSeq: 3},
		{Since: ms, Until: ms.Add(time.Minute + time.Microsecond), NodeID: "gate", PauseSeq: 3},
		{Since: ms, Until: ms.Add(time.Minute), NodeID: "gate"},
	} {
		if err := ValidateWarmHold(h); !errors.Is(err, ErrWarmHoldInvalid) {
			t.Errorf("hold %v → %v, want ErrWarmHoldInvalid", h, err)
		}
	}
}
