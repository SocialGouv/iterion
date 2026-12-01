package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
	mongostore "github.com/SocialGouv/iterion/pkg/store/mongo"
)

// A cloud launch that sent its source without a path records FilePath "".
// A resume needs a path (runview.Resume refuses an empty one), so the sweeper
// cannot resume it: it abandons the run at its first due, with the reason
// named, rather than re-arming a resume that fails the same way until its
// attempts are spent. Red when the sweeper re-arms such a run.
func TestSweepDueRetries_ASourceOnlyCloudLaunchIsAbandonedWithItsReason(t *testing.T) {
	run := &store.Run{ID: "run-so", TenantID: "team-1", Status: store.RunStatusFailedResumable,
		FailureCode: store.FailureCredSlotWait, WorkflowSource: "workflow w:\n  entry: done\n", WorkflowHash: "h1"}
	st := newFakeRetryStore()
	st.claimWins[run.ID] = true
	st.loadRun[run.ID] = run
	s := newRetrySweeperServer(t, st, nil)
	s.cfg.Mode = "cloud"

	ref := dueRef(run.ID, time.Now().UTC().Add(-time.Minute))
	ref.FilePath = run.FilePath
	ref.RetryState.Reason, ref.RetryState.Code = store.RetryReasonCredSlot, string(store.FailureCredSlotWait)
	resumer := &fakeResumer{}
	s.sweepDueRetries(context.Background(), &fakeRetryLister{refs: []mongostore.RetryDueRef{ref}}, resumer, time.Now().UTC())
	if len(resumer.calls) != 0 {
		t.Fatalf("sweeper submitted %d resume(s) of a run with no path; runview.Resume refuses an empty file_path", len(resumer.calls))
	}
	if _, rearmed := st.rearmed[run.ID]; rearmed {
		t.Fatal("sweeper re-armed a source-only launch: every later due fails the same way")
	}
	if got := st.abandoned[run.ID]; !strings.Contains(got, "file_path or source is required") {
		t.Fatalf("abandon reason = %q, want the missing path named", got)
	}
}
