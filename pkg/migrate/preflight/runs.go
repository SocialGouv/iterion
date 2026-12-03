package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The run store's collections a census reads; every name is the one
// pkg/store/mongo writes.
const (
	colRuns                = "runs"
	colEvents              = "events"
	colInteractions        = "interactions"
	colUserMessages        = "user_messages"
	colRunGitMeta          = "run_gitmeta"
	colRunPlans            = "run_plans"
	colRunNotes            = "run_notes"
	colRunTurns            = "run_turns"
	colRunLogs             = "run_logs"
	colRunTags             = "run_tags"
	colRouteDecisions      = "run_route_decisions"
	colRunDataEvents       = "run_data_v1_events"
	colRunDataLogs         = "run_data_v1_logs"
	colRunDataPlans        = "run_data_v1_plans"
	colRunDataNotes        = "run_data_v1_notes"
	colRunDataUserMessages = "run_data_v1_user_messages"
	colRunSeq              = "run_seq"
	colCredSlots           = "cred_slots"
)

// prURLInput is the launch input naming the pull request a run reviews.
const prURLInput = "pr_url"

// runRow is what the run items read of one run document, the same on
// both stores.
type runRow struct {
	id          string
	status      store.RunStatus
	failureCode store.FailureCode
	// links holds the run's links to other runs (runLinks), by field, blank
	// when the run sets none. Filesystem only: the cloud census groups the
	// runs collection by them server-side (runReferences).
	links map[string]string
	// inputsRead is false when the launch inputs are not a plain object —
	// an exact-format record, whose frame the census does not decode — so
	// gating says nothing about the run.
	inputsRead bool
	// gating: the launch inputs hold a forge publish grant on a pull
	// request, the run owes the pull request a merge-gate status.
	gating bool
	// incarnation: the run's data lives outside its run directory (the
	// incarnation run-data protocol). Filesystem only.
	incarnation bool
}

// gatingInputs reports whether a run's launch inputs hold a forge publish
// grant and the pull request it is presented for: the two inputs the
// merge-gate reconciler reads before it answers a run's pull request.
func gatingInputs(token, prURL any) bool {
	return nonBlank(token) && nonBlank(prURL)
}

func nonBlank(v any) bool {
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != ""
}

// eachRun visits the live runs of the source in id order: the filesystem
// store's run directories that hold a run document and no tombstone, the
// cloud runs collection's documents without deleted_at. match narrows the
// Mongo read; the visitor still decides on every row, so a store read with
// a wider match counts the same.
func eachRun(ctx context.Context, src migrate.Source, match bson.D, visit func(runRow) error) error {
	switch src.Backend {
	case migrate.BackendFS:
		return walkFSRuns(ctx, src.FS, func(d fsRunDir) error {
			if d.deleted || d.doc == nil {
				return nil
			}
			return visit(*d.doc)
		})
	case migrate.BackendMongo:
		return readMongoRuns(ctx, src.Mongo, match, visit)
	}
	return fmt.Errorf("unknown store backend %q", src.Backend)
}

// fsRunDir is one directory under a filesystem store's runs/.
type fsRunDir struct {
	id      string
	deleted bool
	// leftover: the directory of a deleted run holds an entry its delete
	// removes (store.FSRunDeletionKeeps).
	leftover bool
	// doc is nil when the directory holds no run document.
	doc *runRow
}

// walkFSRuns visits every directory under runs/ in name order. A root
// without runs/ is refused: the run store creates it when it opens, so such
// a root is not a run store — a mistyped --store-dir — and every count read
// from it would be a zero that says nothing.
func walkFSRuns(ctx context.Context, fsys fs.FS, visit func(fsRunDir) error) error {
	entries, err := fs.ReadDir(fsys, store.FSRunsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the store root holds no %s/ directory: it is not a run store (the run store creates it when it opens); check --store-dir", store.FSRunsDir)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", store.FSRunsDir, err)
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !e.IsDir() {
			continue
		}
		dir := fsRunDir{id: e.Name()}
		base := path.Join(store.FSRunsDir, e.Name())
		switch _, err := fs.Stat(fsys, path.Join(base, store.FSRunDeletionMarker)); {
		case err == nil:
			dir.deleted = true
			left, err := fs.ReadDir(fsys, base)
			if err != nil {
				return fmt.Errorf("run %s: read its deleted directory: %w", e.Name(), err)
			}
			for _, l := range left {
				if !store.FSRunDeletionKeeps(l.Name()) {
					dir.leftover = true
					break
				}
			}
		case !errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("run %s: read its tombstone: %w", e.Name(), err)
		}
		raw, err := fs.ReadFile(fsys, path.Join(base, store.FSRunDocument))
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return fmt.Errorf("run %s: read its run document: %w", e.Name(), err)
		default:
			row, err := decodeFSRun(ctx, e.Name(), raw)
			if err != nil {
				return err
			}
			dir.doc = &row
		}
		if err := visit(dir); err != nil {
			return err
		}
	}
	return nil
}

// fsRunDoc is the part of a run document the census reads.
type fsRunDoc struct {
	ID          string            `json:"id"`
	Status      store.RunStatus   `json:"status"`
	FailureCode store.FailureCode `json:"failure_code"`
	ParentRunID string            `json:"parent_run_id"`
	ForkedFrom  string            `json:"forked_from"`
	Delegation  struct {
		SourceRunID string `json:"source_run_id"`
	} `json:"delegation"`
	ExecutionContext struct {
		Lineage struct {
			RootRunID string `json:"root_run_id"`
		} `json:"lineage"`
	} `json:"execution_context"`
	Inputs json.RawMessage `json:"inputs"`
}

// links returns the document's runLinks, by field.
func (d fsRunDoc) links() map[string]string {
	return map[string]string{
		"parent_run_id":                         d.ParentRunID,
		"forked_from":                           d.ForkedFrom,
		"delegation.source_run_id":              d.Delegation.SourceRunID,
		"execution_context.lineage.root_run_id": d.ExecutionContext.Lineage.RootRunID,
	}
}

func decodeFSRun(ctx context.Context, dir string, raw []byte) (runRow, error) {
	header, err := store.RunDataHeaderFromJSON(ctx, raw)
	if err != nil {
		return runRow{}, fmt.Errorf("run %s: read its data header: %w", dir, err)
	}
	var doc fsRunDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return runRow{}, fmt.Errorf("run %s: decode its run document: %w", dir, err)
	}
	if doc.ID != dir {
		return runRow{}, fmt.Errorf("run %s: its run document names run %q", dir, doc.ID)
	}
	row := runRow{id: dir, status: doc.Status, failureCode: doc.FailureCode, links: doc.links(),
		incarnation: header.Protocol == store.IncarnationRunData}
	inputs := bytes.TrimSpace(doc.Inputs)
	switch {
	case len(inputs) == 0 || bytes.Equal(inputs, []byte("null")):
		row.inputsRead = true
	case inputs[0] == '{':
		var m map[string]any
		if err := json.Unmarshal(inputs, &m); err != nil {
			return runRow{}, fmt.Errorf("run %s: decode its inputs: %w", dir, err)
		}
		row.inputsRead = true
		row.gating = gatingInputs(m[store.ForgePublishTokenVar], m[prURLInput])
	}
	return row, nil
}

// mongoRunDoc is the projection readMongoRuns asks for.
type mongoRunDoc struct {
	ID          string `bson:"_id"`
	Status      string `bson:"status"`
	FailureCode string `bson:"failure_code"`
	InputsType  string `bson:"inputs_type"`
	Token       any    `bson:"token"`
	PRURL       any    `bson:"pr_url"`
}

func readMongoRuns(ctx context.Context, db *migrate.ReadDB, match bson.D, visit func(runRow) error) error {
	runs, err := mongoRuns(ctx, db)
	if err != nil {
		return err
	}
	filter := append(bson.D{{Key: "deleted_at", Value: bson.D{{Key: "$exists", Value: false}}}}, match...)
	cur, err := runs.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: filter}},
		{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
		{{Key: "$project", Value: bson.D{
			{Key: "status", Value: 1},
			{Key: "failure_code", Value: 1},
			{Key: "inputs_type", Value: bson.D{{Key: "$type", Value: "$inputs"}}},
			{Key: "token", Value: "$inputs." + store.ForgePublishTokenVar},
			{Key: "pr_url", Value: "$inputs." + prURLInput},
		}}},
	})
	if err != nil {
		return fmt.Errorf("read %s: %w", colRuns, err)
	}
	defer func() { _ = cur.Close(ctx) }()
	for cur.Next(ctx) {
		var d mongoRunDoc
		if err := cur.Decode(&d); err != nil {
			return fmt.Errorf("decode a %s document: %w", colRuns, err)
		}
		row := runRow{id: d.ID, status: store.RunStatus(d.Status), failureCode: store.FailureCode(d.FailureCode)}
		switch d.InputsType {
		case "missing", "null":
			row.inputsRead = true
		case "object":
			row.inputsRead = true
			row.gating = gatingInputs(d.Token, d.PRURL)
		}
		if err := visit(row); err != nil {
			return err
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("read %s: %w", colRuns, err)
	}
	return nil
}

// drainMatch narrows a Mongo read to the runs drains keeps.
func drainMatch() bson.D {
	return bson.D{{Key: "status", Value: bson.D{{Key: "$nin", Value: notDrainedStatuses()}}}}
}

// runTally accumulates a run item: the count, its split by status, the
// runs it names and the fingerprint of every run it read.
type runTally struct {
	fp        *migrate.Fingerprint
	count     int64
	breakdown map[string]int64
	refs      []string
}

func newRunTally(id string) *runTally {
	return &runTally{fp: migrate.NewFingerprint(id), breakdown: map[string]int64{}}
}

func (t *runTally) add(r runRow, ref bool) {
	t.count++
	t.breakdown[statusKey(r.status)]++
	if ref {
		t.refs = append(t.refs, r.id)
	}
}

func (t *runTally) census() migrate.ItemCensus {
	return migrate.ItemCensus{Applies: true, Fingerprint: t.fp.Sum(), Count: t.count, Breakdown: t.breakdown, Refs: t.refs}
}

// runsToDrain counts the runs the cut must drain, by status.
type runsToDrain struct{}

func (runsToDrain) ID() string   { return "runs-to-drain" }
func (runsToDrain) Version() int { return 1 }
func (runsToDrain) Summary() string {
	return "runs the cut must drain: every run not terminal, and the failed_resumable runs an operator may still resume"
}

func (i runsToDrain) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	t := newRunTally(i.ID())
	err := eachRun(ctx, src, drainMatch(), func(r runRow) error {
		if !drains(r.status) {
			return nil
		}
		t.fp.Add(r.id, string(r.status))
		t.add(r, false)
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	return t.census(), nil
}

// humanQueue counts the runs waiting on a person (amendment A5): the
// queue must be at zero, exported or exempted by name before the cut.
type humanQueue struct{}

func (humanQueue) ID() string   { return "human-queue" }
func (humanQueue) Version() int { return 1 }
func (humanQueue) Summary() string {
	return "runs waiting on a human (paused_waiting_human) or an operator resume (failed_resumable): zero, exported or exempted before the cut"
}

func (i humanQueue) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	t := newRunTally(i.ID())
	statuses := make(bson.A, len(humanQueueStatuses))
	for n, s := range humanQueueStatuses {
		statuses[n] = string(s)
	}
	err := eachRun(ctx, src, bson.D{{Key: "status", Value: bson.D{{Key: "$in", Value: statuses}}}}, func(r runRow) error {
		if !inHumanQueue(r.status) {
			return nil
		}
		t.fp.Add(r.id, string(r.status))
		t.add(r, true)
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	return t.census(), nil
}

// forgeGatedRuns counts the runs to drain that owe a pull request its
// merge-gate status.
type forgeGatedRuns struct{}

func (forgeGatedRuns) ID() string   { return "forge-gated-runs" }
func (forgeGatedRuns) Version() int { return 1 }
func (forgeGatedRuns) Summary() string {
	return "runs to drain holding a forge publish grant on a pull request: each owes the pull request its merge-gate status"
}

func (i forgeGatedRuns) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	t := newRunTally(i.ID())
	var unread int64
	err := eachRun(ctx, src, drainMatch(), func(r runRow) error {
		if !drains(r.status) {
			return nil
		}
		switch {
		case !r.inputsRead:
			t.fp.Add(r.id, string(r.status), "inputs-unread")
			unread++
		case r.gating:
			t.fp.Add(r.id, string(r.status), "gating")
			t.add(r, true)
		}
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	c := t.census()
	if unread > 0 {
		c.Breakdown["inputs-unread"] = unread
		c.Notes = append(c.Notes, fmt.Sprintf("%d runs to drain carry exact-format inputs the census does not decode: whether they gate a pull request is not counted", unread))
	}
	return c, nil
}

// dlqParkedRuns counts the runs the queue parked on a dead-letter stream.
type dlqParkedRuns struct{}

func (dlqParkedRuns) ID() string   { return "dlq-parked-runs" }
func (dlqParkedRuns) Version() int { return 1 }
func (dlqParkedRuns) Summary() string {
	return "runs the queue parked on a dead-letter stream (failure code " + string(store.FailureDLQParked) + "): the store's side of the DLQ export"
}

func (i dlqParkedRuns) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	t := newRunTally(i.ID())
	err := eachRun(ctx, src, bson.D{{Key: "failure_code", Value: string(store.FailureDLQParked)}}, func(r runRow) error {
		if r.failureCode != store.FailureDLQParked {
			return nil
		}
		t.fp.Add(r.id, string(r.status))
		t.add(r, true)
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	c := t.census()
	c.Notes = append(c.Notes, "the dead-letter streams themselves are not read here: read the shared one with `"+DLQReadCommand+"`, again with cursor=<next_cursor> until next_cursor is 0 (one page per call), and each dedicated pool's with "+DLQPoolQuery+" in the query")
	return c, nil
}
