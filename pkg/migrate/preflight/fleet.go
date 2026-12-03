package preflight

import (
	"context"
	"fmt"

	"github.com/SocialGouv/iterion/pkg/migrate"
)

// fleetRegistry names the fleet registry: the servers and runners
// registered on the queue, which must be empty while --apply changes a
// record. The registry is a key-value bucket of the queue, not a record of
// the store, so neither read-only handle reaches it: the item says so and
// names the read, and counts once the Source carries a queue handle.
type fleetRegistry struct{}

func (fleetRegistry) ID() string   { return "fleet-registry" }
func (fleetRegistry) Version() int { return 1 }
func (fleetRegistry) Summary() string {
	return "servers and runners registered on the queue (the nodes): none while --apply changes a record"
}

func (fleetRegistry) Census(_ context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	switch src.Backend {
	case migrate.BackendFS:
		return notApplicable("a filesystem store has no fleet: local mode registers no server or runner on a queue"), nil
	case migrate.BackendMongo:
		return notApplicable("the fleet registry is a key-value bucket of the NATS queue, which the census's read-only database handle does not reach: list it with `" + FleetReadCommand + "`"), nil
	}
	return migrate.ItemCensus{}, fmt.Errorf("unknown store backend %q", src.Backend)
}
