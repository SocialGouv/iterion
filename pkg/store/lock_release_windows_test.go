//go:build windows

package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A prune that meets a tombstone whose LockRun is still held leaves it whole:
// Windows refuses to delete the held lock file, so the marker stays and keeps
// refusing writers. Once the holder lets go, the next prune reaps it.
func TestPruneDeletionMarkers_LeavesATombstoneWhoseLockRunIsHeld(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	held, err := s.LockRun(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			_ = held.Unlock()
		}
	}()
	if err := os.WriteFile(filepath.Join(s.runDir("r1"), "run.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.deleteRunContent(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	n, err := s.PruneDeletionMarkers(context.Background(), time.Now().Add(time.Hour))
	if err != nil || n != 0 {
		t.Fatalf("prune with LockRun held = (%d, %v), want (0, nil)", n, err)
	}
	if !s.runDeleted("r1") {
		t.Fatal("the tombstone lost its marker while its lock was held")
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	released = true
	n, err = s.PruneDeletionMarkers(context.Background(), time.Now().Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("prune after release = (%d, %v), want (1, nil)", n, err)
	}
	if _, err := os.Stat(s.runDir("r1")); !os.IsNotExist(err) {
		t.Fatalf("tombstone survived the prune after release (stat err=%v)", err)
	}
}
