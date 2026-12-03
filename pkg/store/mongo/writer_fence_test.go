package mongo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/store/blob"
	"github.com/SocialGouv/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// mongoWriterFenceRefusals are rows whose call names an occupied run ID to
// create a historical run: the aborted insert answers, unchanged. The create
// path reports the duplicate key as text without wrapping a sentinel.
var mongoWriterFenceRefusals = map[string]func(error) bool{
	"CreateRun": func(err error) bool {
		return err != nil && strings.HasSuffix(err.Error(), "run "+storetest.FenceRun+" already exists")
	},
}

// mongoWriterFenceTaggedRefusals are rows the iterion_exact build refuses
// with another class than the unbound refusal. Their snapshot claims
// protocol 0 for the protocol-1 document: once protocol 1 is storage, the
// replacement identity check (store.CheckRunDataReplacement) compares the two
// protocols before any binding is.
var mongoWriterFenceTaggedRefusals = map[string]struct {
	err    error
	reason string
}{
	"SaveParkedLaunchRun": {store.ErrRunDataIdentityChanged, "a protocol-0 snapshot cannot replace the protocol-1 document"},
	"SaveRun":             {store.ErrRunDataIdentityChanged, "a protocol-0 snapshot cannot replace the protocol-1 document"},
}

// mongoWriterFenceTaggedBirths are rows that create a run of their own under
// an explicit protocol-1 binding. A build without iterion_exact refuses them
// like every other row; the iterion_exact build honours an explicit binding
// while the store births legacy (docs/agents/engine/exact-qualification-lane.md),
// so there the row births storetest.FenceBirthRun under protocol 1 and leaves
// FenceRun untouched.
var mongoWriterFenceTaggedBirths = map[string]string{
	"CreateRunWithValueFormat": "an explicit protocol-1 binding is honoured while the store births legacy",
}

// TestWriterFenceMongoRefusesProtocolOne is the Mongo twin of
// TestWriterFenceFilesystemRefusesProtocolOne: every derived run-data mutator
// of Store, called without a data binding on a run whose document claims data
// protocol 1, is refused and leaves every document of every collection, every
// blob and the runner scratch tree byte-identical (so collection counts too).
// The refusal is the one each build gives (storetest.UnboundProtocolOneRefusal,
// and mongoWriterFenceTaggedRefusals under iterion_exact). The recorded gaps
// (storetest.WriterFenceMongoGaps) are logged and fail once they hold. Gated
// on ITERION_TEST_MONGO_URI like the conformance suite.
func TestWriterFenceMongoRefusesProtocolOne(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	mutators, err := storetest.RunDataMutators("..", storetest.Impl{Dir: "..", Receiver: "FilesystemRunStore"}, storetest.Impl{Dir: ".", Receiver: "Store"})
	if err != nil {
		t.Fatal(err)
	}
	methods, _, err := storetest.FenceReach(".", "Store", "store", nil)
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for _, m := range mutators {
		if _, ok := methods[m.Name]; ok {
			if _, exempt := storetest.WriterFenceExempt[m.Name]; !exempt {
				want = append(want, m.Name)
			}
		}
	}
	var rows []storetest.WriterFenceRow
	for _, row := range storetest.WriterFenceRows() {
		if _, ok := methods[row.Name]; ok {
			rows = append(rows, row)
			got = append(got, row.Name)
		}
	}
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("rows do not cover the derived Mongo mutators: want %v, got %v", want, got)
	}
	// The rows share one fixture: a row that holds leaves it unchanged, and a
	// row that changed it rebuilds it, so no verdict depends on row order.
	s, ctx := protocolOneMongoRun(t)
	for _, row := range rows {
		before := mongoDigest(t, s)
		err := row.Call(ctx, s)
		changed := diffMongoDigest(before, mongoDigest(t, s))
		t.Run(row.Name, func(t *testing.T) {
			want := storetest.UnboundProtocolOneRefusal
			if refusal, ok := mongoWriterFenceTaggedRefusals[row.Name]; ok && storetest.ProtocolOneStorage {
				want = refusal.err
			}
			match := func(err error) bool { return errors.Is(err, want) }
			if refusal, ok := mongoWriterFenceRefusals[row.Name]; ok {
				match = refusal
			}
			if birth, ok := mongoWriterFenceTaggedBirths[row.Name]; ok && storetest.ProtocolOneStorage {
				requireMongoTaggedBirth(t, ctx, s, row.Name, birth, err, changed)
				return
			}
			held := match(err) && len(changed) == 0
			if gap, ok := storetest.WriterFenceMongoGaps[row.Name]; ok {
				if held {
					t.Fatalf("%s now refuses the protocol-1 run: remove the recorded gap (%s)", row.Name, gap)
				}
				t.Logf("recorded gap %s: err=%v, changed %v (%s)", row.Name, err, changed, gap)
				return
			}
			if len(changed) > 0 {
				t.Errorf("%s changed the store before or despite the fence (err=%v):\n  %s", row.Name, err, strings.Join(changed, "\n  "))
			}
			if !match(err) {
				t.Errorf("%s on a protocol-1 run = %v, want %v", row.Name, err, want)
			}
		})
		if len(changed) > 0 {
			s, ctx = protocolOneMongoRun(t)
		}
	}
}

// requireMongoTaggedBirth holds a mongoWriterFenceTaggedBirths row in the
// iterion_exact build: the call succeeds, only adds documents keyed by
// storetest.FenceBirthRun and births that run under protocol 1.
func requireMongoTaggedBirth(t *testing.T, ctx context.Context, s *Store, name, birth string, err error, changed []string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s in the iterion_exact build = %v, want a protocol-1 birth (%s)", name, err, birth)
	}
	if len(changed) == 0 {
		t.Fatalf("%s in the iterion_exact build changed nothing, want the birth of %s (%s)", name, storetest.FenceBirthRun, birth)
	}
	for _, c := range changed {
		if !strings.HasPrefix(c, "added ") || !strings.HasSuffix(c, fmt.Sprintf(" %q", storetest.FenceBirthRun)) {
			t.Errorf("%s changed %s, outside the run it births", name, c)
		}
	}
	header, err := s.ObserveRunDataHeader(ctx, storetest.FenceBirthRun)
	if err != nil || header.Protocol != store.IncarnationRunData {
		t.Fatalf("%s born header = %+v, %v; want protocol 1 (%s)", name, header, err, birth)
	}
}

// TestWriterFenceMongoToolApprovalGapWritesProtocolOne makes the recorded
// gaps concrete: on a protocol-1 run whose document matches their filters,
// the three tool-approval writers update the document. It fails once a gap
// closes, with the entry to remove.
func TestWriterFenceMongoToolApprovalGapWritesProtocolOne(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	claim := store.ToolApprovalClaim{InteractionID: "approval", Token: "token"}
	for _, tc := range []struct {
		name  string
		state bson.M
		call  func(ctx context.Context, s *Store) (bool, error)
	}{
		{"ClaimToolApprovalResume", bson.M{"status": store.RunStatusPausedWaitingHuman, "version": int64(7), "checkpoint.interaction_id": claim.InteractionID},
			func(ctx context.Context, s *Store) (bool, error) {
				return s.ClaimToolApprovalResume(ctx, storetest.FenceRun, claim, store.RunStatusPausedWaitingHuman, 7)
			}},
		{"GrantOwnedToolPermission", bson.M{"status": store.RunStatusRunning, "tool_approval_claim": claim},
			func(ctx context.Context, s *Store) (bool, error) {
				return s.GrantOwnedToolPermission(ctx, storetest.FenceRun, claim, map[string][]string{"tool": {"x"}})
			}},
		{"SpendToolApproval", bson.M{"status": store.RunStatusRunning, "tool_approval_claim": claim},
			func(ctx context.Context, s *Store) (bool, error) {
				return s.SpendToolApproval(ctx, storetest.FenceRun, claim)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, ok := storetest.WriterFenceMongoGaps[tc.name]; !ok {
				t.Fatalf("%s is not a recorded gap: delete this row", tc.name)
			}
			s, ctx := protocolOneMongoRun(t)
			if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": storetest.FenceRun}, bson.M{"$set": tc.state}); err != nil {
				t.Fatal(err)
			}
			before := mongoDigest(t, s)
			wrote, err := tc.call(ctx, s)
			changed := diffMongoDigest(before, mongoDigest(t, s))
			if errors.Is(err, storetest.UnboundProtocolOneRefusal) && len(changed) == 0 {
				t.Fatalf("%s now refuses the protocol-1 run: remove it from storetest.WriterFenceMongoGaps", tc.name)
			}
			if err != nil || !wrote || len(changed) == 0 {
				t.Fatalf("%s gap fixture did not reach the write: wrote=%v err=%v changed=%v", tc.name, wrote, err, changed)
			}
			t.Logf("recorded gap %s wrote the protocol-1 run: %v", tc.name, changed)
		})
	}
}

// writerFenceNoteAuthor is the author of the note the protocol-1 fixture seeds.
const writerFenceNoteAuthor = "alice"

// mongoWriterFenceCrossRunGaps are the methods of
// storetest.WriterFenceNotRunScoped that write the Mongo protocol-1 run today.
// TestWriterFenceMongoCrossRunWritersWriteProtocolOne shows each one writing
// and fails once it stops, so the record cannot outlive the gap.
var mongoWriterFenceCrossRunGaps = map[string]string{
	"PutIRBlob":           "writes ir/<logicalID>.json in the run's legacy IR key space with no data-header read, for the run ID and its -bundle- IDs",
	"ReattributeRunNotes": "the erasure rewrites the matching author in both note domains with no run filter, a protocol-1 run's notes included",
}

// TestWriterFenceMongoCrossRunWritersWriteProtocolOne gives each Mongo
// cross-run gap its runtime twin on the protocol-1 fixture. PruneDeletionMarkers
// is not a Mongo gap: its reap of an aged tombstone of the protocol-1 run is
// refused unchanged, with the refusal each build gives an unbound context
// (storetest.UnboundProtocolOneRefusal).
func TestWriterFenceMongoCrossRunWritersWriteProtocolOne(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	// changed, when set, is the exact digest change a recorded gap makes.
	type twin struct {
		setup   func(ctx context.Context, s *Store) error
		call    func(ctx context.Context, s *Store) error
		changed []string
	}
	cases := map[string]twin{
		"PruneDeletionMarkers": {
			setup: func(ctx context.Context, s *Store) error {
				_, err := s.runs.UpdateOne(ctx, bson.M{"_id": storetest.FenceRun}, bson.M{"$set": bson.M{"deleted_at": time.Now().Add(-48 * time.Hour)}})
				return err
			},
			call: func(ctx context.Context, s *Store) error {
				n, err := s.PruneDeletionMarkers(ctx, time.Now())
				t.Logf("PruneDeletionMarkers reaped %d", n)
				return err
			},
		},
		"PutIRBlob": {
			call: func(ctx context.Context, s *Store) error {
				key, err := s.PutIRBlob(ctx, blob.FrozenProgramLogicalKey(storetest.FenceRun, "d"), []byte("x"))
				if want := "ir/" + storetest.FenceRun + "-bundle-program-d.json"; err == nil && key != want {
					return fmt.Errorf("PutIRBlob key = %q, want %q", key, want)
				}
				return err
			},
			changed: []string{"added blob/ir/" + storetest.FenceRun + "-bundle-program-d.json"},
		},
		"ReattributeRunNotes": {
			call: func(ctx context.Context, s *Store) error {
				n, err := s.ReattributeRunNotes(ctx, writerFenceNoteAuthor, "erased")
				t.Logf("ReattributeRunNotes rewrote %d", n)
				return err
			},
		},
	}
	for name := range mongoWriterFenceCrossRunGaps {
		if _, ok := storetest.WriterFenceNotRunScoped[name]; !ok {
			t.Errorf("%s is a cross-run gap but not in storetest.WriterFenceNotRunScoped", name)
		}
		if _, ok := cases[name]; !ok {
			t.Errorf("cross-run gap %s has no runtime twin", name)
		}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneMongoRun(t)
			if tc.setup != nil {
				if err := tc.setup(ctx, s); err != nil {
					t.Fatal(err)
				}
			}
			before := mongoDigest(t, s)
			err := tc.call(ctx, s)
			changed := diffMongoDigest(before, mongoDigest(t, s))
			gap, recorded := mongoWriterFenceCrossRunGaps[name]
			switch {
			case !recorded:
				if len(changed) > 0 || !errors.Is(err, storetest.UnboundProtocolOneRefusal) {
					t.Fatalf("%s on the protocol-1 run = %v, changed %v; want %v and no change", name, err, changed, storetest.UnboundProtocolOneRefusal)
				}
			case len(changed) == 0:
				t.Fatalf("%s no longer writes the protocol-1 run (err=%v): remove it from mongoWriterFenceCrossRunGaps", name, err)
			case err != nil:
				t.Fatalf("%s wrote the protocol-1 run and failed: %v (%v)", name, err, changed)
			case tc.changed != nil && !slices.Equal(changed, tc.changed):
				t.Fatalf("%s changed %v on the protocol-1 run, want %v", name, changed, tc.changed)
			default:
				t.Logf("recorded gap %s wrote the protocol-1 run (%s): %v", name, gap, changed)
			}
		})
	}
}

// protocolOneMongoRun seeds a historical run with one record of every
// sidecar the rows touch, then sets data_protocol 1 on its document.
func protocolOneMongoRun(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s, ctx := valueFormatMongo(t, false)
	run := storetest.FenceRun
	r, err := s.CreateRun(ctx, run, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	seed := []func() error{
		func() error { _, err := s.AppendEvent(ctx, run, store.Event{Type: store.EventRunStarted}); return err },
		func() error {
			return s.WriteArtifact(ctx, &store.Artifact{RunID: run, NodeID: "node", Version: 1, Data: map[string]any{"v": 1}})
		},
		func() error {
			return s.WriteInteraction(ctx, &store.Interaction{ID: "interaction", RunID: run, NodeID: "node"})
		},
		func() error { return s.AppendQueuedMessage(ctx, run, store.QueuedUserMessage{ID: "m1", Text: "x"}) },
		func() error { return s.AppendRunLog(ctx, run, 0, []byte("log\n")) },
		func() error {
			return s.WriteAttachment(ctx, run, store.AttachmentRecord{Name: "a.txt", MIME: "text/plain", Size: 1}, bytes.NewReader([]byte("a")))
		},
		func() error { _, err := s.AddWatchedIssues(ctx, run, []string{"watched"}); return err },
		func() error {
			_, err := s.AppendRunNote(ctx, run, store.RunNote{Author: writerFenceNoteAuthor, Body: "note"})
			return err
		},
		func() error { return s.WriteTurn(ctx, &store.TurnCheckpoint{RunID: run, NodeID: "node", TurnIndex: 1}) },
		func() error { return s.PutBackendSession(ctx, run, "session", []byte("old")) },
		func() error { return s.PutScratchBank(ctx, run, bytes.NewReader([]byte("old")), 3) },
		func() error {
			_, _, err := s.ClaimRouteDecision(ctx, store.RouteDecision{RunID: run, OutcomeSeq: 1}, time.Now().UTC())
			return err
		},
		func() error {
			return s.PutCodemodeScratch(ctx, run, "seed", json.RawMessage(`0`), store.CodemodeScratchLimits{Entries: 8, Bytes: 4096})
		},
	}
	for i, step := range seed {
		if err := step(); err != nil {
			t.Fatalf("seed step %d: %v", i, err)
		}
	}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": run}, bson.M{"$set": bson.M{"data_protocol": 1}}); err != nil {
		t.Fatal(err)
	}
	header, err := s.ObserveRunDataHeader(ctx, run)
	if err != nil || header.Protocol != store.IncarnationRunData || header.BirthID != r.BirthID {
		t.Fatalf("fixture header = %+v, %v; want protocol 1 under birth %q", header, err, r.BirthID)
	}
	return s, ctx
}

// mongoDigest maps every document of every collection and every blob to a
// content hash, and every path of the run-files scratch roots to its kind,
// mode and content hash.
func mongoDigest(t *testing.T, s *Store) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := map[string]string{}
	names, err := s.db.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		cur, err := s.db.Collection(name).Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
		if err != nil {
			t.Fatal(err)
		}
		for cur.Next(ctx) {
			out[fmt.Sprintf("%s %s", name, cur.Current.Lookup("_id"))] = fmt.Sprintf("%x", sha256.Sum256(cur.Current))
		}
		if err := errors.Join(cur.Err(), cur.Close(ctx)); err != nil {
			t.Fatal(err)
		}
	}
	blob, ok := s.blob.(*inMemoryBlob)
	if !ok {
		t.Fatalf("writer fence digest needs the in-memory blob, got %T", s.blob)
	}
	for key, body := range blob.data {
		out["blob/"+key] = fmt.Sprintf("%x", sha256.Sum256(body))
	}
	if s.runFilesScratch == "" {
		t.Fatal("writer fence digest needs a run-files scratch root")
	}
	// The legacy root and its -v2 / -incarnations siblings
	// (runFilesScratchDirForFormat, runFilesScratchIncarnation).
	for _, root := range []string{s.runFilesScratch, s.runFilesScratch + "-v2", s.runFilesScratch + "-incarnations"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) && path == root {
				return filepath.SkipDir
			}
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			switch {
			case d.Type()&fs.ModeSymlink != 0:
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				out["scratch/"+path] = "symlink " + target
			case d.IsDir():
				out["scratch/"+path] = fmt.Sprintf("dir %v", info.Mode())
			default:
				body, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				out["scratch/"+path] = fmt.Sprintf("file %v %x", info.Mode(), sha256.Sum256(body))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func diffMongoDigest(before, after map[string]string) []string {
	var out []string
	for key, b := range before {
		if a, ok := after[key]; !ok {
			out = append(out, "removed "+key)
		} else if a != b {
			out = append(out, "changed "+key)
		}
	}
	for key := range after {
		if _, ok := before[key]; !ok {
			out = append(out, "added "+key)
		}
	}
	sort.Strings(out)
	return out
}
