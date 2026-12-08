//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/jsonrpc"
	proto "trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/protocol/codexappserver"
)

type codexConn struct {
	driver     *Driver
	proc       engine.ProcIO
	rpc        *jsonrpc.Conn
	caps       engine.Capabilities
	profileDir string
	redact     func(string) string

	mu      sync.Mutex
	active  *codexActiveTurn
	retired atomic.Bool
}

func openConn(ctx context.Context, drv *Driver, proc engine.ProcIO, req engine.OpenRequest) (engine.Conn, error) {
	profileDir := ""
	if req.Profile != nil {
		profileDir = req.Profile.RootDir
	}
	c := &codexConn{
		driver:     drv,
		proc:       proc,
		caps:       staticCapabilities(),
		profileDir: profileDir,
		redact:     req.Redact,
	}

	c.rpc = jsonrpc.NewConn(proc.Stdout(), proc.Stdin(), jsonrpc.Handler{
		OnNotification: c.onNotification,
		OnRequest:      c.onServerRequest,
		OnReadError: func(_ error) {
			c.retired.Store(true)
		},
	})

	if req.OnPhase != nil {
		req.OnPhase(engine.StartupPhaseInitialize, "sending codex app-server initialize handshake")
	}

	var initRes proto.InitializeResult
	err := c.rpc.Call(ctx, proto.MethodInitialize, proto.InitializeParams{
		ClientInfo: proto.ClientInfo{
			Name:    "trpc-cliagent-engine",
			Version: "0.1.0",
		},
		Capabilities: &proto.ClientCapabilities{
			ExperimentalAPI:           true,
			OptOutNotificationMethods: []string{"turn/diff/updated"},
		},
	}, &initRes)
	if err != nil {
		c.retired.Store(true)
		_ = c.rpc.Close()
		return nil, fmt.Errorf("codex initialize handshake: %w", err)
	}

	if err := c.rpc.Notify(proto.MethodInitialized, map[string]any{}); err != nil {
		c.retired.Store(true)
		_ = c.rpc.Close()
		return nil, fmt.Errorf("codex initialized notification: %w", err)
	}

	// Mark retired if the underlying JSON-RPC read loop exits unexpectedly.
	go func() {
		<-c.rpc.Done()
		c.retired.Store(true)
		c.mu.Lock()
		active := c.active
		c.mu.Unlock()
		if active != nil {
			active.finish(errors.New("codex app-server process exited unexpectedly"))
		}
	}()

	return c, nil
}

func (c *codexConn) NegotiatedCapabilities() engine.Capabilities { return c.caps }

func (c *codexConn) Health() engine.ConnHealth {
	if c.retired.Load() {
		return engine.ConnRetired
	}
	return engine.ConnHealthy
}

func (c *codexConn) HasBackgroundWork() bool { return false }

func (c *codexConn) BindSession(ctx context.Context, req engine.BindSessionRequest) (engine.BoundSession, error) {
	devInstr := combineDeveloperInstructions(req.Spec.Overlay.SystemPrompt, req.Spec.Overlay.AppendSystemPrompt)
	approval := mapApprovalPolicy(req.Spec.Policy.Mode)
	sandbox := mapSandboxPolicy(req.Spec.Sandbox)

	var env proto.ThreadEnvelope
	var err error

	switch {
	case req.Fork != nil && req.Fork.ProviderSessionID != "":
		err = c.rpc.Call(ctx, proto.MethodThreadFork, proto.ThreadForkParams{
			ThreadID:              req.Fork.ProviderSessionID,
			Cwd:                   req.WorkDir,
			Model:                 req.Spec.Overlay.Model,
			DeveloperInstructions: devInstr,
			ApprovalPolicy:        approval,
			Sandbox:               sandbox,
		}, &env)
	case req.Resume != nil && req.Resume.ProviderSessionID != "":
		// Always re-transmit developerInstructions on thread/resume (verified Codex quirk).
		err = c.rpc.Call(ctx, proto.MethodThreadResume, proto.ThreadResumeParams{
			ThreadID:              req.Resume.ProviderSessionID,
			Cwd:                   req.WorkDir,
			Model:                 req.Spec.Overlay.Model,
			DeveloperInstructions: devInstr,
			ApprovalPolicy:        approval,
			Sandbox:               sandbox,
		}, &env)
	default:
		err = c.rpc.Call(ctx, proto.MethodThreadStart, proto.ThreadStartParams{
			Cwd:                   req.WorkDir,
			Model:                 req.Spec.Overlay.Model,
			DeveloperInstructions: devInstr,
			ApprovalPolicy:        approval,
			Sandbox:               sandbox,
		}, &env)
	}
	if err != nil {
		c.retired.Store(true)
		return nil, fmt.Errorf("codex bind thread: %w", err)
	}
	if env.Thread.ID == "" {
		return nil, errors.New("codex bind thread: empty thread.id in response")
	}

	return &codexBoundSession{
		effort:         req.Spec.Overlay.ReasoningEffort,
		conn:           c,
		threadID:       env.Thread.ID,
		model:          firstStr(req.Spec.Overlay.Model, env.Model),
		permissionMode: req.Spec.Policy.Mode,
	}, nil
}

func (c *codexConn) Close(_ context.Context) error {
	c.retired.Store(true)
	_ = c.proc.Stdin().Close()
	return c.rpc.Close()
}

func (c *codexConn) onNotification(method string, params json.RawMessage) {
	c.mu.Lock()
	active := c.active
	c.mu.Unlock()
	if active != nil {
		active.handleNotification(method, params)
	}
}

func (c *codexConn) onServerRequest(ctx context.Context, req jsonrpc.Request) (any, *jsonrpc.Error) {
	c.mu.Lock()
	active := c.active
	c.mu.Unlock()
	if active == nil {
		return nil, &jsonrpc.Error{Code: -32000, Message: "no active turn to handle server request"}
	}

	reqID := strings.Trim(string(req.ID), `"`)
	switch req.Method {
	case proto.ReqCommandExecutionApproval, proto.ReqLegacyExecApproval:
		decResp, err := active.sink.RequestDecision(active.ctx, engine.DecisionRequest{
			RequestID: reqID,
			Kind:      engine.DecisionPermission,
			ToolName:  "commandExecution",
			Title:     "Approve command execution",
			Input:     req.Params,
		})
		if err != nil {
			decResp = engine.DecisionResponse{Outcome: engine.DecisionDeny}
		}
		decision := "decline"
		if decResp.Outcome == engine.DecisionAllow {
			decision = "accept"
		}
		return map[string]any{"decision": decision}, nil

	case proto.ReqFileChangeApproval, proto.ReqLegacyApplyPatchApproval:
		decResp, err := active.sink.RequestDecision(active.ctx, engine.DecisionRequest{
			RequestID: reqID,
			Kind:      engine.DecisionPermission,
			ToolName:  "fileChange",
			Title:     "Approve file changes",
			Input:     req.Params,
		})
		if err != nil {
			decResp = engine.DecisionResponse{Outcome: engine.DecisionDeny}
		}
		decision := "decline"
		if decResp.Outcome == engine.DecisionAllow {
			decision = "accept"
		}
		return map[string]any{"decision": decision}, nil

	case proto.ReqPermissionsApproval:
		decResp, err := active.sink.RequestDecision(active.ctx, engine.DecisionRequest{
			RequestID: reqID,
			Kind:      engine.DecisionPermission,
			ToolName:  "permissions",
			Title:     "Approve additional permissions",
			Input:     req.Params,
		})
		if err != nil {
			decResp = engine.DecisionResponse{Outcome: engine.DecisionDeny}
		}
		decision := "decline"
		if decResp.Outcome == engine.DecisionAllow {
			decision = "accept"
		}
		return map[string]any{"decision": decision}, nil

	case proto.ReqToolRequestUserInput:
		decResp, err := active.sink.RequestDecision(active.ctx, engine.DecisionRequest{
			RequestID: reqID,
			Kind:      engine.DecisionQuestion,
			ToolName:  "requestUserInput",
			Title:     "Codex requests user input",
			Input:     req.Params,
		})
		if err != nil {
			return map[string]any{"answers": map[string]any{}}, nil
		}
		return map[string]any{"answers": decResp.Answers}, nil

	default:
		return nil, &jsonrpc.Error{Code: -32601, Message: fmt.Sprintf("unsupported server request %q", req.Method)}
	}
}

type codexBoundSession struct {
	effort         string
	conn           *codexConn
	mu             sync.Mutex
	threadID       string
	model          string
	permissionMode engine.PermissionMode
}

func (b *codexBoundSession) ProviderSessionID() string {
	return b.threadID
}

func (b *codexBoundSession) SetModel(_ context.Context, model string) error {
	b.mu.Lock()
	b.model = model
	b.mu.Unlock()
	return nil
}

func (b *codexBoundSession) SetPermissionMode(_ context.Context, mode engine.PermissionMode) error {
	b.mu.Lock()
	b.permissionMode = mode
	b.mu.Unlock()
	return nil
}

func (b *codexBoundSession) Compact(ctx context.Context) error {
	return b.conn.rpc.Call(ctx, proto.MethodThreadCompactStart, proto.ThreadCompactParams{
		ThreadID: b.threadID,
	}, nil)
}

func (b *codexBoundSession) StartTurn(ctx context.Context, req engine.StartTurnRequest, sink engine.EventSink) (engine.ActiveTurn, error) {
	b.mu.Lock()
	model := req.Model
	if model == "" {
		model = b.model
	}
	perm := req.Policy.Mode
	if perm == "" {
		perm = b.permissionMode
	}
	b.mu.Unlock()

	at := &codexActiveTurn{
		conn:     b.conn,
		threadID: b.threadID,
		model:    model,
		sink:     sink,
		ctx:      ctx,
		done:     make(chan struct{}),
	}

	b.conn.mu.Lock()
	b.conn.active = at
	b.conn.mu.Unlock()

	cleanPrompt := proto.SanitizePrompt(req.Input.PlainText())
	var res proto.TurnStartResult
	err := b.conn.rpc.Call(ctx, proto.MethodTurnStart, proto.TurnStartParams{
		Effort:         b.effort,
		ThreadID:       b.threadID,
		Input:          []proto.InputItem{{Type: "text", Text: cleanPrompt}},
		Model:          model,
		ApprovalPolicy: mapApprovalPolicy(perm),
		OutputSchema:   req.OutputSchema,
	}, &res)
	if err != nil {
		b.conn.mu.Lock()
		b.conn.active = nil
		b.conn.mu.Unlock()
		if errors.Is(err, context.DeadlineExceeded) {
			b.conn.retired.Store(true)
		}
		return nil, fmt.Errorf("codex turn/start: %w", err)
	}

	at.mu.Lock()
	at.providerTurnID = res.Turn.ID
	at.mu.Unlock()
	at.ensureStarted()

	return at, nil
}

func (b *codexBoundSession) Close(_ context.Context) error { return nil }

type codexActiveTurn struct {
	conn     *codexConn
	threadID string
	model    string
	sink     engine.EventSink
	ctx      context.Context

	mu             sync.Mutex
	providerTurnID string
	started        bool

	once    sync.Once
	done    chan struct{}
	waitErr error
}

func (t *codexActiveTurn) ensureStarted() {
	t.mu.Lock()
	if t.started {
		t.mu.Unlock()
		return
	}
	t.started = true
	t.mu.Unlock()

	t.sink.Emit(engine.TurnStarted{
		ProviderSessionID: t.threadID,
		Model:             t.model,
		PID:               t.conn.proc.PID(),
	})
}

func (t *codexActiveTurn) finish(err error) {
	t.once.Do(func() {
		t.waitErr = err
		t.conn.mu.Lock()
		if t.conn.active == t {
			t.conn.active = nil
		}
		t.conn.mu.Unlock()
		close(t.done)
	})
}

func (t *codexActiveTurn) handleNotification(method string, params json.RawMessage) {
	switch method {
	case proto.NotifTurnStarted:
		var p struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if json.Unmarshal(params, &p) == nil && p.Turn.ID != "" {
			t.mu.Lock()
			t.providerTurnID = p.Turn.ID
			t.mu.Unlock()
		}
		t.ensureStarted()

	case proto.NotifAgentMessageDelta:
		t.ensureStarted()
		var p struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(params, &p) == nil && p.Delta != "" {
			t.sink.Emit(engine.TextDelta{Delta: p.Delta})
		}

	case proto.NotifReasoningTextDelta, proto.NotifReasoningSummaryTextDelta:
		t.ensureStarted()
		var p struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(params, &p) == nil && p.Delta != "" {
			t.sink.Emit(engine.ReasoningDelta{Delta: p.Delta})
		}

	case proto.NotifItemStarted:
		t.ensureStarted()
		var p struct {
			Item struct {
				ID      string          `json:"id"`
				Type    string          `json:"type"`
				Command string          `json:"command"`
				Tool    string          `json:"tool"`
				Input   json.RawMessage `json:"arguments"`
			} `json:"item"`
		}
		if json.Unmarshal(params, &p) == nil && p.Item.ID != "" && isToolItemType(p.Item.Type) {
			name := firstStr(p.Item.Tool, p.Item.Type)
			inRaw := p.Item.Input
			if len(inRaw) == 0 && p.Item.Command != "" {
				inRaw, _ = json.Marshal(map[string]string{"command": p.Item.Command})
			}
			t.sink.Emit(engine.ToolCallStarted{
				CallID: p.Item.ID,
				Name:   name,
				Source: engine.ToolSourceCLI,
				Input:  inRaw,
			})
		}

	case proto.NotifCommandOutputDelta, proto.NotifFileChangeOutputDelta:
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		if json.Unmarshal(params, &p) == nil && p.ItemID != "" && p.Delta != "" {
			t.sink.Emit(engine.ToolCallUpdated{CallID: p.ItemID, OutputDelta: p.Delta})
		}

	case proto.NotifItemCompleted:
		var p struct {
			Item struct {
				ID               string          `json:"id"`
				Type             string          `json:"type"`
				Tool             string          `json:"tool"`
				Status           string          `json:"status"`
				AggregatedOutput string          `json:"aggregatedOutput"`
				Text             string          `json:"text"`
				Error            json.RawMessage `json:"error"`
			} `json:"item"`
		}
		if json.Unmarshal(params, &p) == nil && p.Item.ID != "" {
			if isToolItemType(p.Item.Type) {
				status := "completed"
				errStr := ""
				if p.Item.Status == "failed" || len(p.Item.Error) > 0 && string(p.Item.Error) != "null" {
					status = "failed"
					errStr = string(p.Item.Error)
				}
				var out json.RawMessage
				if p.Item.AggregatedOutput != "" {
					out, _ = json.Marshal(p.Item.AggregatedOutput)
				}
				t.sink.Emit(engine.ToolCallFinished{
					CallID: p.Item.ID,
					Name:   firstStr(p.Item.Tool, p.Item.Type),
					Source: engine.ToolSourceCLI,
					Status: status,
					Output: out,
					Error:  errStr,
				})
			} else if p.Item.Type == "agentMessage" && p.Item.Text != "" {
				t.sink.Emit(engine.MessageCompleted{Text: p.Item.Text})
			}
		}

	case proto.NotifTurnPlanUpdated:
		var p struct {
			Plan []struct {
				Step   string `json:"step"`
				Status string `json:"status"`
			} `json:"plan"`
		}
		if json.Unmarshal(params, &p) == nil {
			items := make([]engine.PlanItem, 0, len(p.Plan))
			for _, st := range p.Plan {
				items = append(items, engine.PlanItem{Content: st.Step, Status: st.Status})
			}
			t.sink.Emit(engine.PlanUpdated{Items: items})
		}

	case proto.NotifTokenUsageUpdated:
		var p struct {
			TokenUsage struct {
				Last struct {
					InputTokens           int64 `json:"inputTokens"`
					OutputTokens          int64 `json:"outputTokens"`
					CachedInputTokens     int64 `json:"cachedInputTokens"`
					ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
					TotalTokens           int64 `json:"totalTokens"`
				} `json:"last"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(params, &p) == nil {
			u := p.TokenUsage.Last
			t.sink.Emit(engine.UsageUpdated{
				Usage: engine.Usage{
					InputTokens:     u.InputTokens,
					OutputTokens:    u.OutputTokens,
					CachedTokens:    u.CachedInputTokens,
					ReasoningTokens: u.ReasoningOutputTokens,
					TotalTokens:     u.TotalTokens,
				},
			})
		}

	case proto.NotifThreadCompacted:
		t.sink.Emit(engine.ContextCompacted{Trigger: "auto"})

	case proto.NotifTurnCompleted:
		var p struct {
			Turn struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Error  *struct {
					Message           string `json:"message"`
					CodexErrorInfo    any    `json:"codexErrorInfo"`
					AdditionalDetails string `json:"additionalDetails"`
				} `json:"error"`
			} `json:"turn"`
		}
		_ = json.Unmarshal(params, &p)
		switch p.Turn.Status {
		case "interrupted":
			t.emitTerminal(engine.TurnTerminal{
				Status:            engine.TurnStatusInterrupted,
				Disposition:       engine.DispositionReusable,
				ProviderSessionID: t.threadID,
			})
		case "failed":
			msg, code := "", ""
			detail := t.conn.proc.RedactedStderr()
			if p.Turn.Error != nil {
				code, _ = p.Turn.Error.CodexErrorInfo.(string)
				msg = firstStr(strings.TrimSpace(p.Turn.Error.Message), strings.TrimSpace(p.Turn.Error.AdditionalDetails))
				if p.Turn.Error.AdditionalDetails != "" {
					detail = p.Turn.Error.AdditionalDetails + "\n" + detail
				}
			}
			if msg == "" {
				msg = "codex turn failed without an error message; check Codex or model gateway logs"
				detail = string(params) + "\n" + detail
			}
			fail := classifyCodexFailure(msg, detail)
			if fail.Code == "" {
				fail.Code = code
			}
			if fail.Disposition == engine.DispositionBroken {
				t.conn.retired.Store(true)
			}
			t.emitTerminal(engine.TurnTerminal{
				Status:            engine.TurnStatusFailed,
				Disposition:       fail.Disposition,
				ProviderSessionID: t.threadID,
				Failure:           fail,
			})
		default:
			t.emitTerminal(engine.TurnTerminal{
				Status:            engine.TurnStatusCompleted,
				Disposition:       engine.DispositionReusable,
				ProviderSessionID: t.threadID,
			})
		}
		t.finish(nil)
	}
}

func (t *codexActiveTurn) emitTerminal(term engine.TurnTerminal) {
	if term.Disposition == engine.DispositionReusable && term.ProviderSessionID != "" {
		cp, err := captureSession(t.conn.profileDir, term.ProviderSessionID)
		if err != nil {
			t.conn.retired.Store(true)
			term.Status = engine.TurnStatusFailed
			term.Disposition = engine.DispositionBroken
			term.Checkpoint = nil
			term.Failure = &engine.Failure{
				Kind:        engine.FailureInternal,
				Disposition: engine.DispositionBroken,
				Message:     "failed to capture Codex session state: " + err.Error(),
				Detail:      t.conn.proc.RedactedStderr(),
			}
		} else {
			term.Checkpoint = cp
		}
	}
	t.sink.Emit(term)
}

func (t *codexActiveTurn) Wait(ctx context.Context) error {
	select {
	case <-t.done:
		return t.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *codexActiveTurn) Cancel(ctx context.Context, mode engine.CancelMode) error {
	if mode == engine.CancelSoft {
		t.mu.Lock()
		turnID := t.providerTurnID
		t.mu.Unlock()
		return t.conn.rpc.Call(ctx, proto.MethodTurnInterrupt, proto.TurnInterruptParams{
			ThreadID: t.threadID,
			TurnID:   turnID,
		}, nil)
	}
	t.conn.retired.Store(true)
	return nil
}

func (t *codexActiveTurn) Steer(ctx context.Context, in engine.Input, _ engine.SteerPriority) error {
	t.mu.Lock()
	turnID := t.providerTurnID
	t.mu.Unlock()
	clean := proto.SanitizePrompt(in.PlainText())
	return t.conn.rpc.Call(ctx, proto.MethodTurnSteer, proto.TurnSteerParams{
		ThreadID:       t.threadID,
		ExpectedTurnID: turnID,
		Input:          []proto.InputItem{{Type: "text", Text: clean}},
	}, nil)
}

func isToolItemType(itemType string) bool {
	switch itemType {
	case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "webSearch":
		return true
	default:
		return false
	}
}

func classifyCodexFailure(msg, detail string) *engine.Failure {
	lower := strings.ToLower(msg + " " + detail)
	switch {
	case strings.Contains(lower, "invalid_encrypted_content"):
		return &engine.Failure{
			Kind:        engine.FailureInvalidRequest,
			Code:        "invalid_encrypted_content",
			Retryable:   false,
			Disposition: engine.DispositionBroken,
			Message:     msg,
			Detail:      detail,
		}
	case strings.Contains(lower, "http 401") || strings.Contains(lower, "status 401") || strings.Contains(lower, "unauthorized") || strings.Contains(lower, "invalid_api_key") || strings.Contains(lower, "authentication"):
		return &engine.Failure{
			Kind:        engine.FailureAuth,
			Retryable:   false,
			Disposition: engine.DispositionBroken,
			Message:     msg,
			Detail:      detail,
		}
	case strings.Contains(lower, "http 429") || strings.Contains(lower, "status 429") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "rate_limit") || strings.Contains(lower, "ratelimitexceeded"):
		return &engine.Failure{
			Kind:        engine.FailureRateLimit,
			Retryable:   true,
			Disposition: engine.DispositionReusable,
			Message:     msg,
			Detail:      detail,
		}
	case strings.Contains(lower, "usage limit") || strings.Contains(lower, "usagelimitexceeded") || strings.Contains(lower, "quota"):
		return &engine.Failure{
			Kind:        engine.FailureUsageLimit,
			Retryable:   false,
			Disposition: engine.DispositionReusable,
			Message:     msg,
			Detail:      detail,
		}
	default:
		return &engine.Failure{
			Kind:        engine.FailureInternal,
			Retryable:   false,
			Disposition: engine.DispositionBroken,
			Message:     msg,
			Detail:      detail,
		}
	}
}

func combineDeveloperInstructions(sys, appendSys string) string {
	switch {
	case sys != "" && appendSys != "":
		return sys + "\n\n" + appendSys
	case sys != "":
		return sys
	default:
		return appendSys
	}
}

func firstStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
