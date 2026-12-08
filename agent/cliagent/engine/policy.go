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

// DefaultDecisionTTL bounds how long a Tier-3 suspended HITL decision may wait
// before the engine automatically denies it to prevent process pool exhaustion.
const DefaultDecisionTTL = 5 * time.Minute

// DecisionKind classifies interactive HITL requests originating from a CLI.
type DecisionKind string

const (
	DecisionPermission DecisionKind = "permission"
	DecisionPlanReview DecisionKind = "plan_review"
	DecisionQuestion   DecisionKind = "question"
)

// DecisionOutcome is the structured resolution of a DecisionRequest.
type DecisionOutcome string

const (
	DecisionAllow DecisionOutcome = "allow"
	DecisionDeny  DecisionOutcome = "deny"
)

// DecisionOption describes a selectable option in an interactive question or
// permission prompt.
type DecisionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// DecisionRequest describes an action, plan, or question requiring adjudication.
type DecisionRequest struct {
	RequestID   string           `json:"request_id"`
	Kind        DecisionKind     `json:"kind"`
	ToolName    string           `json:"tool_name,omitempty"`
	ToolCallID  string           `json:"tool_call_id,omitempty"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Input       json.RawMessage  `json:"input,omitempty"`
	Options     []DecisionOption `json:"options,omitempty"`
	Subagent    string           `json:"subagent,omitempty"`
}

// DecisionResponse conveys the caller's or policy's answer to a DecisionRequest.
type DecisionResponse struct {
	Outcome      DecisionOutcome   `json:"outcome"`
	OptionID     string            `json:"option_id,omitempty"`
	Message      string            `json:"message,omitempty"`
	UpdatedInput json.RawMessage   `json:"updated_input,omitempty"`
	Answers      map[string]string `json:"answers,omitempty"`
	Interrupt    bool              `json:"interrupt,omitempty"`
}

// DecisionHandler is a Tier-2 synchronous callback invoked for incoming HITL
// requests. Returning (resp, true, nil) resolves immediately; returning
// (_, false, nil) defers adjudication to Tier-3 Responder.Respond with TTL.
type DecisionHandler func(ctx context.Context, req DecisionRequest) (DecisionResponse, bool, error)

// Policy configures the 3-tier HITL adjudication pipeline:
//   - Tier 1: Native CLI permission mode (preferred).
//   - Tier 2: Synchronous DecisionHandler.
//   - Tier 3: Suspended Responder.Respond with mandatory DecisionTTL.
type Policy struct {
	Mode PermissionMode `json:"mode,omitempty"`
	// AllowClientEnforcement must be explicitly opted into when a driver lacks
	// native enforcement and the engine mediates approvals at the client boundary.
	AllowClientEnforcement bool            `json:"allow_client_enforcement,omitempty"`
	DecisionTTL            time.Duration   `json:"decision_ttl,omitempty"`
	Handler                DecisionHandler `json:"-"`
}

// EffectiveDecisionTTL returns the configured TTL or DefaultDecisionTTL.
func (p Policy) EffectiveDecisionTTL() time.Duration {
	if p.DecisionTTL > 0 {
		return p.DecisionTTL
	}
	return DefaultDecisionTTL
}
