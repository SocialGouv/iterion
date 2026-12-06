package webhooks

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestDeliveryIDsJoinTheWholeExactWebhookHistory(t *testing.T) {
	onDeliveryStoreTwins(t, func(t *testing.T, st DeliveryStore) {
		ctx := t.Context()
		var want []string
		for i := 0; i < 80; i++ {
			id := fmt.Sprintf("owned-%03d", i)
			want = append(want, id)
			if err := st.Insert(ctx, Delivery{ID: id, TenantID: "team", WebhookID: "hook", IdempotencyKey: id, ReceivedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		for _, d := range []Delivery{
			{ID: "other-team", TenantID: "other", WebhookID: "hook"},
			{ID: "other-hook", TenantID: "team", WebhookID: "other"},
		} {
			d.IdempotencyKey, d.ReceivedAt = d.ID, time.Now()
			if err := st.Insert(ctx, d); err != nil {
				t.Fatal(err)
			}
		}
		got, err := st.ListIDsByWebhook(ctx, "team", "hook")
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("truncated or foreign history: got %v, want %v", got, want)
		}
		got, err = st.ListIDsByWebhook(ctx, "team", "missing")
		if err != nil || len(got) != 0 {
			t.Fatalf("missing webhook: %v, %v", got, err)
		}
	})
}
