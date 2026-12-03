package runview

import (
	"context"
	"errors"
	"fmt"

	"github.com/SocialGouv/iterion/pkg/store"
)

// ErrRunHeldWarm refuses a mutation of a paused run its runner still holds
// warm (ADR-183) and could not park in time: a live sandbox serves the run,
// and a rewind under it would race its teardown. Retry once the park lands.
var ErrRunHeldWarm = errors.New("run is held warm by its runner")

// warmParker is the cloud publisher's park of a warm hold
// (cloudpublisher.Publisher.ParkWarmHold).
type warmParker interface {
	ParkWarmHold(ctx context.Context, runID string) error
}

// parkWarmBeforeMutation parks a warm-held run and returns it as the park
// left it. A deployment that cannot park — none holds runs warm then, but a
// stale hold may still read live until its until — refuses with
// ErrRunHeldWarm rather than mutate under a live sandbox.
func (s *Service) parkWarmBeforeMutation(ctx context.Context, run *store.Run) (*store.Run, error) {
	parker, ok := s.publisher.(warmParker)
	if !ok {
		return nil, fmt.Errorf("%w: run %s, until %s", ErrRunHeldWarm, run.ID, run.WarmHold.Until.Format("15:04:05Z07:00"))
	}
	if err := parker.ParkWarmHold(ctx, run.ID); err != nil {
		return nil, err
	}
	_, parked, err := store.ObserveRun(ctx, s.store, run.ID)
	if err != nil {
		return nil, fmt.Errorf("load run after its park: %w", err)
	}
	return parked, nil
}
