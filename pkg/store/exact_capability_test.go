package store

import (
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// requireIncarnation is storetest.RequireIncarnation for this package's
// internal tests, which cannot import storetest (it imports pkg/store): the
// same QualifyIncarnation verdict, the same three outcomes. The guard that
// refuses inline admission skips (internal/ciguard) admits the two helpers'
// cores, requireIncarnationOn here and in storetest, and
// storetest.MissingInfrastructure, and no other function.
func requireIncarnation(t testing.TB) {
	t.Helper()
	requireIncarnationOn(t, QualifyIncarnation())
}

// requireIncarnationOn ends t as one QualifyIncarnation verdict says: it
// returns on nil, skips on a dormant refusal and fails on any other error.
func requireIncarnationOn(t testing.TB, verdict error) {
	t.Helper()
	switch {
	case verdict == nil:
	case errors.Is(verdict, ErrIncarnationDormant):
		t.Skipf("iterion_exact lane: %v (a build with the iterion_exact tag runs this test)", verdict)
	default:
		t.Fatalf("iterion_exact lane: %v", verdict)
	}
}

// helperEnd is how a lane helper ended a test: it returned, or it skipped or
// failed with a reason.
type helperEnd struct {
	returned        bool
	skipped, failed string
}

// helperRecorder stands in for the testing.TB a helper ends: Skipf and
// Fatalf record their reason and stop the goroutine, as the real ones do.
type helperRecorder struct {
	testing.TB
	end helperEnd
}

func (r *helperRecorder) Helper() {}
func (r *helperRecorder) Skipf(format string, args ...any) {
	r.end.skipped = fmt.Sprintf(format, args...)
	runtime.Goexit()
}
func (r *helperRecorder) Fatalf(format string, args ...any) {
	r.end.failed = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// endedBy runs helper on a recorder in its own goroutine.
func endedBy(t *testing.T, helper func(testing.TB)) helperEnd {
	rec := &helperRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		helper(rec)
		rec.end.returned = true
	}()
	<-done
	return rec.end
}

// TestRequireIncarnationActsOnTheVerdict drives the twin's core with each
// verdict QualifyIncarnation can return, then the twin itself in this build:
// only a dormant refusal skips, and every other refusal fails the test.
func TestRequireIncarnationActsOnTheVerdict(t *testing.T) {
	t.Parallel()
	dormant := fmt.Errorf("%w: %w", ErrIncarnationDormant, ErrRunDataCapability)
	refused := fmt.Errorf("store: an iterion_exact build refuses protocol 1: %w", ErrRunDataCapability)
	if got := endedBy(t, func(tb testing.TB) { requireIncarnationOn(tb, nil) }); !got.returned || got.skipped != "" || got.failed != "" {
		t.Errorf("admitted: %+v, want the test to run", got)
	}
	if got := endedBy(t, func(tb testing.TB) { requireIncarnationOn(tb, dormant) }); got.returned || got.failed != "" || !strings.HasPrefix(got.skipped, "iterion_exact lane: ") {
		t.Errorf("dormant: %+v, want a lane-marked skip", got)
	}
	for _, err := range []error{refused, ErrRunDataCapability, errors.New("other")} {
		if got := endedBy(t, func(tb testing.TB) { requireIncarnationOn(tb, err) }); got.returned || got.skipped != "" || !strings.HasPrefix(got.failed, "iterion_exact lane: ") {
			t.Errorf("refused (%v): %+v, want a lane-marked failure", err, got)
		}
	}
	got := endedBy(t, requireIncarnation)
	if ExactQualificationBuild() {
		if !got.returned || got.skipped != "" || got.failed != "" {
			t.Errorf("iterion_exact build: %+v, want the test to run", got)
		}
	} else if got.returned || got.failed != "" || !strings.Contains(got.skipped, "dormant") {
		t.Errorf("default build: %+v, want a skip naming the dormant capability", got)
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
