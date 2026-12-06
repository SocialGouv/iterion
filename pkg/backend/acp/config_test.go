package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
)

func TestGroupedOptionsDoNotAdvertiseEmptyValue(t *testing.T) {
	var calls atomic.Int32
	c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
		if m != "session/set_config_option" {
			return baseHandler(ctx, m, p)
		}
		calls.Add(1)
		return map[string]any{"configOptions": []any{}}, nil
	})
	ready(t, c)
	c.mu.Lock()
	c.sessions["s"].ConfigOptions = json.RawMessage(`[{"configId":"model","name":"Model","type":"select","currentValue":"good","options":[{"groupId":"g","name":"Group","options":[{"value":"good","name":"Good"}]}]}]`)
	c.mu.Unlock()
	err := c.SetConfig(testContext(t), "s", "model", "")
	t.Logf("empty value err=%v wireCalls=%d", err, calls.Load())
	if err == nil || calls.Load() != 0 {
		t.Fatal("group's absent value admitted as empty string")
	}
}
func TestMalformedOptionalCapabilityIsNotSupport(t *testing.T) {
	for _, raw := range []string{`false`, `1`, `"yes"`, `[]`} {
		t.Run(raw, func(t *testing.T) {
			c := &Client{initialized: true, info: InitializeResponse{Capabilities: Entity{"session": json.RawMessage(`{"systemPrompt":` + raw + `}`)}}}
			err := c.validateSession(SessionRequest{Cwd: "/tmp", SystemPrompt: json.RawMessage(`{"mode":"append","content":[{"type":"text","text":"test"}]}`)})
			if err == nil {
				t.Fatalf("systemPrompt=%s treated as support", raw)
			}
		})
	}
}

type heldWrite struct {
	net.Conn
	release chan struct{}
}

func (h heldWrite) Write(b []byte) (int, error) {
	n, e := h.Conn.Write(b)
	if bytes.Contains(b, []byte(`session/set_config_option`)) {
		<-h.release
	}
	return n, e
}
func TestConfigResponseCannotOverwriteLaterUpdate(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	release, updated := make(chan struct{}), make(chan struct{})
	c := &Client{initialized: true, sessions: map[string]*sessionState{}, changed: make(chan struct{})}
	c.conn = NewConn(heldWrite{a, release}, ConnOptions{Notify: func(m string, p json.RawMessage) error { e := c.notification(m, p); close(updated); return e }})
	defer c.Close()
	s := c.session("s")
	s.ConfigOptions = json.RawMessage(`[{"configId":"model","type":"select","options":[{"value":"old"}]}]`)
	go func() {
		var req wireMessage
		_ = json.NewDecoder(b).Decode(&req)
		_, _ = fmt.Fprintf(b, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"configOptions\":[{\"configId\":\"model\",\"type\":\"select\",\"options\":[{\"value\":\"old\"}]}]}}\n{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s\",\"update\":{\"sessionUpdate\":\"config_option_update\",\"configOptions\":[{\"configId\":\"model\",\"type\":\"select\",\"options\":[{\"value\":\"new\"}]}]}}}\n", req.ID)
	}()
	result := make(chan error, 1)
	go func() { result <- c.SetConfig(testContext(t), "s", "model", "old") }()
	<-updated
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	snapshot, _ := c.Snapshot("s")
	t.Logf("config after response then newer update: %s", snapshot.ConfigOptions)
	if !bytes.Contains(snapshot.ConfigOptions, []byte(`"new"`)) {
		t.Fatal("old RPC result overwrote newer wire update")
	}
}
func TestR2ValidCapabilityAndExplicitEmptyConfigValueRemainServed(t *testing.T) {
	for _, raw := range []string{`{"mode":"append","content":[{"type":"text","text":""}]}`, `{"mode":"override","content":[{"type":"text","text":"test"}]}`} {
		c := &Client{initialized: true, info: InitializeResponse{Capabilities: Entity{"session": json.RawMessage(`{"systemPrompt":{"mode":{"override":{}}}}`)}}}
		if err := c.validateSession(SessionRequest{Cwd: "/tmp", SystemPrompt: json.RawMessage(raw)}); err != nil {
			t.Fatalf("valid system prompt refused: %v", err)
		}
	}
	for _, config := range []string{`[{"configId":"model","type":"select","options":[{"value":""}]}]`, `[{"configId":"model","type":"select","options":[{"groupId":"g","options":[{"value":""}]}]}]`} {
		c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
			if m != "session/set_config_option" {
				return baseHandler(ctx, m, p)
			}
			return map[string]any{"configOptions": []any{}}, nil
		})
		ready(t, c)
		c.mu.Lock()
		c.sessions["s"].ConfigOptions = json.RawMessage(config)
		c.mu.Unlock()
		if err := c.SetConfig(testContext(t), "s", "model", ""); err != nil {
			t.Fatalf("explicitly advertised empty string refused: %v", err)
		}
	}
}
func TestR3MalformedValueCannotAdvertiseEmptyString(t *testing.T) {
	for _, value := range []string{`0`, `false`, `{}`, `[]`} {
		t.Run(value, func(t *testing.T) {
			var calls atomic.Int32
			c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
				if m != "session/set_config_option" {
					return baseHandler(ctx, m, p)
				}
				calls.Add(1)
				return map[string]any{"configOptions": []any{}}, nil
			})
			ready(t, c)
			c.mu.Lock()
			c.sessions["s"].ConfigOptions = json.RawMessage(`[{"configId":"model","name":"Model","type":"select","currentValue":"good","options":[{"value":` + value + `,"name":"Bad"},{"value":"good","name":"Good"}]}]`)
			c.mu.Unlock()
			err := c.SetConfig(testContext(t), "s", "model", "")
			if err == nil || calls.Load() != 0 {
				t.Fatalf("malformed value=%s became advertised empty: err=%v calls=%d", value, err, calls.Load())
			}
		})
	}
}
func TestR3ValidSiblingOfMalformedOptionStillServed(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprint(grouped), func(t *testing.T) {
			c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
				if m != "session/set_config_option" {
					return baseHandler(ctx, m, p)
				}
				return map[string]any{"configOptions": []any{}}, nil
			})
			ready(t, c)
			opts := `[{"value":0,"name":"Bad"},{"value":"good","name":"Good"}]`
			if grouped {
				opts = `[{"groupId":"g","name":"G","options":` + opts + `}]`
			}
			c.mu.Lock()
			c.sessions["s"].ConfigOptions = json.RawMessage(`[{"configId":"model","name":"Model","type":"select","currentValue":"good","options":` + opts + `}]`)
			c.mu.Unlock()
			if err := c.SetConfig(testContext(t), "s", "model", "good"); err != nil {
				t.Fatalf("valid neighboring option refused: %v", err)
			}
		})
	}
}
func TestR3MissingConfigIDCannotAdvertiseEmptyIdentifier(t *testing.T) {
	var calls atomic.Int32
	c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
		if m != "session/set_config_option" {
			return baseHandler(ctx, m, p)
		}
		calls.Add(1)
		return map[string]any{"configOptions": []any{}}, nil
	})
	ready(t, c)
	c.mu.Lock()
	c.sessions["s"].ConfigOptions = json.RawMessage(`[{"name":"No ID","type":"select","currentValue":"good","options":[{"value":"good","name":"Good"}]}]`)
	c.mu.Unlock()
	err := c.SetConfig(testContext(t), "s", "", "good")
	if err == nil || calls.Load() != 0 {
		t.Fatalf("missing configId advertised empty: err=%v calls=%d", err, calls.Load())
	}
}
