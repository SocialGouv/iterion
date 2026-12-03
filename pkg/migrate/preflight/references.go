package preflight

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/migrate"
)

// runReferences counts the records of the run store that name a run no
// live run document holds.
type runReferences struct{}

func (runReferences) ID() string   { return "run-references" }
func (runReferences) Version() int { return 1 }
func (runReferences) Summary() string {
	return "records of the run store that name a run, and the dangling ones: no live run document holds their run"
}

func (i runReferences) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	switch src.Backend {
	case migrate.BackendFS:
		return i.fs(ctx, src)
	case migrate.BackendMongo:
		return i.mongo(ctx, src.Mongo)
	}
	return migrate.ItemCensus{}, fmt.Errorf("unknown store backend %q", src.Backend)
}

// fs counts the run directories: on a filesystem store every record of a
// run lives in its directory, so a directory without a run document, and
// without the tombstone of a deleted run, is records naming a run that is
// not there.
func (i runReferences) fs(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	fp := migrate.NewFingerprint(i.ID())
	c := migrate.ItemCensus{Applies: true, Breakdown: map[string]int64{"run-dirs": 0, "run-dirs:deleted": 0, "run-dirs:no-document": 0}}
	err := walkFSRuns(ctx, src.FS, func(d fsRunDir) error {
		switch {
		case d.deleted:
			fp.Add(d.id, "deleted")
			c.Breakdown["run-dirs:deleted"]++
		case d.doc == nil:
			fp.Add(d.id, "no-document")
			c.Breakdown["run-dirs"]++
			c.Breakdown["run-dirs:no-document"]++
			c.Count++
			c.Refs = append(c.Refs, d.id)
		default:
			fp.Add(d.id, "document")
			c.Breakdown["run-dirs"]++
		}
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	c.Fingerprint = fp.Sum()
	return c, nil
}

// runRefSource is one collection whose records name a run, and the
// expression that reads the run id off a record.
type runRefSource struct {
	coll *migrate.ReadCollection
	// key is the group key: the record's run id.
	key any
	// unwind names the array the run ids live in, when they do.
	unwind string
}

// runRefSources are the run store's records that name a run: the side
// tables a run delete sweeps by run id, its inbox and stream collections,
// its sequence counter (a compound _id, or the legacy plain run id) and
// the credential-slot holders.
func runRefSources(db *migrate.ReadDB) []runRefSource {
	byRunID := func(c *migrate.ReadCollection) runRefSource { return runRefSource{coll: c, key: "$run_id"} }
	return []runRefSource{
		byRunID(db.Collection(colEvents)),
		byRunID(db.Collection(colInteractions)),
		byRunID(db.Collection(colUserMessages)),
		byRunID(db.Collection(colRunGitMeta)),
		byRunID(db.Collection(colRunPlans)),
		byRunID(db.Collection(colRunNotes)),
		byRunID(db.Collection(colRunTurns)),
		byRunID(db.Collection(colRunLogs)),
		byRunID(db.Collection(colRunTags)),
		byRunID(db.Collection(colRouteDecisions)),
		byRunID(db.Collection(colRunDataEvents)),
		byRunID(db.Collection(colRunDataLogs)),
		byRunID(db.Collection(colRunDataPlans)),
		byRunID(db.Collection(colRunDataNotes)),
		byRunID(db.Collection(colRunDataUserMessages)),
		{coll: db.Collection(colRunSeq), key: bson.D{{Key: "$ifNull", Value: bson.A{"$_id.run_id", "$_id"}}}},
		{coll: db.Collection(colCredSlots), key: "$holders.run_id", unwind: "$holders"},
	}
}

// noRunID is the breakdown name of records that carry no run id.
const noRunID = "(none)"

type runRefGroup struct {
	RunID any   `bson:"_id"`
	N     int64 `bson:"n"`
}

func (i runReferences) mongo(ctx context.Context, db *migrate.ReadDB) (migrate.ItemCensus, error) {
	live, err := liveRunIDs(ctx, db)
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	fp := migrate.NewFingerprint(i.ID())
	c := migrate.ItemCensus{Applies: true, Breakdown: map[string]int64{}}
	danglingRuns := map[string]bool{}
	for _, s := range runRefSources(db) {
		name := s.coll.Name()
		var pipeline mongo.Pipeline
		if s.unwind != "" {
			pipeline = append(pipeline, bson.D{{Key: "$unwind", Value: s.unwind}})
		}
		pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: s.key},
			{Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}},
		}}})
		cur, err := s.coll.Aggregate(ctx, pipeline, options.Aggregate().SetAllowDiskUse(true))
		if err != nil {
			return migrate.ItemCensus{}, fmt.Errorf("read %s: %w", name, err)
		}
		var groups []runRefGroup
		if err := cur.All(ctx, &groups); err != nil {
			return migrate.ItemCensus{}, fmt.Errorf("read %s: %w", name, err)
		}
		var total, dangling int64
		for _, r := range foldRunRefs(groups, live) {
			total += r.n
			state := "live"
			if r.dangling {
				state = "dangling"
				dangling += r.n
				if r.runID != noRunID {
					danglingRuns[r.runID] = true
				}
			}
			fp.Add(name, r.runID, strconv.FormatInt(r.n, 10), state)
		}
		c.Breakdown[name] = total
		c.Breakdown[name+":dangling"] = dangling
		c.Count += dangling
	}
	// dangling-runs counts the run ids no live document holds; records
	// that carry no run id are dangling records, and no run.
	c.Breakdown["dangling-runs"] = int64(len(danglingRuns))
	c.Fingerprint = fp.Sum()
	return c, nil
}

// runRefRow is one run id's records in one collection.
type runRefRow struct {
	runID    string
	n        int64
	dangling bool
}

// foldRunRefs turns a collection's groups into one row per run id, in id
// order. Every record without a string run id folds into noRunID, so the
// order the server returns its groups in never reaches the fingerprint. A
// row is dangling when no live run document holds its run id.
func foldRunRefs(groups []runRefGroup, live map[string]bool) []runRefRow {
	perRun := make(map[string]int64, len(groups))
	for _, g := range groups {
		id, ok := g.RunID.(string)
		if !ok || id == "" {
			id = noRunID
		}
		perRun[id] += g.N
	}
	rows := make([]runRefRow, 0, len(perRun))
	for id, n := range perRun {
		rows = append(rows, runRefRow{runID: id, n: n, dangling: id == noRunID || !live[id]})
	}
	slices.SortFunc(rows, func(a, b runRefRow) int { return strings.Compare(a.runID, b.runID) })
	return rows
}

// liveRunIDs reads the id of every run document that is not a tombstone.
func liveRunIDs(ctx context.Context, db *migrate.ReadDB) (map[string]bool, error) {
	cur, err := db.Collection(colRuns).Find(ctx,
		bson.D{{Key: "deleted_at", Value: bson.D{{Key: "$exists", Value: false}}}},
		options.Find().SetProjection(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", colRuns, err)
	}
	defer func() { _ = cur.Close(ctx) }()
	live := map[string]bool{}
	for cur.Next(ctx) {
		var d struct {
			ID string `bson:"_id"`
		}
		if err := cur.Decode(&d); err != nil {
			return nil, fmt.Errorf("decode a %s id: %w", colRuns, err)
		}
		live[d.ID] = true
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", colRuns, err)
	}
	return live, nil
}

// untenantedDocuments counts the run store's documents that carry no
// tenant: no tenant-scoped read reaches them, and the cut carries only
// what one does.
type untenantedDocuments struct{}

func (untenantedDocuments) ID() string   { return "untenanted-documents" }
func (untenantedDocuments) Version() int { return 1 }
func (untenantedDocuments) Summary() string {
	return "documents of the run store without a tenant_id: no tenant-scoped read reaches them"
}

// tenantedCollections are the run store's collections whose every
// document carries a top-level tenant_id.
func tenantedCollections(db *migrate.ReadDB) []*migrate.ReadCollection {
	return []*migrate.ReadCollection{
		db.Collection(colRuns),
		db.Collection(colEvents),
		db.Collection(colInteractions),
		db.Collection(colUserMessages),
		db.Collection(colRunGitMeta),
		db.Collection(colRunPlans),
		db.Collection(colRunNotes),
		db.Collection(colRunTurns),
		db.Collection(colRunLogs),
		db.Collection(colRunTags),
		db.Collection(colRouteDecisions),
		db.Collection(colRunDataEvents),
		db.Collection(colRunDataLogs),
		db.Collection(colRunDataPlans),
		db.Collection(colRunDataNotes),
		db.Collection(colRunDataUserMessages),
	}
}

func (i untenantedDocuments) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	if src.Backend == migrate.BackendFS {
		return notApplicable("a filesystem store has no tenants"), nil
	}
	if err := requireMongo(src); err != nil {
		return migrate.ItemCensus{}, err
	}
	fp := migrate.NewFingerprint(i.ID())
	c := migrate.ItemCensus{Applies: true, Breakdown: map[string]int64{}}
	for _, coll := range tenantedCollections(src.Mongo) {
		name := coll.Name()
		cur, err := coll.Find(ctx,
			bson.D{{Key: "tenant_id", Value: bson.D{{Key: "$in", Value: bson.A{nil, ""}}}}},
			options.Find().SetProjection(bson.D{{Key: "_id", Value: 1}}).SetSort(bson.D{{Key: "_id", Value: 1}}))
		if err != nil {
			return migrate.ItemCensus{}, fmt.Errorf("read %s: %w", name, err)
		}
		var n int64
		for cur.Next(ctx) {
			fp.Add(name, cur.Current.Lookup("_id").String())
			n++
		}
		err = cur.Err()
		_ = cur.Close(ctx)
		if err != nil {
			return migrate.ItemCensus{}, fmt.Errorf("read %s: %w", name, err)
		}
		c.Breakdown[name] = n
		c.Count += n
	}
	c.Fingerprint = fp.Sum()
	return c, nil
}
