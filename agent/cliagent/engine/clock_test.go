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
	"sync"
	"testing"
	"time"
)

func TestFakeClockFiringOrderAndAdvance(t *testing.T) {
	start := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clk := NewFakeClock(start)

	t1 := clk.NewTimer(10 * time.Second)
	t2 := clk.NewTimer(5 * time.Second)
	t3 := clk.NewTimer(15 * time.Second)

	if got := clk.ActiveTimers(); got != 3 {
		t.Fatalf("ActiveTimers() = %d, want 3", got)
	}

	clk.Advance(4 * time.Second)
	select {
	case ts := <-t2.C():
		t.Fatalf("t2 fired prematurely at %v", ts)
	default:
	}

	clk.Advance(6 * time.Second) // now = start + 10s
	if got := <-t2.C(); !got.Equal(start.Add(5 * time.Second)) {
		t.Fatalf("t2 timestamp = %v, want %v", got, start.Add(5*time.Second))
	}
	if got := <-t1.C(); !got.Equal(start.Add(10 * time.Second)) {
		t.Fatalf("t1 timestamp = %v, want %v", got, start.Add(10*time.Second))
	}
	select {
	case ts := <-t3.C():
		t.Fatalf("t3 fired prematurely at %v", ts)
	default:
	}
	if got := clk.ActiveTimers(); got != 1 {
		t.Fatalf("ActiveTimers() = %d, want 1", got)
	}

	clk.Advance(5 * time.Second)
	if got := <-t3.C(); !got.Equal(start.Add(15 * time.Second)) {
		t.Fatalf("t3 timestamp = %v, want %v", got, start.Add(15*time.Second))
	}
}

func TestFakeClockStopResetAndImmediate(t *testing.T) {
	start := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clk := NewFakeClock(start)

	immediate := clk.NewTimer(0)
	if got := <-immediate.C(); !got.Equal(start) {
		t.Fatalf("immediate timer = %v, want %v", got, start)
	}

	tm := clk.NewTimer(10 * time.Second)
	if !tm.Stop() {
		t.Fatal("first Stop() = false, want true")
	}
	if tm.Stop() {
		t.Fatal("second Stop() = true, want false")
	}

	clk.Advance(20 * time.Second)
	select {
	case ts := <-tm.C():
		t.Fatalf("stopped timer fired at %v", ts)
	default:
	}

	if tm.Reset(5 * time.Second) {
		t.Fatal("Reset on stopped timer returned true, want false")
	}
	clk.Advance(5 * time.Second)
	if got := <-tm.C(); !got.Equal(start.Add(25 * time.Second)) {
		t.Fatalf("reset timer timestamp = %v, want %v", got, start.Add(25*time.Second))
	}
}

func TestFakeClockWaitForTimersConcurrency(t *testing.T) {
	clk := NewFakeClock(time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC))
	ready := clk.WaitForTimers(2)

	var wg sync.WaitGroup
	fired := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tm := clk.NewTimer(time.Minute)
			<-tm.C()
			fired <- id
		}(i)
	}

	<-ready
	clk.Advance(time.Minute)
	wg.Wait()
	close(fired)

	count := 0
	for range fired {
		count++
	}
	if count != 2 {
		t.Fatalf("fired count = %d, want 2", count)
	}
}

func TestRealClockSmoke(t *testing.T) {
	clk := RealClock()
	if clk.Now().IsZero() {
		t.Fatal("RealClock().Now() returned zero time")
	}
	tm := clk.NewTimer(time.Hour)
	if !tm.Stop() {
		t.Fatal("RealClock().NewTimer(time.Hour).Stop() = false, want true")
	}
}
