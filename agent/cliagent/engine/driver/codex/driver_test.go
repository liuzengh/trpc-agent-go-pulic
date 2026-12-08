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
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/driver/codex"
	proto "trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/protocol/codexappserver"
)

const envMockCodex = "CLIAGENT_MOCK_CODEX_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(envMockCodex) == "1" {
		os.Exit(runMockCodexAppServer())
	}
	os.Exit(m.Run())
}

func mockRolloutPath(codexHome, threadID string) string {
	return filepath.Join(codexHome, "sessions", "2026", "12", "08", "rollout-2026-12-08T00-00-00-"+threadID+".jsonl")
}

func appendMockRollout(codexHome, threadID, prompt string) error {
	p := mockRolloutPath(codexHome, threadID)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	line, _ := json.Marshal(map[string]string{"thread_id": threadID, "prompt": prompt})
	_, err = f.Write(append(line, '\n'))
	return err
}

func readMockLastPrompt(codexHome, threadID string) (string, bool) {
	raw, err := os.ReadFile(mockRolloutPath(codexHome, threadID))
	if err != nil {
		return "", false
	}
	var last string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var rec struct {
			Prompt string `json:"prompt"`
		}
		if json.Unmarshal([]byte(line), &rec) == nil && rec.Prompt != "" {
			last = rec.Prompt
		}
	}
	return last, true
}

func runMockCodexAppServer() int {
	for _, a := range os.Args[1:] {
		if a == "--version" {
			fmt.Println("codex-cli 0.169.1")
			return 0
		}
	}

	codexHome := os.Getenv("CODEX_HOME")
	var writeMu sync.Mutex
	emit := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var (
		mu           sync.Mutex
		activeThread = "thr-mock-1"
		lastDevInstr string
		activeTurnID string
		turnNumber   int
		serverRespCh = make(map[string]chan map[string]any)
		steerCh      = make(chan string, 4)
		interruptCh  = make(chan struct{}, 4)
		turnWG       sync.WaitGroup
	)

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			continue
		}
		method, _ := msg["method"].(string)
		id := msg["id"]
		if method == "" && id != nil {
			key := fmt.Sprint(id)
			mu.Lock()
			ch := serverRespCh[key]
			delete(serverRespCh, key)
			mu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}

		params, _ := msg["params"].(map[string]any)
		switch method {
		case proto.MethodInitialize:
			// Deliberately omit "jsonrpc":"2.0" and push an async server notification
			// immediately after initialize (reproducing real codex app-server 0.169.1 quirks).
			emit(map[string]any{
				"id": id,
				"result": map[string]any{
					"userAgent": "codex-mock/0.169.1",
					"codexHome": codexHome,
				},
			})
			emit(map[string]any{
				"method": "remoteControl/status/changed",
				"params": map[string]any{"status": "disabled"},
			})

		case proto.MethodModelList:
			emit(map[string]any{"id": id, "result": map[string]any{"data": []any{map[string]any{"id": "gpt-6-luna", "model": "gpt-6-luna", "displayName": "GPT-6-Luna", "isDefault": true, "supportedReasoningEfforts": []any{map[string]any{"reasoningEffort": "low"}, map[string]any{"reasoningEffort": "high"}}, "defaultReasoningEffort": "low"}}}})
		case proto.MethodThreadStart:
			lastDevInstr, _ = params["developerInstructions"].(string)
			activeThread = "thr-mock-1"
			_ = appendMockRollout(codexHome, activeThread, "")
			emit(map[string]any{
				"id": id,
				"result": map[string]any{
					"thread": map[string]any{"id": activeThread},
					"model":  "gpt-5.4",
				},
			})

		case proto.MethodThreadResume:
			lastDevInstr, _ = params["developerInstructions"].(string)
			thrID, _ := params["threadId"].(string)
			// Require the native rollout file to actually exist in CODEX_HOME (just like real Codex).
			if _, ok := readMockLastPrompt(codexHome, thrID); !ok {
				emit(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32000, "message": "thread rollout not found in CODEX_HOME: " + thrID},
				})
				continue
			}
			activeThread = thrID
			emit(map[string]any{
				"id": id,
				"result": map[string]any{
					"thread": map[string]any{"id": thrID},
				},
			})

		case proto.MethodThreadFork:
			thrID, _ := params["threadId"].(string)
			prevPrompt, ok := readMockLastPrompt(codexHome, thrID)
			if !ok {
				emit(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32000, "message": "source rollout not found for fork: " + thrID},
				})
				continue
			}
			forkedID := thrID + "-fork"
			activeThread = forkedID
			_ = appendMockRollout(codexHome, forkedID, prevPrompt)
			emit(map[string]any{
				"id": id,
				"result": map[string]any{
					"thread": map[string]any{"id": forkedID},
				},
			})

		case proto.MethodTurnSteer:
			// Codex 0.169.1 requires the native active turn ID as a precondition.
			expectedID, present := params["expectedTurnId"].(string)
			if !present || expectedID == "" || expectedID != activeTurnID {
				emit(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32600, "message": "missing or mismatched expectedTurnId"},
				})
				continue
			}
			inputs, _ := params["input"].([]any)
			var text string
			if len(inputs) > 0 {
				if first, ok := inputs[0].(map[string]any); ok {
					text, _ = first["text"].(string)
				}
			}
			steerCh <- text
			emit(map[string]any{"id": id, "result": map[string]any{}})

		case proto.MethodTurnInterrupt:
			select {
			case interruptCh <- struct{}{}:
			default:
			}
			emit(map[string]any{"id": id, "result": map[string]any{}})

		case proto.MethodTurnStart:
			turnNumber++
			activeTurnID = fmt.Sprintf("turn-codex-%d", turnNumber)
			inputs, _ := params["input"].([]any)
			var prompt string
			if len(inputs) > 0 {
				if first, ok := inputs[0].(map[string]any); ok {
					prompt, _ = first["text"].(string)
				}
			}
			if prompt == "ECHO_EFFORT" {
				prompt = fmt.Sprintf("effort=%v", params["effort"])
			}
			thrID, _ := params["threadId"].(string)
			if thrID == "" {
				thrID = activeThread
			}
			emit(map[string]any{
				"id": id,
				"result": map[string]any{
					"turn": map[string]any{"id": activeTurnID, "status": "inProgress"},
				},
			})

			turnWG.Add(1)
			go func(tid, turnID, p, dev string) {
				defer turnWG.Done()
				emit(map[string]any{"method": proto.NotifTurnStarted, "params": map[string]any{"turn": map[string]any{"id": turnID}}})
				switch p {
				case "APPROVAL":
					ch := make(chan map[string]any, 1)
					mu.Lock()
					serverRespCh["srv-cmd-1"] = ch
					mu.Unlock()
					emit(map[string]any{
						"id":     "srv-cmd-1",
						"method": proto.ReqCommandExecutionApproval,
						"params": map[string]any{"command": "rm -rf /tmp/foo"},
					})
					resp := <-ch
					resMap, _ := resp["result"].(map[string]any)
					dec, _ := resMap["decision"].(string)
					_ = appendMockRollout(codexHome, tid, p)
					emit(map[string]any{"method": proto.NotifAgentMessageDelta, "params": map[string]any{"delta": "cmd=" + dec}})
					emit(map[string]any{"method": proto.NotifTurnCompleted, "params": map[string]any{"turn": map[string]any{"id": turnID, "status": "completed"}}})
				case "STEER":
					emit(map[string]any{"method": proto.NotifAgentMessageDelta, "params": map[string]any{"delta": "begin;"}})
					st := <-steerCh
					_ = appendMockRollout(codexHome, tid, st)
					emit(map[string]any{"method": proto.NotifAgentMessageDelta, "params": map[string]any{"delta": "steered=" + st}})
					emit(map[string]any{"method": proto.NotifTurnCompleted, "params": map[string]any{"turn": map[string]any{"id": turnID, "status": "completed"}}})
				case "ERROR_EMPTY", "ERROR_DETAILS", "ERROR_ENCRYPTED":
					message, detail := "", ""
					if p == "ERROR_DETAILS" {
						detail = "HTTP 400 invalid_encrypted_content: cannot verify reasoning item; sk-codex-error-secret"
					} else if p == "ERROR_ENCRYPTED" {
						message = "invalid_encrypted_content: encrypted content could not be decrypted or parsed"
					}
					emit(map[string]any{"method": proto.NotifTurnCompleted, "params": map[string]any{
						"threadId": tid,
						"turn": map[string]any{"id": turnID, "status": "failed", "error": map[string]any{
							"message": message, "codexErrorInfo": "other", "additionalDetails": detail,
						}},
					}})
				case "INTERRUPT":
					emit(map[string]any{"method": proto.NotifAgentMessageDelta, "params": map[string]any{"delta": "running"}})
					<-interruptCh
					emit(map[string]any{"method": proto.NotifTurnCompleted, "params": map[string]any{"turn": map[string]any{"id": turnID, "status": "interrupted"}}})
				case "RECALL_LAST_PROMPT":
					prev, _ := readMockLastPrompt(codexHome, tid)
					_ = appendMockRollout(codexHome, tid, prev)
					emit(map[string]any{"method": proto.NotifAgentMessageDelta, "params": map[string]any{"delta": prev}})
					emit(map[string]any{"method": proto.NotifTurnCompleted, "params": map[string]any{"turn": map[string]any{"id": turnID, "status": "completed"}}})
				default:
					_ = appendMockRollout(codexHome, tid, p)
					emit(map[string]any{"method": proto.NotifReasoningTextDelta, "params": map[string]any{"delta": "think"}})
					emit(map[string]any{"method": proto.NotifAgentMessageDelta, "params": map[string]any{"delta": "ok:" + p + "|dev=" + dev}})
					emit(map[string]any{"method": proto.NotifTurnCompleted, "params": map[string]any{"turn": map[string]any{"id": turnID, "status": "completed"}}})
				}
			}(thrID, activeTurnID, prompt, lastDevInstr)
		}
	}
	turnWG.Wait()
	return 0
}

func newMockCodexDriver(t *testing.T) *codex.Driver {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return codex.New(codex.Config{
		Binary:    exe,
		ExtraArgs: []string{"-test.run=^$"},
	})
}

func TestCodexDriverAppServerResumeForkHITLSteerAndSanitize(t *testing.T) {
	if got := proto.SanitizePrompt("hello\xffworld"); got != "helloworld" {
		t.Fatalf("SanitizePrompt failed: got %q", got)
	}

	eng, err := engine.New(engine.WithClock(engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))))
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close(context.Background())

	ws := t.TempDir()
	drv := newMockCodexDriver(t)
	spec := engine.AgentSpec{
		Name:    "codex-test",
		Driver:  drv,
		WorkDir: ws,
		Auth: engine.AuthSpec{
			APIKey:   "sk-codex-test-123456",
			ExtraEnv: map[string]string{envMockCodex: "1"},
		},
		Overlay: engine.EnvOverlay{
			SystemPrompt: "strict-go-rules",
		},
	}

	// 1. Thread start + streaming + self-contained checkpoint with rollout Data.
	s1, err := eng.OpenSession(context.Background(), spec)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	t1, _ := s1.Send(context.Background(), engine.Input{Text: "hello"})
	res1, _ := t1.Wait(context.Background())
	if res1.Text != "ok:hello|dev=strict-go-rules" || res1.Reasoning != "think" || res1.Terminal.Checkpoint == nil {
		t.Fatalf("unexpected Turn 1: %+v", res1)
	}
	if len(res1.Terminal.Checkpoint.Data) == 0 {
		t.Fatal("expected non-empty Checkpoint.Data carrying Codex rollout transcript")
	}
	cp := *res1.Terminal.Checkpoint

	// 2. ServerRequest HITL approval.
	t2, _ := s1.Send(context.Background(), engine.Input{Text: "APPROVAL"})
	for ev := range t2.Events() {
		if dr, ok := ev.Payload.(engine.DecisionRequested); ok {
			_ = t2.(engine.Responder).Respond(context.Background(), dr.Request.RequestID, engine.DecisionResponse{
				Outcome: engine.DecisionAllow,
			})
		}
	}
	res2, _ := t2.Wait(context.Background())
	if res2.Text != "cmd=accept" {
		t.Fatalf("expected cmd=accept, got %q", res2.Text)
	}

	// 3. Each steer must use its current native turn ID, including on a reused process.
	for _, priority := range []engine.SteerPriority{engine.SteerNext, engine.SteerLater} {
		t3, err := s1.Send(context.Background(), engine.Input{Text: "STEER"})
		if err != nil {
			t.Fatal(err)
		}
		for ev := range t3.Events() {
			if td, ok := ev.Payload.(engine.TextDelta); ok && td.Delta == "begin;" {
				st := t3.(engine.Steerer)
				if err := st.Steer(context.Background(), engine.Input{Text: "blocked"}, engine.SteerNow); err == nil {
					t.Error("expected Fail-Closed *CapabilityError on Codex SteerNow")
				}
				if err := st.Steer(context.Background(), engine.Input{Text: "next-msg"}, priority); err != nil {
					t.Fatalf("Steer(%s): %v", priority, err)
				}
			}
		}
		res3, err := t3.Wait(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if res3.Text != "begin;steered=next-msg" {
			t.Fatalf("unexpected steer output: %q", res3.Text)
		}
	}

	// 4. Close (destroys old CODEX_HOME) and Resume: verifies rollout restored & developerInstructions re-sent!
	_ = s1.Close(context.Background())
	s2, err := eng.OpenSession(context.Background(), spec, engine.Resume(cp))
	if err != nil {
		t.Fatalf("OpenSession Resume: %v", err)
	}
	defer s2.Close(context.Background())
	t4, _ := s2.Send(context.Background(), engine.Input{Text: "after-resume"})
	res4, _ := t4.Wait(context.Background())
	if res4.ProviderSessionID != cp.ProviderSessionID || !strings.Contains(res4.Text, "dev=strict-go-rules") {
		t.Fatalf("resume failed to preserve thread or developerInstructions: %+v", res4)
	}

	// 5. Fork from checkpoint after old CODEX_HOME is gone: verifies source rollout restored before thread/fork!
	s3, err := eng.OpenSession(context.Background(), spec, engine.Fork(cp))
	if err != nil {
		t.Fatalf("OpenSession Fork: %v", err)
	}
	defer s3.Close(context.Background())
	t5, _ := s3.Send(context.Background(), engine.Input{Text: "RECALL_LAST_PROMPT"})
	res5, _ := t5.Wait(context.Background())
	if res5.ProviderSessionID != cp.ProviderSessionID+"-fork" || res5.Text != "hello" {
		t.Fatalf("expected forked thread preserving rollout history 'hello', got id=%q text=%q", res5.ProviderSessionID, res5.Text)
	}
}

func TestCodexResumeAndForkAfterIdleEvictionAndEngineRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clock := engine.NewFakeClock(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
	eng, err := engine.New(engine.WithClock(clock), engine.WithIdleTTL(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(context.Background())

	profileRoot := t.TempDir()
	spec := engine.AgentSpec{
		Name:    "codex-evict",
		Driver:  newMockCodexDriver(t),
		WorkDir: t.TempDir(),
		Auth: engine.AuthSpec{
			APIKey:   "sk-codex-evict-123",
			ExtraEnv: map[string]string{envMockCodex: "1"},
		},
		Overlay: engine.EnvOverlay{ProfileRoot: profileRoot},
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

	first := run(sess, "secret-token-cedar-9021")
	pid1 := sess.(engine.SessionInspector).PID()

	// Trigger deterministic idle eviction via FakeClock -> destroys old CODEX_HOME completely.
	<-clock.WaitForTimers(1)
	clock.Advance(2 * time.Minute)
	<-clock.WaitForTimers(1)
	if sess.(engine.SessionInspector).PID() != 0 {
		t.Fatal("resident codex process was not evicted")
	}
	if entries, _ := os.ReadDir(profileRoot); len(entries) != 0 {
		t.Fatalf("old CODEX_HOME remained after eviction: %v", entries)
	}

	// Next turn on same session must restore rollout into a fresh CODEX_HOME and recall history.
	second := run(sess, "RECALL_LAST_PROMPT")
	pid2 := sess.(engine.SessionInspector).PID()
	if second.Text != "secret-token-cedar-9021" || pid2 == 0 || pid2 == pid1 {
		t.Fatalf("resume after eviction failed: pid1=%d pid2=%d text=%q", pid1, pid2, second.Text)
	}
	if first.Terminal.Checkpoint.ProviderSessionID != second.Terminal.Checkpoint.ProviderSessionID {
		t.Fatalf("resume changed thread ID: %q != %q", first.Terminal.Checkpoint.ProviderSessionID, second.Terminal.Checkpoint.ProviderSessionID)
	}

	// Serialize Checkpoint, shut down engine completely, and restore in a brand-new Engine.
	rawCP, err := second.Terminal.Checkpoint.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	_ = sess.Close(ctx)
	_ = eng.Close(ctx)
	if entries, _ := os.ReadDir(profileRoot); len(entries) != 0 {
		t.Fatalf("old CODEX_HOME remained after engine close: %v", entries)
	}

	cp, err := engine.UnmarshalCheckpoint(rawCP)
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
	third := run(restored, "RECALL_LAST_PROMPT")
	if third.Text != "secret-token-cedar-9021" {
		t.Fatalf("history lost after engine restart: got %q", third.Text)
	}
}

func TestCodexFailureDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		prompt  string
		kind    engine.FailureKind
		code    string
		message string
	}{
		{"ERROR_EMPTY", engine.FailureInternal, "other", "without an error message"},
		{"ERROR_DETAILS", engine.FailureInvalidRequest, "invalid_encrypted_content", "cannot verify reasoning item"},
		{"ERROR_ENCRYPTED", engine.FailureInvalidRequest, "invalid_encrypted_content", "could not be decrypted or parsed"},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			eng, err := engine.New()
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close(context.Background())
			res, err := eng.RunOnce(ctx, engine.AgentSpec{
				Name: "codex-error", Driver: newMockCodexDriver(t), WorkDir: t.TempDir(),
				Auth: engine.AuthSpec{APIKey: "sk-codex-error-secret", ExtraEnv: map[string]string{envMockCodex: "1"}},
			}, engine.Input{Text: tc.prompt})
			if err != nil {
				t.Fatal(err)
			}
			f := res.Terminal.Failure
			if f == nil || f.Kind != tc.kind || f.Code != tc.code || !strings.Contains(f.Message, tc.message) {
				t.Fatalf("unexpected failure: %+v", f)
			}
			if strings.Contains(f.Message+f.Detail, "sk-codex-error-secret") {
				t.Fatal("diagnostics exposed credentials")
			}
			if res.Terminal.Status != engine.TurnStatusFailed || res.Terminal.Disposition != engine.DispositionBroken || res.Terminal.Checkpoint != nil {
				t.Fatalf("unexpected terminal: %+v", res.Terminal)
			}
			if tc.prompt == "ERROR_EMPTY" && (strings.Contains(f.Message, "HTTP 400") || !strings.Contains(f.Detail, `"codexErrorInfo":"other"`)) {
				t.Fatalf("empty native error lost its evidence or inferred an HTTP status: %+v", f)
			}
		})
	}
}

func TestInspectModels(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, err := newMockCodexDriver(t).Inspect(ctx, engine.InspectRequest{WorkDir: t.TempDir(), ProbeAuth: true, Auth: engine.AuthSpec{ExtraEnv: map[string]string{envMockCodex: "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Models) == 0 {
		t.Fatalf("missing native model catalog: %+v", report)
	}
}

func TestReasoningEffortSurvivesRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	eng, err := engine.New()
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(ctx)
	spec := engine.AgentSpec{Name: "effort", Driver: newMockCodexDriver(t), WorkDir: t.TempDir(), Auth: engine.AuthSpec{ExtraEnv: map[string]string{envMockCodex: "1"}}, Overlay: engine.EnvOverlay{Model: "gpt-6-luna", ReasoningEffort: "none"}}
	sess, err := eng.OpenSession(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	for _, effort := range []string{"none", "high", ""} {
		sess.(engine.SessionInspector).UpdateOverlay(func(ov *engine.EnvOverlay) { ov.ReasoningEffort = effort })
		turn, err := sess.Send(ctx, engine.Input{Text: "ECHO_EFFORT"})
		if err != nil {
			t.Fatal(err)
		}
		result, err := turn.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := effort
		if want == "" {
			want = "<nil>"
		}
		if !strings.Contains(result.Text, "effort="+want) || result.Terminal.Checkpoint == nil {
			t.Fatalf("effort %q lost: %+v", effort, result)
		}
		nextPID := sess.(engine.SessionInspector).PID()
		if nextPID == pid {
			t.Fatal("changing effort did not restart the native process")
		}
		pid = nextPID
	}
}
