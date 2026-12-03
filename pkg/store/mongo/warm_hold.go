package mongo

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/store"
)

var _ store.WarmHoldStore = (*Store)(nil)

// SetWarmHold is the Mongo twin of store.FilesystemRunStore.SetWarmHold: one
// conditional update, written only while the run is paused at the
// interaction the hold names. A version bump fences stale SaveRun copies.
func (s *Store) SetWarmHold(ctx context.Context, runID string, hold store.WarmHold) (bool, error) {
	if err := store.ValidateWarmHold(hold); err != nil {
		return false, err
	}
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": runID, "status": string(store.RunStatusPausedWaitingHuman)}))
	if hold.InteractionID != "" {
		filter["checkpoint.interaction_id"] = hold.InteractionID
	}
	update := bson.M{"$set": bson.M{"warm_hold": hold, "updated_at": time.Now().UTC()}}
	res, err := s.updateRunMetadata(ctx, runID, filter, versionRunUpdate(update))
	if err != nil {
		return false, fmt.Errorf("store/mongo: set warm hold on run %s: %w", runID, err)
	}
	return res.MatchedCount == 1, nil
}

// ClearWarmHold removes the hold taken at since, and only that one.
func (s *Store) ClearWarmHold(ctx context.Context, runID string, since time.Time) error {
	filter := notDeleted(withTenantFilter(ctx, bson.M{"_id": runID, "warm_hold.since": since}))
	update := bson.M{"$unset": bson.M{"warm_hold": ""}, "$set": bson.M{"updated_at": time.Now().UTC()}}
	if _, err := s.updateRunMetadata(ctx, runID, filter, versionRunUpdate(update)); err != nil {
		return fmt.Errorf("store/mongo: clear warm hold on run %s: %w", runID, err)
	}
	return nil
}

// warmHoldRow is the projection ListWarmHolds reads.
type warmHoldRow struct {
	ID       string          `bson:"_id"`
	TenantID string          `bson:"tenant_id"`
	WarmHold *store.WarmHold `bson:"warm_hold"`
}

// ListWarmHolds reads across tenants, deliberately without withTenantFilter:
// the eviction serves the fleet's capacity, which every team shares. The
// warm_hold_pool_since index serves it.
func (s *Store) ListWarmHolds(ctx context.Context, pool string, now time.Time) ([]store.WarmHoldRef, error) {
	filter := notDeleted(bson.M{
		// Named literally: the warm_hold_pool_since index is partial on it,
		// and a query serves from a partial index only when it implies the
		// index's filter.
		"warm_hold":       bson.M{"$exists": true},
		"status":          string(store.RunStatusPausedWaitingHuman),
		"warm_hold.pool":  pool,
		"warm_hold.until": bson.M{"$gt": now},
	})
	if pool == "" {
		// A hold of the default pool omits its pool field.
		filter["warm_hold.pool"] = bson.M{"$in": bson.A{"", nil}}
	}
	opts := options.Find().
		SetProjection(bson.M{"_id": 1, "tenant_id": 1, "warm_hold": 1}).
		SetSort(bson.D{{Key: "warm_hold.since", Value: 1}, {Key: "_id", Value: 1}})
	cur, err := s.runs.Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("store/mongo: list warm holds: %w", err)
	}
	defer cur.Close(ctx)
	var refs []store.WarmHoldRef
	for cur.Next(ctx) {
		var row warmHoldRow
		if err := cur.Decode(&row); err != nil {
			return nil, fmt.Errorf("store/mongo: decode warm hold: %w", err)
		}
		if row.WarmHold == nil {
			return nil, fmt.Errorf("store/mongo: run %s listed as held warm without a hold", row.ID)
		}
		refs = append(refs, store.WarmHoldRef{RunID: row.ID, TenantID: row.TenantID, Hold: *row.WarmHold})
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("store/mongo: warm holds cursor: %w", err)
	}
	store.SortWarmHolds(refs)
	return refs, nil
}
