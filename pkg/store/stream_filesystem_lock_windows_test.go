//go:build windows

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func filesystemSelectionProbePublicWindows(t *testing.T) *FilesystemRunStore {
	t.Helper()
	s := filesystemSelectionProbeStore(t)
	filesystemSelectionProbeHeader(t, s, 0, 1)
	filesystemSelectionProbeWrite(t, filepath.Join(s.runDir("r"), "run.log"), "original")
	return s
}

// A record an older pid-lock binary left in the lock file is not a lock:
// with nothing holding the file, a reader proceeds and leaves it as found.
func TestFilesystemStreamWindowsLegacyRecordIsNotALock(t *testing.T) {
	t.Parallel()
	for _, record := range []string{"", "0", "x", "12\n", "12345678901", strconv.Itoa(os.Getpid())} {
		t.Run("record-"+strconv.Quote(record), func(t *testing.T) {
			t.Parallel()
			s := filesystemSelectionProbePublicWindows(t)
			p := filepath.Join(s.root, ".run-write-locks", "r")
			filesystemSelectionProbeWrite(t, p, record)
			n := filesystemSelectionProbeSelect(t, s, t.Context())
			if got := filesystemSelectionProbeRead(t, n, t.Context()); got != "original" {
				t.Fatal(got)
			}
			b, e := os.ReadFile(p)
			if e != nil || string(b) != record {
				t.Fatalf("reader mutated the lock file: %q, %v", b, e)
			}
		})
	}
}

// A lock held through another handle of this process keeps the reader out.
func TestFilesystemStreamWindowsHeldLockBlocksReader(t *testing.T) {
	t.Parallel()
	s := filesystemSelectionProbePublicWindows(t)
	held, err := AcquireFileLock(filepath.Join(s.root, ".run-write-locks", "r"), "test writer")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Unlock() }()
	// The deadline below alone could pass on a slow runner with a reader that
	// never conflicts; the reader's own range must see the lock busy first.
	filesystemSelectionProbeBusyLock(t, filepath.Join(s.root, ".run-write-locks", "r"))
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	n, ok, e := s.OpenFilesystemStream(ctx, "r", FilesystemStreamOpenOptions{})
	if n != nil {
		n.Close()
	}
	if n != nil || ok || !errors.Is(e, context.DeadlineExceeded) {
		t.Fatalf("held lock observed=%v err=%v", ok, e)
	}
}

func filesystemSelectionProbeBusyLock(t *testing.T, path string) {
	t.Helper()
	lock, state, err := tryStreamReadLock(path, "test writer")
	if lock != nil {
		defer lock.Unlock()
	}
	if state != streamReadLockBusy || lock != nil {
		t.Fatalf("lock premise: state=%v lock=%v error=%v, want busy without ownership", state, lock, err)
	}
}

func TestFilesystemStreamWindowsWriterUnlock(t *testing.T) {
	t.Parallel()
	s := filesystemSelectionProbePublicWindows(t)
	lock, err := s.acquireRunWriteLock("r")
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			if err := lock.Unlock(); err != nil {
				t.Errorf("cleanup writer lock: %v", err)
			}
		}
	}()
	filesystemSelectionProbeBusyLock(t, filepath.Join(s.root, ".run-write-locks", "r"))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		n, observed, err := s.OpenFilesystemStream(ctx, "r", FilesystemStreamOpenOptions{})
		if n != nil {
			defer n.Close()
		}
		if err == nil && (!observed || n == nil) {
			err = errors.New("missing observation")
		}
		done <- err
	}()
	defer func() { cancel(); <-finished }()
	select {
	case err := <-done:
		t.Fatalf("reader escaped live writer: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	released = true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestFilesystemStreamWindowsStrictRefusal(t *testing.T) {
	t.Parallel()
	if err := RequireRunDataStorage(IncarnationRunData); err != nil {
		t.Skipf("protocol-one admission disabled: %v", err)
	}
	s := filesystemSelectionProbeStore(t)
	filesystemSelectionProbeHeader(t, s, 1, 2)
	n, observed, err := s.OpenFilesystemStream(t.Context(), "r", FilesystemStreamOpenOptions{})
	if n != nil {
		n.Close()
	}
	if observed || n != nil || !errors.Is(err, ErrRunDataCapability) {
		t.Fatalf("unsupported strict platform: observed=%v error=%v", observed, err)
	}
}
