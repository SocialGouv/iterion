package preflight

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/migrate"
)

// The server returns a collection's groups in an order nothing promises:
// the rows, and so the fingerprint, are the same in both orders, and every
// record without a run id is one dangling row.
func TestFoldRunRefsIsTheSameInBothGroupOrders(t *testing.T) {
	groups := []runRefGroup{
		{RunID: nil, N: 2},
		{RunID: "live-run", N: 1},
		{RunID: "", N: 3},
		{RunID: "gone-run", N: 4},
		{RunID: int32(7), N: 5},
	}
	live := map[string]bool{"live-run": true}
	forward := fmt.Sprint(foldRunRefs(groups, live))
	reversed := slices.Clone(groups)
	slices.Reverse(reversed)
	if backward := fmt.Sprint(foldRunRefs(reversed, live)); backward != forward {
		t.Fatalf("the group order reached the rows:\n forward %s\nbackward %s", forward, backward)
	}
	want := fmt.Sprint([]runRefRow{
		{runID: noRunID, n: 10, dangling: true},
		{runID: "gone-run", n: 4, dangling: true},
		{runID: "live-run", n: 1},
	})
	if forward != want {
		t.Fatalf("rows = %s, want %s", forward, want)
	}
}

// A missing and an empty space_id are two server groups that decode to one
// space: they fold into one row whatever order the server returns them in.
func TestFoldMemoryGroupsIsTheSameInBothGroupOrders(t *testing.T) {
	groups := []memoryGroup{
		{SpaceID: "", N: 1, Revisions: 1, Bytes: 4},
		{SpaceID: "sp-b", N: 2, Revisions: 3, Bytes: 5},
		{SpaceID: "", N: 2, Revisions: 2, Bytes: 6},
		{SpaceID: "sp-a", N: 1, Revisions: 1, Bytes: 1},
	}
	forward := fmt.Sprint(foldMemoryGroups(groups))
	reversed := slices.Clone(groups)
	slices.Reverse(reversed)
	if backward := fmt.Sprint(foldMemoryGroups(reversed)); backward != forward {
		t.Fatalf("the group order reached the rows:\n forward %s\nbackward %s", forward, backward)
	}
	want := fmt.Sprint([]memoryGroup{
		{SpaceID: "", N: 3, Revisions: 3, Bytes: 10},
		{SpaceID: "sp-a", N: 1, Revisions: 1, Bytes: 1},
		{SpaceID: "sp-b", N: 2, Revisions: 3, Bytes: 5},
	})
	if forward != want {
		t.Fatalf("rows = %s, want %s", forward, want)
	}
}

// offlineReadDB is a read-only handle on a client that points at nothing:
// opening a collection handle reaches no server.
func offlineReadDB(t *testing.T) *migrate.ReadDB {
	t.Helper()
	cli, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1").SetServerSelectionTimeout(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Disconnect(context.Background()) })
	h, err := migrate.ForMongo(cli.Database("census"))
	if err != nil {
		t.Fatal(err)
	}
	return h.Source().Mongo
}

// Every platform pointer's source reads the collection the pointer names:
// a pointer whose collection pointerCollection does not list fails here,
// not at the first cloud census.
func TestEveryPlatformPointerReadsItsCollection(t *testing.T) {
	sources, err := runRefSources(offlineReadDB(t))
	if err != nil {
		t.Fatalf("runRefSources: %v", err)
	}
	byLabel := map[string]string{}
	for _, s := range sources {
		byLabel[s.label] = s.coll.Name()
	}
	for _, p := range platformPointers {
		got, ok := byLabel[p.label()]
		if !ok {
			t.Errorf("pointer %s has no source", p.label())
			continue
		}
		if got != p.coll {
			t.Errorf("pointer %s reads collection %q, want %q", p.label(), got, p.coll)
		}
	}
}

// A collection name no case of pointerCollection lists is refused, not
// opened under that name.
func TestPointerCollectionRefusesAnUnlistedName(t *testing.T) {
	coll, err := pointerCollection(offlineReadDB(t), "no_such_pointer_collection")
	if err == nil {
		t.Fatalf("pointerCollection opened %q", coll.Name())
	}
}
