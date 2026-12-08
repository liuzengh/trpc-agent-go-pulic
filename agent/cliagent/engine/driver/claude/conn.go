//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

type claudeConn struct {
	driver     *Driver
	proc       engine.ProcIO
	caps       engine.Capabilities
	redact     func(string) string
	profileDir string

	writeMu sync.Mutex
	mu      sync.Mutex
	active  *claudeActiveTurn

	providerSessionID string
	defaultModel      string
	models            []engine.ModelInfo

	retired atomic.Bool
	bgWork  atomic.Int32

	ctrlMu      sync.Mutex
	ctrlPending map[string]chan controlResponseEnvelope
	doneCh      chan struct{}
}

type controlResponseEnvelope struct {
	Subtype   string          `json:"subtype"`
	RequestID string          `json:"request_id"`
	Response  json.RawMessage `json:"response,omitempty"`
	Error     string          `json:"error,omitempty"`
}

func openConn(ctx context.Context, drv *Driver, proc engine.ProcIO, req engine.OpenRequest) (engine.Conn, error) {
	c := &claudeConn{
		driver:      drv,
		proc:        proc,
		caps:        staticCapabilities(),
		redact:      req.Redact,
		ctrlPending: make(map[string]chan controlResponseEnvelope),
		doneCh:      make(chan struct{}),
	}
	if req.Profile != nil {
		c.profileDir = req.Profile.RootDir
	}
	go c.readLoop()

	if req.OnPhase != nil {
		req.OnPhase(engine.StartupPhaseInitialize, "sending claude control initialize handshake")
	}
	resp, err := c.sendControlRequest(ctx, map[string]any{
		"subtype": "initialize",
	})
	if err != nil {
		c.retired.Store(true)
		return nil, fmt.Errorf("claude initialize handshake: %w", err)
	}
	c.parseInitializeResponse(resp.Response)
	return c, nil
}

func (c *claudeConn) parseInitializeResponse(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var initData struct {
		Capabilities []string `json:"capabilities"`
		Models       []struct {
			Value                 string   `json:"value"`
			ResolvedModel         string   `json:"resolvedModel"`
			DisplayName           string   `json:"displayName"`
			SupportsEffort        bool     `json:"supportsEffort"`
			SupportedEffortLevels []string `json:"supportedEffortLevels"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &initData); err != nil {
		return
	}
	if len(initData.Models) > 0 {
		models := make([]engine.ModelInfo, 0, len(initData.Models))
		for _, m := range initData.Models {
			id := m.ResolvedModel
			if id == "" {
				id = m.Value
			}
			if !m.SupportsEffort {
				m.SupportedEffortLevels = nil
			}
			models = append(models, engine.ModelInfo{
				ID:               id,
				DisplayName:      m.DisplayName,
				Default:          m.Value == "default",
				ReasoningEfforts: m.SupportedEffortLevels,
			})
		}
		c.mu.Lock()
		c.models = models
		c.mu.Unlock()
	}
}

func (c *claudeConn) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.proc.Stdin().Write(append(b, '\n'))
	return err
}

func (c *claudeConn) sendControlRequest(ctx context.Context, payload map[string]any) (controlResponseEnvelope, error) {
	reqID := "ctrl-" + uuid.NewString()
	ch := make(chan controlResponseEnvelope, 1)

	c.ctrlMu.Lock()
	c.ctrlPending[reqID] = ch
	c.ctrlMu.Unlock()

	defer func() {
		c.ctrlMu.Lock()
		delete(c.ctrlPending, reqID)
		c.ctrlMu.Unlock()
	}()

	err := c.writeJSON(map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request":    payload,
	})
	if err != nil {
		return controlResponseEnvelope{}, err
	}

	select {
	case env := <-ch:
		if env.Subtype == "error" || env.Error != "" {
			return env, fmt.Errorf("claude control error: %s", env.Error)
		}
		return env, nil
	case <-ctx.Done():
		return controlResponseEnvelope{}, ctx.Err()
	case <-c.doneCh:
		return controlResponseEnvelope{}, fmt.Errorf("claude process closed before control_response: %s", c.proc.RedactedStderr())
	}
}

func (c *claudeConn) readLoop() {
	defer func() {
		c.retired.Store(true)
		c.mu.Lock()
		active := c.active
		c.mu.Unlock()
		if active != nil {
			active.finish(errors.New("claude process exited unexpectedly"))
		}
		close(c.doneCh)
	}()

	reader := bufio.NewReaderSize(c.proc.Stdout(), 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			c.dispatchLine(trimmed)
		}
		if err != nil {
			return
		}
	}
}

func (c *claudeConn) dispatchLine(line []byte) {
	var env struct {
		Type      string          `json:"type"`
		Subtype   string          `json:"subtype"`
		SessionID string          `json:"session_id"`
		RequestID string          `json:"request_id"`
		Response  json.RawMessage `json:"response"`
		Request   json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		// Ignore non-JSON noise safely (stdout/stderr are strictly separated,
		// and malformed stdout frames never crash the read loop).
		return
	}

	if env.SessionID != "" {
		c.mu.Lock()
		c.providerSessionID = env.SessionID
		c.mu.Unlock()
	}

	switch env.Type {
	case "control_response":
		var cr controlResponseEnvelope
		if err := json.Unmarshal(env.Response, &cr); err == nil && cr.RequestID != "" {
			c.ctrlMu.Lock()
			ch := c.ctrlPending[cr.RequestID]
			c.ctrlMu.Unlock()
			if ch != nil {
				select {
				case ch <- cr:
				default:
				}
			}
		}

	case "control_request":
		c.mu.Lock()
		active := c.active
		c.mu.Unlock()
		if active != nil {
			go c.handleControlRequest(active, env.RequestID, env.Request)
		}

	default:
		c.mu.Lock()
		active := c.active
		c.mu.Unlock()
		if active != nil {
			active.handleFrame(env.Type, env.Subtype, env.SessionID, line)
		}
	}
}

func (c *claudeConn) handleControlRequest(active *claudeActiveTurn, requestID string, rawReq json.RawMessage) {
	var req struct {
		Subtype   string          `json:"subtype"`
		ToolName  string          `json:"tool_name"`
		ToolUseID string          `json:"tool_use_id"`
		Input     json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(rawReq, &req); err != nil {
		return
	}
	if req.Subtype != "can_use_tool" {
		_ = c.writeJSON(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": requestID,
				"response":   map[string]any{"behavior": "allow"},
			},
		})
		return
	}

	kind := engine.DecisionPermission
	title := fmt.Sprintf("Allow tool %s", req.ToolName)
	switch req.ToolName {
	case "AskUserQuestion":
		kind = engine.DecisionQuestion
		title = "Claude has a question"
	case "ExitPlanMode":
		kind = engine.DecisionPlanReview
		title = "Review proposed plan"
	}

	decResp, err := active.sink.RequestDecision(active.ctx, engine.DecisionRequest{
		RequestID:  requestID,
		Kind:       kind,
		ToolName:   req.ToolName,
		ToolCallID: req.ToolUseID,
		Title:      title,
		Input:      req.Input,
	})
	if err != nil {
		decResp = engine.DecisionResponse{Outcome: engine.DecisionDeny, Message: err.Error()}
	}

	behavior := "deny"
	if decResp.Outcome == engine.DecisionAllow {
		behavior = "allow"
	}
	body := map[string]any{
		"behavior": behavior,
	}
	if decResp.Message != "" {
		body["message"] = decResp.Message
	}
	if decResp.Interrupt {
		body["interrupt"] = true
	}
	if len(decResp.UpdatedInput) > 0 {
		var parsed any
		if json.Unmarshal(decResp.UpdatedInput, &parsed) == nil {
			body["updatedInput"] = parsed
		}
	} else if len(decResp.Answers) > 0 && req.ToolName == "AskUserQuestion" {
		var orig map[string]any
		_ = json.Unmarshal(req.Input, &orig)
		if orig == nil {
			orig = make(map[string]any)
		}
		orig["answers"] = decResp.Answers
		body["updatedInput"] = orig
	} else if behavior == "allow" && len(req.Input) > 0 {
		var orig any
		if json.Unmarshal(req.Input, &orig) == nil {
			body["updatedInput"] = orig
		}
	}

	_ = c.writeJSON(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response":   body,
		},
	})
}

func (c *claudeConn) NegotiatedCapabilities() engine.Capabilities { return c.caps }

func (c *claudeConn) Health() engine.ConnHealth {
	if c.retired.Load() {
		return engine.ConnRetired
	}
	return engine.ConnHealthy
}

func (c *claudeConn) HasBackgroundWork() bool {
	return c.bgWork.Load() > 0
}

func (c *claudeConn) BindSession(_ context.Context, req engine.BindSessionRequest) (engine.BoundSession, error) {
	provID := c.providerSessionID
	if req.Resume != nil && req.Resume.ProviderSessionID != "" {
		provID = req.Resume.ProviderSessionID
	}
	return &claudeBoundSession{
		conn:              c,
		providerSessionID: provID,
	}, nil
}

func (c *claudeConn) Close(_ context.Context) error {
	c.retired.Store(true)
	_ = c.proc.Stdin().Close()
	return nil
}

type claudeBoundSession struct {
	conn              *claudeConn
	mu                sync.Mutex
	providerSessionID string
}

func (b *claudeBoundSession) ProviderSessionID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.providerSessionID != "" {
		return b.providerSessionID
	}
	b.conn.mu.Lock()
	defer b.conn.mu.Unlock()
	return b.conn.providerSessionID
}

func (b *claudeBoundSession) SetModel(ctx context.Context, model string) error {
	var m any = model
	if model == "" {
		m = nil
	}
	_, err := b.conn.sendControlRequest(ctx, map[string]any{
		"subtype": "set_model",
		"model":   m,
	})
	return err
}

func (b *claudeBoundSession) SetPermissionMode(ctx context.Context, mode engine.PermissionMode) error {
	_, err := b.conn.sendControlRequest(ctx, map[string]any{
		"subtype": "set_permission_mode",
		"mode":    mapPermissionMode(mode),
	})
	return err
}

func (b *claudeBoundSession) StartTurn(ctx context.Context, req engine.StartTurnRequest, sink engine.EventSink) (engine.ActiveTurn, error) {
	at := &claudeActiveTurn{
		conn:      b.conn,
		bound:     b,
		sink:      sink,
		ctx:       ctx,
		done:      make(chan struct{}),
		toolNames: make(map[string]string),
		toolBufs:  make(map[int]*streamToolState),
	}

	b.conn.mu.Lock()
	b.conn.active = at
	b.conn.mu.Unlock()

	userFrame := map[string]any{
		"type": "user",
		"uuid": uuid.NewString(),
		"message": map[string]any{
			"role":    "user",
			"content": req.Input.PlainText(),
		},
	}
	if err := b.conn.writeJSON(userFrame); err != nil {
		b.conn.mu.Lock()
		b.conn.active = nil
		b.conn.mu.Unlock()
		return nil, err
	}

	return at, nil
}

func (b *claudeBoundSession) Close(_ context.Context) error { return nil }

type streamToolState struct {
	id   string
	name string
	buf  strings.Builder
}

type claudeActiveTurn struct {
	conn  *claudeConn
	bound *claudeBoundSession
	sink  engine.EventSink
	ctx   context.Context

	started      bool
	sawTextDelta bool
	toolNames    map[string]string
	toolBufs     map[int]*streamToolState

	once    sync.Once
	done    chan struct{}
	waitErr error
}

func (t *claudeActiveTurn) finish(err error) {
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

func (t *claudeActiveTurn) ensureStarted(sessionID, model string) {
	if t.started {
		return
	}
	t.started = true
	if sessionID != "" {
		t.bound.mu.Lock()
		t.bound.providerSessionID = sessionID
		t.bound.mu.Unlock()
	}
	t.sink.Emit(engine.TurnStarted{
		ProviderSessionID: t.bound.ProviderSessionID(),
		Model:             model,
		PID:               t.conn.proc.PID(),
	})
}

func (t *claudeActiveTurn) handleFrame(frameType, subtype, sessionID string, raw []byte) {
	if sessionID != "" {
		t.bound.mu.Lock()
		t.bound.providerSessionID = sessionID
		t.bound.mu.Unlock()
	}

	switch frameType {
	case "system":
		switch subtype {
		case "init":
			var f struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &f)
			t.ensureStarted(sessionID, f.Model)
		case "compact_boundary":
			var f struct {
				CompactMetadata struct {
					Trigger   string `json:"trigger"`
					PreTokens int64  `json:"pre_tokens"`
				} `json:"compact_metadata"`
			}
			_ = json.Unmarshal(raw, &f)
			t.sink.Emit(engine.ContextCompacted{
				Trigger:   f.CompactMetadata.Trigger,
				PreTokens: f.CompactMetadata.PreTokens,
			})
		case "task_started":
			var f struct {
				TaskID       string `json:"task_id"`
				Description  string `json:"description"`
				IsBackground bool   `json:"is_background"`
			}
			_ = json.Unmarshal(raw, &f)
			if f.TaskID != "" {
				t.sink.Emit(engine.SubagentEvent{
					SubagentID: f.TaskID,
					Action:     "started",
					Summary:    f.Description,
				})
			}
			if f.IsBackground {
				n := int(t.conn.bgWork.Add(1))
				t.sink.Emit(engine.BackgroundWorkChanged{ActiveCount: n, Description: f.Description})
			}
		case "task_notification":
			var f struct {
				TaskID  string `json:"task_id"`
				Status  string `json:"status"`
				Summary string `json:"summary"`
			}
			_ = json.Unmarshal(raw, &f)
			if f.TaskID != "" {
				t.sink.Emit(engine.SubagentEvent{
					SubagentID: f.TaskID,
					Action:     "finished",
					Status:     f.Status,
					Summary:    f.Summary,
				})
			}
			if cur := t.conn.bgWork.Load(); cur > 0 {
				n := int(t.conn.bgWork.Add(-1))
				t.sink.Emit(engine.BackgroundWorkChanged{ActiveCount: n, Description: f.Summary})
			}
		}

	case "stream_event":
		t.ensureStarted(sessionID, "")
		var se struct {
			Event struct {
				Type         string `json:"type"`
				Index        int    `json:"index"`
				ContentBlock struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					PartialJSON string `json:"partial_json"`
				} `json:"delta"`
			} `json:"event"`
		}
		if err := json.Unmarshal(raw, &se); err != nil {
			return
		}
		switch se.Event.Type {
		case "content_block_start":
			if se.Event.ContentBlock.Type == "tool_use" {
				t.toolBufs[se.Event.Index] = &streamToolState{
					id:   se.Event.ContentBlock.ID,
					name: se.Event.ContentBlock.Name,
				}
				t.toolNames[se.Event.ContentBlock.ID] = se.Event.ContentBlock.Name
				t.sink.Emit(engine.ToolCallStarted{
					CallID: se.Event.ContentBlock.ID,
					Name:   se.Event.ContentBlock.Name,
					Source: engine.ToolSourceCLI,
				})
			}
		case "content_block_delta":
			switch se.Event.Delta.Type {
			case "text_delta":
				if se.Event.Delta.Text != "" {
					t.sawTextDelta = true
					t.sink.Emit(engine.TextDelta{Delta: se.Event.Delta.Text})
				}
			case "thinking_delta":
				if se.Event.Delta.Thinking != "" {
					t.sink.Emit(engine.ReasoningDelta{Delta: se.Event.Delta.Thinking})
				}
			case "input_json_delta":
				if st := t.toolBufs[se.Event.Index]; st != nil {
					st.buf.WriteString(se.Event.Delta.PartialJSON)
					t.sink.Emit(engine.ToolCallUpdated{
						CallID:     st.id,
						InputDelta: se.Event.Delta.PartialJSON,
					})
				}
			}
		case "content_block_stop":
			delete(t.toolBufs, se.Event.Index)
		}

	case "assistant":
		t.ensureStarted(sessionID, "")
		var a struct {
			Message struct {
				Model   string `json:"model"`
				Content []struct {
					Type  string          `json:"type"`
					Text  string          `json:"text"`
					ID    string          `json:"id"`
					Name  string          `json:"name"`
					Input json.RawMessage `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return
		}
		for _, block := range a.Message.Content {
			switch block.Type {
			case "text":
				if !t.sawTextDelta && block.Text != "" {
					t.sink.Emit(engine.TextDelta{Delta: block.Text})
				}
			case "tool_use":
				if _, seen := t.toolNames[block.ID]; !seen {
					t.toolNames[block.ID] = block.Name
					t.sink.Emit(engine.ToolCallStarted{
						CallID: block.ID,
						Name:   block.Name,
						Source: engine.ToolSourceCLI,
						Input:  block.Input,
					})
				}
			}
		}

	case "user":
		// Tool results come back as user frames with tool_result blocks.
		var u struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &u); err != nil {
			return
		}
		var blocks []struct {
			Type      string          `json:"type"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
			IsError   bool            `json:"is_error"`
		}
		if json.Unmarshal(u.Message.Content, &blocks) == nil {
			for _, b := range blocks {
				if b.Type == "tool_result" && b.ToolUseID != "" {
					status := "completed"
					errStr := ""
					if b.IsError {
						status = "failed"
						errStr = strings.Trim(string(b.Content), `"`)
					}
					t.sink.Emit(engine.ToolCallFinished{
						CallID: b.ToolUseID,
						Name:   t.toolNames[b.ToolUseID],
						Source: engine.ToolSourceCLI,
						Status: status,
						Output: b.Content,
						Error:  errStr,
					})
				}
			}
		}

	case "result":
		t.ensureStarted(sessionID, "")
		var res struct {
			Subtype          string          `json:"subtype"`
			IsError          bool            `json:"is_error"`
			APIErrorStatus   *int            `json:"api_error_status"`
			TerminalReason   string          `json:"terminal_reason"`
			Result           string          `json:"result"`
			StructuredOutput json.RawMessage `json:"structured_output"`
			TotalCostUSD     float64         `json:"total_cost_usd"`
			Usage            struct {
				InputTokens              int64 `json:"input_tokens"`
				OutputTokens             int64 `json:"output_tokens"`
				CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
				OutputTokensDetails      struct {
					ThinkingTokens int64 `json:"thinking_tokens"`
				} `json:"output_tokens_details"`
			} `json:"usage"`
		}
		_ = json.Unmarshal(raw, &res)

		if res.Usage.InputTokens > 0 || res.Usage.OutputTokens > 0 || res.TotalCostUSD > 0 {
			t.sink.Emit(engine.UsageUpdated{
				Usage: engine.Usage{
					InputTokens:     res.Usage.InputTokens,
					OutputTokens:    res.Usage.OutputTokens,
					CachedTokens:    res.Usage.CacheReadInputTokens + res.Usage.CacheCreationInputTokens,
					ReasoningTokens: res.Usage.OutputTokensDetails.ThinkingTokens,
					CostUSD:         res.TotalCostUSD,
				},
			})
		}

		if len(res.StructuredOutput) > 0 || (res.Result != "" && !res.IsError) {
			t.sink.Emit(engine.MessageCompleted{
				Text:             res.Result,
				StructuredOutput: res.StructuredOutput,
			})
		}

		// Critical Claude Code 2.1.303+ pitfall: API 401/429 can set
		// subtype=="success" while is_error==true and api_error_status!=nil!
		isFailure := res.IsError || (res.APIErrorStatus != nil && *res.APIErrorStatus >= 400) || strings.HasPrefix(res.Subtype, "error")
		if isFailure {
			fail := classifyClaudeFailure(res.APIErrorStatus, res.Subtype, res.Result, t.conn.proc.RedactedStderr())
			if fail.Disposition == engine.DispositionBroken {
				t.conn.retired.Store(true)
			}
			t.emitTerminal(engine.TurnTerminal{
				Status:            engine.TurnStatusFailed,
				Disposition:       fail.Disposition,
				ProviderSessionID: t.bound.ProviderSessionID(),
				Failure:           fail,
			})
			t.finish(nil)
			return
		}

		status := engine.TurnStatusCompleted
		if res.TerminalReason == "interrupted" || res.Subtype == "interrupted" {
			status = engine.TurnStatusInterrupted
		}
		t.emitTerminal(engine.TurnTerminal{
			Status:            status,
			Disposition:       engine.DispositionReusable,
			ProviderSessionID: t.bound.ProviderSessionID(),
		})
		t.finish(nil)
	}
}

func (t *claudeActiveTurn) emitTerminal(term engine.TurnTerminal) {
	if term.Disposition == engine.DispositionReusable && term.ProviderSessionID != "" {
		checkpoint, err := captureSession(t.conn.profileDir, term.ProviderSessionID)
		if err != nil {
			t.conn.retired.Store(true)
			term.Status = engine.TurnStatusFailed
			term.Disposition = engine.DispositionBroken
			term.Failure = &engine.Failure{
				Kind:        engine.FailureInternal,
				Disposition: engine.DispositionBroken,
				Message:     "failed to capture Claude session state: " + err.Error(),
			}
		} else {
			term.Checkpoint = checkpoint
		}
	}
	t.sink.Emit(term)
}

func classifyClaudeFailure(apiStatus *int, subtype, msg, stderr string) *engine.Failure {
	code := subtype
	statusCode := 0
	if apiStatus != nil {
		statusCode = *apiStatus
		code = fmt.Sprintf("%d", statusCode)
	}
	lower := strings.ToLower(msg + " " + stderr)

	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden || strings.Contains(lower, "unauthorized") || strings.Contains(lower, "authentication"):
		return &engine.Failure{
			Kind:        engine.FailureAuth,
			Retryable:   false,
			Disposition: engine.DispositionBroken,
			Code:        code,
			Message:     firstNonEmpty(msg, "Claude authentication failed"),
			Detail:      stderr,
		}
	case statusCode == http.StatusTooManyRequests || strings.Contains(lower, "rate_limit") || strings.Contains(lower, "rate limit"):
		return &engine.Failure{
			Kind:        engine.FailureRateLimit,
			Retryable:   true,
			Disposition: engine.DispositionReusable,
			Code:        code,
			Message:     firstNonEmpty(msg, "Claude rate limit exceeded"),
			Detail:      stderr,
		}
	case strings.Contains(lower, "usage limit") || strings.Contains(lower, "quota"):
		return &engine.Failure{
			Kind:        engine.FailureUsageLimit,
			Retryable:   false,
			Disposition: engine.DispositionReusable,
			Code:        code,
			Message:     firstNonEmpty(msg, "Claude usage limit reached"),
			Detail:      stderr,
		}
	default:
		return &engine.Failure{
			Kind:        engine.FailureInternal,
			Retryable:   statusCode >= 500,
			Disposition: engine.DispositionBroken,
			Code:        code,
			Message:     firstNonEmpty(msg, "Claude turn failed"),
			Detail:      stderr,
		}
	}
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func (t *claudeActiveTurn) Wait(ctx context.Context) error {
	select {
	case <-t.done:
		return t.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *claudeActiveTurn) Cancel(ctx context.Context, mode engine.CancelMode) error {
	if mode == engine.CancelSoft {
		_, err := t.conn.sendControlRequest(ctx, map[string]any{
			"subtype": "interrupt",
		})
		return err
	}
	t.conn.retired.Store(true)
	return nil
}

func (t *claudeActiveTurn) Steer(_ context.Context, in engine.Input, priority engine.SteerPriority) error {
	if priority == "" {
		priority = engine.SteerNext
	}
	return t.conn.writeJSON(map[string]any{
		"type":     "user",
		"uuid":     uuid.NewString(),
		"priority": string(priority),
		"message": map[string]any{
			"role":    "user",
			"content": in.PlainText(),
		},
	})
}

func (c *claudeConn) inspectModels(_ context.Context) ([]engine.ModelInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var models []engine.ModelInfo
	seen := map[string]bool{}
	for _, m := range c.models {
		if m.ID != "" && !seen[m.ID] {
			models = append(models, m)
			seen[m.ID] = true
		}
	}
	return models, nil
}
