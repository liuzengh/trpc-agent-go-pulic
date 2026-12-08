//go:build live_codex

//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package codex_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/driver/codex"
)

func liveCodexEnv(t *testing.T) (apiKey, baseURL, model string) {
	t.Helper()
	apiKey = os.Getenv("OPENAI_API_KEY")
	baseURL = os.Getenv("OPENAI_BASE_URL")
	if baseURL == "" {
		baseURL = os.Getenv("BASE_URL")
	}
	model = os.Getenv("MODEL_NAME")
	if apiKey == "" {
		t.Fatal("live_codex requires explicit OPENAI_API_KEY in environment")
	}
	return apiKey, baseURL, model
}

func TestLiveCodexSmoke(t *testing.T) {
	apiKey, baseURL, model := liveCodexEnv(t)

	eng, err := engine.New()
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close(context.Background())

	drv := codex.New(codex.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	rep, err := eng.Inspect(ctx, drv, engine.InspectRequest{
		Auth: engine.AuthSpec{APIKey: apiKey, BaseURL: baseURL},
	})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	t.Logf("Inspect Codex: installed=%v version=%q compat=%s", rep.Installed, rep.Version, rep.CompatStatus)
	if !rep.Installed {
		t.Fatalf("codex binary not installed: %s", rep.Error)
	}

	res, err := eng.RunOnce(ctx, engine.AgentSpec{
		Name:    "live-codex",
		Driver:  drv,
		WorkDir: t.TempDir(),
		Auth: engine.AuthSpec{
			APIKey:  apiKey,
			BaseURL: baseURL,
		},
		Overlay: engine.EnvOverlay{
			Model: model,
		},
	}, engine.Input{Text: "Reply with exactly: OK"})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	t.Logf("Codex Turn: status=%s text=%q failure=%+v", res.Terminal.Status, res.Text, res.Terminal.Failure)
	if res.Terminal.Status != engine.TurnStatusCompleted || !strings.Contains(res.Text, "OK") {
		t.Fatalf("unexpected Codex result: status=%s text=%q failure=%+v", res.Terminal.Status, res.Text, res.Terminal.Failure)
	}
}

func TestLiveCodexResumeAfterEviction(t *testing.T) {
	apiKey, baseURL, model := liveCodexEnv(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	clock := engine.NewFakeClock(time.Now())
	eng, err := engine.New(engine.WithClock(clock), engine.WithIdleTTL(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(context.Background())

	profileRoot := t.TempDir()
	spec := engine.AgentSpec{
		Name:    "live-codex-evict",
		Driver:  codex.New(codex.Config{}),
		WorkDir: t.TempDir(),
		Auth: engine.AuthSpec{
			APIKey:  apiKey,
			BaseURL: baseURL,
		},
		Overlay: engine.EnvOverlay{
			Model:       model,
			ProfileRoot: profileRoot,
		},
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
			detail := ""
			if res.Terminal.Failure != nil {
				detail = res.Terminal.Failure.Detail
			}
			t.Fatalf("turn failed (prompt=%q): %+v detail=%q", prompt, res.Terminal, detail)
		}
		return res
	}

	first := run(sess, "Remember this code word for our conversation: amber-falcon-7319. Reply only ACK. Do not use tools.")
	pid1 := sess.(engine.SessionInspector).PID()

	// Evict resident process via FakeClock and confirm old CODEX_HOME is completely removed.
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
		t.Fatal("codex process was not evicted")
	}
	if files, _ := os.ReadDir(profileRoot); len(files) != 0 {
		t.Fatalf("eviction left old CODEX_HOME behind: %v", files)
	}

	// Turn 2 on same session after eviction must recall the code word.
	second := run(sess, "What was the code word I gave you? Reply only the code word. Do not use tools.")
	pid2 := sess.(engine.SessionInspector).PID()
	if !strings.Contains(second.Text, "amber-falcon-7319") || pid1 == pid2 {
		t.Fatalf("resume after eviction failed: old PID=%d new PID=%d answer=%q", pid1, pid2, second.Text)
	}
	if first.Terminal.Checkpoint.ProviderSessionID != second.Terminal.Checkpoint.ProviderSessionID {
		t.Fatal("resume changed the native Codex thread ID")
	}

	// Close engine completely, restore serialized Checkpoint in a brand-new Engine (Resume + Fork).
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
	if !strings.Contains(third.Text, "amber-falcon-7319") {
		t.Fatalf("conversation lost after engine restart: %q", third.Text)
	}

	forked, err := fresh.OpenSession(ctx, spec, engine.Fork(cp))
	if err != nil {
		t.Fatal(err)
	}
	fourth := run(forked, "What was the code word? Reply only that code word. Do not use tools.")
	if !strings.Contains(fourth.Text, "amber-falcon-7319") {
		t.Fatalf("conversation lost on forked thread after engine restart: %q", fourth.Text)
	}
	if fourth.ProviderSessionID == cp.ProviderSessionID {
		t.Fatalf("expected fork to create a distinct thread ID, got same %q", fourth.ProviderSessionID)
	}

	t.Logf("Preserved Codex thread across idle eviction, engine restart, and fork; PIDs %d -> %d -> %d (fork=%s)",
		pid1, pid2, restored.(engine.SessionInspector).PID(), fourth.ProviderSessionID)
}

func TestLiveCodexSteer(t *testing.T) {
	apiKey, baseURL, model := liveCodexEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	eng, err := engine.New()
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(context.Background())
	sess, err := eng.OpenSession(ctx, engine.AgentSpec{
		Name:    "live-codex-steer",
		Driver:  codex.New(codex.Config{}),
		WorkDir: t.TempDir(),
		Auth:    engine.AuthSpec{APIKey: apiKey, BaseURL: baseURL},
		Overlay: engine.EnvOverlay{Model: model},
	})
	if err != nil {
		t.Fatal(err)
	}

	var firstPID int
	for _, priority := range []engine.SteerPriority{engine.SteerNext, engine.SteerLater} {
		turn, err := sess.Send(ctx, engine.Input{Text: "Do not use tools. List the integers from 1 through 1000, one per line."})
		if err != nil {
			t.Fatal(err)
		}
		steered := false
		marker := "STEER_ACCEPTED_" + string(priority)
		for ev := range turn.Events() {
			if _, ok := ev.Payload.(engine.TurnStarted); ok && !steered {
				err := turn.(engine.Steerer).Steer(ctx, engine.Input{
					Text: "Change of request: stop listing integers. Do not use tools. Reply with exactly: " + marker,
				}, priority)
				if err != nil {
					t.Fatalf("Steer(%s): %v", priority, err)
				}
				steered = true
			}
		}
		res, err := turn.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !steered || res.Terminal.Status != engine.TurnStatusCompleted || !strings.Contains(res.Text, marker) {
			t.Fatalf("steer failed: sent=%v status=%s text=%q failure=%+v", steered, res.Terminal.Status, res.Text, res.Terminal.Failure)
		}
		pid := sess.(engine.SessionInspector).PID()
		if firstPID != 0 && pid != firstPID {
			t.Fatalf("steer replaced the resident process: %d -> %d", firstPID, pid)
		}
		firstPID = pid
		t.Logf("Steer(%s) completed on PID %d: %q", priority, pid, res.Text)
	}
}
