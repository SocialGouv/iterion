package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

func TestBotWorkspace_ScheduleRetargetDoesNotRewriteHistory(t *testing.T) {
	for _, initialBinding := range []string{"", "one"} {
		t.Run("initial-"+initialBinding, func(t *testing.T) {
			f := newBotSetupFixture(t)
			f.s.cfg.ScheduledBots = f.scheds
			f.connect(t, "t1", "github", connection.StatusActive)
			f.connect(t, "t1", "gitlab", connection.StatusActive)
			f.integrate(t, "t1", "one", "github", "org/same", "reviewer")
			f.integrate(t, "t1", "two", "gitlab", "org/same", "reviewer")
			f.s.webhookDeliveries = webhooks.NewMemoryDeliveryStore()
			sb := cloudsched.ScheduledBot{ID: "mutable", TenantID: "t1", BotID: "reviewer", RepoIntegrationID: initialBinding, RepoURL: "https://storage.example/org/state.git", Cron: "0 * * * *"}
			if err := f.scheds.Create(context.Background(), sb); err != nil {
				t.Fatal(err)
			}
			rs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			f.s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
			saveSetupRun(t, rs, "old-run", func(r *store.Run) {
				r.TenantID = "t1"
				r.BotID = "reviewer"
				r.BotSourceTenant = "t1"
				r.RepoURL = sb.RepoURL
				r.ProjectPath = "org/state"
				r.Source = buildScheduledLaunchSpec(sb, "", "", nil, nil).SourceRef
			})
			check := func() {
				t.Helper()
				for _, target := range []string{"none", "one", "two"} {
					out, code := workspaceGet(t, f, f.viewer, "target="+target)
					want := 0
					if target == initialBinding || (target == "none" && initialBinding == "") {
						want = 1
					}
					if code != 200 || len(out.Runs) != want {
						t.Fatalf("binding %q target %q: HTTP%d, %d runs want%d", initialBinding, target, code, len(out.Runs), want)
					}
				}
			}
			check()
			// Exercise the real edit API, including its automatic binding resolver.
			for _, url := range []string{"https://gitlab.example/org/same.git", ""} {
				w := httptest.NewRecorder()
				f.s.handleUpdateSchedule(w, scheduleReq(superAdminCtx(), "PATCH", "/api/teams/t1/schedules/mutable", `{"repo_url":"`+url+`"}`, "t1", "mutable"))
				if w.Code != 200 {
					t.Fatalf("retarget HTTP%d", w.Code)
				}
				check()
			}
			if err := f.scheds.Delete(context.Background(), sb.ID); err != nil {
				t.Fatal(err)
			}
			check()
			// Even unavailable mutable schedule stores cannot erase sealed history.
			f.s.scheduledBots = nil
			f.s.cfg.TriggerStore = nil
			check()
		})
	}
}

func TestBotWorkspace_UnprovenScheduleBindingsRemainInAllContexts(t *testing.T) {
	f := newBotSetupFixture(t)
	f.connect(t, "t1", "github", connection.StatusActive)
	f.integrate(t, "t1", "one", "github", "org/same", "reviewer")
	f.s.webhookDeliveries = webhooks.NewMemoryDeliveryStore()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
	states := []struct{ id, kind, binding, repo string }{
		{"legacy-storage", "", "", "https://storage.example/state"},
		{"legacy-empty", "", "", ""},
		{"webhook", store.RunRepoBindingWebhook, "wh-one", ""},
		{"invalid-none", store.RunRepoBindingNone, "one", ""},
		{"invalid-integration", store.RunRepoBindingIntegration, "", ""},
		{"future-kind", "future", "one", ""},
	}
	for _, state := range states {
		if err := f.scheds.Create(context.Background(), cloudsched.ScheduledBot{ID: state.id, TenantID: "t1", BotID: "reviewer", RepoIntegrationID: "one"}); err != nil {
			t.Fatal(err)
		}
		saveSetupRun(t, rs, state.id, func(r *store.Run) {
			r.TenantID = "t1"
			r.BotID = "reviewer"
			r.BotSourceTenant = "t1"
			r.RepoURL = state.repo
			r.Source = &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: state.id, RepoBindingKind: state.kind, RepoBindingID: state.binding}
		})
	}
	for _, target := range []string{"none", "one", "all"} {
		out, code := workspaceGet(t, f, f.viewer, "target="+target)
		want := 0
		if target == "all" {
			want = len(states)
		}
		if code != 200 || len(out.Runs) != want {
			t.Fatalf("target %s: HTTP%d, got%d want%d", target, code, len(out.Runs), want)
		}
		if target != "all" && !strings.Contains(out.HistoryNotice, "All contexts") {
			t.Fatal("missing legacy recovery notice")
		}
	}
}
