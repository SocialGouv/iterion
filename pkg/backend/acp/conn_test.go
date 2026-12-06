package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"
)

func TestReviewResponseBeforeEOFIsNotLost(t *testing.T) {
	lost := 0
	for range 500 {
		a, b := net.Pipe()
		c := NewConn(a, ConnOptions{})
		go func() {
			defer b.Close()
			line, _ := bufio.NewReader(b).ReadBytes('\n')
			var req wireMessage
			_ = json.Unmarshal(line, &req)
			_, _ = fmt.Fprintf(b, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"ok\":true}}\n", req.ID)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var result struct {
			OK bool `json:"ok"`
		}
		err := c.Call(ctx, "fixture", map[string]any{}, &result)
		if err != nil || !result.OK {
			lost++
		}
		cancel()
		_ = c.Close()
	}
	if lost > 0 {
		t.Fatalf("valid final responses lost on EOF: %d / 500", lost)
	}
}

func TestReviewEquivalentStringResponseIDCorrelates(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := NewConn(a, ConnOptions{})
	defer c.Close()
	go func() {
		_, _ = bufio.NewReader(b).ReadBytes('\n')
		_, _ = fmt.Fprintln(b, `{"jsonrpc":"2.0","id":"\u0031","result":{"ok":true}}`)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var result struct {
		OK bool `json:"ok"`
	}
	if err := c.Call(ctx, "fixture", map[string]any{}, &result); err != nil || !result.OK {
		t.Fatalf("escaped response ID is semantically 1 but did not correlate: result=%+v err=%v", result, err)
	}
}

func TestReviewNotificationCanOvertakeRequestHandler(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	started := make(chan struct{})
	observed := make(chan bool, 1)
	c := NewConn(a, ConnOptions{
		RequestStarted: func(_ string, _ json.RawMessage) func(error) { close(started); return nil },
		Request:        func(ctx context.Context, _ string, _ json.RawMessage) (any, *RPCError) { <-ctx.Done(); return nil, nil },
		Notify: func(_ string, _ json.RawMessage) error {
			select {
			case <-started:
				observed <- false
			default:
				observed <- true
			}
			return nil
		},
	})
	defer c.Close()
	go func() {
		_, _ = fmt.Fprint(b, "{\"jsonrpc\":\"2.0\",\"id\":\"permission\",\"method\":\"session/request_permission\",\"params\":{}}\n{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{}}\n")
	}()
	if <-observed {
		t.Fatal("later notification reduced before pending request was registered")
	}
}

func TestReviewNullRequestIDReturnsInvalidRequest(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := NewConn(a, ConnOptions{})
	defer c.Close()
	go func() { _, _ = fmt.Fprintln(b, `{"jsonrpc":"2.0","id":null,"method":"fixture","params":{}}`) }()
	_ = b.SetReadDeadline(time.Now().Add(time.Second))
	line, err := bufio.NewReader(b).ReadBytes('\n')
	if err != nil {
		t.Fatalf("connection closed instead of -32600 response: %v", err)
	}
	var response wireMessage
	_ = json.Unmarshal(line, &response)
	if response.Error == nil || response.Error.Code != -32600 || string(response.ID) != "null" {
		t.Fatal("wrong Invalid Request response")
	}
}
