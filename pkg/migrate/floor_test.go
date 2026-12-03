package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/epoch"
	"github.com/SocialGouv/iterion/pkg/migrate/migratetest"
)

func record(t *testing.T, l migrate.Ledger, e migrate.Entry) {
	t.Helper()
	if _, err := l.Swap(context.Background(), migrate.Entry{}, e); err != nil {
		t.Fatalf("record %s: %v", e.StepID, err)
	}
}

func floorReg(t *testing.T, steps ...migrate.Step) *migrate.Registry {
	t.Helper()
	reg, err := migrate.NewRegistry(steps...)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// The v7.x binary: the epoch registry is empty, and the floor must pass on
// every deployment that never ran a migration.
func TestTheDormantEpochPassesAnEmptyOrMissingLedger(t *testing.T) {
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatalf("the epoch registry does not build: %v", err)
	}
	if n := len(reg.Steps()); n != 0 {
		t.Fatalf("the epoch registers %d steps; v7.x ships the runner dormant", n)
	}
	if n := len(epoch.Capabilities()); n != 0 {
		t.Fatalf("the binary compiles in %d migration capabilities, want none in v7.x", n)
	}
	l := migrate.NewFSLedger(t.TempDir())
	if err := migrate.EnforceFloor(context.Background(), l, reg, epoch.Capabilities(), false, nil); err != nil {
		t.Fatalf("a missing ledger refused the dormant epoch: %v", err)
	}
	if _, err := os.Stat(l.Path()); !os.IsNotExist(err) {
		t.Fatalf("the floor created the ledger file (stat err %v); a boot check writes nothing", err)
	}
	if err := os.WriteFile(l.Path(), []byte(`{"format": 1, "entries": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := migrate.EnforceFloor(context.Background(), l, reg, epoch.Capabilities(), false, nil); err != nil {
		t.Fatalf("an empty ledger refused the dormant epoch: %v", err)
	}
}

func TestTheFloorRefusesWhatThisBinaryCannotServe(t *testing.T) {
	known := &migratetest.RecordsStep{StepID: "known"}
	capped := &migratetest.RecordsStep{StepID: "capped", Caps: []string{"cap-x"}}
	boot := &migratetest.RecordsStep{StepID: "boot-step", Boot: true}
	applied := func(id string, caps ...string) migrate.Entry {
		return migrate.Entry{StepID: id, State: migrate.StateApplied,
			Census: &migrate.CensusRecord{Fingerprint: "fp"},
			Apply:  &migrate.ApplyRecord{Fingerprint: "fp", Capabilities: caps}}
	}
	// recensused is an applied step a census found records to change again
	// in: the state moves to censused and the apply record stays.
	recensused := func(id string, caps ...string) migrate.Entry {
		e := applied(id, caps...)
		e.State = migrate.StateCensused
		return e
	}
	cases := []struct {
		name    string
		reg     []migrate.Step
		caps    migrate.Capabilities
		entries []migrate.Entry
		refuse  []string
		// recorded is how the refusal names the refused step's ledger
		// entry; empty when the refusal names none.
		recorded string
	}{
		{name: "an unknown applied step", entries: []migrate.Entry{applied("from-a-newer-binary")}, refuse: []string{"from-a-newer-binary"}, recorded: "applied"},
		{name: "an unknown applying step", entries: []migrate.Entry{{StepID: "half-done", State: migrate.StateApplying, Apply: &migrate.ApplyRecord{}}}, refuse: []string{"half-done"}, recorded: "applying"},
		{name: "an unknown censused step passes", entries: []migrate.Entry{{StepID: "rehearsal", State: migrate.StateCensused, Census: &migrate.CensusRecord{Fingerprint: "fp"}}}},
		{name: "an unknown step censused after an apply", entries: []migrate.Entry{recensused("from-a-newer-binary")}, refuse: []string{"from-a-newer-binary"}, recorded: "censused after an apply"},
		{name: "a known step censused after an apply passes", reg: []migrate.Step{known}, entries: []migrate.Entry{recensused("known")}},
		{name: "a step censused after an apply under a capability not compiled in", reg: []migrate.Step{capped}, entries: []migrate.Entry{recensused("capped", "cap-x")}, refuse: []string{"capped"}, recorded: "censused after an apply"},
		{name: "a known applied step passes", reg: []migrate.Step{known}, entries: []migrate.Entry{applied("known")}},
		{name: "an applied step under a capability not compiled in", reg: []migrate.Step{capped}, entries: []migrate.Entry{applied("capped", "cap-x")}, refuse: []string{"capped"}, recorded: "applied"},
		{name: "an applied step under a compiled capability passes", reg: []migrate.Step{capped}, caps: migrate.NewCapabilities("cap-x"), entries: []migrate.Entry{applied("capped", "cap-x")}},
		{name: "a boot step never recorded", reg: []migrate.Step{boot}, refuse: []string{"boot-step"}},
		{name: "a boot step only censused", reg: []migrate.Step{boot}, entries: []migrate.Entry{{StepID: "boot-step", State: migrate.StateCensused, Census: &migrate.CensusRecord{Fingerprint: "fp"}}}, refuse: []string{"boot-step"}, recorded: "censused"},
		{name: "a boot step applied passes", reg: []migrate.Step{boot}, entries: []migrate.Entry{applied("boot-step")}},
		{name: "a boot step censused after an apply", reg: []migrate.Step{boot}, entries: []migrate.Entry{recensused("boot-step")}, refuse: []string{"boot-step"}, recorded: "censused after an apply"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := migrate.NewFSLedger(t.TempDir())
			for _, e := range tc.entries {
				record(t, l, e)
			}
			caps := tc.caps
			if caps == nil {
				caps = migrate.NewCapabilities()
			}
			violations, err := migrate.CheckFloor(context.Background(), l, floorReg(t, tc.reg...), caps)
			if err != nil {
				t.Fatalf("CheckFloor: %v", err)
			}
			var got []string
			for _, v := range violations {
				got = append(got, v.StepID)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.refuse) {
				t.Fatalf("floor refused %v (%v), want %v", got, violations, tc.refuse)
			}
			// A refusal of a recorded entry names it as `migrate epoch`
			// reports it: a census that kept an apply record reads as a
			// migrated store, not a rehearsal.
			for _, v := range violations {
				if label, named := recordedAs(v.Reason); named != (tc.recorded != "") || label != tc.recorded {
					t.Fatalf("the refusal %q names the entry as recorded %q (named %v), want %q", v, label, named, tc.recorded)
				}
			}
			err = migrate.EnforceFloor(context.Background(), l, floorReg(t, tc.reg...), caps, false, nil)
			if len(tc.refuse) == 0 {
				if err != nil {
					t.Fatalf("EnforceFloor refused a ledger CheckFloor passes: %v", err)
				}
				return
			}
			var fe *migrate.FloorError
			if !errors.As(err, &fe) || !errors.Is(err, migrate.ErrFloor) || !strings.Contains(err.Error(), "--"+migrate.FloorHatchFlag) {
				t.Fatalf("EnforceFloor = %v, want a FloorError naming --%s", err, migrate.FloorHatchFlag)
			}
		})
	}
}

// recordedAs returns the words a floor refusal names the ledger entry by:
// what follows "the ledger records it " up to the refusal's next clause.
func recordedAs(reason string) (string, bool) {
	_, rest, ok := strings.Cut(reason, "the ledger records it ")
	if !ok {
		return "", false
	}
	for _, clause := range []string{" and this binary does not know", " under capabilities"} {
		if label, _, cut := strings.Cut(rest, clause); cut {
			return label, true
		}
	}
	return rest, true
}

func TestAnEntryIsRecordedAsTheFloorReadsIt(t *testing.T) {
	cases := []struct {
		state migrate.State
		apply *migrate.ApplyRecord
		want  string
	}{
		{migrate.StateCensused, nil, "censused"},
		{migrate.StateCensused, &migrate.ApplyRecord{}, "censused after an apply"},
		{migrate.StateApplying, nil, "applying"},
		{migrate.StateApplying, &migrate.ApplyRecord{}, "applying"},
		{migrate.StateApplied, nil, "applied"},
		{migrate.StateApplied, &migrate.ApplyRecord{}, "applied"},
	}
	for _, tc := range cases {
		e := migrate.Entry{StepID: "s", State: tc.state, Apply: tc.apply}
		if got := e.Recorded(); got != tc.want {
			t.Errorf("an entry %s with apply record %v is recorded %q, want %q", tc.state, tc.apply != nil, got, tc.want)
		}
	}
}

// A state written by a binary that knows more than this one is refused:
// this binary cannot tell whether the records moved.
func TestTheFloorRefusesAnUnknownState(t *testing.T) {
	root := t.TempDir()
	content := `{"format": 1, "entries": [{"step_id": "s1", "state": "rolled-back", "revision": 1}]}`
	if err := os.WriteFile(filepath.Join(root, migrate.FSLedgerFile), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	violations, err := migrate.CheckFloor(context.Background(), migrate.NewFSLedger(root), floorReg(t), migrate.NewCapabilities())
	if err != nil || len(violations) != 1 || violations[0].StepID != "s1" {
		t.Fatalf("CheckFloor = %v, %v; want one violation on s1", violations, err)
	}
}

// The escape hatch boots past every refusal and reports each one; without
// it the same ledgers refuse.
func TestTheFloorHatchBootsAndReportsWhatItOverrode(t *testing.T) {
	ctx := context.Background()
	reg := floorReg(t)

	l := migrate.NewFSLedger(t.TempDir())
	record(t, l, migrate.Entry{StepID: "from-a-newer-binary", State: migrate.StateApplied, Apply: &migrate.ApplyRecord{}})
	var warned []string
	warn := func(format string, args ...any) { warned = append(warned, fmt.Sprintf(format, args...)) }
	if err := migrate.EnforceFloor(ctx, l, reg, migrate.NewCapabilities(), true, warn); err != nil {
		t.Fatalf("the hatch did not boot: %v", err)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "from-a-newer-binary") || !strings.Contains(warned[0], migrate.FloorHatchFlag) {
		t.Fatalf("the hatch reported %q, want the overridden step and the hatch name", warned)
	}

	broken := migrate.NewFSLedger(t.TempDir())
	if err := os.WriteFile(broken.Path(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := migrate.EnforceFloor(ctx, broken, reg, migrate.NewCapabilities(), false, nil)
	if !errors.Is(err, migrate.ErrFloor) || !strings.Contains(err.Error(), migrate.FloorHatchFlag) {
		t.Fatalf("an unreadable ledger: err = %v, want a floor refusal naming the hatch", err)
	}
	if n := strings.Count(err.Error(), migrate.ErrFloor.Error()); n != 1 {
		t.Fatalf("an unreadable ledger: %q names %q %d times, want once", err, migrate.ErrFloor, n)
	}
	warned = nil
	if err := migrate.EnforceFloor(ctx, broken, reg, migrate.NewCapabilities(), true, warn); err != nil {
		t.Fatalf("the hatch did not boot past an unreadable ledger: %v", err)
	}
	if len(warned) != 1 {
		t.Fatalf("the hatch reported %q for an unreadable ledger, want one warning", warned)
	}
	if err := migrate.EnforceFloor(ctx, l, reg, migrate.NewCapabilities(), true, nil); err == nil {
		t.Fatal("the hatch booted with nowhere to report what it overrode")
	}
}
