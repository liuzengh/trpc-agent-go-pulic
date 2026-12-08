//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package studio_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/examples/cliagent-studio/internal/studio"
)

func controlRequest(t *testing.T, method, url, body string, want int) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		var data bytes.Buffer
		_, _ = data.ReadFrom(resp.Body)
		t.Fatalf("%s %s: status=%d want=%d body=%s", method, url, resp.StatusCode, want, data.String())
	}
}

func waitForControlEvent(t *testing.T, ch <-chan studio.SSEMessage, kind string) studio.StoredEvent {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg := <-ch:
			if msg.Event != nil && msg.Event.Type == kind {
				return *msg.Event
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", kind)
		}
	}
}

func waitForControlIdle(t *testing.T, ch <-chan studio.SSEMessage) *studio.ThreadSnapshot {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg := <-ch:
			if msg.Thread != nil && msg.Thread.Status == "idle" && msg.Thread.ActiveTurnID == "" {
				return msg.Thread
			}
		case <-timer.C:
			t.Fatal("timed out waiting for finished turn")
		}
	}
}

func TestStudioTurnControl(t *testing.T) {
	ctx := context.Background()
	mgr, err := studio.NewManager(ctx, studio.Config{DataDir: t.TempDir(), DefaultWorkspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close(ctx)
	server := httptest.NewServer(studio.NewServer(mgr, nil))
	defer server.Close()
	var thread studio.ThreadSnapshot
	postJSON(t, server.URL+"/api/threads", map[string]any{"project_id": mgr.ListProjects()[0].ID, "driver_id": studio.DemoDriverID}, &thread)
	base := server.URL + "/api/threads/" + thread.ID
	ch, unsubscribe := mgr.Subscribe(thread.ID)
	defer unsubscribe()
	controlRequest(t, http.MethodPost, base+"/steer", `{"text":"redirect"}`, http.StatusConflict)
	controlRequest(t, http.MethodPost, base+"/cancel", `{}`, http.StatusConflict)
	var pid int
	for _, priority := range []string{"", "now", "later", "soft"} {
		t.Run("priority_"+priority, func(t *testing.T) {
			postJSON(t, base+"/turns", map[string]any{"prompt": "Start long task"}, &thread)
			waitForControlEvent(t, ch, "text.delta")
			getJSON(t, base, &thread)
			if pid == 0 {
				pid = thread.ActivePID
			}
			if pid <= 0 || thread.ActivePID != pid {
				t.Fatalf("process not reused: %d != %d", thread.ActivePID, pid)
			}
			beforeEvents := len(thread.Events)
			activeID := thread.ActiveTurnID
			controlRequest(t, http.MethodPost, base+"/turns", `{"prompt":"must not create another turn"}`, http.StatusConflict)
			var unchanged studio.ThreadSnapshot
			getJSON(t, base, &unchanged)
			if unchanged.Status != "running" || unchanged.ActiveTurnID != activeID {
				t.Fatalf("busy request changed active turn: %+v", unchanged)
			}
			for _, event := range unchanged.Events[beforeEvents:] {
				if event.Type == "user.prompt" {
					t.Fatal("rejected prompt was added to timeline")
				}
			}
			for _, bad := range []struct {
				method, path, body string
				status             int
			}{
				{http.MethodGet, "/steer", `{"text":"oops"}`, http.StatusMethodNotAllowed},
				{http.MethodGet, "/cancel", `{}`, http.StatusMethodNotAllowed},
				{http.MethodPost, "/steer", `{"text":"  "}`, http.StatusBadRequest},
				{http.MethodPost, "/steer", `{"text":"oops","priority":"urgent"}`, http.StatusBadRequest},
				{http.MethodPost, "/cancel", `{broken`, http.StatusBadRequest},
				{http.MethodPost, "/cancel", `{"mode":"typo"}`, http.StatusBadRequest},
			} {
				controlRequest(t, bad.method, base+bad.path, bad.body, bad.status)
			}
			if priority == "soft" {
				controlRequest(t, http.MethodPost, base+"/cancel", `{}`, http.StatusOK)
			} else {
				body, _ := json.Marshal(map[string]string{"text": "Only summarize the findings", "priority": priority})
				controlRequest(t, http.MethodPost, base+"/steer", string(body), http.StatusOK)
			}
			terminalEvent := waitForControlEvent(t, ch, "turn.terminal")
			var terminal engine.TurnTerminal
			if err := json.Unmarshal(terminalEvent.Payload, &terminal); err != nil {
				t.Fatal(err)
			}
			if terminal.Disposition != engine.DispositionReusable || terminal.Checkpoint == nil {
				t.Fatalf("turn not reusable: %+v", terminal)
			}
			if priority == "soft" && terminal.Status != engine.TurnStatusInterrupted {
				t.Fatalf("soft stop status=%s", terminal.Status)
			}
			waitForControlIdle(t, ch)
			var after studio.ThreadSnapshot
			getJSON(t, base, &after)
			if after.ActivePID != pid {
				t.Fatalf("control replaced resident PID: %d != %d", after.ActivePID, pid)
			}
			foundControl := false
			foundReply := false
			wantPriority := priority
			if wantPriority == "" {
				wantPriority = "next"
			}
			for _, event := range after.Events {
				if event.TurnID != activeID {
					continue
				}
				switch event.Type {
				case "turn.control":
					foundControl = true
				case "decision.requested":
					t.Fatal("turn control unexpectedly requested a human decision")
				case "text.delta":
					if strings.Contains(string(event.Payload), "Steered ("+wantPriority+")") {
						foundReply = true
					}
				}
			}
			if !foundControl {
				t.Fatal("accepted turn control missing from persisted timeline")
			}
			if priority != "soft" && !foundReply {
				t.Fatalf("missing steer reply with priority=%s", wantPriority)
			}
		})
	}
}

func TestStudioTurnControlWhileAwaitingApproval(t *testing.T) {
	for _, action := range []string{"steer", "cancel"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			mgr, err := studio.NewManager(ctx, studio.Config{DataDir: t.TempDir(), DefaultWorkspace: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close(ctx)
			server := httptest.NewServer(studio.NewServer(mgr, nil))
			defer server.Close()
			var thread studio.ThreadSnapshot
			postJSON(t, server.URL+"/api/threads", map[string]any{"project_id": mgr.ListProjects()[0].ID, "driver_id": studio.DemoDriverID}, &thread)
			base := server.URL + "/api/threads/" + thread.ID
			ch, unsub := mgr.Subscribe(thread.ID)
			defer unsub()
			postJSON(t, base+"/turns", map[string]any{"prompt": "Trigger HITL approval"}, &thread)
			waitForDecisionRequest(t, ch, 10*time.Second)
			getJSON(t, base, &thread)
			pid := thread.ActivePID
			controlRequest(t, http.MethodPost, base+"/turns", `{"prompt":"must not start a new turn"}`, http.StatusConflict)
			body := `{"text":"Skip the command and summarize","priority":"next"}`
			if action == "cancel" {
				body = `{"mode":"soft"}`
			}
			controlRequest(t, http.MethodPost, base+"/"+action, body, http.StatusOK)
			closed := waitForControlEvent(t, ch, "decision.resolved")
			var decision engine.DecisionResolved
			if err := json.Unmarshal(closed.Payload, &decision); err != nil {
				t.Fatal(err)
			}
			if decision.Status != "interrupted" || decision.Response.Outcome != engine.DecisionDeny {
				t.Fatalf("pending decision not closed: %s", closed.Payload)
			}
			ev := waitForControlEvent(t, ch, "turn.terminal")
			var terminal engine.TurnTerminal
			_ = json.Unmarshal(ev.Payload, &terminal)
			if terminal.Checkpoint == nil || terminal.Disposition != engine.DispositionReusable {
				t.Fatalf("terminal=%+v", terminal)
			}
			waitForControlIdle(t, ch)
			var after studio.ThreadSnapshot
			getJSON(t, base, &after)
			if after.ActivePID != pid {
				t.Fatalf("PID changed: %d != %d", after.ActivePID, pid)
			}
		})
	}
}
