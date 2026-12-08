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
	"testing"
	"time"
)

func TestReducerInvariantsAndAutoClose(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	r := NewReducer("turn-1", "sess-1", "fake", "compat-abc", "/tmp/ws")

	var stream []Event
	emit := func(p EventPayload) {
		stream = append(stream, r.Apply(now, p)...)
		now = now.Add(time.Millisecond)
	}

	emit(TurnStarted{ProviderSessionID: "prov-1", Model: "test-model", PID: 1234})
	emit(ReasoningDelta{Delta: "thinking..."})
	emit(TextDelta{Delta: "hello "})
	emit(TextDelta{Delta: "world"})
	emit(ToolCallStarted{CallID: "call-1", Name: "bash", Input: json.RawMessage(`{"cmd":"ls"}`)})
	emit(SubagentEvent{SubagentID: "sub-1", Name: "helper", Action: "started"})
	emit(DecisionRequested{
		Request:     DecisionRequest{RequestID: "dec-1", Kind: DecisionPermission, ToolName: "bash"},
		Enforcement: EnforcementNative,
	})

	// Crash while tool, subagent, and decision are all open!
	emit(TurnTerminal{
		Status:      TurnStatusFailed,
		Disposition: DispositionBroken,
		Failure:     &Failure{Kind: FailureProcessCrash, Disposition: DispositionBroken, Message: "exit 1"},
	})

	// Verify monotonic Seq starting at 1.
	for i, ev := range stream {
		want := uint64(i + 1)
		if ev.Seq != want {
			t.Fatalf("event[%d] seq=%d, want %d", i, ev.Seq, want)
		}
	}

	// Verify terminal is last and exactly one TurnTerminal exists.
	termCount := 0
	for i, ev := range stream {
		if _, ok := ev.Payload.(TurnTerminal); ok {
			termCount++
			if i != len(stream)-1 {
				t.Fatalf("TurnTerminal appeared at %d, not last (%d)", i, len(stream)-1)
			}
		}
	}
	if termCount != 1 {
		t.Fatalf("expected 1 TurnTerminal, got %d", termCount)
	}

	res := r.Result()
	// Core Invariant #3: broken turn MUST NOT emit a Checkpoint.
	if res.Terminal.Checkpoint != nil {
		t.Fatalf("broken turn must have nil Checkpoint, got %+v", res.Terminal.Checkpoint)
	}
	// Core Invariant #2: dangling items auto-closed.
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Status != "interrupted" {
		t.Fatalf("expected tool call auto-closed as interrupted, got %+v", res.ToolCalls)
	}
	if len(res.Subagents) != 1 || res.Subagents[0].Status != "interrupted" {
		t.Fatalf("expected subagent auto-closed as interrupted, got %+v", res.Subagents)
	}
	if len(res.Decisions) != 1 || res.Decisions[0].Status != "interrupted" {
		t.Fatalf("expected decision auto-closed as interrupted, got %+v", res.Decisions)
	}

	// Core Invariant #1: ReduceEvents(stream) == Result.
	replayed := ReduceEvents(stream)
	if replayed.Text != res.Text || replayed.Reasoning != res.Reasoning || replayed.LastSeq != res.LastSeq {
		t.Fatalf("replayed result mismatch:\ngot:  %+v\nwant: %+v", replayed, res)
	}
	if len(replayed.ToolCalls) != len(res.ToolCalls) || replayed.ToolCalls[0].Status != res.ToolCalls[0].Status {
		t.Fatalf("replayed tool calls mismatch: %+v vs %+v", replayed.ToolCalls, res.ToolCalls)
	}
}

func TestReducerCheckpointGateAndPromptDropped(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	// Failure before TurnStarted => PromptDropped == true, Checkpoint == nil.
	r1 := NewReducer("t1", "s1", "fake", "fp1", "/tmp/ws")
	r1.Apply(now, TurnTerminal{
		Status:      TurnStatusFailed,
		Disposition: DispositionBroken,
		Failure:     &Failure{Kind: FailureStartupTimeout, Disposition: DispositionBroken, Message: "boot timeout"},
	})
	res1 := r1.Result()
	if !res1.Terminal.PromptDropped {
		t.Fatal("expected PromptDropped=true when failing before TurnStarted")
	}
	if res1.Terminal.Checkpoint != nil {
		t.Fatal("expected nil Checkpoint on broken turn")
	}

	// Reusable with empty ProviderSessionID => Checkpoint MUST still be nil.
	r2 := NewReducer("t2", "s2", "fake", "fp2", "/tmp/ws")
	r2.Apply(now, TurnStarted{})
	r2.Apply(now, TurnTerminal{Status: TurnStatusCompleted, Disposition: DispositionReusable})
	if r2.Result().Terminal.Checkpoint != nil {
		t.Fatal("expected nil Checkpoint when ProviderSessionID is empty")
	}

	// Reusable with valid ProviderSessionID => non-nil Checkpoint.
	r3 := NewReducer("t3", "s3", "fake", "fp3", "/tmp/ws")
	r3.Apply(now, TurnStarted{ProviderSessionID: "prov-ok"})
	r3.Apply(now, TurnTerminal{Status: TurnStatusCompleted, Disposition: DispositionReusable})
	cp := r3.Result().Terminal.Checkpoint
	if cp == nil || cp.ProviderSessionID != "prov-ok" || cp.CompatFingerprint != "fp3" {
		t.Fatalf("unexpected Checkpoint: %+v", cp)
	}
}
