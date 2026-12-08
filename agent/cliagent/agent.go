//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package cliagent provides the thin trpc-agent-go adapter wrapping
// agent/cliagent/engine as a standard agent.Agent.
package cliagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// Option customizes a cliagent Adapter.
type Option func(*adapterConfig)

type adapterConfig struct {
	description string
	tools       []tool.Tool
	subAgents   []agent.Agent
}

// WithDescription sets agent.Info.Description.
func WithDescription(desc string) Option {
	return func(c *adapterConfig) {
		c.description = desc
	}
}

// WithTools attaches trpc-agent-go tools which are bridged into engine.HostTool
// via FromTools and exposed over the local Loopback MCP gateway.
func WithTools(tools ...tool.Tool) Option {
	return func(c *adapterConfig) {
		c.tools = append(c.tools, tools...)
	}
}

// WithSubAgents registers sub-agents exposed via agent.Agent.SubAgents.
func WithSubAgents(subAgents ...agent.Agent) Option {
	return func(c *adapterConfig) {
		c.subAgents = append(c.subAgents, subAgents...)
	}
}

type pendingHITL struct {
	turn      engine.Turn
	requestID string
	events    <-chan engine.Event
	textBuf   *strings.Builder
}

// Agent wraps an *engine.Engine and base engine.AgentSpec as a trpc-agent-go agent.Agent.
type Agent struct {
	eng         *engine.Engine
	spec        engine.AgentSpec
	description string
	tools       []tool.Tool
	subAgents   []agent.Agent

	mu       sync.Mutex
	sessions map[string]engine.Session
	pending  map[string]*pendingHITL
}

var _ agent.Agent = (*Agent)(nil)

// New creates a thin trpc-agent-go agent.Agent backed by eng.
// Callers own eng's lifecycle and should call eng.Close on service shutdown.
func New(eng *engine.Engine, spec engine.AgentSpec, opts ...Option) (*Agent, error) {
	if eng == nil {
		return nil, errors.New("cliagent: engine is nil")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, errors.New("cliagent: spec.Name is required")
	}
	var cfg adapterConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if len(cfg.tools) > 0 {
		spec.Tools = append(spec.Tools, FromTools(cfg.tools...)...)
	}
	return &Agent{
		eng:         eng,
		spec:        spec,
		description: cfg.description,
		tools:       cfg.tools,
		subAgents:   cfg.subAgents,
		sessions:    make(map[string]engine.Session),
		pending:     make(map[string]*pendingHITL),
	}, nil
}

func (a *Agent) Info() agent.Info {
	return agent.Info{
		Name:        a.spec.Name,
		Description: a.description,
	}
}

func (a *Agent) Tools() []tool.Tool {
	return append([]tool.Tool(nil), a.tools...)
}

func (a *Agent) SubAgents() []agent.Agent {
	return append([]agent.Agent(nil), a.subAgents...)
}

func (a *Agent) FindSubAgent(name string) agent.Agent {
	for _, sub := range a.subAgents {
		if sub != nil && sub.Info().Name == name {
			return sub
		}
	}
	return nil
}

// CloseSessions closes all cached engine.Session handles opened by this adapter.
func (a *Agent) CloseSessions(ctx context.Context) error {
	a.mu.Lock()
	sessions := make([]engine.Session, 0, len(a.sessions))
	for k, s := range a.sessions {
		sessions = append(sessions, s)
		delete(a.sessions, k)
	}
	a.pending = make(map[string]*pendingHITL)
	a.mu.Unlock()

	for _, s := range sessions {
		_ = s.Close(ctx)
	}
	return nil
}

// Run implements agent.Agent.
// It restores any persisted Checkpoint from inv.Session.State, resumes an
// awaiting Tier-3 HITL decision when a pending turn exists for this session,
// streams canonical engine.Event projections as *event.Event, and persists
// reusable Checkpoints back via Event.StateDelta.
func (a *Agent) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	if inv == nil {
		return nil, errors.New("cliagent: invocation is nil")
	}
	if inv.Session == nil || inv.Session.ID == "" {
		return nil, errors.New("cliagent: invocation session with non-empty ID is required")
	}

	out := make(chan *event.Event, 32)
	runCtx := agent.CloneContext(ctx)

	// Check if this invocation is a user reply resuming a suspended Tier-3 HITL turn.
	a.mu.Lock()
	pend := a.pending[inv.Session.ID]
	if pend != nil {
		delete(a.pending, inv.Session.ID)
	}
	a.mu.Unlock()

	if pend != nil {
		go a.resumePendingHITL(runCtx, inv, pend, out)
		return out, nil
	}

	go a.runFreshTurn(runCtx, inv, out)
	return out, nil
}

func (a *Agent) getOrOpenSession(ctx context.Context, inv *agent.Invocation) (engine.Session, error) {
	sessID := inv.Session.ID
	a.mu.Lock()
	existing := a.sessions[sessID]
	a.mu.Unlock()
	if existing != nil {
		return existing, nil
	}

	opts := []engine.SessionOption{engine.WithSessionID(sessID)}
	if rawCP, ok := inv.Session.GetState(CheckpointStateKey(a.spec.Name)); ok && len(rawCP) > 0 {
		if cp, err := engine.UnmarshalCheckpoint(rawCP); err == nil {
			opts = append(opts, engine.Resume(cp))
		}
	}

	sess, err := a.eng.OpenSession(ctx, a.spec, opts...)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	a.sessions[sessID] = sess
	a.mu.Unlock()
	return sess, nil
}

func (a *Agent) runFreshTurn(ctx context.Context, inv *agent.Invocation, out chan<- *event.Event) {
	defer close(out)

	sess, err := a.getOrOpenSession(ctx, inv)
	if err != nil {
		emitAdapterError(ctx, inv, a.spec.Name, out, err)
		return
	}

	turnCtx := ctx
	if a.spec.Policy.Handler == nil {
		// Allow Tier-3 suspended HITL turns to outlive the suspending Runner.Run
		// invocation until the user replies via AwaitUserReply (bounded by DecisionTTL).
		turnCtx = context.WithoutCancel(ctx)
	}
	turn, err := sess.Send(turnCtx, engine.Input{Text: inv.Message.Content})
	if err != nil {
		emitAdapterError(ctx, inv, a.spec.Name, out, err)
		return
	}

	a.pumpTurnEvents(ctx, inv, turn, turn.Events(), &strings.Builder{}, out)
}

func (a *Agent) resumePendingHITL(ctx context.Context, inv *agent.Invocation, pend *pendingHITL, out chan<- *event.Event) {
	defer close(out)

	resp := parseUserDecisionReply(inv.Message.Content)
	responder, ok := pend.turn.(engine.Responder)
	if !ok {
		emitAdapterError(ctx, inv, a.spec.Name, out, errors.New("cliagent: pending turn does not implement Responder"))
		return
	}
	if err := responder.Respond(ctx, pend.requestID, resp); err != nil {
		emitAdapterError(ctx, inv, a.spec.Name, out, err)
		return
	}

	a.pumpTurnEvents(ctx, inv, pend.turn, pend.events, pend.textBuf, out)
}

func (a *Agent) pumpTurnEvents(
	ctx context.Context,
	inv *agent.Invocation,
	turn engine.Turn,
	events <-chan engine.Event,
	textBuf *strings.Builder,
	out chan<- *event.Event,
) {
	for ev := range events {
		if td, ok := ev.Payload.(engine.TextDelta); ok {
			textBuf.WriteString(td.Delta)
		}

		// Suspend-resume Tier-3 HITL via agent.MarkAwaitingUserReply when no
		// synchronous Policy.Handler is installed.
		if dr, ok := ev.Payload.(engine.DecisionRequested); ok && a.spec.Policy.Handler == nil {
			a.mu.Lock()
			a.pending[inv.Session.ID] = &pendingHITL{
				turn:      turn,
				requestID: dr.Request.RequestID,
				events:    events,
				textBuf:   textBuf,
			}
			a.mu.Unlock()

			_ = agent.MarkAwaitingUserReply(inv)
			promptEvt := event.NewResponseEvent(inv.InvocationID, a.spec.Name, &model.Response{
				Object: model.ObjectTypeChatCompletion,
				Done:   true,
				Choices: []model.Choice{{
					Index: 0,
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: fmt.Sprintf("Approval required (%s): %s. Reply 'allow' or 'deny'.", dr.Request.ToolName, dr.Request.Title),
					},
				}},
			})
			attachExtension(promptEvt, "cliagent.decision_requested", dr)
			_ = event.EmitEvent(ctx, out, promptEvt)
			return
		}

		projected := ProjectEvent(inv.InvocationID, a.spec.Name, ev, textBuf.String())
		if projected != nil {
			_ = event.EmitEvent(ctx, out, projected)
		}
	}
	_, _ = turn.Wait(ctx)
}

func parseUserDecisionReply(reply string) engine.DecisionResponse {
	lower := strings.ToLower(strings.TrimSpace(reply))
	switch {
	case lower == "allow" || lower == "yes" || lower == "y" || lower == "approve" || strings.HasPrefix(lower, "allow "):
		return engine.DecisionResponse{Outcome: engine.DecisionAllow, Message: reply}
	default:
		return engine.DecisionResponse{Outcome: engine.DecisionDeny, Message: reply}
	}
}

func emitAdapterError(ctx context.Context, inv *agent.Invocation, author string, out chan<- *event.Event, err error) {
	evt := event.NewResponseEvent(inv.InvocationID, author, &model.Response{
		Object: model.ObjectTypeError,
		Done:   true,
		Error: &model.ResponseError{
			Type:    model.ErrorTypeRunError,
			Message: err.Error(),
		},
	})
	_ = event.EmitEvent(ctx, out, evt)
}
