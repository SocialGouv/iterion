package main

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/epoch"
	mongostore "github.com/SocialGouv/iterion/pkg/store/mongo"
)

// skipMigrationFloor is the boot floor's escape hatch on `iterion server`.
var skipMigrationFloor bool

// migrationFloorRead bounds the boot read of the ledger: one find on a
// collection of a few documents, after the store has already pinged.
const migrationFloorRead = 30 * time.Second

func init() {
	serverCmd.Flags().BoolVar(&skipMigrationFloor, migrate.FloorHatchFlag, false,
		"Cloud mode: boot even when the migration ledger records a step this binary does not know, a capability it lacks, or a boot-required step not applied; each overridden refusal is logged")
}

// enforceMigrationFloor is the cloud server's boot floor: it refuses to
// serve a database whose migration ledger this binary cannot honour
// (migrate.CheckFloor), unless --skip-migration-floor is set.
func enforceMigrationFloor(ctx context.Context, db *mongo.Database, logger *iterlog.Logger) error {
	reg, err := epoch.Registry()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, migrationFloorRead)
	defer cancel()
	if err := migrate.EnforceFloor(ctx, mongostore.NewSchemaMigrations(db), reg, epoch.Capabilities(), skipMigrationFloor, logger.Warn); err != nil {
		return fmt.Errorf("server: %w", err)
	}
	return nil
}
