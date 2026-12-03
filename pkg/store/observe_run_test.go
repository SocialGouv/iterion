package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// observeRunFixture is a filesystem store holding run id, created in format
// f as protocol 0 (CreateRunWithValueFormat).
func observeRunFixture(t *testing.T, id string, f ValueFormat) (*FilesystemRunStore, *Run) {
	t.Helper()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRunWithValueFormat(t.Context(), RunCreateSpec{ID: id, WorkflowName: "wf", Format: f})
	if err != nil {
		t.Fatal(err)
	}
	if r.BirthID == "" {
		t.Fatalf("fixture: run %s has no birth identity", id)
	}
	return s, r
}

// bornAgain rewrites run id's run.json as another birth under the same ID:
// the record a reader would mix with the observed header if the load were
// not bound to it. It returns the successor's birth.
func bornAgain(t *testing.T, s *FilesystemRunStore, id string) string {
	t.Helper()
	r, err := s.LoadRun(context.Background(), id)
	if err != nil {
		t.Fatalf("successor: read run %s: %v", id, err)
	}
	r.BirthID = NewRunBirthID()
	data, err := marshalRunValueJSON(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(s.runJSONPath(id), data, filePerm); err != nil {
		t.Fatal(err)
	}
	return r.BirthID
}

// loadRecord is what one LoadRun or LoadRunForListing call received and
// what the store answered; listing tells the two apart.
type loadRecord struct {
	binding RunDataBinding
	bound   bool
	listing bool
	run     *Run
	err     error
}

// interleavedStore is a filesystem store that runs afterObserve after a
// header observation, before the next load, and records every load, whole
// or projected. With dropBinding its loads read without the caller's
// binding: the store whose load cannot be trusted to compare it.
type interleavedStore struct {
	*FilesystemRunStore
	afterObserve func()
	dropBinding  bool
	loads        []loadRecord
}

func (s *interleavedStore) ObserveRunDataHeader(ctx context.Context, id string) (RunDataHeader, error) {
	h, err := s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
	if s.afterObserve != nil {
		s.afterObserve()
	}
	return h, err
}

func (s *interleavedStore) LoadRun(ctx context.Context, id string) (*Run, error) {
	b, bound := RunDataBindingFrom(ctx)
	if s.dropBinding {
		ctx = WithoutRunDataBinding(ctx)
	}
	r, err := s.FilesystemRunStore.LoadRun(ctx, id)
	s.loads = append(s.loads, loadRecord{binding: b, bound: bound, run: r, err: err})
	return r, err
}

func (s *interleavedStore) LoadRunForListing(ctx context.Context, id string) (*Run, error) {
	b, bound := RunDataBindingFrom(ctx)
	if s.dropBinding {
		ctx = WithoutRunDataBinding(ctx)
	}
	r, err := s.FilesystemRunStore.LoadRunForListing(ctx, id)
	s.loads = append(s.loads, loadRecord{binding: b, bound: bound, listing: true, run: r, err: err})
	return r, err
}

func observedHeaderOf(r *Run) RunDataHeader {
	h, err := (RunDataHeader{RunID: r.ID, Format: ValueFormat(r.FormatVersion), Protocol: r.DataProtocol, BirthID: r.BirthID}).validate()
	if err != nil {
		panic(err)
	}
	return h
}

// TestObserveRunReadsWhatLoadRunReads pins the dormant contract: on a
// protocol-0 run the door returns the run a bare LoadRun returns, and a
// context bound to its header and format.
func TestObserveRunReadsWhatLoadRunReads(t *testing.T) {
	t.Parallel()
	for _, f := range []ValueFormat{LegacyValueFormat, ExactValueFormat} {
		t.Run(fmt.Sprintf("format-%d", f), func(t *testing.T) {
			t.Parallel()
			s, created := observeRunFixture(t, "r", f)
			want, err := s.LoadRun(t.Context(), "r")
			if err != nil {
				t.Fatal(err)
			}
			bound, got, err := ObserveRun(t.Context(), s, "r")
			if err != nil {
				t.Fatalf("ObserveRun: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("ObserveRun returned\n%+v\nLoadRun returns\n%+v", got, want)
			}
			b, ok := RunDataBindingFrom(bound)
			if !ok || b.Header() != observedHeaderOf(created) {
				t.Fatalf("returned context binding = %+v (bound %v), want the run's header %+v", b.Header(), ok, observedHeaderOf(created))
			}
			if _, observed := b.TenantID(); observed {
				t.Fatal("the header observation binds no tenant")
			}
			if format, err := ValueFormatForWrite(bound, "r"); err != nil || format != f {
				t.Fatalf("returned context format = %d, %v; want %d", format, err, f)
			}
		})
	}
}

// TestObserveRunLoadsUnderTheObservedBinding pins the order: the load
// receives the binding of the header observed before it.
func TestObserveRunLoadsUnderTheObservedBinding(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "r", LegacyValueFormat)
	s := &interleavedStore{FilesystemRunStore: fs}
	if _, _, err := ObserveRun(t.Context(), s, "r"); err != nil {
		t.Fatalf("ObserveRun: %v", err)
	}
	if len(s.loads) != 1 {
		t.Fatalf("ObserveRun made %d loads, want 1", len(s.loads))
	}
	if got := s.loads[0]; !got.bound || got.binding.Header() != observedHeaderOf(created) {
		t.Fatalf("the load received binding %+v (bound %v), want the observed header %+v", got.binding.Header(), got.bound, observedHeaderOf(created))
	}
}

// TestObserveRunRefusesASuccessorBornBetweenHeaderAndLoad replaces the run
// with another birth under the same ID after its header is observed. The
// bound load refuses it inside the store: the successor's record never
// reaches the reader.
func TestObserveRunRefusesASuccessorBornBetweenHeaderAndLoad(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "r", LegacyValueFormat)
	var successor string
	s := &interleavedStore{FilesystemRunStore: fs}
	s.afterObserve = func() {
		s.afterObserve = nil
		successor = bornAgain(t, fs, "r")
	}
	bound, run, err := ObserveRun(t.Context(), s, "r")
	if !errors.Is(err, ErrRunDataIdentityChanged) || bound != nil || run != nil {
		t.Fatalf("ObserveRun over a successor born after the observation = (%v, %+v, %v), want ErrRunDataIdentityChanged", bound, run, err)
	}
	if successor == "" || successor == created.BirthID {
		t.Fatalf("fixture: the successor birth %q is not another birth than %q", successor, created.BirthID)
	}
	if len(s.loads) != 1 {
		t.Fatalf("ObserveRun made %d loads, want 1", len(s.loads))
	}
	if got := s.loads[0]; got.run != nil || !errors.Is(got.err, ErrRunDataIdentityChanged) {
		served := "no run"
		if got.run != nil {
			served = "birth " + got.run.BirthID
		}
		t.Fatalf("the store answered a load of the observed birth %q, after the successor %q was born, with %s and error %v", created.BirthID, successor, served, got.err)
	}
}

// TestObserveRunRefusesASuccessorAStoreHandsBack covers a store whose load
// drops the binding and serves the successor: the door compares the loaded
// run with the observed header and refuses it.
func TestObserveRunRefusesASuccessorAStoreHandsBack(t *testing.T) {
	t.Parallel()
	fs, _ := observeRunFixture(t, "r", LegacyValueFormat)
	s := &interleavedStore{FilesystemRunStore: fs, dropBinding: true}
	s.afterObserve = func() {
		s.afterObserve = nil
		bornAgain(t, fs, "r")
	}
	_, run, err := ObserveRun(t.Context(), s, "r")
	if len(s.loads) != 1 || s.loads[0].run == nil {
		t.Fatalf("fixture: the binding-dropping store must serve the successor, loads %+v", s.loads)
	}
	if !errors.Is(err, ErrRunDataIdentityChanged) || run != nil {
		served := "no run"
		if run != nil {
			served = "birth " + run.BirthID
		}
		t.Fatalf("ObserveRun over a store that hands back the successor returned %s, error %v; want ErrRunDataIdentityChanged", served, err)
	}
}

// headerlessStore exposes the RunStore methods of a filesystem store and
// nothing else: no header observation, no Unwrap.
type headerlessStore struct {
	RunStore
	loads int
}

func (s *headerlessStore) LoadRun(ctx context.Context, id string) (*Run, error) {
	s.loads++
	return s.RunStore.LoadRun(ctx, id)
}

// TestObserveRunRefusesAStoreThatCannotObserveAHeader: no unbound load
// stands in for the observation.
func TestObserveRunRefusesAStoreThatCannotObserveAHeader(t *testing.T) {
	t.Parallel()
	fs, _ := observeRunFixture(t, "r", LegacyValueFormat)
	s := &headerlessStore{RunStore: fs}
	if AsRunDataHeaderStore(s) != nil {
		t.Fatal("fixture: the headerless store observes headers")
	}
	_, run, err := ObserveRun(t.Context(), s, "r")
	if !errors.Is(err, ErrRunDataCapability) || run != nil {
		t.Fatalf("ObserveRun through a store without header observation = (%+v, %v), want ErrRunDataCapability", run, err)
	}
	if s.loads != 0 {
		t.Fatalf("ObserveRun loaded the run %d times without an observation", s.loads)
	}
	if _, _, err := ObserveRun(t.Context(), nil, "r"); !errors.Is(err, ErrRunDataCapability) {
		t.Fatalf("ObserveRun through no store = %v, want ErrRunDataCapability", err)
	}
	if _, _, err := ObserveRun(t.Context(), fs, ""); !errors.Is(err, ErrInvalidRunDataIdentity) {
		t.Fatalf("ObserveRun of an empty ID = %v, want ErrInvalidRunDataIdentity", err)
	}
	//nolint:staticcheck // SA1012: a nil context is the refusal under test.
	if _, _, err := ObserveRun(nil, fs, "r"); !errors.Is(err, ErrRunDataBindingRequired) {
		t.Fatalf("ObserveRun under a nil context = %v, want ErrRunDataBindingRequired", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := ObserveRun(cancelled, fs, "r"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ObserveRun under a cancelled context = %v, want context.Canceled", err)
	}
}

// TestObserveRunComparesTheBindingItsContextCarries: a context bound to the
// run's own header reads it and keeps the tenant it observed; a context bound
// to another run, or to another birth of this one, is refused.
func TestObserveRunComparesTheBindingItsContextCarries(t *testing.T) {
	t.Parallel()
	s, r := observeRunFixture(t, "r", LegacyValueFormat)
	other, err := s.CreateRun(t.Context(), "other", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	bind := func(h RunDataHeader, tenant string) context.Context {
		t.Helper()
		o, err := CaptureRunObservation(h, tenant, true)
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := BindRunObservation(t.Context(), o)
		if err != nil {
			t.Fatal(err)
		}
		return ctx
	}
	same, run, err := ObserveRun(bind(observedHeaderOf(r), r.TenantID), s, "r")
	if err != nil || run == nil || run.BirthID != r.BirthID {
		t.Fatalf("ObserveRun under its own binding = (%+v, %v)", run, err)
	}
	if b, _ := RunDataBindingFrom(same); b.Header() != observedHeaderOf(r) {
		t.Fatalf("binding after ObserveRun = %+v, want %+v", b.Header(), observedHeaderOf(r))
	} else if tenant, observed := b.TenantID(); !observed || tenant != r.TenantID {
		t.Fatalf("ObserveRun dropped the tenant its context observed: (%q, %v)", tenant, observed)
	}
	if _, _, err := ObserveRun(bind(observedHeaderOf(other), other.TenantID), s, "r"); !errors.Is(err, ErrRunDataIdentityChanged) {
		t.Fatalf("ObserveRun under another run's binding = %v, want ErrRunDataIdentityChanged", err)
	}
	stale := observedHeaderOf(r)
	stale.BirthID = NewRunBirthID()
	if _, _, err := ObserveRun(bind(stale, r.TenantID), s, "r"); !errors.Is(err, ErrRunDataIdentityChanged) {
		t.Fatalf("ObserveRun under another birth's binding = %v, want ErrRunDataIdentityChanged", err)
	}
}

// TestObserveRunReadsProtocolOneABareLoadRefuses: a protocol-1 run is read
// only through a bound load, which the door makes and a bare LoadRun does not.
func TestObserveRunReadsProtocolOneABareLoadRefuses(t *testing.T) {
	t.Parallel()
	requireIncarnation(t)
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateRunWithValueFormat(t.Context(), RunCreateSpec{ID: "inc", WorkflowName: "wf", Format: ExactValueFormat, DataProtocol: IncarnationRunData})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadRun(t.Context(), "inc"); !errors.Is(err, ErrRunDataBindingRequired) {
		t.Fatalf("a bare LoadRun of a protocol-1 run = %v, want ErrRunDataBindingRequired", err)
	}
	bound, run, err := ObserveRun(t.Context(), s, "inc")
	if err != nil {
		t.Fatalf("ObserveRun of a protocol-1 run: %v", err)
	}
	if run.DataProtocol != IncarnationRunData || run.BirthID != created.BirthID {
		t.Fatalf("ObserveRun read protocol %d birth %q, want protocol 1 birth %q", run.DataProtocol, run.BirthID, created.BirthID)
	}
	if b, ok := RunDataBindingFrom(bound); !ok || b.Header() != observedHeaderOf(created) {
		t.Fatalf("returned context binding = %+v, want %+v", b.Header(), observedHeaderOf(created))
	}
	// The returned context serves the run's delayed reads.
	if again, err := s.LoadRun(bound, "inc"); err != nil || again.BirthID != created.BirthID {
		t.Fatalf("a load under the returned context = (%+v, %v)", again, err)
	}
}

// refusalSentinels are the classes a caller tells a run read's refusals by.
var refusalSentinels = []error{
	ErrRunNotFound, ErrRunDeleted, ErrRunMetadataUndecodable, ErrInvalidRunDataIdentity,
	ErrUnsupportedRunDataProtocol, ErrUnsupportedValueFormat, ErrInvalidValueFormat,
	ErrRunDataIdentityChanged, ErrRunDataCapability, ErrRunDataBindingRequired,
}

// TestObserveRunRefusesWhatLoadRunRefuses holds the door to LoadRun's
// refusals on the records a load refuses: ObserveRun answers exactly the
// sentinels LoadRun answers, so a caller deciding by class decides the same.
func TestObserveRunRefusesWhatLoadRunRefuses(t *testing.T) {
	t.Parallel()
	documents := map[string]string{
		"empty":                   ``,
		"truncated":               `{"id":"r","workflow_name":"wf"`,
		"not an object":           `[]`,
		"syntax":                  `{"id":}`,
		"another run":             `{"id":"other"}`,
		"duplicate id":            `{"id":"r","id":"r"}`,
		"noncanonical key":        `{"ID":"r"}`,
		"null id":                 `{"id":null}`,
		"unknown format":          `{"id":"r","format_version":7}`,
		"format of another type":  `{"id":"r","format_version":"1"}`,
		"unknown protocol":        `{"id":"r","data_protocol":9}`,
		"birthless protocol one":  `{"id":"r","data_protocol":1}`,
		"payload of another type": `{"id":"r","status":7}`,
	}
	for name, doc := range documents {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := observeRunFixture(t, "r", LegacyValueFormat)
			if err := os.WriteFile(s.runJSONPath("r"), []byte(doc), filePerm); err != nil {
				t.Fatal(err)
			}
			assertObserveRefusesLikeLoad(t, s, "r")
		})
	}
	t.Run("absent", func(t *testing.T) {
		t.Parallel()
		s, _ := observeRunFixture(t, "r", LegacyValueFormat)
		assertObserveRefusesLikeLoad(t, s, "absent")
	})
	t.Run("deleted", func(t *testing.T) {
		t.Parallel()
		s, _ := observeRunFixture(t, "r", LegacyValueFormat)
		if err := s.DeleteRun(t.Context(), "r"); err != nil {
			t.Fatal(err)
		}
		assertObserveRefusesLikeLoad(t, s, "r")
	})
}

func assertObserveRefusesLikeLoad(t *testing.T, s *FilesystemRunStore, id string) {
	t.Helper()
	_, loadErr := s.LoadRun(t.Context(), id)
	if loadErr == nil {
		t.Fatal("fixture: LoadRun reads the document")
	}
	_, run, observeErr := ObserveRun(t.Context(), s, id)
	if observeErr == nil || run != nil {
		t.Fatalf("ObserveRun = (%+v, %v) where LoadRun refuses: %v", run, observeErr, loadErr)
	}
	for _, sentinel := range refusalSentinels {
		inLoad, inObserve := errors.Is(loadErr, sentinel), errors.Is(observeErr, sentinel)
		if inLoad != inObserve {
			t.Errorf("LoadRun answers %v: %v, ObserveRun: %v\n  LoadRun:    %v\n  ObserveRun: %v", sentinel, inLoad, inObserve, loadErr, observeErr)
		}
	}
}

// TestObserveRunServesNoRecordItDidNotObserve: the header cannot be observed,
// and the record is repaired before the load that answers the refusal. That
// load reads it; the door still refuses, with the observation's error.
func TestObserveRunServesNoRecordItDidNotObserve(t *testing.T) {
	t.Parallel()
	fs, _ := observeRunFixture(t, "r", LegacyValueFormat)
	valid, err := os.ReadFile(fs.runJSONPath("r"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fs.runJSONPath("r"), []byte(`{"id":}`), filePerm); err != nil {
		t.Fatal(err)
	}
	s := &interleavedStore{FilesystemRunStore: fs}
	s.afterObserve = func() {
		s.afterObserve = nil
		if err := writeFileAtomic(fs.runJSONPath("r"), valid, filePerm); err != nil {
			t.Fatal(err)
		}
	}
	bound, run, err := ObserveRun(t.Context(), s, "r")
	if len(s.loads) != 1 || s.loads[0].run == nil || s.loads[0].bound {
		t.Fatalf("fixture: the refusal's load must read the repaired record unbound, loads %+v", s.loads)
	}
	if err == nil || bound != nil || run != nil {
		t.Fatalf("ObserveRun served a record whose header it never observed: (%v, %+v, %v)", bound, run, err)
	}
}

// TestStoreReadersReadProtocolOneThroughTheDoor witnesses the pkg/store
// readers that read through ObserveRun: each reads a protocol-1 run, which a
// bare LoadRun refuses with ErrRunDataBindingRequired.
func TestStoreReadersReadProtocolOneThroughTheDoor(t *testing.T) {
	t.Parallel()
	requireIncarnation(t)
	fixture := func(t *testing.T) (*FilesystemRunStore, context.Context) {
		t.Helper()
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ctx := WithTenant(context.Background(), "team")
		if _, err := s.CreateRunWithValueFormat(ctx, RunCreateSpec{ID: "inc", WorkflowName: "wf", Format: ExactValueFormat, DataProtocol: IncarnationRunData}); err != nil {
			t.Fatal(err)
		}
		bound, run, err := ObserveRun(ctx, s, "inc")
		if err != nil {
			t.Fatal(err)
		}
		run.TenantID = "team"
		if err := s.SaveRun(bound, run); err != nil {
			t.Fatal(err)
		}
		if _, err := s.LoadRun(ctx, "inc"); !errors.Is(err, ErrRunDataBindingRequired) {
			t.Fatalf("fixture: a bare LoadRun of the protocol-1 run = %v, want ErrRunDataBindingRequired", err)
		}
		return s, ctx
	}
	t.Run("ListAliveRunsForTeam", func(t *testing.T) {
		t.Parallel()
		s, ctx := fixture(t)
		ids, err := s.ListAliveRunsForTeam(ctx, "team")
		if err != nil || !reflect.DeepEqual(ids, []string{"inc"}) {
			t.Fatalf("ListAliveRunsForTeam over a protocol-1 run = (%q, %v), want [inc]", ids, err)
		}
	})
	t.Run("ReadReceiptsForOrigin", func(t *testing.T) {
		t.Parallel()
		s, ctx := fixture(t)
		origin := UsageOrigin{Version: 1, RunID: "inc", Publication: "2026-12-01T00:00:00Z", TenantID: "team"}
		receipts, err := ReadReceiptsForOrigin(ctx, s, origin)
		if err != nil || len(receipts) != 0 {
			t.Fatalf("ReadReceiptsForOrigin over a protocol-1 run = (%+v, %v), want no receipt", receipts, err)
		}
	})
}

// TestObserveRunRefusesTheFormatIntentOfAnotherRun: a context carrying run
// a's format intent reads run b through a bare LoadRun, and the door refuses
// it with the observation's own ErrValueFormatChanged, loading nothing; a
// fresh read of b starts from WithoutRunDataBinding.
func TestObserveRunRefusesTheFormatIntentOfAnotherRun(t *testing.T) {
	t.Parallel()
	fs, a := observeRunFixture(t, "a", LegacyValueFormat)
	if _, err := fs.CreateRunWithValueFormat(t.Context(), RunCreateSpec{ID: "b", WorkflowName: "wf", Format: LegacyValueFormat}); err != nil {
		t.Fatal(err)
	}
	format, err := CaptureRunValueFormat(a)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := WithRunValueFormat(t.Context(), format)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.LoadRun(ctx, "b"); err != nil {
		t.Fatalf("fixture: a bare LoadRun of b under a's format intent = %v, want the run", err)
	}
	s := &interleavedStore{FilesystemRunStore: fs}
	bound, run, err := ObserveRun(ctx, s, "b")
	if !errors.Is(err, ErrValueFormatChanged) || bound != nil || run != nil {
		t.Fatalf("ObserveRun of b under a's format intent = (%v, %+v, %v), want ErrValueFormatChanged", bound, run, err)
	}
	if len(s.loads) != 0 {
		t.Fatalf("ObserveRun loaded b %d time(s) to answer the observation's refusal of the context: %+v", len(s.loads), s.loads)
	}
	if _, run, err := ObserveRun(WithoutRunDataBinding(ctx), s, "b"); err != nil || run == nil || run.ID != "b" {
		t.Fatalf("ObserveRun of b from WithoutRunDataBinding = (%+v, %v), want run b", run, err)
	}
}

// failedObservationStore is a filesystem store whose header observation
// fails with err; its loads are the filesystem store's own.
type failedObservationStore struct {
	*FilesystemRunStore
	err error
}

func (s *failedObservationStore) ObserveRunDataHeader(context.Context, string) (RunDataHeader, error) {
	return RunDataHeader{}, s.err
}

// TestObserveRunKeepsTheCauseOfAFailedProtocolOneObservation: the header of
// a protocol-1 run cannot be observed (permission denied). The load that
// answers the failure is unbound, so it refuses the run with
// ErrRunDataBindingRequired whatever the record holds; the door returns the
// observation's cause, with the run ID, not that refusal.
func TestObserveRunKeepsTheCauseOfAFailedProtocolOneObservation(t *testing.T) {
	t.Parallel()
	requireIncarnation(t)
	fs, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.CreateRunWithValueFormat(t.Context(), RunCreateSpec{ID: "inc", WorkflowName: "wf", Format: ExactValueFormat, DataProtocol: IncarnationRunData}); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.LoadRun(t.Context(), "inc"); !errors.Is(err, ErrRunDataBindingRequired) {
		t.Fatalf("fixture: a bare LoadRun of the protocol-1 run = %v, want ErrRunDataBindingRequired", err)
	}
	s := &failedObservationStore{FilesystemRunStore: fs, err: &os.PathError{Op: "open", Path: fs.runJSONPath("inc"), Err: os.ErrPermission}}
	_, run, err := ObserveRun(t.Context(), s, "inc")
	if run != nil || !errors.Is(err, os.ErrPermission) || errors.Is(err, ErrRunDataBindingRequired) || !strings.Contains(err.Error(), "run inc") {
		t.Fatalf("ObserveRun of a protocol-1 run whose observation is denied = (%+v, %v), want the permission error naming run inc, not ErrRunDataBindingRequired", run, err)
	}
}

// TestObserveRunRefusesARunWhoseDeletionBegan pins the door's stricter answer
// on protocol 0: the deletion marker beside a run's record, the state a
// deletion that has begun leaves, is refused with ErrRunDeleted where a bare
// LoadRun still reads the run.
func TestObserveRunRefusesARunWhoseDeletionBegan(t *testing.T) {
	t.Parallel()
	s, _ := observeRunFixture(t, "r", LegacyValueFormat)
	if err := os.WriteFile(filepath.Join(filepath.Dir(s.runJSONPath("r")), deletionMarkerName), nil, filePerm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadRun(t.Context(), "r"); err != nil {
		t.Fatalf("fixture: a bare LoadRun of a run whose deletion began = %v, want the run", err)
	}
	if _, run, err := ObserveRun(t.Context(), s, "r"); !errors.Is(err, ErrRunDeleted) || run != nil {
		t.Fatalf("ObserveRun of a run whose deletion began = (%+v, %v), want ErrRunDeleted", run, err)
	}
}
