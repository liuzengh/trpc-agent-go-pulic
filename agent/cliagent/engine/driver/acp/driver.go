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
	"fmt"
	"os/exec"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/inspectprobe"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/profile"
)

const (
	DriverID     = "acp"
	ProtocolName = "acp"
)

// Config holds strongly-typed configuration for the vendor-agnostic ACP driver.
// Per v2 architecture rules, this driver MUST NEVER branch on vendor/agent IDs;
// all differences are negotiated dynamically via ACP initialize capabilities.
type Config struct {
	// DriverID optionally overrides the registered driver ID (default "acp").
	DriverID string
	// DisplayName is a human-readable label (e.g., "Cursor ACP", "CodeBuddy ACP").
	DisplayName string
	// Binary is the executable path or name (e.g., "cursor-agent", "codebuddy", "gemini").
	Binary string
	// Args are the command arguments to launch the CLI in ACP stdio mode
	// (e.g., []string{"acp"} or []string{"--acp"}).
	Args []string
	// ProfileEnvKey optionally isolates the agent's config directory if supported.
	ProfileEnvKey string
	// AuthEnvKey is the explicit credential env var name expected by this ACP CLI
	// (e.g., "CURSOR_API_KEY").
	AuthEnvKey string
}

// Driver implements engine.Driver and engine.Inspector for any standard ACP
// (Agent Client Protocol) CLI over stdio using github.com/coder/acp-go-sdk.
type Driver struct {
	cfg Config
}

// New constructs a stateless, vendor-agnostic ACP Driver.
func New(cfg Config) *Driver {
	if strings.TrimSpace(cfg.DriverID) == "" {
		cfg.DriverID = DriverID
	}
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = "ACP Agent"
	}
	return &Driver{cfg: cfg}
}

func staticCapabilities() engine.Capabilities {
	return engine.Capabilities{
		Session: engine.SessionCapabilities{
			Persistent: true,
			Resume:     true, // Refined dynamically from initialize agentCapabilities.loadSession
			Fork:       false,
			Multiplex:  false,
		},
		Turn: engine.TurnCapabilities{
			Steer:        false,
			PriorityNow:  false,
			SoftCancel:   true,
			PerTurnModel: false,
			OutputSchema: false,
		},
		Approval: engine.ApprovalCapabilities{
			Permission:  true,
			PlanReview:  false,
			Question:    false,
			LiveOnly:    true,
			Enforcement: engine.EnforcementClientBoundary,
		},
		Context: engine.ContextCapabilities{
			SystemPrompt:      false,
			HotSwitchModel:    false,
			HotSwitchPermMode: true,
			Compact:           false,
		},
		Tools: engine.ToolCapabilities{
			HostTools: true, // Refined dynamically from initialize mcpCapabilities.http
			Skills:    false,
		},
		Planning: engine.PlanningCapabilities{
			Todo:       true,
			Subagents:  false,
			Background: false,
		},
		Inspect: engine.InspectCapabilities{
			Models: true,
			Quota:  false,
		},
	}
}

func (d *Driver) Descriptor() engine.DriverDescriptor {
	return engine.DriverDescriptor{
		ID:           d.cfg.DriverID,
		DisplayName:  d.cfg.DisplayName,
		Protocol:     ProtocolName,
		Binary:       d.cfg.Binary,
		Capabilities: staticCapabilities(),
	}
}

func (d *Driver) Layout() engine.EnvLayout {
	return acpLayout{envKey: d.cfg.ProfileEnvKey}
}

type acpLayout struct {
	envKey string
}

func (l acpLayout) ConfigEnvKey() string { return l.envKey }

func (l acpLayout) Materialize(_ context.Context, profileDir string, _ engine.MaterializeRequest) (*engine.MaterializedProfile, error) {
	hash, err := profile.HashDir(profileDir)
	if err != nil {
		return nil, err
	}
	return &engine.MaterializedProfile{
		RootDir:      profileDir,
		ConfigEnvKey: l.envKey,
		ConfigHash:   hash,
	}, nil
}

func (d *Driver) PlanLaunch(_ context.Context, req engine.LaunchRequest) (*engine.LaunchPlan, error) {
	if strings.TrimSpace(d.cfg.Binary) == "" {
		return nil, fmt.Errorf("%w: acp driver requires Binary", engine.ErrInvalidSpec)
	}

	explicitEnv := map[string]string{}
	secret := req.Spec.Auth.APIKey
	if secret == "" {
		secret = req.Spec.Auth.Token
	}
	if secret != "" && d.cfg.AuthEnvKey != "" {
		explicitEnv[d.cfg.AuthEnvKey] = secret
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
		ProfileEnvKey: d.cfg.ProfileEnvKey,
		ProfileDir:    profileDir,
		ExplicitEnv:   explicitEnv,
		OverlayEnv:    req.Spec.Overlay.EnvVars,
	})

	compatFP := profile.HashStrings(d.cfg.DriverID, d.cfg.Binary, req.Spec.WorkDir, req.Spec.Auth.BaseURL)
	bootFP := profile.HashStrings(compatFP, configHash, strings.Join(d.cfg.Args, "\x00"))
	if req.Spec.Overlay.Model != "" {
		bootFP = profile.HashStrings(bootFP, req.Spec.Overlay.Model)
	}

	return &engine.LaunchPlan{
		Command: engine.CommandSpec{
			Binary:  d.cfg.Binary,
			Args:    append([]string(nil), d.cfg.Args...),
			WorkDir: req.Spec.WorkDir,
			Env:     env,
		},
		CompatFingerprint: compatFP,
		BootFingerprint:   bootFP,
	}, nil
}

func (d *Driver) Open(ctx context.Context, proc engine.ProcIO, req engine.OpenRequest) (engine.Conn, error) {
	return openConn(ctx, d, proc, req)
}

func (d *Driver) Inspect(ctx context.Context, req engine.InspectRequest) (*engine.InspectReport, error) {
	sandbox := req.Sandbox
	if sandbox == "" {
		sandbox = engine.SandboxNone
	}
	report := &engine.InspectReport{
		DriverID:     d.cfg.DriverID,
		Protocol:     ProtocolName,
		Capabilities: staticCapabilities(),
		CompatStatus: engine.CompatUnknown,
		Sandbox: engine.SandboxCheck{
			Mode:      sandbox,
			Supported: sandbox == engine.SandboxNone,
		},
	}
	if d.cfg.Binary == "" {
		report.Error = "acp binary not configured"
		return report, nil
	}
	binPath, err := exec.LookPath(d.cfg.Binary)
	if err != nil {
		report.Installed = false
		report.Error = fmt.Sprintf("binary %q not found in PATH", d.cfg.Binary)
		return report, nil
	}
	report.Installed = true
	report.BinaryPath = binPath

	cmd := exec.CommandContext(ctx, binPath, "--version")
	cmd.Env = profile.BuildWhitelistedEnv(profile.EnvOptions{})
	if out, err := cmd.CombinedOutput(); err == nil {
		report.Version = strings.TrimSpace(string(out))
	} else {
		report.Warnings = append(report.Warnings, fmt.Sprintf("--version failed: %v", err))
	}
	if req.Auth.APIKey != "" || req.Auth.Token != "" || len(req.Auth.ExtraEnv) > 0 {
		ready := true
		report.AuthReady = &ready
	}
	if req.ProbeAuth {
		err := inspectprobe.Run(ctx, d, req, func(ctx context.Context, conn engine.Conn) error {
			var err error
			report.Models, err = conn.(*acpConn).inspectModels(ctx)
			return err
		})
		if err != nil {
			report.Warnings = append(report.Warnings, err.Error())
		}
	}
	return report, nil
}
