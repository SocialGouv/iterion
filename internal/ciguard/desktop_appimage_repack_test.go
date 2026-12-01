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

// repackBlock returns the subshell of build-appimage.sh that extracts the
// linuxdeploy AppImage into $WORKDIR and prepares squashfs-root for
// appimagetool: the lines between the `(` that follows the WORKDIR cleanup
// trap and the `)` that closes it.
//
// The guard runs that block alone because the whole script needs a built
// desktop binary, linuxdeploy, the host's WebKit helpers and the network.
func repackBlock(t *testing.T) string {
	t.Helper()
	lines := strings.Split(string(mustRead(t, appimageScript)), "\n")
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
	for end := start + 1; end < len(lines); end++ {
		if lines[end] == ")" {
			block := strings.Join(lines[start:end+1], "\n")
			if !strings.Contains(block, "--appimage-extract") {
				t.Fatalf("%s: the subshell after the WORKDIR trap no longer extracts the AppImage:\n%s", appimageScript, block)
			}
			return block
		}
	}
	t.Fatalf("%s: the repack subshell opened at line %d is never closed by a `)` line", appimageScript, start+1)
	return ""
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
// subshell of build-appimage.sh against an extraction shaped like the AppImage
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
func TestTheAppImageRepackHandsAppimagetoolAReadableAppDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("build-appimage.sh packages the Linux desktop build; POSIX modes do not exist on Windows")
	}
	block := repackBlock(t)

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

	workDir := t.TempDir()
	cmd := exec.Command("bash", "-c",
		"set -euo pipefail\ncd \"$1\"\nWORKDIR=\"$2\"\nAPPIMAGE_FILE=\"$3\"\n"+block,
		"repack", buildDir, workDir, appimageFile)
	cmd.Env = scriptEnv(t)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the repack block of %s failed: %v\n%s", appimageScript, err, out)
	}

	root := filepath.Join(workDir, "squashfs-root")
	want := map[string]fs.FileMode{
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
	}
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
			t.Errorf("squashfs-root/%s survived the repack; the fixture does not expect it (the host-only libraries must be stripped)", rel)
			return nil
		}
		if mode != wantMode {
			t.Errorf("squashfs-root/%s is %04o after the repack, want %04o — appimagetool needs every directory 0555 and every file 0444 (0555 if its owner may run it), and nothing writable by group or others", rel, mode, wantMode)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	for rel := range want {
		if !seen[rel] {
			t.Errorf("squashfs-root/%s is missing after the repack", rel)
		}
	}
}
