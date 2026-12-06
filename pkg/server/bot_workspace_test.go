package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

func workspaceGet(t *testing.T, f *botSetupFixture, id auth.Identity, query string) (botWorkspace, int) {
	t.Helper()
	w := f.get(t, id, "/api/teams/t1/bots/reviewer/workspace?"+query, map[string]string{"id": "t1", "bot_id": "reviewer"}, f.s.handleBotWorkspace)
	var out botWorkspace
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out, w.Code
}

func TestBotWorkspace_AttributionPrecedesLimitAndDoesNotUseRepoNames(t *testing.T) {
	f := newBotSetupFixture(t)
	f.connect(t, "t1", "github", connection.StatusActive)
	f.connect(t, "t1", "gitlab", connection.StatusActive)
	f.integrate(t, "t1", "one", "github", "org/same", "reviewer")
	f.integrate(t, "t1", "two", "gitlab", "org/same", "reviewer")
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
	deliveries := webhooks.NewMemoryDeliveryStore()
	f.s.webhookDeliveries = deliveries
	for i, item := range []struct{ run, hook, tenant, bot string }{
		{"older-right", "wh-one", "t1", "reviewer"},
		{"newer-right", "wh-one", "t1", "reviewer"},
		{"other-forge", "wh-two", "t1", "reviewer"},
		{"foreign", "wh-one", "t2", "reviewer"},
		{"other-bot", "wh-one", "t1", "another"},
	} {
		if err := deliveries.Insert(context.Background(), webhooks.Delivery{ID: item.run, TenantID: item.tenant, WebhookID: item.hook, IdempotencyKey: item.run}); err != nil {
			t.Fatal(err)
		}
		saveSetupRun(t, rs, item.run, func(r *store.Run) {
			r.TenantID = item.tenant
			r.BotID = item.bot
			r.BotSourceTenant = "t1"
			r.ProjectPath = "org/same"
			r.CreatedAt = time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC)
			r.Source = &store.RunSource{Kind: store.RunSourceKindWebhook, DeliveryID: item.run}
		})
	}
	saveSetupRun(t, rs, "legacy-name-only", func(r *store.Run) { r.TenantID = "t1"; r.BundleName = "reviewer"; r.ProjectPath = "org/same" })
	out, code := workspaceGet(t, f, f.viewer, "target=one&limit=1")
	if code != 200 || len(out.Runs) != 1 || out.Runs[0].ID != "newer-right" || !out.HasMore {
		t.Fatalf("wrong scope/page: code=%d out=%+v", code, out)
	}
	out, code = workspaceGet(t, f, f.viewer, "target=two")
	if code != 200 || len(out.Runs) != 1 || out.Runs[0].ID != "other-forge" {
		t.Fatalf("forge isolation: %d %+v", code, out)
	}
	_, code = workspaceGet(t, f, f.viewer, "target=removed")
	if code != 404 {
		t.Fatalf("removed context silently replaced: %d", code)
	}
}

func TestBotWorkspace_NoRepositoryAndTeamAuthorization(t *testing.T) {
	f := newBotSetupFixture(t)
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
	for _, sb := range []cloudsched.ScheduledBot{
		{ID: "digest", TenantID: "t1", BotID: "reviewer"},
		{ID: "repo", TenantID: "t1", BotID: "reviewer", RepoIntegrationID: "other"},
		{ID: "foreign", TenantID: "t2", BotID: "reviewer"},
	} {
		if err := f.scheds.Create(context.Background(), sb); err != nil {
			t.Fatal(err)
		}
		saveSetupRun(t, rs, sb.ID, func(r *store.Run) {
			r.TenantID = "t1"
			r.BotID = "reviewer"
			r.BotSourceTenant = "t1"
			r.Source = &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: sb.ID}
		})
	}
	out, code := workspaceGet(t, f, f.viewer, "target=none")
	if code != 200 || len(out.Runs) != 1 || out.Runs[0].ID != "digest" {
		t.Fatalf("standalone history: %d %+v", code, out)
	}
	for _, id := range []auth.Identity{
		{UserID: "stranger", TeamID: "t9", Role: identity.RoleViewer},
		{UserID: "editor", TeamID: "t1", Role: identity.RoleConfigEditor},
	} {
		if _, code := workspaceGet(t, f, id, "target=all"); code != 403 {
			t.Fatalf("unauthorized history: %d", code)
		}
	}
}

func TestBotWorkspace_UnavailableSourcesAreNotEmptyHistory(t *testing.T) {
	f := newBotSetupFixture(t)
	f.connect(t, "t1", "github", connection.StatusActive)
	f.integrate(t, "t1", "one", "github", "org/repo", "reviewer")
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
	saveSetupRun(t, rs, "run", func(r *store.Run) {
		r.TenantID = "t1"
		r.BotID = "reviewer"
		r.BotSourceTenant = "t1"
		r.Source = &store.RunSource{Kind: store.RunSourceKindWebhook, DeliveryID: "missing-store"}
	})
	if _, code := workspaceGet(t, f, f.viewer, "target=one"); code != 503 {
		t.Fatalf("missing store became empty history: %d", code)
	}
	f.s.webhookDeliveries = webhooks.NewMemoryDeliveryStore()
	if out, code := workspaceGet(t, f, f.viewer, "target=one"); code != 200 || len(out.Runs) != 0 || out.HistoryNotice == "" {
		t.Fatalf("missing historical record: %d %+v", code, out)
	}
}
