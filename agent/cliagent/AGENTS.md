# `agent/cliagent` Coding Agent Playbook (v2)

This directory contains the framework-agnostic Go Coding Agent CLI runtime (`engine/`, independent `go.mod`) and its thin `trpc-agent-go` adapter (`cliagent/`, added in Step 3).

## Single Entry Verification Command

Every change in `agent/cliagent/engine` MUST pass before commit:

```bash
cd agent/cliagent/engine && ./scripts/verify.sh
```

For milestone sign-off (flaky-free check, 5x `-race`):

```bash
cd agent/cliagent/engine && ./scripts/verify.sh --strict
```

## Four Hard Architectural Red Lines (Do Not Violate)

1. **Execution stays in the Environment**: `engine` drives local CLI subprocesses only (`stdio` + local FS + loopback MCP). Do NOT add cross-network remote exec `Transport`, remote FS sync, or reverse tunnels. Remote orchestration is handled in Phase 2 via an in-environment Sidecar (`cliagentd`).
2. **Environment is the Outer Sandbox**: CLI commands run directly in the current environment by default (`SandboxNone`). Only pass through CLI-native command sandboxing when explicitly requested on non-isolated hosts.
3. **Single Trust Domain + Layered Isolation**: `engine` owns process-group isolation (`Setpgid`), whitelisted env construction, Dedicated Profile isolation, single-writer session locks, and optional `LeaseManager`. Upper-layer orchestrators own `WorkDir`/`git worktree` layout and durable business storage (stateless `engine`, externalized `Checkpoint`).
4. **Explicit Credentials + Clean Dedicated Profile**: Always run with an isolated Dedicated Profile and explicit `AuthSpec`. Do NOT add local OAuth sharing (`Clone+AuthLink`) and NEVER blindly inherit `os.Environ()` in subprocesses.

## Five Kernel Invariants

1. **Single ordered event stream + Reducer**: Strictly monotonic `Seq` starting at 1; `Result` is reduced from the event stream; exactly one `TurnTerminal` closes `Events()`.
2. **No dangling open items**: On any termination path (normal, soft/hard cancel, crash), auto-close all open `ToolCall`, `Subagent`, and `DecisionRequested` before `TurnTerminal`.
3. **Checkpoint gate**: Emit non-nil `Checkpoint` ONLY when `Terminal.Disposition == reusable` and `ProviderSessionID != ""`. Mark `PromptDropped = true` when input was not consumed.
4. **Dual-fingerprint pool & hygiene**: Reject incompatible `CompatFingerprint` on `Resume`; gracefully restart + resume on `BootFingerprint` change; protect processes with `HasBackgroundWork() == true` from idle eviction; redact secrets from all logs, stderr, and `Failure.Detail`.
5. **Predictable control**: 3-tier HITL (native `Policy` → sync `DecisionHandler` → async `Respond` with mandatory TTL); pause `ActiveTimeout` while awaiting human decisions; zero `time.Sleep` in offline tests (always inject `Clock` / `FakeClock`).

## Coding Agent Autonomy & Escalation

- **Autonomous**: Internal structs, implementation details, deterministic unit/conformance tests, and fixing L0/L1/L2/`-race` failures.
- **Escalate to human**: Changing the 4 red lines or 5 invariants, modifying public Caller API / Driver SPI signatures, adding heavy external dependencies to `engine/go.mod`, or resolving protocol ambiguities discovered while probing latest CLIs.
- **Before implementing any real driver (`claude`, `codex`, `acp`)**: Probe the latest installed CLI (`--version`, `--help`, schema generator, isolated `initialize` handshake) and capture redacted Golden Transcript fixtures first.
