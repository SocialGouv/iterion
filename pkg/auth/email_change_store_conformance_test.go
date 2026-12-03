package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/SocialGouv/iterion/pkg/internal/mongotest"
)

// runEmailChangeStoreSuite is the EmailChangeStore contract both stores
// keep: one pending change per account (a Put replaces it and its link), a
// consumption bound to the link it was read under, a release that undoes
// only its own consumption, and the per-account delete.
func runEmailChangeStoreSuite(t *testing.T, s EmailChangeStore) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Millisecond)
	change := func(user, hash string) EmailChange {
		return EmailChange{ID: user, UserID: user, FromEmail: user + "@old.example", ToEmail: user + "@new.example",
			TokenHash: hash, CreatedAt: at, ExpiresAt: at.Add(time.Hour)}
	}

	t.Run("a put replaces the account's pending change and its link", func(t *testing.T) {
		if err := s.Put(ctx, change("ec-a", "hash-a1")); err != nil {
			t.Fatal(err)
		}
		if err := s.Put(ctx, change("ec-a", "hash-a2")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetByTokenHash(ctx, "hash-a1"); !errors.Is(err, ErrEmailChangeNotFound) {
			t.Fatalf("the replaced link still reads: %v", err)
		}
		got, err := s.GetByTokenHash(ctx, "hash-a2")
		if err != nil || got.UserID != "ec-a" || got.ToEmail != "ec-a@new.example" || !got.ExpiresAt.Equal(at.Add(time.Hour)) {
			t.Fatalf("read = %+v, %v", got, err)
		}
	})

	t.Run("a consumption is bound to the link it read and happens once", func(t *testing.T) {
		if err := s.Put(ctx, change("ec-b", "hash-b1")); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.Consume(ctx, "ec-b", "hash-other", at); err != nil || ok {
			t.Fatalf("a consumption under another link's hash: ok=%v err=%v", ok, err)
		}
		if ok, err := s.Consume(ctx, "ec-b", "hash-b1", at); err != nil || !ok {
			t.Fatalf("first consumption: ok=%v err=%v", ok, err)
		}
		if ok, err := s.Consume(ctx, "ec-b", "hash-b1", at); err != nil || ok {
			t.Fatalf("replay: ok=%v err=%v", ok, err)
		}
		if got, _ := s.GetByTokenHash(ctx, "hash-b1"); got.ConsumedAt == nil {
			t.Fatal("the consumption is not on the row")
		}
	})

	t.Run("a release undoes only its own consumption", func(t *testing.T) {
		if err := s.Put(ctx, change("ec-c", "hash-c1")); err != nil {
			t.Fatal(err)
		}
		if ok, _ := s.Consume(ctx, "ec-c", "hash-c1", at); !ok {
			t.Fatal("consume")
		}
		if err := s.Release(ctx, "ec-c", at.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.GetByTokenHash(ctx, "hash-c1"); got.ConsumedAt == nil {
			t.Fatal("a release stamped with another instant undid the consumption")
		}
		if err := s.Release(ctx, "ec-c", at); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.Consume(ctx, "ec-c", "hash-c1", at); err != nil || !ok {
			t.Fatalf("the released link cannot be consumed again: ok=%v err=%v", ok, err)
		}
	})

	t.Run("the per-account delete takes the account's change only", func(t *testing.T) {
		if err := s.Put(ctx, change("ec-d", "hash-d1")); err != nil {
			t.Fatal(err)
		}
		if err := s.Put(ctx, change("ec-e", "hash-e1")); err != nil {
			t.Fatal(err)
		}
		if n, err := s.DeleteByUser(ctx, "ec-d"); err != nil || n != 1 {
			t.Fatalf("delete: n=%d err=%v", n, err)
		}
		if _, err := s.GetByTokenHash(ctx, "hash-d1"); !errors.Is(err, ErrEmailChangeNotFound) {
			t.Fatalf("the deleted change still reads: %v", err)
		}
		if _, err := s.GetByTokenHash(ctx, "hash-e1"); err != nil {
			t.Fatalf("another account's change went too: %v", err)
		}
	})
}

// runResetDeleteByUserSuite is PasswordResetStore.DeleteByUser's contract:
// every reset of the account, spent or not, and no other account's.
func runResetDeleteByUserSuite(t *testing.T, s PasswordResetStore) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Millisecond)
	for i, r := range []PasswordReset{
		{ID: "r1", UserID: "rd-a", TokenHash: "rh-1"},
		{ID: "r2", UserID: "rd-a", TokenHash: "rh-2"},
		{ID: "r3", UserID: "rd-b", TokenHash: "rh-3"},
	} {
		r.CreatedAt, r.ExpiresAt = at, at.Add(time.Duration(i+1)*time.Hour)
		if err := s.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.Consume(ctx, "r2", at); err != nil || !ok {
		t.Fatalf("consume: ok=%v err=%v", ok, err)
	}
	if n, err := s.DeleteByUser(ctx, "rd-a"); err != nil || n != 2 {
		t.Fatalf("delete: n=%d err=%v, want 2 (the spent one included)", n, err)
	}
	for _, h := range []string{"rh-1", "rh-2"} {
		if _, err := s.GetByTokenHash(ctx, h); !errors.Is(err, ErrResetNotFound) {
			t.Fatalf("reset %s survived: %v", h, err)
		}
	}
	if _, err := s.GetByTokenHash(ctx, "rh-3"); err != nil {
		t.Fatalf("another account's reset went too: %v", err)
	}
}

func TestMemoryEmailChangeStore(t *testing.T) {
	runEmailChangeStoreSuite(t, NewMemoryEmailChangeStore())
}

func TestMemoryPasswordResetStore_DeleteByUser(t *testing.T) {
	runResetDeleteByUserSuite(t, NewMemoryPasswordResetStore())
}

// mongoDBForTest is a throwaway database of the Mongo ITERION_TEST_MONGO_URI
// names; the test is skipped without one.
func mongoDBForTest(t *testing.T, prefix string) *mongo.Database {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo " + prefix + " suite")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_" + prefix + "_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		drop, dc := mongotest.TeardownCtx()
		defer dc()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	return db
}

func TestMongoEmailChangeStore(t *testing.T) {
	db := mongoDBForTest(t, "email_changes")
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	st := NewMongoEmailChangeStore(db)
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	runEmailChangeStoreSuite(t, st)
}

func TestMongoPasswordResetStore_DeleteByUser(t *testing.T) {
	db := mongoDBForTest(t, "password_resets")
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	st := NewMongoPasswordResetStore(db)
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	runResetDeleteByUserSuite(t, st)
}
