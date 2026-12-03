package runview

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/SocialGouv/iterion/pkg/runview/runstream"
	"github.com/SocialGouv/iterion/pkg/store"
)

// startEventSource spawns a goroutine that tails the run's events.jsonl
// (via the shared runstream tailer) and republishes each appended line
// through the service's EventBroker, so WS subscribers connected to the
// studio server receive events emitted by a detached runner subprocess,
// an external `iterion run`, or a dispatcher-spawned run.
//
// The tailer terminates when the supplied done channel is closed —
// which spawnDetached arranges to happen when the runner subprocess
// exits, and the refcounted ensure-source release arranges for external
// runs when the last WS subscriber detaches — or when the service stops:
// the service's eventTailers owns every tailer and Stop joins it, final
// drain included. release, when non-nil, runs on the tailer's goroutine
// once the tailer ended and done or the service's stop closed.
//
// A stopped service starts no tailer: the call returns errEventTailersStopped
// and runs nothing, release included.
func startEventSource(s *Service, runID string, done <-chan struct{}, release func()) error {
	return s.eventTailers.start(done, func(stop <-chan struct{}) {
		tailEventSource(s, runID, done, stop, release)
	})
}

// tailEventSource is one events tailer's goroutine body (see
// startEventSource). Its alerts go through Observe, whose store sink appends
// the persisted run_health twin synchronously: that write belongs to the
// tailer, and the tailer to the service's eventTailers.
func tailEventSource(s *Service, runID string, done, stop <-chan struct{}, release func()) {
	path := filepath.Join(s.storeDir, "runs", runID, "events.jsonl")
	emit := func(evt store.Event) {
		s.broker.Publish(evt)
		if s.alertManager != nil {
			s.alertManager.Observe(evt)
		}
	}
	// The rotation is the one observable handover of the ID-keyed path
	// (F2): a replacement of the run under the same ID resets the tailer's
	// offset, and the re-registration must fire before the new file's
	// first line reaches Observe. The capture is team-blind: the tailer
	// has no caller context.
	// The rotation's own bail is kept and released here: every acquire has
	// exactly one owner release (H5/codex-F1), and a re-registration that
	// returned without keeping its bail would leak the epoch.
	var rotateRelease func()
	onRotate := func() {
		if rotateRelease != nil {
			rotateRelease()
		}
		release, err := s.registerRunAlertOrigin(store.TeamBlind(context.Background()), runID)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("runview: alert re-registration of %s at rotation: %v", runID, err)
			}
			return
		}
		rotateRelease = release
	}
	// The tailer takes one done channel: tailDone closes on the first of the
	// caller's done and the service's stop.
	tailDone := make(chan struct{})
	forwarded := make(chan struct{})
	go forwardTailerEnd(done, stop, tailDone, forwarded)
	runstream.TailEventsFile(path, tailDone, emit, s.logger, onRotate)
	if rotateRelease != nil {
		rotateRelease()
	}
	// A tailer that returned on its own still waits for its end signal, so
	// release keeps its pairing with done (or the service's stop).
	<-forwarded
	if release != nil {
		release()
	}
}

// forwardTailerEnd closes tailDone on the first of done and stop, then
// closes forwarded. It never outlives the tailer that waits on forwarded.
func forwardTailerEnd(done, stop <-chan struct{}, tailDone, forwarded chan<- struct{}) {
	defer close(forwarded)
	select {
	case <-done:
	case <-stop:
	}
	close(tailDone)
}

// errEventTailersStopped refuses a tailer on a service whose eventTailers
// stopped: a tailer started then would outlive the stop that joined the rest.
var errEventTailersStopped = errors.New("runview: event tailers stopped")

// eventTailerSet owns the events tailers startEventSource spawns. Each one
// runs until its own end signal or the set's stop; stop signals every tailer
// and joins it, so no tailer emits — and no alert it fires persists a
// run_health row — once the service's Stop or Drain returned. The zero value
// is ready to use.
type eventTailerSet struct {
	mu      sync.Mutex
	stopped bool
	stopCh  chan struct{}
	wg      sync.WaitGroup
	// live holds every tailer still running, keyed by its own entry.
	live map[*eventTailer]struct{}
}

// eventTailer is one tailer of the set: signal is its own end signal (the
// caller's done), ended closes once its goroutine returned.
type eventTailer struct {
	signal <-chan struct{}
	ended  chan struct{}
}

// admitting returns errEventTailersStopped once the set stopped, nil before.
func (e *eventTailerSet) admitting() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return errEventTailersStopped
	}
	return nil
}

// start runs fn on a goroutine the set joins at stop; fn receives the set's
// stop channel, signal is the tailer's own end signal. A stopped set runs
// nothing and returns errEventTailersStopped.
func (e *eventTailerSet) start(signal <-chan struct{}, fn func(stop <-chan struct{})) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return errEventTailersStopped
	}
	if e.stopCh == nil {
		e.stopCh = make(chan struct{})
	}
	if e.live == nil {
		e.live = make(map[*eventTailer]struct{})
	}
	stop := e.stopCh
	t := &eventTailer{signal: signal, ended: make(chan struct{})}
	e.live[t] = struct{}{}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() {
			e.mu.Lock()
			delete(e.live, t)
			e.mu.Unlock()
			close(t.ended)
		}()
		fn(stop)
	}()
	return nil
}

// joinSignalled joins, within ctx, every tailer whose own end signal already
// closed; the tailers whose signal is still open keep running. A deadline is
// returned, never hidden.
func (e *eventTailerSet) joinSignalled(ctx context.Context) error {
	e.mu.Lock()
	var ended []<-chan struct{}
	for t := range e.live {
		select {
		case <-t.signal:
			ended = append(ended, t.ended)
		default:
		}
	}
	e.mu.Unlock()
	for _, c := range ended {
		select {
		case <-c:
		case <-ctx.Done():
			// Prefer a completed join if cancellation raced it.
			select {
			case <-c:
			default:
				return fmt.Errorf("runview: signalled event tailers not joined: %w", ctx.Err())
			}
		}
	}
	return nil
}

// stop closes admission, signals every tailer and joins them within ctx. A
// deadline is returned, never hidden: the unjoined tailers keep their
// signal and end on their own, and a later stop joins them.
func (e *eventTailerSet) stop(ctx context.Context) error {
	e.mu.Lock()
	if !e.stopped {
		e.stopped = true
		if e.stopCh == nil {
			e.stopCh = make(chan struct{})
		}
		close(e.stopCh)
	}
	e.mu.Unlock()
	joined := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(joined)
	}()
	select {
	case <-joined:
		return nil
	case <-ctx.Done():
		// Prefer a completed join if cancellation raced it.
		select {
		case <-joined:
			return nil
		default:
			return fmt.Errorf("runview: event tailers not joined: %w", ctx.Err())
		}
	}
}

// stopEventTailers stops and joins the service's events tailers; a join
// deadline is reported, not hidden.
func (s *Service) stopEventTailers(ctx context.Context) {
	if err := s.eventTailers.stop(ctx); err != nil {
		s.logger.Warn("events tailers: shutdown cleanup not joined: %v", err)
	}
}

// joinSignalledEventTailers joins the service's events tailers whose own end
// signal closed — those its subscribers released — and leaves the others
// running; a join deadline is reported, not hidden.
func (s *Service) joinSignalledEventTailers(ctx context.Context) {
	if err := s.eventTailers.joinSignalled(ctx); err != nil {
		s.logger.Warn("events tailers: released tailers not joined: %v", err)
	}
}

// startObservedEventSource starts the ID-keyed events tailer AND the run's
// alert registration as one step: the registration precedes any event of
// that origin (capture ordering, §7). It replaces the bare startEventSource
// calls of the detached launch/resume and reattach paths, whose
// terminations release through closeRunAndReleaseAlerts. A registration
// failure degrades to a warning — alerts stay off for the run, its event
// bridging is unaffected.
func startObservedEventSource(s *Service, runID string, done <-chan struct{}, ctx context.Context) {
	release, err := s.registerRunAlertOrigin(ctx, runID)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("runview: alert registration of %s: %v — alerts stay off for this run", runID, err)
		}
	}
	// The producer's bail ends with its tailer — including a tailer stopped
	// by its last subscriber, never by the run's own terminal (that pairing
	// is closeRunAndReleaseAlerts, and it is idempotent with this one).
	if err := startEventSource(s, runID, done, release); err != nil {
		if s.logger != nil {
			s.logger.Warn("runview: events tailer of %s: %v — the run's events are not bridged", runID, err)
		}
		if release != nil {
			release()
		}
	}
}

// closeRunAndReleaseAlerts is the termination pairing of every producer
// path (the spawnRun defer, a detached runner's exit, a reattached
// runner's exit): the broker forgets the run ID and the alert
// registration's epoch ends with it.
func (s *Service) closeRunAndReleaseAlerts(runID string) {
	s.broker.CloseRun(runID)
	if s.alertManager != nil {
		// The run is over: every bail still held for it closes — no holder
		// outlives its run (a paused producer's bail included).
		s.alertManager.ReleaseRun(runID)
	}
}
