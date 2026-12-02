package ciguard

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// appimageScript packages the Linux desktop build; desktop-release.yml's
// Package step and the desktop:package:linux:* tasks run it.
const appimageScript = "../../scripts/desktop/build-appimage.sh"

// scriptLines returns build-appimage.sh split into lines.
func scriptLines(t *testing.T) []string {
	t.Helper()
	return strings.Split(string(mustRead(t, appimageScript)), "\n")
}

// spanUntil joins lines[start:end], end being the first line at or after start
// that begins with stop.
func spanUntil(t *testing.T, lines []string, start int, stop string) string {
	t.Helper()
	for end := start; end < len(lines); end++ {
		if strings.HasPrefix(lines[end], stop) {
			return strings.Join(lines[start:end], "\n")
		}
	}
	t.Fatalf("%s: no line starting with %q after line %d — the step this guard runs moved, point the guard at it", appimageScript, stop, start+1)
	return ""
}

// repackStop begins the appimagetool call that packs $WORKDIR/squashfs-root.
const repackStop = `ARCH="$APPIMAGE_ARCH" "$APPIMAGETOOL"`

// repackSpan returns the lines of build-appimage.sh from the `(` subshell that
// follows the WORKDIR cleanup trap up to, not including, the appimagetool call
// that repacks $WORKDIR/squashfs-root: every line that shapes the tree
// appimagetool is handed, wherever in that span the permission fix sits.
//
// The guard runs that span alone because the whole script needs a built
// desktop binary, linuxdeploy, the host's WebKit helpers and the network.
func repackSpan(t *testing.T) string {
	t.Helper()
	lines := scriptLines(t)
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == `trap 'rm -rf "$WORKDIR"' EXIT` && i+1 < len(lines) && lines[i+1] == "(" {
			start = i + 1
			break
		}
	}
	if start < 0 {
		t.Fatalf("%s: no `(` subshell right after the WORKDIR cleanup trap — the repack step moved, point this guard at it", appimageScript)
	}
	span := spanUntil(t, lines, start, repackStop)
	if !strings.Contains(span, "--appimage-extract") {
		t.Fatalf("%s: the lines between the WORKDIR trap and the appimagetool repack no longer extract the AppImage:\n%s", appimageScript, span)
	}
	return span
}

// fakeAppImage stands in for the linuxdeploy output. Its --appimage-extract
// writes squashfs-root the way the AppImage type2-runtime does
// (src/runtime/runtime.c, extract_appimage): every directory through
// mkdir(path, 0700), every regular file chmod-ed to its squashfs mode,
// symlinks as stored — including one whose target only exists on the host.
const fakeAppImage = `#!/usr/bin/env bash
set -euo pipefail
[ "$*" = --appimage-extract ] || { echo "unexpected arguments: $*" >&2; exit 2; }
r=squashfs-root
mkdir -m 0700 "$r" "$r/usr" "$r/usr/bin" "$r/usr/lib" "$r/usr/lib/webkit2gtk-4.1"
file() { printf 'x\n' > "$r/$1"; chmod "$2" "$r/$1"; }
file AppRun 0755
file iterion-desktop.desktop 0644
file iterion-desktop.png 0644
file usr/bin/iterion-desktop 0755
file usr/lib/libgtk-3.so.0 0644
file usr/lib/libssl.so.3 0644
file usr/lib/libgcrypt.so.20 0644
file usr/lib/webkit2gtk-4.1/WebKitWebProcess 0700
file usr/lib/webkit2gtk-4.1/private.conf 0600
ln -s iterion-desktop.png "$r/.DirIcon"
ln -s /usr/lib/x86_64-linux-gnu/not-on-this-host.so "$r/usr/lib/host-only.so"
`

// TestTheAppImageRepackHandsAppimagetoolAReadableAppDir runs the repack
// span of build-appimage.sh (repackSpan) against an extraction shaped like the AppImage
// runtime's, and holds the tree it leaves to appimagetool's permission check
// (src/appimagetool.c, check_permissions_cb): a directory needs 0555, a file
// 0444, or 0555 when its owner may execute it; symlinks are not checked. A
// 0700 top directory is an error and no AppImage is built.
//
// The modes must not widen past that rule either: no write bit for group or
// others, no execute bit on a file that had none.
//
// Mutations seen red (scripts/desktop/build-appimage.sh):
//   - the `chmod -R a+rX squashfs-root` line deleted: every directory stays
//     0700, the owner-only files stay 0600 and 0700;
//   - `-R` dropped: only squashfs-root itself turns 0755;
//   - `a+rX` widened to `a+rwX`: every directory and file gains group and
//     other write.
//
// Moving the chmod after the subshell's `)`, still before the repack, keeps
// the guard green: the span runs up to the appimagetool call.
func TestTheAppImageRepackHandsAppimagetoolAReadableAppDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("build-appimage.sh packages the Linux desktop build; POSIX modes do not exist on Windows")
	}
	span := repackSpan(t)

	buildDir := t.TempDir()
	const appimageFile = "./iterion-desktop-x86_64.AppImage"
	if err := os.WriteFile(filepath.Join(buildDir, appimageFile), []byte(fakeAppImage), 0o755); err != nil {
		t.Fatal(err)
	}

	// The fixture has to reproduce the refused tree, or the guard proves
	// nothing about the line that repairs it.
	probe := t.TempDir()
	extract := exec.Command(filepath.Join(buildDir, appimageFile), "--appimage-extract")
	extract.Dir = probe
	extract.Env = scriptEnv(t)
	if out, err := extract.CombinedOutput(); err != nil {
		t.Fatalf("fake --appimage-extract: %v\n%s", err, out)
	}
	if st, err := os.Stat(filepath.Join(probe, "squashfs-root")); err != nil {
		t.Fatal(err)
	} else if mode := st.Mode().Perm(); mode != 0o700 {
		t.Fatalf("the fake extraction left squashfs-root at %04o, not the runtime's 0700 — the fixture no longer models the refused AppDir", mode)
	}

	// The span also holds the appimagetool download: a cached executable
	// skips it, and a curl that fails loudly keeps the guard off the network.
	home := t.TempDir()
	cache := filepath.Join(home, ".cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "iterion-appimagetool-x86_64.AppImage"), []byte("#!/bin/sh\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubs := t.TempDir()
	if err := os.WriteFile(filepath.Join(stubs, "curl"), []byte("#!/bin/sh\necho \"curl called by the repack span: $*\" >&2\nexit 97\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	cmd := exec.Command("bash", "-c",
		"set -euo pipefail\ncd \"$1\"\nWORKDIR=\"$2\"\nAPPIMAGE_FILE=\"$3\"\nAPPIMAGE_ARCH=x86_64\n"+span,
		"repack", buildDir, workDir, appimageFile)
	cmd.Env = append(scriptEnv(t), "HOME="+home, "PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the repack span of %s failed: %v\n%s", appimageScript, err, out)
	}

	assertTreeModes(t, filepath.Join(workDir, "squashfs-root"), map[string]fs.FileMode{
		".":                       0o755,
		"usr":                     0o755,
		"usr/bin":                 0o755,
		"usr/lib":                 0o755,
		"usr/lib/webkit2gtk-4.1":  0o755,
		"AppRun":                  0o755,
		"iterion-desktop.desktop": 0o644,
		"iterion-desktop.png":     0o644,
		"usr/bin/iterion-desktop": 0o755,
		"usr/lib/libgtk-3.so.0":   0o644,
		"usr/lib/webkit2gtk-4.1/WebKitWebProcess": 0o755,
		"usr/lib/webkit2gtk-4.1/private.conf":     0o644,
	}, "the host-only libraries must be stripped")
}

// assertTreeModes walks root and holds every non-symlink entry to want, keyed
// by slash path relative to root: no entry missing, none unexpected, each mode
// exact. unexpected explains why an entry outside want must not be there.
func assertTreeModes(t *testing.T, root string, want map[string]fs.FileMode, unexpected string) {
	t.Helper()
	seen := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		seen[rel] = true
		mode := info.Mode().Perm()
		wantMode, ok := want[rel]
		if !ok {
			t.Errorf("%s/%s exists; the fixture does not expect it (%s)", filepath.Base(root), rel, unexpected)
			return nil
		}
		if mode != wantMode {
			t.Errorf("%s/%s is %04o, want %04o — appimagetool needs every directory 0555 and every file 0444 (0555 if its owner may run it), and nothing writable by group or others", filepath.Base(root), rel, mode, wantMode)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	for rel := range want {
		if !seen[rel] {
			t.Errorf("%s/%s is missing", filepath.Base(root), rel)
		}
	}
}

// stagingStop begins the WebKit helper lookup, which reads the build host's
// /usr/lib: the staging span ends right before it.
const stagingStop = `WEBKIT_HELPER_DIR=`

// stagingSpan returns the lines of build-appimage.sh that stage the AppDir
// linuxdeploy packs: from `rm -rf "$APPDIR"` up to, not including, the WebKit
// helper lookup.
func stagingSpan(t *testing.T) string {
	t.Helper()
	lines := scriptLines(t)
	for i, line := range lines {
		if line == `rm -rf "$APPDIR"` {
			return spanUntil(t, lines, i, stagingStop)
		}
	}
	t.Fatalf("%s: no `rm -rf \"$APPDIR\"` line — the AppDir staging moved, point this guard at it", appimageScript)
	return ""
}

// TestTheStagedAppDirIsReadableUnderARestrictiveUmask runs the AppDir staging
// span of build-appimage.sh under umask 077, from a checkout whose files are
// owner-only, as a clone made under that umask leaves them. linuxdeploy's own
// appimagetool packs that AppDir before the repack, and its permission check
// (src/appimagetool.c, check_appdir_permissions) makes the top directory,
// AppRun, the icon and the top-level .desktop file errors: an owner-only one
// stops the package step. The staged tree must meet the rule, and grant no
// write to group or others.
//
// Mutation seen red (scripts/desktop/build-appimage.sh): the
// `chmod -R a+rX "$APPDIR"` line deleted — every directory stays 0700, the
// icon and .desktop files 0600, AppRun and the binary 0700.
func TestTheStagedAppDirIsReadableUnderARestrictiveUmask(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("build-appimage.sh packages the Linux desktop build; POSIX modes do not exist on Windows")
	}
	span := stagingSpan(t)

	checkout := t.TempDir()
	// The sources the staging span copies, relative to the fixture checkout's
	// build/ directory. The test writes them and reads no repository file; the
	// read scan of scripts/ci/affected joins a literal path (or a Join tail of
	// literals) to the repository root, where build/ exists, so the fixture
	// path is composed before the Join.
	sources := map[string]fs.FileMode{
		"bin/iterion-desktop-linux-amd64": 0o700,
		"appicon.png":                     0o600,
		"linux/iterion.desktop":           0o600,
		"linux/AppImage/AppRun":           0o600,
	}
	for rel, mode := range sources {
		path := filepath.Join(checkout, filepath.FromSlash("build/"+rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x\n"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.Command("bash", "-c",
		"set -euo pipefail\numask 077\ncd \"$1\"\nAPPDIR=build/bin/Iterion.AppDir\nBIN=build/bin/iterion-desktop-linux-amd64\n"+span,
		"stage", checkout)
	cmd.Env = scriptEnv(t)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the AppDir staging span of %s failed: %v\n%s", appimageScript, err, out)
	}

	assertTreeModes(t, filepath.Join(checkout, "build", "bin", "Iterion.AppDir"), map[string]fs.FileMode{
		".":                                    0o755,
		"usr":                                  0o755,
		"usr/bin":                              0o755,
		"usr/share":                            0o755,
		"usr/share/applications":               0o755,
		"usr/share/icons":                      0o755,
		"usr/share/icons/hicolor":              0o755,
		"usr/share/icons/hicolor/256x256":      0o755,
		"usr/share/icons/hicolor/256x256/apps": 0o755,
		"usr/share/icons/hicolor/256x256/apps/iterion-desktop.png": 0o644,
		"usr/share/applications/iterion-desktop.desktop":           0o644,
		"usr/bin/iterion-desktop":                                  0o755,
		"iterion-desktop.png":                                      0o644,
		"iterion-desktop.desktop":                                  0o644,
		"AppRun":                                                   0o755,
	}, "the staging span copies only the binary, the icon, the .desktop file and AppRun")
}
