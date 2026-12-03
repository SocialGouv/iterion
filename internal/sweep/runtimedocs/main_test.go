package runtimedocs

import (
	"os"
	"testing"

	"github.com/SocialGouv/iterion/internal/enginefixture"
	"github.com/SocialGouv/iterion/internal/pricingtest"
)

// This package imports pkg/runtime, whose engines run real tool nodes: shells
// must die with the test that started them, plugins and scratch resolve from
// the iterion home, which hometest keeps off the operator's; and no fixture
// may reach a host provider nor a live pricing tier (stubbed for the rest of
// the process: no restore before os.Exit). This is pkg/runtime's
// TestMain without its throw-away-workdir ledger, which is state internal to
// that package.
func TestMain(m *testing.M) {
	pricingtest.Isolate()
	os.Exit(enginefixture.RunIsolated(m.Run))
}
