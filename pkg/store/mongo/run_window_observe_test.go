package mongo

import (
	"context"
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/SocialGouv/iterion/pkg/store"
)

// runWindowRecords reads w through ObserveRunWindow and returns its records,
// in the window's order, with the documents it skipped.
func runWindowRecords(ctx context.Context, s *Store, w store.RunWindow) ([]*store.Run, []store.SkippedRun, error) {
	listed, skipped, err := s.ObserveRunWindow(ctx, w)
	if err != nil {
		return nil, nil, err
	}
	runs := make([]*store.Run, 0, len(listed))
	for _, l := range listed {
		runs = append(runs, l.Run)
	}
	return runs, skipped, nil
}

// headerOfRun is the data header a run record carries.
func headerOfRun(r *store.Run) store.RunDataHeader {
	return store.RunDataHeader{RunID: r.ID, Format: store.ValueFormat(r.FormatVersion), Protocol: r.DataProtocol, BirthID: r.BirthID}
}

// requireListedObservation checks one window record: it is the projection,
// it carries the observation of its own header, and the context it binds
// reads the run it was listed from.
func requireListedObservation(t *testing.T, ctx context.Context, s *Store, l store.ListedRun) context.Context {
	t.Helper()
	if l.Run == nil {
		t.Fatal("a window record carries no run")
	}
	if !l.Run.SourceOmitted {
		t.Errorf("window record %s is not the listing projection", l.Run.ID)
	}
	if got, want := l.Binding().Header(), headerOfRun(l.Run); got != want {
		t.Fatalf("window record %s carries the observation %+v, want its own header %+v", l.Run.ID, got, want)
	}
	bound, err := l.Bind(ctx)
	if err != nil {
		t.Fatalf("bind window record %s: %v", l.Run.ID, err)
	}
	if again, err := s.LoadRun(bound, l.Run.ID); err != nil || again.BirthID != l.Run.BirthID {
		t.Fatalf("a load of %s under its listed observation = (%+v, %v), want birth %q", l.Run.ID, again, err, l.Run.BirthID)
	}
	return bound
}

// TestObserveRunWindowListsEachRecordWithItsObservation pins the dormant
// window: protocol-0 runs of both value formats are listed as before, each
// with the observation of its own header, and a delayed read made under that
// observation reaches the incarnation it was listed from, never a successor
// born under the same ID after the window.
func TestObserveRunWindowListsEachRecordWithItsObservation(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	if _, err := s.CreateRun(ctx, "legacy", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: "exact-format", WorkflowName: "wf", Format: store.ExactValueFormat}); err != nil {
		t.Fatal(err)
	}
	listed, skipped, err := s.ObserveRunWindow(ctx, store.RunWindow{})
	if err != nil || len(skipped) != 0 || len(listed) != 2 {
		t.Fatalf("ObserveRunWindow = %d records, skipped %+v, %v; want both runs, none skipped", len(listed), skipped, err)
	}
	bound := map[string]context.Context{}
	for _, l := range listed {
		if l.Run.DataProtocol != store.HistoricalRunData {
			t.Fatalf("fixture: run %s is protocol %d", l.Run.ID, l.Run.DataProtocol)
		}
		bound[l.Run.ID] = requireListedObservation(t, ctx, s, l)
	}
	res, err := s.runs.UpdateOne(ctx, bson.M{"_id": "legacy"}, bson.M{"$set": bson.M{"birth_id": store.NewRunBirthID()}})
	if err != nil || res.MatchedCount != 1 {
		t.Fatalf("fixture: rebirth legacy: %+v, %v", res, err)
	}
	if again, err := s.LoadRun(bound["legacy"], "legacy"); !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("a load under the listed observation of a run born again since = (%+v, %v), want ErrRunDataIdentityChanged", again, err)
	}
}
