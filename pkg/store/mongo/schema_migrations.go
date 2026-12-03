package mongo

import (
	"context"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/migrate"
)

// colSchemaMigrations is the migration ledger: one document per step,
// keyed by the step id. Platform-wide, it carries no tenant.
const colSchemaMigrations = "schema_migrations"

// SchemaMigrations is the Mongo twin of the migration ledger. It needs no
// index beyond _id and creates nothing until the first swap, so reading a
// database that never ran a migration (no collection) is an empty ledger.
type SchemaMigrations struct {
	coll *mongo.Collection
}

var _ migrate.Ledger = (*SchemaMigrations)(nil)

// NewSchemaMigrations returns the ledger of db.
func NewSchemaMigrations(db *mongo.Database) *SchemaMigrations {
	return &SchemaMigrations{coll: db.Collection(colSchemaMigrations)}
}

// Entries implements migrate.Ledger.
func (s *SchemaMigrations) Entries(ctx context.Context) ([]migrate.Entry, error) {
	cur, err := s.coll.Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("store/mongo: read %s: %w", colSchemaMigrations, err)
	}
	var out []migrate.Entry
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("store/mongo: decode %s: %w", colSchemaMigrations, err)
	}
	return out, nil
}

// Entry implements migrate.Ledger.
func (s *SchemaMigrations) Entry(ctx context.Context, stepID string) (migrate.Entry, bool, error) {
	var e migrate.Entry
	err := s.coll.FindOne(ctx, bson.D{{Key: "_id", Value: stepID}}).Decode(&e)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return migrate.Entry{}, false, nil
	}
	if err != nil {
		return migrate.Entry{}, false, fmt.Errorf("store/mongo: read %s/%s: %w", colSchemaMigrations, stepID, err)
	}
	return e, true, nil
}

// Swap implements migrate.Ledger: an insert when prev is absent (a
// duplicate _id is the conflict), otherwise a replace whose filter pins
// the revision, the state and the census fingerprint prev carries.
func (s *SchemaMigrations) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if err := migrate.CheckSwap(prev, next); err != nil {
		return migrate.Entry{}, err
	}
	stored := next.Clone()
	stored.Revision = prev.Revision + 1
	if prev.Revision == 0 {
		if _, err := s.coll.InsertOne(ctx, stored); err != nil {
			if mongo.IsDuplicateKeyError(err) {
				return migrate.Entry{}, fmt.Errorf("%w: %s already recorded", migrate.ErrLedgerConflict, next.StepID)
			}
			return migrate.Entry{}, fmt.Errorf("store/mongo: insert %s/%s: %w", colSchemaMigrations, next.StepID, err)
		}
		return stored, nil
	}
	filter := bson.D{
		{Key: "_id", Value: prev.StepID},
		{Key: "revision", Value: prev.Revision},
		{Key: "state", Value: prev.State},
	}
	if fp := prev.CensusFingerprint(); fp != "" {
		filter = append(filter, bson.E{Key: "census.fingerprint", Value: fp})
	} else {
		filter = append(filter, bson.E{Key: "census", Value: bson.D{{Key: "$exists", Value: false}}})
	}
	res, err := s.coll.ReplaceOne(ctx, filter, stored)
	if err != nil {
		return migrate.Entry{}, fmt.Errorf("store/mongo: replace %s/%s: %w", colSchemaMigrations, next.StepID, err)
	}
	if res.MatchedCount == 0 {
		return migrate.Entry{}, fmt.Errorf("%w: %s is no longer at revision %d state %s", migrate.ErrLedgerConflict, next.StepID, prev.Revision, prev.State)
	}
	return stored, nil
}

// MigrationDatabase is a connection opened for the migration runner.
type MigrationDatabase struct {
	client *mongo.Client
	db     *mongo.Database
}

// OpenMigrationDatabase connects to the database the runner migrates. It
// uses the store's codec registry, so a step decodes documents as the
// store does, and it skips the store's EnsureSchema: a census writes
// nothing, not even an index.
func OpenMigrationDatabase(ctx context.Context, uri, database string) (*MigrationDatabase, error) {
	if uri == "" {
		return nil, errors.New("store/mongo: migration database: URI is required")
	}
	if database == "" {
		return nil, errors.New("store/mongo: migration database: database name is required")
	}
	cli, err := mongo.Connect(options.Client().ApplyURI(uri).SetRegistry(Registry()))
	if err != nil {
		return nil, fmt.Errorf("store/mongo: migration database: connect: %w", err)
	}
	if err := pingPrimary(ctx, cli, defaultPingPolicy); err != nil {
		_ = cli.Disconnect(context.Background())
		return nil, err
	}
	return &MigrationDatabase{client: cli, db: cli.Database(database)}, nil
}

// DB returns the database.
func (m *MigrationDatabase) DB() *mongo.Database { return m.db }

// Close disconnects.
func (m *MigrationDatabase) Close(ctx context.Context) error { return m.client.Disconnect(ctx) }
