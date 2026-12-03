package runner

import (
	"context"
	"fmt"

	"github.com/SocialGouv/iterion/internal/retryprobetest"
	"github.com/SocialGouv/iterion/pkg/store"
)

// heldRunHeader is the header a store observes for the run a test fake holds
// in memory (the read door, store.ObserveRun, observes it before it loads):
// the run's own identity, absent when the fake holds none, refused on a
// cancelled context as the fake's LoadRun is.
func heldRunHeader(ctx context.Context, id string, held *store.Run) (store.RunDataHeader, error) {
	if err := ctx.Err(); err != nil {
		return store.RunDataHeader{}, err
	}
	if held == nil {
		return store.RunDataHeader{}, fmt.Errorf("store: observe run %s: %w", id, store.ErrRunNotFound)
	}
	return store.RunDataHeader{RunID: held.ID, Format: store.ValueFormat(held.FormatVersion), Protocol: held.DataProtocol, BirthID: held.BirthID}, nil
}

// probeDocStore serves the read door over a retryprobetest store: the header
// observed is the one of the document the store holds.
type probeDocStore struct{ *retryprobetest.Store }

func (s probeDocStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	return heldRunHeader(ctx, id, s.Doc())
}
