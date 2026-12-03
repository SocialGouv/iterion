// Package clifixture holds the cli-free fixtures pkg/cli's tests — internal
// and external — and the author-corpus sweep (internal/sweep/authorcorpus)
// share: a minimal author document and the file plumbing that plants one.
//
// It must not import pkg/cli: pkg/cli's internal tests (package cli) import
// it, and a package they import cannot import them back. The fixtures that
// need the CLI live in internal/clitest. It is a non-test package because a
// _test.go helper cannot be imported across packages, and a copy would
// certify a twin (internal/sweep/sweepguard refuses such twins).
package clifixture

import (
	"os"
	"path/filepath"
	"testing"
)

// WriteBot writes body at rel, creating its directory, and returns rel.
func WriteBot(t *testing.T, rel, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rel, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return rel
}

// MustReadFile is path's bytes, or a failure.
func MustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// HelloDocWith is a document of one agent whose prompt is declared, with
// extra lines under its workflow.
func HelloDocWith(workflowLines string) string {
	return "dsl: 2\nprompts:\n  ask: Say hello.\nnodes:\n  - agent: hello\n    model: m\n    system: ask\nworkflow:\n  name: hello\n  entry: hello\n" + workflowLines + "  edges:\n    - hello -> done\n"
}
