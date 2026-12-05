package store

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
)

// TestObserveRunListingProjectionLoadsUnderTheObservedBinding pins the
// listing read of the door: the projection a bare LoadRunForListing returns
// on a protocol-0 run, loaded once, through the store's projection, under
// the binding of the header observed before it.
func TestObserveRunListingProjectionLoadsUnderTheObservedBinding(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "r", LegacyValueFormat)
	want, err := fs.LoadRunForListing(t.Context(), "r")
	if err != nil {
		t.Fatal(err)
	}
	s := &interleavedStore{FilesystemRunStore: fs}
	bound, got, err := ObserveRun(t.Context(), s, "r", ListingProjection())
	if err != nil {
		t.Fatalf("ObserveRun with ListingProjection: %v", err)
	}
	if !reflect.DeepEqual(got, want) || !got.SourceOmitted {
		t.Fatalf("ObserveRun with ListingProjection returned\n%+v\nLoadRunForListing returns\n%+v", got, want)
	}
	if len(s.loads) != 1 || !s.loads[0].listing {
		t.Fatalf("ObserveRun with ListingProjection made loads %+v, want one projected load", s.loads)
	}
	if got := s.loads[0]; !got.bound || got.binding.Header() != observedHeaderOf(created) {
		t.Fatalf("the projected load received binding %+v (bound %v), want the observed header %+v", got.binding.Header(), got.bound, observedHeaderOf(created))
	}
	if b, ok := RunDataBindingFrom(bound); !ok || b.Header() != observedHeaderOf(created) {
		t.Fatalf("returned context binding = %+v (bound %v), want %+v", b.Header(), ok, observedHeaderOf(created))
	}
}

// TestObserveRunListingRefusesASuccessorBornBetweenHeaderAndLoad: a listing
// observes a run's header, then the run is born again under its ID before
// its record is read. The projected load is made under the observed binding
// and refuses the successor itself: the listing is refused the record, never
// handed the successor's data under the first birth's header.
func TestObserveRunListingRefusesASuccessorBornBetweenHeaderAndLoad(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "r", LegacyValueFormat)
	var successor string
	s := &interleavedStore{FilesystemRunStore: fs}
	s.afterObserve = func() {
		s.afterObserve = nil
		successor = bornAgain(t, fs, "r")
	}
	_, run, err := ObserveRun(t.Context(), s, "r", ListingProjection())
	if !errors.Is(err, ErrRunDataIdentityChanged) || run != nil {
		t.Fatalf("a listing read over a successor born after the observation = (%+v, %v), want ErrRunDataIdentityChanged", run, err)
	}
	if successor == "" || successor == created.BirthID {
		t.Fatalf("fixture: the successor birth %q is not another birth than %q", successor, created.BirthID)
	}
	if len(s.loads) != 1 || !s.loads[0].listing {
		t.Fatalf("the listing read made loads %+v, want one projected load", s.loads)
	}
	if got := s.loads[0]; got.run != nil || !errors.Is(got.err, ErrRunDataIdentityChanged) {
		served := "no run"
		if got.run != nil {
			served = "birth " + got.run.BirthID
		}
		t.Fatalf("the projected load of the observed birth %q, after the successor %q was born, answered %s and error %v", created.BirthID, successor, served, got.err)
	}
}

// TestObserveListedRecordReadsUnderTheObservedHeader pins the record a
// window builds: its read is made under the binding of the header observe
// returned, the record carries that binding, and Bind hands it on.
func TestObserveListedRecordReadsUnderTheObservedHeader(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "r", LegacyValueFormat)
	header := observedHeaderOf(created)
	var reads []RunDataBinding
	listed, err := ObserveListedRecord(t.Context(), "r",
		func(context.Context) (RunDataHeader, error) { return header, nil },
		func(bound context.Context) (*Run, error) {
			b, _ := RunDataBindingFrom(bound)
			reads = append(reads, b)
			return fs.LoadRunForListing(bound, "r")
		})
	if err != nil {
		t.Fatalf("ObserveListedRecord: %v", err)
	}
	if len(reads) != 1 || reads[0].Header() != header {
		t.Fatalf("the record's read received bindings %+v, want one under the observed header %+v", reads, header)
	}
	if listed.Run == nil || listed.Run.ID != "r" || listed.Binding().Header() != header {
		t.Fatalf("listed record = %+v with observation %+v, want run r under %+v", listed.Run, listed.Binding().Header(), header)
	}
	bound, err := listed.Bind(t.Context())
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if b, ok := RunDataBindingFrom(bound); !ok || b.Header() != header {
		t.Fatalf("Bind bound %+v (bound %v), want %+v", b.Header(), ok, header)
	}
	if format, err := ValueFormatForWrite(bound, "r"); err != nil || format != LegacyValueFormat {
		t.Fatalf("Bind bound format %d, %v; want %d", format, err, LegacyValueFormat)
	}
	if _, err := (ListedRun{}).Bind(t.Context()); !errors.Is(err, ErrRunDataBindingRequired) {
		t.Fatalf("Bind of a record no observation built = %v, want ErrRunDataBindingRequired", err)
	}
}

// TestObserveListedRecordRefusesWhatTheDoorRefuses: a read that returns
// another incarnation than the observed header is refused; a header that
// cannot be observed is answered with the unbound read's refusal of the same
// record, or with the observation's own verdict, as ObserveRun answers.
func TestObserveListedRecordRefusesWhatTheDoorRefuses(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "r", LegacyValueFormat)
	header := observedHeaderOf(created)
	successor := *created
	successor.BirthID = NewRunBirthID()
	if _, err := ObserveListedRecord(t.Context(), "r",
		func(context.Context) (RunDataHeader, error) { return header, nil },
		func(context.Context) (*Run, error) { return &successor, nil },
	); !errors.Is(err, ErrRunDataIdentityChanged) {
		t.Fatalf("a read that returns another birth = %v, want ErrRunDataIdentityChanged", err)
	}

	parseErr := errors.New("header does not parse")
	var unbound []bool
	read := func(err error) func(context.Context) (*Run, error) {
		return func(ctx context.Context) (*Run, error) {
			_, bound := RunDataBindingFrom(ctx)
			unbound = append(unbound, !bound)
			return nil, err
		}
	}
	if _, err := ObserveListedRecord(t.Context(), "r",
		func(context.Context) (RunDataHeader, error) { return RunDataHeader{}, parseErr },
		read(ErrRunMetadataUndecodable),
	); !errors.Is(err, ErrRunMetadataUndecodable) || errors.Is(err, parseErr) {
		t.Fatalf("an unparseable header = %v, want the unbound read's ErrRunMetadataUndecodable", err)
	}
	if !slices.Equal(unbound, []bool{true}) {
		t.Fatalf("the refusal's reads were unbound %v, want one unbound read", unbound)
	}
	unbound = nil
	if _, err := ObserveListedRecord(t.Context(), "r",
		func(context.Context) (RunDataHeader, error) { return RunDataHeader{}, ErrRunNotFound },
		read(nil),
	); !errors.Is(err, ErrRunNotFound) || len(unbound) != 0 {
		t.Fatalf("an absent record = %v after %d reads, want ErrRunNotFound and no read", err, len(unbound))
	}
	if _, err := ObserveListedRecord(t.Context(), "r",
		func(context.Context) (RunDataHeader, error) { return RunDataHeader{}, parseErr },
		func(context.Context) (*Run, error) { return fs.LoadRunForListing(t.Context(), "r") },
	); !errors.Is(err, parseErr) {
		t.Fatalf("a header that cannot be observed over a record an unbound read reads = %v, want the observation's error", err)
	}
	other := header
	other.RunID = "other"
	if _, err := ObserveListedRecord(t.Context(), "r",
		func(context.Context) (RunDataHeader, error) { return other, nil },
		read(nil),
	); !errors.Is(err, ErrRunDataIdentityChanged) {
		t.Fatalf("a header of another run = %v, want ErrRunDataIdentityChanged", err)
	}
}

// TestFilesystemReverseQueriesKeepTheirAnswer pins the dormant reverse-query
// scan: read through the door, it lists the same protocol-0 runs in the same
// order, skips an unreadable record as before, and a strict view still fails
// on it.
func TestFilesystemReverseQueriesKeepTheirAnswer(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := s.CreateRun(ctx, "parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"child-a", "child-b", "child-corrupt"} {
		if _, err := s.CreateChildRun(ctx, id, "wf", "parent", map[string]any{"pr_url": "https://forge.example/pr/1"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(s.runJSONPath("child-corrupt"), []byte("{not json"), filePerm); err != nil {
		t.Fatal(err)
	}
	ids, err := s.ListChildRuns(ctx, "parent")
	if err != nil || !slices.Equal(ids, []string{"child-a", "child-b"}) {
		t.Fatalf("ListChildRuns = %v, %v; want [child-a child-b]: creation order, the unreadable child skipped", ids, err)
	}
	if ids, err := s.ListRunsForPR(ctx, "https://forge.example/pr/1"); !errors.Is(err, ErrRunMetadataUndecodable) {
		t.Fatalf("strict ListRunsForPR over an unreadable record = %v, %v; want ErrRunMetadataUndecodable", ids, err)
	}
}
