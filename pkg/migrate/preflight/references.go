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

// The records outside the run store that name a run; every name is the one
// its owning package writes.
const (
	colRunSecrets           = "run_secrets"                  // pkg/secrets
	colCredLeases           = "cred_leases"                  // pkg/credpool
	colWebhookDeliveries    = "webhook_deliveries"           // pkg/webhooks
	colConnectorPairs       = "connector_pairs"              // pkg/connector/intake
	colRunWatches           = "assistant_run_watches"        // pkg/runwatch
	colRunWatchEpisodes     = "assistant_run_watch_episodes" // pkg/runwatch
	colAssistantMissions    = "assistant_missions"           // pkg/assistantmission
	colTriggerSubscriptions = "trigger_subscriptions"        // pkg/trigger
	colScheduledBots        = "scheduled_bots"               // pkg/cloudsched
	colRetryCircuits        = "retry_circuits"               // pkg/store/mongo
)

// runParentField is the run document's link to the run that launched it.
const runParentField = "parent_run_id"

// runParentLabel is the breakdown key of the child runs' parent links.
const runParentLabel = colRuns + "." + runParentField

// runReferences counts the records that name a run no live run document
// holds: the run store's own records, the child runs' parent links, and the
// records of the platform that point at a run.
type runReferences struct{}

func (runReferences) ID() string   { return "run-references" }
func (runReferences) Version() int { return 1 }
func (runReferences) Summary() string {
	return "records that name a run — the run store's own, child runs' parent links, the platform's pointers to a run — and the dangling ones: no live run document holds their run"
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

// fs counts the run directories and the parent links: on a filesystem store
// every record of a run lives in its directory, so a directory without a
// run document, and without the tombstone of a deleted run, is records
// naming a run that is not there; a live run whose parent is no live run is
// a child that outlived its parent.
func (i runReferences) fs(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	var dirs []fsRunDir
	live := map[string]bool{}
	err := walkFSRuns(ctx, src.FS, func(d fsRunDir) error {
		dirs = append(dirs, d)
		if !d.deleted && d.doc != nil {
			live[d.id] = true
		}
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	fp := migrate.NewFingerprint(i.ID())
	c := migrate.ItemCensus{Applies: true, Breakdown: map[string]int64{
		"run-dirs": 0, "run-dirs:deleted": 0, "run-dirs:no-document": 0,
		runParentLabel: 0, runParentLabel + ":dangling": 0,
	}}
	for _, d := range dirs {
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
			parent := d.doc.parentRunID
			if parent == "" {
				continue
			}
			state := "live"
			c.Breakdown[runParentLabel]++
			if !live[parent] {
				state = "dangling"
				c.Breakdown[runParentLabel+":dangling"]++
				c.Count++
			}
			fp.Add(d.id, runParentField, parent, state)
		}
	}
	c.Fingerprint = fp.Sum()
	return c, nil
}

// runRefSource is one field of one collection whose records name a run.
type runRefSource struct {
	coll *migrate.ReadCollection
	// label is the source's breakdown key: the collection's name for a
	// record of the run store, collection.field for a pointer.
	label string
	// match narrows the records read; nil reads every record.
	match bson.D
	// key is the group key: the record's run id.
	key any
	// unwind names the array the run ids live in, when they do.
	unwind string
}

// runStoreRecords is a run-store collection whose every record belongs to
// the run its run_id names: a record without one belongs to no run, and is
// counted dangling.
func runStoreRecords(c *migrate.ReadCollection) runRefSource {
	return runRefSource{coll: c, label: c.Name(), key: "$run_id"}
}

// runPointer is a field a record of c sets to the run it points at and may
// leave blank: a blank field points at no run, and the record is not read.
func runPointer(c *migrate.ReadCollection, field string) runRefSource {
	return runRefSource{
		coll:  c,
		label: c.Name() + "." + field,
		match: bson.D{{Key: field, Value: present()}},
		key:   "$" + field,
	}
}

// runRefSources are the records that name a run: the side tables a run
// delete sweeps by run id, its inbox and stream collections, its sequence
// counter (a compound _id, or the legacy plain run id) and the
// credential-slot holders; the live child runs' parent links; and the
// platform's records pointing at a run — sealed run secrets, pool leases,
// webhook deliveries, connector pairs, the assistant's watches, episodes and
// missions, the last run of a trigger subscription and of a schedule, the
// run that last tripped a retry circuit.
func runRefSources(db *migrate.ReadDB) []runRefSource {
	return []runRefSource{
		runStoreRecords(db.Collection(colEvents)),
		runStoreRecords(db.Collection(colInteractions)),
		runStoreRecords(db.Collection(colUserMessages)),
		runStoreRecords(db.Collection(colRunGitMeta)),
		runStoreRecords(db.Collection(colRunPlans)),
		runStoreRecords(db.Collection(colRunNotes)),
		runStoreRecords(db.Collection(colRunTurns)),
		runStoreRecords(db.Collection(colRunLogs)),
		runStoreRecords(db.Collection(colRunTags)),
		runStoreRecords(db.Collection(colRouteDecisions)),
		runStoreRecords(db.Collection(colRunDataEvents)),
		runStoreRecords(db.Collection(colRunDataLogs)),
		runStoreRecords(db.Collection(colRunDataPlans)),
		runStoreRecords(db.Collection(colRunDataNotes)),
		runStoreRecords(db.Collection(colRunDataUserMessages)),
		{coll: db.Collection(colRunSeq), label: colRunSeq, key: bson.D{{Key: "$ifNull", Value: bson.A{"$_id.run_id", "$_id"}}}},
		{coll: db.Collection(colCredSlots), label: colCredSlots, key: "$holders.run_id", unwind: "$holders"},
		{
			coll:  db.Collection(colRuns),
			label: runParentLabel,
			match: bson.D{{Key: "deleted_at", Value: bson.D{{Key: "$exists", Value: false}}}, {Key: runParentField, Value: present()}},
			key:   "$" + runParentField,
		},
		runPointer(db.Collection(colRunSecrets), "run_id"),
		runPointer(db.Collection(colCredLeases), "run_id"),
		runPointer(db.Collection(colWebhookDeliveries), "run_id"),
		runPointer(db.Collection(colConnectorPairs), "run_id"),
		runPointer(db.Collection(colRunWatches), "target_run_id"),
		runPointer(db.Collection(colRunWatches), "assistant_run_id"),
		runPointer(db.Collection(colRunWatchEpisodes), "target_run_id"),
		runPointer(db.Collection(colRunWatchEpisodes), "observed_run_id"),
		runPointer(db.Collection(colRunWatchEpisodes), "assistant_run_id"),
		runPointer(db.Collection(colRunWatchEpisodes), "paused_run_id"),
		runPointer(db.Collection(colAssistantMissions), "target_run_id"),
		runPointer(db.Collection(colAssistantMissions), "assistant_run_id"),
		runPointer(db.Collection(colTriggerSubscriptions), "last_run_id"),
		runPointer(db.Collection(colScheduledBots), "last_run_id"),
		runPointer(db.Collection(colRetryCircuits), "last_failure_run_id"),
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
		var pipeline mongo.Pipeline
		if len(s.match) > 0 {
			pipeline = append(pipeline, bson.D{{Key: "$match", Value: s.match}})
		}
		if s.unwind != "" {
			pipeline = append(pipeline, bson.D{{Key: "$unwind", Value: s.unwind}})
		}
		pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: s.key},
			{Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}},
		}}})
		cur, err := s.coll.Aggregate(ctx, pipeline, options.Aggregate().SetAllowDiskUse(true))
		if err != nil {
			return migrate.ItemCensus{}, fmt.Errorf("read %s: %w", s.label, err)
		}
		var groups []runRefGroup
		if err := cur.All(ctx, &groups); err != nil {
			return migrate.ItemCensus{}, fmt.Errorf("read %s: %w", s.label, err)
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
			fp.Add(s.label, r.runID, strconv.FormatInt(r.n, 10), state)
		}
		c.Breakdown[s.label] = total
		c.Breakdown[s.label+":dangling"] = dangling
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
