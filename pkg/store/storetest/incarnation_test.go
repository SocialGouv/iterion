package storetest

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/store"
)

// laneRecorder stands in for the testing.TB a helper ends: Skipf and Fatalf
// record their reason and stop the goroutine, as the real ones do.
type laneRecorder struct {
	testing.TB
	skipped, failed string
}

func (r *laneRecorder) Helper() {}
func (r *laneRecorder) Skipf(format string, args ...any) {
	r.skipped = fmt.Sprintf(format, args...)
	runtime.Goexit()
}
func (r *laneRecorder) Fatalf(format string, args ...any) {
	r.failed = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// endedBy runs helper on a recorder in its own goroutine and reports whether
// it returned to its caller, plus what it recorded.
func endedBy(t *testing.T, helper func(testing.TB)) (returned bool, rec *laneRecorder) {
	rec = &laneRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		helper(rec)
		returned = true
	}()
	<-done
	return returned, rec
}

// TestRequireIncarnationFollowsTheBuild drives the helper every admission
// test calls. The default build skips, with the lane marker the skip census
// reads; the iterion_exact build lets the test run.
func TestRequireIncarnationFollowsTheBuild(t *testing.T) {
	returned, rec := endedBy(t, RequireIncarnation)
	if rec.failed != "" {
		t.Fatalf("RequireIncarnation failed the test: %s", rec.failed)
	}
	if store.ExactQualificationBuild() {
		if !returned || rec.skipped != "" {
			t.Fatalf("iterion_exact build: returned=%v skipped=%q, want the test to run", returned, rec.skipped)
		}
		return
	}
	if returned || !strings.HasPrefix(rec.skipped, LaneSkipMarker+": ") || !strings.Contains(rec.skipped, "dormant") {
		t.Fatalf("default build: returned=%v skipped=%q, want a %q skip naming the dormant capability", returned, rec.skipped, LaneSkipMarker)
	}
}

// TestRequireIncarnationActsOnTheVerdict drives the helper's core with each
// verdict store.QualifyIncarnation can return, whatever this build is: only a
// dormant refusal skips, and every other refusal fails the test.
func TestRequireIncarnationActsOnTheVerdict(t *testing.T) {
	dormant := fmt.Errorf("%w: %w", store.ErrIncarnationDormant, store.ErrRunDataCapability)
	refused := fmt.Errorf("store: an iterion_exact build refuses protocol 1: %w", store.ErrRunDataCapability)
	if returned, rec := endedBy(t, func(tb testing.TB) { requireIncarnationOn(tb, nil) }); !returned || rec.skipped != "" || rec.failed != "" {
		t.Errorf("admitted: returned=%v skipped=%q failed=%q, want the test to run", returned, rec.skipped, rec.failed)
	}
	if returned, rec := endedBy(t, func(tb testing.TB) { requireIncarnationOn(tb, dormant) }); returned || rec.failed != "" || !strings.HasPrefix(rec.skipped, LaneSkipMarker+": ") {
		t.Errorf("dormant: returned=%v skipped=%q failed=%q, want a lane-marked skip", returned, rec.skipped, rec.failed)
	}
	for _, err := range []error{refused, store.ErrRunDataCapability, errors.New("other")} {
		if returned, rec := endedBy(t, func(tb testing.TB) { requireIncarnationOn(tb, err) }); returned || rec.skipped != "" || !strings.HasPrefix(rec.failed, LaneSkipMarker+": ") {
			t.Errorf("refused (%v): returned=%v skipped=%q failed=%q, want a lane-marked failure", err, returned, rec.skipped, rec.failed)
		}
	}
}

// TestMissingInfrastructureFailsOnlyUnderTheTag: an unset service variable
// skips a default-build test and fails an iterion_exact one; the helper never
// returns to a caller that would go on without its service.
func TestMissingInfrastructureFailsOnlyUnderTheTag(t *testing.T) {
	returned, rec := endedBy(t, func(tb testing.TB) { MissingInfrastructure(tb, "ITERION_TEST_MONGO_URI") })
	if returned {
		t.Fatal("MissingInfrastructure returned: its caller would run without the service")
	}
	ended := rec.skipped
	if store.ExactQualificationBuild() {
		if rec.skipped != "" {
			t.Fatalf("iterion_exact build skipped on a missing service: %q", rec.skipped)
		}
		ended = rec.failed
	} else if rec.failed != "" {
		t.Fatalf("default build failed on a missing service: %q", rec.failed)
	}
	if !strings.HasPrefix(ended, LaneSkipMarker+": ") || !strings.Contains(ended, "ITERION_TEST_MONGO_URI") {
		t.Fatalf("reason %q does not carry the lane marker and the variable", ended)
	}
}
