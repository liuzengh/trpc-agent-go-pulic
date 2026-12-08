//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/tool"
)

// SuiteConfig configures the 12-item unified Conformance Suite for a Driver.
type SuiteConfig struct {
	NewDriver            func(t *testing.T) engine.Driver
	NewNoSteerNowDriver  func(t *testing.T) engine.Driver
	NewHangStartupDriver func(t *testing.T) engine.Driver
}

// RunSuite executes all 12 canonical conformance tests from
// docs/02-verification-and-evolution-loop.md against the supplied driver factory.
// All time-dependent assertions use FakeClock with zero time.Sleep.
func RunSuite(t *testing.T, cfg SuiteConfig) {
	t.Run("01_MultiTurnStreamingAndSamePIDReuse", func(t *testing.T) {
		clk := engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
		eng, err := engine.New(engine.WithClock(clk))
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())

		ws := t.TempDir()
		sess, err := eng.OpenSession(context.Background(), engine.AgentSpec{
			Name:    "c01",
			Driver:  cfg.NewDriver(t),
			WorkDir: ws,
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer sess.Close(context.Background())

		// Turn 1
		t1, err := sess.Send(context.Background(), engine.Input{Text: "hello-1"})
		if err != nil {
			t.Fatalf("Send 1: %v", err)
		}
		ev1 := drainEvents(t1.Events())
		res1, err := t1.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait 1: %v", err)
		}
		assertStreamMatchesResult(t, ev1, res1)
		pid1 := extractPID(ev1)
		if pid1 <= 0 {
			t.Fatalf("expected positive PID on Turn 1, got %d", pid1)
		}
		if res1.Terminal.Disposition != engine.DispositionReusable || res1.Terminal.Checkpoint == nil {
			t.Fatalf("expected reusable turn with checkpoint, got %+v", res1.Terminal)
		}

		// Hot-switch model & permission mode if supported.
		if hc, ok := sess.(engine.HotController); ok && sess.Capabilities().Context.HotSwitchModel {
			if err := hc.SetModel(context.Background(), "hot-model-v2"); err != nil {
				t.Fatalf("SetModel: %v", err)
			}
			if err := hc.SetPermissionMode(context.Background(), engine.PermissionAcceptEdits); err != nil {
				t.Fatalf("SetPermissionMode: %v", err)
			}
		}

		// Turn 2 must reuse the exact same resident PID.
		t2, err := sess.Send(context.Background(), engine.Input{Text: "hello-2"})
		if err != nil {
			t.Fatalf("Send 2: %v", err)
		}
		ev2 := drainEvents(t2.Events())
		res2, err := t2.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait 2: %v", err)
		}
		assertStreamMatchesResult(t, ev2, res2)
		pid2 := extractPID(ev2)
		if sess.Capabilities().Session.Persistent && pid1 != pid2 {
			t.Fatalf("expected persistent PID reuse: pid1=%d pid2=%d", pid1, pid2)
		}
		if !strings.Contains(res2.Text, "hot-model-v2") {
			t.Fatalf("expected hot-switched model in response, got %q", res2.Text)
		}
	})

	t.Run("02_CheckpointCrossProcessResume", func(t *testing.T) {
		clk := engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
		eng, err := engine.New(engine.WithClock(clk))
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())

		ws := t.TempDir()
		spec := engine.AgentSpec{Name: "c02", Driver: cfg.NewDriver(t), WorkDir: ws}

		s1, err := eng.OpenSession(context.Background(), spec)
		if err != nil {
			t.Fatalf("OpenSession 1: %v", err)
		}
		t1, err := s1.Send(context.Background(), engine.Input{Text: "turn-before-restart"})
		if err != nil {
			t.Fatalf("Send 1: %v", err)
		}
		res1, err := t1.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait 1: %v", err)
		}
		if res1.Terminal.Checkpoint == nil {
			t.Fatal("expected non-nil Checkpoint")
		}
		rawCP, err := res1.Terminal.Checkpoint.Marshal()
		if err != nil {
			t.Fatalf("Marshal checkpoint: %v", err)
		}
		// Completely close session 1 & kill its process.
		_ = s1.Close(context.Background())

		cp, err := engine.UnmarshalCheckpoint(rawCP)
		if err != nil {
			t.Fatalf("UnmarshalCheckpoint: %v", err)
		}
		s2, err := eng.OpenSession(context.Background(), spec, engine.Resume(cp))
		if err != nil {
			t.Fatalf("OpenSession(Resume): %v", err)
		}
		defer s2.Close(context.Background())

		t2, err := s2.Send(context.Background(), engine.Input{Text: "turn-after-resume"})
		if err != nil {
			t.Fatalf("Send 2: %v", err)
		}
		res2, err := t2.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait 2: %v", err)
		}
		if res2.ProviderSessionID != cp.ProviderSessionID {
			t.Fatalf("resumed provider session mismatch: got %q want %q", res2.ProviderSessionID, cp.ProviderSessionID)
		}
	})

	t.Run("03_DualFingerprintSemantics", func(t *testing.T) {
		clk := engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
		var restarts atomic.Int32
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithHooks(engine.Hooks{
				OnProcessRestart: func(_, _, _ string) {
					restarts.Add(1)
				},
			}),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())

		ws1 := t.TempDir()
		ws2 := t.TempDir()
		drv := cfg.NewDriver(t)

		s1, err := eng.OpenSession(context.Background(), engine.AgentSpec{
			Name:    "c03",
			Driver:  drv,
			WorkDir: ws1,
			Overlay: engine.EnvOverlay{SystemPrompt: "prompt-v1"},
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer s1.Close(context.Background())

		t1, _ := s1.Send(context.Background(), engine.Input{Text: "first"})
		ev1 := drainEvents(t1.Events())
		res1, _ := t1.Wait(context.Background())
		pid1 := extractPID(ev1)
		cp := *res1.Terminal.Checkpoint

		// A. CompatFingerprint mismatch (different WorkDir) MUST reject Resume.
		if _, err := eng.OpenSession(context.Background(), engine.AgentSpec{
			Name:    "c03-bad",
			Driver:  drv,
			WorkDir: ws2,
		}, engine.Resume(cp)); !errors.Is(err, engine.ErrCheckpointIncompatible) {
			t.Fatalf("expected ErrCheckpointIncompatible on compat mismatch, got %v", err)
		}

		// B. Same CompatFingerprint, changed BootFingerprint (SystemPrompt changed)
		//    MUST trigger graceful restart relay with new PID & preserved provider session.
		insp := s1.(engine.SessionInspector)
		insp.UpdateOverlay(func(ov *engine.EnvOverlay) {
			ov.SystemPrompt = "prompt-v2-changed-boot-fp"
		})
		t2, err := s1.Send(context.Background(), engine.Input{Text: "second"})
		if err != nil {
			t.Fatalf("Send 2: %v", err)
		}
		ev2 := drainEvents(t2.Events())
		res2, _ := t2.Wait(context.Background())
		pid2 := extractPID(ev2)

		if pid1 == pid2 {
			t.Fatalf("expected new PID after BootFingerprint change, both were %d", pid1)
		}
		if restarts.Load() != 1 {
			t.Fatalf("expected OnProcessRestart called once, got %d", restarts.Load())
		}
		if res2.ProviderSessionID != res1.ProviderSessionID {
			t.Fatalf("expected relay to preserve provider session %q, got %q", res1.ProviderSessionID, res2.ProviderSessionID)
		}
	})

	t.Run("04_DedicatedProfileAndWhitelistHygiene", func(t *testing.T) {
		t.Setenv("HOST_SUPER_SECRET", "do-not-leak-host-secret")
		t.Setenv("ANTHROPIC_API_KEY", "sk-host-anthropic-secret")
		t.Setenv("OPENAI_API_KEY", "sk-host-openai-secret")

		eng, err := engine.New()
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())

		ws := t.TempDir()
		res, err := eng.RunOnce(context.Background(), engine.AgentSpec{
			Name:    "c04",
			Driver:  cfg.NewDriver(t),
			WorkDir: ws,
			Auth: engine.AuthSpec{
				APIKey: "explicit-key-123",
			},
		}, engine.Input{Text: "SCENARIO:ENV_AUDIT"})
		if err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		var childEnv map[string]string
		if err := json.Unmarshal([]byte(res.Text), &childEnv); err != nil {
			t.Fatalf("unmarshal child env %q: %v", res.Text, err)
		}
		for _, secretKey := range []string{"HOST_SUPER_SECRET", "ANTHROPIC_API_KEY", "OPENAI_API_KEY"} {
			if _, leaked := childEnv[secretKey]; leaked {
				t.Errorf("host env secret %q leaked into child process", secretKey)
			}
		}
		if childEnv["FAKE_API_KEY"] != "explicit-key-123" {
			t.Errorf("expected explicit auth key in child env, got %q", childEnv["FAKE_API_KEY"])
		}
		// WorkDir must remain completely clean (zero unauthorized writes).
		entries, err := os.ReadDir(ws)
		if err != nil || len(entries) != 0 {
			t.Errorf("expected zero unauthorized writes in WorkDir, got %d entries (err=%v)", len(entries), err)
		}
	})

	t.Run("05_LoopbackMCPHostToolAndCancelAndPanic", func(t *testing.T) {
		eng, err := engine.New()
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())

		ws := t.TempDir()
		type EchoIn struct {
			Echo string `json:"echo"`
		}
		type EchoOut struct {
			Replied string `json:"replied"`
		}

		blockStarted := make(chan struct{})
		blockCancelled := make(chan struct{})

		sess, err := eng.OpenSession(context.Background(), engine.AgentSpec{
			Name:    "c05",
			Driver:  cfg.NewDriver(t),
			WorkDir: ws,
			Tools: []engine.HostTool{
				tool.Define("host_echo", "echoes input", func(_ context.Context, in EchoIn) (EchoOut, error) {
					return EchoOut{Replied: "HOST:" + in.Echo}, nil
				}),
				tool.Define("host_panic", "panics", func(_ context.Context, _ EchoIn) (EchoOut, error) {
					panic("deliberate tool panic")
				}),
				tool.Define("host_block", "waits for turn cancel", func(ctx context.Context, _ EchoIn) (EchoOut, error) {
					close(blockStarted)
					<-ctx.Done()
					close(blockCancelled)
					return EchoOut{}, ctx.Err()
				}, tool.WithTimeout(0)),
			},
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer sess.Close(context.Background())

		// 5a. Normal Loopback MCP HostTool invocation + event emission.
		t1, err := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:HOST_TOOL:host_echo"})
		if err != nil {
			t.Fatalf("Send echo: %v", err)
		}
		res1, err := t1.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait echo: %v", err)
		}
		if !strings.Contains(res1.Text, "HOST:from-fake-cli") {
			t.Fatalf("expected host tool output in CLI response, got %q", res1.Text)
		}
		foundHostTool := false
		for _, tc := range res1.ToolCalls {
			if tc.Name == "host_echo" && tc.Source == engine.ToolSourceHostMCP && tc.Status == "completed" {
				foundHostTool = true
			}
		}
		if !foundHostTool {
			t.Fatalf("expected ToolCallRecord with ToolSourceHostMCP, got %+v", res1.ToolCalls)
		}

		// 5b. HostTool panic recovered without crashing host.
		t2, err := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:HOST_TOOL:host_panic"})
		if err != nil {
			t.Fatalf("Send panic: %v", err)
		}
		res2, err := t2.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait panic: %v", err)
		}
		if !strings.Contains(res2.Text, "host tool panic") {
			t.Fatalf("expected recovered panic text, got %q", res2.Text)
		}

		// 5c. Turn cancel propagates immediately to blocking HostTool.Invoke(ctx).
		t3, err := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:HOST_TOOL:host_block"})
		if err != nil {
			t.Fatalf("Send block: %v", err)
		}
		<-blockStarted
		_ = t3.Cancel(context.Background(), engine.CancelHard)
		select {
		case <-blockCancelled:
		case <-time.After(3 * time.Second):
			t.Fatal("Turn cancellation did not propagate to HostTool.Invoke(ctx)")
		}
		_, _ = t3.Wait(context.Background())
	})

	t.Run("06_ThreeTierHITLAndPausableActiveTimeout", func(t *testing.T) {
		clk := engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
		eng, err := engine.New(engine.WithClock(clk))
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())
		ws := t.TempDir()

		// 6a. Tier-2 synchronous DecisionHandler.
		resSync, err := eng.RunOnce(context.Background(), engine.AgentSpec{
			Name:    "c06-sync",
			Driver:  cfg.NewDriver(t),
			WorkDir: ws,
			Policy: engine.Policy{
				Mode: engine.PermissionSupervised,
				Handler: func(_ context.Context, req engine.DecisionRequest) (engine.DecisionResponse, bool, error) {
					return engine.DecisionResponse{Outcome: engine.DecisionAllow, Message: "tier2-ok"}, true, nil
				},
			},
		}, engine.Input{Text: "SCENARIO:HITL"})
		if err != nil {
			t.Fatalf("Tier-2 RunOnce: %v", err)
		}
		if !strings.Contains(resSync.Text, "decision=allow:tier2-ok") {
			t.Fatalf("expected Tier-2 allow, got %q", resSync.Text)
		}

		// 6b. Tier-3 suspended Responder.Respond + ActiveTimeout strictly paused while waiting!
		sess, err := eng.OpenSession(context.Background(), engine.AgentSpec{
			Name:          "c06-tier3",
			Driver:        cfg.NewDriver(t),
			WorkDir:       ws,
			ActiveTimeout: 10 * time.Second,
			Policy: engine.Policy{
				Mode:        engine.PermissionSupervised,
				DecisionTTL: 60 * time.Second,
			},
		})
		if err != nil {
			t.Fatalf("OpenSession tier3: %v", err)
		}
		defer sess.Close(context.Background())

		turn, err := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:HITL"})
		if err != nil {
			t.Fatalf("Send tier3: %v", err)
		}

		var reqID string
		for ev := range turn.Events() {
			if dr, ok := ev.Payload.(engine.DecisionRequested); ok {
				reqID = dr.Request.RequestID
				// Advance clock 30s (> 10s ActiveTimeout, < 60s DecisionTTL).
				// Because ActiveTimeout is PAUSED during HITL wait, the turn MUST NOT time out!
				clk.Advance(30 * time.Second)
				resp := turn.(engine.Responder)
				if err := resp.Respond(context.Background(), reqID, engine.DecisionResponse{
					Outcome: engine.DecisionAllow,
					Message: "human-approved",
				}); err != nil {
					t.Fatalf("Respond: %v", err)
				}
			}
		}
		resTier3, err := turn.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait tier3: %v", err)
		}
		if resTier3.Terminal.Status != engine.TurnStatusCompleted || !strings.Contains(resTier3.Text, "decision=allow:human-approved") {
			t.Fatalf("expected completed turn after paused ActiveTimeout + Respond, got status=%s text=%q failure=%+v",
				resTier3.Terminal.Status, resTier3.Text, resTier3.Terminal.Failure)
		}

		// 6c. Tier-3 TTL expiry automatically denies and unblocks CLI process.
		turnTTL, err := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:HITL"}, engine.WithDecisionTTL(15*time.Second))
		if err != nil {
			t.Fatalf("Send ttl: %v", err)
		}
		// Advance clock once DecisionRequested arrives and TTL timer is registered.
		for ev := range turnTTL.Events() {
			if _, ok := ev.Payload.(engine.DecisionRequested); ok {
				// Wait until at least 2 timers (pool reaper + decision TTL) are active, then advance past 15s.
				<-clk.WaitForTimers(2)
				clk.Advance(20 * time.Second)
			}
		}
		resTTL, err := turnTTL.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait ttl: %v", err)
		}
		if !strings.Contains(resTTL.Text, "decision=deny:") {
			t.Fatalf("expected auto-deny on TTL expiry, got %q", resTTL.Text)
		}
	})

	t.Run("07_SoftHardCancelAndTurnStartedGate", func(t *testing.T) {
		clk := engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
		eng, err := engine.New(engine.WithClock(clk), engine.WithKillGrace(50*time.Millisecond))
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())
		ws := t.TempDir()

		// 7a. Startup cancel before TurnStarted => PromptDropped=true, broken, Checkpoint==nil.
		if cfg.NewHangStartupDriver != nil {
			sHang, err := eng.OpenSession(context.Background(), engine.AgentSpec{
				Name:           "c07-hang",
				Driver:         cfg.NewHangStartupDriver(t),
				WorkDir:        ws,
				StartupTimeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatalf("OpenSession hang: %v", err)
			}
			tHang, err := sHang.Send(context.Background(), engine.Input{Text: "never-consumed"})
			if err != nil {
				t.Fatalf("Send hang: %v", err)
			}
			// Wait for StartupPhaseInitialize then advance FakeClock past StartupTimeout.
			for ev := range tHang.Events() {
				if ph, ok := ev.Payload.(engine.StartupPhaseChanged); ok && ph.Phase == engine.StartupPhaseInitialize {
					clk.Advance(6 * time.Second)
				}
			}
			resHang, _ := tHang.Wait(context.Background())
			if !resHang.Terminal.PromptDropped || resHang.Terminal.Disposition != engine.DispositionBroken || resHang.Terminal.Checkpoint != nil {
				t.Fatalf("expected PromptDropped=true & broken & nil Checkpoint, got %+v", resHang.Terminal)
			}
			_ = sHang.Close(context.Background())
		}

		// 7b. Soft cancel after TurnStarted converges cleanly to reusable.
		sess, err := eng.OpenSession(context.Background(), engine.AgentSpec{
			Name:    "c07-cancel",
			Driver:  cfg.NewDriver(t),
			WorkDir: ws,
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer sess.Close(context.Background())

		tSoft, err := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:SOFT_CANCEL"})
		if err != nil {
			t.Fatalf("Send soft: %v", err)
		}
		for ev := range tSoft.Events() {
			if td, ok := ev.Payload.(engine.TextDelta); ok && td.Delta == "working..." {
				if err := tSoft.Cancel(context.Background(), engine.CancelSoft); err != nil {
					t.Fatalf("CancelSoft: %v", err)
				}
			}
		}
		resSoft, _ := tSoft.Wait(context.Background())
		if resSoft.Terminal.Status != engine.TurnStatusInterrupted || resSoft.Terminal.Disposition != engine.DispositionReusable || resSoft.Terminal.Checkpoint == nil {
			t.Fatalf("expected reusable interrupted turn on soft cancel, got %+v", resSoft.Terminal)
		}

		// 7c. Hard cancel kills entire process group (including grandchild sleep) & sets broken + nil Checkpoint.
		tHard, err := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:HARD_CANCEL_GRANDCHILD"})
		if err != nil {
			t.Fatalf("Send hard: %v", err)
		}
		var grandchildPID int
		for ev := range tHard.Events() {
			if ext, ok := ev.Payload.(engine.ExtensionEvent); ok && ext.Name == "grandchild_spawned" {
				var p struct {
					GrandchildPID int `json:"grandchild_pid"`
				}
				_ = json.Unmarshal(ext.Payload, &p)
				grandchildPID = p.GrandchildPID
				_ = tHard.Cancel(context.Background(), engine.CancelHard)
			}
		}
		resHard, _ := tHard.Wait(context.Background())
		if resHard.Terminal.Disposition != engine.DispositionBroken || resHard.Terminal.Checkpoint != nil {
			t.Fatalf("expected broken + nil Checkpoint on hard cancel, got %+v", resHard.Terminal)
		}
		if grandchildPID > 0 {
			// Signal 0 checks whether the grandchild PID still exists (it must be dead).
			if err := syscall.Kill(grandchildPID, 0); err == nil {
				_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
				t.Fatalf("orphan grandchild PID %d survived Hard Cancel", grandchildPID)
			}
		}
	})

	t.Run("08_MidTurnSteerAndFailClosed", func(t *testing.T) {
		eng, err := engine.New()
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())
		ws := t.TempDir()

		sess, err := eng.OpenSession(context.Background(), engine.AgentSpec{
			Name:    "c08",
			Driver:  cfg.NewDriver(t),
			WorkDir: ws,
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer sess.Close(context.Background())

		turn, err := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:STEER"})
		if err != nil {
			t.Fatalf("Send steer: %v", err)
		}
		for ev := range turn.Events() {
			if td, ok := ev.Payload.(engine.TextDelta); ok && td.Delta == "started;" {
				st := turn.(engine.Steerer)
				if err := st.Steer(context.Background(), engine.Input{Text: "pivot-now"}, engine.SteerNow); err != nil {
					t.Fatalf("Steer: %v", err)
				}
			}
		}
		res, _ := turn.Wait(context.Background())
		if !strings.Contains(res.Text, "steered:now:pivot-now") {
			t.Fatalf("expected steered text, got %q", res.Text)
		}

		// Fail-Closed when driver does not support PriorityNow.
		if cfg.NewNoSteerNowDriver != nil {
			s2, err := eng.OpenSession(context.Background(), engine.AgentSpec{
				Name:    "c08-failclosed",
				Driver:  cfg.NewNoSteerNowDriver(t),
				WorkDir: ws,
			})
			if err != nil {
				t.Fatalf("OpenSession failclosed: %v", err)
			}
			defer s2.Close(context.Background())
			t2, _ := s2.Send(context.Background(), engine.Input{Text: "SCENARIO:STEER"})
			var capErr *engine.CapabilityError
			for ev := range t2.Events() {
				if td, ok := ev.Payload.(engine.TextDelta); ok && td.Delta == "started;" {
					st := t2.(engine.Steerer)
					err := st.Steer(context.Background(), engine.Input{Text: "blocked"}, engine.SteerNow)
					if !errors.As(err, &capErr) {
						t.Errorf("expected *CapabilityError for unsupported SteerNow, got %v", err)
					}
					// Send supported SteerNext so turn concludes cleanly.
					_ = st.Steer(context.Background(), engine.Input{Text: "allowed"}, engine.SteerNext)
				}
			}
			_, _ = t2.Wait(context.Background())
		}
	})

	t.Run("09_CrashClosureAndZeroDanglingItems", func(t *testing.T) {
		eng, err := engine.New()
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())

		res, err := eng.RunOnce(context.Background(), engine.AgentSpec{
			Name:    "c09",
			Driver:  cfg.NewDriver(t),
			WorkDir: t.TempDir(),
		}, engine.Input{Text: "SCENARIO:CRASH_MID_TOOL"})
		if err != nil {
			t.Fatalf("RunOnce crash: %v", err)
		}
		if res.Terminal.Disposition != engine.DispositionBroken || res.Terminal.Checkpoint != nil {
			t.Fatalf("expected broken + nil Checkpoint on crash, got %+v", res.Terminal)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Status != "interrupted" {
			t.Fatalf("expected dangling tool call auto-closed, got %+v", res.ToolCalls)
		}
		if len(res.Subagents) != 1 || res.Subagents[0].Status != "interrupted" {
			t.Fatalf("expected dangling subagent auto-closed, got %+v", res.Subagents)
		}
		if len(res.Decisions) != 1 || res.Decisions[0].Status != "interrupted" {
			t.Fatalf("expected dangling decision auto-closed, got %+v", res.Decisions)
		}
		if res.Terminal.Failure == nil || strings.Contains(res.Terminal.Failure.Detail, "sk-secret-crash-1234567890") {
			t.Fatalf("expected redacted failure detail, got %+v", res.Terminal.Failure)
		}
	})

	t.Run("10_UpstreamFailureAttributionAndRedaction", func(t *testing.T) {
		eng, err := engine.New()
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())
		ws := t.TempDir()

		resAuth, err := eng.RunOnce(context.Background(), engine.AgentSpec{
			Name:    "c10-auth",
			Driver:  cfg.NewDriver(t),
			WorkDir: ws,
		}, engine.Input{Text: "SCENARIO:FAIL_AUTH"})
		if err != nil {
			t.Fatalf("RunOnce auth: %v", err)
		}
		if resAuth.Terminal.Failure == nil || resAuth.Terminal.Failure.Kind != engine.FailureAuth {
			t.Fatalf("expected FailureAuth, got %+v", resAuth.Terminal.Failure)
		}
		if strings.Contains(resAuth.Terminal.Failure.Message, "sk-secret-401") || strings.Contains(resAuth.Terminal.Failure.Detail, "sk-secret-401") {
			t.Fatalf("secret leaked in Failure: %+v", resAuth.Terminal.Failure)
		}

		resRate, err := eng.RunOnce(context.Background(), engine.AgentSpec{
			Name:    "c10-rate",
			Driver:  cfg.NewDriver(t),
			WorkDir: ws,
		}, engine.Input{Text: "SCENARIO:FAIL_RATE_LIMIT"})
		if err != nil {
			t.Fatalf("RunOnce rate: %v", err)
		}
		f := resRate.Terminal.Failure
		if f == nil || f.Kind != engine.FailureRateLimit || !f.Retryable || f.ResetAt == nil {
			t.Fatalf("expected retryable FailureRateLimit with ResetAt, got %+v", f)
		}
	})

	t.Run("11_BackgroundWorkEvictionGuard", func(t *testing.T) {
		clk := engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
		eng, err := engine.New(engine.WithClock(clk), engine.WithIdleTTL(30*time.Second))
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())

		sess, err := eng.OpenSession(context.Background(), engine.AgentSpec{
			Name:    "c11",
			Driver:  cfg.NewDriver(t),
			WorkDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		defer sess.Close(context.Background())

		// Start background work: advancing FakeClock past IdleTTL MUST NOT evict the process.
		t1, _ := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:BG_START"})
		_, _ = t1.Wait(context.Background())
		clk.Advance(120 * time.Second)
		if evicted := eng.EvictIdle(context.Background()); evicted != 0 || eng.PoolActiveCount() != 1 {
			t.Fatalf("process with active background work was evicted (evicted=%d active=%d)", evicted, eng.PoolActiveCount())
		}

		// Clear background work: advancing FakeClock past IdleTTL MUST evict cleanly
		// (either via the background reaper woken by clk.Advance or via explicit EvictIdle).
		t2, _ := sess.Send(context.Background(), engine.Input{Text: "SCENARIO:BG_STOP"})
		_, _ = t2.Wait(context.Background())
		clk.Advance(35 * time.Second)
		_ = eng.EvictIdle(context.Background())
		if active := eng.PoolActiveCount(); active != 0 {
			t.Fatalf("idle process with 0 background work was not evicted (active=%d)", active)
		}
	})

	t.Run("12_InspectProbeContract", func(t *testing.T) {
		eng, err := engine.New()
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close(context.Background())

		report, err := eng.Inspect(context.Background(), cfg.NewDriver(t), engine.InspectRequest{
			Sandbox: engine.SandboxNone,
		})
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if !report.Installed || report.Version == "" || report.CompatStatus != engine.CompatSupported {
			t.Fatalf("unexpected inspect report: %+v", report)
		}
	})
}

func drainEvents(ch <-chan engine.Event) []engine.Event {
	var out []engine.Event
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func extractPID(events []engine.Event) int {
	for _, ev := range events {
		if ts, ok := ev.Payload.(engine.TurnStarted); ok && ts.PID > 0 {
			return ts.PID
		}
	}
	return 0
}

func assertStreamMatchesResult(t *testing.T, events []engine.Event, res *engine.Result) {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("expected non-empty event stream")
	}
	for i, ev := range events {
		if ev.Seq != uint64(i+1) {
			t.Fatalf("non-monotonic Seq at %d: got %d want %d", i, ev.Seq, i+1)
		}
	}
	if _, ok := events[len(events)-1].Payload.(engine.TurnTerminal); !ok {
		t.Fatalf("last event is %T, want TurnTerminal", events[len(events)-1].Payload)
	}
	replayed := engine.ReduceEvents(events)
	if replayed.Text != res.Text || replayed.LastSeq != res.LastSeq || replayed.Terminal.Status != res.Terminal.Status {
		t.Fatalf("ReduceEvents(stream) != Result:\nreplayed=%+v\nresult=%+v", replayed, res)
	}
}
