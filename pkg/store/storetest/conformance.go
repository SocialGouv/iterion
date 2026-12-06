// Package storetest exposes the conformance suite that every
// store.RunStore backend must satisfy. It lives in its own package
// (rather than as a *_test.go helper) so backend tests in sibling
// packages — notably pkg/store/mongo — can plug a backend-specific
// factory into the same assertions.
//
// The suite covers: CreateRun→LoadRun round-trip, status transitions
// + FinishedAt clamping at terminals, AppendEvent monotone seq under
// sequential AND concurrent writers, WriteArtifact version ordering,
// LockRun exclusivity across an Unlock boundary, and Capabilities()
// non-emptiness.
package storetest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/scripthost"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Factory returns a fresh, empty RunStore for one subtest. Cleanup
// (t.TempDir, drop database, etc.) is the factory's job.
type Factory func(t *testing.T) store.RunStore

// testCtx returns a context carrying a synthetic tenant + owner. The
// mongo backend's fail-closed withTenantFilter guard panics on
// tenant-scoped queries that arrive without a tenant in ctx;
// conformance tests speak the normal calling convention (auth
// middleware stamps a tenant) so they exercise the same code path as
// production. Filesystem backend ignores the values.
func testCtx() context.Context {
	return store.WithIdentity(context.Background(), "_test", "_test")
}

// Opts let backends declare what behaviour the harness should expect
// when it differs from the filesystem default.
type Opts struct {
	// InitialStatus is the status CreateRun is expected to set. FS
	// starts at "running" (engine takes ownership immediately);
	// Mongo starts at "queued" because the runner pod claims the
	// run asynchronously.
	InitialStatus store.RunStatus
}

// RunWithOpts executes the full conformance suite with backend-
// specific overrides.
func RunWithOpts(t *testing.T, factory Factory, opts Opts) {
	t.Run("ExecutionCorrection", func(t *testing.T) { RunExecutionCorrectionConformance(t, factory) })
	t.Run("AttemptSnapshots", func(t *testing.T) { AttemptSnapshots(t, factory(t)) })
	t.Run("BirthIdentity", func(t *testing.T) { testBirthIdentity(t, factory(t)) })
	t.Run("CreateLoadRoundTrip", func(t *testing.T) { testCreateLoad(t, factory(t), opts) })
	t.Run("StatusTransitions", func(t *testing.T) { testStatusTransitions(t, factory(t)) })
	t.Run("RunTrustRoundTrip", func(t *testing.T) { testRunTrustRoundTrip(t, factory(t)) })
	t.Run("RunTrustImmutable", func(t *testing.T) { testRunTrustImmutable(t, factory(t)) })
	t.Run("ForkSuppliedInputsRoundTrip", func(t *testing.T) { testForkSuppliedInputsRoundTrip(t, factory(t)) })
	t.Run("OutcomeSeqAndTypedCauses", func(t *testing.T) { testOutcomeSeqAndTypedCauses(t, factory(t)) })
	t.Run("SaveRunHostileValues", func(t *testing.T) { testSaveRunHostileValues(t, factory(t)) })
	t.Run("SaveRunBirth", func(t *testing.T) { testSaveRunBirth(t, factory(t)) })
	t.Run("RoutingPolicyImmutable", func(t *testing.T) { testRoutingPolicyImmutable(t, factory(t)) })
	t.Run("OutputsSurviveTerminal", func(t *testing.T) { testOutputsSurviveTerminal(t, factory(t)) })
	t.Run("SessionLedgerSurvivesTheFailureCheckpoint", func(t *testing.T) { testSessionLedgerSurvivesTheFailureCheckpoint(t, factory(t)) })
	t.Run("NodeFailureStreaksFollowTheCheckpoint", func(t *testing.T) { testNodeFailureStreaksFollowTheCheckpoint(t, factory(t)) })
	t.Run("RouteDecisionRegistry", func(t *testing.T) { testRouteDecisionRegistry(t, factory(t)) })
	t.Run("QueuedAttemptCAS", func(t *testing.T) { testQueuedAttemptCAS(t, factory(t)) })
	t.Run("QueuedResumeRelease", func(t *testing.T) { testQueuedResumeRelease(t, factory(t)) })
	t.Run("QueuedAttemptClaim", func(t *testing.T) { testQueuedAttemptClaim(t, factory(t)) })
	t.Run("CodemodeQuotaResumeClaim", func(t *testing.T) { testCodemodeQuotaResumeClaim(t, factory(t)) })
	t.Run("ResumePauseHandoff", func(t *testing.T) { testResumePauseHandoff(t, factory(t)) })
	t.Run("QueuedFlipRevert", func(t *testing.T) { testQueuedFlipRevert(t, factory(t)) })
	t.Run("MergeClaimCAS", func(t *testing.T) { testMergeClaimCAS(t, factory(t)) })
	t.Run("MergeExitExpectedBirth", func(t *testing.T) { testMergeExitExpectedBirth(t, factory(t)) })
	t.Run("MergeClaimExpectedBirth", func(t *testing.T) { testMergeClaimExpectedBirth(t, factory(t)) })
	t.Run("SaveRunVersionConflicts", func(t *testing.T) { testSaveRunVersionConflicts(t, factory) })
	t.Run("SaveRunPreservesLiveMergeClaim", func(t *testing.T) { testSaveRunPreservesLiveMergeClaim(t, factory(t)) })
	t.Run("FailRunTerminal", func(t *testing.T) { testFailRunTerminal(t, factory(t)) })
	t.Run("ParallelCheckpointRoundTrip", func(t *testing.T) { testParallelCheckpointRoundTrip(t, factory(t)) })
	t.Run("AmbiguousCancellation", func(t *testing.T) { testAmbiguousCancellation(t, factory(t)) })
	t.Run("FailureCodeLifecycle", func(t *testing.T) { testFailureCodeLifecycle(t, factory(t)) })
	t.Run("EndReasonLifecycle", func(t *testing.T) { testEndReasonLifecycle(t, factory(t)) })
	t.Run("TransitionSideEffects", func(t *testing.T) { testTransitionSideEffects(t, factory(t)) })
	t.Run("FinalContinuationDisarmsRetry", func(t *testing.T) { testFinalContinuationDisarmsRetry(t, factory(t)) })
	t.Run("TombstoneRefusesWriters", func(t *testing.T) { testTombstoneRefusesWriters(t, factory(t)) })
	t.Run("PausePointerLifecycle", func(t *testing.T) { testPausePointerLifecycle(t, factory(t)) })
	t.Run("ToolApprovalSpend", func(t *testing.T) { testToolApprovalSpend(t, factory(t)) })
	t.Run("EventSeqMonotone", func(t *testing.T) { testEventSeqMonotone(t, factory(t)) })
	t.Run("EventSeqUnderConcurrency", func(t *testing.T) { testEventSeqConcurrent(t, factory(t)) })
	t.Run("EventDataDecodeShape", func(t *testing.T) { testEventDataDecodeShape(t, factory(t)) })
	t.Run("ArtifactVersionsMonotone", func(t *testing.T) { testArtifactVersions(t, factory(t)) })
	t.Run("LockExclusivity", func(t *testing.T) { testLockExclusive(t, factory(t)) })
	t.Run("CapabilitiesReported", func(t *testing.T) { testCapabilitiesReported(t, factory(t)) })
	t.Run("PreEngineRefusal", func(t *testing.T) { RunPreEngineRefusalConformance(t, factory(t)) })
	t.Run("UserMessagesInbox", func(t *testing.T) { testUserMessagesInbox(t, factory(t)) })
	t.Run("WatchedIssues", func(t *testing.T) { testWatchedIssues(t, factory(t)) })
	t.Run("AwaitAnswersWaits", func(t *testing.T) { RunAwaitAnswersWaitConformance(t, factory(t)) })
	t.Run("WarmHold", func(t *testing.T) { RunWarmHoldConformance(t, factory(t)) })
	t.Run("SubbotChildren", func(t *testing.T) { testSubbotChildren(t, factory(t)) })
	t.Run("NodesServed", func(t *testing.T) { testNodesServed(t, factory(t)) })
	t.Run("ReverseTreeQueries", func(t *testing.T) { testReverseTreeQueries(t, factory(t)) })
	t.Run("DeliverableWatchers", func(t *testing.T) { testDeliverableWatchers(t, factory(t)) })
	t.Run("RunsForPR", func(t *testing.T) { testRunsForPR(t, factory(t)) })
	t.Run("ScheduleReverseQuery", func(t *testing.T) { testScheduleReverseQuery(t, factory(t)) })
	t.Run("CredFingerprintMeter", func(t *testing.T) { testCredFingerprintMeter(t, factory(t)) })
	t.Run("CredSlotLedger", func(t *testing.T) { testCredSlotLedger(t, factory(t)) })
	t.Run("CapacitySubjectHolder", func(t *testing.T) { testCapacitySubjectHolder(t, factory(t)) })
	t.Run("CapacitySubjectIsNotAFingerprint", func(t *testing.T) { testCapacitySubjectIsNotAFingerprint(t, factory(t)) })
	t.Run("CapacitySubjectStampRoundTrip", func(t *testing.T) { testCapacitySubjectStampRoundTrip(t, factory(t)) })
	t.Run("AliveCapacityListing", func(t *testing.T) { testAliveCapacityListing(t, factory(t)) })
	t.Run("AliveCapacityListingMirrorsTheCount", func(t *testing.T) { testAliveCapacityListingMirrorsTheCount(t, factory(t)) })
	t.Run("CapacityTransitHolder", func(t *testing.T) { testCapacityTransitHolder(t, factory(t)) })
	t.Run("CapacityTransitIsAdopted", func(t *testing.T) { testCapacityTransitIsAdopted(t, factory(t)) })
	t.Run("ReassertCredSlot", func(t *testing.T) { testReassertCredSlot(t, factory(t)) })
	t.Run("ReserveWritesAdmittedAt", func(t *testing.T) { testReserveWritesAdmittedAt(t, factory(t)) })
	t.Run("CapacityTransitBeginEnd", func(t *testing.T) { testCapacityTransitBeginEnd(t, factory(t)) })
	t.Run("ContinuationUntilFollowsTheWriters", func(t *testing.T) { testContinuationUntilFollowsTheWriters(t, factory(t)) })
	t.Run("SetRunBudgetOverrides", func(t *testing.T) { testSetRunBudgetOverrides(t, factory(t)) })
	t.Run("SetRunnerVersion", func(t *testing.T) { testSetRunnerVersion(t, factory(t)) })
	t.Run("SetRunBudgetSnapshot", func(t *testing.T) { testSetRunBudgetSnapshot(t, factory(t)) })
	t.Run("OutputCorrectionStore", func(t *testing.T) { testOutputCorrectionStore(t, factory(t)) })
	t.Run("WatcherCursorStore", func(t *testing.T) { testWatcherCursorStore(t, factory(t)) })
	t.Run("DeleteRun", func(t *testing.T) { testDeleteRun(t, factory(t)) })
	t.Run("BoundDeleteRefusesASuccessor", func(t *testing.T) { testBoundDeleteRefusesASuccessor(t, factory(t)) })
	t.Run("RunLogStore", func(t *testing.T) { testRunLogStore(t, factory(t)) })
	t.Run("TurnStore", func(t *testing.T) { testTurnStore(t, factory(t)) })
	t.Run("ToolBlobStore", func(t *testing.T) { testToolBlobStore(t, factory(t)) })
	t.Run("BackendSessionStore", func(t *testing.T) { testBackendSessionStore(t, factory(t)) })
	t.Run("ScratchBankStore", func(t *testing.T) { testScratchBankStore(t, factory(t)) })
	t.Run("RunFilesStore", func(t *testing.T) { testRunFilesStore(t, factory(t)) })
	t.Run("StagingStore", func(t *testing.T) { testStagingStore(t, factory(t)) })
	t.Run("AttachmentsDottedName", func(t *testing.T) { testAttachmentsDottedName(t, factory(t)) })
	t.Run("AttachmentsMetaJSONFilename", func(t *testing.T) { testAttachmentsMetaJSONFilename(t, factory(t)) })
	t.Run("ParentedRunCreator", func(t *testing.T) { testParentedRunCreator(t, factory(t)) })
	t.Run("ChildRunInheritsTrust", func(t *testing.T) { testChildRunInheritsTrust(t, factory(t)) })
	t.Run("ChildOfAnUnreadableParentIsRefused", func(t *testing.T) { testChildOfAnUnreadableParentIsRefused(t, factory(t)) })
	t.Run("RunListingProjection", func(t *testing.T) { testRunListingProjection(t, factory(t)) })
	t.Run("RecordedSourceSetter", func(t *testing.T) { testSetRunRecordedSource(t, factory(t)) })
}

// testSetRunRecordedSource pins the granular write a cloud resume uses to
// stamp the source it compiled beside the hash of that same compile.
//
// Three properties, each a defect it repairs: the pair lands TOGETHER (a
// source whose neighbouring hash names another revision is exactly what the
// engine's forced-resume path clears, so writing them apart leaves a window
// where that clear fires); it disturbs nothing else (the resume has already
// CAS-transitioned the doc to `queued`, which a whole-document write from a
// copy loaded before that would revert); and an empty source CLEARS the
// stored one instead of leaving the previous attempt's text beside the new
// hash.
func testSetRunRecordedSource(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const (
		id   = "run_recorded_source_setter"
		main = "workflow w:\n  entry: a\n  a -> done\n"
		frag = "agent a:\n  model: \"claude-opus-5\"\n"
	)
	if _, err := s.CreateRun(ctx, id, "w", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.UpdateRunStatus(ctx, id, store.RunStatusQueued, ""); err != nil {
		t.Fatalf("UpdateRunStatus(queued): %v", err)
	}
	files := []store.WorkflowSourceFile{{Path: "main.bot", Text: main}, {Path: "lib/nodes.bot", Text: frag}}
	if err := s.SetRunRecordedSource(ctx, id, main, files, "hash-1"); err != nil {
		t.Fatalf("SetRunRecordedSource: %v", err)
	}
	got, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if got.WorkflowSource != main {
		t.Errorf("recorded source = %q, want the text this attempt compiled", got.WorkflowSource)
	}
	if len(got.WorkflowSources) != 2 || got.WorkflowSources[0].Path != "main.bot" {
		t.Errorf("recorded files = %+v, want the unit, main first", got.WorkflowSources)
	}
	if got.WorkflowHash != "hash-1" {
		t.Errorf("hash = %q, want hash-1 from the SAME call: a source stored beside another revision's hash is what a forced resume clears", got.WorkflowHash)
	}
	if got.Status != store.RunStatusQueued {
		t.Errorf("status = %s, want queued — this write must not disturb the CAS transition the resume already made", got.Status)
	}

	// An empty source is a legal clear (the compile busted the 1 MiB cap):
	// keeping the previous attempt's text beside the new hash would make
	// `rewind --auto` diff against a program this run never executed.
	if err := s.SetRunRecordedSource(ctx, id, "", nil, "hash-2"); err != nil {
		t.Fatalf("SetRunRecordedSource(clear): %v", err)
	}
	if got, err = s.LoadRun(ctx, id); err != nil {
		t.Fatalf("LoadRun after clear: %v", err)
	}
	if got.WorkflowSource != "" || len(got.WorkflowSources) != 0 {
		t.Errorf("source survived a clearing write: %d bytes, %d file(s)", len(got.WorkflowSource), len(got.WorkflowSources))
	}
	if got.WorkflowHash != "hash-2" {
		t.Errorf("hash = %q after the clear, want hash-2", got.WorkflowHash)
	}

	// An empty hash clears too: the triple is written whole every call. A
	// rollback restoring a document that predates hashes would otherwise leave
	// the revision it is undoing standing beside the source it put back — the
	// mismatched pair this write exists to prevent.
	if err := s.SetRunRecordedSource(ctx, id, main, files, ""); err != nil {
		t.Fatalf("SetRunRecordedSource(no hash): %v", err)
	}
	if got, err = s.LoadRun(ctx, id); err != nil {
		t.Fatalf("LoadRun after the hashless write: %v", err)
	}
	if got.WorkflowHash != "" {
		t.Errorf("hash = %q, want cleared: the caller stated a triple with no hash, and the one left standing "+
			"names a revision this source is not", got.WorkflowHash)
	}
	if got.WorkflowSource != main {
		t.Errorf("source = %q, want the one the same call stated", got.WorkflowSource)
	}

	if err := s.SetRunRecordedSource(ctx, "run_recorded_source_missing", main, nil, "h"); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("SetRunRecordedSource on a missing run returned %v; want ErrRunNotFound", err)
	}
}

// testRunListingProjection pins store.RunListingStore on every backend: the
// projection itself, the marker that keeps an empty source unambiguous, and
// the refusal that stops a projected record from being written back.
//
// Deliberately NOT skippable the way an optional capability usually is. A
// backend that stops implementing the interface — a renamed method, a drifted
// signature — would otherwise fall back to whole-document loads and lose the
// projection with nothing red.
func testRunListingProjection(t *testing.T, s store.RunStore) {
	t.Helper()
	lister := store.AsRunListingStore(s)
	if lister == nil {
		t.Fatalf("%T does not implement store.RunListingStore — every listing would silently load whole documents", s)
	}
	ctx := testCtx()
	const (
		id       = "run_listing_projection"
		main     = "workflow w:\n  entry: a\n  a -> done\n"
		fragment = "agent a:\n  model: \"claude-opus-5\"\n"
	)
	if _, err := s.CreateRun(ctx, id, "w", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	seeded, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	seeded.WorkflowSource = main
	seeded.WorkflowSources = []store.WorkflowSourceFile{
		{Path: "main.bot", Text: main},
		{Path: "lib/nodes.bot", Text: fragment},
	}
	if err := s.SaveRun(ctx, seeded); err != nil {
		t.Fatalf("SaveRun(seed): %v", err)
	}

	projected, err := lister.LoadRunForListing(ctx, id)
	if err != nil {
		t.Fatalf("LoadRunForListing: %v", err)
	}
	if projected.WorkflowSource != "" || len(projected.WorkflowSources) != 0 {
		t.Errorf("a listing load carried %d bytes and %d file(s) of recorded source",
			len(projected.WorkflowSource), len(projected.WorkflowSources))
	}
	if !projected.SourceOmitted {
		t.Error("a listing load did not mark SourceOmitted — its empty source is indistinguishable from a run that recorded none")
	}
	// It drops the source and nothing else.
	if projected.WorkflowName != "w" || projected.Status == "" {
		t.Errorf("the projection dropped more than the source: name=%q status=%q", projected.WorkflowName, projected.Status)
	}

	// Writing a projected record back is REFUSED: every SaveRun here replaces
	// the document, so accepting it would drop the recorded source for good.
	if err := s.SaveRun(ctx, projected); !errors.Is(err, store.ErrRunProjected) {
		t.Errorf("SaveRun of a projected record returned %v; want ErrRunProjected", err)
	}
	after, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun(after): %v", err)
	}
	if after.WorkflowSource != main || len(after.WorkflowSources) != 2 {
		t.Errorf("the recorded source did not survive: %d bytes, %d file(s)", len(after.WorkflowSource), len(after.WorkflowSources))
	}
	// Covers the bson half as well as the json one: SourceOmitted describes a
	// copy in flight, never the run.
	if after.SourceOmitted {
		t.Error("SourceOmitted survived the round trip — a listing's shortcut became a property of the run")
	}
}

func testWatcherCursorStore(t *testing.T, s store.RunStore) {
	t.Helper()
	cursors := store.AsWatcherCursorStore(s)
	if cursors == nil {
		t.Skip("backend does not implement WatcherCursorStore")
	}
	ctx := testCtx()
	const runID = "run_watcher_cursor"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.UpdateRunStatusCoded(ctx, runID, store.RunStatusFailedResumable, "waiting", store.FailureNetworkTransient); err != nil {
		t.Fatalf("park run: %v", err)
	}
	if err := s.SaveCheckpoint(ctx, runID, &store.Checkpoint{NodeID: "agent"}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	before, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun before: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	next := now.Add(time.Minute)
	want := store.WatcherCursor{
		WatcherID: "supervisor:conformance", LastProgressFingerprint: "progress",
		LastProgressAt: now, LastEvaluationAt: &now,
		LastAction: "observe", LastTriggerFingerprint: "trigger", NextEvaluationAt: &next,
		ConsecutiveNoProgress: 2, ProgressSequence: 4, InterventionSequence: 3,
		PendingInterventionID: "msg_pending", PendingInterventionTrigger: "pending-trigger", PendingInterventionSequence: 4,
		UpdatedAt: now,
	}
	if err := cursors.SetWatcherCursor(ctx, runID, want.WatcherID, want); err != nil {
		t.Fatalf("SetWatcherCursor: %v", err)
	}
	got, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun after: %v", err)
	}
	cursor, ok := got.WatcherCursors[want.WatcherID]
	if !ok || cursor.WatcherID != want.WatcherID || cursor.LastProgressFingerprint != "progress" ||
		cursor.LastEvaluationAt == nil || !cursor.LastEvaluationAt.Equal(now) || cursor.NextEvaluationAt == nil ||
		!cursor.NextEvaluationAt.Equal(next) || cursor.ConsecutiveNoProgress != 2 || cursor.ProgressSequence != 4 || cursor.InterventionSequence != 3 ||
		cursor.PendingInterventionID != "msg_pending" || cursor.PendingInterventionTrigger != "pending-trigger" || cursor.PendingInterventionSequence != 4 {
		t.Fatalf("watcher cursor round-trip = %+v, present=%t", cursor, ok)
	}
	if got.Status != before.Status || got.FailureCode != before.FailureCode || got.Error != before.Error ||
		got.Checkpoint == nil || got.Checkpoint.NodeID != "agent" {
		t.Fatalf("granular watcher write replaced peer fields: before=%+v after=%+v", before, got)
	}
	if err := cursors.SetWatcherCursor(ctx, "missing-watcher-cursor", want.WatcherID, want); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("missing run error = %v, want ErrRunNotFound", err)
	}
}

func testOutputCorrectionStore(t *testing.T, s store.RunStore) {
	t.Helper()
	corrections := store.AsOutputCorrectionStore(s)
	if corrections == nil {
		t.Skip("backend does not implement OutputCorrectionStore")
	}
	ctx := testCtx()
	const runID = "run_output_correction"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.UpdateRunStatusCoded(ctx, runID, store.RunStatusFailedResumable, "schema mismatch", store.FailureSchemaValidation); err != nil {
		t.Fatalf("park run: %v", err)
	}
	if err := s.SaveCheckpoint(ctx, runID, &store.Checkpoint{NodeID: "writer"}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	before, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun before: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	want := store.OutputCorrectionEpisode{
		EpisodeID: "writer/root", InvocationID: "writer", NodeID: "writer",
		Budget: 2, Attempts: 1, Status: "active", InputFingerprint: "input",
		LastOutputFingerprint: "output", LastViolationFingerprint: "violation",
		StartedAt: now, UpdatedAt: now,
	}
	if err := corrections.SetRunOutputCorrection(ctx, runID, "writer_root", want); err != nil {
		t.Fatalf("SetRunOutputCorrection: %v", err)
	}
	got, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun after: %v", err)
	}
	if episode, ok := got.OutputCorrections["writer_root"]; !ok || episode.EpisodeID != want.EpisodeID || episode.Attempts != 1 || episode.Status != "active" || !episode.StartedAt.Equal(now) {
		t.Fatalf("output correction round-trip = %+v, present=%t", episode, ok)
	}
	if got.Status != before.Status || got.FailureCode != before.FailureCode || got.Error != before.Error || got.Checkpoint == nil || got.Checkpoint.NodeID != "writer" {
		t.Fatalf("granular correction write replaced peer fields: before=%+v after=%+v", before, got)
	}
	if err := corrections.SetRunOutputCorrection(ctx, "missing-output-correction", "writer_root", want); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("missing run error = %v, want ErrRunNotFound", err)
	}
}

func testParallelCheckpointRoundTrip(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run_parallel_checkpoint"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	cp := &store.Checkpoint{
		NodeID:        "dispatch",
		InteractionID: "interaction-1",
		FiredEvents:   map[string]map[string]any{"ready": {"value": "ok"}},
		// The sized_by work-signal samples ride the checkpoint beside the
		// marks (#2677): a store that drops them resumes the loop pricing
		// unscaled.
		LoopBudgetMarks: map[string]map[string]float64{"reask": {"tokens": 41}},
		LoopBudgetSizes: map[string]float64{"reask": 43},
		Artifacts: map[string]map[string]any{
			"plan":    {"title": "ship"},
			"pending": {"title": "fallback"},
		},
		ArtifactOwners: map[string]string{"plan": "planner", "pending": "planner", "historic": "planner"},
		ArtifactsKnown: true,
		ArtifactRevisions: map[string]store.ArtifactRevisionRef{
			"plan":     {NodeID: "planner", Version: 2},
			"pending":  {NodeID: "planner", Version: 1, Unverified: true},
			"historic": {NodeID: "planner", Version: 0, ValueFromRevision: true},
		},
		ArtifactRevisionsKnown: true,
		// The floor a stabilized fan-out left on a convergence node. It
		// rides the checkpoint precisely because the failure that creates
		// it is what parks the run, so a store that drops it resumes the
		// join with none of its incoming mappings (#559).
		SettledIncoming: map[string][]store.IncomingEdge{
			"collect": {{From: "work", To: "collect"}, {From: "review", To: "collect", IsElse: true}},
		},
		Parallel: &store.ParallelCheckpoint{
			RouterNodeID:                "dispatch",
			InvocationKey:               "dispatch@outer=2",
			PendingBranchID:             "branch_dispatch_0",
			PendingNodeID:               "gate",
			PendingInteractionID:        "interaction-1",
			PendingInteractionQuestions: map[string]any{"approved": "bool"},
			ArtifactAllocations:         map[string]int{"branch/gate/outer=2": 3},
			NextArtifactVersion:         map[string]int{"gate": 4},
			Branches: map[string]*store.BranchCheckpoint{
				"branch_dispatch_0": {
					BranchID:           "branch_dispatch_0",
					StartNodeID:        "work",
					CurrentNodeID:      "gate",
					Outputs:            map[string]map[string]any{"work": {"result": "ok"}},
					Artifacts:          map[string]map[string]any{"report": {"path": "report.md"}},
					ArtifactOwners:     map[string]string{"report": "work"},
					ArtifactVersions:   map[string]int{"work": 2},
					ArtifactRevisions:  map[string]store.ArtifactRevisionRef{"report": {NodeID: "work", Version: 1}},
					LoopCounters:       map[string]int{"retry": 1},
					LoopPreviousOutput: map[string]map[string]any{"retry": {"result": "before"}},
					LoopCurrentOutput:  map[string]map[string]any{"retry": {"result": "after"}},
					LoopBudgetMarks:    map[string]map[string]float64{"retry": {"tokens": 12}},
					LoopBudgetSizes:    map[string]float64{"retry": 7},
					SelectedIncoming: map[string][]store.IncomingEdge{
						"gate": {{From: "work", To: "gate", Condition: "ready"}},
					},
					CostUSD:        1.25,
					ResumeAnswers:  map[string]any{"approved": true},
					ResumeAnswered: true,
				},
			},
		},
	}
	if err := s.SaveCheckpoint(ctx, runID, cp); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Checkpoint == nil || r.Checkpoint.Parallel == nil {
		t.Fatalf("parallel checkpoint missing after round-trip: %+v", r.Checkpoint)
	}
	if r.Checkpoint.FiredEvents["ready"]["value"] != "ok" {
		t.Fatalf("fired events after round-trip = %#v", r.Checkpoint.FiredEvents)
	}
	if r.Checkpoint.LoopBudgetSizes["reask"] != 43 || r.Checkpoint.LoopBudgetMarks["reask"]["tokens"] != 41 {
		t.Fatalf("loop budget marks/sizes after round-trip = %+v / %+v", r.Checkpoint.LoopBudgetMarks, r.Checkpoint.LoopBudgetSizes)
	}
	if revision := r.Checkpoint.ArtifactRevisions["plan"]; revision.NodeID != "planner" || revision.Version != 2 {
		t.Fatalf("artifact revision after round-trip = %+v", revision)
	}
	if !r.Checkpoint.ArtifactRevisionsKnown {
		t.Fatal("artifact revision authority marker was lost in store round-trip")
	}
	if !r.Checkpoint.ArtifactsKnown || r.Checkpoint.Artifacts["plan"]["title"] != "ship" {
		t.Fatalf("artifact logical snapshot was lost in store round-trip: %+v", r.Checkpoint.Artifacts)
	}
	if r.Checkpoint.ArtifactOwners["plan"] != "planner" {
		t.Fatalf("artifact logical owner was lost in store round-trip: %+v", r.Checkpoint.ArtifactOwners)
	}
	if !r.Checkpoint.ArtifactRevisions["pending"].Unverified {
		t.Fatalf("unverified artifact binding marker was lost in store round-trip: %+v", r.Checkpoint.ArtifactRevisions)
	}
	if !r.Checkpoint.ArtifactRevisions["historic"].ValueFromRevision {
		t.Fatalf("historical artifact value reference was lost in store round-trip: %+v", r.Checkpoint.ArtifactRevisions)
	}
	settled := r.Checkpoint.SettledIncoming["collect"]
	if len(settled) != 2 || settled[0].From != "work" || settled[1].From != "review" || !settled[1].IsElse {
		t.Fatalf("settled floor after round-trip = %+v — a join whose fan-out produced nothing resumes with no incoming mapping at all when this is lost", settled)
	}
	got := r.Checkpoint.Parallel
	branch := got.Branches["branch_dispatch_0"]
	if got.InvocationKey != "dispatch@outer=2" || got.PendingNodeID != "gate" || got.NextArtifactVersion["gate"] != 4 {
		t.Fatalf("parallel metadata after round-trip = %+v", got)
	}
	if branch == nil || branch.CurrentNodeID != "gate" || branch.Outputs["work"]["result"] != "ok" || branch.LoopCounters["retry"] != 1 {
		t.Fatalf("branch checkpoint after round-trip = %+v", branch)
	}
	if branch.LoopBudgetMarks["retry"]["tokens"] != 12 || branch.LoopBudgetSizes["retry"] != 7 {
		t.Fatalf("branch loop budget marks/sizes after round-trip = %+v / %+v", branch.LoopBudgetMarks, branch.LoopBudgetSizes)
	}
	if revision := branch.ArtifactRevisions["report"]; revision.NodeID != "work" || revision.Version != 1 {
		t.Fatalf("branch artifact revision after round-trip = %+v", revision)
	}
	if branch.ArtifactOwners["report"] != "work" {
		t.Fatalf("branch artifact owner after round-trip = %+v", branch.ArtifactOwners)
	}
	if len(branch.SelectedIncoming["gate"]) != 1 || branch.SelectedIncoming["gate"][0].Condition != "ready" || branch.ResumeAnswers["approved"] != true || !branch.ResumeAnswered {
		t.Fatalf("branch nested state after round-trip = %+v", branch)
	}
	// The daily-cap ledger key is monotonic-max and process-local sequence
	// numbers restart on resume, so the branch's cumulative spend must survive
	// the round-trip or the resumed pass's cost is silently discarded.
	if branch.CostUSD != 1.25 {
		t.Fatalf("branch cost after round-trip = %v, want 1.25", branch.CostUSD)
	}
}

// testQueuedFlipRevert: a resume's flip to queued stamps its own attempt
// marker and hands back what it replaced; refused before its publication,
// the resume puts that back — the status, the failure, its code, the
// episode, the continuation, the end time, the previous attempt's marker,
// the rewind baseline — and only while the run is still queued for that
// flip: a run claimed, or queued again by another resume, is left alone.
func testQueuedFlipRevert(t *testing.T, s store.RunStore) {
	t.Helper()
	fl := store.AsQueuedFlipper(s)
	if fl == nil {
		t.Skip("backend does not implement QueuedFlipper")
	}
	ctx := testCtx()
	parked := func(t *testing.T, runID string) {
		t.Helper()
		if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if err := s.UpdateRunStatus(ctx, runID, store.RunStatusRunning, ""); err != nil {
			t.Fatalf("UpdateRunStatus: %v", err)
		}
		if ok, err := s.UpdateRunOutcome(ctx, runID, store.RunStatusFailedResumable, "usage window",
			store.RunOutcomeMeta{Code: store.FailureUsageLimitBlocked, Continuation: store.ContinuationRetryArmed},
			[]store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
			t.Fatalf("park = (%t, %v)", ok, err)
		}
		if err := s.SetRunRecordedSource(ctx, runID, "workflow wf:\n  entry: a\n", nil, "sha256:before"); err != nil {
			t.Fatalf("SetRunRecordedSource: %v", err)
		}
	}
	flipOf := func(t *testing.T, runID string, from store.RunStatus) store.QueuedFlip {
		t.Helper()
		// The instant asked for is another time than the store's clock, and
		// the run already carries a marker: the flip stamps exactly the
		// rule's answer — its instant, unless the attempt it replaces
		// occupies a later millisecond.
		before, err := s.LoadRun(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-1500 * time.Millisecond)
		f, ok, err := fl.FlipToQueued(ctx, runID, from, at)
		if err != nil || !ok {
			t.Fatalf("flip from %s = (%t, %v)", from, ok, err)
		}
		want := store.QueuedFlipAt(at)
		if before.QueuedAt != nil {
			if next := before.QueuedAt.Truncate(time.Millisecond).Add(time.Millisecond); next.After(want) {
				want = next
			}
		}
		r, err := s.LoadRun(ctx, runID)
		if err != nil || r.Status != store.RunStatusQueued || r.QueuedAt == nil || !r.QueuedAt.Equal(f.At) || !f.At.Equal(want) {
			t.Fatalf("after the flip: %v (%v), want queued at exactly the rule's marker %v", r, err, want)
		}
		return f
	}

	t.Run("refusals", func(t *testing.T) {
		const runID = "run-flip-refusals"
		parked(t, runID)
		if _, _, err := fl.FlipToQueued(ctx, runID, store.RunStatusFailedResumable, time.Time{}); err == nil {
			t.Fatal("a flip without a marker: want an error")
		}
		if _, ok, err := fl.FlipToQueued(ctx, runID, store.RunStatusPausedOperator, time.Now()); err != nil || ok {
			t.Fatalf("a flip from a status the run is not in = (%t, %v), want (false, nil)", ok, err)
		}
		bad := store.QueuedFlip{At: time.Now(), Prior: store.QueuedFlipPrior{Status: store.RunStatusRunning}}
		if _, err := fl.RevertQueuedFlip(ctx, runID, bad, "x"); err == nil {
			t.Fatal("a revert to running: want an error, running is not a status a resume comes from")
		}
		ok := store.QueuedFlip{At: time.Now(), Prior: store.QueuedFlipPrior{Status: store.RunStatusFailedResumable}}
		if changed, err := fl.RevertQueuedFlip(ctx, runID, ok, "x"); err != nil || changed {
			t.Fatalf("revert of a run not queued = (%t, %v), want (false, nil)", changed, err)
		}
	})

	t.Run("the revert restores the episode and the continuation", func(t *testing.T) {
		const runID = "run-flip-restore"
		parked(t, runID)
		before, err := s.LoadRun(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		f := flipOf(t, runID, store.RunStatusFailedResumable)
		if f.Prior.Status != store.RunStatusFailedResumable || f.Prior.OutcomeSeq != before.OutcomeSeq || f.Prior.ContinuationState != store.ContinuationRetryArmed ||
			f.Prior.FailureCode != store.FailureUsageLimitBlocked || f.Prior.Error != "usage window" || f.Prior.WorkflowHash != "sha256:before" {
			t.Fatalf("the flip's prior = %+v, want the parked run's state", f.Prior)
		}
		// The resume stamps the source it compiled before publishing.
		if err := s.SetRunRecordedSource(ctx, runID, "workflow wf:\n  entry: b\n", nil, "sha256:after"); err != nil {
			t.Fatal(err)
		}
		if changed, err := fl.RevertQueuedFlip(ctx, runID, f, "queue resume: refused"); err != nil || !changed {
			t.Fatalf("revert = (%t, %v), want (true, nil)", changed, err)
		}
		r, err := s.LoadRun(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		if r.Status != store.RunStatusFailedResumable || r.Error != "queue resume: refused" || r.FailureCode != store.FailureUsageLimitBlocked {
			t.Fatalf("after the revert: status %s error %q code %q, want failed_resumable, the refusal, the prior code", r.Status, r.Error, r.FailureCode)
		}
		if (r.QueuedAt == nil) != (before.QueuedAt == nil) || (r.QueuedAt != nil && !r.QueuedAt.Equal(*before.QueuedAt)) {
			t.Fatalf("after the revert: queued_at %v, want the marker before the flip, %v", r.QueuedAt, before.QueuedAt)
		}
		if r.OutcomeSeq != before.OutcomeSeq || r.ContinuationState != store.ContinuationRetryArmed {
			t.Fatalf("after the revert: outcome_seq %d continuation %q, want the parked run's %d %q — a refused resume is no new episode", r.OutcomeSeq, r.ContinuationState, before.OutcomeSeq, before.ContinuationState)
		}
		if (r.FinishedAt == nil) != (before.FinishedAt == nil) || (r.FinishedAt != nil && !r.FinishedAt.Equal(*before.FinishedAt)) {
			t.Fatalf("after the revert: finished_at %v, want the parked run's %v", r.FinishedAt, before.FinishedAt)
		}
		if r.WorkflowHash != "sha256:before" || !strings.Contains(r.WorkflowSource, "entry: a") {
			t.Fatalf("after the revert: recorded source %q (%s), want the baseline before the refused resume's stamp", r.WorkflowSource, r.WorkflowHash)
		}
		// A later attempt refused: back to the previous attempt's marker.
		previous := flipOf(t, runID, store.RunStatusFailedResumable)
		if ok, err := s.UpdateRunStatusIf(ctx, runID, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		if ok, err := s.UpdateRunStatusIf(ctx, runID, store.RunStatusFailedResumable, "died", []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
			t.Fatalf("park: %v %v", ok, err)
		}
		time.Sleep(2 * time.Millisecond)
		later := flipOf(t, runID, store.RunStatusFailedResumable)
		if changed, err := fl.RevertQueuedFlip(ctx, runID, later, "refused"); err != nil || !changed {
			t.Fatalf("revert = (%t, %v), want (true, nil)", changed, err)
		}
		if r = loadRunOrFatal(ctx, t, s, runID); r.QueuedAt == nil || !r.QueuedAt.Equal(previous.At) {
			t.Fatalf("after the revert: queued_at %v, want the previous attempt's %v", r.QueuedAt, previous.At)
		}
	})

	t.Run("a revert after another flip is refused", func(t *testing.T) {
		const runID = "run-flip-race"
		parked(t, runID)
		a := flipOf(t, runID, store.RunStatusFailedResumable)
		if ok, err := s.UpdateRunStatusIf(ctx, runID, store.RunStatusCancelled, "operator", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
			t.Fatalf("cancel: %v %v", ok, err)
		}
		time.Sleep(2 * time.Millisecond)
		b := flipOf(t, runID, store.RunStatusCancelled)
		if changed, err := fl.RevertQueuedFlip(ctx, runID, a, "queue resume: A refused"); err != nil || changed {
			t.Fatalf("A's revert after B's flip = (%t, %v), want (false, nil)", changed, err)
		}
		r, err := s.LoadRun(ctx, runID)
		if err != nil || r.Status != store.RunStatusQueued || r.QueuedAt == nil || !r.QueuedAt.Equal(b.At) {
			t.Fatalf("after A's revert: %v (%v), want B's attempt intact: queued at %v", r, err, b.At)
		}
	})

	t.Run("a revert after a claim is refused", func(t *testing.T) {
		const runID = "run-flip-claimed"
		parked(t, runID)
		f := flipOf(t, runID, store.RunStatusFailedResumable)
		if ok, err := s.UpdateRunStatusIf(ctx, runID, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		if changed, err := fl.RevertQueuedFlip(ctx, runID, f, "refused"); err != nil || changed {
			t.Fatalf("revert of a claimed run = (%t, %v), want (false, nil)", changed, err)
		}
	})

	t.Run("a flip whose instant carries sub-milliseconds", func(t *testing.T) {
		const runID = "run-flip-subms"
		parked(t, runID)
		// The instant asked for is in the future of the prior marker's
		// floor, and carries sub-milliseconds: the marker is exactly that
		// instant at the stores' precision — not the raw instant, and not
		// the store's own clock.
		at := time.Now().Add(2 * time.Second)
		f, ok, err := fl.FlipToQueued(ctx, runID, store.RunStatusFailedResumable, at)
		if err != nil || !ok {
			t.Fatalf("flip = (%t, %v)", ok, err)
		}
		want := at.Truncate(time.Millisecond)
		if !f.At.Equal(want) {
			t.Fatalf("the flip's marker = %v, want the asked instant at the stores' precision (%v)", f.At, want)
		}
		if r, err := s.LoadRun(ctx, runID); err != nil || r.QueuedAt == nil || !r.QueuedAt.Equal(want) {
			t.Fatalf("stored marker = %v (%v), want %v", r, err, want)
		}
	})

	t.Run("two flips inside one millisecond", func(t *testing.T) {
		const runID = "run-flip-same-ms"
		parked(t, runID)
		// Both flips ask for the same millisecond. B's flip lands while the
		// run is A's attempt, so its marker is A's plus the millisecond A
		// occupies: two distinct attempts, and A's revert — whose match is
		// A's marker — cannot land on B's.
		at := time.Now().Add(-time.Second)
		a, ok, err := fl.FlipToQueued(ctx, runID, store.RunStatusFailedResumable, at)
		if err != nil || !ok {
			t.Fatalf("A's flip = (%t, %v)", ok, err)
		}
		// A's attempt is cancelled; B's resume flips the same requested
		// instant back.
		if ok, err := s.UpdateRunStatusIf(ctx, runID, store.RunStatusCancelled, "operator", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
			t.Fatalf("cancel: %v %v", ok, err)
		}
		b, ok, err := fl.FlipToQueued(ctx, runID, store.RunStatusCancelled, at)
		if err != nil || !ok {
			t.Fatalf("B's flip = (%t, %v)", ok, err)
		}
		if !b.At.After(a.At) {
			t.Fatalf("two flips inside one millisecond share the marker %v: the first revert's match is the second's attempt", a.At)
		}
		if r, err := s.LoadRun(ctx, runID); err != nil || r.QueuedAt == nil || !r.QueuedAt.Equal(b.At) {
			t.Fatalf("after B's flip: %v (%v), want queued at %v", r, err, b.At)
		}
		if changed, err := fl.RevertQueuedFlip(ctx, runID, a, "stale"); err != nil || changed {
			t.Fatalf("A's revert at B's attempt = (%t, %v), want (false, nil)", changed, err)
		}
		if changed, err := fl.RevertQueuedFlip(ctx, runID, b, "queue resume: B refused"); err != nil || !changed {
			t.Fatalf("B's revert = (%t, %v), want (true, nil)", changed, err)
		}
		r, err := s.LoadRun(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		// The cancellation carried A's marker, and it goes back with it.
		if r.Status != store.RunStatusCancelled || r.QueuedAt == nil || !r.QueuedAt.Equal(a.At) {
			t.Fatalf("after B's revert: status %s queued_at %v, want what B replaced — the cancellation at A's marker %v", r.Status, r.QueuedAt, a.At)
		}
	})
}

// testQueuedAttemptClaim: a queued run is claimed for the attempt a delivery
// names and no other: a delivery published before the run was queued again
// does not claim the newer attempt; the attempt's own delivery does, once.
func testQueuedAttemptClaim(t *testing.T, s store.RunStore) {
	t.Helper()
	claimer := store.AsQueuedAttemptClaimer(s)
	if claimer == nil {
		t.Skip("backend does not implement QueuedAttemptClaimer")
	}
	ctx := testCtx()
	const runID = "run-queued-claim"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.UpdateRunStatus(ctx, runID, store.RunStatusFailedResumable, "boom"); err != nil {
		t.Fatalf("UpdateRunStatus: %v", err)
	}
	if _, err := claimer.ClaimQueuedRunIfAttempt(ctx, runID, time.Time{}); err == nil {
		t.Fatal("a claim without published_at: want an error")
	}
	changed, err := claimer.ClaimQueuedRunIfAttempt(ctx, runID, time.Now().Add(time.Hour))
	if err != nil || changed {
		t.Fatalf("claim of a run not queued = (%t, %v), want (false, nil)", changed, err)
	}
	changed, err = s.UpdateRunStatusIf(ctx, runID, store.RunStatusQueued, "", []store.RunStatus{store.RunStatusFailedResumable})
	if err != nil || !changed {
		t.Fatalf("queued flip = (%t, %v), want (true, nil)", changed, err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil || r.QueuedAt == nil {
		t.Fatalf("LoadRun queued marker = (%v, %v), want non-nil", r, err)
	}
	changed, err = claimer.ClaimQueuedRunIfAttempt(ctx, runID, r.QueuedAt.Add(-time.Second))
	if err != nil || changed {
		t.Fatalf("claim by a delivery published before the attempt = (%t, %v), want (false, nil)", changed, err)
	}
	if got := loadRunOrFatal(ctx, t, s, runID); got.Status != store.RunStatusQueued {
		t.Fatalf("after the stale claim: %v, want still queued", got.Status)
	}
	changed, err = claimer.ClaimQueuedRunIfAttempt(ctx, runID, r.QueuedAt.Add(time.Second))
	if err != nil || !changed {
		t.Fatalf("claim by the attempt's delivery = (%t, %v), want (true, nil)", changed, err)
	}
	if got := loadRunOrFatal(ctx, t, s, runID); got.Status != store.RunStatusRunning {
		t.Fatalf("after the claim: %v, want running", got.Status)
	}
	changed, err = claimer.ClaimQueuedRunIfAttempt(ctx, runID, r.QueuedAt.Add(time.Second))
	if err != nil || changed {
		t.Fatalf("a second claim of the same attempt = (%t, %v), want (false, nil)", changed, err)
	}
}

func testCodemodeQuotaResumeClaim(t *testing.T, s store.RunStore) {
	ctx := testCtx()
	claimer := store.AsCodemodeQuotaResumeClaimer(s)
	if claimer == nil {
		t.Fatal("backend does not implement CodemodeQuotaResumeClaimer")
	}
	const id = "run-codemode-quota-claim"
	r, err := s.CreateRun(ctx, id, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	prior := scripthost.Limits{StoreEntries: 3, StoreBytes: 60, ToolCalls: 17}
	r.CodemodeBoundsOverride = &prior
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	const pointer = "pause-1"
	if err := s.PauseRun(ctx, id, &store.Checkpoint{NodeID: "gate", InteractionID: pointer}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UpdateRunStatusIf(ctx, id, store.RunStatusQueued, "", []store.RunStatus{store.RunStatusPausedWaitingHuman}); err != nil || !ok {
		t.Fatalf("queue pause: changed=%v err=%v", ok, err)
	}
	before, err := s.LoadRun(ctx, id)
	if err != nil || before.QueuedAt == nil {
		t.Fatalf("read queued attempt: run=%+v err=%v", before, err)
	}
	claim := store.CodemodeQuotaResumeClaim{ExpectedStatus: store.RunStatusQueued, QueuedAt: *before.QueuedAt}
	quota := store.CodemodeScratchLimits{Bytes: 100}
	for _, marker := range []time.Time{before.QueuedAt.Add(-time.Millisecond), before.QueuedAt.Add(time.Millisecond)} {
		stale := claim
		stale.QueuedAt = marker
		if got, err := claimer.ClaimResumeWithCodemodeQuota(ctx, id, stale, quota); err != nil || got != nil {
			t.Fatalf("different marker %s: bounds=%+v err=%v", marker, got, err)
		}
	}
	for _, bad := range []store.CodemodeScratchLimits{{}, {Bytes: -1}, {Entries: -1, Bytes: 100}} {
		if got, err := claimer.ClaimResumeWithCodemodeQuota(ctx, id, claim, bad); err == nil || got != nil {
			t.Fatalf("invalid quota %+v: bounds=%+v err=%v", bad, got, err)
		}
	}
	for _, marker := range []time.Time{{}, before.QueuedAt.Add(time.Nanosecond)} {
		invalid := claim
		invalid.QueuedAt = marker
		if got, err := claimer.ClaimResumeWithCodemodeQuota(ctx, id, invalid, quota); err == nil || got != nil {
			t.Fatalf("invalid exact marker %s: bounds=%+v err=%v", marker, got, err)
		}
	}
	staleMeta := store.RunOutcomeMeta{Code: store.FailureDLQParked, ExactQueuedAt: before.QueuedAt.Add(-time.Millisecond)}
	published := before.QueuedAt.Add(time.Second)
	if changed, err := s.UpdateRunOutcome(ctx, id, store.RunStatusFailedResumable, "stale DLQ", staleMeta, []store.RunStatus{store.RunStatusQueued}); err != nil || changed {
		t.Fatalf("DLQ verdict for different marker: changed=%v err=%v", changed, err)
	}
	if rel := store.AsQueuedResumeReleaser(s); rel != nil {
		if changed, err := rel.ReleaseQueuedRunIfAttempt(ctx, id, store.RunStatusPausedWaitingHuman, "stale refusal", published, staleMeta); err != nil || changed {
			t.Fatalf("release for different marker: changed=%v err=%v", changed, err)
		}
	}
	if recorder, ok := s.(store.PreEngineRefusalRecorder); ok {
		if result, err := recorder.RecordPreEngineRefusal(ctx, id, store.PreEngineRefusalRequest{
			Phase: "usage_cap", Code: store.FailureUsageLimitBlocked, Message: "stale refusal",
			Disposition: store.PreEngineUsagePark, PublishedAt: published, ExactQueuedAt: staleMeta.ExactQueuedAt,
		}); err != nil || result.Changed {
			t.Fatalf("pre-engine refusal for different marker: %+v err=%v", result, err)
		}
	}
	queued, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if queued.Status != store.RunStatusQueued || queued.Checkpoint == nil || queued.Checkpoint.InteractionID != pointer || queued.CASVersion != before.CASVersion ||
		queued.CodemodeBoundsOverride == nil || *queued.CodemodeBoundsOverride != prior {
		t.Fatalf("losing delivery changed queued run: status=%s checkpoint=%+v version=%d bounds=%+v", queued.Status, queued.Checkpoint, queued.CASVersion, queued.CodemodeBoundsOverride)
	}
	want := prior
	want.StoreBytes = 100
	got, err := claimer.ClaimResumeWithCodemodeQuota(ctx, id, claim, quota)
	if err != nil || got == nil || *got != want {
		t.Fatalf("winning claim bounds=%+v, want %+v; err=%v", got, want, err)
	}
	if got, err := claimer.ClaimResumeWithCodemodeQuota(ctx, id, claim, store.CodemodeScratchLimits{Entries: 99}); err != nil || got != nil {
		t.Fatalf("duplicate delivery: bounds=%+v err=%v", got, err)
	}
	claimed, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Status != store.RunStatusRunning || claimed.Checkpoint == nil || claimed.Checkpoint.NodeID != "gate" || claimed.Checkpoint.InteractionID != "" ||
		claimed.CASVersion != before.CASVersion+1 || claimed.CodemodeQuotaClaimedAt == nil || !claimed.CodemodeQuotaClaimedAt.Equal(claim.QueuedAt) || claimed.CodemodeBoundsOverride == nil || *claimed.CodemodeBoundsOverride != want {
		t.Fatalf("claim was not one durable transition: status=%s checkpoint=%+v version=%d bounds=%+v", claimed.Status, claimed.Checkpoint, claimed.CASVersion, claimed.CodemodeBoundsOverride)
	}
	if err := s.UpdateRunStatus(ctx, id, store.RunStatusFailedResumable, "retry"); err != nil {
		t.Fatal(err)
	}
	parked, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	observed := store.CodemodeQuotaResumeClaim{ExpectedStatus: parked.Status, ExpectedVersion: parked.CASVersion}
	if changed, err := s.UpdateRunStatusIf(ctx, id, store.RunStatusQueued, "", []store.RunStatus{observed.ExpectedStatus}); err != nil || !changed {
		t.Fatalf("concurrently queue direct resume: changed=%v err=%v", changed, err)
	}
	if got, err := claimer.ClaimResumeWithCodemodeQuota(ctx, id, observed, quota); err != nil || got != nil {
		t.Fatalf("direct claim crossed into queued: bounds=%+v err=%v", got, err)
	}
	if err := s.UpdateRunStatus(ctx, id, store.RunStatusFailedResumable, "ABA"); err != nil {
		t.Fatal(err)
	}
	if got, err := claimer.ClaimResumeWithCodemodeQuota(ctx, id, observed, quota); err != nil || got != nil {
		t.Fatalf("direct claim crossed a same-status ABA: bounds=%+v err=%v", got, err)
	}
	wrongReplay := store.CodemodeQuotaResumeClaim{ExpectedStatus: store.RunStatusFailedResumable, QueuedAt: claim.QueuedAt}
	afterABA, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	wrongReplay.ExpectedVersion = afterABA.CASVersion
	if got, err := claimer.ClaimResumeWithCodemodeQuota(ctx, id, wrongReplay, store.CodemodeScratchLimits{}); err != nil || got != nil {
		t.Fatalf("spent retry for previous exact marker: bounds=%+v err=%v", got, err)
	}
	if afterABA.QueuedAt == nil {
		t.Fatal("ABA attempt has no marker")
	}
	wrongReplay.QueuedAt = *afterABA.QueuedAt
	if got, err := claimer.ClaimResumeWithCodemodeQuota(ctx, id, wrongReplay, store.CodemodeScratchLimits{}); err != nil || got != nil {
		t.Fatalf("retry for matching but unclaimed marker: bounds=%+v err=%v", got, err)
	}
	parked, err = s.LoadRun(ctx, id)
	if err != nil || parked.CodemodeBoundsOverride == nil || *parked.CodemodeBoundsOverride != want || parked.Error != "ABA" {
		t.Fatalf("stale claims changed parked run: run=%+v err=%v", parked, err)
	}
	observed.ExpectedVersion = parked.CASVersion
	want.StoreEntries = 4
	got, err = claimer.ClaimResumeWithCodemodeQuota(ctx, id, observed, store.CodemodeScratchLimits{Entries: 4})
	if err != nil || got == nil || *got != want {
		t.Fatalf("direct claim of observed row: bounds=%+v, want %+v; err=%v", got, want, err)
	}
	const withoutPrior = "run-codemode-quota-no-prior"
	if _, err := s.CreateRun(ctx, withoutPrior, "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, withoutPrior, store.RunStatusFailedResumable, "retry"); err != nil {
		t.Fatal(err)
	}
	withoutBounds, err := s.LoadRun(ctx, withoutPrior)
	if err != nil {
		t.Fatal(err)
	}
	got, err = claimer.ClaimResumeWithCodemodeQuota(ctx, withoutPrior, store.CodemodeQuotaResumeClaim{ExpectedStatus: withoutBounds.Status, ExpectedVersion: withoutBounds.CASVersion}, quota)
	if err != nil || got == nil || *got != (scripthost.Limits{StoreBytes: 100}) {
		t.Fatalf("claim without prior bounds: bounds=%+v err=%v", got, err)
	}
}

// testQueuedResumeRelease: a resume nobody claimed goes back to the status
// it came from — a paused run with its pending question — only for its own
// attempt, and never to a status a resume does not come from.
func testQueuedResumeRelease(t *testing.T, s store.RunStore) {
	t.Helper()
	rel := store.AsQueuedResumeReleaser(s)
	if rel == nil {
		t.Skip("backend does not implement QueuedResumeReleaser")
	}
	ctx := testCtx()
	const runID = "run-queued-release"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.PauseRun(ctx, runID, &store.Checkpoint{NodeID: "gate", InteractionID: runID + "_gate"}); err != nil {
		t.Fatalf("PauseRun: %v", err)
	}
	changed, err := s.UpdateRunStatusIf(ctx, runID, store.RunStatusQueued, "", []store.RunStatus{store.RunStatusPausedWaitingHuman})
	if err != nil || !changed {
		t.Fatalf("queued flip = (%t, %v), want (true, nil)", changed, err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil || r.QueuedAt == nil {
		t.Fatalf("LoadRun queued marker = (%v, %v), want non-nil", r, err)
	}
	meta := store.RunOutcomeMeta{Code: store.FailureResumeInvalid}
	if _, err := rel.ReleaseQueuedRunIfAttempt(ctx, runID, store.RunStatusRunning, "refused", r.QueuedAt.Add(time.Second), meta); err == nil {
		t.Fatal("released to running: want an error, running is not a status a resume comes from")
	}
	changed, err = rel.ReleaseQueuedRunIfAttempt(ctx, runID, store.RunStatusPausedWaitingHuman, "refused", r.QueuedAt.Add(-time.Second), meta)
	if err != nil || changed {
		t.Fatalf("stale attempt release = (%t, %v), want (false, nil)", changed, err)
	}
	changed, err = rel.ReleaseQueuedRunIfAttempt(ctx, runID, store.RunStatusPausedWaitingHuman, "resume refused before its claim", r.QueuedAt.Add(time.Second), meta)
	if err != nil || !changed {
		t.Fatalf("current attempt release = (%t, %v), want (true, nil)", changed, err)
	}
	got, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.RunStatusPausedWaitingHuman || got.Error != "resume refused before its claim" {
		t.Fatalf("released run = %s %q, want paused_waiting_human with the refusal", got.Status, got.Error)
	}
	if got.Checkpoint == nil || got.Checkpoint.InteractionID != runID+"_gate" {
		t.Fatalf("the released run lost its pending question: %+v", got.Checkpoint)
	}
	if got.FailureCode != "" {
		t.Fatalf("a paused run carries failure code %q", got.FailureCode)
	}
}

func testQueuedAttemptCAS(t *testing.T, s store.RunStore) {
	t.Helper()
	attempts := store.AsQueuedAttemptStore(s)
	if attempts == nil {
		t.Skip("backend does not implement QueuedAttemptStore")
	}
	ctx := testCtx()
	const runID = "run-queued-attempt"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.UpdateRunStatus(ctx, runID, store.RunStatusFailedResumable, "retry"); err != nil {
		t.Fatalf("mark resumable: %v", err)
	}
	changed, err := s.UpdateRunStatusIf(ctx, runID, store.RunStatusQueued, "", []store.RunStatus{store.RunStatusFailedResumable})
	if err != nil || !changed {
		t.Fatalf("claim queued attempt = (%t, %v), want (true, nil)", changed, err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil || r.QueuedAt == nil {
		t.Fatalf("LoadRun queued marker = (%v, %v), want non-nil", r, err)
	}

	// A delivery from before this requeue must not fail the new attempt.
	changed, err = attempts.FailQueuedRunIfAttempt(ctx, runID, "stale", r.QueuedAt.Add(-time.Second), store.RunOutcomeMeta{Code: store.FailureDLQParked, Continuation: store.ContinuationFinal})
	if err != nil || changed {
		t.Fatalf("stale attempt CAS = (%t, %v), want (false, nil)", changed, err)
	}
	if got, _ := s.LoadRun(ctx, runID); got == nil || got.Status != store.RunStatusQueued {
		t.Fatalf("stale attempt changed run to %+v, want queued", got)
	}

	// The delivery belonging to this attempt may perform the terminal flip.
	changed, err = attempts.FailQueuedRunIfAttempt(ctx, runID, "schema mismatch", r.QueuedAt.Add(time.Second), store.RunOutcomeMeta{Code: store.FailureDLQParked, Continuation: store.ContinuationFinal})
	if err != nil || !changed {
		t.Fatalf("current attempt CAS = (%t, %v), want (true, nil)", changed, err)
	}
	got, _ := s.LoadRun(ctx, runID)
	if got == nil || got.Status != store.RunStatusFailedResumable {
		t.Fatalf("current attempt left run at %+v, want failed_resumable", got)
	}
	// The park's typed WHY rides the same write as the flip: a DLQ park
	// with an empty code reads as a quota pause to the gate notice.
	if got.FailureCode != store.FailureDLQParked {
		t.Fatalf("FailureCode after the admission park = %q, want %s (the notice keys on it)", got.FailureCode, store.FailureDLQParked)
	}
	if got.ContinuationState != store.ContinuationFinal {
		t.Fatalf("ContinuationState after the admission park = %q, want final (nothing on the platform wakes a parked run)", got.ContinuationState)
	}
}

// testRunTrustRoundTrip pins the untrusted-workspace marker across BOTH store
// implementations. It is a conformance row rather than a per-store test
// because the credential resolver, the publish grant and the runner's commit
// check all read Trust off a run they LOADED: a backend that accepts the
// field and returns it empty turns every one of those controls off, silently
// and only in the deployment that uses that backend.
//
// RepoSHAExpected rides along for the same reason — a run whose pinned commit
// does not survive a round trip is fetched at whatever its ref points at now.
func testRunTrustRoundTrip(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const id = "run_trust_roundtrip"
	if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	// The zero value is the trusted default, and it must READ as trusted:
	// every run written before this field existed decodes to it.
	if !r.Trust.Trusted() {
		t.Fatalf("a freshly created run reads Trust = %q; want the trusted default", r.Trust)
	}
	r.Trust = store.RunTrustFork
	r.RepoSHAExpected = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	r.ForkAuthorSubject = conformanceForkAuthor
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	got, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun after save: %v", err)
	}
	if got.Trust != store.RunTrustFork {
		t.Errorf("persisted Trust = %q; want %q — a backend that drops it turns off the secret, grant and commit controls that read it back", got.Trust, store.RunTrustFork)
	}
	if got.Trust.Trusted() {
		t.Errorf("persisted Trust %q reads as TRUSTED after a round trip; want untrusted", got.Trust)
	}
	if got.RepoSHAExpected != "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef" {
		t.Errorf("persisted RepoSHAExpected = %q; want the pinned commit", got.RepoSHAExpected)
	}
	if got.ForkAuthorSubject != conformanceForkAuthor {
		t.Errorf("persisted ForkAuthorSubject = %q; want %q — a backend that drops it un-meters the fork author on every resume and on the runner's second charge", got.ForkAuthorSubject, conformanceForkAuthor)
	}
}

// conformanceForkAuthor is a fork author metering subject in
// orgusage.ForkAuthorSubject's spelling (storetest imports no orgusage).
const conformanceForkAuthor = "forkauthor|org-1|github|4242"

// testRunTrustImmutable pins the marker as WRITE-ONCE in both stores. A run's
// answer to "who wrote this code" never legitimately changes, and every
// capability the run is denied is read back from it — so a saver carrying the
// zero value (a binary too old to know the field, a stale full-document save)
// must not be able to clear it. A marker that can be cleared is one an
// attacker only has to race.
func testRunTrustImmutable(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const id = "run_trust_immutable"
	if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	// FIRST, the order the product actually produces: every launcher alive
	// today saves a run knowing nothing about trust, and only THEN does a lane
	// mark it. A backend that MATERIALISES the empty value on that first save
	// can never be marked afterwards — and an empty marker reads as
	// RunTrustDefault, i.e. TRUSTED, so the failure is silent and fail-OPEN:
	// every capability keyed on it stays granted. This is a different case
	// from the stale and rival saves below, and it is the one a write-once
	// rule most has to get right.
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun (a saver that knows no trust): %v", err)
	}
	marking, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun (marking): %v", err)
	}
	marking.Trust = store.RunTrustFork
	marking.RepoSHAExpected = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	marking.ForkAuthorSubject = conformanceForkAuthor
	if err := s.SaveRun(ctx, marking); err != nil {
		t.Fatalf("SaveRun (marking): %v", err)
	}
	if marked, lerr := s.LoadRun(ctx, id); lerr != nil {
		t.Fatalf("LoadRun after marking: %v", lerr)
	} else if marked.Trust != store.RunTrustFork {
		t.Fatalf("Trust = %q after a lane marked the run fork; want %q — a backend that materialised the empty value on the earlier save can never be marked, and an empty marker reads as TRUSTED", marked.Trust, store.RunTrustFork)
	}
	// A saver that does not know the fields: load, blank them, save.
	stale, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun (stale): %v", err)
	}
	stale.Trust = ""
	stale.RepoSHAExpected = ""
	stale.ForkAuthorSubject = ""
	if err := s.SaveRun(ctx, stale); err != nil {
		t.Fatalf("SaveRun (stale): %v", err)
	}
	got, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun after the stale save: %v", err)
	}
	if got.Trust != store.RunTrustFork {
		t.Errorf("Trust = %q after a save that carried the zero value; want %q — a cleared marker re-grants the publish grant, the tenant's secrets and the merge-time forge token", got.Trust, store.RunTrustFork)
	}
	if got.RepoSHAExpected == "" {
		t.Errorf("RepoSHAExpected was cleared by a stale save; want the pinned commit to survive")
	}
	// The fork lane's metering subject rides the same write-once contract:
	// cleared, every later gated resume is refused for want of an author to
	// meter, and every ungated re-entry skips the runner's second charge.
	if got.ForkAuthorSubject != conformanceForkAuthor {
		t.Errorf("ForkAuthorSubject = %q after a save that carried the zero value; want %q to survive", got.ForkAuthorSubject, conformanceForkAuthor)
	}
	// And a saver carrying a DIFFERENT non-empty value must not overwrite it
	// either: write-once means the first answer stands, whatever a later
	// writer believes. The two store twins disagreed here — one kept the
	// persisted value, the other let a non-empty incoming value win — and a
	// guarantee that depends on which store a deployment runs is not one.
	rival, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun (rival): %v", err)
	}
	rival.Trust = store.RunTrustDefault + "some-other-class"
	rival.RepoSHAExpected = "1111111111111111111111111111111111111111"
	rival.ForkAuthorSubject = "forkauthor|org-1|github|1"
	if err := s.SaveRun(ctx, rival); err != nil {
		t.Fatalf("SaveRun (rival): %v", err)
	}
	after, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun after the rival save: %v", err)
	}
	if after.Trust != store.RunTrustFork {
		t.Errorf("Trust = %q after a save carrying another class; want %q to stand — write-once means the first answer wins", after.Trust, store.RunTrustFork)
	}
	if after.RepoSHAExpected != "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef" {
		t.Errorf("RepoSHAExpected = %q after a rival save; want the original pin", after.RepoSHAExpected)
	}
	if after.ForkAuthorSubject != conformanceForkAuthor {
		t.Errorf("ForkAuthorSubject = %q after a rival save; want the original subject — re-pointing it moves the run's spend onto another author's bound", after.ForkAuthorSubject)
	}
}

// testForkSuppliedInputsRoundTrip pins the persisted record of the var keys
// an operator supplied to a fork, on both store twins. The engine's
// first-resume var gate reads it back long after the fork surface is out of
// scope — a backend that drops it turns the gate off silently, which is the
// exact hole the field exists to close (#1743). Unlike Trust it is NOT
// write-once: a judged-and-passed record is CLEARED by the engine, so the
// second half pins that an empty-list save really clears it.
func testForkSuppliedInputsRoundTrip(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const id = "run_fork_supplied_inputs"
	if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if len(r.ForkSuppliedInputs) != 0 {
		t.Fatalf("a freshly created run reads ForkSuppliedInputs = %v; want empty", r.ForkSuppliedInputs)
	}
	r.ForkSuppliedInputs = []string{"mode", "target"}
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	got, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun after save: %v", err)
	}
	if strings.Join(got.ForkSuppliedInputs, ",") != "mode,target" {
		t.Errorf("persisted ForkSuppliedInputs = %v; want [mode target] — a backend that drops it turns the first-resume var gate off silently", got.ForkSuppliedInputs)
	}
	got.ForkSuppliedInputs = nil
	if err := s.SaveRun(ctx, got); err != nil {
		t.Fatalf("SaveRun (clear): %v", err)
	}
	cleared, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun after clear: %v", err)
	}
	if len(cleared.ForkSuppliedInputs) != 0 {
		t.Errorf("ForkSuppliedInputs = %v after the clearing save; want empty — a record the engine judged and cleared must not come back", cleared.ForkSuppliedInputs)
	}
}

// testParentedRunCreator exercises the optional ParentedRunCreator surface
// (spawnRun's atomic child precreate, PR #193 M3): the ParentRunID must
// round-trip from the SINGLE create write — no follow-up SaveRun — and the
// child must be reachable through ListChildRuns. Also asserts the
// no-clobber contract (a reused id fails). Skipped otherwise.
func testParentedRunCreator(t *testing.T, s store.RunStore) {
	t.Helper()
	pc := store.AsParentedRunCreator(s)
	if pc == nil {
		t.Skip("backend does not implement ParentedRunCreator")
	}
	ctx := testCtx()
	const parentID = "run_parent"
	const childID = "run_child"
	if _, err := s.CreateRun(ctx, parentID, "demo", nil); err != nil {
		t.Fatalf("CreateRun(parent): %v", err)
	}
	child, err := pc.CreateChildRun(ctx, childID, "demo", parentID, map[string]any{"k": "v"})
	if err != nil {
		t.Fatalf("CreateChildRun: %v", err)
	}
	// The returned doc carries the parent link with no extra write.
	if child.ParentRunID != parentID {
		t.Errorf("CreateChildRun returned ParentRunID = %q; want %q", child.ParentRunID, parentID)
	}
	// It is durable: a fresh load sees the link (not just the in-memory copy).
	loaded, err := s.LoadRun(ctx, childID)
	if err != nil {
		t.Fatalf("LoadRun(child): %v", err)
	}
	if loaded.ParentRunID != parentID {
		t.Errorf("persisted ParentRunID = %q; want %q", loaded.ParentRunID, parentID)
	}
	if got := loaded.Inputs["k"]; got != "v" {
		t.Errorf("persisted Inputs[k] = %v; want v", got)
	}
	// And it is reachable through the child reverse query.
	kids, err := s.ListChildRuns(ctx, parentID)
	if err != nil {
		t.Fatalf("ListChildRuns: %v", err)
	}
	if !sameOrderedSlice(kids, []string{childID}) {
		t.Errorf("ListChildRuns(%s) = %v; want [%s]", parentID, kids, childID)
	}
	// No-clobber: reusing an id must fail, never reset the existing doc.
	if _, err := pc.CreateChildRun(ctx, childID, "demo", parentID, nil); err == nil {
		t.Errorf("CreateChildRun(duplicate id): expected error, got nil")
	}
}

// SeedParentRun creates the parent document a child run needs, or returns
// the one already there.
//
// CreateChildRun READS the parent to inherit its workspace provenance and
// refuses when it cannot (store.ErrChildParentUnreadable), so a fixture that
// names a parent id without creating one describes a state the product does
// not produce. Exported so every package's fixtures take the one shape, and a
// backend that changes what a parent must carry changes it here.
func SeedParentRun(t *testing.T, s store.RunStore, parentRunID string) *store.Run {
	t.Helper()
	if parentRunID == "" {
		return nil
	}
	ctx := testCtx()
	if existing, err := s.LoadRun(ctx, parentRunID); err == nil {
		return existing
	}
	parent, err := s.CreateRun(ctx, parentRunID, "seeded-parent", nil)
	if err != nil {
		t.Fatalf("storetest.SeedParentRun(%s): %v", parentRunID, err)
	}
	return parent
}

// testChildRunInheritsTrust pins the child stamp: a child run executes in its
// parent's workspace, so CreateChildRun gives it the parent's provenance —
// Trust, the pinned commit and the fork author's metering subject — in the
// create write itself. The readback is
// the assertion that matters: the child ENGINE adopts the document, and a
// backend that dropped the field on insert would hand it the trusted zero
// value.
func testChildRunInheritsTrust(t *testing.T, s store.RunStore) {
	t.Helper()
	pc := store.AsParentedRunCreator(s)
	if pc == nil {
		t.Skip("backend does not implement ParentedRunCreator")
	}
	ctx := testCtx()
	const pin = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	seed := func(id string, trust store.RunTrust) {
		t.Helper()
		if _, err := s.CreateRun(ctx, id, "parent", nil); err != nil {
			t.Fatalf("CreateRun(%s): %v", id, err)
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun(%s): %v", id, err)
		}
		r.Trust = trust
		if !trust.Trusted() {
			r.RepoSHAExpected = pin
			r.ForkAuthorSubject = conformanceForkAuthor
		}
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun(%s): %v", id, err)
		}
	}

	// The control: a child of an ordinary parent stays ordinary, so the arm
	// below is about inheritance and not about a store that marks every child.
	seed("child_trust_parent_ok", store.RunTrustDefault)
	if _, err := pc.CreateChildRun(ctx, "child_trust_ok", "child", "child_trust_parent_ok", nil); err != nil {
		t.Fatalf("CreateChildRun (trusted parent): %v", err)
	}
	ok, err := s.LoadRun(ctx, "child_trust_ok")
	if err != nil {
		t.Fatalf("LoadRun(child_trust_ok): %v", err)
	}
	if !ok.Trust.Trusted() || ok.RepoSHAExpected != "" || ok.ForkAuthorSubject != "" {
		t.Fatalf("a child of a trusted parent persisted Trust=%q RepoSHAExpected=%q ForkAuthorSubject=%q; want the trusted zero value, no pin and no author", ok.Trust, ok.RepoSHAExpected, ok.ForkAuthorSubject)
	}

	seed("child_trust_parent_fork", store.RunTrustFork)
	if _, err := pc.CreateChildRun(ctx, "child_trust_fork", "child", "child_trust_parent_fork", nil); err != nil {
		t.Fatalf("CreateChildRun (fork parent): %v", err)
	}
	fork, err := s.LoadRun(ctx, "child_trust_fork")
	if err != nil {
		t.Fatalf("LoadRun(child_trust_fork): %v", err)
	}
	if fork.Trust != store.RunTrustFork {
		t.Errorf("persisted child Trust = %q, want %q — a sub-bot of a fork run would execute the fork's checkout as the tenant's own", fork.Trust, store.RunTrustFork)
	}
	if fork.RepoSHAExpected != pin {
		t.Errorf("persisted child RepoSHAExpected = %q, want %q — the admitted commit still names what may run", fork.RepoSHAExpected, pin)
	}
	if fork.ForkAuthorSubject != conformanceForkAuthor {
		t.Errorf("persisted child ForkAuthorSubject = %q, want %q — a sub-bot of a fork run is its author's spend, and a child with no subject is refused on every gated resume", fork.ForkAuthorSubject, conformanceForkAuthor)
	}
}

// testChildOfAnUnreadableParentIsRefused pins the refusal, in every backend: a
// child naming a parent this store cannot read is not created, typed
// (store.ErrChildParentUnreadable), with the read's own error still in the
// chain. The orphan here would have been a TRUSTED child — nothing marks it —
// and it is refused all the same: an unknown provenance is not the trusted
// zero value, whatever the child would otherwise have been.
func testChildOfAnUnreadableParentIsRefused(t *testing.T, s store.RunStore) {
	t.Helper()
	pc := store.AsParentedRunCreator(s)
	if pc == nil {
		t.Skip("backend does not implement ParentedRunCreator")
	}
	ctx := testCtx()
	_, err := pc.CreateChildRun(ctx, "child_of_nobody", "child", "no_such_parent", nil)
	if err == nil {
		t.Fatal("a child naming a parent this store cannot read was created")
	}
	if !errors.Is(err, store.ErrChildParentUnreadable) {
		t.Errorf("refusal is not typed: %v (want %v)", err, store.ErrChildParentUnreadable)
	}
	if !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("refusal dropped the read's own error: %v (want %v in the chain)", err, store.ErrRunNotFound)
	}
	if _, lerr := s.LoadRun(ctx, "child_of_nobody"); !errors.Is(lerr, store.ErrRunNotFound) {
		t.Errorf("LoadRun(refused child) = %v, want %v — the refusal must write nothing", lerr, store.ErrRunNotFound)
	}
}

// testRunFilesStore exercises the optional RunFilesStore surface
// (tool-produced files — run reports, SBOMs — surfaced in the studio
// Artifacts panel) when the backend implements it. It writes files into
// the EnsureRunFilesDir scratch dir, then — for backends whose write
// target differs from their read source (Mongo: scratch→S3) — bridges via
// the RunFilesUploader before reading back. The filesystem backend needs
// no bridge (its scratch dir IS the read source), so the same assertions
// hold on both. Covers list ordering, nested paths, open round-trip,
// traversal rejection, and DeleteRun cleanup. Skipped otherwise.
func testRunFilesStore(t *testing.T, s store.RunStore) {
	t.Helper()
	rfs := store.AsRunFilesStore(s)
	if rfs == nil {
		t.Skip("backend does not implement RunFilesStore")
	}
	ctx := testCtx()
	const runID = "run_files"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Empty run: no files, open of a nonexistent path errors.
	if files, err := rfs.ListRunFiles(ctx, runID); err != nil || len(files) != 0 {
		t.Errorf("ListRunFiles(empty) = %v, %v; want empty, nil", files, err)
	}
	if _, _, err := rfs.OpenRunFile(ctx, runID, "nope.md"); err == nil {
		t.Errorf("OpenRunFile(missing): expected error")
	}

	// Write two files (one nested) into the scratch dir.
	dir, err := rfs.EnsureRunFilesDir(ctx, runID)
	if err != nil {
		t.Fatalf("EnsureRunFilesDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte("# Report\n"), 0o644); err != nil {
		t.Fatalf("write report.md: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "sbom.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatalf("write sbom.json: %v", err)
	}

	// Bridge scratch→durable when the backend needs it (cloud). No-op for
	// the filesystem backend (scratch dir is already the read source).
	if up := store.AsRunFilesUploader(s); up != nil {
		n, err := up.UploadRunFiles(ctx, runID)
		if err != nil {
			t.Fatalf("UploadRunFiles: %v", err)
		}
		if n != 2 {
			t.Errorf("UploadRunFiles count = %d; want 2", n)
		}
	}

	// List returns both, sorted by path.
	files, err := rfs.ListRunFiles(ctx, runID)
	if err != nil {
		t.Fatalf("ListRunFiles: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("ListRunFiles count = %d; want 2 (%+v)", len(files), files)
	}
	if files[0].Path != "report.md" || files[1].Path != "sub/sbom.json" {
		t.Errorf("ListRunFiles paths = %q, %q; want report.md, sub/sbom.json", files[0].Path, files[1].Path)
	}
	if files[0].Size != int64(len("# Report\n")) {
		t.Errorf("report.md size = %d; want %d", files[0].Size, len("# Report\n"))
	}

	// Open round-trip on the nested file.
	rc, info, err := rfs.OpenRunFile(ctx, runID, "sub/sbom.json")
	if err != nil {
		t.Fatalf("OpenRunFile(sub/sbom.json): %v", err)
	}
	body, _ := io.ReadAll(rc)
	rc.Close()
	if string(body) != `{"ok":true}` {
		t.Errorf("OpenRunFile body = %q; want %q", body, `{"ok":true}`)
	}
	if info.Path != "sub/sbom.json" {
		t.Errorf("OpenRunFile info.Path = %q; want sub/sbom.json", info.Path)
	}

	// Traversal + absolute paths are rejected (mapped to a not-found error).
	for _, bad := range []string{"../escape", "/etc/passwd", "sub/../../escape"} {
		if _, _, err := rfs.OpenRunFile(ctx, runID, bad); err == nil {
			t.Errorf("OpenRunFile(%q): expected rejection", bad)
		}
	}

	// DeleteRun sweeps the artifact files.
	if err := s.DeleteRun(ctx, runID); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if files, err := rfs.ListRunFiles(ctx, runID); err != nil || len(files) != 0 {
		t.Errorf("ListRunFiles after DeleteRun = %v, %v; want empty, nil", files, err)
	}
}

func testBackendSessionStore(t *testing.T, s store.RunStore) {
	t.Helper()
	bss := store.AsBackendSessionStore(s)
	if bss == nil {
		t.Skip("backend does not implement BackendSessionStore")
	}
	ctx := testCtx()
	const runID = "run_sesspack"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := bss.GetBackendSession(ctx, runID, "missing"); err == nil {
		t.Errorf("GetBackendSession(missing): expected error")
	}
	body := []byte("packed-session")
	if err := bss.PutBackendSession(ctx, runID, "ref1", body); err != nil {
		t.Fatalf("PutBackendSession: %v", err)
	}
	got, err := bss.GetBackendSession(ctx, runID, "ref1")
	if err != nil {
		t.Fatalf("GetBackendSession: %v", err)
	}
	if string(got) != string(body) {
		t.Errorf("GetBackendSession = %q, want %q", got, body)
	}
	if err := bss.DeleteBackendSession(ctx, runID, "ref1"); err != nil {
		t.Fatalf("DeleteBackendSession: %v", err)
	}
	if _, err := bss.GetBackendSession(ctx, runID, "ref1"); err == nil {
		t.Errorf("Get after Delete: expected error")
	}
	if err := bss.PutBackendSession(ctx, runID, "ref2", body); err != nil {
		t.Fatalf("Put ref2: %v", err)
	}
	if err := s.DeleteRun(ctx, runID); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if _, err := bss.GetBackendSession(ctx, runID, "ref2"); err == nil {
		t.Errorf("Get after DeleteRun: expected error")
	}
}

// testScratchBankStore exercises the optional ScratchBankStore surface (a
// parked run's scratch, ADR-106): a streamed round-trip, os.ErrNotExist for a
// run without a bank, a body shorter than its announced size refused without
// replacing the bank in place, Delete, and DeleteRun cleanup.
func testScratchBankStore(t *testing.T, s store.RunStore) {
	t.Helper()
	sbs := store.AsScratchBankStore(s)
	if sbs == nil {
		t.Skip("backend does not implement ScratchBankStore")
	}
	ctx := testCtx()
	const runID = "run_scratchbank"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := sbs.OpenScratchBank(ctx, runID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenScratchBank(no bank) = %v, want os.ErrNotExist", err)
	}
	read := func() string {
		t.Helper()
		rc, err := sbs.OpenScratchBank(ctx, runID)
		if err != nil {
			t.Fatalf("OpenScratchBank: %v", err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read scratch bank: %v", err)
		}
		return string(b)
	}
	body := "gzip'd tar of the scratch"
	if err := sbs.PutScratchBank(ctx, runID, strings.NewReader(body), int64(len(body))); err != nil {
		t.Fatalf("PutScratchBank: %v", err)
	}
	if got := read(); got != body {
		t.Fatalf("OpenScratchBank = %q, want %q", got, body)
	}
	if err := sbs.PutScratchBank(ctx, runID, strings.NewReader("short"), 1<<20); err == nil {
		t.Error("PutScratchBank accepted a body shorter than its announced size")
	}
	if got := read(); got != body {
		t.Fatalf("a short Put replaced the bank: %q", got)
	}
	if err := sbs.DeleteScratchBank(ctx, runID); err != nil {
		t.Fatalf("DeleteScratchBank: %v", err)
	}
	if _, err := sbs.OpenScratchBank(ctx, runID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open after Delete = %v, want os.ErrNotExist", err)
	}
	if err := sbs.PutScratchBank(ctx, runID, strings.NewReader(body), int64(len(body))); err != nil {
		t.Fatalf("PutScratchBank again: %v", err)
	}
	if err := s.DeleteRun(ctx, runID); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if _, err := sbs.OpenScratchBank(ctx, runID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open after DeleteRun = %v, want os.ErrNotExist", err)
	}
}

// testToolBlobStore exercises the optional ToolBlobStore surface (large
// per-tool-call I/O bodies served paginated to the studio Tools tab) when
// the backend implements it: write/read round-trip, offset+limit windows,
// eof semantics, past-the-end reads, kind validation, the os.ErrNotExist
// contract for a missing blob, and DeleteRun cleanup. Skipped otherwise.
func testToolBlobStore(t *testing.T, s store.RunStore) {
	t.Helper()
	tbs := store.AsToolBlobStore(s)
	if tbs == nil {
		t.Skip("backend does not implement ToolBlobStore")
	}
	ctx := testCtx()
	const runID = "run_toolblob"
	const tuid = "toolu_123"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Missing blob → os.ErrNotExist-compatible error, size 0. (eof is
	// meaningless on the error path and differs across backends, so it is
	// not asserted here.)
	if _, total, _, err := tbs.ReadToolBlob(ctx, runID, tuid, "output", 0, 0); !errors.Is(err, os.ErrNotExist) || total != 0 {
		t.Errorf("ReadToolBlob(missing) = total %d err %v; want 0, os.ErrNotExist", total, err)
	}

	// Kind validation rejects anything but input|output.
	if _, err := tbs.WriteToolBlob(ctx, runID, tuid, "bogus", []byte("x")); err == nil {
		t.Errorf("WriteToolBlob(bad kind): expected error")
	}
	if _, _, _, err := tbs.ReadToolBlob(ctx, runID, tuid, "bogus", 0, 0); err == nil {
		t.Errorf("ReadToolBlob(bad kind): expected error")
	}

	// Write input + output bodies.
	const output = "hello world"
	if n, err := tbs.WriteToolBlob(ctx, runID, tuid, "output", []byte(output)); err != nil || n != int64(len(output)) {
		t.Fatalf("WriteToolBlob(output) = %d, %v; want %d, nil", n, err, len(output))
	}
	if _, err := tbs.WriteToolBlob(ctx, runID, tuid, "input", []byte("the input")); err != nil {
		t.Fatalf("WriteToolBlob(input): %v", err)
	}

	// Full read.
	data, total, eof, err := tbs.ReadToolBlob(ctx, runID, tuid, "output", 0, 0)
	if err != nil || string(data) != output || total != int64(len(output)) || !eof {
		t.Fatalf("ReadToolBlob(all) = %q total %d eof %v err %v; want %q,%d,true", data, total, eof, err, output, len(output))
	}
	// Windowed read in the middle (not at eof).
	data, total, eof, err = tbs.ReadToolBlob(ctx, runID, tuid, "output", 4, 5)
	if err != nil || string(data) != "o wor" || total != int64(len(output)) || eof {
		t.Fatalf("ReadToolBlob(4,5) = %q total %d eof %v err %v; want %q,%d,false", data, total, eof, err, "o wor", len(output))
	}
	// From-offset to end.
	data, _, eof, err = tbs.ReadToolBlob(ctx, runID, tuid, "output", 6, 0)
	if err != nil || string(data) != "world" || !eof {
		t.Fatalf("ReadToolBlob(6,0) = %q eof %v err %v; want %q,true", data, eof, err, "world")
	}
	// Past-the-end.
	if data, _, eof, err := tbs.ReadToolBlob(ctx, runID, tuid, "output", 99, 0); err != nil || len(data) != 0 || !eof {
		t.Fatalf("ReadToolBlob(past end) = %q eof %v err %v; want empty,true,nil", data, eof, err)
	}
	// input is independent from output.
	if data, _, _, err := tbs.ReadToolBlob(ctx, runID, tuid, "input", 0, 0); err != nil || string(data) != "the input" {
		t.Errorf("ReadToolBlob(input) = %q, %v; want %q", data, err, "the input")
	}

	// Idempotent overwrite.
	if _, err := tbs.WriteToolBlob(ctx, runID, tuid, "output", []byte("replaced")); err != nil {
		t.Fatalf("WriteToolBlob(overwrite): %v", err)
	}
	if data, _, _, err := tbs.ReadToolBlob(ctx, runID, tuid, "output", 0, 0); err != nil || string(data) != "replaced" {
		t.Errorf("after overwrite = %q, %v; want %q", data, err, "replaced")
	}

	// DeleteRun sweeps the tool blobs too.
	if err := s.DeleteRun(ctx, runID); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if _, _, _, err := tbs.ReadToolBlob(ctx, runID, tuid, "output", 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ReadToolBlob after DeleteRun = %v; want os.ErrNotExist", err)
	}
}

// testTurnStore exercises the optional TurnStore surface (per-LLM-turn
// checkpoints backing the fork-from-here + per-node timeline features)
// when the backend implements it: write/load round-trip, ListTurns
// ordering, LatestTurn across loop iterations, LoadTurnAtIndex resolving
// on the highest iteration that has the turn, the messages sidecar, and
// the ErrTurnNotFound cases. Skipped for backends without the seam.
func testTurnStore(t *testing.T, s store.RunStore) {
	t.Helper()
	ts := store.AsTurnStore(s)
	if ts == nil {
		t.Skip("backend does not implement TurnStore")
	}
	ctx := testCtx()
	const runID = "run_turns"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Missing turn → ErrTurnNotFound on every lookup shape.
	if _, err := ts.LoadTurn(ctx, runID, "impl", 0, 0); !errors.Is(err, store.ErrTurnNotFound) {
		t.Errorf("LoadTurn(missing) = %v; want ErrTurnNotFound", err)
	}
	if _, err := ts.LatestTurn(ctx, runID, "impl"); !errors.Is(err, store.ErrTurnNotFound) {
		t.Errorf("LatestTurn(missing) = %v; want ErrTurnNotFound", err)
	}
	if _, err := ts.LoadTurnAtIndex(ctx, runID, "impl", 3); !errors.Is(err, store.ErrTurnNotFound) {
		t.Errorf("LoadTurnAtIndex(missing) = %v; want ErrTurnNotFound", err)
	}
	// ListTurns on an empty node is an empty slice, not an error.
	if turns, err := ts.ListTurns(ctx, runID, "impl", 0); err != nil || len(turns) != 0 {
		t.Errorf("ListTurns(empty) = %v, %v; want empty, nil", turns, err)
	}

	// Write a small ladder: node "impl" iter 0 turns {0,1,2}, iter 1 turn {0}.
	writes := []*store.TurnCheckpoint{
		{RunID: runID, NodeID: "impl", LoopIter: 0, TurnIndex: 0, Backend: "claw", Model: "m", FinishReason: "tool_use"},
		{RunID: runID, NodeID: "impl", LoopIter: 0, TurnIndex: 1, Backend: "claw"},
		{RunID: runID, NodeID: "impl", LoopIter: 0, TurnIndex: 2, Backend: "claw", SessionID: "sess-abc",
			TerminatedBackground: []string{"auditor (local_agent, t1)"},
			Messages:             []byte(`[{"role":"user","content":"hi"}]`)},
		{RunID: runID, NodeID: "impl", LoopIter: 1, TurnIndex: 0, Backend: "claw"},
	}
	for _, w := range writes {
		if err := ts.WriteTurn(ctx, w); err != nil {
			t.Fatalf("WriteTurn(%s/%d/%d): %v", w.NodeID, w.LoopIter, w.TurnIndex, err)
		}
	}

	// LoadTurn round-trip.
	got, err := ts.LoadTurn(ctx, runID, "impl", 0, 0)
	if err != nil {
		t.Fatalf("LoadTurn(0,0): %v", err)
	}
	if got.Backend != "claw" || got.Model != "m" || got.FinishReason != "tool_use" {
		t.Errorf("LoadTurn(0,0) fields: %+v", got)
	}

	// ListTurns returns iter-0 turns in ascending TurnIndex order.
	list, err := ts.ListTurns(ctx, runID, "impl", 0)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("ListTurns count: got %d want 3", len(list))
	}
	for i, tc := range list {
		if tc.TurnIndex != i {
			t.Errorf("ListTurns[%d].TurnIndex = %d want %d", i, tc.TurnIndex, i)
		}
	}

	// LatestTurn picks (highest loop_iter=1, its highest turn_index=0).
	latest, err := ts.LatestTurn(ctx, runID, "impl")
	if err != nil {
		t.Fatalf("LatestTurn: %v", err)
	}
	if latest.LoopIter != 1 || latest.TurnIndex != 0 {
		t.Errorf("LatestTurn = iter %d turn %d; want iter 1 turn 0", latest.LoopIter, latest.TurnIndex)
	}

	// LoadTurnAtIndex(2) resolves on iter 0 (only iter with turn 2).
	at2, err := ts.LoadTurnAtIndex(ctx, runID, "impl", 2)
	if err != nil {
		t.Fatalf("LoadTurnAtIndex(2): %v", err)
	}
	if at2.LoopIter != 0 || at2.TurnIndex != 2 {
		t.Errorf("LoadTurnAtIndex(2) = iter %d turn %d; want iter 0 turn 2", at2.LoopIter, at2.TurnIndex)
	}
	if at2.SessionID != "sess-abc" {
		t.Errorf("LoadTurnAtIndex(2).SessionID = %q; want sess-abc", at2.SessionID)
	}
	// The work that died with the turn's process travels with its session:
	// a run forked from the turn must tell its agent.
	if !reflect.DeepEqual(at2.TerminatedBackground, []string{"auditor (local_agent, t1)"}) {
		t.Errorf("LoadTurnAtIndex(2).TerminatedBackground = %v; want the persisted labels", at2.TerminatedBackground)
	}

	// Messages sidecar: present for the turn that carried one, not-found
	// for one that didn't.
	msgs, err := ts.LoadTurnMessages(ctx, runID, "impl", 0, 2)
	if err != nil {
		t.Fatalf("LoadTurnMessages(0,2): %v", err)
	}
	if !bytes.Equal(msgs, []byte(`[{"role":"user","content":"hi"}]`)) {
		t.Errorf("LoadTurnMessages(0,2) = %q; want the persisted blob", msgs)
	}
	if _, err := ts.LoadTurnMessages(ctx, runID, "impl", 0, 0); !errors.Is(err, store.ErrTurnNotFound) {
		t.Errorf("LoadTurnMessages(no blob) = %v; want ErrTurnNotFound", err)
	}

	// WriteTurn is an idempotent overwrite on the same key for the SAME
	// attempt, and a supersede for a DIFFERING one (#2806): the retried
	// node's new attempt becomes the coordinate's canonical record, and
	// the previous attempt stays enumerated — the baseline a usage
	// reconciliation sums keeps both.
	if err := ts.WriteTurn(ctx, &store.TurnCheckpoint{RunID: runID, NodeID: "impl", LoopIter: 0, TurnIndex: 0, Backend: "claw", Model: "m2"}); err != nil {
		t.Fatalf("WriteTurn(overwrite): %v", err)
	}
	if got, err := ts.LoadTurn(ctx, runID, "impl", 0, 0); err != nil || got.Model != "m2" {
		t.Errorf("after overwrite LoadTurn(0,0).Model = %v (err %v); want m2", got, err)
	}
	afterRetry, err := ts.ListTurns(ctx, runID, "impl", 0)
	if err != nil {
		t.Fatalf("ListTurns after retry: %v", err)
	}
	if len(afterRetry) != 4 {
		t.Fatalf("ListTurns after retry = %d rows, want 4 — turn 0 keeps both attempts plus turns 1 and 2", len(afterRetry))
	}
	if afterRetry[0].TurnIndex != 0 || afterRetry[0].Attempt != 1 || !afterRetry[0].Superseded || afterRetry[0].Model != "m" {
		t.Errorf("afterRetry[0] = turn %d attempt %d superseded %v model %q; want the superseded first attempt (0/1/true/m)",
			afterRetry[0].TurnIndex, afterRetry[0].Attempt, afterRetry[0].Superseded, afterRetry[0].Model)
	}
	if afterRetry[1].TurnIndex != 0 || afterRetry[1].Attempt != 2 || afterRetry[1].Superseded || afterRetry[1].Model != "m2" {
		t.Errorf("afterRetry[1] = turn %d attempt %d superseded %v model %q; want the latest attempt (0/2/false/m2)",
			afterRetry[1].TurnIndex, afterRetry[1].Attempt, afterRetry[1].Superseded, afterRetry[1].Model)
	}
	// The coordinate-addressed readers resolve the LATEST attempt.
	if latest, err := ts.LatestTurn(ctx, runID, "impl"); err != nil || latest.LoopIter != 1 {
		t.Errorf("LatestTurn after retry = iter %d (%v); want iter 1 — a supersede must not move the node's latest", latest.LoopIter, err)
	}
	// A byte-identical redelivery numbers no new attempt.
	if err := ts.WriteTurn(ctx, &store.TurnCheckpoint{RunID: runID, NodeID: "impl", LoopIter: 0, TurnIndex: 0, Backend: "claw", Model: "m2"}); err != nil {
		t.Fatalf("WriteTurn(redelivery): %v", err)
	}
	if rows, err := ts.ListTurns(ctx, runID, "impl", 0); err != nil || len(rows) != 4 {
		t.Errorf("after an identical redelivery ListTurns = %d rows (%v), want 4", len(rows), err)
	}

	// DeleteRun sweeps the turns too.
	if err := s.DeleteRun(ctx, runID); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if _, err := ts.LatestTurn(ctx, runID, "impl"); !errors.Is(err, store.ErrTurnNotFound) {
		t.Errorf("LatestTurn after DeleteRun = %v; want ErrTurnNotFound", err)
	}
}

// testRunLogStore exercises the optional RunLogStore surface (ADR-053)
// when the backend implements it: append/read/size round-trip, offset
// windows crossing chunk boundaries, idempotent duplicate-offset
// redelivery, and empty-log semantics.
func testRunLogStore(t *testing.T, s store.RunStore) {
	t.Helper()
	ls := store.AsRunLogStore(s)
	if ls == nil {
		t.Skip("backend does not implement RunLogStore")
	}
	ctx := testCtx()
	const runID = "run_logstore"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Empty log: size 0, nil range.
	if n, err := ls.RunLogSize(ctx, runID); err != nil || n != 0 {
		t.Fatalf("RunLogSize(empty) = %d, %v; want 0, nil", n, err)
	}
	if data, err := ls.ReadRunLogRange(ctx, runID, 0, 0); err != nil || len(data) != 0 {
		t.Fatalf("ReadRunLogRange(empty) = %q, %v; want empty, nil", data, err)
	}

	// Sequential appends.
	if err := ls.AppendRunLog(ctx, runID, 0, []byte("hello ")); err != nil {
		t.Fatalf("AppendRunLog #1: %v", err)
	}
	if err := ls.AppendRunLog(ctx, runID, 6, []byte("world")); err != nil {
		t.Fatalf("AppendRunLog #2: %v", err)
	}
	if n, err := ls.RunLogSize(ctx, runID); err != nil || n != 11 {
		t.Fatalf("RunLogSize = %d, %v; want 11, nil", n, err)
	}
	if data, err := ls.ReadRunLogRange(ctx, runID, 0, 0); err != nil || string(data) != "hello world" {
		t.Fatalf("ReadRunLogRange(all) = %q, %v; want %q", data, err, "hello world")
	}
	// Window crossing the chunk boundary, sliced on both edges.
	if data, err := ls.ReadRunLogRange(ctx, runID, 4, 9); err != nil || string(data) != "o wor" {
		t.Fatalf("ReadRunLogRange(4,9) = %q, %v; want %q", data, err, "o wor")
	}
	// From-offset to end.
	if data, err := ls.ReadRunLogRange(ctx, runID, 6, 0); err != nil || string(data) != "world" {
		t.Fatalf("ReadRunLogRange(6,0) = %q, %v; want %q", data, err, "world")
	}
	// Past-the-end window.
	if data, err := ls.ReadRunLogRange(ctx, runID, 11, 0); err != nil || len(data) != 0 {
		t.Fatalf("ReadRunLogRange(past end) = %q, %v; want empty, nil", data, err)
	}

	// Idempotent redelivery: re-appending an already-persisted chunk at
	// the same offset must succeed without corrupting the stream.
	if err := ls.AppendRunLog(ctx, runID, 6, []byte("world")); err != nil {
		t.Fatalf("AppendRunLog(duplicate) = %v; want idempotent nil", err)
	}
	if data, err := ls.ReadRunLogRange(ctx, runID, 0, 0); err != nil || string(data) != "hello world" {
		t.Fatalf("after duplicate append: ReadRunLogRange = %q, %v; want %q", data, err, "hello world")
	}
	if n, err := ls.RunLogSize(ctx, runID); err != nil || n != 11 {
		t.Fatalf("after duplicate append: RunLogSize = %d, %v; want 11", n, err)
	}
}

// testDeleteRun proves DeleteRun removes a run (with events) from both
// LoadRun and ListRuns, leaves a sibling run untouched, and is idempotent.
func testDeleteRun(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	for _, id := range []string{"run_del", "run_keep"} {
		if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
		if _, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
			t.Fatalf("AppendEvent %s: %v", id, err)
		}
		// Also write a run-log chunk so DeleteRun's cleanup of the
		// run_logs collection is exercised (it was omitted from the Mongo
		// children list — the run's raw log lived on until its TTL).
		if ls := store.AsRunLogStore(s); ls != nil {
			if err := ls.AppendRunLog(ctx, id, 0, []byte("log-"+id)); err != nil {
				t.Fatalf("AppendRunLog %s: %v", id, err)
			}
		}
	}

	if err := s.DeleteRun(ctx, "run_del"); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	// The deleted run's log chunks must be gone too (not just its record).
	if ls := store.AsRunLogStore(s); ls != nil {
		if n, err := ls.RunLogSize(ctx, "run_del"); err != nil || n != 0 {
			t.Errorf("RunLogSize(run_del) after delete = %d, %v; want 0, nil", n, err)
		}
		// Sibling's log survives.
		if n, _ := ls.RunLogSize(ctx, "run_keep"); n == 0 {
			t.Errorf("sibling run_keep log wiped by deleting run_del")
		}
	}
	if _, err := s.LoadRun(ctx, "run_del"); err == nil {
		t.Error("LoadRun after delete: want error, got nil")
	}
	ids, err := s.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == "run_del" {
			t.Errorf("ListRuns still contains deleted run: %v", ids)
		}
	}
	if !containsStr(ids, "run_keep") {
		t.Errorf("ListRuns dropped the sibling run_keep: %v", ids)
	}
	// Sibling's data survives.
	if _, err := s.LoadRun(ctx, "run_keep"); err != nil {
		t.Errorf("sibling run_keep gone after deleting run_del: %v", err)
	}
	// Idempotent: deleting an already-gone run is a no-op.
	if err := s.DeleteRun(ctx, "run_del"); err != nil {
		t.Errorf("second DeleteRun should be a no-op, got: %v", err)
	}

	// Durable tombstone: every late writer gets the TYPED refusal and
	// resurrects nothing. This is the contract that makes DeleteRun
	// final — before it, AppendEvent's MkdirAll (fs) and SaveRun's
	// upsert (Mongo) silently rebuilt deleted runs.
	if _, err := s.AppendEvent(ctx, "run_del", store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); !errors.Is(err, store.ErrRunDeleted) {
		t.Errorf("AppendEvent after delete: err = %v, want ErrRunDeleted", err)
	}
	if err := s.SaveRun(ctx, &store.Run{ID: "run_del", WorkflowName: "zombie", Status: store.RunStatusRunning}); !errors.Is(err, store.ErrRunDeleted) {
		t.Errorf("SaveRun after delete: err = %v, want ErrRunDeleted", err)
	}
	if _, err := s.CreateRun(ctx, "run_del", "zombie", nil); !errors.Is(err, store.ErrRunDeleted) {
		// Mongo CreateRun may not exist as a distinct guard (SaveRun
		// covers the upsert path); only enforce when the impl surfaced
		// a typed error at all.
		if err == nil {
			t.Errorf("CreateRun after delete resurrected the run")
		}
	}
	if err := s.AppendQueuedMessage(ctx, "run_del", store.QueuedUserMessage{ID: "late-msg", Text: "late"}); !errors.Is(err, store.ErrRunDeleted) {
		t.Errorf("AppendQueuedMessage after delete: err = %v, want ErrRunDeleted", err)
	}
	// LoadRun reports the deliberate deletion distinctly from absence.
	if _, err := s.LoadRun(ctx, "run_del"); !errors.Is(err, store.ErrRunDeleted) {
		t.Errorf("LoadRun after delete: err = %v, want ErrRunDeleted", err)
	}
	// And the run STILL doesn't reappear anywhere.
	ids, err = s.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if containsStr(ids, "run_del") {
		t.Errorf("late writers resurrected run_del in ListRuns: %v", ids)
	}

	// The tombstone is reaped past the retention horizon — and only then.
	if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Errorf("PruneDeletionMarkers(too old cutoff) = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Errorf("PruneDeletionMarkers(future cutoff) = (%d, %v), want (1, nil)", n, err)
	}
	// Post-reap, the id is a plain 404 again (history fully released).
	if _, err := s.LoadRun(ctx, "run_del"); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("LoadRun after tombstone reap: err = %v, want ErrRunNotFound", err)
	}
}

func containsStr(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func testWatchedIssues(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "run_watch", "demo", nil); err != nil {
		t.Fatal(err)
	}

	// Add merges + dedups, preserving insertion order.
	got, err := s.AddWatchedIssues(ctx, "run_watch", []string{"a", "b", "a", ""})
	if err != nil {
		t.Fatalf("AddWatchedIssues: %v", err)
	}
	if !sameSet(got, []string{"a", "b"}) {
		t.Errorf("after add: got %v want [a b]", got)
	}

	// A second add only appends the new entry.
	got, err = s.AddWatchedIssues(ctx, "run_watch", []string{"b", "c"})
	if err != nil {
		t.Fatalf("AddWatchedIssues #2: %v", err)
	}
	if !sameSet(got, []string{"a", "b", "c"}) {
		t.Errorf("after add #2: got %v want [a b c]", got)
	}

	// Persisted on the run record.
	r, err := s.LoadRun(ctx, "run_watch")
	if err != nil {
		t.Fatal(err)
	}
	if !sameSet(r.WatchedIssueIDs, []string{"a", "b", "c"}) {
		t.Errorf("LoadRun watched: got %v want [a b c]", r.WatchedIssueIDs)
	}

	// Remove drops the named entries.
	got, err = s.RemoveWatchedIssues(ctx, "run_watch", []string{"b", "missing"})
	if err != nil {
		t.Fatalf("RemoveWatchedIssues: %v", err)
	}
	if !sameSet(got, []string{"a", "c"}) {
		t.Errorf("after remove: got %v want [a c]", got)
	}

	// Removing the rest leaves an empty set.
	got, err = s.RemoveWatchedIssues(ctx, "run_watch", []string{"a", "c"})
	if err != nil {
		t.Fatalf("RemoveWatchedIssues #2: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("after remove all: got %v want empty", got)
	}
}

// testSubbotChildren exercises the subbot re-attach map: SetSubbotChild
// records a childRunID under a per-execution key (atomic per-key so distinct
// keys coexist), LoadRun surfaces it, and ClearSubbotChild removes exactly
// that key. Empty keys are silent no-ops.
func testSubbotChildren(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "run_subbot_parent", "demo", nil); err != nil {
		t.Fatal(err)
	}

	// Two distinct execution keys (e.g. two fan-out branches of the same
	// subbot node) coexist without clobbering each other.
	if err := s.SetSubbotChild(ctx, "run_subbot_parent", "node_a#branch_0", "child-A"); err != nil {
		t.Fatalf("SetSubbotChild A: %v", err)
	}
	if err := s.SetSubbotChild(ctx, "run_subbot_parent", "node_a#branch_1", "child-B"); err != nil {
		t.Fatalf("SetSubbotChild B: %v", err)
	}

	r, err := s.LoadRun(ctx, "run_subbot_parent")
	if err != nil {
		t.Fatal(err)
	}
	if r.SubbotChildren["node_a#branch_0"] != "child-A" || r.SubbotChildren["node_a#branch_1"] != "child-B" {
		t.Errorf("after set: got %v want {node_a#branch_0:child-A, node_a#branch_1:child-B}", r.SubbotChildren)
	}

	// Re-set overwrites the same key in place (re-attach to a fresh child
	// after the prior one ended badly).
	if err := s.SetSubbotChild(ctx, "run_subbot_parent", "node_a#branch_0", "child-A2"); err != nil {
		t.Fatalf("SetSubbotChild A2: %v", err)
	}

	// Clear removes exactly the named key, leaving the sibling.
	if err := s.ClearSubbotChild(ctx, "run_subbot_parent", "node_a#branch_0"); err != nil {
		t.Fatalf("ClearSubbotChild A: %v", err)
	}
	r, err = s.LoadRun(ctx, "run_subbot_parent")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.SubbotChildren["node_a#branch_0"]; ok {
		t.Errorf("after clear: node_a#branch_0 still present in %v", r.SubbotChildren)
	}
	if r.SubbotChildren["node_a#branch_1"] != "child-B" {
		t.Errorf("after clear: sibling lost, got %v", r.SubbotChildren)
	}

	// Empty key is a no-op on both paths.
	if err := s.SetSubbotChild(ctx, "run_subbot_parent", "", "ignored"); err != nil {
		t.Errorf("SetSubbotChild empty key: %v", err)
	}
	if err := s.ClearSubbotChild(ctx, "run_subbot_parent", ""); err != nil {
		t.Errorf("ClearSubbotChild empty key: %v", err)
	}
}

func testNodesServed(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "run_served", "demo", nil); err != nil {
		t.Fatal(err)
	}

	first := store.NodeServed{
		Backend:         "claude_code",
		Model:           "glm-4.6",
		DeclaredModel:   "anthropic/claude-opus-5",
		ContextWindow:   200_000,
		MaxOutputTokens: 8192,
		// Set here, not left zero: the comparisons below are struct
		// equality, so a field the fixture never populates proves
		// nothing about its bson tag — both twins would return "" and
		// agree. This is the only place the FS and Mongo halves are
		// held to the same NodeServed shape.
		Fingerprint: "facade:https://api.z.ai/api/anthropic",
		Provider:    "zai",
	}
	if err := s.RecordNodeServed(ctx, "run_served", "implement", first); err != nil {
		t.Fatalf("RecordNodeServed implement: %v", err)
	}
	second := store.NodeServed{Backend: "claw", Model: "openai/gpt-5.5"}
	if err := s.RecordNodeServed(ctx, "run_served", "review", second); err != nil {
		t.Fatalf("RecordNodeServed review: %v", err)
	}

	r, err := s.LoadRun(ctx, "run_served")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.NodesServed["implement"]; got != first {
		t.Errorf("implement = %+v, want %+v", got, first)
	}
	if got := r.NodesServed["review"]; got != second {
		t.Errorf("review = %+v, want %+v", got, second)
	}

	// Last write wins on the same node (a loop's last pass).
	updated := store.NodeServed{Backend: "pi", Model: "kimi-k2"}
	if err := s.RecordNodeServed(ctx, "run_served", "implement", updated); err != nil {
		t.Fatalf("RecordNodeServed overwrite: %v", err)
	}
	r, err = s.LoadRun(ctx, "run_served")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.NodesServed["implement"]; got != updated {
		t.Errorf("after overwrite implement = %+v, want %+v", got, updated)
	}
	if got := r.NodesServed["review"]; got != second {
		t.Errorf("sibling review lost: %+v", got)
	}

	if err := s.RecordNodeServed(ctx, "run_served", "", first); err != nil {
		t.Errorf("empty nodeID: %v", err)
	}
	if err := s.RecordNodeServed(ctx, "no-such-run", "n", first); err == nil {
		t.Error("unknown run returned no error")
	}
}

// testDeliverableWatchers pins ListDeliverableWatchers (#2636): the runs
// carrying at least one watched card AND in a status a notification can be
// delivered to (store.WatchDeliverableStatuses), created_at ascending, and
// nothing else — not a run that never watched, not one whose list is empty,
// not one that finished or is still queued. The sweeps that used to walk the
// whole store ask this instead, so an answer missing a watcher is a
// notification that never arrives, and one carrying a non-watcher is the
// whole-store cost creeping back: WatchedIssueIDs is never cleared when a
// run ends, so without the status predicate the answer would grow with
// every assistant that ever watched.
func testDeliverableWatchers(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()

	// save creates a run, stamps its watched cards and a controlled
	// CreatedAt through SaveRun (ordering must be deterministic across
	// backends), then drives it to status through the status writer — the
	// production path, which the FS and Mongo backends implement apart.
	save := func(id string, watched []string, createdAt time.Time, status store.RunStatus) {
		if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		r.WatchedIssueIDs = watched
		r.CreatedAt = createdAt
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
		if err := s.UpdateRunStatus(ctx, id, status, ""); err != nil {
			t.Fatalf("UpdateRunStatus %s → %s: %v", id, status, err)
		}
	}
	base := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	// Saved out of created_at order on purpose: the answer must re-sort.
	save("w_late", []string{"native:card-B"}, base.Add(4*time.Minute), store.RunStatusRunning)
	save("plain", nil, base.Add(1*time.Minute), store.RunStatusRunning)
	save("w_early", []string{"native:card-A", "native:card-B"}, base.Add(2*time.Minute), store.RunStatusRunning)
	save("w_paused", []string{"native:card-A"}, base.Add(3*time.Minute), store.RunStatusPausedWaitingHuman)
	save("emptied", []string{}, base.Add(5*time.Minute), store.RunStatusRunning)
	save("w_queued", []string{"native:card-A"}, base.Add(6*time.Minute), store.RunStatusQueued)
	save("w_done", []string{"native:card-A"}, base.Add(7*time.Minute), store.RunStatusFinished)

	got, err := s.ListDeliverableWatchers(ctx)
	if err != nil {
		t.Fatalf("ListDeliverableWatchers: %v", err)
	}
	if want := []string{"w_early", "w_paused", "w_late"}; !sameOrderedSlice(got, want) {
		t.Errorf("ListDeliverableWatchers = %v, want %v (running or paused-for-human watchers only, created_at ascending)", got, want)
	}

	// A watcher that drops its last card leaves the answer.
	r, err := s.LoadRun(ctx, "w_late")
	if err != nil {
		t.Fatalf("LoadRun w_late: %v", err)
	}
	r.WatchedIssueIDs = nil
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun w_late: %v", err)
	}
	got, err = s.ListDeliverableWatchers(ctx)
	if err != nil {
		t.Fatalf("ListDeliverableWatchers after unwatch: %v", err)
	}
	if want := []string{"w_early", "w_paused"}; !sameOrderedSlice(got, want) {
		t.Errorf("ListDeliverableWatchers after unwatch = %v, want %v", got, want)
	}

	// A watcher that ends leaves the answer the moment its status moves.
	if err := s.UpdateRunStatus(ctx, "w_paused", store.RunStatusFinished, ""); err != nil {
		t.Fatalf("UpdateRunStatus w_paused → finished: %v", err)
	}
	got, err = s.ListDeliverableWatchers(ctx)
	if err != nil {
		t.Fatalf("ListDeliverableWatchers after finish: %v", err)
	}
	if want := []string{"w_early"}; !sameOrderedSlice(got, want) {
		t.Errorf("ListDeliverableWatchers after w_paused finished = %v, want %v — a finished watcher consumes nothing", got, want)
	}

	// The in-place mutators are the production path: a run starts watching
	// through AddWatchedIssues and stops through RemoveWatchedIssues — and
	// the remove is a set subtraction that may leave an EMPTY list on the
	// document rather than no list at all. Emptied is "watches nothing".
	if _, err := s.AddWatchedIssues(ctx, "plain", []string{"native:card-C"}); err != nil {
		t.Fatalf("AddWatchedIssues plain: %v", err)
	}
	got, err = s.ListDeliverableWatchers(ctx)
	if err != nil {
		t.Fatalf("ListDeliverableWatchers after AddWatchedIssues: %v", err)
	}
	if want := []string{"plain", "w_early"}; !sameOrderedSlice(got, want) {
		t.Errorf("ListDeliverableWatchers after AddWatchedIssues = %v, want %v", got, want)
	}
	if _, err := s.RemoveWatchedIssues(ctx, "plain", []string{"native:card-C"}); err != nil {
		t.Fatalf("RemoveWatchedIssues plain: %v", err)
	}
	got, err = s.ListDeliverableWatchers(ctx)
	if err != nil {
		t.Fatalf("ListDeliverableWatchers after RemoveWatchedIssues: %v", err)
	}
	if want := []string{"w_early"}; !sameOrderedSlice(got, want) {
		t.Errorf("ListDeliverableWatchers after RemoveWatchedIssues emptied the list = %v, want %v — an emptied list is not a watcher", got, want)
	}
}

// testRunsForPR pins ListRunsForPR (#2636): the runs whose `pr_url` input is
// this pull request's URL, created_at ascending, and nothing else — not a
// run launched for another PR, not one with no pr_url input, nor a URL that
// differs by a trailing slash or by case only (the match is exact on the
// stored input: the forge's canonical URL on both sides for a forge-launched
// run, the caller's own string otherwise). The reviewer→fixer hand-off walks
// this answer newest-first; it used to walk every run of the tenant.
func testRunsForPR(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()

	save := func(id string, inputs map[string]any, createdAt time.Time) {
		if _, err := s.CreateRun(ctx, id, "review-pr", inputs); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		r.CreatedAt = createdAt
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
	}
	const pr = "https://forge.example/group/repo/-/merge_requests/7"
	base := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	save("pr7_late", map[string]any{"pr_url": pr, "sha": "b"}, base.Add(3*time.Minute))
	save("manual", map[string]any{"sha": "c"}, base.Add(1*time.Minute))
	save("pr7_early", map[string]any{"pr_url": pr, "sha": "a"}, base.Add(2*time.Minute))
	save("pr8", map[string]any{"pr_url": "https://forge.example/group/repo/-/merge_requests/8"}, base.Add(4*time.Minute))
	save("pr7_slash", map[string]any{"pr_url": "https://forge.example/group/repo/-/merge_requests/7/"}, base.Add(5*time.Minute))
	save("pr7_case", map[string]any{"pr_url": "https://forge.example/Group/Repo/-/merge_requests/7"}, base.Add(6*time.Minute))

	got, err := s.ListRunsForPR(ctx, pr)
	if err != nil {
		t.Fatalf("ListRunsForPR: %v", err)
	}
	if want := []string{"pr7_early", "pr7_late"}; !sameOrderedSlice(got, want) {
		t.Errorf("ListRunsForPR = %v, want %v (this PR's runs only, created_at ascending)", got, want)
	}
	for _, q := range []string{"https://forge.example/group/repo/-/merge_requests/9", ""} {
		got, err = s.ListRunsForPR(ctx, q)
		if err != nil {
			t.Fatalf("ListRunsForPR(%q): %v", q, err)
		}
		if len(got) != 0 {
			t.Errorf("ListRunsForPR(%q) = %v, want empty", q, got)
		}
	}
}

// testReverseTreeQueries exercises the run-tree reverse indexes
// (T4b, refs #125): ListRunsBySourceIssue projects the card←run edge
// (Source.IssueID), ListChildRuns projects a run's shard/child subtree
// (ParentRunID). Both must return exactly the matching ids, in
// created_at-ascending order, and nothing else.
func testReverseTreeQueries(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()

	// saveTree creates a run then stamps its tree edges + a controlled
	// CreatedAt (so ordering is deterministic across backends) via
	// SaveRun.
	saveTree := func(id, issueID, parentID string, createdAt time.Time) {
		if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		if issueID != "" {
			r.Source = &store.RunSource{Kind: store.RunSourceKindDispatcher, IssueID: issueID}
		}
		r.ParentRunID = parentID
		if parentID != "" {
			// Contract C3: subbot-spawned children also record WHICH node
			// spawned them; assert the field round-trips per backend below.
			r.ParentNodeID = "sb_node"
		}
		r.CreatedAt = createdAt
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
	}

	base := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	// Two runs off issue "native:card-A" (b then a, so we can assert the
	// query re-sorts by created_at ascending → [a_run, b_run]).
	saveTree("a_run", "native:card-A", "", base.Add(1*time.Minute))
	saveTree("b_run", "native:card-A", "", base.Add(2*time.Minute))
	// One run off a different card.
	saveTree("c_run", "native:card-B", "", base.Add(3*time.Minute))
	// A shard subtree under parent "a_run": two children + one unrelated.
	saveTree("shard_0", "", "a_run", base.Add(4*time.Minute))
	saveTree("shard_1", "", "a_run", base.Add(5*time.Minute))
	saveTree("orphan", "", "z_missing_parent", base.Add(6*time.Minute))

	t.Run("BySourceIssue", func(t *testing.T) {
		got, err := s.ListRunsBySourceIssue(ctx, "native:card-A")
		if err != nil {
			t.Fatalf("ListRunsBySourceIssue: %v", err)
		}
		if want := []string{"a_run", "b_run"}; !sameOrderedSlice(got, want) {
			t.Errorf("ListRunsBySourceIssue(card-A) = %v, want %v", got, want)
		}

		got, err = s.ListRunsBySourceIssue(ctx, "native:card-B")
		if err != nil {
			t.Fatalf("ListRunsBySourceIssue B: %v", err)
		}
		if want := []string{"c_run"}; !sameOrderedSlice(got, want) {
			t.Errorf("ListRunsBySourceIssue(card-B) = %v, want %v", got, want)
		}

		// Unknown issue + empty arg → empty, never nil-panic, never error.
		for _, q := range []string{"native:card-none", ""} {
			got, err = s.ListRunsBySourceIssue(ctx, q)
			if err != nil {
				t.Fatalf("ListRunsBySourceIssue(%q): %v", q, err)
			}
			if len(got) != 0 {
				t.Errorf("ListRunsBySourceIssue(%q) = %v, want empty", q, got)
			}
		}
	})

	t.Run("ChildRuns", func(t *testing.T) {
		got, err := s.ListChildRuns(ctx, "a_run")
		if err != nil {
			t.Fatalf("ListChildRuns: %v", err)
		}
		if want := []string{"shard_0", "shard_1"}; !sameOrderedSlice(got, want) {
			t.Errorf("ListChildRuns(a_run) = %v, want %v", got, want)
		}

		// A parent with no children (b_run) + empty arg → empty.
		for _, q := range []string{"b_run", ""} {
			got, err = s.ListChildRuns(ctx, q)
			if err != nil {
				t.Fatalf("ListChildRuns(%q): %v", q, err)
			}
			if len(got) != 0 {
				t.Errorf("ListChildRuns(%q) = %v, want empty", q, got)
			}
		}

		// ParentNodeID must round-trip alongside ParentRunID (contract C3).
		child, err := s.LoadRun(ctx, "shard_0")
		if err != nil {
			t.Fatalf("LoadRun shard_0: %v", err)
		}
		if child.ParentNodeID != "sb_node" {
			t.Errorf("shard_0 ParentNodeID = %q, want %q", child.ParentNodeID, "sb_node")
		}
	})
}

// testScheduleReverseQuery exercises ListRunsBySchedule (the
// schedule←run reverse edge counted by the pkg/schedgate overlap
// gate): exactly the matching ids, created_at ascending, empty for
// unknown/empty schedule ids, and ScheduleID/ScheduleName round-trip
// on RunSource.
func testScheduleReverseQuery(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()

	saveScheduled := func(id, scheduleID string, createdAt time.Time) {
		if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		if scheduleID != "" {
			r.Source = &store.RunSource{
				Kind:         store.RunSourceKindSchedule,
				ScheduleID:   scheduleID,
				ScheduleName: scheduleID + "-label",
			}
		}
		r.CreatedAt = createdAt
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
	}

	base := time.Date(2026, 7, 17, 2, 0, 0, 0, time.UTC)
	// Saved out of chronological order to assert the query re-sorts.
	saveScheduled("sched_b", "weekly-audit", base.Add(2*time.Minute))
	saveScheduled("sched_a", "weekly-audit", base.Add(1*time.Minute))
	saveScheduled("sched_other", "nightly-docs", base.Add(3*time.Minute))
	saveScheduled("manual", "", base.Add(4*time.Minute))

	got, err := s.ListRunsBySchedule(ctx, "weekly-audit")
	if err != nil {
		t.Fatalf("ListRunsBySchedule: %v", err)
	}
	if want := []string{"sched_a", "sched_b"}; !sameOrderedSlice(got, want) {
		t.Errorf("ListRunsBySchedule(weekly-audit) = %v, want %v", got, want)
	}

	for _, q := range []string{"absent-schedule", ""} {
		got, err = s.ListRunsBySchedule(ctx, q)
		if err != nil {
			t.Fatalf("ListRunsBySchedule(%q): %v", q, err)
		}
		if len(got) != 0 {
			t.Errorf("ListRunsBySchedule(%q) = %v, want empty", q, got)
		}
	}

	r, err := s.LoadRun(ctx, "sched_a")
	if err != nil {
		t.Fatalf("LoadRun sched_a: %v", err)
	}
	if r.Source == nil || r.Source.Kind != store.RunSourceKindSchedule ||
		r.Source.ScheduleID != "weekly-audit" || r.Source.ScheduleName != "weekly-audit-label" {
		t.Errorf("RunSource round-trip mismatch: %+v", r.Source)
	}
}

// sameOrderedSlice reports whether got and want are element-wise equal
// in the SAME order (the reverse-tree queries guarantee created_at
// ascending, so ordering is part of the contract).
func sameOrderedSlice(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// sameSet reports whether got and want contain the same elements,
// order-insensitive (Mongo's $addToSet does not guarantee ordering).
func sameSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	seen := make(map[string]int, len(got))
	for _, g := range got {
		seen[g]++
	}
	for _, w := range want {
		seen[w]--
	}
	for _, v := range seen {
		if v != 0 {
			return false
		}
	}
	return true
}

func testCreateLoad(t *testing.T, s store.RunStore, opts Opts) {
	t.Helper()
	in := map[string]any{"foo": "bar"}
	r, err := s.CreateRun(testCtx(), "run_1", "demo", in)
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if r.ID != "run_1" {
		t.Errorf("ID: got %q", r.ID)
	}
	if r.Status != opts.InitialStatus {
		t.Errorf("Status: got %q want %q", r.Status, opts.InitialStatus)
	}
	r2, err := s.LoadRun(testCtx(), "run_1")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r2.WorkflowName != "demo" {
		t.Errorf("WorkflowName: got %q", r2.WorkflowName)
	}
	if r2.Inputs["foo"] != "bar" {
		t.Errorf("Inputs[foo]: got %v", r2.Inputs["foo"])
	}
}

func testStatusTransitions(t *testing.T, s store.RunStore) {
	t.Helper()
	if _, err := s.CreateRun(testCtx(), "run_2", "demo", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(testCtx(), "run_2", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	r, _ := s.LoadRun(testCtx(), "run_2")
	if r.Status != store.RunStatusFinished {
		t.Errorf("Status: got %q", r.Status)
	}
	if r.FinishedAt == nil {
		t.Errorf("FinishedAt: expected set on terminal status")
	}

	// A rewound run is visibly paused but requires a real Resume before an
	// old cloud delivery may continue it. Every store must preserve that flag
	// through ordinary writes and consume it only on the running transition.
	r.Status = store.RunStatusPausedOperator
	r.FinishedAt = nil
	r.ResumeRequiresExplicit = true
	if err := s.SaveRun(testCtx(), r); err != nil {
		t.Fatalf("seed rewound pause: %v", err)
	}
	if err := s.UpdateRunStatus(testCtx(), "run_2", store.RunStatusRunning, ""); err != nil {
		t.Fatalf("resume rewound pause: %v", err)
	}
	r, err := s.LoadRun(testCtx(), "run_2")
	if err != nil {
		t.Fatalf("load resumed rewind: %v", err)
	}
	if r.ResumeRequiresExplicit {
		t.Error("ResumeRequiresExplicit stayed true after transition to running")
	}
}

// testFailureCodeLifecycle pins the ADR-095 persistence discipline on
// BOTH store twins: the typed code lands in the same write as the
// failure status (plain, coded-CAS and FailRun* forms), an UNKNOWN
// code round-trips unharmed (open-world contract), and EVERY
// transition to a non-failure status clears it — the invariant that
// keeps a resumed run from lying about a past failure.
func testFailureCodeLifecycle(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "run_fc", "demo", nil); err != nil {
		t.Fatal(err)
	}
	// FailRunResumable carries the code atomically.
	cp := &store.Checkpoint{NodeID: "n1"}
	if err := s.FailRunResumable(ctx, "run_fc", cp, "quota window shut", store.FailureUsageLimitBlocked); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadRun(ctx, "run_fc")
	if err != nil {
		t.Fatal(err)
	}
	if r.FailureCode != store.FailureUsageLimitBlocked {
		t.Fatalf("FailureCode after FailRunResumable: got %q", r.FailureCode)
	}
	// Resume (any transition to running) clears code AND error together.
	if err := s.UpdateRunStatus(ctx, "run_fc", store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}
	r, _ = s.LoadRun(ctx, "run_fc")
	if r.FailureCode != "" || r.Error != "" {
		t.Fatalf("resume must clear code+error, got code=%q error=%q", r.FailureCode, r.Error)
	}
	// Coded CAS: code and status land in one write.
	changed, err := s.UpdateRunStatusIfCoded(ctx, "run_fc", store.RunStatusCancelled, "run cancelled", store.FailureCancelled, []store.RunStatus{store.RunStatusRunning})
	if err != nil || !changed {
		t.Fatalf("coded CAS: changed=%v err=%v", changed, err)
	}
	r, _ = s.LoadRun(ctx, "run_fc")
	if r.FailureCode != store.FailureCancelled {
		t.Fatalf("FailureCode after coded CAS: got %q", r.FailureCode)
	}
	// Transition to queued (the cloud resume pre-flip) clears it too —
	// the invariant covers queued, not only running.
	if _, err := s.UpdateRunStatusIf(ctx, "run_fc", store.RunStatusQueued, "", []store.RunStatus{store.RunStatusCancelled}); err != nil {
		t.Fatal(err)
	}
	r, _ = s.LoadRun(ctx, "run_fc")
	if r.FailureCode != "" {
		t.Fatalf("queued must clear the code, got %q", r.FailureCode)
	}
	// A checkpoint-coupled pause (which bypasses the transition choke
	// point) still clears the classification: paused is not a failure.
	if err := s.UpdateRunStatusCoded(ctx, "run_fc", store.RunStatusFailedResumable, "parked", store.FailureInterrupted); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseRun(ctx, "run_fc", &store.Checkpoint{NodeID: "n2"}); err != nil {
		t.Fatal(err)
	}
	r, _ = s.LoadRun(ctx, "run_fc")
	if r.FailureCode != "" {
		t.Fatalf("pause must clear the code, got %q", r.FailureCode)
	}

	// Open-world: an unknown, non-empty code survives persistence.
	if err := s.UpdateRunStatusCoded(ctx, "run_fc", store.RunStatusFailed, "boom", store.FailureCode("SOME_FUTURE_CODE_V9")); err != nil {
		t.Fatal(err)
	}
	r, _ = s.LoadRun(ctx, "run_fc")
	if r.FailureCode != "SOME_FUTURE_CODE_V9" {
		t.Fatalf("unknown code mangled: %q", r.FailureCode)
	}
}

// testEndReasonLifecycle pins the typed end-reason discipline on BOTH
// store twins. It is the protocol the runner admission reads to drop a
// redelivery for a run whose pull request closed, so it has to persist on
// the same statuses as FailureCode, survive a same-status rewrite that
// states none, and be cleared by every transition out of them — a resumed
// run that still claimed "pr_closed" would be refused admission forever.
func testEndReasonLifecycle(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "run_er", "demo", nil); err != nil {
		t.Fatal(err)
	}
	load := func() *store.Run {
		t.Helper()
		r, err := s.LoadRun(ctx, "run_er")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// The twins start a run differently on purpose — the filesystem store goes
	// straight to running, the cloud one to queued (Opts.InitialStatus models
	// it) — so the row states the status it CASes from instead of inheriting
	// either default. What is under test is the end reason, not CreateRun.
	if err := s.UpdateRunStatus(ctx, "run_er", store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}
	// The cancel writes reason and status in ONE outcome write.
	changed, err := s.UpdateRunOutcome(ctx, "run_er", store.RunStatusCancelled,
		store.RunEndReasonPRClosed.Message(),
		store.RunOutcomeMeta{Code: store.FailureCancelled, EndReason: store.RunEndReasonPRClosed},
		[]store.RunStatus{store.RunStatusRunning})
	if err != nil || !changed {
		t.Fatalf("cancel outcome: changed=%v err=%v", changed, err)
	}
	if r := load(); r.EndReason != store.RunEndReasonPRClosed || r.FailureCode != store.FailureCancelled {
		t.Fatalf("after the cancel: end_reason=%q failure_code=%q", r.EndReason, r.FailureCode)
	}
	// A same-status rewrite that states no reason keeps the one the
	// transition wrote — an untyped writer must not erase it.
	if err := s.UpdateRunStatusCoded(ctx, "run_er", store.RunStatusCancelled, "", ""); err != nil {
		t.Fatal(err)
	}
	if r := load(); r.EndReason != store.RunEndReasonPRClosed {
		t.Fatalf("a same-status rewrite erased the end reason: %q", r.EndReason)
	}
	// Any transition out of the carrying statuses clears it: an operator
	// resume must not leave the run claiming why it once ended.
	if _, err := s.UpdateRunStatusIf(ctx, "run_er", store.RunStatusQueued, "", []store.RunStatus{store.RunStatusCancelled}); err != nil {
		t.Fatal(err)
	}
	if r := load(); r.EndReason != "" {
		t.Fatalf("queued must clear the end reason, got %q", r.EndReason)
	}
	// Open-world, like FailureCode: an unknown reason round-trips.
	if _, err := s.UpdateRunOutcome(ctx, "run_er", store.RunStatusFailed, "boom",
		store.RunOutcomeMeta{Code: store.FailureExecutionFailed, EndReason: store.RunEndReason("some_future_reason")},
		[]store.RunStatus{store.RunStatusQueued}); err != nil {
		t.Fatal(err)
	}
	if r := load(); r.EndReason != "some_future_reason" {
		t.Fatalf("unknown reason mangled: %q", r.EndReason)
	}
	// A full-document write on a non-carrying status cannot resurrect it,
	// and a document that already carries one is healed on read.
	r := load()
	r.Status = store.RunStatusRunning
	r.EndReason = store.RunEndReasonPRClosed
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	if got := load(); got.EndReason != "" {
		t.Fatalf("SaveRun resurrected an end reason on a running run: %q", got.EndReason)
	}
}

// testTransitionSideEffects pins the transition side effects BOTH twins
// must share (each was a live FS↔Mongo divergence): the running claim
// clears checkpoint AND error, PauseRun clears FinishedAt and the code,
// SaveRun normalizes a stale code, and an empty-expectedFrom CAS is a
// loud error — never a silent no-op on one twin and an unconditional
// write on the other.
func testTransitionSideEffects(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "run_tse", "demo", nil); err != nil {
		t.Fatal(err)
	}
	cp := &store.Checkpoint{NodeID: "n1"}
	if err := s.FailRunResumable(ctx, "run_tse", cp, "boom", store.FailureInterrupted); err != nil {
		t.Fatal(err)
	}
	// The running claim PRESERVES the previous attempt's checkpoint on
	// both twins: the park writers that follow (drain, usage-cap,
	// orphan sweeps) flip running→failed_resumable without a
	// checkpoint of their own, and the resume point must survive that
	// round trip — a pod dying between its claim and its first own
	// checkpoint resumes from the previous attempt's node, never from
	// the workflow entry.
	if err := s.UpdateRunStatus(ctx, "run_tse", store.RunStatusRunning, "should not persist"); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadRun(ctx, "run_tse")
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint == nil || r.Checkpoint.NodeID != "n1" {
		t.Errorf("running claim destroyed the resume point (checkpoint %v)", r.Checkpoint)
	}
	if r.Error != "" {
		t.Errorf("running run must carry no failure message, got %q", r.Error)
	}
	// PauseRun: not over, so no terminal timestamp and no failure code.
	if err := s.FailRunResumable(ctx, "run_tse", cp, "boom", store.FailureInterrupted); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseRun(ctx, "run_tse", &store.Checkpoint{NodeID: "n2"}); err != nil {
		t.Fatal(err)
	}
	r, _ = s.LoadRun(ctx, "run_tse")
	if r.FinishedAt != nil {
		t.Error("paused run kept a stale FinishedAt")
	}
	if r.FailureCode != "" {
		t.Errorf("paused run kept a stale code %q", r.FailureCode)
	}
	// SaveRun normalizes: a copy loaded before a status change must not
	// resurrect its failure code through the full-document write.
	r.Status = store.RunStatusRunning
	r.FailureCode = store.FailureUsageLimitBlocked
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	r, _ = s.LoadRun(ctx, "run_tse")
	if r.FailureCode != "" {
		t.Errorf("SaveRun resurrected a stale code %q on a running run", r.FailureCode)
	}
	// Finished keeps the checkpoint too: `iterion fork` reads a
	// terminal parent's checkpoint for its upstream outputs.
	if err := s.UpdateRunStatus(ctx, "run_tse", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	r, _ = s.LoadRun(ctx, "run_tse")
	if r.Checkpoint == nil {
		t.Error("finished transition destroyed the checkpoint a fork would read")
	}
	if err := s.UpdateRunStatus(ctx, "run_tse", store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}

	// Empty expectedFrom: a loud error on both twins (FS used to no-op
	// silently while Mongo wrote unconditionally).
	if _, err := s.UpdateRunStatusIf(ctx, "run_tse", store.RunStatusCancelled, "x", nil); err == nil {
		t.Error("empty-expectedFrom CAS must be refused")
	}
	r, _ = s.LoadRun(ctx, "run_tse")
	if r.Status == store.RunStatusCancelled {
		t.Error("empty-expectedFrom CAS wrote anyway")
	}
}

// testTombstoneRefusesWriters pins that a deleted run stays dead on both
// twins: no status/checkpoint/pause/failure writer may mutate the
// tombstone (Mongo used to write status, code and checkpoint onto the
// skeleton and report success).
func testTombstoneRefusesWriters(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "run_tomb", "demo", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRun(ctx, "run_tomb"); err != nil {
		t.Fatal(err)
	}
	cp := &store.Checkpoint{NodeID: "n1"}
	if err := s.FailRunResumable(ctx, "run_tomb", cp, "post-delete", store.FailureFailNode); err == nil {
		t.Error("FailRunResumable succeeded on a tombstone")
	}
	if err := s.FailRunTerminal(ctx, "run_tomb", cp, "post-delete", ""); err == nil {
		t.Error("FailRunTerminal succeeded on a tombstone")
	}
	if err := s.PauseRun(ctx, "run_tomb", cp); err == nil {
		t.Error("PauseRun succeeded on a tombstone")
	}
	if err := s.SaveCheckpoint(ctx, "run_tomb", cp); err == nil {
		t.Error("SaveCheckpoint succeeded on a tombstone")
	}
	if changed, _ := s.UpdateRunStatusIf(ctx, "run_tomb", store.RunStatusCancelled, "x", []store.RunStatus{store.RunStatusRunning, store.RunStatusFailed, store.RunStatusFailedResumable, store.RunStatusQueued, store.RunStatusFinished, store.RunStatusCancelled, store.RunStatusPausedWaitingHuman, store.RunStatusPausedOperator, "deleted"}); changed {
		t.Error("status CAS wrote onto a tombstone")
	}
	if _, err := s.LoadRun(ctx, "run_tomb"); !errors.Is(err, store.ErrRunDeleted) {
		t.Errorf("tombstone must read as ErrRunDeleted, got %v", err)
	}
}

// testFailRunTerminal pins the checkpoint-preserving terminal failure on
// BOTH store twins: status failed + checkpoint retained + FinishedAt set,
// and the atomic cancelled-outranks guard. The DSL fail-node path depends
// on this for rewind to stay possible on cloud deployments.
func testFailRunTerminal(t *testing.T, s store.RunStore) {
	t.Helper()
	if _, err := s.CreateRun(testCtx(), "run_ft", "demo", nil); err != nil {
		t.Fatal(err)
	}
	cp := &store.Checkpoint{NodeID: "node-f"}
	if err := s.FailRunTerminal(testCtx(), "run_ft", cp, "workflow reached fail node", store.FailureFailNode); err != nil {
		t.Fatalf("FailRunTerminal: %v", err)
	}
	r, err := s.LoadRun(testCtx(), "run_ft")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Status != store.RunStatusFailed {
		t.Errorf("Status: got %q, want failed", r.Status)
	}
	if r.Error != "workflow reached fail node" {
		t.Errorf("Error: got %q, want the failure reason", r.Error)
	}
	if r.Checkpoint == nil || r.Checkpoint.NodeID != "node-f" {
		t.Errorf("Checkpoint: got %+v, want preserved with NodeID node-f", r.Checkpoint)
	}
	if r.FinishedAt == nil {
		t.Errorf("FinishedAt: expected set on terminal status")
	}

	// An operator cancel outranks a terminal failure racing in behind it.
	if _, err := s.CreateRun(testCtx(), "run_ft_cancel", "demo", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(testCtx(), "run_ft_cancel", store.RunStatusCancelled, "operator stop"); err != nil {
		t.Fatal(err)
	}
	if err := s.FailRunTerminal(testCtx(), "run_ft_cancel", cp, "late failure", ""); err != nil {
		t.Fatalf("FailRunTerminal on a cancelled run: %v", err)
	}
	r, err = s.LoadRun(testCtx(), "run_ft_cancel")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Status != store.RunStatusCancelled {
		t.Errorf("Status after a late failure: got %q, want cancelled", r.Status)
	}
}

func testEventSeqMonotone(t *testing.T, s store.RunStore) {
	t.Helper()
	if _, err := s.CreateRun(testCtx(), "run_3", "demo", nil); err != nil {
		t.Fatal(err)
	}
	const N = 50
	var prev int64 = -1
	for i := 0; i < N; i++ {
		ev := store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}
		written, err := s.AppendEvent(testCtx(), "run_3", ev)
		if err != nil {
			t.Fatalf("AppendEvent #%d: %v", i, err)
		}
		if written.Seq <= prev {
			t.Errorf("Seq #%d: %d not strictly greater than prev %d", i, written.Seq, prev)
		}
		prev = written.Seq
	}
	all, err := s.LoadEvents(testCtx(), "run_3")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != N {
		t.Errorf("LoadEvents: got %d want %d", len(all), N)
	}
}

func testEventSeqConcurrent(t *testing.T, s store.RunStore) {
	t.Helper()
	if _, err := s.CreateRun(testCtx(), "run_4", "demo", nil); err != nil {
		t.Fatal(err)
	}
	const goroutines = 8
	const perG = 25
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				ev := store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}
				if _, err := s.AppendEvent(testCtx(), "run_4", ev); err != nil {
					t.Errorf("AppendEvent: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	all, err := s.LoadEvents(testCtx(), "run_4")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(all), goroutines*perG; got != want {
		t.Errorf("event count: got %d want %d", got, want)
	}
	seen := make(map[int64]struct{}, len(all))
	for i, ev := range all {
		if _, dup := seen[ev.Seq]; dup {
			t.Errorf("duplicate seq %d at index %d", ev.Seq, i)
		}
		seen[ev.Seq] = struct{}{}
		if ev.Seq < 0 {
			t.Errorf("negative seq at index %d: %d", i, ev.Seq)
		}
	}
}

// testEventDataDecodeShape pins the cross-backend contract for the
// open-shaped Event.Data payload: whatever a backend puts on the wire,
// nested documents must load back as plain map[string]any, nested
// arrays as plain []any, and integers within the int / int64 / float64
// family. Shared consumers (runview snapshot reducers, subbot
// terminal-output recovery) type-assert exactly these shapes and
// silently produce nothing on any other — a backend leaking its
// codec's defined types (bson.D / bson.A / int32) breaks every one of
// them while JSON round-trips keep looking correct.
func testEventDataDecodeShape(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run_event_decode_shape"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatal(err)
	}
	in := store.Event{
		Type:      store.EventNodeFinished,
		NodeID:    "deploy",
		Timestamp: time.Now().UTC(),
		Data: map[string]any{
			"output": map[string]any{
				"_backend":     "claude_code",
				"deployed_url": "https://app.example.test",
				"steps":        []any{map[string]any{"name": "build", "ok": true}},
			},
			"iteration": 3,
		},
	}
	if _, err := s.AppendEvent(ctx, runID, in); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	assertShape := func(source string, e *store.Event) {
		t.Helper()
		output, ok := e.Data["output"].(map[string]any)
		if !ok {
			t.Fatalf("%s: Data[output] loaded as %T, want map[string]any", source, e.Data["output"])
		}
		steps, ok := output["steps"].([]any)
		if !ok {
			t.Fatalf("%s: output[steps] loaded as %T, want []any", source, output["steps"])
		}
		if _, ok := steps[0].(map[string]any); !ok {
			t.Fatalf("%s: steps[0] loaded as %T, want map[string]any", source, steps[0])
		}
		switch e.Data["iteration"].(type) {
		case int, int64, float64:
		default:
			t.Fatalf("%s: Data[iteration] loaded as %T, want int / int64 / float64", source, e.Data["iteration"])
		}
	}

	all, err := s.LoadEvents(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("LoadEvents: got %d events, want 1", len(all))
	}
	assertShape("LoadEvents", all[0])

	var scanned *store.Event
	if err := s.ScanEvents(ctx, runID, func(e *store.Event) bool {
		scanned = e
		return true
	}); err != nil {
		t.Fatalf("ScanEvents: %v", err)
	}
	if scanned == nil {
		t.Fatal("ScanEvents visited no events")
	}
	assertShape("ScanEvents", scanned)
}

func testArtifactVersions(t *testing.T, s store.RunStore) {
	t.Helper()
	if _, err := s.CreateRun(testCtx(), "run_5", "demo", nil); err != nil {
		t.Fatal(err)
	}
	// Deliberately write out of order: artifact_index is a latest-version
	// cache, so replaying an older immutable revision must never regress it.
	for _, v := range []int{3, 1, 2} {
		if err := s.WriteArtifact(testCtx(), &store.Artifact{
			RunID:     "run_5",
			NodeID:    "node_a",
			Version:   v,
			Data:      map[string]any{"v": v},
			WrittenAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("WriteArtifact v=%d: %v", v, err)
		}
	}
	versions, err := s.ListArtifactVersions(testCtx(), "run_5", "node_a")
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 3 {
		t.Fatalf("ListArtifactVersions: got %d want 3", len(versions))
	}
	for i, vinfo := range versions {
		if vinfo.Version != i+1 {
			t.Errorf("Version[%d]: got %d want %d", i, vinfo.Version, i+1)
		}
	}
	latest, err := s.LoadLatestArtifact(testCtx(), "run_5", "node_a")
	if err != nil {
		t.Fatal(err)
	}
	if latest.Version != 3 {
		t.Errorf("Latest version: got %d want 3", latest.Version)
	}
}

func testLockExclusive(t *testing.T, s store.RunStore) {
	t.Helper()
	if _, err := s.CreateRun(testCtx(), "run_6", "demo", nil); err != nil {
		t.Fatal(err)
	}
	first, err := s.LockRun(testCtx(), "run_6")
	if err != nil {
		t.Fatalf("first LockRun: %v", err)
	}
	if err := first.Unlock(); err != nil {
		t.Errorf("Unlock: %v", err)
	}
	second, err := s.LockRun(testCtx(), "run_6")
	if err != nil {
		t.Fatalf("relock after unlock: %v", err)
	}
	if err := second.Unlock(); err != nil {
		t.Errorf("second Unlock: %v", err)
	}
}

func testCapabilitiesReported(t *testing.T, s store.RunStore) {
	t.Helper()
	caps := s.Capabilities()
	if !caps.LiveStream && !caps.CrossProcessLock && !caps.PIDFile && !caps.GitWorktree {
		t.Errorf("Capabilities all-false; backend must report at least one")
	}
}

func testUserMessagesInbox(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "run_um", "demo", nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// FIFO: append three messages and ensure load returns them in
	// queued_at order even when wall-clock order is reversed.
	msgs := []store.QueuedUserMessage{
		{ID: "m1", Text: "first", QueuedAt: now.Add(0)},
		{ID: "m2", Text: "second", QueuedAt: now.Add(10 * time.Millisecond)},
		{ID: "m3", Text: "third", QueuedAt: now.Add(20 * time.Millisecond)},
	}
	for _, m := range msgs {
		if err := s.AppendQueuedMessage(ctx, "run_um", m); err != nil {
			t.Fatalf("AppendQueuedMessage(%s): %v", m.ID, err)
		}
	}
	pending, err := s.LoadPendingQueuedMessages(ctx, "run_um")
	if err != nil {
		t.Fatalf("LoadPending: %v", err)
	}
	if len(pending) != 3 {
		t.Fatalf("Pending count: got %d want 3", len(pending))
	}
	for i, want := range []string{"m1", "m2", "m3"} {
		if pending[i].ID != want {
			t.Errorf("FIFO[%d]: got %q want %q", i, pending[i].ID, want)
		}
		if pending[i].Status != store.QueuedMessageStatusQueued {
			t.Errorf("Initial status[%s]: got %q want queued", pending[i].ID, pending[i].Status)
		}
	}
	// Deliver m1, m2 and re-check pending: m3 only.
	if err := s.UpdateQueuedMessageStatus(ctx, "run_um", "m1", store.QueuedMessageStatusDelivered); err != nil {
		t.Fatalf("Deliver m1: %v", err)
	}
	if err := s.UpdateQueuedMessageStatus(ctx, "run_um", "m2", store.QueuedMessageStatusDelivered); err != nil {
		t.Fatalf("Deliver m2: %v", err)
	}
	pending, err = s.LoadPendingQueuedMessages(ctx, "run_um")
	if err != nil {
		t.Fatalf("LoadPending after deliver: %v", err)
	}
	if len(pending) != 1 || pending[0].ID != "m3" {
		t.Fatalf("Pending after deliver = %+v, want only m3", pending)
	}
	// ListQueuedMessages returns ALL three, FIFO, with current
	// statuses preserved.
	all, err := s.ListQueuedMessages(ctx, "run_um")
	if err != nil {
		t.Fatalf("ListQueuedMessages: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("List count: got %d want 3", len(all))
	}
	if all[0].Status != store.QueuedMessageStatusDelivered ||
		all[1].Status != store.QueuedMessageStatusDelivered ||
		all[2].Status != store.QueuedMessageStatusQueued {
		t.Errorf("statuses: %v / %v / %v", all[0].Status, all[1].Status, all[2].Status)
	}
	// Cancellation only valid from "queued". Cancel m3 OK; cancelling
	// m1 (delivered) must fail with the conflict sentinel.
	if err := s.UpdateQueuedMessageStatus(ctx, "run_um", "m3", store.QueuedMessageStatusCancelled, store.QueuedMessageStatusQueued); err != nil {
		t.Fatalf("Cancel m3: %v", err)
	}
	err = s.UpdateQueuedMessageStatus(ctx, "run_um", "m1", store.QueuedMessageStatusCancelled, store.QueuedMessageStatusQueued)
	if err == nil {
		t.Fatalf("Cancel of delivered m1: expected error")
	}
	// Updating an unknown ID returns ErrQueuedMessageNotFound.
	if err := s.UpdateQueuedMessageStatus(ctx, "run_um", "nonexistent", store.QueuedMessageStatusDelivered); err == nil {
		t.Fatalf("Update nonexistent: expected error")
	}
}

// testPausePointerLifecycle holds both backends to the pause-pointer
// consumption contract (store.CarriesPausePointer): the checkpoint
// survives every transition (ADR-095 §5), but its interaction evidence
// is a consumable — cleared by any transition into a status that
// cannot truthfully carry it, and PRESERVED on the paused → queued
// cloud-resume hop, which the runner's queued router reads to route a
// human-answers resume. Without the consumption, a status-only cancel
// of a paused run left the pointer live and a cloud resume crossed the
// human gate with an empty answer.
func testPausePointerLifecycle(t *testing.T, s store.RunStore) {
	ctx := testCtx()
	pausedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	cp := func() *store.Checkpoint {
		return &store.Checkpoint{NodeID: "gate", InteractionID: "I1",
			InteractionQuestions: map[string]any{"approve": "yes?"}, PausedAt: &pausedAt}
	}

	// Cancel consumes: pause → cancelled clears the pointer, keeps the node.
	if _, err := s.CreateRun(ctx, "pp-cancel", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseRun(ctx, "pp-cancel", cp()); err != nil {
		t.Fatal(err)
	}
	// The pause's time (ADR-184) reads back as the pause wrote it.
	if r, err := s.LoadRun(ctx, "pp-cancel"); err != nil || r.Checkpoint == nil || r.Checkpoint.PausedAt == nil || !r.Checkpoint.PausedAt.Equal(pausedAt) {
		t.Fatalf("checkpoint paused_at did not round-trip: %v, %+v", err, r)
	}
	if err := s.UpdateRunStatus(ctx, "pp-cancel", store.RunStatusCancelled, "operator cancel"); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadRun(ctx, "pp-cancel")
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint == nil || r.Checkpoint.NodeID != "gate" {
		t.Fatalf("cancel must preserve the checkpoint anchor, got %+v", r.Checkpoint)
	}
	if r.Checkpoint.InteractionID != "" || len(r.Checkpoint.InteractionQuestions) > 0 {
		t.Errorf("cancel left the pause pointer live (%q, %d questions) — a cloud resume would cross the human gate with an empty answer",
			r.Checkpoint.InteractionID, len(r.Checkpoint.InteractionQuestions))
	}

	// The queued hop preserves: pause → queued (SubmitResume with answers)
	// must keep the pointer — it is what routes the runner's Resume into
	// the pause path where the answers are recorded.
	if _, err := s.CreateRun(ctx, "pp-queued", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseRun(ctx, "pp-queued", cp()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UpdateRunStatusIf(ctx, "pp-queued", store.RunStatusQueued, "",
		[]store.RunStatus{store.RunStatusPausedWaitingHuman}); err != nil || !ok {
		t.Fatalf("queued CAS: ok=%v err=%v", ok, err)
	}
	r, err = s.LoadRun(ctx, "pp-queued")
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint == nil || r.Checkpoint.InteractionID != "I1" {
		t.Errorf("the paused → queued hop must PRESERVE the pause pointer (the runner routes the answers resume on it), got %+v", r.Checkpoint)
	}

	// SaveRun on a non-carrying status must not resurrect a consumed
	// pointer through a full-document write.
	r, err = s.LoadRun(ctx, "pp-cancel")
	if err != nil {
		t.Fatal(err)
	}
	r.Checkpoint.InteractionID = "I-resurrected"
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	r, err = s.LoadRun(ctx, "pp-cancel")
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint.InteractionID != "" {
		t.Errorf("SaveRun resurrected a consumed pause pointer on a cancelled run: %q", r.Checkpoint.InteractionID)
	}

	// SaveCheckpoint must not resurrect it either: SaveRun normalizes
	// its own COPY, so a caller that then re-persists its original
	// checkpoint (the rewind shape: SaveRun(run) then SaveCheckpoint(cp))
	// would replay the live pointer. Only PauseRun writes one.
	if err := s.SaveCheckpoint(ctx, "pp-cancel", cp()); err != nil {
		t.Fatal(err)
	}
	r, err = s.LoadRun(ctx, "pp-cancel")
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint.InteractionID != "" || len(r.Checkpoint.InteractionQuestions) > 0 {
		t.Errorf("SaveCheckpoint resurrected the pause pointer (%q) — the rewind write shape replays it", r.Checkpoint.InteractionID)
	}

	// …but on a PAUSED run the write-through is legitimate: budget/
	// bookkeeping updates on a live pause must keep the pointer, or the
	// next resume cannot load its interaction.
	// pp-queued is queued (carries) — reuse it: bump a counter and re-save.
	if ok, cerr := s.UpdateRunStatusIf(ctx, "pp-queued", store.RunStatusPausedWaitingHuman, "",
		[]store.RunStatus{store.RunStatusQueued}); cerr != nil || !ok {
		t.Fatalf("back to paused: ok=%v err=%v", ok, cerr)
	}
	pausedCp := cp()
	pausedCp.BudgetCostUSD = 0.95
	if err := s.SaveCheckpoint(ctx, "pp-queued", pausedCp); err != nil {
		t.Fatal(err)
	}
	r, err = s.LoadRun(ctx, "pp-queued")
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint.InteractionID != "I1" {
		t.Errorf("SaveCheckpoint on a PAUSED run stripped the live pointer (%q) — the next resume cannot load its interaction", r.Checkpoint.InteractionID)
	}
}

// testOutcomeSeqAndTypedCauses drives the outcome bookkeeping: every
// terminal arrival is a new episode, typed metadata travels with the
// transition that carries it (and ONLY that one), and full-document
// savers can neither rewind the counter nor resurrect stale metadata.
func testOutcomeSeqAndTypedCauses(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run-outcome-seq"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	load := func() *store.Run {
		t.Helper()
		r, err := s.LoadRun(ctx, runID)
		if err != nil {
			t.Fatalf("LoadRun: %v", err)
		}
		return r
	}

	// Non-terminal transitions don't count episodes.
	if err := s.UpdateRunStatus(ctx, runID, store.RunStatusRunning, ""); err != nil {
		t.Fatalf("running: %v", err)
	}
	if r := load(); r.OutcomeSeq != 0 {
		t.Fatalf("seq after running = %d, want 0", r.OutcomeSeq)
	}

	// First terminal arrival: episode 1, untyped ⇒ empty metadata.
	if err := s.UpdateRunStatus(ctx, runID, store.RunStatusFailedResumable, "boom"); err != nil {
		t.Fatalf("failed_resumable: %v", err)
	}
	r := load()
	if r.OutcomeSeq != 1 || r.FailureCode != "" || r.ContinuationState != "" {
		t.Fatalf("episode 1 = (seq %d, code %q, cont %q), want (1, \"\", \"\")", r.OutcomeSeq, r.FailureCode, r.ContinuationState)
	}

	// Typed transition: episode 2 carries its cause (ADR-095's
	// failure_code — ONE taxonomy) and continuation.
	changed, err := s.UpdateRunOutcome(ctx, runID, store.RunStatusCancelled, "stopped",
		store.RunOutcomeMeta{Code: store.FailureCancelled, Continuation: store.ContinuationFinal},
		[]store.RunStatus{store.RunStatusFailedResumable})
	if err != nil || !changed {
		t.Fatalf("typed cancel = (%t, %v), want (true, nil)", changed, err)
	}
	r = load()
	if r.OutcomeSeq != 2 || r.FailureCode != store.FailureCancelled || r.ContinuationState != store.ContinuationFinal {
		t.Fatalf("episode 2 = (seq %d, code %q, cont %q)", r.OutcomeSeq, r.FailureCode, r.ContinuationState)
	}
	// The CAS arm still works.
	if changed, err := s.UpdateRunOutcome(ctx, runID, store.RunStatusFailed, "no",
		store.RunOutcomeMeta{Code: store.FailureExecutionFailed}, []store.RunStatus{store.RunStatusRunning}); err != nil || changed {
		t.Fatalf("outcome CAS mismatch = (%t, %v), want (false, nil)", changed, err)
	}

	// Leaving the terminal state clears the metadata: stale metadata
	// must never describe a newer outcome.
	if err := s.UpdateRunStatus(ctx, runID, store.RunStatusRunning, ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	r = load()
	if r.OutcomeSeq != 2 || r.FailureCode != "" || r.ContinuationState != "" {
		t.Fatalf("post-resume = (seq %d, code %q, cont %q), want (2, \"\", \"\")", r.OutcomeSeq, r.FailureCode, r.ContinuationState)
	}

	// The checkpoint-aware ENGINE writer types its episode — code only:
	// the engine does not know the queue topology, so it never states a
	// continuation (the runner promotes it below).
	if err := s.FailRunResumable(ctx, runID, &store.Checkpoint{NodeID: "n"}, "drained",
		store.FailureInterrupted); err != nil {
		t.Fatalf("FailRunResumable: %v", err)
	}
	r = load()
	if r.OutcomeSeq != 3 || r.FailureCode != store.FailureInterrupted || r.ContinuationState != "" {
		t.Fatalf("episode 3 = (seq %d, code %q, cont %q), want (3, INTERRUPTED, \"\")", r.OutcomeSeq, r.FailureCode, r.ContinuationState)
	}

	// The RUNNER promotes the continuation at the actual NAK — a
	// same-status write that states ownership WITHOUT inventing an
	// episode (the transition-gated increment).
	if changed, err := s.UpdateRunOutcome(ctx, runID, store.RunStatusFailedResumable, "drained",
		store.RunOutcomeMeta{Code: store.FailureInterrupted, Continuation: store.ContinuationRedeliveryPending},
		[]store.RunStatus{store.RunStatusFailedResumable}); err != nil || !changed {
		t.Fatalf("continuation promote = (%t, %v), want (true, nil)", changed, err)
	}
	r = load()
	if r.OutcomeSeq != 3 || r.ContinuationState != store.ContinuationRedeliveryPending {
		t.Fatalf("promoted = (seq %d, cont %q), want (3, redelivery_pending) — a same-status promote must not invent an episode", r.OutcomeSeq, r.ContinuationState)
	}

	// A full-document save with a STALE in-memory run (same status)
	// keeps the persisted bookkeeping — it can neither rewind the
	// counter nor clear the cause/continuation a transition wrote
	// meanwhile.
	stale := *r
	stale.OutcomeSeq = 0
	stale.FailureCode = ""
	stale.ContinuationState = ""
	if err := s.SaveRun(ctx, &stale); err != nil {
		t.Fatalf("stale SaveRun: %v", err)
	}
	r = load()
	if r.OutcomeSeq != 3 || r.FailureCode != store.FailureInterrupted || r.ContinuationState != store.ContinuationRedeliveryPending {
		t.Fatalf("after stale save = (seq %d, code %q, cont %q), want preserved (3, INTERRUPTED, redelivery_pending)", r.OutcomeSeq, r.FailureCode, r.ContinuationState)
	}

	// A status CHANGE through SaveRun is a transition: metadata clears,
	// and a terminal arrival counts an episode.
	moved := *r
	moved.Status = store.RunStatusRunning
	if err := s.SaveRun(ctx, &moved); err != nil {
		t.Fatalf("SaveRun to running: %v", err)
	}
	if r = load(); r.OutcomeSeq != 3 || r.FailureCode != "" {
		t.Fatalf("save-to-running = (seq %d, code %q), want (3, \"\")", r.OutcomeSeq, r.FailureCode)
	}
	moved = *r
	moved.Status = store.RunStatusFinished
	if err := s.SaveRun(ctx, &moved); err != nil {
		t.Fatalf("SaveRun to finished: %v", err)
	}
	if r = load(); r.OutcomeSeq != 4 {
		t.Fatalf("save-to-finished seq = %d, want 4", r.OutcomeSeq)
	}
}

// testSaveRunHostileValues guards the Mongo pipeline against
// aggregation-expression evaluation of DATA: a $-prefixed string value
// must round-trip verbatim (not be parsed as a field path and dropped
// or substituted), and a dotted map key must not reject the write —
// agent outputs ("$ ./gradlew build") and user inputs ("config.path")
// produce both shapes routinely.
func testSaveRunHostileValues(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run-hostile-values"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	r.Error = "$workflow_name is not a field path"
	r.Inputs = map[string]any{"config.path": "/etc/app.yml", "cmd": "$JAVA_HOME/bin/java"}
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun with hostile values: %v", err)
	}
	got, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if got.Error != r.Error {
		t.Fatalf("Error = %q, want %q (a $-value was evaluated, not stored)", got.Error, r.Error)
	}
	if got.Inputs["config.path"] != "/etc/app.yml" || got.Inputs["cmd"] != "$JAVA_HOME/bin/java" {
		t.Fatalf("Inputs = %v, want the hostile keys/values verbatim", got.Inputs)
	}

	// An upsert-create directly in a terminal status is NOT an episode:
	// nothing transitioned, the document was born that way (a parked
	// launch, a migrated run; testSaveRunBirth covers every status).
	born := *got
	born.ID = "run-born-terminal"
	born.CASVersion = 0
	born.Status = store.RunStatusCancelled
	born.OutcomeSeq = 0
	if err := s.SaveRun(ctx, &born); err != nil {
		t.Fatalf("SaveRun upsert-create: %v", err)
	}
	if b := loadRunOrFatal(ctx, t, s, "run-born-terminal"); b.OutcomeSeq != 0 {
		t.Fatalf("born-terminal = seq %d, want 0", b.OutcomeSeq)
	}
}

// testMergeClaimCAS drives the merge state machine at the store level:
// the claim CAS (entry), the conditional persist (exit), the stale
// steal with claim-token isolation, and the no-clobber-merged
// invariant that closes the double-squash TOCTOU.
func testMergeClaimCAS(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run-merge-claim"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	notStale := time.Now().Add(-15 * time.Minute)

	// Entry: an unset merge_status is claimable, prior comes back "".
	claimed, prior, tokenA, err := s.ClaimMerge(ctx, runID, notStale, store.ExpectedBirth{})
	if err != nil || !claimed || prior != "" {
		t.Fatalf("first claim = (%t, %q, %v), want (true, \"\", nil)", claimed, prior, err)
	}
	if tokenA.IsZero() {
		t.Fatal("claim must return its token")
	}
	// A held (fresh) claim refuses the second claimant.
	claimed, prior, _, err = s.ClaimMerge(ctx, runID, notStale, store.ExpectedBirth{})
	if err != nil || claimed || prior != store.MergeStatusMerging {
		t.Fatalf("second claim = (%t, %q, %v), want (false, merging, nil)", claimed, prior, err)
	}

	// Exit: the holder persists the outcome conditioned on "merging"
	// AND its own token.
	changed, err := s.UpdateRunMergeIf(ctx, runID, store.RunMergeUpdate{
		Status:          store.MergeStatusMerged,
		MergedCommit:    "abc123",
		MergedInto:      "main",
		MergeStrategy:   store.MergeStrategySquash,
		ExpectClaimedAt: tokenA,
	}, []store.MergeStatus{store.MergeStatusMerging})
	if err != nil || !changed {
		t.Fatalf("persist merged = (%t, %v), want (true, nil)", changed, err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil || r.MergeStatus != store.MergeStatusMerged || r.MergedCommit != "abc123" || r.MergedInto != "main" {
		t.Fatalf("merged bookkeeping = %+v (%v)", r, err)
	}
	if !r.MergeClaimedAt.IsZero() {
		t.Errorf("MergeClaimedAt should be cleared by the exit write, got %v", r.MergeClaimedAt)
	}

	// No-clobber: a late writer still expecting "merging" (the loser of
	// a race, or a stolen-claim holder) cannot overwrite "merged".
	changed, err = s.UpdateRunMergeIf(ctx, runID, store.RunMergeUpdate{Status: store.MergeStatusFailed},
		[]store.MergeStatus{store.MergeStatusMerging})
	if err != nil || changed {
		t.Fatalf("clobber attempt = (%t, %v), want (false, nil)", changed, err)
	}
	if got, _ := s.LoadRun(ctx, runID); got.MergeStatus != store.MergeStatusMerged || got.MergedCommit != "abc123" {
		t.Fatalf("merged record damaged: %+v", got)
	}
	// And "merged" is terminal for the claim too.
	claimed, prior, _, err = s.ClaimMerge(ctx, runID, notStale, store.ExpectedBirth{})
	if err != nil || claimed || prior != store.MergeStatusMerged {
		t.Fatalf("claim on merged = (%t, %q, %v), want (false, merged, nil)", claimed, prior, err)
	}

	// Stale steal: a claim whose stamp predates staleBefore is up for
	// grabs — AND the stolen-from claimant's token consumes nothing
	// afterwards (the claim names an owner, not just a state; without
	// the token check the crashed claimant's late failure write would
	// overwrite the live claimant's outcome).
	const runID2 = "run-merge-claim-stale"
	if _, err := s.CreateRun(ctx, runID2, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	_, _, tokenOld, err := s.ClaimMerge(ctx, runID2, notStale, store.ExpectedBirth{})
	if err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	if claimed, _, _, err := s.ClaimMerge(ctx, runID2, notStale, store.ExpectedBirth{}); err != nil || claimed {
		t.Fatalf("fresh claim must hold, got steal (%t, %v)", claimed, err)
	}
	claimed, prior, tokenNew, err := s.ClaimMerge(ctx, runID2, time.Now().Add(time.Second), store.ExpectedBirth{})
	if err != nil || !claimed || prior != store.MergeStatusMerging {
		t.Fatalf("stale steal = (%t, %q, %v), want (true, merging, nil)", claimed, prior, err)
	}
	if tokenNew.Equal(tokenOld) {
		t.Fatal("steal must issue a fresh token")
	}
	changed, err = s.UpdateRunMergeIf(ctx, runID2, store.RunMergeUpdate{Status: store.MergeStatusFailed, ExpectClaimedAt: tokenOld},
		[]store.MergeStatus{store.MergeStatusMerging})
	if err != nil || changed {
		t.Fatalf("stolen-from claimant's write = (%t, %v), want (false, nil)", changed, err)
	}
	changed, err = s.UpdateRunMergeIf(ctx, runID2, store.RunMergeUpdate{Status: store.MergeStatusMerged, MergedCommit: "def456", MergedInto: "main", ExpectClaimedAt: tokenNew},
		[]store.MergeStatus{store.MergeStatusMerging})
	if err != nil || !changed {
		t.Fatalf("live claimant's write = (%t, %v), want (true, nil)", changed, err)
	}

	// A "merging" whose stamp is missing entirely (a full-document
	// writer dropped it) is claimable — it must not wedge the run.
	const runID3 = "run-merge-claim-nostamp"
	if _, err := s.CreateRun(ctx, runID3, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if changed, err := s.UpdateRunMergeIf(ctx, runID3, store.RunMergeUpdate{Status: store.MergeStatusMerging},
		[]store.MergeStatus{""}); err != nil || !changed {
		t.Fatalf("seed stampless merging = (%t, %v)", changed, err)
	}
	claimed, _, _, err = s.ClaimMerge(ctx, runID3, notStale, store.ExpectedBirth{})
	if err != nil || !claimed {
		t.Fatalf("stampless merging must be claimable = (%t, %v)", claimed, err)
	}

	// skipped and conflicted stay claimable (/merge is the only path
	// that re-materialises a lost merge clone; a recovered run lands
	// "skipped" and must stay mergeable).
	for _, st := range []store.MergeStatus{store.MergeStatusSkipped, store.MergeStatusConflicted} {
		id := "run-merge-claim-" + string(st)
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if changed, err := s.UpdateRunMergeIf(ctx, id, store.RunMergeUpdate{Status: st}, []store.MergeStatus{""}); err != nil || !changed {
			t.Fatalf("seed %s = (%t, %v)", st, changed, err)
		}
		claimed, prior, _, err := s.ClaimMerge(ctx, id, notStale, store.ExpectedBirth{})
		if err != nil || !claimed || prior != st {
			t.Fatalf("claim on %s = (%t, %q, %v), want (true, %s, nil)", st, claimed, prior, err, st)
		}
	}

	// Exit CAS with the empty status in expectedFrom matches an unset
	// field (a run that never entered the machine).
	const runID4 = "run-merge-claim-virgin"
	if _, err := s.CreateRun(ctx, runID4, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	changed, err = s.UpdateRunMergeIf(ctx, runID4, store.RunMergeUpdate{Status: store.MergeStatusPending},
		[]store.MergeStatus{""})
	if err != nil || !changed {
		t.Fatalf("empty-status CAS = (%t, %v), want (true, nil)", changed, err)
	}

	// A missing run is an ERROR, not a silent (false, nil) — a caller
	// must be able to tell a lost race from a deleted run.
	if _, err := s.UpdateRunMergeIf(ctx, "run-merge-claim-ghost", store.RunMergeUpdate{Status: store.MergeStatusPending},
		[]store.MergeStatus{""}); err == nil {
		t.Fatal("UpdateRunMergeIf on a missing run must error")
	}
}

// testSaveRunPreservesLiveMergeClaim: the merge claim is owned by the
// merge choke points (ClaimMerge / UpdateRunMergeIf); a full-document
// SaveRun from a writer that loaded the run BEFORE the claim (operator
// rename, rewind bookkeeping, cloud publisher stamps) must not disavow
// a live claim — clobbering merge_status+merge_claimed_at re-opens the
// double-squash the claim exists to prevent (the next claimant passes
// immediately while the first is mid-merge).
func testSaveRunPreservesLiveMergeClaim(t *testing.T, s store.RunStore) {
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "mc-save", "wf", nil); err != nil {
		t.Fatal(err)
	}
	// The stale copy, loaded before the claim.
	stale, err := s.LoadRun(ctx, "mc-save")
	if err != nil {
		t.Fatal(err)
	}
	claimed, _, token, err := s.ClaimMerge(ctx, "mc-save", time.Now().UTC(), store.ExpectedBirth{})
	if err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	// The stale writer saves (e.g. a rename): the claim must survive.
	stale.Name = "renamed"
	if err := s.SaveRun(ctx, stale); !errors.Is(err, store.ErrRunConflict) {
		t.Fatal(err)
	}
	r, err := s.LoadRun(ctx, "mc-save")
	if err != nil {
		t.Fatal(err)
	}
	if r.Name == "renamed" {
		t.Errorf("a rejected stale save changed the name: %q", r.Name)
	}
	if r.MergeStatus != store.MergeStatusMerging {
		t.Errorf("SaveRun disavowed a live merge claim: merge_status=%q, want %q — the next claimant would double-squash", r.MergeStatus, store.MergeStatusMerging)
	}
	if !r.MergeClaimedAt.Equal(token) {
		t.Errorf("SaveRun dropped the claim stamp: %v, want %v", r.MergeClaimedAt, token)
	}
}

// testRoutingPolicyImmutable: once the launch persisted the contract,
// no full-document saver — however stale — can drop or replace it.
// Retroactively changing the contract of already-produced work is the
// exact attack the launch-frozen snapshot exists to prevent.
func testRoutingPolicyImmutable(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run-routing-policy"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	launch := &store.RoutingPolicy{Version: 1, SuccessWhen: "outputs.gate.ok", AllowedActions: []string{"merge"}}
	launch.Hash = launch.ComputeHash()
	r.RoutingPolicy = launch
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun launch: %v", err)
	}

	// A stale saver without the field cannot drop it…
	stale, _ := s.LoadRun(ctx, runID)
	stale.RoutingPolicy = nil
	if err := s.SaveRun(ctx, stale); err != nil {
		t.Fatalf("SaveRun stale: %v", err)
	}
	got, _ := s.LoadRun(ctx, runID)
	if got.RoutingPolicy == nil || got.RoutingPolicy.Hash != launch.Hash {
		t.Fatalf("policy dropped by a stale save: %+v", got.RoutingPolicy)
	}

	// …and a saver carrying a DIFFERENT contract cannot swap it.
	evil, _ := s.LoadRun(ctx, runID)
	swapped := &store.RoutingPolicy{Version: 1, SuccessWhen: "outputs.gate.other"}
	swapped.Hash = swapped.ComputeHash()
	evil.RoutingPolicy = swapped
	if err := s.SaveRun(ctx, evil); err != nil {
		t.Fatalf("SaveRun swap: %v", err)
	}
	got, _ = s.LoadRun(ctx, runID)
	if got.RoutingPolicy == nil || got.RoutingPolicy.Hash != launch.Hash {
		t.Fatalf("policy swapped by a save: %+v", got.RoutingPolicy)
	}
	// The first-write window closes at the terminal: a run that
	// finished WITHOUT a contract cannot be given one after the fact —
	// that would decide already-produced work retroactively.
	const lateID = "run-routing-policy-late"
	if _, err := s.CreateRun(ctx, lateID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.UpdateRunStatus(ctx, lateID, store.RunStatusFinished, ""); err != nil {
		t.Fatalf("finish: %v", err)
	}
	late, _ := s.LoadRun(ctx, lateID)
	late.RoutingPolicy = launch
	if err := s.SaveRun(ctx, late); err != nil {
		t.Fatalf("SaveRun late: %v", err)
	}
	if got, _ := s.LoadRun(ctx, lateID); got.RoutingPolicy != nil {
		t.Fatalf("a contract was fixed onto already-terminal work: %+v", got.RoutingPolicy)
	}
}

// testOutputsSurviveTerminal: the checkpoint's outputs are the run's
// terminal evidence — the values a routing contract evaluates. They
// must survive the transition INTO finished on every backend (the FS
// store used to clear them there while Mongo kept them: the two
// backends diverged on the very field a decision reads).
func testOutputsSurviveTerminal(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run-outputs-survive"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	cp := &store.Checkpoint{Outputs: map[string]map[string]any{"gate": {"converged": true}}}
	if err := s.SaveCheckpoint(ctx, runID, cp); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	if err := s.UpdateRunStatus(ctx, runID, store.RunStatusFinished, ""); err != nil {
		t.Fatalf("finish: %v", err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Checkpoint == nil || r.Checkpoint.Outputs["gate"]["converged"] != true {
		t.Fatalf("terminal outputs destroyed by the finish transition: %+v", r.Checkpoint)
	}
}

// testSessionLedgerSurvivesTheFailureCheckpoint: the session ledger is what
// a resumed run — on any replica — reads to tell a resumed CLI session that
// its background work died. It rides the checkpoint a resumable failure
// persists, so every backend must round-trip it there.
func testSessionLedgerSurvivesTheFailureCheckpoint(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run-session-ledger"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	want := []store.SessionLedgerEntry{
		{SessionID: "11111111-aaaa-4bbb-8ccc-000000000001", Tasks: []string{"auditor (local_agent, t1)", "npm run dev (local_bash, b2)"}},
		{SessionID: "11111111-aaaa-4bbb-8ccc-000000000002", Tasks: []string{"fetcher (local_agent, t3)"}},
	}
	cp := &store.Checkpoint{NodeID: "worker", SessionLedger: want}
	if err := s.FailRunResumable(ctx, runID, cp, "the runner went away", "EXECUTION_FAILED"); err != nil {
		t.Fatalf("FailRunResumable: %v", err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Checkpoint == nil || !reflect.DeepEqual(r.Checkpoint.SessionLedger, want) {
		t.Fatalf("session ledger = %+v, want %+v", r.Checkpoint, want)
	}
}

// testNodeFailureStreaksFollowTheCheckpoint: the streak of identical failures
// a tool node's command left is what makes a resumed run — on any replica —
// read the next identical failure as a repeat rather than as a first one. It
// rides the checkpoint a resumable failure persists, so every backend must
// hand it back as written; and the checkpoint written after it replaces it
// whole, so a node that then succeeded leaves no count behind.
func testNodeFailureStreaksFollowTheCheckpoint(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run-failure-streaks"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	streaks := func() map[string]store.NodeFailureStreak {
		r, err := s.LoadRun(ctx, runID)
		if err != nil {
			t.Fatalf("LoadRun: %v", err)
		}
		if r.Checkpoint == nil {
			t.Fatal("the run lost its checkpoint")
		}
		return r.Checkpoint.NodeFailureStreaks
	}
	want := map[string]store.NodeFailureStreak{
		"merge":  {Fingerprint: "sha256:5f0c1f1b8a4a4d5f8b7b6f5a3c2e1d0f9e8d7c6b5a4f3e2d1c0b9a8f7e6d5c4b", Count: 1},
		"verify": {Fingerprint: "sha256:0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9", Count: 4},
	}
	cp := &store.Checkpoint{NodeID: "merge", NodeFailureStreaks: want}
	if err := s.FailRunResumable(ctx, runID, cp, "the runner went away", store.FailureInterrupted); err != nil {
		t.Fatalf("FailRunResumable: %v", err)
	}
	if got := streaks(); !reflect.DeepEqual(got, want) {
		t.Fatalf("failure streaks after a resumable failure = %+v, want %+v", got, want)
	}

	// The next checkpoint carries the count the engine reached, not a merge
	// of the two.
	next := map[string]store.NodeFailureStreak{"merge": {Fingerprint: want["merge"].Fingerprint, Count: 2}}
	if err := s.FailRunResumable(ctx, runID, &store.Checkpoint{NodeID: "merge", NodeFailureStreaks: next},
		"node \"merge\" execution failed", store.FailureToolFailedPermanent); err != nil {
		t.Fatalf("FailRunResumable (second): %v", err)
	}
	if got := streaks(); !reflect.DeepEqual(got, next) {
		t.Fatalf("failure streaks after the second failure = %+v, want %+v", got, next)
	}

	// And a checkpoint with none leaves none: a node's success ends its streak
	// durably.
	if err := s.SaveCheckpoint(ctx, runID, &store.Checkpoint{NodeID: "done"}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	if got := streaks(); len(got) != 0 {
		t.Fatalf("failure streaks survived a checkpoint that carries none: %+v", got)
	}
}

// testRouteDecisionRegistry holds both registry backends to one
// contract: the unique episode claim, the leased steal of an orphaned
// "claimed" row, the bounded retry of "failed", the finish states, the
// audit ordering and the sweep query.
func testRouteDecisionRegistry(t *testing.T, s store.RunStore) {
	t.Helper()
	rds := store.AsRouteDecisionStore(s)
	if rds == nil {
		t.Skip("backend has no route-decision registry")
	}
	ctx := testCtx()
	const runID = "run-route-registry"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// staleNever: the production threshold — a claim just taken is
	// fresh. staleAlways: a future threshold, which reads every existing
	// claim as expired (the ClaimMerge testability precedent).
	staleNever := func() time.Time { return time.Now().Add(-store.RouteClaimLease) }
	staleAlways := func() time.Time { return time.Now().Add(time.Hour) }

	// Fresh claim; duplicate refused with the existing row.
	claimed, _, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: runID, OutcomeSeq: 1, Decision: "merge", Reason: "r1"}, staleNever())
	if err != nil || !claimed {
		t.Fatalf("first claim = (%t, %v)", claimed, err)
	}
	claimed, existing, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: runID, OutcomeSeq: 1, Decision: "merge"}, staleNever())
	if err != nil || claimed || existing == nil || existing.State != store.RouteDecisionClaimed {
		t.Fatalf("dup claim = (%t, %+v, %v), want refused with the claimed row", claimed, existing, err)
	}

	// Finish → succeeded; a succeeded episode is never reclaimable —
	// not even under a threshold that reads every claim as stale.
	if err := rds.FinishRouteDecision(ctx, runID, 1, store.RouteDecisionSucceeded, ""); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if claimed, _, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: runID, OutcomeSeq: 1}, staleAlways()); err != nil || claimed {
		t.Fatalf("succeeded episode reclaimed = (%t, %v)", claimed, err)
	}

	// A failed episode is reclaimable, but bounded by the attempt cap.
	if claimed, _, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: runID, OutcomeSeq: 2, Decision: "merge"}, staleNever()); err != nil || !claimed {
		t.Fatalf("claim ep2 = (%t, %v)", claimed, err)
	}
	for attempt := 1; ; attempt++ {
		if err := rds.FinishRouteDecision(ctx, runID, 2, store.RouteDecisionFailed, "transient"); err != nil {
			t.Fatalf("fail ep2 (attempt %d): %v", attempt, err)
		}
		claimed, _, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: runID, OutcomeSeq: 2, Decision: "merge"}, staleNever())
		if err != nil {
			t.Fatalf("reclaim ep2: %v", err)
		}
		if !claimed {
			if attempt < store.MaxRouteDecisionAttempts-1 {
				t.Fatalf("failed episode refused after only %d attempts (cap %d)", attempt, store.MaxRouteDecisionAttempts)
			}
			break
		}
		if attempt > store.MaxRouteDecisionAttempts {
			t.Fatalf("failed episode reclaimable beyond the cap (%d attempts)", attempt)
		}
	}

	// The leased steal: a stale "claimed" row is re-claimable — but the
	// steal is bounded by the SAME attempt cap, or a poison episode that
	// keeps killing its claimant re-arms forever (measured 9 steals
	// against a cap of 3 before the bound).
	if claimed, _, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: runID, OutcomeSeq: 3, Decision: "merge"}, staleNever()); err != nil || !claimed {
		t.Fatalf("claim ep3 = (%t, %v)", claimed, err)
	}
	if claimed, _, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: runID, OutcomeSeq: 3, Decision: "merge"}, staleNever()); err != nil || claimed {
		t.Fatalf("fresh claim stolen under the production threshold = (%t, %v)", claimed, err)
	}
	for steal := 2; steal <= store.MaxRouteDecisionAttempts; steal++ {
		claimed, _, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: runID, OutcomeSeq: 3, Decision: "merge"}, staleAlways())
		if err != nil || !claimed {
			t.Fatalf("steal %d of stale claim = (%t, %v)", steal, claimed, err)
		}
	}
	claimed, existing, err = rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: runID, OutcomeSeq: 3, Decision: "merge"}, staleAlways())
	if err != nil || claimed {
		t.Fatalf("steal beyond the cap = (%t, %v), want refused", claimed, err)
	}
	if existing == nil || existing.Attempts < store.MaxRouteDecisionAttempts {
		t.Fatalf("cap-refused steal must return the exhausted row, got %+v", existing)
	}

	// The audit lists newest episode first.
	ds, err := rds.ListRouteDecisions(ctx, runID)
	if err != nil || len(ds) != 3 || ds[0].OutcomeSeq != 3 || ds[1].OutcomeSeq != 2 || ds[2].OutcomeSeq != 1 {
		t.Fatalf("ListRouteDecisions = %+v (%v)", ds, err)
	}

	// The activation watermark: established first-writer-wins, then
	// stable across every later call (a restart must read the original
	// activation, not its own boot). Backend round-trips may truncate
	// sub-millisecond precision — equality within a second is the claim.
	wm1, err := rds.EnsureRouterWatermark(ctx)
	if err != nil || wm1.IsZero() {
		t.Fatalf("EnsureRouterWatermark = (%v, %v)", wm1, err)
	}
	wm2, err := rds.EnsureRouterWatermark(ctx)
	if err != nil {
		t.Fatalf("EnsureRouterWatermark (second): %v", err)
	}
	if d := wm2.Sub(wm1); d < -time.Second || d > time.Second {
		t.Fatalf("watermark moved between calls: %v vs %v", wm1, wm2)
	}

	// The sweep query: only policy-carrying terminal runs, oldest first.
	pol := &store.RoutingPolicy{Version: 1, SuccessWhen: "outputs.g.ok", AllowedActions: []string{"merge"}}
	pol.Hash = pol.ComputeHash()
	mk := func(id string, terminal bool, withPolicy bool) {
		t.Helper()
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
		r, _ := s.LoadRun(ctx, id)
		if withPolicy {
			r.RoutingPolicy = pol
		}
		if terminal {
			r.Status = store.RunStatusFinished
		}
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
	}
	mk("routable-a", true, true)
	mk("not-terminal", false, true)
	mk("no-policy", true, false)
	ids, err := rds.ListRoutableRuns(ctx, time.Now().Add(-time.Hour), 50)
	if err != nil {
		t.Fatalf("ListRoutableRuns: %v", err)
	}
	found := map[string]bool{}
	for _, id := range ids {
		found[id] = true
	}
	if !found["routable-a"] || found["not-terminal"] || found["no-policy"] {
		t.Fatalf("sweep query = %v, want exactly the policy-carrying terminal run", ids)
	}

	// The anti-join: a run whose CURRENT episode is settled (succeeded)
	// leaves the sweep list — decided terminals must not clog the batch
	// head — while a failed-under-cap episode stays routable (its
	// bounded retry still wants the re-offer).
	ra, err := s.LoadRun(ctx, "routable-a")
	if err != nil {
		t.Fatalf("LoadRun routable-a: %v", err)
	}
	if claimed, _, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: ra.ID, OutcomeSeq: ra.OutcomeSeq, Decision: "escalate"}, staleNever()); err != nil || !claimed {
		t.Fatalf("claim routable-a = (%t, %v)", claimed, err)
	}
	if err := rds.FinishRouteDecision(ctx, ra.ID, ra.OutcomeSeq, store.RouteDecisionSucceeded, ""); err != nil {
		t.Fatalf("finish routable-a: %v", err)
	}
	mk("routable-b", true, true)
	rb, err := s.LoadRun(ctx, "routable-b")
	if err != nil {
		t.Fatalf("LoadRun routable-b: %v", err)
	}
	if claimed, _, err := rds.ClaimRouteDecision(ctx, store.RouteDecision{RunID: rb.ID, OutcomeSeq: rb.OutcomeSeq, Decision: "merge"}, staleNever()); err != nil || !claimed {
		t.Fatalf("claim routable-b = (%t, %v)", claimed, err)
	}
	if err := rds.FinishRouteDecision(ctx, rb.ID, rb.OutcomeSeq, store.RouteDecisionFailed, "transient"); err != nil {
		t.Fatalf("fail routable-b: %v", err)
	}
	ids, err = rds.ListRoutableRuns(ctx, time.Now().Add(-time.Hour), 50)
	if err != nil {
		t.Fatalf("ListRoutableRuns (anti-join): %v", err)
	}
	found = map[string]bool{}
	for _, id := range ids {
		found[id] = true
	}
	if found["routable-a"] {
		t.Fatalf("settled (succeeded) run still swept: %v", ids)
	}
	if !found["routable-b"] {
		t.Fatalf("failed-under-cap run dropped from the sweep: %v", ids)
	}

	// Oldest first is the contract, and the limit truncates AFTER the
	// sort: with limit 1 the oldest sleeping terminal must surface —
	// not the lexically-first or insertion-first one (a directory-order
	// truncation starves exactly the run the sweep net exists for).
	time.Sleep(5 * time.Millisecond)
	mk("aaa-routable-newer", true, true)
	ids, err = rds.ListRoutableRuns(ctx, time.Now().Add(-time.Hour), 1)
	if err != nil || len(ids) != 1 || ids[0] != "routable-b" {
		t.Fatalf("ListRoutableRuns(limit=1) = (%v, %v), want the oldest routable run [routable-b]", ids, err)
	}

	// The launch intent is a routing carrier of its own: a terminal,
	// BANKED run with no contract but auto_merge=true sits in the same
	// net (the instance lands what it was launched to land), while an
	// unarmed no-policy run stays out. The bank fields are part of the
	// carrier shape: the router declines the unbanked shape before any
	// claim (the terminal status lands before the bank push).
	if _, err := s.CreateRun(ctx, "routable-intent", "wf", nil); err != nil {
		t.Fatalf("CreateRun routable-intent: %v", err)
	}
	ri, err := s.LoadRun(ctx, "routable-intent")
	if err != nil {
		t.Fatalf("LoadRun routable-intent: %v", err)
	}
	ri.Status = store.RunStatusFinished
	ri.AutoMerge = true
	ri.FinalBranch, ri.FinalCommit = "iterion/run/banked", "cafebabel"
	if err := s.SaveRun(ctx, ri); err != nil {
		t.Fatalf("SaveRun routable-intent: %v", err)
	}
	ids, err = rds.ListRoutableRuns(ctx, time.Now().Add(-time.Hour), 50)
	if err != nil {
		t.Fatalf("ListRoutableRuns (intent): %v", err)
	}
	found = map[string]bool{}
	for _, id := range ids {
		found[id] = true
	}
	if !found["routable-intent"] {
		t.Fatalf("a banked auto_merge terminal run must be swept: %v", ids)
	}
	if found["no-policy"] {
		t.Fatalf("an unarmed no-policy run must stay out of the sweep: %v", ids)
	}

	// The intent's declines are SILENT — no registry row ever settles
	// them, so the anti-join has nothing to read. The net itself must
	// therefore refuse every shape the router would decline unclaimed:
	// a non-finished run, an opted-out one, a finalize-refused one
	// (merge_status=skipped), an unbanked one (the router's bank gate
	// declines it before the claim — the terminal status lands BEFORE
	// the bank push, measured up to 10+ minutes; the bank's own save
	// re-enters a banked run, a never-banked one never enters), a
	// bank-failed one, and a run already merged (the router's merged
	// gate declines it before any verdict). Admitted, each shape rides
	// the oldest-first page for its whole lookback, and a page of them
	// starves newer landable runs behind the cap. A banked, unmerged,
	// mergeable intent run — merge_status still empty, the cloud
	// landing shape — stays swept.
	mki := func(id string, mut func(r *store.Run)) {
		t.Helper()
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		r.Status = store.RunStatusFinished
		r.AutoMerge = true
		if mut != nil {
			mut(r)
		}
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
	}
	mki("routable-intent-banked", func(r *store.Run) {
		r.FinalBranch, r.FinalCommit = "iterion/run/banked", "cafebabel"
	})
	// intent-declined-unbanked is the bank guard's OWN witness and stays
	// unbanked on purpose — every other declined shape below is BANKED, so
	// the guard it exercises is the only one left to decline it.
	mki("intent-declined-unbanked", nil)
	mki("intent-declined-failed", func(r *store.Run) {
		r.Status = store.RunStatusFailed
		r.FinalBranch, r.FinalCommit = "iterion/run/banked", "cafebabel"
	})
	// BANKED: the bank fields must be set, else the bank guard declines
	// the run first and the none-arm stays untested — two guards, one
	// masking the other, neither witnessed.
	mki("intent-declined-none", func(r *store.Run) {
		r.MergeInto = "none"
		r.FinalBranch, r.FinalCommit = "iterion/run/banked", "cafebabel"
	})
	// The opt-out reads FOLDED — case-insensitive, whitespace-trimmed,
	// the one reading pkg/store.MergeIntoOptOut gives the intent
	// evaluator and both sweep nets: a net matching "none" exactly
	// would admit these on the same doc the router declines in silence,
	// and the doc would ride the oldest-first page for its whole
	// lookback.
	mki("intent-declined-none-mixedcase", func(r *store.Run) {
		r.MergeInto = "None"
		r.FinalBranch, r.FinalCommit = "iterion/run/banked", "cafebabel"
	})
	mki("intent-declined-none-padded", func(r *store.Run) {
		r.MergeInto = " none "
		r.FinalBranch, r.FinalCommit = "iterion/run/banked", "cafebabel"
	})
	// BANKED, like the none shapes above: skipped, failed and merged are
	// each the ISOLATED witness of their own guard (the finished-status
	// gate, the merge_status=skipped check, the top-level merged gate on
	// the intent carrier) — unbanked, the bank guard declines them first
	// and the guard they exist to exercise is never reached (two guards,
	// one masking the other). The merged gate itself stays witnessed on the
	// contract carrier too: contract-declined-merged below is unbanked and
	// the contract arm has no bank guard, so deleting the gate goes red
	// there regardless — this banked intent twin adds the intent carrier's
	// own isolated witness.
	mki("intent-declined-skipped", func(r *store.Run) {
		r.MergeStatus = store.MergeStatusSkipped
		r.FinalBranch, r.FinalCommit = "iterion/run/banked", "cafebabel"
	})
	// BANKED: on the mongo net the bank-failed shape trips THREE arms of
	// the bank gate at once (final_branch, final_commit and
	// final_branch_error are each refused alone); unbanked, deleting the
	// final_branch_error arm keeps the suite green through the other two —
	// same mask as the shapes above. Banked, the error arm is the only one
	// left (the FS bank state reads the error first, so both nets decline
	// it through the error arm alone), and intent-declined-unbanked stays
	// the bank-UNBANKED arm's own witness.
	mki("intent-declined-bank", func(r *store.Run) {
		r.FinalBranchError = "push refused"
		r.FinalBranch, r.FinalCommit = "iterion/run/banked", "cafebabel"
	})
	mki("intent-declined-merged", func(r *store.Run) {
		r.MergeStatus = store.MergeStatusMerged
		r.FinalBranch, r.FinalCommit = "iterion/run/banked", "cafebabel"
	})
	// The same merged shape on the contract carrier: the router's merged
	// gate declines it before any verdict, so the net refuses it too.
	if _, err := s.CreateRun(ctx, "contract-declined-merged", "wf", nil); err != nil {
		t.Fatalf("CreateRun contract-declined-merged: %v", err)
	}
	cm, err := s.LoadRun(ctx, "contract-declined-merged")
	if err != nil {
		t.Fatalf("LoadRun contract-declined-merged: %v", err)
	}
	cm.Status = store.RunStatusFinished
	cm.RoutingPolicy = pol
	cm.MergeStatus = store.MergeStatusMerged
	if err := s.SaveRun(ctx, cm); err != nil {
		t.Fatalf("SaveRun contract-declined-merged: %v", err)
	}
	ids, err = rds.ListRoutableRuns(ctx, time.Now().Add(-time.Hour), 50)
	if err != nil {
		t.Fatalf("ListRoutableRuns (declined intents): %v", err)
	}
	found = map[string]bool{}
	for _, id := range ids {
		found[id] = true
	}
	if !found["routable-intent-banked"] {
		t.Fatalf("a banked, unmerged intent run must be swept: %v", ids)
	}
	for _, declined := range []string{
		"intent-declined-unbanked", "intent-declined-failed", "intent-declined-none",
		"intent-declined-none-mixedcase", "intent-declined-none-padded",
		"intent-declined-skipped", "intent-declined-bank", "intent-declined-merged",
		"contract-declined-merged",
	} {
		if found[declined] {
			t.Fatalf("declined run %s must stay out of the sweep (its decline settles no row — a page of them starves newer landable runs): %v", declined, ids)
		}
	}
}

// testCredFingerprintMeter exercises the credential-concurrency meter
// pair: SetRunCredStamp (stamp + re-stamp, the skipped-credential
// reopening instant) and CountAliveRunsWithCredFingerprint (queued/running
// only, exclusion of the run being resolved, empty fingerprint counts
// nothing).
func testCredFingerprintMeter(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()

	mk := func(id string, status store.RunStatus, fps ...string) {
		if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		r.Status = status
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
		if len(fps) > 0 {
			if err := s.SetRunCredStamp(ctx, id, store.RunCredStamp{Fingerprints: fps}); err != nil {
				t.Fatalf("SetRunCredStamp %s: %v", id, err)
			}
		}
	}

	mk("fp_run1", store.RunStatusRunning, "fp-zai", "fp-oauth")
	mk("fp_run2", store.RunStatusQueued, "fp-zai")
	// Terminal and parked runs hold no slot.
	mk("fp_done", store.RunStatusFinished, "fp-zai")
	mk("fp_parked", store.RunStatusFailedResumable, "fp-zai")
	// A run with other credentials does not count.
	mk("fp_other", store.RunStatusRunning, "fp-anthropic")

	n, err := s.CountAliveRunsWithCredFingerprint(ctx, "fp-zai", "")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Errorf("alive(fp-zai) = %d, want 2 (running + queued; finished and parked hold no slot)", n)
	}

	// The run being resolved never counts toward its own ceiling.
	if n, err = s.CountAliveRunsWithCredFingerprint(ctx, "fp-zai", "fp_run1"); err != nil || n != 1 {
		t.Errorf("alive(fp-zai, excl fp_run1) = %d/%v, want 1", n, err)
	}

	// An empty fingerprint is not a meter.
	if n, err = s.CountAliveRunsWithCredFingerprint(ctx, "", ""); err != nil || n != 0 {
		t.Errorf("alive(empty) = %d/%v, want 0", n, err)
	}

	// Re-stamp replaces wholesale: a resume that resolved different
	// credentials must not keep metering the old ones.
	if err := s.SetRunCredStamp(ctx, "fp_run2", store.RunCredStamp{Fingerprints: []string{"fp-anthropic"}}); err != nil {
		t.Fatalf("re-stamp: %v", err)
	}
	if n, err = s.CountAliveRunsWithCredFingerprint(ctx, "fp-zai", ""); err != nil || n != 1 {
		t.Errorf("alive(fp-zai) after re-stamp = %d/%v, want 1", n, err)
	}
	if n, err = s.CountAliveRunsWithCredFingerprint(ctx, "fp-anthropic", ""); err != nil || n != 2 {
		t.Errorf("alive(fp-anthropic) after re-stamp = %d/%v, want 2", n, err)
	}

	// The skipped-credential reopening instant rides the same stamp: set
	// when a usable credential was passed over, cleared by a re-stamp that
	// skipped nothing — a stale instant would arm the next retry on a
	// credential the run was never refused.
	reopens := time.Date(2026, 9, 4, 16, 40, 0, 0, time.UTC)
	if err := s.SetRunCredStamp(ctx, "fp_run1", store.RunCredStamp{Fingerprints: []string{"fp-zai"}, SkippedReopensAt: &reopens}); err != nil {
		t.Fatalf("stamp with reopens_at: %v", err)
	}
	got, err := s.LoadRun(ctx, "fp_run1")
	if err != nil {
		t.Fatalf("LoadRun fp_run1: %v", err)
	}
	if got.SkippedCredReopensAt == nil || !got.SkippedCredReopensAt.Equal(reopens) {
		t.Fatalf("SkippedCredReopensAt = %v, want %v", got.SkippedCredReopensAt, reopens)
	}
	if len(got.CredFingerprints) != 1 || got.CredFingerprints[0] != "fp-zai" {
		t.Fatalf("CredFingerprints = %v, want [fp-zai] alongside the reopening instant", got.CredFingerprints)
	}
	if err := s.SetRunCredStamp(ctx, "fp_run1", store.RunCredStamp{Fingerprints: []string{"fp-zai"}}); err != nil {
		t.Fatalf("re-stamp without reopens_at: %v", err)
	}
	if got = loadRunOrFatal(ctx, t, s, "fp_run1"); got.SkippedCredReopensAt != nil {
		t.Fatalf("a re-stamp that skipped nothing must clear SkippedCredReopensAt, got %v", got.SkippedCredReopensAt)
	}

	// Which TIERS funded the run ride the same stamp, and are replaced
	// wholesale by it (#991). A resume can be funded by a different tier
	// than the launch — the platform key withdrawn, a pool pledge taking
	// over — so a stamp that appended, or that left the launch's answer in
	// place, would report a payer that no longer pays.
	if err := s.SetRunCredStamp(ctx, "fp_run1", store.RunCredStamp{
		Fingerprints: []string{"fp-zai"},
		Tiers:        []string{store.CredentialTierOAuthForfait, store.CredentialTierPlatform},
	}); err != nil {
		t.Fatalf("stamp with tiers: %v", err)
	}
	if got, err = s.LoadRun(ctx, "fp_run1"); err != nil {
		t.Fatalf("LoadRun fp_run1: %v", err)
	}
	if len(got.CredentialTiers) != 2 ||
		got.CredentialTiers[0] != store.CredentialTierOAuthForfait ||
		got.CredentialTiers[1] != store.CredentialTierPlatform {
		t.Fatalf("CredentialTiers = %v, want [oauth-forfait platform] — a run funded by two tiers reports both",
			got.CredentialTiers)
	}
	if err := s.SetRunCredStamp(ctx, "fp_run1", store.RunCredStamp{
		Fingerprints: []string{"fp-zai"},
		Tiers:        []string{store.CredentialTierPool},
	}); err != nil {
		t.Fatalf("re-stamp with a different tier: %v", err)
	}
	if got, err = s.LoadRun(ctx, "fp_run1"); err != nil {
		t.Fatalf("LoadRun fp_run1: %v", err)
	}
	if len(got.CredentialTiers) != 1 || got.CredentialTiers[0] != store.CredentialTierPool {
		t.Fatalf("CredentialTiers after re-stamp = %v, want [pool] alone — the previous resolution's tiers must not survive it",
			got.CredentialTiers)
	}
	if err := s.SetRunCredStamp(ctx, "fp_run1", store.RunCredStamp{Fingerprints: []string{"fp-zai"}}); err != nil {
		t.Fatalf("re-stamp with no tier: %v", err)
	}
	if got = loadRunOrFatal(ctx, t, s, "fp_run1"); len(got.CredentialTiers) != 0 {
		t.Fatalf("a resolution that sealed nothing must clear CredentialTiers, got %v", got.CredentialTiers)
	}

	// The model-idle marker is observability: a running run executing no
	// model-calling node KEEPS its key's slot (nothing takes a lent slot
	// back when its next model node starts — store.Run.SpendsCredential),
	// so the count does not move with the marker. Only fp_run1 (running)
	// carries fp-zai at this point (fp_run2 was re-stamped to fp-anthropic).
	if n, err = s.CountAliveRunsWithCredFingerprint(ctx, "fp-zai", ""); err != nil || n != 1 {
		t.Fatalf("alive(fp-zai) before idle = %d/%v, want 1", n, err)
	}
	idle := time.Date(2026, 9, 4, 14, 0, 0, 0, time.UTC)
	if err := s.SetRunLLMIdle(ctx, "fp_run1", &idle); err != nil {
		t.Fatalf("SetRunLLMIdle: %v", err)
	}
	if got = loadRunOrFatal(ctx, t, s, "fp_run1"); got.LLMIdleSince == nil || !got.LLMIdleSince.Equal(idle) {
		t.Fatalf("LLMIdleSince = %v, want %v", got.LLMIdleSince, idle)
	}
	if n, err = s.CountAliveRunsWithCredFingerprint(ctx, "fp-zai", ""); err != nil || n != 1 {
		t.Fatalf("alive(fp-zai) with fp_run1 idle = %d/%v, want 1 — an idle run keeps its slot; the marker is not a release", n, err)
	}
	// The next model node clears the marker; the count was never about it.
	if err := s.SetRunLLMIdle(ctx, "fp_run1", nil); err != nil {
		t.Fatalf("SetRunLLMIdle(nil): %v", err)
	}
	if got = loadRunOrFatal(ctx, t, s, "fp_run1"); got.LLMIdleSince != nil {
		t.Fatalf("SetRunLLMIdle(nil) must clear the marker, got %v", got.LLMIdleSince)
	}
	if n, err = s.CountAliveRunsWithCredFingerprint(ctx, "fp-zai", ""); err != nil || n != 1 {
		t.Fatalf("alive(fp-zai) after the marker cleared = %d/%v, want 1", n, err)
	}
	// A re-stamp (a resumed attempt's re-resolution) starts over: the idle
	// marker left by the previous attempt is cleared.
	if err := s.SetRunLLMIdle(ctx, "fp_run1", &idle); err != nil {
		t.Fatalf("SetRunLLMIdle: %v", err)
	}
	if err := s.SetRunCredStamp(ctx, "fp_run1", store.RunCredStamp{Fingerprints: []string{"fp-zai"}}); err != nil {
		t.Fatalf("re-stamp: %v", err)
	}
	if got = loadRunOrFatal(ctx, t, s, "fp_run1"); got.LLMIdleSince != nil {
		t.Fatalf("a re-stamp must clear LLMIdleSince, got %v", got.LLMIdleSince)
	}
	if n, err = s.CountAliveRunsWithCredFingerprint(ctx, "fp-zai", ""); err != nil || n != 1 {
		t.Fatalf("alive(fp-zai) after re-stamp = %d/%v, want 1", n, err)
	}
	// Unknown run: the error is the store's, not a silent no-op.
	if err := s.SetRunLLMIdle(ctx, "fp_nope", &idle); err == nil {
		t.Fatal("SetRunLLMIdle on an unknown run must error")
	}
}

// testSetRunBudgetOverrides exercises the granular budget-ask setter
// SubmitResume calls when the operator raises a cap on THIS resume
// (E4, #652 review round 1). Contract: replaces the field wholesale,
// nil clears, touches nothing else on the doc — SubmitResume has
// already CAS-transitioned the status to `queued` and a whole-doc
// SaveRun would clobber it.
func testSetRunBudgetOverrides(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()

	// Seed a run with a launch-time budget ask; also set a peer field
	// (Status) so the granular-update contract is verifiable.
	if _, err := s.CreateRun(ctx, "bo_run", "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	r, err := s.LoadRun(ctx, "bo_run")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	r.Status = store.RunStatusQueued
	r.BudgetOverrides = &store.RunBudgetOverrides{MaxCostUSD: 50, MaxDuration: "2h30m"}
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	seeded, err := s.LoadRun(ctx, "bo_run")
	if err != nil {
		t.Fatalf("LoadRun seeded: %v", err)
	}
	// Mongo stores updated_at at millisecond resolution, so give the
	// setter's stamp a tick it can be strictly greater in.
	time.Sleep(2 * time.Millisecond)

	// Raise the cap — SubmitResume's E4 write.
	if err := s.SetRunBudgetOverrides(ctx, "bo_run", &store.RunBudgetOverrides{MaxCostUSD: 120, MaxDuration: "4h", MaxTokens: 5_000_000}); err != nil {
		t.Fatalf("SetRunBudgetOverrides: %v", err)
	}
	got, err := s.LoadRun(ctx, "bo_run")
	if err != nil {
		t.Fatalf("LoadRun after set: %v", err)
	}
	if got.BudgetOverrides == nil {
		t.Fatal("BudgetOverrides = nil after set")
	}
	if got.BudgetOverrides.MaxCostUSD != 120 || got.BudgetOverrides.MaxDuration != "4h" || got.BudgetOverrides.MaxTokens != 5_000_000 {
		t.Fatalf("BudgetOverrides after set = %+v, want the raised ask", got.BudgetOverrides)
	}
	// The peer field must survive. NOTE this is a SERIAL call, so it
	// does NOT prove the granularity the interface promises: a
	// load-modify-save satisfies it trivially, nothing having changed
	// between the load and the save. The granular shape is pinned
	// per-twin instead (fs: TestSetRunBudgetOverridesDoesNotReplaceTheDocument
	// on updated_at + the peer fields; mongo: the $set/$unset itself).
	if got.Status != store.RunStatusQueued {
		t.Fatalf("Status after SetRunBudgetOverrides = %s, want queued (a whole-doc replace would revert the CAS transition)", got.Status)
	}
	// updated_at is the half a whole-document replace fails even
	// serially — SaveRun stamps no timestamp of its own.
	if !got.UpdatedAt.After(seeded.UpdatedAt) {
		t.Fatalf("UpdatedAt after SetRunBudgetOverrides = %s, want it advanced past %s (the setter owns budget_overrides AND updated_at)", got.UpdatedAt, seeded.UpdatedAt)
	}

	// Nil clears (the field is opt-in).
	if err := s.SetRunBudgetOverrides(ctx, "bo_run", nil); err != nil {
		t.Fatalf("SetRunBudgetOverrides(nil): %v", err)
	}
	got, err = s.LoadRun(ctx, "bo_run")
	if err != nil {
		t.Fatalf("LoadRun after clear: %v", err)
	}
	if got.BudgetOverrides != nil {
		t.Fatalf("BudgetOverrides after nil set = %+v, want nil (clear)", got.BudgetOverrides)
	}

	// A missing run returns ErrRunNotFound.
	err = s.SetRunBudgetOverrides(ctx, "does-not-exist", &store.RunBudgetOverrides{MaxCostUSD: 1})
	if err == nil {
		t.Fatal("SetRunBudgetOverrides on missing run returned nil, want ErrRunNotFound")
	}
}

// testFinalContinuationDisarmsRetry pins the transition-tail rule: a
// `final` continuation (the DLQ park, the orphan sweeper, the PR-close
// cancel) disarms retry_state.retry_after on both twins, because a doc
// carrying both a final continuation and an armed retry gets BOTH
// automations — the gate reconciler's dead-review repair and the
// sweeper's auto-resume. The rest of the retry bookkeeping is history and
// stays; a non-final write leaves the retry armed; a doc that never
// carried retry state does not grow one.
func testFinalContinuationDisarmsRetry(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run_final_disarms_retry"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	at := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Millisecond)
	r.Status = store.RunStatusFailedResumable
	r.ContinuationState = store.ContinuationRetryArmed
	r.RetryState = &store.RunRetryState{RetryAfter: &at, Reason: "usage_window", Code: "USAGE_LIMIT_BLOCKED", Attempts: 1}
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}

	// The runner's redelivery promote is not final: the retry stays armed.
	changed, err := s.UpdateRunOutcome(ctx, runID, store.RunStatusFailedResumable, "",
		store.RunOutcomeMeta{Continuation: store.ContinuationRedeliveryPending}, []store.RunStatus{store.RunStatusFailedResumable})
	if err != nil || !changed {
		t.Fatalf("redelivery promote: changed=%v err=%v", changed, err)
	}
	got, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if got.RetryState == nil || got.RetryState.RetryAfter == nil || !got.RetryState.RetryAfter.Equal(at) {
		t.Fatalf("retry state after a non-final write = %+v, want retry_after %s still armed", got.RetryState, at)
	}

	// The DLQ park is final: the arming goes, the bookkeeping stays.
	changed, err = s.UpdateRunOutcome(ctx, runID, store.RunStatusFailedResumable, "max deliveries exhausted (parked on DLQ)",
		store.RunOutcomeMeta{Code: store.FailureDLQParked, Continuation: store.ContinuationFinal}, []store.RunStatus{store.RunStatusFailedResumable})
	if err != nil || !changed {
		t.Fatalf("DLQ park: changed=%v err=%v", changed, err)
	}
	got, err = s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if got.RetryState == nil {
		t.Fatal("retry state gone after the final write — attempts/reason are the run's history and must stay")
	}
	if got.RetryState.RetryAfter != nil {
		t.Fatalf("retry_after = %s after a final continuation, want disarmed — the sweeper would auto-resume a DLQ-parked run the gate reconciler already repaired", got.RetryState.RetryAfter)
	}
	if got.RetryState.Attempts != 1 || got.RetryState.Reason != "usage_window" || got.RetryState.Code != "USAGE_LIMIT_BLOCKED" {
		t.Fatalf("retry bookkeeping after the final write = %+v, want attempts/reason/code kept", got.RetryState)
	}
	if got.ContinuationState != store.ContinuationFinal || got.FailureCode != store.FailureDLQParked {
		t.Fatalf("continuation/code = %q/%q, want final/DLQ_PARKED (the disarm must not disturb the transition)", got.ContinuationState, got.FailureCode)
	}

	// A doc that never carried retry state must not grow one.
	const bare = "run_final_no_retry_state"
	if _, err := s.CreateRun(ctx, bare, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := s.UpdateRunOutcome(ctx, bare, store.RunStatusFailedResumable, "orphaned",
		store.RunOutcomeMeta{Code: store.FailureProcessOrphaned, Continuation: store.ContinuationFinal}, nil); err != nil {
		t.Fatalf("final write on a bare doc: %v", err)
	}
	got, err = s.LoadRun(ctx, bare)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if got.RetryState != nil {
		t.Fatalf("a final write materialised retry state %+v on a doc that never had one", got.RetryState)
	}
}

// testSetRunBudgetSnapshot exercises the granular effective-caps setter
// every resume surface that raises a cap writes. Contract: replaces
// Run.Budget wholesale, nil clears, touches nothing else on the doc — a
// transition that landed between the resume's load and this write (here
// a cancel with its typed cause) must survive, which a whole-doc SaveRun
// from the stale copy would revert.
func testSetRunBudgetSnapshot(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "bs_run", "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	r, err := s.LoadRun(ctx, "bs_run")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	r.Budget = &store.RunBudget{MaxCostUSD: 20, MaxDuration: "2h30m", MaxTokens: 5000}
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	// The concurrent transition the granular write must not revert.
	if err := s.UpdateRunStatusCoded(ctx, "bs_run", store.RunStatusCancelled, "cancelled by the operator", store.FailureCancelled); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	if err := s.SetRunBudgetSnapshot(ctx, "bs_run", &store.RunBudget{MaxCostUSD: 50, MaxDuration: "4h", MaxTokens: 5000}); err != nil {
		t.Fatalf("SetRunBudgetSnapshot: %v", err)
	}
	got, err := s.LoadRun(ctx, "bs_run")
	if err != nil {
		t.Fatalf("LoadRun after set: %v", err)
	}
	if got.Budget == nil || got.Budget.MaxCostUSD != 50 || got.Budget.MaxDuration != "4h" || got.Budget.MaxTokens != 5000 {
		t.Fatalf("Budget after set = %+v, want the raised effective caps", got.Budget)
	}
	if got.Status != store.RunStatusCancelled || got.FailureCode != store.FailureCancelled {
		t.Fatalf("status/code after SetRunBudgetSnapshot = %s/%q, want cancelled/CANCELLED untouched (a whole-doc replace from the pre-cancel copy reverts the operator's cancel)", got.Status, got.FailureCode)
	}

	if err := s.SetRunBudgetSnapshot(ctx, "bs_run", nil); err != nil {
		t.Fatalf("SetRunBudgetSnapshot(nil): %v", err)
	}
	got, err = s.LoadRun(ctx, "bs_run")
	if err != nil {
		t.Fatalf("LoadRun after clear: %v", err)
	}
	if got.Budget != nil {
		t.Fatalf("Budget after nil set = %+v, want nil (clear)", got.Budget)
	}
	if err := s.SetRunBudgetSnapshot(ctx, "does-not-exist", &store.RunBudget{MaxCostUSD: 1}); err == nil {
		t.Fatal("SetRunBudgetSnapshot on a missing run returned nil, want ErrRunNotFound")
	}
}

// testSetRunnerVersion exercises the granular stamp of the build that
// EXECUTED the run, beside the launcher's own. Contract: sets
// Run.RunnerVersion, touches nothing else, and reports ErrRunNotFound for
// a run that is not there. The concurrent-transition case is the same one
// the budget setters guard: a runner writes its build at claim, and a
// whole-doc replace from its already-stale copy would revert a cancel.
func testSetRunnerVersion(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, "rv_run", "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	launcher, err := s.LoadRun(ctx, "rv_run")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if err := s.UpdateRunStatusCoded(ctx, "rv_run", store.RunStatusCancelled, "cancelled by the operator", store.FailureCancelled); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	if err := s.SetRunnerVersion(ctx, "rv_run", "v3.112.7+abc123def456"); err != nil {
		t.Fatalf("SetRunnerVersion: %v", err)
	}
	got, err := s.LoadRun(ctx, "rv_run")
	if err != nil {
		t.Fatalf("LoadRun after set: %v", err)
	}
	if got.RunnerVersion != "v3.112.7+abc123def456" {
		t.Fatalf("RunnerVersion = %q, want the executing build", got.RunnerVersion)
	}
	if got.IterionVersion != launcher.IterionVersion {
		t.Fatalf("IterionVersion = %q, want the launcher's %q untouched — the PAIR is what makes a skew readable",
			got.IterionVersion, launcher.IterionVersion)
	}
	if got.Status != store.RunStatusCancelled || got.FailureCode != store.FailureCancelled {
		t.Fatalf("status/code after SetRunnerVersion = %s/%q, want cancelled/CANCELLED untouched", got.Status, got.FailureCode)
	}
	if err := s.SetRunnerVersion(ctx, "does-not-exist", "v1"); err == nil {
		t.Fatal("SetRunnerVersion on a missing run returned nil, want ErrRunNotFound")
	}
}

// Every mutation must invalidate a previously loaded full-document copy,
// including metadata patches and writes that leave the status unchanged.
func testSaveRunVersionConflicts(t *testing.T, factory func(*testing.T) store.RunStore) {
	mutations := map[string]func(context.Context, store.RunStore, string) error{
		"cancel": func(ctx context.Context, s store.RunStore, id string) error {
			return s.UpdateRunStatus(ctx, id, store.RunStatusCancelled, "operator cancel")
		},
		"checkpoint": func(ctx context.Context, s store.RunStore, id string) error {
			return s.SaveCheckpoint(ctx, id, &store.Checkpoint{NodeID: "new-node"})
		},
		"watched-issues": func(ctx context.Context, s store.RunStore, id string) error {
			_, err := s.AddWatchedIssues(ctx, id, []string{"issue-2"})
			return err
		},
		"subbot-child": func(ctx context.Context, s store.RunStore, id string) error {
			return s.SetSubbotChild(ctx, id, "child-key", "child-2")
		},
		"steering": func(ctx context.Context, s store.RunStore, id string) error {
			return s.PatchRunSteering(ctx, id, map[string]int{"loop": 9}, nil)
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			s := factory(t)
			ctx := testCtx()
			stale, err := s.CreateRun(ctx, "version-conflict", "wf", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := mutate(ctx, s, stale.ID); err != nil {
				t.Fatal(err)
			}
			before, err := s.LoadRun(ctx, stale.ID)
			if err != nil {
				t.Fatal(err)
			}
			stale.Name = "stale rename"
			if err := s.SaveRun(ctx, stale); !errors.Is(err, store.ErrRunConflict) {
				t.Fatalf("stale save=%v", err)
			}
			after, err := s.LoadRun(ctx, stale.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("rejected save mutated document: before=%+v after=%+v", before, after)
			}
			winner := *after
			winner.Name = "fresh rename"
			if err := s.SaveRun(ctx, &winner); err != nil {
				t.Fatal(err)
			}
			if winner.CASVersion <= after.CASVersion {
				t.Fatal("successful save did not advance the caller's version")
			}
			if err := s.SaveRun(ctx, after); !errors.Is(err, store.ErrRunConflict) {
				t.Fatalf("competing writer=%v", err)
			}
			winner.Name = "second fresh rename"
			if err := s.SaveRun(ctx, &winner); err != nil {
				t.Fatalf("reuse advanced version: %v", err)
			}
		})
	}
}

// testStagingStore exercises the optional StagingStore seam — the uploads
// a launch form stages before a run exists — on backends that implement
// it: the filesystem store under <root>/uploads/, the Mongo store in its
// staged_uploads collection + the blob backend. One contract, two twins.
// Skipped otherwise.
func testStagingStore(t *testing.T, s store.RunStore) {
	t.Helper()
	st := store.AsStagingStore(s)
	if st == nil {
		t.Skip("backend does not implement StagingStore")
	}
	ctx := testCtx()
	body := []byte("%PDF-1.4 staged bytes")
	rec := store.StagedUpload{UploadID: "up_1700000000_0123456789abcdef", OriginalFilename: "brief.pdf", MIME: "application/pdf", Size: int64(len(body)), SHA256: "deadbeef"}
	if err := st.StageUpload(ctx, rec, bytes.NewReader(body)); err != nil {
		t.Fatalf("StageUpload: %v", err)
	}
	got, rc, err := st.OpenStagedUpload(ctx, rec.UploadID)
	if err != nil {
		t.Fatalf("OpenStagedUpload: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(data, body) {
		t.Fatalf("bytes = %q, %v; want the staged body", data, err)
	}
	if got.UploadID != rec.UploadID || got.OriginalFilename != rec.OriginalFilename || got.MIME != rec.MIME || got.Size != rec.Size || got.SHA256 != rec.SHA256 {
		t.Fatalf("record read back %+v, want %+v", got, rec)
	}
	if got.CreatedAt.IsZero() {
		t.Fatal("the store stamped no CreatedAt")
	}
	if _, _, err := st.OpenStagedUpload(ctx, "up_1700000000_ffffffffffffffff"); !errors.Is(err, store.ErrUploadNotFound) {
		t.Fatalf("open unknown = %v, want ErrUploadNotFound", err)
	}
	// A body shorter than its record keeps nothing.
	short := store.StagedUpload{UploadID: "up_1700000000_0000000000000001", OriginalFilename: "short.txt", MIME: "text/plain", Size: 10, SHA256: "x"}
	if err := st.StageUpload(ctx, short, bytes.NewReader([]byte("abc"))); err == nil {
		t.Fatal("a body shorter than its record was staged")
	}
	if _, _, err := st.OpenStagedUpload(ctx, short.UploadID); !errors.Is(err, store.ErrUploadNotFound) {
		t.Fatalf("the refused upload left something behind: %v", err)
	}
	// A body LONGER than its record is refused too — the record is the
	// contract, and nothing of a refused upload stays.
	long := store.StagedUpload{UploadID: "up_1700000000_0000000000000003", OriginalFilename: "long.txt", MIME: "text/plain", Size: 2, SHA256: "l"}
	if err := st.StageUpload(ctx, long, bytes.NewReader([]byte("abcdef"))); err == nil {
		t.Fatal("a body longer than its record was staged")
	}
	if _, _, err := st.OpenStagedUpload(ctx, long.UploadID); !errors.Is(err, store.ErrUploadNotFound) {
		t.Fatalf("the refused long upload left something behind: %v", err)
	}
	// `meta.json` is an ordinary filename since the record moved out of
	// the bytes' namespace (#2863): staged, read back, record intact.
	sidecar := store.StagedUpload{UploadID: "up_1700000000_0000000000000002", OriginalFilename: "meta.json", MIME: "application/json", Size: 2, SHA256: "s"}
	if err := st.StageUpload(ctx, sidecar, bytes.NewReader([]byte("{}"))); err != nil {
		t.Fatalf("an upload named meta.json was refused: %v", err)
	}
	gotRec, src, oerr := st.OpenStagedUpload(ctx, sidecar.UploadID)
	if oerr != nil {
		t.Fatalf("open the meta.json upload: %v", oerr)
	}
	data, _ = io.ReadAll(src)
	_ = src.Close()
	if gotRec.OriginalFilename != "meta.json" || string(data) != "{}" {
		t.Fatalf("read back %q / %q, want meta.json / {}", gotRec.OriginalFilename, data)
	}
	if err := st.DiscardStagedUpload(ctx, sidecar.UploadID); err != nil {
		t.Fatalf("discard the meta.json upload: %v", err)
	}
	// Discard, twice.
	if err := st.DiscardStagedUpload(ctx, rec.UploadID); err != nil {
		t.Fatalf("DiscardStagedUpload: %v", err)
	}
	if _, _, err := st.OpenStagedUpload(ctx, rec.UploadID); !errors.Is(err, store.ErrUploadNotFound) {
		t.Fatalf("open after discard = %v, want ErrUploadNotFound", err)
	}
	if err := st.DiscardStagedUpload(ctx, rec.UploadID); err != nil {
		t.Fatalf("a second discard errs: %v", err)
	}
	// Reap: nothing is due before its time; everything is due after.
	two := []store.StagedUpload{
		{UploadID: "up_1700000000_000000000000000a", OriginalFilename: "a.txt", MIME: "text/plain", Size: 1, SHA256: "a"},
		{UploadID: "up_1700000000_000000000000000b", OriginalFilename: "b.txt", MIME: "text/plain", Size: 1, SHA256: "b"},
	}
	for _, u := range two {
		if err := st.StageUpload(ctx, u, bytes.NewReader([]byte("x"))); err != nil {
			t.Fatalf("stage %s: %v", u.UploadID, err)
		}
	}
	if n, err := st.ReapStagedUploads(ctx, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("reap before due = %d, %v; want 0, nil", n, err)
	}
	if _, rc, err := st.OpenStagedUpload(ctx, two[0].UploadID); err != nil {
		t.Fatalf("an upload not yet due was reaped: %v", err)
	} else {
		_ = rc.Close()
	}
	if n, err := st.ReapStagedUploads(ctx, time.Now().Add(time.Hour)); err != nil || n != 2 {
		t.Fatalf("reap past due = %d, %v; want 2, nil", n, err)
	}
	for _, u := range two {
		if _, _, err := st.OpenStagedUpload(ctx, u.UploadID); !errors.Is(err, store.ErrUploadNotFound) {
			t.Fatalf("%s survived the reap: %v", u.UploadID, err)
		}
	}
	// The reaper reads the RECORD's clock on both twins: an upload staged
	// with an old CreatedAt is due although its bytes just landed.
	old := store.StagedUpload{UploadID: "up_1700000000_000000000000000c", OriginalFilename: "c.txt", MIME: "text/plain", Size: 1, SHA256: "c", CreatedAt: time.Now().Add(-2 * time.Hour)}
	if err := st.StageUpload(ctx, old, bytes.NewReader([]byte("x"))); err != nil {
		t.Fatalf("stage %s: %v", old.UploadID, err)
	}
	if n, err := st.ReapStagedUploads(ctx, time.Now().Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("reap by the record's clock = %d, %v; want 1, nil", n, err)
	}
}

// testAttachmentsDottedName: an attachment's name is a map KEY, dots and
// all — every gate attachment is named <node>.<field>. A backend that
// writes the map through a dotted update path nests the entry and reads it
// back nameless; this round trip is the contract on both twins.
func testAttachmentsDottedName(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run_dotted_attachment"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	const name = "gate_music.music"
	if err := s.WriteAttachment(ctx, runID, store.AttachmentRecord{Name: name, OriginalFilename: "track.txt", MIME: "text/plain"}, strings.NewReader("fake audio")); err != nil {
		t.Fatalf("WriteAttachment(%q): %v", name, err)
	}
	list, err := s.ListAttachments(ctx, runID)
	if err != nil || len(list) != 1 || list[0].Name != name {
		t.Fatalf("ListAttachments = %+v, %v; want one record named %q", list, err, name)
	}
	rc, rec, err := s.OpenAttachment(ctx, runID, name)
	if err != nil {
		t.Fatalf("OpenAttachment(%q): %v", name, err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if rec.Name != name || string(data) != "fake audio" {
		t.Fatalf("read back %q / %q, want %q / fake audio", rec.Name, data, name)
	}
	if err := s.RemoveAttachment(ctx, runID, name); err != nil {
		t.Fatalf("RemoveAttachment(%q): %v", name, err)
	}
	if list, err := s.ListAttachments(ctx, runID); err != nil || len(list) != 0 {
		t.Fatalf("after RemoveAttachment: %+v, %v; want none", list, err)
	}
}

// testAttachmentsMetaJSONFilename: `meta.json` is an ordinary filename
// since the record moved out of the bytes' namespace (#2863) — written by
// any writer (an original filename, or a name standing in for one), read
// back with its bytes and its record intact, listed, removed.
func testAttachmentsMetaJSONFilename(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run_metajson_attachment"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	for _, rec := range []store.AttachmentRecord{
		{Name: "notes", OriginalFilename: "meta.json", MIME: "application/json"},
		{Name: "meta.json", MIME: "application/json"},
	} {
		if err := s.WriteAttachment(ctx, runID, rec, strings.NewReader(`{"user":"payload"}`)); err != nil {
			t.Fatalf("WriteAttachment(%+v) = %v, want nil", rec, err)
		}
		rc, got, err := s.OpenAttachment(ctx, runID, rec.Name)
		if err != nil {
			t.Fatalf("OpenAttachment(%q): %v", rec.Name, err)
		}
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(data) != `{"user":"payload"}` {
			t.Fatalf("OpenAttachment(%q) bytes = %q, want the uploaded payload", rec.Name, data)
		}
		if got.OriginalFilename != "meta.json" {
			t.Fatalf("OpenAttachment(%q) record names %q, want meta.json", rec.Name, got.OriginalFilename)
		}
	}
	list, err := s.ListAttachments(ctx, runID)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListAttachments = %+v, %v; want the two records", list, err)
	}
	if err := s.RemoveAttachment(ctx, runID, "notes"); err != nil {
		t.Fatalf("RemoveAttachment: %v", err)
	}
	if err := s.DeleteRunAttachments(ctx, runID); err != nil {
		t.Fatalf("DeleteRunAttachments: %v", err)
	}
	if list, err := s.ListAttachments(ctx, runID); err != nil || len(list) != 0 {
		t.Fatalf("after DeleteRunAttachments: %+v, %v; want none", list, err)
	}
}

// testCredSlotLedger exercises the credential-slot ledger behind the hard
// per-key concurrency cap (store.CredSlotStore): the cap, the idempotent
// re-admission of a holder, the release, the reconcile that evicts a
// holder whose run stopped spending the credential — terminal, or
// re-stamped onto another key; never merely model-idle — before a refusal
// is final, the adoption of runs that spend the key unadmitted, and a cap
// lowered below its holders. Both twins, one row: the publisher's
// admission reads whichever store the deployment has.
func testCredSlotLedger(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	ledger := store.AsCredSlotStore(s)
	if ledger == nil {
		t.Fatal("the store must host the credential-slot ledger (store.CredSlotStore)")
	}

	mk := func(id string, status store.RunStatus, fps ...string) {
		if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
			t.Fatalf("CreateRun %s: %v", id, err)
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		r.Status = status
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
		if len(fps) > 0 {
			if err := s.SetRunCredStamp(ctx, id, store.RunCredStamp{Fingerprints: fps}); err != nil {
				t.Fatalf("SetRunCredStamp %s: %v", id, err)
			}
		}
	}
	flip := func(id string, status store.RunStatus) {
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		r.Status = status
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
	}
	const fp = "fp-capped"
	reserve := func(id string, max int) store.CredSlotAdmission {
		adm, err := ledger.ReserveCredSlot(ctx, fp, id, max)
		if err != nil {
			t.Fatalf("ReserveCredSlot(%s, max=%d): %v", id, max, err)
		}
		return adm
	}
	// waiting is a run that asks for a slot and does not spend the key yet;
	// admit is the admission as the publisher performs it — the run goes
	// alive once granted, never before, and a refused run stays waiting
	// (a parked launch, a resume put back). An alive run the row does not
	// name is one the admission adopts, the rows below that.
	const waiting = store.RunStatusPausedOperator
	admit := func(id string, max int) store.CredSlotAdmission {
		adm := reserve(id, max)
		if adm.Granted {
			flip(id, store.RunStatusRunning)
		}
		return adm
	}

	mk("slot_a", waiting, fp)
	mk("slot_b", waiting, fp)
	mk("slot_c", waiting, fp)
	firstA := admit("slot_a", 2)
	if !firstA.Granted || firstA.Held != 1 || firstA.At.IsZero() {
		t.Fatalf("first admission: %+v, want granted with 1 holder and its entry's instant", firstA)
	}
	admB := admit("slot_b", 2)
	if !admB.Granted || admB.Held != 2 {
		t.Fatalf("second admission: %+v, want granted with 2 holders", admB)
	}
	if adm := admit("slot_c", 2); adm.Granted || adm.Held != 2 || !adm.At.IsZero() {
		t.Fatalf("a third run was admitted on a cap of two: %+v", adm)
	}
	// A holder is admitted again without a second slot — a resume's
	// re-resolution reserves what the run holds — on an entry of its own:
	// a later instant than the admission before it.
	againA := reserve("slot_a", 2)
	if !againA.Granted || againA.Held != 2 || !againA.At.After(firstA.At) {
		t.Fatalf("re-admitting a holder: %+v after %+v, want granted with the same 2 holders on a later instant", againA, firstA)
	}
	if err := ledger.ReleaseCredSlot(ctx, fp, "slot_a", time.Time{}); err == nil {
		t.Fatal("ReleaseCredSlot with no admission instant must refuse")
	}
	// The undo of an admission whose launch did not land: the rollback
	// ended the run, then gave the slot back.
	flip("slot_b", store.RunStatusFailed)
	if err := ledger.ReleaseCredSlot(ctx, fp, "slot_b", admB.At); err != nil {
		t.Fatalf("ReleaseCredSlot: %v", err)
	}
	if adm := admit("slot_c", 2); !adm.Granted || adm.Held != 2 {
		t.Fatalf("after a release: %+v, want granted with 2 holders", adm)
	}
	// A holder that went terminal is evicted on the next refusal.
	flip("slot_a", store.RunStatusFinished)
	mk("slot_d", waiting, fp)
	if adm := admit("slot_d", 2); !adm.Granted || adm.Held != 2 {
		t.Fatalf("a finished holder kept its slot: %+v", adm)
	}
	// A model-idle holder KEEPS its slot: nothing takes a lent slot back
	// when its next model node starts, so the cap counts it
	// (store.Run.SpendsCredential) and the marker stays observability.
	idleAt := time.Now().UTC()
	if err := s.SetRunLLMIdle(ctx, "slot_c", &idleAt); err != nil {
		t.Fatalf("SetRunLLMIdle: %v", err)
	}
	mk("slot_e", waiting, fp)
	if adm := admit("slot_e", 2); adm.Granted || adm.Held != 2 {
		t.Fatalf("a model-idle holder lost its slot: %+v — its next model node would spend past the cap", adm)
	}
	// A holder re-stamped onto another credential no longer holds this one.
	if err := s.SetRunCredStamp(ctx, "slot_d", store.RunCredStamp{Fingerprints: []string{"fp-other"}}); err != nil {
		t.Fatalf("SetRunCredStamp: %v", err)
	}
	mk("slot_f", waiting, fp)
	if adm := admit("slot_f", 2); !adm.Granted || adm.Held != 2 {
		t.Fatalf("a re-stamped holder kept its slot: %+v", adm)
	}
	// Two spending holders, no slot free: the refusal is final.
	mk("slot_g", waiting, fp)
	if adm := admit("slot_g", 2); adm.Granted || adm.Held != 2 {
		t.Fatalf("a run was admitted past two spending holders: %+v", adm)
	}
	// A release names the admission it undoes. Witnessed on a holder with
	// no run document yet (a launch reserves before it persists): nothing
	// adopts it back, so the undo of its first admission, landing after its
	// second, must leave the second's entry — the next run still waits —
	// and the undo of the second gives the slot back.
	const undone = "fp-undone"
	firstU, err := ledger.ReserveCredSlot(ctx, undone, "undo_a", 1)
	if err != nil || !firstU.Granted {
		t.Fatalf("first admission of undo_a: %+v %v", firstU, err)
	}
	secondU, err := ledger.ReserveCredSlot(ctx, undone, "undo_a", 1)
	if err != nil || !secondU.Granted || !secondU.At.After(firstU.At) {
		t.Fatalf("second admission of undo_a: %+v after %+v %v, want granted on a later instant", secondU, firstU, err)
	}
	if err := ledger.ReleaseCredSlot(ctx, undone, "undo_a", firstU.At); err != nil {
		t.Fatalf("ReleaseCredSlot(undo_a, first admission): %v", err)
	}
	if adm, err := ledger.ReserveCredSlot(ctx, undone, "undo_b", 1); err != nil || adm.Granted || adm.Held != 1 {
		t.Fatalf("the undo of an earlier admission took the entry a later one wrote: %+v %v", adm, err)
	}
	if err := ledger.ReleaseCredSlot(ctx, undone, "undo_a", secondU.At); err != nil {
		t.Fatalf("ReleaseCredSlot(undo_a, second admission): %v", err)
	}
	if adm, err := ledger.ReserveCredSlot(ctx, undone, "undo_b", 1); err != nil || !adm.Granted || adm.Held != 1 {
		t.Fatalf("the undo of the holder's last admission did not give the slot back: %+v %v", adm, err)
	}
	// A run its document says spends the key holds a slot whether or not
	// the row names it: runs alive when the cap was set — or before the
	// ledger existed — never asked for one, and the first admission adopts
	// them, outside the cap, so a newcomer waits until enough of them end.
	const adopted = "fp-adopted"
	for _, id := range []string{"pre_a", "pre_b", "pre_c"} {
		mk(id, store.RunStatusRunning, adopted)
	}
	mk("post_a", waiting, adopted)
	if adm, err := ledger.ReserveCredSlot(ctx, adopted, "post_a", 2); err != nil || adm.Granted || adm.Held != 3 {
		t.Fatalf("a newcomer was admitted on a cap of two while three runs the ledger never admitted spend the key: %+v %v, want refused with the 3 adopted", adm, err)
	}
	flip("pre_a", store.RunStatusFinished)
	flip("pre_b", store.RunStatusFinished)
	if adm, err := ledger.ReserveCredSlot(ctx, adopted, "post_a", 2); err != nil || !adm.Granted || adm.Held != 2 {
		t.Fatalf("two of the adopted runs ended: %+v %v, want the newcomer admitted beside the one still spending", adm, err)
	}
	// The run an admission decides is never adopted by it: a resume flips
	// and re-stamps its run before it asks, and its own admission — not an
	// adoption past the cap — says whether it runs.
	const resumed = "fp-resumed"
	mk("res_other", store.RunStatusRunning, resumed)
	mk("res_self", store.RunStatusQueued, resumed)
	if adm, err := ledger.ReserveCredSlot(ctx, resumed, "res_self", 1); err != nil || adm.Granted || adm.Held != 1 {
		t.Fatalf("a resume asking on a key one other run spends: %+v %v, want refused with that one holder — the asking run adopted itself", adm, err)
	}
	flip("res_other", store.RunStatusFinished)
	if adm, err := ledger.ReserveCredSlot(ctx, resumed, "res_self", 1); err != nil || !adm.Granted || adm.Held != 1 {
		t.Fatalf("the other run ended: %+v %v, want the resume admitted alone", adm, err)
	}
	// Nor is any other run in that window: two resumes on one key overlap —
	// two replicas' sweepers, two operators — and each claims its run (the
	// flip to queued) before it asks, so each document spends the key while
	// the other's admission decides. Of the two, the first to ask takes the
	// free slot and the second is refused on it; adopted, each would refuse
	// the other on a key nobody holds.
	flipper := store.AsQueuedFlipper(s)
	if flipper == nil {
		t.Fatal("the store must flip a resumed run to queued (store.QueuedFlipper)")
	}
	claim := func(id, fingerprint string) store.QueuedFlip {
		mk(id, store.RunStatusFailedResumable, fingerprint)
		fl, ok, err := flipper.FlipToQueued(ctx, id, store.RunStatusFailedResumable, time.Now())
		if err != nil || !ok {
			t.Fatalf("FlipToQueued %s: changed=%v %v", id, ok, err)
		}
		return fl
	}
	const overlap = "fp-overlap"
	claim("ovl_a", overlap)
	claim("ovl_b", overlap)
	if adm, err := ledger.ReserveCredSlot(ctx, overlap, "ovl_a", 1); err != nil || !adm.Granted || adm.Held != 1 {
		t.Fatalf("the first of two overlapping resumes asked on a free key: %+v %v, want admitted alone — it adopted the other resume, whose own admission had not decided", adm, err)
	}
	if adm, err := ledger.ReserveCredSlot(ctx, overlap, "ovl_b", 1); err != nil || adm.Granted || adm.Held != 1 {
		t.Fatalf("the second of two overlapping resumes: %+v %v, want refused on the slot the first holds", adm, err)
	}
	// Refused, the second resume's flip is reverted, and the revert takes
	// the pending admission with it: the run is put back as it was.
	flC := claim("ovl_c", "fp-overlap-revert")
	if reverted, err := flipper.RevertQueuedFlip(ctx, "ovl_c", flC, "refused"); err != nil || !reverted {
		t.Fatalf("RevertQueuedFlip ovl_c: reverted=%v %v", reverted, err)
	}
	if r, err := s.LoadRun(ctx, "ovl_c"); err != nil || r.CredAdmissionPending {
		t.Fatalf("a reverted flip left the pending admission on the run (load err=%v)", err)
	}
	// Once a resume's admission has decided, its run is a fact like any
	// other: settled, a resumed run on a key the row does not name — capped
	// after the resume asked — is adopted by that key's next admission. A
	// settle that names an earlier flip than the run's leaves it awaiting.
	if err := ledger.SettleCredSlotAdmission(ctx, "set_none", time.Time{}); err == nil {
		t.Fatal("SettleCredSlotAdmission with no flip marker must refuse")
	}
	const settled = "fp-settled"
	flSet := claim("set_a", settled)
	flStale := claim("set_b", settled)
	if err := ledger.SettleCredSlotAdmission(ctx, "set_a", flSet.At); err != nil {
		t.Fatalf("SettleCredSlotAdmission set_a: %v", err)
	}
	if err := ledger.SettleCredSlotAdmission(ctx, "set_b", flStale.At.Add(-time.Millisecond)); err != nil {
		t.Fatalf("SettleCredSlotAdmission set_b on an earlier marker: %v", err)
	}
	mk("set_new", waiting, settled)
	if adm, err := ledger.ReserveCredSlot(ctx, settled, "set_new", 1); err != nil || adm.Granted || adm.Held != 1 {
		t.Fatalf("a newcomer beside one settled resume and one still awaiting its admission: %+v %v, want refused with the settled one adopted, alone", adm, err)
	}
	// The pending admission is read on a queued run only: a resume whose
	// settle never landed runs once a runner claims it, and a running run
	// spends its keys as a fact whatever its marker says.
	const claimed = "fp-claimed"
	claim("clm_a", claimed)
	flip("clm_a", store.RunStatusRunning)
	mk("clm_new", waiting, claimed)
	if adm, err := ledger.ReserveCredSlot(ctx, claimed, "clm_new", 1); err != nil || adm.Granted || adm.Held != 1 {
		t.Fatalf("a newcomer beside a running resume whose settle never landed: %+v %v, want refused with the running one adopted", adm, err)
	}
	// A reservation with no run document yet keeps its slot: the launch
	// persists the run after it reserves (store.CredSlotGrace).
	const fresh = "fp-fresh"
	if adm, err := ledger.ReserveCredSlot(ctx, fresh, "slot_ghost", 1); err != nil || !adm.Granted {
		t.Fatalf("reserving before the run document exists: %+v %v", adm, err)
	}
	mk("slot_h", store.RunStatusRunning, fresh)
	if adm, err := ledger.ReserveCredSlot(ctx, fresh, "slot_h", 1); err != nil || adm.Granted {
		t.Fatalf("a holder reserved moments ago with no document yet was evicted: %+v %v", adm, err)
	}
	// A deleted run is pulled from every row at once — not when a refusal's
	// reconcile finds its document gone past the grace.
	const gone = "fp-deleted"
	mk("slot_del", store.RunStatusRunning, gone)
	if adm, err := ledger.ReserveCredSlot(ctx, gone, "slot_del", 1); err != nil || !adm.Granted {
		t.Fatalf("reserving for the run about to be deleted: %+v %v", adm, err)
	}
	if err := s.DeleteRun(ctx, "slot_del"); err != nil {
		t.Fatalf("DeleteRun slot_del: %v", err)
	}
	mk("slot_i", store.RunStatusRunning, gone)
	if adm, err := ledger.ReserveCredSlot(ctx, gone, "slot_i", 1); err != nil || !adm.Granted || adm.Held != 1 {
		t.Fatalf("a deleted run kept its slot inside the grace: %+v %v — DeleteRun must pull it from the ledger", adm, err)
	}
	// A cap lowered below its holders re-admits none of them while the row
	// is over it: a holder's resume waits like a newcomer's until enough of
	// the others stop spending, then is admitted in place — never a row that
	// stays over the operator's new cap for as long as its runs pause and
	// resume.
	const lowered = "fp-lowered"
	for _, id := range []string{"low_a", "low_b", "low_c"} {
		mk(id, store.RunStatusRunning, lowered)
		if adm, err := ledger.ReserveCredSlot(ctx, lowered, id, 3); err != nil || !adm.Granted {
			t.Fatalf("admitting %s on a cap of three: %+v %v", id, adm, err)
		}
	}
	if adm, err := ledger.ReserveCredSlot(ctx, lowered, "low_a", 1); err != nil || adm.Granted || adm.Held != 3 {
		t.Fatalf("a holder was re-admitted with the row over its lowered cap: %+v %v, want refused with 3 holders", adm, err)
	}
	flip("low_b", store.RunStatusFinished)
	if adm, err := ledger.ReserveCredSlot(ctx, lowered, "low_a", 1); err != nil || adm.Granted || adm.Held != 2 {
		t.Fatalf("two holders still spend on a lowered cap of one: %+v %v, want refused with 2 holders", adm, err)
	}
	flip("low_c", store.RunStatusFinished)
	if adm, err := ledger.ReserveCredSlot(ctx, lowered, "low_a", 1); err != nil || !adm.Granted || adm.Held != 1 {
		t.Fatalf("the other holders ended: %+v %v, want the holder admitted in place, alone", adm, err)
	}
	mk("low_d", store.RunStatusRunning, lowered)
	if adm, err := ledger.ReserveCredSlot(ctx, lowered, "low_d", 1); err != nil || adm.Granted || adm.Held != 1 {
		t.Fatalf("a newcomer was admitted past the lowered cap: %+v %v", adm, err)
	}
	// Caller errors, never silent: an uncapped key reserves nothing, and a
	// reservation must name a key.
	if _, err := ledger.ReserveCredSlot(ctx, fp, "slot_a", 0); err == nil {
		t.Fatal("ReserveCredSlot(max=0) must refuse: an uncapped key reserves nothing")
	}
	if _, err := ledger.ReserveCredSlot(ctx, "", "slot_a", 1); err == nil {
		t.Fatal("ReserveCredSlot with no fingerprint must refuse")
	}
}

// capacityStampedRun creates a run in status and stamps it as a credential
// resolution would (RunCredStamp): what the capacity-subject rows below start
// from.
func capacityStampedRun(t *testing.T, s store.RunStore, id string, status store.RunStatus, stamp store.RunCredStamp) {
	t.Helper()
	ctx := testCtx()
	if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
		t.Fatalf("CreateRun %s: %v", id, err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun %s: %v", id, err)
	}
	r.Status = status
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun %s: %v", id, err)
	}
	if err := s.SetRunCredStamp(ctx, id, stamp); err != nil {
		t.Fatalf("SetRunCredStamp %s: %v", id, err)
	}
}

// testCapacitySubjectHolder exercises a capacity subject — a shared gateway's
// `gw:<host>` (store.GatewayCapacitySubject), stamped on
// Run.CapacitySubjects and on no credential fingerprint — as a holder of the
// run-admission ledger: counted, adopted and kept by the one predicate a
// fingerprint is (store.Run.SpendsCredential). Run on both twins, the rows
// read the Mongo filter's subject arm on the production store and the
// predicate's on the filesystem one, so each half has a witness of its own.
func testCapacitySubjectHolder(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	ledger := store.AsCredSlotStore(s)
	if ledger == nil {
		t.Fatal("the store must host the run-admission ledger (store.CredSlotStore)")
	}
	subject := store.GatewayCapacitySubject("litellm.example")
	onGateway := store.RunCredStamp{CapacitySubjects: []string{subject}}

	capacityStampedRun(t, s, "gw_alive", store.RunStatusQueued, onGateway)
	// Paused, the run spends nothing while it waits, and holds nothing.
	capacityStampedRun(t, s, "gw_paused", store.RunStatusPausedOperator, onGateway)
	// Another gateway's run is another subject's holder.
	capacityStampedRun(t, s, "gw_elsewhere", store.RunStatusRunning,
		store.RunCredStamp{CapacitySubjects: []string{store.GatewayCapacitySubject("other.example")}})

	if n, err := s.CountAliveRunsWithCredFingerprint(ctx, subject, ""); err != nil || n != 1 {
		t.Fatalf("alive(%s) = %d/%v, want 1 — the queued run stamped with the subject alone holds it; the paused one and the other gateway's do not", subject, n, err)
	}
	if n, err := s.CountAliveRunsWithCredFingerprint(ctx, subject, "gw_alive"); err != nil || n != 0 {
		t.Fatalf("alive(%s, excluding gw_alive) = %d/%v, want 0", subject, n, err)
	}
	// The ledger matches a subject exactly, on both twins: the predicate and
	// the Mongo filter agree on every other spelling holding nothing. Folding
	// a host's spellings is GatewayCapacitySubject's job, done once, before a
	// subject is stamped or asked for.
	for _, other := range []string{"GW:LITELLM.EXAMPLE", "gw:LiteLLM.example", "litellm.example", "gw:", "gw:litellm.example."} {
		if n, err := s.CountAliveRunsWithCredFingerprint(ctx, other, ""); err != nil || n != 0 {
			t.Fatalf("alive(%q) = %d/%v, want 0 — only %q is the subject the run holds", other, n, err, subject)
		}
	}

	// The admission of another run on a gateway of one place: the alive run,
	// which no admission ever named, is adopted, so the newcomer is refused
	// with it as the holder.
	capacityStampedRun(t, s, "gw_newcomer", store.RunStatusPausedOperator, onGateway)
	if adm, err := ledger.ReserveCredSlot(ctx, subject, "gw_newcomer", 1); err != nil || adm.Granted || adm.Held != 1 {
		t.Fatalf("a newcomer on a gateway one alive run holds: %+v %v, want refused with that one holder adopted", adm, err)
	}
	// The refusal's reconcile read the holder against its document and kept
	// it: still spending the subject, it is re-admitted in place, and the
	// newcomer is refused again. Judged stale, it would have been evicted and
	// its place handed to the newcomer while it runs.
	if adm, err := ledger.ReserveCredSlot(ctx, subject, "gw_alive", 1); err != nil || !adm.Granted || adm.Held != 1 || adm.At.IsZero() {
		t.Fatalf("the adopted holder's re-admission: %+v %v, want granted in place, alone, on its entry's instant", adm, err)
	}
	if adm, err := ledger.ReserveCredSlot(ctx, subject, "gw_newcomer", 1); err != nil || adm.Granted || adm.Held != 1 {
		t.Fatalf("the newcomer asked again: %+v %v, want refused while the holder still spends the subject", adm, err)
	}
	// The holder ends: the next refusal's reconcile evicts it, and the
	// newcomer takes the place.
	r, err := s.LoadRun(ctx, "gw_alive")
	if err != nil {
		t.Fatalf("LoadRun gw_alive: %v", err)
	}
	r.Status = store.RunStatusFinished
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun gw_alive: %v", err)
	}
	if adm, err := ledger.ReserveCredSlot(ctx, subject, "gw_newcomer", 1); err != nil || !adm.Granted || adm.Held != 1 {
		t.Fatalf("the holder finished: %+v %v, want the newcomer admitted alone", adm, err)
	}
}

// testCapacitySubjectIsNotAFingerprint pins that a capacity subject rides the
// stamp beside the credential fingerprints and never among them: the run
// snapshot, a usage wait's wall credentials and the credential walk read
// Run.CredFingerprints as the identities of credentials, and `gw:<host>` is
// none. Each stamp is counted under its own name.
func testCapacitySubjectIsNotAFingerprint(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const (
		id = "gw_keyed"
		fp = "fp-team-gateway-key"
	)
	subject := store.GatewayCapacitySubject("litellm.example")
	capacityStampedRun(t, s, id, store.RunStatusRunning,
		store.RunCredStamp{Fingerprints: []string{fp}, CapacitySubjects: []string{subject}})

	got, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun %s: %v", id, err)
	}
	if !slices.Equal(got.CredFingerprints, []string{fp}) {
		t.Fatalf("CredFingerprints = %v, want [%s] alone — a capacity subject is no credential's identity", got.CredFingerprints, fp)
	}
	if !slices.Equal(got.CapacitySubjects, []string{subject}) {
		t.Fatalf("CapacitySubjects = %v, want [%s]", got.CapacitySubjects, subject)
	}
	for _, name := range []string{fp, subject} {
		if n, err := s.CountAliveRunsWithCredFingerprint(ctx, name, ""); err != nil || n != 1 {
			t.Fatalf("alive(%s) = %d/%v, want 1 — the run holds its key and its gateway, each once", name, n, err)
		}
	}

	// The paid arming of a usage wait copies the credentials the attempt
	// sealed into the wait (RunRetryState.WallCredentials): the credential
	// window the sweeper probes. A subject there would name a window no
	// provider has.
	t.Run("WallCredentials", func(t *testing.T) {
		retry := store.AsRunRetryStore(s)
		if retry == nil {
			t.Skip("backend arms no durable retry (store.RunRetryStore): no usage wait carries wall credentials")
		}
		r, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		r.Status = store.RunStatusFailedResumable
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
		wall := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
		if scheduled, _, err := retry.ScheduleRunRetry(ctx, id, wall.Add(time.Minute), wall,
			store.RetryReasonUsageWindow, string(store.FailureUsageLimitBlocked), 5); err != nil || !scheduled {
			t.Fatalf("ScheduleRunRetry = (%v, %v), want armed", scheduled, err)
		}
		armed, err := s.LoadRun(ctx, id)
		if err != nil {
			t.Fatalf("LoadRun %s: %v", id, err)
		}
		if armed.RetryState == nil || !slices.Equal(armed.RetryState.WallCredentials, []string{fp}) {
			t.Fatalf("wall credentials = %+v, want [%s] alone — the wait's window is the key's, never the gateway subject's", armed.RetryState, fp)
		}
	})
}

// testCapacitySubjectStampRoundTrip pins both write paths a resolution's
// subjects take: the launch's whole-document write (the stamp applied to the
// in-memory run, then SaveRun) and the resume's granular re-stamp
// (SetRunCredStamp), which replaces them wholesale — a resume whose key moved
// to another gateway holds that gateway, not both — and clears them when the
// re-resolution sealed no gateway key.
func testCapacitySubjectStampRoundTrip(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const id = "gw_stamp"
	first := store.GatewayCapacitySubject("a.example")
	second := store.GatewayCapacitySubject("b.example")
	moved := store.GatewayCapacitySubject("c.example")

	if _, err := s.CreateRun(ctx, id, "demo", nil); err != nil {
		t.Fatalf("CreateRun %s: %v", id, err)
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun %s: %v", id, err)
	}
	store.RunCredStamp{Fingerprints: []string{"fp-launch"}, CapacitySubjects: []string{first, second}}.Apply(r)
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun %s: %v", id, err)
	}
	if got := loadRunOrFatal(ctx, t, s, id); !slices.Equal(got.CapacitySubjects, []string{first, second}) {
		t.Fatalf("after the launch's write: CapacitySubjects = %v, want [%s %s]", got.CapacitySubjects, first, second)
	}

	if err := s.SetRunCredStamp(ctx, id, store.RunCredStamp{Fingerprints: []string{"fp-key"}, CapacitySubjects: []string{moved}}); err != nil {
		t.Fatalf("SetRunCredStamp %s: %v", id, err)
	}
	if got := loadRunOrFatal(ctx, t, s, id); !slices.Equal(got.CapacitySubjects, []string{moved}) {
		t.Fatalf("after the resume's re-stamp: CapacitySubjects = %v, want [%s] alone — a re-stamp replaces, never appends", got.CapacitySubjects, moved)
	}
	for name, want := range map[string]int{first: 0, second: 0, moved: 1} {
		if n, err := s.CountAliveRunsWithCredFingerprint(ctx, name, ""); err != nil || n != want {
			t.Fatalf("alive(%s) after the re-stamp = %d/%v, want %d", name, n, err, want)
		}
	}

	if err := s.SetRunCredStamp(ctx, id, store.RunCredStamp{Fingerprints: []string{"fp-key"}}); err != nil {
		t.Fatalf("SetRunCredStamp %s: %v", id, err)
	}
	if got := loadRunOrFatal(ctx, t, s, id); len(got.CapacitySubjects) != 0 {
		t.Fatalf("after a re-stamp that sealed no gateway key: CapacitySubjects = %v, want none", got.CapacitySubjects)
	}
	if n, err := s.CountAliveRunsWithCredFingerprint(ctx, moved, ""); err != nil || n != 0 {
		t.Fatalf("alive(%s) after the subjects were cleared = %d/%v, want 0", moved, n, err)
	}

	// The marker that a stamp read its subjects (CapacityStampedFor) rides
	// the unit: written by the launch's whole-document write and by a
	// re-stamp, and replaced — cleared included — by every re-stamp, so it
	// always qualifies the lists it was written with.
	if r, err = s.LoadRun(ctx, id); err != nil {
		t.Fatalf("LoadRun %s: %v", id, err)
	}
	store.RunCredStamp{Fingerprints: []string{"fp-launch"}, CapacitySubjects: []string{first}, CapacityStamped: true}.Apply(r)
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun %s: %v", id, err)
	}
	if got := loadRunOrFatal(ctx, t, s, id); !got.CapacitySubjectsRead() {
		t.Fatalf("after the launch's write: CapacitySubjectsRead() = false (marker %q), want true", got.CapacityStampedFor)
	}
	if err := s.SetRunCredStamp(ctx, id, store.RunCredStamp{Fingerprints: []string{"fp-key"}}); err != nil {
		t.Fatalf("SetRunCredStamp %s: %v", id, err)
	}
	if got := loadRunOrFatal(ctx, t, s, id); got.CapacityStampedFor != "" {
		t.Fatalf("after a re-stamp written without the subjects: marker %q, want cleared — a stamp that did not read them must not say it did", got.CapacityStampedFor)
	}
	if err := s.SetRunCredStamp(ctx, id, store.RunCredStamp{Fingerprints: []string{"fp-key"}, CapacityStamped: true}); err != nil {
		t.Fatalf("SetRunCredStamp %s: %v", id, err)
	}
	if got := loadRunOrFatal(ctx, t, s, id); !got.CapacitySubjectsRead() || len(got.CapacitySubjects) != 0 {
		t.Fatalf("after a re-stamp that read the subjects and sealed no gateway key: CapacitySubjectsRead() = %v (marker %q), CapacitySubjects = %v, want true and none", got.CapacitySubjectsRead(), got.CapacityStampedFor, got.CapacitySubjects)
	}

	// A writer that does not know the marker rewrites the lists around it —
	// a T1 replica's resume during a rolling deploy clears the subjects, a
	// pre-T1 one rewrites the fingerprints alone. The store keeps the marker
	// as written, never recomputes it; the run then no longer reads as one
	// whose subjects were read, and its empty list says nothing.
	if err := s.SetRunCredStamp(ctx, id, store.RunCredStamp{Fingerprints: []string{"fp-gw"}, CapacitySubjects: []string{first}, CapacityStamped: true}); err != nil {
		t.Fatalf("SetRunCredStamp %s: %v", id, err)
	}
	r = loadRunOrFatal(ctx, t, s, id)
	marker := r.CapacityStampedFor
	r.CapacitySubjects = nil
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun %s: %v", id, err)
	}
	if got := loadRunOrFatal(ctx, t, s, id); got.CapacityStampedFor != marker || got.CapacitySubjectsRead() {
		t.Fatalf("after a writer unaware of the marker cleared the subjects: marker %q (written %q), CapacitySubjectsRead() = %v, want the marker kept and not read — a cleared list it was not written for must not read as read", got.CapacityStampedFor, marker, got.CapacitySubjectsRead())
	}
}

// loadRunOrFatal loads id or fails the test. A row whose failure message
// reads the loaded run must not dereference the nil a failed load returns:
// the panic would abort the conformance binary, every later row unreported.
func loadRunOrFatal(ctx context.Context, t *testing.T, s interface {
	LoadRun(context.Context, string) (*store.Run, error)
}, id string) *store.Run {
	t.Helper()
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatalf("LoadRun %s: %v", id, err)
	}
	return r
}
