package runtime

import (
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/store"
	"testing"
)

func TestRunSourceBindingMetadataCopy(t *testing.T) {
	for _, kind := range []string{store.RunRepoBindingNone, store.RunRepoBindingIntegration, store.RunRepoBindingWebhook, ""} {
		t.Run(kind, func(t *testing.T) {
			source := &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: "schedule", RepoBindingKind: kind}
			if kind == store.RunRepoBindingIntegration || kind == store.RunRepoBindingWebhook {
				source.RepoBindingID = "original"
			}
			want := *source
			engine := New(&ir.Workflow{Name: "test"}, nil, nil, WithSource(source))
			run := &store.Run{ID: "run"}
			if err := engine.stampRunMetadata(run); err != nil {
				t.Fatal(err)
			}
			source.RepoBindingKind = "mutated"
			source.RepoBindingID = "mutated"
			if run.Source == nil || *run.Source != want {
				t.Fatalf("binding was lost or aliased: %+v", run.Source)
			}
		})
	}
}
