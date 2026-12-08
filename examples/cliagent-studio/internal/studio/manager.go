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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/driver/acp"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/driver/claude"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/driver/codex"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

// DriverEntry describes a driver registered in CLI Agent Studio.
type DriverEntry struct {
	ID                     string              `json:"id"`
	DisplayName            string              `json:"display_name"`
	Protocol               string              `json:"protocol"`
	DefaultReasoningEffort string              `json:"default_reasoning_effort,omitempty"`
	DefaultModel           string              `json:"default_model,omitempty"`
	HasAuth                bool                `json:"has_auth"`
	Capabilities           engine.Capabilities `json:"capabilities"`
	driver                 engine.Driver
	auth                   engine.AuthSpec
}

// SSEMessage is pushed to connected Web UI clients over `/api/threads/{id}/events`.
type SSEMessage struct {
	Kind   string          `json:"kind"` // "event" | "thread_updated"
	Event  *StoredEvent    `json:"event,omitempty"`
	Thread *ThreadSnapshot `json:"thread,omitempty"`
}

// ThreadSnapshot enriches the persisted ThreadRecord with live runtime telemetry
// (active PID, fingerprints, negotiated capabilities, active turn ID).
type ThreadSnapshot struct {
	ThreadRecord
	ActivePID         int                 `json:"active_pid"`
	ActiveTurnID      string              `json:"active_turn_id,omitempty"`
	CompatFingerprint string              `json:"compat_fingerprint,omitempty"`
	BootFingerprint   string              `json:"boot_fingerprint,omitempty"`
	Capabilities      engine.Capabilities `json:"capabilities"`
	RestartCount      int                 `json:"restart_count"`
}

type liveThread struct {
	sendMu       sync.Mutex
	sess         engine.Session
	activeTurn   engine.Turn
	trpcAgent    *cliagent.Agent
	trpcRunner   runner.Runner
	restartCount int
}

// Manager is the core coordinator behind CLI Agent Studio's REST + SSE server.
type Manager struct {
	eng       *engine.Engine
	store     *Store
	dataDir   string
	drivers   map[string]*DriverEntry
	catalogMu sync.Mutex
	catalogs  map[string]cachedModelCatalog
	order     []string

	mu        sync.Mutex
	sessionMu sync.Mutex
	live      map[string]*liveThread
	subs      map[string]map[chan SSEMessage]struct{}
	sessSvc   *inmemory.SessionService
}

// Config configures the Studio Manager.
type Config struct {
	DataDir          string
	DefaultWorkspace string
	EnvDir           string
	// CodexReasoningEffort sets the initial effort for new Codex threads using
	// the configured default model. Empty preserves the CLI default.
	CodexReasoningEffort string
}

// NewManager initializes the engine, external JSON store, and driver registry.
func NewManager(ctx context.Context, cfg Config) (*Manager, error) {
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Join(os.TempDir(), "cliagent-studio-data")
	}
	store, err := OpenStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}

	m := &Manager{
		store:   store,
		dataDir: cfg.DataDir,
		drivers: make(map[string]*DriverEntry),
		live:    make(map[string]*liveThread),
		subs:    make(map[string]map[chan SSEMessage]struct{}),
		sessSvc: inmemory.NewSessionService(),
	}

	eng, err := engine.New(
		engine.WithHooks(engine.Hooks{
			OnProcessRestart: func(sessionID, _, _ string) {
				m.mu.Lock()
				if lt, ok := m.live[sessionID]; ok {
					lt.restartCount++
				}
				m.mu.Unlock()
			},
		}),
	)
	if err != nil {
		return nil, err
	}
	m.eng = eng

	auths := LoadProviderAuth(cfg.EnvDir)

	// 1. Built-in interactive Demo subprocess driver (always available, zero token cost).
	m.registerDriver(NewDemoDriver(), engine.AuthSpec{}, "studio-sim-v1", true)

	// 2. Native Claude Code driver.
	claudeBin := resolveBinary("claude", filepath.Join(os.Getenv("HOME"), ".nvm/versions/node/v25.9.0/bin/claude"))
	m.registerDriver(
		claude.New(claude.Config{Binary: claudeBin, DisplayName: "Claude Code (Native stream-json)"}),
		auths.ClaudeAuth,
		auths.ClaudeModel,
		auths.ClaudeAuth.Token != "" || auths.ClaudeAuth.APIKey != "",
	)

	// 3. Native Codex app-server driver.
	codexBin := resolveBinary("codex", "/usr/local/bin/codex")
	m.registerDriver(
		codex.New(codex.Config{Binary: codexBin, DisplayName: "Codex CLI (Native app-server)"}),
		auths.CodexAuth,
		auths.CodexModel,
		auths.CodexAuth.APIKey != "",
	)

	m.drivers[codex.DriverID].DefaultReasoningEffort = strings.TrimSpace(cfg.CodexReasoningEffort)

	// 4. Standard ACP driver targeting Cursor Agent ACP.
	cursorBin := resolveBinary("cursor-agent",
		filepath.Join(os.Getenv("HOME"), ".cursor-server/data/User/globalStorage/anysphere.cursor-agent-worker/agent-cli/.local/bin/cursor-agent"))
	m.registerDriver(
		acp.New(acp.Config{
			DriverID:    "cursor-acp",
			DisplayName: "Cursor Agent (Standard ACP)",
			Binary:      cursorBin,
			Args:        []string{"acp"},
			AuthEnvKey:  "CURSOR_API_KEY",
		}),
		auths.CursorAuth,
		"",
		auths.CursorAuth.APIKey != "",
	)

	// 5. Standard ACP driver targeting CodeBuddy ACP.
	cbBin := resolveBinary("codebuddy", filepath.Join(os.Getenv("HOME"), ".nvm/versions/node/v25.9.0/bin/codebuddy"))
	m.registerDriver(
		acp.New(acp.Config{
			DriverID:    "codebuddy-acp",
			DisplayName: "CodeBuddy (Standard ACP)",
			Binary:      cbBin,
			Args:        []string{"--acp"},
		}),
		engine.AuthSpec{},
		"",
		false,
	)

	// Auto-register default workspace project if none exist yet.
	if cfg.DefaultWorkspace != "" && len(store.ListProjects()) == 0 {
		abs, err := filepath.Abs(cfg.DefaultWorkspace)
		if err == nil {
			_, _ = m.AddProject(ctx, abs, filepath.Base(abs))
		}
	}

	return m, nil
}

func (m *Manager) registerDriver(drv engine.Driver, auth engine.AuthSpec, defaultModel string, hasAuth bool) {
	desc := drv.Descriptor()
	m.drivers[desc.ID] = &DriverEntry{
		ID:           desc.ID,
		DisplayName:  desc.DisplayName,
		Protocol:     desc.Protocol,
		DefaultModel: defaultModel,
		HasAuth:      hasAuth,
		Capabilities: desc.Capabilities,
		driver:       drv,
		auth:         auth,
	}
	m.order = append(m.order, desc.ID)
}

func resolveBinary(name string, fallback string) string {
	if _, err := os.Stat(fallback); err == nil {
		return fallback
	}
	return name
}

func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	lives := make([]*liveThread, 0, len(m.live))
	for k, lt := range m.live {
		lives = append(lives, lt)
		delete(m.live, k)
	}
	m.mu.Unlock()

	for _, lt := range lives {
		if lt.sess != nil {
			_ = lt.sess.Close(ctx)
		}
		if lt.trpcAgent != nil {
			_ = lt.trpcAgent.CloseSessions(ctx)
		}
	}
	return m.eng.Close(ctx)
}

func (m *Manager) ListDrivers() []*DriverEntry {
	out := make([]*DriverEntry, 0, len(m.order))
	for _, id := range m.order {
		d := *m.drivers[id]
		out = append(out, &d)
	}
	return out
}

func (m *Manager) InspectAll(ctx context.Context) []*engine.InspectReport {
	out := make([]*engine.InspectReport, 0, len(m.order))
	for _, id := range m.order {
		entry := m.drivers[id]
		rep, err := m.eng.Inspect(ctx, entry.driver, engine.InspectRequest{
			Auth:    entry.auth,
			Sandbox: engine.SandboxNone,
		})
		if err != nil {
			out = append(out, &engine.InspectReport{
				DriverID:     entry.ID,
				Protocol:     entry.Protocol,
				Capabilities: entry.Capabilities,
				Error:        err.Error(),
			})
			continue
		}
		out = append(out, rep)
	}
	return out
}

func (m *Manager) AddProject(ctx context.Context, path, name string) (*Project, error) {
	abs, err := filepath.Abs(strings.TrimSpace(path))
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("workspace path %q does not exist or is not a directory", abs)
	}
	if name == "" {
		name = filepath.Base(abs)
	}
	isGit, branch := IsGitRepo(ctx, abs)
	p := &Project{
		ID:        "proj-" + uuid.NewString()[:8],
		Name:      name,
		Path:      abs,
		IsGitRepo: isGit,
		Branch:    branch,
		CreatedAt: time.Now().UTC(),
	}
	if err := m.store.SaveProject(p); err != nil {
		return nil, err
	}
	return p, nil
}

func (m *Manager) ListProjects() []*Project {
	ps := m.store.ListProjects()
	sort.Slice(ps, func(i, j int) bool { return ps[i].CreatedAt.Before(ps[j].CreatedAt) })
	return ps
}

// CreateThreadRequest defines parameters for creating a new thread.
type CreateThreadRequest struct {
	ReasoningEffort string                `json:"reasoning_effort,omitempty"`
	ProjectID       string                `json:"project_id"`
	Title           string                `json:"title"`
	DriverID        string                `json:"driver_id"`
	Model           string                `json:"model"`
	PermissionMode  engine.PermissionMode `json:"permission_mode"`
	SystemPrompt    string                `json:"system_prompt"`
	CreateWorktree  bool                  `json:"create_worktree"`
	EnableHostTools bool                  `json:"enable_host_tools"`
	UseTRPCRunner   bool                  `json:"use_trpc_runner"`
}

func (m *Manager) CreateThread(ctx context.Context, req CreateThreadRequest) (*ThreadSnapshot, error) {
	proj, ok := m.store.GetProject(req.ProjectID)
	if !ok {
		return nil, fmt.Errorf("project %q not found", req.ProjectID)
	}
	drvEntry, ok := m.drivers[req.DriverID]
	if !ok {
		return nil, fmt.Errorf("driver %q not found", req.DriverID)
	}

	threadID := "thr-" + uuid.NewString()[:8]
	workDir := proj.Path
	branch := proj.Branch
	isWT := false

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("%s · %s", drvEntry.ID, threadID[4:])
	}
	modelID := strings.TrimSpace(req.Model)
	if modelID == "" {
		modelID = drvEntry.DefaultModel
	}
	perm := req.PermissionMode
	if perm == "" {
		perm = engine.PermissionSupervised
	}

	effort := strings.TrimSpace(req.ReasoningEffort)
	if effort == "" && modelID == drvEntry.DefaultModel {
		effort = drvEntry.DefaultReasoningEffort
	}
	tr := &ThreadRecord{
		ReasoningEffort: effort,
		ID:              threadID,
		ProjectID:       proj.ID,
		Title:           title,
		DriverID:        drvEntry.ID,
		Model:           modelID,
		PermissionMode:  perm,
		SystemPrompt:    req.SystemPrompt,
		WorkDir:         workDir,
		Branch:          branch,
		IsWorktree:      isWT,
		EnableHostTools: req.EnableHostTools,
		UseTRPCRunner:   req.UseTRPCRunner,
		Status:          "idle",
		Events:          []StoredEvent{},
		Notes:           []StudioNote{},
		Checklist:       []ChecklistItem{},
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
	if req.Model != "" || req.ReasoningEffort != "" {
		if err := m.validateModelSettings(ctx, tr); err != nil {
			return nil, err
		}
	}
	if req.CreateWorktree {
		wtPath, wtBranch, err := CreateWorktree(ctx, proj.Path, filepath.Join(m.dataDir, "worktrees"), threadID)
		if err != nil {
			return nil, err
		}
		workDir = wtPath
		branch = wtBranch
		isWT = true
	}

	tr.WorkDir, tr.Branch, tr.IsWorktree = workDir, branch, isWT
	if err := m.store.SaveThread(tr); err != nil {
		return nil, err
	}
	return m.GetThreadSnapshot(threadID)
}

func (m *Manager) ListThreads() []*ThreadSnapshot {
	records := m.store.ListThreads()
	sort.Slice(records, func(i, j int) bool { return records[i].UpdatedAt.After(records[j].UpdatedAt) })
	out := make([]*ThreadSnapshot, 0, len(records))
	for _, r := range records {
		out = append(out, m.enrichSnapshot(r))
	}
	return out
}

func (m *Manager) GetThreadSnapshot(threadID string) (*ThreadSnapshot, error) {
	tr, ok := m.store.GetThread(threadID)
	if !ok {
		return nil, os.ErrNotExist
	}
	return m.enrichSnapshot(tr), nil
}

func (m *Manager) enrichSnapshot(tr *ThreadRecord) *ThreadSnapshot {
	snap := &ThreadSnapshot{ThreadRecord: *tr}
	if entry, ok := m.drivers[tr.DriverID]; ok {
		snap.Capabilities = entry.Capabilities
	}
	m.mu.Lock()
	if lt, ok := m.live[tr.ID]; ok {
		snap.RestartCount = lt.restartCount
		if lt.sess != nil {
			snap.Capabilities = lt.sess.Capabilities()
			if insp, ok := lt.sess.(engine.SessionInspector); ok {
				snap.ActivePID = insp.PID()
				snap.CompatFingerprint, snap.BootFingerprint = insp.Fingerprints()
			}
		}
		if lt.activeTurn != nil {
			snap.ActiveTurnID = lt.activeTurn.ID()
		}
	}
	m.mu.Unlock()
	return snap
}

func (m *Manager) Subscribe(threadID string) (chan SSEMessage, func()) {
	ch := make(chan SSEMessage, 64)
	m.mu.Lock()
	if m.subs[threadID] == nil {
		m.subs[threadID] = make(map[chan SSEMessage]struct{})
	}
	m.subs[threadID][ch] = struct{}{}
	m.mu.Unlock()

	return ch, func() {
		m.mu.Lock()
		if set := m.subs[threadID]; set != nil {
			delete(set, ch)
			if len(set) == 0 {
				delete(m.subs, threadID)
			}
		}
		m.mu.Unlock()
	}
}

func (m *Manager) publish(threadID string, msg SSEMessage) {
	m.mu.Lock()
	subs := make([]chan SSEMessage, 0, len(m.subs[threadID]))
	for ch := range m.subs[threadID] {
		subs = append(subs, ch)
	}
	m.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (m *Manager) publishThreadUpdate(threadID string) {
	if snap, err := m.GetThreadSnapshot(threadID); err == nil {
		m.publish(threadID, SSEMessage{Kind: "thread_updated", Thread: snap})
	}
}

func (m *Manager) buildAgentSpec(tr *ThreadRecord, drvEntry *DriverEntry) engine.AgentSpec {
	spec := engine.AgentSpec{
		Name:    tr.ID,
		Driver:  drvEntry.driver,
		WorkDir: tr.WorkDir,
		Auth:    drvEntry.auth,
		Overlay: engine.EnvOverlay{
			Model:           tr.Model,
			ReasoningEffort: tr.ReasoningEffort,
			SystemPrompt:    tr.SystemPrompt,
		},
		Policy: engine.Policy{
			Mode:        tr.PermissionMode,
			DecisionTTL: 2 * time.Minute,
		},
		Sandbox:       engine.SandboxNone,
		ActiveTimeout: 5 * time.Minute,
	}
	if tr.EnableHostTools && drvEntry.Capabilities.Tools.HostTools {
		spec.Tools = BuildThreadHostTools(tr.ID, tr.WorkDir, m.store, func() {
			m.publishThreadUpdate(tr.ID)
		})
	}
	return spec
}

func (m *Manager) ensureLiveSession(ctx context.Context, tr *ThreadRecord) (*liveThread, error) {
	// Session construction is cheap; serialize it to avoid duplicate handles
	// when two HTTP requests open the same thread concurrently.
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	m.mu.Lock()
	if lt, ok := m.live[tr.ID]; ok && (lt.sess != nil || lt.trpcRunner != nil) {
		m.mu.Unlock()
		return lt, nil
	}
	m.mu.Unlock()

	drvEntry, ok := m.drivers[tr.DriverID]
	if !ok {
		return nil, fmt.Errorf("driver %q not found", tr.DriverID)
	}
	spec := m.buildAgentSpec(tr, drvEntry)

	if tr.UseTRPCRunner {
		ag, err := cliagent.New(m.eng, spec, cliagent.WithDescription("CLI Agent Studio trpc-agent-go Adapter"))
		if err != nil {
			return nil, err
		}
		r := runner.NewRunner("cliagent-studio", ag, runner.WithSessionService(m.sessSvc))
		lt := &liveThread{trpcAgent: ag, trpcRunner: r}
		m.mu.Lock()
		m.live[tr.ID] = lt
		m.mu.Unlock()
		return lt, nil
	}

	opts := []engine.SessionOption{engine.WithSessionID(tr.ID)}
	if tr.Checkpoint != nil && drvEntry.Capabilities.Session.Resume {
		opts = append(opts, engine.Resume(*tr.Checkpoint))
	}
	sess, err := m.eng.OpenSession(ctx, spec, opts...)
	if err != nil {
		// If stored checkpoint is incompatible after manual changes, retry fresh.
		if errors.Is(err, engine.ErrCheckpointIncompatible) {
			sess, err = m.eng.OpenSession(ctx, spec, engine.WithSessionID(tr.ID))
		}
		if err != nil {
			return nil, err
		}
	}

	lt := &liveThread{sess: sess}
	m.mu.Lock()
	m.live[tr.ID] = lt
	m.mu.Unlock()
	return lt, nil
}

// SendPrompt starts a new Turn on threadID and streams its events over SSE.
func (m *Manager) SendPrompt(ctx context.Context, threadID, prompt string) (*ThreadSnapshot, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil, errors.New("prompt cannot be empty")
	}
	tr, ok := m.store.GetThread(threadID)
	if !ok {
		return nil, os.ErrNotExist
	}

	lt, err := m.ensureLiveSession(ctx, tr)
	if err != nil {
		return nil, err
	}
	lt.sendMu.Lock()
	defer lt.sendMu.Unlock()
	m.mu.Lock()
	busy := lt.activeTurn != nil
	m.mu.Unlock()
	current, _ := m.store.GetThread(threadID)
	if busy || current.Status == "running" || current.Status == "awaiting_approval" {
		return nil, engine.ErrSessionBusy
	}

	// Record user message marker in external event timeline.
	userPayload, _ := json.Marshal(map[string]string{"text": prompt})
	userEv := StoredEvent{
		ID:        "usr-" + uuid.NewString()[:8],
		Timestamp: time.Now().UTC(),
		Type:      "user.prompt",
		Payload:   userPayload,
	}
	_ = m.store.UpdateThread(threadID, func(rec *ThreadRecord) {
		rec.Status = "running"
		rec.Events = append(rec.Events, userEv)
	})
	m.publish(threadID, SSEMessage{Kind: "event", Event: &userEv})
	m.publishThreadUpdate(threadID)

	if tr.UseTRPCRunner && lt.trpcRunner != nil {
		go m.runViaTRPCRunner(threadID, lt, prompt)
		return m.GetThreadSnapshot(threadID)
	}

	turn, err := lt.sess.Send(context.Background(), engine.Input{Text: prompt})
	if err != nil {
		_ = m.store.UpdateThread(threadID, func(rec *ThreadRecord) {
			rec.Status = "idle"
		})
		m.publishThreadUpdate(threadID)
		return nil, err
	}

	m.mu.Lock()
	lt.activeTurn = turn
	m.mu.Unlock()
	m.publishThreadUpdate(threadID)

	go m.pumpEngineTurn(threadID, lt, turn)
	return m.GetThreadSnapshot(threadID)
}

func (m *Manager) pumpEngineTurn(threadID string, lt *liveThread, turn engine.Turn) {
	defer func() {
		m.mu.Lock()
		if lt.activeTurn == turn {
			lt.activeTurn = nil
		}
		m.mu.Unlock()
		m.publishThreadUpdate(threadID)
	}()

	for ev := range turn.Events() {
		if ev.Type == "turn.terminal" {
			// Finish the engine's single-writer release before advertising idle.
			_, _ = turn.Wait(context.Background())
			m.mu.Lock()
			if lt.activeTurn == turn {
				lt.activeTurn = nil
			}
			m.mu.Unlock()
		}
		rawPayload, _ := json.Marshal(ev.Payload)
		stored := StoredEvent{
			ID:        fmt.Sprintf("%s-%d", ev.TurnID, ev.Seq),
			TurnID:    ev.TurnID,
			Seq:       ev.Seq,
			Timestamp: ev.Timestamp,
			Type:      ev.Type,
			Payload:   rawPayload,
		}

		_ = m.store.UpdateThread(threadID, func(rec *ThreadRecord) {
			rec.Events = append(rec.Events, stored)
			switch p := ev.Payload.(type) {
			case engine.DecisionRequested:
				rec.Status = "awaiting_approval"
			case engine.DecisionResolved:
				rec.Status = "running"
			case engine.UsageUpdated:
				rec.Usage.InputTokens += p.Usage.InputTokens
				rec.Usage.OutputTokens += p.Usage.OutputTokens
				rec.Usage.TotalTokens += p.Usage.TotalTokens
				rec.Usage.CostUSD += p.Usage.CostUSD
			case engine.TurnTerminal:
				if p.Disposition == engine.DispositionReusable && p.Checkpoint != nil {
					cp := *p.Checkpoint
					rec.Checkpoint = &cp
					rec.Status = "idle"
				} else if p.Disposition == engine.DispositionBroken {
					rec.Status = "broken"
				} else {
					rec.Status = "idle"
				}
			}
		})

		m.publish(threadID, SSEMessage{Kind: "event", Event: &stored})
		if ev.Type == "turn.started" || ev.Type == "decision.requested" || ev.Type == "decision.resolved" || ev.Type == "turn.terminal" {
			m.publishThreadUpdate(threadID)
		}
	}
	_, _ = turn.Wait(context.Background())
}

func (m *Manager) runViaTRPCRunner(threadID string, lt *liveThread, prompt string) {
	defer m.publishThreadUpdate(threadID)
	evCh, err := lt.trpcRunner.Run(context.Background(), "studio-user", threadID, model.NewUserMessage(prompt))
	if err != nil {
		return
	}
	var seq uint64
	turnID := "trpc-" + uuid.NewString()[:8]
	for ev := range evCh {
		seq++
		var evType string
		var payload any
		if ev.Response != nil && ev.IsPartial && len(ev.Choices) > 0 {
			if ev.Choices[0].Delta.ReasoningContent != "" {
				evType = "reasoning.delta"
				payload = engine.ReasoningDelta{Delta: ev.Choices[0].Delta.ReasoningContent}
			} else if ev.Choices[0].Delta.Content != "" {
				evType = "text.delta"
				payload = engine.TextDelta{Delta: ev.Choices[0].Delta.Content}
			}
		} else if ev.Response != nil && ev.Done {
			evType = "turn.terminal"
			payload = engine.TurnTerminal{Status: engine.TurnStatusCompleted, Disposition: engine.DispositionReusable}
		}
		if evType == "" {
			continue
		}
		raw, _ := json.Marshal(payload)
		stored := StoredEvent{
			ID:        fmt.Sprintf("%s-%d", turnID, seq),
			TurnID:    turnID,
			Seq:       seq,
			Timestamp: time.Now().UTC(),
			Type:      evType,
			Payload:   raw,
		}
		_ = m.store.UpdateThread(threadID, func(rec *ThreadRecord) {
			rec.Events = append(rec.Events, stored)
			if evType == "turn.terminal" {
				rec.Status = "idle"
			}
		})
		m.publish(threadID, SSEMessage{Kind: "event", Event: &stored})
	}
}

func (m *Manager) Steer(ctx context.Context, threadID, text string, priority engine.SteerPriority) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("steer text cannot be empty")
	}
	if priority == "" {
		priority = engine.SteerNext
	}
	if priority != engine.SteerNow && priority != engine.SteerNext && priority != engine.SteerLater {
		return errors.New("steer priority must be now, next, or later")
	}
	m.mu.Lock()
	lt := m.live[threadID]
	var turn engine.Turn
	if lt != nil {
		turn = lt.activeTurn
	}
	m.mu.Unlock()
	if turn == nil {
		return engine.ErrTurnNotActive
	}
	steerer, ok := turn.(engine.Steerer)
	if !ok {
		return &engine.CapabilityError{Capability: engine.CapTurnSteer}
	}
	if err := steerer.Steer(ctx, engine.Input{Text: text}, priority); err != nil {
		return err
	}
	return m.recordTurnControl(threadID, turn.ID(), map[string]string{
		"action": "steer", "text": text, "priority": string(priority),
	})
}

func (m *Manager) Cancel(ctx context.Context, threadID string, mode engine.CancelMode) error {
	if mode == "" {
		mode = engine.CancelSoft
	}
	if mode != engine.CancelSoft && mode != engine.CancelHard {
		return errors.New("cancel mode must be soft or hard")
	}
	m.mu.Lock()
	lt := m.live[threadID]
	var turn engine.Turn
	if lt != nil {
		turn = lt.activeTurn
	}
	m.mu.Unlock()
	if turn == nil {
		return engine.ErrTurnNotActive
	}
	if err := turn.Cancel(ctx, mode); err != nil {
		return err
	}
	return m.recordTurnControl(threadID, turn.ID(), map[string]string{
		"action": "cancel", "mode": string(mode),
	})
}

// Control receipts belong to the Studio timeline, not the engine's canonical
// sequence. They record acceptance; the terminal event records the outcome.
func (m *Manager) recordTurnControl(threadID, turnID string, payload map[string]string) error {
	raw, _ := json.Marshal(payload)
	ev := StoredEvent{
		ID: "ctrl-" + uuid.NewString(), TurnID: turnID,
		Timestamp: time.Now().UTC(), Type: "turn.control", Payload: raw,
	}
	if err := m.store.UpdateThread(threadID, func(rec *ThreadRecord) {
		rec.Events = append(rec.Events, ev)
	}); err != nil {
		return err
	}
	m.publish(threadID, SSEMessage{Kind: "event", Event: &ev})
	return nil
}

func (m *Manager) RespondDecision(ctx context.Context, threadID, requestID string, resp engine.DecisionResponse) error {
	m.mu.Lock()
	lt := m.live[threadID]
	var turn engine.Turn
	if lt != nil {
		turn = lt.activeTurn
	}
	m.mu.Unlock()
	if turn == nil {
		return engine.ErrTurnNotActive
	}
	responder, ok := turn.(engine.Responder)
	if !ok {
		return engine.ErrDecisionNotFound
	}
	return responder.Respond(ctx, requestID, resp)
}

// UpdateSettings updates idle-thread settings; native profile changes take effect
// on the next turn through checkpoint recovery. Permission changes remain live.
func (m *Manager) UpdateSettings(ctx context.Context, threadID string, modelID *string, perm *engine.PermissionMode, sysPrompt *string) (*ThreadSnapshot, error) {
	return m.updateSettings(ctx, threadID, modelID, nil, perm, sysPrompt)
}

func (m *Manager) updateSettings(ctx context.Context, threadID string, modelID, effort *string, perm *engine.PermissionMode, sysPrompt *string) (*ThreadSnapshot, error) {
	tr, ok := m.store.GetThread(threadID)
	if !ok {
		return nil, os.ErrNotExist
	}
	lt, err := m.ensureLiveSession(ctx, tr)
	if err != nil {
		return nil, err
	}
	lt.sendMu.Lock()
	defer lt.sendMu.Unlock()
	tr, _ = m.store.GetThread(threadID)
	m.mu.Lock()
	busy := lt.activeTurn != nil
	m.mu.Unlock()
	profileChange := modelID != nil || effort != nil || sysPrompt != nil
	if (profileChange || lt.trpcAgent != nil) && (busy || tr.Status == "running" || tr.Status == "awaiting_approval") {
		return nil, engine.ErrSessionBusy
	}
	candidate := *tr
	if modelID != nil {
		candidate.Model = strings.TrimSpace(*modelID)
		if candidate.Model != tr.Model && effort == nil {
			candidate.ReasoningEffort = ""
		}
	}
	if effort != nil {
		candidate.ReasoningEffort = strings.TrimSpace(*effort)
	}
	if sysPrompt != nil {
		candidate.SystemPrompt = *sysPrompt
	}
	if modelID != nil || effort != nil {
		if err := m.validateModelSettings(ctx, &candidate); err != nil {
			return nil, err
		}
	}
	if perm != nil {
		candidate.PermissionMode = *perm
		if lt.sess != nil {
			if hc, ok := lt.sess.(engine.HotController); ok && lt.sess.Capabilities().Context.HotSwitchPermMode {
				if err := hc.SetPermissionMode(ctx, *perm); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := m.store.UpdateThread(threadID, func(rec *ThreadRecord) {
		rec.Model = candidate.Model
		rec.ReasoningEffort = candidate.ReasoningEffort
		rec.SystemPrompt = candidate.SystemPrompt
		rec.PermissionMode = candidate.PermissionMode
	}); err != nil {
		return nil, err
	}
	if profileChange && lt.sess != nil {
		if insp, ok := lt.sess.(engine.SessionInspector); ok {
			insp.UpdateOverlay(func(ov *engine.EnvOverlay) {
				ov.Model = candidate.Model
				ov.ReasoningEffort = candidate.ReasoningEffort
				ov.SystemPrompt = candidate.SystemPrompt
			})
		}
	}
	if lt.trpcAgent != nil {
		if err := lt.trpcAgent.CloseSessions(ctx); err != nil {
			return nil, err
		}
		ag, err := cliagent.New(m.eng, m.buildAgentSpec(&candidate, m.drivers[candidate.DriverID]), cliagent.WithDescription("CLI Agent Studio trpc-agent-go Adapter"))
		if err != nil {
			return nil, err
		}
		lt.trpcAgent = ag
		lt.trpcRunner = runner.NewRunner("cliagent-studio", ag, runner.WithSessionService(m.sessSvc))
	}
	m.publishThreadUpdate(threadID)
	return m.GetThreadSnapshot(threadID)
}

// KillProcess kills the resident CLI child process for threadID while preserving
// its persisted Checkpoint so the next prompt demonstrates cross-process recovery!
func (m *Manager) KillProcess(ctx context.Context, threadID string) (*ThreadSnapshot, error) {
	m.mu.Lock()
	lt := m.live[threadID]
	m.mu.Unlock()
	if lt != nil && lt.sess != nil {
		if insp, ok := lt.sess.(engine.SessionInspector); ok {
			insp.KillResident(ctx)
		}
	}
	m.publishThreadUpdate(threadID)
	return m.GetThreadSnapshot(threadID)
}

// ForkThread creates a new Thread branching from sourceThreadID's Checkpoint.
func (m *Manager) ForkThread(ctx context.Context, sourceThreadID string) (*ThreadSnapshot, error) {
	src, ok := m.store.GetThread(sourceThreadID)
	if !ok {
		return nil, os.ErrNotExist
	}
	if src.Checkpoint == nil {
		return nil, errors.New("source thread has no reusable checkpoint to fork")
	}
	drvEntry, ok := m.drivers[src.DriverID]
	if !ok {
		return nil, fmt.Errorf("driver %q not found", src.DriverID)
	}
	if !drvEntry.Capabilities.Session.Fork {
		return nil, &engine.CapabilityError{DriverID: src.DriverID, Capability: engine.CapSessionFork}
	}

	forkID := "thr-" + uuid.NewString()[:8]
	cpCopy := *src.Checkpoint
	tr := &ThreadRecord{
		ID:              forkID,
		ProjectID:       src.ProjectID,
		Title:           src.Title + " (Fork)",
		DriverID:        src.DriverID,
		Model:           src.Model,
		ReasoningEffort: src.ReasoningEffort,
		PermissionMode:  src.PermissionMode,
		SystemPrompt:    src.SystemPrompt,
		WorkDir:         src.WorkDir,
		Branch:          src.Branch,
		IsWorktree:      src.IsWorktree,
		EnableHostTools: src.EnableHostTools,
		Status:          "idle",
		Checkpoint:      &cpCopy,
		Events:          append([]StoredEvent(nil), src.Events...),
		Notes:           append([]StudioNote(nil), src.Notes...),
		Checklist:       append([]ChecklistItem(nil), src.Checklist...),
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
	if err := m.store.SaveThread(tr); err != nil {
		return nil, err
	}

	spec := m.buildAgentSpec(tr, drvEntry)
	sess, err := m.eng.OpenSession(ctx, spec, engine.WithSessionID(forkID), engine.Fork(cpCopy))
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.live[forkID] = &liveThread{sess: sess}
	m.mu.Unlock()

	return m.GetThreadSnapshot(forkID)
}
