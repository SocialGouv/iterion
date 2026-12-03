package preflight_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/epoch"
	"github.com/SocialGouv/iterion/pkg/migrate/preflight"
	"github.com/SocialGouv/iterion/pkg/store"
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
// lost its run document, and two finished child runs: one of a live run,
// one whose parent was deleted.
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
	return root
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
	assertItem(t, rep, "run-references", 2, map[string]int64{
		"run-dirs": 14, "run-dirs:deleted": 2, "run-dirs:no-document": 1,
		"runs.parent_run_id": 2, "runs.parent_run_id:dangling": 1,
	}, "r13-orphan")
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

// An empty store root — no runs/ yet — is a census of zero, not an error.
func TestTheFSCensusOfAnEmptyStoreCountsZero(t *testing.T) {
	rep := censusOf(t, t.TempDir())
	for _, it := range rep.Items {
		if it.Count != 0 || it.Error != "" {
			t.Errorf("%s on an empty store: %+v, want zero", it.ID, it)
		}
	}
}
