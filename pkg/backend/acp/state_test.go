package acp

import (
	"bufio"
	"encoding/json"
	"os"
	"testing"
)

func TestQ02AcknowledgementAndIdleAreNotCompletion(t *testing.T) {
	f, err := os.Open("testdata/q02-completion.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	state := newSessionState("s")
	var sub *Submission
	scanner := bufio.NewScanner(f)
	for line := 1; scanner.Scan(); line++ {
		var step struct {
			Op        string          `json:"op"`
			Update    json.RawMessage `json:"update"`
			MessageID string          `json:"messageId"`
			Candidate bool            `json:"candidate"`
			Text      string          `json:"text"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &step); err != nil {
			t.Fatal(err)
		}
		switch step.Op {
		case "begin":
			sub = &Submission{beginSeq: state.seq}
		case "ack":
			sub.messageID = step.MessageID
		case "update":
			if err := state.update(step.Update); err != nil {
				t.Fatalf("line %d: %v", line, err)
			}
		}
		if sub != nil {
			result, ok := state.candidate(sub)
			if ok != step.Candidate || (ok && result.Text != step.Text) {
				t.Fatalf("line %d candidate=%v text=%q", line, ok, result.Text)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
}
func apply(t *testing.T, s *sessionState, raw string) {
	t.Helper()
	if err := s.update(json.RawMessage(raw)); err != nil {
		t.Fatal(err)
	}
}
func TestQ03PatchesReplaceAndChunksAreNotDeduplicatedByText(t *testing.T) {
	s := newSessionState("s")
	apply(t, s, `{"sessionUpdate":"agent_message","messageId":"a","content":[{"type":"text","text":"old"}],"_meta":{"keep":1,"drop":2,"nested":{"old":1}}}`)
	apply(t, s, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"ha"}}`)
	apply(t, s, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"ha"}}`)
	if textOf(s.Messages["agent_message:a"]) != "oldhaha" {
		t.Fatal("identical chunks were lost")
	}
	apply(t, s, `{"sessionUpdate":"agent_message","messageId":"a","_meta":{"drop":null,"nested":{"new":2}}}`)
	if textOf(s.Messages["agent_message:a"]) != "oldhaha" {
		t.Fatal("omission erased content")
	}
	var meta Entity
	_ = json.Unmarshal(s.Messages["agent_message:a"]["_meta"], &meta)
	if len(meta) != 2 || string(meta["nested"]) != `{"new":2}` {
		t.Fatalf("wrong metadata patch: %s", s.Messages["agent_message:a"]["_meta"])
	}
	for range 2 {
		apply(t, s, `{"sessionUpdate":"agent_message","messageId":"a","content":[{"type":"text","text":"snapshot"}]}`)
	}
	if len(s.MessageOrder) != 1 || textOf(s.Messages["agent_message:a"]) != "snapshot" {
		t.Fatal("snapshot appended")
	}
	apply(t, s, `{"sessionUpdate":"agent_message","messageId":"a","content":null,"_meta":null}`)
	if textOf(s.Messages["agent_message:a"]) != "" || len(s.Messages["agent_message:a"]["_meta"]) != 0 {
		t.Fatal("null did not clear")
	}
	for range 2 {
		apply(t, s, `{"sessionUpdate":"usage_update","used":10,"size":100,"cost":{"amount":0.25,"currency":"USD"}}`)
	}
	apply(t, s, `{"sessionUpdate":"usage_update","used":11,"size":100}`)
	if string(s.Usage["cost"]) != `{"amount":0.25,"currency":"USD"}` {
		t.Fatal("cost omitted/doubled")
	}
	apply(t, s, `{"sessionUpdate":"usage_update","used":11,"size":100,"cost":null}`)
	if len(s.Usage["cost"]) != 0 {
		t.Fatal("unknown cost became known")
	}
}
func TestQ03ReplayMarkerAndStaleIdleCannotCompleteSubmission(t *testing.T) {
	s := newSessionState("s")
	s.resuming = true
	s.replayRequested = true
	apply(t, s, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
	apply(t, s, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`)
	apply(t, s, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`)
	apply(t, s, `{"sessionUpdate":"replay_complete"}`)
	if _, ok := s.candidate(&Submission{messageID: "u"}); ok {
		t.Fatal("replay completed a live submission")
	}
	if s.stateSeq > s.replayMarkerSeq {
		t.Fatal("historical state became current")
	}
	if err := s.update(json.RawMessage(`{"sessionUpdate":"replay_complete"}`)); err == nil {
		t.Fatal("duplicate marker accepted")
	}
}
