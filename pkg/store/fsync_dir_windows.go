//go:build windows

package store

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// fsyncDir flushes a directory's entries to disk on Windows.
//
// os.Open returns a read-only handle, and FlushFileBuffers refuses one with
// ERROR_ACCESS_DENIED. Every atomic write then failed after its rename had
// already published the file. FlushFileBuffers needs FILE_WRITE_DATA or
// FILE_APPEND_DATA; on a directory these are the rights to add a file and to
// add a subdirectory. fsyncDir asks for FILE_WRITE_DATA, which an atomic file
// write has just exercised in that directory, and FILE_FLAG_BACKUP_SEMANTICS
// opens a directory without any privilege. GENERIC_WRITE would also ask for
// attribute and subdirectory rights a create-only ACL withholds. A caller
// that only renamed a subdirectory into dir exercised the other right: a
// directory whose ACL grants add-subdirectory alone (a system drive's root
// for a standard user) refuses this open. A file system that cannot
// flush a directory (ERROR_INVALID_FUNCTION, ERROR_NOT_SUPPORTED) makes it a
// best-effort no-op, as EINVAL/ENOTSUP do on the other platforms.
func fsyncDir(dir string) error {
	name, err := windows.UTF16PtrFromString(extendedLengthPath(dir))
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	h, err := windows.CreateFile(name, windows.FILE_WRITE_DATA,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	syncErr := windows.FlushFileBuffers(h)
	closeErr := windows.CloseHandle(h)
	if syncErr != nil {
		if errors.Is(syncErr, windows.ERROR_INVALID_FUNCTION) || errors.Is(syncErr, windows.ERROR_NOT_SUPPORTED) {
			return closeErr
		}
		return &os.PathError{Op: "sync", Path: dir, Err: syncErr}
	}
	return closeErr
}

// extendedLengthPath gives CreateFile the \\?\ form of a path too long for
// MAX_PATH, as the os package does for its own calls: without it a host
// that has not enabled long paths would refuse to sync a directory the os
// package has just written into. windowsLongPath holds the rule.
func extendedLengthPath(p string) string {
	return windowsLongPath(p, filepath.Abs)
}
