package server

import (
	"context"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
	"net/http/httptest"
	"testing"
)

func TestBotWorkspace_ScheduleRetargetDoesNotRewriteHistory(t *testing.T) {
	for _, tc := range []struct {
		name, before, after string
		want                int
	}{
		{"old-repo-does-not-become-none", "https://gitlab.example/org/repo.git", "", 0},
		{"old-none-stays-none", "", "https://gitlab.example/org/repo.git", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBotSetupFixture(t)
			f.s.cfg.ScheduledBots = f.scheds
			err := f.scheds.Create(context.Background(), cloudsched.ScheduledBot{ID: "mutable", TenantID: "t1", BotID: "reviewer", RepoURL: tc.before, Cron: "0 * * * *"})
			if err != nil {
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
				r.RepoURL = tc.before
				r.Source = &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: "mutable"}
			})
			initial, code := workspaceGet(t, f, f.viewer, "target=none")
			if code != 200 {
				t.Fatalf("initial HTTP %d", code)
			}
			w := httptest.NewRecorder()
			f.s.handleUpdateSchedule(w, scheduleReq(superAdminCtx(), "PATCH", "/api/teams/t1/schedules/mutable", `{"repo_url":"`+tc.after+`"}`, "t1", "mutable"))
			if w.Code != 200 {
				t.Fatalf("real PATCH failed HTTP %d", w.Code)
			}
			out, code := workspaceGet(t, f, f.viewer, "target=none")
			if code != 200 {
				t.Fatalf("workspace HTTP %d", code)
			}
			t.Logf("old run unchanged; actual API retarget changes historical membership %d -> %d", len(initial.Runs), len(out.Runs))
			if len(out.Runs) != tc.want {
				t.Fatalf("old run history moved with mutable schedule: got %d want %d", len(out.Runs), tc.want)
			}
		})
	}
}
