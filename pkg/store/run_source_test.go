package store

import (
	"encoding/json"
	"go.mongodb.org/mongo-driver/v2/bson"
	"reflect"
	"testing"
)

func TestRunSourceBindingRoundTrips(t *testing.T) {
	for _, kind := range []string{"", RunRepoBindingNone, RunRepoBindingIntegration, RunRepoBindingWebhook} {
		t.Run(kind, func(t *testing.T) {
			source := RunSource{Kind: RunSourceKindSchedule, ScheduleID: "schedule", RepoBindingKind: kind}
			if kind == RunRepoBindingIntegration || kind == RunRepoBindingWebhook {
				source.RepoBindingID = "binding"
			}
			original := Run{ID: "run", Source: &source}
			for _, codec := range []struct {
				name      string
				marshal   func(any) ([]byte, error)
				unmarshal func([]byte, any) error
			}{{"json", json.Marshal, json.Unmarshal}, {"bson", bson.Marshal, bson.Unmarshal}} {
				raw, err := codec.marshal(original)
				if err != nil {
					t.Fatal(err)
				}
				var got Run
				if err := codec.unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got.Source, original.Source) {
					t.Fatalf("%s lost source: %+v", codec.name, got.Source)
				}
			}
		})
	}
}
