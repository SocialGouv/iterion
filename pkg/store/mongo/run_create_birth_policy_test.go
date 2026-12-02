package mongo

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// requireMongoBoundBirth checks a prepared NewRunInvocation on Mongo: the
// receipt, the stored document and the prepared context agree on one full
// binding.
func requireMongoBoundBirth(t *testing.T, s *Store, p store.PreparedRunInvocation, id, parent string, format store.ValueFormat, protocol store.RunDataProtocol) {
	t.Helper()
	if !p.OwnedBirth || p.Run == nil {
		t.Fatalf("birth %s: owned=%v, receipt=%v", id, p.OwnedBirth, p.Run != nil)
	}
	if r := p.Run; r.ID != id || r.ParentRunID != parent || r.FormatVersion != int(format) || r.DataProtocol != protocol || r.BirthID == "" {
		t.Fatalf("birth %s: run %s, parent %q, format %d × protocol %d, birth %q; want parent %q, format %d × protocol %d", id, r.ID, r.ParentRunID, r.FormatVersion, r.DataProtocol, r.BirthID, parent, format, protocol)
	}
	raw, err := s.runs.FindOne(context.Background(), bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatalf("birth %s: %v", id, err)
	}
	header, err := store.RunDataHeaderFromBSON(context.Background(), raw)
	if want := (store.RunDataHeader{RunID: id, Format: format, Protocol: protocol, BirthID: p.Run.BirthID}); err != nil || header != want {
		t.Fatalf("birth %s: stored header %+v, %v; want %+v", id, header, err, want)
	}
	b, ok := store.RunDataBindingFrom(p.Context)
	if !ok || b.Header() != header {
		t.Fatalf("birth %s: context data binding %+v (bound=%v), want %+v", id, b.Header(), ok, header)
	}
	if f, err := store.ValueFormatForWrite(p.Context, id); err != nil || f != format {
		t.Fatalf("birth %s: context format %d, %v", id, f, err)
	}
}

// requireNoMongoRun fails when one of ids has a document in s.
func requireNoMongoRun(t *testing.T, s *Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		n, err := s.runs.CountDocuments(context.Background(), bson.M{"_id": id})
		if err != nil || n != 0 {
			t.Errorf("refused birth %s left %d documents (%v)", id, n, err)
		}
	}
}

// TestMongoNewRunInvocationBirthsLegacy drives the port on a Mongo store
// that births legacy, in every build: the store mints format 1 × protocol 0
// inside its transaction, a child shares its parent's binding, and a parent
// whose binding differs from what the store births refuses the child
// (ADR-181 D4) without a document.
func TestMongoNewRunInvocationBirthsLegacy(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	root, err := store.PrepareRunInvocation(ctx, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "root", WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	requireMongoBoundBirth(t, s, root, "root", "", store.LegacyValueFormat, store.HistoricalRunData)
	if root.Run.Status != store.RunStatusQueued {
		t.Fatalf("root status %s, want queued", root.Run.Status)
	}
	child, err := store.PrepareRunInvocation(root.Context, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: "root"}})
	if err != nil {
		t.Fatal(err)
	}
	requireMongoBoundBirth(t, s, child, "child", "root", store.LegacyValueFormat, store.HistoricalRunData)
	if _, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: "exact-parent", WorkflowName: "wf", Format: store.ExactValueFormat}); err != nil {
		t.Fatal(err)
	}
	exactBound, err := store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: "exact-parent", Format: store.ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareRunInvocation(exactBound, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "exact-child", WorkflowName: "wf", ParentRunID: "exact-parent"}}); !errors.Is(err, store.ErrBirthRefused) {
		t.Fatalf("child of a format-2 parent on a store that births legacy: %v, want ErrBirthRefused", err)
	}
	requireNoMongoRun(t, s, "exact-child")
}

// TestMongoChildBirthReadsItsParentOnThePrimary: the creation transaction
// reads the parent on the primary whatever the URI prefers. The driver
// refuses a read inside a transaction under a non-primary preference, so a
// store opened with readPreference=secondaryPreferred births a child only
// through a primary transaction read preference.
func TestMongoChildBirthReadsItsParentOnThePrimary(t *testing.T) {
	t.Parallel()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_MONGO_URI")
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("readPreference", "secondaryPreferred")
	u.RawQuery = q.Encode()
	ctx := store.WithIdentity(t.Context(), "format-tenant", "tester")
	s, err := New(ctx, Config{URI: u.String(), Database: "birth_readpref_" + bsonNonce(t), Blob: newInMemoryBlob(), RunFilesScratchDir: filepath.Join(t.TempDir(), "runfiles")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.db.Drop(c)
		_ = s.Close(c)
	})
	if _, err := s.CreateRun(ctx, "parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	child, err := s.CreateChildRun(ctx, "child", "wf", "parent", nil)
	if err != nil {
		t.Fatalf("child birth on a secondaryPreferred URI: %v", err)
	}
	if child.ParentRunID != "parent" {
		t.Fatalf("child born with parent %q, want parent", child.ParentRunID)
	}
}
