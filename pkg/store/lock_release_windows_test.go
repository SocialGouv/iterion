//go:build windows

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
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

// A reader holding events.jsonl open (os.Open does not share delete) refuses
// its removal as a held lock does, but only a lock file is left behind: the
// delete fails with the sharing violation as its cause, not as a held lock.
func TestDeleteRunContent_ReportsAnOpenEventLogAsItsOwnCause(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.runDir("r1"), dirPerm); err != nil {
		t.Fatal(err)
	}
	events := filepath.Join(s.runDir("r1"), "events.jsonl")
	if err := os.WriteFile(events, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(events)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	err = s.deleteRunContent(context.Background(), "r1")
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("deleteRunContent with events.jsonl open = %v, want the sharing violation", err)
	}
	if errors.Is(err, errLockFileHeld) {
		t.Fatalf("an open event log is reported as a held lock: %v", err)
	}
	if _, err := os.Stat(events); err != nil {
		t.Fatalf("events.jsonl is gone after a refused removal: %v", err)
	}
}
