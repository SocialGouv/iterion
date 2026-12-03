package migratetest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/migrate"
)

// RecordsItem is the fixture census item: it counts the v1 fixture
// records and names them. WriteInCensus makes it attempt a write through
// its handle first, the way an item that breaks its contract would; Fail
// makes it return an error.
type RecordsItem struct {
	ItemID        string
	ItemVersion   int
	Records       Records
	WriteInCensus bool
	Fail          bool
	// Absent makes the item report that it does not apply.
	Absent bool
}

func (i *RecordsItem) ID() string      { return i.ItemID }
func (i *RecordsItem) Summary() string { return "fixture records still at v1" }
func (i *RecordsItem) Version() int {
	if i.ItemVersion == 0 {
		return 1
	}
	return i.ItemVersion
}

// Census implements migrate.CensusItem on the read-only source.
func (i *RecordsItem) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	if i.Fail {
		return migrate.ItemCensus{}, errors.New("fixture census item failure")
	}
	if i.Absent {
		return migrate.ItemCensus{Reason: "the fixture holds nothing this item counts"}, nil
	}
	if i.WriteInCensus {
		if err := i.Records.WriteThroughSource(ctx, src); err != nil {
			return migrate.ItemCensus{}, err
		}
	}
	ids, err := i.Records.V1(ctx, src)
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	fp := migrate.NewFingerprint(i.ItemID)
	for _, id := range ids {
		fp.Add(id)
	}
	return migrate.ItemCensus{
		Applies:     true,
		Fingerprint: fp.Sum(),
		Count:       int64(len(ids)),
		Breakdown:   map[string]int64{"v1": int64(len(ids))},
		Refs:        ids,
	}, nil
}

// CensusContract runs the census items' guarantees against one backend:
// an item counts through the read-only source and nothing it does reaches
// the store, the ledger included; a write through its handle is refused;
// the report of an unchanged store is the same report.
func CensusContract(t *testing.T, b Backend) {
	ctx := context.Background()

	censusRunner := func(t *testing.T, env Env, items ...migrate.CensusItem) *migrate.Runner {
		t.Helper()
		r := mustRunner(t, env, migrate.NewCapabilities())
		reg, err := r.Registry.WithCensusItems(items...)
		if err != nil {
			t.Fatalf("register census items: %v", err)
		}
		r.Registry = reg
		return r
	}

	t.Run("AnItemCountsAndTheCensusWritesNothing", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b", "c")
		before := StoreSnapshot(t, env)
		r := censusRunner(t, env, &RecordsItem{ItemID: "fixture-records", Records: env.Records})
		rep, err := r.CensusItems(ctx)
		if err != nil {
			t.Fatalf("census items: %v", err)
		}
		if len(rep.Items) != 1 {
			t.Fatalf("report = %+v, want one item", rep)
		}
		it := rep.Items[0]
		if !it.Applies || it.Count != 3 || it.Breakdown["v1"] != 3 || fmt.Sprint(it.Refs) != "[a b c]" || it.Fingerprint == "" || rep.Fingerprint == "" {
			t.Fatalf("item report = %+v (report fingerprint %q), want 3 records a b c, a breakdown and fingerprints", it, rep.Fingerprint)
		}
		if after := StoreSnapshot(t, env); after != before {
			t.Fatalf("the census changed the store:\nbefore %s\n after %s", before, after)
		}
		entries, err := env.Ledger.Entries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("the census recorded %d ledger entries, want none", len(entries))
		}
	})

	t.Run("AnItemCannotWriteThroughItsHandle", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b")
		before := StoreSnapshot(t, env)
		r := censusRunner(t, env, &RecordsItem{ItemID: "fixture-records", Records: env.Records, WriteInCensus: true})
		rep, err := r.CensusItems(ctx)
		if err == nil {
			t.Fatal("a census item that writes through its handle succeeded: the census handle is writable")
		}
		t.Logf("census write refused: %v", err)
		if env.Handles.Backend() == migrate.BackendMongo && !errors.Is(err, migrate.ErrReadOnly) {
			t.Fatalf("census item write on Mongo: err = %v, want ErrReadOnly", err)
		}
		if len(rep.Items) != 1 || rep.Items[0].Error == "" || rep.Fingerprint != "" {
			t.Fatalf("report = %+v, want the item failed and no report fingerprint", rep)
		}
		if after := StoreSnapshot(t, env); after != before {
			t.Fatalf("a refused census write changed the store:\nbefore %s\n after %s", before, after)
		}
	})

	t.Run("TwoCensusesOfAnUnchangedStoreAreOneReport", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a", "b")
		r := censusRunner(t, env,
			&RecordsItem{ItemID: "fixture-records", Records: env.Records},
			&RecordsItem{ItemID: "absent-records", Records: env.Records, Absent: true})
		first, err := r.CensusItems(ctx)
		if err != nil {
			t.Fatal(err)
		}
		second, err := r.CensusItems(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if a, b := reportJSON(t, first), reportJSON(t, second); a != b {
			t.Fatalf("two censuses of an unchanged store differ:\n first %s\nsecond %s", a, b)
		}
		if first.Items[1].Applies || first.Items[1].Reason == "" || first.Items[1].Fingerprint == "" {
			t.Fatalf("absent item report = %+v, want applies false with its reason and a fingerprint", first.Items[1])
		}
		Seed(t, env, "c")
		third, err := r.CensusItems(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if third.Fingerprint == first.Fingerprint || third.Items[0].Fingerprint == first.Items[0].Fingerprint {
			t.Fatal("a census after a record changed kept the fingerprint of the one before")
		}
		if third.Items[1].Fingerprint != first.Items[1].Fingerprint {
			t.Fatal("an item that reads nothing changed fingerprint when another item's records moved")
		}
	})

	t.Run("AFailingItemIsReportedAndTheOthersRun", func(t *testing.T) {
		env := b.New(t)
		Seed(t, env, "a")
		r := censusRunner(t, env,
			&RecordsItem{ItemID: "failing", Records: env.Records, Fail: true},
			&RecordsItem{ItemID: "fixture-records", Records: env.Records})
		rep, err := r.CensusItems(ctx)
		if err == nil || !strings.Contains(err.Error(), "failing") {
			t.Fatalf("census with a failing item: err = %v, want it named", err)
		}
		if len(rep.Items) != 2 || rep.Items[0].Error == "" || rep.Items[1].Error != "" || rep.Items[1].Count != 1 || rep.Fingerprint != "" {
			t.Fatalf("report = %+v, want the failure reported, the next item counted and no report fingerprint", rep)
		}
	})
}

func reportJSON(t *testing.T, rep migrate.CensusReport) string {
	t.Helper()
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// StoreSnapshot digests everything the store holds: the backend's own
// Env.Snapshot when it has one (Mongo: every collection with its documents),
// else every file under the filesystem root with its bytes, read through
// the read-only source. Two snapshots are equal when nothing was written
// in between.
func StoreSnapshot(t *testing.T, env Env) string {
	t.Helper()
	if env.Snapshot != nil {
		return env.Snapshot(t)
	}
	src := env.Handles.Source()
	if src.Backend != migrate.BackendFS {
		t.Fatalf("snapshot the store: a %s backend brings its own Env.Snapshot", src.Backend)
	}
	var lines []string
	err := fs.WalkDir(src.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			lines = append(lines, p+"/")
			return nil
		}
		b, err := fs.ReadFile(src.FS, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		lines = append(lines, p+" "+hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot the store: %v", err)
	}
	return strings.Join(lines, "\n")
}
