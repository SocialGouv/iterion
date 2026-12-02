package store

import (
	"context"
	"errors"
	"fmt"
)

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
func ObserveRun(ctx context.Context, s RunStore, id string) (context.Context, *Run, error) {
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
	header, err := ObserveRunDataHeader(ctx, s, id)
	if err != nil {
		return nil, nil, unobservedRunRefusal(ctx, s, id, err)
	}
	binding, err := CaptureRunDataBinding(header)
	if err != nil {
		return nil, nil, err
	}
	bound, err := WithRunDataBinding(ctx, binding)
	if err != nil {
		return nil, nil, err
	}
	// WithRunDataBinding compared a format ctx already carries with the
	// header; this adds the format intent when ctx carries none.
	bound, err = WithRunValueFormat(bound, RunValueFormat{RunID: id, Format: header.Format})
	if err != nil {
		return nil, nil, err
	}
	run, err := s.LoadRun(bound, id)
	if err != nil {
		return nil, nil, err
	}
	if err := bound.Err(); err != nil {
		return nil, nil, err
	}
	if err := checkObservedRun(header, run); err != nil {
		return nil, nil, err
	}
	return bound, run, nil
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

// unobservedRunRefusal answers a header observation that failed. Absence,
// deletion, a changed identity, the format intent of another run, a missing
// capability and a context error are the observation's own verdict, in the
// classes LoadRun gives them. Any other failure (a record whose header does
// not parse, a transient read error) is answered with LoadRun's refusal of
// the same record, so the door reports what a bare load reports:
// ErrRunMetadataUndecodable on a document the load cannot decode, a parser's
// own sentinel, the same wrapping. That load is unbound, and an unbound load
// refuses a protocol-1 run with ErrRunDataBindingRequired whatever its record
// holds: that refusal says nothing of the record, and the observation's error
// is returned instead. The load serves no reader: when it reads a run, the
// record changed after the observation, and the observation's error stands.
func unobservedRunRefusal(ctx context.Context, s RunStore, id string, observeErr error) error {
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
	_, loadErr := s.LoadRun(ctx, id)
	switch {
	case loadErr == nil:
		return fmt.Errorf("store: run %s: its header could not be observed, and the record a load read afterwards is not served: %w", id, observeErr)
	case errors.Is(loadErr, ErrRunDataBindingRequired):
		return fmt.Errorf("store: run %s: its header could not be observed: %w", id, observeErr)
	}
	return loadErr
}
