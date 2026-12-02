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
// (internal/ciguard, TestNoInlineAdmissionSkip) refuses a skip outside these
// helpers whose argument, enclosing if, switch or case condition, or a local
// assigned from one, reads protocol-1 admission, and a skip whose reason
// names it.
func RequireIncarnation(t testing.TB) {
	t.Helper()
	requireIncarnationOn(t, store.QualifyIncarnation())
}

// requireIncarnationOn ends t as one QualifyIncarnation verdict says: it
// returns on nil, skips on a dormant refusal and fails on any other error.
func requireIncarnationOn(t testing.TB, verdict error) {
	t.Helper()
	switch {
	case verdict == nil:
	case errors.Is(verdict, store.ErrIncarnationDormant):
		t.Skipf("%s: %v (a build with the iterion_exact tag runs this test)", LaneSkipMarker, verdict)
	default:
		t.Fatalf("%s: %v", LaneSkipMarker, verdict)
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
