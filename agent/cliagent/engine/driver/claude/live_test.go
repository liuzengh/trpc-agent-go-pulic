//go:build live_claude

//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package claude_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/driver/claude"
)

func TestLiveClaudeSmoke(t *testing.T) {
	token := os.Getenv("ANTHROPIC_AUTH_TOKEN")
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	baseURL := os.Getenv("ANTHROPIC_BASE_URL")
	model := os.Getenv("ANTHROPIC_MODEL")
	if token == "" && apiKey == "" {
		t.Fatal("live_claude requires ANTHROPIC_AUTH_TOKEN or ANTHROPIC_API_KEY in environment")
	}

	eng, err := engine.New()
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close(context.Background())

	drv := claude.New(claude.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. Inspect probe.
	rep, err := eng.Inspect(ctx, drv, engine.InspectRequest{
		Auth: engine.AuthSpec{Token: token, APIKey: apiKey, BaseURL: baseURL},
	})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	t.Logf("Inspect Claude: installed=%v version=%q compat=%s", rep.Installed, rep.Version, rep.CompatStatus)
	if !rep.Installed {
		t.Fatalf("claude binary not installed: %s", rep.Error)
	}

	// 2. Two turns on the same persistent session with isolated Dedicated Profile.
	authMode := engine.AuthModeBearer
	if token == "" {
		authMode = engine.AuthModeAPIKey
	}
	sess, err := eng.OpenSession(ctx, engine.AgentSpec{
		Name:    "live-claude",
		Driver:  drv,
		WorkDir: t.TempDir(),
		Auth: engine.AuthSpec{
			Mode:    authMode,
			Token:   token,
			APIKey:  apiKey,
			BaseURL: baseURL,
		},
		Overlay: engine.EnvOverlay{
			Model: model,
		},
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(context.Background())

	t1, err := sess.Send(ctx, engine.Input{Text: "Reply with exactly: OK"})
	if err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	res1, err := t1.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait 1: %v", err)
	}
	pid1 := sess.(engine.SessionInspector).PID()
	t.Logf("Turn 1: status=%s pid=%d text=%q cost=$%.5f cp=%v",
		res1.Terminal.Status, pid1, res1.Text, res1.Usage.CostUSD, res1.Terminal.Checkpoint != nil)
	if res1.Terminal.Status != engine.TurnStatusCompleted || !strings.Contains(res1.Text, "OK") {
		t.Fatalf("unexpected Turn 1: status=%s text=%q failure=%+v", res1.Terminal.Status, res1.Text, res1.Terminal.Failure)
	}
	if res1.Terminal.Checkpoint == nil {
		t.Fatal("expected non-nil Checkpoint on reusable Turn 1")
	}

	// Turn 2 on same persistent process.
	t2, err := sess.Send(ctx, engine.Input{Text: "Reply with exactly: SECOND"})
	if err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	res2, err := t2.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait 2: %v", err)
	}
	pid2 := sess.(engine.SessionInspector).PID()
	t.Logf("Turn 2: status=%s pid=%d text=%q", res2.Terminal.Status, pid2, res2.Text)
	if pid1 != pid2 {
		t.Fatalf("expected same persistent PID across turns: %d != %d", pid1, pid2)
	}
	if !strings.Contains(res2.Text, "SECOND") {
		t.Fatalf("unexpected Turn 2 text: %q", res2.Text)
	}
}

func TestLiveClaudeResumeAfterEviction(t *testing.T) {
	token, key := os.Getenv("ANTHROPIC_AUTH_TOKEN"), os.Getenv("ANTHROPIC_API_KEY")
	if token == "" && key == "" {
		t.Fatal("live_claude requires explicit credentials")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	clock := engine.NewFakeClock(time.Now())
	eng, err := engine.New(engine.WithClock(clock), engine.WithIdleTTL(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(context.Background())
	mode := engine.AuthModeAPIKey
	if token != "" {
		mode = engine.AuthModeBearer
	}
	profileRoot := t.TempDir()
	spec := engine.AgentSpec{
		Driver:  claude.New(claude.Config{}),
		WorkDir: t.TempDir(),
		Auth:    engine.AuthSpec{Mode: mode, Token: token, APIKey: key, BaseURL: os.Getenv("ANTHROPIC_BASE_URL")},
		Overlay: engine.EnvOverlay{Model: os.Getenv("ANTHROPIC_MODEL"), ProfileRoot: profileRoot},
	}
	sess, err := eng.OpenSession(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	run := func(s engine.Session, prompt string) *engine.Result {
		t.Helper()
		turn, err := s.Send(ctx, engine.Input{Text: prompt})
		if err != nil {
			t.Fatal(err)
		}
		res, err := turn.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if res.Terminal.Status != engine.TurnStatusCompleted || res.Terminal.Checkpoint == nil {
			t.Fatalf("turn failed: %+v", res.Terminal)
		}
		return res
	}
	first := run(sess, "Remember this code word for our conversation: violet-river-4827. Reply only ACK. Do not use tools.")
	pid1 := sess.(engine.SessionInspector).PID()
	select {
	case <-clock.WaitForTimers(1):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	clock.Advance(2 * time.Minute)
	select {
	case <-clock.WaitForTimers(1):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if sess.(engine.SessionInspector).PID() != 0 {
		t.Fatal("process was not evicted")
	}
	if files, _ := os.ReadDir(profileRoot); len(files) != 0 {
		t.Fatal("eviction left the old profile behind")
	}
	second := run(sess, "What was the code word I gave you? Reply only the code word. Do not use tools.")
	pid2 := sess.(engine.SessionInspector).PID()
	if !strings.Contains(second.Text, "violet-river-4827") || pid1 == pid2 {
		t.Fatalf("resume failed: old PID=%d new PID=%d answer=%q", pid1, pid2, second.Text)
	}
	if first.Terminal.Checkpoint.ProviderSessionID != second.Terminal.Checkpoint.ProviderSessionID {
		t.Fatal("resume changed the native session ID")
	}
	raw, err := second.Terminal.Checkpoint.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Close(ctx); err != nil {
		t.Fatal(err)
	}
	cp, err := engine.UnmarshalCheckpoint(raw)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := engine.New()
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close(context.Background())
	restored, err := fresh.OpenSession(ctx, spec, engine.Resume(cp))
	if err != nil {
		t.Fatal(err)
	}
	third := run(restored, "What was the code word? Reply only that code word. Do not use tools.")
	if !strings.Contains(third.Text, "violet-river-4827") {
		t.Fatalf("conversation lost after engine restart: %q", third.Text)
	}
	t.Logf("Preserved session across idle eviction and engine restart; PIDs %d -> %d -> %d", pid1, pid2, restored.(engine.SessionInspector).PID())
}
