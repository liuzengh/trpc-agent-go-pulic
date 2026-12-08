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
	"errors"
	"fmt"
	"time"
)

// Infrastructure and caller error sentinels. Provider/CLI-side failures are
// reported inside Result.Terminal.Failure instead of as Go errors from Wait().
var (
	ErrInvalidSpec            = errors.New("engine: invalid agent spec")
	ErrCheckpointIncompatible = errors.New("engine: checkpoint incompatible with current session spec")
	ErrSessionClosed          = errors.New("engine: session closed")
	ErrSessionBusy            = errors.New("engine: session already has an active turn")
	ErrLeaseConflict          = errors.New("engine: session lease held by another owner")
	ErrTurnNotActive          = errors.New("engine: turn is no longer active")
	ErrDecisionNotFound       = errors.New("engine: pending decision request not found")
	ErrEngineClosed           = errors.New("engine: engine closed")
)

// TurnStatus describes the final lifecycle outcome of a Turn.
type TurnStatus string

const (
	TurnStatusCompleted   TurnStatus = "completed"
	TurnStatusInterrupted TurnStatus = "interrupted"
	TurnStatusCancelled   TurnStatus = "cancelled"
	TurnStatusFailed      TurnStatus = "failed"
)

// Disposition declares whether the underlying provider session remains healthy
// and reusable for subsequent turns / checkpoint emission.
type Disposition string

const (
	DispositionReusable Disposition = "reusable"
	DispositionBroken   Disposition = "broken"
)

// FailureKind is a closed taxonomy for provider/CLI-side turn failures.
type FailureKind string

const (
	FailureAuth           FailureKind = "auth"
	FailureRateLimit      FailureKind = "rate_limit"
	FailureUsageLimit     FailureKind = "usage_limit"
	FailureProtocol       FailureKind = "protocol"
	FailureProcessCrash   FailureKind = "process_crash"
	FailureTimeout        FailureKind = "timeout"
	FailureStartupTimeout FailureKind = "startup_timeout"
	FailureCancelled      FailureKind = "cancelled"
	FailureSandbox        FailureKind = "sandbox"
	FailureInvalidRequest FailureKind = "invalid_request"
	FailureInternal       FailureKind = "internal"
)

// Failure captures structured, redacted provider/CLI failure diagnostics.
type Failure struct {
	Kind        FailureKind `json:"kind"`
	Retryable   bool        `json:"retryable"`
	Disposition Disposition `json:"disposition"`
	ResetAt     *time.Time  `json:"reset_at,omitempty"`
	Code        string      `json:"code,omitempty"`
	Message     string      `json:"message"`
	Detail      string      `json:"detail,omitempty"`
}

func (f *Failure) String() string {
	if f == nil {
		return ""
	}
	if f.Code != "" {
		return fmt.Sprintf("%s (%s): %s", f.Kind, f.Code, f.Message)
	}
	return fmt.Sprintf("%s: %s", f.Kind, f.Message)
}
