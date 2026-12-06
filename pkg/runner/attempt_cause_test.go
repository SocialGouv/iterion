package runner

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
)

// A delivery's resume cause (ADR-184): the trigger's own wins; otherwise the
// status the publisher's claim moved the run from; an answer's is left to
// the claim, which names its gate.
func TestDeliveryResumeCause(t *testing.T) {
	for _, c := range []struct {
		name string
		spec *queue.ResumeSpec
		want store.AttemptCauseKind
	}{
		{"a launch", nil, ""},
		{"the trigger's cause", &queue.ResumeSpec{Cause: store.AttemptCapacityRetry, PriorStatus: store.RunStatusFailedResumable}, store.AttemptCapacityRetry},
		{"from an operator's pause", &queue.ResumeSpec{PriorStatus: store.RunStatusPausedOperator}, store.AttemptOperatorResume},
		{"from a cancel", &queue.ResumeSpec{PriorStatus: store.RunStatusCancelled}, store.AttemptOperatorResume},
		// A run that failed: the claim path decides (it may replay an answered
		// gate — #1435 — which is a resume after the answer).
		{"from a failure", &queue.ResumeSpec{PriorStatus: store.RunStatusFailedResumable}, ""},
		{"an answer", &queue.ResumeSpec{PriorStatus: store.RunStatusPausedWaitingHuman}, ""},
	} {
		if got := deliveryResumeCause(c.spec); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A launch redelivered to a run with resumable state resumes it as a
// capacity retry when a capacity park left it waiting, as a recovery only
// when the run's code says its runner was lost, and names nothing otherwise:
// a transient failure's redelivery is a resume after a failure, not a lost
// runner (Revi, Rc29f0d). Mutation: fall back to "recovered" for any park.
func TestRedeliveredLaunchCause(t *testing.T) {
	for code, want := range map[store.FailureCode]store.AttemptCauseKind{
		store.FailureUsageLimitBlocked: store.AttemptCapacityRetry,
		store.FailureCredSlotWait:      store.AttemptCapacityRetry,
		store.FailureRateLimited:       store.AttemptCapacityRetry,
		store.FailureSandboxCapacity:   store.AttemptCapacityRetry,
		// A runner was lost: its owner was found dead, or it was stopped.
		store.FailureProcessOrphaned: store.AttemptRecovered,
		store.FailureInterrupted:     store.AttemptRecovered,
		// A run that failed, its runner alive: the claim path names it.
		store.FailureExecutionFailed:     "",
		store.FailureNetworkTransient:    "",
		store.FailureTimeout:             "",
		store.FailureToolFailedTransient: "",
		store.FailureSchemaValidation:    "",
		store.FailureDLQParked:           "",
		"":                               "",
	} {
		if got := redeliveredLaunchCause(&store.Run{Status: store.RunStatusFailedResumable, FailureCode: code}); got != want {
			t.Errorf("failure %q: %q, want %q", code, got, want)
		}
	}
	if got := redeliveredLaunchCause(nil); got != "" {
		t.Errorf("no run read: %q, want nothing named", got)
	}
}

// The site (ADR-184): a delivery's resume options, applied to the engine the
// delivery starts, are the cause the attempt opens with. A capacity retry the
// trigger named, an operator resume read from the status the publisher moved
// the run from; a run that failed is left to the claim path.
func TestDeliveryResumeOptions_reachTheAttemptsCause(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	for i, c := range []struct {
		name string
		spec *queue.ResumeSpec
		kind store.AttemptCauseKind
	}{
		{"a capacity retry the trigger named", &queue.ResumeSpec{Cause: store.AttemptCapacityRetry}, store.AttemptCapacityRetry},
		{"a recovery after a lost runner", &queue.ResumeSpec{Cause: store.AttemptRecovered}, store.AttemptRecovered},
		{"from an operator's pause", &queue.ResumeSpec{PriorStatus: store.RunStatusPausedOperator}, store.AttemptOperatorResume},
		// From a failure the delivery names nothing: the claim path decides.
		// Here the run waits at its gate, so the answer's cause is the path's.
		{"from a failure: the claim path decides", &queue.ResumeSpec{PriorStatus: store.RunStatusFailedResumable}, store.AttemptResumedAfterAnswer},
	} {
		base, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID := "run-cause-site-" + strconv.Itoa(i)
		wf := gateWorkflow()
		work := t.TempDir()
		mk := func(opts ...runtime.EngineOption) *runtime.Engine {
			return runtime.New(wf, base, nopExecutor{}, append([]runtime.EngineOption{runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work), runtime.WithSandboxOverride("none")}, opts...)...)
		}
		if err := mk().Run(context.Background(), runID, nil); !errors.Is(err, runtime.ErrRunPaused) {
			t.Fatalf("%s: Run: %v", c.name, err)
		}
		// The publisher moved the run from the status the delivery carries.
		if err := base.UpdateRunStatus(context.Background(), runID, store.RunStatusQueued, ""); err != nil {
			t.Fatal(err)
		}
		opts := deliveryResumeOptions(c.spec, func() {})
		if err := mk(opts...).Resume(context.Background(), runID, map[string]any{"ok": true}); err != nil {
			t.Fatalf("%s: resume: %v", c.name, err)
		}
		r, err := base.LoadRun(context.Background(), runID)
		if err != nil || len(r.Attempts) != 2 {
			t.Fatalf("%s: run %v with %d attempt(s)", c.name, err, len(r.Attempts))
		}
		if got := r.Attempts[1].Cause; got == nil || got.Kind != c.kind {
			t.Errorf("%s: the attempt opened with %+v, want %s", c.name, got, c.kind)
		}
	}
}

// The scenario of Revi's Rc29f0d, end to end: a launch whose engine failed
// is left failed_resumable and redelivered. The redelivery names nothing, and
// the claim path records a resume after a failure — never a lost runner. A
// run whose owner a liveness probe found dead is a recovery.
func TestDeliveryResumeOptions_aTransientFailureRedeliveryIsNoLostRunner(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "cause_redelivered",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "step1", To: "done"}},
	}
	for i, c := range []struct {
		code store.FailureCode
		kind store.AttemptCauseKind
	}{
		{store.FailureNetworkTransient, store.AttemptResumedAfterFailure},
		{store.FailureExecutionFailed, store.AttemptResumedAfterFailure},
		{store.FailureTimeout, store.AttemptResumedAfterFailure},
		{store.FailureProcessOrphaned, store.AttemptRecovered},
		{store.FailureInterrupted, store.AttemptRecovered},
	} {
		base, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID := "run-cause-redelivered-" + strconv.Itoa(i)
		work := t.TempDir()
		// The launch's node fails: the engine parks the run. The redelivery's
		// node succeeds.
		failing := true
		x := execFunc(func(_ context.Context, node ir.Node, in map[string]any) (map[string]any, error) {
			if failing {
				return nil, errors.New("the node failed")
			}
			return map[string]any{}, nil
		})
		mk := func(opts ...runtime.EngineOption) *runtime.Engine {
			return runtime.New(wf, base, x, append([]runtime.EngineOption{runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work), runtime.WithSandboxOverride("none")}, opts...)...)
		}
		if err := mk().Run(context.Background(), runID, nil); err == nil {
			t.Fatalf("%s: Run: want the node's failure", c.code)
		}
		failing = false
		r, err := base.LoadRun(context.Background(), runID)
		if err != nil || r.Status != store.RunStatusFailedResumable {
			t.Fatalf("%s: the launch did not leave a failed_resumable run: %v %+v", c.code, err, r)
		}
		// The queue redelivers the launch while the run still reads failed
		// with its code: the runner names the cause from THAT read, before
		// anyone moves the run. (A queued run carries no failure code.)
		parked := *r
		parked.FailureCode = c.code
		spec := &queue.ResumeSpec{Cause: redeliveredLaunchCause(&parked)}
		opts := deliveryResumeOptions(spec, func() {})
		queued := parked
		queued.Status = store.RunStatusQueued
		if err := base.SaveRun(context.Background(), &queued); err != nil {
			t.Fatal(err)
		}
		if err := mk(opts...).Resume(context.Background(), runID, nil); err != nil {
			t.Fatalf("%s: redelivered resume: %v", c.code, err)
		}
		after, err := base.LoadRun(context.Background(), runID)
		if err != nil || len(after.Attempts) != 2 {
			t.Fatalf("%s: run %v with %d attempt(s)", c.code, err, len(after.Attempts))
		}
		if got := after.Attempts[1].Cause; got == nil || got.Kind != c.kind {
			t.Errorf("%s: the redelivery's attempt opened with %+v, want %s", c.code, got, c.kind)
		}
	}
}

// execFunc adapts a function to the executor interface.
type execFunc func(context.Context, ir.Node, map[string]any) (map[string]any, error)

func (f execFunc) Execute(ctx context.Context, node ir.Node, in map[string]any) (map[string]any, error) {
	return f(ctx, node, in)
}
