//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	acpsdk "github.com/coder/acp-go-sdk"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

type acpConn struct {
	driver     *Driver
	proc       engine.ProcIO
	sdkConn    *acpsdk.ClientSideConnection
	caps       engine.Capabilities
	mcpServers []engine.MCPServerSpec
	workDir    string

	mu      sync.Mutex
	active  *acpActiveTurn
	retired atomic.Bool
}

var _ acpsdk.Client = (*acpConn)(nil)

func openConn(ctx context.Context, drv *Driver, proc engine.ProcIO, req engine.OpenRequest) (engine.Conn, error) {
	c := &acpConn{
		driver:     drv,
		proc:       proc,
		caps:       staticCapabilities(),
		mcpServers: req.MCPServers,
		workDir:    req.Spec.WorkDir,
	}

	c.sdkConn = acpsdk.NewClientSideConnection(c, proc.Stdin(), proc.Stdout())

	if req.OnPhase != nil {
		req.OnPhase(engine.StartupPhaseInitialize, "sending ACP initialize handshake")
	}

	initResp, err := c.sdkConn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		ClientInfo: &acpsdk.Implementation{
			Name:    "trpc-cliagent-engine",
			Version: "0.1.0",
		},
		ClientCapabilities: acpsdk.ClientCapabilities{
			Fs: acpsdk.FileSystemCapabilities{
				ReadTextFile:  true,
				WriteTextFile: true,
			},
		},
	})
	if err != nil {
		c.retired.Store(true)
		return nil, fmt.Errorf("acp initialize handshake: %w", err)
	}

	// Dynamically negotiate capabilities from the ACP agent's handshake response.
	c.caps.Session.Resume = initResp.AgentCapabilities.LoadSession
	c.caps.Tools.HostTools = initResp.AgentCapabilities.McpCapabilities.Http || initResp.AgentCapabilities.McpCapabilities.Sse

	go func() {
		<-c.sdkConn.Done()
		c.retired.Store(true)
	}()

	return c, nil
}

func (c *acpConn) NegotiatedCapabilities() engine.Capabilities { return c.caps }

func (c *acpConn) Health() engine.ConnHealth {
	if c.retired.Load() {
		return engine.ConnRetired
	}
	return engine.ConnHealthy
}

func (c *acpConn) HasBackgroundWork() bool { return false }

func (c *acpConn) BindSession(ctx context.Context, req engine.BindSessionRequest) (engine.BoundSession, error) {
	mcpList := buildACPMCPServers(c.mcpServers, c.caps)

	if req.Resume != nil && req.Resume.ProviderSessionID != "" {
		if !c.caps.Session.Resume {
			return nil, &engine.CapabilityError{
				DriverID:   c.driver.cfg.DriverID,
				Capability: engine.CapSessionResume,
				Reason:     "ACP agent did not advertise loadSession capability",
			}
		}
		resp, err := c.sdkConn.LoadSession(ctx, acpsdk.LoadSessionRequest{
			SessionId:  acpsdk.SessionId(req.Resume.ProviderSessionID),
			Cwd:        req.WorkDir,
			McpServers: mcpList,
		})
		if err != nil {
			c.retired.Store(true)
			return nil, fmt.Errorf("acp session/load: %w", err)
		}
		if err := c.selectModel(ctx, acpsdk.SessionId(req.Resume.ProviderSessionID), resp.ConfigOptions, req.Spec.Overlay.Model); err != nil {
			return nil, err
		}
		return &acpBoundSession{
			conn:      c,
			sessionID: acpsdk.SessionId(req.Resume.ProviderSessionID),
		}, nil
	}

	resp, err := c.sdkConn.NewSession(ctx, acpsdk.NewSessionRequest{
		Cwd:        req.WorkDir,
		McpServers: mcpList,
	})
	if err != nil {
		c.retired.Store(true)
		return nil, fmt.Errorf("acp session/new: %w", err)
	}
	if err := c.selectModel(ctx, resp.SessionId, resp.ConfigOptions, req.Spec.Overlay.Model); err != nil {
		return nil, err
	}
	return &acpBoundSession{
		conn:      c,
		sessionID: resp.SessionId,
	}, nil
}

func (c *acpConn) Close(_ context.Context) error {
	c.retired.Store(true)
	_ = c.proc.Stdin().Close()
	return nil
}

// --- acpsdk.Client callbacks ---

func (c *acpConn) SessionUpdate(_ context.Context, n acpsdk.SessionNotification) error {
	c.mu.Lock()
	active := c.active
	c.mu.Unlock()
	if active == nil {
		return nil
	}

	u := n.Update
	switch {
	case u.AgentMessageChunk != nil:
		if u.AgentMessageChunk.Content.Text != nil && u.AgentMessageChunk.Content.Text.Text != "" {
			active.sink.Emit(engine.TextDelta{Delta: u.AgentMessageChunk.Content.Text.Text})
		}
	case u.AgentThoughtChunk != nil:
		if u.AgentThoughtChunk.Content.Text != nil && u.AgentThoughtChunk.Content.Text.Text != "" {
			active.sink.Emit(engine.ReasoningDelta{Delta: u.AgentThoughtChunk.Content.Text.Text})
		}
	case u.ToolCall != nil:
		var inRaw json.RawMessage
		if u.ToolCall.RawInput != nil {
			inRaw, _ = json.Marshal(u.ToolCall.RawInput)
		}
		active.sink.Emit(engine.ToolCallStarted{
			CallID: string(u.ToolCall.ToolCallId),
			Name:   u.ToolCall.Title,
			Source: engine.ToolSourceCLI,
			Input:  inRaw,
		})
	case u.ToolCallUpdate != nil:
		callID := string(u.ToolCallUpdate.ToolCallId)
		status, hasStatus := u.ToolCallUpdate.Status.Value()
		if hasStatus && (status == acpsdk.ToolCallStatusCompleted || status == acpsdk.ToolCallStatusFailed) {
			st := "completed"
			if status == acpsdk.ToolCallStatusFailed {
				st = "failed"
			}
			var outRaw json.RawMessage
			if rawVal, ok := u.ToolCallUpdate.RawOutput.Value(); ok && len(rawVal) > 0 {
				outRaw = append(json.RawMessage(nil), rawVal...)
			}
			active.sink.Emit(engine.ToolCallFinished{
				CallID: callID,
				Source: engine.ToolSourceCLI,
				Status: st,
				Output: outRaw,
			})
		} else if rawVal, ok := u.ToolCallUpdate.RawOutput.Value(); ok && len(rawVal) > 0 {
			active.sink.Emit(engine.ToolCallUpdated{
				CallID:      callID,
				OutputDelta: string(rawVal),
			})
		}
	case u.Plan != nil:
		items := make([]engine.PlanItem, 0, len(u.Plan.Entries))
		for _, entry := range u.Plan.Entries {
			items = append(items, engine.PlanItem{
				Content: entry.Content,
				Status:  string(entry.Status),
			})
		}
		active.sink.Emit(engine.PlanUpdated{Items: items})
	case u.UsageUpdate != nil:
		usage := engine.Usage{
			TotalTokens: int64(u.UsageUpdate.Used),
		}
		if u.UsageUpdate.Size > 0 {
			usage.ContextWindowMax = int64(u.UsageUpdate.Size)
		}
		if u.UsageUpdate.Cost != nil {
			usage.CostUSD = u.UsageUpdate.Cost.Amount
		}
		active.sink.Emit(engine.UsageUpdated{Usage: usage})
	}
	return nil
}

func (c *acpConn) RequestPermission(ctx context.Context, p acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
	c.mu.Lock()
	active := c.active
	c.mu.Unlock()
	if active == nil {
		return acpsdk.RequestPermissionResponse{
			Outcome: acpsdk.RequestPermissionOutcome{Cancelled: &acpsdk.RequestPermissionOutcomeCancelled{}},
		}, nil
	}

	opts := make([]engine.DecisionOption, 0, len(p.Options))
	for _, o := range p.Options {
		opts = append(opts, engine.DecisionOption{
			ID:          string(o.OptionId),
			Label:       o.Name,
			Description: string(o.Kind),
		})
	}
	title := "ACP Permission Request"
	if t, ok := p.ToolCall.Title.Value(); ok && t != "" {
		title = t
	}
	var inRaw json.RawMessage
	if rawVal, ok := p.ToolCall.RawInput.Value(); ok && len(rawVal) > 0 {
		inRaw = append(json.RawMessage(nil), rawVal...)
	}

	decResp, err := active.sink.RequestDecision(ctx, engine.DecisionRequest{
		RequestID:  string(p.ToolCall.ToolCallId),
		Kind:       engine.DecisionPermission,
		ToolCallID: string(p.ToolCall.ToolCallId),
		Title:      title,
		Input:      inRaw,
		Options:    opts,
	})
	if err != nil {
		return acpsdk.RequestPermissionResponse{
			Outcome: acpsdk.RequestPermissionOutcome{Cancelled: &acpsdk.RequestPermissionOutcomeCancelled{}},
		}, nil
	}

	if decResp.OptionID != "" {
		return acpsdk.RequestPermissionResponse{
			Outcome: acpsdk.RequestPermissionOutcome{
				Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: acpsdk.PermissionOptionId(decResp.OptionID)},
			},
		}, nil
	}

	// Select matching allow/reject option by standard ACP PermissionOptionKind.
	for _, o := range p.Options {
		isAllow := o.Kind == acpsdk.PermissionOptionKindAllowOnce || o.Kind == acpsdk.PermissionOptionKindAllowAlways
		isDeny := o.Kind == acpsdk.PermissionOptionKindRejectOnce || o.Kind == acpsdk.PermissionOptionKindRejectAlways
		if decResp.Outcome == engine.DecisionAllow && isAllow {
			return acpsdk.RequestPermissionResponse{
				Outcome: acpsdk.RequestPermissionOutcome{
					Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: o.OptionId},
				},
			}, nil
		}
		if decResp.Outcome == engine.DecisionDeny && isDeny {
			return acpsdk.RequestPermissionResponse{
				Outcome: acpsdk.RequestPermissionOutcome{
					Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: o.OptionId},
				},
			}, nil
		}
	}

	return acpsdk.RequestPermissionResponse{
		Outcome: acpsdk.RequestPermissionOutcome{Cancelled: &acpsdk.RequestPermissionOutcomeCancelled{}},
	}, nil
}

func (c *acpConn) ReadTextFile(_ context.Context, p acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error) {
	if !filepath.IsAbs(p.Path) {
		return acpsdk.ReadTextFileResponse{}, fmt.Errorf("path must be absolute: %s", p.Path)
	}
	data, err := os.ReadFile(p.Path)
	if err != nil {
		return acpsdk.ReadTextFileResponse{}, err
	}
	return acpsdk.ReadTextFileResponse{Content: string(data)}, nil
}

func (c *acpConn) WriteTextFile(_ context.Context, p acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error) {
	if !filepath.IsAbs(p.Path) {
		return acpsdk.WriteTextFileResponse{}, fmt.Errorf("path must be absolute: %s", p.Path)
	}
	if err := os.MkdirAll(filepath.Dir(p.Path), 0o755); err != nil {
		return acpsdk.WriteTextFileResponse{}, err
	}
	return acpsdk.WriteTextFileResponse{}, os.WriteFile(p.Path, []byte(p.Content), 0o644)
}

func (c *acpConn) CreateTerminal(_ context.Context, _ acpsdk.CreateTerminalRequest) (acpsdk.CreateTerminalResponse, error) {
	return acpsdk.CreateTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalCreate)
}
func (c *acpConn) KillTerminal(_ context.Context, _ acpsdk.KillTerminalRequest) (acpsdk.KillTerminalResponse, error) {
	return acpsdk.KillTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalKill)
}
func (c *acpConn) ReleaseTerminal(_ context.Context, _ acpsdk.ReleaseTerminalRequest) (acpsdk.ReleaseTerminalResponse, error) {
	return acpsdk.ReleaseTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalRelease)
}
func (c *acpConn) TerminalOutput(_ context.Context, _ acpsdk.TerminalOutputRequest) (acpsdk.TerminalOutputResponse, error) {
	return acpsdk.TerminalOutputResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalOutput)
}
func (c *acpConn) WaitForTerminalExit(_ context.Context, _ acpsdk.WaitForTerminalExitRequest) (acpsdk.WaitForTerminalExitResponse, error) {
	return acpsdk.WaitForTerminalExitResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalWaitForExit)
}
func (c *acpConn) CreateElicitation(_ context.Context, _ acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
	return acpsdk.CreateElicitationResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodElicitationCreate)
}
func (c *acpConn) CompleteElicitation(_ context.Context, _ acpsdk.CompleteElicitationNotification) error {
	return nil
}

type acpBoundSession struct {
	conn      *acpConn
	sessionID acpsdk.SessionId
}

func (b *acpBoundSession) ProviderSessionID() string {
	return string(b.sessionID)
}

func (b *acpBoundSession) SetModel(_ context.Context, _ string) error {
	return &engine.CapabilityError{
		DriverID:   b.conn.driver.cfg.DriverID,
		Capability: engine.CapContextHotSwitchModel,
	}
}

func (b *acpBoundSession) SetPermissionMode(ctx context.Context, mode engine.PermissionMode) error {
	modeID := "agent"
	if mode == engine.PermissionPlan {
		modeID = "plan"
	} else if mode == engine.PermissionSupervised {
		modeID = "ask"
	}
	_, err := b.conn.sdkConn.SetSessionMode(ctx, acpsdk.SetSessionModeRequest{
		SessionId: b.sessionID,
		ModeId:    acpsdk.SessionModeId(modeID),
	})
	return err
}

func (b *acpBoundSession) StartTurn(ctx context.Context, req engine.StartTurnRequest, sink engine.EventSink) (engine.ActiveTurn, error) {
	at := &acpActiveTurn{
		conn:      b.conn,
		sessionID: b.sessionID,
		sink:      sink,
		done:      make(chan struct{}),
	}

	b.conn.mu.Lock()
	b.conn.active = at
	b.conn.mu.Unlock()

	sink.Emit(engine.TurnStarted{
		ProviderSessionID: string(b.sessionID),
		PID:               b.conn.proc.PID(),
	})

	go func() {
		defer close(at.done)
		defer func() {
			b.conn.mu.Lock()
			if b.conn.active == at {
				b.conn.active = nil
			}
			b.conn.mu.Unlock()
		}()

		resp, err := b.conn.sdkConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: b.sessionID,
			Prompt: []acpsdk.ContentBlock{
				acpsdk.TextBlock(req.Input.PlainText()),
			},
		})
		if err != nil {
			fail := classifyACPFailure(err, b.conn.proc.RedactedStderr())
			if fail.Disposition == engine.DispositionBroken {
				b.conn.retired.Store(true)
			}
			sink.Emit(engine.TurnTerminal{
				Status:            engine.TurnStatusFailed,
				Disposition:       fail.Disposition,
				ProviderSessionID: string(b.sessionID),
				Failure:           fail,
			})
			return
		}

		if resp.Usage != nil {
			var cached, thought int64
			if resp.Usage.CachedReadTokens != nil {
				cached = *resp.Usage.CachedReadTokens
			}
			if resp.Usage.ThoughtTokens != nil {
				thought = *resp.Usage.ThoughtTokens
			}
			sink.Emit(engine.UsageUpdated{
				Usage: engine.Usage{
					InputTokens:     resp.Usage.InputTokens,
					OutputTokens:    resp.Usage.OutputTokens,
					CachedTokens:    cached,
					ReasoningTokens: thought,
					TotalTokens:     resp.Usage.TotalTokens,
				},
			})
		}

		status := engine.TurnStatusCompleted
		if resp.StopReason == acpsdk.StopReasonCancelled {
			status = engine.TurnStatusInterrupted
		}
		sink.Emit(engine.TurnTerminal{
			Status:            status,
			Disposition:       engine.DispositionReusable,
			ProviderSessionID: string(b.sessionID),
		})
	}()

	return at, nil
}

func (b *acpBoundSession) Close(_ context.Context) error { return nil }

type acpActiveTurn struct {
	conn      *acpConn
	sessionID acpsdk.SessionId
	sink      engine.EventSink
	done      chan struct{}
}

func (t *acpActiveTurn) Wait(ctx context.Context) error {
	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *acpActiveTurn) Cancel(ctx context.Context, mode engine.CancelMode) error {
	if mode == engine.CancelSoft {
		return t.conn.sdkConn.Cancel(ctx, acpsdk.CancelNotification{
			SessionId: t.sessionID,
		})
	}
	t.conn.retired.Store(true)
	return nil
}

func (t *acpActiveTurn) Steer(_ context.Context, _ engine.Input, _ engine.SteerPriority) error {
	return &engine.CapabilityError{
		DriverID:   t.conn.driver.cfg.DriverID,
		Capability: engine.CapTurnSteer,
	}
}

func buildACPMCPServers(servers []engine.MCPServerSpec, caps engine.Capabilities) []acpsdk.McpServer {
	out := make([]acpsdk.McpServer, 0, len(servers))
	if !caps.Tools.HostTools {
		return out
	}
	for _, s := range servers {
		headers := make([]acpsdk.HttpHeader, 0, len(s.Headers))
		for k, v := range s.Headers {
			headers = append(headers, acpsdk.HttpHeader{Name: k, Value: v})
		}
		if s.URL != "" {
			out = append(out, acpsdk.McpServer{
				Http: &acpsdk.McpServerHttpInline{
					Type:    "http",
					Name:    s.Name,
					Url:     s.URL,
					Headers: headers,
				},
			})
		}
	}
	return out
}

func classifyACPFailure(err error, stderr string) *engine.Failure {
	msg := err.Error()
	lower := strings.ToLower(msg + " " + stderr)
	var reqErr *acpsdk.RequestError
	code := ""
	if errors.As(err, &reqErr) {
		code = fmt.Sprintf("%d", reqErr.Code)
		if reqErr.Code == -32000 && strings.Contains(lower, "auth") {
			return &engine.Failure{
				Kind:        engine.FailureAuth,
				Retryable:   false,
				Disposition: engine.DispositionBroken,
				Code:        code,
				Message:     msg,
				Detail:      stderr,
			}
		}
	}
	switch {
	case strings.Contains(lower, "auth") || strings.Contains(lower, "401") || strings.Contains(lower, "unauthorized"):
		return &engine.Failure{
			Kind:        engine.FailureAuth,
			Retryable:   false,
			Disposition: engine.DispositionBroken,
			Code:        code,
			Message:     msg,
			Detail:      stderr,
		}
	case strings.Contains(lower, "rate") || strings.Contains(lower, "429"):
		return &engine.Failure{
			Kind:        engine.FailureRateLimit,
			Retryable:   true,
			Disposition: engine.DispositionReusable,
			Code:        code,
			Message:     msg,
			Detail:      stderr,
		}
	default:
		return &engine.Failure{
			Kind:        engine.FailureProtocol,
			Retryable:   false,
			Disposition: engine.DispositionBroken,
			Code:        code,
			Message:     msg,
			Detail:      stderr,
		}
	}
}
