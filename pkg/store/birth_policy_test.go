package store

import (
	"context"
	"errors"
	"io/fs"
	"testing"
)

// TestBirthPolicyForEveryLedgerState pins BirthPolicyOf's decision over its
// three inputs (ADR-181 D2, before the flip): only an applied ledger, with the
// token and the platform capability, births exact; censused, applying and
// unknown states refuse every birth.
func TestBirthPolicyForEveryLedgerState(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		token, platform bool
		state           ExactBirthsLedgerState
		want            BirthPolicy
		refused         bool
	}{
		{false, true, ExactBirthsAbsent, LegacyBirths, false},
		{true, true, ExactBirthsAbsent, LegacyBirths, false},
		{true, false, ExactBirthsAbsent, LegacyBirths, false},
		{true, true, ExactBirthsCensused, LegacyBirths, true},
		{false, true, ExactBirthsCensused, LegacyBirths, true},
		{true, true, ExactBirthsApplying, LegacyBirths, true},
		{true, true, ExactBirthsApplied, ExactBirths, false},
		{false, true, ExactBirthsApplied, LegacyBirths, true},
		{true, false, ExactBirthsApplied, LegacyBirths, true},
		{true, true, ExactBirthsLedgerState(99), LegacyBirths, true},
		{true, true, ExactBirthsLedgerState(-1), LegacyBirths, true},
	} {
		got, err := birthPolicyFor(c.token, c.state, c.platform)
		if got != c.want || errors.Is(err, ErrBirthRefused) != c.refused || (err != nil) != c.refused {
			t.Errorf("token=%v state=%s platform=%v: %s, %v; want %s, refused=%v", c.token, c.state, c.platform, got, err, c.want, c.refused)
		}
	}
}

// TestBirthPolicyBindings pins the two bindings a policy births: the zero
// value is legacy, and exact is Exact × Incarnation, never format 2 ×
// protocol 0.
func TestBirthPolicyBindings(t *testing.T) {
	t.Parallel()
	var zero BirthPolicy
	if zero != LegacyBirths {
		t.Fatalf("zero BirthPolicy is %s, want legacy", zero)
	}
	if f, p := LegacyBirths.Binding(); f != LegacyValueFormat || p != HistoricalRunData {
		t.Fatalf("legacy binds format %d × protocol %d", f, p)
	}
	if f, p := ExactBirths.Binding(); f != ExactValueFormat || p != IncarnationRunData {
		t.Fatalf("exact binds format %d × protocol %d, want 2 × 1", f, p)
	}
}

// TestBirthPolicyOfWithoutGrantIsLegacy holds in every build: no build
// advertises exact-births/1 and no store records the exact-births step, so a
// filesystem store, and a store that is no BirthPolicyStore, birth legacy.
// A nil or cancelled context is refused.
func TestBirthPolicyOfWithoutGrantIsLegacy(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, rs := range []RunStore{s, birthUnwrapper{inner: s}, &legacyBirthStore{}} {
		if got, err := BirthPolicyOf(t.Context(), rs); got != LegacyBirths || err != nil {
			t.Fatalf("%T: %s, %v; want legacy", rs, got, err)
		}
	}
	if _, err := BirthPolicyOf(nil, s); !errors.Is(err, ErrInvalidValueFormat) {
		t.Fatalf("nil context: %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := BirthPolicyOf(cancelled, s); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: %v", err)
	}
}

// TestNewRunInvocationBirthsLegacyAndBindsTheReceipt drives the port on a
// store that births legacy: a root and its child are born format 1 ×
// protocol 0, the store minting the binding, and each prepared context
// carries the receipt's full binding.
func TestNewRunInvocationBirthsLegacyAndBindsTheReceipt(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := PrepareRunInvocation(t.Context(), s, NewRunInvocation{Spec: RunCreateSpec{ID: "root", WorkflowName: "wf", Status: RunStatusQueued}})
	if err != nil {
		t.Fatal(err)
	}
	requireBoundBirth(t, root, "root", "", LegacyValueFormat, HistoricalRunData)
	if root.Run.Status != RunStatusQueued {
		t.Fatalf("root status %s, want queued", root.Run.Status)
	}
	child, err := PrepareRunInvocation(root.Context, s, NewRunInvocation{Spec: RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: "root"}})
	if err != nil {
		t.Fatal(err)
	}
	requireBoundBirth(t, child, "child", "root", LegacyValueFormat, HistoricalRunData)
	if _, err := PrepareRunInvocation(root.Context, s, NewRunInvocation{Spec: RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: "root"}}); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("duplicate child: %v", err)
	}
}

// requireBoundBirth checks a prepared NewRunInvocation: the receipt, the
// durable row and the prepared context agree on one full binding.
func requireBoundBirth(t *testing.T, p PreparedRunInvocation, id, parent string, format ValueFormat, protocol RunDataProtocol) {
	t.Helper()
	if !p.OwnedBirth || p.Run == nil {
		t.Fatalf("birth %s: owned=%v, receipt=%v", id, p.OwnedBirth, p.Run != nil)
	}
	if r := p.Run; r.ID != id || r.ParentRunID != parent || r.FormatVersion != int(format) || r.DataProtocol != protocol || r.BirthID == "" {
		t.Fatalf("birth %s: run %s, parent %q, format %d × protocol %d, birth %q; want parent %q, format %d × protocol %d", id, r.ID, r.ParentRunID, r.FormatVersion, r.DataProtocol, r.BirthID, parent, format, protocol)
	}
	original, _, owned := p.OriginalBirth()
	if !owned || original != (RunValueFormat{RunID: id, Format: format}) {
		t.Fatalf("birth %s: original %+v owned=%v", id, original, owned)
	}
	if f, err := ValueFormatForWrite(p.Context, id); err != nil || f != format {
		t.Fatalf("birth %s: context format %d, %v", id, f, err)
	}
	b, ok := RunDataBindingFrom(p.Context)
	if want := (RunDataHeader{RunID: id, Format: format, Protocol: protocol, BirthID: p.Run.BirthID}); !ok || b.Header() != want {
		t.Fatalf("birth %s: context data binding %+v (bound=%v), want %+v", id, b.Header(), ok, want)
	}
}

// TestNewRunInvocationRefusesACallerBinding: the store mints a
// NewRunInvocation's binding. A caller that sets one, a child whose context
// does not carry its parent's binding and a root whose context is bound to
// another run are refused before any write.
func TestNewRunInvocationRefusesACallerBinding(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := PrepareRunInvocation(t.Context(), s, NewRunInvocation{Spec: RunCreateSpec{ID: "parent", WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	childBound, err := WithRunValueFormat(t.Context(), RunValueFormat{RunID: "child", Format: LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	other, err := PrepareRunInvocation(t.Context(), s, NewRunInvocation{Spec: RunCreateSpec{ID: "other", WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	otherData, ok := RunDataBindingFrom(other.Context)
	if !ok {
		t.Fatal("other carries no data binding")
	}
	parentFormatOnly, err := WithRunValueFormat(t.Context(), RunValueFormat{RunID: "parent", Format: LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	foreignData := context.WithValue(parentFormatOnly, runDataBindingKey{}, otherData)
	for _, c := range []struct {
		name string
		ctx  context.Context
		spec RunCreateSpec
		want error
	}{
		{"format set", t.Context(), RunCreateSpec{ID: "child", Format: LegacyValueFormat}, ErrInvalidValueFormat},
		{"protocol set", t.Context(), RunCreateSpec{ID: "child", DataProtocol: IncarnationRunData}, ErrInvalidValueFormat},
		{"child without the parent's binding", t.Context(), RunCreateSpec{ID: "child", ParentRunID: "parent"}, ErrValueFormatCapability},
		{"child bound to itself", childBound, RunCreateSpec{ID: "child", ParentRunID: "parent"}, ErrValueFormatChanged},
		{"child carrying another run's data binding", foreignData, RunCreateSpec{ID: "child", ParentRunID: "parent"}, ErrRunDataIdentityChanged},
		{"root bound to another run", parent.Context, RunCreateSpec{ID: "child"}, ErrValueFormatChanged},
	} {
		got, err := PrepareRunInvocation(c.ctx, s, NewRunInvocation{Spec: c.spec})
		if !errors.Is(err, c.want) || got.OwnedBirth || got.Context != nil {
			t.Errorf("%s: %+v, %v; want %v", c.name, got, err, c.want)
		}
	}
	if _, err := s.LoadRun(t.Context(), "child"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("a refused preparation wrote the child: %v", err)
	}
}

// TestNewRunInvocationChildSharesItsParentsBinding (ADR-181 D4): the store
// reads the parent inside the birth under the binding the port observed. A
// parent whose binding differs from what the store births refuses the child;
// a parent whose durable format or birth differs from the observed one is
// another parent, and refuses it too. Nothing is written.
func TestNewRunInvocationChildSharesItsParentsBinding(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exactParent, err := s.CreateRunWithValueFormat(t.Context(), RunCreateSpec{ID: "exact-parent", WorkflowName: "wf", Format: ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	exactBound, err := WithRunValueFormat(t.Context(), RunValueFormat{RunID: exactParent.ID, Format: ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := PrepareRunInvocation(t.Context(), s, NewRunInvocation{Spec: RunCreateSpec{ID: "legacy-parent", WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	misobserved, err := WithRunValueFormat(t.Context(), RunValueFormat{RunID: "legacy-parent", Format: ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	successor, err := CaptureRunDataBinding(RunDataHeader{RunID: "legacy-parent", Format: LegacyValueFormat, BirthID: "another-birth"})
	if err != nil {
		t.Fatal(err)
	}
	formatOnly, err := WithRunValueFormat(t.Context(), RunValueFormat{RunID: "legacy-parent", Format: LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	otherBirth, err := WithRunDataBinding(formatOnly, successor)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, parent string
		ctx          context.Context
		want         []error
	}{
		{"format-2 parent on a store that births legacy", exactParent.ID, exactBound, []error{ErrBirthRefused}},
		{"parent observed with another format", "legacy-parent", misobserved, []error{ErrChildParentUnreadable, ErrValueFormatChanged}},
		{"parent observed with another birth", "legacy-parent", otherBirth, []error{ErrChildParentUnreadable, ErrRunDataIdentityChanged}},
	} {
		_, err := PrepareRunInvocation(c.ctx, s, NewRunInvocation{Spec: RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: c.parent}})
		for _, want := range c.want {
			if !errors.Is(err, want) {
				t.Errorf("%s: %v, want %v", c.name, err, want)
			}
		}
	}
	if _, err := s.LoadRun(t.Context(), "child"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("a refused child was written: %v", err)
	}
	if child, err := PrepareRunInvocation(legacy.Context, s, NewRunInvocation{Spec: RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: "legacy-parent"}}); err != nil {
		t.Fatalf("child of the observed legacy parent: %v", err)
	} else {
		requireBoundBirth(t, child, "child", "legacy-parent", LegacyValueFormat, HistoricalRunData)
	}
}
