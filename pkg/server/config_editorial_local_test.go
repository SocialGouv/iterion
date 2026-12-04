package server

import (
	"context"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
	"testing"
)

func TestEditorialLocalRunKeepsProvenance(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := newTestRunviewService(t, "", runview.WithStore(rs), runview.WithWorkDir(t.TempDir()))
	ctx := store.WithIdentity(context.Background(), "review-team", "review-owner")
	const source = "dsl: 2\nworkflow review_local_identity:\n  worktree: none\n  entry: done\n"
	result, err := svc.Launch(ctx, runview.LaunchSpec{Source: source, FilePath: "review.bot", BotID: editorialAssistantBot, AmbientContext: "none", AutoMemory: "off", Permission: "deny", MergeInto: "none"})
	if err != nil {
		t.Fatal(err)
	}
	<-result.Done
	run, err := rs.LoadRun(ctx, result.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.TenantID != "review-team" || run.OwnerID != "review-owner" || run.BotID != editorialAssistantBot || run.WorkflowSource != source {
		t.Fatalf("local provenance: tenant=%q owner=%q bot=%q sourceEqual=%t", run.TenantID, run.OwnerID, run.BotID, run.WorkflowSource == source)
	}
}
