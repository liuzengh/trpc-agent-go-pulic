//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package studio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/profile"
)

const (
	DemoDriverID   = "demo-studio"
	envDemoCLIMode = "CLIAGENT_STUDIO_DEMO_CLI"
	envDemoProfDir = "CLIAGENT_STUDIO_DEMO_PROFILE_DIR"
)

// MaybeRunDemoCLI checks if the current Studio binary was re-executed as a real
// local OS child process for the built-in interactive `demo-studio` driver.
// Call this at the top of main() and TestMain().
func MaybeRunDemoCLI() {
	if os.Getenv(envDemoCLIMode) != "1" {
		return
	}
	os.Exit(runDemoCLISubprocess())
}

type demoIn struct {
	Type       string `json:"type"`
	Prompt     string `json:"prompt,omitempty"`
	Model      string `json:"model,omitempty"`
	Permission string `json:"permission,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Message    string `json:"message,omitempty"`
	Priority   string `json:"priority,omitempty"`
}

type demoOut struct {
	Type              string            `json:"type"`
	ProviderSessionID string            `json:"provider_session_id,omitempty"`
	PID               int               `json:"pid,omitempty"`
	Model             string            `json:"model,omitempty"`
	Delta             string            `json:"delta,omitempty"`
	CallID            string            `json:"call_id,omitempty"`
	ToolName          string            `json:"tool_name,omitempty"`
	Input             json.RawMessage   `json:"input,omitempty"`
	Output            json.RawMessage   `json:"output,omitempty"`
	Status            string            `json:"status,omitempty"`
	RequestID         string            `json:"request_id,omitempty"`
	Kind              string            `json:"kind,omitempty"`
	Title             string            `json:"title,omitempty"`
	Description       string            `json:"description,omitempty"`
	SubagentID        string            `json:"subagent_id,omitempty"`
	Disposition       string            `json:"disposition,omitempty"`
	FailureKind       string            `json:"failure_kind,omitempty"`
	Message           string            `json:"message,omitempty"`
	InputTokens       int64             `json:"input_tokens,omitempty"`
	OutputTokens      int64             `json:"output_tokens,omitempty"`
	CostUSD           float64           `json:"cost_usd,omitempty"`
	Plan              []engine.PlanItem `json:"plan,omitempty"`
}

func runDemoCLISubprocess() int {
	var writeMu sync.Mutex
	emit := func(m demoOut) {
		b, _ := json.Marshal(m)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	provID := fmt.Sprintf("demo-sess-%d", os.Getpid())
	model := "studio-sim-v1"
	permMode := "supervised"

	var (
		mu          sync.Mutex
		decisionChs = make(map[string]chan demoIn)
		steerCh     = make(chan demoIn, 8)
		softCancel  = make(chan struct{}, 4)
		wg          sync.WaitGroup
	)

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var in demoIn
		if err := json.Unmarshal(sc.Bytes(), &in); err != nil {
			continue
		}
		switch in.Type {
		case "init":
			if in.Model != "" {
				model = in.Model
			}
			if in.Permission != "" {
				permMode = in.Permission
			}
			emit(demoOut{Type: "init_ok", ProviderSessionID: provID, PID: os.Getpid(), Model: model})
		case "set_model":
			model = in.Model
			emit(demoOut{Type: "ctrl_ok", Model: model})
		case "set_permission":
			permMode = in.Permission
			emit(demoOut{Type: "ctrl_ok"})
		case "decision_response":
			mu.Lock()
			ch := decisionChs[in.RequestID]
			delete(decisionChs, in.RequestID)
			mu.Unlock()
			if ch != nil {
				ch <- in
			}
		case "steer":
			select {
			case steerCh <- in:
			default:
			}
		case "interrupt":
			select {
			case softCancel <- struct{}{}:
			default:
			}
		case "turn":
			wg.Add(1)
			go func(prompt, curModel, curPerm string) {
				defer wg.Done()
				runDemoScenario(prompt, provID, curModel, curPerm, emit, &mu, decisionChs, steerCh, softCancel)
			}(in.Prompt, model, permMode)
		}
	}
	wg.Wait()
	return 0
}

func runDemoScenario(
	prompt, provID, model, permMode string,
	emit func(demoOut),
	mu *sync.Mutex,
	decisionChs map[string]chan demoIn,
	steerCh <-chan demoIn,
	softCancel <-chan struct{},
) {
	pid := os.Getpid()
	emit(demoOut{Type: "turn_started", ProviderSessionID: provID, PID: pid, Model: model})

	lower := strings.ToLower(prompt)
	emit(demoOut{Type: "reasoning_delta", Delta: fmt.Sprintf("Inspecting workspace in PID %d (model=%s, permission=%s)...", pid, model, permMode)})

	switch {
	case strings.Contains(lower, "crash"):
		emit(demoOut{Type: "tool_started", CallID: "demo-tc-crash", ToolName: "apply_patch", Input: json.RawMessage(`{"file":"main.go"}`)})
		emit(demoOut{Type: "subagent_started", SubagentID: "sub-1", Message: "code-verifier"})
		emit(demoOut{Type: "text_delta", Delta: "Simulating unexpected CLI process crash mid-tool to demonstrate Reducer auto-closure..."})
		fmt.Fprintln(os.Stderr, "simulated fatal crash (secret=sk-demo-secret-never-leak-123456)")
		os.Exit(1)

	case strings.Contains(lower, "approval") || strings.Contains(lower, "hitl"):
		emit(demoOut{Type: "plan", Plan: []engine.PlanItem{
			{ID: "1", Content: "Request human approval before executing shell command", Status: "in_progress"},
			{ID: "2", Content: "Record outcome via Loopback MCP HostTool", Status: "pending"},
		}})
		reqID := fmt.Sprintf("demo-req-%d", time.Now().UnixNano())
		ch := make(chan demoIn, 1)
		mu.Lock()
		decisionChs[reqID] = ch
		mu.Unlock()
		defer func() {
			mu.Lock()
			delete(decisionChs, reqID)
			mu.Unlock()
		}()

		emit(demoOut{
			Type:        "decision_requested",
			RequestID:   reqID,
			Kind:        "permission",
			ToolName:    "Bash",
			Title:       "Approve command: git status && echo 'verified by HITL' >> STUDIO_DEMO.md",
			Description: "ActiveTimeout is paused while awaiting your decision.",
			Input:       json.RawMessage(`{"command":"git status && echo 'verified by HITL' >> STUDIO_DEMO.md"}`),
		})
		var resp demoIn
		select {
		case resp = <-ch:
		case st := <-steerCh:
			emit(demoOut{Type: "text_delta", Delta: fmt.Sprintf("**[Steered (%s)]** Skipping the pending command: %s", st.Priority, st.Prompt)})
			emit(demoOut{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: provID})
			return
		case <-softCancel:
			emit(demoOut{Type: "text_delta", Delta: "Soft stop acknowledged while awaiting approval; the pending command was not executed."})
			emit(demoOut{Type: "turn_terminal", Status: "interrupted", Disposition: "reusable", ProviderSessionID: provID})
			return
		}
		if resp.Outcome == "allow" {
			wd, _ := os.Getwd()
			_ = os.WriteFile(filepath.Join(wd, "STUDIO_DEMO.md"), []byte("# CLI Agent Studio Demo\n\nApproved by human via inline HITL card!\n"), 0o644)
			_, _ = callDemoMCP("studio_update_checklist", map[string]any{"label": "HITL command approved & executed", "done": true})
			emit(demoOut{Type: "plan", Plan: []engine.PlanItem{
				{ID: "1", Content: "Request human approval before executing shell command", Status: "completed"},
				{ID: "2", Content: "Record outcome via Loopback MCP HostTool", Status: "completed"},
			}})
			emit(demoOut{Type: "text_delta", Delta: fmt.Sprintf("Decision **ALLOW** received (%s).\n\nCreated `STUDIO_DEMO.md` in the workspace — open the **Git Diff** tab on the right to inspect the live diff!", resp.Message)})
		} else {
			emit(demoOut{Type: "text_delta", Delta: fmt.Sprintf("Decision **DENY** received (%s). No files were modified.", resp.Message)})
		}
		emit(demoOut{Type: "usage", InputTokens: 240, OutputTokens: 86, CostUSD: 0.0012})
		emit(demoOut{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: provID})

	case strings.Contains(lower, "steer") || strings.Contains(lower, "long"):
		emit(demoOut{Type: "text_delta", Delta: "Running a multi-step analysis... Send a **Steer** message or click **Soft Interrupt** below!\n\n"})
		for step := 1; step <= 8; step++ {
			select {
			case st := <-steerCh:
				emit(demoOut{Type: "text_delta", Delta: fmt.Sprintf("\n\n**[Steered (%s)]** Pivoting immediately to: _%s_\n", st.Priority, st.Prompt)})
				emit(demoOut{Type: "usage", InputTokens: 180, OutputTokens: 95, CostUSD: 0.0009})
				emit(demoOut{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: provID})
				return
			case <-softCancel:
				emit(demoOut{Type: "text_delta", Delta: "\n\n_Soft interrupt acknowledged cleanly — resident process remains **reusable** with a valid Checkpoint._"})
				emit(demoOut{Type: "turn_terminal", Status: "interrupted", Disposition: "reusable", ProviderSessionID: provID})
				return
			case <-time.After(600 * time.Millisecond):
				emit(demoOut{Type: "text_delta", Delta: fmt.Sprintf("- Step %d/8 complete...\n", step)})
			}
		}
		emit(demoOut{Type: "usage", InputTokens: 210, OutputTokens: 110, CostUSD: 0.0011})
		emit(demoOut{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: provID})

	default:
		// Exercise real Loopback MCP HostTools + real workspace file edit so Git Diff lights up!
		emit(demoOut{Type: "plan", Plan: []engine.PlanItem{
			{ID: "1", Content: "Query workspace info via Loopback MCP", Status: "in_progress"},
			{ID: "2", Content: "Save engineering note via HostTool", Status: "pending"},
			{ID: "3", Content: "Apply workspace edit for Git Diff preview", Status: "pending"},
		}})
		wsResp, _ := callDemoMCP("studio_workspace_summary", map[string]any{})
		_, _ = callDemoMCP("studio_save_note", map[string]any{
			"title":   "Turn Summary (PID " + fmt.Sprint(pid) + ")",
			"content": fmt.Sprintf("Processed prompt %q using model `%s`.\nWorkspace MCP response: %s", prompt, model, wsResp),
		})
		_, _ = callDemoMCP("studio_update_checklist", map[string]any{
			"label": "Verify Loopback MCP HostTool callback",
			"done":  true,
		})

		if strings.Contains(lower, "file") || strings.Contains(lower, "edit") || strings.Contains(lower, "diff") || strings.Contains(lower, "code") {
			wd, _ := os.Getwd()
			target := filepath.Join(wd, "hello_studio.go")
			code := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"Hello from CLI Agent Studio!\")\n}\n"
			_ = os.WriteFile(target, []byte(code), 0o644)
		}

		emit(demoOut{Type: "plan", Plan: []engine.PlanItem{
			{ID: "1", Content: "Query workspace info via Loopback MCP", Status: "completed"},
			{ID: "2", Content: "Save engineering note via HostTool", Status: "completed"},
			{ID: "3", Content: "Apply workspace edit for Git Diff preview", Status: "completed"},
		}})
		emit(demoOut{Type: "text_delta", Delta: fmt.Sprintf("Executed in resident child process **PID %d** (`model=%s`, `permission=%s`).\n\n", pid, model, permMode)})
		emit(demoOut{Type: "text_delta", Delta: fmt.Sprintf("Prompt: `%s`\n\n", prompt)})
		emit(demoOut{Type: "text_delta", Delta: "- Invoked `studio_workspace_summary`, `studio_save_note`, and `studio_update_checklist` over **Loopback MCP (`127.0.0.1`)**.\n- Send another message to verify **same-PID persistent process reuse**, or try `Trigger HITL Approval` / `Long Task` / `Crash`!"})
		emit(demoOut{Type: "usage", InputTokens: 320, OutputTokens: 128, CostUSD: 0.0015})
		emit(demoOut{Type: "turn_terminal", Status: "completed", Disposition: "reusable", ProviderSessionID: provID})
	}
}

func callDemoMCP(toolName string, args map[string]any) (string, error) {
	profDir := os.Getenv(envDemoProfDir)
	raw, err := os.ReadFile(filepath.Join(profDir, "mcp.json"))
	if err != nil {
		return "", err
	}
	var cfg struct {
		Servers []struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil || len(cfg.Servers) == 0 {
		return "", errors.New("no mcp server configured")
	}
	srv := cfg.Servers[0]
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": toolName, "arguments": args},
	})
	req, err := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range srv.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return string(out), nil
}

// DemoDriver is a real OS-subprocess driver bundled into CLI Agent Studio so
// users can interactively verify every engine capability with zero API tokens.
type DemoDriver struct{}

func NewDemoDriver() *DemoDriver { return &DemoDriver{} }

func demoCaps() engine.Capabilities {
	return engine.Capabilities{
		Session:  engine.SessionCapabilities{Persistent: true, Resume: true, Fork: true},
		Turn:     engine.TurnCapabilities{Steer: true, PriorityNow: true, SoftCancel: true, PerTurnModel: true, OutputSchema: true},
		Approval: engine.ApprovalCapabilities{Permission: true, PlanReview: true, Question: true, LiveOnly: true, Enforcement: engine.EnforcementNative},
		Context:  engine.ContextCapabilities{SystemPrompt: true, HotSwitchModel: true, HotSwitchPermMode: true, Compact: true},
		Tools:    engine.ToolCapabilities{HostTools: true, Skills: true},
		Planning: engine.PlanningCapabilities{Todo: true, Subagents: true, Background: true},
		Inspect:  engine.InspectCapabilities{Models: true},
	}
}

func (d *DemoDriver) Descriptor() engine.DriverDescriptor {
	return engine.DriverDescriptor{
		ID:           DemoDriverID,
		DisplayName:  "Studio Interactive Demo (Local Subprocess)",
		Protocol:     "demo-ndjson",
		Binary:       "self-reexec",
		Capabilities: demoCaps(),
	}
}

func (d *DemoDriver) Layout() engine.EnvLayout { return demoLayout{} }

type demoLayout struct{}

func (demoLayout) ConfigEnvKey() string { return envDemoProfDir }

func (demoLayout) Materialize(_ context.Context, profileDir string, req engine.MaterializeRequest) (*engine.MaterializedProfile, error) {
	cfgRaw, _ := json.Marshal(map[string]any{
		"model": req.Overlay.Model,
		"sys":   req.Overlay.SystemPrompt,
		"mode":  req.Policy.Mode,
	})
	_ = profile.WriteFileAtomic(profileDir, "config.json", cfgRaw, 0o600)
	mcpRaw, _ := json.Marshal(map[string]any{"servers": req.MCPServers})
	_ = profile.WriteFileAtomic(profileDir, "mcp.json", mcpRaw, 0o600)
	hash, err := profile.HashDir(profileDir)
	if err != nil {
		return nil, err
	}
	return &engine.MaterializedProfile{RootDir: profileDir, ConfigEnvKey: envDemoProfDir, ConfigHash: hash}, nil
}

func (d *DemoDriver) PlanLaunch(_ context.Context, req engine.LaunchRequest) (*engine.LaunchPlan, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	profDir, cfgHash := "", ""
	if req.Profile != nil {
		profDir = req.Profile.RootDir
		cfgHash = req.Profile.ConfigHash
	}
	env := profile.BuildWhitelistedEnv(profile.EnvOptions{
		ProfileEnvKey: envDemoProfDir,
		ProfileDir:    profDir,
		ExplicitEnv:   map[string]string{envDemoCLIMode: "1"},
		OverlayEnv:    req.Spec.Overlay.EnvVars,
	})
	compatFP := profile.HashStrings(DemoDriverID, req.Spec.WorkDir)
	bootFP := profile.HashStrings(compatFP, cfgHash, req.Spec.Overlay.SystemPrompt)
	return &engine.LaunchPlan{
		Command:           engine.CommandSpec{Binary: exe, Args: []string{"-test.run=^$"}, WorkDir: req.Spec.WorkDir, Env: env},
		CompatFingerprint: compatFP,
		BootFingerprint:   bootFP,
	}, nil
}

func (d *DemoDriver) Open(ctx context.Context, proc engine.ProcIO, req engine.OpenRequest) (engine.Conn, error) {
	c := &demoConn{
		proc:   proc,
		initCh: make(chan demoOut, 1),
		ctrlCh: make(chan demoOut, 4),
		doneCh: make(chan struct{}),
	}
	go c.readLoop()
	_ = c.writeJSON(demoIn{Type: "init", Model: req.Spec.Overlay.Model, Permission: string(req.Spec.Policy.Mode)})
	select {
	case m := <-c.initCh:
		c.providerSessionID = m.ProviderSessionID
		return c, nil
	case <-ctx.Done():
		c.retired.Store(true)
		return nil, ctx.Err()
	case <-c.doneCh:
		c.retired.Store(true)
		return nil, errors.New("demo subprocess exited before init_ok")
	}
}

func (d *DemoDriver) Inspect(_ context.Context, req engine.InspectRequest) (*engine.InspectReport, error) {
	ready := true
	return &engine.InspectReport{
		DriverID:     DemoDriverID,
		Protocol:     "demo-ndjson",
		BinaryPath:   "embedded-subprocess",
		Installed:    true,
		Version:      "1.0.0-studio",
		CompatStatus: engine.CompatSupported,
		CompatNote:   "Built-in zero-token subprocess driver exercising real PID, Loopback MCP, HITL, Steer & Recovery",
		Capabilities: demoCaps(),
		Sandbox:      engine.SandboxCheck{Mode: engine.SandboxNone, Supported: true},
		AuthReady:    &ready,
		Models: []engine.ModelInfo{
			{ID: "studio-sim-v1", DisplayName: "Studio Sim v1 (Fast)", Default: true},
			{ID: "studio-sim-pro", DisplayName: "Studio Sim Pro (Reasoning)"},
		},
	}, nil
}

type demoConn struct {
	proc              engine.ProcIO
	providerSessionID string
	writeMu           sync.Mutex
	mu                sync.Mutex
	active            *demoActiveTurn
	retired           atomic.Bool
	initCh            chan demoOut
	ctrlCh            chan demoOut
	doneCh            chan struct{}
}

func (c *demoConn) writeJSON(v any) error {
	b, _ := json.Marshal(v)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := c.proc.Stdin().Write(append(b, '\n'))
	return err
}

func (c *demoConn) readLoop() {
	defer func() {
		c.retired.Store(true)
		c.mu.Lock()
		a := c.active
		c.mu.Unlock()
		if a != nil {
			a.finish(errors.New("demo process exited unexpectedly"))
		}
		close(c.doneCh)
	}()
	sc := bufio.NewScanner(c.proc.Stdout())
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var m demoOut
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch m.Type {
		case "init_ok":
			select {
			case c.initCh <- m:
			default:
			}
		case "ctrl_ok":
			select {
			case c.ctrlCh <- m:
			default:
			}
		default:
			c.mu.Lock()
			a := c.active
			c.mu.Unlock()
			if a != nil {
				a.handle(m)
			}
		}
	}
}

func (c *demoConn) NegotiatedCapabilities() engine.Capabilities { return demoCaps() }
func (c *demoConn) Health() engine.ConnHealth {
	if c.retired.Load() {
		return engine.ConnRetired
	}
	return engine.ConnHealthy
}
func (c *demoConn) HasBackgroundWork() bool { return false }
func (c *demoConn) BindSession(_ context.Context, req engine.BindSessionRequest) (engine.BoundSession, error) {
	pid := c.providerSessionID
	if req.Resume != nil && req.Resume.ProviderSessionID != "" {
		pid = req.Resume.ProviderSessionID
	} else if req.Fork != nil && req.Fork.ProviderSessionID != "" {
		pid = req.Fork.ProviderSessionID + "-fork"
	}
	return &demoBoundSession{conn: c, provID: pid}, nil
}
func (c *demoConn) Close(_ context.Context) error {
	c.retired.Store(true)
	_ = c.proc.Stdin().Close()
	return nil
}

type demoBoundSession struct {
	conn   *demoConn
	provID string
}

func (b *demoBoundSession) ProviderSessionID() string { return b.provID }
func (b *demoBoundSession) SetModel(ctx context.Context, model string) error {
	_ = b.conn.writeJSON(demoIn{Type: "set_model", Model: model})
	select {
	case <-b.conn.ctrlCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (b *demoBoundSession) SetPermissionMode(ctx context.Context, mode engine.PermissionMode) error {
	_ = b.conn.writeJSON(demoIn{Type: "set_permission", Permission: string(mode)})
	select {
	case <-b.conn.ctrlCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (b *demoBoundSession) StartTurn(ctx context.Context, req engine.StartTurnRequest, sink engine.EventSink) (engine.ActiveTurn, error) {
	at := &demoActiveTurn{conn: b.conn, provID: b.provID, sink: sink, ctx: ctx, done: make(chan struct{})}
	b.conn.mu.Lock()
	b.conn.active = at
	b.conn.mu.Unlock()
	if err := b.conn.writeJSON(demoIn{Type: "turn", Prompt: req.Input.PlainText(), Model: req.Model}); err != nil {
		b.conn.mu.Lock()
		b.conn.active = nil
		b.conn.mu.Unlock()
		return nil, err
	}
	return at, nil
}
func (b *demoBoundSession) Close(_ context.Context) error { return nil }

type demoActiveTurn struct {
	conn   *demoConn
	provID string
	sink   engine.EventSink
	ctx    context.Context
	once   sync.Once
	done   chan struct{}
	err    error
}

func (t *demoActiveTurn) finish(err error) {
	t.once.Do(func() {
		t.err = err
		t.conn.mu.Lock()
		if t.conn.active == t {
			t.conn.active = nil
		}
		t.conn.mu.Unlock()
		close(t.done)
	})
}

func (t *demoActiveTurn) handle(m demoOut) {
	switch m.Type {
	case "turn_started":
		t.sink.Emit(engine.TurnStarted{ProviderSessionID: t.provID, PID: m.PID, Model: m.Model})
	case "reasoning_delta":
		t.sink.Emit(engine.ReasoningDelta{Delta: m.Delta})
	case "text_delta":
		t.sink.Emit(engine.TextDelta{Delta: m.Delta})
	case "tool_started":
		t.sink.Emit(engine.ToolCallStarted{CallID: m.CallID, Name: m.ToolName, Input: m.Input, Source: engine.ToolSourceCLI})
	case "subagent_started":
		t.sink.Emit(engine.SubagentEvent{SubagentID: m.SubagentID, Name: m.Message, Action: "started"})
	case "plan":
		t.sink.Emit(engine.PlanUpdated{Items: m.Plan})
	case "usage":
		t.sink.Emit(engine.UsageUpdated{Usage: engine.Usage{InputTokens: m.InputTokens, OutputTokens: m.OutputTokens, TotalTokens: m.InputTokens + m.OutputTokens, CostUSD: m.CostUSD}})
	case "decision_requested":
		go func() {
			resp, err := t.sink.RequestDecision(t.ctx, engine.DecisionRequest{
				RequestID:   m.RequestID,
				Kind:        engine.DecisionKind(m.Kind),
				ToolName:    m.ToolName,
				Title:       m.Title,
				Description: m.Description,
				Input:       m.Input,
			})
			if err != nil {
				return
			}
			_ = t.conn.writeJSON(demoIn{Type: "decision_response", RequestID: m.RequestID, Outcome: string(resp.Outcome), Message: resp.Message})
		}()
	case "turn_terminal":
		t.sink.Emit(engine.TurnTerminal{
			Status:            engine.TurnStatus(m.Status),
			Disposition:       engine.Disposition(m.Disposition),
			ProviderSessionID: t.provID,
		})
		t.finish(nil)
	}
}

func (t *demoActiveTurn) Wait(ctx context.Context) error {
	select {
	case <-t.done:
		return t.err
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (t *demoActiveTurn) Cancel(_ context.Context, mode engine.CancelMode) error {
	if mode == engine.CancelSoft {
		return t.conn.writeJSON(demoIn{Type: "interrupt"})
	}
	t.conn.retired.Store(true)
	return nil
}
func (t *demoActiveTurn) Steer(_ context.Context, in engine.Input, p engine.SteerPriority) error {
	return t.conn.writeJSON(demoIn{Type: "steer", Prompt: in.PlainText(), Priority: string(p)})
}
