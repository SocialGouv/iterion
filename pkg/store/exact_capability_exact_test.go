//go:build iterion_exact

package store

import "testing"

// TestQualificationBuildAdmitsProtocolOne pins the iterion_exact build the
// qualification lane compiles: protocol 1 is storage, so the incarnation
// suites run. The build tag of this file, not exactQualificationBuild, selects
// the expectation: restoring the protocol-1 refusal under the tag fails here
// and in every test gated by requireIncarnation / storetest.RequireIncarnation.
func TestQualificationBuildAdmitsProtocolOne(t *testing.T) {
	t.Parallel()
	if !ExactQualificationBuild() {
		t.Fatal("the iterion_exact build does not report itself as the qualification build")
	}
	if err := RequireRunDataStorage(IncarnationRunData); err != nil {
		t.Fatalf("protocol 1 in the iterion_exact build: %v", err)
	}
	if err := QualifyIncarnation(); err != nil {
		t.Fatalf("QualifyIncarnation in the iterion_exact build: %v", err)
	}
}
