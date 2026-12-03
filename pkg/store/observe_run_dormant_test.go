//go:build !iterion_exact

package store

import (
	"errors"
	"fmt"
	"os"
	"testing"
)

// TestObserveRunKeepsProtocolOneDormant pins the default build, which is
// every release build: the door observes a protocol-1 header but its bound
// load refuses the payload with ErrRunDataCapability, as a bare LoadRun does.
// The build tag of this file selects the expectation; under iterion_exact,
// TestObserveRunReadsProtocolOneABareLoadRefuses reads the run instead.
func TestObserveRunKeepsProtocolOneDormant(t *testing.T) {
	t.Parallel()
	fs, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := fs.CreateRun(t.Context(), "inc", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"id":"inc","birth_id":%q,"format_version":1,"data_protocol":1,"workflow_name":"wf"}`, r.BirthID)
	if err := os.WriteFile(fs.runJSONPath("inc"), []byte(raw), filePerm); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.LoadRun(t.Context(), "inc"); !errors.Is(err, ErrRunDataCapability) {
		t.Fatalf("a bare LoadRun of a protocol-1 run in the default build = %v, want ErrRunDataCapability", err)
	}
	s := &interleavedStore{FilesystemRunStore: fs}
	bound, run, err := ObserveRun(t.Context(), s, "inc")
	if !errors.Is(err, ErrRunDataCapability) || bound != nil || run != nil {
		t.Fatalf("ObserveRun of a protocol-1 run in the default build = (%v, %+v, %v), want ErrRunDataCapability", bound, run, err)
	}
	if len(s.loads) != 1 || !s.loads[0].bound || s.loads[0].binding.Header().Protocol != IncarnationRunData {
		t.Fatalf("the refusal must come from the bound load of the observed protocol-1 header, loads %+v", s.loads)
	}
}
