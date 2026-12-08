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

const (
	defaultIdleTTL     = 5 * time.Minute
	defaultMaxPoolSize = 32
	defaultKillGrace   = 2 * time.Second
)

// residentProcess holds a live CLI child process and its initialized Conn,
// BoundSession, MaterializedProfile, and fingerprints.
type residentProcess struct {
	sessionID         string
	driverID          string
	compatFingerprint string
	bootFingerprint   string
	proc              ProcIO
	conn              Conn
	bound             BoundSession
	profile           *MaterializedProfile
	capabilities      Capabilities

	inUse    bool
	lastUsed time.Time
}

func (rp *residentProcess) closeAll(ctx context.Context, killGrace time.Duration) {
	if rp == nil {
		return
	}
	if rp.bound != nil {
		_ = rp.bound.Close(ctx)
	}
	if rp.conn != nil {
		_ = rp.conn.Close(ctx)
	}
	if rp.proc != nil {
		_ = rp.proc.KillGroup(killGrace)
	}
	if rp.profile != nil && rp.profile.CleanupFunc != nil {
		_ = rp.profile.CleanupFunc()
	}
}

type processPool struct {
	clock     Clock
	idleTTL   time.Duration
	maxSize   int
	killGrace time.Duration

	mu      sync.Mutex
	entries map[string]*residentProcess
	closed  bool

	stopCh chan struct{}
	doneCh chan struct{}
}

func newProcessPool(clock Clock, idleTTL time.Duration, maxSize int, killGrace time.Duration) *processPool {
	if clock == nil {
		clock = RealClock()
	}
	if idleTTL <= 0 {
		idleTTL = defaultIdleTTL
	}
	if maxSize <= 0 {
		maxSize = defaultMaxPoolSize
	}
	if killGrace <= 0 {
		killGrace = defaultKillGrace
	}
	p := &processPool{
		clock:     clock,
		idleTTL:   idleTTL,
		maxSize:   maxSize,
		killGrace: killGrace,
		entries:   make(map[string]*residentProcess),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	go p.reapLoop()
	return p
}

func (p *processPool) reapLoop() {
	defer close(p.doneCh)
	interval := p.idleTTL / 2
	if interval <= 0 {
		interval = time.Second
	}
	timer := p.clock.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-p.stopCh:
			return
		case <-timer.C():
			p.EvictIdle(context.Background())
			timer.Reset(interval)
		}
	}
}

// Acquire checks out an existing healthy resident process for sessionID if one
// exists and matches bootFingerprint. If it exists with a stale bootFingerprint
// or ConnRetired, it is evicted and nil is returned along with evictedOldBootFP.
func (p *processPool) Acquire(sessionID, bootFingerprint string) (rp *residentProcess, evictedBootFP string) {
	p.mu.Lock()
	existing, ok := p.entries[sessionID]
	if !ok {
		p.mu.Unlock()
		return nil, ""
	}
	if existing.inUse {
		p.mu.Unlock()
		return nil, ""
	}
	if existing.conn.Health() == ConnRetired || existing.bootFingerprint != bootFingerprint {
		oldFP := existing.bootFingerprint
		delete(p.entries, sessionID)
		p.mu.Unlock()
		existing.closeAll(context.Background(), p.killGrace)
		return nil, oldFP
	}
	existing.inUse = true
	p.mu.Unlock()
	return existing, ""
}

// Register stores a newly launched residentProcess in the pool as inUse,
// evicting the oldest idle (non-background-working) slot if capacity is full.
func (p *processPool) Register(rp *residentProcess) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		rp.closeAll(context.Background(), p.killGrace)
		return
	}
	var toClose []*residentProcess
	if old, ok := p.entries[rp.sessionID]; ok && old != rp {
		toClose = append(toClose, old)
		delete(p.entries, rp.sessionID)
	}
	rp.inUse = true
	rp.lastUsed = p.clock.Now()
	p.entries[rp.sessionID] = rp

	for len(p.entries) > p.maxSize {
		victimKey := p.findOldestEvictableLocked(rp.sessionID)
		if victimKey == "" {
			break
		}
		toClose = append(toClose, p.entries[victimKey])
		delete(p.entries, victimKey)
	}
	p.mu.Unlock()

	for _, victim := range toClose {
		victim.closeAll(context.Background(), p.killGrace)
	}
}

// Release returns a residentProcess to idle state or destroys it immediately
// if keepReusable is false or ConnHealth is ConnRetired.
func (p *processPool) Release(sessionID string, keepReusable bool) {
	p.mu.Lock()
	rp, ok := p.entries[sessionID]
	if !ok {
		p.mu.Unlock()
		return
	}
	if !keepReusable || rp.conn.Health() == ConnRetired || p.closed {
		delete(p.entries, sessionID)
		p.mu.Unlock()
		rp.closeAll(context.Background(), p.killGrace)
		return
	}
	rp.inUse = false
	rp.lastUsed = p.clock.Now()
	p.mu.Unlock()
}

// Remove immediately removes and terminates the process for sessionID.
func (p *processPool) Remove(ctx context.Context, sessionID string) {
	p.mu.Lock()
	rp, ok := p.entries[sessionID]
	delete(p.entries, sessionID)
	p.mu.Unlock()
	if ok {
		rp.closeAll(ctx, p.killGrace)
	}
}

// EvictIdle scans idle entries and closes those past idleTTL whose Conn reports
// HasBackgroundWork() == false (Core Invariant #4).
func (p *processPool) EvictIdle(ctx context.Context) int {
	p.mu.Lock()
	now := p.clock.Now()
	var victims []*residentProcess
	for key, rp := range p.entries {
		if rp.inUse {
			continue
		}
		if rp.conn.Health() == ConnRetired {
			victims = append(victims, rp)
			delete(p.entries, key)
			continue
		}
		if rp.conn.HasBackgroundWork() {
			continue
		}
		if now.Sub(rp.lastUsed) >= p.idleTTL {
			victims = append(victims, rp)
			delete(p.entries, key)
		}
	}
	p.mu.Unlock()

	for _, v := range victims {
		v.closeAll(ctx, p.killGrace)
	}
	return len(victims)
}

// ActiveCount returns the total number of live processes currently in the pool.
func (p *processPool) ActiveCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// PIDFor returns the current process PID for sessionID, or 0 if none is resident.
func (p *processPool) PIDFor(sessionID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rp, ok := p.entries[sessionID]; ok && rp.proc != nil {
		return rp.proc.PID()
	}
	return 0
}

// Close stops the reaper goroutine and terminates all resident processes.
func (p *processPool) Close(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	victims := make([]*residentProcess, 0, len(p.entries))
	for k, rp := range p.entries {
		victims = append(victims, rp)
		delete(p.entries, k)
	}
	close(p.stopCh)
	p.mu.Unlock()

	<-p.doneCh
	for _, v := range victims {
		v.closeAll(ctx, p.killGrace)
	}
	return nil
}

func (p *processPool) findOldestEvictableLocked(skipKey string) string {
	var oldestKey string
	var oldestTime time.Time
	for k, rp := range p.entries {
		if k == skipKey || rp.inUse || rp.conn.HasBackgroundWork() {
			continue
		}
		if oldestKey == "" || rp.lastUsed.Before(oldestTime) {
			oldestKey = k
			oldestTime = rp.lastUsed
		}
	}
	return oldestKey
}
