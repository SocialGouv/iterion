package store

import (
	"fmt"
	"time"
)

// RunPolicySnapshot is the run policy (pkg/runpolicy) resolved for one run,
// with the level that won each field. The runner reads it from the run
// document it loads anyway, so the queue message carries none of it.
type RunPolicySnapshot struct {
	// HumanPauseWarm is how long a pause at a human gate stays warm before
	// it is parked (ADR-183), a Go duration ("15m0s"). "0s" parks at once.
	HumanPauseWarm string `json:"human_pause_warm,omitempty" bson:"human_pause_warm,omitempty"`
	// Sources maps each field to the level that won it ("bot", "team",
	// "org", "platform", "default").
	Sources map[string]string `json:"sources,omitempty" bson:"sources,omitempty"`
}

// HumanPauseWarmWindow returns the warm window this run pauses with. A run
// without a snapshot, or a snapshot without the field, parks at once: the
// behaviour it was launched with. A value that does not parse is an error,
// never a silent default.
func (r *Run) HumanPauseWarmWindow() (time.Duration, error) {
	if r == nil || r.RunPolicy == nil || r.RunPolicy.HumanPauseWarm == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(r.RunPolicy.HumanPauseWarm)
	if err != nil {
		return 0, fmt.Errorf("run %s: run_policy.human_pause_warm %q: %w", r.ID, r.RunPolicy.HumanPauseWarm, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("run %s: run_policy.human_pause_warm %q is negative", r.ID, r.RunPolicy.HumanPauseWarm)
	}
	return d, nil
}
