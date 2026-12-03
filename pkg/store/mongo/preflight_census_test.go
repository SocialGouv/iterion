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

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/internal/mongotest"
	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/epoch"
	"github.com/SocialGouv/iterion/pkg/migrate/migratetest"
	"github.com/SocialGouv/iterion/pkg/store"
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
// naming a run, two naming none),
// refresh sessions without a lineage, a team without an org and one whose
// org is gone, and memory spaces and documents, some naming no space.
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
	for _, o := range []identity.Org{
		{ID: "org-a", Name: "A", CreatedAt: now},
		{ID: "org-b", Name: "B", CreatedAt: now, Status: identity.TeamStatusPendingDeletion},
	} {
		if _, err := s.db.Collection("orgs").InsertOne(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	for _, tm := range []identity.Team{
		{ID: "team-a", Name: "A", OrgID: "org-a", CreatedAt: now},
		{ID: "team-legacy", Name: "Legacy", CreatedAt: now},
		{ID: "team-orphan", Name: "Orphan", OrgID: "org-gone", CreatedAt: now},
	} {
		if _, err := s.db.Collection("teams").InsertOne(ctx, tm); err != nil {
			t.Fatal(err)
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
	refs := map[string]int64{"dangling-runs": 1}
	for _, c := range []string{colEvents, colInteractions, colUserMessages, colRunGitMeta, colRunPlans, colRunNotes,
		colRunTurns, colRunLogs, colRunTags, colRouteDecisions, colIncarnationEvents, colIncarnationLogs,
		colIncarnationPlans, colIncarnationNotes, colIncarnationUserMessages, colRunSeq, colCredSlots} {
		refs[c], refs[c+":dangling"] = 0, 0
	}
	refs[colEvents], refs[colEvents+":dangling"] = 6, 4
	refs[colRunSeq], refs[colRunSeq+":dangling"] = 2, 1
	assertCensusItem(t, rep, "run-references", 5, refs)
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
	if it := censusItemOf(t, rep, "scratch-banks"); it.Applies || it.Reason == "" {
		t.Errorf("scratch-banks on Mongo: %+v, want not applicable with its reason", it)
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
