package acp

import (
	"context"
	"encoding/json"
	"testing"
)

func completed(t *testing.T) *sessionState {
	s := newSessionState("s")
	apply(t, s, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
	apply(t, s, `{"sessionUpdate":"user_message","messageId":"u","content":[{"type":"text","text":"prompt"}]}`)
	apply(t, s, `{"sessionUpdate":"agent_message","messageId":"a","content":[{"type":"text","text":"final"}]}`)
	apply(t, s, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`)
	return s
}
func TestDuplicateUserUpsertRevokesCompletion(t *testing.T) {
	s := completed(t)
	sub := &Submission{messageID: "u"}
	if _, ok := s.candidate(sub); !ok {
		t.Fatal("fixture")
	}
	apply(t, s, `{"sessionUpdate":"user_message","messageId":"u","content":[{"type":"text","text":"prompt"}]}`)
	result, ok := s.candidate(sub)
	t.Logf("identical user upsert after completion: candidate=%v text=%q", ok, result.Text)
	if !ok {
		t.Fatal("idempotent user snapshot revoked completion")
	}
}
func TestHistoricalMetadataBecomesNewOutput(t *testing.T) {
	s := completed(t)
	sub := &Submission{messageID: "u2", beginSeq: s.seq}
	apply(t, s, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
	apply(t, s, `{"sessionUpdate":"user_message","messageId":"u2","content":[]}`)
	apply(t, s, `{"sessionUpdate":"agent_message","messageId":"a","_meta":{"label":"historic"}}`)
	apply(t, s, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`)
	r, ok := s.candidate(sub)
	t.Logf("second turn without assistant content: candidate=%v text=%q", ok, r.Text)
	if r.Text != "" {
		t.Fatal("historic text attributed to new turn")
	}
}
func TestFirstWaitCallerCannotMutateCachedUsage(t *testing.T) {
	s := completed(t)
	s.Usage = Entity{"cost": json.RawMessage(`{"amount":1,"currency":"USD"}`)}
	c := &Client{sessions: map[string]*sessionState{"s": s}}
	sub := &Submission{client: c, sessionID: "s", messageID: "u"}
	s.submission = sub
	r, err := sub.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r.Usage["cost"] = json.RawMessage(`{"amount":999,"currency":"USD"}`)
	r2, err := sub.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if string(r2.Usage["cost"]) != `{"amount":1,"currency":"USD"}` {
		t.Fatalf("caller altered cached billing: %s", r2.Usage["cost"])
	}
}
func TestPrecreatedEmptyMessageAfterBeginIsAllowed(t *testing.T) {
	s := newSessionState("s")
	sub := &Submission{messageID: "u", beginSeq: s.seq}
	apply(t, s, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
	apply(t, s, `{"sessionUpdate":"agent_message","messageId":"a"}`)
	apply(t, s, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`)
	apply(t, s, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"new"}}`)
	apply(t, s, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`)
	r, ok := s.candidate(sub)
	if !ok || r.Text != "new" {
		t.Fatal("valid precreated message refused")
	}
}

func TestRepeatedAssistantSnapshotDoesNotEraseCompletedOutput(t *testing.T) {
	s := completed(t)
	sub := &Submission{messageID: "u"}
	apply(t, s, `{"sessionUpdate":"agent_message","messageId":"a","content":[{"text":"final","type":"text"}]}`)
	result, ok := s.candidate(sub)
	if !ok || result.Text != "final" {
		t.Fatal("semantically identical assistant snapshot erased completed output")
	}
}

func TestDistinctLargeIntegersAreNotAnIdenticalSnapshot(t *testing.T) {
	if sameJSON(json.RawMessage(`{"revision":9007199254740992}`), json.RawMessage(`{"revision":9007199254740993}`)) {
		t.Fatal("distinct revisions collapsed through float64")
	}
}
