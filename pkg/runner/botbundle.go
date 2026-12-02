package runner

import (
	"context"
	"fmt"
	"os"

	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/store"
)

// materializeBotBundle first verifies and materializes an immutable snapshot.
// Only a legacy ref without one rebuilds a STORED bot bundle (team-authored or
// platform override) from the botsource store into the pod's ephemeral
// scratch (os.MkdirTemp → the emptyDir every other runner temp write uses)
// and opens it as the run's bundle. The dir is a re-derivable cache: a
// redelivery re-materializes from the same authority.
//
// The version check is the anti-drift guard: the publisher resolved and
// compiled THIS row version at launch, so a row that moved (or vanished)
// under the queued message must fail the attempt explicitly — pairing the
// message's IR with newer skills/prompts is the silent-wrong-result façade.
// The caller routes the error through nak/redelivery; an operator's resume
// re-resolves the current version end-to-end and self-heals. A frozen
// re-admission (a capacity or usage-window park's, runview.FrozenResume)
// never reaches the legacy rebuild: it carries the parked delivery's
// snapshot, stored out of band under its content-addressed key.
func (r *Runner) materializeBotBundle(ctx context.Context, ref *queue.BotBundleRef) (*bundle.Bundle, func(), error) {
	if ref.SnapshotDigest != "" || len(ref.Snapshot) > 0 || ref.SnapshotRef != nil {
		body := ref.Snapshot
		if ref.SnapshotRef != nil {
			if len(body) > 0 {
				return nil, nil, fmt.Errorf("snapshot has both inline and stored payload")
			}
			blobs := store.AsIRBlobStore(r.cfg.Store)
			if blobs == nil {
				return nil, nil, fmt.Errorf("snapshot blob store unavailable")
			}
			var err error
			body, err = blobs.GetIRBlob(ctx, ref.SnapshotRef.StorageKey)
			if err != nil {
				return nil, nil, fmt.Errorf("fetch snapshot: %w", err)
			}
		}
		snapshot, err := bundle.DecodeSnapshot(body, ref.SnapshotDigest)
		if err != nil {
			return nil, nil, err
		}
		dir, cleanup, err := snapshot.Materialize()
		if err != nil {
			return nil, nil, err
		}
		// The snapshot's entry is the launched file (Snapshot.EntryPath):
		// main.bot for a canonical bundle, but a promoted sibling entry or
		// the loose catalogue file the snapshot froze alone (#1896) is the
		// main this run compiles — opening for main.bot would refuse the
		// dir.
		b, err := bundle.OpenDirEntry(dir, snapshot.EntryPath())
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		return b, cleanup, nil
	}
	if r.cfg.BotSources == nil {
		return nil, nil, fmt.Errorf("no bot-source store wired (the message names a stored bundle this runner cannot fetch)")
	}
	tctx := store.WithTenant(ctx, ref.TenantID)
	bs, err := r.cfg.BotSources.GetBySlug(tctx, ref.TenantID, ref.Slug)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch: %w (deleted since launch? resume re-resolves the current bot)", err)
	}
	if bs.Version != ref.Version {
		return nil, nil, fmt.Errorf("version drift: store has v%d, launch resolved v%d — a push landed after this launch; resume to pick up the current version", bs.Version, ref.Version)
	}
	dir, err := os.MkdirTemp("", "iterion-bot-bundle-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := botsource.MaterializeStored(dir, bs.Files); err != nil {
		cleanup()
		return nil, nil, err
	}
	b, err := bundle.OpenDir(dir)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("open materialized bundle: %w", err)
	}
	return b, cleanup, nil
}
