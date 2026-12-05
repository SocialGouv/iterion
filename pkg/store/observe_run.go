package store

import (
	"context"
	"errors"
	"fmt"
)

// ObserveRunOption selects the load ObserveRun makes under the binding it
// observed.
type ObserveRunOption func(*observeRunLoad)

// observeRunLoad is what the options of one ObserveRun call select.
type observeRunLoad struct {
	listing bool
	// listedRecord observes the header through the store's listing
	// observation (runListingHeaderObserver) where it has one: set by
	// ObserveListedRun only.
	listedRecord bool
}

// ListingProjection makes ObserveRun load the run's listing projection
// (RunListingStore.LoadRunForListing): the record without its recorded
// workflow source, SourceOmitted set. A store that cannot project is read
// whole, as every listing reads it. A listing reads each record it lists
// through ObserveListedRun, with this option where it reads no recorded
// source, or through a window that observes its records
// (RunWindowObservingStore), never through a bare LoadRunForListing.
func ListingProjection() ObserveRunOption {
	return func(l *observeRunLoad) { l.listing = true }
}

// listedRecordObservation is the option ObserveListedRun reads through.
func listedRecordObservation() ObserveRunOption {
	return func(l *observeRunLoad) { l.listedRecord = true }
}

// runListingHeaderObserver is the header observation a store makes for a
// listing's read of one record (ObserveListedRun), where it differs from
// ObserveRunDataHeader: on the filesystem store, without the run's write
// lock (FilesystemRunStore.observeRunListingHeader).
type runListingHeaderObserver interface {
	observeRunListingHeader(ctx context.Context, id string) (RunDataHeader, error)
}

// ObserveRun is the one door for a fresh read of a run (ADR-181 D8). It
// observes the run's data header (ObserveRunDataHeader), captures it as the
// run data binding, binds that binding and the header's value format to ctx,
// and only then loads the run under the bound context. A reader therefore
// never pairs the header of one incarnation with the data of another:
//   - the store's load compares the durable header with the observed one, so
//     a run born again under the same ID between the observation and the
//     load is refused with ErrRunDataIdentityChanged, and the successor's
//     record never reaches the reader;
//   - the run the load returns is compared with the observed header once
//     more, so a store whose load drops the binding cannot hand a successor
//     back either.
//
// The load is LoadRun, or the listing projection under ListingProjection:
// the same binding, the same comparison. A listing reads each record through
// ObserveListedRun, which calls this door from a context without the
// caller's binding and observes the header through the store's listing
// observation where it has one (runListingHeaderObserver).
//
// The returned context carries the binding and the format: the reader's
// delayed operations on this run (events, logs, artifacts, a save) are made
// under it and compare the incarnation they reach with the observed one. A
// binding or a format ctx already carries is compared, never replaced, so
// ctx bound to another run is refused: a fresh read of another run starts
// from a context without that binding (WithoutRunDataBinding).
//
// On a protocol-0 run, under a context that carries neither the binding nor
// the format intent of another run, ObserveRun returns the run LoadRun
// returns, with one stricter answer on the filesystem store: a run whose
// deletion marker sits beside its record (a deletion begun, not finished) is
// refused with ErrRunDeleted, where LoadRun still reads it. A protocol-1 run
// is read only through a bound load: a bare LoadRun refuses it with
// ErrRunDataBindingRequired, and a build without the iterion_exact tag
// refuses its payload with ErrRunDataCapability either way.
//
// The store must observe headers (RunDataHeaderStore, found through
// Unwrap): a store that cannot is refused with ErrRunDataCapability, and no
// unbound load stands in for the observation. A record ObserveRun cannot read
// is refused in the classes LoadRun gives it (unobservedRunRefusal).
//
// internal/ciguard's bare-run-read census (TestBareRunReadsAreOnTheCensus)
// refuses a LoadRun, or a sibling read that binds nothing, outside its
// committed list: a new fresh read goes through this door.
func ObserveRun(ctx context.Context, s RunStore, id string, opts ...ObserveRunOption) (context.Context, *Run, error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("%w: nil context", ErrRunDataBindingRequired)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if s == nil {
		return nil, nil, fmt.Errorf("%w: nil run store", ErrRunDataCapability)
	}
	if id == "" {
		return nil, nil, fmt.Errorf("%w: empty run ID", ErrInvalidRunDataIdentity)
	}
	var selected observeRunLoad
	for _, opt := range opts {
		opt(&selected)
	}
	load := s.LoadRun
	if selected.listing {
		if lister := AsRunListingStore(s); lister != nil {
			load = lister.LoadRunForListing
		}
	}
	observe := func() (RunDataHeader, error) { return ObserveRunDataHeader(ctx, s, id) }
	if selected.listedRecord {
		if lister := capability[runListingHeaderObserver](s); lister != nil {
			observe = func() (RunDataHeader, error) {
				h, err := lister.observeRunListingHeader(ctx, id)
				if err != nil {
					return RunDataHeader{}, err
				}
				return ValidateRunDataObservation(ctx, id, h)
			}
		}
	}
	header, err := observe()
	if err != nil {
		return nil, nil, unobservedRunRefusal(ctx, s, id, err)
	}
	bound, _, run, err := loadUnderHeader(ctx, header, func(bound context.Context) (*Run, error) {
		return load(bound, id)
	})
	if err != nil {
		return nil, nil, err
	}
	return bound, run, nil
}

// loadUnderHeader is the door's discipline once a header is observed: it
// captures the header as the run data binding, binds the binding and the
// header's format to ctx (bindRunData), loads the run under that bound
// context, and compares the loaded run with the header once more
// (checkObservedRun). ObserveRun and a listed record (ObserveListedRecord)
// both read through it.
func loadUnderHeader(ctx context.Context, header RunDataHeader, load func(context.Context) (*Run, error)) (context.Context, RunDataBinding, *Run, error) {
	binding, err := CaptureRunDataBinding(header)
	if err != nil {
		return nil, RunDataBinding{}, nil, err
	}
	bound, err := bindRunData(ctx, binding)
	if err != nil {
		return nil, RunDataBinding{}, nil, err
	}
	run, err := load(bound)
	if err != nil {
		return nil, RunDataBinding{}, nil, err
	}
	if err := bound.Err(); err != nil {
		return nil, RunDataBinding{}, nil, err
	}
	if err := checkObservedRun(header, run); err != nil {
		return nil, RunDataBinding{}, nil, err
	}
	return bound, binding, run, nil
}

// bindRunData binds binding and the format of its header to ctx.
// WithRunDataBinding compares a binding and a format ctx already carries
// with the header; WithRunValueFormat then adds the format intent when ctx
// carries none.
func bindRunData(ctx context.Context, binding RunDataBinding) (context.Context, error) {
	bound, err := WithRunDataBinding(ctx, binding)
	if err != nil {
		return nil, err
	}
	header := binding.Header()
	return WithRunValueFormat(bound, RunValueFormat{RunID: header.RunID, Format: header.Format})
}

// checkObservedRun compares the header of the run a load returned with the
// header observed before it.
func checkObservedRun(observed RunDataHeader, run *Run) error {
	if run == nil {
		return fmt.Errorf("%w: the store returned no run for %s", ErrRunDataIdentityChanged, observed.RunID)
	}
	loaded, err := (RunDataHeader{RunID: run.ID, Format: ValueFormat(run.FormatVersion), Protocol: run.DataProtocol, BirthID: run.BirthID}).validate()
	if err != nil {
		return fmt.Errorf("%w: loaded run %s: %w", ErrRunDataIdentityChanged, observed.RunID, err)
	}
	if loaded != observed {
		return fmt.Errorf("%w: run %s loaded another incarnation than the one its header observed", ErrRunDataIdentityChanged, observed.RunID)
	}
	return nil
}

// unobservedRunRefusal answers a header observation that failed, with
// LoadRun as the unbound read of the same record (unboundRecordRefusal).
func unobservedRunRefusal(ctx context.Context, s RunStore, id string, observeErr error) error {
	return unboundRecordRefusal(ctx, id, observeErr, func(ctx context.Context) (*Run, error) {
		return s.LoadRun(ctx, id)
	})
}

// unboundRecordRefusal answers a header that could not be observed. Absence,
// deletion, a changed identity, the format intent of another run, a missing
// capability and a context error are the observation's own verdict, in the
// classes LoadRun gives them. Any other failure (a record whose header does
// not parse, a transient read error) is answered with the refusal the
// unbound read of the same record (load) gives, so the door reports what a
// bare read reports: ErrRunMetadataUndecodable on a document the load cannot
// decode, a parser's own sentinel, the same wrapping. An unbound read refuses
// a protocol-1 run with ErrRunDataBindingRequired whatever its record holds:
// that refusal says nothing of the record, and the observation's error is
// returned instead. The unbound read serves no reader: when it reads a run,
// the record its header was not observed for stays refused, with the
// observation's error.
func unboundRecordRefusal(ctx context.Context, id string, observeErr error, load func(context.Context) (*Run, error)) error {
	if ctx.Err() != nil ||
		errors.Is(observeErr, context.Canceled) ||
		errors.Is(observeErr, context.DeadlineExceeded) ||
		errors.Is(observeErr, ErrRunNotFound) ||
		errors.Is(observeErr, ErrRunDeleted) ||
		errors.Is(observeErr, ErrRunDataIdentityChanged) ||
		errors.Is(observeErr, ErrValueFormatChanged) ||
		errors.Is(observeErr, ErrRunDataCapability) {
		return observeErr
	}
	_, loadErr := load(ctx)
	switch {
	case loadErr == nil:
		return fmt.Errorf("store: run %s: its header could not be observed, and the record a load read afterwards is not served: %w", id, observeErr)
	case errors.Is(loadErr, ErrRunDataBindingRequired):
		return fmt.Errorf("store: run %s: its header could not be observed: %w", id, observeErr)
	}
	return loadErr
}
