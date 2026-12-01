package store

import "testing"

func TestWindowsExtendedPath(t *testing.T) {
	for _, tc := range []struct{ abs, want string }{
		{`C:\deep\dir`, `\\?\C:\deep\dir`},
		{`\\server\share\dir`, `\\?\UNC\server\share\dir`},
		// A relative name under a working directory already in extended or
		// device form resolves to that form: it must not be wrapped again.
		{`\\?\C:\deep\rel`, `\\?\C:\deep\rel`},
		{`\\?\UNC\server\share\rel`, `\\?\UNC\server\share\rel`},
		{`//?/C:/deep/rel`, `//?/C:/deep/rel`},
		{`\??\C:\deep\rel`, `\??\C:\deep\rel`},
		{`\\.\C:\deep\rel`, `\\.\C:\deep\rel`},
		{`//./C:/deep/rel`, `//./C:/deep/rel`},
	} {
		if got := windowsExtendedPath(tc.abs); got != tc.want {
			t.Errorf("windowsExtendedPath(%q) = %q, want %q", tc.abs, got, tc.want)
		}
	}
}

func TestHasExtendedPrefix(t *testing.T) {
	for _, tc := range []struct {
		p    string
		want bool
	}{
		{`\\?\C:\x`, true},
		{`//?/C:/x`, true},
		{`\??\C:\x`, true},
		{`\\.\pipe\x`, true},
		{`//./pipe/x`, true},
		{`\\server\share`, false},
		{`C:\x`, false},
		{`\\?`, false},
		{`??\C:`, false},
	} {
		if got := hasExtendedPrefix(tc.p); got != tc.want {
			t.Errorf("hasExtendedPrefix(%q) = %v, want %v", tc.p, got, tc.want)
		}
	}
}
