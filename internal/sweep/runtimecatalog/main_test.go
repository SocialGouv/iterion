package runtimecatalog

import (
	"os"
	"testing"

	"github.com/SocialGouv/iterion/internal/enginefixture"
)

// The engines here run real tool nodes, whose shells and their children must
// die with the test that started them; they resolve plugins and scratch from
// the iterion home, which hometest keeps off the operator's; and no fixture
// may reach a host provider. This is pkg/runtime's TestMain without its
// throw-away-workdir ledger, which is state internal to that package.
func TestMain(m *testing.M) { os.Exit(enginefixture.RunIsolated(m.Run)) }
