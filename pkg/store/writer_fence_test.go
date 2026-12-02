package store_test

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
	"github.com/SocialGouv/iterion/pkg/store/storetest"
)

// writerFenceImpls are the two run stores whose writers the protocol fence
// must cover.
var writerFenceImpls = []storetest.Impl{{Dir: ".", Receiver: "FilesystemRunStore"}, {Dir: "mongo", Receiver: "Store"}}

// fsWriterFenceRefusals are filesystem rows whose call names an occupied run
// ID to create a historical run: the no-replace refusal answers before any
// header read, and the tree stays identical.
var fsWriterFenceRefusals = map[string]struct {
	err    error
	reason string
}{
	"CreateQueuedRun": {fs.ErrExist, "creates a historical run under an unused ID only"},
	"CreateRun":       {fs.ErrExist, "creates a historical run under an unused ID only"},
}

// fsWriterFenceGaps are filesystem rows that write through the fence today.
// The test logs what each writes and fails once the row stops writing,
// whatever it answers, so the record cannot outlive the gap.
var fsWriterFenceGaps = map[string]string{
	"DeleteRun": "an unbound delete checks the value format only (checkDeletionHeaderLocked), so it tombstones and sweeps a protocol-1 run's legacy layout; a bound delete is refused",
}

// TestWriterFenceNegativeSpace pins the v7 writer fence on the AST: every
// exported run-data mutator of the filesystem and Mongo run stores, derived
// from the pkg/store interface types, reaches RequireRunDataStorage — through
// valueRecordFormatLocked / lockRunMetadataMutation (filesystem, both reach
// loadRunRawContext) or withValueRecordWrite / readRunFormatObservation
// (Mongo) — unless it is an exemption that writes no run data. The walk is
// closed: an exported non-observer interface method the stores declare that
// names no run must be recorded in storetest.WriterFenceNotRunScoped. Reachability
// is path-insensitive: a method that meets the fence on one branch only passes
// here, and the runtime rows below catch it (fsWriterFenceGaps).
func TestWriterFenceNegativeSpace(t *testing.T) {
	mutators, err := storetest.RunDataMutators(".", writerFenceImpls...)
	if err != nil {
		t.Fatal(err)
	}
	fsMethods, storeFuncs, err := storetest.FenceReach(".", "FilesystemRunStore", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	mongoMethods, _, err := storetest.FenceReach("mongo", "Store", "store", storeFuncs)
	if err != nil {
		t.Fatal(err)
	}
	if len(mutators) < 80 {
		t.Fatalf("derived %d run-data mutators; the interface walk lost its input", len(mutators))
	}
	isMutator := map[string]bool{}
	var unfenced []string
	for _, m := range mutators {
		isMutator[m.Name] = true
		for _, impl := range []struct {
			name    string
			methods map[string]bool
			gaps    map[string]string
		}{{"filesystem", fsMethods, nil}, {"mongo", mongoMethods, storetest.WriterFenceMongoGaps}} {
			fenced, implemented := impl.methods[m.Name]
			_, exempt := storetest.WriterFenceExempt[m.Name]
			_, gap := impl.gaps[m.Name]
			switch {
			case !implemented:
			case fenced && gap:
				unfenced = append(unfenced, fmt.Sprintf("%s.%s reaches the fence: remove its recorded gap", impl.name, m.Name))
			case !fenced && !exempt && !gap:
				unfenced = append(unfenced, fmt.Sprintf("%s.%s %v writes run data without reaching %s", impl.name, m.Name, m.Interfaces, storetest.FenceFunc))
			}
		}
	}
	for _, list := range []map[string]string{storetest.WriterFenceExempt, storetest.WriterFenceMongoGaps} {
		for name := range list {
			if !isMutator[name] {
				unfenced = append(unfenced, name+" is listed (exemption or gap) but is no longer a derived run-data mutator")
			}
		}
	}
	for name := range storetest.WriterFenceMongoGaps {
		if _, ok := mongoMethods[name]; !ok {
			unfenced = append(unfenced, "mongo."+name+" is a listed gap but Store does not implement it")
		}
	}
	unscoped, err := storetest.NotRunScopedMethods(".", writerFenceImpls...)
	if err != nil {
		t.Fatal(err)
	}
	isUnscoped := map[string]bool{}
	for _, m := range unscoped {
		isUnscoped[m.Name] = true
		if _, ok := storetest.WriterFenceNotRunScoped[m.Name]; !ok {
			unfenced = append(unfenced, fmt.Sprintf("%s %v names no run the derivation recognizes: record what it writes in storetest.WriterFenceNotRunScoped, or name its run parameter id, runID or parentRunID", m.Name, m.Interfaces))
		}
	}
	for name := range storetest.WriterFenceNotRunScoped {
		if !isUnscoped[name] {
			unfenced = append(unfenced, name+" is listed in storetest.WriterFenceNotRunScoped but is no longer a declared, non-observer, not-run-scoped interface method")
		}
	}
	var want, got []string
	for _, m := range mutators {
		_, fsImpl := fsMethods[m.Name]
		_, mongoImpl := mongoMethods[m.Name]
		if _, exempt := storetest.WriterFenceExempt[m.Name]; !exempt && (fsImpl || mongoImpl) {
			want = append(want, m.Name)
		}
	}
	for _, row := range storetest.WriterFenceRows() {
		got = append(got, row.Name)
	}
	slices.Sort(got)
	if !slices.Equal(want, got) {
		unfenced = append(unfenced, fmt.Sprintf("storetest.WriterFenceRows does not cover the derived mutators: missing %v, extra %v", difference(want, got), difference(got, want)))
	}
	sort.Strings(unfenced)
	if len(unfenced) > 0 {
		t.Fatalf("protocol-1 writer fence:\n  %s", strings.Join(unfenced, "\n  "))
	}
	for _, m := range mutators {
		t.Logf("mutator %s %v", m.Name, m.Interfaces)
	}
}

// TestWriterFenceBirthPublication: a birth reservation is exempt only because
// its publication checks the RunCreateSpec protocol.
func TestWriterFenceBirthPublication(t *testing.T) {
	_, storeFuncs, err := storetest.FenceReach(".", "FilesystemRunStore", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, impl := range []struct {
		dir, receiver, qualifier string
	}{{".", "filesystemRunBirth", ""}, {"mongo", "runBirth", "store"}} {
		methods, _, err := storetest.FenceReach(impl.dir, impl.receiver, impl.qualifier, storeFuncs)
		if err != nil {
			t.Fatal(err)
		}
		fenced, ok := methods["Publish"]
		if !ok || !fenced {
			t.Fatalf("%s.Publish implemented=%v reaches %s=%v", impl.receiver, ok, storetest.FenceFunc, fenced)
		}
	}
}

// TestWriterFenceFilesystemRefusesProtocolOne pins the filesystem writer
// fence: every derived run-data mutator of FilesystemRunStore, called on a
// run whose data binding claims protocol 1, answers ErrRunDataCapability and
// leaves the store tree byte-identical. The rows must cover exactly the
// derived mutator set minus its exemptions, so a new mutator fails here until
// its row exists.
func TestWriterFenceFilesystemRefusesProtocolOne(t *testing.T) {
	mutators, err := storetest.RunDataMutators(".", writerFenceImpls...)
	if err != nil {
		t.Fatal(err)
	}
	fsMethods, _, err := storetest.FenceReach(".", "FilesystemRunStore", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for _, m := range mutators {
		if _, ok := fsMethods[m.Name]; ok {
			if _, exempt := storetest.WriterFenceExempt[m.Name]; !exempt {
				want = append(want, m.Name)
			}
		}
	}
	var rows []storetest.WriterFenceRow
	for _, row := range storetest.WriterFenceRows() {
		if _, ok := fsMethods[row.Name]; ok {
			rows = append(rows, row)
			got = append(got, row.Name)
		}
	}
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("rows do not cover the derived filesystem mutators:\n missing %v\n extra   %v", difference(want, got), difference(got, want))
	}
	for _, row := range rows {
		t.Run(row.Name, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneFilesystemRun(t)
			before := treeDigest(t, s.Root())
			err := row.Call(ctx, s)
			changed := diffDigest(before, treeDigest(t, s.Root()))
			wantErr, why := store.ErrRunDataCapability, "the protocol-1 fence"
			if refusal, ok := fsWriterFenceRefusals[row.Name]; ok {
				wantErr, why = refusal.err, refusal.reason
			}
			if gap, ok := fsWriterFenceGaps[row.Name]; ok {
				if len(changed) == 0 {
					t.Fatalf("%s no longer writes the protocol-1 run (err=%v): remove the recorded gap (%s)", row.Name, err, gap)
				}
				t.Logf("recorded gap %s: err=%v, changed %d paths (%s)", row.Name, err, len(changed), gap)
				return
			}
			if len(changed) > 0 {
				t.Errorf("%s changed the store before or despite the fence (err=%v):\n  %s", row.Name, err, strings.Join(changed, "\n  "))
			}
			if !errors.Is(err, wantErr) {
				t.Errorf("%s on a protocol-1 run = %v, want %v (%s)", row.Name, err, wantErr, why)
			}
		})
	}
}

// TestWriterFenceFilesystemBoundDeleteRefusesProtocolOne: the DeleteRun gap
// is the unbound path only. A delete carrying the run's data binding compares
// the strict header under the run lock and meets the fence.
func TestWriterFenceFilesystemBoundDeleteRefusesProtocolOne(t *testing.T) {
	s, ctx := protocolOneFilesystemRun(t)
	header, err := s.ObserveRunDataHeader(ctx, storetest.FenceRun)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.CaptureRunDataBinding(header)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.WithRunDataBinding(ctx, binding)
	if err != nil {
		t.Fatal(err)
	}
	before := treeDigest(t, s.Root())
	err = s.DeleteRun(bound, storetest.FenceRun)
	if changed := diffDigest(before, treeDigest(t, s.Root())); len(changed) > 0 {
		t.Errorf("bound DeleteRun changed the store (err=%v):\n  %s", err, strings.Join(changed, "\n  "))
	}
	if !errors.Is(err, store.ErrRunDataCapability) {
		t.Fatalf("bound DeleteRun of a protocol-1 run = %v, want %v", err, store.ErrRunDataCapability)
	}
}

// writerFenceNoteAuthor is the author of the note the protocol-1 fixture seeds.
const writerFenceNoteAuthor = "alice"

// fsWriterFenceCrossRunGaps are the methods of storetest.WriterFenceNotRunScoped
// that write the filesystem protocol-1 run today.
// TestWriterFenceFilesystemCrossRunWritersWriteProtocolOne shows each one
// writing and fails once it stops, so the record cannot outlive the gap.
var fsWriterFenceCrossRunGaps = map[string]string{
	"PruneDeletionMarkers": "the reap of an aged tombstone checks the unbound header by value format only (checkDeletionHeaderLocked, the DeleteRun gap) and removes a protocol-1 run whose run.json survived beside its marker",
	"ReattributeRunNotes":  "the erasure rewrites the matching author in every run's notes, a protocol-1 run's included",
}

// TestWriterFenceFilesystemCrossRunWritersWriteProtocolOne gives each
// filesystem cross-run gap its runtime twin on the protocol-1 fixture.
func TestWriterFenceFilesystemCrossRunWritersWriteProtocolOne(t *testing.T) {
	type twin struct {
		setup func(s *store.FilesystemRunStore) error
		call  func(ctx context.Context, s *store.FilesystemRunStore) error
	}
	cases := map[string]twin{
		"PruneDeletionMarkers": {
			// A delete whose cleanup kept run.json leaves its marker beside it.
			setup: func(s *store.FilesystemRunStore) error {
				marker := filepath.Join(s.Root(), "runs", storetest.FenceRun, ".deleted")
				aged := time.Now().Add(-48 * time.Hour)
				return errors.Join(os.WriteFile(marker, nil, 0o600), os.Chtimes(marker, aged, aged))
			},
			call: func(ctx context.Context, s *store.FilesystemRunStore) error {
				n, err := s.PruneDeletionMarkers(ctx, time.Now())
				t.Logf("PruneDeletionMarkers reaped %d", n)
				return err
			},
		},
		"ReattributeRunNotes": {
			call: func(ctx context.Context, s *store.FilesystemRunStore) error {
				n, err := s.ReattributeRunNotes(ctx, writerFenceNoteAuthor, "erased")
				t.Logf("ReattributeRunNotes rewrote %d", n)
				return err
			},
		},
	}
	var want, got []string
	for name := range fsWriterFenceCrossRunGaps {
		want = append(want, name)
		if _, ok := storetest.WriterFenceNotRunScoped[name]; !ok {
			t.Errorf("%s is a cross-run gap but not in storetest.WriterFenceNotRunScoped", name)
		}
	}
	for name := range cases {
		got = append(got, name)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("twins %v do not cover the recorded cross-run gaps %v", got, want)
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneFilesystemRun(t)
			if _, err := s.AppendRunNote(ctx, storetest.FenceRun, store.RunNote{Body: "x"}); !errors.Is(err, store.ErrRunDataCapability) {
				t.Fatalf("fixture premise: AppendRunNote on the protocol-1 run = %v, want %v", err, store.ErrRunDataCapability)
			}
			if tc.setup != nil {
				if err := tc.setup(s); err != nil {
					t.Fatal(err)
				}
			}
			before := treeDigest(t, s.Root())
			err := tc.call(ctx, s)
			changed := diffDigest(before, treeDigest(t, s.Root()))
			if len(changed) == 0 {
				t.Fatalf("%s no longer writes the protocol-1 run (err=%v): remove it from fsWriterFenceCrossRunGaps", name, err)
			}
			if err != nil {
				t.Fatalf("%s wrote the protocol-1 run and failed: %v\n  %s", name, err, strings.Join(changed, "\n  "))
			}
			t.Logf("recorded gap %s wrote the protocol-1 run (%s):\n  %s", name, fsWriterFenceCrossRunGaps[name], strings.Join(changed, "\n  "))
		})
	}
}

// protocolOneFilesystemRun seeds a historical run with one record of every
// sidecar the rows touch, then rewrites its run.json so the data binding
// claims protocol 1 with an otherwise valid header.
func protocolOneFilesystemRun(t *testing.T) (*store.FilesystemRunStore, context.Context) {
	t.Helper()
	ctx := t.Context()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRun(ctx, storetest.FenceRun, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	seed := []func() error{
		func() error {
			_, err := s.AppendEvent(ctx, storetest.FenceRun, store.Event{Type: store.EventRunStarted})
			return err
		},
		func() error {
			return s.WriteArtifact(ctx, &store.Artifact{RunID: storetest.FenceRun, NodeID: "node", Version: 1, Data: map[string]any{"v": 1}})
		},
		func() error {
			return s.WriteInteraction(ctx, &store.Interaction{ID: "interaction", RunID: storetest.FenceRun, NodeID: "node"})
		},
		func() error {
			return s.AppendQueuedMessage(ctx, storetest.FenceRun, store.QueuedUserMessage{ID: "m1", Text: "x"})
		},
		func() error { return s.AppendRunLog(ctx, storetest.FenceRun, 0, []byte("log\n")) },
		func() error {
			return s.WriteAttachment(ctx, storetest.FenceRun, store.AttachmentRecord{Name: "a.txt", MIME: "text/plain", Size: 1}, bytes.NewReader([]byte("a")))
		},
		func() error { _, err := s.AddWatchedIssues(ctx, storetest.FenceRun, []string{"watched"}); return err },
		func() error {
			_, err := s.AppendRunNote(ctx, storetest.FenceRun, store.RunNote{Author: writerFenceNoteAuthor, Body: "note"})
			return err
		},
		func() error { return s.WritePIDFile(storetest.FenceRun, os.Getpid()) },
		func() error {
			return s.WriteTurn(ctx, &store.TurnCheckpoint{RunID: storetest.FenceRun, NodeID: "node", TurnIndex: 1})
		},
		func() error { return s.PutBackendSession(ctx, storetest.FenceRun, "session", []byte("old")) },
		func() error { return s.PutScratchBank(ctx, storetest.FenceRun, bytes.NewReader([]byte("old")), 3) },
		func() error {
			_, _, err := s.ClaimRouteDecision(ctx, store.RouteDecision{RunID: storetest.FenceRun, OutcomeSeq: 1}, time.Now().UTC())
			return err
		},
		func() error { lock, err := s.LockRun(ctx, storetest.FenceRun); return errors.Join(err, lock.Unlock()) },
		// The store-wide scratch lock inode exists once any scratch call ran.
		func() error {
			return s.PutCodemodeScratch(ctx, storetest.FenceRun, "seed", json.RawMessage(`0`), store.CodemodeScratchLimits{Entries: 8, Bytes: 4096})
		},
	}
	for i, step := range seed {
		if err := step(); err != nil {
			t.Fatalf("seed step %d: %v", i, err)
		}
	}
	path := filepath.Join(s.Root(), "runs", storetest.FenceRun, "run.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if r.BirthID == "" {
		t.Fatal("historical run has no birth ID to keep")
	}
	doc["data_protocol"] = json.RawMessage(`1`)
	patched, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, patched, 0o600); err != nil {
		t.Fatal(err)
	}
	header, err := s.ObserveRunDataHeader(ctx, storetest.FenceRun)
	if err != nil || header.Protocol != store.IncarnationRunData || header.BirthID != r.BirthID {
		t.Fatalf("fixture header = %+v, %v; want protocol 1 under birth %q", header, err, r.BirthID)
	}
	return s, ctx
}

// treeDigest maps every path under root to its kind, mode and content hash.
func treeDigest(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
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
			out[rel] = "symlink " + target
		case d.IsDir():
			out[rel] = fmt.Sprintf("dir %v", info.Mode())
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[rel] = fmt.Sprintf("file %v %x", info.Mode(), sha256.Sum256(data))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func diffDigest(before, after map[string]string) []string {
	var out []string
	for path, b := range before {
		if a, ok := after[path]; !ok {
			out = append(out, "removed "+path)
		} else if a != b {
			out = append(out, "changed "+path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			out = append(out, "added "+path)
		}
	}
	sort.Strings(out)
	return out
}

func difference(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}
