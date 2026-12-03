package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// BirthPolicy is what one store births now (ADR-181 D2). BirthPolicyOf
// decides it inside each birth's own lock or transaction, never when a handle
// is constructed (New, Open, mongo.New) or held open. The zero value is
// LegacyBirths.
type BirthPolicy int

const (
	// LegacyBirths births the historical binding: format 1 × protocol 0.
	LegacyBirths BirthPolicy = iota
	// ExactBirths births Exact × Incarnation: format 2 × protocol 1. No policy
	// births format 2 × protocol 0.
	ExactBirths
)

// Binding returns the value format and the data protocol p births.
func (p BirthPolicy) Binding() (ValueFormat, RunDataProtocol) {
	if p == ExactBirths {
		return ExactValueFormat, IncarnationRunData
	}
	return LegacyValueFormat, HistoricalRunData
}

func (p BirthPolicy) String() string {
	switch p {
	case LegacyBirths:
		return "legacy"
	case ExactBirths:
		return "exact"
	}
	return fmt.Sprintf("BirthPolicy(%d)", int(p))
}

// ExactBirthsLedgerState is the state of the exact-births step in a store's
// migration ledger. Its zero value is ExactBirthsAbsent.
type ExactBirthsLedgerState int

const (
	ExactBirthsAbsent ExactBirthsLedgerState = iota
	ExactBirthsCensused
	ExactBirthsApplying
	ExactBirthsApplied
)

func (s ExactBirthsLedgerState) String() string {
	switch s {
	case ExactBirthsAbsent:
		return "absent"
	case ExactBirthsCensused:
		return "censused"
	case ExactBirthsApplying:
		return "applying"
	case ExactBirthsApplied:
		return "applied"
	}
	return fmt.Sprintf("ExactBirthsLedgerState(%d)", int(s))
}

// ErrBirthRefused is the typed refusal of the creation boundary: the birth
// policy, the ledger state it read or a child's binding forbids this birth.
// Nothing was written.
var ErrBirthRefused = errors.New("store: the birth policy refuses this birth")

// BirthPolicyStore is a store BirthPolicyOf judges. AtomicExactBirth is its
// platform capability: whether it publishes an Exact birth atomically. A
// store without the interface births legacy.
type BirthPolicyStore interface {
	AtomicExactBirth() bool
}

// BirthPolicyOf is token ∧ ledger state ∧ platform capability (ADR-181 D2).
// The token is store.ExactBirthsToken, from CapabilityTokens (no build of
// this tree advertises it) or from the test grant of the iterion_exact build
// (storetest.GrantExactBirths). Call it inside the birth's lock or
// transaction, with that transaction's context: its answer covers that birth
// only.
//
//	ledger state         policy
//	absent               legacy (the genesis row is the exact-births step's, P15a)
//	censused, applying   refused
//	applied              exact with the token and the platform, refused otherwise
//	any other            refused
func BirthPolicyOf(ctx context.Context, s RunStore) (BirthPolicy, error) {
	if ctx == nil {
		return LegacyBirths, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if err := ctx.Err(); err != nil {
		return LegacyBirths, err
	}
	src := capability[BirthPolicyStore](s)
	if src == nil {
		return LegacyBirths, nil
	}
	state, err := exactBirthsLedger(ctx, src)
	if err != nil {
		return LegacyBirths, fmt.Errorf("%w: the exact-births ledger is unreadable: %w", ErrBirthRefused, err)
	}
	return birthPolicyFor(exactBirthsTokenHeld(), state, src.AtomicExactBirth())
}

// birthPolicyFor is BirthPolicyOf's decision over its three inputs.
func birthPolicyFor(token bool, state ExactBirthsLedgerState, platform bool) (BirthPolicy, error) {
	switch state {
	case ExactBirthsAbsent:
		return LegacyBirths, nil
	case ExactBirthsCensused, ExactBirthsApplying:
		return LegacyBirths, fmt.Errorf("%w: the store's exact-births step is %s; births wait for its apply or its abort (iterion migrate epoch)", ErrBirthRefused, state)
	case ExactBirthsApplied:
		if !token {
			return LegacyBirths, fmt.Errorf("%w: the store's exact-births step is applied and this binary does not carry %s", ErrBirthRefused, ExactBirthsToken)
		}
		if !platform {
			return LegacyBirths, fmt.Errorf("%w: the store's exact-births step is applied and this platform cannot publish an exact birth atomically", ErrBirthRefused)
		}
		return ExactBirths, nil
	}
	return LegacyBirths, fmt.Errorf("%w: unknown exact-births ledger state %s", ErrBirthRefused, state)
}

// exactBirthsTokenHeld reports whether this binary holds exact-births/1: it
// advertises the token, or a test of the iterion_exact build holds the grant.
func exactBirthsTokenHeld() bool {
	return slices.Contains(CapabilityTokens(), ExactBirthsToken) || exactBirthsGranted()
}

// exactBirthsLedger reads src's exact-births ledger state. No store records
// the step yet: its rows and the genesis belong to the exact-births step
// (ADR-181 P15, P15a). Every store reads absent, except where a test of the
// iterion_exact build sets a state on the handle (SetExactBirthsLedgerInTest).
func exactBirthsLedger(ctx context.Context, src BirthPolicyStore) (ExactBirthsLedgerState, error) {
	if err := ctx.Err(); err != nil {
		return ExactBirthsAbsent, err
	}
	return exactBirthsLedgerStub(src), nil
}

// RequireLegacyBirth is the creation boundary of a whole-document birth, the
// create branch of SaveRun and SaveParkedLaunchRun: it reads BirthPolicyOf
// inside the write's lock, or right before its insert-only upsert, and
// refuses unless the store births legacy. A store that births exact births
// through the creation port only.
func RequireLegacyBirth(ctx context.Context, s RunStore) error {
	policy, err := BirthPolicyOf(ctx, s)
	if err != nil {
		return err
	}
	if policy != LegacyBirths {
		return fmt.Errorf("%w: a whole-document save births legacy, and this store births %s", ErrBirthRefused, policy)
	}
	return nil
}

// ResolveBirth is the creation boundary every spec birth crosses (ADR-181
// D2, D4, D5a): inside the FS store lock or the Mongo creation transaction,
// and for a reserved FS Publish under its per-ID reservation, before it takes
// the store lock. It reads BirthPolicyOf there, loads the parent spec names
// and returns spec with the binding the store mints, and the parent it read.
//
// A NewRunInvocation spec leaves the binding to the store: the policy's, and
// a child shares its parent's full binding (format, protocol and the parent
// incarnation its port observed) or is refused. An explicit binding (the
// legacy creators, NewLegacyRunInvocation, the value-format qualification
// suites) is honoured while the store births legacy. Once it births exact,
// only Exact × Incarnation is born, and a child shares its parent's binding.
func ResolveBirth(ctx context.Context, s RunStore, spec RunCreateSpec) (RunCreateSpec, *Run, error) {
	policy, err := BirthPolicyOf(ctx, s)
	if err != nil {
		return spec, nil, err
	}
	format, protocol := policy.Binding()
	explicit := !spec.storeBinding
	if explicit && policy != LegacyBirths && (spec.Format != format || spec.DataProtocol != protocol) {
		return spec, nil, fmt.Errorf("%w: run %s requests format %d × protocol %d, and this store births format %d × protocol %d only", ErrBirthRefused, spec.ID, spec.Format, spec.DataProtocol, format, protocol)
	}
	var parent *Run
	if spec.ParentRunID != "" {
		if parent, err = loadBirthParent(ctx, s, spec); err != nil {
			return spec, nil, err
		}
	}
	if explicit && policy == LegacyBirths {
		return spec, parent, nil
	}
	if parent != nil {
		pf, pp, err := inheritedBinding(parent)
		if err != nil {
			return spec, nil, err
		}
		if pf != format || pp != protocol {
			return spec, nil, fmt.Errorf("%w: child run %s shares the binding of parent %s (format %d × protocol %d), and this store births format %d × protocol %d", ErrBirthRefused, spec.ID, parent.ID, pf, pp, format, protocol)
		}
		format, protocol = pf, pp
	}
	// The binding the store mints must be storage this build admits.
	if err = RequireRunDataStorage(protocol); err != nil {
		return spec, nil, err
	}
	spec.Format, spec.DataProtocol = format, protocol
	return spec, parent, nil
}

// inheritedBinding is the binding a child shares with parent (ADR-181 D4):
// its value format and its data protocol, never the format alone.
func inheritedBinding(parent *Run) (ValueFormat, RunDataProtocol, error) {
	format, err := NormalizeValueFormat(parent.FormatVersion)
	if err != nil {
		return 0, 0, err
	}
	return format, parent.DataProtocol, nil
}

// loadBirthParent reads the parent spec names. A NewRunInvocation child reads
// it under the parent's binding its port captured: the durable format must be
// the one the port observed, and a data binding compares the header, birth
// identity included, so a successor under the same ID is refused. An explicit
// spec reads it under ctx, as the legacy creators always have.
func loadBirthParent(ctx context.Context, s RunStore, spec RunCreateSpec) (*Run, error) {
	read := ctx
	if spec.storeBinding {
		var err error
		if read, err = WithRunValueFormat(WithoutRunDataBinding(ctx), spec.parentFormat); err != nil {
			return nil, err
		}
		if spec.parentData.observed {
			if read, err = WithRunDataBinding(read, spec.parentData); err != nil {
				return nil, err
			}
		}
	}
	parent, err := s.LoadRun(read, spec.ParentRunID)
	if err == nil && (parent == nil || parent.ID != spec.ParentRunID) {
		err = fmt.Errorf("%w: loaded parent differs from %q", ErrValueFormatChanged, spec.ParentRunID)
	}
	if err == nil && spec.storeBinding {
		_, err = CheckRunValueFormat(read, spec.ParentRunID, parent.FormatVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: child run %s names parent %q: %w", ErrChildParentUnreadable, spec.ID, spec.ParentRunID, err)
	}
	return parent, nil
}
