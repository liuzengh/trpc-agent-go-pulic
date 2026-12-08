//go:build live_acp

//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acp_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/driver/acp"
)

func TestLiveCursorACPSmoke(t *testing.T) {
	apiKey := os.Getenv("CURSOR_API_KEY")
	if apiKey == "" {
		t.Fatal("live_acp requires explicit CURSOR_API_KEY in environment")
	}

	eng, err := engine.New()
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close(context.Background())

	drv := acp.New(acp.Config{
		DriverID:    "acp",
		DisplayName: "Cursor ACP",
		Binary:      "cursor-agent",
		Args:        []string{"acp"},
		AuthEnvKey:  "CURSOR_API_KEY",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	rep, err := eng.Inspect(ctx, drv, engine.InspectRequest{
		Auth: engine.AuthSpec{APIKey: apiKey},
	})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	t.Logf("Inspect Cursor ACP: installed=%v version=%q compat=%s", rep.Installed, rep.Version, rep.CompatStatus)
	if !rep.Installed {
		t.Fatalf("cursor-agent not installed: %s", rep.Error)
	}

	res, err := eng.RunOnce(ctx, engine.AgentSpec{
		Name:    "live-cursor-acp",
		Driver:  drv,
		WorkDir: t.TempDir(),
		Auth:    engine.AuthSpec{APIKey: apiKey},
	}, engine.Input{Text: "Reply with exactly: OK"})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	t.Logf("Cursor ACP Turn: status=%s text=%q failure=%+v", res.Terminal.Status, res.Text, res.Terminal.Failure)
	if res.Terminal.Status != engine.TurnStatusCompleted || !strings.Contains(res.Text, "OK") {
		t.Fatalf("unexpected Cursor ACP result: status=%s text=%q failure=%+v", res.Terminal.Status, res.Text, res.Terminal.Failure)
	}
}
