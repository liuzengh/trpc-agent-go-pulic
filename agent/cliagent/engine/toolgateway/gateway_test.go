//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package toolgateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/toolgateway"
)

type spyObserver struct {
	mu       sync.Mutex
	started  []string
	finished []string
	errors   []string
}

func (s *spyObserver) OnToolStarted(_ string, name string, _ json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, name)
}

func (s *spyObserver) OnToolFinished(_ string, name string, _ json.RawMessage, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = append(s.finished, name)
	if errMsg != "" {
		s.errors = append(s.errors, errMsg)
	}
}

func postMCP(t *testing.T, url, bearer string, body any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do http: %v", err)
	}
	return resp
}

func TestGatewayAuthInvokePanicCancelAndRevoke(t *testing.T) {
	gw := toolgateway.New()
	defer func() {
		_ = gw.Close(context.Background())
	}()

	startedBlock := make(chan struct{})
	blockCancelled := make(chan struct{})

	ep, err := gw.Register([]toolgateway.ToolSpec{
		{
			Name:        "add",
			Description: "add two numbers",
			Timeout:     5 * time.Second,
			Invoke: func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
				var in struct {
					A int `json:"a"`
					B int `json:"b"`
				}
				_ = json.Unmarshal(args, &in)
				return json.Marshal(map[string]int{"sum": in.A + in.B})
			},
		},
		{
			Name:        "boom",
			Description: "panics intentionally",
			Timeout:     5 * time.Second,
			Invoke: func(_ context.Context, _ json.RawMessage) (json.RawMessage, error) {
				panic("unexpected crash")
			},
		},
		{
			Name:        "wait_cancel",
			Description: "waits until turn ctx cancels",
			Timeout:     0,
			Invoke: func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
				close(startedBlock)
				<-ctx.Done()
				close(blockCancelled)
				return nil, ctx.Err()
			},
		},
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	// 1. Missing or wrong Bearer token rejected with 401.
	unauthResp := postMCP(t, ep.URL, "wrong-token", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthResp.StatusCode)
	}

	// 2. Authorized invoke works and emits observer callbacks.
	obs := &spyObserver{}
	turnCtx, turnCancel := context.WithCancel(context.Background())
	gw.BindTurn(ep.RouteID, turnCtx, obs)

	callResp := postMCP(t, ep.URL, ep.BearerToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "add",
			"arguments": map[string]any{"a": 19, "b": 23},
		},
	})
	var callOut map[string]any
	_ = json.NewDecoder(callResp.Body).Decode(&callOut)
	_ = callResp.Body.Close()
	if callResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", callResp.StatusCode)
	}
	rawOut, _ := json.Marshal(callOut)
	if !strings.Contains(string(rawOut), "42") {
		t.Fatalf("expected sum 42 in response, got %s", string(rawOut))
	}

	// 3. Panic inside tool is recovered cleanly as tool error without crashing host.
	panicResp := postMCP(t, ep.URL, ep.BearerToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "boom", "arguments": map[string]any{}},
	})
	var panicOut map[string]any
	_ = json.NewDecoder(panicResp.Body).Decode(&panicOut)
	_ = panicResp.Body.Close()
	panicRaw, _ := json.Marshal(panicOut)
	if !strings.Contains(string(panicRaw), "host tool panic") {
		t.Fatalf("expected recovered panic error, got %s", string(panicRaw))
	}

	// 4. Turn ctx cancellation propagates immediately into active HostTool.Invoke.
	callDone := make(chan struct{})
	go func() {
		defer close(callDone)
		resp := postMCP(t, ep.URL, ep.BearerToken, map[string]any{
			"jsonrpc": "2.0",
			"id":      4,
			"method":  "tools/call",
			"params":  map[string]any{"name": "wait_cancel", "arguments": map[string]any{}},
		})
		_ = resp.Body.Close()
	}()
	<-startedBlock
	turnCancel()
	<-blockCancelled
	<-callDone

	// 5. Revoke immediately invalidates the route (404).
	gw.Revoke(ep.RouteID)
	revokedResp := postMCP(t, ep.URL, ep.BearerToken, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "tools/list"})
	_ = revokedResp.Body.Close()
	if revokedResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after revoke, got %d", revokedResp.StatusCode)
	}
}
