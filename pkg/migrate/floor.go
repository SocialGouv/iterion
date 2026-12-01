package migrate

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// FloorHatchFlag is the boot floor's escape hatch: the flag of each
// process that checks the floor (the server, a runner) that boots it past
// a refusal and logs every refusal it overrode.
const FloorHatchFlag = "skip-migration-floor"

// ErrFloor marks a boot refused by the migration floor, and a floor that
// cannot decide (an unreadable ledger).
var ErrFloor = errors.New("migrate: boot floor")

// FloorViolation is one reason the floor refuses a boot.
type FloorViolation struct {
	StepID string `json:"step_id"`
	Reason string `json:"reason"`
}

func (v FloorViolation) String() string { return v.StepID + ": " + v.Reason }

// FloorError is the floor's refusal.
type FloorError struct {
	Violations []FloorViolation
}

func (e *FloorError) Error() string {
	lines := make([]string, len(e.Violations))
	for i, v := range e.Violations {
		lines[i] = v.String()
	}
	return fmt.Sprintf("the migration ledger refuses this binary (%s); to boot anyway, pass --%s",
		strings.Join(lines, "; "), FloorHatchFlag)
}

// Is makes errors.Is(err, ErrFloor) hold.
func (e *FloorError) Is(target error) bool { return target == ErrFloor }

// CheckFloor reads the ledger and returns why this binary must not serve
// the store:
//
//   - a step applying or applied, or censused after an apply, that the
//     registry does not know — a newer binary migrated the store;
//   - such a step applied under a capability this binary does not
//     compile in;
//   - an entry in a state this binary does not know;
//   - a registered step that requires the boot floor and is not applied.
//
// A censused entry with no apply record passes: a census writes no record
// of the store, and a newer binary's census taken while this one serves
// is the rehearsal the floor must not break. A census of an applied step
// that finds records to change again moves it to censused and keeps its
// apply record: the store was migrated, so the floor still refuses what
// it refused before that census, and a Boot step until its next apply.
// An empty ledger, a missing file and a missing collection read as no
// entries and pass.
//
// Its errors wrap ErrFloor.
func CheckFloor(ctx context.Context, ledger Ledger, reg *Registry, caps Capabilities) ([]FloorViolation, error) {
	if ledger == nil || reg == nil {
		return nil, fmt.Errorf("%w: ledger and registry are required", ErrFloor)
	}
	entries, err := ledger.Entries(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: read the ledger: %w", ErrFloor, err)
	}
	var out []FloorViolation
	byID := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byID[e.StepID] = e
		recorded := string(e.State)
		switch e.State {
		case StateCensused:
			if e.Apply == nil {
				continue
			}
			recorded = "censused after an apply"
		case StateApplying, StateApplied:
		default:
			out = append(out, FloorViolation{e.StepID, fmt.Sprintf("the ledger records state %q, which this binary does not know", e.State)})
			continue
		}
		if _, known := reg.Lookup(e.StepID); !known {
			out = append(out, FloorViolation{e.StepID, fmt.Sprintf("the ledger records it %s and this binary does not know the step: a newer binary migrated this store", recorded)})
			continue
		}
		if e.Apply != nil {
			if missing := caps.Missing(e.Apply.Capabilities); len(missing) > 0 {
				out = append(out, FloorViolation{e.StepID, fmt.Sprintf("the ledger records it %s under capabilities this binary does not compile in: %s", recorded, strings.Join(missing, ", "))})
			}
		}
	}
	for _, s := range reg.Steps() {
		if !s.Requirements().Boot {
			continue
		}
		e, ok := byID[s.ID()]
		switch {
		case !ok:
			out = append(out, FloorViolation{s.ID(), "boot requires it applied and the ledger has no entry: run iterion migrate epoch --census, then --apply"})
		case e.State != StateApplied:
			out = append(out, FloorViolation{s.ID(), fmt.Sprintf("boot requires it applied and the ledger records it %s", e.State)})
		}
	}
	return out, nil
}

// EnforceFloor turns CheckFloor into a boot decision. skip is the escape
// hatch: every refusal, and a ledger that cannot be read, is reported
// through warn and the boot proceeds.
func EnforceFloor(ctx context.Context, ledger Ledger, reg *Registry, caps Capabilities, skip bool, warn func(format string, args ...any)) error {
	if skip && warn == nil {
		return errors.New("migrate: boot floor: the escape hatch needs a sink to report what it overrides")
	}
	violations, err := CheckFloor(ctx, ledger, reg, caps)
	if err != nil {
		if skip {
			warn("migration floor skipped (--%s): %v", FloorHatchFlag, err)
			return nil
		}
		return fmt.Errorf("%w; to boot anyway, pass --%s", err, FloorHatchFlag)
	}
	if len(violations) == 0 {
		return nil
	}
	if skip {
		for _, v := range violations {
			warn("migration floor skipped (--%s): %s", FloorHatchFlag, v)
		}
		return nil
	}
	return &FloorError{Violations: violations}
}
