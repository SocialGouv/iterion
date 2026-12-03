package migrate_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/migratetest"
)

func TestFSLedgerContract(t *testing.T) {
	migratetest.LedgerContract(t, func(t *testing.T) migrate.Ledger {
		return migrate.NewFSLedger(t.TempDir())
	})
}

func TestFSRunnerContract(t *testing.T) {
	migratetest.RunnerContract(t, migratetest.FSBackend{})
}

func TestFSCensusContract(t *testing.T) {
	migratetest.CensusContract(t, migratetest.FSBackend{})
}

func TestFSKillMidApplyThenResume(t *testing.T) {
	migratetest.KillMidApply(t, migratetest.FSBackend{}, "TestFSMigrateHelperProcess")
}

// TestFSMigrateHelperProcess is the child TestFSKillMidApplyThenResume
// re-runs; it skips in a normal run.
func TestFSMigrateHelperProcess(t *testing.T) {
	migratetest.HelperProcess(t, migratetest.FSBackend{})
}

func TestFSLedgerLivesUnderTheStoreRoot(t *testing.T) {
	root := t.TempDir()
	l := migrate.NewFSLedger(root)
	if want := filepath.Join(root, migrate.FSLedgerFile); l.Path() != want {
		t.Fatalf("ledger path = %s, want %s", l.Path(), want)
	}
	if _, err := l.Swap(context.Background(), migrate.Entry{}, migrate.Entry{StepID: "s1", State: migrate.StateCensused}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(l.Path())
	if err != nil {
		t.Fatalf("the swap wrote no ledger file: %v", err)
	}
	if !strings.Contains(string(b), `"format": 1`) || !strings.Contains(string(b), `"step_id": "s1"`) {
		t.Fatalf("ledger file = %s, want format 1 and the entry", b)
	}
	leftovers, err := filepath.Glob(filepath.Join(root, "."+migrate.FSLedgerFile+".atomic-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("the atomic write left temp files: %v (%v)", leftovers, err)
	}
}

func TestFSLedgerRefusesAFileItCannotRead(t *testing.T) {
	ctx := context.Background()
	for name, content := range map[string]string{
		"newer format": `{"format": 2, "entries": []}`,
		"no format":    `{"entries": []}`,
		"not json":     `{"format": 1, "entries": [`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			l := migrate.NewFSLedger(root)
			if err := os.WriteFile(l.Path(), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := l.Entries(ctx); err == nil {
				t.Fatal("Entries read a ledger it cannot interpret")
			}
			if _, err := l.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: "s1", State: migrate.StateCensused}); err == nil {
				t.Fatal("Swap overwrote a ledger it cannot interpret")
			}
			if b, _ := os.ReadFile(l.Path()); string(b) != content {
				t.Fatalf("the refused swap rewrote the file: %s", b)
			}
		})
	}
}

func TestOpenFSRefusesAMissingRoot(t *testing.T) {
	if _, err := migrate.OpenFS(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("OpenFS opened a store root that does not exist")
	}
	if _, err := migrate.OpenFS(""); err == nil {
		t.Fatal("OpenFS accepted an empty root")
	}
}

// A writing aggregation is refused before it leaves the process: the
// client below points at nothing, so reaching the network would fail
// with a server-selection error instead of ErrReadOnly. The live
// counterpart runs in pkg/store/mongo's runner contract.
func TestReadOnlyMongoHandleRefusesWritingStagesBeforeTheNetwork(t *testing.T) {
	cli, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1").SetServerSelectionTimeout(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Disconnect(context.Background()) })
	h, err := migrate.ForMongo(cli.Database("ro"))
	if err != nil {
		t.Fatal(err)
	}
	coll := h.Source().Mongo.Collection("c")
	for _, stage := range []string{"$out", "$merge"} {
		_, err := coll.Aggregate(context.Background(), mongo.Pipeline{
			{{Key: "$match", Value: bson.D{}}},
			{{Key: stage, Value: "other"}},
		})
		if !errors.Is(err, migrate.ErrReadOnly) {
			t.Errorf("aggregate ending in %s: err = %v, want ErrReadOnly", stage, err)
		}
	}
}

func TestRegistryValidatesAndOrders(t *testing.T) {
	step := func(id string) migrate.Step { return &migratetest.RecordsStep{StepID: id} }
	if _, err := migrate.NewRegistry(step("ok"), step("ok")); err == nil {
		t.Fatal("a duplicate id was registered")
	}
	for _, bad := range []string{"", "Upper", "has space", "a/b", "-lead"} {
		if _, err := migrate.NewRegistry(step(bad)); err == nil {
			t.Errorf("id %q was registered", bad)
		}
	}
	if _, err := migrate.NewRegistry(&migratetest.RecordsStep{StepID: "c", Caps: []string{""}}); err == nil {
		t.Fatal("an empty capability name was registered")
	}
	reg, err := migrate.NewRegistry(step("v8-020-b"), step("v8-010-a"), step("v8.030.c"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := reg.Select([]string{"v8.030.c", "v8-020-b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID() != "v8-020-b" || got[1].ID() != "v8.030.c" {
		t.Fatalf("Select kept the caller's order or lost a step: %v", []string{got[0].ID(), got[1].ID()})
	}
	if _, err := reg.Select([]string{"unknown"}); err == nil {
		t.Fatal("Select accepted an unknown id")
	}
	if all, _ := reg.Select(nil); len(all) != 3 || all[0].ID() != "v8-020-b" {
		t.Fatal("Select(nil) is not every step in registration order")
	}
}

func TestRegistryValidatesCensusItems(t *testing.T) {
	item := func(id string, version int) migrate.CensusItem {
		return &migratetest.RecordsItem{ItemID: id, ItemVersion: version}
	}
	reg, err := migrate.NewRegistry(&migratetest.RecordsStep{StepID: "a-step"})
	if err != nil {
		t.Fatal(err)
	}
	for name, items := range map[string][]migrate.CensusItem{
		"duplicate id":    {item("dup", 1), item("dup", 1)},
		"step id":         {item("a-step", 1)},
		"malformed id":    {item("Upper", 1)},
		"version zero":    {&migratetest.RecordsItem{ItemID: "v0", ItemVersion: -1}},
		"nil census item": {nil},
	} {
		if _, err := reg.WithCensusItems(items...); err == nil {
			t.Errorf("%s: the census items were registered", name)
		}
	}
	with, err := reg.WithCensusItems(item("z-last", 2), item("a-first", 1))
	if err != nil {
		t.Fatal(err)
	}
	got := with.CensusItems()
	if len(got) != 2 || got[0].ID() != "z-last" || got[1].ID() != "a-first" || got[0].Version() != 2 {
		t.Fatalf("census items lost their registration order or version: %v", got)
	}
	if len(with.Steps()) != 1 || len(reg.CensusItems()) != 0 {
		t.Fatal("WithCensusItems dropped the steps or changed the registry it was called on")
	}
}

func TestFingerprintIsStableAndUnambiguous(t *testing.T) {
	sum := func(step string, parts ...[]string) string {
		f := migrate.NewFingerprint(step)
		for _, p := range parts {
			f.Add(p...)
		}
		return f.Sum()
	}
	if a, b := sum("s", []string{"x"}, []string{"y"}), sum("s", []string{"x"}, []string{"y"}); a != b {
		t.Fatal("the same records gave two fingerprints")
	}
	if sum("s", []string{"ab", "c"}) == sum("s", []string{"a", "bc"}) {
		t.Fatal("part boundaries do not reach the digest")
	}
	if sum("s", []string{"a", "b"}) == sum("s", []string{"a"}, []string{"b"}) {
		t.Fatal("record boundaries do not reach the digest")
	}
	if sum("s1", []string{"x"}) == sum("s2", []string{"x"}) {
		t.Fatal("two steps reading the same records share a fingerprint")
	}
	if !strings.HasPrefix(sum("s"), "sha256:") {
		t.Fatal("fingerprint lacks its algorithm prefix")
	}
}

func TestRunnerRefusesAnIncompleteSetup(t *testing.T) {
	reg, _ := migrate.NewRegistry()
	h, err := migrate.OpenFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	l := migrate.NewFSLedger(t.TempDir())
	for name, r := range map[string]*migrate.Runner{
		"no registry": {Ledger: l, Handles: h, Actor: "a"},
		"no ledger":   {Registry: reg, Handles: h, Actor: "a"},
		"no handles":  {Registry: reg, Ledger: l, Actor: "a"},
		"no actor":    {Registry: reg, Ledger: l, Handles: h},
	} {
		if _, err := r.Census(context.Background(), nil); err == nil {
			t.Errorf("%s: the runner ran", name)
		}
	}
}

func TestACensusMustReturnAFingerprintAndACount(t *testing.T) {
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	for name, c := range map[string]migrate.Census{
		"empty fingerprint": {Count: 1},
		"negative count":    {Fingerprint: "sha256:x", Count: -1},
	} {
		reg, err := migrate.NewRegistry(&fixedCensus{c: c})
		if err != nil {
			t.Fatal(err)
		}
		r := &migrate.Runner{Registry: reg, Ledger: migrate.NewFSLedger(root), Handles: h, Actor: "a"}
		if _, err := r.Census(context.Background(), nil); err == nil {
			t.Errorf("%s: the census was accepted", name)
		}
	}
}

type fixedCensus struct{ c migrate.Census }

func (f *fixedCensus) ID() string                                            { return "fixed" }
func (f *fixedCensus) Summary() string                                       { return "fixed census" }
func (f *fixedCensus) Requirements() migrate.Requirements                    { return migrate.Requirements{} }
func (f *fixedCensus) Verify(context.Context, migrate.Source) (int64, error) { return 0, nil }
func (f *fixedCensus) Census(context.Context, migrate.Source) (migrate.Census, error) {
	return f.c, nil
}
func (f *fixedCensus) Apply(context.Context, migrate.Target, int64) (int64, error) { return 0, nil }
