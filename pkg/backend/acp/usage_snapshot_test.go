package acp

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestCandidateUsageRetainsCumulativeSessionSemantics(t *testing.T) {
	state := newSessionState("s")
	var first Candidate
	for i, cost := range []float64{0.25, 0.75} {
		sub := &Submission{beginSeq: state.seq, messageID: fmt.Sprintf("u%d", i)}
		apply(t, state, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
		apply(t, state, fmt.Sprintf(`{"sessionUpdate":"user_message","messageId":"u%d","content":[]}`, i))
		apply(t, state, fmt.Sprintf(`{"sessionUpdate":"usage_update","used":%d,"cost":{"amount":%g,"currency":"USD"}}`, 100-i*20, cost))
		apply(t, state, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`)
		candidate, ok := state.candidate(sub)
		if !ok {
			t.Fatal("fixture did not complete")
		}
		var value struct {
			Amount float64 `json:"amount"`
		}
		if err := json.Unmarshal(candidate.Usage["cost"], &value); err != nil {
			t.Fatal(err)
		}
		if value.Amount != cost {
			t.Fatalf("raw cumulative cost changed: %g", value.Amount)
		}
		if i == 0 {
			first = candidate
		}
	}
	if string(first.Usage["cost"]) != `{"amount":0.25,"currency":"USD"}` {
		t.Fatal("second turn changed earlier snapshot")
	}
	if string(state.Usage["used"]) != "80" {
		t.Fatal("context occupancy was treated as billed tokens")
	}
	t.Log("turn cost snapshots: 0.25 then 0.75 USD (cumulative); context occupancy: 100 then 80")
}
