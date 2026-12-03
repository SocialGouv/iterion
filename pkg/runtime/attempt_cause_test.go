package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/store"
)

// lastAttemptCause is the cause the run's last attempt carries.
func lastAttemptCause(t *testing.T, s store.RunStore, runID string) *store.AttemptCause {
	t.Helper()
	r := mustLoadRun(t, s, runID)
	if len(r.Attempts) == 0 {
		t.Fatalf("run %s has no attempt", runID)
	}
	return r.Attempts[len(r.Attempts)-1].Cause
}

// lastResumedCause is the cause the run's last run_resumed carries.
func lastResumedCause(t *testing.T, s store.RunStore, runID string) map[string]any {
	t.Helper()
	resumed := eventsOf(t, s, runID, store.EventRunResumed)
	if len(resumed) == 0 {
		t.Fatalf("run %s has no run_resumed", runID)
	}
	c, _ := resumed[len(resumed)-1].Data[resumeCauseKey].(map[string]any)
	return c
}

// Each attempt says why it was opened, in the attempt the producer recorded
// (ADR-184): a launch is started; a cold resume after an answer names the
// gate, its interaction and when the run paused there; a trigger's explicit
// cause wins over the path's, keeping its gate.
func TestAttemptCause_eachProducerWritesItsCause(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-cause-answer"
	if err := f.engine(scratchWorkflow()).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	if c := lastAttemptCause(t, f.s, runID); c == nil || c.Kind != store.AttemptStarted {
		t.Fatalf("launch attempt cause %+v, want started", c)
	}
	paused := mustLoadRun(t, f.s, runID)
	if paused.Checkpoint == nil || paused.Checkpoint.PausedAt == nil {
		t.Fatalf("the pause recorded no time: %+v", paused.Checkpoint)
	}
	if err := f.engine(scratchWorkflow()).Resume(ctx, runID, map[string]any{"ok": true}); err != nil {
		t.Fatalf("cold resume: %v", err)
	}
	c := lastAttemptCause(t, f.s, runID)
	if c == nil || c.Kind != store.AttemptResumedAfterAnswer || c.NodeID != "gate" || c.InteractionID != paused.Checkpoint.InteractionID || c.Warm {
		t.Fatalf("resume attempt cause %+v, want resumed_after_answer at gate %q, cold", c, paused.Checkpoint.InteractionID)
	}
	if c.PausedAt == nil || !c.PausedAt.Equal(*paused.Checkpoint.PausedAt) {
		t.Fatalf("resume attempt paused_at %v, want the pause's %v", c.PausedAt, paused.Checkpoint.PausedAt)
	}
	if ev := lastResumedCause(t, f.s, runID); ev["kind"] != string(store.AttemptResumedAfterAnswer) || ev["node_id"] != "gate" {
		t.Fatalf("run_resumed cause %v, want the attempt's", ev)
	}

	const recovered = "run-cause-recovered"
	if err := f.engine(scratchWorkflow()).Run(ctx, recovered, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	if err := f.engine(scratchWorkflow(), WithResumeCause(store.AttemptRecovered)).Resume(ctx, recovered, map[string]any{"ok": true}); err != nil {
		t.Fatalf("recovered resume: %v", err)
	}
	if c := lastAttemptCause(t, f.s, recovered); c == nil || c.Kind != store.AttemptRecovered || c.NodeID != "gate" {
		t.Fatalf("recovered attempt cause %+v, want recovered at gate", c)
	}
}

// A warm continuation opens no attempt; its run_resumed carries the same
// cause, warm.
func TestAttemptCause_aWarmContinuationSaysItOnItsResume(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-cause-warm"
	holder := &recordingHolder{take: true}
	if err := f.engine(scratchWorkflow(), WithWarmHolder(holder)).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	r := mustLoadRun(t, f.s, runID)
	if err := f.engine(scratchWorkflow(), WithAdoptedSandbox(holder.last(t)), WithInPlaceResume(InPlaceResume{ExpectedCASVersion: r.CASVersion})).Resume(ctx, runID, map[string]any{"ok": true}); err != nil {
		t.Fatalf("warm continuation: %v", err)
	}
	if got := len(mustLoadRun(t, f.s, runID).Attempts); got != len(r.Attempts) {
		t.Fatalf("%d attempt(s) after the continuation, want %d", got, len(r.Attempts))
	}
	if ev := lastResumedCause(t, f.s, runID); ev["kind"] != string(store.AttemptResumedAfterAnswer) || ev["warm"] != true || ev["node_id"] != "gate" {
		t.Fatalf("run_resumed cause %v, want resumed_after_answer at gate, warm", ev)
	}
}

// A run an operator paused resumes as an operator resume; a run that failed
// resumes as a resume after failure.
func TestAttemptCause_aClaimFromStatusNamesTheOperatorOrTheFailure(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "cause_status",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
	ctx := context.Background()

	pauseCh := make(chan struct{})
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { close(pauseCh); return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	s := tmpStore(t)
	if err := New(wf, s, x, WithPauseSignal(pauseCh)).Run(ctx, "run-cause-operator", nil); !errors.Is(err, ErrRunPausedOperator) {
		t.Fatalf("Run: %v, want an operator pause", err)
	}
	if err := New(wf, s, x).Resume(ctx, "run-cause-operator", nil); err != nil {
		t.Fatalf("operator resume: %v", err)
	}
	if c := lastAttemptCause(t, s, "run-cause-operator"); c == nil || c.Kind != store.AttemptOperatorResume {
		t.Fatalf("operator resume attempt cause %+v, want operator_resume", c)
	}

	fail := true
	y := newStubExecutor()
	y.on("step1", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	y.on("step2", func(map[string]any) (map[string]any, error) {
		if fail {
			return nil, errors.New("step2 broke")
		}
		return map[string]any{"ok": true}, nil
	})
	if err := New(wf, s, y).Run(ctx, "run-cause-failure", nil); err == nil {
		t.Fatal("Run: want step2's failure")
	}
	if r := mustLoadRun(t, s, "run-cause-failure"); r.Status != store.RunStatusFailedResumable {
		t.Fatalf("status %s, want failed_resumable", r.Status)
	}
	fail = false
	if err := New(wf, s, y).Resume(ctx, "run-cause-failure", nil); err != nil {
		t.Fatalf("failure resume: %v", err)
	}
	if c := lastAttemptCause(t, s, "run-cause-failure"); c == nil || c.Kind != store.AttemptResumedAfterFailure {
		t.Fatalf("failure resume attempt cause %+v, want resumed_after_failure", c)
	}
}
