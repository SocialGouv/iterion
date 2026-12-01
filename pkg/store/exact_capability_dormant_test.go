//go:build !iterion_exact

package store

import (
	"errors"
	"testing"
)

// TestDormantBuildRefusesProtocolOne pins the default build, which is every
// release build: protocol 1 is refused with the bare ErrRunDataCapability, as
// before the capability existed, and QualifyIncarnation calls it dormant. The
// build tag of this file, not exactQualificationBuild, selects the
// expectation: a dormant constant flipped to true fails here.
func TestDormantBuildRefusesProtocolOne(t *testing.T) {
	t.Parallel()
	if ExactQualificationBuild() {
		t.Fatal("a build without the iterion_exact tag reports itself as the qualification build")
	}
	if err := RequireRunDataStorage(IncarnationRunData); err != ErrRunDataCapability {
		t.Fatalf("protocol 1 in the default build: %v, want ErrRunDataCapability itself", err)
	}
	err := QualifyIncarnation()
	if !errors.Is(err, ErrIncarnationDormant) || !errors.Is(err, ErrRunDataCapability) {
		t.Fatalf("QualifyIncarnation in the default build: %v, want ErrIncarnationDormant wrapping ErrRunDataCapability", err)
	}
}
