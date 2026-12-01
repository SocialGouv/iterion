package store

import "strings"

// This file carries no build constraint: its name ends in _path, not
// _windows. The Windows openers in this package share these pure string
// rules, and every platform's tests exercise them.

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
