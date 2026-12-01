//go:build !linux && !darwin

package store

// Windows' lock file stays open under its LockFileEx lock, through an
// os.OpenFile handle that does not share delete. Whether NTFS renames a stage
// holding that handle, and keeps its LockFileEx range across the rename, is
// unproven until the windows-latest lane (#3580) runs it, so the relocation
// is not qualified. Other platforms lack atomic no-replace. Never fall back
// to the check-then-rename helper for a published birth.
func runBirthAtomicPublicationSupported() bool { return false }
