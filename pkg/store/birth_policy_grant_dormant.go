//go:build !iterion_exact

package store

// exactBirthsGranted is false in every build without the iterion_exact tag,
// which is every release build: the test grant does not exist there.
func exactBirthsGranted() bool { return false }

// exactBirthsLedgerStub reads absent for every store in a build without the
// iterion_exact tag: no test seam sets a ledger state there.
func exactBirthsLedgerStub(BirthPolicyStore) ExactBirthsLedgerState { return ExactBirthsAbsent }
