package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/store"
)

// The census reads a filesystem store through the exported layout names:
// each one is where the store itself writes, or the census would count a
// file nothing produces.
func TestCensusLayoutNamesWhatTheStoreWrites(t *testing.T) {
	root := t.TempDir()
	s, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "kept", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.PutScratchBank(ctx, "kept", strings.NewReader("bank"), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, "gone", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRun(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(root, store.FSRunsDir, "kept", store.FSRunDocument),
		filepath.Join(root, store.FSRunsDir, "kept", store.FSScratchBank),
		filepath.Join(root, store.FSRunsDir, "gone", store.FSRunDeletionMarker),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("the store wrote nothing at %s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, store.FSRunsDir, "gone", store.FSRunDocument)); !os.IsNotExist(err) {
		t.Errorf("a deleted run kept its run document: %v", err)
	}
	left, err := os.ReadDir(filepath.Join(root, store.FSRunsDir, "gone"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		if !store.FSRunDeletionKeeps(e.Name()) {
			t.Errorf("a finished delete left %s, which FSRunDeletionKeeps calls a leftover record", e.Name())
		}
	}
	for _, name := range []string{store.FSRunDocument, store.FSScratchBank, "events.jsonl"} {
		if store.FSRunDeletionKeeps(name) {
			t.Errorf("FSRunDeletionKeeps keeps %s, a record of the run its delete removes", name)
		}
	}
}

// FSRunDataDir is where the store lays out the data of an incarnation run.
func TestCensusLayoutNamesTheIncarnationDataRoot(t *testing.T) {
	root := t.TempDir()
	h := store.RunDataHeader{RunID: "r", BirthID: "b", Format: store.ExactValueFormat, Protocol: store.IncarnationRunData}
	b, err := store.CaptureRunDataBinding(h)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := store.WithRunDataBinding(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := store.ResolveIncarnationDataScope(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	got, err := scope.FilesystemRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, store.FSRunDataDir, fmt.Sprintf("f%d", store.ExactValueFormat), "r", "b"); got != want {
		t.Fatalf("an incarnation run's data lives at %s, the census reads %s", got, want)
	}
}
