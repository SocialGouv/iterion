package runview

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/store"
)

// bornAgainFS rewrites run id's run.json in the filesystem store rooted at
// dir as another birth under the same ID, every other field kept byte for
// byte, and returns the successor's birth.
func bornAgainFS(t *testing.T, dir, id string) string {
	t.Helper()
	p := filepath.Join(dir, "runs", id, "run.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("successor of %s: %v", id, err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("successor of %s: %v", id, err)
	}
	birth := store.NewRunBirthID()
	if doc["birth_id"], err = json.Marshal(birth); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, out, 0o644); err != nil {
		t.Fatalf("successor of %s: %v", id, err)
	}
	return birth
}

// rebornOnScanStore is a filesystem store whose first event scan of run
// target finds it born again under its ID: the window between a listing's
// read of a run's record and its delayed read of the run's events.
type rebornOnScanStore struct {
	store.RunStore
	t           *testing.T
	dir, target string
	successor   string
}

func (s *rebornOnScanStore) Unwrap() store.RunStore { return s.RunStore }

func (s *rebornOnScanStore) ScanEvents(ctx context.Context, runID string, visit func(*store.Event) bool) error {
	if runID == s.target && s.successor == "" {
		s.successor = bornAgainFS(s.t, s.dir, runID)
	}
	return s.RunStore.ScanEvents(ctx, runID, visit)
}

// TestRunListingNodeFilterNeverJudgesARunOnASuccessor is the node filter's
// read of a run's events, made after the listing read the run's record: it
// is made under the observation the record was read under, so a run born
// again under its ID in between is left out of the answer, never judged on
// the journal its successor holds. Both listing paths, the id-by-id scan and
// the indexed window.
func TestRunListingNodeFilterNeverJudgesARunOnASuccessor(t *testing.T) {
	for _, windowed := range []bool{false, true} {
		name := "scan"
		if windowed {
			name = "window"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fs, err := store.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			for _, id := range []string{"kept", "reborn"} {
				if _, err := fs.CreateRun(ctx, id, "wf", nil); err != nil {
					t.Fatal(err)
				}
				if _, err := fs.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, NodeID: "listed-node"}); err != nil {
					t.Fatal(err)
				}
			}
			hook := &rebornOnScanStore{RunStore: fs, t: t, dir: dir, target: "reborn"}
			var st store.RunStore = hook
			if windowed {
				st = &fsWindowStore{RunStore: hook}
			}
			svc, err := NewService(dir, WithStore(st), WithLogger(iterlog.Nop()))
			if err != nil {
				t.Fatal(err)
			}
			got, err := svc.ListRunRecordsCtx(ctx, ListFilter{Node: "listed-node"})
			if err != nil {
				t.Fatalf("ListRunRecordsCtx: %v", err)
			}
			if hook.successor == "" {
				t.Fatal("fixture: the run was never born again between its record and its events")
			}
			if ids := runIDs(got); !slices.Equal(ids, []string{"kept"}) {
				t.Fatalf("the node filter listed %v, want [kept]: the run born again after its record was read is judged on no journal", ids)
			}
		})
	}
}

// TestRunListingFromInsideARunListsEveryRun is a listing made under a run's
// own invocation context (a run's tool listing the store): every run is
// read, and the node filter scans each under its own observation, never only
// the caller. Both listing paths, the id-by-id scan and the indexed window.
func TestRunListingFromInsideARunListsEveryRun(t *testing.T) {
	for _, windowed := range []bool{false, true} {
		name := "scan"
		if windowed {
			name = "window"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fs, err := store.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			for _, id := range []string{"self", "other"} {
				if _, err := fs.CreateRun(ctx, id, "wf", nil); err != nil {
					t.Fatal(err)
				}
				if _, err := fs.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, NodeID: "listed-node"}); err != nil {
					t.Fatal(err)
				}
			}
			var st store.RunStore = fs
			if windowed {
				st = &fsWindowStore{RunStore: fs}
			}
			svc, err := NewService(dir, WithStore(st), WithLogger(iterlog.Nop()))
			if err != nil {
				t.Fatal(err)
			}
			inv, err := store.PrepareRunInvocation(ctx, fs, store.ExistingRunInvocation{ID: "self"})
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range []ListFilter{{}, {Node: "listed-node"}} {
				got, err := svc.ListRunRecordsCtx(inv.Context, f)
				if err != nil {
					t.Fatalf("ListRunRecordsCtx(%+v) from inside self: %v", f, err)
				}
				if ids := runIDs(got); !slices.Equal(ids, []string{"other", "self"}) {
					t.Fatalf("ListRunRecordsCtx(%+v) from inside self listed %v, want [other self]", f, ids)
				}
			}
		})
	}
}

// TestRunListingNodeFilterKeepsAMatchTheScanDelivered: the event scan of a
// run delivers the node's start, then reports the journal's corrupt lines
// (ErrEventsCorrupted, raised once the scan stops). The match the scan
// delivered stands, and the run is listed.
func TestRunListingNodeFilterKeepsAMatchTheScanDelivered(t *testing.T) {
	dir := t.TempDir()
	fs, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, id := range []string{"clean", "corrupt"} {
		if _, err := fs.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "runs", "corrupt", "events.jsonl"), []byte("{not json\n{not json either\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"clean", "corrupt"} {
		for _, e := range []store.Event{{Type: store.EventRunStarted}, {Type: store.EventNodeStarted, NodeID: "n1"}} {
			if _, err := fs.AppendEvent(ctx, id, e); err != nil {
				t.Fatal(err)
			}
		}
	}
	matched := false
	if err := fs.ScanEvents(ctx, "corrupt", func(e *store.Event) bool {
		if e.Type == store.EventNodeStarted && e.NodeID == "n1" {
			matched = true
			return false
		}
		return true
	}); !matched || !errors.Is(err, store.ErrEventsCorrupted) {
		t.Fatalf("fixture: the scan of corrupt matched %v and returned %v, want a match then ErrEventsCorrupted", matched, err)
	}
	svc, err := NewService(dir, WithStore(fs), WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.ListRunRecordsCtx(ctx, ListFilter{Node: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if ids := runIDs(got); !slices.Equal(ids, []string{"corrupt", "clean"}) {
		t.Fatalf("the node filter listed %v, want [corrupt clean]: the match the scan delivered stands", ids)
	}
}
