package mongo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// observeLoadRecord is what one LoadRun call received and what the store
// answered.
type observeLoadRecord struct {
	bound bool
	run   *store.Run
	err   error
}

// interleavedMongo is the Mongo store with afterObserve run between a header
// observation and the next load, and every load recorded.
type interleavedMongo struct {
	*Store
	afterObserve func()
	loads        []observeLoadRecord
}

func (s *interleavedMongo) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	h, err := s.Store.ObserveRunDataHeader(ctx, id)
	if s.afterObserve != nil {
		s.afterObserve()
	}
	return h, err
}

func (s *interleavedMongo) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	_, bound := store.RunDataBindingFrom(ctx)
	r, err := s.Store.LoadRun(ctx, id)
	s.loads = append(s.loads, observeLoadRecord{bound: bound, run: r, err: err})
	return r, err
}

// TestObserveRunMongoReadsWhatLoadRunReads is the Mongo twin of the door's
// dormant contract: a protocol-0 run reads as a bare LoadRun reads it, under
// a context bound to its header.
func TestObserveRunMongoReadsWhatLoadRunReads(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		id := fmt.Sprintf("observe-%d", f)
		created, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: f})
		if err != nil {
			t.Fatal(err)
		}
		want, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		bound, got, err := store.ObserveRun(ctx, s, id)
		if err != nil {
			t.Fatalf("format %d: ObserveRun: %v", f, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("format %d: ObserveRun returned\n%+v\nLoadRun returns\n%+v", f, got, want)
		}
		b, ok := store.RunDataBindingFrom(bound)
		wantHeader := store.RunDataHeader{RunID: id, Format: f, Protocol: store.HistoricalRunData, BirthID: created.BirthID}
		if !ok || b.Header() != wantHeader {
			t.Fatalf("format %d: returned context binding = %+v (bound %v), want %+v", f, b.Header(), ok, wantHeader)
		}
	}
	if _, _, err := store.ObserveRun(ctx, s, "absent"); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("ObserveRun of an absent run = %v, want ErrRunNotFound", err)
	}
}

// TestObserveRunMongoRefusesASuccessorBornBetweenHeaderAndLoad: another
// birth takes the ID after the header is observed; the bound load refuses it
// inside the store, so its record never reaches the reader.
func TestObserveRunMongoRefusesASuccessorBornBetweenHeaderAndLoad(t *testing.T) {
	t.Parallel()
	ms, ctx := valueFormatMongo(t, true)
	created, err := ms.CreateRun(ctx, "observe-successor", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	successor := store.NewRunBirthID()
	s := &interleavedMongo{Store: ms}
	s.afterObserve = func() {
		s.afterObserve = nil
		res, err := ms.runs.UpdateOne(context.Background(), bson.M{"_id": "observe-successor"}, bson.M{"$set": bson.M{"birth_id": successor}})
		if err != nil || res.MatchedCount != 1 {
			t.Fatalf("successor: %v, matched %d", err, res.MatchedCount)
		}
	}
	bound, run, err := store.ObserveRun(ctx, s, "observe-successor")
	if !errors.Is(err, store.ErrRunDataIdentityChanged) || bound != nil || run != nil {
		t.Fatalf("ObserveRun over a successor born after the observation = (%v, %v, %v), want ErrRunDataIdentityChanged", bound, run != nil, err)
	}
	if len(s.loads) != 1 || !s.loads[0].bound {
		t.Fatalf("ObserveRun loads = %+v, want one bound load", s.loads)
	}
	if got := s.loads[0]; got.run != nil || !errors.Is(got.err, store.ErrRunDataIdentityChanged) {
		served := "no run"
		if got.run != nil {
			served = "birth " + got.run.BirthID
		}
		t.Fatalf("the store answered a load of the observed birth %q, after the successor %q was born, with %s and error %v", created.BirthID, successor, served, got.err)
	}
}

// TestObserveRunMongoReadsProtocolOne: a protocol-1 run is read through the
// door's bound load, and refused to a bare LoadRun.
func TestObserveRunMongoReadsProtocolOne(t *testing.T) {
	t.Parallel()
	storetest.RequireIncarnation(t)
	s, ctx := valueFormatMongo(t, true)
	created, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: "observe-inc", WorkflowName: "wf", Format: store.ExactValueFormat, DataProtocol: store.IncarnationRunData})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadRun(ctx, "observe-inc"); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("a bare LoadRun of a protocol-1 run = %v, want ErrRunDataBindingRequired", err)
	}
	_, run, err := store.ObserveRun(ctx, s, "observe-inc")
	if err != nil {
		t.Fatalf("ObserveRun of a protocol-1 run: %v", err)
	}
	if run.DataProtocol != store.IncarnationRunData || run.BirthID != created.BirthID {
		t.Fatalf("ObserveRun read protocol %d birth %q, want protocol 1 birth %q", run.DataProtocol, run.BirthID, created.BirthID)
	}
}
