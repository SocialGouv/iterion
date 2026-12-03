package store

import (
	"context"
	"fmt"
	"time"
)

// RunInvocationPreparation makes birth versus existing pickup explicit. A
// missing existing run and a duplicate birth are errors, never interchangeable.
type RunInvocationPreparation interface{ runInvocationPreparation() }
type ExistingRunInvocation struct{ ID string }

func (ExistingRunInvocation) runInvocationPreparation() {}

// NewLegacyRunInvocation prepares the historical launch format only. Exact
// births need the complete transactional launch preimage, not this local port.
// A store whose birth policy births exact refuses it (ResolveBirth).
type NewLegacyRunInvocation struct{ Spec RunCreateSpec }

func (NewLegacyRunInvocation) runInvocationPreparation() {}

// NewRunInvocation prepares a birth whose binding the store mints (ADR-181
// D2, D4). The store reads BirthPolicyOf inside the birth and births legacy,
// or Exact × Incarnation where the policy says so; a child shares its
// parent's full binding. The caller sets neither Spec.Format nor
// Spec.DataProtocol. A child's ctx carries the binding of the parent Spec
// names: its format, and its data binding when it holds one (an incarnation
// parent needs it). A root birth's ctx carries no binding. The prepared
// context carries the child's full binding.
type NewRunInvocation struct{ Spec RunCreateSpec }

func (NewRunInvocation) runInvocationPreparation() {}

// PreparedRunInvocation belongs to one caller. OwnedBirth records only a
// successful exclusive create by that caller; it grants no execution authority.
// Context must be carried through the builder and Engine.Run/Resume unchanged
// except for additive context values. Reloads compare its original binding.
type PreparedRunInvocation struct {
	Context       context.Context
	Run           *Run
	OwnedBirth    bool
	birthIdentity string
	birthID       string
	birthFormat   ValueFormat
	birthEpoch    string
	birthVersion  int64
	birthStatus   RunStatus
	birthQueuedAt *time.Time
}

func PrepareRunInvocation(ctx context.Context, runs RunStore, preparation RunInvocationPreparation) (PreparedRunInvocation, error) {
	switch p := preparation.(type) {
	case ExistingRunInvocation:
		bound, r, err := LoadRunWithValueFormat(ctx, runs, p.ID)
		if err != nil {
			return PreparedRunInvocation{}, err
		}
		return PreparedRunInvocation{Context: bound, Run: r}, nil
	case ReservedRunInvocation:
		return prepareReservedRunInvocation(ctx, p)
	case NewRunInvocation:
		return prepareNewRunInvocation(ctx, runs, p)
	case NewLegacyRunInvocation:
		spec, err := p.Spec.Normalize(ctx)
		if err != nil {
			return PreparedRunInvocation{}, err
		}
		if err := CheckLegacyRunInvocationFormat(spec.Format); err != nil {
			return PreparedRunInvocation{}, err
		}
		original, err := WithRunValueFormat(ctx, RunValueFormat{RunID: spec.ID, Format: spec.Format})
		if err != nil {
			return PreparedRunInvocation{}, err
		}
		r, err := CreateRunWithValueFormat(original, runs, spec)
		if err != nil {
			return PreparedRunInvocation{}, err
		}
		if r == nil || r.ID != spec.ID {
			return PreparedRunInvocation{}, fmt.Errorf("%w: created run differs from %q", ErrValueFormatChanged, spec.ID)
		}
		// The declaration was captured before birth, not from a later read.
		// Verify the creator's response even if cancellation just arrived.
		actual, err := CaptureRunValueFormat(r)
		if err != nil {
			return PreparedRunInvocation{}, err
		}
		if actual.Format != spec.Format {
			return PreparedRunInvocation{}, fmt.Errorf("%w: creator returned a different format", ErrValueFormatChanged)
		}
		return ownedBirth(original, r, spec.Format), original.Err()

	default:
		return PreparedRunInvocation{}, fmt.Errorf("%w: missing invocation preparation", ErrInvalidValueFormat)
	}
}

// ownedBirth is the prepared invocation of a birth this caller created: the
// receipt r, its original format and the context bound to it.
func ownedBirth(ctx context.Context, r *Run, format ValueFormat) PreparedRunInvocation {
	result := PreparedRunInvocation{Context: ctx, Run: r, OwnedBirth: true, birthIdentity: r.BirthID, birthID: r.ID, birthFormat: format, birthEpoch: r.ExecutionEpoch, birthVersion: r.CASVersion, birthStatus: r.Status}
	if r.QueuedAt != nil {
		copy := *r.QueuedAt
		result.birthQueuedAt = &copy
	}
	return result
}

// prepareNewRunInvocation reads the parent's binding from ctx, leaves the
// child's binding to the store and binds the prepared context to the
// store's receipt: its format and its data header, birth identity included.
func prepareNewRunInvocation(ctx context.Context, runs RunStore, p NewRunInvocation) (PreparedRunInvocation, error) {
	if ctx == nil {
		return PreparedRunInvocation{}, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	spec := p.Spec
	if spec.Format != 0 || spec.DataProtocol != HistoricalRunData {
		return PreparedRunInvocation{}, fmt.Errorf("%w: run %s sets format %d × protocol %d; the store mints a NewRunInvocation's binding", ErrInvalidValueFormat, spec.ID, spec.Format, spec.DataProtocol)
	}
	spec.storeBinding = true
	format, formatBound := ctx.Value(runValueFormatKey{}).(RunValueFormat)
	data, dataBound := RunDataBindingFrom(ctx)
	if spec.ParentRunID != "" {
		if err := RequireRunValueFormat(ctx, spec.ParentRunID); err != nil {
			return PreparedRunInvocation{}, fmt.Errorf("child run %s inherits the binding of parent %s from its context: %w", spec.ID, spec.ParentRunID, err)
		}
		spec.parentFormat = format
		if dataBound {
			if data.header.RunID != spec.ParentRunID {
				return PreparedRunInvocation{}, fmt.Errorf("%w: child run %s carries the data binding of run %s, not of its parent %s", ErrRunDataIdentityChanged, spec.ID, data.header.RunID, spec.ParentRunID)
			}
			spec.parentData = data
		}
	} else if formatBound || dataBound {
		boundTo := format.RunID
		if !formatBound {
			boundTo = data.header.RunID
		}
		return PreparedRunInvocation{}, fmt.Errorf("%w: root run %s has its binding minted by the store, and its context is already bound to run %q", ErrValueFormatChanged, spec.ID, boundTo)
	}
	birth := WithoutRunDataBinding(ctx)
	r, err := CreateRunWithValueFormat(birth, runs, spec)
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	if r == nil || r.ID != spec.ID || r.ParentRunID != spec.ParentRunID {
		return PreparedRunInvocation{}, fmt.Errorf("%w: created run differs from %q", ErrValueFormatChanged, spec.ID)
	}
	binding, err := CaptureRunDataBinding(RunDataHeader{RunID: r.ID, Format: ValueFormat(r.FormatVersion), Protocol: r.DataProtocol, BirthID: r.BirthID})
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	bound, err := WithRunValueFormat(birth, RunValueFormat{RunID: r.ID, Format: binding.header.Format})
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	if bound, err = WithRunDataBinding(bound, binding); err != nil {
		return PreparedRunInvocation{}, err
	}
	return ownedBirth(bound, r, binding.header.Format), birth.Err()
}

// RequireRunValueFormat distinguishes a captured legacy invocation from an
// unbound legacy API caller. It validates intention only, never existence or
// execution authority; the caller must still load and compare the durable run.
func RequireRunValueFormat(ctx context.Context, id string) error {
	if _, err := ValueFormatForWrite(ctx, id); err != nil {
		return err
	}
	if _, bound := ctx.Value(runValueFormatKey{}).(RunValueFormat); !bound {
		return fmt.Errorf("%w: invocation has no original format binding", ErrValueFormatCapability)
	}
	return nil
}

// OriginalBirth is the immutable successful-create observation, not a grant.
// Editing Run or public OwnedBirth cannot manufacture or change this snapshot.
func (p PreparedRunInvocation) OriginalBirth() (RunValueFormat, RunExecutionExpectation, bool) {
	if !p.OwnedBirth || p.birthID == "" || p.birthEpoch == "" {
		return RunValueFormat{}, RunExecutionExpectation{}, false
	}
	expected := RunExecutionExpectation{Version: p.birthVersion, Epoch: p.birthEpoch, Status: p.birthStatus}
	if p.birthQueuedAt != nil {
		copy := *p.birthQueuedAt
		expected.QueuedAt = &copy
	}
	return RunValueFormat{RunID: p.birthID, Format: p.birthFormat}, expected, true
}

// CheckLegacyRunInvocationFormat checks only the format supported by the
// NewLegacyRunInvocation mode. It grants no authority and performs no store IO.
// Callers may use it before publishing a child relationship; preparation keeps
// the same policy after normalizing the complete birth specification.
func CheckLegacyRunInvocationFormat(format ValueFormat) error {
	normalized, err := NormalizeValueFormat(int(format))
	if err != nil {
		return err
	}
	if normalized != LegacyValueFormat {
		return fmt.Errorf("%w: exact invocation birth is not connected", ErrValueFormatCapability)
	}
	return nil
}

// OriginalBirthID retains the immutable store-owned incarnation from the
// original create receipt, independently of the mutable public Run snapshot.
// Historical creators without a BirthID cannot supply a strong child reference.
func (p PreparedRunInvocation) OriginalBirthID() (string, bool) {
	_, _, owned := p.OriginalBirth()
	return p.birthIdentity, owned && p.birthIdentity != ""
}
