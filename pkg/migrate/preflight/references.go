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

	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/dispatcher/boardmongo"
	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
)

// The records outside the run store that name a run whose owner keeps the
// collection's name unexported: each repeats the owner's name, and the
// Mongo census fixture (pkg/store/mongo/preflight_census_test.go), which
// writes every record through its owner's store, turns red when an owner
// renames one. A name its owner exports is read from that constant at each
// site (secrets, trigger, cloudsched, boardmongo).
const (
	colCredLeases        = "cred_leases"                  // pkg/credpool
	colWebhookDeliveries = "webhook_deliveries"           // pkg/webhooks
	colConnectorPairs    = "connector_pairs"              // pkg/connector/intake
	colRunWatches        = "assistant_run_watches"        // pkg/runwatch
	colRunWatchEpisodes  = "assistant_run_watch_episodes" // pkg/runwatch
	colAssistantMissions = "assistant_missions"           // pkg/assistantmission
	colRetryCircuits     = "retry_circuits"               // pkg/store/mongo
)

// runLinks are the run document's fields that name another run: the run
// that launched it, the run it was forked from, the failed run a delegated
// worker was launched to address, and the root of its launch lineage. The
// lineage's own parent_run_id is not one: admission refuses a run whose
// lineage parent differs from its parent_run_id (pkg/runtime/admission.go),
// so it names the run parent_run_id already counts.
var runLinks = []string{"parent_run_id", "forked_from", "delegation.source_run_id", "execution_context.lineage.root_run_id"}

// platformPointer is one field of a platform record that points at a run,
// on both stores. A record leaving it blank points at no run and is not
// read.
type platformPointer struct {
	// coll is the cloud collection; field the run id's path in a record, or
	// in an element of array when array is set.
	coll, array, field string
	// fs is where a local server keeps the same records, nil when local
	// mode keeps none on disk; fsPath is the run id's path in one of them,
	// fsEach stepping into every element of an array.
	fs     *fsRecords
	fsPath []string
}

// label is the pointer's breakdown key on both stores: collection.field.
func (p platformPointer) label() string { return p.coll + "." + p.mongoPath() }

func (p platformPointer) mongoPath() string {
	if p.array == "" {
		return p.field
	}
	return p.array + "." + p.field
}

// platformPointers are the platform's records that point at a run: sealed
// run secrets, pool leases and webhook deliveries, connector pairs, the
// assistant's watches with the runs of the tree they observe, episodes and
// missions with their action receipts, the last run of a trigger
// subscription and of a schedule, the run that last tripped a retry
// circuit, and a board card's last run, run history and give-up. A local
// store root holds no run secret, lease, delivery, schedule or retry
// circuit: their stores are Mongo or memory.
var platformPointers = []platformPointer{
	{coll: secrets.RunSecretsCollectionName, field: "run_id"},
	{coll: colCredLeases, field: "run_id"},
	{coll: colWebhookDeliveries, field: "run_id"},
	{coll: colConnectorPairs, field: "run_id", fs: fsConnectorPairs, fsPath: []string{"run_id"}},
	{coll: colRunWatches, field: "target_run_id", fs: fsRunWatches, fsPath: []string{"target_run_id"}},
	{coll: colRunWatches, field: "assistant_run_id", fs: fsRunWatches, fsPath: []string{"assistant_run_id"}},
	{coll: colRunWatches, array: "observations", field: "run_id", fs: fsRunWatches, fsPath: []string{"observations", fsEach, "run_id"}},
	{coll: colRunWatchEpisodes, field: "target_run_id", fs: fsRunWatchEpisodes, fsPath: []string{"target_run_id"}},
	{coll: colRunWatchEpisodes, field: "observed_run_id", fs: fsRunWatchEpisodes, fsPath: []string{"observed_run_id"}},
	{coll: colRunWatchEpisodes, field: "assistant_run_id", fs: fsRunWatchEpisodes, fsPath: []string{"assistant_run_id"}},
	{coll: colRunWatchEpisodes, field: "paused_run_id", fs: fsRunWatchEpisodes, fsPath: []string{"paused_run_id"}},
	{coll: colAssistantMissions, field: "target_run_id", fs: fsAssistantMissions, fsPath: []string{"target_run_id"}},
	{coll: colAssistantMissions, field: "assistant_run_id", fs: fsAssistantMissions, fsPath: []string{"assistant_run_id"}},
	{coll: colAssistantMissions, array: "receipts", field: "assistant_run_id", fs: fsAssistantMissions, fsPath: []string{"receipts", fsEach, "assistant_run_id"}},
	{coll: trigger.SubscriptionsCollectionName, field: "last_run_id", fs: fsTriggerSubscriptions, fsPath: []string{"last_run_id"}},
	{coll: cloudsched.Collection, field: "last_run_id"},
	{coll: colRetryCircuits, field: "last_failure_run_id"},
	// A board card is stored under issue with the driver's default keys:
	// native.Issue carries json tags only.
	{coll: boardmongo.IssuesCollection, field: "issue.lastrunid", fs: fsBoardIssues, fsPath: []string{"last_run_id"}},
	{coll: boardmongo.IssuesCollection, array: "issue.runs", field: "runid", fs: fsBoardIssues, fsPath: []string{"runs", fsEach, "run_id"}},
	{coll: boardmongo.IssuesCollection, field: "issue.gaveup.runid", fs: fsBoardIssues, fsPath: []string{"gave_up", "run_id"}},
}

// runReferences counts the records that name a run no live run document
// holds: the run store's own records, the live runs' links to other runs,
// and the records of the platform that point at a run.
type runReferences struct{}

func (runReferences) ID() string   { return "run-references" }
func (runReferences) Version() int { return 2 }
func (runReferences) Summary() string {
	return "records that name a run — the run store's own, the runs' links to other runs, the platform's pointers to a run — and the dangling ones: no live run document holds their run"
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

// refTally folds each source's records into one census: under the source's
// label its total and its dangling count, one fingerprint row per run id,
// and the run ids the dangling records name.
type refTally struct {
	fp           *migrate.Fingerprint
	c            *migrate.ItemCensus
	live         map[string]bool
	danglingRuns map[string]bool
}

func newRefTally(id string, live map[string]bool, breakdown map[string]int64) *refTally {
	return &refTally{
		fp:           migrate.NewFingerprint(id),
		c:            &migrate.ItemCensus{Applies: true, Breakdown: breakdown},
		live:         live,
		danglingRuns: map[string]bool{},
	}
}

func (t *refTally) add(label string, groups []runRefGroup) {
	var total, dangling int64
	for _, r := range foldRunRefs(groups, t.live) {
		total += r.n
		state := "live"
		if r.dangling {
			state = "dangling"
			dangling += r.n
			if r.runID != noRunID {
				t.danglingRuns[r.runID] = true
			}
		}
		t.fp.Add(label, r.runID, strconv.FormatInt(r.n, 10), state)
	}
	t.c.Breakdown[label] = total
	t.c.Breakdown[label+":dangling"] = dangling
	t.c.Count += dangling
}

// census closes the tally: dangling-runs counts the run ids no live
// document holds; records that carry no run id are dangling records, and
// no run.
func (t *refTally) census() migrate.ItemCensus {
	t.c.Breakdown["dangling-runs"] = int64(len(t.danglingRuns))
	t.c.Fingerprint = t.fp.Sum()
	return *t.c
}

// fs counts the run directories, the live runs' links, the platform's
// pointers a local server keeps under the store root, the incarnation run
// data and the per-run worktrees and merge clones. Every record of a run
// lives in its directory: a directory without a run document, and without
// the tombstone of a deleted run, is records naming a run that is not
// there; a tombstoned directory holding more than a delete leaves
// (store.FSRunDeletionKeeps) is records of a deleted run its delete did not
// remove. Both are named in Refs.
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
	t := newRefTally(i.ID(), live, map[string]int64{
		"run-dirs": 0, "run-dirs:deleted": 0, "run-dirs:deleted-leftover": 0, "run-dirs:no-document": 0,
	})
	for _, d := range dirs {
		switch {
		case d.deleted && d.leftover:
			t.fp.Add(d.id, "deleted-leftover")
			t.c.Breakdown["run-dirs:deleted"]++
			t.c.Breakdown["run-dirs:deleted-leftover"]++
			t.c.Count++
			t.c.Refs = append(t.c.Refs, d.id)
			t.danglingRuns[d.id] = true
		case d.deleted:
			t.fp.Add(d.id, "deleted")
			t.c.Breakdown["run-dirs:deleted"]++
		case d.doc == nil:
			t.fp.Add(d.id, "no-document")
			t.c.Breakdown["run-dirs"]++
			t.c.Breakdown["run-dirs:no-document"]++
			t.c.Count++
			t.c.Refs = append(t.c.Refs, d.id)
			t.danglingRuns[d.id] = true
		default:
			t.fp.Add(d.id, "document")
			t.c.Breakdown["run-dirs"]++
		}
	}
	for _, link := range runLinks {
		var groups []runRefGroup
		for _, d := range dirs {
			if d.deleted || d.doc == nil {
				continue
			}
			id, ok := d.doc.links[link]
			if !ok {
				return migrate.ItemCensus{}, fmt.Errorf("run %s: the filesystem census decodes no %s link (fsRunDoc.links)", d.id, link)
			}
			if id != "" {
				groups = append(groups, runRefGroup{RunID: id, N: 1})
			}
		}
		t.add(colRuns+"."+link, groups)
	}
	records := fsRecordReader{fsys: src.FS, read: map[fsRecords][]any{}}
	for _, p := range platformPointers {
		if p.fs == nil {
			continue
		}
		recs, err := records.records(ctx, *p.fs)
		if err != nil {
			return migrate.ItemCensus{}, err
		}
		var groups []runRefGroup
		for _, rec := range recs {
			for _, v := range jsonPathValues(rec, p.fsPath) {
				if v != nil && v != "" {
					groups = append(groups, runRefGroup{RunID: v, N: 1})
				}
			}
		}
		t.add(p.label(), groups)
	}
	dataRuns, err := fsRunDataRuns(ctx, src.FS)
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	t.add(store.FSRunDataDir, dataRuns)
	for _, d := range fsRunKeyedDirs {
		groups, err := fsRunDirs(ctx, src.FS, d)
		if err != nil {
			return migrate.ItemCensus{}, err
		}
		t.add(d.dir, groups)
	}
	return t.census(), nil
}

// runRefSource is one field of one collection whose records name a run.
type runRefSource struct {
	coll *migrate.ReadCollection
	// label is the source's breakdown key: the collection's name for a
	// record of the run store, collection.field for a pointer.
	label string
	// unwind names the array the run ids live in, when they do: each
	// element is one record.
	unwind string
	// match narrows the records read, after unwind; nil reads every record.
	match bson.D
	// key is the group key: the record's run id.
	key any
}

// runStoreRecords is a run-store collection whose every record belongs to
// the run its run_id names: a record without one belongs to no run, and is
// counted dangling.
func runStoreRecords(c *migrate.ReadCollection) runRefSource {
	return runRefSource{coll: c, label: c.Name(), key: "$run_id"}
}

// runRefSources are the records that name a run: the side tables a run
// delete sweeps by run id, its inbox and stream collections, its sequence
// counter (a compound _id, or the legacy plain run id) and the
// credential-slot holders; the live runs' links to other runs; and the
// platform's pointers to a run.
func runRefSources(db *migrate.ReadDB) ([]runRefSource, error) {
	sources := []runRefSource{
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
	}
	for _, link := range runLinks {
		sources = append(sources, runRefSource{
			coll:  db.Collection(colRuns),
			label: colRuns + "." + link,
			match: bson.D{{Key: "deleted_at", Value: bson.D{{Key: "$exists", Value: false}}}, {Key: link, Value: present()}},
			key:   "$" + link,
		})
	}
	for _, p := range platformPointers {
		coll, err := pointerCollection(db, p.coll)
		if err != nil {
			return nil, err
		}
		s := runRefSource{
			coll:  coll,
			label: p.label(),
			match: bson.D{{Key: p.mongoPath(), Value: present()}},
			key:   "$" + p.mongoPath(),
		}
		if p.array != "" {
			s.unwind = "$" + p.array
		}
		sources = append(sources, s)
	}
	return sources, nil
}

// pointerCollection opens the collection of a platform pointer. Each
// collection has its own call site, named by its constant, so the diagrams
// guard (internal/docsguard) resolves every one of them; a name no case
// lists is refused.
func pointerCollection(db *migrate.ReadDB, name string) (*migrate.ReadCollection, error) {
	switch name {
	case secrets.RunSecretsCollectionName:
		return db.Collection(secrets.RunSecretsCollectionName), nil
	case colCredLeases:
		return db.Collection(colCredLeases), nil
	case colWebhookDeliveries:
		return db.Collection(colWebhookDeliveries), nil
	case colConnectorPairs:
		return db.Collection(colConnectorPairs), nil
	case colRunWatches:
		return db.Collection(colRunWatches), nil
	case colRunWatchEpisodes:
		return db.Collection(colRunWatchEpisodes), nil
	case colAssistantMissions:
		return db.Collection(colAssistantMissions), nil
	case trigger.SubscriptionsCollectionName:
		return db.Collection(trigger.SubscriptionsCollectionName), nil
	case cloudsched.Collection:
		return db.Collection(cloudsched.Collection), nil
	case colRetryCircuits:
		return db.Collection(colRetryCircuits), nil
	case boardmongo.IssuesCollection:
		return db.Collection(boardmongo.IssuesCollection), nil
	}
	return nil, fmt.Errorf("platform pointer collection %q has no case in pointerCollection", name)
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
	sources, err := runRefSources(db)
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	t := newRefTally(i.ID(), live, map[string]int64{})
	for _, s := range sources {
		var pipeline mongo.Pipeline
		if s.unwind != "" {
			pipeline = append(pipeline, bson.D{{Key: "$unwind", Value: s.unwind}})
		}
		if len(s.match) > 0 {
			pipeline = append(pipeline, bson.D{{Key: "$match", Value: s.match}})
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
		t.add(s.label, groups)
	}
	c := t.census()
	c.Notes = append(c.Notes, bucketKeySpacesNote)
	return c, nil
}

// bucketKeySpacesNote names what the cloud census does not read of a run:
// its objects in the bucket.
const bucketKeySpacesNote = "the bucket's per-run key spaces (artifacts, attachments, tools, IR and its bundle snapshots, sessions, run files, run-data-v1) are not read here: list the run ids under each prefix in the bucket copy and match them against the live runs"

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
	runs, err := mongoRuns(ctx, db)
	if err != nil {
		return nil, err
	}
	cur, err := runs.Find(ctx,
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

// mongoRuns returns the runs collection of a database that has one. The run
// store creates it when it opens (its indexes), so a database without it is
// not a run store — a mistyped database name — and every count read from it
// would be a zero that says nothing.
func mongoRuns(ctx context.Context, db *migrate.ReadDB) (*migrate.ReadCollection, error) {
	names, err := db.ListCollectionNames(ctx, bson.D{{Key: "name", Value: colRuns}})
	if err != nil {
		return nil, fmt.Errorf("list the collections of database %s: %w", db.Name(), err)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("database %s has no %s collection: it is not a run store (the run store creates it when it opens); check ITERION_MONGO_DB", db.Name(), colRuns)
	}
	return db.Collection(colRuns), nil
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
