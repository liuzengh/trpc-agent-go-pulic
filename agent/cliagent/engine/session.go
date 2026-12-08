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
	"sync"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/proc"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/redact"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/profile"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/toolgateway"
)

type engineSession struct {
	eng  *Engine
	id   string
	spec AgentSpec

	mu           sync.Mutex
	closed       bool
	activeTurn   *engineTurn
	capabilities Capabilities
	lease        Lease

	mcpEndpoint *toolgateway.Endpoint

	initialResume *Checkpoint
	initialFork   *Checkpoint
	latestCP      *Checkpoint

	lastCompatFP string
	lastBootFP   string
}

func newEngineSession(eng *Engine, id string, spec AgentSpec, cfg sessionConfig, lease Lease) *engineSession {
	s := &engineSession{
		eng:           eng,
		id:            id,
		spec:          spec,
		capabilities:  spec.Driver.Descriptor().Capabilities,
		lease:         lease,
		initialResume: cfg.resume,
		initialFork:   cfg.fork,
	}
	if cfg.resume != nil {
		cp := *cfg.resume
		s.latestCP = &cp
	}
	return s
}

func (s *engineSession) ID() string {
	return s.id
}

func (s *engineSession) Capabilities() Capabilities {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capabilities
}

func (s *engineSession) PID() int {
	return s.eng.pool.PIDFor(s.id)
}

func (s *engineSession) LatestCheckpoint() *Checkpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.latestCP == nil {
		return nil
	}
	cp := *s.latestCP
	return &cp
}

func (s *engineSession) Fingerprints() (compatFP, bootFP string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastCompatFP, s.lastBootFP
}

// UpdateOverlay mutates the session's L3 overlay (which alters BootFingerprint
// on the next turn, triggering a graceful restart relay carrying latestCP).
func (s *engineSession) UpdateOverlay(fn func(*EnvOverlay)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.spec.Overlay)
}

// KillResident forcefully terminates the resident CLI process while keeping the
// logical Session and its LatestCheckpoint intact (useful for recovery tests & Studio UI).
func (s *engineSession) KillResident(ctx context.Context) {
	s.eng.pool.Remove(ctx, s.id)
}

func (s *engineSession) validateCheckpointCompat(ctx context.Context) error {
	target := s.initialResume
	if target == nil {
		target = s.initialFork
	}
	if target == nil {
		return nil
	}
	plan, err := s.spec.Driver.PlanLaunch(ctx, LaunchRequest{
		Spec:   s.spec,
		Resume: s.initialResume,
		Fork:   s.initialFork,
	})
	if err != nil {
		return err
	}
	if target.CompatFingerprint != "" && plan.CompatFingerprint != "" && target.CompatFingerprint != plan.CompatFingerprint {
		return fmt.Errorf("%w: checkpoint compat=%q != current compat=%q",
			ErrCheckpointIncompatible, target.CompatFingerprint, plan.CompatFingerprint)
	}
	if target.WorkDir != "" && target.WorkDir != s.spec.WorkDir {
		return fmt.Errorf("%w: checkpoint workdir=%q != current workdir=%q",
			ErrCheckpointIncompatible, target.WorkDir, s.spec.WorkDir)
	}
	s.lastCompatFP = plan.CompatFingerprint
	return nil
}

func (s *engineSession) ensureMCPEndpointLocked() (*toolgateway.Endpoint, error) {
	if len(s.spec.Tools) == 0 {
		return nil, nil
	}
	if s.mcpEndpoint != nil {
		return s.mcpEndpoint, nil
	}
	specs := make([]toolgateway.ToolSpec, 0, len(s.spec.Tools))
	for _, ht := range s.spec.Tools {
		specs = append(specs, toolgateway.ToolSpec{
			Name:        ht.Name,
			Description: ht.Description,
			InputSchema: ht.InputSchema,
			Timeout:     ht.Timeout,
			Invoke:      ht.Invoke,
		})
	}
	ep, err := s.eng.gateway.Register(specs)
	if err != nil {
		return nil, err
	}
	s.mcpEndpoint = ep
	return ep, nil
}

func (s *engineSession) mergedMCPServersLocked() ([]MCPServerSpec, error) {
	ep, err := s.ensureMCPEndpointLocked()
	if err != nil {
		return nil, err
	}
	servers := make([]MCPServerSpec, 0, len(s.spec.Overlay.MCPServers)+1)
	servers = append(servers, s.spec.Overlay.MCPServers...)
	if ep != nil {
		servers = append(servers, MCPServerSpec{
			Name:      "cliagent_host",
			Transport: "http",
			URL:       ep.URL,
			Headers:   cloneStringMap(ep.Headers),
		})
	}
	return servers, nil
}

// Send begins a new Turn on this Session under single-writer exclusivity.
func (s *engineSession) Send(ctx context.Context, in Input, opts ...TurnOption) (Turn, error) {
	var tcfg turnConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&tcfg)
		}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrSessionClosed
	}
	if s.activeTurn != nil {
		s.mu.Unlock()
		return nil, ErrSessionBusy
	}
	specCopy := s.spec
	caps := s.capabilities
	s.mu.Unlock()

	desc := specCopy.Driver.Descriptor()
	if specCopy.Overlay.ReasoningEffort != "" {
		if err := RequireCapability(desc.ID, caps, CapContextReasoningEffort, nil, "reasoning effort requested"); err != nil {
			return nil, err
		}
	}
	if tcfg.model != "" {
		if err := RequireCapability(desc.ID, caps, CapTurnPerTurnModel, specCopy.AllowDegrade, "per-turn model override requested"); err != nil {
			return nil, err
		}
	}
	if len(tcfg.outputSchema) > 0 {
		if err := RequireCapability(desc.ID, caps, CapTurnOutputSchema, specCopy.AllowDegrade, "structured output schema requested"); err != nil {
			return nil, err
		}
	}

	turnID := "turn-" + uuid.NewString()
	meta := TurnMeta{
		SessionID: s.id,
		TurnID:    turnID,
		DriverID:  desc.ID,
		WorkDir:   specCopy.WorkDir,
		Metadata:  cloneStringMap(specCopy.Metadata),
	}

	runner := TurnRunnerFunc(func(runCtx context.Context, _ TurnMeta, input Input) (Turn, error) {
		return s.startTurnLocked(runCtx, turnID, meta, input, tcfg)
	})
	for i := len(s.eng.middlewares) - 1; i >= 0; i-- {
		runner = s.eng.middlewares[i](runner)
	}
	return runner(ctx, meta, in)
}

func (s *engineSession) startTurnLocked(ctx context.Context, turnID string, meta TurnMeta, in Input, tcfg turnConfig) (Turn, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrSessionClosed
	}
	if s.activeTurn != nil {
		s.mu.Unlock()
		return nil, ErrSessionBusy
	}

	spec := s.spec
	mcpServers, err := s.mergedMCPServersLocked()
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	mcpRouteID := ""
	if s.mcpEndpoint != nil {
		mcpRouteID = s.mcpEndpoint.RouteID
	}

	// Determine effective resume/fork checkpoint for a fresh process launch.
	resumeCP := s.latestCP
	forkCP := s.initialFork
	if forkCP != nil {
		// Fork is consumed once on the first turn.
		resumeCP = nil
	}

	turn := newEngineTurn(s, turnID, meta, spec, in, tcfg, mcpServers, mcpRouteID, resumeCP, forkCP)
	s.activeTurn = turn
	s.mu.Unlock()

	turn.start(ctx)
	return turn, nil
}

func (s *engineSession) finishTurn(turn *engineTurn, res *Result, rp *residentProcess, keepReusable bool) {
	s.mu.Lock()
	if s.activeTurn == turn {
		s.activeTurn = nil
	}
	if res != nil && res.Terminal.Disposition == DispositionReusable && res.Terminal.Checkpoint != nil {
		cp := *res.Terminal.Checkpoint
		s.latestCP = &cp
		s.initialFork = nil
	}
	if rp != nil {
		s.capabilities = rp.capabilities
		s.lastCompatFP = rp.compatFingerprint
		s.lastBootFP = rp.bootFingerprint
	}
	s.mu.Unlock()

	if rp != nil {
		s.eng.pool.Release(s.id, keepReusable && s.spec.Driver.Descriptor().Capabilities.Session.Persistent)
	}
}

// SetModel implements HotController.
func (s *engineSession) SetModel(ctx context.Context, model string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	caps := s.capabilities
	desc := s.spec.Driver.Descriptor()
	allowDegrade := s.spec.AllowDegrade
	s.mu.Unlock()

	if err := RequireCapability(desc.ID, caps, CapContextHotSwitchModel, allowDegrade, "hot-switch model requested"); err != nil {
		return err
	}

	s.eng.pool.mu.Lock()
	rp := s.eng.pool.entries[s.id]
	s.eng.pool.mu.Unlock()
	if rp != nil && rp.bound != nil {
		if hc, ok := rp.bound.(HotControlSession); ok {
			if err := hc.SetModel(ctx, model); err != nil {
				return err
			}
		}
	}

	s.mu.Lock()
	s.spec.Overlay.Model = model
	specCopy := s.spec
	mcpServers, _ := s.mergedMCPServersLocked()
	s.mu.Unlock()

	s.syncResidentBootFingerprint(ctx, rp, specCopy, mcpServers)
	return nil
}

// SetPermissionMode implements HotController.
func (s *engineSession) SetPermissionMode(ctx context.Context, mode PermissionMode) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	caps := s.capabilities
	desc := s.spec.Driver.Descriptor()
	allowDegrade := s.spec.AllowDegrade
	s.mu.Unlock()

	if err := RequireCapability(desc.ID, caps, CapContextHotSwitchPerm, allowDegrade, "hot-switch permission mode requested"); err != nil {
		return err
	}

	s.eng.pool.mu.Lock()
	rp := s.eng.pool.entries[s.id]
	s.eng.pool.mu.Unlock()
	if rp != nil && rp.bound != nil {
		if hc, ok := rp.bound.(HotControlSession); ok {
			if err := hc.SetPermissionMode(ctx, mode); err != nil {
				return err
			}
		}
	}

	s.mu.Lock()
	s.spec.Policy.Mode = mode
	specCopy := s.spec
	mcpServers, _ := s.mergedMCPServersLocked()
	s.mu.Unlock()

	s.syncResidentBootFingerprint(ctx, rp, specCopy, mcpServers)
	return nil
}

// syncResidentBootFingerprint recomputes the expected BootFingerprint after a
// successful in-process hot control switch so the resident process is reused on
// subsequent turns instead of being unnecessarily restarted.
func (s *engineSession) syncResidentBootFingerprint(ctx context.Context, rp *residentProcess, spec AgentSpec, mcpServers []MCPServerSpec) {
	if rp == nil {
		return
	}
	layout := spec.Driver.Layout()
	var mat *MaterializedProfile
	if layout != nil {
		dir, cleanup, err := profile.CreateDedicatedDir(spec.Overlay.ProfileRoot, "cliagent-fp-")
		if err == nil {
			defer func() { _ = cleanup() }()
			if err := profile.CopyBaseLayer(spec.Overlay.BaseProfileDir, dir); err == nil {
				if mp, err := layout.Materialize(ctx, dir, MaterializeRequest{
					WorkDir:    spec.WorkDir,
					Overlay:    spec.Overlay,
					MCPServers: mcpServers,
					Policy:     spec.Policy,
					Sandbox:    spec.Sandbox,
					Auth:       spec.Auth,
				}); err == nil {
					mat = mp
				}
			}
		}
	}
	if plan, err := spec.Driver.PlanLaunch(ctx, LaunchRequest{
		Spec:       spec,
		Profile:    mat,
		MCPServers: mcpServers,
	}); err == nil && plan != nil {
		s.eng.pool.mu.Lock()
		rp.bootFingerprint = plan.BootFingerprint
		s.eng.pool.mu.Unlock()
		s.mu.Lock()
		s.lastBootFP = plan.BootFingerprint
		s.mu.Unlock()
	}
}

// Compact triggers manual context compaction if supported by the driver.
func (s *engineSession) Compact(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	caps := s.capabilities
	desc := s.spec.Driver.Descriptor()
	allowDegrade := s.spec.AllowDegrade
	s.mu.Unlock()

	if err := RequireCapability(desc.ID, caps, CapContextCompact, allowDegrade, "manual compact requested"); err != nil {
		return err
	}

	s.eng.pool.mu.Lock()
	rp := s.eng.pool.entries[s.id]
	s.eng.pool.mu.Unlock()
	if rp != nil && rp.bound != nil {
		if cs, ok := rp.bound.(CompactableSession); ok {
			return cs.Compact(ctx)
		}
	}
	return nil
}

// Close revokes the session's Loopback MCP route, removes any resident process,
// and releases any acquired Lease.
func (s *engineSession) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	active := s.activeTurn
	ep := s.mcpEndpoint
	s.mcpEndpoint = nil
	lease := s.lease
	s.lease = nil
	s.mu.Unlock()

	if active != nil {
		_ = active.Cancel(ctx, CancelHard)
		_, _ = active.Wait(ctx)
	}
	if ep != nil {
		s.eng.gateway.Revoke(ep.RouteID)
	}
	s.eng.pool.Remove(ctx, s.id)

	s.eng.mu.Lock()
	delete(s.eng.sessions, s.id)
	s.eng.mu.Unlock()

	if lease != nil {
		_ = lease.Release(ctx)
	}
	return nil
}

// acquireOrBootProcess reuses a matching resident process from the pool or
// materializes a clean Dedicated Profile, launches the CLI child process,
// performs handshake (emitting StartupPhase events), and binds the session.
func (s *engineSession) acquireOrBootProcess(
	ctx context.Context,
	spec AgentSpec,
	mcpServers []MCPServerSpec,
	resumeCP *Checkpoint,
	forkCP *Checkpoint,
	turnModel string,
	outputSchema json.RawMessage,
	redactor *redact.Redactor,
	onPhase func(StartupPhase, string),
) (rp *residentProcess, reused bool, err error) {
	layout := spec.Driver.Layout()

	// 1. Materialize a clean Dedicated Profile to compute deterministic ConfigHash.
	profileDir, cleanupDir, err := profile.CreateDedicatedDir(spec.Overlay.ProfileRoot, "cliagent-"+spec.Driver.Descriptor().ID+"-")
	if err != nil {
		return nil, false, err
	}
	if err := profile.CopyBaseLayer(spec.Overlay.BaseProfileDir, profileDir); err != nil {
		_ = cleanupDir()
		return nil, false, err
	}

	var matProfile *MaterializedProfile
	if layout != nil {
		matProfile, err = layout.Materialize(ctx, profileDir, MaterializeRequest{
			WorkDir:    spec.WorkDir,
			Overlay:    spec.Overlay,
			MCPServers: mcpServers,
			Policy:     spec.Policy,
			Sandbox:    spec.Sandbox,
			Auth:       spec.Auth,
		})
		if err != nil {
			_ = cleanupDir()
			return nil, false, err
		}
		if matProfile.RootDir == "" {
			matProfile.RootDir = profileDir
		}
		if matProfile.ConfigEnvKey == "" {
			matProfile.ConfigEnvKey = layout.ConfigEnvKey()
		}
		prevCleanup := matProfile.CleanupFunc
		matProfile.CleanupFunc = func() error {
			if prevCleanup != nil {
				_ = prevCleanup()
			}
			return cleanupDir()
		}
	} else {
		hash, _ := profile.HashDir(profileDir)
		matProfile = &MaterializedProfile{
			RootDir:     profileDir,
			ConfigHash:  hash,
			CleanupFunc: cleanupDir,
		}
	}

	// 2. Plan launch (command, whitelisted env, CompatFingerprint, BootFingerprint).
	plan, err := spec.Driver.PlanLaunch(ctx, LaunchRequest{
		Spec:         spec,
		Profile:      matProfile,
		MCPServers:   mcpServers,
		Resume:       resumeCP,
		Fork:         forkCP,
		TurnModel:    turnModel,
		OutputSchema: outputSchema,
	})
	if err != nil {
		_ = matProfile.CleanupFunc()
		return nil, false, err
	}

	// Double-check CompatFingerprint against any Checkpoint being resumed/forked.
	if resumeCP != nil && resumeCP.CompatFingerprint != "" && plan.CompatFingerprint != "" && resumeCP.CompatFingerprint != plan.CompatFingerprint {
		_ = matProfile.CleanupFunc()
		return nil, false, fmt.Errorf("%w: checkpoint compat=%q != plan compat=%q",
			ErrCheckpointIncompatible, resumeCP.CompatFingerprint, plan.CompatFingerprint)
	}

	// 3. Try reusing an existing resident process if BootFingerprint matches.
	if existing, evictedBootFP := s.eng.pool.Acquire(s.id, plan.BootFingerprint); existing != nil {
		// Clean up the temporary probe profile since we're reusing the live process.
		_ = matProfile.CleanupFunc()
		return existing, true, nil
	} else if evictedBootFP != "" {
		safeInvokeHook(func() {
			if s.eng.hooks.OnProcessRestart != nil {
				s.eng.hooks.OnProcessRestart(s.id, evictedBootFP, plan.BootFingerprint)
			}
		})
	}

	// 4. Restore native conversation state from Checkpoint.Data strictly on cold
	// start (never on warm pool reuse) and after ConfigHash calculation.
	restoreTarget := resumeCP
	if forkCP != nil {
		restoreTarget = forkCP
	}
	if restoreTarget != nil && layout != nil {
		if restorer, ok := layout.(CheckpointRestorer); ok {
			if err := restorer.RestoreCheckpoint(ctx, matProfile.RootDir, restoreTarget); err != nil {
				_ = matProfile.CleanupFunc()
				return nil, false, err
			}
		}
	}

	// 5. Spawn fresh local CLI process inside an isolated process group.
	if onPhase != nil {
		onPhase(StartupPhaseSpawn, "spawning local CLI process")
	}
	if plan.Command.WorkDir == "" {
		plan.Command.WorkDir = spec.WorkDir
	}
	localProc, err := proc.Start(proc.Spec{
		Binary:   plan.Command.Binary,
		Args:     plan.Command.Args,
		WorkDir:  plan.Command.WorkDir,
		Env:      plan.Command.Env,
		Redactor: redactor,
	})
	if err != nil {
		_ = matProfile.CleanupFunc()
		return nil, false, err
	}

	if onPhase != nil {
		onPhase(StartupPhaseInitialize, "handshaking with CLI")
	}
	conn, err := spec.Driver.Open(ctx, localProc, OpenRequest{
		Spec:       spec,
		Plan:       plan,
		Profile:    matProfile,
		MCPServers: mcpServers,
		OnPhase:    onPhase,
		Redact:     redactor.String,
	})
	if err != nil {
		_ = localProc.KillGroup(s.eng.killGrace)
		_ = matProfile.CleanupFunc()
		return nil, false, err
	}

	if onPhase != nil {
		onPhase(StartupPhaseBindSession, "binding provider session")
	}
	bound, err := conn.BindSession(ctx, BindSessionRequest{
		SessionID: s.id,
		WorkDir:   spec.WorkDir,
		Spec:      spec,
		Resume:    resumeCP,
		Fork:      forkCP,
	})
	if err != nil {
		_ = conn.Close(context.Background())
		_ = localProc.KillGroup(s.eng.killGrace)
		_ = matProfile.CleanupFunc()
		return nil, false, err
	}

	negCaps := conn.NegotiatedCapabilities()
	mergedCaps := MergeCapabilities(spec.Driver.Descriptor().Capabilities, &negCaps)
	if plan.EffectiveCapabilities != nil {
		mergedCaps = MergeCapabilities(*plan.EffectiveCapabilities, &negCaps)
	}

	if onPhase != nil {
		onPhase(StartupPhaseReady, "CLI session ready")
	}

	fresh := &residentProcess{
		sessionID:         s.id,
		driverID:          spec.Driver.Descriptor().ID,
		compatFingerprint: plan.CompatFingerprint,
		bootFingerprint:   plan.BootFingerprint,
		proc:              localProc,
		conn:              conn,
		bound:             bound,
		profile:           matProfile,
		capabilities:      mergedCaps,
	}
	s.eng.pool.Register(fresh)
	return fresh, false, nil
}
