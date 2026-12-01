package runview

import (
	"context"
	"testing"
	"time"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/store"
)

// A fork child runs the program its parent's bot served, whatever the
// workspace arm: it carries the bot's identity, or a cloud resume reads it as
// a loose `.bot` and resumes it on its recorded text without the bot's bundle
// (a multi-file bot then cannot resume at all). Red when the identity is
// copied on the repository arm only, or not at all.
func TestForkCarriesTheBotThatServedTheLaunch(t *testing.T) {
	for _, repo := range []string{"", "https://forge.example/org/app"} {
		dir := t.TempDir()
		logger := iterlog.Nop()
		st, err := store.New(dir, store.WithLogger(logger))
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		const parentID = "run-parent"
		if _, err := st.CreateRun(ctx, parentID, "wf", nil); err != nil {
			t.Fatal(err)
		}
		parent, err := st.LoadRun(ctx, parentID)
		if err != nil {
			t.Fatal(err)
		}
		parent.Checkpoint = &store.Checkpoint{NodeID: "nodeA", Outputs: map[string]map[string]any{}}
		parent.Status = store.RunStatusFailedResumable
		parent.FilePath = "bots/shared/main.bot"
		parent.WorkflowSource = "workflow w:\n  entry: done\n"
		parent.WorkflowHash = "h1"
		parent.BotID = "shared"
		parent.BotSourceTier = store.BotSourceTierTeam
		parent.BotSourceTenant = "team-1"
		parent.BundleName = "shared"
		parent.RepoURL = repo
		if err := st.SaveRun(ctx, parent); err != nil {
			t.Fatal(err)
		}
		if err := st.WriteTurn(ctx, &store.TurnCheckpoint{RunID: parentID, NodeID: "nodeA", Backend: "claw", WrittenAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		svc, err := NewService(dir, WithLogger(logger))
		if err != nil {
			t.Fatal(err)
		}
		res, err := svc.Fork(ctx, ForkSpec{RunID: parentID, NodeID: "nodeA", TurnIndex: -1})
		if err != nil {
			t.Fatalf("repo %q: Fork: %v", repo, err)
		}
		child, err := st.LoadRun(ctx, res.NewRunID)
		if err != nil {
			t.Fatal(err)
		}
		if child.BotID != parent.BotID || child.BotSourceTier != parent.BotSourceTier || child.BotSourceTenant != parent.BotSourceTenant {
			t.Errorf("repo %q: fork child bot = (id %q, tier %q, tenant %q), want the parent's (%q, %q, %q)",
				repo, child.BotID, child.BotSourceTier, child.BotSourceTenant, parent.BotID, parent.BotSourceTier, parent.BotSourceTenant)
		}
	}
}
