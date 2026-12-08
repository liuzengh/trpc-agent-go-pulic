//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package inspectprobe runs bounded driver probes in disposable dedicated profiles.
package inspectprobe

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/proc"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/internal/redact"
)

// Run opens an isolated native connection without sending any inference prompt.
// It always terminates the process group and removes its profile before returning.
func Run(ctx context.Context, driver engine.Driver, req engine.InspectRequest, probe func(context.Context, engine.Conn) error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "cliagent-inspect-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	workDir := req.WorkDir
	if workDir == "" {
		workDir = dir
	}
	secrets := []string{req.Auth.APIKey, req.Auth.Token}
	for _, value := range req.Auth.ExtraEnv {
		secrets = append(secrets, value)
	}
	r := redact.New(secrets...)
	defer func() {
		if err != nil {
			err = fmt.Errorf("model probe: %s", r.String(err.Error()))
		}
	}()
	spec := engine.AgentSpec{Name: "inspect", Driver: driver, WorkDir: workDir, Auth: req.Auth, Sandbox: engine.SandboxNone}
	profile, err := driver.Layout().Materialize(ctx, dir, engine.MaterializeRequest{WorkDir: workDir, Auth: req.Auth, Sandbox: engine.SandboxNone})
	if err != nil {
		return err
	}
	plan, err := driver.PlanLaunch(ctx, engine.LaunchRequest{Spec: spec, Profile: profile})
	if err != nil {
		return err
	}
	cmd := plan.Command
	// Some CLIs also read credentials from HOME outside their advertised config
	// directory. A probe must use only the explicitly supplied AuthSpec.
	var env []string
	for _, value := range cmd.Env {
		key, _, _ := strings.Cut(value, "=")
		if key != "HOME" && key != "XDG_DATA_HOME" && key != "XDG_CACHE_HOME" {
			env = append(env, value)
		}
	}
	cmd.Env = append(env, "HOME="+dir, "XDG_DATA_HOME="+filepath.Join(dir, "data"), "XDG_CACHE_HOME="+filepath.Join(dir, "cache"))
	p, err := proc.Start(proc.Spec{Binary: cmd.Binary, Args: cmd.Args, WorkDir: cmd.WorkDir, Env: cmd.Env, Redactor: r})
	if err != nil {
		return err
	}
	defer p.KillGroup(0)
	stop := context.AfterFunc(ctx, func() { _ = p.KillGroup(0) })
	defer stop()
	conn, err := driver.Open(ctx, p, engine.OpenRequest{Spec: spec, Plan: plan, Profile: profile, Redact: r.String})
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return probe(ctx, conn)
}
