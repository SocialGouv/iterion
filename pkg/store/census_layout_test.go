package store_test

import (
	"context"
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
}
