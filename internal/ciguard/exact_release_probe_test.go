package ciguard

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// exactTagProbePath is the artifact probe every shipped Go binary passes
// before upload, push or promotion (ADR-181 D1).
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

// runExactProbe runs the shipped probe under POSIX sh, from dir, and returns
// its output and exit code. dir is a scratch directory: the probe calls
// `go version -m`, and a go.mod in its working directory would let the go
// command select another toolchain.
func runExactProbe(t *testing.T, dir string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	env := scriptEnv(t)
	for i, kv := range env {
		if strings.HasPrefix(kv, "HOME=") {
			env[i] = "HOME=" + exactGoHome(t)
		}
	}
	return runExactProbeEnv(t, dir, env, args...)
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
// Mutation seen red: the probe's `case $tags in *"$forbidden_tag"*)` arm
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
// Mutations seen red: `if ! info=$(go version -m ...)` made unconditional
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
		env := scriptEnv(t)
		for i, kv := range env {
			if strings.HasPrefix(kv, "PATH=") {
				env[i] = "PATH=" + bin + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
			}
		}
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
	plain, err := os.ReadFile(buildExactTarget(t, "plain", "", "", nil, "-tags", "iterion_exact"))
	if err != nil {
		t.Fatal(err)
	}
	magic := []byte("\xff Go buildinf:")
	if !bytes.Contains(plain, magic) {
		t.Fatalf("the built binary carries no %q marker — the blanking witness would prove nothing", magic)
	}
	blanked := filepath.Join(scratch, "blanked")
	if err := os.WriteFile(blanked, bytes.ReplaceAll(plain, magic, make([]byte, len(magic))), 0o755); err != nil {
		t.Fatal(err)
	}
	expectProbeRefusal(t, "a binary whose buildinfo cannot be read", blanked)

	expectProbeRefusal(t, "a directory is not a binary", scratch)
	expectProbeRefusal(t, "a missing path is not a binary", filepath.Join(scratch, "missing"))
	if _, _, code := runExactProbe(t, scratch); code != 2 {
		t.Fatalf("probe without a binary exited %d, want 2 (usage)", code)
	}
}

// Mach-O CPU types of the two slices a darwin universal binary carries.
const (
	machoCPUAMD64 = 0x01000007
	machoCPUARM64 = 0x0100000c
)

// writeFatMachO writes a universal Mach-O holding the given slices, laid out
// as lipo lays them: a big-endian fat header, one fat_arch per slice, each
// slice at a 2^14-aligned offset.
func writeFatMachO(t *testing.T, path string, slices ...struct {
	cpu  uint32
	path string
}) {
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

// TestExactTagProbeRefusesUniversalBinaries is why the darwin universal
// build is probed per slice before lipo: `go version -m` reads a fat Mach-O
// from its FIRST slice only, so a universal binary whose arm64 slice carries
// the tag reads as clean. The probe refuses every fat Mach-O instead.
//
// Mutation seen red: the probe's fat-magic `case` arm deleted — the fat
// binary with a tagged second slice passed.
func TestExactTagProbeRefusesUniversalBinaries(t *testing.T) {
	amd64 := buildExactTarget(t, "slice-amd64", "darwin", "amd64", nil)
	arm64 := buildExactTarget(t, "slice-arm64", "darwin", "arm64", nil, "-tags", "iterion_exact")
	fat := filepath.Join(t.TempDir(), "universal")
	writeFatMachO(t, fat, struct {
		cpu  uint32
		path string
	}{machoCPUAMD64, amd64}, struct {
		cpu  uint32
		path string
	}{machoCPUARM64, arm64})

	// The premise: go version -m reads the fat file, from its clean slice.
	info, err := exec.Command("go", "version", "-m", fat).CombinedOutput()
	if err != nil {
		t.Fatalf("go version -m on the fat file: %v\n%s — the witness needs a readable fat Mach-O", err, info)
	}
	if strings.Contains(string(info), "iterion_exact") {
		t.Fatalf("go version -m reads the tagged slice of a fat file:\n%s\nthe premise of the per-slice probe changed; revisit ADR-181 D1's darwin rule", info)
	}

	expectProbeRefusal(t, "a fat Mach-O whose second slice carries the tag", fat)
}

// TestExactTagProbeHooksLipo drives the --before-lipo form the darwin
// universal build installs as `lipo` on PATH: every input slice of a
// `lipo -create` is probed before the real lipo merges them, and a refused
// slice stops the merge.
//
// Mutations seen red: the hook's `exec "$real_lipo" "$@"` moved before the
// slice probes — the tagged slice was merged; the -replace refusal dropped —
// the real lipo ran the -replace.
func TestExactTagProbeHooksLipo(t *testing.T) {
	work := t.TempDir()
	cleanAMD64 := buildExactTarget(t, "a", "darwin", "amd64", nil)
	cleanARM64 := buildExactTarget(t, "b", "darwin", "arm64", nil)
	taggedARM64 := buildExactTarget(t, "c", "darwin", "arm64", nil, "-tags", "iterion_exact")
	for name, src := range map[string]string{"app-amd64": cleanAMD64, "app-arm64": cleanARM64, "tagged-arm64": taggedARM64} {
		body, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, name), body, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lipoLog := filepath.Join(t.TempDir(), "lipo.args")
	fakeLipo := filepath.Join(t.TempDir(), "lipo")
	if err := os.WriteFile(fakeLipo, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+lipoLog+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	slices := filepath.Join(t.TempDir(), "slices")
	hook := func(args ...string) (string, string, int) {
		t.Helper()
		_ = os.Remove(lipoLog)
		if err := os.WriteFile(slices, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		return runExactProbe(t, work, append([]string{"--before-lipo", fakeLipo, slices, "--"}, args...)...)
	}
	readOrEmpty := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(b)
	}

	t.Run("clean slices are probed, listed, then merged", func(t *testing.T) {
		args := []string{"-create", "-output", "app", "app-amd64", "-arch", "arm64", "app-arm64"}
		out, stderr, code := hook(args...)
		if code != 0 {
			t.Fatalf("hook refused clean slices (exit %d)\nstdout: %s\nstderr: %s", code, out, stderr)
		}
		if got, want := readOrEmpty(lipoLog), strings.Join(args, "\n")+"\n"; got != want {
			t.Fatalf("the real lipo got %q, want the unchanged arguments %q", got, want)
		}
		want := filepath.Join(work, "app-amd64") + "\n" + filepath.Join(work, "app-arm64") + "\n"
		if got := readOrEmpty(slices); got != want {
			t.Fatalf("slices file %q, want both probed slices %q", got, want)
		}
	})
	t.Run("a tagged slice stops the merge", func(t *testing.T) {
		out, stderr, code := hook("-create", "-output", "app", "app-amd64", "tagged-arm64")
		if code == 0 || !strings.Contains(stderr, "tagged-arm64") {
			t.Fatalf("hook passed a tagged slice (exit %d)\nstdout: %s\nstderr: %s", code, out, stderr)
		}
		if got := readOrEmpty(lipoLog); got != "" {
			t.Fatalf("the real lipo ran (%q) although a slice was refused", got)
		}
		if got := readOrEmpty(slices); got != "" {
			t.Fatalf("slices file %q lists slices of a refused merge", got)
		}
	})
	t.Run("an unknown lipo -create flag is refused", func(t *testing.T) {
		if _, stderr, code := hook("-create", "-segalign", "x86_64", "4000", "-output", "app", "app-amd64", "app-arm64"); code == 0 {
			t.Fatalf("hook accepted a -create whose inputs it cannot tell apart\nstderr: %s", stderr)
		}
		if got := readOrEmpty(lipoLog); got != "" {
			t.Fatalf("the real lipo ran (%q) on a refused invocation", got)
		}
	})
	t.Run("a create with no input is refused", func(t *testing.T) {
		if _, stderr, code := hook("-create", "-output", "app"); code == 0 {
			t.Fatalf("hook accepted a -create naming no slice\nstderr: %s", stderr)
		}
	})
	t.Run("a lipo -replace is refused", func(t *testing.T) {
		if _, stderr, code := hook("app-amd64", "-replace", "arm64", "tagged-arm64", "-output", "app2"); code == 0 || !strings.Contains(stderr, "-replace") {
			t.Fatalf("hook passed a -replace, which adds a slice it never probes (exit %d)\nstderr: %s", code, stderr)
		}
		if got := readOrEmpty(lipoLog); got != "" {
			t.Fatalf("the real lipo ran (%q) on a refused -replace", got)
		}
	})
	t.Run("any other lipo call passes through", func(t *testing.T) {
		if _, stderr, code := hook("-info", "app-amd64"); code != 0 {
			t.Fatalf("hook refused `lipo -info` (exit %d): %s", code, stderr)
		}
		if got := readOrEmpty(lipoLog); got != "-info\napp-amd64\n" {
			t.Fatalf("the real lipo got %q, want the unchanged -info call", got)
		}
	})
	t.Run("a malformed hook call is a usage error", func(t *testing.T) {
		if _, _, code := runExactProbe(t, work, "--before-lipo", fakeLipo, slices); code != 2 {
			t.Fatalf("--before-lipo without `--` exited %d, want 2", code)
		}
	})
}
