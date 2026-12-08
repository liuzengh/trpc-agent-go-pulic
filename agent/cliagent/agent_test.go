//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package cliagent_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/conformance"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func sessSvcKey(appName, userID, sessionID string) session.Key {
	return session.Key{AppName: appName, UserID: userID, SessionID: sessionID}
}

func TestMain(m *testing.M) {
	conformance.MaybeRunFakeCLI()
	os.Exit(m.Run())
}

type echoCallableTool struct{}

func (echoCallableTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        "trpc_echo",
		Description: "echoes text from trpc-agent-go tool",
		InputSchema: &tool.Schema{
			Type: "object",
			Properties: map[string]*tool.Schema{
				"echo": {Type: "string"},
			},
		},
	}
}

func (echoCallableTool) Call(_ context.Context, jsonArgs []byte) (any, error) {
	var in struct {
		Echo string `json:"echo"`
	}
	_ = json.Unmarshal(jsonArgs, &in)
	return map[string]string{"from_trpc_tool": in.Echo}, nil
}

func TestL3RunnerCheckpointHostToolsAndAwaitUserReplyHITL(t *testing.T) {
	ctx := context.Background()
	clk := engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	eng, err := engine.New(engine.WithClock(clk))
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close(ctx)

	ws := t.TempDir()
	ag, err := cliagent.New(eng, engine.AgentSpec{
		Name:    "coder",
		Driver:  conformance.NewFakeDriver(conformance.FakeDriverConfig{}),
		WorkDir: ws,
		Policy: engine.Policy{
			Mode:        engine.PermissionSupervised,
			DecisionTTL: 60 * time.Second,
		},
	}, cliagent.WithDescription("CLI Coder"), cliagent.WithTools(echoCallableTool{}))
	if err != nil {
		t.Fatalf("cliagent.New: %v", err)
	}
	defer ag.CloseSessions(ctx)

	sessSvc := inmemory.NewSessionService()
	r := runner.NewRunner("demo-app", ag, runner.WithSessionService(sessSvc))

	// 1. First turn: verifies streaming projection + StateDelta Checkpoint persistence.
	evCh1, err := r.Run(ctx, "user-1", "sess-l3-1", model.NewUserMessage("hello-runner"))
	if err != nil {
		t.Fatalf("Runner.Run 1: %v", err)
	}
	var final1 string
	for ev := range evCh1 {
		if ev.Response != nil && ev.Done && len(ev.Choices) > 0 {
			final1 = ev.Choices[0].Message.Content
		}
	}
	if !strings.Contains(final1, "echo:hello-runner") {
		t.Fatalf("unexpected Turn 1 content: %q", final1)
	}

	// Verify Checkpoint was persisted into session.State via StateDelta!
	storedSess, err := sessSvc.GetSession(ctx, sessSvcKey("demo-app", "user-1", "sess-l3-1"))
	if err != nil || storedSess == nil {
		t.Fatalf("GetSession: %v", err)
	}
	rawCP, ok := storedSess.GetState(cliagent.CheckpointStateKey("coder"))
	if !ok || len(rawCP) == 0 {
		t.Fatalf("expected persisted Checkpoint in session.State[%q]", cliagent.CheckpointStateKey("coder"))
	}
	cp1, err := engine.UnmarshalCheckpoint(rawCP)
	if err != nil {
		t.Fatalf("UnmarshalCheckpoint: %v", err)
	}

	// 2. Host trpc-agent-go CallableTool bridged via FromTools + Loopback MCP.
	evCh2, err := r.Run(ctx, "user-1", "sess-l3-1", model.NewUserMessage("SCENARIO:HOST_TOOL:trpc_echo"))
	if err != nil {
		t.Fatalf("Runner.Run 2: %v", err)
	}
	var final2 string
	for ev := range evCh2 {
		if ev.Response != nil && ev.Done && len(ev.Choices) > 0 {
			final2 = ev.Choices[0].Message.Content
		}
	}
	if !strings.Contains(final2, "from_trpc_tool") {
		t.Fatalf("expected bridged trpc-agent-go CallableTool output, got %q", final2)
	}

	// 3. Suspend-Resume HITL via MarkAwaitingUserReply!
	evCh3, err := r.Run(ctx, "user-1", "sess-l3-1", model.NewUserMessage("SCENARIO:HITL"))
	if err != nil {
		t.Fatalf("Runner.Run 3 (HITL trigger): %v", err)
	}
	var promptText string
	for ev := range evCh3 {
		if ev.Response != nil && ev.Done && len(ev.Choices) > 0 {
			promptText = ev.Choices[0].Message.Content
		}
	}
	if !strings.Contains(promptText, "Approval required") {
		t.Fatalf("expected HITL prompt, got %q", promptText)
	}

	// User replies "allow" on next Runner.Run -> resumes live suspended turn!
	evCh4, err := r.Run(ctx, "user-1", "sess-l3-1", model.NewUserMessage("allow"))
	if err != nil {
		t.Fatalf("Runner.Run 4 (HITL reply): %v", err)
	}
	var final4 string
	for ev := range evCh4 {
		if ev.Response != nil && ev.Done && len(ev.Choices) > 0 {
			final4 = ev.Choices[0].Message.Content
		}
	}
	if !strings.Contains(final4, "decision=allow:allow") {
		t.Fatalf("expected resumed HITL decision=allow, got %q", final4)
	}

	// 4. Simulate service restart: close cached engine sessions, run again -> must restore Checkpoint from session.State!
	_ = ag.CloseSessions(ctx)
	evCh5, err := r.Run(ctx, "user-1", "sess-l3-1", model.NewUserMessage("after-restart"))
	if err != nil {
		t.Fatalf("Runner.Run 5 (checkpoint restore): %v", err)
	}
	for range evCh5 {
	}
	storedAfter, _ := sessSvc.GetSession(ctx, sessSvcKey("demo-app", "user-1", "sess-l3-1"))
	rawCP2, _ := storedAfter.GetState(cliagent.CheckpointStateKey("coder"))
	cp2, err := engine.UnmarshalCheckpoint(rawCP2)
	if err != nil {
		t.Fatalf("UnmarshalCheckpoint after restart: %v", err)
	}
	if cp2.ProviderSessionID != cp1.ProviderSessionID {
		t.Fatalf("expected Checkpoint provider session continuity across restart: %q != %q", cp2.ProviderSessionID, cp1.ProviderSessionID)
	}
}
