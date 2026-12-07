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
	"sort"
	"sync"
	"time"
)

// Clock abstracts wall-clock time and timers so timeouts, HITL decision TTLs,
// idle pool eviction, and lease renewals can be tested deterministically
// without time.Sleep.
type Clock interface {
	Now() time.Time
	NewTimer(d time.Duration) Timer
}

// Timer is the minimal subset of time.Timer required by engine components.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(d time.Duration) bool
}

// RealClock returns a Clock backed by the standard time package.
func RealClock() Clock {
	return realClock{}
}

type realClock struct{}

func (realClock) Now() time.Time {
	return time.Now()
}

func (realClock) NewTimer(d time.Duration) Timer {
	return &realTimer{t: time.NewTimer(d)}
}

type realTimer struct {
	t *time.Timer
}

func (r *realTimer) C() <-chan time.Time        { return r.t.C }
func (r *realTimer) Stop() bool                 { return r.t.Stop() }
func (r *realTimer) Reset(d time.Duration) bool { return r.t.Reset(d) }

// FakeClock is a concurrency-safe virtual clock for deterministic offline tests.
type FakeClock struct {
	mu      sync.Mutex
	now     time.Time
	nextID  uint64
	timers  []*fakeTimer
	waiters []fakeWaiter
}

type fakeWaiter struct {
	minCount int
	ch       chan struct{}
}

// NewFakeClock creates a FakeClock anchored at start.
func NewFakeClock(start time.Time) *FakeClock {
	return &FakeClock{now: start}
}

// Now returns the current virtual time.
func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// NewTimer creates a virtual Timer that fires when Advance reaches Now()+d.
// A non-positive duration fires immediately.
func (c *FakeClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.nextID++
	ft := &fakeTimer{
		id:       c.nextID,
		clock:    c,
		ch:       make(chan time.Time, 1),
		deadline: c.now.Add(d),
	}
	if d <= 0 {
		ft.ch <- c.now
		ft.active = false
		return ft
	}
	ft.active = true
	c.timers = append(c.timers, ft)
	c.notifyWaitersLocked()
	return ft
}

// Advance moves the virtual clock forward by d (must be >= 0) and fires every
// active timer whose deadline is <= the new virtual time in chronological order.
func (c *FakeClock) Advance(d time.Duration) {
	if d < 0 {
		panic("engine: FakeClock.Advance requires non-negative duration")
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	target := c.now.Add(d)
	var due []*fakeTimer
	remaining := c.timers[:0]
	for _, ft := range c.timers {
		if !ft.active {
			continue
		}
		if !ft.deadline.After(target) {
			ft.active = false
			due = append(due, ft)
		} else {
			remaining = append(remaining, ft)
		}
	}
	c.timers = remaining
	c.now = target

	sort.Slice(due, func(i, j int) bool {
		if due[i].deadline.Equal(due[j].deadline) {
			return due[i].id < due[j].id
		}
		return due[i].deadline.Before(due[j].deadline)
	})
	for _, ft := range due {
		select {
		case ft.ch <- ft.deadline:
		default:
		}
	}
}

// ActiveTimers returns the number of currently scheduled active timers.
func (c *FakeClock) ActiveTimers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, ft := range c.timers {
		if ft.active {
			count++
		}
	}
	return count
}

// WaitForTimers returns a channel closed as soon as at least n active timers
// are registered. Tests use this to synchronize with background goroutines
// before calling Advance without any sleep or polling.
func (c *FakeClock) WaitForTimers(n int) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()

	ch := make(chan struct{})
	if c.activeCountLocked() >= n {
		close(ch)
		return ch
	}
	c.waiters = append(c.waiters, fakeWaiter{minCount: n, ch: ch})
	return ch
}

func (c *FakeClock) activeCountLocked() int {
	count := 0
	for _, ft := range c.timers {
		if ft.active {
			count++
		}
	}
	return count
}

func (c *FakeClock) notifyWaitersLocked() {
	active := c.activeCountLocked()
	remaining := c.waiters[:0]
	for _, w := range c.waiters {
		if active >= w.minCount {
			close(w.ch)
		} else {
			remaining = append(remaining, w)
		}
	}
	c.waiters = remaining
}

type fakeTimer struct {
	id       uint64
	clock    *FakeClock
	ch       chan time.Time
	deadline time.Time
	active   bool
}

func (t *fakeTimer) C() <-chan time.Time {
	return t.ch
}

func (t *fakeTimer) Stop() bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()

	wasActive := t.active
	t.active = false
	return wasActive
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()

	wasActive := t.active
	// Drain any previously delivered timestamp before rescheduling.
	select {
	case <-t.ch:
	default:
	}
	t.deadline = c.now.Add(d)
	if d <= 0 {
		t.active = false
		t.ch <- c.now
		return wasActive
	}
	t.active = true
	if !c.containsTimerLocked(t) {
		c.timers = append(c.timers, t)
	}
	c.notifyWaitersLocked()
	return wasActive
}

func (c *FakeClock) containsTimerLocked(target *fakeTimer) bool {
	for _, ft := range c.timers {
		if ft == target {
			return true
		}
	}
	return false
}
