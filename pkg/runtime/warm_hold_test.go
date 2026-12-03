package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/sandbox"
	"github.com/SocialGouv/iterion/pkg/store"
)

// recordingHolder is a WarmHolder that takes (or refuses) every sandbox it is
// offered, and remembers each.
type recordingHolder struct {
	mu     sync.Mutex
	take   bool
	offers []*HeldSandbox
}

func (h *recordingHolder) HoldSandbox(s *HeldSandbox) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.offers = append(h.offers, s)
	return h.take
}

func (h *recordingHolder) last(t *testing.T) *HeldSandbox {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.offers) == 0 {
		t.Fatal("no sandbox was offered to the warm holder")
	}
	return h.offers[len(h.offers)-1]
}

// shutdownCountingDriver is a podDriver whose pods count their shutdowns: the
// teardown's last step, and the one thing a held sandbox must not meet.
type shutdownCountingDriver struct {
	*podDriver
	mu        sync.Mutex
	shutdowns int
}

type shutdownCountingRun struct {
	*podRun
	d *shutdownCountingDriver
}

func (r shutdownCountingRun) Cleanup(context.Context) error {
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	r.d.shutdowns++
	return nil
}

func (d *shutdownCountingDriver) Start(ctx context.Context, p sandbox.PreparedSpec, info sandbox.RunInfo) (sandbox.Run, error) {
	run, err := d.podDriver.Start(ctx, p, info)
	if err != nil {
		return nil, err
	}
	return shutdownCountingRun{podRun: run.(*podRun), d: d}, nil
}

func (d *shutdownCountingDriver) counts() (pods, shutdowns int) {
	d.podDriver.mu.Lock()
	pods = len(d.pods)
	d.podDriver.mu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	return pods, d.shutdowns
}

// warmFixture runs scratchWorkflow: measure writes the scratch, the run
// pauses at gate, report reads what measure wrote.
type warmFixture struct {
	s      store.RunStore
	d      *shutdownCountingDriver
	x      *stubExecutor
	work   string
	report *string
}

func newWarmFixture(t *testing.T) *warmFixture {
	t.Helper()
	t.Setenv("ITERION_MODE", "local")
	f := &warmFixture{s: tmpStore(t), d: &shutdownCountingDriver{podDriver: &podDriver{root: t.TempDir()}}, x: newStubExecutor(), work: t.TempDir(), report: new(string)}
	file := func() string { return filepath.Join(f.d.scratch(), "floor.json") }
	f.x.on("measure", func(map[string]any) (map[string]any, error) {
		if err := os.MkdirAll(f.d.scratch(), 0o755); err != nil {
			return nil, err
		}
		return map[string]any{}, os.WriteFile(file(), []byte("v1"), 0o644)
	})
	f.x.on("report", func(map[string]any) (map[string]any, error) {
		b, err := os.ReadFile(file())
		if err != nil {
			return nil, fmt.Errorf("report: %w", err)
		}
		*f.report = string(b)
		return map[string]any{}, nil
	})
	return f
}

func (f *warmFixture) engine(wf *ir.Workflow, opts ...EngineOption) *Engine {
	base := []EngineOption{
		WithLogger(iterlog.Nop()),
		WithWorkDir(f.work),
		WithSandboxDrivers(map[string]sandbox.DriverConstructor{
			"docker": func() (sandbox.Driver, error) { return f.d, nil },
		}),
	}
	return New(wf, f.s, f.x, append(base, opts...)...)
}

// ADR-183's first scenario, engine side: the pause hands its live sandbox to
// the holder — nothing banked, nothing shut down — and the answer continues
// the run in it: no new pod, no scratch restored (the next node reads what
// the first one wrote, in the same pod), no attempt opened, and the run's one
// teardown happens at its end, by the engine that adopted the sandbox.
func TestWarmPause_anAnswerContinuesInTheSandboxItsPauseKept(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-warm-continue"
	holder := &recordingHolder{take: true}
	// The host observer (the runner's checkpoint and secret-refresh loops)
	// watches the sandbox from its start; an adoption must not start a
	// second set of loops on the same pod.
	observed := 0
	observer := WithSandboxRunObserver(func(sandbox.Run) { observed++ })
	if err := f.engine(scratchWorkflow(), WithWarmHolder(holder), observer).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: want ErrRunPaused, got %v", err)
	}
	held := holder.last(t)
	if held.RunID() != runID || held.NodeID() != "gate" || held.InteractionID() == "" || held.PausedAt().IsZero() {
		t.Fatalf("held %+v, want the run's pause at gate", held)
	}
	if pods, shutdowns := f.d.counts(); pods != 1 || shutdowns != 0 {
		t.Fatalf("after the warm pause: %d pod(s), %d shutdown(s), want 1 and 0", pods, shutdowns)
	}
	if banked := eventsOf(t, f.s, runID, store.EventSandboxScratchBanked); len(banked) != 1 || banked[0].Data["banked"] != false || banked[0].Data["held"] != true {
		t.Fatalf("a held sandbox's records: %v, want one, unbanked and held", dataOf(banked))
	}
	paused := mustLoadRun(t, f.s, runID)
	if paused.Status != store.RunStatusPausedWaitingHuman {
		t.Fatalf("status %s, want paused_waiting_human", paused.Status)
	}
	attempts := len(paused.Attempts)

	cont := f.engine(scratchWorkflow(), observer, WithAdoptedSandbox(held), WithInPlaceResume(InPlaceResume{ExpectedCASVersion: paused.CASVersion, PausedAt: held.PausedAt()}))
	if err := cont.Resume(ctx, runID, map[string]any{"ok": true}); err != nil {
		t.Fatalf("warm continuation: %v", err)
	}
	if cont.UnadoptedSandbox() != nil {
		t.Fatal("the continuation never adopted the held sandbox")
	}
	if observed != 1 {
		t.Fatalf("the host observer saw the sandbox %d time(s), want once, at its start", observed)
	}
	if cont.activeShare == nil || cont.activeShare.Run != held.active.run || !cont.sandboxSettled {
		t.Fatal("the continuation did not settle on the adopted sandbox")
	}
	if *f.report != "v1" {
		t.Fatalf("report read %q, want what measure wrote in the same pod", *f.report)
	}
	if pods, shutdowns := f.d.counts(); pods != 1 || shutdowns != 1 {
		t.Fatalf("after the run: %d pod(s), %d shutdown(s), want the one pod, shut down once at the end", pods, shutdowns)
	}
	if restored := eventsOf(t, f.s, runID, store.EventSandboxScratchRestored); len(restored) != 0 {
		t.Fatalf("a warm continuation restored a scratch: %v", dataOf(restored))
	}
	resumed := eventsOf(t, f.s, runID, store.EventRunResumed)
	if len(resumed) != 1 || resumed[0].Data[ResumeInPlaceKey] != true || resumed[0].Data["attempt"] != nil || resumed[0].Data["paused_at"] == nil {
		t.Fatalf("run_resumed %v, want one, in place, carrying its pause and no attempt", dataOf(resumed))
	}
	done := mustLoadRun(t, f.s, runID)
	if done.Status != store.RunStatusFinished || len(done.Attempts) != attempts {
		t.Fatalf("run %s with %d attempt(s), want finished with the %d it paused with", done.Status, len(done.Attempts), attempts)
	}
}

// A holder that declines leaves the pause exactly as before ADR-183: the
// sandbox is banked and shut down before the engine returns, and the answer
// resumes cold in a new pod whose scratch is restored.
func TestWarmPause_aDeclinedHoldParksAsBefore(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-warm-declined"
	holder := &recordingHolder{take: false}
	if err := f.engine(scratchWorkflow(), WithWarmHolder(holder)).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: want ErrRunPaused, got %v", err)
	}
	holder.last(t)
	if pods, shutdowns := f.d.counts(); pods != 1 || shutdowns != 1 {
		t.Fatalf("after a declined hold: %d pod(s), %d shutdown(s), want 1 and 1", pods, shutdowns)
	}
	if banked := eventsOf(t, f.s, runID, store.EventSandboxScratchBanked); len(banked) != 1 || banked[0].Data["banked"] != true {
		t.Fatalf("a declined hold did not bank the scratch: %v", dataOf(banked))
	}
	if err := f.engine(scratchWorkflow()).Resume(ctx, runID, map[string]any{"ok": true}); err != nil {
		t.Fatalf("cold resume: %v", err)
	}
	if pods, _ := f.d.counts(); pods != 2 || *f.report != "v1" {
		t.Fatalf("cold resume: %d pod(s), report %q, want a new pod with the restored scratch", pods, *f.report)
	}
	resumed := eventsOf(t, f.s, runID, store.EventRunResumed)
	if len(resumed) != 1 || resumed[0].Data[ResumeInPlaceKey] != nil || resumed[0].Data["attempt"] == nil {
		t.Fatalf("cold run_resumed %v, want one attempt, not in place", dataOf(resumed))
	}
}

// A warm continuation is bound to the revision its answer was read at: a run
// that moved since is refused before any write — still paused, its answer not
// recorded, the held sandbox not adopted — so the caller resumes it cold.
func TestWarmPause_aRunThatMovedIsRefusedBeforeAnyWrite(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-warm-moved"
	holder := &recordingHolder{take: true}
	if err := f.engine(scratchWorkflow(), WithWarmHolder(holder)).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: want ErrRunPaused, got %v", err)
	}
	held := holder.last(t)
	paused := mustLoadRun(t, f.s, runID)
	cont := f.engine(scratchWorkflow(), WithAdoptedSandbox(held), WithInPlaceResume(InPlaceResume{ExpectedCASVersion: paused.CASVersion - 1}))
	if err := cont.Resume(ctx, runID, map[string]any{"ok": true}); !errors.Is(err, ErrResumeSuperseded) {
		t.Fatalf("a stale continuation: %v, want ErrResumeSuperseded", err)
	}
	if cont.UnadoptedSandbox() != held {
		t.Fatal("a refused continuation adopted the held sandbox: its owner can no longer tear it down")
	}
	after := mustLoadRun(t, f.s, runID)
	if after.Status != store.RunStatusPausedWaitingHuman || after.CASVersion != paused.CASVersion {
		t.Fatalf("a refused continuation wrote: %s at %d, want paused at %d", after.Status, after.CASVersion, paused.CASVersion)
	}
	if answered := eventsOf(t, f.s, runID, store.EventHumanAnswersRecorded); len(answered) != 0 {
		t.Fatalf("a refused continuation recorded answers: %v", dataOf(answered))
	}
	if pods, shutdowns := f.d.counts(); pods != 1 || shutdowns != 0 {
		t.Fatalf("%d pod(s), %d shutdown(s), want the held pod untouched", pods, shutdowns)
	}
	// Its owner parks it, through the same teardown as an engine's own.
	cont.TeardownHeldSandbox(ctx, held)
	if _, shutdowns := f.d.counts(); shutdowns != 1 {
		t.Fatalf("the park shut the held pod down %d time(s), want once", shutdowns)
	}
	if banked := eventsOf(t, f.s, runID, store.EventSandboxScratchBanked); len(banked) == 0 || banked[len(banked)-1].Data["banked"] != true {
		t.Fatalf("the park did not bank the scratch: %v", dataOf(banked))
	}
}

// A continuation that pauses again at another gate is offered to the holder
// again, in the same pod: one sandbox across both waits.
func TestWarmPause_aContinuationThatPausesAgainIsHeldAgain(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-warm-twice"
	f.x.on("mid", func(map[string]any) (map[string]any, error) { return map[string]any{}, nil })
	f.x.on("final", func(map[string]any) (map[string]any, error) { return map[string]any{}, nil })
	wf := editableWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "mid"}})
	holder := &recordingHolder{take: true}
	if err := f.engine(wf, WithWarmHolder(holder)).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	first := holder.last(t)
	r := mustLoadRun(t, f.s, runID)
	if err := f.engine(wf, WithWarmHolder(holder), WithAdoptedSandbox(first), WithInPlaceResume(InPlaceResume{ExpectedCASVersion: r.CASVersion})).Resume(ctx, runID, map[string]any{"ok": true}); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("continuation: %v, want ErrRunPaused at gate2", err)
	}
	second := holder.last(t)
	if second == first || second.NodeID() != "gate2" || second.active != first.active {
		t.Fatalf("second hold %+v, want gate2 in the same sandbox", second)
	}
	if pods, shutdowns := f.d.counts(); pods != 1 || shutdowns != 0 {
		t.Fatalf("%d pod(s), %d shutdown(s), want one pod still up", pods, shutdowns)
	}
	// Each hold names the run_paused event that opened its pause, and the
	// claim of the first lies between the two: what binds an answer to the
	// pause it was read for.
	pausedEvts := eventsOf(t, f.s, runID, store.EventRunPaused)
	resumedEvts := eventsOf(t, f.s, runID, store.EventRunResumed)
	if len(pausedEvts) != 2 || len(resumedEvts) != 1 {
		t.Fatalf("%d run_paused, %d run_resumed, want 2 and 1", len(pausedEvts), len(resumedEvts))
	}
	if first.PauseSeq() != pausedEvts[0].Seq || second.PauseSeq() != pausedEvts[1].Seq {
		t.Fatalf("held pause seqs %d, %d, want the run_paused seqs %d, %d", first.PauseSeq(), second.PauseSeq(), pausedEvts[0].Seq, pausedEvts[1].Seq)
	}
	if c := resumedEvts[0].Seq; c <= first.PauseSeq() || c >= second.PauseSeq() {
		t.Fatalf("the claim's run_resumed at seq %d is not between the pauses %d and %d", c, first.PauseSeq(), second.PauseSeq())
	}
}

// Which pauses may stay warm (ADR-183: human gates): a pause the run itself
// reached at a human node, and nothing an agent, an approval, a recovery or a
// handoff asked for.
func TestWarmEligible(t *testing.T) {
	wf := scratchWorkflow()
	for _, c := range []struct {
		name string
		node string
		rs   *runState
		info pauseInfo
		want bool
	}{
		{"a human gate", "gate", nil, pauseInfo{}, true},
		{"an agent node", "measure", nil, pauseInfo{}, false},
		{"an agent's question at the node", "gate", nil, pauseInfo{BackendName: "claw"}, false},
		{"a tool approval", "gate", nil, pauseInfo{BackendPermissionInput: []byte(`{}`)}, false},
		{"a recovery pause", "gate", nil, pauseInfo{RecoveryPause: true}, false},
		{"an approval claim", "gate", nil, pauseInfo{ApprovalClaim: &store.ToolApprovalClaim{InteractionID: "i", Token: "t"}}, false},
		{"a delegate handoff", "gate", &runState{delegateHandoffRun: &store.Run{}}, pauseInfo{}, false},
		{"an unknown node", "nowhere", nil, pauseInfo{}, false},
	} {
		if got := warmEligible(wf, c.rs, c.node, c.info); got != c.want {
			t.Errorf("%s: eligible=%v, want %v", c.name, got, c.want)
		}
	}
}

// A warm pause after a cold one: gate parks cold (bank B1 = v1), the resume
// restores B1 and mid writes v2 in the new pod, gate2 is held warm. The
// continuation adopts that pod: the run has moved past B1, which neither
// refuses it (its scratch never left the pod) nor is restored over the live
// v2 — final reads v2.
func TestWarmPause_aWarmPauseAfterAColdParkKeepsTheLiveScratch(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-warm-after-cold"
	file := func() string { return filepath.Join(f.d.scratch(), "floor.json") }
	f.x.on("mid", func(map[string]any) (map[string]any, error) {
		return map[string]any{}, os.WriteFile(file(), []byte("v2"), 0o644)
	})
	var final string
	f.x.on("final", func(map[string]any) (map[string]any, error) {
		b, err := os.ReadFile(file())
		final = string(b)
		return map[string]any{}, err
	})
	wf := editableWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "mid"}})
	if err := f.engine(wf, WithWarmHolder(&recordingHolder{take: false})).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	holder := &recordingHolder{take: true}
	if err := f.engine(wf, WithWarmHolder(holder)).Resume(ctx, runID, map[string]any{"ok": true}); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("cold resume to gate2: %v", err)
	}
	held := holder.last(t)
	r := mustLoadRun(t, f.s, runID)
	if err := f.engine(wf, WithAdoptedSandbox(held), WithInPlaceResume(InPlaceResume{ExpectedCASVersion: r.CASVersion})).Resume(ctx, runID, map[string]any{"ok": true}); err != nil {
		t.Fatalf("warm continuation past an older bank: %v", err)
	}
	if final != "v2" {
		t.Fatalf("final read %q, want the live v2 — an older bank was restored over the held pod", final)
	}
	if pods, _ := f.d.counts(); pods != 2 {
		t.Fatalf("%d pods, want 2 (the launch's, then the cold resume's, kept warm)", pods)
	}
}

// A runner that dies while it holds a run never tears its sandbox down: the
// scratch only that pod held is gone. The hold's own record makes the cold
// resume refuse that loss by name (ADR-106) instead of handing the next node
// an empty scratch — and the surface's pre-claim check lets the answer
// through while the hold may still be live.
func TestWarmPause_aHolderThatDiesLeavesALossTheColdResumeNames(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-warm-holder-dies"
	holder := &recordingHolder{take: true}
	if err := f.engine(scratchWorkflow(), WithWarmHolder(holder)).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	holder.last(t) // never adopted, never torn down: the runner died
	r := mustLoadRun(t, f.s, runID)
	if err := ValidateResumeScratch(ctx, f.s, r, scratchWorkflow(), false); err != nil {
		t.Fatalf("the surface refused an answer to a run held warm: %v", err)
	}
	if err := ResumeScratchRefusal(ctx, f.s, r, scratchWorkflow(), false); err != nil {
		t.Fatalf("the surface's forced-resume check called a held scratch lost: %v", err)
	}
	err := f.engine(scratchWorkflow()).Resume(ctx, runID, map[string]any{"ok": true})
	if !isScratchRefusal(err) {
		t.Fatalf("cold resume after the holder died: %v, want the scratch's loss refused by name", err)
	}
	if *f.report != "" {
		t.Fatalf("report ran on an empty scratch: %q", *f.report)
	}
}

// A file uploaded with the answer is an attachment the held sandbox never
// received on a store without a root (the cloud's: attachments are fetched at
// the sandbox's start). The continuation in place is refused before any
// write — the cold resume, in a sandbox that fetches it, reads it.
func TestWarmPause_anUploadWithTheAnswerResumesCold(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-warm-upload"
	s := noRootStore{f.s}
	holder := &recordingHolder{take: true}
	eng := func(opts ...EngineOption) *Engine {
		base := []EngineOption{WithLogger(iterlog.Nop()), WithWorkDir(f.work), WithSandboxDrivers(map[string]sandbox.DriverConstructor{
			"docker": func() (sandbox.Driver, error) { return f.d, nil },
		})}
		return New(scratchWorkflow(), s, f.x, append(base, opts...)...)
	}
	if err := eng(WithWarmHolder(holder)).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	held := holder.last(t)
	if err := f.s.WriteAttachment(ctx, runID, store.AttachmentRecord{Name: "gate_upload", OriginalFilename: "u.txt", MIME: "text/plain"}, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	r := mustLoadRun(t, f.s, runID)
	cont := eng(WithAdoptedSandbox(held), WithInPlaceResume(InPlaceResume{ExpectedCASVersion: r.CASVersion}))
	if err := cont.Resume(ctx, runID, map[string]any{"ok": true}); !errors.Is(err, ErrResumeSuperseded) {
		t.Fatalf("continuation with a new upload: %v, want refused to resume cold", err)
	}
	if after := mustLoadRun(t, f.s, runID); after.Status != store.RunStatusPausedWaitingHuman || after.CASVersion != r.CASVersion || cont.UnadoptedSandbox() != held {
		t.Fatalf("a refused continuation wrote or adopted: %s at %d", after.Status, after.CASVersion)
	}
}

// A deliverable a node published before the pause — an attachment for the
// gate to show — is where an uninterrupted run would have it: it never sends
// the answer down the cold path. Only an attachment created after the hold
// (an upload with the answer) does.
func TestWarmPause_aDeliverableBeforeTheGateKeepsTheContinuationWarm(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-warm-deliverable"
	s := noRootStore{f.s}
	f.x.on("measure", func(map[string]any) (map[string]any, error) {
		return map[string]any{}, f.s.WriteAttachment(ctx, runID, store.AttachmentRecord{Name: "report", OriginalFilename: "r.txt", MIME: "text/plain"}, strings.NewReader("r"))
	})
	f.x.on("report", func(map[string]any) (map[string]any, error) { return map[string]any{}, nil })
	holder := &recordingHolder{take: true}
	eng := func(opts ...EngineOption) *Engine {
		base := []EngineOption{WithLogger(iterlog.Nop()), WithWorkDir(f.work), WithSandboxDrivers(map[string]sandbox.DriverConstructor{
			"docker": func() (sandbox.Driver, error) { return f.d, nil },
		})}
		return New(scratchWorkflow(), s, f.x, append(base, opts...)...)
	}
	if err := eng(WithWarmHolder(holder)).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v", err)
	}
	r := mustLoadRun(t, f.s, runID)
	if err := eng(WithAdoptedSandbox(holder.last(t)), WithInPlaceResume(InPlaceResume{ExpectedCASVersion: r.CASVersion})).Resume(ctx, runID, map[string]any{"ok": true}); err != nil {
		t.Fatalf("continuation after a deliverable: %v, want it in place", err)
	}
}

// seqlessPauseStore reports its run_paused events without a seq.
type seqlessPauseStore struct{ *store.FilesystemRunStore }

func (s seqlessPauseStore) AppendEvent(ctx context.Context, runID string, evt store.Event) (*store.Event, error) {
	persisted, err := s.FilesystemRunStore.AppendEvent(ctx, runID, evt)
	if err == nil && persisted != nil && persisted.Type == store.EventRunPaused {
		cp := *persisted
		cp.Seq = 0
		return &cp, nil
	}
	return persisted, err
}

// A pause whose run_paused seq the store did not report is parked at once:
// no answer could be bound to it, so it is never held.
func TestWarmPause_aPauseWithNoReportedSeqParksAtOnce(t *testing.T) {
	f := newWarmFixture(t)
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.s = seqlessPauseStore{fs}
	holder := &recordingHolder{take: true}
	if err := f.engine(scratchWorkflow(), WithWarmHolder(holder)).Run(context.Background(), "run-warm-seqless", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: want ErrRunPaused, got %v", err)
	}
	if len(holder.offers) != 0 {
		t.Fatalf("a pause with no seq was offered to the holder: %+v", holder.offers[0])
	}
	if pods, shutdowns := f.d.counts(); pods != 1 || shutdowns != 1 {
		t.Fatalf("%d pod(s), %d shutdown(s), want the pause parked", pods, shutdowns)
	}
}

// A review gate waits again after each reply. Its resume ends on that pause
// with ErrRunPaused, as every resume does, so a warm continuation's next turn
// is held again: one pod across the turns, no attempt opened.
func TestWarmPause_aReviewGateRepliedWarmStaysWarm(t *testing.T) {
	f := newWarmFixture(t)
	ctx := context.Background()
	const runID = "run-warm-review"
	wf := minimalReviewWorkflow()
	wf.Sandbox = &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/iterion-sandbox:test", HostState: "none"}
	holder := &recordingHolder{take: true}
	if err := f.engine(wf, WithWarmHolder(holder)).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v, want ErrRunPaused at the review gate", err)
	}
	first := holder.last(t)
	r := mustLoadRun(t, f.s, runID)
	reply := map[string]any{reviewActionKey: reviewActionReply, reviewReplyKey: "one more look"}
	err := f.engine(wf, WithWarmHolder(holder), WithAdoptedSandbox(first), WithInPlaceResume(InPlaceResume{ExpectedCASVersion: r.CASVersion})).Resume(ctx, runID, reply)
	if !errors.Is(err, ErrRunPaused) {
		t.Fatalf("warm reply: %v, want ErrRunPaused — the gate waits again", err)
	}
	second := holder.last(t)
	if second == first || second.InteractionID() != first.InteractionID() || second.active != first.active {
		t.Fatalf("second hold %+v, want the gate's next turn, held in the same sandbox", second)
	}
	if second.PauseSeq() <= first.PauseSeq() {
		t.Fatalf("second hold names run_paused seq %d, not past the first's %d", second.PauseSeq(), first.PauseSeq())
	}
	if pods, shutdowns := f.d.counts(); pods != 1 || shutdowns != 0 {
		t.Fatalf("%d pod(s), %d shutdown(s), want one pod still up", pods, shutdowns)
	}
	resumed := eventsOf(t, f.s, runID, store.EventRunResumed)
	if len(resumed) != 1 || resumed[0].Data[ResumeInPlaceKey] != true || resumed[0].Data["attempt"] != nil {
		t.Fatalf("run_resumed %v, want one in place, no attempt", dataOf(resumed))
	}
}
