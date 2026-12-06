package acp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPromptDefiniteFailuresReleaseOwnership(t *testing.T) {
	for _, failure := range []string{"rpc", "cancelled_before_call", "cancelled_at_write_gate", "oversized"} {
		t.Run(failure, func(t *testing.T) {
			var calls atomic.Int32
			c, _ := pair(t, func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
				if method != "session/prompt" {
					return baseHandler(ctx, method, params)
				}
				if calls.Add(1) == 1 && failure == "rpc" {
					return nil, &RPCError{Code: -32602, Message: "rejected"}
				}
				return map[string]string{"messageId": "accepted"}, nil
			})
			ready(t, c)
			ctx := testContext(t)
			text := "fixture"
			switch failure {
			case "cancelled_before_call":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			case "cancelled_at_write_gate":
				<-c.conn.writeGate
				cancelled, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
				defer cancel()
				ctx = cancelled
			case "oversized":
				text = strings.Repeat("x", c.conn.options.MaxFrameBytes)
			}
			sub, err := c.Prompt(ctx, "s", text, "rejected-key")
			if failure == "cancelled_at_write_gate" {
				c.conn.writeGate <- struct{}{}
			}
			if err == nil || sub != nil {
				t.Fatalf("definite failure: submission=%v error=%v", sub != nil, err)
			}
			want := int32(0)
			if failure == "rpc" {
				want = 1
			}
			if calls.Load() != want {
				t.Fatalf("sent %d prompts, want %d", calls.Load(), want)
			}
			next, err := c.Prompt(testContext(t), "s", "next", "next-key")
			if err != nil || next == nil || next.MessageID() != "accepted" {
				t.Fatalf("session remained owned after rejection: %v", err)
			}
		})
	}
}

func TestPromptRPCRejectionDoesNotInventIdle(t *testing.T) {
	var server *Conn
	c, s := pair(t, func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		if method != "session/prompt" {
			return baseHandler(ctx, method, params)
		}
		if err := update(ctx, server, `{"sessionUpdate":"state_update","state":"running","background":[]}`); err != nil {
			return nil, &RPCError{Code: -32603}
		}
		return nil, &RPCError{Code: -32602}
	})
	server = s
	ready(t, c)
	sub, err := c.Prompt(testContext(t), "s", "fixture", "rejected")
	if sub != nil || err == nil {
		t.Fatal("rejection retained submission")
	}
	c.mu.Lock()
	owned := c.sessions["s"].submission != nil
	c.mu.Unlock()
	if owned {
		t.Fatal("rejection retained ownership")
	}
	if _, err = c.Prompt(testContext(t), "s", "next", "next"); !errors.Is(err, ErrBusy) {
		t.Fatalf("running state ignored: %v", err)
	}
}

func TestPromptCancellationAfterReceiptRemainsIndeterminate(t *testing.T) {
	received := make(chan struct{})
	c, _ := pair(t, func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		if method != "session/prompt" {
			return baseHandler(ctx, method, params)
		}
		close(received)
		<-ctx.Done()
		return nil, nil
	})
	ready(t, c)
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	done := make(chan struct{})
	var sub *Submission
	var err error
	go func() { sub, err = c.Prompt(ctx, "s", "fixture", "retained-key"); close(done) }()
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal("prompt did not reach server")
	}
	cancel()
	<-done
	if sub == nil || err == nil || errors.Is(err, ErrNotSent) {
		t.Fatalf("received request classified as unsent: sub=%v err=%v", sub != nil, err)
	}
	if _, err = sub.Wait(testContext(t)); !errors.Is(err, ErrIndeterminate) {
		t.Fatalf("lost acknowledgement became definite: %v", err)
	}
	if _, err = c.Prompt(testContext(t), "s", "next", "next"); !errors.Is(err, ErrBusy) {
		t.Fatalf("ambiguous submission released ownership: %v", err)
	}
}
