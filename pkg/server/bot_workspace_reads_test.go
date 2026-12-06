package server

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

type workspaceDeliveryReads struct {
	webhooks.DeliveryStore
	gets, lists int
	err         error
}

func (s *workspaceDeliveryReads) Get(ctx context.Context, id string) (webhooks.Delivery, error) {
	s.gets++
	return s.DeliveryStore.Get(ctx, id)
}

func (s *workspaceDeliveryReads) ListIDsByWebhook(ctx context.Context, team, hook string) ([]string, error) {
	s.lists++
	if s.err != nil {
		return nil, s.err
	}
	return s.DeliveryStore.ListIDsByWebhook(ctx, team, hook)
}

func TestBotWorkspace_LoadsDeliveryMembershipOnceBeforeScanning(t *testing.T) {
	f := newBotSetupFixture(t)
	f.connect(t, "t1", "github", connection.StatusActive)
	f.integrate(t, "t1", "one", "github", "org/repo", "reviewer")
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
	deliveries := &workspaceDeliveryReads{DeliveryStore: webhooks.NewMemoryDeliveryStore()}
	f.s.webhookDeliveries = deliveries
	for i := 0; i < 80; i++ {
		id := fmt.Sprintf("run-%03d", i)
		if err := deliveries.Insert(t.Context(), webhooks.Delivery{ID: id, TenantID: "t1", WebhookID: "wh-one", IdempotencyKey: id}); err != nil {
			t.Fatal(err)
		}
		saveSetupRun(t, rs, id, func(r *store.Run) {
			r.TenantID, r.BotID, r.BotSourceTenant = "t1", "reviewer", "t1"
			r.Source = &store.RunSource{Kind: store.RunSourceKindWebhook, DeliveryID: id}
		})
	}
	out, code := workspaceGet(t, f, f.viewer, "target=one&limit=100")
	if code != 200 || len(out.Runs) != 80 || deliveries.lists != 1 || deliveries.gets != 0 {
		t.Fatalf("history join: status=%d runs=%d list=%d get=%d", code, len(out.Runs), deliveries.lists, deliveries.gets)
	}
	deliveries.err = errors.New("store offline")
	if _, code := workspaceGet(t, f, f.viewer, "target=one"); code != 503 || deliveries.lists != 2 || deliveries.gets != 0 {
		t.Fatalf("failed lookup did not stop: status=%d list=%d get=%d", code, deliveries.lists, deliveries.gets)
	}
}
