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
	"sort"
	"strings"
	"time"
)

// Reducer maintains the canonical state of a single Turn and enforces Core
// Invariants #1 (single monotonic stream, Reducer(events)==Result), #2 (forced
// closure of dangling tool/subagent/decision items before TurnTerminal), and
// #3 (strict Checkpoint gate on reusable disposition + valid ProviderSessionID).
type Reducer struct {
	turnID            string
	sessionID         string
	driverID          string
	compatFingerprint string
	workDir           string

	nextSeq       uint64
	terminated    bool
	turnStarted   bool
	textBuf       strings.Builder
	reasoningBuf  strings.Builder
	result        Result
	toolIdx       map[string]int
	openTools     map[string]struct{}
	subagentIdx   map[string]int
	openSubagents map[string]struct{}
	decisionIdx   map[string]int
	openDecisions map[string]EnforcementMode
}

// NewReducer constructs a Reducer bound to a Turn's immutable identity.
func NewReducer(turnID, sessionID, driverID, compatFingerprint, workDir string) *Reducer {
	return &Reducer{
		turnID:            turnID,
		sessionID:         sessionID,
		driverID:          driverID,
		compatFingerprint: compatFingerprint,
		workDir:           workDir,
		result: Result{
			TurnID:    turnID,
			SessionID: sessionID,
		},
		toolIdx:       make(map[string]int),
		openTools:     make(map[string]struct{}),
		subagentIdx:   make(map[string]int),
		openSubagents: make(map[string]struct{}),
		decisionIdx:   make(map[string]int),
		openDecisions: make(map[string]EnforcementMode),
	}
}

// TurnStarted reports whether TurnStarted has been observed for this turn.
func (r *Reducer) TurnStarted() bool {
	return r.turnStarted
}

// Terminated reports whether TurnTerminal has already been emitted.
func (r *Reducer) Terminated() bool {
	return r.terminated
}

// OpenDecisionCount returns how many HITL decisions are currently awaiting resolution.
func (r *Reducer) OpenDecisionCount() int {
	return len(r.openDecisions)
}

// Apply ingests one EventPayload, assigns the next strictly monotonic Seq,
// updates internal reduced state, and returns all Events to emit on the stream.
// When payload is TurnTerminal, any dangling ToolCalls, Subagents, or Decisions
// are automatically closed first, and the Checkpoint invariant is enforced.
func (r *Reducer) Apply(now time.Time, payload EventPayload) []Event {
	if payload == nil || r.terminated {
		return nil
	}

	if term, ok := payload.(TurnTerminal); ok {
		return r.finalize(now, term)
	}

	ev := r.wrapEvent(now, payload)
	r.applyNonTerminal(ev)
	return []Event{ev}
}

func (r *Reducer) wrapEvent(now time.Time, payload EventPayload) Event {
	r.nextSeq++
	return Event{
		Seq:       r.nextSeq,
		TurnID:    r.turnID,
		SessionID: r.sessionID,
		Timestamp: now,
		Type:      payload.EventType(),
		Payload:   payload,
	}
}

func (r *Reducer) applyNonTerminal(ev Event) {
	r.result.LastSeq = ev.Seq

	switch p := ev.Payload.(type) {
	case TurnStarted:
		r.turnStarted = true
		if p.ProviderSessionID != "" {
			r.result.ProviderSessionID = p.ProviderSessionID
		}
		if p.Model != "" {
			r.result.Model = p.Model
		}
	case TextDelta:
		r.textBuf.WriteString(p.Delta)
		r.result.Text = r.textBuf.String()
	case ReasoningDelta:
		r.reasoningBuf.WriteString(p.Delta)
		r.result.Reasoning = r.reasoningBuf.String()
	case MessageCompleted:
		if p.Text != "" && r.textBuf.Len() == 0 {
			r.textBuf.WriteString(p.Text)
			r.result.Text = p.Text
		}
		if len(p.StructuredOutput) > 0 {
			r.result.StructuredOutput = append(json.RawMessage(nil), p.StructuredOutput...)
		}
	case ToolCallStarted:
		src := p.Source
		if src == "" {
			src = ToolSourceCLI
		}
		rec := ToolCallRecord{
			CallID:    p.CallID,
			Name:      p.Name,
			Source:    src,
			Input:     cloneRaw(p.Input),
			Status:    "running",
			StartedAt: ev.Timestamp,
		}
		if idx, exists := r.toolIdx[p.CallID]; exists {
			r.result.ToolCalls[idx] = rec
		} else {
			r.toolIdx[p.CallID] = len(r.result.ToolCalls)
			r.result.ToolCalls = append(r.result.ToolCalls, rec)
		}
		r.openTools[p.CallID] = struct{}{}
	case ToolCallUpdated:
		if idx, exists := r.toolIdx[p.CallID]; exists {
			if p.OutputDelta != "" {
				// Preserve streaming output snapshot as JSON string when raw output isn't set yet.
				existing := string(r.result.ToolCalls[idx].Output)
				r.result.ToolCalls[idx].Output = json.RawMessage(existing + p.OutputDelta)
			}
		}
	case ToolCallFinished:
		status := p.Status
		if status == "" {
			if p.Error != "" {
				status = "failed"
			} else {
				status = "completed"
			}
		}
		if idx, exists := r.toolIdx[p.CallID]; exists {
			rec := &r.result.ToolCalls[idx]
			if p.Name != "" && rec.Name == "" {
				rec.Name = p.Name
			}
			if p.Source != "" {
				rec.Source = p.Source
			}
			rec.Status = status
			if len(p.Output) > 0 {
				rec.Output = cloneRaw(p.Output)
			}
			rec.Error = p.Error
			rec.EndedAt = ev.Timestamp
		} else {
			src := p.Source
			if src == "" {
				src = ToolSourceCLI
			}
			r.toolIdx[p.CallID] = len(r.result.ToolCalls)
			r.result.ToolCalls = append(r.result.ToolCalls, ToolCallRecord{
				CallID:  p.CallID,
				Name:    p.Name,
				Source:  src,
				Status:  status,
				Output:  cloneRaw(p.Output),
				Error:   p.Error,
				EndedAt: ev.Timestamp,
			})
		}
		delete(r.openTools, p.CallID)
	case PlanUpdated:
		items := make([]PlanItem, len(p.Items))
		copy(items, p.Items)
		r.result.Plan = items
	case SubagentEvent:
		switch p.Action {
		case "started":
			rec := SubagentRecord{
				SubagentID: p.SubagentID,
				Name:       p.Name,
				Status:     "running",
				Summary:    p.Summary,
				StartedAt:  ev.Timestamp,
			}
			if idx, exists := r.subagentIdx[p.SubagentID]; exists {
				r.result.Subagents[idx] = rec
			} else {
				r.subagentIdx[p.SubagentID] = len(r.result.Subagents)
				r.result.Subagents = append(r.result.Subagents, rec)
			}
			r.openSubagents[p.SubagentID] = struct{}{}
		case "updated":
			if idx, exists := r.subagentIdx[p.SubagentID]; exists {
				if p.Status != "" {
					r.result.Subagents[idx].Status = p.Status
				}
				if p.Summary != "" {
					r.result.Subagents[idx].Summary = p.Summary
				}
			}
		case "finished":
			status := p.Status
			if status == "" {
				status = "completed"
			}
			if idx, exists := r.subagentIdx[p.SubagentID]; exists {
				r.result.Subagents[idx].Status = status
				if p.Summary != "" {
					r.result.Subagents[idx].Summary = p.Summary
				}
				r.result.Subagents[idx].EndedAt = ev.Timestamp
			} else {
				r.subagentIdx[p.SubagentID] = len(r.result.Subagents)
				r.result.Subagents = append(r.result.Subagents, SubagentRecord{
					SubagentID: p.SubagentID,
					Name:       p.Name,
					Status:     status,
					Summary:    p.Summary,
					EndedAt:    ev.Timestamp,
				})
			}
			delete(r.openSubagents, p.SubagentID)
		}
	case DecisionRequested:
		rec := DecisionRecord{
			RequestID:   p.Request.RequestID,
			Kind:        p.Request.Kind,
			ToolName:    p.Request.ToolName,
			Title:       p.Request.Title,
			Status:      "pending",
			Enforcement: p.Enforcement,
		}
		if idx, exists := r.decisionIdx[p.Request.RequestID]; exists {
			r.result.Decisions[idx] = rec
		} else {
			r.decisionIdx[p.Request.RequestID] = len(r.result.Decisions)
			r.result.Decisions = append(r.result.Decisions, rec)
		}
		r.openDecisions[p.Request.RequestID] = p.Enforcement
	case DecisionResolved:
		status := p.Status
		if status == "" {
			status = "resolved"
		}
		if idx, exists := r.decisionIdx[p.RequestID]; exists {
			rec := &r.result.Decisions[idx]
			rec.Status = status
			rec.Outcome = p.Response.Outcome
			rec.Message = p.Response.Message
			if p.Enforcement != "" {
				rec.Enforcement = p.Enforcement
			}
			if len(p.Response.Answers) > 0 {
				rec.Answers = cloneStringMap(p.Response.Answers)
			}
		} else {
			r.decisionIdx[p.RequestID] = len(r.result.Decisions)
			r.result.Decisions = append(r.result.Decisions, DecisionRecord{
				RequestID:   p.RequestID,
				Status:      status,
				Outcome:     p.Response.Outcome,
				Enforcement: p.Enforcement,
				Message:     p.Response.Message,
				Answers:     cloneStringMap(p.Response.Answers),
			})
		}
		delete(r.openDecisions, p.RequestID)
	case UsageUpdated:
		mergeUsage(&r.result.Usage, p.Usage)
	case LLMCallCompleted:
		if p.Model != "" {
			r.result.Model = p.Model
		}
		mergeUsage(&r.result.Usage, p.Usage)
	}
}

func (r *Reducer) finalize(now time.Time, term TurnTerminal) []Event {
	var emitted []Event

	closeStatus := "interrupted"
	if term.Status == TurnStatusCancelled {
		closeStatus = "cancelled"
	}

	// Deterministic closure order for dangling decisions, tool calls, and subagents.
	if len(r.openDecisions) > 0 {
		ids := make([]string, 0, len(r.openDecisions))
		for id := range r.openDecisions {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			enf := r.openDecisions[id]
			ev := r.wrapEvent(now, DecisionResolved{
				RequestID: id,
				Status:    closeStatus,
				Response: DecisionResponse{
					Outcome: DecisionDeny,
					Message: "turn terminated before decision was resolved",
				},
				Enforcement: enf,
			})
			r.applyNonTerminal(ev)
			emitted = append(emitted, ev)
		}
	}

	if len(r.openTools) > 0 {
		ids := make([]string, 0, len(r.openTools))
		for id := range r.openTools {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			idx := r.toolIdx[id]
			rec := r.result.ToolCalls[idx]
			ev := r.wrapEvent(now, ToolCallFinished{
				CallID: id,
				Name:   rec.Name,
				Source: rec.Source,
				Status: closeStatus,
				Error:  "turn terminated while tool call was still running",
			})
			r.applyNonTerminal(ev)
			emitted = append(emitted, ev)
		}
	}

	if len(r.openSubagents) > 0 {
		ids := make([]string, 0, len(r.openSubagents))
		for id := range r.openSubagents {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			idx := r.subagentIdx[id]
			rec := r.result.Subagents[idx]
			ev := r.wrapEvent(now, SubagentEvent{
				SubagentID: id,
				Name:       rec.Name,
				Action:     "finished",
				Status:     closeStatus,
				Summary:    "turn terminated while subagent was still running",
			})
			r.applyNonTerminal(ev)
			emitted = append(emitted, ev)
		}
	}

	// Normalize ProviderSessionID, PromptDropped, Disposition, and Checkpoint gate.
	if term.ProviderSessionID != "" {
		r.result.ProviderSessionID = term.ProviderSessionID
	} else if r.result.ProviderSessionID != "" {
		term.ProviderSessionID = r.result.ProviderSessionID
	}

	if !r.turnStarted && term.Status != TurnStatusCompleted {
		term.PromptDropped = true
	}

	if term.Disposition == "" {
		if term.Status == TurnStatusCompleted {
			term.Disposition = DispositionReusable
		} else {
			term.Disposition = DispositionBroken
		}
	}

	// Core Invariant #3: Checkpoint is non-nil ONLY when Disposition == reusable
	// AND ProviderSessionID is non-empty.
	if term.Disposition == DispositionReusable && term.ProviderSessionID != "" {
		if term.Checkpoint == nil {
			term.Checkpoint = &Checkpoint{
				Version:           checkpointSchemaVersion,
				DriverID:          r.driverID,
				ProviderSessionID: term.ProviderSessionID,
				CompatFingerprint: r.compatFingerprint,
				WorkDir:           r.workDir,
				CreatedAt:         now,
			}
		} else {
			cpCopy := *term.Checkpoint
			if cpCopy.Version == 0 {
				cpCopy.Version = checkpointSchemaVersion
			}
			if cpCopy.DriverID == "" {
				cpCopy.DriverID = r.driverID
			}
			if cpCopy.ProviderSessionID == "" {
				cpCopy.ProviderSessionID = term.ProviderSessionID
			}
			if cpCopy.CompatFingerprint == "" {
				cpCopy.CompatFingerprint = r.compatFingerprint
			}
			if cpCopy.WorkDir == "" {
				cpCopy.WorkDir = r.workDir
			}
			if cpCopy.CreatedAt.IsZero() {
				cpCopy.CreatedAt = now
			}
			term.Checkpoint = &cpCopy
		}
	} else {
		term.Checkpoint = nil
	}

	ev := r.wrapEvent(now, term)
	r.result.LastSeq = ev.Seq
	r.result.Terminal = term
	r.terminated = true
	emitted = append(emitted, ev)
	return emitted
}

// Result returns a deep-enough snapshot of the reduced turn Result.
func (r *Reducer) Result() *Result {
	cp := r.result
	if len(r.result.ToolCalls) > 0 {
		cp.ToolCalls = make([]ToolCallRecord, len(r.result.ToolCalls))
		copy(cp.ToolCalls, r.result.ToolCalls)
	}
	if len(r.result.Subagents) > 0 {
		cp.Subagents = make([]SubagentRecord, len(r.result.Subagents))
		copy(cp.Subagents, r.result.Subagents)
	}
	if len(r.result.Decisions) > 0 {
		cp.Decisions = make([]DecisionRecord, len(r.result.Decisions))
		copy(cp.Decisions, r.result.Decisions)
	}
	if len(r.result.Plan) > 0 {
		cp.Plan = make([]PlanItem, len(r.result.Plan))
		copy(cp.Plan, r.result.Plan)
	}
	if r.result.Terminal.Checkpoint != nil {
		chk := *r.result.Terminal.Checkpoint
		cp.Terminal.Checkpoint = &chk
	}
	if r.result.Terminal.Failure != nil {
		fail := *r.result.Terminal.Failure
		cp.Terminal.Failure = &fail
	}
	return &cp
}

// ReduceEvents replays a recorded Event slice through a fresh Reducer and
// returns the canonical Result. Used to verify Core Invariant #1:
// ReduceEvents(stream) == turn.Wait() result.
func ReduceEvents(events []Event) *Result {
	if len(events) == 0 {
		return &Result{}
	}
	var driverID, compatFP, workDir string
	for _, ev := range events {
		if term, ok := ev.Payload.(TurnTerminal); ok && term.Checkpoint != nil {
			driverID = term.Checkpoint.DriverID
			compatFP = term.Checkpoint.CompatFingerprint
			workDir = term.Checkpoint.WorkDir
			break
		}
	}
	red := NewReducer(events[0].TurnID, events[0].SessionID, driverID, compatFP, workDir)
	for _, ev := range events {
		red.Apply(ev.Timestamp, ev.Payload)
	}
	return red.Result()
}

func mergeUsage(dst *Usage, src Usage) {
	if src.InputTokens > 0 {
		dst.InputTokens = src.InputTokens
	}
	if src.OutputTokens > 0 {
		dst.OutputTokens = src.OutputTokens
	}
	if src.CachedTokens > 0 {
		dst.CachedTokens = src.CachedTokens
	}
	if src.ReasoningTokens > 0 {
		dst.ReasoningTokens = src.ReasoningTokens
	}
	if src.TotalTokens > 0 {
		dst.TotalTokens = src.TotalTokens
	} else if dst.InputTokens+dst.OutputTokens > 0 {
		dst.TotalTokens = dst.InputTokens + dst.OutputTokens
	}
	if src.CostUSD > 0 {
		dst.CostUSD = src.CostUSD
	}
	if src.ContextWindowMax > 0 {
		dst.ContextWindowMax = src.ContextWindowMax
	}
}

func cloneRaw(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	out := make(json.RawMessage, len(b))
	copy(out, b)
	return out
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
