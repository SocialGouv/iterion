package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/migrate"
)

// appliedByANewerBinary records, in l, a step applied by a binary that
// knows a step this one does not: the v7.x epoch registers none.
func appliedByANewerBinary(t *testing.T, l migrate.Ledger) {
	t.Helper()
	e := migrate.Entry{StepID: "from-a-newer-binary", State: migrate.StateApplied,
		Census: &migrate.CensusRecord{Fingerprint: "fp"},
		Apply:  &migrate.ApplyRecord{Fingerprint: "fp"}}
	if _, err := l.Swap(context.Background(), migrate.Entry{}, e); err != nil {
		t.Fatalf("record %s: %v", e.StepID, err)
	}
}

// setHatch sets the --skip-migration-floor flag of cmd as its command line
// would, and restores the default when the test ends.
func setHatch(t *testing.T, cmd *cobra.Command, value string) {
	t.Helper()
	f := cmd.Flags().Lookup(migrate.FloorHatchFlag)
	if f == nil {
		t.Fatalf("%s has no --%s flag", cmd.Name(), migrate.FloorHatchFlag)
	}
	t.Cleanup(func() {
		if err := f.Value.Set(f.DefValue); err != nil {
			t.Errorf("reset --%s of %s: %v", f.Name, cmd.Name(), err)
		}
		f.Changed = false
	})
	if err := cmd.Flags().Set(migrate.FloorHatchFlag, value); err != nil {
		t.Fatalf("set --%s on %s: %v", migrate.FloorHatchFlag, cmd.Name(), err)
	}
}

// A runner boots on a database that never ran a migration — no ledger, or
// an empty one — and writes nothing while checking.
func TestRunnerFloorBootsOnAnEmptyOrMissingLedger(t *testing.T) {
	ctx := context.Background()
	l := migrate.NewFSLedger(t.TempDir())
	if err := runnerMigrationFloor.enforce(ctx, l, iterlog.Nop()); err != nil {
		t.Fatalf("a missing ledger refused the runner: %v", err)
	}
	if _, err := os.Stat(l.Path()); !os.IsNotExist(err) {
		t.Fatalf("the runner's floor created the ledger (stat err %v); a boot check writes nothing", err)
	}
	if err := os.WriteFile(l.Path(), []byte(`{"format": 1, "entries": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runnerMigrationFloor.enforce(ctx, l, iterlog.Nop()); err != nil {
		t.Fatalf("an empty ledger refused the runner: %v", err)
	}
}

// Each process refuses a ledger a newer binary migrated, names its hatch,
// and boots past it only when its own --skip-migration-floor is set,
// logging what it overrode even at ITERION_LOG_LEVEL=error. The two hatches
// are different flags: setting one leaves the other process's floor closed.
func TestFloorRefusesAnUnknownAppliedStepUnlessTheProcessHatchIsSet(t *testing.T) {
	cases := []struct {
		name         string
		floor, other *migrationFloor
		cmd          *cobra.Command
	}{
		{name: "runner", floor: runnerMigrationFloor, other: serverMigrationFloor, cmd: runnerCmd},
		{name: "server", floor: serverMigrationFloor, other: runnerMigrationFloor, cmd: serverCmd},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			l := migrate.NewFSLedger(t.TempDir())
			appliedByANewerBinary(t, l)

			err := tc.floor.enforce(ctx, l, iterlog.Nop())
			var fe *migrate.FloorError
			if !errors.Is(err, migrate.ErrFloor) || !errors.As(err, &fe) {
				t.Fatalf("the %s booted on a ledger a newer binary migrated: err = %v", tc.name, err)
			}
			for _, want := range []string{tc.name + ": ", "from-a-newer-binary", "--" + migrate.FloorHatchFlag} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("the %s's refusal %q does not name %q", tc.name, err, want)
				}
			}

			setHatch(t, tc.cmd, "true")
			var logged bytes.Buffer
			if err := tc.floor.enforce(ctx, l, iterlog.New(iterlog.LevelError, &logged)); err != nil {
				t.Fatalf("--%s on the %s did not boot it: %v", migrate.FloorHatchFlag, tc.name, err)
			}
			if out := logged.String(); !strings.Contains(out, "migration floor skipped") || !strings.Contains(out, "from-a-newer-binary") {
				t.Fatalf("the %s's hatch logged %q at level error, want each overridden refusal", tc.name, out)
			}
			if err := tc.other.enforce(ctx, l, iterlog.Nop()); !errors.Is(err, migrate.ErrFloor) {
				t.Fatalf("the %s's hatch opened the %s's floor: err = %v", tc.name, tc.other.process, err)
			}
		})
	}
}

// `migrate epoch` names an entry of a step this binary does not know as
// the boot floor reads it: a census that kept an apply record is a store a
// newer binary migrated, which the floor refuses, not a census rehearsal,
// which it lets pass.
func TestMigrateEpochReportsAnUnknownStepAsTheFloorReadsIt(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	l := migrate.NewFSLedger(root)
	for _, e := range []migrate.Entry{
		{StepID: "from-a-newer-binary", State: migrate.StateCensused,
			Census: &migrate.CensusRecord{Fingerprint: "fp2"},
			Apply:  &migrate.ApplyRecord{Fingerprint: "fp1"}},
		{StepID: "a-rehearsal", State: migrate.StateCensused,
			Census: &migrate.CensusRecord{Fingerprint: "fp"}},
	} {
		if _, err := l.Swap(ctx, migrate.Entry{}, e); err != nil {
			t.Fatalf("record %s: %v", e.StepID, err)
		}
	}

	err := runnerMigrationFloor.enforce(ctx, l, iterlog.Nop())
	if !errors.Is(err, migrate.ErrFloor) || !strings.Contains(err.Error(), "from-a-newer-binary: the ledger records it censused after an apply") || strings.Contains(err.Error(), "a-rehearsal") {
		t.Fatalf("the floor on a re-censused migrated step and a rehearsal: err = %v, want from-a-newer-binary refused as censused after an apply and a-rehearsal passed", err)
	}

	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "")
	saved, savedJSON := migrateEpochOpts, jsonOutput
	t.Cleanup(func() { migrateEpochOpts, jsonOutput = saved, savedJSON })
	migrateEpochOpts.verify, migrateEpochOpts.storeDir = true, root
	migrateEpochCmd.SetContext(ctx)

	jsonOutput = false
	text := captureStdout(t, func() error { return runMigrateEpoch(migrateEpochCmd, nil) })
	for _, want := range []string{
		"! the ledger records step from-a-newer-binary (censused after an apply), which this binary does not know",
		"! the ledger records step a-rehearsal (censused), which this binary does not know",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("migrate epoch --verify printed %q, want the line %q", text, want)
		}
	}

	jsonOutput = true
	out := captureStdout(t, func() error { return runMigrateEpoch(migrateEpochCmd, nil) })
	var res struct {
		Unknown []struct {
			StepID        string `json:"step_id"`
			State         string `json:"state"`
			ApplyRecorded *bool  `json:"apply_recorded"`
		} `json:"unknown"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("migrate epoch --verify --json printed %q: %v", out, err)
	}
	got := map[string]bool{}
	for _, u := range res.Unknown {
		if u.ApplyRecorded == nil || u.State != string(migrate.StateCensused) {
			t.Fatalf("migrate epoch --verify --json listed %s as state %q with apply_recorded %v, want state censused and apply_recorded set: %s", u.StepID, u.State, u.ApplyRecorded, out)
		}
		got[u.StepID] = *u.ApplyRecorded
	}
	if len(got) != 2 || !got["from-a-newer-binary"] || got["a-rehearsal"] {
		t.Fatalf("migrate epoch --verify --json reported apply_recorded %v, want from-a-newer-binary true and a-rehearsal false: %s", got, out)
	}
}

// The boot paths call their floor on the Mongo ledger right after the store
// is built and before the process ensures any other schema, binds a
// consumer, joins the fleet registry or claims the rollout epoch, as a
// statement of the boot function itself that returns the refusal.
// Source order is boot order here: both functions run straight down, and a
// closure defined after the floor runs after it.
func TestBootPathsCheckTheMigrationFloorFirst(t *testing.T) {
	cases := []struct {
		file, fn, floor string
		// after lists calls the boot path makes, each of which must come
		// after the floor; every one must be found, or the scan is blind.
		after []string
	}{
		{file: "runner.go", fn: "runRunner", floor: "runnerMigrationFloor",
			after: []string{"EnsureSchema", "AttachPoolConsumer", "PrepareConsumer", "NewPresence", "join", "ClaimRunnerEpoch", "Run"}},
		{file: "server.go", fn: "runServer", floor: "serverMigrationFloor",
			after: []string{"EnsureSchema", "NewPresence", "join", "ClaimRunnerEpoch"}},
	}
	for _, tc := range cases {
		t.Run(tc.fn, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, tc.file, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", tc.file, err)
			}
			var body *ast.BlockStmt
			for _, d := range file.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == tc.fn {
					body = fd.Body
				}
			}
			if body == nil {
				t.Fatalf("%s declares no %s", tc.file, tc.fn)
			}

			var floors []*ast.CallExpr
			first := map[string]token.Pos{}
			var store token.Pos
			ast.Inspect(body, func(n ast.Node) bool {
				if n, ok := n.(*ast.CallExpr); ok {
					name := calledName(n.Fun)
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && types.ExprString(sel.X) == tc.floor && sel.Sel.Name == "enforce" {
						floors = append(floors, n)
					}
					if name == "newCloudMongoStore" && store == token.NoPos {
						store = n.Pos()
					}
					if _, seen := first[name]; !seen {
						first[name] = n.Pos()
					}
				}
				return true
			})
			// The floor is a statement of the function body itself, not one
			// nested in a condition, a loop, a closure or a goroutine: every
			// boot reaches it, and its refusal ends the boot.
			var direct *ast.CallExpr
			for _, stmt := range body.List {
				if ifs, ok := stmt.(*ast.IfStmt); ok && returnsRefusal(ifs, tc.floor) {
					direct = floorCall(ifs.Init, tc.floor)
				}
			}

			if len(floors) != 1 {
				t.Fatalf("%s calls %s.enforce %d times, want once", tc.fn, tc.floor, len(floors))
			}
			floor := floors[0]
			if direct != floor {
				t.Fatalf("%s does not check %s as a statement of its own body that returns the refusal (want `if err := %s.enforce(...); err != nil { return err }` directly in %s, not inside a condition, a loop, a closure or a goroutine)", tc.fn, tc.floor, tc.floor, tc.fn)
			}
			if got := types.ExprString(floor.Args[1]); got != "mongostore.NewSchemaMigrations(st.DB())" {
				t.Fatalf("%s checks the floor on %s, want the Mongo ledger of the store it serves", tc.fn, got)
			}
			if store == token.NoPos || store > floor.Pos() {
				t.Fatalf("%s checks the floor before it builds the Mongo store", tc.fn)
			}
			for _, name := range tc.after {
				pos, ok := first[name]
				if !ok {
					t.Fatalf("%s no longer calls %s — the order this test holds went blind", tc.fn, name)
				}
				if pos < floor.Pos() {
					t.Errorf("%s calls %s (%s) before its migration floor (%s)", tc.fn, name, fset.Position(pos), fset.Position(floor.Pos()))
				}
			}
		})
	}
}

// calledName is the function or method name a call expression calls.
func calledName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.IndexExpr:
		return calledName(f.X)
	}
	return ""
}

// floorCall returns the floor.enforce call an if statement's init assigns.
func floorCall(init ast.Stmt, floor string) *ast.CallExpr {
	as, ok := init.(*ast.AssignStmt)
	if !ok || len(as.Rhs) != 1 {
		return nil
	}
	call, ok := as.Rhs[0].(*ast.CallExpr)
	if !ok {
		return nil
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || types.ExprString(sel.X) != floor || sel.Sel.Name != "enforce" {
		return nil
	}
	return call
}

// returnsRefusal reports whether an if statement is
// `if err := floor.enforce(...); err != nil { return err }`.
func returnsRefusal(ifs *ast.IfStmt, floor string) bool {
	if floorCall(ifs.Init, floor) == nil || ifs.Else != nil {
		return false
	}
	as := ifs.Init.(*ast.AssignStmt)
	if len(as.Lhs) != 1 || types.ExprString(as.Lhs[0]) != "err" || types.ExprString(ifs.Cond) != "err != nil" {
		return false
	}
	if len(ifs.Body.List) != 1 {
		return false
	}
	ret, ok := ifs.Body.List[0].(*ast.ReturnStmt)
	return ok && len(ret.Results) == 1 && types.ExprString(ret.Results[0]) == "err"
}
