package acp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func pair(t *testing.T, handler Handler) (*Client, *Conn) {
	t.Helper()
	a, b := net.Pipe()
	c := NewClient(a, ClientOptions{})
	server := NewConn(b, ConnOptions{Request: handler})
	t.Cleanup(func() { _ = c.Close(); _ = server.Close() })
	return c, server
}
func baseHandler(_ context.Context, method string, _ json.RawMessage) (any, *RPCError) {
	switch method {
	case "initialize":
		return map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "fixture", "version": "1"}, "capabilities": map[string]any{"session": map[string]any{}}}, nil
	case "session/new":
		return map[string]string{"sessionId": "s"}, nil
	}
	return nil, &RPCError{Code: -32601, Message: "unknown"}
}
func ready(t *testing.T, c *Client) {
	t.Helper()
	ctx := testContext(t)
	if _, err := c.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewSession(ctx, SessionRequest{Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
}
func update(ctx context.Context, s *Conn, raw string) error {
	return s.Notify(ctx, "session/update", map[string]any{"sessionId": "s", "update": json.RawMessage(raw)})
}

func TestQ01V1AndMissingSessionAreRefusedBeforeNewSession(t *testing.T) {
	for _, raw := range []string{`{"protocolVersion":1,"info":{"name":"fixture"},"capabilities":{"session":{}}}`, `{"protocolVersion":2,"info":{"name":"fixture"},"capabilities":{}}`, `{"protocolVersion":2,"info":{"name":"fixture"},"capabilities":{"session":null}}`} {
		t.Run(raw, func(t *testing.T) {
			var calls atomic.Int32
			c, _ := pair(t, func(context.Context, string, json.RawMessage) (any, *RPCError) {
				calls.Add(1)
				return json.RawMessage(raw), nil
			})
			if _, err := c.Initialize(testContext(t)); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("got %v", err)
			}
			if _, err := c.NewSession(testContext(t), SessionRequest{Cwd: t.TempDir()}); !errors.Is(err, ErrUnsupported) {
				t.Fatal(err)
			}
			if calls.Load() != 1 {
				t.Fatal("session sent after failed negotiation")
			}
		})
	}
}
func TestPromptCanFinishBeforeItsAckAndWaitIsStable(t *testing.T) {
	ctx := testContext(t)
	var server *Conn
	c, s := pair(t, func(ctx context.Context, method string, p json.RawMessage) (any, *RPCError) {
		if method != "session/prompt" {
			return baseHandler(ctx, method, p)
		}
		for _, u := range []string{`{"sessionUpdate":"state_update","state":"running","background":[]}`, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"done"}}`, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`} {
			if err := update(ctx, server, u); err != nil {
				return nil, &RPCError{Code: -32603, Message: "fixture"}
			}
		}
		return map[string]string{"messageId": "u"}, nil
	})
	server = s
	ready(t, c)
	sub, err := c.Prompt(ctx, "s", "fixture", "key")
	if err != nil {
		t.Fatal(err)
	}
	result, err := sub.Wait(ctx)
	if err != nil || result.Text != "done" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	result2, err := sub.Wait(ctx)
	if err != nil || result2.Text != result.Text {
		t.Fatal("Wait not repeatable")
	}
	snap, _ := c.Snapshot("s")
	snap.State = "running"
	snap.Messages["agent_message:a"]["content"] = nil
	actual, _ := c.Snapshot("s")
	if actual.State != "idle" || textOf(actual.Messages["agent_message:a"]) != "done" {
		t.Fatal("snapshot aliases state")
	}
}
func TestQ11DroppedPromptIsNeverAutomaticallyResubmitted(t *testing.T) {
	for _, afterInsertion := range []bool{false, true} {
		t.Run(map[bool]string{false: "before", true: "after"}[afterInsertion], func(t *testing.T) {
			var calls atomic.Int32
			var server *Conn
			c, s := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
				if m != "session/prompt" {
					return baseHandler(ctx, m, p)
				}
				calls.Add(1)
				if afterInsertion {
					_ = update(ctx, server, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`)
				}
				server.fail(ErrClosed)
				return nil, nil
			})
			server = s
			ready(t, c)
			sub, err := c.Prompt(testContext(t), "s", "fixture", "persisted-key")
			if err == nil || sub == nil || sub.Key != "persisted-key" {
				t.Fatal("ambiguous insertion lost")
			}
			if _, err = sub.Wait(testContext(t)); !errors.Is(err, ErrIndeterminate) {
				t.Fatalf("got %v", err)
			}
			if calls.Load() != 1 {
				t.Fatal("prompt retried")
			}
		})
	}
}
func TestPermissionRequestSharesAnIDWithoutStealingPromptResponse(t *testing.T) {
	var server *Conn
	var denied atomic.Bool
	c, s := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
		if m != "session/prompt" {
			return baseHandler(ctx, m, p)
		}
		var result struct {
			Outcome struct {
				Outcome string `json:"outcome"`
			} `json:"outcome"`
		}
		if err := server.Call(ctx, "session/request_permission", map[string]any{"sessionId": "s", "title": "fixture", "options": []any{}}, &result); err != nil {
			return nil, &RPCError{Code: -32603, Message: "fixture"}
		}
		denied.Store(result.Outcome.Outcome == "cancelled")
		return map[string]string{"messageId": "u"}, nil
	})
	server = s
	ready(t, c)
	sub, err := c.Prompt(testContext(t), "s", "fixture", "key")
	if err != nil || sub.MessageID() != "u" || !denied.Load() {
		t.Fatalf("duplex permission failed: %v", err)
	}
	if _, err := c.Prompt(testContext(t), "s", "second", "other"); !errors.Is(err, ErrBusy) {
		t.Fatal("two unresolved submissions admitted")
	}
}
func TestResumeRequiresCurrentStateAfterReplay(t *testing.T) {
	for _, current := range []bool{false, true} {
		t.Run(map[bool]string{false: "stale", true: "current"}[current], func(t *testing.T) {
			var server *Conn
			c, s := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
				if m != "session/resume" {
					return baseHandler(ctx, m, p)
				}
				_ = update(ctx, server, `{"sessionUpdate":"state_update","state":"idle","background":[]}`)
				_ = update(ctx, server, `{"sessionUpdate":"replay_complete"}`)
				if current {
					_ = update(ctx, server, `{"sessionUpdate":"state_update","state":"unknown"}`)
				}
				return map[string]any{}, nil
			})
			server = s
			if _, err := c.Initialize(testContext(t)); err != nil {
				t.Fatal(err)
			}
			err := c.ResumeSession(testContext(t), "s", SessionRequest{Cwd: t.TempDir()}, true)
			if (err == nil) != current {
				t.Fatalf("resume current=%v err=%v", current, err)
			}
			if current {
				snap, _ := c.Snapshot("s")
				if snap.State != "unknown" {
					t.Fatal("resume invented idle")
				}
			}
		})
	}
}

func TestOldCancellationCannotCrossTheNextSubmission(t *testing.T) {
	state := newSessionState("s")
	current := &Submission{sessionID: "s"}
	state.submission = current
	c := &Client{sessions: map[string]*sessionState{"s": state}}
	old := &Submission{client: c, sessionID: "s", result: &Candidate{Text: "previous"}}
	if err := old.Cancel(context.Background()); err == nil {
		t.Fatal("old cancellation reached transport")
	}
}
func TestUnadvertisedConfigIsRefusedBeforeSending(t *testing.T) {
	c, _ := pair(t, baseHandler)
	ready(t, c)
	if err := c.SetConfig(testContext(t), "s", "model", "unserved"); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
}
