package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
)

func TestR2PermissionRegisteredBeforeHandlerAndClearedAfterResponse(t *testing.T) {
	a, b := net.Pipe()
	parked, release, idleSeen := make(chan struct{}), make(chan struct{}), make(chan struct{})
	c := &Client{sessions: map[string]*sessionState{}, changed: make(chan struct{})}
	c.conn = NewConn(a, ConnOptions{Notify: func(m string, p json.RawMessage) error {
		e := c.notification(m, p)
		if bytes.Contains(p, []byte(`"state":"idle"`)) {
			close(idleSeen)
		}
		return e
	}, RequestStarted: c.requestStarted, Request: func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
		close(parked)
		<-release
		return c.request(ctx, m, p)
	}})
	server := NewConn(b, ConnOptions{})
	defer c.Close()
	defer server.Close()
	s := c.session("s")
	s.State = "idle"
	sub := &Submission{client: c, sessionID: "s", messageID: "u"}
	s.submission = sub
	ctx := testContext(t)
	for _, u := range []string{`{"sessionUpdate":"state_update","state":"running","background":[]}`, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`, `{"sessionUpdate":"agent_message","messageId":"a","content":[{"type":"text","text":"final"}]}`} {
		if err := update(ctx, server, u); err != nil {
			t.Fatal(err)
		}
	}
	response := make(chan error, 1)
	go func() {
		response <- server.Call(ctx, "session/request_permission", map[string]any{"sessionId": "s", "title": "pending", "options": []any{}}, nil)
	}()
	<-parked
	if err := update(ctx, server, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`); err != nil {
		t.Fatal(err)
	}
	<-idleSeen
	c.mu.Lock()
	_, ok := s.candidate(sub)
	pending := s.PendingRequests
	c.mu.Unlock()
	if ok || pending != 1 {
		t.Errorf("pending permission crossed barrier: candidate=%v pending=%d", ok, pending)
	}
	close(release)
	if err := <-response; err != nil {
		t.Fatal(err)
	}
	r, err := sub.Wait(ctx)
	if err != nil || r.Text != "final" {
		t.Fatalf("valid response did not release barrier: %+v %v", r, err)
	}
}

type cancelWrite struct {
	net.Conn
	sent, release chan struct{}
}

func (w cancelWrite) Write(b []byte) (int, error) {
	n, e := w.Conn.Write(b)
	if bytes.Contains(b, []byte(`session/cancel`)) {
		close(w.sent)
		<-w.release
	}
	return n, e
}
func TestR2CancelReservationPreventsNewTurnWhileWriting(t *testing.T) {
	a, b := net.Pipe()
	sent, release := make(chan struct{}), make(chan struct{})
	c := NewClient(cancelWrite{a, sent, release}, ClientOptions{})
	defer c.Close()
	server := NewConn(b, ConnOptions{})
	defer server.Close()
	s := completed(t)
	sub := &Submission{client: c, sessionID: "s", messageID: "u"}
	s.submission = sub
	c.mu.Lock()
	c.initialized = true
	c.sessions["s"] = s
	c.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- sub.Cancel(testContext(t)) }()
	<-sent
	c.mu.Lock()
	_, ok := s.candidate(sub)
	c.mu.Unlock()
	if ok {
		t.Error("cancel in flight crossed candidate barrier")
	}
	if _, err := c.Prompt(testContext(t), "s", "new", "new-key"); !errors.Is(err, ErrBusy) {
		t.Errorf("next prompt admitted: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Wait(testContext(t)); err != nil {
		t.Fatal(err)
	}
}
