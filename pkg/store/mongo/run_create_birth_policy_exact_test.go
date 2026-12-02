//go:build iterion_exact

package mongo

import (
	"errors"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestMongoBirthPolicyIsReadInsideTheBirth flips the token and the ledger
// state of a store after mongo.New, between births: each birth answers the
// policy its transaction reads (ADR-181 D2). Once the store births exact,
// the port births Exact × Incarnation, a child shares its parent's binding,
// and the legacy creators, a whole-document birth, a parked launch and an
// explicit format 2 × protocol 0 are refused without a document.
func TestMongoBirthPolicyIsReadInsideTheBirth(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
	birth := func(id string) (store.PreparedRunInvocation, error) {
		return store.PrepareRunInvocation(ctx, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: id, WorkflowName: "wf"}})
	}
	before, err := birth("before-grant")
	if err != nil {
		t.Fatal(err)
	}
	requireMongoBoundBirth(t, s, before, "before-grant", "", store.LegacyValueFormat, store.HistoricalRunData)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	parent, err := birth("parent")
	if err != nil {
		t.Fatal(err)
	}
	requireMongoBoundBirth(t, s, parent, "parent", "", store.ExactValueFormat, store.IncarnationRunData)
	child, err := store.PrepareRunInvocation(parent.Context, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: "parent"}})
	if err != nil {
		t.Fatal(err)
	}
	requireMongoBoundBirth(t, s, child, "child", "parent", store.ExactValueFormat, store.IncarnationRunData)
	formatOnly, err := store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: "parent", Format: store.ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareRunInvocation(formatOnly, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "unlinked", WorkflowName: "wf", ParentRunID: "parent"}}); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("child without its incarnation parent's data binding: %v, want ErrRunDataBindingRequired", err)
	}
	queuedAt := time.Now().UTC()
	refusals := []struct {
		id    string
		birth func() error
	}{
		{"created", func() error { _, err := s.CreateRun(ctx, "created", "wf", nil); return err }},
		{"legacy-child", func() error { _, err := s.CreateChildRun(ctx, "legacy-child", "wf", "before-grant", nil); return err }},
		{"format-2-protocol-0", func() error {
			_, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: "format-2-protocol-0", WorkflowName: "wf", Format: store.ExactValueFormat})
			return err
		}},
		{"saved", func() error {
			return s.SaveRun(ctx, &store.Run{ID: "saved", WorkflowName: "wf", Status: store.RunStatusQueued, QueuedAt: &queuedAt})
		}},
		{"parked", func() error {
			return s.SaveParkedLaunchRun(ctx, &store.Run{ID: "parked", WorkflowName: "wf", Status: store.RunStatusFailedResumable, FailureCode: store.FailureCredSlotWait, QueuedAt: &queuedAt}, store.CapacityPark{From: store.RunStatusQueued, ExactQueuedAt: queuedAt, Code: store.FailureCredSlotWait, Error: "parked", Reason: store.RetryReasonCredSlot, RetryAfter: queuedAt.Add(time.Hour)})
		}},
	}
	for _, r := range refusals {
		if err := r.birth(); !errors.Is(err, store.ErrBirthRefused) {
			t.Errorf("%s on a store that births exact: %v, want ErrBirthRefused", r.id, err)
		}
	}
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsCensused)
	if _, err := birth("censused"); !errors.Is(err, store.ErrBirthRefused) {
		t.Fatalf("censused ledger: %v, want ErrBirthRefused", err)
	}
	// A stale save of a missing run is a conflict, not a birth: the FS twin
	// answers the same (TestWholeDocumentConflictIsNoBirth).
	if err := s.SaveRun(ctx, &store.Run{ID: "gone", WorkflowName: "wf", Status: store.RunStatusRunning, CASVersion: 5}); !errors.Is(err, store.ErrRunConflict) || errors.Is(err, store.ErrBirthRefused) {
		t.Fatalf("stale save of a missing run on a censused ledger: %v, want ErrRunConflict and no birth refusal", err)
	}
	requireNoMongoRun(t, s, "unlinked", "created", "legacy-child", "format-2-protocol-0", "saved", "parked", "censused", "gone")
}

// TestMongoExactBirthNeedsThePlatform: a blob store without exact-format
// artifacts is no platform for an exact birth. With the token and an applied
// ledger the store refuses every birth rather than birth legacy.
func TestMongoExactBirthNeedsThePlatform(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	if _, err := store.PrepareRunInvocation(ctx, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "r", WorkflowName: "wf"}}); !errors.Is(err, store.ErrBirthRefused) {
		t.Fatalf("exact birth without the platform: %v, want ErrBirthRefused", err)
	}
	requireNoMongoRun(t, s, "r")
}
