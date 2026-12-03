//go:build iterion_exact

package runview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/store"
	mongostore "github.com/SocialGouv/iterion/pkg/store/mongo"
	"github.com/SocialGouv/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// seedExactListing births on st, under ctx, a legacy parent and child before
// the exact-births grant and an Exact parent and child after it, and appends
// a node event to each child. A bare listing read refuses the Exact runs.
func seedExactListing(t *testing.T, ctx context.Context, st store.RunStore) {
	t.Helper()
	if _, err := st.CreateRun(ctx, "legacy-parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	creator := store.AsParentedRunCreator(st)
	if creator == nil {
		t.Fatalf("fixture: %T creates no child run", st)
	}
	if _, err := creator.CreateChildRun(ctx, "legacy-child", "wf", "legacy-parent", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(ctx, "legacy-child", store.Event{Type: store.EventNodeStarted, NodeID: "listed-node"}); err != nil {
		t.Fatal(err)
	}
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	parent, err := store.PrepareRunInvocation(ctx, st, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "exact-parent", WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.PrepareRunInvocation(parent.Context, st, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "exact-child", WorkflowName: "wf", ParentRunID: "exact-parent"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(child.Context, "exact-child", store.Event{Type: store.EventNodeStarted, NodeID: "listed-node"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []store.PreparedRunInvocation{parent, child} {
		if p.Run.DataProtocol != store.IncarnationRunData {
			t.Fatalf("fixture: run %s is born protocol %d, want an Exact birth", p.Run.ID, p.Run.DataProtocol)
		}
		lister := store.AsRunListingStore(st)
		if _, err := lister.LoadRunForListing(ctx, p.Run.ID); !errors.Is(err, store.ErrRunDataBindingRequired) {
			t.Fatalf("fixture: a bare listing read of the Exact run %s = %v, want ErrRunDataBindingRequired", p.Run.ID, err)
		}
	}
}

// assertExactListings runs every listing of svc over the seedExactListing
// fixture: each lists the Exact runs it matches — none skipped for its
// protocol — and the node filter scans an Exact run's events under the
// observation its record was read under.
func assertExactListings(t *testing.T, ctx context.Context, svc *Service) {
	t.Helper()
	sorted := func(runs []*store.Run) []string {
		ids := runIDs(runs)
		slices.Sort(ids)
		return ids
	}
	all := []string{"exact-child", "exact-parent", "legacy-child", "legacy-parent"}
	got, err := svc.ListRunRecordsCtx(ctx, ListFilter{})
	if err != nil || !slices.Equal(sorted(got), all) {
		t.Errorf("ListRunRecordsCtx = %v, %v; want %v, the Exact runs listed", sorted(got), err, all)
	}
	got, err = svc.ListRunRecordsCtx(ctx, ListFilter{Node: "listed-node"})
	if want := []string{"exact-child", "legacy-child"}; err != nil || !slices.Equal(sorted(got), want) {
		t.Errorf("ListRunRecordsCtx(node) = %v, %v; want %v, the Exact child's journal read under its observation", sorted(got), err, want)
	}
	page, next, err := svc.ListAcrossTenants(ctx, AdminListFilter{})
	ids := make([]string, 0, len(page))
	for _, r := range page {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	if err != nil || next != "" || !slices.Equal(ids, all) {
		t.Errorf("ListAcrossTenants = %v next %q, %v; want %v", ids, next, err, all)
	}
	children, err := svc.ListChildren(ctx, "exact-parent")
	if err != nil || len(children) != 1 || children[0].ID != "exact-child" {
		t.Errorf("ListChildren(exact-parent) = %+v, %v; want [exact-child]", children, err)
	}
	built, err := BuildChildrenFromStore(ctx, svc.store, "exact-parent")
	if err != nil || len(built) != 1 || built[0].ID != "exact-child" {
		t.Errorf("BuildChildrenFromStore(exact-parent) = %+v, %v; want [exact-child]", built, err)
	}
}

// TestRunListingsListExactRuns_Filesystem is ADR-181 D8 on the run listings
// over a mixed legacy/Exact filesystem store, through the id-by-id scan and
// through an indexed window.
func TestRunListingsListExactRuns_Filesystem(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	seedExactListing(t, ctx, st)
	for name, s := range map[string]store.RunStore{"scan": st, "window": &fsWindowStore{RunStore: st}} {
		t.Run(name, func(t *testing.T) {
			svc, err := NewService(dir, WithStore(s), WithLogger(iterlog.Nop()))
			if err != nil {
				t.Fatal(err)
			}
			assertExactListings(t, ctx, svc)
		})
	}
}

// TestRunListingsListExactRuns_Mongo is the Mongo row: the store's own
// window and the id-by-id scan over the same documents.
func TestRunListingsListExactRuns_Mongo(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_MONGO_URI")
	}
	ctx := t.Context()
	s, err := mongostore.New(ctx, mongostore.Config{URI: uri, Database: fmt.Sprintf("listing_exact_%d", time.Now().UnixNano()), Blob: snapshotExactBlob{}, RunFilesScratchDir: filepath.Join(t.TempDir(), "scratch")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.DB().Drop(c)
		_ = s.Close(c)
	})
	teamCtx := store.WithIdentity(ctx, "team-a", "owner")
	seedExactListing(t, teamCtx, s)
	for name, st := range map[string]store.RunStore{"scan": scanOnlyStore{RunStore: s, listing: s, headers: s}, "window": s} {
		t.Run(name, func(t *testing.T) {
			svc, err := NewService(t.TempDir(), WithStore(st), WithLogger(iterlog.Nop()))
			if err != nil {
				t.Fatal(err)
			}
			if windowed := store.AsRunWindowObservingStore(st) != nil; windowed != (name == "window") {
				t.Fatalf("fixture: the %s service sees a window: %v", name, windowed)
			}
			assertExactListings(t, teamCtx, svc)
		})
	}
}
