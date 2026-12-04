package runview

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
)

func TestQueuedInlineRunKeepsItsProgramAndPrincipalAcrossRebuild(t *testing.T) {
	svc, err := NewService(t.TempDir(), WithWorkDir(t.TempDir()), WithMaxConcurrentPipelines(0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Stop(context.Background()) })
	svc.pipelineQueue = newPipelineQueue(1)
	ctx := store.WithIdentity(context.Background(), "team", "owner")
	spec := LaunchSpec{FilePath: "missing.bot", Source: "dsl: 2\nworkflow queued_inline:\n  worktree: none\n  entry: done\n", BotID: "host-assistant", ModelOverrides: []ModelOverrideEntry{{Selector: "*", Backend: "claw"}}, LLMRoutePolicy: &store.RunLLMRoutePolicy{Overrides: []store.RunLLMRouteOverride{{Selector: "*", Model: "openai/gpt-6-sol"}}}}
	spec.PoolAttachment = &store.RunPoolAttachment{PoolID: "test-pool", ScopeID: "team:team", Limits: store.RunPoolDrawLimits{MaxRunsPerDay: 7, MaxUSDPerDay: 3.25}, Strategy: store.RunPoolStrategy{Mode: "fallback", Triggers: []string{"quota"}}}
	if _, err := svc.enqueuePipeline(ctx, "queued-inline", spec, 1); err != nil {
		t.Fatal(err)
	}
	// Rebuild from the disk record, not from the old in-memory LaunchSpec.
	svc.pipelineQueue = newPipelineQueue(1)
	svc.rebuildPipelineQueue()
	ready := svc.pipelineQueue.dequeueReady()
	if len(ready) != 1 {
		t.Fatalf("recovered %d queued runs", len(ready))
	}
	recovered := ready[0].spec
	if recovered.Source != spec.Source || recovered.BotID != spec.BotID || recovered.LLMRoutePolicy == nil || len(recovered.ModelOverrides) != 1 {
		t.Fatalf("lost inline program or route: %#v", recovered)
	}
	if !reflect.DeepEqual(recovered.LLMRoutePolicy, spec.LLMRoutePolicy) || !reflect.DeepEqual(recovered.PoolAttachment, spec.PoolAttachment) || !reflect.DeepEqual(recovered.ModelOverrides, spec.ModelOverrides) {
		t.Fatalf("roundtrip mismatch recovered=%#v original=%#v", recovered, spec)
	}
	run, err := svc.store.LoadRun(ctx, "queued-inline")
	if err != nil {
		t.Fatal(err)
	}
	if run.TenantID != "team" || run.OwnerID != "owner" {
		t.Fatalf("lost principal: %s/%s", run.TenantID, run.OwnerID)
	}
	svc.startQueuedRun(ready[0])
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		current, loadErr := svc.store.LoadRun(ctx, "queued-inline")
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if current.Status.IsFinalSuccess() || current.Status == store.RunStatusFailed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	run, err = svc.store.LoadRun(ctx, "queued-inline")
	if err != nil {
		t.Fatal(err)
	}
	if run.TenantID != "team" || run.OwnerID != "owner" || run.BotID != spec.BotID || run.WorkflowSource != spec.Source {
		t.Fatalf("final provenance lost: %#v", run)
	}
	if !run.Status.IsFinalSuccess() {
		t.Fatalf("recovered inline run: %s %s", run.Status, run.Error)
	}
}
