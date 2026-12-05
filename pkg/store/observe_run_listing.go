package store

import (
	"context"
	"fmt"
)

// ListedRun is one record of a listing and the observation its read bound
// (ADR-181 D8): the run data binding of the header read before the record's
// data, the binding the data was read under. A listing reads a protocol-1 run
// under its binding and lists it with it, so no record is filed as skipped
// for its protocol. A record a listing cannot read (a corrupt document, a run
// deleted or born again mid-listing, a payload this build cannot serve) is a
// SkippedRun carrying its refusal, never a silent drop.
type ListedRun struct {
	// Run is the record, in the listing projection (SourceOmitted set).
	Run     *Run
	binding RunDataBinding
}

// Binding returns the observation the record was read under.
func (l ListedRun) Binding() RunDataBinding { return l.binding }

// Bind returns ctx bound to the record's observation and its format: the
// context a listing's delayed reads of this run (an event scan, a log) are
// made under, so they reach the incarnation the record was read from or are
// refused with ErrRunDataIdentityChanged. The binding and the format intent
// ctx carries are dropped first (WithoutRunDataBinding): a listing lists
// other runs than the one its caller may be bound to, such as the run whose
// own tool lists the store. A ListedRun no observation built (the zero value)
// is refused with ErrRunDataBindingRequired.
func (l ListedRun) Bind(ctx context.Context) (context.Context, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrRunDataBindingRequired)
	}
	return bindRunData(WithoutRunDataBinding(ctx), l.binding)
}

// ObserveListedRun is a listing's read of one record, id by id: ObserveRun
// with opts (ListingProjection where the listing reads no recorded source),
// returning the record with the observation it was read under.
//
// The read is made from ctx without the binding and the format intent it
// carries (WithoutRunDataBinding), its tenant, identity and deadline kept: a
// listing lists other runs than the one its caller may be bound to, and a run
// listing the store from inside its own execution (its invocation context
// carries its format) lists every run, never only itself.
//
// A store with a listing observation (runListingHeaderObserver) observes the
// header through it. The filesystem store reads run.json once for the header
// without taking the run's write lock, so a listing never waits on a writer
// holding it, never fails on a store this process cannot write, and creates
// no lock file; the load that follows compares the header it reads with the
// observed one, as ObserveRun's does.
func ObserveListedRun(ctx context.Context, s RunStore, id string, opts ...ObserveRunOption) (ListedRun, error) {
	if ctx == nil {
		return ListedRun{}, fmt.Errorf("%w: nil context", ErrRunDataBindingRequired)
	}
	all := make([]ObserveRunOption, 0, len(opts)+1)
	all = append(all, opts...)
	all = append(all, listedRecordObservation())
	bound, run, err := ObserveRun(WithoutRunDataBinding(ctx), s, id, all...)
	if err != nil {
		return ListedRun{}, err
	}
	binding, ok := RunDataBindingFrom(bound)
	if !ok {
		return ListedRun{}, fmt.Errorf("%w: run %s was read without the observation of its header", ErrRunDataBindingRequired, id)
	}
	return ListedRun{Run: run, binding: binding}, nil
}

// RunWindowObservingStore is an optional interface a store implements to
// answer a listing window (RunWindow) in ONE read, ordered (CreatedAt
// descending, ID descending), instead of the caller listing every id and
// observing each, and to read each record of that window under its own
// observation (ObserveListedRecord).
//
// Records are the listing projection: no recorded workflow source,
// SourceOmitted set. The tenant scope of ctx applies as it does to every other
// read. A deleted run is never returned. A document ObserveRun refuses (an
// unknown schema version, one that does not decode, a payload this build
// cannot serve) is a SkippedRun carrying the refusal ObserveRun answers for
// it; a protocol-1 run is a record.
//
// Callers MUST nil-check via AsRunWindowObservingStore and read a store that
// does not implement it id by id, through ObserveListedRun with
// ListingProjection.
type RunWindowObservingStore interface {
	ObserveRunWindow(ctx context.Context, w RunWindow) ([]ListedRun, []SkippedRun, error)
}

// AsRunWindowObservingStore returns s as RunWindowObservingStore, or nil when
// the backend has no indexed listing.
func AsRunWindowObservingStore(s RunStore) RunWindowObservingStore {
	return capability[RunWindowObservingStore](s)
}

// ObserveListedRecord reads one record of a listing with the discipline
// ObserveRun gives a fresh read (loadUnderHeader): observe returns the
// record's header, which is validated (ValidateRunDataObservation), captured
// as the run data binding and bound with its format, and only then does read
// load the record's data, under that bound context; the run read returns is
// compared with the header once more. A window reads each document it matched
// through it, observe parsing the document's header and read decoding the
// same document, so the header and the data are one incarnation's and a
// protocol-1 run is read under its binding.
//
// The record is read from ctx without the binding and the format intent it
// carries (WithoutRunDataBinding), as ObserveListedRun reads it: observe and
// read receive that context, and the binding read is handed is built on it.
//
// A header observe cannot return, or one that does not validate, is refused
// as ObserveRun refuses it (unboundRecordRefusal): read runs once under that
// context, unbound, only to name the refusal a bare read gives the same
// record, and what it reads serves no reader.
func ObserveListedRecord(ctx context.Context, id string, observe func(context.Context) (RunDataHeader, error), read func(context.Context) (*Run, error)) (ListedRun, error) {
	if ctx == nil {
		return ListedRun{}, fmt.Errorf("%w: nil context", ErrRunDataBindingRequired)
	}
	if err := ctx.Err(); err != nil {
		return ListedRun{}, err
	}
	if id == "" {
		return ListedRun{}, fmt.Errorf("%w: empty run ID", ErrInvalidRunDataIdentity)
	}
	ctx = WithoutRunDataBinding(ctx)
	header, err := observe(ctx)
	if err == nil {
		header, err = ValidateRunDataObservation(ctx, id, header)
	}
	if err != nil {
		return ListedRun{}, unboundRecordRefusal(ctx, id, err, read)
	}
	_, binding, run, err := loadUnderHeader(ctx, header, read)
	if err != nil {
		return ListedRun{}, err
	}
	return ListedRun{Run: run, binding: binding}, nil
}
