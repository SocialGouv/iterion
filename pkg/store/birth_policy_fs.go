package store

var _ BirthPolicyStore = (*FilesystemRunStore)(nil)

// AtomicExactBirth is the filesystem's platform capability (ADR-181 D2): an
// atomic no-replace publication of a birth, on Linux and macOS
// (runBirthAtomicPublicationSupported). Elsewhere the store births legacy and
// refuses births once its exact-births step is applied.
func (s *FilesystemRunStore) AtomicExactBirth() bool {
	return runBirthAtomicPublicationSupported()
}
