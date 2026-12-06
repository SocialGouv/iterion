package trigger

import (
	"context"
	"github.com/SocialGouv/iterion/pkg/store"
	"testing"
	"time"
)

func TestSchedulerBindingSnapshot(t *testing.T) {
	for _, tc := range []struct{ binding, kind, id string }{
		{"", store.RunRepoBindingNone, ""},
		{ForgeBindingForIntegration("a"), store.RunRepoBindingIntegration, "a"},
		{ForgeBindingForWebhook("h"), store.RunRepoBindingWebhook, "h"},
		{"other:a", "", ""}, {"integration:", "", ""}, {"webhook:", "", ""},
	} {
		t.Run(tc.binding, func(t *testing.T) {
			sub := minuteSub("schedule")
			sub.ForgeBinding = tc.binding
			sub.Repo = "org/technical-state"
			st := seed(t, sub)
			fl := &fakeLauncher{}
			fireDue(t, st, fl, nil)
			if len(fl.plans) != 1 {
				t.Fatalf("plans=%d", len(fl.plans))
			}
			src := fl.plans[0].SourceRef
			if src == nil || src.RepoBindingKind != tc.kind || src.RepoBindingID != tc.id {
				t.Fatalf("source=%+v", src)
			}
		})
	}
}

func TestSchedulerBindingSnapshotSurvivesHeldPlanRestart(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "snapshot", true: "legacy"}[legacy], func(t *testing.T) {
			ctx := context.Background()
			path := t.TempDir() + "/schedule-state.json"
			sub := Subscription{ID: "daily", BotID: "daily", Enabled: true, Invocation: "schedule", Cron: "0 9 * * *", ForgeBinding: ForgeBindingForIntegration("a")}
			subs := seed(t, sub)
			l := &heldLauncher{hold: true}
			now := time.Date(2026, 10, 23, 8, 59, 0, 0, time.UTC)
			fresh := func() *Scheduler {
				return NewScheduler(subs, l, WithSchedulerClock(func() time.Time { return now }), WithSchedulerStateFile(path))
			}
			s := fresh()
			s.tick(ctx, now)
			now = now.Add(time.Minute)
			s.tick(ctx, now)
			if legacy {
				if len(s.pending) != 1 {
					t.Fatalf("pending=%d", len(s.pending))
				}
				var plan *LaunchPlan
				for _, intent := range s.pending {
					plan = intent.Plan
				}
				if plan == nil || plan.SourceRef == nil {
					t.Fatal("no frozen plan")
				}
				plan.SourceRef.RepoBindingKind = ""
				plan.SourceRef.RepoBindingID = ""
				if err := s.saveScheduleState(); err != nil {
					t.Fatal(err)
				}
			}
			sub.ForgeBinding = ForgeBindingForIntegration("b")
			if err := subs.Update(ctx, sub); err != nil {
				t.Fatal(err)
			}
			s = fresh()
			l.hold = false
			now = now.Add(time.Minute)
			s.tick(ctx, now)
			s.tick(ctx, now)
			if len(l.plans) != 1 {
				t.Fatalf("replayed %d plans", len(l.plans))
			}
			src := l.plans[0].SourceRef
			kind, id := store.RunRepoBindingIntegration, "a"
			if legacy {
				kind, id = "", ""
			}
			if src == nil || src.RepoBindingKind != kind || src.RepoBindingID != id {
				t.Fatalf("history restamped on replay: %+v", src)
			}
		})
	}
}
