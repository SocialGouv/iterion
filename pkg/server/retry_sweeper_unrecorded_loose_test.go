package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
	mongostore "github.com/SocialGouv/iterion/pkg/store/mongo"
)

// A loose `.bot` whose source was too large to be recorded, launched under a
// path that names a stored bot, is abandoned at its first due with the reason
// named: the sweeper never resumes it on that bot's text, another program.
// Red when the sweeper submits a resume for it.
func TestSweepDueRetries_AnUnrecordedLooseBotUnderABotLabelIsAbandoned(t *testing.T) {
	run := looseBotRun("bots/shared/main.bot")
	run.WorkflowSource = ""
	run.FailureCode = store.FailureCredSlotWait
	st := newFakeRetryStore()
	st.claimWins[run.ID] = true
	st.loadRun[run.ID] = run
	s := newRetrySweeperServer(t, st, nil)
	s.cfg.Mode = "cloud"
	s.botSources = looseBotServer(t).botSources

	ref := dueRef(run.ID, time.Now().UTC().Add(-time.Minute))
	ref.TenantID = run.TenantID
	ref.FilePath = run.FilePath
	ref.RetryState.Reason, ref.RetryState.Code = store.RetryReasonCredSlot, string(store.FailureCredSlotWait)
	resumer := &fakeResumer{}
	s.sweepDueRetries(context.Background(), &fakeRetryLister{refs: []mongostore.RetryDueRef{ref}}, resumer, time.Now().UTC())
	if len(resumer.calls) != 0 {
		c := resumer.calls[0]
		t.Fatalf("sweeper resumed a loose run on %q (bundle %v): a bot its label names, another program", c.Source, c.BotBundle != nil)
	}
	if got := st.abandoned[run.ID]; !strings.Contains(got, "source or a catalog bot is required") {
		t.Fatalf("abandon reason = %q, want the missing source named", got)
	}
}
