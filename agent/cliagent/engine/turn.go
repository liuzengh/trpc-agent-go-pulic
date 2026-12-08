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
	"errors"
	"fmt"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/redact"
)

type pendingDecision struct {
	req    DecisionRequest
	respCh chan decisionOutcomeMsg
}

type decisionOutcomeMsg struct {
	resp   DecisionResponse
	status string // "resolved" | "timed_out" | "cancelled"
	err    error
}

type engineTurn struct {
	sess       *engineSession
	id         string
	meta       TurnMeta
	spec       AgentSpec
	in         Input
	tcfg       turnConfig
	mcpServers []MCPServerSpec
	mcpRouteID string
	resumeCP   *Checkpoint
	forkCP     *Checkpoint
	redactor   *redact.Redactor

	eventsCh    chan Event
	doneCh      chan struct{}
	activeReady chan struct{}
	readyOnce   sync.Once

	// Serialized non-blocking event pump so emitPayload never races on close
	// and never deadlocks callers that only call Wait() without draining Events().
	pumpMu     sync.Mutex
	pumpCond   *sync.Cond
	pumpQueue  []Event
	pumpClosed bool

	mu           sync.Mutex
	reducer      *Reducer
	rp           *residentProcess
	active       ActiveTurn
	turnCtx      context.Context
	turnCancel   context.CancelFunc
	activeTimer  *pausableTimer
	decisions    map[string]*pendingDecision
	cancelMode   CancelMode
	cancelReq    bool
	timedOut     bool
	startupTimed bool
	result       *Result
	waitErr      error
	closedEvents bool
}

func newEngineTurn(
	sess *engineSession,
	id string,
	meta TurnMeta,
	spec AgentSpec,
	in Input,
	tcfg turnConfig,
	mcpServers []MCPServerSpec,
	mcpRouteID string,
	resumeCP *Checkpoint,
	forkCP *Checkpoint,
) *engineTurn {
	secrets := spec.Auth.SecretValues()
	t := &engineTurn{
		sess:        sess,
		id:          id,
		meta:        meta,
		spec:        spec,
		in:          in,
		tcfg:        tcfg,
		mcpServers:  mcpServers,
		mcpRouteID:  mcpRouteID,
		resumeCP:    resumeCP,
		forkCP:      forkCP,
		redactor:    redact.New(secrets...),
		eventsCh:    make(chan Event, 64),
		doneCh:      make(chan struct{}),
		activeReady: make(chan struct{}),
		decisions:   make(map[string]*pendingDecision),
		reducer:     NewReducer(id, sess.id, spec.Driver.Descriptor().ID, "", spec.WorkDir),
	}
	t.pumpCond = sync.NewCond(&t.pumpMu)
	go t.pumpEvents()
	return t
}

func (t *engineTurn) pumpEvents() {
	defer close(t.eventsCh)
	for {
		t.pumpMu.Lock()
		for len(t.pumpQueue) == 0 && !t.pumpClosed {
			t.pumpCond.Wait()
		}
		if len(t.pumpQueue) == 0 && t.pumpClosed {
			t.pumpMu.Unlock()
			return
		}
		ev := t.pumpQueue[0]
		t.pumpQueue = t.pumpQueue[1:]
		t.pumpMu.Unlock()

		select {
		case t.eventsCh <- ev:
		case <-t.doneCh:
			// If nobody is draining Events() after turn completion, keep delivering
			// only non-blockingly so the pump goroutine never leaks.
			select {
			case t.eventsCh <- ev:
			default:
				return
			}
		}
	}
}

func (t *engineTurn) ID() string           { return t.id }
func (t *engineTurn) Events() <-chan Event { return t.eventsCh }

// Wait blocks until the Turn finishes (or caller ctx cancels).
// Provider/CLI failures are returned inside Result.Terminal.Failure with err == nil.
func (t *engineTurn) Wait(ctx context.Context) (*Result, error) {
	select {
	case <-t.doneCh:
		return t.result, t.waitErr
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Cancel interrupts the turn cleanly (CancelSoft) or kills its entire process
// group (CancelHard).
func (t *engineTurn) Cancel(ctx context.Context, mode CancelMode) error {
	if mode == "" {
		mode = CancelSoft
	}
	t.mu.Lock()
	if t.closedEvents {
		t.mu.Unlock()
		return ErrTurnNotActive
	}
	if mode == CancelSoft {
		caps := t.sess.Capabilities()
		if t.rp != nil {
			caps = t.rp.capabilities
		}
		if err := RequireCapability(t.spec.Driver.Descriptor().ID, caps, CapTurnSoftCancel, t.spec.AllowDegrade, "soft cancel requested"); err != nil {
			t.mu.Unlock()
			return err
		}
	}
	t.cancelReq = true
	t.cancelMode = mode
	active := t.active
	rp := t.rp
	turnCancel := t.turnCancel
	started := t.reducer.TurnStarted()
	t.mu.Unlock()

	safeInvokeHook(func() {
		if t.sess.eng.hooks.OnCancel != nil {
			t.sess.eng.hooks.OnCancel(t.meta, mode)
		}
	})

	// Cancel before TurnStarted always terminates startup immediately and marks PromptDropped.
	if !started || mode == CancelHard {
		if turnCancel != nil {
			turnCancel()
		}
		if active != nil {
			_ = active.Cancel(ctx, CancelHard)
		}
		if rp != nil && rp.proc != nil {
			_ = rp.proc.KillGroup(t.sess.eng.killGrace)
		}
		return nil
	}

	// Soft cancel: ask the driver to interrupt gracefully without killing the process group.
	if active == nil {
		select {
		case <-t.activeReady:
			t.mu.Lock()
			active = t.active
			t.mu.Unlock()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if active != nil {
		return active.Cancel(ctx, CancelSoft)
	}
	if turnCancel != nil {
		turnCancel()
	}
	return nil
}

// Respond implements Responder for Tier-3 suspended HITL adjudication.
func (t *engineTurn) Respond(_ context.Context, requestID string, r DecisionResponse) error {
	t.mu.Lock()
	pd, ok := t.decisions[requestID]
	if ok {
		delete(t.decisions, requestID)
	}
	t.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrDecisionNotFound, requestID)
	}
	select {
	case pd.respCh <- decisionOutcomeMsg{resp: r, status: "resolved"}:
		return nil
	default:
		return ErrDecisionNotFound
	}
}

// Steer implements Steerer with Fail-Closed capability gating.
func (t *engineTurn) Steer(ctx context.Context, in Input, priority SteerPriority) error {
	if priority == "" {
		priority = SteerNext
	}
	t.mu.Lock()
	if t.closedEvents {
		t.mu.Unlock()
		return ErrTurnNotActive
	}
	caps := t.sess.Capabilities()
	if t.rp != nil {
		caps = t.rp.capabilities
	}
	active := t.active
	t.mu.Unlock()

	driverID := t.spec.Driver.Descriptor().ID
	if err := RequireCapability(driverID, caps, CapTurnSteer, t.spec.AllowDegrade, "mid-turn steer requested"); err != nil {
		return err
	}
	if priority == SteerNow {
		if err := RequireCapability(driverID, caps, CapTurnSteerPriorityNow, t.spec.AllowDegrade, "priority=now steer requested"); err != nil {
			return err
		}
	}
	// Wait briefly for StartTurn to assign t.active if an early event triggered Steer.
	if active == nil {
		select {
		case <-t.activeReady:
			t.mu.Lock()
			active = t.active
			t.mu.Unlock()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if active == nil {
		return ErrTurnNotActive
	}
	return active.Steer(ctx, in, priority)
}

func (t *engineTurn) start(parentCtx context.Context) {
	turnCtx, turnCancel := context.WithCancel(parentCtx)
	t.mu.Lock()
	t.turnCtx = turnCtx
	t.turnCancel = turnCancel
	t.mu.Unlock()

	go t.run(turnCtx)
}

func (t *engineTurn) run(turnCtx context.Context) {
	var (
		rp           *residentProcess
		keepReusable bool
	)

	defer func() {
		t.readyOnce.Do(func() { close(t.activeReady) })
		t.mu.Lock()
		if t.activeTimer != nil {
			t.activeTimer.Stop()
		}
		if t.turnCancel != nil {
			t.turnCancel()
		}
		t.mu.Unlock()

		if t.mcpRouteID != "" {
			t.sess.eng.gateway.UnbindTurn(t.mcpRouteID)
		}

		res := t.result
		t.sess.finishTurn(t, res, rp, keepReusable)
		safeInvokeHook(func() {
			if t.sess.eng.hooks.OnTerminal != nil && res != nil {
				t.sess.eng.hooks.OnTerminal(t.meta, res)
			}
		})
		close(t.doneCh)
	}()

	safeInvokeHook(func() {
		if t.sess.eng.hooks.OnTurnStart != nil {
			t.sess.eng.hooks.OnTurnStart(t.meta)
		}
	})

	// 1. Boot or acquire resident process with phased StartupTimeout.
	startupBudget := t.tcfg.startupTimeout
	if startupBudget <= 0 {
		startupBudget = t.spec.StartupTimeout
	}

	bootCtx, bootCancel := context.WithCancel(turnCtx)
	defer bootCancel()

	var startupTimer Timer
	var startupMu sync.Mutex
	var startupExpired bool
	startupStop := make(chan struct{})
	defer close(startupStop)

	if startupBudget > 0 {
		startupTimer = t.sess.eng.clock.NewTimer(startupBudget)
		go func() {
			select {
			case <-startupTimer.C():
				startupMu.Lock()
				startupExpired = true
				startupMu.Unlock()
				t.mu.Lock()
				t.startupTimed = true
				t.mu.Unlock()
				bootCancel()
			case <-startupStop:
				startupTimer.Stop()
			}
		}()
	}

	onPhase := func(phase StartupPhase, msg string) {
		if startupTimer != nil {
			startupTimer.Reset(startupBudget)
		}
		t.emitPayload(StartupPhaseChanged{Phase: phase, Message: msg})
	}

	var (
		reused bool
		err    error
	)
	rp, reused, err = t.sess.acquireOrBootProcess(
		bootCtx,
		t.spec,
		t.mcpServers,
		t.resumeCP,
		t.forkCP,
		t.tcfg.model,
		t.tcfg.outputSchema,
		t.redactor,
		onPhase,
	)
	if startupTimer != nil {
		startupTimer.Stop()
	}

	if err != nil {
		startupMu.Lock()
		wasStartupTimeout := startupExpired
		startupMu.Unlock()
		t.terminateStartupFailure(err, wasStartupTimeout)
		return
	}

	t.mu.Lock()
	t.rp = rp
	// Rebuild/update reducer compatFingerprint now that launch plan succeeded.
	t.reducer.compatFingerprint = rp.compatFingerprint
	t.mu.Unlock()

	// Bind Loopback MCP route to this turn's context & event observer.
	if t.mcpRouteID != "" {
		t.sess.eng.gateway.BindTurn(t.mcpRouteID, turnCtx, &turnToolObserver{turn: t})
	}

	// Start pausable ActiveTimeout if configured.
	activeBudget := t.tcfg.activeTimeout
	if activeBudget <= 0 {
		activeBudget = t.spec.ActiveTimeout
	}
	activeStop := make(chan struct{})
	defer close(activeStop)

	if activeBudget > 0 {
		pt := newPausableTimer(t.sess.eng.clock, activeBudget)
		t.mu.Lock()
		t.activeTimer = pt
		t.mu.Unlock()
		go func() {
			select {
			case <-pt.Expired():
				t.mu.Lock()
				t.timedOut = true
				t.mu.Unlock()
				_ = t.Cancel(context.Background(), CancelHard)
			case <-activeStop:
				pt.Stop()
			}
		}()
	}

	// 2. Start turn on the BoundSession.
	policy := t.spec.Policy
	if t.tcfg.decisionHandler != nil {
		policy.Handler = t.tcfg.decisionHandler
	}
	if t.tcfg.decisionTTL > 0 {
		policy.DecisionTTL = t.tcfg.decisionTTL
	}

	sink := &turnEventSink{
		turn:   t,
		policy: policy,
		rp:     rp,
		reused: reused,
	}

	active, err := rp.bound.StartTurn(turnCtx, StartTurnRequest{
		TurnID:       t.id,
		Input:        t.in,
		Model:        t.tcfg.model,
		OutputSchema: t.tcfg.outputSchema,
		Policy:       policy,
	}, sink)
	if err != nil {
		t.terminateStartupFailure(err, false)
		return
	}

	t.mu.Lock()
	t.active = active
	t.mu.Unlock()
	t.readyOnce.Do(func() { close(t.activeReady) })

	// Wait for the driver turn to complete.
	waitErr := active.Wait(turnCtx)

	t.mu.Lock()
	alreadyTerminated := t.reducer.Terminated()
	wasTimedOut := t.timedOut
	wasCancelled := t.cancelReq
	cancelMode := t.cancelMode
	t.mu.Unlock()

	if !alreadyTerminated {
		term := t.buildFallbackTerminal(waitErr, wasTimedOut, wasCancelled, cancelMode, rp)
		t.emitPayload(term)
	} else {
		// Ensure channel closed and result captured.
		t.finalizeClose()
	}

	res := t.result
	if res != nil && res.Terminal.Disposition == DispositionReusable && rp.conn.Health() == ConnHealthy {
		keepReusable = true
	}
}

func (t *engineTurn) terminateStartupFailure(err error, startupTimeout bool) {
	// Infrastructure / caller capability errors are surfaced both cleanly via
	// TurnTerminal(broken, PromptDropped=true) and waitErr when appropriate.
	var capErr *CapabilityError
	if errors.As(err, &capErr) || errors.Is(err, ErrCheckpointIncompatible) || errors.Is(err, ErrInvalidSpec) {
		t.mu.Lock()
		t.waitErr = err
		t.mu.Unlock()
	}

	kind := FailureProcessCrash
	msg := t.redactor.String(err.Error())
	retryable := false
	status := TurnStatusFailed

	switch {
	case startupTimeout:
		kind = FailureStartupTimeout
		retryable = true
		msg = "CLI startup phase timed out"
	case errors.Is(err, context.Canceled):
		kind = FailureCancelled
		status = TurnStatusCancelled
		msg = "turn cancelled before startup completed"
	case errors.Is(err, context.DeadlineExceeded):
		kind = FailureStartupTimeout
		retryable = true
	}

	t.emitPayload(TurnTerminal{
		Status:        status,
		Disposition:   DispositionBroken,
		PromptDropped: true,
		Failure: &Failure{
			Kind:        kind,
			Retryable:   retryable,
			Disposition: DispositionBroken,
			Message:     msg,
			Detail:      t.redactor.String(err.Error()),
		},
	})
}

func (t *engineTurn) buildFallbackTerminal(waitErr error, timedOut, cancelled bool, mode CancelMode, rp *residentProcess) TurnTerminal {
	stderrDetail := ""
	if rp != nil && rp.proc != nil {
		stderrDetail = rp.proc.RedactedStderr()
	}
	if timedOut {
		return TurnTerminal{
			Status:      TurnStatusCancelled,
			Disposition: DispositionBroken,
			Failure: &Failure{
				Kind:        FailureTimeout,
				Retryable:   true,
				Disposition: DispositionBroken,
				Message:     "turn active execution timeout exceeded",
				Detail:      stderrDetail,
			},
		}
	}
	if cancelled {
		disp := DispositionBroken
		status := TurnStatusCancelled
		if mode == CancelSoft && waitErr == nil {
			disp = DispositionReusable
			status = TurnStatusInterrupted
		}
		var fail *Failure
		if disp == DispositionBroken {
			fail = &Failure{
				Kind:        FailureCancelled,
				Disposition: DispositionBroken,
				Message:     "turn cancelled",
				Detail:      stderrDetail,
			}
		}
		return TurnTerminal{
			Status:            status,
			Disposition:       disp,
			ProviderSessionID: rp.bound.ProviderSessionID(),
			Failure:           fail,
		}
	}
	if waitErr != nil {
		detail := t.redactor.String(waitErr.Error())
		if stderrDetail != "" {
			detail = detail + "\nstderr: " + stderrDetail
		}
		return TurnTerminal{
			Status:      TurnStatusFailed,
			Disposition: DispositionBroken,
			Failure: &Failure{
				Kind:        FailureProcessCrash,
				Retryable:   true,
				Disposition: DispositionBroken,
				Message:     t.redactor.String(waitErr.Error()),
				Detail:      detail,
			},
		}
	}
	return TurnTerminal{
		Status:            TurnStatusCompleted,
		Disposition:       DispositionReusable,
		ProviderSessionID: rp.bound.ProviderSessionID(),
	}
}

func (t *engineTurn) emitPayload(payload EventPayload) {
	// Redact Failure fields if this is a TurnTerminal.
	if term, ok := payload.(TurnTerminal); ok && term.Failure != nil {
		fCopy := *term.Failure
		fCopy.Message = t.redactor.String(fCopy.Message)
		fCopy.Detail = t.redactor.String(fCopy.Detail)
		term.Failure = &fCopy
		payload = term
	}

	t.mu.Lock()
	if t.closedEvents {
		t.mu.Unlock()
		return
	}
	now := t.sess.eng.clock.Now()
	events := t.reducer.Apply(now, payload)
	isTerm := t.reducer.Terminated()
	if isTerm {
		t.result = t.reducer.Result()
		t.closedEvents = true
	}
	taps := t.sess.eng.taps
	t.mu.Unlock()

	for _, ev := range events {
		for _, tap := range taps {
			safeInvokeTap(tap, ev)
		}
	}

	t.pumpMu.Lock()
	if !t.pumpClosed {
		t.pumpQueue = append(t.pumpQueue, events...)
		if isTerm {
			t.pumpClosed = true
		}
		t.pumpCond.Signal()
	}
	t.pumpMu.Unlock()
}

func (t *engineTurn) finalizeClose() {
	t.mu.Lock()
	if !t.closedEvents {
		t.result = t.reducer.Result()
		t.closedEvents = true
	}
	t.mu.Unlock()

	t.pumpMu.Lock()
	if !t.pumpClosed {
		t.pumpClosed = true
		t.pumpCond.Signal()
	}
	t.pumpMu.Unlock()
}

type turnEventSink struct {
	turn   *engineTurn
	policy Policy
	rp     *residentProcess
	reused bool
}

func (s *turnEventSink) Emit(payload EventPayload) {
	if ts, ok := payload.(TurnStarted); ok {
		if ts.PID == 0 && s.rp != nil && s.rp.proc != nil {
			ts.PID = s.rp.proc.PID()
		}
		if !ts.ReusedProcess {
			ts.ReusedProcess = s.reused
		}
		if ts.ProviderSessionID == "" && s.rp != nil && s.rp.bound != nil {
			ts.ProviderSessionID = s.rp.bound.ProviderSessionID()
		}
		payload = ts
	}
	if term, ok := payload.(TurnTerminal); ok {
		if term.ProviderSessionID == "" && s.rp != nil && s.rp.bound != nil {
			term.ProviderSessionID = s.rp.bound.ProviderSessionID()
		}
		payload = term
	}
	s.turn.emitPayload(payload)
}

// RequestDecision runs the strict 3-tier HITL pipeline:
//   - Tier 1: Native CLI policy (if Mode == FullAccess & Kind == Permission & AllowClientEnforcement)
//   - Tier 2: Synchronous DecisionHandler
//   - Tier 3: Suspended Responder.Respond with mandatory Clock-driven TTL
//
// While waiting for Tier-2 or Tier-3 adjudication, ActiveTimeout is paused.
func (s *turnEventSink) RequestDecision(ctx context.Context, req DecisionRequest) (DecisionResponse, error) {
	if req.RequestID == "" {
		req.RequestID = fmt.Sprintf("dec-%d", s.turn.sess.eng.clock.Now().UnixNano())
	}

	enf := EnforcementNative
	if s.rp != nil && s.rp.capabilities.Approval.Enforcement != "" {
		enf = s.rp.capabilities.Approval.Enforcement
	}

	// Tier 1 client-boundary policy auto-allow only when explicitly opted in.
	if req.Kind == DecisionPermission && s.policy.Mode == PermissionFullAccess && s.policy.AllowClientEnforcement {
		resp := DecisionResponse{Outcome: DecisionAllow, Message: "auto-allowed by client-boundary full_access policy"}
		s.turn.emitPayload(DecisionRequested{Request: req, Enforcement: EnforcementClientBoundary})
		s.turn.emitPayload(DecisionResolved{RequestID: req.RequestID, Status: "resolved", Response: resp, Enforcement: EnforcementClientBoundary})
		return resp, nil
	}

	// Pause ActiveTimeout while adjudicating human decision (Core Invariant #5).
	s.turn.mu.Lock()
	pt := s.turn.activeTimer
	s.turn.mu.Unlock()
	if pt != nil {
		pt.Pause()
		defer pt.Resume()
	}

	ttl := s.policy.EffectiveDecisionTTL()
	expiresAt := s.turn.sess.eng.clock.Now().Add(ttl)

	// Register pending decision BEFORE emitting DecisionRequested so a caller
	// reading Events() can immediately invoke Responder.Respond without racing.
	var pd *pendingDecision
	var turnCtx context.Context
	if s.policy.Handler == nil {
		pd = &pendingDecision{
			req:    req,
			respCh: make(chan decisionOutcomeMsg, 1),
		}
		s.turn.mu.Lock()
		s.turn.decisions[req.RequestID] = pd
		turnCtx = s.turn.turnCtx
		s.turn.mu.Unlock()
	}

	s.turn.emitPayload(DecisionRequested{
		Request:     req,
		Enforcement: enf,
		ExpiresAt:   &expiresAt,
	})

	// Tier 2: Synchronous DecisionHandler.
	if s.policy.Handler != nil {
		resp, handled, err := s.policy.Handler(ctx, req)
		if err != nil {
			deny := DecisionResponse{Outcome: DecisionDeny, Message: err.Error()}
			s.turn.emitPayload(DecisionResolved{RequestID: req.RequestID, Status: "resolved", Response: deny, Enforcement: enf})
			return deny, nil
		}
		if handled {
			s.turn.emitPayload(DecisionResolved{RequestID: req.RequestID, Status: "resolved", Response: resp, Enforcement: enf})
			return resp, nil
		}
		// Deferred by Tier-2 handler -> register Tier-3 pending entry now.
		pd = &pendingDecision{
			req:    req,
			respCh: make(chan decisionOutcomeMsg, 1),
		}
		s.turn.mu.Lock()
		s.turn.decisions[req.RequestID] = pd
		turnCtx = s.turn.turnCtx
		s.turn.mu.Unlock()
	}

	// Tier 3: Suspend awaiting Responder.Respond with mandatory TTL timer.
	timer := s.turn.sess.eng.clock.NewTimer(ttl)
	defer timer.Stop()

	select {
	case msg := <-pd.respCh:
		s.turn.emitPayload(DecisionResolved{
			RequestID:   req.RequestID,
			Status:      msg.status,
			Response:    msg.resp,
			Enforcement: enf,
		})
		return msg.resp, msg.err
	case <-timer.C():
		s.turn.mu.Lock()
		delete(s.turn.decisions, req.RequestID)
		s.turn.mu.Unlock()
		deny := DecisionResponse{
			Outcome: DecisionDeny,
			Message: "decision TTL expired; automatically denied",
		}
		s.turn.emitPayload(DecisionResolved{
			RequestID:   req.RequestID,
			Status:      "timed_out",
			Response:    deny,
			Enforcement: enf,
		})
		return deny, nil
	case <-ctx.Done():
		s.turn.mu.Lock()
		delete(s.turn.decisions, req.RequestID)
		s.turn.mu.Unlock()
		return DecisionResponse{Outcome: DecisionDeny, Message: "cancelled"}, ctx.Err()
	case <-turnCtx.Done():
		s.turn.mu.Lock()
		delete(s.turn.decisions, req.RequestID)
		s.turn.mu.Unlock()
		return DecisionResponse{Outcome: DecisionDeny, Message: "turn cancelled"}, turnCtx.Err()
	}
}

type turnToolObserver struct {
	turn *engineTurn
}

func (o *turnToolObserver) OnToolStarted(callID, name string, input json.RawMessage) {
	o.turn.emitPayload(ToolCallStarted{
		CallID: callID,
		Name:   name,
		Source: ToolSourceHostMCP,
		Input:  input,
	})
}

func (o *turnToolObserver) OnToolFinished(callID, name string, output json.RawMessage, errMsg string) {
	status := "completed"
	if errMsg != "" {
		status = "failed"
	}
	o.turn.emitPayload(ToolCallFinished{
		CallID: callID,
		Name:   name,
		Source: ToolSourceHostMCP,
		Status: status,
		Output: output,
		Error:  errMsg,
	})
}
