//go:build windows

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// streamWriterLockRange is the byte range writers lock: gofrs/flock (behind
// lockFile) takes LockFileEx on one byte at offset 0. A reader locks the same
// range, or it would never conflict with a writer.
const (
	streamWriterLockOffset = 0
	streamWriterLockLength = 1
)

// tryStreamReadLock takes the writers' own LockFileEx lock on the existing
// lock file, as the Unix reader takes their flock: owned when free, busy
// while a writer holds it. A reader never creates or removes the file. Its
// handle shares read, write and delete, so a reader never makes a writer's
// open or Unlock fail. The file's content is not read: a pid left there by
// an older binary is not a lock.
func tryStreamReadLock(path, label string) (RunLock, streamReadLockOutcome, error) {
	before, e := os.Lstat(path)
	if errors.Is(e, os.ErrNotExist) {
		return nil, streamReadLockQuiescent, nil
	}
	if e != nil {
		return nil, streamReadLockFailure, e
	}
	if !before.Mode().IsRegular() {
		return nil, streamReadLockFailure, ErrRunDataIdentityChanged
	}
	nativePath, e := streamWindowsReadPath(path)
	if e != nil {
		return nil, streamReadLockFailure, e
	}
	ptr, e := windows.UTF16PtrFromString(nativePath)
	if e != nil {
		return nil, streamReadLockFailure, e
	}
	handle, e := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if errors.Is(e, windows.ERROR_FILE_NOT_FOUND) || errors.Is(e, windows.ERROR_PATH_NOT_FOUND) {
		return nil, streamReadLockQuiescent, nil
	}
	if e != nil {
		return nil, streamReadLockFailure, e
	}
	f := os.NewFile(uintptr(handle), path)
	if f == nil {
		return nil, streamReadLockFailure, errors.Join(ErrRunDataCapability, windows.CloseHandle(handle))
	}
	info, e := f.Stat()
	if e != nil {
		f.Close()
		return nil, streamReadLockFailure, e
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, streamReadLockFailure, ErrRunDataIdentityChanged
	}
	if !os.SameFile(before, info) {
		f.Close()
		return nil, streamReadLockBusy, fmt.Errorf("store: %s lock file changed", label)
	}
	e = windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, streamWriterLockLength, 0, &windows.Overlapped{Offset: streamWriterLockOffset})
	if errors.Is(e, windows.ERROR_LOCK_VIOLATION) || errors.Is(e, windows.ERROR_IO_PENDING) {
		f.Close()
		return nil, streamReadLockBusy, fmt.Errorf("store: %s writer active: %w", label, e)
	}
	if e != nil {
		f.Close()
		return nil, streamReadLockFailure, fmt.Errorf("store: %s read lock: %w", label, e)
	}
	return &streamWindowsReadLock{f: f}, streamReadLockOwned, nil
}

type streamWindowsReadLock struct {
	f *os.File
}

func (l *streamWindowsReadLock) Unlock() error {
	e := windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, streamWriterLockLength, 0, &windows.Overlapped{Offset: streamWriterLockOffset})
	if e != nil {
		e = fmt.Errorf("store: stream read unlock: %w", e)
	}
	return errors.Join(e, l.f.Close())
}

// Match Go's long-path support when calling the native sharing-aware opener.
// The input is the already captured canonical store path, not a fresh alias.
func streamWindowsReadPath(path string) (string, error) {
	return windowsExtendedName(path, filepath.Abs)
}
