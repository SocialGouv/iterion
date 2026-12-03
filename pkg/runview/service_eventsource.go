package runview

import (
	"context"
	"fmt"
	"sync"
)

// fileSrcHandle tracks a refcounted events.jsonl tailer started on
// demand for a run that is NOT produced in this process — e.g. a
// dispatcher-spawned in-process run, whose runtime observer bridges
// events to the dispatcher heartbeat (pkg/dispatcher/engine_runner.go)
// rather than to this service's broker. Multiple WS subscribers to the
// same run share one tailer; it stops when the last one releases.
type fileSrcHandle struct {
	refs int
	done chan struct{}
	// releaseAlerts releases the alert registration the first holder took
	// with this tailer; nil when none was taken (no registry).
	releaseAlerts func()
	// buf is the log buffer a run.log tailer feeds (ensureLogSource), the
	// one its last release drops; nil for an events tailer.
	buf *RunLogBuffer
}

// ensureEventSource guarantees a file-backed event tailer is feeding
// the broker for runID, bridging events.jsonl -> broker so WS
// subscribers receive LIVE events for runs this process didn't launch
// in-process. Returns a release func the caller MUST invoke exactly
// once when its subscription ends; the tailer is stopped — and the
// run's alert registration released — when the last holder releases.
// Once the service's Stop or Drain stopped its events tailers, the call
// fails with errEventTailersStopped, for a held run as for a new one.
//
// The first holder also registers the run's alert origin: the capture
// uses ctx, so on a bound context a capture failure fails the subscribe
// (alerts disabled honestly for that subscription — never a legacy
// degradation, R3); the registration's release is paired with the
// tailer's last release.
//
// Only call this for runs whose in-process runtime observer does NOT
// already publish to the broker — i.e. guard with !s.Active(runID) in
// local same-store mode. For in-process Launch runs the broker is fed
// directly (service_launch.go), so a file tailer would double-publish
// (harmless for the seq-dedup'd WS layer, but wasteful).
func (s *Service) ensureEventSource(ctx context.Context, runID string) (release func(), err error) {
	s.fileSrcMu.Lock()
	// A stopped service bridges nothing: a run held before the stop keeps its
	// handle, whose tailer the stop ended, so a new holder is refused here
	// rather than handed a source that never delivers.
	if err := s.eventTailers.admitting(); err != nil {
		s.fileSrcMu.Unlock()
		return nil, fmt.Errorf("runview: events tailer of %s: %w", runID, err)
	}
	if s.fileSrcs == nil {
		s.fileSrcs = make(map[string]*fileSrcHandle)
	}
	h := s.fileSrcs[runID]
	if h == nil {
		rel, regErr := s.registerRunAlertOrigin(ctx, runID)
		if regErr != nil {
			s.fileSrcMu.Unlock()
			return nil, fmt.Errorf("runview: alert registration of %s: %w", runID, regErr)
		}
		h = &fileSrcHandle{done: make(chan struct{}), releaseAlerts: rel}
		if err := startEventSource(s, runID, h.done, nil); err != nil {
			s.fileSrcMu.Unlock()
			rel()
			return nil, fmt.Errorf("runview: events tailer of %s: %w", runID, err)
		}
		s.fileSrcs[runID] = h
	}
	h.refs++
	s.fileSrcMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.fileSrcMu.Lock()
			defer s.fileSrcMu.Unlock()
			cur := s.fileSrcs[runID]
			if cur == nil {
				return
			}
			cur.refs--
			if cur.refs <= 0 {
				close(cur.done)
				delete(s.fileSrcs, runID)
				if cur.releaseAlerts != nil {
					cur.releaseAlerts()
				}
			}
		})
	}, nil
}

// Active reports whether runID is being produced in-process by this
// service's lifecycle manager (a studio / CLI Launch). Dispatcher-
// spawned runs are not registered with the manager and return false —
// which is exactly the signal ensureEventSource keys off.
func (s *Service) Active(runID string) bool {
	return s.manager != nil && s.manager.Active(runID)
}
