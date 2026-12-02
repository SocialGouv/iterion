package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

type cancelRunResponse struct {
	RunID  string `json:"run_id"`
	Status string `json:"status"`
}

func (s *Server) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	// Tenant scoping: confirm the caller can see this run before any
	// cancel mutation. In cloud mode Cancel descends into the publisher
	// with a non-request context, so without this gate the mongo tenant
	// filter never runs and a cross-tenant run could be cancelled by id.
	// (Also rejects a malformed id via the store's path-component check.)
	// A request the gate admitted on its expected birth reads under that
	// origin: this load is the pre-check of the ID-keyed cancel signal, and
	// the inactive branch's flip is bound to the admitted run.
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	if _, err := s.runs.LoadRunCtx(ctx, id); err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %v", err)
		return
	}
	// Log cancel intent with source attribution. Mystery context-canceled
	// failures during a run mid-flight typically trace back to either this
	// HTTP endpoint or the WS `cancel` envelope (handleCancel in runs_ws.go);
	// emitting a line per call site lets us tell the two apart without
	// instrumenting the runtime itself.
	if s.logger != nil {
		s.logger.Info("server: cancel run %q via HTTP from %s", id, s.clientIP(r))
	}
	if err := s.cancelAdmitted(ctx, a); err != nil {
		// If the run is not currently active in this process, the
		// operator's "cancel" intent depends on the persisted status:
		//   - dispatcher-spawned + running: the runview Manager only
		//     tracks manual studio launches, so cancel falls through
		//     here. The dispatcher owns its own cancel funcs keyed by
		//     runID — try that path before giving up.
		//   - already terminal (finished / failed / cancelled / merged):
		//     idempotent — return current state, no-op.
		//   - paused_waiting_human / failed_resumable: the operator
		//     wants to abandon the partial work. Flip the persisted
		//     status to cancelled, emit run_cancelled, and finalize the
		//     worktree so the studio's merge UI can act on whatever
		//     commits the run produced before it stalled.
		if errors.Is(err, runview.ErrRunNotActive) {
			if s.cfg.Dispatcher != nil && s.cfg.Dispatcher.CancelRun(id) {
				w.WriteHeader(http.StatusAccepted)
				s.writeJSONFor(w, r, cancelRunResponse{RunID: id, Status: "cancelling"})
				return
			}
			r2, loadErr := s.runs.LoadRunCtx(ctx, id)
			if loadErr != nil {
				if s.writeActionFailure(w, r, a, loadErr) {
					return
				}
				s.httpErrorFor(w, r, http.StatusNotFound, "run not active and not on disk: %v", loadErr)
				return
			}
			if cancelled, cancelErr := s.runs.CancelInactiveCtx(ctx, id); cancelErr == nil && cancelled {
				w.WriteHeader(http.StatusAccepted)
				s.writeJSONFor(w, r, cancelRunResponse{RunID: id, Status: string(store.RunStatusCancelled)})
				return
			} else if cancelErr != nil {
				// A flip refused because the admitted run is gone is a loss,
				// never the 202 of a run left as it was.
				if s.writeActionFailure(w, r, a, cancelErr) {
					return
				}
				s.logger.Warn("server: cancel inactive run %s: %v", id, cancelErr)
			}
			w.WriteHeader(http.StatusAccepted)
			s.writeJSONFor(w, r, cancelRunResponse{RunID: id, Status: string(r2.Status)})
			return
		}
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "cancel: %v", err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	s.writeJSONFor(w, r, cancelRunResponse{RunID: id, Status: "cancelling"})
}

// cancelAdmitted signals the cancel of the run a cancels. A checked cancel
// hands its bound context, detached from the request (the flip is the
// cancel's record and outlives the client), to the run service: in cloud
// mode the publisher's load and status flip refuse a successor recreated
// under the ID, and its NATS cancel follows only a flip that landed. An
// unchecked one is Cancel, on context.Background, as every caller without an
// expectation cancels.
func (s *Server) cancelAdmitted(bound context.Context, a actionOrigin) error {
	if !a.checked {
		return s.runs.Cancel(a.runID)
	}
	return s.runs.CancelCtx(context.WithoutCancel(bound), a.runID)
}

// watchResponse is the body of the watch endpoints — the run's full
// subscription set after the mutation, so the studio can replace its
// local view without re-fetching the snapshot.
type watchResponse struct {
	RunID           string   `json:"run_id"`
	WatchedIssueIDs []string `json:"watched_issue_ids"`
}

// handleAddWatch subscribes a run to a native-kanban issue (MVP3b) so
// the watch coordinator forwards that issue's future board transitions
// to the run as queued messages.
func (s *Server) handleAddWatch(w http.ResponseWriter, r *http.Request) {
	s.mutateWatch(w, r, true)
}

// handleRemoveWatch unsubscribes a run from a native-kanban issue.
func (s *Server) handleRemoveWatch(w http.ResponseWriter, r *http.Request) {
	s.mutateWatch(w, r, false)
}

func (s *Server) mutateWatch(w http.ResponseWriter, r *http.Request, add bool) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	issueID := r.PathValue("issueID")
	if id == "" || issueID == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id or issue id")
		return
	}
	// Through the service, not the raw store: the wrapper emits the
	// observational veille event the assistant dock renders its standby
	// banner from.
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	var (
		watched []string
		err     error
	)
	if add {
		watched, err = s.runs.AddWatchedIssues(ctx, id, []string{issueID})
	} else {
		watched, err = s.runs.RemoveWatchedIssues(ctx, id, []string{issueID})
	}
	if err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "watch: %v", err)
		return
	}
	if watched == nil {
		watched = []string{}
	}
	s.writeJSONFor(w, r, watchResponse{RunID: id, WatchedIssueIDs: watched})
}

// pauseRunResponse is the body of POST /api/runs/{id}/pause. Mirrors
// cancelRunResponse — both expose a coarse client-friendly status
// snapshot the studio uses to update the RunHeader optimistically
// before the WS event arrives.
type pauseRunResponse struct {
	RunID  string `json:"run_id"`
	Status string `json:"status"`
}

func (s *Server) handlePauseRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	// Tenant scoping: confirm the caller can see this run before the
	// pause mutation (see handleCancelRun for the cloud-mode rationale).
	// Under an admitted expectation this load is the bound pre-check of the
	// ID-keyed pause signal.
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	if _, err := s.runs.LoadRunCtx(ctx, id); err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %v", err)
		return
	}
	if s.logger != nil {
		s.logger.Info("server: pause run %q via HTTP from %s", id, s.clientIP(r))
	}
	if err := s.runs.Pause(id); err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		if errors.Is(err, runview.ErrRunNotActive) {
			// 409 is the right code for "operator pause is meaningless
			// right now" — either the run is terminal or it's running
			// in another process (cloud mode). The studio hides the
			// Pause button in both cases; this is a defensive guard
			// against double-clicks racing with status changes.
			s.httpErrorFor(w, r, http.StatusConflict, "run is not active in this process")
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "pause: %v", err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	s.writeJSONFor(w, r, pauseRunResponse{RunID: id, Status: "pause_requested"})
}

// forkRunRequest is the body of POST /api/runs/{id}/fork. Mirrors
// runview.ForkSpec but kept as a separate type so the HTTP wire shape
// stays decoupled from the service struct (we can deprecate fields
// without breaking ForkSpec consumers).
type forkRunRequest struct {
	NodeID     string         `json:"node_id"`
	TurnIndex  int            `json:"turn_index,omitempty"`
	RewindCode bool           `json:"rewind_code,omitempty"`
	ForkName   string         `json:"fork_name,omitempty"`
	NewInputs  map[string]any `json:"new_inputs,omitempty"`
}

func (s *Server) handleForkRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	// Fork creates a new run, even though its source is an existing run.
	if d := s.gateMaintenance(r.Context(), launchSubject{}); d != nil {
		s.writeLaunchDenial(w, r, d)
		return
	}
	var req forkRunRequest
	if err := readJSON(r, &req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "decode fork request: %v", err)
		return
	}
	if req.NodeID == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "node_id is required")
		return
	}
	if s.logger != nil {
		s.logger.Info("server: fork run %q at node %q from %s", id, req.NodeID, s.clientIP(r))
	}
	// Under an admitted expectation the fork verifies its source; the child
	// it creates is another run, created unbound.
	a := s.admittedAction(r, id)
	expect, ok := s.actionExpectation(w, r, a)
	if !ok {
		return
	}
	result, err := s.runs.Fork(r.Context(), runview.ForkSpec{
		RunID:              id,
		NodeID:             req.NodeID,
		TurnIndex:          req.TurnIndex,
		RewindCode:         req.RewindCode,
		ForkName:           req.ForkName,
		NewInputs:          req.NewInputs,
		SourceExpectOrigin: expect,
	})
	if err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		// A node with no turn checkpoint is a caller mistake, not a server
		// fault: only agent/judge nodes that completed at least one LLM
		// turn are forkable (tool/compute nodes never checkpoint turns).
		if errors.Is(err, store.ErrTurnNotFound) {
			s.httpErrorFor(w, r, http.StatusBadRequest,
				"fork: %v — only agent/judge nodes that have completed at least one LLM turn can be forked; pick one of the run's agent nodes", err)
			return
		}
		// What the operator typed in `new_inputs` is a bad request, not a
		// server fault: a mistyped var value would otherwise show the studio a
		// 500 banner and count against the API's own error budget.
		if errors.Is(err, runview.ErrForkInputsRefused) {
			s.httpErrorFor(w, r, http.StatusBadRequest, "fork: %v", err)
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "fork: %v", err)
		return
	}
	s.shareForkGrant(r.Context(), result.NewRunID)
	s.auditRunForked(r, result.NewRunID, id)
	w.WriteHeader(http.StatusCreated)
	s.writeJSONFor(w, r, result)
}

// shareForkGrant marks the publish grant a fork inherited shared: the child
// carries its parent's forge_publish_token, so two runs now publish with one
// grant and neither's verdict nor end may cut it back. A grant already cut
// back cannot be shared again, and one already gone cannot serve the child at
// all — its publish will be refused — and the line says so, rather than the
// child finding out at its publish step.
func (s *Server) shareForkGrant(ctx context.Context, childID string) {
	if s.cfg.Store == nil || s.forgePublishTokens == nil || childID == "" {
		return
	}
	child, err := s.cfg.Store.LoadRun(store.WithoutTenantFilter(ctx), childID)
	if err != nil || child == nil {
		return
	}
	token := runInputString(child, forgePublishVarToken)
	if token == "" {
		return
	}
	cutBack, found, err := s.shareGrant(token)
	switch {
	case err != nil:
		s.warnf("fork %s: could not mark its inherited publish grant shared — its parent's verdict or end may cut it back under it: %v", childID, err)
	case !found:
		s.warnf("fork %s: its inherited publish grant is expired or revoked — the fork's publish will be refused", childID)
	case cutBack:
		s.warnf("fork %s: its inherited publish grant was already cut back to the post-run grace — the fork's publish is refused once the %s grace runs out", childID, s.postRunGrace())
	}
}

// rewindRunRequest is the body of POST /api/runs/{id}/rewind. Mirrors
// runview.RewindSpec, kept separate for the same reason as
// forkRunRequest: the wire shape must be free to diverge from the
// service struct.
type rewindRunRequest struct {
	NodeID string `json:"node_id"`
	Auto   bool   `json:"auto,omitempty"`
	Force  bool   `json:"force,omitempty"`
	// KeepFiles is the legacy spelling of RestoreScope "none".
	KeepFiles bool `json:"keep_files,omitempty"`
	// RestoreScope is "none" | "produced" | "full". Omitted means "let
	// the run's shape decide" — NOT "restore everything": a caller that
	// does not know about the field must get the safe breadth, since the
	// endpoint writes to the operator's live checkout on the default run
	// shape.
	RestoreScope string `json:"restore_scope,omitempty"`
	SourcePath   string `json:"source_path,omitempty"`
}

// handleRewindRun re-anchors a run in place. Unlike fork it MUTATES the
// addressed run, so it takes the handlePauseRun shape: a tenant-scoping
// probe before the mutation, not just the one inside the service.
func (s *Server) handleRewindRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	// Under an admitted expectation Rewind verifies the run it loads; this
	// load stays unbound (it resolves the source), and a failure answers
	// run_origin_lost only for a lost run (writeActionFailure).
	a := s.admittedAction(r, id)
	expect, ok := s.actionExpectation(w, r, a)
	if !ok {
		return
	}
	runMeta, err := s.runs.LoadRunCtx(r.Context(), id)
	if err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %v", err)
		return
	}
	var req rewindRunRequest
	if err := readJSON(r, &req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "decode rewind request: %v", err)
		return
	}
	if req.NodeID == "" && !req.Auto {
		s.httpErrorFor(w, r, http.StatusBadRequest, "node_id is required (or auto:true)")
		return
	}
	// Reject an unknown value rather than falling back: a caller sending
	// restore_scope:"non" and expecting a no-op must not get a restore.
	restoreScope, err := runview.ParseRestoreScope(req.RestoreScope)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "restore_scope: %v", err)
		return
	}
	if s.logger != nil {
		s.logger.Info("server: rewind run %q to node %q (auto=%v) from %s", id, req.NodeID, req.Auto, s.clientIP(r))
	}
	sourcePath := req.SourcePath
	if sourcePath != "" {
		// The same audited containment boundary every other workflow-path
		// surface uses. Without it this handler is an arbitrary-file-read
		// primitive for any authenticated caller: the path goes straight
		// into CompileWorkflow + os.ReadFile, and the parse diagnostic
		// returned on failure quotes the offending token out of whatever
		// file it managed to read.
		resolved, perr := s.resolveWorkflowPath(sourcePath, "")
		if perr != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "source_path: %v", perr)
			return
		}
		sourcePath = resolved
	}
	// A run served by a STORED bot tier has no current source on this
	// filesystem: resolveWorkflowPath would answer the baked catalog twin,
	// which --auto refuses to diff against (ErrRewindStoredBotSourceUnresolved).
	// Re-resolve the SAME row at its current version and hand --auto that —
	// the resume path already does exactly this to replay a stored bot.
	// Whenever the caller did not name a source itself — NOT only for --auto.
	// The diff is the visible consumer, but the same compile yields the graph
	// that decides what is downstream of the pivot, so a `--node` rewind of a
	// stored-bot run computed its drop set from the baked twin: a different
	// program, and the same destructive wrong-graph answer.
	currentPath, releaseBot, berr := s.currentStoredBotSource(r.Context(), runMeta, sourcePath == "")
	if berr != nil {
		// resolveResumeBot types its failures, and flattening them into one
		// 400 tells an operator a store blip is their fault. Neither case can
		// be served from the baked twin — that is the defect above — so both
		// refuse, and each names the way out it actually has.
		switch {
		case errors.Is(berr, errResumeResolveTransient):
			s.httpErrorFor(w, r, http.StatusServiceUnavailable,
				"resolve the bot's current source: %v — transient, retry", berr)
		case errors.Is(berr, botsource.ErrNotFound):
			s.httpErrorFor(w, r, http.StatusBadRequest,
				"resolve the bot's current source: the stored bot this run was served by was deleted, so nothing "+
					"here holds the program it ran — pass source_path to name a copy, or fork the run instead. "+
					"Rewinding against the baked catalog bot of the same name would drop the wrong nodes")
		default:
			s.httpErrorFor(w, r, http.StatusBadRequest, "resolve the bot's current source: %v", berr)
		}
		return
	}
	defer releaseBot()
	result, err := s.runs.Rewind(r.Context(), runview.RewindSpec{
		RunID:             id,
		NodeID:            req.NodeID,
		Auto:              req.Auto,
		Force:             req.Force,
		KeepFiles:         req.KeepFiles,
		RestoreScope:      restoreScope,
		SourcePath:        sourcePath,
		CurrentSourcePath: currentPath,
		ExpectOrigin:      expect,
	})
	if err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		switch {
		case errors.Is(err, runview.ErrRewindNotRewindable), errors.Is(err, store.ErrRunConflict), errors.Is(err, runview.ErrRunHeldWarm):
			// 409: the run is running or terminal — a state conflict the
			// caller resolves by cancelling/pausing first, not a bad request.
			s.httpErrorFor(w, r, http.StatusConflict, "rewind: %v", err)
		case errors.Is(err, runview.ErrRewindScopeUnavailable),
			errors.Is(err, runview.ErrRewindNodeNotReached),
			errors.Is(err, runview.ErrRewindNoSourceRecorded),
			errors.Is(err, runview.ErrRewindUnitSourcesIncomplete),
			errors.Is(err, runview.ErrRewindStoredBotSourceUnresolved),
			errors.Is(err, runview.ErrRewindNoChange),
			errors.Is(err, runview.ErrRewindAmbiguous),
			errors.Is(err, runtime.ErrArtifactContractIncompatible):
			s.httpErrorFor(w, r, http.StatusBadRequest, "rewind: %v", err)
		default:
			s.httpErrorFor(w, r, http.StatusInternalServerError, "rewind: %v", err)
		}
		return
	}
	// 200, not 201: no new resource was created — that is the whole
	// point of rewind versus fork.
	s.writeJSONFor(w, r, result)
}

func (s *Server) handleListQueuedMessages(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	msgs, err := s.runs.ListQueuedMessages(r.Context(), id)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "list queued messages: %v", err)
		return
	}
	if msgs == nil {
		msgs = []store.QueuedUserMessage{}
	}
	s.writeJSONFor(w, r, map[string]any{"messages": msgs})
}

type queueMessageRequest struct {
	Text string `json:"text"`
	// Skills is the optional list of bundle skill names the operator
	// attached to this message. Each referenced SKILL.md is mirrored
	// into the run's .claude/skills/ before the engine injects the
	// message into the agent's conversation. Sticky — the skill stays
	// loaded for the rest of the run.
	Skills []string `json:"skills,omitempty"`
}

func (s *Server) handleQueueMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	var req queueMessageRequest
	if err := readJSON(r, &req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid request: %v", err)
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "text is required")
		return
	}
	var qopts []runview.QueueMessageOption
	if len(req.Skills) > 0 {
		qopts = append(qopts, runview.WithMessageSkills(req.Skills))
	}
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	msg, err := s.runs.QueueMessage(ctx, id, req.Text, qopts...)
	if err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "queue message: %v", err)
		return
	}
	w.WriteHeader(http.StatusCreated)
	s.writeJSONFor(w, r, msg)
}

func (s *Server) handleCancelQueuedMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	msgID := r.PathValue("msgID")
	if id == "" || msgID == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id or message id")
		return
	}
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	if err := s.runs.CancelQueuedMessage(ctx, id, msgID); err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		switch {
		case errors.Is(err, store.ErrQueuedMessageNotFound):
			s.httpErrorFor(w, r, http.StatusNotFound, "queued message not found")
		case errors.Is(err, store.ErrQueuedMessageStatusConflict):
			s.httpErrorFor(w, r, http.StatusConflict, "queued message already delivered or cancelled")
		default:
			s.httpErrorFor(w, r, http.StatusInternalServerError, "cancel queued message: %v", err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
