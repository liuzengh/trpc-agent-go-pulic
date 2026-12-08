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
	"time"
)

// AuthMode selects how explicit credentials are injected for providers that
// distinguish between bearer tokens and API keys (e.g. Claude proxy gateways).
type AuthMode string

const (
	// AuthModeDefault uses the driver's standard explicit credential injection.
	AuthModeDefault AuthMode = ""
	// AuthModeAPIKey injects an explicit API key (e.g. ANTHROPIC_API_KEY / OPENAI_API_KEY).
	AuthModeAPIKey AuthMode = "api_key"
	// AuthModeBearer injects an explicit bearer token (e.g. ANTHROPIC_AUTH_TOKEN).
	AuthModeBearer AuthMode = "bearer"
)

// AuthSpec holds explicit credentials injected into the isolated child process.
// Engine never inherits undeclared host credentials or host OAuth symlinks.
type AuthSpec struct {
	Mode     AuthMode          `json:"mode,omitempty"`
	APIKey   string            `json:"-"`
	Token    string            `json:"-"`
	BaseURL  string            `json:"base_url,omitempty"`
	ExtraEnv map[string]string `json:"-"`
}

// SecretValues returns all non-empty secret strings carried by AuthSpec so the
// redactor can scrub them from diagnostics, stderr, and Failure.Detail.
func (a AuthSpec) SecretValues() []string {
	var out []string
	if a.APIKey != "" {
		out = append(out, a.APIKey)
	}
	if a.Token != "" {
		out = append(out, a.Token)
	}
	for _, v := range a.ExtraEnv {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// SandboxMode controls whether CLI-native command sandboxing is requested.
// By default SandboxNone is used because the outer container/cloud environment
// is already the security boundary.
type SandboxMode string

const (
	SandboxNone          SandboxMode = "none"
	SandboxReadOnly      SandboxMode = "read_only"
	SandboxWorkspaceOnly SandboxMode = "workspace_write"
	SandboxFullAccess    SandboxMode = "danger_full_access"
)

// PermissionMode defines the high-level HITL permission posture for a session.
type PermissionMode string

const (
	PermissionDefault     PermissionMode = "default"
	PermissionSupervised  PermissionMode = "supervised"
	PermissionAcceptEdits PermissionMode = "accept_edits"
	PermissionPlan        PermissionMode = "plan"
	PermissionFullAccess  PermissionMode = "full_access"
)

// SkillRef describes a skill directory or file to project into the dedicated profile.
type SkillRef struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// MCPServerSpec describes an external or loopback MCP server projected into a profile.
type MCPServerSpec struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"` // "http" | "sse" | "stdio"
	URL       string            `json:"url,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
}

// EnvOverlay is the L3 dynamic session overlay materialized into a clean
// Dedicated Profile without mutating host global directories or WorkDir.
type EnvOverlay struct {
	// ReasoningEffort selects a native model effort value. Empty keeps the CLI
	// default. Supported values are model-specific and advertised by Inspect.
	ReasoningEffort    string            `json:"reasoning_effort,omitempty"`
	Model              string            `json:"model,omitempty"`
	SystemPrompt       string            `json:"system_prompt,omitempty"`
	AppendSystemPrompt string            `json:"append_system_prompt,omitempty"`
	Skills             []SkillRef        `json:"skills,omitempty"`
	MCPServers         []MCPServerSpec   `json:"mcp_servers,omitempty"`
	EnvVars            map[string]string `json:"env_vars,omitempty"`
	ProfileRoot        string            `json:"profile_root,omitempty"`
	BaseProfileDir     string            `json:"base_profile_dir,omitempty"`
}

// HostTool is a host-side Go function exposed to the CLI through the local
// Loopback MCP gateway.
type HostTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	// Timeout caps individual tool invocation duration. Zero means long-running
	// wait (SSE keepalive enabled; cancelled when the active turn context ends).
	Timeout time.Duration `json:"timeout,omitempty"`
	Invoke  func(ctx context.Context, args json.RawMessage) (json.RawMessage, error)
}

// AgentSpec defines the full runtime specification for opening a Session or
// running a single Turn. Business metadata must only be placed in Metadata.
type AgentSpec struct {
	Name           string            `json:"name"`
	Driver         Driver            `json:"-"`
	WorkDir        string            `json:"work_dir"`
	Auth           AuthSpec          `json:"auth,omitempty"`
	Overlay        EnvOverlay        `json:"overlay,omitempty"`
	Tools          []HostTool        `json:"-"`
	Policy         Policy            `json:"policy,omitempty"`
	Sandbox        SandboxMode       `json:"sandbox,omitempty"`
	AllowDegrade   []CapabilityKey   `json:"allow_degrade,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	StartupTimeout time.Duration     `json:"startup_timeout,omitempty"`
	ActiveTimeout  time.Duration     `json:"active_timeout,omitempty"`
}

// ContentBlock represents a structured piece of user or assistant input/output.
type ContentBlock struct {
	Type     string `json:"type"` // "text" | "image_url" | "file_ref"
	Text     string `json:"text,omitempty"`
	URL      string `json:"url,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Input represents a user turn payload sent to a Session or Steerer.
type Input struct {
	Text   string            `json:"text,omitempty"`
	Blocks []ContentBlock    `json:"blocks,omitempty"`
	Meta   map[string]string `json:"meta,omitempty"`
}

// PlainText returns the concatenated text representation of the input.
func (in Input) PlainText() string {
	if in.Text != "" {
		return in.Text
	}
	var out string
	for _, b := range in.Blocks {
		if b.Type == "" || b.Type == "text" {
			if out != "" && b.Text != "" {
				out += "\n"
			}
			out += b.Text
		}
	}
	return out
}

// CancelMode distinguishes graceful turn interruption from process-group termination.
type CancelMode string

const (
	CancelSoft CancelMode = "soft"
	CancelHard CancelMode = "hard"
)

// SteerPriority specifies how a mid-turn steer message should be delivered.
type SteerPriority string

const (
	SteerNow   SteerPriority = "now"
	SteerNext  SteerPriority = "next"
	SteerLater SteerPriority = "later"
)

// StartupPhase identifies the current sub-phase during process boot/handshake.
type StartupPhase string

const (
	StartupPhaseSpawn       StartupPhase = "spawn"
	StartupPhaseInitialize  StartupPhase = "initialize"
	StartupPhaseMCP         StartupPhase = "mcp"
	StartupPhaseBindSession StartupPhase = "bind_session"
	StartupPhaseReady       StartupPhase = "ready"
)

// Usage captures token and cost accounting reported during or at the end of a turn.
type Usage struct {
	InputTokens      int64   `json:"input_tokens,omitempty"`
	OutputTokens     int64   `json:"output_tokens,omitempty"`
	CachedTokens     int64   `json:"cached_tokens,omitempty"`
	ReasoningTokens  int64   `json:"reasoning_tokens,omitempty"`
	TotalTokens      int64   `json:"total_tokens,omitempty"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
	ContextWindowMax int64   `json:"context_window_max,omitempty"`
}

// PlanItem represents one step in an agent's current plan/todo list.
type PlanItem struct {
	ID      string `json:"id,omitempty"`
	Content string `json:"content"`
	Status  string `json:"status"` // "pending" | "in_progress" | "completed" | "cancelled"
}

// ToolSource distinguishes CLI-native tool executions from host-injected MCP tools.
type ToolSource string

const (
	ToolSourceCLI     ToolSource = "cli"
	ToolSourceHostMCP ToolSource = "host_mcp"
)

// ToolCallRecord is the reduced summary of a single tool invocation within a turn.
type ToolCallRecord struct {
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Source    ToolSource      `json:"source"`
	Input     json.RawMessage `json:"input,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
	Status    string          `json:"status"` // "running" | "completed" | "failed" | "interrupted" | "cancelled"
	Error     string          `json:"error,omitempty"`
	StartedAt time.Time       `json:"started_at,omitempty"`
	EndedAt   time.Time       `json:"ended_at,omitempty"`
}

// SubagentRecord is the reduced summary of a subagent lifecycle within a turn.
type SubagentRecord struct {
	SubagentID string    `json:"subagent_id"`
	Name       string    `json:"name,omitempty"`
	Status     string    `json:"status"` // "running" | "completed" | "failed" | "interrupted" | "cancelled"
	Summary    string    `json:"summary,omitempty"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	EndedAt    time.Time `json:"ended_at,omitempty"`
}

// DecisionRecord is the reduced summary of a HITL decision request/resolution.
type DecisionRecord struct {
	RequestID   string            `json:"request_id"`
	Kind        DecisionKind      `json:"kind"`
	ToolName    string            `json:"tool_name,omitempty"`
	Title       string            `json:"title,omitempty"`
	Status      string            `json:"status"` // "pending" | "resolved" | "interrupted" | "cancelled" | "timed_out"
	Outcome     DecisionOutcome   `json:"outcome,omitempty"`
	Enforcement EnforcementMode   `json:"enforcement,omitempty"`
	Message     string            `json:"message,omitempty"`
	Answers     map[string]string `json:"answers,omitempty"`
}

// Result is the canonical reduced output of a completed Turn. It is derived
// strictly by reducing the turn's single ordered Event stream.
type Result struct {
	TurnID            string           `json:"turn_id"`
	SessionID         string           `json:"session_id"`
	ProviderSessionID string           `json:"provider_session_id,omitempty"`
	Model             string           `json:"model,omitempty"`
	Text              string           `json:"text,omitempty"`
	Reasoning         string           `json:"reasoning,omitempty"`
	StructuredOutput  json.RawMessage  `json:"structured_output,omitempty"`
	ToolCalls         []ToolCallRecord `json:"tool_calls,omitempty"`
	Subagents         []SubagentRecord `json:"subagents,omitempty"`
	Decisions         []DecisionRecord `json:"decisions,omitempty"`
	Plan              []PlanItem       `json:"plan,omitempty"`
	Usage             Usage            `json:"usage,omitempty"`
	Terminal          TurnTerminal     `json:"terminal"`
	LastSeq           uint64           `json:"last_seq"`
}
