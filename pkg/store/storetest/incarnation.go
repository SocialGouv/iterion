package storetest

import (
	"errors"
	"testing"

	"github.com/SocialGouv/iterion/pkg/store"
)

// LaneSkipMarker opens the reason of every skip these helpers issue, so the
// qualification lane's skip census (internal/ciguard, TestExactLaneSkipCensus)
// recognises it whatever the test around it prints.
const LaneSkipMarker = "iterion_exact lane"

// RequireIncarnation gates a test that exercises protocol 1 (incarnation run
// data) on store.QualifyIncarnation, the one verdict every such test shares:
//   - protocol 1 admitted: the test runs;
//   - a build without iterion_exact: the test skips, protocol 1 being dormant
//     there by design;
//   - any other refusal, every refusal under iterion_exact included: the test
//     fails, so the qualification lane (task test:exact) never passes by
//     skipping.
//
// pkg/store's own tests cannot import this package (it imports pkg/store) and
// use their twin requireIncarnation, which acts on the same verdict. A guard
// (internal/ciguard, TestNoInlineAdmissionSkip) refuses any other skip
// conditioned on protocol-1 admission.
func RequireIncarnation(t testing.TB) {
	t.Helper()
	err := store.QualifyIncarnation()
	switch {
	case err == nil:
	case errors.Is(err, store.ErrIncarnationDormant):
		t.Skipf("%s: %v (task test:exact runs this test)", LaneSkipMarker, err)
	default:
		t.Fatalf("%s: %v", LaneSkipMarker, err)
	}
}

// MissingInfrastructure ends a test whose service variable (a Mongo or NATS
// URI) is unset. A build without iterion_exact skips it, as the unit layer
// always has; under iterion_exact a missing service fails the test, because
// the qualification lane must run every suite it lists. The caller keeps its
// own os.Getenv of the variable: the gated-package guard
// (pkg/store/mongo, TestMongoGatedPackagesAreInTheCIJob) reads that call.
func MissingInfrastructure(t testing.TB, variable string) {
	t.Helper()
	if !store.ExactQualificationBuild() {
		t.Skipf("%s: %s is unset; the service suite does not run", LaneSkipMarker, variable)
	}
	t.Fatalf("%s: %s is unset, and an iterion_exact build runs its service suites instead of skipping them", LaneSkipMarker, variable)
}
