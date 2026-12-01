package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
	mongostore "github.com/SocialGouv/iterion/pkg/store/mongo"
)

// A parked inline-source cloud launch (a `.bot` uploaded at launch: the CLI's
// `runs launch file.bot`, the API's file path with its source) names no bot,
// and its file path is one the server pod cannot open. Its retry resumes on
// the source the launch recorded on the run document, as an operator's resume
// does, whether it waits for a credential slot or for a provider usage
// window. Red when the sweeper resolves the program without that recorded
// source: the retry is abandoned with "source or a catalog bot is required".
func TestSweepDueRetries_AParkedInlineCloudLaunchResumesOnItsRecordedSource(t *testing.T) {
	const recorded = "workflow w:\n  entry: done\n"
	const clientPath = "/home/someone/elsewhere/main.bot"
	parks := map[string]struct {
		reason string
		code   store.FailureCode
	}{
		"credential slot": {store.RetryReasonCredSlot, store.FailureCredSlotWait},
		"usage window":    {store.RetryReasonUsageWindow, store.FailureUsageLimitBlocked},
	}
	for name, park := range parks {
		t.Run(name, func(t *testing.T) {
			st := newFakeRetryStore()
			st.claimWins["run-inline"] = true
			s := newRetrySweeperServer(t, st, nil)
			s.cfg.Mode = "cloud"
			st.loadRun["run-inline"] = &store.Run{
				ID:             "run-inline",
				TenantID:       "team-1",
				Status:         store.RunStatusFailedResumable,
				FailureCode:    park.code,
				FilePath:       clientPath,
				WorkflowSource: recorded,
				WorkflowHash:   "h1",
			}
			ref := dueRef("run-inline", time.Now().UTC().Add(-time.Minute))
			ref.FilePath = clientPath
			ref.RetryState.Reason, ref.RetryState.Code = park.reason, string(park.code)
			resumer := &fakeResumer{}
			s.sweepDueRetries(context.Background(), &fakeRetryLister{refs: []mongostore.RetryDueRef{ref}}, resumer, time.Now().UTC())

			if reason, ok := st.abandoned["run-inline"]; ok {
				t.Fatalf("the retry was abandoned (%q): an inline-source cloud launch resumes on its recorded source", reason)
			}
			if len(resumer.calls) != 1 {
				t.Fatalf("Resume called %d times, want 1", len(resumer.calls))
			}
			call := resumer.calls[0]
			if call.Source != recorded {
				t.Fatalf("resume source = %q, want the source the launch recorded (%q)", call.Source, recorded)
			}
			if !strings.HasSuffix(call.FilePath, "main.bot") {
				t.Fatalf("resume file path = %q, want the server's copy of the recorded source", call.FilePath)
			}
			if call.Frozen != nil {
				t.Fatal("the resume carries a frozen program: a run that never started has none to re-admit")
			}
		})
	}
}
