package platformcfg

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/internal/mongotest"
	"github.com/SocialGouv/iterion/pkg/runpolicy"
)

// The run-policy record CASes on its updated_at like every family: the
// stampUpdatedAt and updatedAtOf arms are what make the first write's
// `$exists:false` filter and a later matching stamp agree. The Mongo twin is
// the one that reddens under a dropped arm (an unstamped record marshals a
// zero updated_at the filter never matches).
func TestRunPolicyRecord_CASConformance(t *testing.T) {
	window := "5m"
	newRec := func() RunPolicyRecord {
		return RunPolicyRecord{Policy: &runpolicy.Policy{HumanPauseWarm: &window}, UpdatedBy: "tester"}
	}
	mem := NewMemoryStore[RunPolicyRecord]()
	if wrote, err := mem.PutIfUnchanged(context.Background(), newRec(), time.Time{}); err != nil || !wrote {
		t.Fatalf("memory first write: wrote=%v err=%v", wrote, err)
	}
	cur, _ := mem.Get(context.Background())
	if cur == nil || cur.UpdatedAt.IsZero() {
		t.Fatalf("memory write left no stamp: %+v", cur)
	}
	if wrote, err := mem.PutIfUnchanged(context.Background(), newRec(), time.Time{}); err != nil || wrote {
		t.Fatalf("memory stale stamp must lose: wrote=%v err=%v", wrote, err)
	}

	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo CAS suite")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_runpolicy_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		drop, dropCancel := mongotest.TeardownCtx()
		defer dropCancel()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	mg := NewMongoScoped[RunPolicyRecord](db, ColRunPolicies, runpolicy.BotScopeID("t1", "approver"))
	if wrote, err := mg.PutIfUnchanged(ctx, newRec(), time.Time{}); err != nil || !wrote {
		t.Fatalf("mongo first write: wrote=%v err=%v", wrote, err)
	}
	got, err := mg.Get(ctx)
	if err != nil || got == nil || got.Policy == nil || got.Policy.HumanPauseWarm == nil || *got.Policy.HumanPauseWarm != window {
		t.Fatalf("mongo read back %+v (err %v)", got, err)
	}
	if wrote, err := mg.PutIfUnchanged(ctx, newRec(), got.UpdatedAt); err != nil || !wrote {
		t.Fatalf("mongo matching write: wrote=%v err=%v", wrote, err)
	}
	if wrote, err := mg.PutIfUnchanged(ctx, newRec(), time.Time{}); err != nil || wrote {
		t.Fatalf("mongo stale zero stamp must lose: wrote=%v err=%v", wrote, err)
	}
}
