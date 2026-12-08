# CLI Agent Studio (MVP Web Control Plane)

Local Coding Agent Control Plane built on top of `trpc-agent-go/agent/cliagent/engine` and `agent/cliagent`, inspired by T3 Code's local-first multi-thread workflow.

## Features Verified End-to-End

- **Multi-Driver Registry & Diagnostics (`engine.Inspect`)**: Inspect and drive Claude Code (`stream-json`), Codex CLI (`app-server`), standard ACP agents (`cursor-agent acp`, `codebuddy --acp`), plus a built-in zero-token subprocess demo driver (`demo-studio`).
- **Git Worktree Isolation & Live Diff**: Optionally isolate each thread in its own `git worktree` branch and inspect live unified diffs in the right drawer.
- **Loopback MCP Host Tools (`127.0.0.1:0`)**: Injects `studio_save_note`, `studio_update_checklist`, and `studio_workspace_summary` into CLIs and updates the UI sidebar in real time.
- **Unified Canonical Event Timeline (`Seq 1..N`)**: Live SSE streaming of `StartupPhase`, `ReasoningDelta`, `TextDelta`, `ToolCall` (`CLI` vs `Host Loopback MCP`), `PlanUpdated`, inline **HITL Approval Cards** (with paused `ActiveTimeout`), and `TurnTerminal` (`reusable | broken`, `Checkpoint`).
- **Persistent Process Reuse & Checkpoint Recovery**: Displays active resident PID per thread, supports in-process `HotController` permission switching, mid-turn `Steer`, `Soft`/`Hard` cancel, and `Kill PID` + `Checkpoint` recovery / `Fork`.
- **Optional `trpc-agent-go` Adapter Toggle**: Route threads directly through `cliagent.New` + `runner.NewRunner` to validate Step 3 integration.

## Turn Control

In direct Engine mode (the default), the composer controls the current turn while
it is running or awaiting approval:

- **Steer** sends another instruction to that turn. The default priority is
  `next`; `now` is disabled when the driver does not support immediate steering.
  `later` is also available. Codex accepts steering but does not distinguish
  `next` from `later`; ACP agents do not expose steering.
- **Soft Stop** asks the CLI to finish the turn cooperatively. A successfully
  interrupted turn keeps its resident PID and reusable checkpoint. The control
  becomes available after the turn starts, so it does not accidentally cancel
  process startup.
- **Hard Kill** remains a separate process-lifecycle action and can terminate
  startup or an unresponsive turn.

Accepted controls appear in the turn's timeline and survive page reloads. These
Studio receipts use `turn.control` without consuming the engine's canonical
sequence numbers. Request errors remain visible in the page. Sending a new turn
while one is active returns HTTP 409 without changing its status or history.
Unsupported controls return HTTP 422; invalid priorities, modes, and bodies return
HTTP 400. Both control endpoints require POST. An omitted priority defaults to
`next`, and an omitted cancel mode defaults to `soft`.

The optional **trpc-agent-go Runner mode** does not expose the live Turn handle to
Studio yet. Its live controls are disabled with an explanation; use direct Engine
mode for this feature.

See the [Turn Control contract](../../agent/cliagent/docs/feature/bidirectional-runtime-control/turn-control.md).
Offline Studio tests exercise steering priorities, same-PID reuse after soft stop,
control while awaiting approval, automatic decision closure, capability rejection,
and rejection of concurrent prompts.

## Quick Start

```bash
# 1. Build frontend SPA (embedded via //go:embed)
cd examples/cliagent-studio/web && npm install && npm run build

# 2. Run Studio server
cd ..
go run ./cmd/cliagent-studio --addr 127.0.0.1:8090 --workspace /path/to/your/git/repo
```

## Model and Think Level

The conversation composer offers **Model** and **Think Level** selectors. Options
come from an isolated native CLI handshake, are cached for five minutes, and can
be refreshed. Codex uses `model/list`; Claude Code uses its initialization model
catalog; ACP uses advertised model configuration options. The CLI catalog does
not guarantee that a custom API gateway grants access to every listed model.

Selections are persisted per thread and copied on fork. Model changes reset the
previous effort to the CLI default. Changes apply to the next turn through a
checkpoint-preserving process restart; settings are disabled during an active
turn and the API rejects such changes with HTTP 409. Invalid model/effort pairs
return HTTP 400 without changing saved settings. A CLI without a separate effort
selector shows **Managed by CLI**; ACP model variant IDs are passed unchanged.

For the temporary Responses API test, `--codex-reasoning-effort none` sets the
initial effort for new Codex threads using the configured default model. Explicit
thread selections override that default. The flag also exposes that configured
value when a gateway supports it but the CLI catalog does not yet list it.
Model/provider support is required; omitting the flag restores default behavior
for newly created threads.

Use a new thread when testing around a gateway's `invalid_encrypted_content`
error. Changing effort does not remove encrypted reasoning already stored in an
existing thread's checkpoint, so that history can still trigger the same error.
