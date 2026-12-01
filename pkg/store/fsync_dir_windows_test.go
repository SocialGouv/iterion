//go:build windows

package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtendedLengthPath(t *testing.T) {
	deep := strings.Repeat(`d\`, 130) + "leaf"
	long := `C:\` + deep
	for _, tc := range []struct{ in, want string }{
		{`C:\short\dir`, `C:\short\dir`},
		{long, `\\?\` + long},
		{`C:/` + strings.ReplaceAll(deep, `\`, "/"), `\\?\` + long},
		{`\\server\share\` + deep, `\\?\UNC\server\share\` + deep},
		// Already extended or a device path: os passes these through, so must we.
		{`\\?\` + long, `\\?\` + long},
		{`//?/` + long, `//?/` + long},
		{`\??\` + long, `\??\` + long},
		{`\\.\` + long, `\\.\` + long},
		{`//./` + long, `//./` + long},
	} {
		if got := extendedLengthPath(tc.in); got != tc.want {
			t.Errorf("extendedLengthPath(%.40q…) = %.60q…, want %.60q…", tc.in, got, tc.want)
		}
	}
}

// chdirToLength makes the working directory a fresh directory of exactly n
// bytes under the test's temp dir, skipping when that dir is too long.
func chdirToLength(t *testing.T, n int) string {
	t.Helper()
	base := t.TempDir()
	pad := n - len(base) - 1
	if pad < 1 {
		t.Skipf("temp dir is %d bytes, no room for a %d-byte working directory", len(base), n)
	}
	cwd := filepath.Join(base, strings.Repeat("c", pad))
	if len(cwd) != n {
		t.Fatalf("working directory is %d bytes, want %d", len(cwd), n)
	}
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	return cwd
}

// A short relative name is long once resolved against a deep working
// directory: os measures the absolute path, and so must fsyncDir. The
// lengths are literal, not derived from windowsMaxDirPath, so they pin the
// threshold through the real filepath.Abs: Abs("rel") is the working
// directory plus 4 bytes, 248 (prefixed) under 244 bytes and 247 (left
// alone) under 243.
func TestExtendedLengthPath_MeasuresARelativePathFromTheWorkingDirectory(t *testing.T) {
	t.Run("absolute 248 bytes", func(t *testing.T) {
		cwd := chdirToLength(t, 244)
		if got, want := extendedLengthPath("rel"), `\\?\`+filepath.Join(cwd, "rel"); got != want {
			t.Fatalf("extendedLengthPath(%q) under a %d-byte cwd = %.60q…, want %.60q…", "rel", len(cwd), got, want)
		}
	})
	t.Run("absolute 247 bytes", func(t *testing.T) {
		cwd := chdirToLength(t, 243)
		if got := extendedLengthPath("rel"); got != "rel" {
			t.Fatalf("extendedLengthPath(%q) under a %d-byte cwd = %.60q…, want it unchanged", "rel", len(cwd), got)
		}
	})
}

// Under a working directory in \\?\ form, filepath.Abs returns a \\?\
// path: both openers must hand it over as is, never wrapped into
// \\?\UNC\?\…, and the sync must reach the directory.
func TestWindowsOpeners_KeepAnExtendedWorkingDirectory(t *testing.T) {
	cwd := chdirToLength(t, 244)
	t.Chdir(`\\?\` + cwd)
	want := `\\?\` + filepath.Join(cwd, "rel")
	if got := extendedLengthPath("rel"); got != want {
		t.Errorf("extendedLengthPath(%q) under an extended cwd = %.60q…, want %.60q…", "rel", got, want)
	}
	if got, err := streamWindowsReadPath("rel"); err != nil || got != want {
		t.Errorf("streamWindowsReadPath(%q) under an extended cwd = %.60q…, %v; want %.60q…, nil", "rel", got, err, want)
	}
	if err := os.Mkdir("rel", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SyncDir("rel"); err != nil {
		t.Fatalf("SyncDir(%q) under an extended cwd = %v, want nil", "rel", err)
	}
}

// The stream opener passes an extended or device path through on its
// prefix alone, whichever separator it is written with.
func TestStreamWindowsReadPath_KeepsPrefixedPaths(t *testing.T) {
	for _, p := range []string{`\\?\C:\x`, `//?/C:/x`, `\??\C:\x`, `\\.\X`, `//./X`} {
		if got, err := streamWindowsReadPath(p); err != nil || got != p {
			t.Errorf("streamWindowsReadPath(%q) = %q, %v; want it unchanged, nil", p, got, err)
		}
	}
}

// A directory deeper than MAX_PATH syncs like any other: the os package
// writes into it through \\?\ paths, so fsyncDir must reach it too. (On a
// host with long paths enabled this passes either way; the table above is
// what pins the prefix.)
func TestSyncDir_SyncsADirectoryDeeperThanMaxPath(t *testing.T) {
	dir := t.TempDir()
	for len(dir) < 300 {
		dir = filepath.Join(dir, strings.Repeat("d", 40))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(filepath.Join(dir, "run.json"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic under a %d-char directory = %v, want nil", len(dir), err)
	}
}
