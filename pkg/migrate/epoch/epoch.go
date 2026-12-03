// Package epoch is the persistence epoch this binary carries: the ordered
// steps `iterion migrate epoch` runs and the boot floor checks, the census
// items its --census reports, and the capabilities the binary compiles in.
//
// It lives apart from pkg/migrate so a step implemented in its own
// package can import the migrate seam while this list imports the step.
// The step list is empty in v7.x: the runner ships dormant, and the floor
// is a no-op on every deployment whose ledger is empty or missing. The
// census items are the v8 cut's preflight (pkg/migrate/preflight): they
// read and record nothing, so they leave the floor dormant.
package epoch

import (
	"fmt"

	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/preflight"
)

// steps returns the epoch's steps in apply order. A step joins by being
// appended here; its id never changes once shipped.
func steps() []migrate.Step {
	return nil
}

// censusItems returns the census items --census reports, in report order.
func censusItems() []migrate.CensusItem {
	return preflight.Items()
}

// capabilities returns the capabilities this binary compiles in.
func capabilities() []string {
	return nil
}

// Registry returns the epoch's validated registry: its steps and its
// census items.
func Registry() (*migrate.Registry, error) {
	reg, err := migrate.NewRegistry(steps()...)
	if err != nil {
		return nil, fmt.Errorf("epoch: %w", err)
	}
	reg, err = reg.WithCensusItems(censusItems()...)
	if err != nil {
		return nil, fmt.Errorf("epoch: %w", err)
	}
	return reg, nil
}

// Capabilities returns the capabilities this binary compiles in.
func Capabilities() migrate.Capabilities {
	return migrate.NewCapabilities(capabilities()...)
}
