// Package acp implements the pinned ACP v2 client transport and a conservative
// qualification read model. It does not admit a harness as an iterion backend.
package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

var (
	ErrClosed   = errors.New("acp: connection closed")
	ErrProtocol = errors.New("acp: invalid protocol message")
	// ErrNotSent proves that this call never started writing its message.
	ErrNotSent = errors.New("acp: message was not sent")
)

// RPCError keeps structured remote data available to an explicit classifier.
// Error deliberately excludes remote text/data, which can contain secrets.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("acp: remote error %d", e.Code) }

// Handler must honour ctx. It runs outside the reader, so it may make calls.
type Handler func(context.Context, string, json.RawMessage) (any, *RPCError)

type ConnOptions struct {
	// MaxFrameBytes defaults to 16 MiB. Increase for large resource messages.
	MaxFrameBytes int
	// Notify runs on the reader: it must not block or call back into Conn.
	Notify  func(string, json.RawMessage) error
	Request Handler
	// RequestStarted runs on the reader before subsequent notifications; its
	// returned cleanup runs after the response has been written. Neither blocks.
	RequestStarted func(string, json.RawMessage) func(error)
}

type wireMessage struct {
	localErr error
	JSONRPC  string          `json:"jsonrpc"`
	ID       json.RawMessage `json:"id,omitempty"`
	Method   string          `json:"method,omitempty"`
	Params   json.RawMessage `json:"params,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    *RPCError       `json:"error,omitempty"`
}

type pendingCall struct {
	replies chan wireMessage
	observe func(json.RawMessage) error
}

type Conn struct {
	stream     io.ReadWriteCloser
	options    ConnOptions
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	readerDone chan struct{}
	writeGate  chan struct{}
	mu         sync.Mutex
	pending    map[string]pendingCall
	next       uint64
	err        error
}

// NewConn owns stream; Close interrupts its reads and writes. The stream's
// Close must unblock concurrent I/O (net.Conn and StartStdio satisfy this).
func NewConn(stream io.ReadWriteCloser, options ConnOptions) *Conn {
	if options.MaxFrameBytes <= 0 {
		options.MaxFrameBytes = 16 << 20
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Conn{stream: stream, options: options, ctx: ctx, cancel: cancel, done: make(chan struct{}), readerDone: make(chan struct{}), writeGate: make(chan struct{}, 1), pending: make(map[string]pendingCall)}
	c.writeGate <- struct{}{}
	go c.readLoop()
	return c
}
func (c *Conn) Done() <-chan struct{} { return c.done }
func (c *Conn) Err() error            { c.mu.Lock(); defer c.mu.Unlock(); return c.err }
func (c *Conn) fail(err error) {
	// These classifications belong to a single correlated request or frame.
	// A failed callback/response must not make already-sent calls look unsent
	// or rejected by their peer.
	var rpcErr *RPCError
	if errors.Is(err, ErrNotSent) || errors.As(err, &rpcErr) {
		err = ErrClosed
	}
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return
	}
	c.err = err
	close(c.done)
	c.cancel()
	c.mu.Unlock()
	_ = c.stream.Close()
}
func (c *Conn) Close() error { c.fail(ErrClosed); <-c.readerDone; return nil }

// Call never retries. Once sending starts, timeout/disconnection leaves an
// operation's effects indeterminate. In particular a prompt MUST NOT be resent
// automatically merely because its acknowledgement was lost.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	return c.callObserved(ctx, method, params, result, nil)
}

// callObserved applies stateful responses on the same reader as notifications.
func (c *Conn) callObserved(ctx context.Context, method string, params, result any, observe func(json.RawMessage) error) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrNotSent, err)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return errors.Join(ErrNotSent, errors.New("acp: cannot encode parameters"))
	}
	c.mu.Lock()
	if c.err != nil {
		err = c.err
		c.mu.Unlock()
		return errors.Join(ErrNotSent, err)
	}
	c.next++
	id := strconv.FormatUint(c.next, 10)
	idJSON, _ := json.Marshal(id)
	ch := make(chan wireMessage, 1)
	c.pending[idKey(idJSON)] = pendingCall{replies: ch, observe: observe}
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, idKey(idJSON)); c.mu.Unlock() }()
	decode := func(msg wireMessage) error {
		if msg.localErr != nil {
			return msg.localErr
		}
		if msg.Error != nil {
			return msg.Error
		}
		if result == nil {
			return nil
		}
		if json.Unmarshal(msg.Result, result) != nil {
			return ErrProtocol
		}
		return nil
	}
	// A response parsed before EOF wins over the connection's close signal.
	// It also proves receipt if the last write completion races that EOF.
	preferResponse := func(fallback error) error {
		select {
		case msg := <-ch:
			return decode(msg)
		default:
			return fallback
		}
	}
	if err = c.write(ctx, wireMessage{JSONRPC: "2.0", ID: idJSON, Method: method, Params: raw}); err != nil {
		return preferResponse(err)
	}
	select {
	case msg := <-ch:
		return decode(msg)
	case <-ctx.Done():
		return preferResponse(ctx.Err())
	case <-c.done:
		return preferResponse(c.Err())
	}

}
func (c *Conn) Notify(ctx context.Context, method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return errors.New("acp: cannot encode parameters")
	}
	return c.write(ctx, wireMessage{JSONRPC: "2.0", Method: method, Params: raw})
}
func (c *Conn) write(ctx context.Context, msg wireMessage) error {
	select {
	case <-ctx.Done():
		return errors.Join(ErrNotSent, ctx.Err())
	case <-c.done:
		return errors.Join(ErrNotSent, c.Err())
	case <-c.writeGate:
	}
	defer func() { c.writeGate <- struct{}{} }()
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrNotSent, err)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return errors.Join(ErrNotSent, ErrProtocol)
	}
	if len(raw) > c.options.MaxFrameBytes {
		return errors.Join(ErrNotSent, errors.New("acp: outgoing frame exceeds MaxFrameBytes"))
	}
	finished := make(chan error, 1)
	go func() { _, e := io.Copy(c.stream, bytes.NewReader(append(raw, '\n'))); finished <- e }()
	select {
	case err = <-finished:
		if err != nil {
			c.fail(ErrClosed)
			return c.Err()
		}
		return nil
	case <-ctx.Done():
		// A partial frame cannot be repaired on this connection.
		c.fail(ErrClosed)
		<-finished
		return ctx.Err()
	case <-c.done:
		<-finished
		return c.Err()
	}
}

// IDs compare by JSON value, not their spelling ("1" == "\\u0031").
func idKey(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return "s:" + s
	}
	return "n:" + string(raw)
}
func validID(id json.RawMessage) bool {
	if len(id) == 0 || bytes.Equal(id, []byte("null")) {
		return false
	}
	var s string
	if json.Unmarshal(id, &s) == nil {
		return true
	}
	var n json.Number
	if json.Unmarshal(id, &n) != nil {
		return false
	}
	_, err := strconv.ParseInt(string(n), 10, 64)
	return err == nil
}
func (c *Conn) readLoop() {
	defer close(c.readerDone)
	scanner := bufio.NewScanner(c.stream)
	scanner.Buffer(make([]byte, 4096), c.options.MaxFrameBytes+1)
	for scanner.Scan() {
		raw := scanner.Bytes()
		var msg wireMessage
		if len(raw) > c.options.MaxFrameBytes || json.Unmarshal(raw, &msg) != nil || msg.JSONRPC != "2.0" {
			c.fail(ErrProtocol)
			return
		}
		if msg.Method != "" {
			if len(msg.Result) > 0 || msg.Error != nil {
				c.fail(ErrProtocol)
				return
			}
			if len(msg.ID) == 0 {
				if c.options.Notify != nil {
					if err := c.options.Notify(msg.Method, msg.Params); err != nil {
						c.fail(err)
						return
					}
				}
				continue
			}
			if !validID(msg.ID) {
				go func() {
					_ = c.write(c.ctx, wireMessage{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &RPCError{Code: -32600, Message: "Invalid request"}})
				}()
				continue
			}
			var finish func(error)
			if c.options.RequestStarted != nil {
				finish = c.options.RequestStarted(msg.Method, msg.Params)
			}
			go c.respond(msg, finish)
			continue
		}
		if !validID(msg.ID) || (len(msg.Result) == 0) == (msg.Error == nil) {
			c.fail(ErrProtocol)
			return
		}
		c.mu.Lock()
		pending := c.pending[idKey(msg.ID)]
		delete(c.pending, idKey(msg.ID)) // Consume once before any stateful observer.
		c.mu.Unlock()
		// A response for a cancelled call is late, not another call's result.
		if pending.replies != nil {
			if pending.observe != nil && msg.Error == nil {
				msg.localErr = pending.observe(msg.Result)
			}
			select {
			case pending.replies <- msg:
			default:
			}
		}
	}
	if scanner.Err() != nil {
		c.fail(ErrProtocol)
	} else {
		c.fail(ErrClosed)
	}
}
func (c *Conn) respond(msg wireMessage, finish func(error)) {
	var result any
	rpcErr := &RPCError{Code: -32601, Message: "Method not found"}
	if c.options.Request != nil {
		result, rpcErr = c.options.Request(c.ctx, msg.Method, msg.Params)
	}
	response := wireMessage{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr}
	if rpcErr == nil {
		var err error
		response.Result, err = json.Marshal(result)
		if err != nil {
			response.Error = &RPCError{Code: -32603, Message: "Internal error"}
			response.Result = nil
		}
	}
	err := c.write(c.ctx, response)
	if err != nil {
		c.fail(err)
	}
	if finish != nil {
		finish(err)
	}
}
