//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package codexappserver holds typed JSON-RPC 2.0 protocol definitions derived
// from `codex app-server generate-json-schema` (codex-cli 0.169.1).
//
//go:generate sh -c "command -v codex >/dev/null && codex app-server generate-json-schema --out ./testdata/schema_snapshot || true"
package codexappserver

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// SchemaVersion records the pinned codex-cli version whose generated JSON
// Schema these types align with.
const SchemaVersion = "0.169.1"

// Client -> Server JSON-RPC method constants.
const (
	MethodInitialize         = "initialize"
	MethodInitialized        = "initialized"
	MethodThreadStart        = "thread/start"
	MethodThreadResume       = "thread/resume"
	MethodThreadFork         = "thread/fork"
	MethodThreadCompactStart = "thread/compact/start"
	MethodTurnStart          = "turn/start"
	MethodTurnInterrupt      = "turn/interrupt"
	MethodTurnSteer          = "turn/steer"
	MethodModelList          = "model/list"
	MethodRateLimitsRead     = "account/rateLimits/read"
)

// Server -> Client Notification method constants.
const (
	NotifTurnStarted               = "turn/started"
	NotifTurnCompleted             = "turn/completed"
	NotifItemStarted               = "item/started"
	NotifItemCompleted             = "item/completed"
	NotifAgentMessageDelta         = "item/agentMessage/delta"
	NotifReasoningTextDelta        = "item/reasoning/textDelta"
	NotifReasoningSummaryTextDelta = "item/reasoning/summaryTextDelta"
	NotifCommandOutputDelta        = "item/commandExecution/outputDelta"
	NotifFileChangeOutputDelta     = "item/fileChange/outputDelta"
	NotifTurnPlanUpdated           = "turn/plan/updated"
	NotifTokenUsageUpdated         = "thread/tokenUsage/updated"
	NotifThreadCompacted           = "thread/compacted"
)

// Server -> Client Request (HITL) method constants.
const (
	ReqCommandExecutionApproval = "item/commandExecution/requestApproval"
	ReqFileChangeApproval       = "item/fileChange/requestApproval"
	ReqPermissionsApproval      = "item/permissions/requestApproval"
	ReqLegacyExecApproval       = "execCommandApproval"
	ReqLegacyApplyPatchApproval = "applyPatchApproval"
	ReqToolRequestUserInput     = "item/tool/requestUserInput"
)

// InitializeParams matches ClientRequest `initialize`.
type InitializeParams struct {
	ClientInfo   ClientInfo          `json:"clientInfo"`
	Capabilities *ClientCapabilities `json:"capabilities,omitempty"`
}

type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type ClientCapabilities struct {
	ExperimentalAPI           bool     `json:"experimentalApi,omitempty"`
	OptOutNotificationMethods []string `json:"optOutNotificationMethods,omitempty"`
}

type InitializeResult struct {
	UserAgent string `json:"userAgent"`
	CodexHome string `json:"codexHome"`
}

type ThreadStartParams struct {
	Cwd                   string `json:"cwd,omitempty"`
	Model                 string `json:"model,omitempty"`
	DeveloperInstructions string `json:"developerInstructions,omitempty"`
	ApprovalPolicy        string `json:"approvalPolicy,omitempty"`
	Sandbox               string `json:"sandbox,omitempty"`
	Ephemeral             bool   `json:"ephemeral,omitempty"`
}

type ThreadResumeParams struct {
	ThreadID              string `json:"threadId"`
	Cwd                   string `json:"cwd,omitempty"`
	Model                 string `json:"model,omitempty"`
	DeveloperInstructions string `json:"developerInstructions,omitempty"`
	ApprovalPolicy        string `json:"approvalPolicy,omitempty"`
	Sandbox               string `json:"sandbox,omitempty"`
}

type ThreadForkParams struct {
	ThreadID              string `json:"threadId"`
	Cwd                   string `json:"cwd,omitempty"`
	Model                 string `json:"model,omitempty"`
	DeveloperInstructions string `json:"developerInstructions,omitempty"`
	ApprovalPolicy        string `json:"approvalPolicy,omitempty"`
	Sandbox               string `json:"sandbox,omitempty"`
}

type ThreadEnvelope struct {
	Thread struct {
		ID string `json:"id"`
	} `json:"thread"`
	Model string `json:"model,omitempty"`
}

type InputItem struct {
	Type string `json:"type"` // "text"
	Text string `json:"text,omitempty"`
}

type TurnStartParams struct {
	Effort         string          `json:"effort,omitempty"`
	ThreadID       string          `json:"threadId"`
	Input          []InputItem     `json:"input"`
	Model          string          `json:"model,omitempty"`
	ApprovalPolicy string          `json:"approvalPolicy,omitempty"`
	OutputSchema   json.RawMessage `json:"outputSchema,omitempty"`
}

type TurnStartResult struct {
	Turn struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"turn"`
}

type TurnInterruptParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type TurnSteerParams struct {
	ThreadID       string      `json:"threadId"`
	ExpectedTurnID string      `json:"expectedTurnId"`
	Input          []InputItem `json:"input"`
}

type ThreadCompactParams struct {
	ThreadID string `json:"threadId"`
}

// SanitizePrompt removes invalid UTF-8 sequences and lone UTF-16 surrogate code
// points (0xD800-0xDFFF) which are known to stall `codex app-server turn/start`.
func SanitizePrompt(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if r >= 0xD800 && r <= 0xDFFF {
			i += size
			continue
		}
		b.WriteRune(r)
		i += size
	}
	return b.String()
}
