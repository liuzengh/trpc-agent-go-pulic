//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package studio

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

type limitedControlDriver struct {
	engine.Driver
	caps engine.Capabilities
}

func (d limitedControlDriver) Descriptor() engine.DriverDescriptor {
	desc := d.Driver.Descriptor()
	desc.Capabilities = d.caps
	return desc
}
func (d limitedControlDriver) Open(ctx context.Context, p engine.ProcIO, r engine.OpenRequest) (engine.Conn, error) {
	c, err := d.Driver.Open(ctx, p, r)
	if err != nil {
		return nil, err
	}
	return limitedControlConn{Conn: c, caps: d.caps}, nil
}

type limitedControlConn struct {
	engine.Conn
	caps engine.Capabilities
}

func (c limitedControlConn) NegotiatedCapabilities() engine.Capabilities { return c.caps }

func TestTurnControlCapabilityGates(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		limit            func(*engine.Capabilities)
	}{
		{"no_steer", "steer", `{"text":"redirect","priority":"next"}`, func(c *engine.Capabilities) { c.Turn.Steer = false }},
		{"no_immediate_priority", "steer", `{"text":"redirect","priority":"now"}`, func(c *engine.Capabilities) { c.Turn.PriorityNow = false }},
		{"no_soft_cancel", "cancel", `{"mode":"soft"}`, func(c *engine.Capabilities) { c.Turn.SoftCancel = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			mgr, err := NewManager(ctx, Config{DataDir: t.TempDir(), DefaultWorkspace: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close(context.Background())
			caps := demoCaps()
			tc.limit(&caps)
			mgr.registerDriver(limitedControlDriver{Driver: NewDemoDriver(), caps: caps}, engine.AuthSpec{}, "", true)
			thread, err := mgr.CreateThread(ctx, CreateThreadRequest{ProjectID: mgr.ListProjects()[0].ID, DriverID: DemoDriverID})
			if err != nil {
				t.Fatal(err)
			}
			ch, unsub := mgr.Subscribe(thread.ID)
			defer unsub()
			if _, err := mgr.SendPrompt(ctx, thread.ID, "Start long task"); err != nil {
				t.Fatal(err)
			}
			ready := false
			for !ready {
				select {
				case msg := <-ch:
					ready = msg.Event != nil && msg.Event.Type == "text.delta"
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			before, _ := mgr.GetThreadSnapshot(thread.ID)
			request := httptest.NewRequest(http.MethodPost, "/api/threads/"+thread.ID+"/"+tc.path, strings.NewReader(tc.body))
			response := httptest.NewRecorder()
			NewServer(mgr, nil).ServeHTTP(response, request)
			if response.Code != http.StatusUnprocessableEntity {
				t.Fatalf("unsupported control: status=%d body=%s", response.Code, response.Body.String())
			}
			after, _ := mgr.GetThreadSnapshot(thread.ID)
			if after.Status != "running" || after.ActivePID != before.ActivePID {
				t.Fatal("unsupported control changed the active turn")
			}
			for _, ev := range after.Events {
				if ev.Type == "turn.control" {
					t.Fatal("rejected control recorded as accepted")
				}
			}
			// Finish with a supported action so the tests also exercise continued use.
			if tc.name == "no_soft_cancel" {
				err = mgr.Steer(ctx, thread.ID, "finish", engine.SteerNext)
			} else {
				err = mgr.Cancel(ctx, thread.ID, engine.CancelSoft)
			}
			if err != nil {
				t.Fatal(err)
			}
			for {
				select {
				case msg := <-ch:
					if msg.Event != nil && msg.Event.Type == "turn.terminal" {
						var terminal engine.TurnTerminal
						_ = json.Unmarshal(msg.Event.Payload, &terminal)
						if terminal.Disposition != engine.DispositionReusable {
							t.Fatalf("terminal=%+v", terminal)
						}
						return
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
		})
	}
}
