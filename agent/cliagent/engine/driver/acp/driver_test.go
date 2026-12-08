//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/driver/acp"
)

const envMockACP = "CLIAGENT_MOCK_ACP_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(envMockACP) == "1" {
		os.Exit(runMockACPAgent())
	}
	os.Exit(m.Run())
}

type mockACPAgent struct {
	conn        *acpsdk.AgentSideConnection
	loadSession bool
	model       string
}

var _ acpsdk.Agent = (*mockACPAgent)(nil)
var _ acpsdk.AgentLoader = (*mockACPAgent)(nil)

func (a *mockACPAgent) Initialize(_ context.Context, _ acpsdk.InitializeRequest) (acpsdk.InitializeResponse, error) {
	return acpsdk.InitializeResponse{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		AgentCapabilities: acpsdk.AgentCapabilities{
			LoadSession: a.loadSession,
			McpCapabilities: acpsdk.McpCapabilities{
				Http: true,
			},
		},
	}, nil
}

func (a *mockACPAgent) Authenticate(_ context.Context, _ acpsdk.AuthenticateRequest) (acpsdk.AuthenticateResponse, error) {
	return acpsdk.AuthenticateResponse{}, nil
}

func (a *mockACPAgent) Logout(_ context.Context, _ acpsdk.LogoutRequest) (acpsdk.LogoutResponse, error) {
	return acpsdk.LogoutResponse{}, nil
}

func (a *mockACPAgent) CloseSession(_ context.Context, _ acpsdk.CloseSessionRequest) (acpsdk.CloseSessionResponse, error) {
	return acpsdk.CloseSessionResponse{}, nil
}

func (a *mockACPAgent) DeleteSession(_ context.Context, _ acpsdk.DeleteSessionRequest) (acpsdk.DeleteSessionResponse, error) {
	return acpsdk.DeleteSessionResponse{}, nil
}

func (a *mockACPAgent) ListSessions(_ context.Context, _ acpsdk.ListSessionsRequest) (acpsdk.ListSessionsResponse, error) {
	return acpsdk.ListSessionsResponse{}, nil
}

func (a *mockACPAgent) ResumeSession(_ context.Context, _ acpsdk.ResumeSessionRequest) (acpsdk.ResumeSessionResponse, error) {
	return acpsdk.ResumeSessionResponse{}, nil
}

func (a *mockACPAgent) SetSessionConfigOption(_ context.Context, p acpsdk.SetSessionConfigOptionRequest) (acpsdk.SetSessionConfigOptionResponse, error) {
	if p.ValueId != nil && p.ValueId.ConfigId == "model" {
		a.model = string(p.ValueId.Value)
	}
	return acpsdk.SetSessionConfigOptionResponse{}, nil
}

func (a *mockACPAgent) NewSession(_ context.Context, _ acpsdk.NewSessionRequest) (acpsdk.NewSessionResponse, error) {
	if os.Getenv("MOCK_ACP_REQUIRE_AUTH") == "1" && os.Getenv("MOCK_ACP_KEY") == "" {
		return acpsdk.NewSessionResponse{}, &acpsdk.RequestError{Code: -32000, Message: "Authentication required"}
	}
	return acpsdk.NewSessionResponse{SessionId: "acp-sess-1", ConfigOptions: mockModelOptions()}, nil
}

func (a *mockACPAgent) LoadSession(_ context.Context, p acpsdk.LoadSessionRequest) (acpsdk.LoadSessionResponse, error) {
	return acpsdk.LoadSessionResponse{ConfigOptions: mockModelOptions()}, nil
}

func (a *mockACPAgent) SetSessionMode(_ context.Context, _ acpsdk.SetSessionModeRequest) (acpsdk.SetSessionModeResponse, error) {
	return acpsdk.SetSessionModeResponse{}, nil
}

func (a *mockACPAgent) Cancel(_ context.Context, _ acpsdk.CancelNotification) error {
	return nil
}

func (a *mockACPAgent) Prompt(ctx context.Context, p acpsdk.PromptRequest) (acpsdk.PromptResponse, error) {
	var prompt string
	if len(p.Prompt) > 0 && p.Prompt[0].Text != nil {
		prompt = p.Prompt[0].Text.Text
	}

	if prompt == "ECHO_MODEL" {
		prompt = a.model
	}
	if prompt == "ASK_PERM" {
		permResp, err := a.conn.RequestPermission(ctx, acpsdk.RequestPermissionRequest{
			SessionId: p.SessionId,
			ToolCall: acpsdk.ToolCallUpdate{
				ToolCallId: "tc-perm-1",
				Title:      acpsdk.PatchSet("Run echo"),
			},
			Options: []acpsdk.PermissionOption{
				{OptionId: "allow_once", Name: "Allow once", Kind: acpsdk.PermissionOptionKindAllowOnce},
				{OptionId: "reject_once", Name: "Reject once", Kind: acpsdk.PermissionOptionKindRejectOnce},
			},
		})
		if err != nil {
			return acpsdk.PromptResponse{}, err
		}
		chosen := "cancelled"
		if permResp.Outcome.Selected != nil {
			chosen = string(permResp.Outcome.Selected.OptionId)
		}
		_ = a.conn.SessionUpdate(ctx, acpsdk.SessionNotification{
			SessionId: p.SessionId,
			Update:    acpsdk.UpdateAgentMessageText("perm=" + chosen),
		})
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
	}

	_ = a.conn.SessionUpdate(ctx, acpsdk.SessionNotification{
		SessionId: p.SessionId,
		Update:    acpsdk.UpdateAgentThoughtText("acp-thinking"),
	})
	_ = a.conn.SessionUpdate(ctx, acpsdk.SessionNotification{
		SessionId: p.SessionId,
		Update:    acpsdk.UpdateAgentMessageText("acp-reply:" + prompt),
	})
	return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
}

func runMockACPAgent() int {
	for _, a := range os.Args[1:] {
		if a == "--version" {
			fmt.Println("2.186.0")
			return 0
		}
	}
	ag := &mockACPAgent{loadSession: os.Getenv("MOCK_ACP_NO_LOAD") != "1"}
	conn := acpsdk.NewAgentSideConnection(ag, os.Stdout, os.Stdin)
	ag.conn = conn
	<-conn.Done()
	return 0
}

func newMockACPDriver(t *testing.T) *acp.Driver {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return acp.New(acp.Config{
		DriverID:    "acp",
		DisplayName: "Mock ACP Agent",
		Binary:      exe,
		Args:        []string{"-test.run=^$"},
		AuthEnvKey:  "MOCK_ACP_KEY",
	})
}

func TestACPDriverStreamingPermissionNegotiationAndFailClosed(t *testing.T) {
	eng, err := engine.New(engine.WithClock(engine.NewFakeClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))))
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close(context.Background())

	ws := t.TempDir()
	drv := newMockACPDriver(t)
	spec := engine.AgentSpec{
		Name:    "acp-test",
		Driver:  drv,
		WorkDir: ws,
		Auth: engine.AuthSpec{
			APIKey:   "explicit-acp-key",
			ExtraEnv: map[string]string{envMockACP: "1"},
		},
	}

	// 1. Streaming thought + message + Checkpoint.
	sess, err := eng.OpenSession(context.Background(), spec)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close(context.Background())

	t1, _ := sess.Send(context.Background(), engine.Input{Text: "hello-acp"})
	res1, _ := t1.Wait(context.Background())
	if res1.Text != "acp-reply:hello-acp" || res1.Reasoning != "acp-thinking" || res1.Terminal.Checkpoint == nil {
		t.Fatalf("unexpected Turn 1: %+v", res1)
	}

	// 2. RequestPermission bidirectional HITL.
	t2, _ := sess.Send(context.Background(), engine.Input{Text: "ASK_PERM"})
	for ev := range t2.Events() {
		if dr, ok := ev.Payload.(engine.DecisionRequested); ok {
			_ = t2.(engine.Responder).Respond(context.Background(), dr.Request.RequestID, engine.DecisionResponse{
				Outcome: engine.DecisionAllow,
			})
		}
	}
	res2, _ := t2.Wait(context.Background())
	if res2.Text != "perm=allow_once" {
		t.Fatalf("expected perm=allow_once, got %q", res2.Text)
	}

	// 3. Unsupported Steer must Fail-Closed with *CapabilityError.
	var capErr *engine.CapabilityError
	if err := sess.(engine.HotController).SetModel(context.Background(), "other"); !errors.As(err, &capErr) {
		t.Fatalf("expected *CapabilityError for unsupported ACP SetModel, got %v", err)
	}

	// 4. Resume works when agent advertised loadSession=true, and fails closed when loadSession=false.
	cp := *res1.Terminal.Checkpoint
	sResume, err := eng.OpenSession(context.Background(), spec, engine.Resume(cp))
	if err != nil {
		t.Fatalf("OpenSession Resume: %v", err)
	}
	t3, _ := sResume.Send(context.Background(), engine.Input{Text: "resumed"})
	res3, _ := t3.Wait(context.Background())
	if !strings.Contains(res3.Text, "resumed") {
		t.Fatalf("unexpected resumed output: %q", res3.Text)
	}
	_ = sResume.Close(context.Background())

	// 5. Dynamic capability negotiation: agent without loadSession fails closed on Resume.
	specNoLoad := spec
	specNoLoad.Auth.ExtraEnv = map[string]string{envMockACP: "1", "MOCK_ACP_NO_LOAD": "1"}
	sNoLoad, err := eng.OpenSession(context.Background(), specNoLoad, engine.Resume(cp))
	if err != nil {
		t.Fatalf("OpenSession NoLoad: %v", err)
	}
	t4, _ := sNoLoad.Send(context.Background(), engine.Input{Text: "should-fail-closed"})
	_, waitErr := t4.Wait(context.Background())
	if !errors.As(waitErr, &capErr) {
		t.Fatalf("expected *CapabilityError when ACP agent lacks loadSession, got %v", waitErr)
	}
	_ = sNoLoad.Close(context.Background())
}

func mockModelOptions() []acpsdk.SessionConfigOption {
	var options []acpsdk.SessionConfigOption
	_ = json.Unmarshal([]byte(`[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"auto","options":[{"value":"auto","name":"Auto"},{"value":"model-b[reasoning=high]","name":"Model B"}]}]`), &options)
	return options
}

func TestACPModelSelectionAndResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	drv := newMockACPDriver(t)
	auth := engine.AuthSpec{ExtraEnv: map[string]string{envMockACP: "1"}}
	report, err := drv.Inspect(ctx, engine.InspectRequest{WorkDir: t.TempDir(), Auth: auth, ProbeAuth: true})
	if err != nil || len(report.Models) != 2 {
		t.Fatalf("catalog: %+v, %v", report, err)
	}
	eng, err := engine.New()
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(ctx)
	spec := engine.AgentSpec{Name: "models", Driver: drv, WorkDir: t.TempDir(), Auth: auth, Overlay: engine.EnvOverlay{Model: "model-b[reasoning=high]"}}
	sess, err := eng.OpenSession(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		turn, err := sess.Send(ctx, engine.Input{Text: "ECHO_MODEL"})
		if err != nil {
			t.Fatal(err)
		}
		result, err := turn.Wait(ctx)
		if err != nil || result.Text != "acp-reply:model-b[reasoning=high]" {
			t.Fatalf("selected model lost: %+v %v", result, err)
		}
		sess.(engine.SessionInspector).KillResident(ctx)
	}
	spec.Overlay.ReasoningEffort = "high"
	if _, err := eng.OpenSession(ctx, spec); err == nil {
		t.Fatal("unsupported independent effort was accepted")
	}
}
