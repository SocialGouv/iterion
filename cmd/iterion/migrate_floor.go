package main

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/epoch"
)

// migrationFloorRead bounds the boot read of the ledger: one find on a
// collection of a few documents, after the store has already pinged.
const migrationFloorRead = 30 * time.Second

// migrationFloor is the boot floor of one cloud process that serves the
// database, with that process's escape hatch. The server and the runner
// pods each check it as soon as their Mongo store is open. By then the
// process has ensured its NATS streams and KV buckets (natsq.Connect) and
// the store's indexes (mongostore.New); the floor precedes the Mongo
// schema ensures beyond those indexes, the fleet registry join, the rollout
// epoch claim and, for a runner, the queue consumer bind. The runners are
// the main writers of run records.
type migrationFloor struct {
	process string
	skip    bool
}

var (
	serverMigrationFloor = &migrationFloor{process: "server"}
	runnerMigrationFloor = &migrationFloor{process: "runner"}
)

func init() {
	serverMigrationFloor.register(serverCmd)
	runnerMigrationFloor.register(runnerCmd)
}

// register adds the escape hatch, --skip-migration-floor, to cmd.
func (f *migrationFloor) register(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.skip, migrate.FloorHatchFlag, false,
		"Cloud mode: boot even when the migration ledger records a step this binary does not know, a capability it lacks, a state it does not know, or a boot-required step not applied; each overridden refusal is logged")
}

// enforce refuses to serve a store whose migration ledger this binary
// cannot honour (migrate.CheckFloor), unless the process's
// --skip-migration-floor is set; each refusal the hatch overrides is
// logged at error level, which no configured level filters out.
func (f *migrationFloor) enforce(ctx context.Context, ledger migrate.Ledger, logger *iterlog.Logger) error {
	reg, err := epoch.Registry()
	if err != nil {
		return fmt.Errorf("%s: %w", f.process, err)
	}
	ctx, cancel := context.WithTimeout(ctx, migrationFloorRead)
	defer cancel()
	if err := migrate.EnforceFloor(ctx, ledger, reg, epoch.Capabilities(), f.skip, logger.Error); err != nil {
		return fmt.Errorf("%s: %w", f.process, err)
	}
	return nil
}
