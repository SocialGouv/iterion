package store

import (
	"errors"
	"regexp"
	"slices"
	"testing"
)

// requireIncarnation is storetest.RequireIncarnation for this package's
// internal tests, which cannot import storetest (it imports pkg/store): the
// same QualifyIncarnation verdict, the same three outcomes. The guard that
// refuses inline admission skips (internal/ciguard) admits these two helpers
// only.
func requireIncarnation(t testing.TB) {
	t.Helper()
	err := QualifyIncarnation()
	switch {
	case err == nil:
	case errors.Is(err, ErrIncarnationDormant):
		t.Skipf("iterion_exact lane: %v (task test:exact runs this test)", err)
	default:
		t.Fatalf("iterion_exact lane: %v", err)
	}
}

// TestNoBuildAdvertisesTheExactBirthsToken runs in both builds of this tree,
// the default one (task test) and the iterion_exact one (task test:exact):
// neither advertises exact-births, so neither satisfies a store where that
// step is applied.
func TestNoBuildAdvertisesTheExactBirthsToken(t *testing.T) {
	t.Parallel()
	if !regexp.MustCompile(`^[a-z][a-z-]*/[1-9][0-9]*$`).MatchString(ExactBirthsToken) || ExactBirthsToken != "exact-births/1" {
		t.Fatalf("ExactBirthsToken = %q, want the versioned token exact-births/1", ExactBirthsToken)
	}
	tokens := CapabilityTokens()
	if slices.Contains(tokens, ExactBirthsToken) {
		t.Fatalf("this build (iterion_exact=%v) advertises %q: only the flip mints it", ExactQualificationBuild(), ExactBirthsToken)
	}
	if len(tokens) != 0 {
		t.Fatalf("this build advertises %q; no capability token exists before the flip", tokens)
	}
}

// TestRequireRunDataStorageRefusesUnknownProtocolsInEveryBuild pins what the
// tag does not change: protocol 0 is storage, an unknown protocol is refused.
func TestRequireRunDataStorageRefusesUnknownProtocolsInEveryBuild(t *testing.T) {
	t.Parallel()
	if err := RequireRunDataStorage(HistoricalRunData); err != nil {
		t.Fatalf("protocol 0: %v", err)
	}
	for _, p := range []RunDataProtocol{-1, 2, 99} {
		err := RequireRunDataStorage(p)
		if !errors.Is(err, ErrUnsupportedRunDataProtocol) || errors.Is(err, ErrRunDataCapability) {
			t.Fatalf("protocol %d: %v, want ErrUnsupportedRunDataProtocol", p, err)
		}
	}
}
