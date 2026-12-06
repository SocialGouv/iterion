package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"unicode/utf8"
)

var ErrUnsupported = errors.New("acp: required capability unsupported")
var ErrAlreadyInserted = errors.New("acp: prompt already inserted; no new result attributed")
var ErrBusy = errors.New("acp: session already has an unresolved submission")
var ErrIndeterminate = errors.New("acp: submission outcome indeterminate; do not retry automatically")

type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}
type InitializeResponse struct {
	ProtocolVersion int             `json:"protocolVersion"`
	Info            Implementation  `json:"info"`
	Capabilities    Entity          `json:"capabilities"`
	AuthMethods     json.RawMessage `json:"authMethods,omitempty"`
}
type SessionRequest struct {
	Cwd          string            `json:"cwd"`
	MCPServers   []json.RawMessage `json:"mcpServers,omitempty"`
	SystemPrompt json.RawMessage   `json:"systemPrompt,omitempty"`
	Meta         Entity            `json:"_meta,omitempty"`
}
type SessionResponse struct {
	SessionID     string          `json:"sessionId"`
	ConfigOptions json.RawMessage `json:"configOptions,omitempty"`
}
type ClientOptions struct {
	MaxFrameBytes int
	Request       Handler
}

type Client struct {
	conn         *Conn
	mu           sync.Mutex
	initialized  bool
	initializing bool
	info         InitializeResponse
	sessions     map[string]*sessionState
	changed      chan struct{}
	handler      Handler
}

func NewClient(stream io.ReadWriteCloser, options ClientOptions) *Client {
	c := &Client{sessions: make(map[string]*sessionState), changed: make(chan struct{}), handler: options.Request}
	c.conn = NewConn(stream, ConnOptions{MaxFrameBytes: options.MaxFrameBytes, Notify: c.notification, Request: c.request, RequestStarted: c.requestStarted})
	return c
}
func (c *Client) Close() error { return c.conn.Close() }
func (c *Client) signal()      { close(c.changed); c.changed = make(chan struct{}) }
func (c *Client) session(id string) *sessionState {
	s := c.sessions[id]
	if s == nil {
		s = newSessionState(id)
		c.sessions[id] = s
	}
	return s
}
func (c *Client) notification(method string, params json.RawMessage) error {
	if method != "session/update" {
		return nil
	}
	var n struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &n) != nil || n.SessionID == "" {
		return ErrProtocol
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.session(n.SessionID).update(n.Update)
	c.signal()
	return err
}
func (c *Client) requestStarted(_ string, params json.RawMessage) func(error) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(params, &p)
	if p.SessionID == "" {
		return nil
	}
	c.mu.Lock()
	c.session(p.SessionID).PendingRequests++
	c.signal()
	c.mu.Unlock()
	return func(err error) {
		if err != nil {
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.session(p.SessionID).PendingRequests--
		c.signal()
	}
}
func (c *Client) request(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	if c.handler != nil {
		return c.handler(ctx, method, params)
	}
	if method == "session/request_permission" {
		return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}, nil
	}
	return nil, &RPCError{Code: -32601, Message: "Method not found"}
}

func (c *Client) Initialize(ctx context.Context) (InitializeResponse, error) {
	c.mu.Lock()
	if c.initialized || c.initializing {
		c.mu.Unlock()
		return InitializeResponse{}, errors.New("acp: connection already initialized or initializing")
	}
	c.initializing = true
	c.mu.Unlock()
	var response InitializeResponse
	err := c.conn.Call(ctx, "initialize", map[string]any{"protocolVersion": 2, "info": Implementation{Name: "iterion-acp", Version: "1"}, "capabilities": map[string]any{}}, &response)
	if err == nil {
		raw := response.Capabilities["session"]
		var session Entity
		if response.ProtocolVersion != 2 || response.Info.Name == "" || !capabilityObject(raw) || json.Unmarshal(raw, &session) != nil {
			err = ErrUnsupported
		}
	}
	c.mu.Lock()
	c.initializing = false
	if err == nil {
		c.initialized = true
		c.info = clone(response)
	}
	c.mu.Unlock()
	if err != nil {
		_ = c.Close()
	}
	return response, err
}
func capabilityObject(raw json.RawMessage) bool {
	var obj Entity
	return len(raw) > 0 && !isNull(raw) && json.Unmarshal(raw, &obj) == nil && obj != nil
}
func (c *Client) validateSession(req SessionRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.initialized {
		return ErrUnsupported
	}
	if !filepath.IsAbs(req.Cwd) {
		return errors.New("acp: session cwd must be absolute")
	}
	var capabilities Entity
	_ = json.Unmarshal(c.info.Capabilities["session"], &capabilities)
	if len(req.SystemPrompt) > 0 && !isNull(req.SystemPrompt) {
		if raw := capabilities["systemPrompt"]; !capabilityObject(raw) {
			return ErrUnsupported
		}
		var prompt struct {
			Mode    string `json:"mode"`
			Content []struct {
				Type string  `json:"type"`
				Text *string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(req.SystemPrompt, &prompt) != nil {
			return ErrProtocol
		}
		if prompt.Mode == "" || len(prompt.Content) == 0 {
			return ErrProtocol
		}
		for _, b := range prompt.Content {
			if b.Type != "text" || b.Text == nil {
				return ErrUnsupported
			}
		}
		if prompt.Mode != "append" {
			var sp struct {
				Modes Entity `json:"mode"`
			}
			_ = json.Unmarshal(capabilities["systemPrompt"], &sp)
			if raw := sp.Modes[prompt.Mode]; !capabilityObject(raw) {
				return ErrUnsupported
			}
		}
	}
	var mcp Entity
	_ = json.Unmarshal(capabilities["mcp"], &mcp)
	for _, raw := range req.MCPServers {
		var server struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		}
		if json.Unmarshal(raw, &server) != nil {
			return ErrProtocol
		}
		if cap := mcp[server.Type]; !capabilityObject(cap) {
			return ErrUnsupported
		}
		if server.Type == "stdio" && !filepath.IsAbs(server.Command) {
			return errors.New("acp: MCP command must be absolute")
		}
	}
	return nil
}
func (c *Client) NewSession(ctx context.Context, req SessionRequest) (SessionResponse, error) {
	if err := c.validateSession(req); err != nil {
		return SessionResponse{}, err
	}
	var response SessionResponse
	err := c.conn.callObserved(ctx, "session/new", req, &response, func(raw json.RawMessage) error {
		var r SessionResponse
		if json.Unmarshal(raw, &r) != nil || r.SessionID == "" {
			return ErrProtocol
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		state := c.session(r.SessionID)
		if state.stateSeq == 0 {
			state.State = "idle"
		}
		state.ConfigOptions = r.ConfigOptions
		c.signal()
		return nil
	})
	return response, err
}

// ResumeSession requires a fresh client connection for this session. That
// avoids conflating in-flight live chunks with an inclusive replay. Replay is a
// read model, not an export/import of the harness's execution state.
func (c *Client) ResumeSession(ctx context.Context, id string, req SessionRequest, replay bool) error {
	if err := c.validateSession(req); err != nil {
		return err
	}
	if id == "" {
		return ErrProtocol
	}
	c.mu.Lock()
	if c.sessions[id] != nil {
		c.mu.Unlock()
		return errors.New("acp: resume requires a fresh connection for this session")
	}
	s := c.session(id)
	s.resuming = true
	s.replayRequested = replay
	c.mu.Unlock()
	params := struct {
		SessionRequest
		SessionID  string `json:"sessionId"`
		ReplayFrom any    `json:"replayFrom,omitempty"`
	}{SessionRequest: req, SessionID: id}
	if replay {
		params.ReplayFrom = map[string]string{"type": "start"}
	}
	return c.conn.callObserved(ctx, "session/resume", params, nil, func(raw json.RawMessage) error {
		var r SessionResponse
		if json.Unmarshal(raw, &r) != nil {
			return ErrProtocol
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if s.stateSeq == 0 || (replay && (!s.ReplayComplete || s.stateSeq <= s.replayMarkerSeq)) {
			return errors.New("acp: resume lacks replay marker or current state")
		}
		s.resuming = false
		s.ConfigOptions = r.ConfigOptions
		c.signal()
		return nil
	})
}

func jsonStringEquals(raw json.RawMessage, want string) bool {
	if len(raw) == 0 || isNull(raw) {
		return false
	}
	var got *string
	return json.Unmarshal(raw, &got) == nil && got != nil && *got == want
}

// SetConfig selects an advertised value; unknown values are refused locally.
func (c *Client) SetConfig(ctx context.Context, id, configID, value string) error {
	c.mu.Lock()
	state := c.sessions[id]
	allowed := false
	if c.initialized && state != nil {
		var options []json.RawMessage
		_ = json.Unmarshal(state.ConfigOptions, &options)
		for _, raw := range options {
			var option Entity
			if json.Unmarshal(raw, &option) != nil {
				continue
			}
			if !jsonStringEquals(option["configId"], configID) || !jsonStringEquals(option["type"], "select") {
				continue
			}
			var entries []json.RawMessage
			_ = json.Unmarshal(option["options"], &entries)
			for _, entry := range entries {
				var item Entity
				if json.Unmarshal(entry, &item) != nil {
					continue
				}
				if jsonStringEquals(item["value"], value) {
					allowed = true
				}
				var group []json.RawMessage
				_ = json.Unmarshal(item["options"], &group)
				for _, leaf := range group {
					var child Entity
					if json.Unmarshal(leaf, &child) == nil && jsonStringEquals(child["value"], value) {
						allowed = true
					}
				}
			}
		}
	}
	c.mu.Unlock()
	if !allowed {
		return ErrUnsupported
	}
	return c.conn.callObserved(ctx, "session/set_config_option", map[string]string{"sessionId": id, "configId": configID, "type": "id", "value": value}, nil, func(raw json.RawMessage) error {
		var r struct {
			ConfigOptions json.RawMessage `json:"configOptions"`
		}
		if json.Unmarshal(raw, &r) != nil {
			return ErrProtocol
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		state.ConfigOptions = r.ConfigOptions
		c.signal()
		return nil
	})
}

func (c *Client) Snapshot(id string) (Snapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.sessions[id]
	if !ok {
		return Snapshot{}, false
	}
	return clone(s.Snapshot), true
}

// Submission retains the caller-supplied idempotency key even on transport
// failure. The caller must persist that key before Prompt; this client neither
// journals it nor assumes the agent has retained it after a disconnect.
type Submission struct {
	cancelSending bool
	result        *Candidate
	client        *Client
	sessionID     string
	Key           string
	beginSeq      uint64
	messageID     string
	err           error
}

func (s *Submission) MessageID() string {
	s.client.mu.Lock()
	defer s.client.mu.Unlock()
	return s.messageID
}

// Prompt sends a text prompt and returns its INSERTION acknowledgement only.
// A non-nil Submission can accompany an error: do not infer non-insertion.
// A definite pre-send failure or RPC rejection returns nil and releases ownership;
// rejection does not change the independently reported foreground state.
// An acknowledged message known before this submission returns a non-nil
// Submission and ErrAlreadyInserted, without attributing replay as a new result.
func (c *Client) Prompt(ctx context.Context, id, text, key string) (*Submission, error) {
	if text == "" || utf8.RuneCountInString(key) < 1 || utf8.RuneCountInString(key) > 255 {
		return nil, ErrProtocol
	}
	c.mu.Lock()
	s := c.sessions[id]
	if !c.initialized || s == nil || s.resuming {
		c.mu.Unlock()
		return nil, ErrUnsupported
	}
	if s.submission != nil {
		c.mu.Unlock()
		return nil, ErrBusy
	}
	// Only a quiescent session may start this single-writer qualification turn.
	if s.State != "idle" {
		c.mu.Unlock()
		return nil, ErrBusy
	}
	sub := &Submission{client: c, sessionID: id, Key: key, beginSeq: s.seq}
	s.submission = sub
	c.mu.Unlock()
	var ack struct {
		MessageID string `json:"messageId"`
	}
	err := c.conn.Call(ctx, "session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": text}}, "idempotencyKey": key}, &ack)
	if err == nil && ack.MessageID == "" {
		err = ErrProtocol
	}
	c.mu.Lock()
	var rejection *RPCError
	if errors.Is(err, ErrNotSent) || errors.As(err, &rejection) {
		// ACP v2 forbids an error response after insertion. A rejection releases
		// this submission, but only a state update can make the session idle.
		if s.submission == sub {
			s.submission = nil
		}
		c.signal()
		c.mu.Unlock()
		return nil, err
	}
	if err == nil {
		if first, known := s.firstSeen["user_message:"+ack.MessageID]; known && first <= sub.beginSeq {
			err = ErrAlreadyInserted
			if s.submission == sub {
				s.submission = nil
			}
		}
	}
	sub.messageID = ack.MessageID
	sub.err = err
	c.signal()
	c.mu.Unlock()
	return sub, err
}

// Wait returns a candidate after attributable foreground termination and an
// explicitly empty background snapshot. Unknown work never becomes success.
// On timeout it leaves the submission owned; Cancel or close the connection.
func (s *Submission) Wait(ctx context.Context) (Candidate, error) {
	c := s.client
	for {
		c.mu.Lock()
		state := c.sessions[s.sessionID]
		if s.result != nil {
			result := clone(*s.result)
			c.mu.Unlock()
			return result, nil
		}
		if s.err != nil {
			c.mu.Unlock()
			if errors.Is(s.err, ErrAlreadyInserted) {
				return Candidate{}, s.err
			}
			return Candidate{}, errors.Join(ErrIndeterminate, s.err)
		}
		if result, ok := state.candidate(s); ok {
			cached := clone(result)
			s.result = &cached
			if state.submission == s {
				state.submission = nil
			}
			c.mu.Unlock()
			return result, nil
		}
		if err := c.conn.Err(); err != nil {
			c.mu.Unlock()
			return Candidate{}, errors.Join(ErrIndeterminate, err)
		}
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return Candidate{}, ctx.Err()
		case <-c.conn.Done():
			// Recheck the reducer before reporting EOF: the final state may precede it.
		case <-changed:
		}
	}
}

// Cancel asks the harness to stop foreground work; it is not confirmation of
// cleanup. Wait still requires the subsequent terminal state/background report.
func (s *Submission) Cancel(ctx context.Context) error {
	c := s.client
	c.mu.Lock()
	state := c.sessions[s.sessionID]
	if state.submission != s || s.cancelSending {
		c.mu.Unlock()
		return errors.New("acp: submission no longer owns foreground work or cancellation already sending")
	}
	s.cancelSending = true
	c.mu.Unlock()
	err := c.conn.Notify(ctx, "session/cancel", map[string]string{"sessionId": s.sessionID})
	c.mu.Lock()
	s.cancelSending = false
	c.signal()
	c.mu.Unlock()
	return err
}

// CloseSession detaches the session. It does not claim that detached background
// work was killed; callers must settle that work before publishing success.
func (c *Client) CloseSession(ctx context.Context, id string) error {
	return c.conn.Call(ctx, "session/close", map[string]string{"sessionId": id}, nil)
}
