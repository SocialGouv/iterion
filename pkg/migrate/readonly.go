package migrate

import (
	"context"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ErrReadOnly is the refusal of a write attempted through a census or
// verify handle.
var ErrReadOnly = errors.New("migrate: read-only handle refuses a write")

// ReadDB is the read-only database handle Census and Verify receive. It
// exposes reads only and never the *mongo.Database behind it, so the
// write methods of the driver are out of reach; the one read that can
// write, an aggregation ending in $out or $merge, is refused before it
// leaves the process.
type ReadDB struct {
	db *mongo.Database
}

// Name returns the database name.
func (r *ReadDB) Name() string { return r.db.Name() }

// Collection returns a read-only handle on one collection. A collection
// that does not exist reads as empty, as in the driver.
func (r *ReadDB) Collection(name string) *ReadCollection {
	return &ReadCollection{coll: r.db.Collection(name)}
}

// ListCollectionNames lists the database's collections.
func (r *ReadDB) ListCollectionNames(ctx context.Context, filter any) ([]string, error) {
	return r.db.ListCollectionNames(ctx, filter)
}

// ReadCollection is the read-only collection handle.
type ReadCollection struct {
	coll *mongo.Collection
}

// Name returns the collection name.
func (c *ReadCollection) Name() string { return c.coll.Name() }

// Find runs a find.
func (c *ReadCollection) Find(ctx context.Context, filter any, opts ...options.Lister[options.FindOptions]) (*mongo.Cursor, error) {
	return c.coll.Find(ctx, filter, opts...)
}

// FindOne runs a find limited to one document.
func (c *ReadCollection) FindOne(ctx context.Context, filter any, opts ...options.Lister[options.FindOneOptions]) *mongo.SingleResult {
	return c.coll.FindOne(ctx, filter, opts...)
}

// CountDocuments counts the documents matching filter.
func (c *ReadCollection) CountDocuments(ctx context.Context, filter any, opts ...options.Lister[options.CountOptions]) (int64, error) {
	return c.coll.CountDocuments(ctx, filter, opts...)
}

// Distinct returns the distinct values of one field.
func (c *ReadCollection) Distinct(ctx context.Context, field string, filter any, opts ...options.Lister[options.DistinctOptions]) *mongo.DistinctResult {
	return c.coll.Distinct(ctx, field, filter, opts...)
}

// Aggregate runs a pipeline that writes nothing. The pipeline is typed so
// every stage can be read before the call: a $out or $merge stage is
// refused with ErrReadOnly. The server refuses both inside $lookup,
// $unionWith and $facet sub-pipelines, so the top level is where a write
// can appear.
func (c *ReadCollection) Aggregate(ctx context.Context, pipeline mongo.Pipeline, opts ...options.Lister[options.AggregateOptions]) (*mongo.Cursor, error) {
	if err := readOnlyPipeline(pipeline); err != nil {
		return nil, fmt.Errorf("aggregate on %s: %w", c.coll.Name(), err)
	}
	return c.coll.Aggregate(ctx, pipeline, opts...)
}

// readOnlyPipeline refuses a pipeline carrying a writing stage.
func readOnlyPipeline(pipeline mongo.Pipeline) error {
	for i, stage := range pipeline {
		for _, e := range stage {
			switch e.Key {
			case "$out", "$merge":
				return fmt.Errorf("%w: stage %d is %s", ErrReadOnly, i, e.Key)
			}
		}
	}
	return nil
}
