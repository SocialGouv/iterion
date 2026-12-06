package acp

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestReplayedPromptHasAnAlreadyInsertedOutcome(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "running"}[busy], func(t *testing.T) {
			var server *Conn
			c, s := pair(t, func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
				switch method {
				case "session/resume":
					for _, u := range []string{`{"sessionUpdate":"user_message","messageId":"old","content":[]}`, `{"sessionUpdate":"agent_message","messageId":"answer","content":[{"type":"text","text":"old output"}]}`, `{"sessionUpdate":"replay_complete"}`, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`} {
						if err := update(ctx, server, u); err != nil {
							return nil, &RPCError{Code: -32603}
						}
					}
					return map[string]any{}, nil
				case "session/prompt":
					var p struct {
						Key string `json:"idempotencyKey"`
					}
					_ = json.Unmarshal(params, &p)
					if p.Key == "persisted" {
						if busy {
							_ = update(ctx, server, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
						}
						return map[string]string{"messageId": "old"}, nil
					}
					return map[string]string{"messageId": "new"}, nil
				default:
					return baseHandler(ctx, method, params)
				}
			})
			server = s
			ctx := testContext(t)
			if _, err := c.Initialize(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.ResumeSession(ctx, "s", SessionRequest{Cwd: t.TempDir()}, true); err != nil {
				t.Fatal(err)
			}
			sub, err := c.Prompt(ctx, "s", "fixture", "persisted")
			if sub == nil {
				t.Fatalf("lost inserted identity: %v", err)
			}
			if err == nil {
				short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
				defer cancel()
				_, err = sub.Wait(short)
			}
			if !errors.Is(err, ErrAlreadyInserted) {
				t.Fatalf("duplicate outcome=%v; want AlreadyInserted without waiting for new work", err)
			}
			if sub.MessageID() != "old" || sub.Key != "persisted" {
				t.Fatal("duplicate identity changed")
			}
			for range 2 {
				candidate, err := sub.Wait(ctx)
				if !errors.Is(err, ErrAlreadyInserted) || errors.Is(err, ErrIndeterminate) || candidate.Text != "" {
					t.Fatalf("replay became result or ambiguous: %+v %v", candidate, err)
				}
			}
			if err := sub.Cancel(ctx); err == nil {
				t.Fatal("duplicate still owns cancellation")
			}
			c.mu.Lock()
			owned := c.sessions["s"].submission != nil
			c.mu.Unlock()
			if owned {
				t.Fatal("duplicate retained ownership")
			}
			_, err = c.Prompt(ctx, "s", "next", "new-key")
			if busy && !errors.Is(err, ErrBusy) {
				t.Fatalf("running state ignored: %v", err)
			}
			if !busy && err != nil {
				t.Fatalf("next prompt blocked: %v", err)
			}
		})
	}
}
