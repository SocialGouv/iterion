//go:build iterion_exact

package store

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// The two test seams of the iterion_exact build (ADR-181 D1, the test
// grant). They exist only under the tag, which no release build carries, and
// refuse outside a test binary, so a tagged iterion or server binary never
// holds the token. storetest.GrantExactBirths and storetest.SetExactBirthsLedger
// call them and undo them in t.Cleanup.

var (
	exactBirthsGrants      atomic.Int64
	exactBirthsLedgerStubs sync.Map // BirthPolicyStore → ExactBirthsLedgerState
)

func exactBirthsGranted() bool { return exactBirthsGrants.Load() > 0 }

func exactBirthsLedgerStub(src BirthPolicyStore) ExactBirthsLedgerState {
	if state, ok := exactBirthsLedgerStubs.Load(src); ok {
		return state.(ExactBirthsLedgerState)
	}
	return ExactBirthsAbsent
}

// errExactBirthsSeamOutsideTest refuses a test seam outside a test binary.
var errExactBirthsSeamOutsideTest = errors.New("store: the exact-births test seams exist only in a test binary")

// GrantExactBirthsInTest makes BirthPolicyOf hold exact-births/1 in this
// process until revoke runs. CapabilityTokens is unchanged: the binary still
// advertises no token. The grant is process-wide, so a test that holds it, and
// a test that asserts its absence, does not run in parallel.
func GrantExactBirthsInTest() (revoke func(), err error) {
	if !testing.Testing() {
		return nil, errExactBirthsSeamOutsideTest
	}
	exactBirthsGrants.Add(1)
	var once sync.Once
	return func() { once.Do(func() { exactBirthsGrants.Add(-1) }) }, nil
}

// SetExactBirthsLedgerInTest makes BirthPolicyOf read state as the
// exact-births ledger state of the store s resolves to, until restore runs.
// It stands in for the ledger rows the exact-births step writes (ADR-181
// P15). The state belongs to that store handle: other handles, and other
// tests' stores, keep theirs.
func SetExactBirthsLedgerInTest(s RunStore, state ExactBirthsLedgerState) (restore func(), err error) {
	if !testing.Testing() {
		return nil, errExactBirthsSeamOutsideTest
	}
	src := capability[BirthPolicyStore](s)
	if src == nil {
		return nil, fmt.Errorf("store: %T is not a BirthPolicyStore: no ledger state to set", s)
	}
	previous, had := exactBirthsLedgerStubs.Swap(src, state)
	var once sync.Once
	return func() {
		once.Do(func() {
			if had {
				exactBirthsLedgerStubs.Store(src, previous)
			} else {
				exactBirthsLedgerStubs.Delete(src)
			}
		})
	}, nil
}
