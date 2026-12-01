package server

import (
	"context"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
	mongostore "github.com/SocialGouv/iterion/pkg/store/mongo"
)

// A cloud launch may send its source without a path (POST /api/runs with no
// file_path): the run records FilePath "" and the source. It resumes on that
// source like any loose `.bot`, by the operator's resume with no body and by
// the retry sweeper. Red when the path-or-source guard runs before the
// recorded source is taken.
func TestResumeOfASourceOnlyCloudLaunchTakesItsRecordedSource(t *testing.T) {
	const recorded = "workflow w:\n  entry: done\n"
	run := &store.Run{ID: "run-so", TenantID: "team-1", Status: store.RunStatusFailedResumable,
		FailureCode: store.FailureCredSlotWait, WorkflowSource: recorded, WorkflowHash: "h1"}

	st := newFakeRetryStore()
	st.claimWins[run.ID] = true
	st.loadRun[run.ID] = run
	s := newRetrySweeperServer(t, st, nil)
	s.cfg.Mode = "cloud"

	_, source, _, err := s.resolveResumeSource(context.Background(), "", "", "", recorded, run)
	if err != nil || source != recorded {
		t.Fatalf("operator resume with no body: source = %q, err %v; want the recorded source", source, err)
	}

	ref := dueRef(run.ID, time.Now().UTC().Add(-time.Minute))
	ref.RetryState.Reason, ref.RetryState.Code = store.RetryReasonCredSlot, string(store.FailureCredSlotWait)
	resumer := &fakeResumer{}
	s.sweepDueRetries(context.Background(), &fakeRetryLister{refs: []mongostore.RetryDueRef{ref}}, resumer, time.Now().UTC())
	if len(resumer.calls) != 1 {
		t.Fatalf("sweeper: %d resume call(s), abandoned %q; want the run resumed", len(resumer.calls), st.abandoned[run.ID])
	}
	if got := resumer.calls[0].Source; got != recorded {
		t.Fatalf("sweeper resumed on %q, want the recorded source", got)
	}
}
