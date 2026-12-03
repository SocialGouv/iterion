package migrate_test

import (
	"os"
	"testing"

	"github.com/SocialGouv/iterion/internal/pricingtest"
)

// The test binary links a live model-pricing tier through the census items
// epoch registers: isolate it from the host's cache and the network (#3257).
func TestMain(m *testing.M) { os.Exit(pricingtest.Run(m.Run)) }
