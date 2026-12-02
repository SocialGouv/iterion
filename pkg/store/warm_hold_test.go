package store

import (
	"testing"
	"time"
)

// A hold is honoured only on a run still paused at its gate and inside its
// window: a store whose transition left the field behind must not make a
// queued, running or finished run read as held warm.
func TestWarmHoldLiveOnlyWhilePausedInsideItsWindow(t *testing.T) {
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	hold := &WarmHold{Since: now.Add(-time.Minute), Until: now.Add(time.Minute), NodeID: "approval"}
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
