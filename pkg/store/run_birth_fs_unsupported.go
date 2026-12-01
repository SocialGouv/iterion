//go:build !linux && !darwin

package store

// Windows' lock file stays open under its LockFileEx lock, through an
// os.OpenFile handle that does not share delete, so renaming the stage that
// holds it is not a qualified lease relocation. Other platforms lack atomic
// no-replace. Never fall back to the check-then-rename helper for a
// published birth.
func runBirthAtomicPublicationSupported() bool { return false }
