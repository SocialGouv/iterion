package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestUnansweredPermissionCannotBecomeSuccessfulCandidate(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := NewClient(a, ClientOptions{MaxFrameBytes: 256, Request: func(context.Context, string, json.RawMessage) (any, *RPCError) {
		return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}, "_meta": map[string]string{"padding": strings.Repeat("x", 512)}}, nil
	}})
	defer c.Close()
	c.mu.Lock()
	s := c.session("s")
	s.State = "idle"
	sub := &Submission{client: c, sessionID: "s", Key: "k", messageID: "u"}
	s.submission = sub
	c.mu.Unlock()
	go func() {
		for _, line := range []string{
			`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"state_update","state":"running","background":[]}}}`,
			`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"user_message","messageId":"u","content":[]}}}`,
			`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message","messageId":"a","content":[{"type":"text","text":"done"}]}}}`,
			`{"jsonrpc":"2.0","id":"p","method":"session/request_permission","params":{"sessionId":"s","title":"pending","options":[{"optionId":"deny","kind":"reject_once","name":"Deny"}]}}`,
			`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}}}`,
		} {
			_, _ = fmt.Fprintln(b, line)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r, err := sub.Wait(ctx)
	if err == nil {
		t.Fatalf("candidate returned despite permission response never sent: %+v", r)
	}
}
