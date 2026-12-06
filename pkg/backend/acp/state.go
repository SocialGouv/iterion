package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
)

// SchemaCommit pins the v2 Preview schema that this client was built against.
const SchemaCommit = "69b215b69a45d4fad91a767aefe0cd3cbda7b8bb"
const SchemaSHA256 = "3a0c7df66747cde76f628e65ef9647bda4f59e2014427c03b253a7280c31f4e5"

// Entity preserves optional fields and unknown metadata. Maps returned by
// Snapshot are detached from the reducer; callers cannot mutate its state.
type Entity map[string]json.RawMessage

type Snapshot struct {
	StateReport     Entity            `json:"stateReport,omitempty"`
	SessionID       string            `json:"sessionId"`
	State           string            `json:"state"`
	StopReason      string            `json:"stopReason,omitempty"`
	BackgroundKnown bool              `json:"backgroundKnown"`
	Background      []json.RawMessage `json:"background,omitempty"`
	Messages        map[string]Entity `json:"messages"`
	MessageOrder    []string          `json:"messageOrder"`
	Tools           map[string]Entity `json:"tools"`
	Usage           Entity            `json:"usage"`
	ConfigOptions   json.RawMessage   `json:"configOptions,omitempty"`
	ReplayComplete  bool              `json:"replayComplete"`
	PendingRequests int               `json:"pendingRequests"`
}

type sessionState struct {
	firstSeen  map[string]uint64
	contentSeq map[string]uint64
	Snapshot
	seq             uint64
	activeSeq       uint64
	idleSeq         uint64
	submission      *Submission
	resuming        bool
	replayRequested bool
	replayMarkerSeq uint64
	stateSeq        uint64
}

func newSessionState(id string) *sessionState {
	return &sessionState{Snapshot: Snapshot{SessionID: id, State: "unknown", Messages: make(map[string]Entity), Tools: make(map[string]Entity), Usage: make(Entity)}, firstSeen: make(map[string]uint64), contentSeq: make(map[string]uint64)}
}
func clone[T any](v T) T {
	raw, _ := json.Marshal(v)
	var copy T
	_ = json.Unmarshal(raw, &copy)
	return copy
}
func stringField(e Entity, k string) string { var s string; _ = json.Unmarshal(e[k], &s); return s }
func isNull(raw json.RawMessage) bool       { return strings.TrimSpace(string(raw)) == "null" }
func patch(dst, src Entity) {
	for k, v := range src {
		if k == "sessionUpdate" {
			continue
		}
		if k == "_meta" && !isNull(v) {
			var old, next Entity
			_ = json.Unmarshal(dst[k], &old)
			_ = json.Unmarshal(v, &next)
			if old == nil {
				old = make(Entity)
			}
			for name, value := range next {
				if isNull(value) {
					delete(old, name)
				} else {
					old[name] = value
				}
			}
			dst[k], _ = json.Marshal(old)
		} else if isNull(v) {
			delete(dst, k)
		} else {
			dst[k] = v
		}
	}
}
func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	decode := func(raw json.RawMessage, target *any) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		return d.Decode(target)
	}
	if len(a) > 0 && decode(a, &x) != nil {
		return false
	}
	if len(b) > 0 && decode(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}
func appendContent(dst Entity, content json.RawMessage) error {
	if len(content) == 0 || isNull(content) {
		return ErrProtocol
	}
	var block map[string]json.RawMessage
	if json.Unmarshal(content, &block) != nil || stringField(block, "type") == "" {
		return ErrProtocol
	}
	var blocks []json.RawMessage
	_ = json.Unmarshal(dst["content"], &blocks)
	// Chunks have no sequence ID in the pinned schema. Equal chunks can be
	// legitimate repeated text, so never deduplicate them by value.
	blocks = append(blocks, content)
	dst["content"], _ = json.Marshal(blocks)
	return nil
}
func (s *sessionState) update(raw json.RawMessage) error {
	var u Entity
	if json.Unmarshal(raw, &u) != nil {
		return ErrProtocol
	}
	kind := stringField(u, "sessionUpdate")
	if kind == "" {
		return ErrProtocol
	}
	s.seq++
	switch kind {
	case "state_update":
		state := stringField(u, "state")
		if state == "" {
			return ErrProtocol
		}
		s.StateReport = clone(u)
		s.State = state
		s.StopReason = stringField(u, "stopReason")
		s.stateSeq = s.seq
		s.Background = nil
		s.BackgroundKnown = false
		if b, ok := u["background"]; ok && !isNull(b) {
			if json.Unmarshal(b, &s.Background) == nil {
				s.BackgroundKnown = true
			}
		}
		if state == "running" || state == "requires_action" {
			s.activeSeq = s.seq
		}
		if state == "idle" {
			s.idleSeq = s.seq
		}
	case "replay_complete":
		if !s.resuming || !s.replayRequested || s.ReplayComplete {
			return errors.New("acp: unexpected replay marker")
		}
		s.ReplayComplete = true
		s.replayMarkerSeq = s.seq
	case "user_message", "agent_message", "agent_thought", "session_message", "user_message_chunk", "agent_message_chunk", "agent_thought_chunk", "session_message_chunk":
		id := stringField(u, "messageId")
		if id == "" {
			return ErrProtocol
		}
		base := strings.TrimSuffix(kind, "_chunk")
		key := base + ":" + id
		e, ok := s.Messages[key]
		if !ok {
			e = make(Entity)
			s.Messages[key] = e
			s.MessageOrder = append(s.MessageOrder, key)
			s.firstSeen[key] = s.seq
		}
		contentChanged := false
		if raw, exists := u["content"]; exists {
			contentChanged = !sameJSON(e["content"], raw)
		}
		if strings.HasSuffix(kind, "_chunk") {
			contentChanged = true
			if err := appendContent(e, u["content"]); err != nil {
				return err
			}
		} else {
			patch(e, u)
		}
		if contentChanged {
			s.contentSeq[key] = s.seq
		}
	case "tool_call_update", "tool_call_content_chunk":
		id := stringField(u, "toolCallId")
		if id == "" {
			return ErrProtocol
		}
		e, ok := s.Tools[id]
		if !ok {
			e = make(Entity)
			s.Tools[id] = e
		}
		if kind == "tool_call_content_chunk" {
			if err := appendContent(e, u["content"]); err != nil {
				return err
			}
		} else {
			patch(e, u)
		}
	case "usage_update":
		// used is context occupancy, NOT billed input tokens. cost is cumulative,
		// so replays/upserts replace it; they do not add another invoice.
		patch(s.Usage, u)
	case "config_option_update":
		s.ConfigOptions = u["configOptions"]
	}
	return nil
}

// Candidate is an observed foreground completion, NOT an admitted workflow
// Result. Output/schema, accounting, tool policy and durable ownership still
// need qualification before a production backend can return it as success.
type Candidate struct {
	MessageID  string `json:"messageId"`
	Text       string `json:"text"`
	StopReason string `json:"stopReason"`
	// Usage is the raw session snapshot: cost is cumulative, used is context
	// occupancy. Neither is a bill for this turn. A backend must reconcile
	// cumulative costs against a persisted baseline, including auxiliary work.
	Usage Entity `json:"usage"`
}

func textOf(entity Entity) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(entity["content"], &blocks)
	var text strings.Builder
	for _, b := range blocks {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	return text.String()
}
func (s *sessionState) candidate(sub *Submission) (Candidate, bool) {
	if sub.cancelSending || sub.messageID == "" || s.resuming || s.PendingRequests != 0 || s.State != "idle" || s.StopReason == "" || !s.BackgroundKnown || len(s.Background) != 0 {
		return Candidate{}, false
	}
	userSeq := s.firstSeen["user_message:"+sub.messageID]
	if s.activeSeq <= sub.beginSeq || userSeq <= sub.beginSeq || s.idleSeq <= s.activeSeq || s.idleSeq <= userSeq {
		return Candidate{}, false
	}
	result := Candidate{MessageID: sub.messageID, StopReason: s.StopReason, Usage: clone(s.Usage)}
	// Only a message updated after this submission's echo can be its output.
	// More general multi-writer/session attribution is deliberately not offered.
	for _, key := range s.MessageOrder {
		if strings.HasPrefix(key, "agent_message:") && s.firstSeen[key] > sub.beginSeq && s.contentSeq[key] > userSeq && s.contentSeq[key] < s.idleSeq {
			result.Text = textOf(s.Messages[key])
		}
	}
	return result, true
}
