package mongo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/assistantmission"
	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/connector/intake"
	"github.com/SocialGouv/iterion/pkg/credpool"
	"github.com/SocialGouv/iterion/pkg/dispatcher/boardmongo"
	"github.com/SocialGouv/iterion/pkg/dispatcher/native"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/internal/mongotest"
	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/epoch"
	"github.com/SocialGouv/iterion/pkg/migrate/migratetest"
	"github.com/SocialGouv/iterion/pkg/runwatch"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// censusBackend is migrationBackend with the whole-database snapshot the
// census contract compares before and after a census.
type censusBackend struct{ migrationBackend }

func (b censusBackend) New(t *testing.T) migratetest.Env {
	t.Helper()
	return withCensusSnapshot(b.migrationBackend.New(t))
}

// withCensusSnapshot sets env.Snapshot to a digest of every collection of
// the database, with its documents in _id order.
func withCensusSnapshot(env migratetest.Env) migratetest.Env {
	db := env.Handles.Target().Mongo
	env.Snapshot = func(t *testing.T) string {
		t.Helper()
		ctx, cancel := mongotest.Ctx(t)
		defer cancel()
		names, err := db.ListCollectionNames(ctx, bson.D{})
		if err != nil {
			t.Fatalf("snapshot: list collections: %v", err)
		}
		slices.Sort(names)
		var lines []string
		for _, name := range names {
			cur, err := db.Collection(name).Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
			if err != nil {
				t.Fatalf("snapshot: read %s: %v", name, err)
			}
			h := sha256.New()
			n := 0
			for cur.Next(ctx) {
				h.Write(cur.Current)
				n++
			}
			if err := cur.Err(); err != nil {
				t.Fatalf("snapshot: read %s: %v", name, err)
			}
			_ = cur.Close(ctx)
			lines = append(lines, fmt.Sprintf("%s %d %s", name, n, hex.EncodeToString(h.Sum(nil))))
		}
		return strings.Join(lines, "\n")
	}
	return env
}

func TestPreflightCensus_CensusContract(t *testing.T) {
	migratetest.CensusContract(t, censusBackend{newMigrationBackend(t)})
}

// newCensusStore opens a run store on a throwaway database.
func newCensusStore(t *testing.T) *Store {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo census preflight")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	s, err := New(ctx, Config{URI: uri, Database: "iterion_census_" + bsonNonce(t), Blob: newInMemoryBlob()})
	if err != nil {
		t.Fatalf("mongo New: %v", err)
	}
	t.Cleanup(func() {
		drop, dcancel := mongotest.TeardownCtx()
		defer dcancel()
		_ = s.db.Drop(drop)
		_ = s.Close(drop)
	})
	return s
}

// censusFixtureRun is one run of the fixture: the filesystem census test
// (pkg/migrate/preflight) seeds the same runs.
type censusFixtureRun struct {
	id     string
	status store.RunStatus
	code   store.FailureCode
	inputs map[string]any
}

var censusGating = map[string]any{store.ForgePublishTokenVar: "grant", "pr_url": "https://forge.example/o/r/pull/1"}

var censusFixtureRuns = []censusFixtureRun{
	{id: "r01-running", status: store.RunStatusRunning, inputs: censusGating},
	{id: "r02-running", status: store.RunStatusRunning, inputs: map[string]any{store.ForgePublishTokenVar: "grant"}},
	{id: "r03-human", status: store.RunStatusPausedWaitingHuman},
	{id: "r04-operator", status: store.RunStatusPausedOperator},
	{id: "r05-queued", status: store.RunStatusQueued},
	{id: "r06-resumable", status: store.RunStatusFailedResumable, inputs: censusGating},
	{id: "r07-resumable", status: store.RunStatusFailedResumable, code: store.FailureDLQParked},
	{id: "r08-resumable", status: store.RunStatusFailedResumable},
	{id: "r09-finished", status: store.RunStatusFinished, inputs: censusGating},
	{id: "r10-failed", status: store.RunStatusFailed},
	{id: "r11-cancelled", status: store.RunStatusCancelled},
}

// seedCensusFixture writes the runs through the store, then the records a
// v7.x database holds from before what the cut checks: an event and a run
// counter whose run document is gone, legacy events without a tenant (one
// naming a run, two naming none), two finished child runs (one of a live
// run, one whose parent was deleted), a finished fork with its delegation
// and lineage, a deleted run whose delete stopped after its tombstone, the
// platform's records pointing at a run (seedRunPointers), refresh sessions
// without a lineage, a team without an org and one whose org is gone, and
// memory spaces and documents, some naming no space.
func seedCensusFixture(t *testing.T, s *Store) {
	t.Helper()
	ctx := store.WithIdentity(context.Background(), "team-a", "u1")
	for _, r := range censusFixtureRuns {
		if _, err := s.CreateRun(ctx, r.id, "wf", r.inputs); err != nil {
			t.Fatalf("create %s: %v", r.id, err)
		}
		if err := s.UpdateRunStatusCoded(ctx, r.id, r.status, "", r.code); err != nil {
			t.Fatalf("set %s to %s: %v", r.id, r.status, err)
		}
	}
	if _, err := s.AppendEvent(ctx, "r01-running", store.Event{Type: store.EventRunStarted, RunID: "r01-running"}); err != nil {
		t.Fatal(err)
	}
	// A deleted run: its tombstone stays and is no live run, its records go.
	if _, err := s.CreateRun(ctx, "r12-deleted", "wf", censusGating); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "r12-deleted", store.Event{Type: store.EventRunStarted, RunID: "r12-deleted"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRun(ctx, "r12-deleted"); err != nil {
		t.Fatal(err)
	}
	// A run whose document was lost while its records stayed: two events
	// and its counter, written by the store, then the document removed.
	if _, err := s.CreateRun(ctx, "r14-lost", "wf", nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := s.AppendEvent(ctx, "r14-lost", store.Event{Type: store.EventNodeStarted, RunID: "r14-lost"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.runs.DeleteOne(ctx, bson.M{"_id": "r14-lost"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, "r17-gone-parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ id, parent string }{{"r15-child", "r09-finished"}, {"r16-orphan-child", "r17-gone-parent"}} {
		if _, err := s.CreateChildRun(ctx, c.id, "wf", c.parent, nil); err != nil {
			t.Fatalf("create child %s: %v", c.id, err)
		}
		if err := s.UpdateRunStatus(ctx, c.id, store.RunStatusFinished, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteRun(ctx, "r17-gone-parent"); err != nil {
		t.Fatal(err)
	}
	// A fork forked from the deleted r12-deleted, delegated from the live
	// r09-finished, its lineage rooted at r19-gone, which no run holds.
	if _, err := s.CreateRun(ctx, "r18-fork", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, "r18-fork", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	fork, err := s.LoadRun(ctx, "r18-fork")
	if err != nil {
		t.Fatal(err)
	}
	fork.ForkedFrom = "r12-deleted"
	fork.Delegation = &store.RunDelegation{SourceRunID: "r09-finished", Kind: "repair"}
	fork.ExecutionContext = &store.ExecutionContext{Version: 1, Lineage: store.LineageContext{RootRunID: "r19-gone"}}
	if err := s.SaveRun(ctx, fork); err != nil {
		t.Fatal(err)
	}
	// A delete tombstones the run document first and then sweeps its
	// records: one that stopped in between leaves an event and its counter.
	if _, err := s.CreateRun(ctx, "r20-interrupted", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "r20-interrupted", store.Event{Type: store.EventRunStarted, RunID: "r20-interrupted"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": "r20-interrupted"}, bson.M{"$set": bson.M{"deleted_at": time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), "status": "deleted"}}); err != nil {
		t.Fatal(err)
	}
	seedRunPointers(t, ctx, s)
	// Legacy shapes no current writer produces: inserted as they were.
	for _, legacy := range []bson.M{
		{"run_id": "r01-running", "seq": int64(99), "type": string(store.EventNodeStarted)},
		{"run_id": "", "seq": int64(1), "type": string(store.EventNodeStarted)},
		{"seq": int64(2), "type": string(store.EventNodeStarted)},
	} {
		if _, err := s.events.InsertOne(ctx, legacy); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	sessions := s.db.Collection(auth.SessionsCollectionName)
	for _, sess := range []auth.Session{
		{ID: "s1-pre", UserID: "u1", TokenHash: "h1", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		{ID: "s2-pre-revoked", UserID: "u1", TokenHash: "h2", IssuedAt: now, ExpiresAt: now.Add(time.Hour), RevokedAt: &now},
		{ID: "s3-lineage", UserID: "u1", TokenHash: "h3", IssuedAt: now, ExpiresAt: now.Add(time.Hour), LineageID: "s3-lineage"},
	} {
		if _, err := sessions.InsertOne(ctx, sess); err != nil {
			t.Fatal(err)
		}
	}
	ids := identity.NewMongoStore(s.db)
	for _, o := range []identity.Org{
		{ID: "org-a", Name: "A", CreatedAt: now},
		{ID: "org-b", Name: "B", CreatedAt: now, Status: identity.TeamStatusPendingDeletion},
	} {
		if _, err := ids.CreateOrg(ctx, o); err != nil {
			t.Fatalf("create org %s: %v", o.ID, err)
		}
	}
	for _, tm := range []identity.Team{
		{ID: "team-a", Name: "A", OrgID: "org-a", CreatedAt: now},
		{ID: "team-legacy", Name: "Legacy", CreatedAt: now},
		{ID: "team-orphan", Name: "Orphan", OrgID: "org-gone", CreatedAt: now},
	} {
		if _, err := ids.CreateTeam(ctx, tm); err != nil {
			t.Fatalf("create team %s: %v", tm.ID, err)
		}
	}
	for _, sp := range []memSpaceDoc{
		{ID: "sp-bot", TenantID: "team-a", Visibility: "bot", Name: "m", CreatedAt: now, UpdatedAt: now},
		{ID: "sp-global", Visibility: "global", Name: "g", CreatedAt: now, UpdatedAt: now},
	} {
		if _, err := s.db.Collection(colMemorySpaces).InsertOne(ctx, sp); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []memDoc{
		{ID: memDocID{SpaceID: "sp-bot", Path: "a.md"}, TenantID: "team-a", SpaceID: "sp-bot", Path: "a.md", Size: 10, Revision: 2, Content: []byte("0123456789"), UpdatedAt: now},
		{ID: memDocID{SpaceID: "sp-bot", Path: "b.md"}, TenantID: "team-a", SpaceID: "sp-bot", Path: "b.md", Size: 5, Revision: 1, Content: []byte("01234"), UpdatedAt: now},
		{ID: memDocID{SpaceID: "sp-global", Path: "c.md"}, SpaceID: "sp-global", Path: "c.md", Size: 3, Revision: 1, Content: []byte("012"), UpdatedAt: now},
		{ID: memDocID{SpaceID: "sp-gone", Path: "d.md"}, TenantID: "team-a", SpaceID: "sp-gone", Path: "d.md", Size: 1, Revision: 1, Content: []byte("0"), UpdatedAt: now},
	} {
		if _, err := s.db.Collection(colMemoryDocs).InsertOne(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	// Two documents naming no space: an empty space_id and none at all,
	// which the census reads as one space.
	for _, d := range []bson.M{
		{"_id": bson.M{"space_id": "", "path": "e.md"}, "space_id": "", "path": "e.md", "size": int64(2), "revision": int64(1)},
		{"_id": bson.M{"path": "f.md"}, "path": "f.md", "size": int64(3), "revision": int64(1)},
	} {
		if _, err := s.db.Collection(colMemoryDocs).InsertOne(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
}

// seedRunPointers writes the platform's records that point at a run, each
// through its owner's store or in its owner's type and collection: one
// pointing at a live run (r01-running), one at a run whose document is gone
// (r14-lost, the deleted r17-gone-parent, r19-gone), and records that leave
// the pointer blank, which point at no run.
func seedRunPointers(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	db := s.DB()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	runSecrets := secrets.NewMongoRunSecretsStore(db)
	leases := credpool.NewMongoLeaseStore(db)
	deliveries := webhooks.NewMongoStores(db).Deliveries
	for _, p := range []struct{ id, run string }{{"live", "r01-running"}, {"gone", "r14-lost"}} {
		if err := runSecrets.Put(ctx, secrets.RunSecretsRecord{ID: "sec-" + p.id, TenantID: "team-a", RunID: p.run}); err != nil {
			t.Fatal(err)
		}
		if err := leases.Put(ctx, credpool.Lease{ID: "lease-" + p.id, RunID: p.run}); err != nil {
			t.Fatal(err)
		}
		if err := deliveries.Insert(ctx, webhooks.Delivery{ID: "delivery-" + p.id, RunID: p.run}); err != nil {
			t.Fatal(err)
		}
	}
	if err := deliveries.Insert(ctx, webhooks.Delivery{ID: "delivery-none"}); err != nil {
		t.Fatal(err)
	}
	// Two pairs of one intake: one launched on a run whose document is
	// gone, one still pending, its run blank.
	pairs := intake.NewMongoStore(db)
	in, _, err := pairs.Accept(ctx, intake.Intake{
		TenantID: "team-a", ConnectionID: "conn", IngressID: "hook", TriggerID: "issue.changed",
		DedupKey: "item-1", Event: []byte(`{"outputs":{},"payload":{}}`), ReceivedAt: now,
	})
	if err != nil {
		t.Fatalf("accept an intake: %v", err)
	}
	if err := pairs.WritePairs(ctx, []intake.Pair{intake.PairFor(in, "sub-launched", now)}); err != nil {
		t.Fatalf("write a pair: %v", err)
	}
	claimedPairs, err := pairs.ClaimPairs(ctx, "census-test", now, time.Hour, 5)
	if err != nil || len(claimedPairs) != 1 {
		t.Fatalf("claim the pair: %v, %v", claimedPairs, err)
	}
	if err := pairs.MarkPairLaunched(ctx, claimedPairs[0].ID, claimedPairs[0].Generation, "r17-gone-parent", now); err != nil {
		t.Fatalf("launch the pair: %v", err)
	}
	if err := pairs.WritePairs(ctx, []intake.Pair{intake.PairFor(in, "sub-pending", now)}); err != nil {
		t.Fatalf("write a pending pair: %v", err)
	}
	watches := runwatch.NewMongoStore(db)
	if err := watches.CreateWatch(ctx, runwatch.Watch{ID: "w1", TenantID: "team-a", TargetRunID: "r01-running", AssistantRunID: "r14-lost"}); err != nil {
		t.Fatal(err)
	}
	for _, ep := range []runwatch.Episode{
		{ID: "e1", WatchID: "w1", TenantID: "team-a", TargetRunID: "r01-running", ObservedRunID: "r14-lost", AssistantRunID: "r01-running"},
		{ID: "e2", WatchID: "w1", TenantID: "team-a", TargetRunID: "r14-lost", AssistantRunID: "r01-running", PausedRunID: "r03-human"},
	} {
		if created, err := watches.CreateEpisode(ctx, ep); err != nil || !created {
			t.Fatalf("create episode %s: created %v, %v", ep.ID, created, err)
		}
	}
	if _, created, err := assistantmission.NewMongoStore(db).CreateOrGet(ctx, assistantmission.Mission{
		ID: "m1", TenantID: "team-a", OperatorID: "u1", InvocationKey: "inv-1", TargetRunID: "r14-lost", AssistantRunID: "r01-running",
	}); err != nil || !created {
		t.Fatalf("create mission: created %v, %v", created, err)
	}
	for _, sub := range []trigger.Subscription{{ID: "sub-live", LastRunID: "r01-running"}, {ID: "sub-gone", LastRunID: "r14-lost"}, {ID: "sub-none"}} {
		if _, err := db.Collection(trigger.SubscriptionsCollectionName).InsertOne(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}
	for _, sb := range []cloudsched.ScheduledBot{{ID: "sched-gone", LastRunID: "r14-lost"}, {ID: "sched-none"}} {
		if _, err := db.Collection(cloudsched.Collection).InsertOne(ctx, sb); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RecordRetryFailure(ctx, "circuit-a", "r14-lost", now, 3, time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"r01-running", "r19-gone"} {
		if _, _, err := watches.EnsureRunObservation(ctx, "w1", "team-a", runwatch.RunObservation{RunID: run, FirstObservedAt: now}, now); err != nil {
			t.Fatalf("observe %s: %v", run, err)
		}
	}
	missions := assistantmission.NewMongoStore(db)
	claimed, ok, err := missions.Claim(ctx, "m1", "census-test", now, time.Hour)
	if err != nil || !ok {
		t.Fatalf("claim mission: claimed %v, %v", ok, err)
	}
	claimed.Receipts = append(claimed.Receipts, assistantmission.ActionReceipt{ID: "rc1", Action: "resume", AssistantRunID: "r19-gone"})
	if _, err := missions.UpdateClaimed(ctx, claimed, "census-test"); err != nil {
		t.Fatalf("record a receipt: %v", err)
	}
	board := boardmongo.New(db, "team-a")
	card, err := board.Create(native.Issue{Title: "card"})
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"r01-running", "r19-gone"} {
		if err := board.SetLastRun(card.ID, run, "/w"); err != nil {
			t.Fatalf("card last run %s: %v", run, err)
		}
	}
	if err := board.SetGaveUp(card.ID, &native.GiveUp{RunID: "r19-gone", Attempts: 3}); err != nil {
		t.Fatalf("card give-up: %v", err)
	}
	if _, err := board.Create(native.Issue{Title: "card without a run"}); err != nil {
		t.Fatal(err)
	}
}

func censusOfMongo(t *testing.T, s *Store) migrate.CensusReport {
	t.Helper()
	h, err := migrate.ForMongo(s.DB())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	rep, err := (&migrate.Runner{Registry: reg, Handles: h}).CensusItems(ctx)
	if err != nil {
		t.Fatalf("census: %v (report %+v)", err, rep)
	}
	return rep
}

func censusItemOf(t *testing.T, rep migrate.CensusReport, id string) migrate.ItemReport {
	t.Helper()
	for _, it := range rep.Items {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("the report has no item %s", id)
	return migrate.ItemReport{}
}

func assertCensusItem(t *testing.T, rep migrate.CensusReport, id string, count int64, breakdown map[string]int64, refs ...string) {
	t.Helper()
	it := censusItemOf(t, rep, id)
	if !it.Applies || it.Fingerprint == "" {
		t.Fatalf("%s: %+v, want an applied census with a fingerprint", id, it)
	}
	if it.Count != count {
		t.Errorf("%s: count %d, want %d (breakdown %v)", id, it.Count, count, it.Breakdown)
	}
	if fmt.Sprint(it.Breakdown) != fmt.Sprint(breakdown) {
		t.Errorf("%s: breakdown %v, want %v", id, it.Breakdown, breakdown)
	}
	if fmt.Sprint(it.Refs) != fmt.Sprint(refs) {
		t.Errorf("%s: refs %v, want %v", id, it.Refs, refs)
	}
}

func TestPreflightCensus_CountsTheFixtureExactly(t *testing.T) {
	s := newCensusStore(t)
	seedCensusFixture(t, s)
	rep := censusOfMongo(t, s)
	assertCensusItem(t, rep, "runs-to-drain", 8, map[string]int64{
		"status:running": 2, "status:paused_waiting_human": 1, "status:paused_operator": 1,
		"status:queued": 1, "status:failed_resumable": 3,
	})
	assertCensusItem(t, rep, "human-queue", 4,
		map[string]int64{"status:paused_waiting_human": 1, "status:failed_resumable": 3},
		"r03-human", "r06-resumable", "r07-resumable", "r08-resumable")
	assertCensusItem(t, rep, "forge-gated-runs", 2,
		map[string]int64{"status:running": 1, "status:failed_resumable": 1},
		"r01-running", "r06-resumable")
	assertCensusItem(t, rep, "dlq-parked-runs", 1, map[string]int64{"status:failed_resumable": 1}, "r07-resumable")
	// r14-lost, r17-gone-parent, r12-deleted, r19-gone, r20-interrupted.
	refs := map[string]int64{"dangling-runs": 5}
	for _, c := range []string{colEvents, colInteractions, colUserMessages, colRunGitMeta, colRunPlans, colRunNotes,
		colRunTurns, colRunLogs, colRunTags, colRouteDecisions, colIncarnationEvents, colIncarnationLogs,
		colIncarnationPlans, colIncarnationNotes, colIncarnationUserMessages, colRunSeq, colCredSlots} {
		refs[c], refs[c+":dangling"] = 0, 0
	}
	refs[colEvents], refs[colEvents+":dangling"] = 7, 5
	refs[colRunSeq], refs[colRunSeq+":dangling"] = 3, 2
	// The runs' links and the platform's pointers: total and dangling per
	// collection.field.
	for label, n := range map[string][2]int64{
		"runs.parent_run_id":                                 {2, 1},
		"runs.forked_from":                                   {1, 1},
		"runs.delegation.source_run_id":                      {1, 0},
		"runs.execution_context.lineage.root_run_id":         {1, 1},
		"assistant_run_watches.observations.run_id":          {2, 1},
		"assistant_missions.receipts.assistant_run_id":       {1, 1},
		boardmongo.IssuesCollection + ".issue.lastrunid":     {1, 1},
		boardmongo.IssuesCollection + ".issue.runs.runid":    {2, 1},
		boardmongo.IssuesCollection + ".issue.gaveup.runid":  {1, 1},
		secrets.RunSecretsCollectionName + ".run_id":         {2, 1},
		"cred_leases.run_id":                                 {2, 1},
		"webhook_deliveries.run_id":                          {2, 1},
		"connector_pairs.run_id":                             {1, 1},
		"assistant_run_watches.target_run_id":                {1, 0},
		"assistant_run_watches.assistant_run_id":             {1, 1},
		"assistant_run_watch_episodes.target_run_id":         {2, 1},
		"assistant_run_watch_episodes.observed_run_id":       {1, 1},
		"assistant_run_watch_episodes.assistant_run_id":      {2, 0},
		"assistant_run_watch_episodes.paused_run_id":         {1, 0},
		"assistant_missions.target_run_id":                   {1, 1},
		"assistant_missions.assistant_run_id":                {1, 0},
		trigger.SubscriptionsCollectionName + ".last_run_id": {2, 1},
		cloudsched.Collection + ".last_run_id":               {1, 1},
		colRetryCircuits + ".last_failure_run_id":            {1, 1},
	} {
		refs[label], refs[label+":dangling"] = n[0], n[1]
	}
	assertCensusItem(t, rep, "run-references", 26, refs)
	if notes := censusItemOf(t, rep, "run-references").Notes; len(notes) != 1 || !strings.Contains(notes[0], "per-run key spaces") {
		t.Errorf("run-references notes %q, want the bucket's per-run key spaces named", notes)
	}
	untenanted := map[string]int64{}
	for _, c := range []string{colRuns, colEvents, colInteractions, colUserMessages, colRunGitMeta, colRunPlans, colRunNotes,
		colRunTurns, colRunLogs, colRunTags, colRouteDecisions, colIncarnationEvents, colIncarnationLogs,
		colIncarnationPlans, colIncarnationNotes, colIncarnationUserMessages} {
		untenanted[c] = 0
	}
	untenanted[colEvents] = 3
	assertCensusItem(t, rep, "untenanted-documents", 3, untenanted)
	assertCensusItem(t, rep, "pre-lineage-sessions", 2, map[string]int64{"revoked": 1, "not-revoked": 1})
	assertCensusItem(t, rep, "orgs", 2, map[string]int64{
		"orgs": 2, "orgs:active": 1, "orgs:pending_deletion": 1,
		"teams": 3, "teams:no-org": 1, "teams:org-missing": 1,
	}, "team-legacy", "team-orphan")
	assertCensusItem(t, rep, "memory-entries", 6, map[string]int64{
		"spaces:bot": 1, "spaces:global": 1,
		"docs:bot": 2, "docs:global": 1, "docs:no-space": 3,
		"bytes:bot": 15, "bytes:global": 3, "bytes:no-space": 6,
	})
	for _, id := range []string{"scratch-banks", "fleet-registry"} {
		if it := censusItemOf(t, rep, id); it.Applies || it.Reason == "" {
			t.Errorf("%s on Mongo: %+v, want not applicable with its reason", id, it)
		}
	}
}

// A database the run store never opened — a mistyped ITERION_MONGO_DB —
// is no store: the census fails, naming its missing runs collection, rather
// than count every item at 0, and creates no database.
func TestPreflightCensus_RefusesADatabaseThatIsNotAStore(t *testing.T) {
	s := newCensusStore(t)
	name := "iterion_census_absent_" + bsonNonce(t)
	h, err := migrate.ForMongo(s.db.Client().Database(name))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	rep, err := (&migrate.Runner{Registry: reg, Handles: h}).CensusItems(ctx)
	if err == nil || !strings.Contains(err.Error(), "has no runs collection") {
		t.Fatalf("census of a database that is not a store: err = %v, want the missing runs collection named", err)
	}
	if rep.Fingerprint != "" {
		t.Fatalf("census of a database that is not a store carries a fingerprint: %+v", rep)
	}
	for _, id := range []string{"runs-to-drain", "human-queue", "forge-gated-runs", "dlq-parked-runs", "run-references"} {
		if it := censusItemOf(t, rep, id); it.Error == "" {
			t.Errorf("%s on a database that is not a store: %+v, want it failed", id, it)
		}
	}
	dbs, err := s.db.Client().ListDatabaseNames(ctx, bson.M{"name": name})
	if err != nil {
		t.Fatal(err)
	}
	if len(dbs) != 0 {
		t.Fatalf("the census created database %s", name)
	}
}

// Same database, same report, and the census writes nothing to it.
func TestPreflightCensus_IsRepeatableAndWritesNothing(t *testing.T) {
	s := newCensusStore(t)
	seedCensusFixture(t, s)
	h, err := migrate.ForMongo(s.DB())
	if err != nil {
		t.Fatal(err)
	}
	env := withCensusSnapshot(migratetest.Env{Handles: h})
	before := migratetest.StoreSnapshot(t, env)
	first, second := censusOfMongo(t, s), censusOfMongo(t, s)
	a, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) || first.Fingerprint == "" {
		t.Fatalf("two censuses of one database differ:\n first %s\nsecond %s", a, b)
	}
	if after := migratetest.StoreSnapshot(t, env); after != before {
		t.Fatalf("the census changed the database:\nbefore %s\n after %s", before, after)
	}
	ctx := store.WithIdentity(context.Background(), "team-a", "u1")
	if err := s.UpdateRunStatus(ctx, "r04-operator", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	third := censusOfMongo(t, s)
	if third.Fingerprint == first.Fingerprint || censusItemOf(t, third, "runs-to-drain").Fingerprint == censusItemOf(t, first, "runs-to-drain").Fingerprint {
		t.Fatal("a run that left the drain set kept the census fingerprint")
	}
}
