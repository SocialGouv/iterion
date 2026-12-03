//go:build !iterion_exact

package store

import (
	"errors"
	"fmt"
	"os"
	"testing"
)

// TestFilesystemReverseQueriesKeepProtocolOneDormant pins the default build,
// which is every release build: the reverse-query scan observes a protocol-1
// header, its bound load refuses the payload with ErrRunDataCapability as a
// bare LoadRun does, so the run is skipped by a best-effort view and fails a
// strict one, exactly as before the scan read through the door. Under
// iterion_exact, TestFilesystemReverseQueriesListExactRuns lists it instead.
func TestFilesystemReverseQueriesKeepProtocolOneDormant(t *testing.T) {
	t.Parallel()
	fs, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := fs.CreateRun(ctx, "parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	const pr = "https://forge.example/org/repo/pull/7"
	r, err := fs.CreateChildRun(ctx, "inc", "wf", "parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"id":"inc","birth_id":%q,"format_version":1,"data_protocol":1,"workflow_name":"wf","parent_run_id":"parent","inputs":{"pr_url":%q},"created_at":"2026-12-01T00:00:00Z"}`, r.BirthID, pr)
	if err := os.WriteFile(fs.runJSONPath("inc"), []byte(raw), filePerm); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.LoadRun(ctx, "inc"); !errors.Is(err, ErrRunDataCapability) {
		t.Fatalf("fixture: a bare LoadRun of a protocol-1 run in the default build = %v, want ErrRunDataCapability", err)
	}
	if ids, err := fs.ListChildRuns(ctx, "parent"); err != nil || len(ids) != 0 {
		t.Fatalf("ListChildRuns over a protocol-1 child in the default build = %v, %v; want it skipped", ids, err)
	}
	if ids, err := fs.ListRunsForPR(ctx, pr); !errors.Is(err, ErrRunDataCapability) {
		t.Fatalf("strict ListRunsForPR over a protocol-1 run in the default build = %v, %v; want ErrRunDataCapability", ids, err)
	}
}
