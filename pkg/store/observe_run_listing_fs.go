package store

import (
	"context"
	"fmt"
	"os"
)

var _ runListingHeaderObserver = (*FilesystemRunStore)(nil)

// observeRunListingHeader is the filesystem store's header observation for a
// listing's read of one record (ObserveListedRun): run.json read once, its
// header parsed, without the run's write lock. A run.json is replaced by an
// atomic rename (WriteFileAtomic), so the bytes read are one incarnation's
// whole document. A listing therefore never waits on a writer holding the
// lock, reads a store this process cannot write, and creates no lock file in
// the store it lists.
//
// The verdicts are ObserveRunDataHeader's: an absent run.json is ErrRunDeleted
// beside the deletion marker and ErrRunNotFound otherwise, and a record whose
// deletion marker sits beside it is ErrRunDeleted. ObserveRun validates the
// header and the load it makes next compares the header it reads with this
// one.
func (s *FilesystemRunStore) observeRunListingHeader(ctx context.Context, id string) (RunDataHeader, error) {
	if ctx == nil {
		return RunDataHeader{}, ErrInvalidRunDataIdentity
	}
	if err := ctx.Err(); err != nil {
		return RunDataHeader{}, err
	}
	if err := sanitizePathComponent("run ID", id); err != nil {
		return RunDataHeader{}, err
	}
	raw, err := os.ReadFile(s.runJSONPath(id))
	if err != nil {
		if os.IsNotExist(err) {
			if deleted := s.guardNotDeleted(id); deleted != nil {
				return RunDataHeader{}, deleted
			}
			return RunDataHeader{}, fmt.Errorf("store: observe run %s: %w: %w", id, ErrRunNotFound, err)
		}
		return RunDataHeader{}, err
	}
	h, err := RunDataHeaderFromJSON(ctx, raw)
	if err != nil {
		return RunDataHeader{}, err
	}
	if err := s.guardNotDeleted(id); err != nil {
		return RunDataHeader{}, err
	}
	return h, nil
}
