package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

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
	// A failure closes no pause: its cause carries none.
	if c := lastAttemptCause(t, s, "run-cause-failure"); c == nil || c.Kind != store.AttemptResumedAfterFailure || c.PausedAt != nil {
		t.Fatalf("failure resume attempt cause %+v, want resumed_after_failure with no pause", c)
	}
}

// A human gate inside a parallel branch pauses the whole run. Its checkpoint
// is anchored on the router for the resume; the cause names the gate the
// human answers, and when the run paused there.
func TestAttemptCause_aBranchGateNamesItsGateAndItsPause(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := branchFirstHumanLoopWorkflow()
	x := newStubExecutor()
	x.on("entry", func(map[string]any) (map[string]any, error) {
		return map[string]any{"items": []any{map[string]any{"id": "only"}}}, nil
	})
	x.on("work", func(input map[string]any) (map[string]any, error) { return map[string]any{"id": input["id"]}, nil })
	x.on("judge", func(input map[string]any) (map[string]any, error) {
		return map[string]any{"id": input["id"], "again": false}, nil
	})
	x.on("collect", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	s := tmpStore(t)
	const runID = "run-cause-branch"
	if err := New(wf, s, x).Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v, want a pause", err)
	}
	paused := mustLoadRun(t, s, runID)
	if paused.Checkpoint == nil || paused.Checkpoint.Parallel == nil || paused.Checkpoint.PausedAt == nil {
		t.Fatalf("the branch gate's pause recorded no time: %+v", paused.Checkpoint)
	}
	if err := New(wf, s, x).Resume(context.Background(), runID, map[string]any{"approved": true}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	c := lastAttemptCause(t, s, runID)
	if c == nil || c.Kind != store.AttemptResumedAfterAnswer || c.NodeID != paused.Checkpoint.Parallel.PendingNodeID || c.NodeID == paused.Checkpoint.NodeID {
		t.Fatalf("branch gate cause %+v, want the pending gate %q, not the router %q", c, paused.Checkpoint.Parallel.PendingNodeID, paused.Checkpoint.NodeID)
	}
	if c.PausedAt == nil || !c.PausedAt.Equal(*paused.Checkpoint.PausedAt) {
		t.Fatalf("branch gate cause paused_at %v, want the pause's %v", c.PausedAt, paused.Checkpoint.PausedAt)
	}
}

// An operator resume carries the gap it closed: the operator's pause
// recorded its time.
func TestAttemptCause_anOperatorResumeCarriesItsGap(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "cause_operator_gap",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
	pauseCh := make(chan struct{})
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { close(pauseCh); return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	s := tmpStore(t)
	const runID = "run-cause-operator-gap"
	if err := New(wf, s, x, WithPauseSignal(pauseCh)).Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPausedOperator) {
		t.Fatalf("Run: %v, want an operator pause", err)
	}
	paused := mustLoadRun(t, s, runID)
	if paused.Checkpoint == nil || paused.Checkpoint.PausedAt == nil {
		t.Fatalf("the operator pause recorded no time: %+v", paused.Checkpoint)
	}
	if err := New(wf, s, x).Resume(context.Background(), runID, nil); err != nil {
		t.Fatalf("operator resume: %v", err)
	}
	c := lastAttemptCause(t, s, runID)
	if c == nil || c.Kind != store.AttemptOperatorResume {
		t.Fatalf("operator resume cause %+v, want operator_resume", c)
	}
	if c.PausedAt == nil || !c.PausedAt.Equal(*paused.Checkpoint.PausedAt) {
		t.Fatalf("operator resume paused_at %v, want the pause's %v", c.PausedAt, paused.Checkpoint.PausedAt)
	}
}

// redactingExecutor redacts a registered value the way a secret guard does:
// a known-value substring replacement, over the event data it scrubs.
type redactingExecutor struct{ *stubExecutor }

func (x redactingExecutor) ScrubOutput(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch t := v.(type) {
		case string:
			out[k] = strings.ReplaceAll(t, "gate", "[REDACTED]")
		case map[string]any:
			out[k] = x.ScrubOutput(t)
		default:
			out[k] = v
		}
	}
	return out
}

// The event's data is scrubbed on its way out, and so is the cause it
// carries. The attempt is a durable record: it keeps the producer's cause,
// its gate's name included.
func TestAttemptCause_theAttemptKeepsTheCauseTheEventRedacts(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name: "cause_scrub", Entry: "gate",
		Nodes: map[string]ir.Node{
			"gate": &ir.HumanNode{BaseNode: ir.BaseNode{ID: "gate"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "gate", To: "done"}},
	}
	s := tmpStore(t)
	x := redactingExecutor{newStubExecutor()}
	if err := New(wf, s, x).Run(context.Background(), "run-cause-scrub", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	if err := New(wf, s, x).Resume(context.Background(), "run-cause-scrub", map[string]any{"ok": true}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if c := lastAttemptCause(t, s, "run-cause-scrub"); c == nil || c.NodeID != "gate" || strings.Contains(c.InteractionID, "REDACTED") {
		t.Fatalf("the durable attempt's cause was redacted: %+v", c)
	}
	resumed := eventsOf(t, s, "run-cause-scrub", store.EventRunResumed)
	if ev, _ := resumed[len(resumed)-1].Data[resumeCauseKey].(map[string]any); ev == nil || ev["node_id"] != "[REDACTED]" {
		t.Fatalf("the event's cause was not scrubbed on its way out: %v", resumed[len(resumed)-1].Data[resumeCauseKey])
	}
}

// The same gesture has one cause and one gap in the studio and in the cloud
// (ADR-184). In the cloud the publisher moves an operator's pause to queued,
// and the runner names the operator resume from the status it moved from: the
// attempt still carries the gap the pause timed. Found by Revi (R7775ea).
func TestAttemptCause_aCloudOperatorResumeCarriesItsGap(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "cause_operator_cloud",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
	pauseCh := make(chan struct{})
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { close(pauseCh); return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	s := tmpStore(t)
	const runID = "run-cause-operator-cloud"
	if err := New(wf, s, x, WithPauseSignal(pauseCh)).Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPausedOperator) {
		t.Fatalf("Run: %v, want an operator pause", err)
	}
	paused := mustLoadRun(t, s, runID).Checkpoint
	if paused == nil || paused.PausedAt == nil {
		t.Fatalf("the operator pause recorded no time: %+v", paused)
	}
	// The publisher's claim moved the run to queued; the runner reads the
	// operator resume from the status it moved from.
	if err := s.UpdateRunStatus(context.Background(), runID, store.RunStatusQueued, ""); err != nil {
		t.Fatal(err)
	}
	if err := New(wf, s, x, WithResumeCause(store.AttemptOperatorResume)).Resume(context.Background(), runID, nil); err != nil {
		t.Fatalf("cloud operator resume: %v", err)
	}
	c := lastAttemptCause(t, s, runID)
	if c == nil || c.Kind != store.AttemptOperatorResume {
		t.Fatalf("cloud operator resume cause %+v, want operator_resume", c)
	}
	if c.PausedAt == nil || !c.PausedAt.Equal(*paused.PausedAt) {
		t.Fatalf("cloud operator resume paused_at %v, want the pause's %v", c.PausedAt, paused.PausedAt)
	}
}

// A failure closes no pause. A run that failed with a gate's pause time still
// on its checkpoint resumes as a resume after failure, and its cause carries
// no pause: nothing was waited for.
func TestAttemptCause_aFailureResumeCarriesNoPauseLeftOnTheCheckpoint(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "cause_failure_gap",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"step2": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step2"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges:   []*ir.Edge{{From: "step1", To: "step2"}, {From: "step2", To: "done"}},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
	}
	fail := true
	x := newStubExecutor()
	x.on("step1", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	x.on("step2", func(map[string]any) (map[string]any, error) {
		if fail {
			return nil, errors.New("step2 broke")
		}
		return map[string]any{"ok": true}, nil
	})
	s := tmpStore(t)
	const runID = "run-cause-failure-gap"
	if err := New(wf, s, x).Run(context.Background(), runID, nil); err == nil {
		t.Fatal("Run: want step2's failure")
	}
	cp := *mustLoadRun(t, s, runID).Checkpoint
	at := time.Now().UTC().Add(-time.Hour)
	cp.PausedAt = &at
	if err := s.FailRunResumable(context.Background(), runID, &cp, "boom", store.FailureExecutionFailed); err != nil {
		t.Fatal(err)
	}
	fail = false
	if err := New(wf, s, x).Resume(context.Background(), runID, nil); err != nil {
		t.Fatalf("failure resume: %v", err)
	}
	if c := lastAttemptCause(t, s, runID); c == nil || c.Kind != store.AttemptResumedAfterFailure || c.PausedAt != nil {
		t.Fatalf("a failure resume's cause carries a pause nothing waited for: %+v", c)
	}
}
