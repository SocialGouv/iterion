package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/forge"
)

// gate_disposition is what a gating bot reads to know whether ITS run is left
// holding an unanswered gate claim (#3913). Each value is driven through the
// production publish handler: "failed" is the one disposition that makes the
// bot type its run's end, so the others must never read as it — a head that
// moved while the review ran (refused) is the ordinary case, and a verdict
// held for a rate limit (deferred) is posted later by the server itself.
func TestPublishGateDisposition_ThroughTheHandler(t *testing.T) {
	t.Run("posted", func(t *testing.T) {
		w := newDeferredWorld(t)
		if resp := w.publish(t, greenPinned); !resp.GatePosted || resp.GateDisposition != "posted" {
			t.Fatalf("posted=%v disposition=%q, want posted", resp.GatePosted, resp.GateDisposition)
		}
	})
	t.Run("deferred for a rate limit", func(t *testing.T) {
		w := newDeferredWorld(t)
		w.gc.setErr = rateLimited(w.now.Add(30 * time.Minute))
		if resp := w.publish(t, greenPinned); resp.GatePosted || resp.GateDisposition != "deferred" {
			t.Fatalf("posted=%v disposition=%q error=%q, want deferred", resp.GatePosted, resp.GateDisposition, resp.GateError)
		}
	})
	t.Run("failed on a refusal waiting cannot change", func(t *testing.T) {
		w := newDeferredWorld(t)
		w.gc.setErr = forge.StatusErr("github", "set commit status", http.StatusForbidden)
		if resp := w.publish(t, greenPinned); resp.GatePosted || resp.GateDisposition != "failed" {
			t.Fatalf("posted=%v disposition=%q error=%q, want failed", resp.GatePosted, resp.GateDisposition, resp.GateError)
		}
	})
	t.Run("refused for a stale pin", func(t *testing.T) {
		gc := &listingGateClient{fakeGateClient: fakeGateClient{headSHA: "cafebabe"}}
		s, _ := gateReconcileFixture(t, gatingInputs(), gc)
		if resp := publishRefusedGate(t, s, "deadbeef"); resp.GateDisposition != "refused" {
			t.Fatalf("disposition=%q error=%q, want refused — the reconciler answers a refused pin, the run does not hold the claim", resp.GateDisposition, resp.GateError)
		}
	})
}

// The precedence of the facts, including the one the handler fixtures do not
// reach (a newer verdict owning the head): a landed status is posted whatever
// else was recorded, and only an outcome nothing will answer is "failed".
func TestGateDisposition_Precedence(t *testing.T) {
	refusal := &gateRefusal{}
	for _, tc := range []struct {
		name     string
		gate     gateOutcome
		deferred bool
		want     string
	}{
		{"no gate requested", gateOutcome{}, false, ""},
		{"posted", gateOutcome{requested: true, posted: true}, false, "posted"},
		{"posted outranks a stale record", gateOutcome{requested: true, posted: true, refusal: refusal}, true, "posted"},
		{"deferred", gateOutcome{requested: true}, true, "deferred"},
		{"superseded", gateOutcome{requested: true, superseded: true}, false, "superseded"},
		{"refused", gateOutcome{requested: true, refusal: refusal}, false, "refused"},
		{"failed", gateOutcome{requested: true, errText: "forge 403"}, false, "failed"},
	} {
		if got := gateDisposition(tc.gate, tc.deferred); got != tc.want {
			t.Errorf("%s: gateDisposition = %q, want %q", tc.name, got, tc.want)
		}
	}
}
