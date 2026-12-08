//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package engine implements a framework-agnostic, in-environment Go runtime for
// driving external Coding Agent CLIs (Claude Code, Codex, and native ACP agents)
// as programmable compute nodes.
//
// Architectural boundaries:
//   - Zero dependency on trpc-agent-go or business orchestration frameworks.
//   - Local in-environment process execution only (no cross-network exec transport).
//   - Dedicated clean Profile isolation with explicit credentials (no host OAuth link sharing).
//   - Stateless on disk: Checkpoints are opaque values persisted by the caller.
package engine
