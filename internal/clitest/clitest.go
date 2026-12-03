// Package clitest is the test support pkg/cli's external tests and the
// author-corpus sweep (internal/sweep/authorcorpus) share: a buffered
// Printer, the validate and fmt entry points driven as the operator drives
// them, and the process isolation a test binary linking the CLI installs.
//
// It is a non-test package because a _test.go helper cannot be imported
// across packages, and a copy would certify a twin: the sweep would judge
// the corpus through a reading the CLI's own tests no longer use
// (internal/sweep/sweepguard refuses such twins). It imports pkg/cli, so
// only external tests (package cli_test) can import it; the cli-free
// fixtures pkg/cli's internal tests share live in internal/clifixture.
package clitest

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/SocialGouv/iterion/internal/detecttest"
	"github.com/SocialGouv/iterion/internal/gittest"
	"github.com/SocialGouv/iterion/internal/hometest"
	"github.com/SocialGouv/iterion/internal/pricingtest"
	"github.com/SocialGouv/iterion/internal/proctest"
	"github.com/SocialGouv/iterion/pkg/cli"
)

// RunIsolated runs m under the isolation a test binary linking the CLI
// needs, and returns its exit code for TestMain to pass to os.Exit.
//
// The binary links the CLI, its model specs and its pricing tier, so it runs
// with no host provider and the static pricing table. `iterion run` takes
// its workspace from the process cwd, so a run with `worktree: auto` (the IR
// default) registers its per-run worktree in that workspace's repository
// while the store holding it lives under the test's t.TempDir() and is
// deleted on return: the worktree guard fails the binary when the registry
// gained such an entry, and names the test that left it. The runs resolve
// their stores from the iterion home, which hometest keeps off the
// operator's, and no process a test started may outlive it.
//
// The pricing isolation holds for the rest of the process: there is no
// restore before os.Exit.
func RunIsolated(m *testing.M) int {
	pricingtest.Isolate()
	restoreProviders := detecttest.IsolateProviders()
	code := hometest.Isolate(func() int {
		return proctest.NoProcessLeaks(func() int { return gittest.NoWorktreeLeaks(m) })
	})
	restoreProviders()
	return code
}

// NewTestPrinter creates a Printer with a buffer for capturing output.
func NewTestPrinter(format cli.OutputFormat) (*cli.Printer, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return &cli.Printer{W: buf, Format: format}, buf
}

// RunFmtTwin runs one conversion as the operator runs it — the two remedies
// E056's hint names, and the canonical-form check that is not E056 — and
// returns its error and the report it printed.
func RunFmtTwin(t *testing.T, opts cli.FmtOptions) (string, error) {
	t.Helper()
	p, out := NewTestPrinter(cli.OutputJSON)
	opts.Printer = p
	_, err := cli.RunFmt(t.Context(), opts)
	return out.String(), err
}

// ValidateDocumentJSON runs validate in JSON mode on the document at path
// and decodes its result, failing when validate printed no result JSON.
func ValidateDocumentJSON(t *testing.T, path string, opts cli.ValidateOptions) (cli.ValidateResult, string, error) {
	t.Helper()
	p, buf := NewTestPrinter(cli.OutputJSON)
	err := cli.RunValidateWith(path, p, opts)
	var res cli.ValidateResult
	if jerr := json.Unmarshal(buf.Bytes(), &res); jerr != nil {
		t.Fatalf("validate printed no result JSON (%v): err=%v\n%s", jerr, err, buf.String())
	}
	return res, buf.String(), err
}

// HasDiagCode reports whether the result carries a diagnostic of code.
func HasDiagCode(res cli.ValidateResult, code string) bool {
	for _, d := range res.Diagnostics {
		if d.Code == code {
			return true
		}
	}
	return false
}
