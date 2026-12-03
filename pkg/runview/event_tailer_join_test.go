package runview

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/internal/goroutinetest"
	"github.com/SocialGouv/iterion/pkg/runview/runstream"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The frames of an events tailer's goroutines: the tailer itself, its end
// forwarder, the store's lock retry its alert's run_health append blocks in,
// and the joins a teardown parks in while a tailer still runs (Stop and Drain
// join every tailer, StopBackground the ones its streams released).
const (
	eventTailerFrame        = "runview.tailEventSource"
	tailerForwardFrame      = "runview.forwardTailerEnd"
	runLockRetryFrame       = "store.acquireFileLockRetry"
	eventTailerJoinFrame    = "runview.(*eventTailerSet).stop"
	releasedTailerJoinFrame = "runview.(*eventTailerSet).joinSignalled"
)

// An events tailer is the service's to join: its alert path appends the
// persisted run_health twin under the store root, so Stop and Drain return
// only after the tailer ended — never while that write is pending. The
// tailer is held inside the write (the test owns the run's write lock), so a
// teardown that only signals its tailers returns while the append still
// waits: the verdict reads the order directly instead of racing a cleanup.
//
// StopBackground leaves a run's tailer to its holders, but a tailer whose
// last holder is a live stream ends with that stream, which StopBackground
// ends: that tailer is joined before StopBackground returns.
func TestTeardownJoinsTheEventsTailerBeforeReturning(t *testing.T) {
	// holdByEnsure is a holder that never releases: the teardown alone ends
	// the tailer.
	holdByEnsure := func(t *testing.T, svc *Service) {
		if _, err := svc.ensureEventSource(t.Context(), "r"); err != nil {
			t.Fatalf("ensureEventSource: %v", err)
		}
	}
	// holdByLiveStream is a live event stream: the tailer's last holder is
	// the stream StopBackground ends.
	holdByLiveStream := func(t *testing.T, svc *Service) {
		sub, err := runstream.SubscribeEventsCursor(boundOriginCtx(t, svc, "r"), svc.StreamSource(), "r", runstream.EventCursor{Seq: 0, After: true})
		if err != nil {
			t.Fatalf("subscribe run r's live events: %v", err)
		}
		t.Cleanup(func() { _ = sub.Close() })
	}
	for _, tc := range []struct {
		name      string
		teardown  func(*Service, context.Context)
		hold      func(*testing.T, *Service)
		joinFrame string
	}{
		{"Stop", (*Service).Stop, holdByEnsure, eventTailerJoinFrame},
		{"Drain", (*Service).Drain, holdByEnsure, eventTailerJoinFrame},
		{"StopBackground", (*Service).StopBackground, holdByLiveStream, releasedTailerJoinFrame},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertTeardownJoinsEventsTailer(t, tc.name, tc.teardown, tc.hold, tc.joinFrame)
		})
	}
}

func assertTeardownJoinsEventsTailer(t *testing.T, name string, teardown func(*Service, context.Context), hold func(*testing.T, *Service), joinFrame string) {
	svc, native, dir := newLiveEventsService(t, WithAlerts(AlertSettings{StallTimeout: time.Minute}))
	ctx := t.Context()
	if err := seedOriginRun(ctx, native, "r", "A", store.LegacyValueFormat, store.RunStatusRunning, 1); err != nil {
		t.Fatal(err)
	}
	// The budget warning is persisted before any tailer runs: the tailer's
	// initial drain replays it, and the alert it fires appends run_health.
	budgetEvent(t, native, "r", "tokens")

	lock, err := store.AcquireFileLock(filepath.Join(dir, ".run-write-locks", "r"), "test holds run r's write lock")
	if err != nil {
		t.Fatalf("hold run r's write lock: %v", err)
	}
	var unlockOnce sync.Once
	unlock := func() {
		unlockOnce.Do(func() {
			if err := lock.Unlock(); err != nil {
				t.Errorf("release run r's write lock: %v", err)
			}
		})
	}
	// Registered after the service's own Stop cleanup, so it runs first: a
	// failed test never leaves Stop waiting on a lock nobody releases.
	t.Cleanup(unlock)

	// Goroutine ids are never reused: whatever carries a tailer frame now is
	// not this test's tailer, and stays out of the verdict.
	ambient := ownedFrames(t, eventTailerFrame, tailerForwardFrame)
	hold(t, svc)
	blocked := without(awaitFrames(t, 10*time.Second, ambient, eventTailerFrame, runLockRetryFrame), ambient)
	if len(blocked) == 0 {
		t.Fatalf("premise: no events tailer is blocked in run r's run_health append\n%s", goroutinetest.Dump())
	}
	tailers := without(ownedFrames(t, eventTailerFrame, tailerForwardFrame), ambient)
	if len(tailers) < 2 {
		t.Fatalf("premise: the tailer and its end forwarder are not both live: %v", keys(tailers))
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		teardown(svc, stopCtx)
	}()

	// The teardown must reach the join and wait there while the tailer's write is
	// pending. Returning first is the defect: the write lands after it.
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-stopped:
			t.Fatalf("%s returned while its events tailer was still blocked in run r's run_health append (tailer goroutines %v)", name, keys(blocked))
		default:
		}
		if len(goroutinetest.Carrying(t, joinFrame)) > 0 {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s never reached the events tailer join\n%s", name, goroutinetest.Dump())
		}
		time.Sleep(10 * time.Millisecond)
	}

	unlock()
	select {
	case <-stopped:
	case <-time.After(15 * time.Second):
		t.Fatalf("%s did not return once the tailer's write could complete\n%s", name, goroutinetest.Dump())
	}

	// At the teardown's return, not after a settle: no tailer goroutine of the
	// service is left, and the alert's run_health twin is already written.
	if survivors := survivingIDs(t, tailers, eventTailerFrame, tailerForwardFrame); len(survivors) > 0 {
		t.Fatalf("events tailer goroutines %v outlived %s\n%s", keys(survivors), name, goroutinetest.Dump())
	}
	evs, err := native.LoadEvents(store.WithoutTenantFilter(context.Background()), "r")
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	health := 0
	for _, ev := range evs {
		if ev.Type == store.EventRunHealth {
			health++
		}
	}
	if health != 1 {
		t.Fatalf("run_health rows at %s's return = %d, want the budget alert's one", name, health)
	}

	// Nothing under the store root changes once the teardown returned.
	before := treeState(t, dir)
	settle := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(settle) {
		if after := treeState(t, dir); !maps.Equal(before, after) {
			t.Fatalf("the store root changed after %s returned:\nbefore %v\nafter  %v", name, before, after)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A stopped service bridges nothing: once Stop returned, no events tailer
// starts — the caller gets errEventTailersStopped — whether the run is new or
// was held before the stop, and whether alerts are on or off. Each subtest
// isolates one guard: startEventSource reaches the set's own admission, the
// ensureEventSource ones reach ensureEventSource's.
func TestAStoppedServiceStartsNoEventsTailer(t *testing.T) {
	stop := func(t *testing.T, svc *Service) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Stop(ctx)
	}
	assertNoTailerStarted := func(t *testing.T, ambient map[int]bool) {
		t.Helper()
		if started := without(ownedFrames(t, eventTailerFrame, tailerForwardFrame), ambient); len(started) > 0 {
			t.Fatalf("events tailer goroutines %v started after Stop\n%s", keys(started), goroutinetest.Dump())
		}
	}

	t.Run("startEventSource", func(t *testing.T) {
		svc, native, _ := newLiveEventsService(t)
		if err := seedOriginRun(t.Context(), native, "r", "A", store.LegacyValueFormat, store.RunStatusRunning, 1); err != nil {
			t.Fatal(err)
		}
		stop(t, svc)
		ambient := ownedFrames(t, eventTailerFrame, tailerForwardFrame)
		released := false
		done := make(chan struct{})
		defer close(done)
		err := startEventSource(svc, "r", done, func() { released = true })
		if !errors.Is(err, errEventTailersStopped) {
			t.Fatalf("startEventSource after Stop: err = %v, want errEventTailersStopped", err)
		}
		if released {
			t.Fatal("startEventSource after Stop ran the caller's release; the refusal leaves it to the caller")
		}
		assertNoTailerStarted(t, ambient)
	})

	for _, tc := range []struct {
		name     string
		alerts   bool
		heldRun  bool
		ensureOf string
	}{
		{"ensureEventSource/held run, alerts on", true, true, "r"},
		{"ensureEventSource/new run, alerts on", true, false, "r2"},
		{"ensureEventSource/held run, alerts off", false, true, "r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts []ServiceOption
			if tc.alerts {
				opts = append(opts, WithAlerts(AlertSettings{StallTimeout: time.Minute}))
			}
			svc, native, _ := newLiveEventsService(t, opts...)
			for _, id := range []string{"r", "r2"} {
				if err := seedOriginRun(t.Context(), native, id, "A", store.LegacyValueFormat, store.RunStatusRunning, 1); err != nil {
					t.Fatal(err)
				}
			}
			if tc.heldRun {
				// A holder that never releases: run r keeps its handle
				// through the stop.
				if _, err := svc.ensureEventSource(t.Context(), "r"); err != nil {
					t.Fatalf("ensureEventSource before Stop: %v", err)
				}
			}
			stop(t, svc)
			ambient := ownedFrames(t, eventTailerFrame, tailerForwardFrame)
			rel, err := svc.ensureEventSource(t.Context(), tc.ensureOf)
			if rel != nil {
				rel()
			}
			if !errors.Is(err, errEventTailersStopped) {
				t.Fatalf("ensureEventSource(%s) after Stop: err = %v, want errEventTailersStopped", tc.ensureOf, err)
			}
			assertNoTailerStarted(t, ambient)
		})
	}
}

// A detached producer's alert bail ends with its tailer, final drain
// included, on an exit that closes the run's done alone (a paused exit,
// Stop or Drain): closing done signals the tailer, and the bail stays held
// until the tailer's last alert — its run_health append — is written. A
// terminal exit calls closeRunAndReleaseAlerts before done closes, and its
// ReleaseRun closes every bail of the run first, this one included; this
// test does not cover that order. The test holds run r's write lock, so the
// append is pending when done closes.
func TestADetachedProducersAlertBailOutlivesItsTailersFinalDrain(t *testing.T) {
	svc, native, dir := newLiveEventsService(t, WithAlerts(AlertSettings{StallTimeout: time.Minute}))
	ctx := t.Context()
	if err := seedOriginRun(ctx, native, "r", "A", store.LegacyValueFormat, store.RunStatusRunning, 1); err != nil {
		t.Fatal(err)
	}
	budgetEvent(t, native, "r", "tokens")
	lock, err := store.AcquireFileLock(filepath.Join(dir, ".run-write-locks", "r"), "test holds run r's write lock")
	if err != nil {
		t.Fatalf("hold run r's write lock: %v", err)
	}
	var unlockOnce sync.Once
	unlock := func() {
		unlockOnce.Do(func() {
			if err := lock.Unlock(); err != nil {
				t.Errorf("release run r's write lock: %v", err)
			}
		})
	}
	// Registered after the service's own Stop cleanup, so it runs first.
	t.Cleanup(unlock)

	ambient := ownedFrames(t, eventTailerFrame, tailerForwardFrame)
	done := make(chan struct{})
	startObservedEventSource(svc, "r", done, store.TeamBlind(context.Background()))
	if blocked := without(awaitFrames(t, 10*time.Second, ambient, eventTailerFrame, runLockRetryFrame), ambient); len(blocked) == 0 {
		t.Fatalf("premise: no events tailer is blocked in run r's run_health append\n%s", goroutinetest.Dump())
	}
	if _, held := svc.alertManager.Observation("r"); !held {
		t.Fatal("premise: the producer holds no alert bail for run r")
	}

	close(done)
	// The tailer's append is pending for as long as the test holds the
	// lock: a bail released in that window was released before the
	// tailer's final drain.
	window := time.Now().Add(time.Second)
	for time.Now().Before(window) {
		if _, held := svc.alertManager.Observation("r"); !held {
			t.Fatalf("the producer's alert bail was released while its tailer's run_health append was still pending\n%s", goroutinetest.Dump())
		}
		time.Sleep(10 * time.Millisecond)
	}

	unlock()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, held := svc.alertManager.Observation("r"); !held {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the producer's alert bail outlived its ended tailer\n%s", goroutinetest.Dump())
		}
		time.Sleep(10 * time.Millisecond)
	}
	evs, err := native.LoadEvents(store.WithoutTenantFilter(context.Background()), "r")
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	health := 0
	for _, ev := range evs {
		if ev.Type == store.EventRunHealth {
			health++
		}
	}
	if health != 1 {
		t.Fatalf("run_health rows when the bail was released = %d, want the budget alert's one", health)
	}
}

// awaitFrames polls until some goroutine outside ambient carries every frame
// on its own stack, or the budget runs out; it returns the goroutines that
// carry every frame.
func awaitFrames(t *testing.T, d time.Duration, ambient map[int]bool, frames ...string) map[int]bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		all := carryingAll(t, frames...)
		if len(without(all, ambient)) > 0 || !time.Now().Before(deadline) {
			return all
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// without returns the ids of ids that drop does not hold.
func without(ids, drop map[int]bool) map[int]bool {
	out := map[int]bool{}
	for id := range ids {
		if !drop[id] {
			out[id] = true
		}
	}
	return out
}

// carryingAll returns the goroutines whose own stack carries every frame.
func carryingAll(t *testing.T, frames ...string) map[int]bool {
	t.Helper()
	labels := make(map[string]string, len(frames))
	for _, f := range frames {
		labels[f] = f
	}
	byFrame := goroutinetest.ByFrame(t, labels)
	out := map[int]bool{}
	for id := range byFrame[frames[0]] {
		all := true
		for _, f := range frames[1:] {
			if !byFrame[f][id] {
				all = false
				break
			}
		}
		if all {
			out[id] = true
		}
	}
	return out
}

// ownedFrames returns the goroutines carrying any of frames.
func ownedFrames(t *testing.T, frames ...string) map[int]bool {
	t.Helper()
	out := map[int]bool{}
	for _, f := range frames {
		maps.Copy(out, goroutinetest.Carrying(t, f))
	}
	return out
}

// survivingIDs returns the ids of ids that still carry one of frames.
func survivingIDs(t *testing.T, ids map[int]bool, frames ...string) map[int]bool {
	t.Helper()
	out := map[int]bool{}
	for id := range ownedFrames(t, frames...) {
		if ids[id] {
			out[id] = true
		}
	}
	return out
}

// treeState maps every path under root to its size and modification time.
func treeState(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[rel] = fmt.Sprintf("%d@%s", info.Size(), info.ModTime().Format(time.RFC3339Nano))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func keys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Stop joins the runs before the events tailers their streams released: a
// tailer whose final append waits on a run lock must not spend the budget
// the runs' join needs. Here the append waits 3 s on the lock, the run needs
// 300 ms after its cancel, and Stop has 1.5 s: the run is joined, and the
// tailer, past the budget, is logged rather than awaited.
func TestStopJoinsItsRunsBeforeItsReleasedTailers(t *testing.T) {
	svc, native, dir := newLiveEventsService(t, WithAlerts(AlertSettings{StallTimeout: time.Minute}))
	ctx := t.Context()
	if err := seedOriginRun(ctx, native, "r", "A", store.LegacyValueFormat, store.RunStatusRunning, 1); err != nil {
		t.Fatal(err)
	}
	budgetEvent(t, native, "r", "tokens")
	lock, err := store.AcquireFileLock(filepath.Join(dir, ".run-write-locks", "r"), "the test holds r")
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	unlock := func() { once.Do(func() { _ = lock.Unlock() }) }
	t.Cleanup(unlock)

	ambient := ownedFrames(t, eventTailerFrame, tailerForwardFrame)
	rel, err := svc.ensureEventSource(t.Context(), "r")
	if err != nil {
		t.Fatal(err)
	}
	if blocked := without(awaitFrames(t, 10*time.Second, ambient, eventTailerFrame, runLockRetryFrame), ambient); len(blocked) == 0 {
		t.Fatal("premise: tailer not blocked in the run_health append")
	}
	rel() // the last holder: the tailer is signalled, its append still pending

	// An in-process run that needs 300 ms after its cancel to checkpoint.
	runCtx, err := svc.manager.Register(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	runEnded := make(chan time.Time, 1)
	go func() {
		<-runCtx.Done()
		time.Sleep(300 * time.Millisecond)
		svc.manager.Deregister("x")
		runEnded <- time.Now()
	}()
	// The append is slow, not stuck: the lock goes 3 s later.
	go func() { time.Sleep(3 * time.Second); unlock() }()

	stopCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	start := time.Now()
	svc.Stop(stopCtx)
	returned := time.Now()
	select {
	case ended := <-runEnded:
		t.Logf("run x joined: ended %v after Stop began; Stop returned after %v", ended.Sub(start), returned.Sub(start))
	default:
		t.Errorf("Stop returned after %v with in-process run x (300 ms to checkpoint after cancel) NOT joined: manager.Stop got an already-expired ctx", returned.Sub(start))
		<-runEnded
	}
}
