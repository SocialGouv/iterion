package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/webhooks"
	"github.com/SocialGouv/iterion/pkg/webhooks/prforge"
)

// The paths that re-enter the launch tail after ingress (the debounce sweep,
// the delivery retry, the gate's auto-fix and relaunch) ask ingress's own
// liveness verdict, webhookLiveness: a disabled webhook, and one whose
// provisioning epoch was retired or is pending, launch nothing; an
// activation store that cannot answer is transient (#4024).

// unreadableIntegrations answers every read with a transient error.
type unreadableIntegrations struct{ forge.RepoIntegrationStore }

func (unreadableIntegrations) Get(context.Context, string) (forge.RepoIntegration, error) {
	return forge.RepoIntegration{}, errors.New("integration store timeout")
}

// parkedSync parks one synchronize review on a provisioned webhook (epoch
// "i1") and returns the server, its config and the launches it records.
func parkedSync(t *testing.T) (*Server, webhooks.Config, *[]launchRecord) {
	t.Helper()
	s := newWebhookTestServer(t)
	s.webhookDeferred = webhooks.NewMemoryDeferredLaunchStore()
	s.syncDebounce = 3 * time.Minute
	got := fanoutLauncher(s)
	cfg, pt := ghConfig(t, s)
	cfg.ReviewOnSync = true
	cfg.ProvisionIntegrationID = "i1"
	ints := forge.NewMemoryRepoIntegrationStore()
	if err := ints.Create(context.Background(), forge.RepoIntegration{ID: "i1", TenantID: cfg.TenantID, WebhookID: cfg.ID, RepoFullName: "acme/widgets"}); err != nil {
		t.Fatal(err)
	}
	s.forgeIntegrations = ints
	if err := s.webhookConfigs.Create(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleGitHubWebhook(w, ghReq(ghCtx(cfg), ghSyncPayload("sha-1"), prforge.EventHeaderPullRequest, pt))
	if w.Code != 202 {
		t.Fatalf("synchronize must defer (202), got %d: %s", w.Code, w.Body.String())
	}
	return s, cfg, got
}

// Mutation witnessed: the webhookLiveness check in the sweep removed (only
// Enabled read) → the retired epoch's parked review launches → red.
func TestSyncDebounce_ARetiredEpochDropsTheParkedLaunch(t *testing.T) {
	s, _, got := parkedSync(t)
	// The integration moved to a new webhook while the row sat parked: this
	// config's epoch is retired, and ingress already answers it 410.
	ri, _ := s.forgeIntegrations.Get(context.Background(), "i1")
	ri.WebhookID = "w-next"
	if err := s.forgeIntegrations.Update(context.Background(), ri); err != nil {
		t.Fatal(err)
	}
	s.sweepDeferredWebhookLaunches(context.Background(), time.Now().UTC().Add(4*time.Minute))
	s.sweepDeferredWebhookLaunches(context.Background(), time.Now().UTC().Add(30*time.Minute))
	if len(*got) != 0 {
		t.Fatalf("a parked review launched through a retired epoch: %v", botsOf(*got))
	}
}

// Mutation witnessed: an unreadable activation treated as terminal (the row
// dropped) → the review never launches once the store answers → red.
func TestSyncDebounce_AnUnreadableActivationKeepsTheParkedLaunch(t *testing.T) {
	s, _, got := parkedSync(t)
	live := s.forgeIntegrations
	s.forgeIntegrations = unreadableIntegrations{live}
	s.sweepDeferredWebhookLaunches(context.Background(), time.Now().UTC().Add(4*time.Minute))
	if len(*got) != 0 {
		t.Fatalf("launched while the epoch's liveness could not be read: %v", botsOf(*got))
	}
	s.forgeIntegrations = live
	s.sweepDeferredWebhookLaunches(context.Background(), time.Now().UTC().Add(10*time.Minute))
	if len(*got) != 1 {
		t.Fatalf("launches once the store answers = %v, want the parked review, kept through the outage", botsOf(*got))
	}
}

// seedProvisionedRetry is seedRetryReview on a provisioned webhook (epoch
// "i1"), with a launcher counting its launches.
func seedProvisionedRetry(t *testing.T) (*Server, webhooks.Delivery, *int) {
	t.Helper()
	s, d := seedRetryReview(t, false)
	cfg, _ := s.webhookConfigs.Get(context.Background(), d.WebhookID)
	cfg.ProvisionIntegrationID = "i1"
	if err := s.webhookConfigs.Update(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	ints := forge.NewMemoryRepoIntegrationStore()
	if err := ints.Create(context.Background(), forge.RepoIntegration{ID: "i1", TenantID: cfg.TenantID, WebhookID: cfg.ID, RepoFullName: "acme/widgets"}); err != nil {
		t.Fatal(err)
	}
	s.forgeIntegrations = ints
	launched := 0
	s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
		launched++
		return "run-retried", nil
	}
	return s, d, &launched
}

// Mutation witnessed: the webhookLiveness check in prepareWebhookRetry
// removed → the retry launches through the retired epoch → red.
func TestWebhookRetry_ARetiredEpochEndsTheRetry(t *testing.T) {
	s, d, launched := seedProvisionedRetry(t)
	ri, _ := s.forgeIntegrations.Get(context.Background(), "i1")
	ri.WebhookID = "w-next"
	if err := s.forgeIntegrations.Update(context.Background(), ri); err != nil {
		t.Fatal(err)
	}
	if _, launch := s.prepareWebhookRetry(context.Background(), d); launch != nil {
		launch(context.Background())
	}
	got, _ := s.webhookDeliveries.Get(context.Background(), d.ID)
	if *launched != 0 || got.Status != webhooks.StatusLaunchExhausted {
		t.Fatalf("retry through a retired epoch: %d launches, row %s (%s); want none and the row ended", *launched, got.Status, got.Error)
	}
}

// Mutation witnessed: an unreadable activation ending the retry (terminal)
// → the row is exhausted → red.
func TestWebhookRetry_AnUnreadableActivationKeepsTheRetryDue(t *testing.T) {
	s, d, launched := seedProvisionedRetry(t)
	s.forgeIntegrations = unreadableIntegrations{s.forgeIntegrations}
	if _, launch := s.prepareWebhookRetry(context.Background(), d); launch != nil {
		launch(context.Background())
	}
	got, _ := s.webhookDeliveries.Get(context.Background(), d.ID)
	if *launched != 0 || got.Status != webhooks.StatusLaunchError || got.NextAttemptAt == nil {
		t.Fatalf("retry with an unreadable activation: %d launches, row %s next=%v; want none and the retry still due", *launched, got.Status, got.NextAttemptAt)
	}
}

// And the nominal path still retries: a live epoch launches.
func TestWebhookRetry_ALiveEpochRetries(t *testing.T) {
	s, d, launched := seedProvisionedRetry(t)
	if _, launch := s.prepareWebhookRetry(context.Background(), d); launch != nil {
		launch(context.Background())
	}
	if *launched != 1 {
		t.Fatalf("retry through a live epoch: %d launches, want 1", *launched)
	}
}
