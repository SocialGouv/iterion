package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// inRunContext is a context a reader inside run "self" holds.
type inRunContext struct {
	name string
	ctx  context.Context
}

// inRunContexts are the contexts a reader inside run "self" holds: the
// invocation context the engine executes the run under, which carries the
// run's format intent, and the context a fresh read of the run returns, which
// carries its binding and format. The door refuses a fresh read of another
// run under each: the fixture check that the listing reads below are made
// from inside "self".
func inRunContexts(t *testing.T, s RunStore, other string) []inRunContext {
	t.Helper()
	inv, err := PrepareRunInvocation(t.Context(), s, ExistingRunInvocation{ID: "self"})
	if err != nil {
		t.Fatal(err)
	}
	observed, _, err := ObserveRun(t.Context(), s, "self")
	if err != nil {
		t.Fatal(err)
	}
	out := []inRunContext{{"invocation", inv.Context}, {"observation", observed}}
	for _, c := range out {
		if _, _, err := ObserveRun(c.ctx, s, other); !errors.Is(err, ErrValueFormatChanged) && !errors.Is(err, ErrRunDataIdentityChanged) {
			t.Fatalf("fixture: the door's fresh read of %s under the %s context of self = %v, want a refusal", other, c.name, err)
		}
	}
	return out
}

// TestListingReadsFromInsideARunReadEveryRun: a run listing the store from
// inside its own execution (the in-run runs_list tool, a child listing under
// its parent) holds a context bound to itself. A listing's read of each record
// is made without that binding, so every run is listed with its own
// observation, never only the caller. Each listing seam on its own: the
// id-by-id read (ObserveListedRun, and the filesystem reverse queries over
// it), the window's record (ObserveListedRecord) and a listed record's Bind.
func TestListingReadsFromInsideARunReadEveryRun(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := s.CreateRun(ctx, "self", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateChildRun(ctx, "child", "wf", "self", nil); err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateRun(ctx, "other", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range inRunContexts(t, s, "other") {
		t.Run(c.name, func(t *testing.T) {
			listed, err := ObserveListedRun(c.ctx, s, "other", ListingProjection())
			if err != nil {
				t.Fatalf("ObserveListedRun of another run from inside self: %v", err)
			}
			if listed.Run.ID != "other" || !listed.Run.SourceOmitted || listed.Binding().Header() != observedHeaderOf(other) {
				t.Fatalf("ObserveListedRun = run %s (projection %v) under %+v, want the projection of other under %+v", listed.Run.ID, listed.Run.SourceOmitted, listed.Binding().Header(), observedHeaderOf(other))
			}
			if ids, err := s.ListChildRuns(c.ctx, "self"); err != nil || !slices.Equal(ids, []string{"child"}) {
				t.Fatalf("ListChildRuns(self) from inside self = %v, %v; want [child]", ids, err)
			}
			bound, err := listed.Bind(c.ctx)
			if err != nil {
				t.Fatalf("Bind of another run's record from inside self: %v", err)
			}
			if b, ok := RunDataBindingFrom(bound); !ok || b.Header() != observedHeaderOf(other) {
				t.Fatalf("Bind = binding %+v (bound %v), want other's %+v", b.Header(), ok, observedHeaderOf(other))
			}
			record, err := ObserveListedRecord(c.ctx, "other",
				func(fresh context.Context) (RunDataHeader, error) { return s.ObserveRunDataHeader(fresh, "other") },
				func(bound context.Context) (*Run, error) { return s.LoadRunForListing(bound, "other") })
			if err != nil || record.Run.ID != "other" {
				t.Fatalf("ObserveListedRecord of another run from inside self = %+v, %v; want other", record.Run, err)
			}
		})
	}
}

// listingLockFixture is a filesystem store holding "parent" and its children
// "child-a" and "child-b", both on one pull request.
func listingLockFixture(t *testing.T) (*FilesystemRunStore, string) {
	t.Helper()
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := s.CreateRun(ctx, "parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"child-a", "child-b"} {
		if _, err := s.CreateChildRun(ctx, id, "wf", "parent", map[string]any{"pr_url": "https://forge.example/pr/1"}); err != nil {
			t.Fatal(err)
		}
	}
	return s, root
}

// requireListsBothChildren runs the non-strict and the strict reverse query
// and requires both children, each answer well under the write lock's 10 s
// retry.
func requireListsBothChildren(t *testing.T, s *FilesystemRunStore) {
	t.Helper()
	want := []string{"child-a", "child-b"}
	start := time.Now()
	ids, err := s.ListChildRuns(t.Context(), "parent")
	if elapsed := time.Since(start); err != nil || !slices.Equal(ids, want) || elapsed > 5*time.Second {
		t.Fatalf("ListChildRuns = %v, %v after %s; want %v at once", ids, err, elapsed, want)
	}
	start = time.Now()
	ids, err = s.ListRunsForPR(t.Context(), "https://forge.example/pr/1")
	if elapsed := time.Since(start); err != nil || !slices.Equal(ids, want) || elapsed > 5*time.Second {
		t.Fatalf("strict ListRunsForPR = %v, %v after %s; want %v at once", ids, err, elapsed, want)
	}
}

// moveRunWriteLocks moves the store's run write locks aside, so the next
// lock a reader takes would have to create its file. Nothing is deleted.
func moveRunWriteLocks(t *testing.T, root string) string {
	t.Helper()
	locks := filepath.Join(root, ".run-write-locks")
	if _, err := os.Stat(locks); err != nil {
		t.Fatalf("fixture: the store holds no run write locks at %s: %v", locks, err)
	}
	if err := os.Rename(locks, filepath.Join(root, "moved-run-write-locks")); err != nil {
		t.Fatal(err)
	}
	return locks
}

// TestListingReadsTakeNoRunWriteLock: a listing reads each record without
// the run's write lock. A writer holding one run's lock neither drops that
// run from a count nor fails a strict scan after 10 s; a store this process
// cannot write lists at once; and a listing creates no lock file, so it never
// follows a planted lock symlink out of the store.
func TestListingReadsTakeNoRunWriteLock(t *testing.T) {
	t.Parallel()
	t.Run("held by a writer", func(t *testing.T) {
		t.Parallel()
		s, _ := listingLockFixture(t)
		held, err := s.acquireRunWriteLock("child-b")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = held.Unlock() }()
		requireListsBothChildren(t, s)
	})
	t.Run("planted lock symlink", func(t *testing.T) {
		t.Parallel()
		s, root := listingLockFixture(t)
		locks := moveRunWriteLocks(t, root)
		if err := os.Mkdir(locks, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "created-by-a-read")
		if err := os.Symlink(outside, filepath.Join(locks, "parent")); err != nil {
			t.Fatal(err)
		}
		requireListsBothChildren(t, s)
		if _, err := os.Lstat(outside); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a listing created %s through the planted lock symlink (stat: %v)", outside, err)
		}
		entries, err := os.ReadDir(locks)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "parent" {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("a listing left lock files [%s], want only the planted symlink", strings.Join(names, " "))
		}
	})
	t.Run("store this process cannot write", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root writes through a read-only mode; the unwritable store needs another user")
		}
		s, root := listingLockFixture(t)
		moveRunWriteLocks(t, root)
		if err := os.Chmod(root, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(root, 0o755); err != nil {
				t.Errorf("restore the store's mode for its cleanup: %v", err)
			}
		})
		requireListsBothChildren(t, s)
	})
}

// TestListedRunAnswersAbsenceAndDeletionAsTheDoor: the listing's header
// observation, made without the run's write lock, gives ObserveRun's
// verdicts: an ID no run holds is ErrRunNotFound, a deleted run is
// ErrRunDeleted, and so is a record whose deletion marker sits beside it,
// which a bare LoadRun still reads.
func TestListedRunAnswersAbsenceAndDeletionAsTheDoor(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, id := range []string{"deleted", "deleting"} {
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteRun(ctx, "deleted"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.runDir("deleting"), deletionMarkerName), nil, filePerm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadRun(ctx, "deleting"); err != nil {
		t.Fatalf("fixture: a bare LoadRun of a record beside its deletion marker = %v, want the record", err)
	}
	for _, c := range []struct {
		id   string
		want error
	}{{"absent", ErrRunNotFound}, {"deleted", ErrRunDeleted}, {"deleting", ErrRunDeleted}} {
		if listed, err := ObserveListedRun(ctx, s, c.id); !errors.Is(err, c.want) || listed.Run != nil {
			t.Errorf("ObserveListedRun(%s) served a record %v, error %v; want %v", c.id, listed.Run != nil, err, c.want)
		}
	}
}
