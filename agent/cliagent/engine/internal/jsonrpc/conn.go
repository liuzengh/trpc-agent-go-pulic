//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package jsonrpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// ErrClosed is returned when operations are attempted on a closed JSON-RPC connection.
var ErrClosed = errors.New("jsonrpc: connection closed")

// Error represents a JSON-RPC 2.0 error object.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

// Request represents an incoming server->client JSON-RPC request requiring a response.
type Request struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
}

// Handler handles incoming notifications and server->client requests.
// OnNotification is invoked synchronously on the single read loop to strictly
// preserve wire FIFO ordering (e.g., streaming token deltas).
// OnRequest is invoked in its own goroutine so bidirectional HITL handlers can
// block without stalling incoming notifications or responses.
type Handler struct {
	OnNotification func(method string, params json.RawMessage)
	OnRequest      func(ctx context.Context, req Request) (any, *Error)
	OnReadError    func(err error)
}

type wireMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

type pendingCall struct {
	ch chan callResult
}

type callResult struct {
	result json.RawMessage
	err    error
}

// Conn is a bidirectional NDJSON JSON-RPC 2.0 connection over stdio.
// It tolerates server frames that omit `"jsonrpc": "2.0"` (observed on codex
// app-server) and dispatches notifications synchronously in strict wire FIFO order.
type Conn struct {
	r       io.Reader
	w       io.Writer
	handler Handler

	nextID atomic.Int64

	writeMu sync.Mutex

	mu       sync.Mutex
	pending  map[string]*pendingCall
	closed   bool
	done     chan struct{}
	closeErr error

	reqCtx    context.Context
	reqCancel context.CancelFunc
	reqWG     sync.WaitGroup
}

// NewConn starts the single FIFO read loop over r and writes outbound frames to w.
func NewConn(r io.Reader, w io.Writer, handler Handler) *Conn {
	reqCtx, reqCancel := context.WithCancel(context.Background())
	c := &Conn{
		r:         r,
		w:         w,
		handler:   handler,
		pending:   make(map[string]*pendingCall),
		done:      make(chan struct{}),
		reqCtx:    reqCtx,
		reqCancel: reqCancel,
	}
	go c.readLoop()
	return c
}

// Call sends a JSON-RPC request and waits for the matching response or ctx cancellation.
func (c *Conn) Call(ctx context.Context, method string, params any, out any) error {
	idNum := c.nextID.Add(1)
	idRaw := json.RawMessage(fmt.Sprintf("%d", idNum))
	key := normalizeIDKey(idRaw)

	pc := &pendingCall{ch: make(chan callResult, 1)}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	c.pending[key] = pc
	c.mu.Unlock()

	if err := c.writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"id":      idNum,
		"method":  method,
		"params":  params,
	}); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return err
	}

	select {
	case res := <-pc.ch:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.result) > 0 && !bytes.Equal(bytes.TrimSpace(res.result), []byte("null")) {
			if err := json.Unmarshal(res.result, out); err != nil {
				return fmt.Errorf("jsonrpc: decode result for %q: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return ctx.Err()
	case <-c.done:
		return ErrClosed
	}
}

// Notify sends a JSON-RPC notification (no response expected).
func (c *Conn) Notify(method string, params any) error {
	frame := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		frame["params"] = params
	}
	return c.writeFrame(frame)
}

// Done returns a channel closed when the read loop exits.
func (c *Conn) Done() <-chan struct{} {
	return c.done
}

// Close cancels in-flight server requests and unblocks pending outbound calls.
func (c *Conn) Close() error {
	c.failAll(ErrClosed)
	c.reqCancel()
	c.reqWG.Wait()
	return nil
}

func (c *Conn) writeFrame(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.w.Write(raw)
	return err
}

func (c *Conn) readLoop() {
	defer func() {
		c.failAll(ErrClosed)
		close(c.done)
	}()

	reader := bufio.NewReaderSize(c.r, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			c.dispatchLine(trimmed)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && c.handler.OnReadError != nil {
				c.handler.OnReadError(err)
			}
			return
		}
	}
}

func (c *Conn) dispatchLine(line []byte) {
	var msg wireMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		if c.handler.OnReadError != nil {
			c.handler.OnReadError(fmt.Errorf("jsonrpc: invalid frame: %w", err))
		}
		return
	}

	hasID := len(bytes.TrimSpace(msg.ID)) > 0 && !bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null"))

	switch {
	case msg.Method != "" && !hasID:
		// Server notification: synchronous FIFO delivery on read loop!
		if c.handler.OnNotification != nil {
			c.handler.OnNotification(msg.Method, msg.Params)
		}
	case msg.Method != "" && hasID:
		// Server -> Client request: handle asynchronously so blocking HITL
		// does not stall subsequent notifications or responses.
		req := Request{
			ID:     append(json.RawMessage(nil), msg.ID...),
			Method: msg.Method,
			Params: append(json.RawMessage(nil), msg.Params...),
		}
		c.reqWG.Add(1)
		go func() {
			defer c.reqWG.Done()
			c.handleServerRequest(req)
		}()
	case msg.Method == "" && hasID:
		// Response to an outbound client Call.
		key := normalizeIDKey(msg.ID)
		c.mu.Lock()
		pc, ok := c.pending[key]
		if ok {
			delete(c.pending, key)
		}
		c.mu.Unlock()
		if ok {
			if msg.Error != nil {
				pc.ch <- callResult{err: msg.Error}
			} else {
				pc.ch <- callResult{result: msg.Result}
			}
		}
	}
}

func (c *Conn) handleServerRequest(req Request) {
	var (
		res    any
		rpcErr *Error
	)
	if c.handler.OnRequest == nil {
		rpcErr = &Error{Code: -32601, Message: fmt.Sprintf("method %q not handled", req.Method)}
	} else {
		res, rpcErr = c.handler.OnRequest(c.reqCtx, req)
	}
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
	}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		if res == nil {
			res = map[string]any{}
		}
		resp["result"] = res
	}
	_ = c.writeFrame(resp)
}

func (c *Conn) failAll(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.closeErr = err
	pending := c.pending
	c.pending = make(map[string]*pendingCall)
	c.mu.Unlock()

	for _, pc := range pending {
		pc.ch <- callResult{err: err}
	}
}

func normalizeIDKey(raw json.RawMessage) string {
	return string(bytes.TrimSpace(raw))
}
