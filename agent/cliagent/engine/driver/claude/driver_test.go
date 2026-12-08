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
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/driver/claude"
)

const envMockClaude = "CLIAGENT_MOCK_CLAUDE_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(envMockClaude) == "1" {
		os.Exit(runMockClaudeCLI())
	}
	os.Exit(m.Run())
}

func runMockClaudeCLI() int {
	// Support `--version` for Inspect tests.
	for _, a := range os.Args[1:] {
		if a == "--version" {
			fmt.Println("2.1.332 (Claude Code)")
			return 0
		}
	}

	sessID := "claude-mock-sess-1"
	wd, _ := os.Getwd()
	project := strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(wd)
	transcript := filepath.Join(os.Getenv(claude.ConfigDirEnv), "projects", project, sessID+".jsonl")
	var history []string
	for i, arg := range os.Args[1:] {
		if arg == "--resume" {
			if os.Args[i+2] != sessID {
				return 1
			}
			raw, err := os.ReadFile(transcript)
			if err != nil || json.Unmarshal(raw, &history) != nil {
				fmt.Fprintln(os.Stderr, "No conversation found with session ID:", sessID)
				return 1
			}
		}
	}

	var writeMu sync.Mutex
	emit := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	model := "claude-haiku-5-5"
	perm := "default"

	var (
		mu       sync.Mutex
		ctrlResp = make(map[string]chan map[string]any)
		softCh   = make(chan struct{}, 4)
		steerCh  = make(chan string, 4)
		turnWG   sync.WaitGroup
	)

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var frame map[string]any
		if err := json.Unmarshal(sc.Bytes(), &frame); err != nil {
			continue
		}
		switch frame["type"] {
		case "control_request":
			reqID, _ := frame["request_id"].(string)
			reqBody, _ := frame["request"].(map[string]any)
			sub, _ := reqBody["subtype"].(string)
			switch sub {
			case "initialize":
				emit(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response": map[string]any{
							"claude_code_version":     "2.1.332",
							"current_permission_mode": perm,
							"models": []map[string]any{
								{"value": "default", "resolvedModel": "claude-opus-5-5", "displayName": "Default", "supportsEffort": true, "supportedEffortLevels": []string{"low", "high"}},
							},
						},
					},
				})
			case "set_model":
				if m, ok := reqBody["model"].(string); ok {
					model = m
				}
				emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": reqID}})
			case "set_permission_mode":
				if pm, ok := reqBody["mode"].(string); ok {
					perm = pm
				}
				emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": reqID}})
			case "interrupt":
				select {
				case softCh <- struct{}{}:
				default:
				}
				emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": reqID}})
			}

		case "control_response":
			respBody, _ := frame["response"].(map[string]any)
			reqID, _ := respBody["request_id"].(string)
			mu.Lock()
			ch := ctrlResp[reqID]
			delete(ctrlResp, reqID)
			mu.Unlock()
			if ch != nil {
				ch <- respBody
			}

		case "user":
			msg, _ := frame["message"].(map[string]any)
			content, _ := msg["content"].(string)
			if prio, ok := frame["priority"].(string); ok && prio != "" {
				steerCh <- prio + ":" + content
				continue
			}

			turnWG.Add(1)
			go func(prompt string) {
				defer turnWG.Done()
				writeMu.Lock()
				previous := ""
				if len(history) > 0 {
					previous = history[len(history)-1]
				}
				history = append(history, prompt)
				raw, _ := json.Marshal(history)
				_ = os.MkdirAll(filepath.Dir(transcript), 0o700)
				_ = os.WriteFile(transcript, raw, 0o600)
				writeMu.Unlock()
				emit(map[string]any{"type": "system", "subtype": "init", "session_id": sessID, "model": model})
				switch prompt {
				case "RECALL_LAST_PROMPT":
					emit(map[string]any{"type": "result", "subtype": "success", "session_id": sessID, "result": previous})
				case "AUTH_401_PITFALL":
					// Reproduce real Claude 2.1.303+ 401 pitfall: subtype="success" with is_error=true!
					fmt.Fprintln(os.Stderr, "Authorization: Bearer sk-claude-leaked-token-999999")
					emit(map[string]any{
						"type":             "result",
						"subtype":          "success",
						"is_error":         true,
						"api_error_status": 401,
						"session_id":       sessID,
						"result":           "Invalid bearer token sk-claude-leaked-token-999999",
					})
				case "HITL_APPROVAL":
					reqID := "can-use-1"
					ch := make(chan map[string]any, 1)
					mu.Lock()
					ctrlResp[reqID] = ch
					mu.Unlock()
					emit(map[string]any{
						"type":       "control_request",
						"request_id": reqID,
						"request": map[string]any{
							"subtype":     "can_use_tool",
							"tool_name":   "Bash",
							"tool_use_id": "tu-1",
							"input":       map[string]any{"command": "echo hi"},
						},
					})
					resp := <-ch
					inner, _ := resp["response"].(map[string]any)
					beh, _ := inner["behavior"].(string)
					emit(map[string]any{"type": "stream_event", "session_id": sessID, "event": map[string]any{
						"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "approval=" + beh},
					}})
					emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": sessID, "result": "approval=" + beh})
				case "SOFT_INTERRUPT":
					emit(map[string]any{"type": "stream_event", "session_id": sessID, "event": map[string]any{
						"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "part1"},
					}})
					<-softCh
					emit(map[string]any{"type": "result", "subtype": "interrupted", "terminal_reason": "interrupted", "is_error": false, "session_id": sessID})
				case "STEER_TEST":
					emit(map[string]any{"type": "stream_event", "session_id": sessID, "event": map[string]any{
						"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "wait_steer"},
					}})
					st := <-steerCh
					emit(map[string]any{"type": "stream_event", "session_id": sessID, "event": map[string]any{
						"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "|" + st},
					}})
					emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": sessID, "result": "wait_steer|" + st})
				default:
					emit(map[string]any{"type": "stream_event", "session_id": sessID, "event": map[string]any{
						"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": "plan"},
					}})
					emit(map[string]any{"type": "stream_event", "session_id": sessID, "event": map[string]any{
						"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "reply:" + prompt + "|m=" + model + "|p=" + perm},
					}})
					emit(map[string]any{
						"type":           "result",
						"subtype":        "success",
						"is_error":       false,
						"session_id":     sessID,
						"total_cost_usd": 0.002,
						"usage":          map[string]any{"input_tokens": 12, "output_tokens": 6},
						"result":         "reply:" + prompt + "|m=" + model + "|p=" + perm,
					})
				}
			}(content)
		}
	}
	turnWG.Wait()
	return 0
}

func newMockClaudeDriver(t *testing.T) *claude.Driver {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return claude.New(claude.Config{
		Binary:    exe,
		ExtraArgs: []string{"-test.run=^$"},
	})
}

func TestClaudeDriverProtocolLifecycleHITLSteerAnd401Pitfall(t *testing.T) {
	clk := engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	eng, err := engine.New(engine.WithClock(clk))
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close(context.Background())

	ws := t.TempDir()
	drv := newMockClaudeDriver(t)
	spec := engine.AgentSpec{
		Name:    "claude-test",
		Driver:  drv,
		WorkDir: ws,
		Auth: engine.AuthSpec{
			Mode:     engine.AuthModeBearer,
			Token:    "sk-claude-leaked-token-999999",
			ExtraEnv: map[string]string{envMockClaude: "1"},
		},
	}

	// 1. Multi-turn streaming + hot switch + same PID reuse.
	sess, err := eng.OpenSession(context.Background(), spec)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(context.Background())

	t1, err := sess.Send(context.Background(), engine.Input{Text: "hello"})
	if err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	res1, err := t1.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait 1: %v", err)
	}
	if res1.Text != "reply:hello|m=claude-haiku-5-5|p=default" || res1.Reasoning != "plan" || res1.Usage.CostUSD != 0.002 {
		t.Fatalf("unexpected Turn 1 result: %+v", res1)
	}
	pid1 := sess.(engine.SessionInspector).PID()

	hc := sess.(engine.HotController)
	if err := hc.SetModel(context.Background(), "claude-opus-5-5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if err := hc.SetPermissionMode(context.Background(), engine.PermissionAcceptEdits); err != nil {
		t.Fatalf("SetPermissionMode: %v", err)
	}

	t2, _ := sess.Send(context.Background(), engine.Input{Text: "second"})
	res2, _ := t2.Wait(context.Background())
	if !strings.Contains(res2.Text, "m=claude-opus-5-5|p=acceptEdits") {
		t.Fatalf("expected hot-switched model & permission, got %q", res2.Text)
	}
	if pid2 := sess.(engine.SessionInspector).PID(); pid1 != pid2 {
		t.Fatalf("expected same PID reuse after hot control switch: %d != %d", pid1, pid2)
	}

	// 2. HITL can_use_tool Tier-3 Respond.
	t3, _ := sess.Send(context.Background(), engine.Input{Text: "HITL_APPROVAL"})
	for ev := range t3.Events() {
		if dr, ok := ev.Payload.(engine.DecisionRequested); ok {
			if err := t3.(engine.Responder).Respond(context.Background(), dr.Request.RequestID, engine.DecisionResponse{
				Outcome: engine.DecisionAllow,
			}); err != nil {
				t.Fatalf("Respond: %v", err)
			}
		}
	}
	res3, _ := t3.Wait(context.Background())
	if res3.Text != "approval=allow" {
		t.Fatalf("expected approval=allow, got %q", res3.Text)
	}

	// 3. Soft interrupt.
	t4, _ := sess.Send(context.Background(), engine.Input{Text: "SOFT_INTERRUPT"})
	for ev := range t4.Events() {
		if td, ok := ev.Payload.(engine.TextDelta); ok && td.Delta == "part1" {
			_ = t4.Cancel(context.Background(), engine.CancelSoft)
		}
	}
	res4, _ := t4.Wait(context.Background())
	if res4.Terminal.Status != engine.TurnStatusInterrupted || res4.Terminal.Disposition != engine.DispositionReusable {
		t.Fatalf("expected reusable interrupted turn, got %+v", res4.Terminal)
	}

	// 4. Steer with PriorityNow.
	t5, _ := sess.Send(context.Background(), engine.Input{Text: "STEER_TEST"})
	for ev := range t5.Events() {
		if td, ok := ev.Payload.(engine.TextDelta); ok && td.Delta == "wait_steer" {
			_ = t5.(engine.Steerer).Steer(context.Background(), engine.Input{Text: "urgent"}, engine.SteerNow)
		}
	}
	res5, _ := t5.Wait(context.Background())
	if res5.Text != "wait_steer|now:urgent" {
		t.Fatalf("expected steered text, got %q", res5.Text)
	}

	// 5. Real Claude 2.1.303+ 401 pitfall: subtype="success" with is_error=true => FailureAuth + secret redacted!
	t6, _ := sess.Send(context.Background(), engine.Input{Text: "AUTH_401_PITFALL"})
	res6, _ := t6.Wait(context.Background())
	if res6.Terminal.Status != engine.TurnStatusFailed || res6.Terminal.Disposition != engine.DispositionBroken || res6.Terminal.Checkpoint != nil {
		t.Fatalf("expected broken failed turn on 401 pitfall, got %+v", res6.Terminal)
	}
	if res6.Terminal.Failure == nil || res6.Terminal.Failure.Kind != engine.FailureAuth {
		t.Fatalf("expected FailureAuth, got %+v", res6.Terminal.Failure)
	}
	if strings.Contains(res6.Terminal.Failure.Message, "sk-claude-leaked") || strings.Contains(res6.Terminal.Failure.Detail, "sk-claude-leaked") {
		t.Fatalf("bearer token leaked in Failure: %+v", res6.Terminal.Failure)
	}
}

func TestClaudeResumeAfterProfileRemoval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	clock := engine.NewFakeClock(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	eng, err := engine.New(engine.WithClock(clock), engine.WithIdleTTL(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(context.Background())
	profileRoot := t.TempDir()
	spec := engine.AgentSpec{
		Driver:  newMockClaudeDriver(t),
		WorkDir: t.TempDir(),
		Overlay: engine.EnvOverlay{ProfileRoot: profileRoot},
		Auth:    engine.AuthSpec{ExtraEnv: map[string]string{envMockClaude: "1"}},
	}
	sess, err := eng.OpenSession(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	run := func(s engine.Session, text string) *engine.Result {
		t.Helper()
		turn, err := s.Send(ctx, engine.Input{Text: text})
		if err != nil {
			t.Fatal(err)
		}
		res, err := turn.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if res.Terminal.Status != engine.TurnStatusCompleted {
			t.Fatalf("turn failed: %+v", res.Terminal)
		}
		return res
	}
	run(sess, "remember violet-river-4827")
	pid1 := sess.(engine.SessionInspector).PID()
	select {
	case <-clock.WaitForTimers(1):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	clock.Advance(2 * time.Minute)
	// The reaper rearms its timer only after process and profile cleanup.
	select {
	case <-clock.WaitForTimers(1):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if sess.(engine.SessionInspector).PID() != 0 {
		t.Fatal("idle process was not evicted")
	}
	if entries, _ := os.ReadDir(profileRoot); len(entries) != 0 {
		t.Fatalf("old profile retained after eviction: %v", entries)
	}
	res := run(sess, "RECALL_LAST_PROMPT")
	if res.Text != "remember violet-river-4827" {
		t.Fatalf("conversation lost after idle eviction: %q", res.Text)
	}
	if pid := sess.(engine.SessionInspector).PID(); pid == 0 || pid == pid1 {
		t.Fatalf("expected a new resident PID, got %d", pid)
	}
	data, err := res.Terminal.Checkpoint.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := eng.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(profileRoot); len(entries) != 0 {
		t.Fatalf("old profile retained after close: %v", entries)
	}
	checkpoint, err := engine.UnmarshalCheckpoint(data)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := engine.New()
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close(context.Background())
	restored, err := fresh.OpenSession(ctx, spec, engine.Resume(checkpoint))
	if err != nil {
		t.Fatal(err)
	}
	res = run(restored, "RECALL_LAST_PROMPT")
	if res.Text != "RECALL_LAST_PROMPT" {
		t.Fatalf("conversation lost after engine restart: %q", res.Text)
	}
}

func TestInspectModels(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, err := newMockClaudeDriver(t).Inspect(ctx, engine.InspectRequest{WorkDir: t.TempDir(), ProbeAuth: true, Auth: engine.AuthSpec{ExtraEnv: map[string]string{envMockClaude: "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Models) == 0 || len(report.Models[0].ReasoningEfforts) != 2 {
		t.Fatalf("missing native model catalog: %+v", report)
	}
}
