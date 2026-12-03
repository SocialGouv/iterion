package runner

import (
	"testing"

	"github.com/SocialGouv/iterion/pkg/queue"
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
		{"from a failure", &queue.ResumeSpec{PriorStatus: store.RunStatusFailedResumable}, store.AttemptResumedAfterFailure},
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
