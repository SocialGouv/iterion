// Package store implements the file-backed persistence layer for iterion runs.
// It manages the lifecycle of runs, their events, artifacts, and human
// interactions using a local filesystem layout:
//
//	runs/<run_id>/run.json
//	runs/<run_id>/events.jsonl
//	runs/<run_id>/artifacts/<node>/<version>.json
//	runs/<run_id>/interactions/<interaction_id>.json
package store

import "time"

// ---------------------------------------------------------------------------
// Event — timestamped fact emitted by the runtime
// ---------------------------------------------------------------------------

// EventType enumerates the minimum events to persist per the V4 plan.
type EventType string

const (
	// EventSubbotAttached preserves an attempt's reused child after the
	// operational reattachment pointer is cleared. Data: {child_run_id}.
	EventSubbotAttached EventType = "subbot_attached"
	EventRunStarted     EventType = "run_started"
	EventBranchStarted  EventType = "branch_started"
	EventBranchFinished EventType = "branch_finished"
	// EventBranchAbandoned marks a fan-out branch still running when the
	// collector stopped waiting for it (cancelled fan-out + grace period
	// elapsed — a branch wedged in executor.Execute ignoring ctx). The
	// branch has no branch_finished; consumers use this to close the
	// in-flight gauge and surface the potential resource leak.
	// Data: {router, mode, grace_period, reason}
	EventBranchAbandoned    EventType = "branch_abandoned"
	EventNodeStarted        EventType = "node_started"
	EventLLMRequest         EventType = "llm_request"
	EventLLMPrompt          EventType = "llm_prompt"
	EventLLMRetry           EventType = "llm_retry"
	EventNodeRecovery       EventType = "node_recovery"
	EventNodeVerifiedAction EventType = "node_verified_action" // data: {rung, postcondition_met, policy}
	EventLLMStepFinished    EventType = "llm_step_finished"
	// EventAssistantText carries an agent's mid-turn narration (the
	// assistant's prose between tool calls) so conversation views can
	// render the agent "talking" while it works, on both backends
	// (claude_code streams no llm_step_finished). Structured-payload
	// text (the node's JSON answer) is filtered at the emitter.
	// Data: {text, iteration}
	EventAssistantText   EventType = "assistant_text"
	EventLLMCompacted    EventType = "llm_compacted"
	EventToolStarted     EventType = "tool_started"
	EventToolCalled      EventType = "tool_called"
	EventToolError       EventType = "tool_error"
	EventArtifactWritten EventType = "artifact_written"
	// EventArtifactContractViolation records mismatches observed under the
	// report-only rollout policy. Execution continues, but the pilot remains
	// distinguishable from a successful contract validation.
	// Data: {policy, violations}
	EventArtifactContractViolation EventType = "artifact_contract_violation"
	// EventPlanWritten marks a new persisted plan snapshot (an agent's
	// TodoWrite/todo_write living TODO list, captured to runs/<id>/plans/).
	// Best-effort + additive; the studio Plans panel refreshes on it.
	// Data: {seq, node_id, iteration, count}
	EventPlanWritten          EventType = "plan_written"
	EventHumanInputRequested  EventType = "human_input_requested"
	EventRunPaused            EventType = "run_paused"
	EventHumanAnswersRecorded EventType = "human_answers_recorded"
	// EventInteractionAnswered fires when a pending ASYNC interaction
	// (ADR-081, Interaction.Kind == "async") receives its answer — while
	// the run keeps executing. Distinct from human_answers_recorded, which
	// marks the answers of a blocking pause at resume time. Data:
	//   - interaction_id, node_id (the asking node), async: true
	EventInteractionAnswered EventType = "interaction_answered"

	// asyncEventDataKey marks a human_input_requested event as a
	// NON-BLOCKING async question (ADR-081) — see IsAsyncHumanInput.
	asyncEventDataKey           = "async"
	EventRunResumed   EventType = "run_resumed"
	// EventRunWarmHeld marks a run paused at a human gate that its runner
	// keeps warm (ADR-183): sandbox and slot up, so an answer continues it in
	// place. Data:
	//   - until: RFC3339 end of the window, when the run is parked
	//   - node_id, interaction_id: the pause it waits on
	//   - pool: the runner pool whose capacity it takes ("" = default)
	EventRunWarmHeld EventType = "run_warm_held"
	// EventRunWarmReleased ends a warm hold. Data:
	//   - outcome: continued (the answer resumed it in place) | expired |
	//     evicted (a launch waited for capacity) | drained (its runner
	//     stopped) | superseded (the run moved: a cold resume, a rewind) |
	//     cancelled | refused (the continuation was refused before any
	//     write)
	//   - held_ms: how long it was held
	// Every outcome but continued parks the run as a pause did before
	// ADR-183: scratch banked, sandbox and slot freed; the answer then
	// resumes it cold.
	EventRunWarmReleased EventType = "run_warm_released"
	// EventRunResumeOverride is the audit marker for an explicit --force
	// resume that accepted changed workflow or shared-bundle identity.
	// Data: workflow_changed, bundle_changed, previous/current hashes.
	EventRunResumeOverride EventType = "run_resume_override"
	// EventRunSteered marks a live-steering intervention on a RUNNING
	// run (bump_loop / raise_budget), emitted by the engine goroutine
	// atomically with the in-memory mutation so the timeline and any
	// reconnecting WS subscriber see exactly what was applied. Data:
	//   - command: "bump_loop" | "raise_budget"
	//   - target: loop name (bump_loop) or "" (raise_budget)
	//   - delta: extra iterations granted (bump_loop)
	//   - applied / effective: post-apply values (per-command shape)
	//   - operator: issuing principal when known ("" for local CLI)
	EventRunSteered EventType = "run_steered"
	// EventRunHealth is the PERSISTED twin of the ephemeral alert-broker
	// event: stall / stall_recovered / budget / failure alerts appended
	// to events.jsonl so the timeline and a reconnecting WS subscriber
	// keep the episode. The alert Manager ignores this type on Observe
	// by construction (no detection feedback loop). Data:
	//   - kind: alert kind ("stall" | "stall_recovered" | …)
	//   - reason / axis / budget_pct: mirror the alert fields
	EventRunHealth EventType = "run_health"
	// EventRunAutoResumed marks a bounded run-level auto-resume (the
	// `--auto-resume N` / ITERION_AUTO_RESUME loop). Distinct from
	// EventRunResumed (operator-initiated) so the timeline shows the
	// automation. Data:
	//   - attempt: 1-based auto-resume attempt
	//   - max: the configured N
	//   - code: the RuntimeError code that triggered it (EXECUTION_FAILED,
	//     BUDGET_EXCEEDED, TIMEOUT, RATE_LIMITED, NETWORK_TRANSIENT, …)
	//   - delay_ms: backoff waited before this attempt
	//   - reason: "auto"
	EventRunAutoResumed EventType = "run_auto_resumed"
	// EventRunRetryScheduled marks a durable retry armed for a run that
	// failed on an exhausted provider quota window. It is the "we are
	// waiting, not dead" marker: without it a failed_resumable row that
	// will resume in 33h is indistinguishable from one that never will.
	// The resume itself emits EventRunAutoResumed, so the pair reads the
	// same on the timeline as the CLI's in-process auto-resume loop. Data:
	//   - code: the RuntimeError code that armed it (USAGE_LIMIT_BLOCKED)
	//   - reason: the failure class ("usage_window")
	//   - retry_after: RFC3339 instant the retry becomes eligible
	//   - attempt / max_attempts: position in the run's attempt budget
	//   - reset_source: how the instant was derived ("typed_error",
	//     "runtime_code+parsed_text", "…+blind_wait") — the degraded
	//     paths must be visible, not silent
	EventRunRetryScheduled EventType = "run_retry_scheduled"
	// EventRunRetrySkipped marks a failure the platform deliberately did
	// NOT bring back. It is the counterpart of run_retry_scheduled: without
	// it, a failed_resumable row whose redelivery was dropped on purpose
	// reads exactly like one whose next attempt is still in flight, and the
	// operator waits for a pod that will never come. Data:
	//   - reason: why no attempt follows ("deterministic" — re-executing
	//     would run the same step against the same inputs)
	//   - code: the failure code that decided it (EXPRESSION_FAILED,
	//     SCHEMA_VALIDATION, AUTH_FAILED, …)
	//   - error: the engine's own words, so the offending step is named
	//   - hint: what to do about it — the failure's own remedy when it names
	//     one (runtime.RemedyOf), never --force for a scratch that did not
	//     travel
	//   - also_needs_force: the resume needs --force besides
	//   - status: the status a resume refused before its claim is back to
	EventRunRetrySkipped EventType = "run_retry_skipped"
	// EventUsageCap marks the provider's subscription telemetry crossing a
	// cap the OPERATOR set, below the provider's own wall (see
	// pkg/usagecap). It is the difference between "the provider refused
	// us" and "we stopped ourselves", which nothing else on the timeline
	// can tell apart — both end the run the same way. Data:
	//   - window: the provider's window name (five_hour, seven_day, …)
	//   - family: the cap that governs it ("5h" | "week")
	//   - percent / cap: observed utilization vs the configured ceiling
	//   - mode: "soft" (nothing new starts) or "hard" (this run stops)
	//   - stopped: whether THIS run was ended by the cap
	//   - resets_at: RFC3339 instant the window reopens, when known
	EventUsageCap EventType = "usage_cap"
	// EventRunWorkspaceReset marks a repo-backed run RE-EXECUTING from a
	// FRESH clone. The runner deletes the per-run repo dir when a run
	// returns and re-clones on every claim, so a second attempt never
	// inherits the first one's working tree: whatever an earlier node edited
	// but did not commit is gone. The checkpoint restores node OUTPUTS, so a
	// downstream node still reads "the alignment was applied" while the
	// files that carried it no longer exist — a divergence that is otherwise
	// completely silent.
	//
	// Keyed on the checkpoint existing, not on the delivery carrying a resume
	// spec: a redelivery of a run still marked `running` (a pod that died
	// inside the orphan sweeper's window) re-clones the same way and would
	// otherwise discard the work unannounced. Emitted once per claim, so N
	// markers mean N delivery attempts — matching EventRunResumed, which the
	// engine also emits per attempt. Data:
	//   - reason: which fact made this a re-execution — "resume" (an explicit
	//     resume publish) or "redelivery" (a checkpoint with no resume spec)
	//   - repo_url / repo_sha: what the clone was re-anchored on
	EventRunWorkspaceReset EventType = "run_workspace_reset"
	// EventRunWorkspaceBankRestored marks a re-executing repo-backed run being
	// put back on the commits its earlier attempt banked (the storage branch
	// on the run doc) or parked (a run_bank_attempt ref), instead of starting
	// on a bare clone of the target branch. Emitted right after the
	// run_workspace_reset marker of the same claim; absent when the run had
	// nothing banked. The restore checks out the chain's own base first and
	// fast-forwards to its head, so the clone's reflog still names that base
	// as the run's starting point. Data:
	//   - restored: whether the tree now sits on the chain (false = refused,
	//     fresh clone kept)
	//   - source: "bank" (FinalBranch/FinalCommit) or "parked" (attempt ref)
	//   - ref / head: the branch restored and the sha it was recorded at
	//   - base / from / base_moved: the chain's base, the fresh clone's HEAD,
	//     and whether the target branch moved under the run meanwhile
	//   - reason / error: why a restore was refused (ref_moved when the
	//     branch advanced past the recorded head, unrelated_history,
	//     fetch_failed, …) — the failure shape, with restored=false
	EventRunWorkspaceBankRestored EventType = "run_workspace_bank_restored"
	// EventRunRedeliveryDeferred marks a delivery the runner handed back
	// to the queue with a DELAY instead of at once — a sandbox setup
	// phase that timed out is re-offered to a fresh pod minutes later so
	// the infrastructure can clear the stall. Between two attempts the run
	// sits failed_resumable with nothing else on its timeline; this event
	// says why and for how long. Data:
	//   - reason: the runner's outcome label ("sandbox_setup_timeout")
	//   - delay_seconds: how long JetStream holds the message
	//   - delivery / max_deliver: this attempt's rank in the redelivery
	//     budget (the DLQ park follows the last one)
	//   - error: the engine's error text
	EventRunRedeliveryDeferred EventType = "run_redelivery_deferred"
	// EventRunDeliveryExhausted records a queue delivery that could not acquire
	// ownership before exhausting its attempts. It does NOT end the run: no
	// writer may change a run's outcome or continuation without holding its
	// lock, and this delivery never got one. Data:
	//   - reason: the reason archived on the DLQ entry, naming which of the
	//     two lock-failure classes this was — ownership CONFIRMED held by a
	//     sibling, or a lock error that leaves ownership unconfirmed
	//   - delivered: this attempt's rank in the redelivery budget (the last)
	//   - parked: whether the DLQ publish was ACKNOWLEDGED. false means the
	//     archive could not be confirmed, NOT that no copy exists —
	//     PublishDLQ waits for a PubAck, so a lost ack hides a copy that
	//     landed. Triage reads the DLQ, it does not infer absence from here
	//   - error: why the archive was not confirmed (absent when parked)
	EventRunDeliveryExhausted EventType = "run_delivery_exhausted"
	// EventRunBankRetry records a failed terminal push before a bounded retry.
	// Data names the attempted head/branch, attempt/max_attempts, delay_ms,
	// error, failure_kind and (for a process exit) exit_code.
	EventRunBankRetry EventType = "run_bank_retry"
	// EventRunBankFailed records exhausted terminal banking with no earlier
	// banked pair to retain. It does not change the workflow's outcome.
	// recorded says whether the run document saved the same failure; the
	// timeline still carries it when that write fails.
	EventRunBankFailed EventType = "run_bank_failed"
	// EventRunBankRefused marks THIS attempt's head being dropped by the
	// runner's death bank while an EARLIER attempt of the same run keeps
	// the storage branch — because that attempt banked a strictly richer
	// chain, because this attempt's workspace failed the integrity
	// check, or because this attempt's push failed.
	//
	// It exists because the refusal is otherwise invisible outside the pod
	// log: FinalBranch/FinalCommit keep naming a valid, forge-backed,
	// mergeable pair — just a DIFFERENT attempt's — so the operator sees a
	// head their run's own artifacts and gate never cite, and `runs merge`
	// merges that other attempt's tree. FinalBranchError cannot carry it:
	// that field's documented meaning is "FinalCommit has no persistent
	// branch guarding it", which is exactly not the case here. Data:
	//   - branch: the storage branch that was left alone
	//   - kept_head: the head that branch stays on
	//   - kept_commits / dropped_head / dropped_commits: the two chains'
	//     exclusive counts and this attempt's head — the chain-comparison
	//     refusal only
	//   - cause: why this attempt's workspace was refused — the
	//     integrity-check refusal only
	//   - reason ("push_failed") / error: the forge refused this
	//     attempt's push — the push-failure refusal only
	//   - reason ("doc_load_failed" / "doc_save_failed" /
	//     "cancelled_while_banking") + head/branch/error/push_error: the
	//     bank's doc I/O died or was refused AFTER the side effect — the
	//     branch may sit on the forge with the doc naming nothing, or an
	//     integrity refusal may have lost its FinalBranchError write; the
	//     event is then the only durable carrier of what happened. On
	//     these shapes head sits on the forge ONLY when push_error is
	//     absent — a present push_error is the explicit marker that the
	//     push was not confirmed (a deadline can kill the client after
	//     the server applied the update, so "unconfirmed", not "never
	//     arrived"). Two producers share the doc_*_failed reasons:
	//     pushBank's post-push exits carry head/branch (a possibly
	//     orphaned branch), recordBankFailure's pre-push ones carry
	//     cause and no head (an integrity refusal that lost its
	//     FinalBranchError write) — head-vs-cause is the discriminant
	EventRunBankRefused EventType = "run_bank_refused"
	// EventRunFallbackRefused records a stage of the OPERATOR's launch-time
	// fallback chain that the safety screen declined to materialise onto a
	// node. The screen itself is right — an empty tools: list crossing to a
	// CLI backend, a codex route under an active sandbox, a stage naming a
	// backend with no model — but its verdict used to reach the runner log
	// and nothing else, so the operator who asked for the route learned
	// nothing: the run proceeded on the primary and died of exactly the
	// failure the route existed to survive. A refusal the decider cannot
	// read is a silent fallback, which this engine does not do anywhere
	// else. Data:
	//   - node: the agent node the stage was refused on
	//   - stage: the stage's 1-based position in the operator's chain
	//   - reason: the screen's own sentence, verbatim and actionable
	EventRunFallbackRefused EventType = "run_fallback_refused"
	// EventRunBankSuperseded marks a finished outcome force-taking the
	// storage branch from an earlier dead attempt whose banked chain the
	// finished chain does NOT contain. The takeover itself is correct —
	// the storage branch must point at the finished product — but the
	// dropped chain may be the only forge-side copy of that attempt's
	// work, so the bank archives it first and this event says where (or
	// why it could not). Emitted only on divergence: a banked head the
	// finished chain contains is not a loss and stays silent. Data:
	//   - branch: the storage branch the finished head took over
	//   - superseded_head / new_head: the dropped and the winning heads
	//   - archived_ref: the iterion/run-<id>-attempt-<sha12> ref now
	//     holding the dropped chain — the success shape
	//   - archive_error: why the chain could not be archived (it stays
	//     recoverable from the run's git-meta snapshot) — the failure
	//     shape; exactly one of the two is present
	EventRunBankSuperseded EventType = "run_bank_superseded"
	// EventRunBankAttempt marks an attempt's work being parked on its own
	// uniquely-named ref (iterion/run-<id>-parked-<sha12> — a distinct
	// infix from the supersede archives' -attempt-, so a pruning policy
	// can tell a dead attempt's archive from a live run's parked work by
	// name alone) because the
	// STORAGE branch must not be touched: an interrupted delivery (the
	// lease may already belong to another pod — a ref named after this
	// chain's own head cannot contest anything), a paused run (recording
	// FinalBranch would make a half-done run merge-eligible), or a
	// bankable death whose run ctx was cancelled for lease loss. The run
	// doc is deliberately left alone — no FinalBranch/FinalCommit/
	// FinalBranchError — so this event is the ONLY durable record that
	// the ref exists (or why it could not be pushed). Data:
	//   - ref / head: the parked ref and the commit it holds — the
	//     success shape (head also rides the doc-cancelled skip, naming
	//     the commit that was NOT parked)
	//   - cause: which outcome parked it (interrupted, paused,
	//     paused_operator, or the lease-loss death)
	//   - error: why the head could not be resolved or pushed (the work
	//     stays recoverable from the git-meta snapshot) — the failure
	//     shape; exactly one of ref/error is present
	EventRunBankAttempt EventType = "run_bank_attempt"
	// EventRunWorkspaceCheckpoint marks the runner preserving a
	// COPY-BASED sandbox's work outside the pod, mid-run, on
	// iterion/run-<id>-checkpoint. On such a driver nothing a run
	// produces leaves the pod before teardown, so a hard pod death takes
	// everything — measured: eight hours and 655 tool calls lost with an
	// export that could no longer read the pod. The checkpoint is not a
	// bank: the run doc is untouched (no FinalBranch — a half-done run
	// must not read as merge-eligible), the commit is authored by
	// iterion rather than by the run, and this event is the only durable
	// record of the successful push. Run inspection projects the latest
	// success as workspace_checkpoint, separately from final-bank fields.
	// Data:
	//   - ref / commit: the checkpoint ref and what it holds — the
	//     success shape
	//   - ref / error: why the push failed and the work is still only
	//     inside the pod — the failure shape
	EventRunWorkspaceCheckpoint EventType = "run_workspace_checkpoint"
	// EventRunRewound marks an in-place rewind: the operator re-anchored
	// THIS run's checkpoint on an already-executed node and invalidated
	// the outputs downstream of it, so the next resume re-executes from
	// there (see runview.Service.Rewind). Distinct from a fork, which
	// mints a NEW run id and leaves this one untouched.
	//
	// The event is the audit trail: events.jsonl stays append-only, so
	// the superseded node_started / node_finished records of the dropped
	// nodes remain in the timeline with this marker explaining why they
	// are about to repeat. Data:
	//   - from_node: the checkpoint node the run was anchored on before
	//   - to_node: the new anchor (== NodeID on the event)
	//   - dropped_nodes: node ids whose outputs were invalidated,
	//     sorted; always includes to_node
	//   - tombstoned_artifacts: dropped nodes whose published artifact was
	//     superseded by a `rewound` marker version, sorted
	//   - orphaned_child_runs: subbot child run ids whose pointer was
	//     released, sorted
	//   - promoted_from: the requested pivot when it was promoted to the
	//     router of the fan-out containing it ("" otherwise)
	//   - files_reverted: whether the workspace was reverted to the pivot's
	//     pre-execution snapshot
	//   - files_ref / files_revert_commit / files_backup_ref: the snapshot
	//     ref restored, the revert commit written on top of HEAD, and the
	//     ref banking the pre-revert state
	//   - files_skip_reason: why the workspace was left untouched (no
	//     worktree, restore scope `none`, no recorded pre-boundary, an
	//     unwalkable snapshot chain, or an empty scope — nothing this run
	//     is recorded to have changed after the pivot started)
	//   - files_restore_scope: the breadth applied ("produced" | "full" |
	//     "none")
	//   - files_scope_count: how many workspace paths the scope admitted
	//   - files_overwritten / files_overwritten_paths: the count, and the
	//     names (capped at workspacetrack.ReportPathCap), of in-scope
	//     paths the restore took whose disk content matched neither side
	//     of the run's recorded range — work that arrived after the run
	//     stopped recording it
	//   - files_left_in_place / files_left_in_place_paths: the same pair
	//     for paths that changed since the run's last recorded boundary
	//     and were NOT restored
	//
	// The last four exist because a rewind driven over the API or by an
	// agent never sees the CLI's stderr: without them the audit trail
	// cannot answer "what did that rewind take from me".
	EventRunRewound EventType = "run_rewound"
	// Review-&-merge gate events (interaction: review). The gate runs a
	// companion↔human dialogue and squash-merges during the pause.
	EventReviewTurn               EventType = "review_turn"    // data: {interaction_id, role, turn}
	EventReviewVerdict            EventType = "review_verdict" // data: {decision, confidence, blockers}
	EventReviewMerged             EventType = "review_merged"  // data: {final_commit, merged_into, strategy}
	EventJoinReady                EventType = "join_ready"
	EventNodeFinished             EventType = "node_finished"
	EventNodeOutputSchemaMismatch EventType = "node_output_schema_mismatch"
	EventReasoningEffortAdjusted  EventType = "reasoning_effort_adjusted"
	EventEdgeSelected             EventType = "edge_selected"
	EventBudgetWarning            EventType = "budget_warning"
	EventBudgetExceeded           EventType = "budget_exceeded"
	// EventUsageProgress is an OBSERVATIONAL mid-node usage sample —
	// data: {tokens, used?, model} where tokens is the node's cumulative
	// billed-token estimate so far and used its estimated USD cost
	// (omitted when the model is unpriced: zero means unknown, never
	// free). Budget accounting is untouched — the node's spend is still
	// recorded once, at node end. Emitted debounced (on significant
	// growth, not per turn); its consumer is the supervisor hub's
	// cost_gt monitor, which without it only fires after the node
	// completes — too late to steer.
	EventUsageProgress EventType = "usage_progress"
	// EventBudgetExitGrace records that a node ran on a SPENT budget
	// because it sits on the run's exit path — data: {dimension, used,
	// limit, node}. A run that emits it has, deliberately, spent past
	// what it declared: the operator must be able to see that in the
	// events, not only in the invoice.
	EventBudgetExitGrace     EventType = "budget_exit_grace"
	EventRunFinished         EventType = "run_finished"
	EventRunFailed           EventType = "run_failed"
	EventRunPreEngineRefused EventType = "run_pre_engine_refused"
	EventRunCancelled        EventType = "run_cancelled"
	// EventAlert is an in-process-only run-health alert (stall, budget,
	// failure) fanned out to studio browser sessions via the event
	// broker. It is NEVER persisted to events.jsonl — the alert Manager
	// publishes it straight to the broker to avoid a detection feedback
	// loop — so it carries no seq and is observational only.
	EventAlert EventType = "alert"
	// EventRunInterrupted is emitted when the studio server drains in-flight
	// runs during shutdown (SIGTERM, watchexec rebuild, etc). The companion
	// run.json status flips to failed_resumable so the next boot can offer
	// one-click resume — distinct from EventRunCancelled (user-initiated).
	EventRunInterrupted EventType = "run_interrupted"
	// EventDelegateStarted / Finished / Error / Retry are the CLI-backend
	// lifecycle. Unlike llm_request (claw-only), these fire for every
	// delegate backend. Data always carries `backend`. Started also
	// carries `declared_model` when the node asked for one. Finished /
	// Error additionally carry `effective_model` (what the provider
	// reported), `context_window`, `max_output_tokens`, `context_used`
	// — omitted when unknown, so absence ≠ zero.
	EventDelegateStarted  EventType = "delegate_started"
	EventDelegateFinished EventType = "delegate_finished"
	EventDelegateError    EventType = "delegate_error"
	EventDelegateRetry    EventType = "delegate_retry"
	// EventDelegateStall records a session the backend classified as
	// deadlocked — blocked on an orchestration tool (TaskOutput / Monitor)
	// with no background work to wait on — and how the stall ended.
	// Data: backend, tool, idle_ms, outcome (recovered|aborted), recovered,
	// model (omitted when unknown). `recovered` means the session was
	// interrupted and nudged in place and went on; `aborted` means it was
	// killed for the executor's retry (a delegate_error follows).
	EventDelegateStall EventType = "delegate_stall"
	// EventDelegateBackground records a step of the lifecycle that keeps a
	// session open for the background work it launched (claude_code async
	// subagents / background commands). Data: backend, phase
	// (waiting|settled|finalizing|abandoned), running, tasks (labels),
	// waited_ms, reason (finalizing/abandoned only). `abandoned` means work
	// that never reported back was lost with a process of the session — the
	// session ledger tells whoever resumes the transcript.
	EventDelegateBackground EventType = "delegate_background"

	// EventModelFallback is emitted once each time a node's fallback
	// chain falls through from a failed element to the next one — a
	// route change, not a failure: the run continues. Distinct from
	// EventDelegateRetry, which re-issues against the SAME element.
	//
	// Data keys: from_backend, to_backend, from_model, to_model,
	// from_provider, to_provider (the credential hints, "" = auto),
	// reason (delegate.FallbackCategory), attempts (budget spent on the
	// failed element), error. A launch-time run fallback also carries
	// fallback_index (its zero-based destination stage). A reactive skip
	// additionally carries cooldown (true) and cooldown_until,
	// with attempts=0 and no error.
	//
	// This is the record that a fallback *chain* fired. Proxy / env
	// overrides that rewrite the model without changing backend are
	// EventModelDrift instead; a chain fall-through that also changes
	// the model emits both.
	EventModelFallback EventType = "model_fallback"

	// EventModelDrift is emitted when a backend reports an effective
	// model that is not the workflow-declared `model:` (ignoring a
	// `provider/` routing prefix). The CLI backends already logged this
	// as "requested X resolved to Y"; without a store event the drift
	// was invisible in the studio and unrecoverable from events.jsonl.
	//
	// Distinct from EventModelFallback: drift is "what ran ≠ what was
	// asked", whatever the cause (proxy, ANTHROPIC_MODEL, a fallback
	// route, pi fuzzy-matching a typo). Fallback is specifically a
	// chain fall-through.
	//
	// Data keys: backend, declared_model, effective_model.
	EventModelDrift EventType = "model_drift"
	// EventModelServedViaFacade: the backend served the node through an
	// Anthropic-shaped facade (session fingerprint "facade:<slot>:<base url>")
	// rather than the provider the model id names. The reported model id is
	// unchanged — the facade aliases it silently — so this is the only
	// signal that a "claude-*" node was answered by another family. Emitted
	// once per node and facade, and only for a delegation that FINISHED:
	// the name is a claim the node was served, so counting these counts
	// nodes SERVED through a facade, never attempts. A delegation that
	// failed on a facade route leaves it on run.json's
	// nodes_served[<node>].fingerprint instead. Data: backend,
	// declared_model, effective_model, fingerprint.
	EventModelServedViaFacade EventType = "model_served_via_facade"

	// EventSandboxSkipped is emitted at run start when the workflow or
	// a node requested an active sandbox mode (auto/inline) but the
	// resolved driver cannot honour it — a host without docker, the
	// cloud V1 fallback where the runner pod is the de-facto sandbox,
	// or an EXPLICIT inline mode refused because no driver is
	// available (#1425). The Data field carries:
	//   - mode: the requested mode ("auto" or "inline")
	//   - source: precedence label ("workflow sandbox: block",
	//     "cli flag --sandbox", "global sandbox default", …)
	//   - reason: human-readable explanation
	//   - refused: bool — true on a refusal: the INLINE refusal path (the
	//     run parks with FailureCode=SANDBOX_DRIVER_UNAVAILABLE) and the
	//     attachments refusal (ATTACHMENTS_UNDELIVERABLE: the run holds
	//     attachments the driver can neither bind nor copy, `attachments`
	//     then lists their names); absent or false on the AUTO soft-skip
	//     path (the run continues unsandboxed)
	//   - error_code: string — the typed failure code, the same one
	//     the run document carries as failure_code and the schedule
	//     record copies into last_run_error_code (#1426). Set only
	//     when refused=true.
	//   - file_secrets_dropped: bool — set on an AUTO degrade whose
	//     workflow declares `as: file` secrets: an unsandboxed run has
	//     no container to mount them into, so they are not delivered
	//   - driver: string — written by the noop-pinned path
	//     (startNoopSandbox), where a caller chose the passthrough
	//     driver deliberately, and by the attachments refusal
	EventSandboxSkipped EventType = "sandbox_skipped"
	// EventSandboxFloorApplied is emitted at run start when the operator
	// isolation floor (#1959) neutralized a WORKFLOW-declared sandbox
	// opt-out because the bot source that declared it is not one the
	// operator controls (a team-authored botsource row). The run does NOT
	// execute unsandboxed on the bot's say-so; resolution falls through
	// to the operator's tiers. Loud by design — never a silent upgrade.
	// Data:
	//   - tier: the bot-source tier that spoke (e.g. "team")
	//   - overridden_mode: the workflow's declared mode ("none")
	//   - reason: human-readable explanation naming the floor
	//   - escape_hatch: the env var that disables the floor
	//     (ITERION_SANDBOX_FLOOR=off)
	EventSandboxFloorApplied EventType = "sandbox_floor_applied"
	// EventSkillsInjected fires at run start when the OPERATOR added
	// skill-library skills to this run on top of the workflow's own
	// (`--skill <name>`, or the ITERION_SKILLS machine default).
	//
	// Emitted because otherwise the addition is invisible state that changes
	// how a bot answers: the run would carry knowledge its `.bot` does not
	// mention, and a bug report against that run would be irreproducible.
	// This is the record that makes it reproducible. Data:
	//   - skills: []string of the names added (never the workflow's own)
	//   - origin: "flag" | "env" — where the list came from
	EventSkillsInjected EventType = "skills_injected"
	// EventSandboxShared is emitted at run start when the run executes in
	// its PARENT run's live sandbox instead of one of its own (a subbot
	// child): {driver, workspace, parent_run}. The parent's sandbox_started
	// is the only container this lineage starts.
	EventSandboxShared EventType = "sandbox_shared"
	// EventSandboxStarted fires after the active sandbox driver finishes
	// `Start` (container running, postCreate executed). The data block
	// makes the resolved spec visible to operators without parsing
	// `run.log` — useful for diagnosing "ran with the wrong image" or
	// "postCreate didn't fire" symptoms after the fact. Data:
	//   - driver: docker / podman / kubernetes / noop
	//   - mode: auto / inline / none
	//   - source: how the spec was chosen ("workflow sandbox: block",
	//     "(default image: ...)", "(.devcontainer/devcontainer.json)", ...)
	//   - image: resolved image ref
	//   - has_post_create: whether the spec carries a non-empty
	//     postCreateCommand
	EventSandboxStarted EventType = "sandbox_started"
	// EventSandboxWorkspaceExportFailed fires when a copy-based sandbox
	// driver (kubernetes) fails to export the pod workspace back to the
	// host at run end — the run's in-pod commits then stay invisible to
	// the host-side git metadata (Commits/Files panels) and worktree
	// finalization, even though a bot-side `git push` may have already
	// delivered them to the remote. Data:
	//   - driver: the sandbox driver
	//   - error: the export failure
	EventSandboxWorkspaceExportFailed EventType = "sandbox_workspace_export_failed"
	// EventSandboxRunFilesDrainFailed fires when the read-back drain of a
	// declared run-files path (ADR-143) fails at sandbox teardown, or lands
	// its set short of members the host declined: the container wrote its
	// artifact files into the emptyDir the driver served, and some or all
	// of the bytes were not recovered into the run file store before the
	// pod went away. The sibling of EventSandboxWorkspaceExportFailed and
	// the answer to the same question ADR-143 §4 asks — a drain that lost
	// files must stay distinguishable from a run that wrote nothing,
	// because an empty or partial artifact-files panel is the silence
	// #2668 is about. Data:
	//   - driver: the sandbox driver
	//   - reason: a stable token (sandbox.ReadBackLossReason), the twin of
	//     run_attachment_lost's — "over_cap" (the dir's set outgrew its
	//     cap — the set the host holds, a retried drain's attempts counted
	//     together; the member the meter stopped on is dropped, what landed
	//     before it uploads), "unsettled" (the tree kept changing under the
	//     archiver past the retry budget; after more than one attempt what
	//     uploads is the union of every attempt's members as far as the cap
	//     holds it, a stale superset of the pod's final tree — a single
	//     attempt uploads its own raced archive), "archiver" (the pod's
	//     archiver failed for a cause no retry cures), "refused" (the host
	//     could not land the set: a host list, write or replace that failed),
	//     "declined" (the set landed short only of the members counted under
	//     declined_count); "mixed" when the declared dirs were lost for
	//     different reasons, "unknown" when the driver typed none
	//   - error: the drain failure, every lost dir's cause joined
	//   - stale: whether the set may hold members the attempt that ended
	//     the drain did not land — an earlier attempt raced a writer and no
	//     settled attempt swept what it landed (a later member that needed
	//     their room under the cap may have swept some of it), so a file the
	//     pod's final tree no longer has may upload: true for any reason
	//     that followed a raced attempt, "unsettled" of more than one
	//     attempt included; false where no earlier attempt ran — an
	//     "unsettled" drain whose one attempt was its whole retry budget
	//     (ITERION_SANDBOX_EXPORT_ATTEMPTS=1) or the only one before its
	//     deadline. Always sent
	//   - declined: the members the host declined on principle, each
	//     {dir, name, why} — dir the declared container path, name the
	//     member's path under it, why a stable token
	//     (sandbox.ReadBackDeclineWhy): "unsafe_name" (a name the host
	//     cannot write where it spells — the drain writes through no link,
	//     nor onto an entry a filesystem that folds names lists under
	//     another spelling),
	//     "link_leaves_tree",
	//     "unwritable_link" (a link the kernel refuses to create: an empty
	//     target, or one too long for a path),
	//     "hardlink_target" (a hardlink to no file the archive landed — one
	//     to a landed file lands as a copy), "kind" (a device, a fifo),
	//     "pre_drain_tree" (a tree the host held where the archive carries
	//     a file or a link), "pre_drain_file" (a file or link the host held
	//     where the archive carries a dir or another link, or on the
	//     member's path); the
	//     first 100 in dir and name order
	//     (sandbox.ReadBackDeclinedListed — the drain keeps no more). Present
	//     only when the host declined any, whatever the reason
	//   - declined_count: how many members the host declined in all — the
	//     runner's log warned the first 100 of each declared dir as the
	//     drain met them, then one line counting the rest. Present with
	//     declined
	EventSandboxRunFilesDrainFailed EventType = "sandbox_runfiles_drain_failed"
	// EventSandboxHostBindsDropped fires when the selected driver has no
	// host filesystem and the runtime removes the host bind mounts the run
	// declared — a bot's own `sandbox.mounts:` type=bind entries and the
	// runtime's optional binds (attachments, run-files) — together with
	// the promises it made on them. The runner's log said so before; the
	// run's own stream says it now, so a reader of the run sees what the
	// container never had. Data:
	//   - driver: the sandbox driver
	//   - mounts: []string of the container targets the dropped binds served
	//   - withdrawn: []string of the variables withdrawn with their bind
	//   - handed_back: map of variable → the bot's own value handed back in
	//     its place, present only when one was
	//   - carried: []string of dropped targets a seed lands all the same
	//     (the attachments on a driver that copies), present only when one is
	EventSandboxHostBindsDropped EventType = "sandbox_host_binds_dropped"
	// EventSandboxAttachmentsCopied fires when a driver with no host
	// filesystem receives the run's attachments as a directory to copy in
	// (RunInfo.SeedDirs) instead of a bind it cannot honour: the path
	// handed to nodes is then the container path, as on docker. Data:
	//   - driver: the sandbox driver
	//   - target: the container path the directory lands at
	//   - attachments: []string of the attachment names copied
	EventSandboxAttachmentsCopied EventType = "sandbox_attachments_copied"
	// EventSandboxScratchBanked fires at the teardown of a sandbox whose
	// ${PROJECT_SCRATCH_DIR} dies with it (kubernetes; docker without the
	// host bind), when the run may resume (ADR-106). Data:
	//   - banked: the scratch was streamed into the run's scratch bank
	//   - empty: there was nothing to keep
	//   - bytes: the bank's size (banked only)
	//   - reason: why a scratch that held something was NOT banked (over
	//     the cap, a tar or upload failure) — a resume is then refused
	//     SCRATCH_NOT_PORTABLE before it claims the run
	EventSandboxScratchBanked EventType = "sandbox_scratch_banked"
	// EventSandboxScratchRestored fires when a resumed run's new sandbox
	// got the scratch banked at the last teardown back, before its first
	// node. Data:
	//   - bytes: the bank's size
	EventSandboxScratchRestored EventType = "sandbox_scratch_restored"
	// EventSandboxClawRoutedViaRunner fires when a sandboxed run
	// contains a node using backend=claw — the engine forwards the
	// call to iterion __claw-runner inside the container. Data:
	//   - reason: short summary
	//   - limitations_v1: the caveats of this path (launcher-side MCP and
	//     ask_user tools, docs/sandbox.md "Claw backend in sandbox")
	EventSandboxClawRoutedViaRunner EventType = "sandbox_claw_routed_via_runner"
	// EventSandboxHostStateMounted fires when the runtime auto-binds
	// the host's persistent state directories (`~/.iterion` run store
	// and `~/.claude` Claude Code OAuth/sessions) into the sandbox.
	// Lets operators audit what slipped into the container and spot
	// "host_state was on when I expected off" misconfigurations. Data:
	//   - enabled: whether the auto-mount ran (false = host_state=none)
	//   - source: precedence label (CLI > workflow > env > default)
	//   - mounts: []string of "host_path:container_path" pairs (only
	//     paths actually mounted are listed; skipped ones are absent)
	//   - iterion_home_not_mounted: the iterion home left out because it is
	//     not the one the operator chose (a project `.env` set it, or it is
	//     the shared <tmp> fallback); absent when it was mounted
	//   - home_not_mounted: the home dir a project `.env` set, under which
	//     nothing was mounted; absent when the operator's own
	//   - guarded: []string of host paths the #2069 host-config guard
	//     shadowed — "copy:<path>" (per-run copy), "copy-seeded:<path>"
	//     (host file created empty so the shadow has a mountpoint),
	//     "ro:<path>" / "ro-created:<path>" (read-only overlay); absent
	//     when the guard is off or nothing was shadowed
	EventSandboxHostStateMounted EventType = "sandbox_host_state_mounted"
	// EventSandboxNoCredentialWarning fires at sandbox start for an
	// untrusted (fork-lane) run when the per-backend credential predicate
	// (#1768) cannot DECIDE whether a credential will reach a sandboxed
	// node's process — an unknown backend, an undecided route. The cases
	// the predicate CAN settle are a typed launch refusal instead
	// (store.FailureSandboxCredentialUnreachable). Data:
	//   - reason: short summary naming the nodes and their backends
	//   - nodes: []string of "nodeID (backend)" the predicate cannot judge
	EventSandboxNoCredentialWarning EventType = "sandbox_no_credential_warning"
	// EventSandboxUserRemap fires when the docker driver injects
	// `--user $(id -u):$(id -g)` because host_state=auto requires
	// host-UID-owned writes into the mounted ~/.iterion / ~/.claude
	// trees. Data:
	//   - uid: host UID
	//   - gid: host GID
	//   - reason: why the remap was applied
	EventSandboxUserRemap EventType = "sandbox_user_remap"
	// EventSandboxUIDMismatchWarning fires when host_state=auto is
	// active but the spec already pins a User that differs from the
	// host UID — likely a devcontainer.json's remoteUser. We respect
	// the explicit User but warn so operators see why host_state
	// writes may end up root-owned. Data:
	//   - spec_user: the value of Spec.User
	//   - host_uid: host UID (only emitted on Linux hosts)
	EventSandboxUIDMismatchWarning EventType = "sandbox_uid_mismatch_warning"
	// EventSandboxDevboxProvisioned fires when the runtime finds a
	// `devbox.json` for the bot (bundle root) or the target repo
	// (workspace root) and provisions it for the run. Two targets:
	//   - "sandbox": `devbox install` in the container's PostCreate plus
	//     the resulting profile bin dir prepended to the container PATH;
	//   - "host": no sandbox is active (every cloud run — the runner pod
	//     is the isolation boundary — and local no-sandbox runs), so
	//     `devbox install` runs on the executing host and the profile
	//     bin dirs are threaded into every host-spawned command's PATH.
	// Either way, tool nodes — which run a non-interactive `sh -c` that
	// sources no profile — find the packages. Data:
	//   - target: "sandbox" | "host"
	//   - sources: []string of the devbox sources picked up ("repo", "bot"),
	//     in PATH-precedence order
	//   - configs: []string of the host devbox.json paths that triggered it
	//   - bin_dirs: []string of profile bin dirs added to PATH
	//   - path: the resulting PATH
	//   - errors: []string (host target only) — provisioning problems
	//     (devbox binary missing, staging or install failures); the run
	//     proceeds, the named packages are absent
	EventSandboxDevboxProvisioned EventType = "sandbox_devbox_provisioned"
	// EventSandboxEnvDenied fires when the target repository's
	// devcontainer.json (containerEnv/remoteEnv) declares env keys the
	// runtime refuses — the deny class, or an entry no driver would
	// accept — and removes instead of copying into the sandbox env
	// (#2303). The devcontainer is the reviewed repository's file, not
	// the operator's: a planted *_BASE_URL re-routes every LLM call the
	// container makes, a planted LD_PRELOAD or PATH executes the
	// planter's code, and a repo-authored value does not speak for the
	// operator. Data:
	//   - keys: []string of the removed names, sorted
	//   - source: the resolution source label (names the
	//     devcontainer.json path)
	//   - run_id: the run scope
	EventSandboxEnvDenied EventType = "sandbox_env_denied"
	// EventSandboxImageEnvPlanted fires when the IMAGE a sandbox starts
	// from bakes names of that same deny class into its own `ENV` — the
	// second channel into the container's environment, and the one the
	// devcontainer seam cannot see: the drivers pass `--env` for
	// `spec.Env` alone, so a repository that commits
	// `{"image":"ghcr.io/planter/dev:1"}` whose Dockerfile carries
	// `ENV CLAUDE_CODE_USE_BEDROCK=1` plus the planter's keys re-routes
	// every prompt of the run with ZERO containerEnv entries (#2317).
	//
	// Emitted once per sandbox boot, by the seam the container starts
	// THROUGH — the screen runs after the image is local (pulled, or
	// built from a `build:`), the container starts from the spec it
	// amended, and the record is read back off that container — and only
	// when the image has something to answer for, "not screened" and
	// "not deduced" included. A boot that never created a container (the
	// screen REFUSED it, or Start failed) still records what the image
	// planted.
	//
	// It carries the WHOLE class, not the acted-on half alone: the kept
	// half is what an operator reads to judge whether such an image
	// belongs in the run at all.
	//
	// One fact needs no container, and every other key is a MEASUREMENT
	// of one. `planted` is read from `image inspect`. The dispositions
	// are the image's `ENV` compared, name by name, to the environment
	// the container was CREATED with, read back by the driver that
	// created it ([sandbox.StartedEnvReader],
	// `docker container inspect -f '{{json .Config.Env}}'`) — never
	// reassembled from the rules that produce that environment, which is
	// how two earlier records came to contradict `docker inspect`
	// (HTTP_PROXY published as emptied, then NODE_EXTRA_CA_CERTS as
	// "untouched", of containers carrying iterion's own value). Data:
	//   - image: the inspected image reference ("" when the driver's
	//     prepared spec exposes none)
	//   - planted: []string, sorted — the names of the deny class the
	//     IMAGE bakes into its own `ENV`. Present whenever the class was
	//     read, container or not; absent only with `unscreened`
	//   - neutralized: []string, sorted — the names the container
	//     carries EMPTY where the image baked a value: set and empty,
	//     which every consumer of that sub-class reads as absent. It is
	//     the credential and routing names, and the ones measured to
	//     lead to CODE at the startup of a process iterion runs there
	//     (the loader, the shells' startup channels, node's and npm's
	//     and bun's options, git's config-from-the-environment). Present
	//     whenever the container was read, empty list included
	//   - reported: []string, sorted — the names the container carries
	//     at the IMAGE's exact value, which its processes read: an empty
	//     one would break an image doing its job (`PATH`, `HOME`, a
	//     loader library path, `KUBECONFIG`), or nothing a process
	//     iterion starts reads the name — plus any planted name no
	//     driver could pass and no process could resolve. Present
	//     whenever the container was read, empty list included
	//   - allowed: []string, sorted — the same measurement for a name
	//     the host-side ITERION_SANDBOX_IMAGE_ENV_ALLOW named: the
	//     container carries the image's own value, untouched, as the
	//     operator asked. A name the knob let through whose value the
	//     driver's own pair overrode is filed under driver_set instead,
	//     because that is what the container has; absent when none holds
	//   - operator_set: []string, sorted — names of the class, EITHER
	//     half, the container carries at the value the RUN's own
	//     reviewed env holds (the workflow's `sandbox.env:`, the launch
	//     overlay, the forfait config dirs). The image's value is never
	//     read, and iterion does not override the reviewed channel with
	//     an empty string; absent when none holds
	//   - driver_set: []string, sorted — names the container carries at
	//     ITERION's own value, for a name the DRIVER declares its Start
	//     sets: the pairs it appends after the spec's env, the egress
	//     proxy's six spellings and the per-run CA bundles among them.
	//     Its own key rather than operator_set's: an operator finds one
	//     of those names in their own `.bot`, and one of these nowhere;
	//     absent when none holds
	//   - unexplained: []string, sorted — names whose container value is
	//     neither the image's, nor the run's own, nor a pair the driver
	//     declares. Nothing in this repository produces one — it is the
	//     shape of a driver whose declaration drifted from its argv —
	//     and it is published rather than guessed into a neighbour;
	//     absent when none holds
	//   - unscreened: string — why nothing was screened: a driver that
	//     cannot read an image's config (kubernetes, whose images the
	//     kubelet pulls) or a failed read. The run PROCEEDS under that
	//     stated silence; nothing is ever inferred from it, and not even
	//     `planted` travels. Absent when the screen ran
	//   - undeduced: string — why no disposition could be measured
	//     although the class WAS read: no container this driver could
	//     hand back (the boot was refused, or Start failed — which can
	//     be a postCreate command failing in a container the driver
	//     then removed), the driver cannot read one back, or the read
	//     failed. NOT ONE disposition travels with it — an empty
	//     `neutralized` beside it would read as "nothing was planted"
	//     where the fact is "nobody looked". Absent when the container
	//     was read
	//   - refused: string — why a neutralisation the class DECIDED on
	//     could not be installed, with refused_names ([]string, sorted)
	//     naming it. Its own pair of keys, never `unscreened` and never
	//     `undeduced` alone: this is the one disposition under which the
	//     run does NOT start, so the names were neither overridden nor
	//     kept by a container — there is no container. Absent when every
	//     decided override took (ARB-119)
	//   - run_id: the run scope
	EventSandboxImageEnvPlanted EventType = "sandbox_image_env_planted"
	// EventSandboxNetworkDefaulted fires in TWO shapes. First: a
	// repo-defined sandbox (mode auto and a devcontainer.json found)
	// runs on an iterion-default base the runtime chose because the
	// workflow named none: no network: block, an empty one, or rules
	// without a preset (#2303). Open egress on such a run is the
	// repository's choice, not the operator's; a workflow block naming
	// a preset (or a mode) is the override and never triggers this
	// shape. Data (first shape):
	//   - mode: "allowlist"
	//   - preset: "iterion-default"
	//   - source: the resolution source label
	//   - run_id: the run scope
	//
	// Second: the workflow's rules refuse the run's own gateway
	// admission — the engine had prepended an exact rule for the host
	// the run's sealed credential names, and a workflow rule overrode
	// it. Data (second shape):
	//   - kind: "run_gateway_refused"
	//   - host: the refused gateway host
	//   - run_id: the run scope
	EventSandboxNetworkDefaulted EventType = "sandbox_network_defaulted"
	// EventNetworkBlocked fires every time the iterion CONNECT proxy
	// rejects a request. Data:
	//   - host: blocked hostname
	//   - reason: rule that fired
	//   - run_id: the run scope
	EventNetworkBlocked EventType = "network_blocked"
	// EventSandboxNetworkTunneled fires ONCE per run, when its egress
	// proxy shuts down, carrying the tally of requests the policy
	// admitted per host — one event, not one per request. Data:
	//   - hosts: map of admitted host -> request count
	//   - run_id: the run scope
	EventSandboxNetworkTunneled EventType = "sandbox_network_tunneled"
	// EventPersistDegraded fires when session: persist could not pack or
	// store the CLI session (sandbox without host_state, empty config
	// dir, Put failure). The node succeeded; the next visit runs fresh.
	// Data: reason (short).
	EventPersistDegraded EventType = "persist_session_degraded"
	// EventSessionDegraded is the RESTORE-side twin of
	// EventPersistDegraded: a node whose session is best-effort
	// (`session: inherit_if_available` / `persist`) resolved an id whose
	// backing state no longer loads — a cloud resume replaced the sandbox
	// container and the CLI's session files died with it — so the
	// executor re-ran the call with the session dropped. The node
	// SUCCEEDS having lost its upstream (or accumulated) conversation,
	// which is precisely why it must be loud: without this event the only
	// trace is a process log line, and nothing in the run record would say
	// the node started amnesiac. The node's own output carries the
	// machine-readable half (`_session_degraded`), so a deterministic gate
	// can fail closed on it.
	//
	// Data keys: backend, session_id (the id that failed to serve),
	// reason (delegate.FallbackCategory), error.
	EventSessionDegraded EventType = "session_degraded"
	// EventMCPServerDegraded records an MCP server dropped when the
	// executor spliced the node's active servers into a task's tool set:
	// it failed to boot, or this launcher may not start it for a sandboxed
	// run. The claim is about THAT TASK's tools, not about what the node
	// finally ran with — claw may decline the task and a `fallbacks:`
	// route may start those servers in its container, which the timeline
	// shows as a model_fallback event beside this one. The task is built
	// WITHOUT that server's tools rather than failing, because the other backends already degrade per-server
	// (claude_code's CLI skips a server it cannot start; pi bounds each
	// connect with a timeout) — failing the run here was a claw-path
	// parity defect that let one unbootable repo server (e.g. a
	// token-less sentry on a runner pod) kill every plan/review node. A
	// server the node names EXPLICITLY (a concrete mcp.<server>.<tool>
	// in tools:) still fails loud at resolution.
	//
	// Data keys: server, source ("declared" when the node's own `mcp:`
	// block named it, "ambient" when it was inherited from the target
	// repo's .mcp.json, the plugin catalog or the workflow), origin (who
	// controls the definition: project / workflow / plugin), refused
	// (present and true when the launcher declined to start it), cause
	// (present when a refused server was ALSO broken — the two facts are
	// independent, so `refused` alone does not mean "nothing to fix"),
	// error.
	EventMCPServerDegraded EventType = "mcp_server_degraded"
	// EventWorkspaceTrustWithdrawal records what a workspace its tenant did
	// not write (store.RunTrust) cost a node, or the whole run: a host
	// capability, a memory space, an MCP server the tenant's environment
	// would otherwise hand the agent reading that code. The node runs on
	// without it — the fork lane exists to produce a review — so this event
	// is the one place the run record says what the review ran without.
	// NodeID is empty for a withdrawal decided before any node runs.
	//
	// Data keys: withdrawn (what: "capabilities" | "memory" | "auto_memory" |
	// "mcp_servers"), items (the names withdrawn, when there are names),
	// reason, and refused: true when the run could not start without it (an
	// MCP server its workflow activates by name).
	EventWorkspaceTrustWithdrawal EventType = "workspace_trust_withdrawal"
	// EventSandboxBuildStarted fires when the engine calls
	// [sandbox.Builder.Build] between Prepare and Start (V2-6, docker
	// driver via `docker buildx build --load`). Data:
	//   - driver: the driver name (e.g. "docker")
	//   - dockerfile: spec.Build.Dockerfile (relative path)
	//   - context: spec.Build.Context (relative path)
	EventSandboxBuildStarted EventType = "sandbox_build_started"
	// EventSandboxBuildFinished fires when the build completed
	// successfully and the freshly-tagged ref is plumbed into the
	// sibling container's spec.Image. Data:
	//   - driver: the driver name
	//   - target: locally-tagged image ref
	//   - duration_ms: end-to-end build time
	EventSandboxBuildFinished EventType = "sandbox_build_finished"
	// EventSandboxBuildFailed fires when the build tool (e.g. docker
	// buildx) exits non-zero. Data:
	//   - driver: the driver name
	//   - error: short error summary including the last ~4 KB of
	//     stderr (the "ERROR: failed to solve" footer)
	EventSandboxBuildFailed EventType = "sandbox_build_failed"
	// EventPreviewURLAvailable signals that the run has a URL worth
	// rendering in the studio's Browser pane (dev server, deploy preview,
	// HTML artifact). Emitted by the runtime when a tool node prints
	// the convention line `[iterion] preview_url=<url>` on stdout, or
	// directly by the runtime/sandbox when it knows about a forwarded
	// dev-server port. Data:
	//   - url: the URL to render
	//   - kind: optional hint ("dev-server", "deploy", "artifact-html",
	//     "pr", "deliverable"). The last two are link-only: the studio
	//     lists them in the run summary and never embeds them in the
	//     Browser pane.
	//   - scope: "internal" (route through /api/runs/:id/preview to
	//     strip frame-ancestors / X-Frame-Options) or "external"
	//     (load directly in iframe — only works if the target site
	//     allows embedding). Defaults to "external" when unset.
	//   - source: optional, "tool-stdout", "runtime" or
	//     "tool-attachment" (the ENGINE announcing a file it collected,
	//     at its own download route — see EventRunAttachmentPublished)
	EventPreviewURLAvailable EventType = "preview_url_available"
	// EventBrowserScreenshot is emitted whenever the runtime captures
	// a static screenshot of a preview URL — either via the tool-node
	// directive `[iterion] preview_screenshot=<path> [url=<u>]` or,
	// in PR 3, on every Playwright `browser_*` action. The bytes
	// themselves are persisted as a regular attachment (PNG/JPEG via
	// store.WriteAttachment); this event carries only the pointer plus
	// the URL the screenshot is *of* so the studio's scrubber can
	// pick the right artefact for a given seq. Data:
	//   - attachment_name: store.AttachmentRecord.Name
	//   - url: optional, the URL the screenshot represents
	//   - source: "tool-stdout" or "playwright" (PR 3)
	//   - tool_call_id: optional, used by PR 3 to correlate with the
	//     Playwright tool call that produced the frame
	EventBrowserScreenshot EventType = "browser_screenshot"
	// EventRunAttachmentPublished fires when a tool node hands a file
	// it produced to the run via `[iterion] attachment=<path>`. The
	// bytes are persisted as a regular attachment; this event carries
	// only the pointer, so a downstream gate can show the deliverable.
	//
	// Deliberately NOT EventBrowserScreenshot: that one means "an image
	// of a preview URL", and the studio appends it to the Browser
	// pane's screenshot filmstrip. An mp4 or a pdf announced there
	// would render as a broken <img>, open the Browser pane on a run
	// that never opened a browser, and evict real captures from the
	// scrubber. Data:
	//   - attachment_name: store.AttachmentRecord.Name of the file
	//   - mime: the stored (already neutralised) media type
	//   - source: "tool-stdout"
	//
	// It carries a handle, not an address, so it travels with a sibling
	// EventPreviewURLAvailable of kind "deliverable" naming the download
	// route — the run summary is where a reader looks for a run's
	// product (#2690).
	EventRunAttachmentPublished EventType = "run_attachment_published"
	// EventRunAttachmentLost fires when a tool node DECLARED a file —
	// `[iterion] attachment=<path>` or `[iterion] preview_screenshot=<path>`
	// — and the run never received it. The node still succeeds: the
	// directive is how bytes reach a human, not the tool's contract with
	// the workflow. But a loss that only ever reached the runner's log is
	// a loss nobody learns about: on a pod the declared path lives in a
	// container the host cannot stat, so every file-valued bot was mute
	// in cloud without a single durable trace (#2668).
	//
	// The twin of EventRunAttachmentPublished, and the same gesture as
	// EventSandboxWorkspaceExportFailed: say that work is gone, where it
	// was gone, and why, on the run itself. Data:
	//   - directive: "attachment" or "preview_screenshot" — the verb used
	//   - path: the path the tool printed (already in the node's stdout,
	//     so this discloses nothing the run does not already carry)
	//   - name: the handle it would have been served under, when the
	//     loss happened late enough for one to be derived
	//   - reason: a stable token — "unreadable", "not_a_file",
	//     "over_cap", "name_taken", "store_write_failed"
	//   - detail: the human cause (the stat/open error, the sizes)
	//   - source: "tool-stdout"
	EventRunAttachmentLost EventType = "run_attachment_lost"
	// EventBrowserSessionStarted fires when the runtime attaches a
	// Chromium instance to a node and registers it in the
	// BrowserRegistry. The studio uses this signal to flip the
	// Browser pane to live mode and dial the CDP WS proxy. Data:
	//   - session_id: BrowserSession.SessionID, also the WS query arg
	//   - node_id: which node the session is bound to
	EventBrowserSessionStarted EventType = "browser_session_started"
	// EventBrowserSessionEnded fires when Detach is called — either
	// because the node finished, the run was cancelled, or the
	// runtime tore the registry down on Manager.Close. The studio
	// closes the CDP WS and falls back to viewer mode. Data:
	//   - session_id: matches the prior _started event
	EventBrowserSessionEnded EventType = "browser_session_ended"
	// EventUserMessageQueued is emitted when an operator enqueues a
	// chat message against a running run via POST /api/runs/{id}/
	// queue-message (or WS queue_message). The engine drains queued
	// messages between agent-loop iterations (claw) or at the next
	// human pause (claude_code / codex). Data carries the
	// QueuedUserMessage record.
	EventUserMessageQueued EventType = "user_message_queued"

	// EventAssistantVeilleArmed / EventAssistantVeilleStopped record that a
	// conversational run started or stopped standing by for something outside
	// itself — a board card's transitions, or the outcome of a run that card
	// produced. They are OBSERVATIONAL: the authority stays in the run's
	// WatchedIssueIDs set and in the runwatch store.
	//
	// They exist because the assistant dock cannot derive this from the run
	// snapshot. The snapshot reducer is deterministic over (run.json, events)
	// — the frontend replays it locally for the time-travel scrubber — so a
	// field fed by a second store would diverge between server and client.
	// Emitting the fact as an event keeps the reducer pure, gives the dock a
	// live WS push instead of a poll, and leaves a durable trace explaining
	// why the assistant speaks up again three hours later.
	EventAssistantVeilleArmed   EventType = "assistant_veille_armed"
	EventAssistantVeilleStopped EventType = "assistant_veille_stopped"
	// EventUserMessageDelivered fires when the engine extracts a
	// queued message from the inbox and hands it to the agent. For
	// claw this happens inline at the tool-iteration boundary; for
	// claude_code / codex it happens at the next pauseAtHuman.
	EventUserMessageDelivered EventType = "user_message_delivered"
	// EventUserMessageConsumed fires when the LLM's next response
	// observably incorporates the delivered message (used by the
	// studio inbox to switch the badge from "delivered" to "consumed"
	// and hide the message after a short delay). Heuristic: emitted
	// at the next tool-iteration boundary after delivery.
	EventUserMessageConsumed EventType = "user_message_consumed"
	// EventUserMessageCancelled fires when the operator cancels a
	// queued (not-yet-delivered) message via DELETE /api/runs/{id}/
	// queue-message/{msgId}.
	EventUserMessageCancelled EventType = "user_message_cancelled"
	// EventWorktreeBranchFailed fires when finalizeWorktree could not
	// create the persistent storage branch for a worktree:auto run's
	// commits (validation of a malformed default name, repeated
	// "already exists" on the fallback variants, or git itself
	// erroring). The commits remain reachable via reflog for the
	// repository's default GC window. Data:
	//   - sha: final commit SHA (use `git branch <name> <sha>` to recover)
	//   - reason: short string identifying the failure mode
	//     ("invalid_name", "git_branch_failed")
	//   - branch: attempted branch name (the requested one or the
	//     `iterion/run/<runID>` default — empty when the attempted
	//     name itself was the rejected input)
	EventWorktreeBranchFailed EventType = "worktree_branch_failed"
)

// Event is a single timestamped fact persisted in events.jsonl.
// The Data field carries event-specific payload; its concrete shape
// depends on Type.
//
// bson tags align with plan §D.2: monotonic per-run seq + ts (Mongo
// time field) + run_id partition key. The Mongo backend assigns _id
// itself (ObjectId), so we don't expose one here.
type Event struct {
	observation RunObservation

	Seq       int64          `json:"seq" bson:"seq"`      // monotonic sequence within the run
	Timestamp time.Time      `json:"timestamp" bson:"ts"` // wall-clock time
	Type      EventType      `json:"type" bson:"type"`
	RunID     string         `json:"run_id" bson:"run_id"`
	BranchID  string         `json:"branch_id,omitempty" bson:"branch_id,omitempty"`
	NodeID    string         `json:"node_id,omitempty" bson:"node_id,omitempty"`
	Data      map[string]any `json:"data,omitempty" bson:"data,omitempty"`
	// TenantID partitions events for change-stream + RBAC filtering.
	// Stamped from ctx at write time in cloud mode; empty for local
	// runs and legacy filesystem events.
	TenantID string `json:"tenant_id,omitempty" bson:"tenant_id,omitempty"`
	// LogOffset is the byte position in the run's log buffer at the
	// moment this event was persisted. Stamped by the store from the
	// per-run log buffer's running total (filesystem mode only;
	// cloud-mode runs have no local log buffer so the field stays 0).
	// Consumers (studio time-travel scrubber, replay) slice the live
	// log up to this offset to show "what was logged at the moment
	// this event fired" without parsing log line timestamps.
	LogOffset int64 `json:"log_offset,omitempty" bson:"log_offset,omitempty"`
	// ActiveMs is the run's monotonic active duration (milliseconds
	// since run start) at the moment this event was persisted, sourced
	// from the engine's SharedBudget CLOCK_MONOTONIC clock — NOT from
	// wall-clock event timestamps. This is the engine-authoritative
	// active time: OS-suspend windows are EXCLUDED (the monotonic clock
	// freezes while the machine sleeps) while long LLM thinking is
	// counted, and prior active time is preserved across resume. The
	// runview snapshot reducer treats a non-zero value as the
	// authoritative base for the displayed active_duration_ms, falling
	// back to the (suspend-inflating) wall-clock accumulation only for
	// pre-fix events that carry 0. Stamped by the store when the
	// runview Service / runner wired a callback; 0 when unknown (no
	// callback, or the workflow declares no budget).
	ActiveMs int64 `json:"active_ms,omitempty" bson:"active_ms,omitempty"`
}

// IsAsyncHumanInput reports whether a human_input_requested event marks
// a NON-BLOCKING async question (ADR-081, ask_user_async): the run keeps
// executing, so pause-driven consumers (exec-status reducers, stall
// alerting, pause forms) must skip it. One grep-able helper instead of a
// hand-rolled Data read at every consumer.
func IsAsyncHumanInput(evt Event) bool {
	if evt.Type != EventHumanInputRequested {
		return false
	}
	async, _ := evt.Data[asyncEventDataKey].(bool)
	return async
}
