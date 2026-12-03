package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
)

// WriterFenceRow calls one run-data mutator on the run named FenceRun through
// the pkg/store interface that declares the method, so one row serves every
// backend. The arguments pass the method's own validation: the refusal the
// row observes is the store's answer about the run, not about its input.
type WriterFenceRow struct {
	Name string
	Call func(ctx context.Context, s any) error
}

// FenceRun is the run every WriterFenceRow addresses.
const FenceRun = "fenced"

// FenceBirthRun is the unused run ID the CreateRunWithValueFormat row asks to
// be born with an explicit protocol-1 binding.
const FenceBirthRun = "new-protocol-one"

func via[T any](s any) (T, error) {
	v, ok := s.(T)
	if !ok {
		var zero T
		return zero, fmt.Errorf("storetest: %T does not implement %T", s, &zero)
	}
	return v, nil
}

// row builds a WriterFenceRow from a call on the interface T.
func row[T any](name string, call func(ctx context.Context, s T) error) WriterFenceRow {
	return WriterFenceRow{Name: name, Call: func(ctx context.Context, s any) error {
		v, err := via[T](s)
		if err != nil {
			return err
		}
		return call(ctx, v)
	}}
}

// formatBound carries the original value format the invocation-scoped PID
// methods require before they read the run.
func formatBound(ctx context.Context) (context.Context, error) {
	return store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: FenceRun, Format: store.LegacyValueFormat})
}

// WriterFenceRows is one row per run-data mutator of the pkg/store store
// interfaces, minus the exemptions the writer-fence test names.
func WriterFenceRows() []WriterFenceRow {
	now := time.Now().UTC()
	queuedAt := store.QueuedFlipAt(now)
	claim := store.ToolApprovalClaim{InteractionID: "approval", Token: "token"}
	cp := &store.Checkpoint{NodeID: "node"}
	pending := &store.Checkpoint{NodeID: "node", InteractionID: "pending"}
	authority := store.RunExecutionAuthority{RunID: FenceRun, Epoch: "epoch"}
	return []WriterFenceRow{
		row("AbandonRunRetry", func(ctx context.Context, s store.RunRetryStore) error {
			_, err := s.AbandonRunRetry(ctx, FenceRun, "reason", now)
			return err
		}),
		row("AcquireRunExecutionIf", func(ctx context.Context, s store.RunExecutionStore) error {
			_, _, err := s.AcquireRunExecutionIf(ctx, FenceRun, store.RunExecutionExpectation{Status: store.RunStatusQueued, QueuedAt: &queuedAt}, store.ExecutionResume)
			return err
		}),
		row("AddWatchedIssues", func(ctx context.Context, s store.RunStore) error {
			_, err := s.AddWatchedIssues(ctx, FenceRun, []string{"issue"})
			return err
		}),
		row("AnswerInteractionCAS", func(ctx context.Context, s store.InteractionAnswerCAS) error {
			_, err := s.AnswerInteractionCAS(ctx, FenceRun, "interaction", map[string]any{"a": "b"})
			return err
		}),
		row("AnswerRunProbe", func(ctx context.Context, s store.RunProbeAnswerStore) error {
			_, err := s.AnswerRunProbe(ctx, FenceRun, now)
			return err
		}),
		row("AppendEvent", func(ctx context.Context, s store.RunStore) error {
			_, err := s.AppendEvent(ctx, FenceRun, store.Event{Type: store.EventRunStarted})
			return err
		}),
		row("AppendPlanSnapshot", func(ctx context.Context, s store.PlanStore) error {
			_, _, err := s.AppendPlanSnapshot(ctx, FenceRun, store.PlanSnapshot{})
			return err
		}),
		row("AppendQueuedMessage", func(ctx context.Context, s store.RunStore) error {
			return s.AppendQueuedMessage(ctx, FenceRun, store.QueuedUserMessage{ID: "m2", Text: "x"})
		}),
		row("AppendQueuedMessageOnce", func(ctx context.Context, s store.QueuedMessageInsertOnceStore) error {
			_, err := s.AppendQueuedMessageOnce(ctx, FenceRun, store.QueuedUserMessage{ID: "m3", Text: "x"})
			return err
		}),
		row("AppendRunLog", func(ctx context.Context, s store.RunLogStore) error {
			return s.AppendRunLog(ctx, FenceRun, int64(len("log\n")), []byte("more\n"))
		}),
		row("AppendRunNote", func(ctx context.Context, s store.RunNoteStore) error {
			_, err := s.AppendRunNote(ctx, FenceRun, store.RunNote{Body: "note"})
			return err
		}),
		row("BeginCapacityTransit", func(ctx context.Context, s store.CapacityTransitStore) error {
			_, err := s.BeginCapacityTransit(ctx, FenceRun, store.CapacityTransit{Until: now.Add(time.Hour)})
			return err
		}),
		row("ClaimMerge", func(ctx context.Context, s store.RunStore) error {
			_, _, _, err := s.ClaimMerge(ctx, FenceRun, now, store.ExpectedBirth{})
			return err
		}),
		row("ClaimQueuedRunIfAttempt", func(ctx context.Context, s store.QueuedAttemptClaimer) error {
			_, err := s.ClaimQueuedRunIfAttempt(ctx, FenceRun, now)
			return err
		}),
		row("ClaimResumeWithCodemodeQuota", func(ctx context.Context, s store.CodemodeQuotaResumeClaimer) error {
			_, err := s.ClaimResumeWithCodemodeQuota(ctx, FenceRun, store.CodemodeQuotaResumeClaim{ExpectedStatus: store.RunStatusQueued, ExpectedVersion: 1, QueuedAt: queuedAt}, store.CodemodeScratchLimits{Entries: 8, Bytes: 4096})
			return err
		}),
		row("ClaimRouteDecision", func(ctx context.Context, s store.RouteDecisionStore) error {
			_, _, err := s.ClaimRouteDecision(ctx, store.RouteDecision{RunID: FenceRun, OutcomeSeq: 2}, now)
			return err
		}),
		row("ClaimRunRetry", func(ctx context.Context, s store.RunRetryStore) error {
			_, err := s.ClaimRunRetry(ctx, FenceRun, now)
			return err
		}),
		row("ClaimToolApprovalResume", func(ctx context.Context, s store.ToolApprovalSpender) error {
			_, err := s.ClaimToolApprovalResume(ctx, FenceRun, claim, store.RunStatusPausedWaitingHuman, 1)
			return err
		}),
		row("ClearRunRetry", func(ctx context.Context, s store.RunRetryStore) error {
			return s.ClearRunRetry(ctx, FenceRun)
		}),
		row("ClearSubbotChild", func(ctx context.Context, s store.RunStore) error {
			return s.ClearSubbotChild(ctx, FenceRun, "child-key")
		}),
		row("CommitToolApprovalContinuation", func(ctx context.Context, s store.ToolApprovalSpender) error {
			_, err := s.CommitToolApprovalContinuation(ctx, FenceRun, claim, cp)
			return err
		}),
		row("CreateChildRun", func(ctx context.Context, s store.ParentedRunCreator) error {
			_, err := s.CreateChildRun(ctx, "child-of-fenced", "wf", FenceRun, nil)
			return err
		}),
		row("CreateQueuedRun", func(ctx context.Context, s store.QueuedRunCreator) error {
			_, err := s.CreateQueuedRun(ctx, FenceRun, "wf", "main.bot", "bot", nil)
			return err
		}),
		row("CreateRun", func(ctx context.Context, s store.RunStore) error {
			_, err := s.CreateRun(ctx, FenceRun, "wf", nil)
			return err
		}),
		row("CreateRunWithValueFormat", func(ctx context.Context, s store.RunValueFormatCreator) error {
			_, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: FenceBirthRun, WorkflowName: "wf", Format: store.LegacyValueFormat, DataProtocol: store.IncarnationRunData})
			return err
		}),
		row("DelayRunRetry", func(ctx context.Context, s store.RunRetryStore) error {
			_, err := s.DelayRunRetry(ctx, FenceRun, now, now.Add(time.Hour), "", "")
			return err
		}),
		row("DeleteBackendSession", func(ctx context.Context, s store.BackendSessionStore) error {
			return s.DeleteBackendSession(ctx, FenceRun, "session")
		}),
		row("DeleteRun", func(ctx context.Context, s store.RunStore) error {
			return s.DeleteRun(ctx, FenceRun)
		}),
		row("DeleteRunAttachments", func(ctx context.Context, s store.RunStore) error {
			return s.DeleteRunAttachments(ctx, FenceRun)
		}),
		row("DeleteScratchBank", func(ctx context.Context, s store.ScratchBankStore) error {
			return s.DeleteScratchBank(ctx, FenceRun)
		}),
		row("EndCapacityTransit", func(ctx context.Context, s store.CapacityTransitStore) error {
			_, err := s.EndCapacityTransit(ctx, FenceRun, now, "")
			return err
		}),
		row("EnsureRunFilesDir", func(ctx context.Context, s store.RunFilesStore) error {
			_, err := s.EnsureRunFilesDir(ctx, FenceRun)
			return err
		}),
		row("FailOwnedToolApproval", func(ctx context.Context, s store.ToolApprovalSpender) error {
			_, err := s.FailOwnedToolApproval(ctx, FenceRun, claim, cp, "reason", "")
			return err
		}),
		row("FailQueuedRunIfAttempt", func(ctx context.Context, s store.QueuedAttemptStore) error {
			_, err := s.FailQueuedRunIfAttempt(ctx, FenceRun, "err", now, store.RunOutcomeMeta{})
			return err
		}),
		row("FailRunResumable", func(ctx context.Context, s store.RunStore) error {
			return s.FailRunResumable(ctx, FenceRun, cp, "err", "")
		}),
		row("FailRunTerminal", func(ctx context.Context, s store.RunStore) error {
			return s.FailRunTerminal(ctx, FenceRun, cp, "err", "")
		}),
		row("FinishResumePauseHandoff", func(ctx context.Context, s store.ResumePauseHandoffStore) error {
			_, err := s.FinishResumePauseHandoff(ctx, FenceRun, "handoff", cp)
			return err
		}),
		row("FinishRouteDecision", func(ctx context.Context, s store.RouteDecisionStore) error {
			return s.FinishRouteDecision(ctx, FenceRun, 1, store.RouteDecisionSucceeded, "")
		}),
		row("FlipAcknowledgedRevisionToQueued", func(ctx context.Context, s store.RevisionQueuedFlipper) error {
			_, _, err := s.FlipAcknowledgedRevisionToQueued(ctx, FenceRun, store.RunStatusRunning, now, 1)
			return err
		}),
		row("FlipRevisionToQueued", func(ctx context.Context, s store.RevisionQueuedFlipper) error {
			_, _, err := s.FlipRevisionToQueued(ctx, FenceRun, store.RunStatusRunning, now, 1)
			return err
		}),
		row("FlipToQueued", func(ctx context.Context, s store.QueuedFlipper) error {
			_, _, err := s.FlipToQueued(ctx, FenceRun, store.RunStatusRunning, now)
			return err
		}),
		row("GrantOwnedToolPermission", func(ctx context.Context, s store.ToolApprovalSpender) error {
			_, err := s.GrantOwnedToolPermission(ctx, FenceRun, claim, map[string][]string{"tool": {"x"}})
			return err
		}),
		row("ParkResumePauseHandoff", func(ctx context.Context, s store.ResumePauseHandoffStore) error {
			_, err := s.ParkResumePauseHandoff(ctx, FenceRun, "handoff", "reason", nil)
			return err
		}),
		row("ParkRunOnCapacity", func(ctx context.Context, s store.CapacityParker) error {
			_, _, err := s.ParkRunOnCapacity(ctx, FenceRun, store.CapacityPark{From: store.RunStatusQueued, ExactQueuedAt: queuedAt, Code: store.FailureCredSlotWait, Error: "parked", Reason: store.RetryReasonCredSlot, RetryAfter: now.Add(time.Hour)})
			return err
		}),
		row("PatchRunBudgetOverrides", func(ctx context.Context, s store.RunBudgetOverridesPatcher) error {
			return s.PatchRunBudgetOverrides(ctx, FenceRun, &store.RunBudgetOverrides{})
		}),
		row("PatchRunPermissionGrants", func(ctx context.Context, s store.RunStore) error {
			return s.PatchRunPermissionGrants(ctx, FenceRun, map[string][]string{"tool": {"x"}})
		}),
		row("PatchRunSteering", func(ctx context.Context, s store.RunStore) error {
			return s.PatchRunSteering(ctx, FenceRun, map[string]int{"loop": 2}, nil)
		}),
		row("PauseRun", func(ctx context.Context, s store.RunStore) error {
			return s.PauseRun(ctx, FenceRun, cp)
		}),
		row("PullRunRetry", func(ctx context.Context, s store.RunRetryStore) error {
			_, err := s.PullRunRetry(ctx, FenceRun, now, now.Add(time.Minute))
			return err
		}),
		row("PutBackendSession", func(ctx context.Context, s store.BackendSessionStore) error {
			return s.PutBackendSession(ctx, FenceRun, "session", []byte("blob"))
		}),
		row("PutCodemodeScratch", func(ctx context.Context, s store.CodemodeScratchStore) error {
			return s.PutCodemodeScratch(ctx, FenceRun, "key", json.RawMessage(`1`), store.CodemodeScratchLimits{})
		}),
		row("PutRunDiffBlob", func(ctx context.Context, s store.RunDiffBlobStore) error {
			return s.PutRunDiffBlob(ctx, FenceRun, "ref", []byte("diff"))
		}),
		row("PutScratchBank", func(ctx context.Context, s store.ScratchBankStore) error {
			return s.PutScratchBank(ctx, FenceRun, bytes.NewReader([]byte("bank")), 4)
		}),
		row("RearmProbedRunRetry", func(ctx context.Context, s store.RunRetryStore) error {
			_, err := s.RearmProbedRunRetry(ctx, FenceRun, now.Add(time.Hour), now.Add(time.Hour))
			return err
		}),
		row("ReclaimResumePauseHandoff", func(ctx context.Context, s store.ResumePauseHandoffStore) error {
			_, err := s.ReclaimResumePauseHandoff(ctx, FenceRun, "old", "new", store.RunStatusQueued, 1, queuedAt)
			return err
		}),
		row("RecordAttempt", func(ctx context.Context, s store.AttemptStore) error {
			_, err := s.RecordAttempt(ctx, FenceRun, &store.AttemptSnapshot{})
			return err
		}),
		row("RecordNodeServed", func(ctx context.Context, s store.RunStore) error {
			return s.RecordNodeServed(ctx, FenceRun, "node", store.NodeServed{})
		}),
		row("RecordOutputCorrectionReceipt", func(ctx context.Context, s store.OutputCorrectionCASStore) error {
			_, err := s.RecordOutputCorrectionReceipt(ctx, FenceRun, store.OutputCorrectionReceiptTarget{}, store.OutputCorrectionReceipt{})
			return err
		}),
		row("RecordPreEngineRefusal", func(ctx context.Context, s store.PreEngineRefusalRecorder) error {
			_, err := s.RecordPreEngineRefusal(ctx, FenceRun, store.PreEngineRefusalRequest{Phase: "admission", Code: store.FailureUsageLimitBlocked, Message: "refused", Disposition: store.PreEngineRetryPending, PublishedAt: now})
			return err
		}),
		row("ReleaseQueuedRunIfAttempt", func(ctx context.Context, s store.QueuedResumeReleaser) error {
			_, err := s.ReleaseQueuedRunIfAttempt(ctx, FenceRun, store.RunStatusFailedResumable, "err", now, store.RunOutcomeMeta{})
			return err
		}),
		row("ReleaseRunRetry", func(ctx context.Context, s store.RunRetryStore) error {
			_, err := s.ReleaseRunRetry(ctx, FenceRun, now, now, "operator")
			return err
		}),
		row("RemoveAttachment", func(ctx context.Context, s store.RunStore) error {
			return s.RemoveAttachment(ctx, FenceRun, "a.txt")
		}),
		row("RemovePIDFile", func(_ context.Context, s store.PIDStore) error {
			return s.RemovePIDFile(FenceRun)
		}),
		row("RemovePIDFileContext", func(ctx context.Context, s store.ContextPIDStore) error {
			bound, err := formatBound(ctx)
			if err != nil {
				return err
			}
			return s.RemovePIDFileContext(bound, FenceRun)
		}),
		row("RemovePIDFileIfContext", func(ctx context.Context, s store.ContextPIDStore) error {
			bound, err := formatBound(ctx)
			if err != nil {
				return err
			}
			_, err = s.RemovePIDFileIfContext(bound, FenceRun, os.Getpid())
			return err
		}),
		row("RemoveWatchedIssues", func(ctx context.Context, s store.RunStore) error {
			_, err := s.RemoveWatchedIssues(ctx, FenceRun, []string{"watched"})
			return err
		}),
		row("ReplaceResumePauseHandoff", func(ctx context.Context, s store.ResumePauseHandoffStore) error {
			_, err := s.ReplaceResumePauseHandoff(ctx, FenceRun, "handoff", pending)
			return err
		}),
		row("ReserveInitialUsageIf", func(ctx context.Context, s store.ObservedExecutionStore) error {
			_, err := s.ReserveInitialUsageIf(ctx, FenceRun, authority, store.OutputCorrectionReservation{})
			return err
		}),
		row("RevertQueuedFlip", func(ctx context.Context, s store.QueuedFlipper) error {
			_, err := s.RevertQueuedFlip(ctx, FenceRun, store.QueuedFlip{At: queuedAt, Prior: store.QueuedFlipPrior{Status: store.RunStatusFailedResumable}}, "err")
			return err
		}),
		row("SaveCheckpoint", func(ctx context.Context, s store.RunStore) error {
			return s.SaveCheckpoint(ctx, FenceRun, cp)
		}),
		row("SaveParkedLaunchRun", func(ctx context.Context, s store.CapacityParker) error {
			return s.SaveParkedLaunchRun(ctx, &store.Run{ID: FenceRun, WorkflowName: "wf", Status: store.RunStatusFailedResumable, FailureCode: store.FailureCredSlotWait, QueuedAt: &queuedAt}, store.CapacityPark{From: store.RunStatusQueued, ExactQueuedAt: queuedAt, Code: store.FailureCredSlotWait, Error: "parked", Reason: store.RetryReasonCredSlot, RetryAfter: now.Add(time.Hour)})
		}),
		row("SaveRun", func(ctx context.Context, s store.RunStore) error {
			return s.SaveRun(ctx, &store.Run{ID: FenceRun, WorkflowName: "wf", Status: store.RunStatusRunning})
		}),
		row("SaveRunGitMeta", func(ctx context.Context, s store.RunGitMetaStore) error {
			return s.SaveRunGitMeta(ctx, FenceRun, &store.RunGitMeta{})
		}),
		row("ScheduleRunRetry", func(ctx context.Context, s store.RunRetryStore) error {
			_, _, err := s.ScheduleRunRetry(ctx, FenceRun, now.Add(time.Hour), now.Add(time.Hour), "reason", "code", 3)
			return err
		}),
		row("ClearWarmHold", func(ctx context.Context, s store.WarmHoldStore) error {
			return s.ClearWarmHold(ctx, FenceRun, now)
		}),
		row("SetWarmHold", func(ctx context.Context, s store.WarmHoldStore) error {
			_, err := s.SetWarmHold(ctx, FenceRun, store.WarmHold{Since: now.Truncate(time.Millisecond), Until: now.Truncate(time.Millisecond).Add(time.Hour), NodeID: "node", PauseSeq: 1})
			return err
		}),
		row("SetAwaitAnswersWait", func(ctx context.Context, s store.RunStore) error {
			return s.SetAwaitAnswersWait(ctx, FenceRun, "token", &store.AwaitAnswersWait{NodeID: "node", Until: now.Add(time.Hour)})
		}),
		row("SetRunBudgetOverrides", func(ctx context.Context, s store.RunStore) error {
			return s.SetRunBudgetOverrides(ctx, FenceRun, &store.RunBudgetOverrides{})
		}),
		row("SetRunBudgetSnapshot", func(ctx context.Context, s store.RunStore) error {
			return s.SetRunBudgetSnapshot(ctx, FenceRun, &store.RunBudget{})
		}),
		row("SetRunCredStamp", func(ctx context.Context, s store.RunStore) error {
			return s.SetRunCredStamp(ctx, FenceRun, store.RunCredStamp{})
		}),
		row("SetRunFrozenProgram", func(ctx context.Context, s store.FrozenProgramWriter) error {
			_, err := s.SetRunFrozenProgram(ctx, FenceRun, queuedAt, &store.FrozenProgram{Key: "ir/key", Digest: "digest", WorkflowHash: "hash", Source: store.FrozenProgramSourceCapacity})
			return err
		}),
		row("SetRunLLMIdle", func(ctx context.Context, s store.RunStore) error {
			return s.SetRunLLMIdle(ctx, FenceRun, &now)
		}),
		row("SetRunOutputCorrection", func(ctx context.Context, s store.OutputCorrectionStore) error {
			return s.SetRunOutputCorrection(ctx, FenceRun, "ledger", store.OutputCorrectionEpisode{})
		}),
		row("SetRunOutputCorrectionIf", func(ctx context.Context, s store.OutputCorrectionCASStore) error {
			_, err := s.SetRunOutputCorrectionIf(ctx, FenceRun, authority, "ledger", store.OutputCorrectionExpected{}, store.OutputCorrectionEpisode{})
			return err
		}),
		row("SetRunRecordedSource", func(ctx context.Context, s store.RunStore) error {
			return s.SetRunRecordedSource(ctx, FenceRun, "src", nil, "hash")
		}),
		row("SetRunTags", func(ctx context.Context, s store.RunTagStore) error {
			return s.SetRunTags(ctx, FenceRun, []string{"tag"})
		}),
		row("SetRunnerVersion", func(ctx context.Context, s store.RunStore) error {
			return s.SetRunnerVersion(ctx, FenceRun, "v9")
		}),
		row("SetSubbotChild", func(ctx context.Context, s store.RunStore) error {
			return s.SetSubbotChild(ctx, FenceRun, "key", "child")
		}),
		row("SetWatcherCursor", func(ctx context.Context, s store.WatcherCursorStore) error {
			return s.SetWatcherCursor(ctx, FenceRun, "watcher", store.WatcherCursor{})
		}),
		row("SettleCredSlotAdmission", func(ctx context.Context, s store.CredSlotStore) error {
			return s.SettleCredSlotAdmission(ctx, FenceRun, now)
		}),
		row("SpendToolApproval", func(ctx context.Context, s store.ToolApprovalSpender) error {
			_, err := s.SpendToolApproval(ctx, FenceRun, claim)
			return err
		}),
		row("UpdateQueuedMessageStatus", func(ctx context.Context, s store.RunStore) error {
			return s.UpdateQueuedMessageStatus(ctx, FenceRun, "m1", store.QueuedMessageStatusDelivered)
		}),
		row("UpdateRunMergeIf", func(ctx context.Context, s store.RunStore) error {
			_, err := s.UpdateRunMergeIf(ctx, FenceRun, store.RunMergeUpdate{}, nil)
			return err
		}),
		row("UpdateRunOutcome", func(ctx context.Context, s store.RunStore) error {
			_, err := s.UpdateRunOutcome(ctx, FenceRun, store.RunStatusFailed, "err", store.RunOutcomeMeta{}, nil)
			return err
		}),
		row("UpdateRunOutcomeIf", func(ctx context.Context, s store.RunOutcomeCASStore) error {
			_, err := s.UpdateRunOutcomeIf(ctx, FenceRun, store.RunOutcomeExpectation{Version: 1, Epoch: "epoch"}, store.RunStatusFailed, "err", store.RunOutcomeMeta{}, nil)
			return err
		}),
		row("UpdateRunStatus", func(ctx context.Context, s store.RunStore) error {
			return s.UpdateRunStatus(ctx, FenceRun, store.RunStatusFailed, "err")
		}),
		row("UpdateRunStatusCoded", func(ctx context.Context, s store.RunStore) error {
			return s.UpdateRunStatusCoded(ctx, FenceRun, store.RunStatusFailed, "err", "")
		}),
		row("UpdateRunStatusIf", func(ctx context.Context, s store.RunStore) error {
			_, err := s.UpdateRunStatusIf(ctx, FenceRun, store.RunStatusFailed, "err", []store.RunStatus{store.RunStatusRunning})
			return err
		}),
		row("UpdateRunStatusIfCoded", func(ctx context.Context, s store.RunStore) error {
			_, err := s.UpdateRunStatusIfCoded(ctx, FenceRun, store.RunStatusFailed, "err", "", []store.RunStatus{store.RunStatusRunning})
			return err
		}),
		row("UploadRunFiles", func(ctx context.Context, s store.RunFilesUploader) error {
			_, err := s.UploadRunFiles(ctx, FenceRun)
			return err
		}),
		// A grant is the only way to upload: the row opens it as a caller
		// must, so a foreign or nil grant cannot answer for the fence.
		row("UploadRunFilesFrom", func(ctx context.Context, s interface {
			store.RunFilesGrantStore
			store.RunFilesGrantUploader
		}) error {
			grant, err := s.OpenRunFilesGrant(ctx, FenceRun)
			if err != nil {
				return err
			}
			defer func() { _ = grant.Close() }()
			_, err = s.UploadRunFilesFrom(ctx, FenceRun, grant)
			return err
		}),
		row("WriteArtifact", func(ctx context.Context, s store.RunStore) error {
			return s.WriteArtifact(ctx, &store.Artifact{RunID: FenceRun, NodeID: "node", Version: 2, Data: map[string]any{"v": 2}})
		}),
		row("WriteAttachment", func(ctx context.Context, s store.RunStore) error {
			return s.WriteAttachment(ctx, FenceRun, store.AttachmentRecord{Name: "b.txt", MIME: "text/plain", Size: 1}, bytes.NewReader([]byte("b")))
		}),
		row("WriteInteraction", func(ctx context.Context, s store.RunStore) error {
			return s.WriteInteraction(ctx, &store.Interaction{ID: "interaction-2", RunID: FenceRun, NodeID: "node"})
		}),
		row("WritePIDFile", func(_ context.Context, s store.PIDStore) error {
			return s.WritePIDFile(FenceRun, os.Getpid())
		}),
		row("WritePIDFileContext", func(ctx context.Context, s store.ContextPIDStore) error {
			bound, err := formatBound(ctx)
			if err != nil {
				return err
			}
			return s.WritePIDFileContext(bound, FenceRun, os.Getpid())
		}),
		row("WriteToolBlob", func(ctx context.Context, s store.ToolBlobStore) error {
			_, err := s.WriteToolBlob(ctx, FenceRun, "tool-use", "output", []byte("blob"))
			return err
		}),
		row("WriteTurn", func(ctx context.Context, s store.TurnStore) error {
			return s.WriteTurn(ctx, &store.TurnCheckpoint{RunID: FenceRun, NodeID: "node", TurnIndex: 2})
		}),
	}
}
