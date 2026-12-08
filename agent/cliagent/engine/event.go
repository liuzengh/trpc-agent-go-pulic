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
	"encoding/json"
	"time"
)

// Event is a single ordered item on a Turn's canonical event stream.
// Seq is strictly monotonically increasing starting at 1 within a Turn.
type Event struct {
	Seq       uint64       `json:"seq"`
	TurnID    string       `json:"turn_id"`
	SessionID string       `json:"session_id"`
	Timestamp time.Time    `json:"timestamp"`
	Type      string       `json:"type"`
	Payload   EventPayload `json:"payload"`
}

// EventPayload is a sealed union of canonical engine event payloads.
type EventPayload interface {
	EventType() string
	isEventPayload()
}

// TurnStarted marks the moment the driver accepted the user prompt and began
// executing the turn. Failures or cancellations prior to TurnStarted set
// PromptDropped = true on TurnTerminal.
type TurnStarted struct {
	ProviderSessionID string `json:"provider_session_id,omitempty"`
	Model             string `json:"model,omitempty"`
	PID               int    `json:"pid,omitempty"`
	Resumed           bool   `json:"resumed,omitempty"`
	ReusedProcess     bool   `json:"reused_process,omitempty"`
}

func (TurnStarted) EventType() string { return "turn.started" }
func (TurnStarted) isEventPayload()   {}

// StartupPhaseChanged tracks granular process boot/handshake stages so
// StartupTimeout can enforce per-phase budgets.
type StartupPhaseChanged struct {
	Phase   StartupPhase `json:"phase"`
	Message string       `json:"message,omitempty"`
}

func (StartupPhaseChanged) EventType() string { return "startup.phase" }
func (StartupPhaseChanged) isEventPayload()   {}

// TextDelta carries incremental assistant output text.
type TextDelta struct {
	Delta string `json:"delta"`
}

func (TextDelta) EventType() string { return "text.delta" }
func (TextDelta) isEventPayload()   {}

// ReasoningDelta carries incremental assistant reasoning/thinking text.
type ReasoningDelta struct {
	Delta string `json:"delta"`
}

func (ReasoningDelta) EventType() string { return "reasoning.delta" }
func (ReasoningDelta) isEventPayload()   {}

// MessageCompleted signals a completed assistant message snapshot (and optional
// structured JSON output).
type MessageCompleted struct {
	Text             string          `json:"text,omitempty"`
	StructuredOutput json.RawMessage `json:"structured_output,omitempty"`
}

func (MessageCompleted) EventType() string { return "message.completed" }
func (MessageCompleted) isEventPayload()   {}

// ToolCallStarted marks the start of a CLI or host Loopback MCP tool call.
type ToolCallStarted struct {
	CallID string          `json:"call_id"`
	Name   string          `json:"name"`
	Source ToolSource      `json:"source,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
}

func (ToolCallStarted) EventType() string { return "tool_call.started" }
func (ToolCallStarted) isEventPayload()   {}

// ToolCallUpdated streams incremental output or status updates for an active tool call.
type ToolCallUpdated struct {
	CallID      string          `json:"call_id"`
	OutputDelta string          `json:"output_delta,omitempty"`
	InputDelta  string          `json:"input_delta,omitempty"`
	Meta        json.RawMessage `json:"meta,omitempty"`
}

func (ToolCallUpdated) EventType() string { return "tool_call.updated" }
func (ToolCallUpdated) isEventPayload()   {}

// ToolCallFinished marks the completion (or interruption/cancellation) of a tool call.
type ToolCallFinished struct {
	CallID string          `json:"call_id"`
	Name   string          `json:"name,omitempty"`
	Source ToolSource      `json:"source,omitempty"`
	Status string          `json:"status"` // "completed" | "failed" | "interrupted" | "cancelled"
	Output json.RawMessage `json:"output,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func (ToolCallFinished) EventType() string { return "tool_call.finished" }
func (ToolCallFinished) isEventPayload()   {}

// PlanUpdated publishes the agent's updated task/todo plan.
type PlanUpdated struct {
	Items []PlanItem `json:"items"`
}

func (PlanUpdated) EventType() string { return "plan.updated" }
func (PlanUpdated) isEventPayload()   {}

// SubagentEvent tracks nested subagent lifecycle transitions.
type SubagentEvent struct {
	SubagentID string `json:"subagent_id"`
	Name       string `json:"name,omitempty"`
	Action     string `json:"action"` // "started" | "updated" | "finished"
	Status     string `json:"status,omitempty"`
	Summary    string `json:"summary,omitempty"`
}

func (SubagentEvent) EventType() string { return "subagent.event" }
func (SubagentEvent) isEventPayload()   {}

// BackgroundWorkChanged reports asynchronous background task counts so the
// process pool prevents premature idle eviction while background work runs.
type BackgroundWorkChanged struct {
	ActiveCount int    `json:"active_count"`
	Description string `json:"description,omitempty"`
}

func (BackgroundWorkChanged) EventType() string { return "background_work.changed" }
func (BackgroundWorkChanged) isEventPayload()   {}

// DecisionRequested is emitted when a CLI asks for human approval, plan review,
// or answers to interactive questions. ActiveTimeout pauses while any decision
// is open.
type DecisionRequested struct {
	Request     DecisionRequest `json:"request"`
	Enforcement EnforcementMode `json:"enforcement"`
	ExpiresAt   *time.Time      `json:"expires_at,omitempty"`
}

func (DecisionRequested) EventType() string { return "decision.requested" }
func (DecisionRequested) isEventPayload()   {}

// DecisionResolved closes an open DecisionRequested item.
type DecisionResolved struct {
	RequestID   string           `json:"request_id"`
	Status      string           `json:"status"` // "resolved" | "timed_out" | "interrupted" | "cancelled"
	Response    DecisionResponse `json:"response"`
	Enforcement EnforcementMode  `json:"enforcement"`
}

func (DecisionResolved) EventType() string { return "decision.resolved" }
func (DecisionResolved) isEventPayload()   {}

// UsageUpdated reports cumulative or per-step token and cost metrics.
type UsageUpdated struct {
	Usage Usage `json:"usage"`
}

func (UsageUpdated) EventType() string { return "usage.updated" }
func (UsageUpdated) isEventPayload()   {}

// LLMCallCompleted records metadata for an individual model round-trip.
type LLMCallCompleted struct {
	Model      string        `json:"model,omitempty"`
	Usage      Usage         `json:"usage,omitempty"`
	Duration   time.Duration `json:"duration,omitempty"`
	StopReason string        `json:"stop_reason,omitempty"`
}

func (LLMCallCompleted) EventType() string { return "llm_call.completed" }
func (LLMCallCompleted) isEventPayload()   {}

// ContextCompacted signals that the CLI compacted its conversation context.
type ContextCompacted struct {
	Trigger        string `json:"trigger,omitempty"` // "auto" | "manual"
	PreTokens      int64  `json:"pre_tokens,omitempty"`
	PostTokens     int64  `json:"post_tokens,omitempty"`
	SummaryMessage string `json:"summary_message,omitempty"`
}

func (ContextCompacted) EventType() string { return "context.compacted" }
func (ContextCompacted) isEventPayload()   {}

// ExtensionEvent provides a namespaced escape hatch for driver-specific or
// experimental telemetry without polluting canonical core structs.
type ExtensionEvent struct {
	Namespace string          `json:"namespace"`
	Name      string          `json:"name"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

func (ExtensionEvent) EventType() string { return "extension" }
func (ExtensionEvent) isEventPayload()   {}

// TurnTerminal is guaranteed to be the final event of every Turn (emitted
// exactly once right before Events() is closed).
type TurnTerminal struct {
	Status            TurnStatus  `json:"status"`
	Disposition       Disposition `json:"disposition"`
	Checkpoint        *Checkpoint `json:"checkpoint,omitempty"`
	PromptDropped     bool        `json:"prompt_dropped,omitempty"`
	Failure           *Failure    `json:"failure,omitempty"`
	ProviderSessionID string      `json:"provider_session_id,omitempty"`
}

func (TurnTerminal) EventType() string { return "turn.terminal" }
func (TurnTerminal) isEventPayload()   {}
