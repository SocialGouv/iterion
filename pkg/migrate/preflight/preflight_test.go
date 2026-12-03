package preflight_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/assistantmission"
	"github.com/SocialGouv/iterion/pkg/connector/intake"
	"github.com/SocialGouv/iterion/pkg/dispatcher/native"
	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/epoch"
	"github.com/SocialGouv/iterion/pkg/migrate/preflight"
	"github.com/SocialGouv/iterion/pkg/runwatch"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
)

// fixtureRun is one run of the census fixtures: its status, failure code,
// whether it holds a forge publish grant on a pull request, and the scratch
// bank it parks (none, a gzip'd one, or bytes that are not gzip).
type fixtureRun struct {
	id     string
	status store.RunStatus
	code   store.FailureCode
	inputs map[string]any
	bank   string
}

const (
	bankGzip  = "gzip"
	bankPlain = "plain"
)

var gatingInputs = map[string]any{store.ForgePublishTokenVar: "grant", "pr_url": "https://forge.example/o/r/pull/1"}

// censusFixture is the store every census test seeds: one or more runs in
// every status, two gating runs among those to drain and two that do not
// count (a finished one, and one with a grant but no pull request), one
// DLQ-parked run, three scratch banks, a deleted run, a run directory that
// lost its run document, two finished child runs (one of a live run, one
// whose parent was deleted), a finished fork with its delegation and
// lineage, a deleted run whose delete stopped after its tombstone, the
// platform's records a local server keeps (seedFSPointers), incarnation
// run data and per-run worktrees and merge clones.
var censusFixture = []fixtureRun{
	{id: "r01-running", status: store.RunStatusRunning, inputs: gatingInputs, bank: bankPlain},
	{id: "r02-running", status: store.RunStatusRunning, inputs: map[string]any{store.ForgePublishTokenVar: "grant"}},
	{id: "r03-human", status: store.RunStatusPausedWaitingHuman, bank: bankGzip},
	{id: "r04-operator", status: store.RunStatusPausedOperator},
	{id: "r05-queued", status: store.RunStatusQueued},
	{id: "r06-resumable", status: store.RunStatusFailedResumable, inputs: gatingInputs, bank: bankGzip},
	{id: "r07-resumable", status: store.RunStatusFailedResumable, code: store.FailureDLQParked},
	{id: "r08-resumable", status: store.RunStatusFailedResumable},
	{id: "r09-finished", status: store.RunStatusFinished, inputs: gatingInputs},
	{id: "r10-failed", status: store.RunStatusFailed},
	{id: "r11-cancelled", status: store.RunStatusCancelled},
}

// The counts the fixture must give, per item: a status dropped from the set
// the cut drains, or from the human queue, reddens them.
var wantDrain = map[string]int64{
	"status:running": 2, "status:paused_waiting_human": 1, "status:paused_operator": 1,
	"status:queued": 1, "status:failed_resumable": 3,
}

func seedFSFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	s, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, r := range censusFixture {
		if _, err := s.CreateRun(ctx, r.id, "wf", r.inputs); err != nil {
			t.Fatalf("create %s: %v", r.id, err)
		}
		if err := s.UpdateRunStatusCoded(ctx, r.id, r.status, "", r.code); err != nil {
			t.Fatalf("set %s to %s: %v", r.id, r.status, err)
		}
		if r.bank != "" {
			body := []byte("not a gzip stream")
			if r.bank == bankGzip {
				var buf bytes.Buffer
				zw := gzip.NewWriter(&buf)
				if _, err := zw.Write([]byte("scratch")); err != nil {
					t.Fatal(err)
				}
				if err := zw.Close(); err != nil {
					t.Fatal(err)
				}
				body = buf.Bytes()
			}
			if err := s.PutScratchBank(ctx, r.id, bytes.NewReader(body), int64(len(body))); err != nil {
				t.Fatalf("bank %s: %v", r.id, err)
			}
		}
	}
	if _, err := s.CreateRun(ctx, "r12-deleted", "wf", gatingInputs); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRun(ctx, "r12-deleted"); err != nil {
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
	orphan := filepath.Join(root, store.FSRunsDir, "r13-orphan")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "events.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedFSRunLinks(t, s)
	// A delete writes its tombstone first and then removes the directory's
	// entries: one that stopped in between leaves the run's records.
	if _, err := s.CreateRun(ctx, "r20-interrupted", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, store.FSRunsDir, "r20-interrupted", store.FSRunDeletionMarker), []byte("2026-12-01T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedFSPointers(t, root)
	// Incarnation run data, one of a live run and one of a run no directory
	// holds; a default build writes none (the protocol is dormant), so it is
	// laid out as store.FSRunDataDir documents it.
	for _, run := range []string{"r01-running", "r21-gone-data"} {
		dir := filepath.Join(root, store.FSRunDataDir, "f2", run, "birth-1", "notes")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "1.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A run's worktree (pkg/runtime/worktree.go) and merge clone
	// (pkg/runview/merge_remote.go), of a live run and of the deleted
	// r12-deleted, laid out where their owners create them, beside the
	// pool's dot-prefixed store state, which holds no run.
	for _, dir := range []string{"worktrees/r01-running", "worktrees/r12-deleted", "worktrees/.state", "merges/r12-deleted"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// seedFSRunLinks writes a finished fork through the store: forked from the
// deleted r12-deleted, delegated from the live r09-finished, its lineage
// rooted at r19-gone, which no run directory holds.
func seedFSRunLinks(t *testing.T, s *store.FilesystemRunStore) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "r18-fork", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, "r18-fork", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadRun(ctx, "r18-fork")
	if err != nil {
		t.Fatal(err)
	}
	r.ForkedFrom = "r12-deleted"
	r.Delegation = &store.RunDelegation{SourceRunID: "r09-finished", Kind: "repair"}
	r.ExecutionContext = &store.ExecutionContext{Version: 1, Lineage: store.LineageContext{RootRunID: "r19-gone"}}
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
}

// seedFSPointers writes, through each owner's filesystem store at the path
// the local server opens it, the platform's records that point at a run:
// one pointing at a live run (r01-running, r03-human), one at a run that is
// not there (r13-orphan, r17-gone-parent, r19-gone), and records that leave
// the pointer blank, which point at no run.
func seedFSPointers(t *testing.T, root string) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	watches := runwatch.NewFSStore(root)
	if err := watches.CreateWatch(ctx, runwatch.Watch{ID: "w1", TargetRunID: "r01-running", AssistantRunID: "r13-orphan", State: runwatch.WatchActive, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"r01-running", "r19-gone"} {
		if _, _, err := watches.EnsureRunObservation(ctx, "w1", "", runwatch.RunObservation{RunID: run, FirstObservedAt: now}, now); err != nil {
			t.Fatalf("observe %s: %v", run, err)
		}
	}
	for _, ep := range []runwatch.Episode{
		{ID: "e1", WatchID: "w1", TargetRunID: "r01-running", ObservedRunID: "r13-orphan", AssistantRunID: "r01-running"},
		{ID: "e2", WatchID: "w1", TargetRunID: "r13-orphan", AssistantRunID: "r01-running", PausedRunID: "r03-human"},
	} {
		if created, err := watches.CreateEpisode(ctx, ep); err != nil || !created {
			t.Fatalf("create episode %s: created %v, %v", ep.ID, created, err)
		}
	}
	missions := assistantmission.NewFSStore(root)
	if _, created, err := missions.CreateOrGet(ctx, assistantmission.Mission{
		ID: "m1", OperatorID: "u1", InvocationKey: "inv-1", TargetRunID: "r13-orphan", AssistantRunID: "r01-running",
	}); err != nil || !created {
		t.Fatalf("create mission: created %v, %v", created, err)
	}
	claimed, ok, err := missions.Claim(ctx, "m1", "census-test", now, time.Hour)
	if err != nil || !ok {
		t.Fatalf("claim mission: claimed %v, %v", ok, err)
	}
	claimed.Receipts = append(claimed.Receipts, assistantmission.ActionReceipt{ID: "rc1", Action: "resume", AssistantRunID: "r19-gone"})
	if _, err := missions.UpdateClaimed(ctx, claimed, "census-test"); err != nil {
		t.Fatalf("record a receipt: %v", err)
	}
	subs := trigger.NewFileSubscriptionStore(trigger.SubscriptionJournalPath(root))
	for _, sub := range []struct{ id, run string }{{"sub-live", "r01-running"}, {"sub-gone", "r19-gone"}, {"sub-none", ""}} {
		if err := subs.Create(ctx, trigger.Subscription{ID: sub.id, BotID: "bot"}); err != nil {
			t.Fatalf("create subscription %s: %v", sub.id, err)
		}
		if sub.run == "" {
			continue
		}
		if err := subs.MarkRunOutcome(ctx, sub.id, sub.run, "finished", "", "", now); err != nil {
			t.Fatalf("subscription %s last run: %v", sub.id, err)
		}
	}
	// Two pairs of one intake: one launched on a run that is not there, one
	// still pending, its run blank.
	pairs := intake.NewFileStore(filepath.Join(root, "connector", "intakes.json"))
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
	board, err := native.NewStore(filepath.Join(root, "dispatcher"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = board.Close() }()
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

// censusOf runs the epoch's census items on the filesystem store at root.
func censusOf(t *testing.T, root string) migrate.CensusReport {
	t.Helper()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := (&migrate.Runner{Registry: reg, Handles: h}).CensusItems(context.Background())
	if err != nil {
		t.Fatalf("census: %v (report %+v)", err, rep)
	}
	return rep
}

func itemOf(t *testing.T, rep migrate.CensusReport, id string) migrate.ItemReport {
	t.Helper()
	for _, it := range rep.Items {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("the report has no item %s", id)
	return migrate.ItemReport{}
}

func assertItem(t *testing.T, rep migrate.CensusReport, id string, count int64, breakdown map[string]int64, refs ...string) {
	t.Helper()
	it := itemOf(t, rep, id)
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

func TestTheFSCensusCountsTheFixtureExactly(t *testing.T) {
	rep := censusOf(t, seedFSFixture(t))
	assertItem(t, rep, "runs-to-drain", 8, wantDrain)
	assertItem(t, rep, "human-queue", 4,
		map[string]int64{"status:paused_waiting_human": 1, "status:failed_resumable": 3},
		"r03-human", "r06-resumable", "r07-resumable", "r08-resumable")
	assertItem(t, rep, "forge-gated-runs", 2,
		map[string]int64{"status:running": 1, "status:failed_resumable": 1},
		"r01-running", "r06-resumable")
	assertItem(t, rep, "dlq-parked-runs", 1, map[string]int64{"status:failed_resumable": 1}, "r07-resumable")
	assertItem(t, rep, "run-references", 19, wantFSRunReferences(), "r13-orphan", "r20-interrupted")
	assertItem(t, rep, "scratch-banks", 3,
		map[string]int64{"not-gzip": 1, "status:running": 1, "status:paused_waiting_human": 1, "status:failed_resumable": 1},
		"r01-running", "r03-human", "r06-resumable")
	for _, id := range []string{"untenanted-documents", "pre-lineage-sessions", "orgs", "memory-entries", "fleet-registry"} {
		if it := itemOf(t, rep, id); it.Applies || it.Reason == "" || it.Count != 0 {
			t.Errorf("%s on a filesystem store: %+v, want not applicable with its reason", id, it)
		}
	}
	if len(rep.Items) != len(preflight.Items()) {
		t.Fatalf("the report has %d items, the preflight %d", len(rep.Items), len(preflight.Items()))
	}
}

// wantFSRunReferences is run-references on the fixture: the run directories
// (r13-orphan without its document, r20-interrupted deleted with its
// records left), the live runs' links, the platform's pointers a local
// server keeps — total and dangling per collection.field, the labels the
// cloud census uses — the incarnation run data, and the per-run worktrees
// and merge clones.
func wantFSRunReferences() map[string]int64 {
	want := map[string]int64{
		"run-dirs": 15, "run-dirs:deleted": 3, "run-dirs:deleted-leftover": 1, "run-dirs:no-document": 1,
		// r13-orphan, r20-interrupted, r17-gone-parent, r12-deleted,
		// r19-gone, r21-gone-data.
		"dangling-runs": 6,
	}
	for label, n := range map[string][2]int64{
		"runs.parent_run_id":                            {2, 1},
		"runs.forked_from":                              {1, 1},
		"runs.delegation.source_run_id":                 {1, 0},
		"runs.execution_context.lineage.root_run_id":    {1, 1},
		"connector_pairs.run_id":                        {1, 1},
		"assistant_run_watches.target_run_id":           {1, 0},
		"assistant_run_watches.assistant_run_id":        {1, 1},
		"assistant_run_watches.observations.run_id":     {2, 1},
		"assistant_run_watch_episodes.target_run_id":    {2, 1},
		"assistant_run_watch_episodes.observed_run_id":  {1, 1},
		"assistant_run_watch_episodes.assistant_run_id": {2, 0},
		"assistant_run_watch_episodes.paused_run_id":    {1, 0},
		"assistant_missions.target_run_id":              {1, 1},
		"assistant_missions.assistant_run_id":           {1, 0},
		"assistant_missions.receipts.assistant_run_id":  {1, 1},
		"trigger_subscriptions.last_run_id":             {2, 1},
		"board_issues.issue.lastrunid":                  {1, 1},
		"board_issues.issue.runs.runid":                 {2, 1},
		"board_issues.issue.gaveup.runid":               {1, 1},
		store.FSRunDataDir:                              {2, 1},
		"worktrees":                                     {2, 1},
		"merges":                                        {1, 1},
	} {
		want[label], want[label+":dangling"] = n[0], n[1]
	}
	return want
}

// Same store, same report: the census reads no clock and no map order.
func TestTheFSCensusIsRepeatable(t *testing.T) {
	root := seedFSFixture(t)
	first, second := censusOf(t, root), censusOf(t, root)
	a, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) || first.Fingerprint == "" {
		t.Fatalf("two censuses of one store differ:\n first %s\nsecond %s", a, b)
	}
	s, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(context.Background(), "r04-operator", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	third := censusOf(t, root)
	if third.Fingerprint == first.Fingerprint || itemOf(t, third, "runs-to-drain").Fingerprint == itemOf(t, first, "runs-to-drain").Fingerprint {
		t.Fatal("a run that left the drain set kept the census fingerprint")
	}
}

// A store the run store opened and that holds no run is a census of zero.
func TestTheFSCensusOfAnEmptyStoreCountsZero(t *testing.T) {
	root := t.TempDir()
	if _, err := store.New(root); err != nil {
		t.Fatal(err)
	}
	rep := censusOf(t, root)
	for _, it := range rep.Items {
		if it.Count != 0 || it.Error != "" {
			t.Errorf("%s on an empty store: %+v, want zero", it.ID, it)
		}
	}
}

// A directory the run store never opened — a mistyped --store-dir — is no
// store: the census fails, naming runs/, rather than count every item at 0.
func TestTheFSCensusRefusesARootThatIsNotAStore(t *testing.T) {
	h, err := migrate.OpenFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := (&migrate.Runner{Registry: reg, Handles: h}).CensusItems(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no runs/ directory") {
		t.Fatalf("census of a root that is not a store: err = %v, want the missing runs/ named", err)
	}
	if rep.Fingerprint != "" {
		t.Fatalf("census of a root that is not a store carries a fingerprint: %+v", rep)
	}
	for _, id := range []string{"runs-to-drain", "human-queue", "forge-gated-runs", "dlq-parked-runs", "run-references", "scratch-banks"} {
		if it := itemOf(t, rep, id); it.Error == "" {
			t.Errorf("%s on a root that is not a store: %+v, want it failed", id, it)
		}
	}
}
