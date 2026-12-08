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
	"fmt"
	"os/exec"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/inspectprobe"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/profile"
)

const (
	DriverID      = "codex"
	ProtocolName  = "codex-app-server"
	ConfigDirEnv  = "CODEX_HOME"
	DefaultBinary = "codex"
)

// Config holds strongly-typed configuration for the single-track Codex
// `app-server` driver.
type Config struct {
	Binary      string
	ExtraArgs   []string
	DisplayName string
}

// Driver implements engine.Driver and engine.Inspector strictly over
// `codex app-server --listen stdio://` (including RunOnce).
type Driver struct {
	cfg Config
}

// New constructs a stateless, concurrency-safe Codex app-server Driver.
func New(cfg Config) *Driver {
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = DefaultBinary
	}
	if strings.TrimSpace(cfg.DisplayName) == "" {
		cfg.DisplayName = "Codex CLI"
	}
	return &Driver{cfg: cfg}
}

func staticCapabilities() engine.Capabilities {
	return engine.Capabilities{
		Session: engine.SessionCapabilities{
			Persistent: true,
			Resume:     true,
			Fork:       true,
			Multiplex:  false,
		},
		Turn: engine.TurnCapabilities{
			Steer:        true,
			PriorityNow:  false,
			SoftCancel:   true,
			PerTurnModel: true,
			OutputSchema: true,
		},
		Approval: engine.ApprovalCapabilities{
			Permission:  true,
			PlanReview:  false,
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
			Background: false,
		},
		Inspect: engine.InspectCapabilities{
			Models: true,
			Quota:  true,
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
	return codexLayout{}
}

type codexLayout struct{}

func (codexLayout) ConfigEnvKey() string { return ConfigDirEnv }

// RestoreCheckpoint implements engine.CheckpointRestorer so Codex restores
// per-thread rollout JSONL files into a fresh Dedicated CODEX_HOME strictly on
// cold start (Resume / Fork / eviction recovery), never on warm pool reuse.
func (codexLayout) RestoreCheckpoint(_ context.Context, profileDir string, cp *engine.Checkpoint) error {
	return restoreSession(profileDir, cp)
}

func (codexLayout) Materialize(_ context.Context, profileDir string, req engine.MaterializeRequest) (*engine.MaterializedProfile, error) {
	var toml strings.Builder
	if req.Overlay.ReasoningEffort != "" {
		fmt.Fprintf(&toml, "model_reasoning_effort = %q\n", req.Overlay.ReasoningEffort)
	}
	if req.Overlay.Model != "" {
		fmt.Fprintf(&toml, "model = %q\n", req.Overlay.Model)
	}
	if req.Auth.BaseURL != "" {
		toml.WriteString("\nmodel_provider = \"custom\"\n")
		toml.WriteString("[model_providers.custom]\n")
		toml.WriteString("name = \"custom\"\n")
		fmt.Fprintf(&toml, "base_url = %q\n", req.Auth.BaseURL)
		toml.WriteString("env_key = \"OPENAI_API_KEY\"\n")
		toml.WriteString("wire_api = \"responses\"\n")
	}

	// Materialize Loopback MCP and external MCP servers in CODEX_HOME/config.toml.
	for _, srv := range req.MCPServers {
		name := sanitizeTOMLKey(srv.Name)
		if name == "" {
			continue
		}
		fmt.Fprintf(&toml, "\n[mcp_servers.%s]\n", name)
		if srv.URL != "" {
			fmt.Fprintf(&toml, "url = %q\n", srv.URL)
			if auth, ok := srv.Headers["Authorization"]; ok && strings.HasPrefix(auth, "Bearer ") {
				fmt.Fprintf(&toml, "http_headers = { Authorization = %q }\n", auth)
			}
		} else if srv.Command != "" {
			fmt.Fprintf(&toml, "command = %q\n", srv.Command)
			if len(srv.Args) > 0 {
				rawArgs, _ := json.Marshal(srv.Args)
				fmt.Fprintf(&toml, "args = %s\n", string(rawArgs))
			}
		}
	}

	if err := profile.WriteFileAtomic(profileDir, "config.toml", []byte(toml.String()), 0o600); err != nil {
		return nil, err
	}

	// If an explicit API key is supplied, also write isolated auth.json inside
	// Dedicated CODEX_HOME so codex app-server authenticates without touching host ~/.codex.
	apiKey := req.Auth.APIKey
	if apiKey == "" {
		apiKey = req.Auth.Token
	}
	if apiKey != "" {
		authPayload, err := json.Marshal(map[string]string{
			"OPENAI_API_KEY": apiKey,
		})
		if err != nil {
			return nil, err
		}
		if err := profile.WriteFileAtomic(profileDir, "auth.json", authPayload, 0o600); err != nil {
			return nil, err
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
	args := []string{"app-server", "--listen", "stdio://"}
	args = append(args, d.cfg.ExtraArgs...)

	explicitEnv := map[string]string{}
	apiKey := req.Spec.Auth.APIKey
	if apiKey == "" {
		apiKey = req.Spec.Auth.Token
	}
	if apiKey != "" {
		explicitEnv["OPENAI_API_KEY"] = apiKey
	}
	if req.Spec.Auth.BaseURL != "" {
		explicitEnv["OPENAI_BASE_URL"] = req.Spec.Auth.BaseURL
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
	bootFP := profile.HashStrings(compatFP, configHash, req.Spec.Overlay.SystemPrompt, req.Spec.Overlay.AppendSystemPrompt)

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
	if req.Auth.APIKey != "" || req.Auth.Token != "" || len(req.Auth.ExtraEnv) > 0 {
		ready := true
		report.AuthReady = &ready
	}
	if req.ProbeAuth {
		err := inspectprobe.Run(ctx, d, req, func(ctx context.Context, conn engine.Conn) error {
			var err error
			report.Models, err = conn.(*codexConn).inspectModels(ctx)
			return err
		})
		if err != nil {
			report.Warnings = append(report.Warnings, err.Error())
		}
	}
	return report, nil
}

func mapApprovalPolicy(mode engine.PermissionMode) string {
	switch mode {
	case engine.PermissionFullAccess:
		return "never"
	case engine.PermissionAcceptEdits:
		return "on-failure"
	case engine.PermissionSupervised, engine.PermissionDefault, engine.PermissionPlan, "":
		return "untrusted"
	default:
		return "untrusted"
	}
}

func mapSandboxPolicy(mode engine.SandboxMode) string {
	switch mode {
	case engine.SandboxReadOnly:
		return "read-only"
	case engine.SandboxWorkspaceOnly:
		return "workspace-write"
	case engine.SandboxNone, engine.SandboxFullAccess, "":
		return "danger-full-access"
	default:
		return "danger-full-access"
	}
}

func sanitizeTOMLKey(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
