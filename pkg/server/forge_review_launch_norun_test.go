package server

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// A duplicate is "this head is reviewed" only when the claim row names a
// run. A row that names none is a launch in flight (retry later) or, past
// acceptedLaunchWindow, a stranded one: neither is a review (#4025).

// secondGrant mints run-2 on the same schedule row and makes it the world's
// caller: another run of the bot asking for the same head.
func (w *reviewWorld) secondGrant(t *testing.T) launchReviewRequest {
	t.Helper()
	row, _ := w.scheds.Get(context.Background(), "sch-1")
	m := &bundle.Manifest{Forge: &bundle.ForgeRequirements{ReviewBots: []string{"dep-update-guard"}}}
	vars, minted, err := w.s.scheduledRunGrant(context.Background(), row, m, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	w.holdRun(t, "run-2", "sch-1", vars, store.RunTrustDefault)
	w.token = string(minted)
	req := w.req(reviewHead)
	req.RunID = "run-2"
	return req
}

// Mutation witnessed: every duplicate answered review_launch_duplicate →
// red (the in-flight call is told the head is reviewed).
func TestReviewLaunch_ADuplicateInFlightIsNotAReview(t *testing.T) {
	w := newReviewWorld(t)
	entered, proceed := make(chan struct{}), make(chan struct{})
	w.s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
		close(entered)
		<-proceed
		return "", errors.New("run service failed before starting")
	}
	first := make(chan string, 1)
	go func() {
		_, out, _ := w.launch(t, w.req(reviewHead))
		first <- out.Code
	}()
	<-entered
	req := w.secondGrant(t)
	code, out, raw := w.launch(t, req)
	close(proceed)
	if got := <-first; got != reviewLaunchNotStarted {
		t.Fatalf("first launch = %s, want %s", got, reviewLaunchNotStarted)
	}
	if code != http.StatusConflict || out.Code != reviewLaunchInFlight || out.RunID != "" {
		t.Fatalf("second door while the first is launching = %d %s, want 409 %s (no run yet, not a review)", code, raw, reviewLaunchInFlight)
	}
	// The first launch failed proven-unstarted: a retry of the in-flight
	// answer now launches.
	w.s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
		return "run-judge-retry", nil
	}
	if code, out, raw := w.launch(t, req); code != http.StatusOK || !out.Launched {
		t.Fatalf("retry after the in-flight answer = %d %s, want launched", code, raw)
	}
}

// failingDeliveryUpdates rejects every delivery Update: the failure-state
// write of a launch that started nothing is lost, and its claim row stays
// accepted with no run.
type failingDeliveryUpdates struct{ webhooks.DeliveryStore }

func (failingDeliveryUpdates) Update(context.Context, webhooks.Delivery) error {
	return errors.New("delivery write unavailable")
}

// Mutation witnessed: the age test removed (every run-less duplicate in
// flight) → red past the window.
func TestReviewLaunch_AStrandedClaimRowIsNamedPastTheWindow(t *testing.T) {
	w := newReviewWorld(t)
	now := time.Now().UTC()
	w.s.gateClock = func() time.Time { return now }
	w.s.webhookDeliveries = failingDeliveryUpdates{w.s.webhookDeliveries}
	w.s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
		return "", errors.New("run service failed before starting")
	}
	if _, out, raw := w.launch(t, w.req(reviewHead)); out.Code != reviewLaunchNotStarted {
		t.Fatalf("first launch = %s, want %s", raw, reviewLaunchNotStarted)
	}
	if code, out, raw := w.launch(t, w.req(reviewHead)); code != http.StatusConflict || out.Code != reviewLaunchInFlight {
		t.Fatalf("retry inside the window = %d %s, want 409 %s", code, raw, reviewLaunchInFlight)
	}
	now = now.Add(acceptedLaunchWindow + time.Minute)
	if code, out, raw := w.launch(t, w.req(reviewHead)); code != http.StatusConflict || out.Code != reviewLaunchStranded {
		t.Fatalf("retry past the window = %d %s, want 409 %s", code, raw, reviewLaunchStranded)
	}
}

// A run-less duplicate tells the caller to ask again later; if its claim
// could not be released, asking again answers repeat, so the answer names
// that instead (the #4007 rule on this path).
//
// Mutation witnessed: the run-less release failure answered in_flight →
// red.
func TestReviewLaunch_ARunLessDuplicateWithAnUnreleasedClaimSaysSo(t *testing.T) {
	w := newReviewWorld(t)
	w.s.webhookDeliveries = failingDeliveryUpdates{w.s.webhookDeliveries}
	w.s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
		return "", errors.New("run service failed before starting")
	}
	if _, out, raw := w.launch(t, w.req(reviewHead)); out.Code != reviewLaunchNotStarted {
		t.Fatalf("first launch = %s, want %s", raw, reviewLaunchNotStarted)
	}
	w.s.forgePublishTokens = releaseFailingStore{w.s.forgePublishTokens}
	if code, out, raw := w.launch(t, w.req(reviewHead)); code != http.StatusServiceUnavailable || out.Code != reviewLaunchUnreleased {
		t.Fatalf("run-less duplicate whose release failed = %d %s, want 503 %s", code, raw, reviewLaunchUnreleased)
	}
}
