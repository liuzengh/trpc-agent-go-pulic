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
	"sync"
	"time"
)

// TurnMeta carries read-only turn metadata for middleware and hooks.
type TurnMeta struct {
	SessionID string
	TurnID    string
	DriverID  string
	WorkDir   string
	Metadata  map[string]string
}

// TurnRunnerFunc executes a turn and returns its Turn handle.
type TurnRunnerFunc func(ctx context.Context, meta TurnMeta, in Input) (Turn, error)

// TurnMiddleware wraps turn execution in trpc-go filter style.
type TurnMiddleware func(next TurnRunnerFunc) TurnRunnerFunc

// EventTap observes every canonical Event emitted on a Turn stream.
// Taps are strictly read-only and fail-open (panics are recovered and swallowed).
type EventTap interface {
	OnEvent(ev Event)
}

// EventTapFunc adapts a plain function to EventTap.
type EventTapFunc func(ev Event)

// OnEvent invokes the underlying function.
func (f EventTapFunc) OnEvent(ev Event) {
	if f != nil {
		f(ev)
	}
}

// Hooks provides lightweight lifecycle callbacks (all fail-open).
type Hooks struct {
	OnTurnStart      func(meta TurnMeta)
	OnCancel         func(meta TurnMeta, mode CancelMode)
	OnTerminal       func(meta TurnMeta, res *Result)
	OnProcessRestart func(sessionID, oldBootFP, newBootFP string)
}

func safeInvokeTap(tap EventTap, ev Event) {
	if tap == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	tap.OnEvent(ev)
}

func safeInvokeHook(fn func()) {
	if fn == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	fn()
}

// pausableTimer implements ActiveTimeout that pauses accurately whenever one or
// more HITL decisions are pending, using an injectable Clock (zero time.Sleep).
type pausableTimer struct {
	clock     Clock
	mu        sync.Mutex
	remaining time.Duration
	startedAt time.Time
	pauseRefs int
	timer     Timer
	expired   chan struct{}
	done      chan struct{}
	stopped   bool
}

func newPausableTimer(clock Clock, d time.Duration) *pausableTimer {
	if clock == nil {
		clock = RealClock()
	}
	pt := &pausableTimer{
		clock:     clock,
		remaining: d,
		expired:   make(chan struct{}),
		done:      make(chan struct{}),
	}
	if d <= 0 {
		return pt
	}
	pt.startedAt = clock.Now()
	pt.timer = clock.NewTimer(d)
	go pt.watch(pt.timer)
	return pt
}

func (p *pausableTimer) watch(t Timer) {
	select {
	case <-t.C():
		p.mu.Lock()
		// Ignore stale ticks if paused, reset, or stopped.
		if p.stopped || p.pauseRefs > 0 || p.timer != t {
			p.mu.Unlock()
			return
		}
		p.stopped = true
		close(p.expired)
		p.mu.Unlock()
	case <-p.done:
	}
}

// Expired returns a channel closed when active execution budget reaches zero.
func (p *pausableTimer) Expired() <-chan struct{} {
	return p.expired
}

// Pause increments the pause reference count and freezes remaining active budget.
func (p *pausableTimer) Pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.remaining <= 0 {
		return
	}
	p.pauseRefs++
	if p.pauseRefs == 1 && p.timer != nil {
		p.timer.Stop()
		p.timer = nil
		elapsed := p.clock.Now().Sub(p.startedAt)
		if elapsed > 0 {
			p.remaining -= elapsed
			if p.remaining < 0 {
				p.remaining = 0
			}
		}
	}
}

// Resume decrements the pause reference count and resumes counting down the
// remaining active budget once no HITL decisions remain open.
func (p *pausableTimer) Resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.pauseRefs == 0 {
		return
	}
	p.pauseRefs--
	if p.pauseRefs > 0 {
		return
	}
	if p.remaining <= 0 {
		p.stopped = true
		close(p.expired)
		return
	}
	p.startedAt = p.clock.Now()
	t := p.clock.NewTimer(p.remaining)
	p.timer = t
	go p.watch(t)
}

// Stop releases all timer resources.
func (p *pausableTimer) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.stopped = true
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	close(p.done)
}
