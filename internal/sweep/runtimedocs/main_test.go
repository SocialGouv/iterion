package runtimedocs

import (
	"os"
	"testing"

	"github.com/SocialGouv/iterion/internal/enginefixture"
)

// This package imports pkg/runtime, whose engines run real tool nodes: shells
// must die with the test that started them, plugins and scratch resolve from
// the iterion home, which hometest keeps off the operator's; and no fixture
// may reach a host provider. This is pkg/runtime's TestMain without its
// throw-away-workdir ledger, which is state internal to that package.
func TestMain(m *testing.M) { os.Exit(enginefixture.RunIsolated(m.Run)) }
