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
	"errors"
	"testing"
	"time"
)

func TestLeaseManagersDeterministicTakeover(t *testing.T) {
	start := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	runSuite := func(t *testing.T, mgr LeaseManager, clk *FakeClock) {
		ctx := context.Background()
		l1, err := mgr.Acquire(ctx, "sess-alpha", "owner-1", 10*time.Second)
		if err != nil {
			t.Fatalf("acquire l1: %v", err)
		}

		// Competing owner blocked before TTL expires.
		if _, err := mgr.Acquire(ctx, "sess-alpha", "owner-2", 10*time.Second); !errors.Is(err, ErrLeaseConflict) {
			t.Fatalf("expected ErrLeaseConflict, got %v", err)
		}

		// Advance 6s and renew l1 -> still held.
		clk.Advance(6 * time.Second)
		if err := l1.Renew(ctx, 10*time.Second); err != nil {
			t.Fatalf("renew l1: %v", err)
		}
		clk.Advance(6 * time.Second)
		if _, err := mgr.Acquire(ctx, "sess-alpha", "owner-2", 10*time.Second); !errors.Is(err, ErrLeaseConflict) {
			t.Fatalf("expected ErrLeaseConflict after renew, got %v", err)
		}

		// Advance past renewed TTL -> owner-2 takes over.
		clk.Advance(5 * time.Second)
		l2, err := mgr.Acquire(ctx, "sess-alpha", "owner-2", 10*time.Second)
		if err != nil {
			t.Fatalf("expected takeover by owner-2 after TTL, got %v", err)
		}
		if err := l1.Renew(ctx, 10*time.Second); !errors.Is(err, ErrLeaseConflict) {
			t.Fatalf("expected stale l1 renew to fail with ErrLeaseConflict, got %v", err)
		}
		if err := l2.Release(ctx); err != nil {
			t.Fatalf("release l2: %v", err)
		}
		// Immediately re-acquirable after release.
		l3, err := mgr.Acquire(ctx, "sess-alpha", "owner-3", 10*time.Second)
		if err != nil {
			t.Fatalf("acquire after release: %v", err)
		}
		_ = l3.Release(ctx)
	}

	t.Run("Memory", func(t *testing.T) {
		clk := NewFakeClock(start)
		runSuite(t, NewMemoryLeaseManager(clk), clk)
	})

	t.Run("File", func(t *testing.T) {
		clk := NewFakeClock(start)
		mgr, err := NewFileLeaseManager(t.TempDir(), clk)
		if err != nil {
			t.Fatalf("new file lease mgr: %v", err)
		}
		runSuite(t, mgr, clk)
	})
}

func TestPausableTimerAndFailOpenTap(t *testing.T) {
	clk := NewFakeClock(time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC))
	pt := newPausableTimer(clk, 10*time.Second)
	defer pt.Stop()

	// Run 4s (6s remaining), then pause for 100s (simulating HITL wait).
	clk.Advance(4 * time.Second)
	pt.Pause()
	clk.Advance(100 * time.Second)

	select {
	case <-pt.Expired():
		t.Fatal("pausableTimer expired while paused")
	default:
	}

	// Resume: 6s remain. Advance 5s -> still not expired.
	pt.Resume()
	<-clk.WaitForTimers(1)
	clk.Advance(5 * time.Second)
	select {
	case <-pt.Expired():
		t.Fatal("pausableTimer expired early (5s < 6s remaining)")
	default:
	}

	// Advance final 1s -> expires immediately.
	clk.Advance(1 * time.Second)
	select {
	case <-pt.Expired():
	case <-time.After(time.Second):
		t.Fatal("pausableTimer did not expire when remaining budget reached 0")
	}

	// Verify EventTap panic is fail-open.
	panicTap := EventTapFunc(func(Event) { panic("boom") })
	safeInvokeTap(panicTap, Event{Seq: 1})
}
