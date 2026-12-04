package runner

import (
	"context"
	"errors"
	"strconv"
	"testing"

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
// capacity retry when a capacity park left it waiting, else as a recovery.
func TestRedeliveredLaunchCause(t *testing.T) {
	for code, want := range map[store.FailureCode]store.AttemptCauseKind{
		store.FailureUsageLimitBlocked: store.AttemptCapacityRetry,
		store.FailureCredSlotWait:      store.AttemptCapacityRetry,
		store.FailureRateLimited:       store.AttemptCapacityRetry,
		store.FailureSandboxCapacity:   store.AttemptCapacityRetry,
		"":                             store.AttemptRecovered,
		store.FailureDLQParked:         store.AttemptRecovered,
	} {
		if got := redeliveredLaunchCause(&store.Run{Status: store.RunStatusFailedResumable, FailureCode: code}); got != want {
			t.Errorf("failure %q: %q, want %q", code, got, want)
		}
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
