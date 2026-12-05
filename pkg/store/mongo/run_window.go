package mongo

import (
	"context"
	"fmt"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/store"
)

var _ store.RunWindowObservingStore = (*Store)(nil)

// runWindowSort is the listing order: newest first, the id breaking ties so
// the order is total and a keyset page boundary is reproducible. The
// created_id_desc index (EnsureSchema) hands it back without a sort stage.
var runWindowSort = bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}

// runWindowBatch caps the limit of each Find a window sends when no index
// holds its matches in the listing order (batchedWindow). The planner's
// trial runs every candidate plan until one returns 101 documents or ends:
// above that, a newest-first scan that finds the first 101 matches among the
// newest runs wins the trial, then walks the rest of the collection for
// matches a narrower index (updated_desc for a recent `since`, status_created
// for a cross-tenant status) holds in a few hundred keys. At 100 the scan
// wins only by filling its own limit, which is the cheap case.
//
// Every other window sends its limit in one Find. A Find of a shape the plan
// cache holds runs the cached plan, whichever earlier call (of any tenant)
// left it, and Mongo replans it only past ten times the works it recorded: a
// second batch of a team's window could run the plan another tenant's window
// chose (run_window_traps_test.go measures that, warm).
const runWindowBatch = 100

// windowBound is a keyset position in runWindowSort. createdAt and id are
// either Go values (a caller's RunKey) or the raw BSON values of the last
// document a previous read returned; inclusive drops the id arm and keeps
// every run at or before createdAt.
type windowBound struct {
	createdAt any
	id        any
	inclusive bool
}

// ObserveRunWindow answers a listing window with one indexed Find
// (store.RunWindowObservingStore). Each document is read as one listed record
// (observeWindowRecord): the header it holds is bound before its data is
// decoded, by decodeRunValueRecord — the very decode LoadRun runs — under that
// binding, and listingRecord applies LoadRun's refusals. A protocol-1 run is
// listed with its observation; a document ObserveRun would refuse comes back
// as a SkippedRun, never as a record and never as a failure of the page.
//
// A window continues from the last document it saw until it holds w.Limit
// records or the collection is exhausted — the continuation that covers the
// slots skipped documents consumed; a batchedWindow also asks at most
// runWindowBatch documents per Find. A window with no limit is one stream.
func (s *Store) ObserveRunWindow(ctx context.Context, w store.RunWindow) ([]store.ListedRun, []store.SkippedRun, error) {
	if w.Limit < 0 {
		return nil, nil, fmt.Errorf("store/mongo: list run window: negative limit %d", w.Limit)
	}
	out := []store.ListedRun{}
	var skipped []store.SkippedRun
	bound := keyBound(w.Before)
	for {
		want := 0
		if w.Limit > 0 {
			want = w.Limit - len(out)
			if batchedWindow(ctx, w) {
				want = min(want, runWindowBatch)
			}
		}
		filter, opts := runWindowQuery(ctx, w, bound, want)
		seen, last, err := s.readRunWindow(ctx, filter, opts, &out, &skipped)
		if err != nil {
			return nil, nil, err
		}
		if want == 0 || seen < want || len(out) >= w.Limit {
			return out, skipped, nil
		}
		if last == nil {
			return out, skipped, nil
		}
		bound = last
	}
}

// batchedWindow reports whether w reads in Finds of at most runWindowBatch:
// whenever no index serves both its filter and the listing order. A `since`
// window always (updated_at leads no listing-order index); a status or
// workflow window that no tenant leads — the cross-tenant view, or a tenant
// set naming the tenant-less runs, which no partial tenant index holds —
// because only the tenant-led indexes hold a status or a workflow in that
// order.
func batchedWindow(ctx context.Context, w store.RunWindow) bool {
	if !w.Since.IsZero() {
		return true
	}
	if w.Status == "" && w.Workflow == "" {
		return false
	}
	return !tenantLedWindow(ctx, w)
}

// tenantLedWindow reports whether every run w can answer carries one of a
// known set of tenants: the context's own, or a tenant set without the
// tenant-less member.
func tenantLedWindow(ctx context.Context, w store.RunWindow) bool {
	if id, ok := store.TenantFromContext(ctx); ok && id != "" {
		return true
	}
	return len(w.TenantIDs) > 0 && !slices.Contains(w.TenantIDs, "")
}

// readRunWindow drains one Find into out / skipped and reports how many
// documents it saw and the keyset position of the last one.
func (s *Store) readRunWindow(ctx context.Context, filter bson.M, opts *options.FindOptionsBuilder, out *[]store.ListedRun, skipped *[]store.SkippedRun) (int, *windowBound, error) {
	cur, err := s.runs.Find(ctx, filter, opts)
	if err != nil {
		return 0, nil, fmt.Errorf("store/mongo: list run window: %w", err)
	}
	defer cur.Close(ctx)
	seen := 0
	var last *windowBound
	for cur.Next(ctx) {
		seen++
		raw := cur.Current
		idValue := cloneRawValue(raw.Lookup("_id"))
		createdValue, hasCreated := raw.Lookup("created_at"), true
		if createdValue.Type == 0 {
			hasCreated = false
		}
		if hasCreated {
			last = &windowBound{createdAt: cloneRawValue(createdValue), id: idValue}
		} else {
			// Nothing sorts below a missing created_at in descending order and
			// no bound can name it: the read that returned it reached the end.
			last = nil
		}
		id, ok := idValue.StringValueOK()
		if !ok {
			*skipped = append(*skipped, store.SkippedRun{ID: idValue.String(), Err: store.RunMetadataUndecodable(idValue.String(), fmt.Errorf("run _id is BSON %s, not a string", idValue.Type))})
			continue
		}
		listed, err := observeWindowRecord(ctx, id, raw, cur.Decode)
		if err != nil {
			*skipped = append(*skipped, store.SkippedRun{ID: id, Err: err})
			continue
		}
		*out = append(*out, listed)
	}
	if err := cur.Err(); err != nil {
		return 0, nil, fmt.Errorf("store/mongo: list run window: %w", err)
	}
	return seen, last, nil
}

// observeWindowRecord reads one document of a window as a listed record
// (store.ObserveListedRecord): the header is parsed from the document and
// bound, then decodeRunValueRecord decodes the same document under that
// binding and listingRecord applies LoadRun's deleted and schema-version
// refusals. Both read the bytes the cursor returned, so the header and the
// data are one incarnation's, and both run under the context the seam hands
// them, without the binding ctx carries. A document whose header does not
// parse is refused as that decode refuses it, unbound:
// ErrRunMetadataUndecodable.
func observeWindowRecord(ctx context.Context, id string, raw bson.Raw, decodeLegacy func(any) error) (store.ListedRun, error) {
	return store.ObserveListedRecord(ctx, id,
		func(fresh context.Context) (store.RunDataHeader, error) {
			return store.RunDataHeaderFromBSON(fresh, raw)
		},
		func(bound context.Context) (*store.Run, error) {
			r, err := decodeRunValueRecord(bound, id, raw, decodeLegacy)
			if err != nil {
				return nil, err
			}
			return listingRecord(id, r)
		})
}

// cloneRawValue detaches a value from the cursor's buffer, which the next
// document overwrites.
func cloneRawValue(v bson.RawValue) bson.RawValue {
	v.Value = append([]byte(nil), v.Value...)
	return v
}

// keyBound turns a caller's RunKey into a bound. A zero CreatedAt is no bound.
//
// Mongo stores a date to the millisecond. A key whose CreatedAt carries a
// sub-millisecond part sits strictly between two storable instants, so every
// run at or before its millisecond floor is older than it, whatever its id —
// sent as is, the driver would truncate it and the id arm would wrongly drop
// the runs of that floor.
func keyBound(k store.RunKey) *windowBound {
	if k.CreatedAt.IsZero() {
		return nil
	}
	floor := k.CreatedAt.Truncate(time.Millisecond)
	if !floor.Equal(k.CreatedAt) {
		return &windowBound{createdAt: floor, inclusive: true}
	}
	return &windowBound{createdAt: k.CreatedAt, id: k.ID}
}

// ceilMillisecond rounds t up to the next storable instant, so that
// `updated_at >= ceil(t)` over millisecond dates answers exactly what
// `!UpdatedAt.Before(t)` answers in Go.
func ceilMillisecond(t time.Time) time.Time {
	floor := t.Truncate(time.Millisecond)
	if floor.Equal(t) {
		return t
	}
	return floor.Add(time.Millisecond)
}

// runWindowQuery is the exact Find ObserveRunWindow sends for w from bound,
// capped at limit documents (0 = none). Exposed to the plan tests, which
// explain this very query.
func runWindowQuery(ctx context.Context, w store.RunWindow, bound *windowBound, limit int) (bson.M, *options.FindOptionsBuilder) {
	filter := bson.M{}
	var and bson.A
	if w.Status != "" {
		filter["status"] = w.Status
	}
	if w.Workflow != "" {
		filter["workflow_name"] = w.Workflow
	}
	if !w.Since.IsZero() {
		filter["updated_at"] = bson.M{"$gte": ceilMillisecond(w.Since)}
	}
	if len(w.TenantIDs) > 0 {
		// In an $and, never at the top level: withTenantFilter sets the
		// top-level tenant_id to the ctx's tenant and would overwrite the set.
		in := bson.A{}
		for _, id := range w.TenantIDs {
			if id == "" {
				// A run with no tenant stores no tenant_id (omitempty).
				in = append(in, nil, "")
				continue
			}
			in = append(in, id)
		}
		and = append(and, bson.M{"tenant_id": bson.M{"$in": in}})
	}
	if bound != nil {
		if bound.inclusive {
			and = append(and, bson.M{"created_at": bson.M{"$lte": bound.createdAt}})
		} else {
			// The range bounds the index scan; the $or only drops the runs
			// of the bound's own instant at or after its id. The id arm is an
			// aggregation comparison, which orders values of different BSON
			// types as the sort does: a query `_id: {$lt: v}` matches only
			// ids of v's type, so after a document with an ObjectId or a
			// numeric _id it would drop every string-id run of that instant.
			// $literal keeps an id that starts with "$" from being read as a
			// field path.
			and = append(and,
				bson.M{"created_at": bson.M{"$lte": bound.createdAt}},
				bson.M{"$or": bson.A{
					bson.M{"created_at": bson.M{"$lt": bound.createdAt}},
					bson.M{"$expr": bson.M{"$lt": bson.A{"$_id", bson.M{"$literal": bound.id}}}},
				}},
			)
		}
	}
	if len(and) > 0 {
		filter["$and"] = and
	}
	opts := options.Find().SetProjection(listingProjection()).SetSort(runWindowSort)
	if limit > 0 {
		opts.SetLimit(int64(limit))
	}
	return notDeleted(withTenantFilter(ctx, filter)), opts
}
