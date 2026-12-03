package mongo

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/SocialGouv/iterion/pkg/store"
)

// The listing's status filter, isolated: every transition the store knows
// clears a hold (the conformance proves it), so this document is written
// behind the store's back — a hold left on a run that no longer waits, as a
// future transition that forgot the field would leave it. The eviction must
// never be handed a run no runner holds.
func TestListWarmHoldsReadsOnlyRunsStillPaused(t *testing.T) {
	s := correctionMongoStore(t)
	ctx, cancel := context.WithTimeout(retryCtx(), 20*time.Second)
	defer cancel()
	now := time.Now().UTC().Truncate(time.Millisecond)
	hold := store.WarmHold{Since: now, Until: now.Add(15 * time.Minute), NodeID: "approval", InteractionID: "i-1", PauseSeq: 3}
	for _, id := range []string{"held", "left"} {
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateRunStatus(ctx, id, store.RunStatusRunning, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.PauseRun(ctx, id, &store.Checkpoint{NodeID: "approval", InteractionID: "i-1"}); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.SetWarmHold(ctx, id, hold); err != nil || !ok {
			t.Fatalf("hold %s: ok=%v err=%v", id, ok, err)
		}
	}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": "left"}, bson.M{"$set": bson.M{"status": string(store.RunStatusRunning)}}); err != nil {
		t.Fatal(err)
	}
	refs, err := s.ListWarmHolds(ctx, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].RunID != "held" {
		t.Fatalf("listed %+v, want only the run still paused", refs)
	}
}
