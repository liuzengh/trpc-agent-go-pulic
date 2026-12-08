//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package jsonrpc_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/jsonrpc"
)

func TestConnFIFOAndOmittedVersionAndServerRequest(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer c2sR.Close()
	defer c2sW.Close()
	defer s2cR.Close()
	defer s2cW.Close()

	var deltas []int
	gotAllDeltas := make(chan struct{})

	conn := jsonrpc.NewConn(s2cR, c2sW, jsonrpc.Handler{
		OnNotification: func(method string, params json.RawMessage) {
			if method == "delta" {
				var p struct {
					N int `json:"n"`
				}
				_ = json.Unmarshal(params, &p)
				deltas = append(deltas, p.N)
				if len(deltas) == 50 {
					close(gotAllDeltas)
				}
			}
		},
		OnRequest: func(_ context.Context, req jsonrpc.Request) (any, *jsonrpc.Error) {
			if req.Method == "approve" {
				return map[string]any{"allow": true}, nil
			}
			return nil, &jsonrpc.Error{Code: -32601, Message: "not found"}
		},
	})
	defer conn.Close()

	// Fake server echoing omitted-"jsonrpc" response + 50 ordered notifications + 1 server->client request.
	serverDone := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(c2sR)
		if !sc.Scan() {
			serverDone <- io.EOF
			return
		}
		var req map[string]any
		_ = json.Unmarshal(sc.Bytes(), &req)
		// Send 50 notifications in order before responding.
		for i := 1; i <= 50; i++ {
			b, _ := json.Marshal(map[string]any{"method": "delta", "params": map[string]int{"n": i}})
			_, _ = s2cW.Write(append(b, '\n'))
		}
		// Send Server -> Client request.
		_, _ = s2cW.Write([]byte(`{"id":"srv-1","method":"approve","params":{}}` + "\n"))
		// Read client's response to srv-1.
		if !sc.Scan() {
			serverDone <- io.EOF
			return
		}
		// Reply to client's original call WITHOUT "jsonrpc": "2.0" (Codex wire quirk).
		resp, _ := json.Marshal(map[string]any{"id": req["id"], "result": map[string]string{"ok": "yes"}})
		_, _ = s2cW.Write(append(resp, '\n'))
		serverDone <- nil
	}()

	var out struct {
		OK string `json:"ok"`
	}
	if err := conn.Call(context.Background(), "ping", map[string]any{}, &out); err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if out.OK != "yes" {
		t.Fatalf("unexpected response: %+v", out)
	}
	<-gotAllDeltas
	if err := <-serverDone; err != nil {
		t.Fatalf("server goroutine error: %v", err)
	}
	for i := 0; i < 50; i++ {
		if deltas[i] != i+1 {
			t.Fatalf("FIFO violation at index %d: got %d want %d", i, deltas[i], i+1)
		}
	}
}
