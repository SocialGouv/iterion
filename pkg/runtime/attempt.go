package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/SocialGouv/iterion/pkg/store"
)

func (e *Engine) recordAttempt(ctx context.Context, runID string, data map[string]any, cause *store.AttemptCause) (map[string]any, error) {
	st := store.AsAttemptStore(e.store)
	if st == nil {
		return data, nil
	}
	source := e.workflow.SourceSnapshot
	// Only the compiler can bind bytes to an IR. Re-reading FilePath here
	// would promote a later edit to authoritative history for an older IR.

	a, err := st.RecordAttempt(ctx, runID, &store.AttemptSnapshot{
		StartedAt: time.Now().UTC(), WorkflowHash: e.workflowHash,
		Source: source, Budget: e.effectiveBudgetSnapshot(), Cause: cause,
	})
	if err != nil {
		return nil, fmt.Errorf("persist attempt provenance: %w", err)
	}
	out := make(map[string]any, len(data)+1)
	for k, v := range data {
		out[k] = v
	}
	out["attempt"] = a
	return out, nil
}

// attemptCause is the cause of the attempt an event opens: a launch's, or
// the one markResumed holds for the resume (pendingAttemptCause). It is read
// there, and not off the event's data, which is scrubbed on its way out: a
// durable record keeps the producer's cause, ids included.
func (e *Engine) attemptCause(typ store.EventType) *store.AttemptCause {
	if typ == store.EventRunStarted {
		return &store.AttemptCause{Kind: store.AttemptStarted}
	}
	if typ == store.EventRunResumed && e.pendingAttemptCause != nil {
		c := *e.pendingAttemptCause
		return &c
	}
	return nil
}

// attemptCauseData is c in the JSON shape event data carries.
func attemptCauseData(c store.AttemptCause) (map[string]any, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("runtime: encode the resume's cause: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("runtime: encode the resume's cause: %w", err)
	}
	return out, nil
}
