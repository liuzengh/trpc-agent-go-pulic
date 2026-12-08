//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/compat"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/profile"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/toolgateway"
)

// Session is the caller-facing handle for a multi-turn conversation bound to a
// CLI driver.
type Session interface {
	ID() string
	Capabilities() Capabilities
	Send(ctx context.Context, in Input, opts ...TurnOption) (Turn, error)
	Close(ctx context.Context) error
}

// Turn is the caller-facing handle for one executing prompt round-trip.
type Turn interface {
	ID() string
	Events() <-chan Event
	Wait(ctx context.Context) (*Result, error)
	Cancel(ctx context.Context, mode CancelMode) error
}

// Responder is optionally implemented by Turn when the driver supports live
// HITL decision responses.
type Responder interface {
	Respond(ctx context.Context, requestID string, r DecisionResponse) error
}

// Steerer is optionally implemented by Turn when the driver supports mid-turn
// steering messages.
type Steerer interface {
	Steer(ctx context.Context, in Input, p SteerPriority) error
}

// HotController is optionally implemented by Session when the driver supports
// in-process model or permission mode switching without restarting the CLI.
type HotController interface {
	SetModel(ctx context.Context, model string) error
	SetPermissionMode(ctx context.Context, mode PermissionMode) error
}

// SessionInspector exposes read-only runtime telemetry (active PID, fingerprints,
// latest healthy checkpoint) for diagnostics and control plane UIs.
type SessionInspector interface {
	PID() int
	LatestCheckpoint() *Checkpoint
	Fingerprints() (compatFP, bootFP string)
	UpdateOverlay(fn func(*EnvOverlay))
	KillResident(ctx context.Context)
}

// Option configures an Engine instance.
type Option func(*engineConfig)

type engineConfig struct {
	clock          Clock
	idleTTL        time.Duration
	maxPoolSize    int
	killGrace      time.Duration
	compatManifest *compat.Manifest
	taps           []EventTap
	hooks          Hooks
	middlewares    []TurnMiddleware
}

// WithClock injects a deterministic Clock (such as FakeClock in tests).
func WithClock(clock Clock) Option {
	return func(c *engineConfig) {
		if clock != nil {
			c.clock = clock
		}
	}
}

// WithIdleTTL configures how long idle resident CLI processes are kept alive.
func WithIdleTTL(d time.Duration) Option {
	return func(c *engineConfig) {
		if d > 0 {
			c.idleTTL = d
		}
	}
}

// WithMaxPoolSize caps the maximum number of resident CLI processes.
func WithMaxPoolSize(n int) Option {
	return func(c *engineConfig) {
		if n > 0 {
			c.maxPoolSize = n
		}
	}
}

// WithKillGrace configures the SIGTERM-to-SIGKILL grace window on process-group kill.
func WithKillGrace(d time.Duration) Option {
	return func(c *engineConfig) {
		if d >= 0 {
			c.killGrace = d
		}
	}
}

// WithCompatManifest overrides the embedded compat/manifest.json table.
func WithCompatManifest(m *compat.Manifest) Option {
	return func(c *engineConfig) {
		if m != nil {
			c.compatManifest = m
		}
	}
}

// WithEventTap registers a fail-open read-only EventTap on all Turns.
func WithEventTap(tap EventTap) Option {
	return func(c *engineConfig) {
		if tap != nil {
			c.taps = append(c.taps, tap)
		}
	}
}

// WithHooks registers lifecycle hooks on the Engine.
func WithHooks(h Hooks) Option {
	return func(c *engineConfig) {
		c.hooks = h
	}
}

// WithMiddleware appends a TurnMiddleware to the engine's execution chain.
func WithMiddleware(mw TurnMiddleware) Option {
	return func(c *engineConfig) {
		if mw != nil {
			c.middlewares = append(c.middlewares, mw)
		}
	}
}

// SessionOption configures Engine.OpenSession.
type SessionOption func(*sessionConfig)

type sessionConfig struct {
	sessionID    string
	resume       *Checkpoint
	fork         *Checkpoint
	leaseManager LeaseManager
	leaseOwner   string
	leaseTTL     time.Duration
}

// WithSessionID assigns an explicit logical session ID.
func WithSessionID(id string) SessionOption {
	return func(c *sessionConfig) {
		c.sessionID = id
	}
}

// Resume restores an existing provider conversation from an external Checkpoint.
func Resume(cp Checkpoint) SessionOption {
	return func(c *sessionConfig) {
		cpCopy := cp
		c.resume = &cpCopy
	}
}

// Fork branches a new conversation from an existing Checkpoint.
func Fork(cp Checkpoint) SessionOption {
	return func(c *sessionConfig) {
		cpCopy := cp
		c.fork = &cpCopy
	}
}

// WithLease enforces exclusive session ownership via a LeaseManager.
func WithLease(mgr LeaseManager, owner string, ttl time.Duration) SessionOption {
	return func(c *sessionConfig) {
		c.leaseManager = mgr
		c.leaseOwner = owner
		c.leaseTTL = ttl
	}
}

// TurnOption configures Session.Send or Engine.RunOnce.
type TurnOption func(*turnConfig)

type turnConfig struct {
	model           string
	outputSchema    json.RawMessage
	activeTimeout   time.Duration
	startupTimeout  time.Duration
	decisionHandler DecisionHandler
	decisionTTL     time.Duration
}

// WithTurnModel overrides the model for a single turn (requires CapTurnPerTurnModel).
func WithTurnModel(model string) TurnOption {
	return func(c *turnConfig) {
		c.model = model
	}
}

// WithOutputSchema requests structured JSON output for a single turn (requires CapTurnOutputSchema).
func WithOutputSchema(schema json.RawMessage) TurnOption {
	return func(c *turnConfig) {
		c.outputSchema = append(json.RawMessage(nil), schema...)
	}
}

// WithActiveTimeout overrides the pausable active execution timeout for a turn.
func WithActiveTimeout(d time.Duration) TurnOption {
	return func(c *turnConfig) {
		c.activeTimeout = d
	}
}

// WithStartupTimeout overrides the per-phase startup timeout for a turn.
func WithStartupTimeout(d time.Duration) TurnOption {
	return func(c *turnConfig) {
		c.startupTimeout = d
	}
}

// WithDecisionHandler overrides the Tier-2 synchronous HITL handler for a turn.
func WithDecisionHandler(h DecisionHandler) TurnOption {
	return func(c *turnConfig) {
		c.decisionHandler = h
	}
}

// WithDecisionTTL overrides the Tier-3 suspended HITL TTL for a turn.
func WithDecisionTTL(d time.Duration) TurnOption {
	return func(c *turnConfig) {
		c.decisionTTL = d
	}
}

// Engine is the framework-agnostic Coding Agent CLI runtime kernel.
type Engine struct {
	clock       Clock
	pool        *processPool
	gateway     *toolgateway.Gateway
	manifest    *compat.Manifest
	taps        []EventTap
	hooks       Hooks
	middlewares []TurnMiddleware
	killGrace   time.Duration

	mu       sync.Mutex
	closed   bool
	sessions map[string]*engineSession
}

// New constructs a new Engine instance.
func New(opts ...Option) (*Engine, error) {
	cfg := engineConfig{
		clock:       RealClock(),
		idleTTL:     defaultIdleTTL,
		maxPoolSize: defaultMaxPoolSize,
		killGrace:   defaultKillGrace,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	manifest := cfg.compatManifest
	if manifest == nil {
		var err error
		manifest, err = compat.DefaultManifest()
		if err != nil {
			return nil, fmt.Errorf("engine: load default compat manifest: %w", err)
		}
	}
	return &Engine{
		clock:       cfg.clock,
		pool:        newProcessPool(cfg.clock, cfg.idleTTL, cfg.maxPoolSize, cfg.killGrace),
		gateway:     toolgateway.New(),
		manifest:    manifest,
		taps:        cfg.taps,
		hooks:       cfg.hooks,
		middlewares: cfg.middlewares,
		killGrace:   cfg.killGrace,
		sessions:    make(map[string]*engineSession),
	}, nil
}

// PoolActiveCount returns the number of resident processes currently tracked by the pool.
func (e *Engine) PoolActiveCount() int {
	return e.pool.ActiveCount()
}

// EvictIdle triggers an immediate idle pool eviction sweep.
func (e *Engine) EvictIdle(ctx context.Context) int {
	return e.pool.EvictIdle(ctx)
}

// Inspect probes environment readiness, binary version compatibility against
// compat/manifest.json, sandbox feasibility, and optional auth/models/quota.
func (e *Engine) Inspect(ctx context.Context, driver Driver, req InspectRequest) (*InspectReport, error) {
	if driver == nil {
		return nil, fmt.Errorf("%w: driver is nil", ErrInvalidSpec)
	}
	desc := driver.Descriptor()
	sandbox := req.Sandbox
	if sandbox == "" {
		sandbox = SandboxNone
	}

	var report *InspectReport
	if inspector, ok := driver.(Inspector); ok {
		var err error
		report, err = inspector.Inspect(ctx, req)
		if err != nil {
			return nil, err
		}
	} else {
		report = e.defaultInspect(ctx, desc, sandbox)
	}

	if report.DriverID == "" {
		report.DriverID = desc.ID
	}
	if report.Protocol == "" {
		report.Protocol = desc.Protocol
	}
	if report.Sandbox.Mode == "" {
		report.Sandbox = SandboxCheck{
			Mode:      sandbox,
			Supported: sandbox == SandboxNone,
		}
	}
	if report.Installed && report.Version != "" && (report.CompatStatus == "" || report.CompatStatus == CompatUnknown) {
		status, note := e.manifest.Evaluate(report.DriverID, report.Version)
		if status == compat.StatusUnknown && report.Protocol != "" && report.Protocol != report.DriverID {
			status, note = e.manifest.Evaluate(report.Protocol, report.Version)
		}
		report.CompatStatus = CompatStatus(status)
		if report.CompatNote == "" {
			report.CompatNote = note
		}
	}
	return report, nil
}

func (e *Engine) defaultInspect(ctx context.Context, desc DriverDescriptor, sandbox SandboxMode) *InspectReport {
	report := &InspectReport{
		DriverID:     desc.ID,
		Protocol:     desc.Protocol,
		Capabilities: desc.Capabilities,
		CompatStatus: CompatUnknown,
		Sandbox: SandboxCheck{
			Mode:      sandbox,
			Supported: sandbox == SandboxNone,
		},
	}
	if sandbox != SandboxNone {
		report.Sandbox.Reason = "native CLI sandbox requested; verify OS sandbox support in this environment"
	}
	if desc.Binary == "" {
		return report
	}
	binPath, err := exec.LookPath(desc.Binary)
	if err != nil {
		report.Installed = false
		report.Error = fmt.Sprintf("binary %q not found in PATH", desc.Binary)
		return report
	}
	report.Installed = true
	report.BinaryPath = binPath

	cmd := exec.CommandContext(ctx, binPath, "--version")
	cmd.Env = profile.BuildWhitelistedEnv(profile.EnvOptions{})
	out, err := cmd.CombinedOutput()
	if err == nil {
		report.Version = strings.TrimSpace(string(out))
	} else {
		report.Warnings = append(report.Warnings, fmt.Sprintf("--version failed: %v", err))
	}
	return report
}

// OpenSession validates AgentSpec, enforces Fail-Closed capability rules,
// optionally acquires a Lease, and returns a persistent Session handle.
func (e *Engine) OpenSession(ctx context.Context, spec AgentSpec, opts ...SessionOption) (Session, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, ErrEngineClosed
	}
	e.mu.Unlock()

	if err := validateSpec(&spec); err != nil {
		return nil, err
	}

	var cfg sessionConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.sessionID == "" {
		cfg.sessionID = "sess-" + uuid.NewString()
	}

	desc := spec.Driver.Descriptor()
	caps := desc.Capabilities

	if spec.Overlay.ReasoningEffort != "" {
		if err := RequireCapability(desc.ID, caps, CapContextReasoningEffort, nil, "reasoning effort requested"); err != nil {
			return nil, err
		}
	}
	if cfg.resume != nil {
		if err := RequireCapability(desc.ID, caps, CapSessionResume, spec.AllowDegrade, "session resume requested"); err != nil {
			return nil, err
		}
		if cfg.resume.DriverID != desc.ID {
			return nil, fmt.Errorf("%w: checkpoint driver %q != %q", ErrCheckpointIncompatible, cfg.resume.DriverID, desc.ID)
		}
	}
	if cfg.fork != nil {
		if err := RequireCapability(desc.ID, caps, CapSessionFork, spec.AllowDegrade, "session fork requested"); err != nil {
			return nil, err
		}
		if cfg.fork.DriverID != desc.ID {
			return nil, fmt.Errorf("%w: checkpoint driver %q != %q", ErrCheckpointIncompatible, cfg.fork.DriverID, desc.ID)
		}
	}
	if len(spec.Tools) > 0 {
		if err := RequireCapability(desc.ID, caps, CapToolsHostTools, spec.AllowDegrade, "host tools provided"); err != nil {
			return nil, err
		}
	}

	var lease Lease
	if cfg.leaseManager != nil {
		owner := cfg.leaseOwner
		if owner == "" {
			owner = cfg.sessionID
		}
		ttl := cfg.leaseTTL
		if ttl <= 0 {
			ttl = 30 * time.Second
		}
		var err error
		lease, err = cfg.leaseManager.Acquire(ctx, cfg.sessionID, owner, ttl)
		if err != nil {
			return nil, err
		}
	}

	sess := newEngineSession(e, cfg.sessionID, spec, cfg, lease)

	// Validate checkpoint CompatFingerprint eagerly so callers fail fast on
	// OpenSession(Resume(incompatibleCP)) before sending any turn.
	if cfg.resume != nil || cfg.fork != nil {
		if err := sess.validateCheckpointCompat(ctx); err != nil {
			_ = sess.Close(ctx)
			return nil, err
		}
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		_ = sess.Close(ctx)
		return nil, ErrEngineClosed
	}
	e.sessions[sess.id] = sess
	e.mu.Unlock()

	return sess, nil
}

// RunOnce opens a temporary session, executes a single turn, waits for its
// canonical Result, and closes the session.
func (e *Engine) RunOnce(ctx context.Context, spec AgentSpec, in Input, opts ...TurnOption) (*Result, error) {
	sess, err := e.OpenSession(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = sess.Close(context.Background())
	}()

	turn, err := sess.Send(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	return turn.Wait(ctx)
}

// Close closes all active sessions, shuts down the resident process pool, and
// closes the Loopback MCP gateway.
func (e *Engine) Close(ctx context.Context) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	sessions := make([]*engineSession, 0, len(e.sessions))
	for _, s := range e.sessions {
		sessions = append(sessions, s)
	}
	e.sessions = make(map[string]*engineSession)
	e.mu.Unlock()

	for _, s := range sessions {
		_ = s.Close(ctx)
	}
	_ = e.pool.Close(ctx)
	return e.gateway.Close(ctx)
}

func validateSpec(spec *AgentSpec) error {
	if spec.Driver == nil {
		return fmt.Errorf("%w: Driver is required", ErrInvalidSpec)
	}
	if strings.TrimSpace(spec.WorkDir) == "" {
		return fmt.Errorf("%w: WorkDir is required", ErrInvalidSpec)
	}
	if !filepath.IsAbs(spec.WorkDir) {
		return fmt.Errorf("%w: WorkDir %q must be an absolute path", ErrInvalidSpec, spec.WorkDir)
	}
	if spec.Sandbox == "" {
		spec.Sandbox = SandboxNone
	}
	if spec.Policy.Mode == "" {
		spec.Policy.Mode = PermissionDefault
	}
	return nil
}
