package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Deleting a run whose lock is still held (a runner releasing it, a
// reconcile probe) deletes its content and leaves the lock file to the
// tombstone: on Windows a held lock file cannot be removed.
func TestDeleteRunContent_LeavesAHeldLockToTheTombstone(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	held, err := s.LockRun(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Unlock() }()
	if err := os.WriteFile(filepath.Join(s.runDir("r1"), "run.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.deleteRunContent(context.Background(), "r1"); err != nil {
		t.Fatalf("deleteRunContent with the run lock held = %v, want nil", err)
	}
	if _, err := os.Stat(filepath.Join(s.runDir("r1"), "run.json")); !os.IsNotExist(err) {
		t.Fatalf("run.json survived the delete (stat err=%v)", err)
	}
}

// A lock released while another handle has its file open is released all
// the same. On Windows the pid-in-a-file lock could not delete its file
// under an open handle, and the lock outlived its Unlock, naming this live
// process, until restart.
func TestLockFile_ReleasedWhileItsFileIsOpenElsewhere(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	held, err := lockFile(path, "probe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockFile(path, "probe"); err == nil {
		t.Fatal("a second lock on a held path succeeded")
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := held.Unlock(); err != nil {
		t.Fatalf("Unlock with the file open elsewhere = %v", err)
	}
	again, err := lockFile(path, "probe")
	if err != nil {
		t.Fatalf("lock after Unlock = %v, want it free", err)
	}
	_ = again.Unlock()
}

// holdLockFileAt makes removeRunEntry refuse path as a held lock does on
// Windows (Unix unlinks a held flock file, so it is staged here). The
// returned func lets the holder go.
func holdLockFileAt(t *testing.T, path string, refusal error) (release func()) {
	t.Helper()
	orig := removeRunEntry
	removeRunEntry = func(p string) error {
		if p == path {
			return refusal
		}
		return orig(p)
	}
	release = func() { removeRunEntry = orig }
	t.Cleanup(release)
	return release
}

// tombstoneWithLockFile deletes run id and leaves an empty .lock beside its
// marker, as a delete under a held LockRun does on Windows.
func tombstoneWithLockFile(t *testing.T, s *FilesystemRunStore, id string) string {
	t.Helper()
	if err := os.MkdirAll(s.runDir(id), dirPerm); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.runDir(id), "run.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.deleteRunContent(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(s.runDir(id), ".lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return lockPath
}

// A tombstone whose lock is still held keeps its marker through a prune, and
// the prune goes on to the other tombstones; the next prune after the holder
// lets go reaps it.
func TestPruneDeletionMarkers_KeepsATombstoneWhoseLockIsHeld(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lockPath := tombstoneWithLockFile(t, s, "a")
	tombstoneWithLockFile(t, s, "b")
	release := holdLockFileAt(t, lockPath, fmt.Errorf("remove %s: %w", lockPath, errLockFileHeld))
	n, err := s.PruneDeletionMarkers(context.Background(), time.Now().Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("prune with a held lock = (%d, %v), want (1, nil)", n, err)
	}
	if _, err := os.Stat(filepath.Join(s.runDir("a"), deletionMarkerName)); err != nil {
		t.Fatalf("the held tombstone lost its marker: %v", err)
	}
	if !s.runDeleted("a") {
		t.Fatal("run a is no longer reported deleted while its lock is held")
	}
	if _, err := os.Stat(s.runDir("b")); !os.IsNotExist(err) {
		t.Fatalf("tombstone b survived the prune (stat err=%v)", err)
	}
	release()
	n, err = s.PruneDeletionMarkers(context.Background(), time.Now().Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("prune after release = (%d, %v), want (1, nil)", n, err)
	}
	if _, err := os.Stat(s.runDir("a")); !os.IsNotExist(err) {
		t.Fatalf("tombstone a survived the prune after release (stat err=%v)", err)
	}
}

// Only a held lock is left behind: any other failure to remove a lock file
// is the delete's error.
func TestDeleteRunContent_ReportsALockFileItCannotRemove(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(s.runDir("r1"), ".lock")
	if err := os.MkdirAll(s.runDir("r1"), dirPerm); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.runDir("r1"), "run.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	holdLockFileAt(t, lockPath, &os.PathError{Op: "remove", Path: lockPath, Err: os.ErrPermission})
	err = s.deleteRunContent(context.Background(), "r1")
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("deleteRunContent with an unremovable lock file = %v, want the permission error", err)
	}
}

// A delete leaves behind only a held lock FILE. The same refusal on any
// other entry (events.jsonl held open by a reader, a directory named like a
// lock) is the delete's error, and the entry stays for the next attempt.
func TestDeleteRunContent_LeavesOnlyAHeldLockFile(t *testing.T) {
	cases := []struct {
		name     string
		entry    string
		dir      bool
		wantHeld bool
	}{
		{name: "lock file", entry: ".lock", wantHeld: true},
		{name: "event log", entry: "events.jsonl"},
		{name: "directory named like a lock", entry: ".probe.lock", dir: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(s.runDir("r1"), dirPerm); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(s.runDir("r1"), "run.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.runDir("r1"), tc.entry)
			if tc.dir {
				err = os.Mkdir(path, dirPerm)
			} else {
				err = os.WriteFile(path, nil, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			holdLockFileAt(t, path, fmt.Errorf("remove %s: %w", path, errLockFileHeld))
			err = s.deleteRunContent(context.Background(), "r1")
			if tc.wantHeld && err != nil {
				t.Fatalf("deleteRunContent with %s held = %v, want nil", tc.entry, err)
			}
			if !tc.wantHeld && !errors.Is(err, errLockFileHeld) {
				t.Fatalf("deleteRunContent with %s held = %v, want the held refusal", tc.entry, err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("%s is gone after a refused removal: %v", tc.entry, err)
			}
			if !s.runDeleted("r1") {
				t.Fatal("the run lost its deletion marker")
			}
		})
	}
}
