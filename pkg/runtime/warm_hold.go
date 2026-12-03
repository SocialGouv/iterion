package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/store"
)

// A warm pause (ADR-183) keeps a run paused at a human gate on its runner:
// its sandbox and its workspace stay up for a window, so an answer continues
// the run in place. The continuation IS the cold resume — Engine.Resume on a
// new engine — minus the infrastructure it would restart: the new engine
// adopts the live sandbox instead of starting one, restores no scratch, and
// opens no attempt.
//
// A sandbox has one owner at a time: the engine that started (or adopted)
// it; at a warm pause, the WarmHolder the engine hands it to; then the engine
// that adopts it, or the owner that tears it down (the park).

// ResumeInPlaceKey marks a run_resumed event whose resume continued the run
// in the sandbox its pause kept warm: no attempt is opened for it.
const ResumeInPlaceKey = "in_place"

// HeldSandbox is a live sandbox an engine handed to its WarmHolder at a warm
// pause, with the host resources started beside it. Its owner either hands
// it to the engine that continues the run (WithAdoptedSandbox) or tears it
// down (Engine.TeardownHeldSandbox).
type HeldSandbox struct {
	runID         string
	nodeID        string
	interactionID string
	pausedAt      time.Time
	pauseSeq      int64
	active        *activeSandbox
	closers       sandboxClosers
	// attachmentsAtHold are the run's attachments when its pause was held,
	// on a store without a root: one created since — a file uploaded with
	// the answer — never reached the held sandbox.
	attachmentsAtHold map[string]bool
}

// RunID is the run the sandbox belongs to.
func (h *HeldSandbox) RunID() string { return h.runID }

// NodeID is the human node the run waits at.
func (h *HeldSandbox) NodeID() string { return h.nodeID }

// InteractionID is the pause the run waits on.
func (h *HeldSandbox) InteractionID() string { return h.interactionID }

// PausedAt is when the pause was persisted.
func (h *HeldSandbox) PausedAt() time.Time { return h.pausedAt }

// PauseSeq is the seq of the run_paused event that opened the pause: every
// claim of this pause emits a run_resumed after it, every earlier claim one
// before it.
func (h *HeldSandbox) PauseSeq() int64 { return h.pauseSeq }

// WarmHolder takes the sandbox of a run that paused at a warm-eligible human
// gate. Returning true takes ownership: the engine tears nothing down, and
// returns ErrRunPaused as for any pause.
type WarmHolder interface {
	HoldSandbox(h *HeldSandbox) bool
}

// WithWarmHolder offers every warm-eligible pause's sandbox to h.
func WithWarmHolder(h WarmHolder) EngineOption {
	return func(e *Engine) { e.warmHolder = h }
}

// WithAdoptedSandbox makes the engine's next sandbox start adopt h instead
// of starting one: the engine owns it from then on, and restores no scratch
// into it — the scratch never left it.
func WithAdoptedSandbox(h *HeldSandbox) EngineOption {
	return func(e *Engine) { e.adoptedSandbox = h }
}

// InPlaceResume binds a warm continuation to the run the answer was read
// against: Resume refuses, before any write, a run that is no longer paused
// at that revision — another resume claimed it, a rewind or a cancel moved
// it — and the caller falls back to a cold resume.
type InPlaceResume struct {
	// ExpectedCASVersion is the run revision the answer was read at.
	ExpectedCASVersion int64
	// PausedAt is when the pause the run continues from was persisted.
	PausedAt time.Time
	// OnAdopted, when set, is called once the engine adopted the held
	// sandbox: the run is claimed by then, and a plain gate's answers are
	// recorded on every resume order (a review gate records its turn after,
	// as its cold resume does) — the moment a continuation is a fact.
	OnAdopted func()
}

// WithInPlaceResume makes the engine's Resume a warm continuation.
func WithInPlaceResume(p InPlaceResume) EngineOption {
	return func(e *Engine) { e.inPlace = &p }
}

// UnadoptedSandbox returns the sandbox WithAdoptedSandbox handed this engine
// when it never adopted it — its resume stopped before it reached the
// sandbox — so its owner can tear it down. Nil once adopted.
func (e *Engine) UnadoptedSandbox() *HeldSandbox { return e.adoptedSandbox }

// TeardownHeldSandbox ends a held sandbox on behalf of e, exactly as e's own
// teardown would: the workspace export and integrity (which e then reports),
// the run files, the scratch's bank (ADR-106), the shutdown. The park.
func (e *Engine) TeardownHeldSandbox(ctx context.Context, h *HeldSandbox) {
	if h == nil {
		return
	}
	e.teardownSandbox(ctx, h.runID, h.active, h.closers)
}

// warmPause is a pause e just persisted at a warm-eligible gate: the next
// teardown of e's sandbox offers it to the warm holder.
type warmPause struct {
	runID, nodeID, interactionID string
	at                           time.Time
	seq                          int64
}

// warmEligible decides which pauses may stay warm. ADR-183 decides human
// gates: a pause at a human node the run itself reached — not an agent's
// question (BackendName), not a tool approval, not a recovery pause, not a
// delegate handoff. Every resume path is the cold one, so widening this
// predicate widens warm pauses with no other change.
func warmEligible(wf *ir.Workflow, rs *runState, nodeID string, info pauseInfo) bool {
	if wf == nil {
		return false
	}
	if _, human := wf.Nodes[nodeID].(*ir.HumanNode); !human {
		return false
	}
	return info.BackendName == "" && len(info.BackendPermissionInput) == 0 && !info.RecoveryPause &&
		info.ApprovalClaim == nil && (rs == nil || rs.delegateHandoffRun == nil)
}

// notePause records a persisted pause for the next teardown, when the engine
// has a warm holder and the pause is eligible. paused is the pause's
// run_paused event: a pause whose seq the store did not report is parked at
// once, as an answer could not be bound to it.
func (e *Engine) notePause(rs *runState, nodeID, interactionID string, info pauseInfo, paused *store.Event) {
	if e.warmHolder == nil || !warmEligible(e.workflow, rs, nodeID, info) {
		return
	}
	if paused == nil || paused.Seq <= 0 {
		if e.logger != nil {
			e.logger.Warn("runtime: run %s: its pause at %q is parked at once — the store reported no seq for its run_paused event", rs.runID, nodeID)
		}
		return
	}
	e.warmPause = &warmPause{runID: rs.runID, nodeID: nodeID, interactionID: interactionID, at: time.Now().UTC(), seq: paused.Seq}
}

// offerWarmHold hands a sandbox whose run just paused at a warm-eligible
// gate to the warm holder. It reports whether the holder took it.
func (e *Engine) offerWarmHold(ctx context.Context, runID string, active *activeSandbox, c sandboxClosers) bool {
	p := e.warmPause
	e.warmPause = nil
	if p == nil || e.warmHolder == nil || p.runID != runID {
		return false
	}
	h := &HeldSandbox{
		runID: runID, nodeID: p.nodeID, interactionID: p.interactionID, pausedAt: p.at, pauseSeq: p.seq,
		active: active, closers: c,
	}
	if e.store != nil && e.store.Root() == "" {
		if list, err := e.store.ListAttachments(ctx, runID); err == nil {
			h.attachmentsAtHold = make(map[string]bool, len(list))
			for _, rec := range list {
				h.attachmentsAtHold[rec.Name] = true
			}
		}
	}
	if !e.warmHolder.HoldSandbox(h) {
		return false
	}
	// A held pod's scratch lives only in it, unbanked: recorded as such, so
	// a cold resume after the holder died refuses its loss by name (ADR-106)
	// rather than meet an empty scratch. The park's bank, or the
	// continuation's own teardown, records over it; an in-place resume never
	// reads it.
	if active != nil && active.run != nil && active.scratchHostDir == "" {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.recordWriteBudget())
		defer cancel()
		if err := e.emitRecord(rctx, runID, store.EventSandboxScratchBanked, map[string]any{
			"banked": false, "held": true,
			"reason": fmt.Sprintf("held warm at %q: no teardown banked the scratch before its sandbox was lost", p.nodeID),
		}); err != nil && e.logger != nil {
			e.logger.Warn("runtime: run %s: record its held scratch: %v", runID, err)
		}
	}
	return true
}

// adoptHeldSandbox settles the engine on a sandbox a warm pause kept, which
// it owns from then on: the host observer already watches it, and the
// scratch is still in it.
func (e *Engine) adoptHeldSandbox(ctx context.Context, runID string, h *HeldSandbox) (func(), error) {
	if h.runID != runID {
		return func() {}, fmt.Errorf("runtime: run %s cannot adopt the sandbox held for run %s", runID, h.runID)
	}
	e.adoptedSandbox = nil
	e.sandboxAdopted = true
	e.attachmentsLocalDir = h.closers.attachmentsLocalDir
	e.pinSandbox(h.active, false)
	if p := e.inPlace; p != nil && p.OnAdopted != nil {
		p.OnAdopted()
	}
	if e.logger != nil {
		e.logger.Info("runtime: run %s continues in the sandbox its pause at %q kept warm", runID, h.nodeID)
	}
	return e.sandboxCleanup(ctx, runID, h.active, h.closers), nil
}

// inPlaceRefusal refuses a warm continuation of a run that moved since its
// answer was read. Nil for a cold resume.
func (e *Engine) inPlaceRefusal(r *store.Run) error {
	p := e.inPlace
	if p == nil {
		return nil
	}
	if r.Status != store.RunStatusPausedWaitingHuman || r.CASVersion != p.ExpectedCASVersion {
		return fmt.Errorf("%w: run %s moved since its answer was read (now %s at revision %d, the answer was read at %s revision %d) — it resumes cold",
			ErrResumeSuperseded, r.ID, r.Status, r.CASVersion, store.RunStatusPausedWaitingHuman, p.ExpectedCASVersion)
	}
	return nil
}

// inPlaceAttachmentRefusal refuses a warm continuation whose run received an
// attachment after its pause was held — a file uploaded with the answer. A
// store without a root fetches the run's attachments into the sandbox at its
// start, so the held one cannot open it; the cold resume starts a sandbox
// that fetches it. A store with a root binds its live attachments directory,
// which the held sandbox reads already.
func (e *Engine) inPlaceAttachmentRefusal(ctx context.Context, runID string) error {
	h := e.adoptedSandbox
	if e.inPlace == nil || h == nil || e.store == nil || e.store.Root() != "" {
		return nil
	}
	list, err := e.store.ListAttachments(ctx, runID)
	if err != nil {
		return fmt.Errorf("runtime: run %s: list its attachments before a continuation in place: %w", runID, err)
	}
	for _, rec := range list {
		file := attachmentFilename(rec)
		if store.SanitizePathComponent("attachment name", rec.Name) != nil || store.SanitizePathComponent("attachment filename", file) != nil {
			continue
		}
		// One a node published before the pause (a deliverable for the
		// gate to show) is where an uninterrupted run would have it.
		if h.attachmentsAtHold[rec.Name] {
			continue
		}
		if dir := h.closers.attachmentsLocalDir; dir != "" {
			if _, err := os.Stat(filepath.Join(dir, rec.Name, file)); err == nil {
				continue
			}
		}
		return fmt.Errorf("%w: run %s received attachment %q after its held sandbox started — it resumes cold, in a sandbox that fetches it", ErrResumeSuperseded, runID, rec.Name)
	}
	return nil
}

// inPlaceResumedData marks the run_resumed of a warm continuation: in place,
// when its pause began, and how long the answer took.
func (e *Engine) inPlaceResumedData(data map[string]any) map[string]any {
	p := e.inPlace
	if p == nil {
		return data
	}
	out := make(map[string]any, len(data)+3)
	for k, v := range data {
		out[k] = v
	}
	out[ResumeInPlaceKey] = true
	if !p.PausedAt.IsZero() {
		out["paused_at"] = p.PausedAt.UTC().Format(time.RFC3339Nano)
		out["waited_ms"] = time.Since(p.PausedAt).Milliseconds()
	}
	return out
}

// resumedInPlace reports whether a run_resumed's data marks a warm
// continuation, which opens no attempt.
func resumedInPlace(data map[string]any) bool {
	v, _ := data[ResumeInPlaceKey].(bool)
	return v
}
