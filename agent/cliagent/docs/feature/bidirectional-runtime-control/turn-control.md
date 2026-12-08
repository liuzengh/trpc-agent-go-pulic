# Turn Control（轮次控制）

宿主在**不销毁常驻进程**的前提下，主动干预正在执行的 Turn。它们与 HITL 共用同一条双向连接，但不产生 `DecisionRequest`。

## 子能力（`Capabilities.Turn`）

| 能力 | 能力键 | 语义 |
| --- | --- | --- |
| **Steer** | `turn.steer` / `turn.steer.priority_now` | 运行中向当前 Turn 插入新指令，改变执行方向；优先级支持 `now` / `next` / `later` |
| **软中断（Soft Cancel）** | `turn.soft_cancel` | 协作式停止当前 Turn，等待 CLI 安全收口；常驻进程与 Checkpoint 保持 `reusable` |

## Steer 优先级（`engine.SteerPriority`）

用于告诉 CLI 在当前 Turn 的哪个时机切入新指令：

- **`now`（立即插队）**：最高优先级，要求 CLI 立刻打断当前步骤、马上转向处理新指令。受 `turn.steer.priority_now` 能力键 Fail-Closed 门控。
- **`next`（下一步处理，默认）**：未指定优先级时的默认值。等当前原子步骤（如正在执行的工具调用）收尾后，在下一拍优先消费。
- **`later`（延后排队）**：低优先级，排在当前已规划步骤或已有队列之后处理。

## 驱动支持矩阵

| 驱动 | Steer | `priority_now` | 软中断 | 协议实现 |
| --- | :---: | :---: | :---: | --- |
| Claude Code | 支持 | 支持 | 支持 | Steer 发带 `priority` 的 `user` 帧；软中断发 `control_request(interrupt)` |
| Codex `app-server` | 支持 | 不支持 | 支持 | Steer 调 `turn/steer`（忽略 priority）；软中断调 `turn/interrupt` |
| ACP | 不支持 | 不支持 | 支持 | Steer 返回 `CapabilityError`；软中断发 `session/cancel` |

## 边界规则

- **能力门控**：调用不支持的 `Steer`、`priority=now` 或 `CancelSoft` 默认 Fail-Closed，返回 `*CapabilityError`。
- **单写者约束**：Steer 只能发给正在运行的活跃 Turn；直接调用 `Session.Send` 会因单写者互斥返回 `ErrSessionBusy`。
- **终态闭合**：软中断收口后，内核 `Reducer` 会在发出 `TurnTerminal` 前自动闭合所有未完成的 `ToolCall`、`Subagent` 与 `DecisionRequested`。
