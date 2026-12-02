package cloudpublisher

import (
	"context"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The run policy (ADR-183) is folded for the launching team and bot and
// stamped on the queued document — the runner reads its warm window from
// there, the queue message carries none of it. Without a fold the run carries
// no snapshot and parks its pauses at once.
func TestSubmitLaunchStampsTheRunPolicyForItsTeamAndBot(t *testing.T) {
	for _, wired := range []bool{true, false} {
		st, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		var asked []string
		p := &Publisher{
			store:      st,
			publishRun: func(context.Context, *queue.RunMessage) error { return nil },
		}
		if wired {
			p.runPolicyEffective = func(_ context.Context, orgID, teamID, botID string) *store.RunPolicySnapshot {
				asked = append(asked, orgID+"|"+teamID+"|"+botID)
				return &store.RunPolicySnapshot{HumanPauseWarm: "7m0s", Sources: map[string]string{"human_pause_warm": "bot"}}
			}
		}
		ctx := store.WithIdentity(context.Background(), "team", "user")
		spec := runview.LaunchSpec{FilePath: "team.bot", Source: "workflow team_bot:\n  start -> done\n", BotID: "approver"}
		if _, err := p.SubmitLaunch(ctx, "run-policy", spec, &ir.Workflow{Name: "team_bot"}, &runview.CompiledSource{Hash: "hash"}); err != nil {
			t.Fatalf("SubmitLaunch: %v", err)
		}
		r, err := st.LoadRun(ctx, "run-policy")
		if err != nil {
			t.Fatal(err)
		}
		if !wired {
			if r.RunPolicy != nil {
				t.Fatalf("no fold wired, yet the run carries %+v", r.RunPolicy)
			}
			continue
		}
		if len(asked) != 1 || asked[0] != "|team|approver" {
			t.Fatalf("the fold was asked %v, want once for team %q bot %q", asked, "team", "approver")
		}
		if r.RunPolicy == nil || r.RunPolicy.HumanPauseWarm != "7m0s" || r.RunPolicy.Sources["human_pause_warm"] != "bot" {
			t.Fatalf("the run carries %+v, want the fold's answer", r.RunPolicy)
		}
		if w, err := r.HumanPauseWarmWindow(); err != nil || w.String() != "7m0s" {
			t.Fatalf("window read back %s, %v", w, err)
		}
	}
}
