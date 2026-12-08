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
	"io"
	"time"
)

// Driver is the stateless, concurrency-safe SPI implemented by each CLI provider.
// Provider-specific options must be strongly typed on the driver constructor.
type Driver interface {
	Descriptor() DriverDescriptor
	Layout() EnvLayout
	PlanLaunch(ctx context.Context, req LaunchRequest) (*LaunchPlan, error)
	Open(ctx context.Context, proc ProcIO, req OpenRequest) (Conn, error)
}

// Inspector is an optional (recommended Phase-1) SPI implemented by drivers to
// report binary availability, version compatibility, models, sandbox readiness,
// and quota without mutating active sessions or global config.
type Inspector interface {
	Inspect(ctx context.Context, req InspectRequest) (*InspectReport, error)
}

// DriverDescriptor declares static metadata and the capability ceiling of a Driver.
type DriverDescriptor struct {
	ID           string       `json:"id"`
	DisplayName  string       `json:"display_name,omitempty"`
	Protocol     string       `json:"protocol"` // "claude-stream-json" | "codex-app-server" | "acp" | "fake"
	Binary       string       `json:"binary"`
	Capabilities Capabilities `json:"capabilities"`
}

// MaterializedProfile holds the paths and deterministic hash of a freshly
// prepared Dedicated Profile directory.
type MaterializedProfile struct {
	RootDir      string
	ConfigEnvKey string
	ConfigHash   string
	ExtraEnv     map[string]string
	CleanupFunc  func() error
}

// EnvLayout defines how a Driver projects overlay configuration, MCP servers,
// and skills into an isolated Dedicated Profile directory.
type EnvLayout interface {
	// ConfigEnvKey returns the environment variable pointing the CLI at its
	// isolated profile directory (e.g. CLAUDE_CONFIG_DIR, CODEX_HOME).
	ConfigEnvKey() string
	// Materialize writes driver-specific config files strictly inside profileDir
	// and returns a deterministic ConfigHash plus any extra profile env vars.
	Materialize(ctx context.Context, profileDir string, req MaterializeRequest) (*MaterializedProfile, error)
}

// CheckpointRestorer is an optional SPI implemented by EnvLayout to restore
// driver-owned native conversation state from Checkpoint.Data into a freshly
// materialized Dedicated Profile right before spawning a new CLI process.
// It runs only on cold start / eviction recovery / restart relay / Fork,
// after ConfigHash calculation, and is never invoked on warm pool reuse.
type CheckpointRestorer interface {
	RestoreCheckpoint(ctx context.Context, profileDir string, cp *Checkpoint) error
}

// MaterializeRequest supplies the inputs for Dedicated Profile projection.
type MaterializeRequest struct {
	WorkDir    string
	Overlay    EnvOverlay
	MCPServers []MCPServerSpec
	Policy     Policy
	Sandbox    SandboxMode
	Auth       AuthSpec
}

// CommandSpec describes a local child process invocation.
type CommandSpec struct {
	Binary  string
	Args    []string
	WorkDir string
	Env     []string
}

// LaunchRequest is passed to Driver.PlanLaunch.
type LaunchRequest struct {
	Spec         AgentSpec
	Profile      *MaterializedProfile
	MCPServers   []MCPServerSpec
	Resume       *Checkpoint
	Fork         *Checkpoint
	TurnModel    string
	OutputSchema json.RawMessage
}

// LaunchPlan is returned by Driver.PlanLaunch.
type LaunchPlan struct {
	Command CommandSpec
	// CompatFingerprint determines whether a Checkpoint can be resumed by this
	// session configuration (mismatch => ErrCheckpointIncompatible).
	CompatFingerprint string
	// BootFingerprint determines whether an existing resident process in the
	// pool can be reused (mismatch with matching CompatFingerprint => graceful
	// restart relay carrying the latest healthy Checkpoint).
	BootFingerprint string
	// EffectiveCapabilities may reflect launch-time adjustments before handshake.
	EffectiveCapabilities *Capabilities
}

// OpenRequest carries context for Driver.Open handshake.
type OpenRequest struct {
	Spec       AgentSpec
	Plan       *LaunchPlan
	Profile    *MaterializedProfile
	MCPServers []MCPServerSpec
	OnPhase    func(phase StartupPhase, msg string)
	Redact     func(string) string
}

// ProcIO abstracts the local child process I/O streams and process-group control.
type ProcIO interface {
	PID() int
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
	// RedactedStderr returns a bounded, redacted snapshot of recent stderr output.
	RedactedStderr() string
	Wait() error
	// KillGroup terminates the entire child process group (SIGTERM -> SIGKILL).
	KillGroup(grace time.Duration) error
}

// ConnHealth reports whether a persistent driver connection may be reused.
type ConnHealth int

const (
	ConnHealthy ConnHealth = iota
	ConnRetired
)

// Conn represents an initialized bidirectional protocol connection to one local
// CLI child process.
type Conn interface {
	NegotiatedCapabilities() Capabilities
	Health() ConnHealth
	HasBackgroundWork() bool
	BindSession(ctx context.Context, req BindSessionRequest) (BoundSession, error)
	Close(ctx context.Context) error
}

// BindSessionRequest binds or resumes a logical provider session on a Conn.
type BindSessionRequest struct {
	SessionID string
	WorkDir   string
	Spec      AgentSpec
	Resume    *Checkpoint
	Fork      *Checkpoint
}

// BoundSession represents a provider-side conversation bound to a Conn.
type BoundSession interface {
	ProviderSessionID() string
	StartTurn(ctx context.Context, req StartTurnRequest, sink EventSink) (ActiveTurn, error)
	Close(ctx context.Context) error
}

// HotControlSession is an optional SPI implemented by BoundSession when the
// CLI supports in-process model or permission-mode hot-switching.
type HotControlSession interface {
	SetModel(ctx context.Context, model string) error
	SetPermissionMode(ctx context.Context, mode PermissionMode) error
}

// CompactableSession is an optional SPI for manual context compaction.
type CompactableSession interface {
	Compact(ctx context.Context) error
}

// StartTurnRequest supplies inputs for starting a Turn on a BoundSession.
type StartTurnRequest struct {
	TurnID       string
	Input        Input
	Model        string
	OutputSchema json.RawMessage
	Policy       Policy
}

// EventSink receives canonical payloads from a driver in wire FIFO order.
// Drivers call Emit synchronously on their read loop.
type EventSink interface {
	Emit(payload EventPayload)
	// RequestDecision routes a CLI-originated HITL decision through the engine's
	// 3-tier pipeline (Policy -> Handler -> Responder+TTL) and blocks until
	// resolved, timed out, or ctx is cancelled.
	RequestDecision(ctx context.Context, req DecisionRequest) (DecisionResponse, error)
}

// ActiveTurn represents an in-flight turn on a BoundSession.
type ActiveTurn interface {
	Wait(ctx context.Context) error
	Cancel(ctx context.Context, mode CancelMode) error
	Steer(ctx context.Context, in Input, priority SteerPriority) error
}

// CompatStatus summarizes binary version compatibility against compat/manifest.json.
type CompatStatus string

const (
	CompatSupported CompatStatus = "supported"
	CompatWarn      CompatStatus = "warn"
	CompatBlocked   CompatStatus = "blocked"
	CompatUnknown   CompatStatus = "unknown"
)

// InspectRequest specifies optional probes for Engine.Inspect.
type InspectRequest struct {
	WorkDir    string      `json:"work_dir,omitempty"`
	Auth       AuthSpec    `json:"auth,omitempty"`
	Sandbox    SandboxMode `json:"sandbox,omitempty"`
	ProbeAuth  bool        `json:"probe_auth,omitempty"`
	ProbeQuota bool        `json:"probe_quota,omitempty"`
}

// ModelInfo describes a model advertised by a provider.
type ModelInfo struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	Default     bool   `json:"default,omitempty"`
	// ReasoningEfforts contains only effort values advertised by this model.
	// An empty list means the CLI did not advertise a separate effort selector.
	ReasoningEfforts []string `json:"reasoning_efforts,omitempty"`
	// DefaultReasoningEffort is the CLI-advertised default, when available.
	DefaultReasoningEffort string `json:"default_reasoning_effort,omitempty"`
}

// QuotaInfo reports optional account/provider rate limit status.
type QuotaInfo struct {
	Available bool       `json:"available"`
	Summary   string     `json:"summary,omitempty"`
	ResetAt   *time.Time `json:"reset_at,omitempty"`
}

// SandboxCheck reports whether the requested SandboxMode is usable in this environment.
type SandboxCheck struct {
	Mode      SandboxMode `json:"mode"`
	Supported bool        `json:"supported"`
	Reason    string      `json:"reason,omitempty"`
}

// InspectReport summarizes environment readiness for a Driver.
type InspectReport struct {
	DriverID     string       `json:"driver_id"`
	Protocol     string       `json:"protocol"`
	BinaryPath   string       `json:"binary_path,omitempty"`
	Installed    bool         `json:"installed"`
	Version      string       `json:"version,omitempty"`
	CompatStatus CompatStatus `json:"compat_status"`
	CompatNote   string       `json:"compat_note,omitempty"`
	Capabilities Capabilities `json:"capabilities"`
	Sandbox      SandboxCheck `json:"sandbox"`
	AuthReady    *bool        `json:"auth_ready,omitempty"`
	Models       []ModelInfo  `json:"models,omitempty"`
	Quota        *QuotaInfo   `json:"quota,omitempty"`
	Warnings     []string     `json:"warnings,omitempty"`
	Error        string       `json:"error,omitempty"`
}
