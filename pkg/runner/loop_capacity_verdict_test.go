package runner

import (
	"testing"

	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The park hook's verdict is the runner's, code by code: a park the delivery
// re-offers starts the run's capacity transit, a park the delivery acks on the
// spot starts none. classifyExecResult is the oracle, with the one road it
// does not decide: a provider usage window, whose retry the usage-window road
// arms for the instant the window reopens before it acks. Red when the two
// disagree (#3898: a hook that held every deterministic failure's park kept a
// newcomer off a capped key while nothing would redeliver the run).
func TestCapacityParkHook_FollowsTheRunnerVerdictCodeByCode(t *testing.T) {
	for _, code := range store.ReservedFailureCodes {
		outcome := classifyExecResult(&runtime.RuntimeError{Code: code, Message: "probe"}, "run-verdict")
		reoffered := outcome.action == actionNak || outcome.action == actionNakDelayed
		if code == store.FailureUsageLimitBlocked {
			reoffered = false
		}
		if held := !engineParkIsAckedOnTheSpot(code); held != reoffered {
			verdict, hook := "acks", "starts a transit"
			if reoffered {
				verdict = "re-offers"
			}
			if !held {
				hook = "starts no transit"
			}
			t.Errorf("%s: the hook %s, the runner %s (%s)", code, hook, verdict, outcome.op)
		}
	}
	if !engineParkIsAckedOnTheSpot(store.FailureDLQParked) {
		t.Error("a DLQ park started a transit: no delivery resumes it")
	}
}
