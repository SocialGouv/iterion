package store

import (
	"errors"
	"strings"
	"testing"
)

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

// windowsAbsUnder resolves a relative name against cwd as filepath.Abs does
// on Windows (cwd + `\` + name), so the rules run on every host.
func windowsAbsUnder(cwd string) func(string) (string, error) {
	return func(p string) (string, error) { return cwd + `\` + p, nil }
}

// absMustNotRun fails the test when the rule resolves a path it must pass
// through on its prefix alone, as os does.
func absMustNotRun(t *testing.T) func(string) (string, error) {
	return func(p string) (string, error) {
		t.Errorf("abs(%q) called for a path carrying an extended or device prefix", p)
		return `C:\` + strings.Repeat("x", 300), nil
	}
}

// The threshold is pinned at both edges: the absolute form of "rel" is
// cwd plus 4 bytes, so a 244-byte working directory gives 248 (prefixed)
// and a 243-byte one gives 247 (left alone), whatever windowsMaxDirPath says.
func TestWindowsLongPath_PrefixesFromAnAbsoluteLengthOf248(t *testing.T) {
	cwdOf := func(n int) string { return `C:\` + strings.Repeat("c", n-3) }
	for _, tc := range []struct {
		name   string
		cwdLen int
		want   func(cwd string) string
	}{
		{"absolute 248 bytes", 244, func(cwd string) string { return `\\?\` + cwd + `\rel` }},
		{"absolute 247 bytes", 243, func(string) string { return "rel" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := cwdOf(tc.cwdLen)
			if len(cwd) != tc.cwdLen {
				t.Fatalf("working directory is %d bytes, want %d", len(cwd), tc.cwdLen)
			}
			if got, want := windowsLongPath("rel", windowsAbsUnder(cwd)), tc.want(cwd); got != want {
				t.Errorf("windowsLongPath(%q) under a %d-byte cwd = %.40q…, want %.40q…", "rel", len(cwd), got, want)
			}
		})
	}
}

func TestWindowsLongPath_ExtendedWorkingDirectoryAndPrefixedInputs(t *testing.T) {
	extCwd := `\\?\C:\` + strings.Repeat("c", 250)
	if got, want := windowsLongPath("rel", windowsAbsUnder(extCwd)), extCwd+`\rel`; got != want {
		t.Errorf("windowsLongPath under an extended cwd = %.40q…, want %.40q…", got, want)
	}
	if got := windowsLongPath("rel", func(string) (string, error) { return "", errors.New("no cwd") }); got != "rel" {
		t.Errorf("windowsLongPath with an unresolvable path = %q, want %q", got, "rel")
	}
	for _, p := range []string{`\\?\C:\x`, `//?/C:/x`, `\??\C:\x`, `\\.\X`, `//./X`} {
		if got := windowsLongPath(p, absMustNotRun(t)); got != p {
			t.Errorf("windowsLongPath(%q) = %.40q…, want it unchanged", p, got)
		}
	}
}

func TestWindowsExtendedName(t *testing.T) {
	extCwd := `\\?\C:\work`
	for _, tc := range []struct{ p, cwd, want string }{
		{"run.lock", `C:\work`, `\\?\C:\work\run.lock`},
		{"run.lock", `\\server\share`, `\\?\UNC\server\share\run.lock`},
		{"run.lock", extCwd, extCwd + `\run.lock`},
	} {
		got, err := windowsExtendedName(tc.p, windowsAbsUnder(tc.cwd))
		if err != nil || got != tc.want {
			t.Errorf("windowsExtendedName(%q) under %q = %q, %v; want %q, nil", tc.p, tc.cwd, got, err, tc.want)
		}
	}
	for _, p := range []string{`\\?\C:\x`, `//?/C:/x`, `\??\C:\x`, `\\.\X`, `//./X`} {
		if got, err := windowsExtendedName(p, absMustNotRun(t)); err != nil || got != p {
			t.Errorf("windowsExtendedName(%q) = %.40q…, %v; want it unchanged, nil", p, got, err)
		}
	}
	errNoCwd := errors.New("no cwd")
	if got, err := windowsExtendedName("rel", func(string) (string, error) { return "", errNoCwd }); !errors.Is(err, errNoCwd) || got != "" {
		t.Errorf("windowsExtendedName with an unresolvable path = %q, %v; want \"\", %v", got, err, errNoCwd)
	}
}
