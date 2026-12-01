package store

import "strings"

// This file carries no build constraint: its name ends in _path, not
// _windows. The Windows openers in this package share these pure string
// rules, and every platform's tests exercise them. The rules take the
// absolute-path resolver as a parameter: the openers pass filepath.Abs, and
// the tests pass one with Windows semantics so the rules run on any host.

// windowsMaxDirPath is MAX_PATH less room for an 8.3 file name: the length
// of an absolute path from which the os package prefixes it before handing
// it to Windows (os.addExtendedPrefix keeps a path shorter than 248).
const windowsMaxDirPath = 248

// windowsLongPath returns the name the os package would hand Windows for p:
// p itself when it already carries an extended or device prefix, or when its
// absolute form is shorter than windowsMaxDirPath (or cannot be resolved,
// in which case the open reports the failure on p), and the extended form
// of that absolute path otherwise. It measures the absolute path because a
// short relative name under a deep working directory is long too.
func windowsLongPath(p string, abs func(string) (string, error)) string {
	if hasExtendedPrefix(p) {
		return p
	}
	a, err := abs(p)
	if err != nil || len(a) < windowsMaxDirPath {
		return p
	}
	return windowsExtendedPath(a)
}

// windowsExtendedName returns the extended form of p whatever its length:
// p itself when it already carries an extended or device prefix, and the
// extended form of its absolute path otherwise.
func windowsExtendedName(p string, abs func(string) (string, error)) (string, error) {
	if hasExtendedPrefix(p) {
		return p, nil
	}
	a, err := abs(p)
	if err != nil {
		return "", err
	}
	return windowsExtendedPath(a), nil
}

// windowsExtendedPath returns the \\?\ form of the absolute Windows path abs:
// \\?\UNC\server\share\… for a UNC path, and abs itself when it already
// carries an extended or device prefix. A working directory that is itself
// in \\?\ form makes filepath.Abs return such a path for a relative name.
func windowsExtendedPath(abs string) string {
	if hasExtendedPrefix(abs) {
		return abs
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}

// hasExtendedPrefix reports a path os would pass through unprefixed:
// \??\, or \\?\ and \\.\ written with either separator.
func hasExtendedPrefix(p string) bool {
	if len(p) < 4 {
		return false
	}
	if p[:4] == `\??\` {
		return true
	}
	sep := func(c byte) bool { return c == '\\' || c == '/' }
	return sep(p[0]) && sep(p[1]) && (p[2] == '?' || p[2] == '.') && sep(p[3])
}
