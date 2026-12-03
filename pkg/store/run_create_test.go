package store

import (
	"context"
	"errors"
	"os"
	"testing"
)

type legacyBirthStore struct {
	RunStore
	calls int
}

func (s *legacyBirthStore) CreateRun(_ context.Context, id, w string, in map[string]any) (*Run, error) {
	s.calls++
	return &Run{ID: id, WorkflowName: w, Inputs: in, FormatVersion: 1}, nil
}

type formattedBirthStore struct {
	RunStore
	seen []RunCreateSpec
}

func (s *formattedBirthStore) CreateRunWithValueFormat(_ context.Context, spec RunCreateSpec) (*Run, error) {
	s.seen = append(s.seen, spec)
	return &Run{ID: spec.ID, ParentRunID: spec.ParentRunID, FormatVersion: int(spec.Format)}, nil
}

type birthUnwrapper struct {
	RunStore
	inner RunStore
}

func (s birthUnwrapper) Unwrap() RunStore { return s.inner }
func TestRunCreateCapabilityAndLegacyFallback(t *testing.T) {
	t.Parallel()
	legacy := &legacyBirthStore{}
	if _, e := CreateRunWithValueFormat(t.Context(), legacy, RunCreateSpec{ID: "r"}); e != nil || legacy.calls != 1 {
		t.Fatal(legacy.calls, e)
	}
	for _, spec := range []RunCreateSpec{{ID: "r", Format: 2}, {ID: "r", Format: 99}, {ID: "r", ParentRunID: "p"}, {ID: "r", Status: RunStatusQueued}, {ID: "r", FilePath: "main.bot"}} {
		if _, e := CreateRunWithValueFormat(t.Context(), legacy, spec); e == nil {
			t.Fatal(spec)
		}
	}
	if legacy.calls != 1 {
		t.Fatal("refused birth invoked legacy writer")
	}
	capable := &formattedBirthStore{}
	wrapped := birthUnwrapper{inner: capable}
	spec := RunCreateSpec{ID: "child", ParentRunID: "p", Format: 2, Status: RunStatusQueued, FilePath: "main.bot", BotID: "b"}
	r, e := CreateRunWithValueFormat(t.Context(), wrapped, spec)
	if e != nil || r.ParentRunID != "p" || len(capable.seen) != 1 || capable.seen[0].FilePath != "main.bot" {
		t.Fatal(r, capable.seen, e)
	}
}
func TestRunCreateValidatesBeforeCapability(t *testing.T) {
	t.Parallel()
	s := &formattedBirthStore{}
	for _, spec := range []RunCreateSpec{{Format: 2}, {ID: "r", Format: 99}, {ID: "r", Format: 1, Status: RunStatusFinished}} {
		if _, e := CreateRunWithValueFormat(t.Context(), s, spec); e == nil {
			t.Fatal(spec)
		}
	}
	ctx, e := WithRunValueFormat(t.Context(), RunValueFormat{"parent", 2})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = CreateRunWithValueFormat(ctx, s, RunCreateSpec{ID: "child", Format: 2}); !errors.Is(e, ErrValueFormatChanged) {
		t.Fatal(e)
	}
	if len(s.seen) != 0 {
		t.Fatal("invalid request reached creator")
	}
}

// The historical fallback births protocol 0 only, in every build: a protocol
// it cannot store is refused, never born protocol 0 through CreateRun. A
// creator capability receives protocol 1 where this build admits it, the
// iterion_exact build, and nowhere else.
func TestRunCreateDataProtocolAdmissionStaysClosed(t *testing.T) {
	t.Parallel()
	admitted := QualifyIncarnation() == nil
	legacy, capable := &legacyBirthStore{}, &formattedBirthStore{}
	for _, protocol := range []RunDataProtocol{IncarnationRunData, -1, 2} {
		want := ErrUnsupportedRunDataProtocol
		if protocol == IncarnationRunData {
			want = ErrRunDataCapability
		}
		spec := RunCreateSpec{ID: "r", DataProtocol: protocol}
		if _, err := CreateRunWithValueFormat(t.Context(), legacy, spec); !errors.Is(err, want) {
			t.Fatalf("fallback, protocol %d: %v, want %v", protocol, err, want)
		}
		_, err := CreateRunWithValueFormat(t.Context(), capable, spec)
		if protocol == IncarnationRunData && admitted {
			if err != nil {
				t.Fatalf("creator, protocol 1 in the iterion_exact build: %v", err)
			}
		} else if !errors.Is(err, want) {
			t.Fatalf("creator, protocol %d: %v, want %v", protocol, err, want)
		}
	}
	if legacy.calls != 0 {
		t.Fatal("a protocol the fallback cannot store reached CreateRun")
	}
	want := 0
	if admitted {
		want = 1
	}
	if len(capable.seen) != want || want == 1 && capable.seen[0].DataProtocol != IncarnationRunData {
		t.Fatalf("creator saw %+v, want %d protocol-1 request", capable.seen, want)
	}
}

// A protocol-1 filesystem birth is refused before publication where this
// build refuses protocol 1, and born, direct and reserved, where it admits it
// (the explicit binding a store that births legacy honours).
func TestFilesystemDataProtocolBirthRefusesBeforePublication(t *testing.T) {
	t.Parallel()
	admitted := QualifyIncarnation() == nil
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"direct", "reserved"} {
		spec := RunCreateSpec{ID: id, DataProtocol: IncarnationRunData}
		if id == "direct" {
			_, err = s.CreateRunWithValueFormat(t.Context(), spec)
		} else {
			ctx, e := WithRunValueFormat(t.Context(), RunValueFormat{RunID: spec.ID, Format: LegacyValueFormat})
			if e != nil {
				t.Fatal(e)
			}
			reservation, e := s.BeginRunBirth(ctx, spec.ID)
			if e != nil {
				t.Fatal(e)
			}
			_, err = reservation.Publish(ctx, spec)
			if e = reservation.Unlock(); e != nil {
				t.Fatal(e)
			}
		}
		if admitted {
			if err != nil {
				t.Fatalf("%s protocol-1 birth in the iterion_exact build: %v", id, err)
			}
			r, e := s.LoadRun(incarnationBound(t, s, id), id)
			if e != nil || r.DataProtocol != IncarnationRunData || r.BirthID == "" {
				t.Fatalf("%s protocol-1 birth reads %+v, %v", id, r, e)
			}
			continue
		}
		if !errors.Is(err, ErrRunDataCapability) {
			t.Fatalf("%s: %v, want ErrRunDataCapability", id, err)
		}
		if _, err = s.LoadRun(t.Context(), spec.ID); !errors.Is(err, ErrRunNotFound) {
			t.Fatalf("%s refusal published a shell: %v", id, err)
		}
	}
}

// incarnationBound returns a context bound to the header run id carries on
// disk, read without a binding (RunDataHeaderFromJSON).
func incarnationBound(t *testing.T, s *FilesystemRunStore, id string) context.Context {
	t.Helper()
	raw, err := os.ReadFile(s.runJSONPath(id))
	if err != nil {
		t.Fatal(err)
	}
	h, err := RunDataHeaderFromJSON(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	b, err := CaptureRunDataBinding(h)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := WithRunValueFormat(t.Context(), RunValueFormat{RunID: id, Format: h.Format})
	if err != nil {
		t.Fatal(err)
	}
	if ctx, err = WithRunDataBinding(ctx, b); err != nil {
		t.Fatal(err)
	}
	return ctx
}
