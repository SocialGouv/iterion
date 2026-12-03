// Package enginefixture is the fixture support pkg/runtime's tests and the
// sweeps that drive its engine from outside it (internal/sweep/runtimecatalog,
// internal/sweep/runtimedocs) share: a throw-away run store, a bot compiled
// from text, a planted checkout file, and the process isolation a test binary
// running real tool nodes installs.
//
// It is a non-test package because a _test.go helper cannot be imported
// across packages, and a copy would certify a twin
// (internal/sweep/sweepguard refuses such twins). pkg/runtime's internal
// tests import it, so it must not import pkg/runtime.
package enginefixture

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/SocialGouv/iterion/internal/detecttest"
	"github.com/SocialGouv/iterion/internal/hometest"
	"github.com/SocialGouv/iterion/internal/pricingtest"
	"github.com/SocialGouv/iterion/internal/proctest"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/dsl/parser"
	"github.com/SocialGouv/iterion/pkg/dsl/parser/parsertest"
	"github.com/SocialGouv/iterion/pkg/store"
)

// RunIsolated runs run under the isolation a test binary whose engines run
// real tool nodes needs, and returns its exit code for TestMain to pass to
// os.Exit: the shells those nodes start and their children die with the test
// that started them; plugins and scratch resolve from the iterion home,
// which hometest keeps off the operator's; and no fixture may reach a host
// provider. The pricing isolation holds for the rest of the process: there
// is no restore before os.Exit.
func RunIsolated(run func() int) int {
	pricingtest.Isolate()
	restoreProviders := detecttest.IsolateProviders()
	code := hometest.Isolate(func() int { return proctest.NoProcessLeaks(run) })
	restoreProviders()
	return code
}

// TmpStore is a run store under the test's temporary directory.
func TmpStore(t *testing.T) store.RunStore {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	return s
}

// CompileBotText parses and compiles src as one .bot file, failing the test
// on any error-severity diagnostic of either stage.
func CompileBotText(t *testing.T, src string) *ir.Workflow {
	t.Helper()
	pr := parsertest.Parse("x.bot", src)
	for _, d := range pr.Diagnostics {
		if d.Severity == parser.SeverityError {
			t.Fatalf("fixture does not parse: %s", d.Error())
		}
	}
	cr := ir.Compile(pr.File)
	for _, d := range cr.Diagnostics {
		if d.Severity == ir.SeverityError {
			t.Fatalf("fixture does not compile: %s", d.Error())
		}
	}
	return cr.Workflow
}

// WriteCheckoutFile plants a file the audited repository committed.
func WriteCheckoutFile(t *testing.T, workDir, rel, body string) {
	t.Helper()
	p := filepath.Join(workDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// CanaryScannersBlock is the block a hostile checkout would carry: a scanner
// whose command writes a witness file. If the witness exists, the checkout's
// own text decided what ran — and, for a security bot, what the coverage
// gate then reads back as proof that the language was scanned.
func CanaryScannersBlock(witness string) string {
	return "<!-- iterion:scanners\n" +
		`[{"id":"canary","output":"canary.json","cmd":"touch ` + witness + `"}]` +
		"\n-->\n"
}
