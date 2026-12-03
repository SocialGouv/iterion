package authorcorpus

import (
	"os"
	"testing"

	"github.com/SocialGouv/iterion/internal/clitest"
	"github.com/SocialGouv/iterion/internal/pricingtest"
)

// TestMain installs the isolation pkg/cli's own TestMain installs: this test
// binary links the CLI, its model specs and its pricing tier, so it runs
// on the static pricing table (for the rest of the process: no restore
// before os.Exit), with no host provider, the iterion home off
// the operator's, and the guards against leaked processes and leaked
// worktrees.
func TestMain(m *testing.M) {
	pricingtest.Isolate()
	os.Exit(clitest.RunIsolated(m))
}
