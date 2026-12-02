//go:build iterion_exact

package store

import (
	"context"
	"errors"
	"testing"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (GrantExactBirthsInTest).

// grantExactBirths is storetest.GrantExactBirths for this package's internal
// tests, which cannot import storetest.
func grantExactBirths(t *testing.T) (revoke func()) {
	t.Helper()
	revoke, err := GrantExactBirthsInTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(revoke)
	return revoke
}

// setExactBirthsLedger is storetest.SetExactBirthsLedger for this package's
// internal tests.
func setExactBirthsLedger(t *testing.T, s RunStore, state ExactBirthsLedgerState) (restore func()) {
	t.Helper()
	restore, err := SetExactBirthsLedgerInTest(s, state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	return restore
}

// TestBirthPolicyIsReadAtEachBirth flips the token and the ledger state of a
// handle after its constructor, between births: each birth answers the
// policy of its own instant (ADR-181 D2: read inside the birth, never cached
// at New or Open).
func TestBirthPolicyIsReadAtEachBirth(t *testing.T) {
	for _, c := range []struct {
		name string
		open func(string) (*FilesystemRunStore, error)
	}{
		{"New", func(dir string) (*FilesystemRunStore, error) { return New(dir) }},
		{"Open", func(dir string) (*FilesystemRunStore, error) { return Open(dir), nil }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := c.open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			birth := func(id string) (PreparedRunInvocation, error) {
				return PrepareRunInvocation(t.Context(), s, NewRunInvocation{Spec: RunCreateSpec{ID: id, WorkflowName: "wf"}})
			}
			p, err := birth("before-grant")
			if err != nil {
				t.Fatal(err)
			}
			requireBoundBirth(t, p, "before-grant", "", LegacyValueFormat, HistoricalRunData)
			revoke := grantExactBirths(t)
			if p, err = birth("granted-absent"); err != nil {
				t.Fatal(err)
			}
			requireBoundBirth(t, p, "granted-absent", "", LegacyValueFormat, HistoricalRunData)
			setExactBirthsLedger(t, s, ExactBirthsApplied)
			if p, err = birth("applied"); err != nil {
				t.Fatal(err)
			}
			requireBoundBirth(t, p, "applied", "", ExactValueFormat, IncarnationRunData)
			for _, state := range []ExactBirthsLedgerState{ExactBirthsCensused, ExactBirthsApplying, ExactBirthsLedgerState(42)} {
				restore := setExactBirthsLedger(t, s, state)
				id := "refused-" + state.String()
				if _, err := birth(id); !errors.Is(err, ErrBirthRefused) {
					t.Errorf("%s ledger: %v, want ErrBirthRefused", state, err)
				}
				if err := s.SaveRun(t.Context(), &Run{ID: id + "-saved", WorkflowName: "wf", Status: RunStatusRunning}); !errors.Is(err, ErrBirthRefused) {
					t.Errorf("%s ledger, whole-document birth: %v, want ErrBirthRefused", state, err)
				}
				requireNoRun(t, s, id, id+"-saved")
				restore()
			}
			revoke()
			if _, err := birth("applied-without-token"); !errors.Is(err, ErrBirthRefused) {
				t.Fatalf("applied ledger without the token: %v, want ErrBirthRefused", err)
			}
			requireNoRun(t, s, "applied-without-token")
		})
	}
}

// requireNoRun fails when one of ids exists in s.
func requireNoRun(t *testing.T, s *FilesystemRunStore, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := s.LoadRun(t.Context(), id); !errors.Is(err, ErrRunNotFound) {
			t.Errorf("refused birth %s left a run: %v", id, err)
		}
	}
}

// TestExactBirthIsExactTimesIncarnation: a store that births exact births
// format 2 × protocol 1 through the port and nothing else. The legacy
// creators, the legacy port, a reserved legacy birth, a whole-document save
// and any explicit binding other than Exact × Incarnation are refused before
// any write.
func TestExactBirthIsExactTimesIncarnation(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	grantExactBirths(t)
	setExactBirthsLedger(t, s, ExactBirthsApplied)
	root, err := PrepareRunInvocation(t.Context(), s, NewRunInvocation{Spec: RunCreateSpec{ID: "root", WorkflowName: "wf", Status: RunStatusQueued}})
	if err != nil {
		t.Fatal(err)
	}
	requireBoundBirth(t, root, "root", "", ExactValueFormat, IncarnationRunData)
	got, err := s.LoadRun(root.Context, "root")
	if err != nil || got.FormatVersion != 2 || got.DataProtocol != IncarnationRunData || got.BirthID != root.Run.BirthID || got.Status != RunStatusQueued {
		t.Fatalf("durable root %+v, %v", got, err)
	}
	ctx := t.Context()
	legacyBound, err := WithRunValueFormat(ctx, RunValueFormat{RunID: "reserved", Format: LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	refusals := []struct {
		id    string
		birth func() error
	}{
		{"created", func() error { _, err := s.CreateRun(ctx, "created", "wf", nil); return err }},
		{"child", func() error { _, err := s.CreateChildRun(ctx, "child", "wf", "root", nil); return err }},
		{"queued", func() error { _, err := s.CreateQueuedRun(ctx, "queued", "wf", "main.bot", "bot", nil); return err }},
		{"legacy-port", func() error {
			_, err := PrepareRunInvocation(ctx, s, NewLegacyRunInvocation{Spec: RunCreateSpec{ID: "legacy-port", WorkflowName: "wf"}})
			return err
		}},
		{"format-2-protocol-0", func() error {
			_, err := s.CreateRunWithValueFormat(ctx, RunCreateSpec{ID: "format-2-protocol-0", Format: ExactValueFormat})
			return err
		}},
		{"format-1-protocol-1", func() error {
			_, err := s.CreateRunWithValueFormat(ctx, RunCreateSpec{ID: "format-1-protocol-1", Format: LegacyValueFormat, DataProtocol: IncarnationRunData})
			return err
		}},
		{"saved", func() error { return s.SaveRun(ctx, &Run{ID: "saved", WorkflowName: "wf", Status: RunStatusRunning}) }},
		{"reserved", func() error {
			reservation, err := s.BeginRunBirth(legacyBound, "reserved")
			if err != nil {
				return err
			}
			_, err = reservation.Publish(legacyBound, RunCreateSpec{ID: "reserved", WorkflowName: "wf"})
			return errors.Join(err, reservation.Unlock())
		}},
	}
	for _, r := range refusals {
		if err := r.birth(); !errors.Is(err, ErrBirthRefused) {
			t.Errorf("%s on a store that births exact: %v, want ErrBirthRefused", r.id, err)
		}
		requireNoRun(t, s, r.id)
	}
	explicit, err := s.CreateRunWithValueFormat(ctx, RunCreateSpec{ID: "explicit", WorkflowName: "wf", Format: ExactValueFormat, DataProtocol: IncarnationRunData})
	if err != nil || explicit.FormatVersion != 2 || explicit.DataProtocol != IncarnationRunData {
		t.Fatalf("explicit Exact × Incarnation: %+v, %v", explicit, err)
	}
}

// TestChildInheritsParentProtocol (ADR-181 D4): a child prepared through the
// port shares its parent's full binding, format and protocol, never the
// format alone, and links to the parent incarnation its context observed. A
// context that does not carry the incarnation parent's data binding, or
// carries another birth's, refuses the child. A format-2 × protocol-0 parent,
// born explicitly while the store births legacy, shares the format the store
// births exact and not the protocol: its child is refused, never born
// format 2 × protocol 0.
func TestChildInheritsParentProtocol(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRunWithValueFormat(t.Context(), RunCreateSpec{ID: "format-2-protocol-0", WorkflowName: "wf", Format: ExactValueFormat}); err != nil {
		t.Fatal(err)
	}
	formatTwoProtocolZero, _, err := LoadRunWithValueFormat(t.Context(), s, "format-2-protocol-0")
	if err != nil {
		t.Fatal(err)
	}
	grantExactBirths(t)
	setExactBirthsLedger(t, s, ExactBirthsApplied)
	if _, err := PrepareRunInvocation(formatTwoProtocolZero, s, NewRunInvocation{Spec: RunCreateSpec{ID: "child-of-protocol-0", WorkflowName: "wf", ParentRunID: "format-2-protocol-0"}}); !errors.Is(err, ErrBirthRefused) {
		t.Errorf("child of a format-2 × protocol-0 parent on a store that births exact: %v, want ErrBirthRefused", err)
	}
	requireNoRun(t, s, "child-of-protocol-0")
	parent, err := PrepareRunInvocation(t.Context(), s, NewRunInvocation{Spec: RunCreateSpec{ID: "parent", WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	requireBoundBirth(t, parent, "parent", "", ExactValueFormat, IncarnationRunData)
	formatOnly, err := WithRunValueFormat(t.Context(), RunValueFormat{RunID: "parent", Format: ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	successor, err := CaptureRunDataBinding(RunDataHeader{RunID: "parent", Format: ExactValueFormat, Protocol: IncarnationRunData, BirthID: "a-successor-birth"})
	if err != nil {
		t.Fatal(err)
	}
	otherBirth, err := WithRunDataBinding(formatOnly, successor)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"parent format without its data binding", formatOnly, ErrRunDataBindingRequired},
		{"parent observed with another birth", otherBirth, ErrRunDataIdentityChanged},
	} {
		_, err := PrepareRunInvocation(c.ctx, s, NewRunInvocation{Spec: RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: "parent"}})
		if !errors.Is(err, ErrChildParentUnreadable) || !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	requireNoRun(t, s, "child")
	child, err := PrepareRunInvocation(parent.Context, s, NewRunInvocation{Spec: RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: "parent"}})
	if err != nil {
		t.Fatal(err)
	}
	requireBoundBirth(t, child, "child", "parent", ExactValueFormat, IncarnationRunData)
	if child.Run.BirthID == parent.Run.BirthID {
		t.Fatal("the child reuses its parent's birth identity")
	}
	grandchild, err := PrepareRunInvocation(child.Context, s, NewRunInvocation{Spec: RunCreateSpec{ID: "grandchild", WorkflowName: "wf", ParentRunID: "child"}})
	if err != nil {
		t.Fatal(err)
	}
	requireBoundBirth(t, grandchild, "grandchild", "child", ExactValueFormat, IncarnationRunData)
}

// TestWholeDocumentConflictIsNoBirth: a whole-document save that names a
// missing run at a nonzero version is a conflict, not a birth. The birth
// policy is read only for a save that births (no run, version 0), as on
// Mongo, so a refusing ledger leaves its error ErrRunConflict.
func TestWholeDocumentConflictIsNoBirth(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	setExactBirthsLedger(t, s, ExactBirthsCensused)
	err = s.SaveRun(t.Context(), &Run{ID: "gone", WorkflowName: "wf", Status: RunStatusRunning, CASVersion: 5})
	if !errors.Is(err, ErrRunConflict) || errors.Is(err, ErrBirthRefused) {
		t.Fatalf("stale save of a missing run on a censused ledger: %v, want ErrRunConflict and no birth refusal", err)
	}
	requireNoRun(t, s, "gone")
}
