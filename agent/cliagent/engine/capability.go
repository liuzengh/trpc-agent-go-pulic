//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package engine

import "fmt"

// EnforcementMode indicates whether permission/HITL enforcement is handled
// natively by the CLI or intercepted at the engine client boundary.
type EnforcementMode string

const (
	EnforcementNative         EnforcementMode = "native"
	EnforcementClientBoundary EnforcementMode = "client-boundary"
)

// CapabilityKey identifies an individual capability for Fail-Closed validation
// and explicit AllowDegrade opt-ins.
type CapabilityKey string

const (
	CapSessionPersistent CapabilityKey = "session.persistent"
	CapSessionResume     CapabilityKey = "session.resume"
	CapSessionFork       CapabilityKey = "session.fork"
	CapSessionMultiplex  CapabilityKey = "session.multiplex"

	CapTurnSteer            CapabilityKey = "turn.steer"
	CapTurnSteerPriorityNow CapabilityKey = "turn.steer.priority_now"
	CapTurnSoftCancel       CapabilityKey = "turn.soft_cancel"
	CapTurnPerTurnModel     CapabilityKey = "turn.per_turn_model"
	CapTurnOutputSchema     CapabilityKey = "turn.output_schema"

	CapApprovalPermission CapabilityKey = "approval.permission"
	CapApprovalPlanReview CapabilityKey = "approval.plan_review"
	CapApprovalQuestion   CapabilityKey = "approval.question"

	CapContextSystemPrompt    CapabilityKey = "context.system_prompt"
	CapContextHotSwitchModel  CapabilityKey = "context.hot_switch_model"
	CapContextHotSwitchPerm   CapabilityKey = "context.hot_switch_permission"
	CapContextCompact         CapabilityKey = "context.compact"
	CapContextReasoningEffort CapabilityKey = "context.reasoning_effort"

	CapToolsHostTools CapabilityKey = "tools.host_tools"
	CapToolsSkills    CapabilityKey = "tools.skills"

	CapPlanningTodo       CapabilityKey = "planning.todo"
	CapPlanningSubagents  CapabilityKey = "planning.subagents"
	CapPlanningBackground CapabilityKey = "planning.background"

	CapInspectModels CapabilityKey = "inspect.models"
	CapInspectQuota  CapabilityKey = "inspect.quota"
)

// Capabilities declares the feature matrix of a Driver (static ceiling merged
// with dynamically negotiated handshake capabilities).
type Capabilities struct {
	Session  SessionCapabilities  `json:"session"`
	Turn     TurnCapabilities     `json:"turn"`
	Approval ApprovalCapabilities `json:"approval"`
	Context  ContextCapabilities  `json:"context"`
	Tools    ToolCapabilities     `json:"tools"`
	Planning PlanningCapabilities `json:"planning"`
	Inspect  InspectCapabilities  `json:"inspect"`
}

type SessionCapabilities struct {
	Persistent bool `json:"persistent"`
	Resume     bool `json:"resume"`
	Fork       bool `json:"fork"`
	Multiplex  bool `json:"multiplex"`
}

type TurnCapabilities struct {
	Steer        bool `json:"steer"`
	PriorityNow  bool `json:"priority_now"`
	SoftCancel   bool `json:"soft_cancel"`
	PerTurnModel bool `json:"per_turn_model"`
	OutputSchema bool `json:"output_schema"`
}

type ApprovalCapabilities struct {
	Permission  bool            `json:"permission"`
	PlanReview  bool            `json:"plan_review"`
	Question    bool            `json:"question"`
	LiveOnly    bool            `json:"live_only"`
	Enforcement EnforcementMode `json:"enforcement,omitempty"`
}

type ContextCapabilities struct {
	// ReasoningEffort allows configuring model effort through EnvOverlay.
	ReasoningEffort   bool `json:"reasoning_effort"`
	SystemPrompt      bool `json:"system_prompt"`
	HotSwitchModel    bool `json:"hot_switch_model"`
	HotSwitchPermMode bool `json:"hot_switch_perm_mode"`
	Compact           bool `json:"compact"`
}

type ToolCapabilities struct {
	HostTools bool `json:"host_tools"`
	Skills    bool `json:"skills"`
}

type PlanningCapabilities struct {
	Todo       bool `json:"todo"`
	Subagents  bool `json:"subagents"`
	Background bool `json:"background"`
}

type InspectCapabilities struct {
	Models bool `json:"models"`
	Quota  bool `json:"quota"`
}

// Has reports whether the specified capability key is supported.
func (c Capabilities) Has(key CapabilityKey) bool {
	switch key {
	case CapSessionPersistent:
		return c.Session.Persistent
	case CapSessionResume:
		return c.Session.Resume
	case CapSessionFork:
		return c.Session.Fork
	case CapSessionMultiplex:
		return c.Session.Multiplex
	case CapTurnSteer:
		return c.Turn.Steer
	case CapTurnSteerPriorityNow:
		return c.Turn.Steer && c.Turn.PriorityNow
	case CapTurnSoftCancel:
		return c.Turn.SoftCancel
	case CapTurnPerTurnModel:
		return c.Turn.PerTurnModel
	case CapTurnOutputSchema:
		return c.Turn.OutputSchema
	case CapApprovalPermission:
		return c.Approval.Permission
	case CapApprovalPlanReview:
		return c.Approval.PlanReview
	case CapApprovalQuestion:
		return c.Approval.Question
	case CapContextSystemPrompt:
		return c.Context.SystemPrompt
	case CapContextHotSwitchModel:
		return c.Context.HotSwitchModel
	case CapContextHotSwitchPerm:
		return c.Context.HotSwitchPermMode
	case CapContextCompact:
		return c.Context.Compact
	case CapContextReasoningEffort:
		return c.Context.ReasoningEffort
	case CapToolsHostTools:
		return c.Tools.HostTools
	case CapToolsSkills:
		return c.Tools.Skills
	case CapPlanningTodo:
		return c.Planning.Todo
	case CapPlanningSubagents:
		return c.Planning.Subagents
	case CapPlanningBackground:
		return c.Planning.Background
	case CapInspectModels:
		return c.Inspect.Models
	case CapInspectQuota:
		return c.Inspect.Quota
	default:
		return false
	}
}

// MergeCapabilities merges a driver's static capabilities with dynamically
// negotiated handshake capabilities. Negotiated capabilities take precedence
// when non-nil; unset enforcement falls back to static enforcement.
func MergeCapabilities(static Capabilities, negotiated *Capabilities) Capabilities {
	if negotiated == nil {
		return static
	}
	merged := *negotiated
	if merged.Approval.Enforcement == "" {
		merged.Approval.Enforcement = static.Approval.Enforcement
	}
	return merged
}

// CapabilityError is returned when a caller requests a feature unsupported by
// the driver and not explicitly exempted in AgentSpec.AllowDegrade.
type CapabilityError struct {
	DriverID   string
	Capability CapabilityKey
	Reason     string
}

func (e *CapabilityError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("engine: driver %q does not support capability %q: %s", e.DriverID, e.Capability, e.Reason)
	}
	return fmt.Sprintf("engine: driver %q does not support capability %q", e.DriverID, e.Capability)
}

// RequireCapability enforces Fail-Closed capability negotiation unless key is
// listed in allowDegrade.
func RequireCapability(driverID string, caps Capabilities, key CapabilityKey, allowDegrade []CapabilityKey, reason string) error {
	if caps.Has(key) {
		return nil
	}
	for _, allowed := range allowDegrade {
		if allowed == key {
			return nil
		}
	}
	return &CapabilityError{
		DriverID:   driverID,
		Capability: key,
		Reason:     reason,
	}
}
