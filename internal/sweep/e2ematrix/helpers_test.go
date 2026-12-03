package e2ematrix

import (
	"os"
	"testing"

	"github.com/SocialGouv/iterion/internal/catalogtest"
	"github.com/SocialGouv/iterion/internal/pricingtest"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
)

// The contract slice runs read-only git in the checkout. The operator's
// global and system git config must not reach it: an alias, a pager or an
// fsmonitor configured there changes what git does and answers. The shared
// catalog helpers link the model resolver, and with it the live pricing
// tiers: the binary runs on the static pricing table.
func TestMain(m *testing.M) {
	pricingtest.Isolate() // for the rest of the process: no restore before os.Exit
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	os.Exit(m.Run())
}

// toolCommand compiles the bot at path and returns the command of its tool
// node named node.
func toolCommand(t *testing.T, path, node string) string {
	t.Helper()
	pr := catalogtest.ParseBotUnit(path)
	if pr.File == nil {
		t.Fatalf("parse of %s produced no File", path)
	}
	cr := ir.Compile(pr.File)
	if cr.Workflow == nil {
		t.Fatalf("compile of %s produced no Workflow", path)
	}
	raw, ok := cr.Workflow.Nodes[node]
	if !ok {
		t.Fatalf("no %s node in %s", node, path)
	}
	tn, ok := raw.(*ir.ToolNode)
	if !ok {
		t.Fatalf("%s is %T, want *ir.ToolNode", node, raw)
	}
	return tn.Command
}
