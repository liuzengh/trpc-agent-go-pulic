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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/profile"
)

// FakeDriverConfig customizes FakeDriver capabilities and startup scenarios
// for conformance and unit testing.
type FakeDriverConfig struct {
	DriverID        string
	Version         string
	Capabilities    *engine.Capabilities
	StartupScenario string
}

// FakeDriver implements engine.Driver and engine.Inspector backed by a real
// Test-Binary Re-Exec OS subprocess (`os.Executable()` + `CLIAGENT_FAKE_CLI=scripted`).
type FakeDriver struct {
	cfg FakeDriverConfig
}

// NewFakeDriver creates a FakeDriver with full default capabilities unless overridden.
func NewFakeDriver(cfg FakeDriverConfig) *FakeDriver {
	if cfg.DriverID == "" {
		cfg.DriverID = "fake"
	}
	if cfg.Version == "" {
		cfg.Version = "1.0.0"
	}
	return &FakeDriver{cfg: cfg}
}

func defaultFakeCapabilities() engine.Capabilities {
	return engine.Capabilities{
		Session: engine.SessionCapabilities{
			Persistent: true,
			Resume:     true,
			Fork:       true,
		},
		Turn: engine.TurnCapabilities{
			Steer:        true,
			PriorityNow:  true,
			SoftCancel:   true,
			PerTurnModel: true,
			OutputSchema: true,
		},
		Approval: engine.ApprovalCapabilities{
			Permission:  true,
			PlanReview:  true,
			Question:    true,
			LiveOnly:    true,
			Enforcement: engine.EnforcementNative,
		},
		Context: engine.ContextCapabilities{
			SystemPrompt:      true,
			HotSwitchModel:    true,
			HotSwitchPermMode: true,
			Compact:           true,
		},
		Tools: engine.ToolCapabilities{
			HostTools: true,
			Skills:    true,
		},
		Planning: engine.PlanningCapabilities{
			Todo:       true,
			Subagents:  true,
			Background: true,
		},
		Inspect: engine.InspectCapabilities{
			Models: true,
			Quota:  false,
		},
	}
}

func (d *FakeDriver) Descriptor() engine.DriverDescriptor {
	caps := defaultFakeCapabilities()
	if d.cfg.Capabilities != nil {
		caps = *d.cfg.Capabilities
	}
	return engine.DriverDescriptor{
		ID:           d.cfg.DriverID,
		DisplayName:  "Fake Conformance Driver",
		Protocol:     "fake",
		Binary:       "self-reexec",
		Capabilities: caps,
	}
}

func (d *FakeDriver) Layout() engine.EnvLayout {
	return fakeLayout{}
}

type fakeLayout struct{}

func (fakeLayout) ConfigEnvKey() string { return EnvFakeProfileDir }

func (fakeLayout) Materialize(_ context.Context, profileDir string, req engine.MaterializeRequest) (*engine.MaterializedProfile, error) {
	cfg := map[string]any{
		"model":                req.Overlay.Model,
		"system_prompt":        req.Overlay.SystemPrompt,
		"append_system_prompt": req.Overlay.AppendSystemPrompt,
		"policy_mode":          req.Policy.Mode,
		"sandbox":              req.Sandbox,
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	if err := profile.WriteFileAtomic(profileDir, "config.json", cfgBytes, 0o600); err != nil {
		return nil, err
	}
	mcpBytes, err := json.Marshal(map[string]any{"servers": req.MCPServers})
	if err != nil {
		return nil, err
	}
	if err := profile.WriteFileAtomic(profileDir, "mcp.json", mcpBytes, 0o600); err != nil {
		return nil, err
	}
	hash, err := profile.HashDir(profileDir)
	if err != nil {
		return nil, err
	}
	return &engine.MaterializedProfile{
		RootDir:      profileDir,
		ConfigEnvKey: EnvFakeProfileDir,
		ConfigHash:   hash,
	}, nil
}

func (d *FakeDriver) PlanLaunch(_ context.Context, req engine.LaunchRequest) (*engine.LaunchPlan, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("fake driver executable: %w", err)
	}
	explicitEnv := map[string]string{
		EnvFakeCLI: "scripted",
	}
	if d.cfg.StartupScenario != "" {
		explicitEnv[EnvFakeScenario] = d.cfg.StartupScenario
	}
	if req.Spec.Auth.APIKey != "" {
		explicitEnv["FAKE_API_KEY"] = req.Spec.Auth.APIKey
	}
	if req.Spec.Auth.Token != "" {
		explicitEnv["FAKE_AUTH_TOKEN"] = req.Spec.Auth.Token
	}
	for k, v := range req.Spec.Auth.ExtraEnv {
		explicitEnv[k] = v
	}

	profileDir := ""
	configHash := ""
	if req.Profile != nil {
		profileDir = req.Profile.RootDir
		configHash = req.Profile.ConfigHash
	}

	env := profile.BuildWhitelistedEnv(profile.EnvOptions{
		ProfileEnvKey: EnvFakeProfileDir,
		ProfileDir:    profileDir,
		ExplicitEnv:   explicitEnv,
		OverlayEnv:    req.Spec.Overlay.EnvVars,
	})

	// CompatFingerprint depends on immutable conversation boundaries (driver + workdir + baseURL).
	compatFP := profile.HashStrings(d.Descriptor().ID, req.Spec.WorkDir, req.Spec.Auth.BaseURL)
	// BootFingerprint depends on CompatFingerprint + materialized profile ConfigHash + overlay env.
	bootFP := profile.HashStrings(compatFP, configHash, req.Spec.Overlay.Model, req.Spec.Overlay.SystemPrompt)

	return &engine.LaunchPlan{
		Command: engine.CommandSpec{
			Binary:  exe,
			Args:    []string{"-test.run=^$"},
			WorkDir: req.Spec.WorkDir,
			Env:     env,
		},
		CompatFingerprint: compatFP,
		BootFingerprint:   bootFP,
	}, nil
}

func (d *FakeDriver) Open(ctx context.Context, proc engine.ProcIO, req engine.OpenRequest) (engine.Conn, error) {
	c := &fakeConn{
		driver: d,
		proc:   proc,
		caps:   d.Descriptor().Capabilities,
		initCh: make(chan fakeOutbound, 1),
		ctrlCh: make(chan fakeOutbound, 8),
		doneCh: make(chan struct{}),
		redact: req.Redact,
	}
	go c.readLoop()

	initID := ""
	if req.Plan != nil {
		// Pass resume/fork hint on BindSession instead.
	}
	if err := c.writeJSON(fakeInbound{Type: "init", SessionID: initID}); err != nil {
		return nil, err
	}

	select {
	case msg := <-c.initCh:
		c.providerSessionID = msg.ProviderSessionID
		return c, nil
	case <-ctx.Done():
		c.retired.Store(true)
		return nil, ctx.Err()
	case <-c.doneCh:
		c.retired.Store(true)
		return nil, fmt.Errorf("fake cli exited before init_ok: %s", proc.RedactedStderr())
	}
}

func (d *FakeDriver) Inspect(_ context.Context, req engine.InspectRequest) (*engine.InspectReport, error) {
	sandbox := req.Sandbox
	if sandbox == "" {
		sandbox = engine.SandboxNone
	}
	ready := true
	return &engine.InspectReport{
		DriverID:     d.Descriptor().ID,
		Protocol:     d.Descriptor().Protocol,
		BinaryPath:   "self-reexec",
		Installed:    true,
		Version:      d.cfg.Version,
		CompatStatus: engine.CompatSupported,
		CompatNote:   "fake driver always supported",
		Capabilities: d.Descriptor().Capabilities,
		Sandbox:      engine.SandboxCheck{Mode: sandbox, Supported: true},
		AuthReady:    &ready,
		Models:       []engine.ModelInfo{{ID: "fake-model-v1", DisplayName: "Fake v1", Default: true}},
	}, nil
}

type fakeConn struct {
	driver            *FakeDriver
	proc              engine.ProcIO
	caps              engine.Capabilities
	providerSessionID string
	redact            func(string) string

	writeMu sync.Mutex
	mu      sync.Mutex
	active  *fakeActiveTurn

	retired atomic.Bool
	bgWork  atomic.Int32
	initCh  chan fakeOutbound
	ctrlCh  chan fakeOutbound
	doneCh  chan struct{}
}

func (c *fakeConn) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.proc.Stdin().Write(append(b, '\n'))
	return err
}

func (c *fakeConn) readLoop() {
	defer func() {
		c.retired.Store(true)
		c.mu.Lock()
		active := c.active
		c.mu.Unlock()
		if active != nil {
			active.finish(errors.New("fake cli process exited unexpectedly"))
		}
		close(c.doneCh)
	}()

	sc := bufio.NewScanner(c.proc.Stdout())
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var msg fakeOutbound
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "init_ok":
			select {
			case c.initCh <- msg:
			default:
			}
		case "control_ok":
			select {
			case c.ctrlCh <- msg:
			default:
			}
		case "bg_work":
			c.bgWork.Store(int32(msg.ActiveBG))
			c.mu.Lock()
			active := c.active
			c.mu.Unlock()
			if active != nil {
				active.sink.Emit(engine.BackgroundWorkChanged{
					ActiveCount: msg.ActiveBG,
					Description: msg.Message,
				})
			}
		default:
			c.mu.Lock()
			active := c.active
			c.mu.Unlock()
			if active != nil {
				active.handleMsg(msg)
			}
		}
	}
}

func (c *fakeConn) NegotiatedCapabilities() engine.Capabilities { return c.caps }

func (c *fakeConn) Health() engine.ConnHealth {
	if c.retired.Load() {
		return engine.ConnRetired
	}
	return engine.ConnHealthy
}

func (c *fakeConn) HasBackgroundWork() bool {
	return c.bgWork.Load() > 0
}

func (c *fakeConn) BindSession(_ context.Context, req engine.BindSessionRequest) (engine.BoundSession, error) {
	provID := c.providerSessionID
	if req.Resume != nil && req.Resume.ProviderSessionID != "" {
		provID = req.Resume.ProviderSessionID
	} else if req.Fork != nil && req.Fork.ProviderSessionID != "" {
		provID = req.Fork.ProviderSessionID + "-fork"
	}
	return &fakeBoundSession{
		conn:              c,
		providerSessionID: provID,
	}, nil
}

func (c *fakeConn) Close(_ context.Context) error {
	c.retired.Store(true)
	_ = c.proc.Stdin().Close()
	return nil
}

type fakeBoundSession struct {
	conn              *fakeConn
	providerSessionID string
}

func (b *fakeBoundSession) ProviderSessionID() string { return b.providerSessionID }

func (b *fakeBoundSession) SetModel(ctx context.Context, model string) error {
	if err := b.conn.writeJSON(fakeInbound{Type: "set_model", Model: model}); err != nil {
		return err
	}
	select {
	case <-b.conn.ctrlCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *fakeBoundSession) SetPermissionMode(ctx context.Context, mode engine.PermissionMode) error {
	if err := b.conn.writeJSON(fakeInbound{Type: "set_permission", Permission: string(mode)}); err != nil {
		return err
	}
	select {
	case <-b.conn.ctrlCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *fakeBoundSession) StartTurn(ctx context.Context, req engine.StartTurnRequest, sink engine.EventSink) (engine.ActiveTurn, error) {
	at := &fakeActiveTurn{
		conn:              b.conn,
		providerSessionID: b.providerSessionID,
		sink:              sink,
		ctx:               ctx,
		done:              make(chan struct{}),
	}
	b.conn.mu.Lock()
	b.conn.active = at
	b.conn.mu.Unlock()

	if err := b.conn.writeJSON(fakeInbound{
		Type:   "turn",
		Prompt: req.Input.PlainText(),
		Model:  req.Model,
	}); err != nil {
		b.conn.mu.Lock()
		b.conn.active = nil
		b.conn.mu.Unlock()
		return nil, err
	}
	return at, nil
}

func (b *fakeBoundSession) Close(_ context.Context) error { return nil }

type fakeActiveTurn struct {
	conn              *fakeConn
	providerSessionID string
	sink              engine.EventSink
	ctx               context.Context

	once    sync.Once
	done    chan struct{}
	waitErr error
}

func (t *fakeActiveTurn) finish(err error) {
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

func (t *fakeActiveTurn) handleMsg(msg fakeOutbound) {
	switch msg.Type {
	case "turn_started":
		t.sink.Emit(engine.TurnStarted{
			ProviderSessionID: t.providerSessionID,
			Model:             msg.Message,
			PID:               msg.PID,
		})
	case "reasoning_delta":
		t.sink.Emit(engine.ReasoningDelta{Delta: msg.Delta})
	case "text_delta":
		t.sink.Emit(engine.TextDelta{Delta: msg.Delta})
	case "tool_started":
		t.sink.Emit(engine.ToolCallStarted{CallID: msg.CallID, Name: msg.ToolName, Input: msg.Input})
	case "subagent_started":
		t.sink.Emit(engine.SubagentEvent{SubagentID: msg.SubagentID, Name: msg.Message, Action: "started"})
	case "grandchild_spawned":
		raw, _ := json.Marshal(map[string]int{"grandchild_pid": msg.GrandchildPID})
		t.sink.Emit(engine.ExtensionEvent{Namespace: "fake", Name: "grandchild_spawned", Payload: raw})
	case "decision_requested":
		req := engine.DecisionRequest{
			RequestID: msg.RequestID,
			Kind:      engine.DecisionKind(msg.Kind),
			ToolName:  msg.ToolName,
			Title:     msg.Title,
		}
		go func() {
			resp, err := t.sink.RequestDecision(t.ctx, req)
			if err != nil {
				return
			}
			_ = t.conn.writeJSON(fakeInbound{
				Type:      "decision_response",
				RequestID: req.RequestID,
				Outcome:   string(resp.Outcome),
				Message:   resp.Message,
			})
		}()
	case "turn_terminal":
		term := engine.TurnTerminal{
			Status:            engine.TurnStatus(msg.Status),
			Disposition:       engine.Disposition(msg.Disposition),
			ProviderSessionID: t.providerSessionID,
		}
		if msg.FailureKind != "" {
			var resetPtr *time.Time
			if msg.ResetAt != "" {
				if parsed, err := time.Parse(time.RFC3339, msg.ResetAt); err == nil {
					resetPtr = &parsed
				}
			}
			term.Failure = &engine.Failure{
				Kind:        engine.FailureKind(msg.FailureKind),
				Retryable:   msg.FailureKind == string(engine.FailureRateLimit),
				Disposition: term.Disposition,
				ResetAt:     resetPtr,
				Code:        msg.Code,
				Message:     msg.Message,
				Detail:      t.conn.proc.RedactedStderr(),
			}
		}
		t.sink.Emit(term)
		t.finish(nil)
	}
}

func (t *fakeActiveTurn) Wait(ctx context.Context) error {
	select {
	case <-t.done:
		return t.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *fakeActiveTurn) Cancel(_ context.Context, mode engine.CancelMode) error {
	if mode == engine.CancelSoft {
		return t.conn.writeJSON(fakeInbound{Type: "interrupt"})
	}
	t.conn.retired.Store(true)
	return nil
}

func (t *fakeActiveTurn) Steer(_ context.Context, in engine.Input, priority engine.SteerPriority) error {
	return t.conn.writeJSON(fakeInbound{
		Type:     "steer",
		Prompt:   in.PlainText(),
		Priority: string(priority),
	})
}
