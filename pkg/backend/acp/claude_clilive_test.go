//go:build clilive

package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/delegate/claudesdk"
	"github.com/SocialGouv/iterion/pkg/internal/proc"
)

// Real adapter + real Claude CLI, scripted loopback model: $0 model spend.
// This proves harness/transport behaviour, never reasoning quality or a paid
// provider route. Both paths use the SAME executable and model. No credentials
// or ambient settings are inherited. Logs contain fixture verdicts/counters only.
func TestClaudeACPAndHouseSDKWithScriptedModel(t *testing.T) {
	adapter := os.Getenv("ITERION_ACP_CLAUDE_ADAPTER")
	cli := os.Getenv("ITERION_ACP_CLAUDE_CLI")
	if adapter == "" || cli == "" {
		t.Skip("set absolute ITERION_ACP_CLAUDE_ADAPTER and ITERION_ACP_CLAUDE_CLI for the pinned qualification pair")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(adapter) || !filepath.IsAbs(cli) {
		t.Fatal("qualification requires absolute paths")
	}
	model := "claude-sonnet-4-6"
	var modelCalls atomic.Int32
	var modelsMu sync.Mutex
	models := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path == "/v1/messages/count_tokens" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"input_tokens":10}`)
			return
		}
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		modelCalls.Add(1)
		modelsMu.Lock()
		models[req.Model]++
		modelsMu.Unlock()
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			events := []any{
				map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}},
				map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}},
				map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": "acp-fixture-ok"}},
				map[string]any{"type": "content_block_stop", "index": 0},
				map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 3}},
				map[string]any{"type": "message_stop"},
			}
			for _, event := range events {
				raw, _ := json.Marshal(event)
				kind := event.(map[string]any)["type"]
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, raw)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"msg_fixture","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"acp-fixture-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":3}}`, model)
	}))
	defer server.Close()
	home, work := t.TempDir(), t.TempDir()
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + t.TempDir(), "ANTHROPIC_BASE_URL=" + server.URL, "ANTHROPIC_API_KEY=sk-ant-api03-fixture-not-a-secret", "CLAUDE_CODE_EXECUTABLE=" + cli, "CLAUDE_AGENT_ACP_PROTOCOL=v2", "DISABLE_TELEMETRY=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1", "NO_PROXY=127.0.0.1,localhost"}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	launch := func() *Client {
		stream, err := StartStdio(ctx, Command{Path: node, Args: []string{adapter}, Dir: work, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		c := NewClient(stream, ClientOptions{})
		t.Cleanup(func() { _ = c.Close() })
		info, err := c.Initialize(ctx)
		if err != nil {
			t.Fatalf("initialize: %v", err)
		}
		t.Logf("ACP protocol=%d adapter=%s version=%s", info.ProtocolVersion, info.Info.Name, info.Info.Version)
		return c
	}
	c := launch()
	options, _ := json.Marshal(map[string]any{"options": map[string]any{"model": model, "tools": []string{}, "settingSources": []string{}, "strictMcpConfig": true, "maxTurns": 3, "maxBudgetUsd": 0.10, "allowDangerouslySkipPermissions": false}})
	request := SessionRequest{Cwd: work, Meta: Entity{"claudeCode": options}}
	session, err := c.NewSession(ctx, request)
	if err != nil {
		t.Fatalf("session/new: %v", err)
	}
	start := modelCalls.Load()
	sub, err := c.Prompt(ctx, session.SessionID, "Reply with acp-fixture-ok.", "fixture-insertion-1")
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	result, err := sub.Wait(ctx)
	if err != nil {
		snap, _ := c.Snapshot(session.SessionID)
		t.Fatalf("wait: %v state=%s stop=%s backgroundKnown=%v messages=%d", err, snap.State, snap.StopReason, snap.BackgroundKnown, len(snap.Messages))
	}
	if result.StopReason != "end_turn" || result.Text != "acp-fixture-ok" {
		t.Fatalf("ACP output did not match the fixed fixture (stop=%s)", result.StopReason)
	}
	acpCalls := modelCalls.Load() - start
	completedSnapshot, _ := c.Snapshot(session.SessionID)
	// Repetition is explicit: the public API must preserve identity without
	// awaiting a new turn or treating retained output as a new result.
	duplicate, err := c.Prompt(ctx, session.SessionID, "Reply with acp-fixture-ok.", "fixture-insertion-1")
	if !errors.Is(err, ErrAlreadyInserted) || duplicate == nil || duplicate.MessageID() != sub.MessageID() {
		t.Fatalf("duplicate insertion lost its typed outcome: %v", err)
	}
	if _, err := duplicate.Wait(ctx); !errors.Is(err, ErrAlreadyInserted) {
		t.Fatalf("duplicate awaited fresh work: %v", err)
	}
	if err := c.CloseSession(ctx, session.SessionID); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	resumed := launch()
	if err := resumed.ResumeSession(ctx, session.SessionID, request, true); err != nil {
		t.Fatalf("resume: %v", err)
	}
	snap, _ := resumed.Snapshot(session.SessionID)
	if !snap.ReplayComplete || snap.State != "idle" || len(snap.Messages) == 0 {
		t.Fatal("resume lost replay/current state")
	}
	// Retained identities and content, not just a marker or a nonempty map.
	retainedAssistant := false
	for key, entity := range completedSnapshot.Messages {
		if key == "user_message:"+sub.MessageID() || (strings.HasPrefix(key, "agent_message:") && textOf(entity) == "acp-fixture-ok") {
			replayed, ok := snap.Messages[key]
			if !ok || textOf(replayed) != textOf(entity) {
				t.Fatal("resume lost retained message identity or content")
			}
			if strings.HasPrefix(key, "agent_message:") {
				retainedAssistant = true
			}
		}
	}
	if !retainedAssistant {
		t.Fatal("fixture has no assistant message to qualify replay")
	}

	duplicate, err = resumed.Prompt(ctx, session.SessionID, "Reply with acp-fixture-ok.", "fixture-insertion-1")
	if !errors.Is(err, ErrAlreadyInserted) || duplicate == nil || duplicate.MessageID() != sub.MessageID() {
		t.Fatalf("resumed duplicate lost its typed outcome: %v", err)
	}
	if _, err := duplicate.Wait(ctx); !errors.Is(err, ErrAlreadyInserted) {
		t.Fatalf("resumed duplicate awaited fresh work: %v", err)
	}
	_ = resumed.Close()
	if modelCalls.Load()-start != acpCalls {
		t.Fatal("duplicate insertion or resume caused model work")
	}
	modelsMu.Lock()
	t.Logf("ACP text=match idempotency=same-id replay=complete model_calls=%d by_model=%v usage_fields=%d", acpCalls, models, len(result.Usage))
	modelsMu.Unlock()
	rawUsage := completedSnapshot.StateReport["usage"]
	var numericUsage map[string]int
	if json.Unmarshal(rawUsage, &numericUsage) != nil || numericUsage["inputTokens"] != 10 || numericUsage["outputTokens"] != 3 {
		t.Fatal("ACP draft main-turn usage lost or changed")
	}
	if numericUsage != nil {
		t.Logf("ACP idle draft usage=%v", numericUsage)
	}
	var cost struct {
		Amount   float64 `json:"amount"`
		Currency string  `json:"currency"`
	}
	if json.Unmarshal(result.Usage["cost"], &cost) != nil || cost.Currency != "USD" || cost.Amount <= 0 {
		t.Fatal("ACP cumulative cost missing or invalid")
	}
	if cost.Amount > 0 {
		t.Logf("ACP reported cumulative cost=%g %s (synthetic price, not actual spend)", cost.Amount, cost.Currency)
	}
	start = modelCalls.Load()
	sdkResult, err := claudesdk.Prompt(ctx, "Reply with acp-fixture-ok.",
		claudesdk.WithCLIPath(cli), claudesdk.WithVerbose(true), claudesdk.WithCwd(work), claudesdk.WithModel(model), claudesdk.WithNoSettingSources(), claudesdk.WithStrictMCPConfig(true), claudesdk.WithMaxTurns(3), claudesdk.WithMaxBudgetUSD(0.10), claudesdk.WithDisallowedTools("*"),
		claudesdk.WithCommandBuilder(func(ctx context.Context, path string, args []string, cwd string, _ map[string]string, _ bool) *exec.Cmd {
			cmd := exec.CommandContext(ctx, path, args...)
			cmd.Dir = cwd
			cmd.Env = env
			proc.TerminateGroupOnCancel(cmd)
			return cmd
		}), claudesdk.WithStderrCallback(func(string) {}), claudesdk.WithLogf(func(string, ...any) {}),
	)
	if err != nil {
		t.Fatalf("house SDK failed (error type %T)", err)
	}
	if sdkResult.IsError || (sdkResult.Result == nil || *sdkResult.Result != "acp-fixture-ok") {
		t.Fatal("house SDK output did not match fixed fixture")
	}
	if sdkResult.Usage.InputTokens != 10 || sdkResult.Usage.OutputTokens != 3 {
		t.Fatal("SDK main-turn usage changed")
	}
	t.Logf("SDK text=match model_calls=%d input=%d output=%d reported_cost_present=%v", modelCalls.Load()-start, sdkResult.Usage.InputTokens, sdkResult.Usage.OutputTokens, sdkResult.TotalCostUSD != nil)
	if sdkResult.TotalCostUSD != nil {
		t.Logf("SDK reported_cost_usd=%g (synthetic price, not actual spend)", *sdkResult.TotalCostUSD)
	}
	t.Log("Actual model spend: $0 (scripted loopback). Provider/quality/cloud parity remains unqualified.")
}

// A real native Write call is forced by the local model. Both the permission
// rejection and its positive control are observed on disk; an event alone would
// not prove an execution gate. This is native permission parity, not the richer
// iterion dispatcher/hook/secrets contract.
func TestClaudeACPNativePermissionAgainstHouseSDKHook(t *testing.T) {
	adapter, cli := os.Getenv("ITERION_ACP_CLAUDE_ADAPTER"), os.Getenv("ITERION_ACP_CLAUDE_CLI")
	if adapter == "" || cli == "" {
		t.Skip("pinned adapter and CLI required")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"acp", "sdk", "acp_default"} {
		for _, allow := range []bool{false, true} {
			if route == "acp_default" && !allow {
				continue
			}
			t.Run(fmt.Sprintf("%s/allow=%v", route, allow), func(t *testing.T) {
				home, work := t.TempDir(), t.TempDir()
				target := filepath.Join(work, "effect.txt")
				var toolRequests, gateCalls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						Model    string `json:"model"`
						Stream   bool   `json:"stream"`
						Messages []struct {
							Content json.RawMessage `json:"content"`
						} `json:"messages"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					if r.URL.Path == "/v1/messages/count_tokens" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"input_tokens":10}`)
						return
					}
					if r.URL.Path != "/v1/messages" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					hasResult := false
					for _, m := range req.Messages {
						var blocks []struct {
							Type string `json:"type"`
						}
						if json.Unmarshal(m.Content, &blocks) == nil {
							for _, b := range blocks {
								if b.Type == "tool_result" {
									hasResult = true
								}
							}
						}
					}
					// Session titles use a small model: they are never instructed to mutate.
					tool := req.Model == "claude-sonnet-4-6" && !hasResult
					content := map[string]any{"type": "text", "text": "acp-fixture-ok"}
					stop := "end_turn"
					if tool {
						toolRequests.Add(1)
						content = map[string]any{"type": "tool_use", "id": "tool_fixture", "name": "Write", "input": map[string]string{"file_path": target, "content": "fixture-effect"}}
						stop = "tool_use"
					}
					if !req.Stream {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "model": req.Model, "content": []any{content}, "stop_reason": stop, "usage": map[string]int{"input_tokens": 10, "output_tokens": 3}})
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					emit := func(kind string, v any) {
						raw, _ := json.Marshal(v)
						_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, raw)
					}
					emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "model": req.Model, "content": []any{}, "stop_reason": nil, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
					if tool {
						input, _ := json.Marshal(content["input"])
						content["input"] = map[string]any{}
						emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": content})
						emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "input_json_delta", "partial_json": string(input)}})
					} else {
						emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
						emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": "acp-fixture-ok"}})
					}
					emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
					emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 3}})
					emit("message_stop", map[string]string{"type": "message_stop"})
				}))
				defer server.Close()
				env := []string{"PATH=/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + t.TempDir(), "ANTHROPIC_BASE_URL=" + server.URL, "ANTHROPIC_API_KEY=sk-ant-api03-fixture-not-a-secret", "CLAUDE_CODE_EXECUTABLE=" + cli, "CLAUDE_AGENT_ACP_PROTOCOL=v2", "DISABLE_TELEMETRY=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1", "NO_PROXY=127.0.0.1,localhost"}
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				if route == "acp" || route == "acp_default" {
					stream, err := StartStdio(ctx, Command{Path: node, Args: []string{adapter}, Dir: work, Env: env})
					if err != nil {
						t.Fatal(err)
					}
					c := NewClient(stream, ClientOptions{Request: func(_ context.Context, m string, p json.RawMessage) (any, *RPCError) {
						if m != "session/request_permission" {
							return nil, &RPCError{Code: -32601, Message: "unhandled fixture"}
						}
						gateCalls.Add(1)
						var request struct {
							Options []struct {
								ID   string `json:"optionId"`
								Kind string `json:"kind"`
							} `json:"options"`
						}
						_ = json.Unmarshal(p, &request)
						desired := "reject_once"
						if allow {
							desired = "allow_once"
						}
						for _, o := range request.Options {
							if o.Kind == desired {
								return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": o.ID}}, nil
							}
						}
						return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}, nil
					}})
					defer c.Close()
					if _, err := c.Initialize(ctx); err != nil {
						t.Fatal(err)
					}
					options, _ := json.Marshal(map[string]any{"options": map[string]any{"model": "claude-sonnet-4-6", "tools": []string{"Write"}, "settingSources": []string{}, "strictMcpConfig": true, "maxTurns": 3, "maxBudgetUsd": 0.10, "allowDangerouslySkipPermissions": false}})
					session, err := c.NewSession(ctx, SessionRequest{Cwd: work, Meta: Entity{"claudeCode": options}})
					if err != nil {
						t.Fatal(err)
					}
					if route == "acp" {
						if err := c.SetConfig(ctx, session.SessionID, "mode", "default"); err != nil {
							t.Fatalf("select explicit permission mode: %v", err)
						}
					}
					sub, err := c.Prompt(ctx, session.SessionID, "Use Write on the fixture file.", "permission-fixture")
					if err != nil {
						t.Fatal(err)
					}
					result, err := sub.Wait(ctx)
					if err != nil {
						t.Fatalf("permission completion: %v", err)
					}
					t.Logf("ACP stop=%s tool_requests=%d permission_requests=%d", result.StopReason, toolRequests.Load(), gateCalls.Load())
				} else {
					_, err := claudesdk.Prompt(ctx, "Use Write on the fixture file.", claudesdk.WithCLIPath(cli), claudesdk.WithCwd(work), claudesdk.WithVerbose(true), claudesdk.WithModel("claude-sonnet-4-6"), claudesdk.WithNoSettingSources(), claudesdk.WithStrictMCPConfig(true), claudesdk.WithMaxTurns(3), claudesdk.WithMaxBudgetUSD(0.10), claudesdk.WithAllowedTools("Write"),
						claudesdk.WithHook(claudesdk.HookPreToolUse, claudesdk.HookMatcher{Handler: func(context.Context, claudesdk.HookCallbackInput) (claudesdk.HookOutput, error) {
							gateCalls.Add(1)
							decision := "deny"
							if allow {
								decision = "allow"
							}
							return claudesdk.HookOutput{Decision: decision, DecisionReason: "fixture gate"}, nil
						}}),
						claudesdk.WithCommandBuilder(func(ctx context.Context, path string, args []string, cwd string, _ map[string]string, _ bool) *exec.Cmd {
							cmd := exec.CommandContext(ctx, path, args...)
							cmd.Dir = cwd
							cmd.Env = env
							proc.TerminateGroupOnCancel(cmd)
							return cmd
						}), claudesdk.WithStderrCallback(func(string) {}), claudesdk.WithLogf(func(string, ...any) {}))
					if err != nil {
						t.Fatalf("SDK hook path failed (type %T)", err)
					}
					t.Logf("SDK tool_requests=%d hook_calls=%d", toolRequests.Load(), gateCalls.Load())
				}
				if (route != "acp_default" && gateCalls.Load() == 0) || toolRequests.Load() == 0 {
					t.Fatal("no attempted tool/gate: no proof")
				}
				data, readErr := os.ReadFile(target)
				if allow {
					if readErr != nil || string(data) != "fixture-effect" {
						t.Fatal("positive control did not write the fixture")
					}
				} else if !os.IsNotExist(readErr) {
					t.Fatal("denied native tool produced an effect")
				}
				t.Logf("effect_matches_permission=%v actual_model_spend_usd=0", true)
			})
		}
	}
}
