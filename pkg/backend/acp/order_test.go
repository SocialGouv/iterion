package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
)

type lifecycleWrite struct {
	net.Conn
	release chan struct{}
}

func (w lifecycleWrite) Write(b []byte) (int, error) {
	n, e := w.Conn.Write(b)
	<-w.release
	return n, e
}
func configRaw(value string) json.RawMessage {
	b, _ := json.Marshal([]any{map[string]any{"configId": "model", "name": "Model", "type": "select", "currentValue": value, "options": []any{map[string]string{"value": value, "name": value}}}})
	return b
}
func configUpdate(value string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "s", "update": map[string]any{"sessionUpdate": "config_option_update", "configOptions": configRaw(value)}}}
}
func stateUpdate(state string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "s", "update": map[string]any{"sessionUpdate": "state_update", "state": state, "background": []any{}}}}
}
func replayMarker() map[string]any {
	return map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "s", "update": map[string]any{"sessionUpdate": "replay_complete"}}}
}
func orderedClient(t *testing.T, frames func(json.RawMessage) []any) (*Client, chan struct{}, <-chan struct{}) {
	t.Helper()
	a, b := net.Pipe()
	release, barrier := make(chan struct{}), make(chan struct{})
	c := &Client{initialized: true, info: InitializeResponse{Capabilities: Entity{"session": json.RawMessage(`{}`)}}, sessions: map[string]*sessionState{}, changed: make(chan struct{})}
	c.conn = NewConn(lifecycleWrite{a, release}, ConnOptions{Notify: func(m string, p json.RawMessage) error {
		if m == "_test/barrier" {
			close(barrier)
			return nil
		}
		return c.notification(m, p)
	}})
	t.Cleanup(func() { c.Close(); b.Close() })
	go func() {
		var request wireMessage
		if json.NewDecoder(b).Decode(&request) != nil {
			return
		}
		for _, f := range frames(request.ID) {
			raw, _ := json.Marshal(f)
			if _, err := fmt.Fprintf(b, "%s\n", raw); err != nil {
				return
			}
		}
		fmt.Fprintln(b, `{"jsonrpc":"2.0","method":"_test/barrier","params":{}}`)
	}()
	return c, release, barrier
}
func response(id json.RawMessage, config string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": "s", "configOptions": configRaw(config)}}
}
func TestR3NewSessionResponsePreservesWireOrder(t *testing.T) {
	for _, post := range []bool{false, true} {
		t.Run(fmt.Sprint(post), func(t *testing.T) {
			c, release, barrier := orderedClient(t, func(id json.RawMessage) []any {
				frames := []any{stateUpdate("running"), configUpdate("before"), response(id, "response")}
				if post {
					frames = append(frames, configUpdate("after"))
				}
				return frames
			})
			done := make(chan error, 1)
			dir := t.TempDir()
			ctx := testContext(t)
			go func() { _, e := c.NewSession(ctx, SessionRequest{Cwd: dir}); done <- e }()
			select {
			case <-barrier:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			close(release)
			if e := <-done; e != nil {
				t.Fatal(e)
			}
			snap, _ := c.Snapshot("s")
			want := "response"
			if post {
				want = "after"
			}
			if snap.State != "running" || !bytes.Equal(snap.ConfigOptions, configRaw(want)) {
				t.Fatalf("state=%s config=%s want=%s", snap.State, snap.ConfigOptions, want)
			}
		})
	}
}
func TestR3ResumeResponsePreservesWireOrder(t *testing.T) {
	for _, post := range []bool{false, true} {
		t.Run(fmt.Sprint(post), func(t *testing.T) {
			c, release, barrier := orderedClient(t, func(id json.RawMessage) []any {
				frames := []any{stateUpdate("idle"), configUpdate("before"), replayMarker(), stateUpdate("unknown"), response(id, "response")}
				if post {
					frames = append(frames, configUpdate("after"))
				}
				return frames
			})
			done := make(chan error, 1)
			dir := t.TempDir()
			ctx := testContext(t)
			go func() { done <- c.ResumeSession(ctx, "s", SessionRequest{Cwd: dir}, true) }()
			select {
			case <-barrier:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			close(release)
			if e := <-done; e != nil {
				t.Fatal(e)
			}
			snap, _ := c.Snapshot("s")
			want := "response"
			if post {
				want = "after"
			}
			if snap.State != "unknown" || !bytes.Equal(snap.ConfigOptions, configRaw(want)) {
				t.Fatalf("state=%s config=%s want=%s", snap.State, snap.ConfigOptions, want)
			}
		})
	}
}
func TestR3LateCurrentStateCannotRetroactivelyValidateResume(t *testing.T) {
	c, release, barrier := orderedClient(t, func(id json.RawMessage) []any {
		return []any{stateUpdate("idle"), replayMarker(), response(id, "response"), stateUpdate("running")}
	})
	ctx := testContext(t)
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() { done <- c.ResumeSession(ctx, "s", SessionRequest{Cwd: dir}, true) }()
	select {
	case <-barrier:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("post-response state retroactively satisfied required pre-response snapshot")
	}
}
func TestR3DuplicateResponseCannotReapplyObserver(t *testing.T) {
	c, release, barrier := orderedClient(t, func(id json.RawMessage) []any {
		return []any{response(id, "old"), configUpdate("new"), response(id, "old")}
	})
	s := c.session("s")
	s.ConfigOptions = configRaw("old")
	done := make(chan error, 1)
	ctx := testContext(t)
	go func() { done <- c.SetConfig(ctx, "s", "model", "old") }()
	select {
	case <-barrier:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	snap, _ := c.Snapshot("s")
	t.Logf("response -> update -> duplicate response: %s", snap.ConfigOptions)
	if !bytes.Equal(snap.ConfigOptions, configRaw("new")) {
		t.Fatal("duplicate response reapplied observer and re-advertised withdrawn value")
	}
	if err := c.SetConfig(context.Background(), "s", "model", "old"); err == nil {
		t.Fatal("withdrawn old value admitted")
	}
}
