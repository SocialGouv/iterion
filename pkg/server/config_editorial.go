package server

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/configshare"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// This source is host-owned, never resolved through an editable bot tier. The
// only external content is prompt data; no repo, tools or delivery credentials
// are attached. Runs/events remain the durable authority in local AND cloud.
//
//go:embed editorial_assistant.bot
var editorialAssistantSource string

const editorialAssistantBot = "config-editorial-assistant"
const editorialAssistantWorkflow = "config_editorial_assistant"

type editorialInput struct {
	Operation string `json:"operation"`
	SHA       string `json:"sha"`
	Draft     string `json:"draft"`
	Message   string `json:"message"`
	Sample    string `json:"sample"`
	ParentID  string `json:"parent_id,omitempty"`
	RequestID string `json:"request_id"`
}

type editorialContext struct {
	editorialInput
	Baseline string           `json:"baseline"`
	Previous *editorialResult `json:"previous,omitempty"`
}

type editorialResult struct {
	Explanation string `json:"explanation"`
	Editorial   string `json:"editorial"`
	Before      string `json:"before"`
	After       string `json:"after"`
}

type editorialTurn struct {
	ID          string           `json:"id"`
	Status      store.RunStatus  `json:"status"`
	CreatedAt   time.Time        `json:"created_at"`
	Context     editorialContext `json:"context"`
	Result      *editorialResult `json:"result,omitempty"`
	ApprovedSHA string           `json:"approved_sha,omitempty"`
}

func (s *Server) registerEditorialRoutes() {
	s.mux.Handle("GET /api/teams/{id}/config-editor/shares/{sid}/editorial", s.requireAuth(http.HandlerFunc(s.handleEditorialList)))
	s.mux.Handle("POST /api/teams/{id}/config-editor/shares/{sid}/editorial", s.requireAuth(http.HandlerFunc(s.handleEditorialStart)))
	s.mux.Handle("POST /api/teams/{id}/config-editor/shares/{sid}/editorial/{turn}/approve", s.requireAuth(http.HandlerFunc(s.handleEditorialApprove)))
}

func editorialScope(sh *configshare.Share) string {
	// A retargeted share must not disclose the previous repository's conversation
	// or approve its preview, even when both files happen to have the same SHA.
	raw, _ := json.Marshal([]any{sh.RepoURL, sh.RepoRef, sh.ConfigPath, sh.Category, sh.AllowedPaths, sh.VisiblePaths})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func editorialPath(sh *configshare.Share) string { return "categories." + sh.Category + ".editorial" }

func hasEditorialScope(sh *configshare.Share) bool {
	return sh != nil && sh.Enabled && sh.Category != "" && !strings.Contains(sh.Category, ".") &&
		slices.Contains(sh.AllowedPaths, editorialPath(sh)) && slices.Contains(sh.VisiblePaths, editorialPath(sh))
}

// The gate rechecks the current grant. This exception is not accepted from any
// public launch payload and cannot admit a different program/bot.
func (s *Server) editorialLaunchAllowed(ctx context.Context, id auth.Identity, subj launchSubject) bool {
	if subj.editorialShareID == "" || subj.BotID != editorialAssistantBot || s.configShares == nil {
		return false
	}
	sh, err := s.configShares.GetByID(ctx, subj.editorialShareID)
	return err == nil && hasEditorialScope(sh) && !sh.ReadOnly && sh.TenantID == id.TeamID && s.canEditConfigShares(ctx, id, sh.TenantID)
}

func (s *Server) loadEditorialShare(w http.ResponseWriter, r *http.Request, write bool) (*configshare.Share, bool) {
	sh, ok := s.loadEditableShare(w, r)
	if !ok {
		return nil, false
	}
	if !hasEditorialScope(sh) || (write && sh.ReadOnly) {
		httpError(w, 403, "editorial access unavailable")
		return nil, false
	}
	if s.runs == nil {
		httpError(w, 503, "assistant unavailable")
		return nil, false
	}
	return sh, true
}

func editorialRunMatches(run *store.Run, sh *configshare.Share, userID string) bool {
	return run != nil && run.TenantID == sh.TenantID && run.OwnerID == userID &&
		run.BotID == editorialAssistantBot && run.WorkflowSource == editorialAssistantSource &&
		run.Inputs["share_id"] == sh.ID && run.Inputs["scope_digest"] == editorialScope(sh)
}

func editorialProjection(run *store.Run) (editorialTurn, error) {
	turn := editorialTurn{ID: run.ID, Status: run.Status, CreatedAt: run.CreatedAt}
	raw, _ := run.Inputs["context_json"].(string)
	if err := json.Unmarshal([]byte(raw), &turn.Context); err != nil {
		return turn, err
	}
	if run.Status.IsFinalSuccess() && run.Checkpoint != nil {
		raw, err := json.Marshal(run.Checkpoint.Outputs["editorial"])
		if err != nil {
			return turn, err
		}
		var result editorialResult
		if err := json.Unmarshal(raw, &result); err != nil {
			return turn, err
		}
		if result.Explanation != "" && result.Editorial != "" && configshare.ValidateLeaf("editorial", result.Editorial) == nil && len(result.Editorial) <= 16000 && len(result.Explanation) <= 4000 && len(result.Before) <= 24000 && len(result.After) <= 24000 &&
			(turn.Context.Operation != "preview" || (result.Editorial == turn.Context.Draft && result.Before != "" && result.After != "")) {
			turn.Result = &result
		}
	}
	return turn, nil
}

func (s *Server) editorialTurn(r *http.Request, sh *configshare.Share, id string) (editorialTurn, error) {
	caller, _ := auth.FromContext(r.Context())
	_, run, err := store.ObserveRun(store.WithIdentity(r.Context(), sh.TenantID, caller.UserID), s.runs.RunStore(), id)
	if err != nil || !editorialRunMatches(run, sh, caller.UserID) {
		return editorialTurn{}, fmt.Errorf("turn unavailable")
	}
	return editorialProjection(run)
}

func (s *Server) handleEditorialList(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.loadEditorialShare(w, r, false)
	if !ok {
		return
	}
	caller, _ := auth.FromContext(r.Context())
	ctx := store.WithIdentity(r.Context(), sh.TenantID, caller.UserID)
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 0 {
			httpError(w, 400, "limit must be non-negative (0 loads all)")
			return
		}
	}
	// The existing listing discovers IDs only. Every turn is freshly observed
	// below, under its data binding, before its provenance or payload is used.
	// Push the fixed workflow to indexed stores before the Go-only grant filter.
	scope := editorialScope(sh)
	records, err := s.runs.ListCtx(ctx, runview.ListFilter{Limit: limit, Workflow: editorialAssistantWorkflow, Match: func(run *store.Run) bool {
		return run != nil && run.TenantID == sh.TenantID && run.OwnerID == caller.UserID && run.BotID == editorialAssistantBot && run.Inputs["share_id"] == sh.ID && run.Inputs["scope_digest"] == scope
	}})
	if err != nil {
		httpError(w, 503, "conversation unavailable")
		return
	}
	deliveries, err := s.configShares.ListDeliveries(ctx, sh.ID, 100)
	if err != nil {
		httpError(w, 503, "approval history unavailable")
		return
	}
	turns := make([]editorialTurn, 0, len(records))
	for _, run := range records {
		turn, err := s.editorialTurn(r, sh, run.ID)
		if err != nil {
			continue
		}
		for _, d := range deliveries {
			if d.Status == http.StatusOK && d.InteractionID == run.ID && d.Actor == configshare.ActorUser(caller.UserID) {
				turn.ApprovedSHA = d.AfterSHA
				break
			}
		}
		turns = append(turns, turn)
	}
	slices.Reverse(turns)
	writeJSON(w, map[string]any{"turns": turns, "window_limit": limit})
}

func (s *Server) handleEditorialStart(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.loadEditorialShare(w, r, true)
	if !ok {
		return
	}
	var req editorialInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		httpError(w, 400, "invalid request")
		return
	}
	if (req.Operation != "propose" && req.Operation != "preview") || req.SHA == "" ||
		len(req.RequestID) < 8 || len(req.RequestID) > 100 || len(req.Draft) > 16000 || len(req.Message) > 4000 || len(req.Sample) > 24000 ||
		(req.Operation == "propose" && strings.TrimSpace(req.Message) == "") ||
		(req.Operation == "preview" && (strings.TrimSpace(req.Sample) == "" || strings.TrimSpace(req.Draft) == "")) {
		httpError(w, 400, "provide a message or an example within the field limits")
		return
	}
	if err := configshare.ValidateLeaf(editorialPath(sh), req.Draft); err != nil {
		httpError(w, 400, "invalid editorial draft")
		return
	}
	fc, err := s.resolveShareFC(r.Context(), sh)
	if err != nil {
		httpError(w, 502, "config source unavailable")
		return
	}
	proj, sha, err := s.configShareSvc.ProjectedRead(r.Context(), fc, sh)
	if err != nil {
		httpError(w, 502, "config read failed")
		return
	}
	if sha != req.SHA {
		httpError(w, 409, "configuration changed; reload and compare before continuing")
		return
	}
	cats, _ := proj["categories"].(map[string]any)
	cat, _ := cats[sh.Category].(map[string]any)
	baseline, ok := cat["editorial"].(string)
	if !ok {
		httpError(w, 400, "editorial field unavailable")
		return
	}
	data := editorialContext{editorialInput: req, Baseline: baseline}
	if req.ParentID != "" {
		parent, err := s.editorialTurn(r, sh, req.ParentID)
		if err != nil || parent.Result == nil {
			httpError(w, 400, "previous response unavailable")
			return
		}
		data.Previous = parent.Result
	}
	payload, _ := json.Marshal(data)
	caller, _ := auth.FromContext(r.Context())
	ctx := store.WithIdentity(r.Context(), sh.TenantID, caller.UserID)
	// Admission must meter the same team as the share, even for an administrator
	// opening it from another active workspace.
	gateID := caller
	gateID.TeamID = sh.TenantID
	// A role from a different active team must never become this team's role.
	// The narrow capability below reads membership afresh for the pinned share.
	gateID.Role = ""
	gateID.OrgID = ""
	gateID.OrgRole = ""
	ctx = auth.WithIdentity(ctx, gateID)
	digest := sha256.Sum256(append([]byte(editorialAssistantSource+"\x00"+sh.ID+"\x00"+caller.UserID+"\x00"+editorialScope(sh)+"\x00"), payload...))
	spec := runview.LaunchSpec{Source: editorialAssistantSource, FilePath: "editorial_assistant.bot", BotID: editorialAssistantBot,
		Vars:          map[string]string{"context_json": string(payload), "share_id": sh.ID, "scope_digest": editorialScope(sh), "request_id": req.RequestID},
		SubmissionKey: fmt.Sprintf("editorial:%x", digest), AmbientContext: "none", AutoMemory: "off", Permission: "deny", MergeInto: "none",
		ModelOverrides: []runview.ModelOverrideEntry{{Selector: "*", Backend: "claw"}},
	}
	// Idempotent retries use the canonical submission receipt before charging.
	prior, err := s.runs.AnswerSubmission(ctx, &spec)
	if err != nil {
		httpError(w, 503, "submission unavailable")
		return
	}
	if prior != nil {
		writeJSON(w, map[string]any{"id": prior.RunID})
		return
	}
	spec.LLMRoutePolicy, err = s.resolveRunLLMRoutePolicy(ctx, sh.TenantID, editorialAssistantBot)
	if err != nil {
		httpError(w, 503, "model routing unavailable")
		return
	}
	spec.PoolAttachment, err = s.resolveRunPoolAttachment(ctx, sh.TenantID, editorialAssistantBot)
	if err != nil {
		httpError(w, 503, "model funding unavailable")
		return
	}
	adm, deny := s.gateLaunch(ctx, launchSubject{BotID: editorialAssistantBot, editorialShareID: sh.ID})
	if deny != nil {
		s.writeLaunchDenial(w, r, deny)
		return
	}
	result, err := s.launchRun(ctx, requestLaunch(r), spec)
	if err != nil {
		if !runview.RunMayHaveStarted(err) {
			adm.rollback(s.logger)
		}
		httpError(w, 503, "assistant could not start; retry with the same request")
		return
	}
	writeJSON(w, map[string]any{"id": result.RunID})
}

func (s *Server) handleEditorialApprove(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.loadEditorialShare(w, r, true)
	if !ok {
		return
	}
	turn, err := s.editorialTurn(r, sh, r.PathValue("turn"))
	if err != nil {
		httpError(w, 404, "preview unavailable")
		return
	}
	if turn.Context.Operation != "preview" || turn.Result == nil {
		httpError(w, 409, "completed preview required")
		return
	}
	req := configSharePatchReq{SHA: turn.Context.SHA, interactionID: turn.ID,
		Patch: map[string]any{"categories": map[string]any{sh.Category: map[string]any{"editorial": turn.Context.Draft}}}}
	s.applyShareEditAndRespond(w, r, sh, req, "chore(config-share): approve editorial proposal via config-editor")
}
