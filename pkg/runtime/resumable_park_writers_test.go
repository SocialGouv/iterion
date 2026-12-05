package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/store"
)

// lockedParkRecorder is a park hook that keeps what it heard under a lock:
// a resume's node loop runs on its own goroutines.
type lockedParkRecorder struct {
	mu       sync.Mutex
	codes    []store.FailureCode
	returned []error
	events   []string
}

func (h *lockedParkRecorder) option() EngineOption {
	return WithOnResumablePark(func(_ context.Context, code store.FailureCode, returned error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.codes = append(h.codes, code)
		h.returned = append(h.returned, returned)
	})
}

func (h *lockedParkRecorder) heard() ([]store.FailureCode, []error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]store.FailureCode(nil), h.codes...), append([]error(nil), h.returned...)
}

// The failure of an exact tool approval, after a resume, parks the run
// through FailOwnedToolApproval — a park written under another name than
// FailRunResumable. The hook hears it like every other park, with the code
// written and the error the engine returns (#3925): the runner's hold
// starts at the park, not after the engine's own post-steps. Red when this
// park writes without firing the hook, or hands it another error than the
// one Resume returns.
func TestOnResumableParkFiresForAFailedApprovalReinvocation(t *testing.T) {
	s := tmpStore(t)
	hook := &lockedParkRecorder{}
	x := newStubExecutor()
	calls := 0
	x.on("worker", func(_ map[string]any) (map[string]any, error) {
		calls++
		if calls == 1 {
			return nil, &model.ErrNeedsInteraction{
				NodeID:          "worker",
				Questions:       map[string]any{"approval": "allow `rm -rf` in the sandbox?"},
				SessionID:       "session-approval",
				Backend:         delegate.BackendClaw,
				PermissionInput: json.RawMessage(`{"tool":"bash"}`),
			}
		}
		return nil, errors.New("the harness answered 502")
	})
	const id = "park-hook-approval"
	wf := interactionWorkflow(ir.InteractionHuman)
	if err := New(wf, s, x, hook.option()).Run(context.Background(), id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run: %v, want the approval pause", err)
	}
	if codes, _ := hook.heard(); len(codes) != 0 {
		t.Fatalf("the park hook heard %v on a pause — a pause parks nothing", codes)
	}

	// The operator denies; the re-invocation that carries the denial fails.
	runErr := New(wf, s, x, hook.option()).Resume(context.Background(), id, map[string]any{delegate.AskUserQuestionKey: "no"})
	codes, returned := hook.heard()
	if len(codes) != 1 {
		t.Fatalf("the park hook heard %v (resume returned %v), want the one park of the failed re-invocation", codes, runErr)
	}
	var rt *RuntimeError
	if !errors.As(runErr, &rt) {
		t.Fatalf("Resume returned %v, want a *RuntimeError", runErr)
	}
	if returned[0] != error(rt) {
		t.Fatalf("the park hook got %v, want the *RuntimeError Resume returns (%v)", returned[0], runErr)
	}
	run, err := s.LoadRun(context.Background(), id)
	if err != nil || run == nil {
		t.Fatalf("load the run: %v", err)
	}
	if run.Status != store.RunStatusFailedResumable || run.FailureCode != codes[0] || codes[0] != rt.Code {
		t.Fatalf("run = %s/%s, hook heard %s, Resume returned %s — want one park, the same code everywhere", run.Status, run.FailureCode, codes[0], rt.Code)
	}
}

// A prepared run stopped before its first node by a drain parks
// failed_resumable through stopPreparedSnapshot, a write no other path
// makes. The engine wires its park hook into the stop (#3925), so the hook
// hears that park like every other, with the code written and the error the
// entry returns. A plain cancel parks nothing and fires nothing. Red when
// the stop parks without the hook, when the entry leaves it unwired, or
// when the hook hears a cancel.
func TestOnResumableParkFiresForAPreparedRunStoppedByADrain(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cause      error
		wantStatus store.RunStatus
		wantCode   store.FailureCode
		wantErr    error
	}{
		{"a drain parks the run and fires the hook", ErrRunInterrupted, store.RunStatusFailedResumable, store.FailureInterrupted, ErrRunInterrupted},
		{"a plain cancel parks nothing", nil, store.RunStatusCancelled, "", ErrRunCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := preparedFixture(t)
			hook := &lockedParkRecorder{}
			e := admissionSnapshotEngine(t, s, nil, new(int))
			e.onResumablePark = func(_ context.Context, code store.FailureCode, returned error) {
				hook.mu.Lock()
				defer hook.mu.Unlock()
				hook.codes = append(hook.codes, code)
				hook.returned = append(hook.returned, returned)
			}
			ctx, cancel := context.WithCancelCause(p.Context)
			defer cancel(nil)
			cancel(tc.cause)
			runErr := e.RunPrepared(ctx, "run", nil, p)
			codes, returned := hook.heard()
			run, err := s.FilesystemRunStore.LoadRun(t.Context(), "run")
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != tc.wantStatus || !errors.Is(runErr, tc.wantErr) {
				t.Fatalf("run = %s, entry returned %v; want %s and %v", run.Status, runErr, tc.wantStatus, tc.wantErr)
			}
			if tc.wantCode == "" {
				if len(codes) != 0 {
					t.Fatalf("the park hook heard %v on a cancel — a cancel is no park", codes)
				}
				return
			}
			if len(codes) != 1 || codes[0] != tc.wantCode || run.FailureCode != tc.wantCode {
				t.Fatalf("the park hook heard %v, the run reads %s; want one %s", codes, run.FailureCode, tc.wantCode)
			}
			if !errors.Is(returned[0], tc.wantErr) {
				t.Fatalf("the park hook got %v, want the error the entry returns (%v)", returned[0], runErr)
			}
		})
	}
}

// eventOrderProbe records when the park's run_failed event reaches the
// store, beside when the park hook runs: the two writes share one budget.
type eventOrderProbe struct {
	store.RunStore
	order *lockedParkRecorder
}

// Unwrap lets the store's capability lookups reach the store underneath.
func (p *eventOrderProbe) Unwrap() store.RunStore { return p.RunStore }

func (p *eventOrderProbe) AppendEvent(ctx context.Context, runID string, evt store.Event) (*store.Event, error) {
	p.order.mu.Lock()
	p.order.events = append(p.order.events, string(evt.Type))
	p.order.mu.Unlock()
	return p.RunStore.AppendEvent(ctx, runID, evt)
}

// A park whose event and hook share one write budget announces first: the
// hook runs once run_failed is written, so a slow hold cannot cost the run
// its event (#3925). Red when either park fires the hook before its event.
func TestOnResumableParkRunsAfterTheParksRunFailedEvent(t *testing.T) {
	for _, which := range []string{"pause handoff", "sandbox start"} {
		t.Run(which, func(t *testing.T) {
			s := tmpStore(t)
			rec := &lockedParkRecorder{}
			probe := &eventOrderProbe{RunStore: s, order: rec}
			e := &Engine{store: probe, logger: iterlog.Nop(), onResumablePark: func(_ context.Context, code store.FailureCode, returned error) {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				rec.codes = append(rec.codes, code)
				rec.events = append(rec.events, "hook")
			}}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			var err error
			switch which {
			case "pause handoff":
				run := claimedPauseHandoffRun(t, s)
				err = e.parkResumePauseHandoff(ctx, run, errors.New("runtime: load interaction: store blip"))
			case "sandbox start":
				if _, err = s.CreateRun(ctx, "r", "wf", nil); err != nil {
					t.Fatal(err)
				}
				if err = s.UpdateRunStatus(ctx, "r", store.RunStatusRunning, ""); err != nil {
					t.Fatal(err)
				}
				cancel(ErrRunInterrupted)
				err = e.parkResumeSandboxFailure(ctx, "r", nil, "a", context.Canceled)
			}
			after, loadErr := s.LoadRun(t.Context(), "r")
			if loadErr != nil || after.Status != store.RunStatusFailedResumable {
				t.Fatalf("run = %v (err %v, park err %v), want failed_resumable", after, loadErr, err)
			}
			rec.mu.Lock()
			got := append([]string(nil), rec.events...)
			codes := append([]store.FailureCode(nil), rec.codes...)
			rec.mu.Unlock()
			if len(codes) != 1 || strings.Join(got, ",") != string(store.EventRunFailed)+",hook" {
				t.Fatalf("writes in order: %v, hook heard %v; want run_failed written, then the hook", got, codes)
			}
		})
	}
}
