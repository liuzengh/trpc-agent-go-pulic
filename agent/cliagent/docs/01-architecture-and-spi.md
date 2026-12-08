# 01. 稳定骨架与核心 SPI 契约（v2）

> **阅读前提**：先读 [00-overview-and-playbook.md](./00-overview-and-playbook.md)。  
> **本文只定义长期稳定的“骨架与不变量”**——刻意不写死私有结构体字段、固定缓冲大小或具体历史 CLI 参数，为实现优化和最新 CLI 能力演进留足空间。

---

## 一、1 分钟人类审阅视图

这套 `engine` 的架构心智可以浓缩成一句话：**对标 Coding Agent 领域的 `database/sql`**——上层只认统一的 `Engine → Session → Turn` 与单一事件流，底层把高频变化的 CLI 协议与目录格式关进 **5 个正交 Driver SPI** 里；中间的常驻进程池、Dedicated Profile 物化、Loopback MCP 宿主工具网关、三档 HITL、主动超时与归约全部由内核统一治理。

```mermaid
flowchart TB
    subgraph Caller["宿主调用面（稳定）"]
        API["Engine / Session / Turn + Inspect + 可选 Responder / Steerer / HotController"]
    end

    subgraph Kernel["Engine 统一内核（零编排框架依赖）"]
        BUS["单一有序 EventBus + Reducer（流与终态同源）"]
        POOL["本地常驻进程池（双层指纹 / 后台工作感知 / 进程组清理）"]
        PROF["Dedicated Profile 物化器（白名单 env + L1/L2/L3 Overlay + Skill 缓存）"]
        GW["本地 Loopback MCP 网关（宿主 Go Tool 注入 + 取消传播）"]
        GOV["三档 HITL + 可暂停主动超时 + EventTap / Middleware / Lease"]
    end

    subgraph SPI["正交 Driver SPI（隔离易变的 CLI 协议）"]
        D1["Driver（Descriptor / Capabilities）"]
        D2["EnvLayout（Dedicated Profile 投影格式）"]
        D3["PlanLaunch（本地命令 + 白名单 env + 双层指纹）"]
        D4["Conn / BoundSession / ActiveTurn（本地 ProcIO 双向协议）"]
        D5["Inspector（环境 / 版本兼容 / 模型 / 配额探测）"]
    end

    Caller --> Kernel --> SPI
```

---

## 二、Caller API 契约（面向宿主的最小完备面）

### 2.1 核心生命周期对象

```go
package engine

type Engine interface { // 具体实现为 *Engine，此处展示稳定契约
    Inspect(ctx context.Context, driver Driver, req InspectRequest) (*InspectReport, error)
    OpenSession(ctx context.Context, spec AgentSpec, opts ...SessionOption) (Session, error)
    RunOnce(ctx context.Context, spec AgentSpec, in Input, opts ...TurnOption) (*Result, error)
    Close(ctx context.Context) error
}

type Session interface {
    ID() string
    Capabilities() Capabilities // 静态声明 + 握手后动态协商的合并视图
    Send(ctx context.Context, in Input, opts ...TurnOption) (Turn, error)
    Close(ctx context.Context) error
}

type Turn interface {
    ID() string
    Events() <-chan Event                              // 唯一有序规范事件流，TurnTerminal 后关闭
    Wait(ctx context.Context) (*Result, error)         // error 仅表调用方/基建错误；业务失败在 Result.Terminal.Failure
    Cancel(ctx context.Context, mode CancelMode) error // Soft（等待安全收口） / Hard（强杀进程组）
}

// 可选控制小接口：按 Capabilities 显式门控，不支持一律 Fail-Closed
type Responder     interface{ Respond(ctx context.Context, requestID string, r DecisionResponse) error }
type Steerer       interface{ Steer(ctx context.Context, in Input, p SteerPriority) error }
type HotController interface {
    SetModel(ctx context.Context, model string) error
    SetPermissionMode(ctx context.Context, mode PermissionMode) error
}
```

### 2.2 输入规格的核心语义边界

| 规格字段 | 语义边界与强制不变量 |
| --- | --- |
| **`WorkDir`** | 必填绝对路径；由上层编排器决定是共享协作目录还是独立 `git worktree`，`engine` 不代管 worktree 生命周期 |
| **`Auth`** | 显式凭证（API Key / Token / BaseURL / ExtraEnv）；**严禁隐式继承宿主未声明凭证** |
| **`Overlay`** | L3 动态层（Model、ReasoningEffort、Prompt、Skills、MCP、白名单 EnvVars、Dedicated Profile 根）；与 L1 环境静态层、L2 仓库层叠加投影，**严禁污染环境全局目录与 `WorkDir`** |
| **`Tools`** | 宿主 Go 函数 `HostTool{Name, Description, InputSchema, Timeout, Invoke}`；由 `toolgateway` 经本地 Loopback MCP 暴露（`engine/tool` 另提供泛型 `Define[In, Out]` 语法糖） |
| **`Policy`** | 三档 HITL 与权限规则（优先映射原生模式，客户端代答需显式 opt-in） |
| **`Sandbox`** | 默认 `SandboxNone`（环境即外层沙箱）；仅非隔离宿主机按需显式透传 CLI 原生命令沙箱 |
| **`AllowDegrade`** | 能力协商默认 **Fail-Closed**（返回 `*CapabilityError`）；仅显式列入的能力允许按约定降级 |
| **`Metadata`** | 业务透传键值（UserID / TaskID 等），**Core 结构体禁止新增任何业务字段** |

---

## 三、正交 Driver SPI（驱动只需关注“变化最快的部分”）

驱动实例本身必须**无状态、并发安全**，私有配置在构造函数中强类型绑定（杜绝 `cfg any` 和 `*AwareDriver` 类型断言）：

```go
type Driver interface {
    Descriptor() DriverDescriptor
    Layout() EnvLayout
    PlanLaunch(ctx context.Context, req LaunchRequest) (*LaunchPlan, error)
    Open(ctx context.Context, proc ProcIO, req OpenRequest) (Conn, error)
}
```

| SPI 接口 | 核心职责 | 必须遵守的契约 |
| --- | --- | --- |
| **`DriverDescriptor` & `Capabilities`** | 声明驱动 ID、协议、二进制与静态能力上限 | 覆盖 Session（Persistent/Resume/Fork/Multiplex）、Turn（Steer/PriorityNow/SoftCancel/PerTurnModel/OutputSchema）、Approval（Permission/PlanReview/Question/LiveOnly/Enforcement）、Context（SystemPrompt/HotSwitch/Compact）、Tools（HostTools/Skills）、Planning（Todo/Subagents/Background）、Inspect（Models/Quota）。**鼓励各驱动在握手后根据最新 CLI 回报动态丰富/收敛 `NegotiatedCapabilities()`** |
| **`EnvLayout`** | 声明隔离根环境变量（如 `CLAUDE_CONFIG_DIR` / `CODEX_HOME`）并将叠加配置物化到 Dedicated Profile | 只写 Dedicated Profile 内部；输出确定性 `ConfigHash` 用于 `BootFingerprint` |
| **`PlanLaunch`** | 将逻辑规格翻译为本地 `CommandSpec` + 双层指纹 | ① 构造**白名单**子进程环境变量；② 执行 Fail-Closed 能力校验；③ 输出 `CompatFingerprint`（决定 Checkpoint 兼容性）与 `BootFingerprint`（决定常驻进程能否复用） |
| **`ProcIO` & `Conn`** | 接管本地进程组 I/O、完成握手、上报 `StartupPhase`、绑定会话（`BindSession`）与发起轮次（`StartTurn`） | ① `StartTurn` 必须按线缆 FIFO 顺序同步调用 `EventSink.Emit`；② `Health()` 标 `ConnRetired` 时进程池立刻销毁不复用；③ `HasBackgroundWork()` 用于阻止空闲回收误杀异步后台任务 |
| **`Inspector`** | 环境就绪度、版本兼容矩阵、可用模型、沙箱可行性与配额探测（Phase 1 一等能力） | 只读/临时隔离探测，不得污染活跃会话或环境全局配置 |

---

## 四、5 条不可违背的内核不变量（Core Invariants）

这 5 条不变量是整个系统的质量基线，由 L1/L2 测试自动强制校验：

1. **流与终态同源（Single Stream & Reducer）**
   - 单 Turn 内只有一条 `Seq` 从 1 严格单调递增的规范事件流（Sealed `EventPayload`：生命周期、内容增量、工具轨迹、规划/子 Agent/后台工作、HITL 决策、用量/压缩、以及开放 `Extension` 出口）；
   - 终态 `Result` 由内核 `Reducer` 归约事件流产出，确保流式回放与终态结果永远一致；每个 Turn 必须且仅发出一条 `TurnTerminal` 后关闭 `Events()`。
2. **终态强制闭合（No Dangling Open Items）**
   - 无论正常结束、软/硬取消还是进程崩溃，在发出 `TurnTerminal` 前，`Reducer` 必须自动闭合所有未关闭的 `ToolCall`、`Subagent` 与 `DecisionRequested`（标记 `interrupted` / `cancelled`）。
3. **Checkpoint 严格门禁与外部持久化（Stateless Engine）**
   - `engine` 不自带数据库；仅当 `Terminal.Disposition == reusable` 且会话标识有效时产出轻量、可序列化的 `Checkpoint` 值交由上层持久化（如 `trpc-agent-go` `StateDelta` 或业务存储）；崩溃、强杀、401 鉴权失败或协议失同步一律标 `broken` 且 `Checkpoint == nil`；
   - 启动期即失败或未消费输入时如实标记 `PromptDropped = true`。
4. **双层指纹与无泄漏隔离（Isolation & Hygiene）**
   - `CompatFingerprint` 不匹配时拒绝 `Resume`（`ErrCheckpointIncompatible`）；`Compat` 一致但 `BootFingerprint` 变化时，进程池自动优雅关闭旧进程、重新物化 Profile 并携带健康 `Checkpoint` 重启接力；
   - 子进程采用独立进程组（`Setpgid`）确保强杀不留孤儿孙进程；环境变量必须白名单构造，所有日志、诊断 stderr 与 `Failure.Detail` 必经敏感信息脱敏。
5. **可控并发、三档 HITL 与可暂停超时（Predictable Control）**
   - 同 Session 进程内单写者互斥，跨进程/崩溃接管经可选 `LeaseManager`（内置 memory/file）注入；
   - HITL 严格走 **Tier 1 原生 Policy → Tier 2 同步 Handler → Tier 3 挂起 `Respond`（强制 TTL 防进程泄漏）**；
   - `ActiveTimeout` 在等待人类裁决期间必须精确暂停计时，`StartupTimeout` 按 `StartupPhase` 分阶段计时；所有时间逻辑依赖可注入 `Clock`（零 `time.Sleep`）；`EventTap` 严格 fail-open。

---

## 五、本地 Loopback MCP 宿主工具与 `trpc-agent-go` 薄适配原则

- **宿主工具（`engine/toolgateway`）**：单 Engine 懒启动 `127.0.0.1:0` 回环 MCP 网关，Per-Session 独立随机路由与 Bearer Token（`Session.Close` 即吊销）；将活跃 Turn `ctx` 绑定到 `HostTool.Invoke`（Turn 取消立即传播），`Timeout == 0` 长等待工具自动发送 SSE 心跳保活，panic 自动 recover 转为工具错误不崩宿主，工具调用自动入流。
- **双层错误模型**：Go `error` 仅表达调用方参数错误或本地基建故障（支持 `errors.Is/As`）；CLI/Provider 侧失败统一归入 `Result.Terminal.Failure{Kind(封闭枚举), Retryable, Disposition, ResetAt, Code, Message, Detail}`。
- **`trpc-agent-go` 薄适配层（`agent/cliagent`）**：仅做无业务逻辑的薄投影——`Run` 读 `Session.State` 恢复 `Checkpoint`、`Projector` 将 `engine.Event` 投影为 `*event.Event`、`FromTools` 桥接 `tool.CallableTool`、`AwaitUserReply` 对接挂起恢复 HITL、`TurnTerminal(reusable)` 写回 `StateDelta`；保留 `agent/codex`、`agent/claudecode` 包路径转调并标记 `Deprecated`。

---

## 六、Coding Agent 实施提示

- **实现自由度**：本文件未写死的内部细节（如缓冲队列实现、锁颗粒度、Profile 内部文件布局辅助结构、默认超时数值）由 Coding Agent 按 Go 惯用法与清晰性自主实现，**前提是 100% 满足第 4 节全部 5 条不变量并通过 `-race` 与 Conformance 验证**。
- **变更熔断**：若在编码中发现需要增删 Caller API 或 Driver SPI 顶层方法、或放宽任意一条不变量，必须暂停并向人类提出修改理由与影响面。

### 模型推理强度

`EnvOverlay.ReasoningEffort` 表示 CLI 原生的模型推理强度，空值保留 CLI 默认值。
`Capabilities.Context.ReasoningEffort` 为独立设置能力门禁；不支持时拒绝非空值。
`InspectReport.Models` 的 `ReasoningEfforts` / `DefaultReasoningEffort` 来自 CLI
通告，不把一个模型的档位套用到其他模型。更新 Overlay 后通过既有 BootFingerprint
重启接力生效，保持 Checkpoint 兼容；不改变历史中的加密推理记录。
