package ciguard

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// exactTagProbePath is the artifact probe every shipping step of the release
// workflows runs over what it ships (ADR-181 D1).
const exactTagProbePath = "../../scripts/ci/exact-tag-probe.sh"

// exactBuildCache is the parent's GOCACHE, shared by the tiny builds below so
// each one compiles only what the warm cache lacks.
var exactBuildCache = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("go", "env", "GOCACHE").Output()
	return strings.TrimSpace(string(out)), err
})

// buildExactTarget compiles a one-line main package in a fresh module and
// returns the binary's path. Empty goos/goarch build for the host; extraEnv
// adds environment entries (GOFLAGS); args go to `go build` before `-o`.
func buildExactTarget(t *testing.T, name, goos, goarch string, extraEnv []string, args ...string) string {
	t.Helper()
	cache, err := exactBuildCache()
	if err != nil || cache == "" {
		t.Fatalf("go env GOCACHE: %q, %v — the probe's witnesses need the Go toolchain go test runs under", cache, err)
	}
	src := t.TempDir()
	writeFiles(t, src, map[string]string{
		"go.mod":  "module exactprobe\n\ngo 1.22\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	out := filepath.Join(t.TempDir(), name)
	// -buildvcs=false: the scratch module may sit inside someone's git
	// checkout (a shared TMPDIR), and VCS stamping is not what is probed.
	cmd := exec.Command("go", append(append([]string{"build", "-buildvcs=false"}, args...), "-o", out, ".")...)
	cmd.Dir = src
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + exactGoHome(t),
		"GOPATH=" + t.TempDir(),
		"GOCACHE=" + cache,
		"GOENV=off",
		"GOWORK=off",
		"GOTOOLCHAIN=local",
		"GOPROXY=off",
		"GOFLAGS=",
		"CGO_ENABLED=0",
		"GOOS=" + goos,
		"GOARCH=" + goarch,
	}, extraEnv...)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %v (GOOS=%s GOARCH=%s %v): %v\n%s", args, goos, goarch, extraEnv, err, b)
	}
	return out
}

// exactGoHome returns a scratch HOME whose Go telemetry mode is off. In its
// default mode the go command writes telemetry files under HOME; with the
// mode off it writes none there, so no telemetry write races the test's
// TempDir cleanup.
func exactGoHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	writeFiles(t, home, map[string]string{".config/go/telemetry/mode": "off"})
	return home
}

// exactProbeEnv is the probe's environment: a scratch HOME and a scratch
// TMPDIR the test owns, PATH optionally led by extra directories.
func exactProbeEnv(t *testing.T, pathFirst ...string) (env []string, tmp string) {
	t.Helper()
	tmp = t.TempDir()
	env = scriptEnv(t)
	for i, kv := range env {
		switch {
		case strings.HasPrefix(kv, "HOME="):
			env[i] = "HOME=" + exactGoHome(t)
		case strings.HasPrefix(kv, "PATH=") && len(pathFirst) > 0:
			env[i] = "PATH=" + strings.Join(pathFirst, string(os.PathListSeparator)) + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
		}
	}
	return append(env, "TMPDIR="+tmp), tmp
}

// runExactProbe runs the shipped probe under POSIX sh, from dir, and returns
// its output and exit code. dir is a scratch directory: the probe calls
// `go version -m`, and a go.mod in its working directory would let the go
// command select another toolchain.
func runExactProbe(t *testing.T, dir string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	env, _ := exactProbeEnv(t)
	return runExactProbeEnv(t, dir, env, args...)
}

func runExactProbeEnv(t *testing.T, dir string, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	probe, err := filepath.Abs(scriptUnderTest(t, exactTagProbePath))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{probe}, args...)...)
	cmd.Dir = dir
	cmd.Env = env
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s %v: %v\nstderr: %s", probe, args, err, errb.String())
		}
		code = exit.ExitCode()
	}
	return out.String(), errb.String(), code
}

func expectProbePass(t *testing.T, bin string) {
	t.Helper()
	out, stderr, code := runExactProbe(t, t.TempDir(), bin)
	if code != 0 || !strings.Contains(out, "no iterion_exact") {
		t.Fatalf("probe refused %s, built without the tag (exit %d)\nstdout: %s\nstderr: %s", bin, code, out, stderr)
	}
}

func expectProbeRefusal(t *testing.T, why string, args ...string) {
	t.Helper()
	out, stderr, code := runExactProbe(t, t.TempDir(), args...)
	if code == 0 {
		t.Fatalf("probe passed %v, which must be refused: %s\nstdout: %s\nstderr: %s", args, why, out, stderr)
	}
	if !strings.Contains(stderr, "refused") && code != 2 {
		t.Fatalf("probe exited %d on %v without a refusal line (%s)\nstderr: %s", code, args, why, stderr)
	}
}

// TestExactTagProbeRefusesTaggedBinaries runs the artifact probe over real
// binaries built with and without the tag, by every route a release build
// takes: -tags, GOFLAGS (the Dockerfile's ENV route), a stripped -s -w
// link (release.yml's), and a cross-compiled Mach-O (the darwin legs).
//
// Mutation seen red: the probe's `case $pb_tags in *"$forbidden_tag"*)` arm
// deleted — every tagged binary passed.
func TestExactTagProbeRefusesTaggedBinaries(t *testing.T) {
	t.Run("untagged host binary passes", func(t *testing.T) {
		expectProbePass(t, buildExactTarget(t, "plain", "", "", nil))
	})
	t.Run("untagged stripped cross-compiled binaries pass", func(t *testing.T) {
		expectProbePass(t, buildExactTarget(t, "plain-darwin-arm64", "darwin", "arm64", nil, "-trimpath", "-ldflags=-s -w"))
		expectProbePass(t, buildExactTarget(t, "plain-windows.exe", "windows", "amd64", nil, "-tags", "desktop"))
	})
	t.Run("-tags iterion_exact is refused", func(t *testing.T) {
		expectProbeRefusal(t, "built with -tags iterion_exact", buildExactTarget(t, "tagged", "", "", nil, "-tags", "iterion_exact"))
	})
	t.Run("the tag inside a tag list is refused", func(t *testing.T) {
		expectProbeRefusal(t, "built with -tags desktop,iterion_exact", buildExactTarget(t, "listed", "", "", nil, "-tags", "desktop,iterion_exact"))
	})
	t.Run("the tag through GOFLAGS is refused", func(t *testing.T) {
		expectProbeRefusal(t, "built under GOFLAGS=-tags=iterion_exact", buildExactTarget(t, "goflags", "", "", []string{"GOFLAGS=-tags=iterion_exact"}))
	})
	t.Run("a stripped tagged binary is refused", func(t *testing.T) {
		expectProbeRefusal(t, "stripped (-s -w) keeps the buildinfo", buildExactTarget(t, "stripped", "", "", nil, "-trimpath", "-ldflags=-s -w", "-tags", "iterion_exact"))
	})
	t.Run("a cross-compiled tagged Mach-O is refused", func(t *testing.T) {
		expectProbeRefusal(t, "darwin/arm64 built with the tag", buildExactTarget(t, "tagged-darwin-arm64", "darwin", "arm64", nil, "-tags", "iterion_exact"))
	})
	t.Run("one refused binary fails the whole call", func(t *testing.T) {
		plain := buildExactTarget(t, "plain", "", "", nil)
		tagged := buildExactTarget(t, "tagged", "", "", nil, "-tags", "iterion_exact")
		out, stderr, code := runExactProbe(t, t.TempDir(), plain, tagged)
		if code != 1 || !strings.Contains(out, plain) || !strings.Contains(stderr, tagged) {
			t.Fatalf("probe of [untagged, tagged]: exit %d, want 1 with the untagged one reported and the tagged one refused\nstdout: %s\nstderr: %s", code, out, stderr)
		}
	})
}

// TestExactTagProbeFailsClosed holds the probe to refusing what it cannot
// read: a binary that does not prove the tag absent is not shipped.
//
// The two read checks are proven apart with a stand-in `go` on PATH, since
// any real unreadable binary trips both: one that fails yet prints build
// settings (the exit-status check alone refuses it), one that succeeds
// without build settings, as for a binary from a toolchain older than
// recorded settings (the GOOS check alone refuses it).
//
// Mutations seen red: `if ! pb_info=$(go version -m ...)` made unconditional
// success (the failing stand-in passed); the `grep -q '^GOOS='` check
// replaced by `true` (the settings-less stand-in passed).
func TestExactTagProbeFailsClosed(t *testing.T) {
	scratch := t.TempDir()

	standIn := func(t *testing.T, script string) []string {
		t.Helper()
		bin := t.TempDir()
		writeFiles(t, bin, map[string]string{"go": script})
		if err := os.Chmod(filepath.Join(bin, "go"), 0o755); err != nil {
			t.Fatal(err)
		}
		env, _ := exactProbeEnv(t, bin)
		return env
	}
	target := filepath.Join(scratch, "target")
	if err := os.WriteFile(target, []byte("stand-in binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Run("a failing go version -m is refused even with settings", func(t *testing.T) {
		env := standIn(t, "#!/bin/sh\nprintf '%s: go1.26.0\\n\\tbuild\\tGOOS=linux\\n' \"$3\"\nexit 1\n")
		if _, stderr, code := runExactProbeEnv(t, scratch, env, target); code == 0 || !strings.Contains(stderr, "no readable Go buildinfo") {
			t.Fatalf("probe passed a binary go version -m failed on (exit %d): %s", code, stderr)
		}
	})
	t.Run("buildinfo without build settings is refused", func(t *testing.T) {
		env := standIn(t, "#!/bin/sh\nprintf '%s: go1.17\\n\\tpath\\texample.com/old\\n' \"$3\"\n")
		if _, stderr, code := runExactProbeEnv(t, scratch, env, target); code == 0 || !strings.Contains(stderr, "no build settings") {
			t.Fatalf("probe passed a binary whose buildinfo records no settings (exit %d): %s", code, stderr)
		}
	})

	notGo := filepath.Join(scratch, "not-go")
	if err := os.WriteFile(notGo, []byte("#!/bin/sh\necho hello\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	expectProbeRefusal(t, "a shell script has no Go buildinfo", notGo)

	empty := filepath.Join(scratch, "empty")
	if err := os.WriteFile(empty, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	expectProbeRefusal(t, "an empty file has no Go buildinfo", empty)

	// A real binary whose buildinfo marker is blanked: the build settings are
	// still in the file, but nothing can read them any more.
	expectProbeRefusal(t, "a binary whose buildinfo cannot be read", exactBlanked(t, scratch))

	expectProbeRefusal(t, "a directory is not a binary", scratch)
	expectProbeRefusal(t, "a missing path is not a binary", filepath.Join(scratch, "missing"))
	if _, _, code := runExactProbe(t, scratch); code != 2 {
		t.Fatalf("probe without a binary exited %d, want 2 (usage)", code)
	}
	if _, _, code := runExactProbe(t, scratch, "--payload"); code != 2 {
		t.Fatalf("probe --payload without a path exited %d, want 2 (usage)", code)
	}
}

// exactBlanked writes, under dir, a tagged binary whose buildinfo magic is
// blanked: no reader finds its build settings, its Go runtime is still there.
func exactBlanked(t *testing.T, dir string) string {
	t.Helper()
	plain, err := os.ReadFile(buildExactTarget(t, "plain", "", "", nil, "-tags", "iterion_exact"))
	if err != nil {
		t.Fatal(err)
	}
	magic := []byte("\xff Go buildinf:")
	if !bytes.Contains(plain, magic) {
		t.Fatalf("the built binary carries no %q marker — the blanking witness would prove nothing", magic)
	}
	blanked := filepath.Join(dir, "blanked")
	if err := os.WriteFile(blanked, bytes.ReplaceAll(plain, magic, make([]byte, len(magic))), 0o755); err != nil {
		t.Fatal(err)
	}
	return blanked
}

// Mach-O CPU types of the two slices a darwin universal binary carries.
const (
	machoCPUAMD64 = 0x01000007
	machoCPUARM64 = 0x0100000c
)

type fatSlice struct {
	cpu  uint32
	path string
}

// writeFatMachO writes a universal Mach-O holding the given slices, laid out
// as lipo lays them: a big-endian fat header, one fat_arch per slice, each
// slice at a 2^14-aligned offset.
func writeFatMachO(t *testing.T, path string, slices ...fatSlice) {
	t.Helper()
	const align = 14
	var buf bytes.Buffer
	header := []uint32{0xcafebabe, uint32(len(slices))}
	offset := uint32(1 << align)
	var bodies [][]byte
	for _, s := range slices {
		body, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, body)
		header = append(header, s.cpu, 0, offset, uint32(len(body)), align)
		offset += (uint32(len(body)) + (1<<align - 1)) &^ (1<<align - 1)
	}
	if err := binary.Write(&buf, binary.BigEndian, header); err != nil {
		t.Fatal(err)
	}
	for _, body := range bodies {
		buf.Write(make([]byte, (buf.Len()+(1<<align-1))&^(1<<align-1)-buf.Len()))
		buf.Write(body)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestExactTagProbeReadsEveryUniversalSlice: `go version -m` reads a fat
// Mach-O from its FIRST slice only, so a universal binary whose arm64 slice
// carries the tag reads as clean. The probe splits the fat file itself, on
// any OS — the desktop publish job probes the macOS zip on Linux, where no
// lipo runs — and holds every slice to the binary rules.
//
// Mutation seen red: the slice loop's bound `[ "$pf_i" -lt "$pf_count" ]`
// replaced by `[ "$pf_i" -lt 1 ]` (first slice only) — the fat binary with
// a tagged second slice passed.
func TestExactTagProbeReadsEveryUniversalSlice(t *testing.T) {
	cleanAMD64 := buildExactTarget(t, "slice-amd64", "darwin", "amd64", nil)
	cleanARM64 := buildExactTarget(t, "slice-arm64", "darwin", "arm64", nil, "-trimpath", "-ldflags=-s -w")
	taggedARM64 := buildExactTarget(t, "slice-arm64-tagged", "darwin", "arm64", nil, "-tags", "iterion_exact")
	dir := t.TempDir()

	tagged := filepath.Join(dir, "tagged-universal")
	writeFatMachO(t, tagged, fatSlice{machoCPUAMD64, cleanAMD64}, fatSlice{machoCPUARM64, taggedARM64})
	// The premise: go version -m reads the fat file, from its clean slice.
	info, err := exec.Command("go", "version", "-m", tagged).CombinedOutput()
	if err != nil {
		t.Fatalf("go version -m on the fat file: %v\n%s — the witness needs a readable fat Mach-O", err, info)
	}
	if strings.Contains(string(info), "iterion_exact") {
		t.Fatalf("go version -m reads the tagged slice of a fat file:\n%s\nthe premise of the per-slice probe changed; revisit ADR-181 D1's darwin rule", info)
	}
	out, stderr, code := runExactProbe(t, dir, tagged)
	if code != 1 || !strings.Contains(stderr, "slice 2 of 2") || !strings.Contains(stderr, "iterion_exact") {
		t.Fatalf("probe of a fat Mach-O whose second slice is tagged: exit %d, want 1 naming slice 2\nstdout: %s\nstderr: %s", code, out, stderr)
	}

	clean := filepath.Join(dir, "clean-universal")
	writeFatMachO(t, clean, fatSlice{machoCPUAMD64, cleanAMD64}, fatSlice{machoCPUARM64, cleanARM64})
	out, stderr, code = runExactProbe(t, dir, clean)
	if code != 0 || strings.Count(out, "no iterion_exact") != 2 {
		t.Fatalf("probe of a clean universal binary: exit %d, want 0 with both slices probed\nstdout: %s\nstderr: %s", code, out, stderr)
	}

	body, err := os.ReadFile(clean)
	if err != nil {
		t.Fatal(err)
	}
	truncated := filepath.Join(dir, "truncated-universal")
	if err := os.WriteFile(truncated, body[:len(body)-4096], 0o755); err != nil {
		t.Fatal(err)
	}
	expectProbeRefusal(t, "a fat Mach-O whose last slice runs past the file's end", truncated)

	notMachO := filepath.Join(dir, "script-slice")
	writeFiles(t, dir, map[string]string{"script": "#!/bin/sh\nexit 0\n"})
	writeFatMachO(t, notMachO, fatSlice{machoCPUAMD64, cleanAMD64}, fatSlice{machoCPUARM64, filepath.Join(dir, "script")})
	expectProbeRefusal(t, "a fat file whose slice is no Mach-O", notMachO)
}

// exactForeignELF is a minimal, valid 64-bit ELF header and nothing else: an
// executable with no Go runtime in it, as the native libraries and helpers a
// desktop package bundles are.
func exactForeignELF(t *testing.T, path string) {
	t.Helper()
	header := make([]byte, 64)
	copy(header, "\x7fELF\x02\x01\x01")
	binary.LittleEndian.PutUint16(header[16:], 3)  // ET_DYN
	binary.LittleEndian.PutUint16(header[18:], 62) // EM_X86_64
	binary.LittleEndian.PutUint32(header[20:], 1)  // EV_CURRENT
	binary.LittleEndian.PutUint16(header[52:], 64) // e_ehsize
	if err := os.WriteFile(path, header, 0o755); err != nil {
		t.Fatal(err)
	}
}

// exactTree is a package's content: path to body, executable when the path
// is in exec.
type exactFile struct {
	name string
	body []byte
	mode int64
}

func exactRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func exactZip(t *testing.T, path string, files []exactFile) {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, f := range files {
		h := &zip.FileHeader{Name: f.name, Method: zip.Deflate}
		h.SetMode(os.FileMode(f.mode))
		fw, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// exactTarGz returns a gzip tarball of files; a name ending in "/" is a
// directory entry with its mode.
func exactTarGz(t *testing.T, files []exactFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		header := &tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg}
		if strings.HasSuffix(f.name, "/") {
			header.Size, header.Typeflag = 0, tar.TypeDir
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// exactDeb writes a Debian package as dpkg-deb lays it out: an ar archive of
// debian-binary, control.tar.gz and data.tar.gz.
func exactDeb(t *testing.T, path string, data []exactFile) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("!<arch>\n")
	member := func(name string, body []byte) {
		fmt.Fprintf(&buf, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", name, 0, 0, 0, "100644", len(body))
		buf.Write(body)
		if len(body)%2 == 1 {
			buf.WriteByte('\n')
		}
	}
	member("debian-binary", []byte("2.0\n"))
	member("control.tar.gz", exactTarGz(t, []exactFile{{"./control", []byte("Package: fixture\nVersion: 1.0\nArchitecture: amd64\n"), 0o644}}))
	member("data.tar.gz", exactTarGz(t, data))
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// exactAppImage writes an AppImage as the type 2 runtime lays it out: an ELF
// (here a bare header carrying the AppImage magic) whose section headers end
// where the squashfs of root starts.
func exactAppImage(t *testing.T, path, root string) {
	t.Helper()
	squash := filepath.Join(t.TempDir(), "root.squashfs")
	if b, err := exec.Command("mksquashfs", root, squash, "-noappend", "-no-progress", "-all-root").CombinedOutput(); err != nil {
		t.Fatalf("mksquashfs: %v\n%s", err, b)
	}
	header := make([]byte, 64)
	copy(header, "\x7fELF\x02\x01\x01\x00AI\x02")
	binary.LittleEndian.PutUint16(header[16:], 2)  // ET_EXEC
	binary.LittleEndian.PutUint16(header[18:], 62) // EM_X86_64
	binary.LittleEndian.PutUint32(header[20:], 1)
	binary.LittleEndian.PutUint64(header[40:], 64) // e_shoff: right after this header
	binary.LittleEndian.PutUint16(header[52:], 64)
	binary.LittleEndian.PutUint16(header[58:], 64) // e_shentsize
	binary.LittleEndian.PutUint16(header[60:], 0)  // e_shnum
	if err := os.WriteFile(path, append(header, exactRead(t, squash)...), 0o755); err != nil {
		t.Fatal(err)
	}
}

func exactRequireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH: this package format's witness builds or opens it with %s", tool, tool)
		}
	}
}

// expectPayload runs `--payload paths...` from dir and holds the outcome:
// pass, or a refusal naming want.
func expectPayload(t *testing.T, env []string, dir string, refused string, paths ...string) string {
	t.Helper()
	out, stderr, code := runExactProbeEnv(t, dir, env, append([]string{"--payload"}, paths...)...)
	switch {
	case refused == "" && code != 0:
		t.Fatalf("probe --payload %v refused a clean payload (exit %d)\nstdout: %s\nstderr: %s", paths, code, out, stderr)
	case refused != "" && (code != 1 || !strings.Contains(stderr, refused)):
		t.Fatalf("probe --payload %v: exit %d, want 1 with a refusal naming %q\nstdout: %s\nstderr: %s", paths, code, refused, out, stderr)
	}
	return out
}

// TestExactTagProbeReadsTheShippedPayload drives --payload, the form every
// shipping step runs, over payloads shaped as the release workflows ship
// them: raw binaries beside their text sidecars, and each package the
// desktop release builds, opened so the Go binaries inside are probed. A
// package's foreign native code (a library, a helper) passes; a file the
// probe cannot see into is refused.
//
// Mutations seen red: walk_package's `probe_file` call replaced by `:` —
// every tagged binary inside a package passed; probe_file's zip arm deleted
// — the macOS zip was refused as a file the probe cannot open, never naming
// the tagged slice inside it.
func TestExactTagProbeReadsTheShippedPayload(t *testing.T) {
	clean := exactRead(t, buildExactTarget(t, "clean", "linux", "amd64", nil, "-trimpath", "-ldflags=-s -w"))
	tagged := exactRead(t, buildExactTarget(t, "tagged", "linux", "amd64", nil, "-tags", "desktop,iterion_exact"))
	for name, body := range map[string][]byte{"clean": clean, "tagged": tagged} {
		if !bytes.Contains(body, []byte("runtime.goexit")) {
			t.Fatalf("the %s Go binary carries no runtime.goexit: the probe's Go-runtime test would miss it inside a package", name)
		}
	}
	foreignPath := filepath.Join(t.TempDir(), "libforeign.so")
	exactForeignELF(t, foreignPath)
	foreign := exactRead(t, foreignPath)
	env, tmp := exactProbeEnv(t)

	t.Run("raw binaries and text sidecars", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"iterion-linux-amd64.sha256": "0123  iterion-linux-amd64\n",
			"iterion-linux-amd64.sig":    "MEUCIQ==\n",
			"iterion-sbom.spdx.json":     "{\"spdxVersion\": \"SPDX-2.3\"}\n",
		})
		if err := os.WriteFile(filepath.Join(dir, "iterion-linux-amd64"), clean, 0o755); err != nil {
			t.Fatal(err)
		}
		out := expectPayload(t, env, dir, "", "iterion-linux-amd64", "iterion-linux-amd64.sha256", "iterion-linux-amd64.sig", "iterion-sbom.spdx.json", "iterion-sbom.cdx.json")
		if !strings.Contains(out, "iterion-sbom.cdx.json: not present") || !strings.Contains(out, "1 Go binaries probed") {
			t.Fatalf("probe did not report the absent path and the one probed binary:\n%s", out)
		}
		expectPayload(t, env, t.TempDir(), "", filepath.Join(dir, "*.missing-glob"))
		if err := os.WriteFile(filepath.Join(dir, "iterion-linux-arm64"), tagged, 0o755); err != nil {
			t.Fatal(err)
		}
		expectPayload(t, env, dir, "iterion-linux-arm64: refused", ".")
	})
	t.Run("an executable that is no Go binary is refused", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "helper"), foreign, 0o755); err != nil {
			t.Fatal(err)
		}
		expectPayload(t, env, dir, "helper: refused — no readable Go buildinfo", "helper")
		expectPayload(t, env, dir, "blanked: refused", exactBlanked(t, dir))
	})
	t.Run("a binary file the probe cannot open is refused", func(t *testing.T) {
		dir := t.TempDir()
		blobs := map[string][]byte{
			"opaque.bin": append([]byte("\x00\x01opaque"), clean[:256]...),
			"opaque.gz":  exactGzip(t, append([]byte("\x00\x01opaque"), clean[:256]...)),
			"archive.7z": append([]byte("7z\xbc\xaf\x27\x1c\x00\x04"), clean[:256]...),
			"lib.a":      []byte("!<arch>\nnot-a-debian-package/\n"),
		}
		for name, body := range blobs {
			if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
				t.Fatal(err)
			}
			expectPayload(t, env, dir, name+": refused", name)
		}
	})
	t.Run("zip of a macOS app with a universal binary", func(t *testing.T) {
		exactRequireTools(t, "unzip")
		cleanAMD64 := buildExactTarget(t, "a", "darwin", "amd64", nil)
		cleanARM64 := buildExactTarget(t, "b", "darwin", "arm64", nil)
		taggedARM64 := buildExactTarget(t, "c", "darwin", "arm64", nil, "-tags", "iterion_exact")
		dir := t.TempDir()
		for name, second := range map[string]string{"clean": cleanARM64, "tagged": taggedARM64} {
			fat := filepath.Join(t.TempDir(), "fat")
			writeFatMachO(t, fat, fatSlice{machoCPUAMD64, cleanAMD64}, fatSlice{machoCPUARM64, second})
			exactZip(t, filepath.Join(dir, name+".zip"), []exactFile{
				{"Iterion Studio.app/Contents/Info.plist", []byte("<plist/>\n"), 0o644},
				{"Iterion Studio.app/Contents/MacOS/iterion-desktop", exactRead(t, fat), 0o755},
			})
		}
		expectPayload(t, env, dir, "tagged.zip!Iterion Studio.app/Contents/MacOS/iterion-desktop (slice 2 of 2", "tagged.zip")
		out := expectPayload(t, env, dir, "", "clean.zip")
		if !strings.Contains(out, "zip opened, 2 Go binaries probed") {
			t.Fatalf("the zip's universal binary was not probed slice by slice:\n%s", out)
		}
	})
	t.Run("tarball of the raw desktop binary", func(t *testing.T) {
		dir := t.TempDir()
		for name, bin := range map[string][]byte{"clean": clean, "tagged": tagged} {
			body := exactTarGz(t, []exactFile{{"./iterion-desktop", bin, 0o755}, {"./README.md", []byte("# raw binary\n"), 0o644}, {"./lib/libforeign.so", foreign, 0o755}})
			if err := os.WriteFile(filepath.Join(dir, name+".tar.gz"), body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		expectPayload(t, env, dir, "tagged.tar.gz!iterion-desktop: refused", "tagged.tar.gz")
		out := expectPayload(t, env, dir, "", "clean.tar.gz")
		if !strings.Contains(out, "1 Go binaries probed, 1 executables with no Go runtime") {
			t.Fatalf("the tarball's Go binary and foreign library were not told apart:\n%s", out)
		}
	})
	t.Run("Debian package of the desktop wrapper and the CLI", func(t *testing.T) {
		exactRequireTools(t, "ar")
		dir := t.TempDir()
		for name, cli := range map[string][]byte{"clean": clean, "tagged": tagged} {
			exactDeb(t, filepath.Join(dir, name+".deb"), []exactFile{
				{"./usr/bin/iterion-desktop", clean, 0o755},
				{"./usr/bin/iterion", cli, 0o755},
				{"./usr/share/applications/iterion-desktop.desktop", []byte("[Desktop Entry]\n"), 0o644},
			})
		}
		expectPayload(t, env, dir, "usr/bin/iterion: refused", "tagged.deb")
		out := expectPayload(t, env, dir, "", "clean.deb")
		if !strings.Contains(out, "Debian package opened, 2 Go binaries probed") {
			t.Fatalf("the package's two Go binaries were not probed:\n%s", out)
		}
	})
	t.Run("AppImage with bundled native libraries", func(t *testing.T) {
		exactRequireTools(t, "mksquashfs", "unsquashfs")
		dir := t.TempDir()
		for name, bin := range map[string][]byte{"clean": clean, "tagged": tagged} {
			root := t.TempDir()
			for rel, body := range map[string][]byte{"usr/bin/iterion-desktop": bin, "usr/lib/libwebkit.so.0": foreign, "usr/lib/webkit2gtk-4.1/WebKitWebProcess": foreign, "AppRun": []byte("#!/bin/sh\nexec \"$APPDIR/usr/bin/iterion-desktop\"\n")} {
				if err := os.MkdirAll(filepath.Join(root, filepath.Dir(rel)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, rel), body, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// The type 2 runtime's extraction makes directories 0700; the
			// probe's cleanup removes a tree it cannot write into as well.
			if err := os.Chmod(filepath.Join(root, "usr/lib"), 0o500); err != nil {
				t.Fatal(err)
			}
			exactAppImage(t, filepath.Join(dir, name+".AppImage"), root)
			if err := os.Chmod(filepath.Join(root, "usr/lib"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		expectPayload(t, env, dir, "tagged.AppImage!usr/bin/iterion-desktop: refused", "tagged.AppImage")
		out := expectPayload(t, env, dir, "", "clean.AppImage")
		if !strings.Contains(out, "AppImage opened, 1 Go binaries probed, 2 executables with no Go runtime") {
			t.Fatalf("the AppImage's Go binary and bundled native code were not told apart:\n%s", out)
		}

		broken := exactRead(t, filepath.Join(dir, "clean.AppImage"))
		binary.LittleEndian.PutUint64(broken[40:], 128)
		if err := os.WriteFile(filepath.Join(dir, "broken.AppImage"), broken, 0o755); err != nil {
			t.Fatal(err)
		}
		expectPayload(t, env, dir, "no squashfs where its runtime ends", "broken.AppImage")
	})
	t.Run("NSIS installer and the portable exe", func(t *testing.T) {
		exe := exactRead(t, buildExactTarget(t, "portable.exe", "windows", "amd64", nil, "-tags", "desktop"))
		taggedExe := exactRead(t, buildExactTarget(t, "tagged.exe", "windows", "amd64", nil, "-tags", "desktop,iterion_exact"))
		// The installer stub: a PE that is no Go binary, carrying the NSIS
		// first header's signature; its compressed payload is opaque to
		// grep, so only 7z sees the exe inside.
		stub := append([]byte("MZ\x90\x00"), make([]byte, 252)...)
		stub = append(stub, []byte("\xef\xbe\xad\xdeNullsoftInst")...)
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "iterion-desktop-windows-amd64-installer.exe"), stub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "iterion-desktop-windows-amd64.exe"), exe, 0o755); err != nil {
			t.Fatal(err)
		}
		// A stand-in 7z: extracts the tree it is given into -o<dir>, as 7z
		// unpacks an NSIS installer; no NSIS compiler is needed to build one.
		sevenZip := func(t *testing.T, installed []byte) []string {
			t.Helper()
			tree := t.TempDir()
			writeFiles(t, tree, map[string]string{"$PLUGINSDIR/nsDialogs.dll": "MZ plugin, no Go runtime\x00"})
			if err := os.WriteFile(filepath.Join(tree, "iterion-desktop.exe"), installed, 0o755); err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			writeFiles(t, bin, map[string]string{"7z": "#!/bin/sh\nfor a; do case $a in -o*) out=${a#-o} ;; esac; done\ncp -R '" + tree + "'/. \"$out\"/\n"})
			if err := os.Chmod(filepath.Join(bin, "7z"), 0o755); err != nil {
				t.Fatal(err)
			}
			env, _ := exactProbeEnv(t, bin)
			return env
		}
		expectPayload(t, sevenZip(t, taggedExe), dir, "installer.exe!iterion-desktop.exe: refused", "iterion-desktop-windows-amd64-installer.exe")
		out := expectPayload(t, sevenZip(t, exe), dir, "", "iterion-desktop-windows-amd64.exe", "iterion-desktop-windows-amd64-installer.exe")
		if !strings.Contains(out, "NSIS installer opened, 1 Go binaries probed, 1 executables with no Go runtime") || !strings.Contains(out, "iterion-desktop-windows-amd64.exe: go") {
			t.Fatalf("the installer was not opened, or the portable exe not probed:\n%s", out)
		}
		noSevenZip := exactOnlyTools(t, env, exactProbeTools...)
		expectPayload(t, noSevenZip, dir, "with 7z, which is not on PATH", "iterion-desktop-windows-amd64-installer.exe")
	})
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the probe left %d entries in its TMPDIR (first: %s): its cleanup missed what it extracted", len(entries), entries[0].Name())
	}
}

func exactGzip(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// exactZipBytes returns a zip archive of files.
func exactZipBytes(t *testing.T, files []exactFile) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "archive.zip")
	exactZip(t, path, files)
	return exactRead(t, path)
}

// exactCompress returns body compressed by `tool -c`, and skips when tool is
// not on PATH.
func exactCompress(t *testing.T, tool string, body []byte) []byte {
	t.Helper()
	exactRequireTools(t, tool)
	cmd := exec.Command(tool, "-c")
	cmd.Stdin = bytes.NewReader(body)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s -c: %v\n%s", tool, err, errb.String())
	}
	return out.Bytes()
}

// exactNSISStub is an NSIS PE stub with no Go runtime: a DOS header, then the
// first header an NSIS executable carries — flags, 0xDEADBEEF,
// "NullsoftInst". flags 1 marks the uninstaller an installer writes.
func exactNSISStub(flags uint32) []byte {
	stub := append([]byte("MZ\x90\x00"), make([]byte, 248)...)
	stub = binary.LittleEndian.AppendUint32(stub, flags)
	return append(stub, []byte("\xef\xbe\xad\xdeNullsoftInst")...)
}

// TestExactTagProbeOpensNestedPackages holds the probe to reading a package
// inside a package, at any depth: a packaging change that wraps the shipped
// binary once more (a zipped installer, an AppImage in a tarball, a
// compressed binary) still reaches each Go binary's buildinfo. Inside a
// package it also refuses what hides a program (a UPX-packed executable, a
// Go WebAssembly module whose buildinfo go version -m cannot read) and reads
// a member whatever its mode; at the top it refuses a file it cannot read, a
// binary behind a long text header, and an empty path.
//
// Mutations seen red, each on its subtest's assertion: walk_package calling
// the former member rule (executables only, no package reopened) — every
// nested package passed its tagged binary; open_stream skipping a stream
// that is no tarball — the compressed binaries passed; walk_package keeping
// its directory, label and counts in globals — the outer report after a
// nested walk named the inner package; nsis_installer ignoring the
// uninstall flag — the uninstaller was reopened and the clean installer
// refused; the UPX check made false — the packed member passed; the chmod
// before the walk dropped — the unreadable directory's member was never
// read; the readability check made false — the unreadable shipped file
// passed as text; is_text reading 8000 bytes — the binary behind the long
// header passed as text; the empty-path check made false — `--payload ""`
// exited 0; the member Go-runtime check of a file of no known format made
// false — the Go WebAssembly module passed; each of the xz, zstd and bzip2
// arms deleted — that stream's tagged binary passed.
func TestExactTagProbeOpensNestedPackages(t *testing.T) {
	clean := exactRead(t, buildExactTarget(t, "clean", "linux", "amd64", nil, "-trimpath", "-ldflags=-s -w"))
	tagged := exactRead(t, buildExactTarget(t, "tagged", "linux", "amd64", nil, "-tags", "iterion_exact"))
	foreignPath := filepath.Join(t.TempDir(), "libforeign.so")
	exactForeignELF(t, foreignPath)
	foreign := exactRead(t, foreignPath)
	env, tmp := exactProbeEnv(t)

	// both writes "clean"+suffix and "tagged"+suffix, each wrap of its
	// binary, then requires the tagged one refused at the member refusedAt
	// names and the clean one passed with summary in its report.
	both := func(t *testing.T, suffix, refusedAt, summary string, wrap func(t *testing.T, bin []byte) []byte) {
		t.Helper()
		dir := t.TempDir()
		for name, bin := range map[string][]byte{"clean": clean, "tagged": tagged} {
			if err := os.WriteFile(filepath.Join(dir, name+suffix), wrap(t, bin), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		expectPayload(t, env, dir, "tagged"+suffix+refusedAt+": refused", "tagged"+suffix)
		if out := expectPayload(t, env, dir, "", "clean"+suffix); !strings.Contains(out, "clean"+suffix+summary) {
			t.Fatalf("the report of the clean payload lacks %q:\n%s", "clean"+suffix+summary, out)
		}
	}

	t.Run("a zip inside a tarball", func(t *testing.T) {
		exactRequireTools(t, "unzip")
		both(t, ".tar.gz", "!inner.zip!iterion", ": tar archive opened, 1 Go binaries probed", func(t *testing.T, bin []byte) []byte {
			return exactTarGz(t, []exactFile{{"inner.zip", exactZipBytes(t, []exactFile{{"iterion", bin, 0o755}}), 0o644}})
		})
	})
	t.Run("a tarball inside a tarball", func(t *testing.T) {
		both(t, ".tar.gz", "!inner.tar.gz!usr/bin/iterion", ": tar archive opened, 1 Go binaries probed", func(t *testing.T, bin []byte) []byte {
			return exactTarGz(t, []exactFile{{"inner.tar.gz", exactTarGz(t, []exactFile{{"usr/bin/iterion", bin, 0o755}}), 0o644}})
		})
	})
	t.Run("a compressed binary inside a zip", func(t *testing.T) {
		exactRequireTools(t, "unzip")
		manPage := exactGzip(t, []byte(".TH ITERION 1\n.SH NAME\niterion\n"))
		both(t, ".zip", "!iterion.gz", ": zip opened, 1 Go binaries probed", func(t *testing.T, bin []byte) []byte {
			return exactZipBytes(t, []exactFile{{"iterion.gz", exactGzip(t, bin), 0o755}, {"iterion.1.gz", manPage, 0o644}})
		})
		for _, tool := range []string{"xz", "zstd", "bzip2"} {
			t.Run(tool, func(t *testing.T) {
				both(t, ".zip", "!iterion."+tool, ": zip opened, 1 Go binaries probed", func(t *testing.T, bin []byte) []byte {
					return exactZipBytes(t, []exactFile{{"iterion." + tool, exactCompress(t, tool, bin), 0o755}})
				})
			})
		}
	})
	t.Run("a Go WebAssembly module inside a zip", func(t *testing.T) {
		exactRequireTools(t, "unzip")
		dir := t.TempDir()
		wasm := buildExactTarget(t, "tagged.wasm", "wasip1", "wasm", nil, "-tags", "iterion_exact")
		exactZip(t, filepath.Join(dir, "module.zip"), []exactFile{{"iterion.wasm", exactRead(t, wasm), 0o644}})
		expectPayload(t, env, dir, "module.zip!iterion.wasm: refused", "module.zip")
	})
	t.Run("an AppImage inside a tarball and a zip", func(t *testing.T) {
		exactRequireTools(t, "mksquashfs", "unsquashfs", "unzip")
		appImage := func(t *testing.T, bin []byte) []byte {
			t.Helper()
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "usr/bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "usr/bin/iterion-desktop"), bin, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "iterion-desktop.AppImage")
			exactAppImage(t, path, root)
			return exactRead(t, path)
		}
		both(t, ".tar.gz", "!iterion-desktop.AppImage!usr/bin/iterion-desktop", ": tar archive opened, 1 Go binaries probed", func(t *testing.T, bin []byte) []byte {
			return exactTarGz(t, []exactFile{{"iterion-desktop.AppImage", appImage(t, bin), 0o755}})
		})
		both(t, ".zip", "!iterion-desktop.AppImage!usr/bin/iterion-desktop", ": zip opened, 1 Go binaries probed", func(t *testing.T, bin []byte) []byte {
			return exactZipBytes(t, []exactFile{{"iterion-desktop.AppImage", appImage(t, bin), 0o755}})
		})
	})
	t.Run("an NSIS installer inside a zip, its uninstaller left closed", func(t *testing.T) {
		exactRequireTools(t, "unzip")
		exe := exactRead(t, buildExactTarget(t, "app.exe", "windows", "amd64", nil, "-tags", "desktop"))
		taggedExe := exactRead(t, buildExactTarget(t, "tagged.exe", "windows", "amd64", nil, "-tags", "desktop,iterion_exact"))
		// A stand-in 7z: extracts what 7z unpacks from an NSIS installer —
		// the installed exe, a plugin, the uninstaller the installer writes —
		// and fails when asked to open a second archive, such as that
		// uninstaller.
		sevenZip := func(t *testing.T, installed []byte) []string {
			t.Helper()
			tree := t.TempDir()
			writeFiles(t, tree, map[string]string{
				"$PLUGINSDIR/nsDialogs.dll": "MZ plugin, no Go runtime\x00",
				"uninstall.exe":             string(exactNSISStub(1)),
			})
			if err := os.WriteFile(filepath.Join(tree, "iterion-desktop.exe"), installed, 0o755); err != nil {
				t.Fatal(err)
			}
			calls := filepath.Join(t.TempDir(), "opened")
			bin := t.TempDir()
			writeFiles(t, bin, map[string]string{"7z": "#!/bin/sh\nif [ -e '" + calls + "' ]; then echo \"7z stand-in: a second archive opened: $*\" >&2; exit 2; fi\n: >'" + calls + "'\nfor a; do case $a in -o*) out=${a#-o} ;; esac; done\ncp -R '" + tree + "'/. \"$out\"/\n"})
			if err := os.Chmod(filepath.Join(bin, "7z"), 0o755); err != nil {
				t.Fatal(err)
			}
			env, _ := exactProbeEnv(t, bin)
			return env
		}
		dir := t.TempDir()
		exactZip(t, filepath.Join(dir, "installer.zip"), []exactFile{{"iterion-desktop-installer.exe", exactNSISStub(0), 0o755}})
		expectPayload(t, sevenZip(t, taggedExe), dir, "installer.zip!iterion-desktop-installer.exe!iterion-desktop.exe: refused", "installer.zip")
		out := expectPayload(t, sevenZip(t, exe), dir, "", "installer.zip")
		if want := "installer.zip!iterion-desktop-installer.exe: NSIS installer opened, 1 Go binaries probed, 2 executables with no Go runtime"; !strings.Contains(out, want) {
			t.Fatalf("the zipped installer was not opened, or its plugin and uninstaller not passed as foreign code; want %q in:\n%s", want, out)
		}
	})
	t.Run("a UPX-packed executable inside a package is refused", func(t *testing.T) {
		dir := t.TempDir()
		packed := append(append([]byte(nil), foreign...), []byte("UPX!\x0d\x0c")...)
		if err := os.WriteFile(filepath.Join(dir, "packed.tar.gz"), exactTarGz(t, []exactFile{{"usr/bin/iterion", packed, 0o755}}), 0o644); err != nil {
			t.Fatal(err)
		}
		expectPayload(t, env, dir, "packed.tar.gz!usr/bin/iterion: refused — an executable packed by UPX", "packed.tar.gz")
	})
	t.Run("a member is read whatever its mode", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every file: the mode witness needs an ordinary user")
		}
		both(t, ".tar.gz", "!usr/bin/iterion", ": tar archive opened, 1 Go binaries probed", func(t *testing.T, bin []byte) []byte {
			return exactTarGz(t, []exactFile{{"usr/", nil, 0o311}, {"usr/bin/", nil, 0o311}, {"usr/bin/iterion", bin, 0o111}})
		})
	})
	t.Run("an unreadable shipped file is refused", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every file: the mode witness needs an ordinary user")
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "iterion-linux-amd64"), tagged, 0o111); err != nil {
			t.Fatal(err)
		}
		expectPayload(t, env, dir, "iterion-linux-amd64: refused — not readable", "iterion-linux-amd64")
	})
	t.Run("a binary behind a long text header is refused", func(t *testing.T) {
		dir := t.TempDir()
		header := "#!/bin/sh\n# self-extracting installer\n" + strings.Repeat("echo unpacking\n", 700) + "exit 0\n"
		if err := os.WriteFile(filepath.Join(dir, "iterion-installer.run"), append([]byte(header), tagged...), 0o755); err != nil {
			t.Fatal(err)
		}
		expectPayload(t, env, dir, "iterion-installer.run: refused — a binary file of no format", "iterion-installer.run")
	})
	t.Run("an empty path is a usage error", func(t *testing.T) {
		if _, stderr, code := runExactProbeEnv(t, t.TempDir(), env, "--payload", "iterion-linux-amd64", ""); code != 2 || !strings.Contains(stderr, "an empty PATH names nothing") {
			t.Fatalf("probe --payload with an empty path: exit %d, want 2 (usage)\nstderr: %s", code, stderr)
		}
	})
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the probe left %d entries in its TMPDIR (first: %s): its cleanup missed what it extracted", len(entries), entries[0].Name())
	}
}

// exactProbeTools are the commands the probe runs whatever it opens.
var exactProbeTools = []string{"awk", "cat", "chmod", "find", "go", "grep", "head", "mkdir", "mktemp", "od", "rm", "sed", "tail", "tr", "wc"}

// exactOnlyTools returns env whose PATH is one directory holding links to
// the given commands and nothing else, so the probe finds every other
// command missing.
func exactOnlyTools(t *testing.T, env []string, tools ...string) []string {
	t.Helper()
	bin := t.TempDir()
	for _, tool := range tools {
		target, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("%s is not on PATH: the probe runs it", tool)
		}
		if err := os.Symlink(target, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	out := append([]string(nil), env...)
	for i, kv := range out {
		if strings.HasPrefix(kv, "PATH=") {
			out[i] = "PATH=" + bin
		}
	}
	return out
}
