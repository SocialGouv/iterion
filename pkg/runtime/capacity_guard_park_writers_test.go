package runtime

import (
	"context"
	"errors"
	"testing"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/store"
)

// parkHookRecorder records each park the hook hears.
type parkHookRecorder struct {
	codes    []store.FailureCode
	returned []error
}

func (r *parkHookRecorder) hook(_ context.Context, code store.FailureCode, returned error) {
	r.codes = append(r.codes, code)
	r.returned = append(r.returned, returned)
}

// Two park writers outside the node loop write failed_resumable on the
// engine's own run: a resume whose pause handoff did not complete, which the
// runner re-offers, and a failed restoration of child resources, which it
// acks. Each fires the park hook once, with the code it wrote and the error it
// returns, so the hook's caller judges the park as the delivery will. Red when
// either writes its park without the hook, or hands it another error than the
// one it returns.
func TestOnResumableParkFiresForThePauseHandoffAndTheResourceRestorePark(t *testing.T) {
	ctx := context.Background()
	for _, which := range []string{"pause handoff", "resource restore"} {
		t.Run(which, func(t *testing.T) {
			s := tmpStore(t)
			run := claimedPauseHandoffRun(t, s)
			rec := &parkHookRecorder{}
			e := &Engine{store: s, logger: iterlog.Nop(), onResumablePark: rec.hook}
			var returned error
			wantCode := store.FailureInterrupted
			if which == "pause handoff" {
				returned = e.parkResumePauseHandoff(ctx, run, errors.New("runtime: load interaction: store blip"))
			} else {
				wantCode = store.FailureResourceRestore
				returned = e.recordResourceRestoreFailure(ctx, "r", errors.New("restore: rename failed"))
			}
			after, err := s.LoadRun(ctx, "r")
			if err != nil || after.Status != store.RunStatusFailedResumable || after.FailureCode != wantCode {
				t.Fatalf("run = %v / %v (err %v), want failed_resumable / %s", after.Status, after.FailureCode, err, wantCode)
			}
			if len(rec.codes) != 1 || rec.codes[0] != wantCode {
				t.Fatalf("park hook heard %v, want one %s", rec.codes, wantCode)
			}
			if rec.returned[0] != returned {
				t.Fatalf("park hook got %v, want the error the writer returns (%v)", rec.returned[0], returned)
			}
		})
	}
}

// A park that did not land fires no hook: a pause handoff whose run was
// cancelled in the meantime writes nothing, and a restoration failure whose
// status write failed leaves the run as it was. Red when either writer fires
// the hook whatever its write did.
func TestOnResumableParkIsSilentWhenThePauseHandoffOrTheRestoreParkDidNotLand(t *testing.T) {
	ctx := context.Background()
	t.Run("pause handoff over a cancelled run", func(t *testing.T) {
		s := tmpStore(t)
		run := claimedPauseHandoffRun(t, s)
		if err := s.UpdateRunStatusCoded(ctx, "r", store.RunStatusCancelled, "operator", store.FailureCancelled); err != nil {
			t.Fatal(err)
		}
		rec := &parkHookRecorder{}
		e := &Engine{store: s, logger: iterlog.Nop(), onResumablePark: rec.hook}
		_ = e.parkResumePauseHandoff(ctx, run, errors.New("runtime: load interaction: store blip"))
		if after, err := s.LoadRun(ctx, "r"); err != nil || after.Status != store.RunStatusCancelled {
			t.Fatalf("run = %v (err %v), want it still cancelled", after.Status, err)
		}
		if len(rec.codes) != 0 {
			t.Fatalf("park hook heard %v on a handoff park that did not land", rec.codes)
		}
	})
	t.Run("restore failure on a run the store cannot write", func(t *testing.T) {
		rec := &parkHookRecorder{}
		e := &Engine{store: tmpStore(t), logger: iterlog.Nop(), onResumablePark: rec.hook}
		_ = e.recordResourceRestoreFailure(ctx, "missing", errors.New("restore: rename failed"))
		if len(rec.codes) != 0 {
			t.Fatalf("park hook heard %v on a restore park whose write failed", rec.codes)
		}
	})
}

// claimedPauseHandoffRun is a run "r" paused on a human gate, then claimed
// by a resume that carries a pause handoff.
func claimedPauseHandoffRun(t *testing.T, s store.RunStore) *store.Run {
	t.Helper()
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "r", "wf", nil); err != nil {
		t.Fatal(err)
	}
	questions := map[string]any{"confirm": "Continue?"}
	if err := s.PauseRun(ctx, "r", &store.Checkpoint{NodeID: "gate", InteractionID: "question", InteractionQuestions: questions}); err != nil {
		t.Fatal(err)
	}
	run, err := s.LoadRun(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	handoff := &store.ResumePauseHandoff{ID: "h1", NodeID: "gate", InteractionID: "question", InteractionQuestions: questions}
	if _, err := store.AsCodemodeQuotaResumeClaimer(s).ClaimResumeWithCodemodeQuota(ctx, "r", store.CodemodeQuotaResumeClaim{
		ExpectedStatus: run.Status, ExpectedVersion: run.CASVersion, PauseHandoff: handoff,
	}, store.CodemodeScratchLimits{Entries: 1}); err != nil {
		t.Fatal(err)
	}
	if run, err = s.LoadRun(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	return run
}
