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
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/inspectprobe"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/profile"
)

const (
	DriverID      = "claude"
	ProtocolName  = "claude-stream-json"
	ConfigDirEnv  = "CLAUDE_CONFIG_DIR"
	DefaultBinary = "claude"
)

// Config holds strongly-typed configuration for the native Claude Code driver.
type Config struct {
	// Binary overrides the CLI executable name or absolute path (default "claude").
	Binary string
	// ExtraArgs appends static CLI flags if needed (e.g., enterprise presets).
	ExtraArgs []string
	// DisplayName optionally overrides the human-readable driver name.
	DisplayName string
}

// Driver implements engine.Driver and engine.Inspector for Claude Code's native
// bidirectional NDJSON (`stream-json`) control protocol.
type Driver struct {
	cfg Config
}

// New constructs a stateless, concurrency-safe Claude Code Driver.
func New(cfg Config) *Driver {
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = DefaultBinary
	}
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = "Claude Code"
	}
	return &Driver{cfg: cfg}
}

func staticCapabilities() engine.Capabilities {
	return engine.Capabilities{
		Session: engine.SessionCapabilities{
			Persistent: true,
			Resume:     true,
			Fork:       false,
			Multiplex:  false,
		},
		Turn: engine.TurnCapabilities{
			Steer:        true,
			PriorityNow:  true,
			SoftCancel:   true,
			PerTurnModel: false,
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
			ReasoningEffort:   true,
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

func (d *Driver) Descriptor() engine.DriverDescriptor {
	return engine.DriverDescriptor{
		ID:           DriverID,
		DisplayName:  d.cfg.DisplayName,
		Protocol:     ProtocolName,
		Binary:       d.cfg.Binary,
		Capabilities: staticCapabilities(),
	}
}

func (d *Driver) Layout() engine.EnvLayout {
	return claudeLayout{}
}

type claudeLayout struct{}

func (claudeLayout) ConfigEnvKey() string { return ConfigDirEnv }

// RestoreCheckpoint implements engine.CheckpointRestorer so Claude restores
// native transcript files strictly on cold start (after ConfigHash and only
// when not reusing a resident process from the pool).
func (claudeLayout) RestoreCheckpoint(_ context.Context, profileDir string, cp *engine.Checkpoint) error {
	return restoreSession(profileDir, cp)
}

type claudeMCPFile struct {
	MCPServers map[string]claudeMCPEntry `json:"mcpServers"`
}

type claudeMCPEntry struct {
	Type    string            `json:"type"`
	URL     string            `json:"url,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

func (claudeLayout) Materialize(_ context.Context, profileDir string, req engine.MaterializeRequest) (*engine.MaterializedProfile, error) {
	// Write clean settings.json strictly inside Dedicated CLAUDE_CONFIG_DIR.
	settings := map[string]any{
		"hasCompletedOnboarding": true,
		"theme":                  "dark",
	}
	if req.Overlay.ReasoningEffort != "" {
		settings["effortLevel"] = req.Overlay.ReasoningEffort
	}
	settingsBytes, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := profile.WriteFileAtomic(profileDir, "settings.json", settingsBytes, 0o600); err != nil {
		return nil, err
	}

	// Materialize MCP servers (including the Loopback MCP HostTool server) into
	// an isolated mcp.json inside the dedicated profile.
	if len(req.MCPServers) > 0 {
		mcpCfg := claudeMCPFile{MCPServers: make(map[string]claudeMCPEntry, len(req.MCPServers))}
		for _, srv := range req.MCPServers {
			t := srv.Transport
			if t == "" {
				t = "http"
			}
			mcpCfg.MCPServers[srv.Name] = claudeMCPEntry{
				Type:    t,
				URL:     srv.URL,
				Command: srv.Command,
				Args:    srv.Args,
				Headers: srv.Headers,
				Env:     srv.Env,
			}
		}
		mcpBytes, err := json.MarshalIndent(mcpCfg, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := profile.WriteFileAtomic(profileDir, "mcp.json", mcpBytes, 0o600); err != nil {
			return nil, err
		}
	}

	// Project skills read-only into dedicated profile skills/ directory if specified.
	for _, sk := range req.Overlay.Skills {
		if sk.Name == "" || sk.Path == "" {
			continue
		}
		if err := profile.CopyBaseLayer(sk.Path, filepath.Join(profileDir, "skills", sk.Name)); err != nil {
			return nil, fmt.Errorf("claude: materialize skill %q: %w", sk.Name, err)
		}
	}

	hash, err := profile.HashDir(profileDir)
	if err != nil {
		return nil, err
	}
	return &engine.MaterializedProfile{
		RootDir:      profileDir,
		ConfigEnvKey: ConfigDirEnv,
		ConfigHash:   hash,
	}, nil
}

func (d *Driver) PlanLaunch(_ context.Context, req engine.LaunchRequest) (*engine.LaunchPlan, error) {
	args := []string{
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--replay-user-messages",
		"--permission-prompt-tool", "stdio",
	}

	if req.Spec.Overlay.ReasoningEffort != "" {
		args = append(args, "--effort", req.Spec.Overlay.ReasoningEffort)
	}
	if req.Spec.Overlay.Model != "" {
		args = append(args, "--model", req.Spec.Overlay.Model)
	}
	if perm := mapPermissionMode(req.Spec.Policy.Mode); perm != "" {
		args = append(args, "--permission-mode", perm)
	}
	if req.Spec.Overlay.SystemPrompt != "" {
		args = append(args, "--system-prompt", req.Spec.Overlay.SystemPrompt)
	}
	if req.Spec.Overlay.AppendSystemPrompt != "" {
		args = append(args, "--append-system-prompt", req.Spec.Overlay.AppendSystemPrompt)
	}
	if len(req.OutputSchema) > 0 {
		args = append(args, "--json-schema", string(req.OutputSchema))
	}
	if req.Resume != nil && req.Resume.ProviderSessionID != "" {
		args = append(args, "--resume", req.Resume.ProviderSessionID)
	}
	if req.Profile != nil && len(req.MCPServers) > 0 {
		args = append(args, "--mcp-config", filepath.Join(req.Profile.RootDir, "mcp.json"), "--strict-mcp-config")
	}
	args = append(args, d.cfg.ExtraArgs...)

	explicitEnv := map[string]string{
		"CLAUDE_CODE_SDK_READS_SESSION_STATE": "1",
		"DISABLE_AUTOUPDATER":                 "1",
		"DISABLE_TELEMETRY":                   "1",
	}
	if req.Spec.Auth.BaseURL != "" {
		explicitEnv["ANTHROPIC_BASE_URL"] = req.Spec.Auth.BaseURL
	}
	switch req.Spec.Auth.Mode {
	case engine.AuthModeBearer:
		tok := req.Spec.Auth.Token
		if tok == "" {
			tok = req.Spec.Auth.APIKey
		}
		if tok != "" {
			explicitEnv["ANTHROPIC_AUTH_TOKEN"] = tok
		}
	case engine.AuthModeAPIKey:
		key := req.Spec.Auth.APIKey
		if key == "" {
			key = req.Spec.Auth.Token
		}
		if key != "" {
			explicitEnv["ANTHROPIC_API_KEY"] = key
		}
	default:
		if req.Spec.Auth.Token != "" {
			explicitEnv["ANTHROPIC_AUTH_TOKEN"] = req.Spec.Auth.Token
		}
		if req.Spec.Auth.APIKey != "" {
			explicitEnv["ANTHROPIC_API_KEY"] = req.Spec.Auth.APIKey
		}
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
		ProfileEnvKey: ConfigDirEnv,
		ProfileDir:    profileDir,
		ExplicitEnv:   explicitEnv,
		OverlayEnv:    req.Spec.Overlay.EnvVars,
	})

	compatFP := profile.HashStrings(DriverID, req.Spec.WorkDir, req.Spec.Auth.BaseURL)
	bootFP := profile.HashStrings(compatFP, configHash, req.Spec.Overlay.Model,
		req.Spec.Overlay.SystemPrompt, req.Spec.Overlay.AppendSystemPrompt,
		string(req.Spec.Policy.Mode), string(req.OutputSchema))

	return &engine.LaunchPlan{
		Command: engine.CommandSpec{
			Binary:  d.cfg.Binary,
			Args:    args,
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
		DriverID:     DriverID,
		Protocol:     ProtocolName,
		Capabilities: staticCapabilities(),
		CompatStatus: engine.CompatUnknown,
		Sandbox: engine.SandboxCheck{
			Mode:      sandbox,
			Supported: sandbox == engine.SandboxNone,
		},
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

	if req.Auth.Token != "" || req.Auth.APIKey != "" || len(req.Auth.ExtraEnv) > 0 {
		ready := true
		report.AuthReady = &ready
	}
	if req.ProbeAuth {
		err := inspectprobe.Run(ctx, d, req, func(ctx context.Context, conn engine.Conn) error {
			var err error
			report.Models, err = conn.(*claudeConn).inspectModels(ctx)
			return err
		})
		if err != nil {
			report.Warnings = append(report.Warnings, err.Error())
		}
	}
	return report, nil
}

func mapPermissionMode(mode engine.PermissionMode) string {
	switch mode {
	case engine.PermissionAcceptEdits:
		return "acceptEdits"
	case engine.PermissionPlan:
		return "plan"
	case engine.PermissionFullAccess:
		return "bypassPermissions"
	case engine.PermissionSupervised, engine.PermissionDefault, "":
		return "default"
	default:
		return "default"
	}
}
