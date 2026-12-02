//go:build iterion_exact

package storetest

import (
	"testing"

	"github.com/SocialGouv/iterion/pkg/store"
)

// GrantExactBirths grants this test the exact-births/1 token BirthPolicyOf
// reads, and revokes it in t.Cleanup (ADR-181 D1, the test grant). It
// compiles only under iterion_exact and refuses outside a test binary, so no
// built binary holds the token before the flip. store.CapabilityTokens is
// unchanged. The grant is process-wide: a test that holds it, and a test that
// asserts its absence, does not call t.Parallel.
func GrantExactBirths(t testing.TB) {
	t.Helper()
	revoke, err := store.GrantExactBirthsInTest()
	if err != nil {
		t.Fatalf("grant exact births: %v", err)
	}
	t.Cleanup(revoke)
}

// SetExactBirthsLedger makes BirthPolicyOf read state as the exact-births
// ledger state of s until t ends, standing in for the ledger rows of the
// exact-births step (ADR-181 P15). With GrantExactBirths,
// ExactBirthsApplied reaches the Exact × Incarnation arm.
func SetExactBirthsLedger(t testing.TB, s store.RunStore, state store.ExactBirthsLedgerState) {
	t.Helper()
	restore, err := store.SetExactBirthsLedgerInTest(s, state)
	if err != nil {
		t.Fatalf("set the exact-births ledger to %s: %v", state, err)
	}
	t.Cleanup(restore)
}
