package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUnsentResponseMustNotClassifyAlreadySentPromptAsUnsent(t *testing.T) {
	a, b := net.Pipe()
	c := NewClient(a, ClientOptions{MaxFrameBytes: 256, Request: func(context.Context, string, json.RawMessage) (any, *RPCError) {
		return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}, "_meta": map[string]string{"padding": strings.Repeat("x", 512)}}, nil
	}})
	defer c.Close()
	c.mu.Lock()
	c.initialized = true
	c.session("s").State = "idle"
	c.mu.Unlock()
	var prompts atomic.Int32
	var server *Conn
	server = NewConn(b, ConnOptions{Request: func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
		if m != "session/prompt" {
			return nil, &RPCError{Code: -32601}
		}
		prompts.Add(1)
		_ = server.Notify(ctx, "session/update", map[string]any{"sessionId": "s", "update": map[string]any{"sessionUpdate": "user_message", "messageId": "accepted", "content": []any{}}})
		_ = server.Call(ctx, "session/request_permission", map[string]any{"sessionId": "s", "title": "permission", "options": []any{}}, nil)
		return map[string]string{"messageId": "accepted"}, nil
	}})
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sub, err := c.Prompt(ctx, "s", "fixture", "retained-key")
	if prompts.Load() != 1 {
		t.Fatal("fixture did not send prompt")
	}
	if sub == nil || errors.Is(err, ErrNotSent) {
		t.Fatalf("already sent and echoed prompt classified as unsent: sub=%v err=%v", sub != nil, err)
	}
	if _, err = sub.Wait(ctx); !errors.Is(err, ErrIndeterminate) {
		t.Fatalf("lost acknowledgement became determinate: %v", err)
	}
}

func TestUncorrelatedNotificationFailureIsNotPromptRejection(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := NewClient(a, ClientOptions{})
	defer c.Close()
	c.mu.Lock()
	c.initialized = true
	c.session("s").State = "idle"
	c.mu.Unlock()
	c.conn.options.Notify = func(string, json.RawMessage) error {
		return &RPCError{Code: -32602, Message: "unrelated callback failure"}
	}
	received := make(chan struct{})
	go func() {
		_, _ = bufio.NewReader(b).ReadBytes('\n')
		close(received)
		_, _ = fmt.Fprintln(b, `{"jsonrpc":"2.0","method":"_unrelated","params":{}}`)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sub, err := c.Prompt(ctx, "s", "fixture", "retained-key")
	<-received
	var rpc *RPCError
	if sub == nil || errors.As(err, &rpc) {
		t.Fatalf("notification failure classified as correlated prompt rejection: sub=%v err=%v", sub != nil, err)
	}
}

func TestPartialPromptWriteIsIndeterminate(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := NewClient(a, ClientOptions{})
	defer c.Close()
	c.mu.Lock()
	c.initialized = true
	c.session("s").State = "idle"
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	readByte := make(chan struct{})
	go func() { var byte [1]byte; _, _ = b.Read(byte[:]); close(readByte); cancel() }()
	sub, err := c.Prompt(ctx, "s", "fixture", "retained-key")
	<-readByte
	if sub == nil || err == nil || errors.Is(err, ErrNotSent) {
		t.Fatalf("partial write not ambiguous: sub=%v err=%v", sub != nil, err)
	}
	if _, err = sub.Wait(context.Background()); !errors.Is(err, ErrIndeterminate) {
		t.Fatalf("Wait: %v", err)
	}
}
