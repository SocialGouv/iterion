package identity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/internal/mongotest"
)

// runEmailPatchSuite is the address-change contract of PatchUser both
// stores must keep: the move itself, its precondition, the history it
// records, and the rule that an address belongs to one account until that
// account is erased — the Mongo leg answers it with two unique indexes, the
// memory leg with two maps, and only a suite that runs against both can see
// them disagree.
func runEmailPatchSuite(t *testing.T, s Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	seed := func(t *testing.T, id, email string) User {
		t.Helper()
		u, err := s.CreateUser(ctx, User{ID: id, Email: email, Status: UserStatusActive, CreatedAt: now, UpdatedAt: now})
		if err != nil {
			t.Fatalf("seed user %s: %v", id, err)
		}
		return u
	}
	move := func(id, from, to string) (User, error) {
		return s.PatchUser(ctx, id, UserPatch{Email: &to, IfEmail: &from})
	}

	t.Run("a new row holds its own address in its history", func(t *testing.T) {
		u := seed(t, "ep-new", "EP-New@Example.org")
		if !slices.Equal(u.EmailHistory, []string{"ep-new@example.org"}) {
			t.Fatalf("history = %v, want the normalized address", u.EmailHistory)
		}
	})

	t.Run("the move normalizes, records both addresses and re-keys the lookup", func(t *testing.T) {
		seed(t, "ep-move", "ep-move@example.org")
		got, err := move("ep-move", "ep-move@example.org", " EP-Moved@Example.org ")
		if err != nil {
			t.Fatalf("move: %v", err)
		}
		if got.Email != "ep-moved@example.org" {
			t.Fatalf("email = %q, want the normalized new address", got.Email)
		}
		if !slices.Equal(got.EmailHistory, []string{"ep-move@example.org", "ep-moved@example.org"}) {
			t.Fatalf("history = %v", got.EmailHistory)
		}
		if u, err := s.GetUserByEmail(ctx, "ep-moved@example.org"); err != nil || u.ID != "ep-move" {
			t.Fatalf("lookup by the new address = %+v, %v", u, err)
		}
		if _, err := s.GetUserByEmail(ctx, "ep-move@example.org"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("lookup by the old address: want ErrNotFound, got %v", err)
		}
		if read, err := s.GetUser(ctx, "ep-move"); err != nil || !slices.Equal(read.EmailHistory, got.EmailHistory) {
			t.Fatalf("re-read history = %v, %v", read.EmailHistory, err)
		}
	})

	t.Run("the holder of an address is found by its current address and its history", func(t *testing.T) {
		seed(t, "ep-holder", "ep-holder@example.org")
		if _, err := move("ep-holder", "ep-holder@example.org", "ep-holder-new@example.org"); err != nil {
			t.Fatalf("move: %v", err)
		}
		for _, addr := range []string{"ep-holder@example.org", " EP-Holder-New@example.org "} {
			if u, err := s.GetUserHoldingEmail(ctx, addr); err != nil || u.ID != "ep-holder" {
				t.Fatalf("holder of %q = %+v, %v", addr, u, err)
			}
		}
		if _, err := s.GetUserHoldingEmail(ctx, "nobody-holds@example.org"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("an address no one holds: want ErrNotFound, got %v", err)
		}
	})

	t.Run("a second row under an existing id is refused", func(t *testing.T) {
		seed(t, "ep-dup-id", "ep-dup-id@example.org")
		if _, err := s.CreateUser(ctx, User{ID: "ep-dup-id", Email: "ep-dup-id-2@example.org", Status: UserStatusActive, CreatedAt: now, UpdatedAt: now}); err == nil {
			t.Fatal("a second row under an existing id was written")
		}
	})

	t.Run("an address another account holds is taken", func(t *testing.T) {
		seed(t, "ep-a", "ep-a@example.org")
		seed(t, "ep-b", "ep-b@example.org")
		if _, err := move("ep-a", "ep-a@example.org", "ep-b@example.org"); !errors.Is(err, ErrEmailAlreadyTaken) {
			t.Fatalf("want ErrEmailAlreadyTaken, got %v", err)
		}
		if u, _ := s.GetUser(ctx, "ep-a"); u.Email != "ep-a@example.org" {
			t.Fatalf("a refused move wrote the row: %+v", u)
		}
	})

	t.Run("an address an account left stays its own", func(t *testing.T) {
		seed(t, "ep-left", "ep-left@example.org")
		if _, err := move("ep-left", "ep-left@example.org", "ep-left-new@example.org"); err != nil {
			t.Fatalf("move: %v", err)
		}
		if _, err := s.CreateUser(ctx, User{ID: "ep-squat", Email: "ep-left@example.org", Status: UserStatusActive, CreatedAt: now, UpdatedAt: now}); !errors.Is(err, ErrEmailAlreadyTaken) {
			t.Fatalf("a new account on a left address: want ErrEmailAlreadyTaken, got %v", err)
		}
		seed(t, "ep-other", "ep-other@example.org")
		if _, err := move("ep-other", "ep-other@example.org", "ep-left@example.org"); !errors.Is(err, ErrEmailAlreadyTaken) {
			t.Fatalf("another account moving onto a left address: want ErrEmailAlreadyTaken, got %v", err)
		}
		// The account that left it may come back to it.
		got, err := move("ep-left", "ep-left-new@example.org", "ep-left@example.org")
		if err != nil {
			t.Fatalf("move back: %v", err)
		}
		if !slices.Equal(got.EmailHistory, []string{"ep-left@example.org", "ep-left-new@example.org"}) {
			t.Fatalf("history after moving back = %v (no duplicate expected)", got.EmailHistory)
		}
	})

	t.Run("a move over an address the row no longer carries is refused", func(t *testing.T) {
		seed(t, "ep-stale", "ep-stale@example.org")
		if _, err := move("ep-stale", "ep-stale@example.org", "ep-stale-1@example.org"); err != nil {
			t.Fatalf("first move: %v", err)
		}
		if _, err := move("ep-stale", "ep-stale@example.org", "ep-stale-2@example.org"); !errors.Is(err, ErrUserEmailChanged) {
			t.Fatalf("want ErrUserEmailChanged, got %v", err)
		}
		if u, _ := s.GetUser(ctx, "ep-stale"); u.Email != "ep-stale-1@example.org" || slices.Contains(u.EmailHistory, "ep-stale-2@example.org") {
			t.Fatalf("a refused move wrote the row: %+v", u)
		}
	})

	t.Run("a move without the address it replaces is refused before any write", func(t *testing.T) {
		seed(t, "ep-blind", "ep-blind@example.org")
		to := "ep-blind-new@example.org"
		if _, err := s.PatchUser(ctx, "ep-blind", UserPatch{Email: &to}); !errors.Is(err, ErrEmailPatchUnguarded) {
			t.Fatalf("want ErrEmailPatchUnguarded, got %v", err)
		}
	})

	t.Run("the erasure markers' domain is refused", func(t *testing.T) {
		seed(t, "ep-marker", "ep-marker@example.org")
		if _, err := move("ep-marker", "ep-marker@example.org", "x@"+ErasedEmailDomain); !errors.Is(err, ErrReservedEmail) {
			t.Fatalf("want ErrReservedEmail, got %v", err)
		}
	})

	t.Run("an erased row is not moved, and its erasure frees every address it held", func(t *testing.T) {
		seed(t, "ep-gone", "ep-gone@example.org")
		if _, err := move("ep-gone", "ep-gone@example.org", "ep-gone-new@example.org"); err != nil {
			t.Fatalf("move: %v", err)
		}
		erased, err := s.EraseUser(ctx, "ep-gone")
		if err != nil {
			t.Fatalf("erase: %v", err)
		}
		if len(erased.EmailHistory) != 0 {
			t.Fatalf("an erased row keeps its history: %v", erased.EmailHistory)
		}
		if _, err := move("ep-gone", erased.Email, "ep-gone-back@example.org"); !errors.Is(err, ErrUserStatusChanged) {
			t.Fatalf("moving an erased row: want ErrUserStatusChanged, got %v", err)
		}
		for i, addr := range []string{"ep-gone@example.org", "ep-gone-new@example.org"} {
			id := "ep-heir-" + string(rune('a'+i))
			if _, err := s.CreateUser(ctx, User{ID: id, Email: addr, Status: UserStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatalf("an address of an erased account is not free again: %s: %v", addr, err)
			}
		}
	})
}

func TestMemoryStore_EmailPatch(t *testing.T) {
	runEmailPatchSuite(t, NewMemoryStore())
}

// TestMongoStore_EmailPatch runs the suite against a real Mongo, gated on
// ITERION_TEST_MONGO_URI like its siblings; the mongo-conformance CI job runs
// ./pkg/identity/... with one.
func TestMongoStore_EmailPatch(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo identity email patch suite")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_identity_email_patch_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		drop, dropCancel := mongotest.TeardownCtx()
		defer dropCancel()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	st := NewMongoStore(db)
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	runEmailPatchSuite(t, st)
}
