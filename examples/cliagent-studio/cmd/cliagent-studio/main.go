//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	cliagentstudio "trpc.group/trpc-go/trpc-agent-go/examples/cliagent-studio"
	"trpc.group/trpc-go/trpc-agent-go/examples/cliagent-studio/internal/studio"
)

func main() {
	// Handle self-reexec for the built-in interactive demo subprocess driver.
	studio.MaybeRunDemoCLI()

	var (
		addr        = flag.String("addr", "127.0.0.1:8090", "HTTP listen address")
		dataDir     = flag.String("data-dir", "", "External persistence directory for Studio store & worktrees")
		workspace   = flag.String("workspace", "", "Default workspace directory to register on startup")
		envDir      = flag.String("env-dir", "/data/home/amdahliu/work/env", "Optional directory with explicit CLI credential scripts")
		codexEffort = flag.String("codex-reasoning-effort", "", "Initial reasoning effort for new Codex threads (e.g. none or low; empty keeps CLI default)")
	)
	flag.Parse()

	if *dataDir == "" {
		home, _ := os.UserHomeDir()
		*dataDir = filepath.Join(home, ".cliagent-studio")
	}
	if *workspace == "" {
		wd, _ := os.Getwd()
		*workspace = wd
	}

	ctx := context.Background()
	mgr, err := studio.NewManager(ctx, studio.Config{
		DataDir:              *dataDir,
		DefaultWorkspace:     *workspace,
		EnvDir:               *envDir,
		CodexReasoningEffort: *codexEffort,
	})
	if err != nil {
		log.Fatalf("init studio manager: %v", err)
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Close(shutCtx)
	}()

	webFS, err := cliagentstudio.WebDistFS()
	if err != nil {
		log.Fatalf("load embedded web dist: %v", err)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           studio.NewServer(mgr, webFS),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	fmt.Printf("CLI Agent Studio listening on http://%s\n", *addr)
	fmt.Printf("  Workspace : %s\n", *workspace)
	fmt.Printf("  Data Dir  : %s\n", *dataDir)
	if *codexEffort != "" {
		fmt.Printf("  Codex reasoning effort: %s\n", *codexEffort)
	}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("http server: %v", err)
	}
}
