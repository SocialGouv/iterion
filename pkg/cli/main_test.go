package cli_test

import (
	"os"
	"testing"

	"github.com/SocialGouv/iterion/internal/clitest"
	"github.com/SocialGouv/iterion/internal/detecttest"
	"github.com/SocialGouv/iterion/internal/pricingtest"
)

// `iterion run` takes its workspace from the process cwd. Under `go test`
// the engine refuses a cwd inside iterion's own checkout (#2781), which
// leaves the workspaces a test named — a `t.Chdir` fixture, a `WithWorkDir`
// — reaching a repository. clitest.RunIsolated fails the package when the
// worktree registry those tests run in gained an entry, keeps the iterion
// home off the operator's and no host provider in reach; the pricing tiers
// are stubbed first, for the rest of the process: no restore before
// os.Exit.
func TestMain(m *testing.M) {
	pricingtest.Isolate()
	os.Exit(clitest.RunIsolated(m))
}

// The provider isolation TestMain installs, witnessed: a fixture whose answer
// falls to the last-resort extraction must not reach a host provider.
func TestThisPackageDetectsNoProvider(t *testing.T) { detecttest.RequireNoProvider(t) }
