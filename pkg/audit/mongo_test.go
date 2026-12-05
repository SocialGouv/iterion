package audit

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/internal/mongotest"
)

// TestMongoStore runs the shared suite against a real Mongo (same
// gating as the pkg/store/mongo conformance harness).
func TestMongoStore(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo audit suite")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_audit_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		drop, dropCancel := mongotest.TeardownCtx()
		defer dropCancel()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	if err := EnsureSchema(ctx, db); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if err := EnsureSchema(ctx, db); err != nil {
		t.Fatalf("EnsureSchema (second): %v", err)
	}
	t.Run("resource page avoids tenant scan", func(t *testing.T) {
		rows := make([]any, 1001)
		now := time.Now().UTC()
		for i := range rows {
			id := "other"
			if i == 0 {
				id = "rare"
			}
			rows[i] = bson.M{"tenant_id": "query-plan", "scope": ScopeTenant, "target": "forge_integration", "target_id": id, "created_at": now.Add(time.Duration(i) * time.Second)}
		}
		if _, err := db.Collection(colAudit).InsertMany(ctx, rows); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"rare", "absent"} {
			var explain struct {
				Stats struct {
					Returned  int64 `bson:"nReturned"`
					Documents int64 `bson:"totalDocsExamined"`
				} `bson:"executionStats"`
			}
			command := bson.D{{Key: "explain", Value: bson.D{
				{Key: "find", Value: colAudit},
				{Key: "filter", Value: bson.M{"tenant_id": "query-plan", "scope": ScopeTenant, "target": "forge_integration", "target_id": id}},
				{Key: "sort", Value: bson.D{{Key: "created_at", Value: -1}}},
				{Key: "limit", Value: 25},
			}}, {Key: "verbosity", Value: "executionStats"}}
			if err := db.RunCommand(ctx, command).Decode(&explain); err != nil {
				t.Fatal(err)
			}
			want := int64(0)
			if id == "rare" {
				want = 1
			}
			if explain.Stats.Returned != want || explain.Stats.Documents > 2 {
				t.Fatalf("resource %s: returned %d, examined %d documents; want %d without a tenant scan", id, explain.Stats.Returned, explain.Stats.Documents, want)
			}
		}
	})
	runStoreSuite(t, NewMongoStore(db))
}
