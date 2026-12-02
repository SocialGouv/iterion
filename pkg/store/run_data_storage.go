package store

import (
	"context"
	"errors"
	"fmt"
)

// ExactBirthsToken is the versioned capability the ledger, the census and the
// boot floor compare (ADR-181 D1). A binary satisfies a store where the
// exact-births step is applied only when CapabilityTokens lists this token.
// The flip mints it; no build of this tree does, the iterion_exact
// qualification build included.
const ExactBirthsToken = "exact-births/1"

// CapabilityTokens returns the versioned capability tokens this binary
// advertises. Every build of this tree advertises none.
func CapabilityTokens() []string {
	return nil
}

// ExactQualificationBuild reports whether this binary was compiled with the
// iterion_exact tag, under which RequireRunDataStorage admits protocol 1 for
// the qualification lane. It grants no birth and carries no token.
func ExactQualificationBuild() bool {
	return exactQualificationBuild
}

// RequireRunDataStorage refuses protocols whose complete payload capability
// is not installed. Header observation deliberately does not call this guard.
// A model field or a parsed header alone is never storage capability.
// Protocol 1 is installed only in an iterion_exact build.
func RequireRunDataStorage(protocol RunDataProtocol) error {
	switch protocol {
	case HistoricalRunData:
		return nil
	case IncarnationRunData:
		if exactQualificationBuild {
			return nil
		}
		return ErrRunDataCapability
	default:
		return fmt.Errorf("%w: %d", ErrUnsupportedRunDataProtocol, protocol)
	}
}

// ErrIncarnationDormant marks the protocol-1 refusal of a build compiled
// without iterion_exact: the incarnation qualification cannot run in it.
var ErrIncarnationDormant = errors.New("store: protocol 1 is dormant in a build without the iterion_exact tag")

// QualifyIncarnation is the one verdict a test exercising protocol 1 acts on,
// through storetest.RequireIncarnation:
//   - nil: this build admits protocol 1 and the test runs;
//   - an error wrapping ErrIncarnationDormant: a build without iterion_exact
//     refuses protocol 1 as designed, and the test skips;
//   - any other error: the build refuses protocol 1 where it must admit it,
//     and the test fails. Under iterion_exact every refusal lands here, so the
//     qualification lane cannot pass by skipping.
func QualifyIncarnation() error {
	err := RequireRunDataStorage(IncarnationRunData)
	switch {
	case err == nil:
		return nil
	case !exactQualificationBuild && errors.Is(err, ErrRunDataCapability):
		return fmt.Errorf("%w: %w", ErrIncarnationDormant, err)
	case exactQualificationBuild:
		return fmt.Errorf("store: an iterion_exact build refuses protocol 1: %w", err)
	default:
		return fmt.Errorf("store: protocol 1 refused for a reason other than its dormant capability: %w", err)
	}
}

// CheckRunDataReplacement is independent of capability admission: enabling a
// backend must not let SaveRun change ownership or manufacture a protocol-one
// birth. Historical snapshots may still omit BirthID; their CAS tail preserves
// the durable identity, as before.
func CheckRunDataReplacement(ctx context.Context, current, incoming *Run) error {
	if incoming == nil {
		return ErrInvalidRunDataIdentity
	}
	if current == nil {
		if incoming.DataProtocol != HistoricalRunData {
			return ErrRunDataCapability
		}
		return CheckMissingRunDataParent(ctx, incoming.ID)
	}
	if current.ID != incoming.ID || current.DataProtocol != incoming.DataProtocol {
		return ErrRunDataIdentityChanged
	}
	if current.DataProtocol == IncarnationRunData && (incoming.BirthID == "" || incoming.BirthID != current.BirthID) {
		return ErrRunDataIdentityChanged
	}
	return CheckRunDataBinding(ctx, RunDataHeader{RunID: current.ID, Format: ValueFormat(current.FormatVersion), Protocol: current.DataProtocol, BirthID: current.BirthID})
}
