package ciguard

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// exactImageProbeCommand returns the command the exact-tag-probe stage of
// the root Dockerfile runs, with its mount dropped and its image root, the
// mount target /image, replaced by root.
func exactImageProbeCommand(t *testing.T, root string) string {
	t.Helper()
	// The block is read as the file holds it, not checked against the pin:
	// TestNoReleaseShipsUnprobed holds the pin, this test what the command
	// does.
	text := string(mustRead(t, "../../Dockerfile"))
	i := strings.LastIndex(text, exactImageProbeMarker)
	if i < 0 {
		t.Fatalf("the Dockerfile holds no exact-tag-probe block")
	}
	block := text[i:]
	if m := exactProbeMount.FindStringSubmatch(block); m == nil || m[1] != "runtime" {
		t.Fatalf("the Dockerfile's probe does not read stage runtime, the server image:\n%s", block)
	}
	m := regexp.MustCompile(`(?s)\nRUN --mount=type=bind,from=[^,]+,target=/image \\\n(.*?)\n\n`).FindStringSubmatch(block)
	if m == nil {
		t.Fatalf("no RUN in the Dockerfile's probe block:\n%s", block)
	}
	command := strings.Join(exactCode(m[1]), "\n")
	if n := strings.Count(command, " /image "); n != 1 {
		t.Fatalf("the probe command names the image root %d times, want once: %s", n, command)
	}
	return strings.Replace(command, " /image ", " "+root+" ", 1)
}

// runExactImageProbe runs the image probe's command over root, from a
// scratch working directory, and returns its report, stderr and exit code.
func runExactImageProbe(t *testing.T, root string) (report, stderr string, code int) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("sh", "-c", exactImageProbeCommand(t, root))
	cmd.Dir = dir
	env, _ := exactProbeEnv(t)
	cmd.Env = env
	var errb strings.Builder
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run the image probe: %v\nstderr: %s", err, errb.String())
		}
		code = exit.ExitCode()
	}
	b, err := os.ReadFile(filepath.Join(dir, "report"))
	if err != nil {
		t.Fatalf("the image probe wrote no report: %v\nstderr: %s", err, errb.String())
	}
	return string(b), errb.String(), code
}

// TestExactImageProbeReadsEveryGoBinaryOfTheImage runs the command the
// exact-tag-probe stage of every image Dockerfile runs (the block
// TestNoReleaseShipsUnprobed pins) over fixture image trees: it reads every
// Go binary of the image, wherever it lies and however it came in, and
// fails the build on the tag. Native code and scripts are no Go binary and
// pass, as the node, capsule and CLI shims of the server image do.
//
// Mutation seen red: the block's `bad = 1` replaced by `bad = 0` in the root
// Dockerfile — every image holding a tagged Go binary passed (this test;
// TestNoReleaseShipsUnprobed refuses the altered block apart).
func TestExactImageProbeReadsEveryGoBinaryOfTheImage(t *testing.T) {
	clean := exactRead(t, buildExactTarget(t, "iterion", "linux", "amd64", nil, "-trimpath", "-ldflags=-s -w"))
	tagged := exactRead(t, buildExactTarget(t, "tool", "linux", "amd64", nil, "-tags", "iterion_exact"))
	foreignPath := filepath.Join(t.TempDir(), "node")
	exactForeignELF(t, foreignPath)
	foreign := exactRead(t, foreignPath)

	image := func(t *testing.T, extra map[string][]byte) string {
		t.Helper()
		root := t.TempDir()
		files := map[string][]byte{
			"usr/local/bin/iterion":                         clean,
			"usr/local/libexec/iterion-execenv-guest":       clean,
			"usr/local/libexec/iterion-execenv-capsule":     foreign,
			"usr/local/bin/node":                            foreign,
			"opt/iterion/llm-clis/node_modules/.bin/claude": []byte("#!/usr/bin/env node\n"),
			"opt/iterion/bots/review-pr/main.bot":           []byte("bot review_pr {}\n"),
		}
		for rel, body := range extra {
			files[rel] = body
		}
		for rel, body := range files {
			if err := os.MkdirAll(filepath.Join(root, filepath.Dir(rel)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, rel), body, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}

	t.Run("the server image's Go binaries pass and are reported", func(t *testing.T) {
		root := image(t, nil)
		report, stderr, code := runExactImageProbe(t, root)
		if code != 0 {
			t.Fatalf("the image probe refused an image with no tagged binary (exit %d)\nstderr: %s\nreport: %s", code, stderr, report)
		}
		for _, bin := range []string{"usr/local/bin/iterion", "usr/local/libexec/iterion-execenv-guest"} {
			if !strings.Contains(report, root+"/"+bin+": go") {
				t.Fatalf("the report does not list %s:\n%s", bin, report)
			}
		}
		if strings.Contains(report, "node") || strings.Contains(report, "capsule") {
			t.Fatalf("the report lists native code as a Go binary:\n%s", report)
		}
	})
	t.Run("a tagged Go binary anywhere in the image fails the build", func(t *testing.T) {
		for _, rel := range []string{"usr/local/bin/iterion", "usr/lib/x86_64-linux-gnu/helper/tool", "opt/iterion/llm-clis/node_modules/pkg/bin/tool"} {
			root := image(t, map[string][]byte{rel: tagged})
			_, stderr, code := runExactImageProbe(t, root)
			if code == 0 || !strings.Contains(stderr, root+"/"+rel) || !strings.Contains(stderr, "iterion_exact") {
				t.Fatalf("an image with a tagged Go binary at %s passed the probe (exit %d)\nstderr: %s", rel, code, stderr)
			}
		}
	})
	t.Run("a tagged Go binary without its executable bit is read too", func(t *testing.T) {
		root := image(t, map[string][]byte{"usr/share/iterion/tool": tagged})
		if err := os.Chmod(filepath.Join(root, "usr/share/iterion/tool"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, stderr, code := runExactImageProbe(t, root); code == 0 {
			t.Fatalf("a tagged Go binary without the executable bit passed the image probe\nstderr: %s", stderr)
		}
	})
}
