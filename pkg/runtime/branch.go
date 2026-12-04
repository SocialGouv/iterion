package runtime

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/store"
)

// ---------------------------------------------------------------------------
// Branch execution
// ---------------------------------------------------------------------------

// branchResult holds the outcome of a single parallel branch.
type branchResult struct {
	branchID          string
	startNodeID       string
	outputs           map[string]map[string]any
	artifacts         map[string]map[string]any // publish name → output
	artifactOwners    map[string]string
	artifactRevisions map[string]store.ArtifactRevisionRef
	artifactVersions  map[string]int
	joinNodeID        string // the join node this branch converged to (empty if terminal)
	err               error
	eventErrors       int // count of event emission failures (best-effort events)
	// terminatedAtDone is true when the branch loop exited at an
	// *ir.DoneNode rather than at a convergence/error/cancel. Used by
	// best_effort fan_out to recognise the "every branch finished at
	// its own done" topology — without this flag the post-loop
	// convergence search would fail because joinNodeID is empty on each
	// branch and preComputedConvergence is also empty (the branches
	// diverge to distinct terminals).
	terminatedAtDone bool
	terminalNodeID   string // the *ir.DoneNode ID when terminatedAtDone
	// selectedIncoming is this branch's private copy of the edges that
	// fired into each node it executed (or the join it stopped at).
	// Concurrent branches must not write the trunk runState map.
	selectedIncoming map[string][]store.IncomingEdge
	// settledIncoming is the same privacy for the floor a NESTED fan-out
	// left on a convergence inside this branch. The trunk's own floor is
	// never read here — a branch does not execute the trunk's join.
	settledIncoming map[string][]store.IncomingEdge
	// costUSD is the branch's cumulative LLM spend for this invocation,
	// seeded from the durable branch cursor so a resumed pass keeps
	// growing the same monotonic-max daily-cap ledger entry.
	costUSD float64
	// spendUncheckpointed marks spend booked into the shared run budget that
	// no checkpoint has carried yet. Every booking sets it; the next snapshot
	// that carries the budget clears it. What makes it necessary is that a
	// branch does not checkpoint on linear edges, so an exit taken between two
	// boundaries — a failed node, a fail node, an unresolvable edge — would
	// leave the booking in memory alone. See persistBranchSpend.
	spendUncheckpointed bool
}

func mergeArtifactRevisions(base, overlay map[string]store.ArtifactRevisionRef) map[string]store.ArtifactRevisionRef {
	merged := cloneMap(base)
	if merged == nil {
		merged = make(map[string]store.ArtifactRevisionRef)
	}
	for name, revision := range overlay {
		merged[name] = revision
	}
	return merged
}

func mergeArtifactOwners(base, overlay map[string]string) map[string]string {
	merged := cloneMap(base)
	if merged == nil {
		merged = make(map[string]string)
	}
	for name, owner := range overlay {
		merged[name] = owner
	}
	return merged
}

// errBranchPauseDeferred marks a branch that reached a human gate after a
// sibling had already persisted the invocation's one active interaction. It
// is intentionally distinct from ErrRunPaused: only the elected branch may
// report the whole run as durably paused.
var errBranchPauseDeferred = errors.New("runtime: branch human pause deferred to elected sibling")

func (e *Engine) branchNodeIteration(nodeID string, rs *runState) (int, string) {
	counters := branchIterationCounters(rs)
	path := branchCounterPath(counters)
	if path == "root" {
		path = ""
	}
	return e.currentLoopIteration(nodeID, counters), path
}

// execBranch runs a single parallel branch starting from the target of
// the given edge. It executes nodes sequentially until it reaches a
// convergence point, a terminal node, or encounters an error.
// convergenceNodeID is the pre-computed convergence point (may be empty
// if unknown; in that case, AwaitMode on individual nodes is checked).
func (e *Engine) execBranch(ctx context.Context, rs *runState, branchID string, startEdge *ir.Edge, parentOutputs map[string]map[string]any, parentArtifacts map[string]map[string]any, convergenceNodeID string, slot *branchSlot, parallel *parallelExecutionState) *branchResult {
	branchCP := parallel.branch(branchID)
	result := initBranchResult(rs, branchID, branchCP)
	result.startNodeID = startEdge.To
	if branchCP != nil && branchCP.StartNodeID != "" {
		result.startNodeID = branchCP.StartNodeID
	}
	branchRS := newBranchRunState(parallel.branchBase(rs), branchCP, result)
	// Branch-local helpers must observe cancellation when this invocation is
	// abandoned; the parallel epoch separately rejects its late durable writes.
	branchRS.ctx = ctx
	branchRS.outputs = mergeOutputs(parentOutputs, result.outputs)
	branchRS.artifacts = mergeOutputs(parentArtifacts, result.artifacts)
	if branchCP == nil || len(branchCP.SelectedIncoming) == 0 {
		recordIncoming(result.selectedIncoming, startEdge, true)
	}
	runID := rs.runID

	// result.costUSD is this branch's cumulative LLM spend, recorded into the
	// shared daily-cap ledger under ledgerKey. The key is
	// "<runID>#<branchID>#<loop-path>" so concurrent branches don't clobber
	// each other's monotonic-max entry AND a fan-out re-run inside a loop
	// gets a fresh key each iteration (branchID alone repeats across
	// iterations, which would make the monotonic-max keep only the costliest
	// one instead of summing) — see recordBranchUsage. The suffix is the
	// enclosing loop path of this invocation, which the checkpoint restores
	// verbatim, so a resumed branch re-uses its pre-pause key;
	// initBranchResult seeds the accumulator from the durable cursor so the
	// monotonic-max entry keeps growing instead of double-counting the
	// pre-pause spend under a second key (a process-local atomic seq is
	// handed out in goroutine-race order and does not survive a resume).
	ledgerKey := branchLedgerKey(runID, branchID, rs)

	// Emit branch_started (best-effort — branch can proceed without the
	// event), naming the edge that started the branch: a reader of the run
	// — a dry run's coverage — records that edge and guesses none.
	if err := e.emitBranch(ctx, runID, branchID, store.EventBranchStarted, startEdge.To, map[string]any{"from": startEdge.From, "to": startEdge.To}); err != nil {
		e.logger.Warn("branch %s: failed to emit branch_started: %v", branchID, err)
		result.eventErrors++
	}

	// Always emit branch_finished, regardless of how the branch exits — the
	// started/finished pair tracks in-flight concurrency for observers.
	defer e.emitBranchFinishedDefer(ctx, runID, branchID, startEdge.To, result)

	// resumeGate names the human gate whose durable answers this pass consumed.
	// It stays set until checkpointResumedBranch lands the successor cursor;
	// an error exit in between (artifact write, no satisfiable outgoing edge,
	// a guard on an edited source, a cancel mid-node) hands the gate back so
	// the pending identity never outlives the branch that held it. A re-pause
	// (ErrRunPaused) re-elected the gate itself and keeps it.
	resumeGate := ""
	defer func() {
		if resumeGate != "" && result.err != nil && !errors.Is(result.err, ErrRunPaused) {
			e.abandonBranchResume(rs, branchRS, result, resumeGate, parallel)
		}
	}()

	currentNodeID := startEdge.To
	if branchCP != nil && branchCP.CurrentNodeID != "" {
		currentNodeID = branchCP.CurrentNodeID
	}
	// Registered before the cursor defer so it runs after it: a checkpoint
	// written on the way out clears the flag, and this then has nothing to do.
	// Every branch exit passes here, including the ones that return straight
	// out of the loop (fail node, unresolvable edge, exceeded budget).
	defer e.persistBranchSpend(rs, parallel, result)
	defer func() {
		// A sibling pause cancels the invocation after its interaction is
		// durable. Persist this branch's current in-memory cursor once at that
		// cancellation boundary so completed linear work is not replayed on
		// every sibling resume. This is one write per interrupted branch/pause,
		// not one write per node.
		if result.err != nil && (errors.Is(result.err, ErrRunCancelled) || errors.Is(result.err, context.Canceled) || errors.Is(result.err, context.DeadlineExceeded)) {
			e.checkpointBranch(rs, branchRS, result, currentNodeID, false, parallel)
		}
	}()
	if branchCP != nil && branchCP.Completed {
		result.joinNodeID = branchCP.JoinNodeID
		result.terminatedAtDone = branchCP.TerminatedAtDone
		result.terminalNodeID = branchCP.TerminalNodeID
		return result
	}

	for {
		select {
		case <-ctx.Done():
			result.err = e.wrapContextErr(ctx.Err())
			return result
		default:
		}

		node, ok := e.workflow.Nodes[currentNodeID]
		if !ok {
			result.err = &RuntimeError{Code: ErrCodeNodeNotFound, NodeID: currentNodeID, Message: fmt.Sprintf("node %q not found in branch %s", currentNodeID, branchID)}
			return result
		}

		// Stop at convergence point — the branch has reached the
		// pre-computed node where parallel branches reconverge.
		if convergenceNodeID != "" && currentNodeID == convergenceNodeID {
			result.joinNodeID = currentNodeID
			e.checkpointBranch(rs, branchRS, result, currentNodeID, true, parallel)
			return result
		}

		// Stop at terminal nodes within a branch.
		switch n := node.(type) {
		case *ir.DoneNode:
			result.terminatedAtDone = true
			result.terminalNodeID = currentNodeID
			e.checkpointBranch(rs, branchRS, result, currentNodeID, true, parallel)
			return result
		case *ir.FailNode:
			// A branch cannot end the run by itself — the collector
			// decides — so the node's diagnosis travels as the branch
			// error rather than as a run status. It must be a TYPED
			// error: the collector's commonBranchFailureCode is what
			// carries a code onto the run, and a plain fmt.Errorf here
			// laundered every declared code into the EXECUTION_FAILED
			// catch-all, so an alert sink or a merge-gate notice keyed on
			// failure_code saw nothing for a bot whose typed fail happens
			// to sit in a branch.
			outcome := e.failOutcome(branchRS, n)
			if outcome.resumable {
				// The trunk anchors a resumable fail on the guard that
				// routed in; a branch has no such authority — the
				// collector decides the run's fate, and the branch
				// checkpoint is not a run restart point. Say so rather
				// than dropping the declaration in silence, exactly as
				// the trunk does when it cannot honour it either.
				e.logger.Warn("runtime: fail node %q declares `resumable: true` but was reached inside fan-out branch %s — a branch cannot park the run, so the collector decides its fate; move the guard to the trunk if the run must stay resumable", currentNodeID, branchID)
			}
			result.err = &RuntimeError{
				Code:    outcome.code,
				NodeID:  currentNodeID,
				Message: fmt.Sprintf("branch %s reached fail node %q: %s", branchID, currentNodeID, outcome.reason),
				// The decision travels with the branch's error as it does
				// with the trunk's: the collector's aggregate carries it on.
				Cause: ErrDeliberateFailure,
			}
			return result
		}

		// Check budget before execution.
		if e.checkPreExecBudget(ctx, branchRS, runID, branchID, currentNodeID, result) {
			return result
		}

		iter, iterPath := e.branchNodeIteration(currentNodeID, branchRS)
		var output map[string]any
		var done bool
		resumedHuman := false
		branchHuman := false
		// A dry run answers the human in the executor's place, whatever the
		// interaction mode, as the trunk does: the node takes the executor
		// path below instead of pausing the branch.
		if human, ok := node.(*ir.HumanNode); ok && human.Interaction != ir.InteractionLLM && !e.simulation.AnswerHumans {
			branchHuman = true
			if human.Interaction == ir.InteractionReview || human.Interaction == ir.InteractionLLMOrHuman {
				e.emitBranchNodeStarted(ctx, runID, branchID, currentNodeID, node, iter, iterPath, result)
				result.err = fmt.Errorf("C245: human interaction %q is not supported inside an execution branch", human.Interaction)
				done = true
			} else if branchCP != nil && branchCP.ResumeAnswered {
				e.markPreNodeBoundary(branchRS, currentNodeID)
				output = deepCopyAnyMap(branchCP.ResumeAnswers)
				branchCP.ResumeAnswers = nil
				branchCP.ResumeAnswered = false
				if err := e.validateNodeOutput(branchRS, currentNodeID, node, output); err != nil {
					// The interaction was already recorded as answered before the
					// branch restarted. Re-pause with a checkpoint that omits the bad
					// answer so the operator can correct it instead of wedging every
					// future resume on the same durable invalid payload.
					result.err = e.pauseBranchAtHuman(rs, branchRS, branchID, currentNodeID, node, parentOutputs, parentArtifacts, result, parallel, iter, iterPath, false)
					done = true
				} else {
					result.outputs[currentNodeID] = output
					resumedHuman = true
					resumeGate = currentNodeID
				}
			} else {
				done = true
				result.err = e.pauseBranchAtHuman(rs, branchRS, branchID, currentNodeID, node, parentOutputs, parentArtifacts, result, parallel, iter, iterPath, true)
			}
		} else {
			e.emitBranchNodeStarted(ctx, runID, branchID, currentNodeID, node, iter, iterPath, result)
			output, done = e.executeNodeForBranch(ctx, branchRS, runID, branchID, ledgerKey, currentNodeID, node, parentOutputs, parentArtifacts, iter, result, slot)
		}
		if done {
			// A deferred gate never emitted node_started. A real pause keeps its
			// one start open until the answered resume emits node_finished. Every
			// other human-node failure closes the attempt in this invocation.
			if branchHuman && result.err != nil && !errors.Is(result.err, ErrRunPaused) && !errors.Is(result.err, errBranchPauseDeferred) {
				e.emitBranchNodeFailed(ctx, runID, branchID, currentNodeID, result.err, result)
			}
			return result
		}
		branchRS.outputs[currentNodeID] = output

		if e.recordBranchUsage(ctx, branchRS, runID, branchID, ledgerKey, currentNodeID, output, &result.costUSD, result) {
			return result
		}
		if parallel.isRetired() {
			result.err = e.wrapContextErr(context.Canceled)
			return result
		}

		if e.publishBranchArtifact(ctx, runID, branchID, currentNodeID, node, output, result, branchRS, parallel) {
			return result
		}

		// Emit node_finished with usage data.
		if err := e.emitBranch(ctx, runID, branchID, store.EventNodeFinished, currentNodeID, buildNodeFinishedData(e.sanitizeOutputForEvent(node, output))); err != nil {
			e.logger.Warn("branch %s: failed to emit node_finished: %v", branchID, err)
			result.eventErrors++
		}
		if e.onNodeFinished != nil {
			e.onNodeFinished(ctx, runID, currentNodeID, output)
		}

		selected, err := e.selectEdgeBranch(ctx, runID, branchID, currentNodeID, output, result, branchRS)
		if err != nil {
			result.err = err
			return result
		}

		currentNodeID = selected.To
		if resumedHuman {
			// Persist the successor and clear the old pending identity in one
			// snapshot before releasing siblings.
			e.checkpointResumedBranch(rs, branchRS, result, currentNodeID, parallel)
			resumeGate = ""
		} else if selected.IsBoundedIteration() {
			// A loop/foreach crossing is a restart boundary: persist its private
			// counters and successor cursor. Linear edges deliberately stay
			// in-memory; the next gate, iteration boundary, or branch completion
			// snapshots all progress at once instead of serializing every node on
			// the invocation-wide save mutex.
			e.checkpointBranch(rs, branchRS, result, currentNodeID, false, parallel)
		}
	}
}

// initBranchResult allocates a branch's result accumulator, copying the
// parent's artifact versions so the branch keeps incrementing from the
// correct version instead of resetting to 0 each fan-out cycle.
func initBranchResult(rs *runState, branchID string, cp *store.BranchCheckpoint) *branchResult {
	branchArtifactVersions := make(map[string]int, len(rs.artifactVersions))
	for k, v := range rs.artifactVersions {
		branchArtifactVersions[k] = v
	}
	result := &branchResult{
		branchID:          branchID,
		outputs:           make(map[string]map[string]any),
		artifacts:         make(map[string]map[string]any),
		artifactOwners:    make(map[string]string),
		artifactRevisions: make(map[string]store.ArtifactRevisionRef),
		artifactVersions:  branchArtifactVersions,
		selectedIncoming:  make(map[string][]store.IncomingEdge),
		// Always allocated: newBranchRunState ALIASES it onto the branch
		// runState, and a map created lazily on first write would replace
		// that alias instead of writing through it — the floor would then
		// never reach the checkpoint.
		settledIncoming: make(map[string][]store.IncomingEdge),
	}
	if cp != nil {
		result.outputs = copyOutputs(cp.Outputs)
		result.artifacts = copyOutputs(cp.Artifacts)
		result.artifactOwners = cloneMap(cp.ArtifactOwners)
		if result.artifactOwners == nil {
			result.artifactOwners = make(map[string]string)
		}
		result.artifactRevisions = cloneMap(cp.ArtifactRevisions)
		if result.artifactRevisions == nil {
			result.artifactRevisions = make(map[string]store.ArtifactRevisionRef)
		}
		hydrateArtifactState(result.artifacts, result.artifactOwners, result.artifactRevisions, result.outputs)
		for name, revision := range result.artifactRevisions {
			if _, present := result.artifacts[name]; present && result.artifactOwners[name] == "" {
				result.artifactOwners[name] = revision.NodeID
			}
		}
		inferArtifactOwners(result.artifacts, result.outputs, result.artifactOwners)
		if cp.ArtifactVersions != nil {
			result.artifactVersions = cloneMap(cp.ArtifactVersions)
		}
		if incoming := cloneIncoming(cp.SelectedIncoming); incoming != nil {
			result.selectedIncoming = incoming
		}
		if settled := cloneIncoming(cp.SettledIncoming); settled != nil {
			result.settledIncoming = settled
		}
		result.costUSD = cp.CostUSD
	}
	return result
}

func newBranchRunState(parent *runState, cp *store.BranchCheckpoint, result *branchResult) *runState {
	local := cloneRunStateForBranch(parent)
	local.inheritedOutputs = mergeOutputs(parent.inheritedOutputs, parent.outputs)
	local.outputs = result.outputs
	local.artifacts = mergeOutputs(parent.artifacts, result.artifacts)
	local.artifactOwners = mergeArtifactOwners(parent.artifactOwners, result.artifactOwners)
	local.artifactRevisions = mergeArtifactRevisions(parent.artifactRevisions, result.artifactRevisions)
	for name := range result.artifacts {
		if _, owned := result.artifactOwners[name]; !owned {
			delete(local.artifactOwners, name)
		}
		if _, exact := result.artifactRevisions[name]; !exact {
			// A legacy branch checkpoint may carry the authoritative value but
			// no physical revision. Never pair that value with provenance
			// inherited from a same-named trunk artifact.
			delete(local.artifactRevisions, name)
		}
	}
	local.artifactVersions = result.artifactVersions
	local.selectedIncoming = result.selectedIncoming
	// Aliased, not copied: a nested fan-out settling a floor inside this
	// branch writes through to the result, which is what the branch cursor
	// persists. Never the parent's map — concurrent branches would race it.
	local.settledIncoming = result.settledIncoming
	local.loopCounters = make(map[string]int)
	local.loopPreviousOutput = make(map[string]map[string]any)
	local.loopCurrentOutput = make(map[string]map[string]any)
	local.loopProgressSig = make(map[string]string)
	local.loopStaleness = make(map[string]int)
	local.loopBudgetMarks = make(map[string]loopBudgetMark)
	local.branchLocal = true
	local.correctionScope = result.branchID
	local.enclosingLoopCounters = branchIterationCounters(parent)
	local.enclosingLoopPreviousOutput = enclosingLoopPreviousOutputFrom(parent)
	local.parallel = nil
	if cp != nil {
		local.loopCounters = cloneMap(cp.LoopCounters)
		if local.loopCounters == nil {
			local.loopCounters = make(map[string]int)
		}
		local.loopPreviousOutput = copyOutputs(cp.LoopPreviousOutput)
		local.loopCurrentOutput = copyOutputs(cp.LoopCurrentOutput)
		restoreLoopBudgetMarks(local, cp.LoopBudgetMarks)
		restoreLoopBudgetSizes(local, cp.LoopBudgetSizes)
	}
	return local
}

func branchCheckpointFromState(rs *runState, result *branchResult, currentNodeID string, completed bool) *store.BranchCheckpoint {
	_, artifactOwners, artifactRevisions := snapshotArtifactState(result.artifacts, result.artifactOwners, result.artifactRevisions, result.outputs)
	// Branch bodies stay expanded, so they never need the trunk-only external
	// value marker even when the result was hydrated from one.
	for name, revision := range artifactRevisions {
		revision.ValueFromRevision = false
		artifactRevisions[name] = revision
	}
	return &store.BranchCheckpoint{
		BranchID:      result.branchID,
		StartNodeID:   result.startNodeID,
		CurrentNodeID: currentNodeID,
		Outputs:       copyOutputs(result.outputs),
		// Branch values intentionally remain expanded while RunFormatVersion 1
		// readers may still resume this checkpoint. Older readers ignore
		// ArtifactOwners and cannot hydrate sparse completed branches, which
		// would make their published values disappear at convergence.
		Artifacts:          copyOutputs(result.artifacts),
		ArtifactOwners:     artifactOwners,
		ArtifactVersions:   cloneMap(result.artifactVersions),
		ArtifactRevisions:  artifactRevisions,
		LoopCounters:       cloneMap(rs.loopCounters),
		LoopPreviousOutput: copyOutputs(rs.loopPreviousOutput),
		LoopCurrentOutput:  copyOutputs(rs.loopCurrentOutput),
		LoopBudgetMarks:    snapshotLoopBudgetMarks(rs),
		LoopBudgetSizes:    snapshotLoopBudgetSizes(rs),
		SelectedIncoming:   cloneIncoming(result.selectedIncoming),
		SettledIncoming:    cloneIncoming(result.settledIncoming),
		JoinNodeID:         result.joinNodeID,
		TerminalNodeID:     result.terminalNodeID,
		Completed:          completed,
		TerminatedAtDone:   result.terminatedAtDone,
		CostUSD:            result.costUSD,
	}
}

// checkpointBranch persists a complete branch-local cursor while keeping the
// trunk anchored on the router. Callers use restart boundaries only (bounded
// iteration crossings and branch completion); human gates persist their cursor
// in pauseBranchAtHuman. SaveCheckpoint is best-effort, and the next durable
// branch boundary retries.
func (e *Engine) checkpointBranch(parent, branchRS *runState, result *branchResult, currentNodeID string, completed bool, parallel *parallelExecutionState) {
	e.checkpointBranchState(parent, branchRS, result, currentNodeID, completed, parallel, false)
}

func (e *Engine) checkpointResumedBranch(parent, branchRS *runState, result *branchResult, currentNodeID string, parallel *parallelExecutionState) {
	e.checkpointBranchState(parent, branchRS, result, currentNodeID, false, parallel, true)
}

// abandonBranchResume parks the branch back at gateNodeID with no consumed
// answers and no pending identity (see parallelExecutionState.abandonResume),
// and persists that snapshot so a restart cannot resurrect the stale gate. The
// write is best-effort like every branch checkpoint: under wait_all the trunk's
// failure checkpoint snapshots the same in-memory state right after.
func (e *Engine) abandonBranchResume(parent, branchRS *runState, result *branchResult, gateNodeID string, parallel *parallelExecutionState) {
	if parallel == nil || branchRS == nil {
		return
	}
	// The gate's output was the consumed answer; the re-ask produces a new one.
	delete(result.outputs, gateNodeID)
	delete(branchRS.outputs, gateNodeID)
	parallel.saveMu.Lock()
	defer parallel.saveMu.Unlock()
	branch := branchCheckpointFromState(branchRS, result, gateNodeID, false)
	if !parallel.abandonResume(branch) {
		return
	}
	ps := parallel.snapshot()
	if ps == nil {
		return
	}
	cp := buildCheckpointWithoutParallel(parent, ps.RouterNodeID)
	cp.Parallel = ps
	if err := e.store.SaveCheckpoint(parent.ctx, parent.runID, cp); err != nil {
		if e.logger != nil {
			e.logger.Error("failed to save abandoned branch resume %s at %q: %v", result.branchID, gateNodeID, err)
		}
		return
	}
	parallel.markWritten()
}

func (e *Engine) checkpointBranchState(parent, branchRS *runState, result *branchResult, currentNodeID string, completed bool, parallel *parallelExecutionState, completeResume bool) {
	if parallel == nil || branchRS == nil {
		return
	}
	parallel.saveMu.Lock()
	defer parallel.saveMu.Unlock()
	branch := branchCheckpointFromState(branchRS, result, currentNodeID, completed)
	var barrier chan struct{}
	var updated bool
	if completeResume {
		updated, barrier = parallel.updateResumedBranch(branch)
	} else {
		updated = parallel.updateBranch(branch)
	}
	if !updated {
		return
	}
	if !completed && !completeResume && result.err == nil {
		// A healthy restart boundary rides the coalescing saver (#561).
		// A boundary carrying a failure or a cancellation is its own
		// durability contract — the run's context may already be dying, and
		// deferring its write past the cancellation would turn the old
		// best-effort attempt into one that can never succeed.
		e.requestParallelSave(parent, parallel, result.branchID, currentNodeID)
		return
	}
	ps := parallel.snapshot()
	if ps == nil {
		return
	}
	cp := buildCheckpointWithoutParallel(parent, ps.RouterNodeID)
	cp.Parallel = ps
	if ps.PendingInteractionID != "" {
		cp.InteractionID = ps.PendingInteractionID
		cp.InteractionQuestions = deepCopyAnyMap(ps.PendingInteractionQuestions)
	}
	if err := e.store.SaveCheckpoint(parent.ctx, parent.runID, cp); err != nil {
		// The clear belongs to a write that LANDED, not to one that was
		// merely logged: hanging it off `err != nil && e.logger != nil`
		// made a nil logger read as success and drop the branch's booking.
		if e.logger != nil {
			e.logger.Error("failed to save branch checkpoint %s at %q: %v", result.branchID, currentNodeID, err)
		}
	} else {
		// This snapshot carries the run budget, so any spend booked before it
		// is now durable and persistBranchSpend has nothing left to write.
		result.spendUncheckpointed = false
		parallel.markWritten()
	}
	if barrier != nil {
		close(barrier)
	}
}

func (e *Engine) pauseBranchAtHuman(parent, branchRS *runState, branchID, nodeID string, node ir.Node, parentOutputs, parentArtifacts map[string]map[string]any, result *branchResult, parallel *parallelExecutionState, iter int, iterPath string, emitStarted bool) error {
	parallel.saveMu.Lock()
	defer parallel.saveMu.Unlock()
	branch := branchCheckpointFromState(branchRS, result, nodeID, false)
	elected, parked := parallel.beginPause(branchID, nodeID, branch)
	if !elected {
		if parked {
			e.persistParallelCheckpointLocked(parent, parallel, branchID, nodeID)
		}
		return errBranchPauseDeferred
	}
	pausePersisted := false
	defer func() {
		if !pausePersisted {
			parallel.abortPause(branchID, nodeID)
		}
	}()
	if emitStarted {
		e.emitBranchNodeStarted(parent.ctx, parent.runID, branchID, nodeID, node, iter, iterPath, result)
	}
	merged := mergeOutputs(parentOutputs, result.outputs)
	mergedArtifacts := mergeOutputs(parentArtifacts, result.artifacts)
	questions := e.buildNodeInputRS(nodeID, resolveScope{
		vars:           branchRS.vars,
		outputs:        merged,
		artifacts:      mergedArtifacts,
		rs:             branchRS,
		incomingByNode: result.selectedIncoming,
	})
	e.capturePauseBoundary(branchRS, nodeID)
	if queuedTexts := e.drainOperatorMessagesForPause(parent.ctx, parent.runID, nodeID); len(queuedTexts) > 0 {
		if questions == nil {
			questions = make(map[string]any)
		}
		questions[delegate.QueuedOperatorMessagesKey] = queuedTexts
	}
	executionCounters := branchIterationCounters(branchRS)
	scopeID := base64.RawURLEncoding.EncodeToString([]byte(branchID + ";" + branchCounterPath(executionCounters)))
	interactionID := e.interactionIDForPause(parent.runID, nodeID, executionCounters) + "_branch_" + scopeID
	parallel.setPendingInteraction(interactionID, questions)
	interaction := &store.Interaction{
		ID:          interactionID,
		RunID:       parent.runID,
		NodeID:      nodeID,
		RequestedAt: time.Now().UTC(),
		Questions:   questions,
	}
	if err := e.store.WriteInteraction(parent.ctx, interaction); err != nil {
		return fmt.Errorf("runtime: write branch interaction: %w", err)
	}
	eventData := e.pauseEventData(interactionID, questions, e.humanPauseExtra(nodeID, questions, branchRS))
	if err := e.emitBranch(parent.ctx, parent.runID, branchID, store.EventHumanInputRequested, nodeID, eventData); err != nil {
		return err
	}
	if err := e.emit(parent.ctx, parent.runID, store.EventRunPaused, nodeID, map[string]any{"branch_id": branchID}); err != nil {
		return err
	}
	ps := parallel.snapshot()
	cp := buildCheckpointWithoutParallel(parent, ps.RouterNodeID)
	cp.Parallel = ps
	cp.InteractionID = interactionID
	cp.InteractionQuestions = questions
	// Whole milliseconds, as every pause: the resume's cause reads it back.
	pausedAt := time.Now().UTC().Truncate(time.Millisecond)
	cp.PausedAt = &pausedAt
	if err := e.store.PauseRun(parent.ctx, parent.runID, cp); err != nil {
		return fmt.Errorf("runtime: pause branch: %w", err)
	}
	parallel.markWritten()
	pausePersisted = true
	return ErrRunPaused
}

// persistParallelCheckpointLocked writes the current invocation snapshot while
// the caller holds parallel.saveMu. It is used for a branch that reached a
// human gate but lost the one-interaction election: the elected sibling stays
// pending, while this branch's gate cursor must survive the next resume.
func (e *Engine) persistParallelCheckpointLocked(parent *runState, parallel *parallelExecutionState, branchID, nodeID string) {
	ps := parallel.snapshot()
	if ps == nil {
		return
	}
	cp := buildCheckpointWithoutParallel(parent, ps.RouterNodeID)
	cp.Parallel = ps
	if ps.PendingInteractionID != "" {
		cp.InteractionID = ps.PendingInteractionID
		cp.InteractionQuestions = deepCopyAnyMap(ps.PendingInteractionQuestions)
	}
	if err := e.store.SaveCheckpoint(parent.ctx, parent.runID, cp); err != nil {
		if e.logger != nil {
			e.logger.Error("failed to save deferred branch checkpoint %s at %q: %v", branchID, nodeID, err)
		}
		return
	}
	parallel.markWritten()
}

// emitBranchNodeStarted records one logical branch-node attempt. Human gates
// call it only after winning the pause election; answered resumes continue the
// original attempt and therefore skip a duplicate start.
func (e *Engine) emitBranchNodeStarted(ctx context.Context, runID, branchID, nodeID string, node ir.Node, iter int, iterPath string, result *branchResult) {
	data := map[string]any{
		"kind":      node.NodeKind().String(),
		"iteration": iter,
	}
	if iterPath != "" {
		data["iteration_path"] = iterPath
	}
	if err := e.emitBranch(ctx, runID, branchID, store.EventNodeStarted, nodeID, data); err != nil {
		e.logger.Warn("branch %s: failed to emit node_started: %v", branchID, err)
		result.eventErrors++
	}
}

func (e *Engine) emitBranchNodeFailed(ctx context.Context, runID, branchID, nodeID string, nodeErr error, result *branchResult) {
	if err := e.emitBranch(ctx, runID, branchID, store.EventNodeFinished, nodeID, map[string]any{"error": nodeErr.Error()}); err != nil {
		e.logger.Warn("branch %s: failed to emit node_finished: %v", branchID, err)
		result.eventErrors++
	}
}

// emitBranchFinishedDefer emits branch_finished (with the branch's terminal
// error / join node, if any). Always invoked via defer so the
// started/finished pair closes on every exit path — observers (e.g. the
// Prometheus parallel-branches gauge) rely on it to track in-flight
// concurrency. result is taken by pointer so the deferred read sees the
// branch's final state.
//
// When result.err carries a typed cause, the event names it so an
// observer can tell the death's family without parsing the message: the
// runtime error's Code (`code`), the LoopDeclined.Reason it carries
// (`declined` — a ceiling reason under CeilingReason, the program's
// design otherwise), and whether it wraps ErrDeliberateFailure
// (`deliberate` — the branch ended at a declared `fail` node). A dry
// run reads them to tell a dead branch from a ceiling and a declared
// refusal (dry-run #1325); other observers ignore them.
func (e *Engine) emitBranchFinishedDefer(ctx context.Context, runID, branchID, startNodeID string, result *branchResult) {
	data := map[string]any{}
	if result.err != nil {
		data["error"] = result.err.Error()
		if code := errorCode(result.err); code != "" {
			data["code"] = code
		}
		if reason := declinedReason(result.err); reason != "" {
			data["declined"] = reason
		}
		if errors.Is(result.err, ErrDeliberateFailure) {
			data["deliberate"] = true
		}
	}
	if result.joinNodeID != "" {
		data["join_node"] = result.joinNodeID
	}
	if err := e.emitBranch(ctx, runID, branchID, store.EventBranchFinished, startNodeID, data); err != nil {
		e.logger.Warn("branch %s: failed to emit branch_finished: %v", branchID, err)
		result.eventErrors++
	}
}

// errorCode is the FailureCode-equivalent an error carries: the
// RuntimeError.Code when the error is one, `BUDGET_EXCEEDED` when it
// wraps the ErrBudgetExceeded sentinel (which the trunk's storage layer
// stamps FailureBudgetExceeded on — checkPreExecBudget writes a plain
// `%w`-wrapped sentinel, not a typed RuntimeError, and the classifier
// must read it the same way). Empty when neither. Kept next to the
// message on branch_finished so a reader knows the death's family
// without parsing (PR #1491 review Rdabb2b: the branch classifier
// equals the trunk's ceilingOf).
func errorCode(err error) string {
	// The code the run records for such an end (recordedCode): an undecided
	// effect outranks a wrapper's code and a stop.
	if IsAmbiguousEffect(err) {
		return string(store.FailureAmbiguousEffect)
	}
	var rt *RuntimeError
	if errors.As(err, &rt) && rt != nil && rt.Code != "" {
		return string(rt.Code)
	}
	if errors.Is(err, ErrBudgetExceeded) {
		return string(store.FailureBudgetExceeded)
	}
	if stoppedBranch(err) {
		// A branch the fan-out's own stop ended — the budget's
		// cancelOnFirstFailure, the run cancelled, a deadline — was ended
		// by the run's circumstances, and the cancelled run's code is what
		// the storage layer stamps on such an end. A wrapper with an empty
		// code falls through to the sentinels, so a stop the typed error
		// carries still reads.
		return string(store.FailureCancelled)
	}
	return ""
}

// declinedReason is the LoopDeclined.Reason an error carries: the loop
// decline the death follows — a ceiling reason under CeilingReason, the
// program's design (`loop_cap`) otherwise. Empty when the error follows
// no decline.
func declinedReason(err error) string {
	var d *LoopDeclined
	if errors.As(err, &d) && d != nil {
		return d.Reason
	}
	return ""
}

// checkPreExecBudget emits budget_exceeded and sets result.err (returning
// true → caller returns the branch) when the run budget is soft-exceeded or
// hard-limited before executing a node. Both checks emit the event before
// failing; emission failures are best-effort (counted on result.eventErrors).
func (e *Engine) checkPreExecBudget(ctx context.Context, rs *runState, runID, branchID, currentNodeID string, result *branchResult) bool {
	if rs.budget == nil {
		return false
	}
	checks := rs.budget.Check()
	if exc := findExceeded(checks); exc != nil {
		// Branch-local predictive pricing is deliberately disabled because
		// sibling spend shares one budget. Exit grace is therefore unsafe in
		// a branch: once the trunk reaches a fan-out over cap, every branch
		// refuses its next node boundary.
		if err := e.emitBranch(ctx, runID, branchID, store.EventBudgetExceeded, currentNodeID, map[string]any{
			"dimension": exc.dimension,
			"used":      exc.used,
			"limit":     exc.limit,
		}); err != nil {
			e.logger.Warn("branch %s: failed to emit budget_exceeded: %v", branchID, err)
			result.eventErrors++
		}
		result.err = fmt.Errorf("%w: %s (%.0f/%.0f)", ErrBudgetExceeded, exc.dimension, exc.used, exc.limit)
		return true
	}
	if hl := findHardLimited(checks); hl != nil {
		if err := e.emitBranch(ctx, runID, branchID, store.EventBudgetExceeded, currentNodeID, map[string]any{
			"dimension":  hl.dimension,
			"used":       hl.used,
			"limit":      hl.limit,
			"hard_limit": true,
		}); err != nil {
			e.logger.Warn("branch %s: failed to emit budget hard limit: %v", branchID, err)
			result.eventErrors++
		}
		result.err = fmt.Errorf("%w: hard limit %s at %.0f%% (%.0f/%.0f)", ErrBudgetExceeded, hl.dimension, (hl.used/hl.limit)*100, hl.used, hl.limit)
		return true
	}
	return false
}

// executeNodeForBranch builds the node's input (parent outputs merged with
// branch-local outputs so upstream refs still resolve; the parent rs feeds
// {{loop.*}} / {{run.*}} read-only), runs the executor, records the output,
// and validates it against the declared schema. Returns the output and a done
// flag: done=true (with result.err set) when execution or validation failed.
// On an execution error it emits node_finished with the error so the event
// log stays paired.
func (e *Engine) executeNodeForBranch(ctx context.Context, rs *runState, runID, branchID, ledgerKey, currentNodeID string, node ir.Node, parentOutputs, parentArtifacts map[string]map[string]any, iter int, result *branchResult, slot *branchSlot) (map[string]any, bool) {
	merged := mergeOutputs(parentOutputs, result.outputs)
	mergedArt := mergeOutputs(parentArtifacts, result.artifacts)
	branchScope := resolveScope{
		vars:           rs.vars,
		outputs:        merged,
		runInputs:      rs.runInputs,
		artifacts:      mergedArt,
		rs:             rs,
		incomingByNode: result.selectedIncoming,
	}

	// Executor-less special nodes (compute / subbot / emit / wait) are
	// engine-special, not executor-backed — they share the SAME body helpers
	// the main loop uses (ADR-051 "unify branch/main special-node dispatch"),
	// resolved against this branch's merged scope. They carry no `needs:`
	// resource lease here (subbot acquires its own inside runSubbotNode) and
	// never shell out, so they bypass the resource-lease + executor path below;
	// the surrounding execBranch loop still emits their node_started/finished
	// pair and runs publishBranchArtifact. A wait parked here holds this
	// branch's semaphore slot only until the emitting branch fires the event
	// (or the mandatory timeout) — released on park, see launchBranches.
	if output, done, handled := e.executeSpecialNodeForBranch(ctx, rs, branchID, currentNodeID, node, branchScope, result, slot); handled {
		return output, done
	}

	if llm, ok := node.(ir.LLMNode); ok && llm.GetSession() == ir.SessionPersist {
		result.err = fmt.Errorf("node %q has session: persist inside a fan-out branch (C243)", currentNodeID)
		return nil, true
	}

	nodeInput := e.buildNodeInputRS(currentNodeID, branchScope)

	// Acquire this node's declared resources (`needs:`) before running. This
	// is the spot that bounds resource-heavy work INSIDE a fan-out: N branches
	// whose agent `needs: godot` are capped at the resource's capacity even
	// when max_parallel_branches is higher or unset. Released on return
	// (defer) so a failed branch node still frees its slot.
	releaseResources, leases, aerr := e.acquireResources(ctx, rs, ir.NodeNeeds(node))
	if aerr != nil {
		result.err = fmt.Errorf("node %q in branch %s: %w", currentNodeID, branchID, aerr)
		return nil, true
	}
	defer releaseResources()
	if len(leases) > 0 {
		nodeInput[leaseInputKey] = leases // surface leased instance ids to the branch node
	}

	// The template snapshot, against this branch's merged scope: a per-item
	// tool command or prompt resolves `{{run.*}}` and reads `{{outputs.*}}`
	// from the branch's own upstream view (the item a fan_out_each stamped
	// included), not the trunk's. The snapshot ONLY — not execContext's ctx
	// run/node identity, which keys per-run-per-node state that a replayed
	// node id would make sibling items share (see execContext).
	execCtx := e.templateContext(ctx, rs, branchScope)
	execCtx = model.WithRunnerHomeScope(execCtx, model.RunnerHomeScopeForBranch(runID, branchID))
	execCtx = model.WithLoopIteration(execCtx, iter)
	execStart := time.Now()
	output, err := e.executeCorrectionInvocation(execCtx, rs, currentNodeID, ledgerKey, node, nodeInput)
	if errors.Is(err, errCorrectionOwnershipLost) {
		result.err = err
		return nil, true
	}
	stampNodeDuration(output, execStart)
	if err != nil {
		// The branch classifies a cut from what IT knows, as the trunk does
		// at its node boundary: a node that returns once the branch's context
		// has ended was stopped — a sibling's failure retired it, the run was
		// cancelled — whatever the executor's words for it. A sandboxed
		// crossing says "signal: killed" or "closed pipe" and never
		// context.Canceled, so read from its chain alone a stopped sibling
		// was a failure of its own, erasing the typed code the run should
		// carry (#2456). The executor's words stay as the detail; an
		// undecided effect keeps its own classification.
		if ctxErr := ctx.Err(); ctxErr != nil && !IsAmbiguousEffect(err) {
			err = fmt.Errorf("%w (%v)", e.wrapContextErr(ctxErr), err)
		}
		result.err = fmt.Errorf("node %q in branch %s: %w", currentNodeID, branchID, err)
		// The delegate stamps what the attempt burned on the result it
		// returns beside the error, and this is the last frame that can see
		// it: the branch ends here (nothing retries it in place) and the
		// trunk aggregates the failure without the output. Booked under the
		// SAME ledger key the branch's successes use, so a fan-out's spend
		// stays one monotonic entry.
		e.recordFailedBranchSpend(ctx, rs, runID, branchID, ledgerKey, currentNodeID, output, &result.costUSD, result)
		if emitErr := e.emitBranch(ctx, runID, branchID, store.EventNodeFinished, currentNodeID, map[string]any{
			"error": err.Error(),
		}); emitErr != nil {
			e.logger.Warn("branch %s: failed to emit node_finished: %v", branchID, emitErr)
			result.eventErrors++
		}
		return nil, true
	}

	// Nested llm routers skip execLLMRouter (trunk only) and hit the
	// executor directly. Overlay the selection onto the payload the
	// router received so {{input.x}} on outgoing edges matches the
	// trunk contract.
	if rn, ok := node.(*ir.RouterNode); ok && rn.RouterMode == ir.RouterLLM {
		output = mergeRouterPassThrough(nodeInput, output)
	}

	validatedOutput, validationErr := e.correctAndValidateNodeOutputInScope(execCtx, rs, currentNodeID, ledgerKey, node, output)
	output = validatedOutput
	if validationErr != nil {
		// Charge both the original call and any correction call before the
		// branch exits. Invalid output is deliberately not published.
		if e.recordBranchUsage(ctx, rs, runID, branchID, ledgerKey, currentNodeID, output, &result.costUSD, result) {
			return output, true
		}
		result.err = fmt.Errorf("node %q in branch %s: %w", currentNodeID, branchID, validationErr)
		return output, true
	}
	result.outputs[currentNodeID] = output
	return output, false
}

// recordBranchUsage records a node's token/cost usage against the per-branch
// daily-cap ledger and the run budget, emits budget warnings, and fails the
// branch (returning true with result.err set) when a budget dimension is
// exceeded. The daily-cap key is "<runID>#<branchID>#<loop-path>" so concurrent
// branches accumulate independently and a fan-out inside a loop sums
// across iterations; the per-run budget pause decision stays on the
// trunk's pre-exec path, branches only contribute spend.
func (e *Engine) recordBranchUsage(ctx context.Context, rs *runState, runID, branchID, ledgerKey, currentNodeID string, output map[string]any, branchCostUSD *float64, result *branchResult) bool {
	exc := e.recordBranchSpend(ctx, rs, runID, branchID, ledgerKey, currentNodeID, output, branchCostUSD, result)
	if exc != nil {
		if err := e.emitBranch(ctx, runID, branchID, store.EventBudgetExceeded, currentNodeID, map[string]any{
			"dimension": exc.dimension,
			"used":      exc.used,
			"limit":     exc.limit,
		}); err != nil {
			e.logger.Warn("branch %s: failed to emit budget_exceeded: %v", branchID, err)
			result.eventErrors++
		}
		result.err = fmt.Errorf("%w: %s (%.0f/%.0f)", ErrBudgetExceeded, exc.dimension, exc.used, exc.limit)
		return true
	}
	return false
}

// recordBranchSpend is the RECORDING half of recordBranchUsage — the ledger
// entry under the branch key, the shared run budget, the warnings — returning
// the exceeded axis (nil when none) instead of acting on it. Split out so a
// booking that must not speak for the run can reuse every line of it:
// recordBranchUsage is this plus the verdict, recordFailedBranchSpend is this
// alone.
func (e *Engine) recordBranchSpend(ctx context.Context, rs *runState, runID, branchID, ledgerKey, currentNodeID string, output map[string]any, branchCostUSD *float64, result *branchResult) *budgetCheckResult {
	if accountedInvocation(rs, currentNodeID) {
		result.spendUncheckpointed = true
		return findExceeded(rs.budget.Check())
	}
	spend := extractSpend(output)
	costUSD := spend.costUSD

	if rs.correctionAccounts != nil {
		if err := rs.correctionAccounts.book(ledgerKey, store.OutputCorrectionUsage{Tokens: spend.tokens, CostUSD: spend.costUSD, UnreportedCalls: spend.unreportedCalls}, true); err != nil {
			result.err = err
			return nil
		}
		if err := rs.correctionAccounts.flushDaily(ctx, e.dailyCap); err != nil {
			result.err = err
			return nil
		}
		result.spendUncheckpointed = true
	} else if e.dailyCap != nil && costUSD > 0 {
		*branchCostUSD += costUSD
		// The branch's DURABLE cost cursor just moved — the figure a resume
		// re-seeds from, and the one the ledger's monotonic-max entry is
		// now at. Arm the flush for it as well as for the run budget below:
		// a workflow with no `budget:` block still has this axis, and it is
		// the axis a stale checkpoint silently discards spend against.
		result.spendUncheckpointed = true
		if _, err := e.dailyCap.Record(ctx, ledgerKey, *branchCostUSD); err != nil {
			e.logger.Warn("branch %s: daily spend cap record failed: %v", branchID, err)
		}
	}

	if rs.budget == nil {
		return nil
	}
	var checks []budgetCheckResult
	if rs.correctionAccounts != nil {
		checks = rs.budget.Check()
	} else {
		checks = rs.budget.RecordUsage(spend)
	}
	if !spend.empty() {
		// The run budget just moved in memory. Every exit of this branch that
		// writes no checkpoint would leave it there: a failed node, a fail
		// node, an edge that cannot resolve, an exceeded budget. The flag is
		// cleared by the next snapshot that carries the budget, and flushed by
		// persistBranchSpend on the way out.
		result.spendUncheckpointed = true
	}

	for _, w := range findWarnings(checks) {
		if err := e.emitBranch(ctx, runID, branchID, store.EventBudgetWarning, currentNodeID, budgetWarningData(w)); err != nil {
			e.logger.Warn("branch %s: failed to emit budget_warning: %v", branchID, err)
			result.eventErrors++
		}
	}
	return findExceeded(checks)
}

// recordFailedBranchSpend books what a branch node burned before it failed —
// the trunk's recordFailedNodeSpend, in branch coordinates (the branch's own
// daily-cap ledger key and event stream).
//
// A fan-out branch never reaches execLoopRunNode, so the trunk's booking
// cannot cover it, and a failing branch node is terminal for its branch: no
// retry continues its session, and the trunk's aggregation fails the run
// without ever seeing the output. Whatever it burned is therefore final here
// or lost — and a fan-out branch is where the most expensive agent work in a
// run tends to happen.
//
// Accounting only, never a verdict: the exceeded axis is DISCARDED rather
// than turned into result.err, because the branch already has its own cause
// and a budget error would replace it with a generic one. On a context
// detached from the branch's, so a teardown mid-branch cannot refuse the
// ledger write it is the last chance to make.
func (e *Engine) recordFailedBranchSpend(ctx context.Context, rs *runState, runID, branchID, ledgerKey, currentNodeID string, output map[string]any, branchCostUSD *float64, result *branchResult) {
	if accountedInvocation(rs, currentNodeID) {
		result.spendUncheckpointed = true
		return
	}
	spend := extractSpend(output)
	if spend.empty() {
		return
	}
	bookCtx, cancel := detachedBookingCtx(ctx)
	defer cancel()
	if spend.onlyUnreported() {
		// Noted, not booked — recordFailedNodeSpend says why. The count
		// still moved the run budget in memory, so the flush is armed.
		if rs.budget == nil {
			return
		}
		result.spendUncheckpointed = true
		for _, w := range rs.budget.noteUnreported(spend.unreportedCalls) {
			if err := e.emitBranch(bookCtx, runID, branchID, store.EventBudgetWarning, currentNodeID, budgetWarningData(w)); err != nil {
				e.logger.Warn("branch %s: failed to emit budget_warning: %v", branchID, err)
				result.eventErrors++
			}
		}
		return
	}
	// The flush is armed by whichever DURABLE axis the booking moved — the
	// shared run budget or the branch's own cost cursor, both inside
	// recordBranchSpend. Arming it here as well would order a full
	// SaveCheckpoint for a failure map that carried nothing either axis
	// could take: a node whose only spend is unpriceable, on a workflow
	// with no `budget:` block.
	_ = e.recordBranchSpend(bookCtx, rs, runID, branchID, ledgerKey, currentNodeID, output, branchCostUSD, result)
}

// persistBranchSpend makes a failing branch's booking durable. The booking
// itself only reaches the shared budget in MEMORY, and this branch writes no
// checkpoint of its own: execBranch returns as soon as the node fails. Whether
// the spend survives would otherwise depend on a sibling happening to
// checkpoint afterwards — so the same run loses a whole failed session's spend
// or keeps it, by scheduling. A resume reads its budget carry from the last
// checkpoint, and is handed back an allowance the run has already burned.
//
// Cursors are deliberately untouched: this is an accounting write. It
// snapshots the parallel state as it stands, so a restart still finds every
// branch exactly where its own boundary left it, and the failed node's restart
// position stays the retry logic's to decide.
func (e *Engine) persistBranchSpend(parent *runState, parallel *parallelExecutionState, result *branchResult) {
	if parent == nil || parallel == nil || result == nil || !result.spendUncheckpointed {
		return
	}
	result.spendUncheckpointed = false
	parallel.saveMu.Lock()
	defer parallel.saveMu.Unlock()
	if parallel.isRetired() {
		return
	}
	// The one cursor an accounting write DOES owe: the branch's cumulative
	// cost is what the daily-cap ledger was told, and a resume re-seeds the
	// branch from this field. Left stale, the resumed branch starts below a
	// monotonic-max ledger entry the failed attempt already raised, and its
	// next contributions are dropped one after another until they overtake
	// it — several calls, not one. Only this field is touched; everything
	// else stays where its own boundary left it.
	parallel.raiseBranchCostUSD(result.branchID, result.costUSD)
	ps := parallel.snapshot()
	if ps == nil {
		return
	}
	cp := buildCheckpointWithoutParallel(parent, ps.RouterNodeID)
	cp.Parallel = ps
	if ps.PendingInteractionID != "" {
		// A sibling parked on a human gate owns this run's pause pointer, and
		// resume reads it from cp.InteractionID. An accounting write that
		// omitted it would answer "no interaction pending" for a run that has
		// one — checkpointBranchState carries it for the same reason.
		cp.InteractionID = ps.PendingInteractionID
		cp.InteractionQuestions = deepCopyAnyMap(ps.PendingInteractionQuestions)
	}
	// Detached for the reason the booking was: the branch's context is the
	// one that just died, and this is the last frame that can write.
	writeCtx, cancel := detachedBookingCtx(parent.ctx)
	defer cancel()
	// No `&& e.logger != nil`: the logger is nil-receiver-safe, and folding
	// the two into one condition is exactly what turned the sibling write in
	// checkpointBranchState into a durability bug. Nothing is steered on the
	// error here — this is already the last chance to write — but the idiom
	// should not be left around to be copied back.
	if err := e.store.SaveCheckpoint(writeCtx, parent.runID, cp); err != nil {
		e.logger.Error("failed to persist branch %s spend: %v", result.branchID, err)
		return
	}
	parallel.markWritten()
}

// publishBranchArtifact persists the node's output as a versioned artifact
// when the node declares publish, bumps the in-memory version, registers it
// under the publish name, and emits artifact_written. A write-store failure
// aborts the branch (returns true); an event-emit failure is best-effort. The
// persisted artifact records the OLD version while the in-memory map advances
// to the next.
func (e *Engine) publishBranchArtifact(ctx context.Context, runID, branchID, currentNodeID string, node ir.Node, output map[string]any, result *branchResult, branchRS *runState, parallel *parallelExecutionState) bool {
	pub := nodePublish(node)
	if pub == "" {
		return false
	}
	version := result.artifactVersions[currentNodeID]
	if parallel != nil {
		executionKey := branchID + "/" + currentNodeID + "/" + branchCounterPath(branchIterationCounters(branchRS))
		version = parallel.artifactVersion(currentNodeID, executionKey, version)
	}
	artifact := &store.Artifact{
		RunID:    runID,
		NodeID:   currentNodeID,
		Version:  version,
		Data:     output,
		Contract: e.artifactContractFor(currentNodeID, node, version, branchRS),
	}
	if err := e.store.WriteArtifact(ctx, artifact); err != nil {
		result.err = fmt.Errorf("node %q in branch %s: write artifact: %w", currentNodeID, branchID, err)
		return true
	}
	result.artifactVersions[currentNodeID] = version + 1
	result.artifacts[pub] = output
	result.artifactOwners[pub] = currentNodeID
	branchRS.artifacts[pub] = output
	branchRS.artifactOwners[pub] = currentNodeID
	revision := store.ArtifactRevisionRef{NodeID: currentNodeID, Version: version, ContractLogicalRef: pub}
	result.artifactRevisions[pub] = revision
	branchRS.artifactRevisions[pub] = revision
	if err := e.emitBranch(ctx, runID, branchID, store.EventArtifactWritten, currentNodeID, map[string]any{
		"publish": pub,
		"version": version,
	}); err != nil {
		e.logger.Warn("branch %s: failed to emit artifact_written: %v", branchID, err)
		result.eventErrors++
	}
	return false
}

// selectEdgeBranch is the branch-local twin of selectEdgeRS. It applies the
// same bounded loop/foreach bookkeeping to a private runState and emits the
// selection with the branch identity.
func (e *Engine) selectEdgeBranch(ctx context.Context, runID, branchID, fromNodeID string, output map[string]any, result *branchResult, rs *runState) (*ir.Edge, error) {
	selected, capErr := e.evaluateEdgesWithLoopsRS(fromNodeID, fmt.Sprintf("branch %s", branchID), output, rs)
	if capErr != nil {
		return nil, capErr
	}
	if selected == nil {
		// Typed as the trunk's is: a plain error would launder the dead
		// end into the EXECUTION_FAILED catch-all on the run.
		return nil, &RuntimeError{
			Code:    ErrCodeNoOutgoingEdge,
			Message: fmt.Sprintf("no outgoing edge from node %q in branch %s", fromNodeID, branchID),
			NodeID:  fromNodeID,
			Hint:    "ensure the node's output matches at least one edge condition, or add an unconditional fallback edge",
		}
	}

	if selected.LoopName == "" {
		for loopName, loop := range e.workflow.Loops {
			if loop == nil || len(loop.Body) == 0 || loop.Body[selected.From] || !loop.Body[selected.To] {
				continue
			}
			// Price on any entry into the body from outside (see the
			// engine's edge path); reset the counter on the loop's entries.
			// Never while the loop is iterating, unless at one of its entries:
			// a body computed over non-loop edges can leave a node of the
			// cycle outside it, and the edge from that node back into the
			// body fires every iteration — re-basing there would price the
			// iteration at its tail alone and never decline the back-edge.
			if rs.loopCounters[loopName] > 0 && !loop.Entries[selected.To] {
				continue
			}
			e.markLoopBudget(rs, loopName)
			if !loop.Entries[selected.To] {
				continue
			}
			if prior := rs.loopCounters[loopName]; prior > 0 {
				rs.loopCounters[loopName] = 0
				delete(rs.loopPreviousOutput, loopName)
				delete(rs.loopCurrentOutput, loopName)
				delete(rs.loopProgressSig, loopName)
				delete(rs.loopStaleness, loopName)
			}
		}
	}
	if selected.ForeachName != "" {
		key := foreachCounterKey(selected.ForeachName)
		rs.loopCounters[key]++
	}
	if selected.LoopName != "" {
		rs.loopCounters[selected.LoopName]++
		e.markLoopBudget(rs, selected.LoopName)
		if staged, ok := rs.loopCurrentOutput[selected.LoopName]; ok {
			rs.loopPreviousOutput[selected.LoopName] = staged
		}
		snap := make(map[string]any, len(output))
		for k, v := range output {
			snap[k] = deepCopyValue(v)
		}
		rs.loopCurrentOutput[selected.LoopName] = snap
	}

	data := map[string]any{
		"from": selected.From,
		"to":   selected.To,
	}
	if selected.Condition != "" {
		data["condition"] = selected.Condition
		data["negated"] = selected.Negated
	}
	if selected.ExpressionSrc != "" {
		data["expression"] = selected.ExpressionSrc
	}
	if selected.LoopName != "" {
		data["loop"] = selected.LoopName
		data["iteration"] = rs.loopCounters[selected.LoopName]
	}
	if err := e.emitBranch(ctx, runID, branchID, store.EventEdgeSelected, "", data); err != nil {
		e.logger.Warn("branch %s: failed to emit edge_selected: %v", branchID, err)
	}

	if result != nil {
		recordIncoming(result.selectedIncoming, selected, true)
	}
	return selected, nil
}

// ---------------------------------------------------------------------------
// Convergence / Join
// ---------------------------------------------------------------------------
