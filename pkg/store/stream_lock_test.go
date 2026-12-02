package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The stream reader takes the writers' own lock, on every platform: busy
// while a writer holds it, and a writer is refused while the reader owns it.
// On Windows this pins the reader's LockFileEx range to the one the writers'
// lockFile takes.
func TestStreamReadLockSharesTheWriterLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), ".run-write-locks", "r")
	writer, err := lockFile(path, "writer")
	if err != nil {
		t.Fatal(err)
	}
	lock, state, err := tryStreamReadLock(path, "writer")
	if lock != nil {
		_ = lock.Unlock()
		_ = writer.Unlock()
		t.Fatalf("reader owned a lock a writer holds (state=%v err=%v)", state, err)
	}
	if state != streamReadLockBusy {
		_ = writer.Unlock()
		t.Fatalf("reader under a held writer lock: state=%v err=%v, want busy", state, err)
	}
	if err := writer.Unlock(); err != nil {
		t.Fatal(err)
	}

	lock, state, err = tryStreamReadLock(path, "writer")
	if state != streamReadLockOwned || lock == nil || err != nil {
		t.Fatalf("reader on a released lock: state=%v lock=%v err=%v, want owned", state, lock, err)
	}
	if second, err := lockFile(path, "writer"); err == nil {
		_ = second.Unlock()
		_ = lock.Unlock()
		t.Fatal("a writer locked while a reader owned the lock")
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	again, err := lockFile(path, "writer")
	if err != nil {
		t.Fatalf("writer after the reader released = %v, want free", err)
	}
	_ = again.Unlock()
}

// A reader never creates the lock file: no file is quiescence, not ownership.
func TestStreamReadLockMissingFileIsQuiescent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "r")
	lock, state, err := tryStreamReadLock(path, "writer")
	if lock != nil || state != streamReadLockQuiescent || err != nil {
		t.Fatalf("missing lock file: state=%v lock=%v err=%v, want quiescent", state, lock, err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reader created the lock file (lstat err=%v)", err)
	}
}
