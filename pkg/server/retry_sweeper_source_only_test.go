package server

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
	mongostore "github.com/SocialGouv/iterion/pkg/store/mongo"
)

// resumeCapturingPublisher is the cloud publisher of a run service under
// test. The cloud publisher persists the run at its launch, so this one
// records what it records for a launch from the source alone — no path, the
// source, the identity hash it compiled — and hands the run nothing to run.
// It records each resume the service submits.
type resumeCapturingPublisher struct {
	countingPublisher
	rs store.RunStore

	mu    sync.Mutex
	calls int
	spec  runview.ResumeSpec
}

func (p *resumeCapturingPublisher) SubmitLaunch(ctx context.Context, runID string, spec runview.LaunchSpec, wf *ir.Workflow, cs *runview.CompiledSource) (runview.LaunchSubmission, error) {
	if _, err := p.rs.CreateRun(ctx, runID, wf.Name, nil); err != nil {
		return runview.LaunchSubmission{}, err
	}
	run, err := p.rs.LoadRun(ctx, runID)
	if err != nil {
		return runview.LaunchSubmission{}, err
	}
	run.FilePath, run.WorkflowSource, run.WorkflowHash = spec.FilePath, spec.Source, cs.Hash
	if err := p.rs.SaveRun(ctx, run); err != nil {
		return runview.LaunchSubmission{}, err
	}
	return runview.LaunchSubmission{}, nil
}

func (p *resumeCapturingPublisher) SubmitResume(_ context.Context, spec runview.ResumeSpec, _ *ir.Workflow, _ *runview.CompiledSource) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.spec = spec
	return nil
}

// A cloud launch may send its source without a path: the run records
// FilePath "" and its source (#3924). Such a run resumes on that recorded
// source. The sweeper hands the real run service the source the launch
// recorded, and the service resumes the run: its guards accept a source
// with no path, as its launch does. Before, the sweeper abandoned the run at
// its first due with "file_path or source is required". The real service is
// the resumer: with only the resolver's guard moved, the resume failed at
// every due until the attempts were spent, which a fake resumer cannot show.
// Red when the sweeper abandons or re-arms the run, or hands the service no
// source.
func TestSweepDueRetries_ASourceOnlyCloudLaunchIsResumedOnItsRecordedSource(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pub := &resumeCapturingPublisher{rs: rs}
	svc := newTestRunviewService(t, "", runview.WithStore(rs), runview.WithLaunchPublisher(pub))
	const id = "run-source-only"
	source := "workflow w:\n  entry: done\n  sandbox: none\n  worktree: none\n"
	if _, err := svc.Launch(context.Background(), runview.LaunchSpec{RunID: id, Source: source}); err != nil {
		t.Fatalf("a launch from the source alone: %v", err)
	}
	launched, err := rs.LoadRun(context.Background(), id)
	if err != nil || launched.FilePath != "" || launched.WorkflowSource != source {
		t.Fatalf("the launch recorded path %q and source %q; want no path and its source (%v)", launched.FilePath, launched.WorkflowSource, err)
	}
	if err := rs.FailRunResumable(context.Background(), id, nil, "parked on a credential slot", store.FailureCredSlotWait); err != nil {
		t.Fatalf("park the run: %v", err)
	}
	run, err := rs.LoadRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	st := newFakeRetryStore()
	st.claimWins[run.ID] = true
	st.loadRun[run.ID] = run
	s := newRetrySweeperServer(t, st, nil)
	s.cfg.Mode = "cloud"

	ref := dueRef(run.ID, time.Now().UTC().Add(-time.Minute))
	ref.FilePath = run.FilePath
	ref.RetryState.Reason, ref.RetryState.Code = store.RetryReasonCredSlot, string(store.FailureCredSlotWait)
	s.sweepDueRetries(context.Background(), &fakeRetryLister{refs: []mongostore.RetryDueRef{ref}}, svc, time.Now().UTC())

	pub.mu.Lock()
	calls, spec := pub.calls, pub.spec
	pub.mu.Unlock()
	if calls != 1 || spec.Source != source || spec.FilePath != "" {
		t.Fatalf("the run service submitted %d resume(s) (source %q, path %q), want one on the recorded source and no path", calls, spec.Source, spec.FilePath)
	}
	if got := st.abandoned[run.ID]; got != "" {
		t.Fatalf("the sweeper abandoned a run its service resumes: %q", got)
	}
	if _, rearmed := st.rearmed[run.ID]; rearmed {
		t.Fatal("the sweeper re-armed a run its service resumed")
	}
	// The status write of a resume is the publisher's, as at the launch: the
	// service's own part ends at the submission asserted above.
}

// A path is still required of a run that has no recorded source either: a
// cloud launch from before the source was recorded has nothing to resume on.
func TestSweepDueRetries_ACloudLaunchWithNeitherPathNorSourceIsAbandoned(t *testing.T) {
	run := &store.Run{ID: "run-neither", TenantID: "team-1", Status: store.RunStatusFailedResumable,
		FailureCode: store.FailureCredSlotWait}
	st := newFakeRetryStore()
	st.claimWins[run.ID] = true
	st.loadRun[run.ID] = run
	s := newRetrySweeperServer(t, st, nil)
	s.cfg.Mode = "cloud"

	ref := dueRef(run.ID, time.Now().UTC().Add(-time.Minute))
	ref.FilePath = run.FilePath
	resumer := &fakeResumer{}
	s.sweepDueRetries(context.Background(), &fakeRetryLister{refs: []mongostore.RetryDueRef{ref}}, resumer, time.Now().UTC())
	if len(resumer.calls) != 0 {
		t.Fatalf("sweeper submitted %d resume(s) of a run with neither path nor source", len(resumer.calls))
	}
	if got := st.abandoned[run.ID]; !strings.Contains(got, "file_path or source is required") {
		t.Fatalf("abandon reason = %q, want the missing path and source named", got)
	}
}
