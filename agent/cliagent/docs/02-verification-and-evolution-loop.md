# 02. 验证闭环与持续迭代进化机制（v2）

> **阅读前提**：先读 [00-overview-and-playbook.md](./00-overview-and-playbook.md) 与 [01-architecture-and-spi.md](./01-architecture-and-spi.md)。  
> **核心理念**：对于面向快速演进的外部 Coding Agent CLI 的项目，**写死的静态文档一定会腐烂，唯有“可自动运转、能自我强化”的验证进化闭环才是项目的真正生命线**。

---

## 一、1 分钟人类审阅视图：双飞轮进化架构

本项目的质量与演进不靠人工记忆或事后救火，而是靠**两个嵌套闭环**持续运转：

```mermaid
flowchart LR
    subgraph Inner["内飞轮：Coding Agent 秒级自纠错闭环（离线，每次改动）"]
        CODE["编写 / 修改代码"] --> VERIFY["单入口离线验证<br/>(L0 静态门禁 + L1 单测 + L2 Fake CLI Conformance)"]
        VERIFY -->|"绿灯（0 race / 0 sleep / 0 leak）"| DONE["里程碑推进 / 可合并"]
        VERIFY -->|"红灯（结构化失败定位）"| TRIAGE{"触碰红线/公共 SPI？"}
        TRIAGE -->|"否：实现缺陷"| CODE
        TRIAGE -->|"是：架构/语义分歧"| HUMAN["暂停升级给人类裁决"]
        HUMAN --> CODE
    end

    subgraph Outer["外飞轮：随最新 CLI 持续进化的协议闭环（周期 / 升级触发）"]
        DISC["1. 探路（Discover）<br/>最新 CLI --help / Schema 导出 / Live Smoke"] --> DIFF["2. 差异识别（Diff）<br/>新原生能力 / 协议字段变化 / 破坏性漂移"]
        DIFF --> CRYS["3. 固化（Crystallize）<br/>脱敏录制 Golden Fixture → 补 L2 回归 → 更新 compat/manifest"]
        CRYS --> EVOLVE["4. 进化（Evolve）<br/>拥抱最新原生能力 / 淘汰旧版本 Workaround"]
    end

    Outer -.->|"持续丰富 L2 基线与 Conformance"| Inner
```

- **内飞轮保证“当下写得对”**：让 Coding Agent 在几秒内靠确定性信号自我纠错，把 90% 的 bug 消灭在离线阶段。
- **外飞轮保证“未来跟得上”**：每当上游 Claude / Codex / ACP CLI 发新版本时，不是靠人肉猜哪里坏了，而是把新能力与漂移**自动沉淀成离线资产**，驱动运行时越跑越强。

---

## 二、内飞轮：L0–L3 离线确定性验证闭环

### 2.1 分层验证职责（每层只测自己最擅长的事）

| 层级 | 运行频率与目标耗时 | 验证对象 | 核心机制 |
| --- | --- | --- | --- |
| **L0 静态与契约门禁** | 每次提交，`< 5s` | 架构红线不腐烂 | 自动化脚本/AST 检查：`engine/go.mod` 零框架依赖、Core 结构体零业务字段、测试零 `time.Sleep`、禁止非白名单处直接调 `os.Environ()`、Schema Codegen `git diff --exit-code`、`go vet` |
| **L1 内核确定性单测** | 每次改代码，`< 10s` | 5 条核心不变量 + 并发安全 | `go test -race` + 注入 `Clock`（虚拟时钟，0ms 测超时/TTL/空闲回收）+ goroutine 泄漏检查 |
| **L2 自举 Fake CLI + Conformance** | 每次功能完成 / PR，`< 30s` | `proc → Driver → Engine → Reducer` 真实进程全链路 | Test-Binary Re-Exec 自举 Fake CLI 子进程 + 脱敏 Golden Transcript 回放 + 统一 `conformance.RunSuite` |
| **L3 宿主适配集成（Step 3/4）** | 适配层改动，`< 1m` | `trpc-agent-go` 适配层与向后兼容 | Fake CLI 驱动 `Runner + server/agui`、`StateDelta` Checkpoint、`AwaitUserReply`、`agent/codex` & `agent/claudecode` 兼容转调 |

### 2.2 自举 Fake CLI 与 Golden 回放设计原则

为了让 L2 在任意机器/CI 上一条 `go test -race ./...` 就能直接跑通、不依赖外部预编译二进制：
- **自举子进程模式（Test-Binary Re-Exec）**：通过重新执行当前测试二进制自身（环境变量开关激活 helper 入口），走 100% 真实的 `exec.Cmd`、独立进程组（`Setpgid`）、OS `stdin/stdout/stderr` 管道、白名单环境变量与真实 `127.0.0.1:0` Loopback TCP 调用。
- **双模式驱动**：
  1. **脚本场景模式**（Step 2 骨架验证）：用轻量场景指令可控触发流式输出、真实 Loopback MCP 宿主工具回调、HITL 阻塞裁决、运行中插话、软中断收敛/卡死升级强杀、工具中途崩溃（含孙进程清理）、后台工作阻止空闲驱逐、以及环境审计（回传子进程真实 `env` 证明宿主密钥零泄露）。
  2. **Golden Transcript 回放模式**（Step 3 真驱动回归）：原样回放从真实 CLI 脱敏录制并归一化路径（`<workspace>` / `<profile>`）的 NDJSON / JSON-RPC 录屏，让真实驱动的每一行协议解析代码都能离线 100% 回归。

### 2.3 `conformance.RunSuite` 统一契约清单（所有驱动共用）

无论是 Step 2 的 Fake Driver，还是 Step 3 的 `claude` / `codex` / `acp`（及未来任意新 CLI 驱动），都必须通过同一套契约验证（按 `Capabilities` 自动门控，支持项测功能、不支持项测 Fail-Closed）：

1. **多轮流式与常驻复用**：同 Session 连续多轮复用同 PID，`Seq` 单调递增，`Reducer(events) == Result`。
2. **Checkpoint 跨进程续接**：销毁原进程后持序列化 `Checkpoint` 重新 `Resume` 成功。
3. **双层指纹语义**：`CompatFingerprint` 冲突必拒（`ErrCheckpointIncompatible`）；仅 `BootFingerprint` 变更触发优雅重启接力并延续原会话。
4. **Dedicated Profile 与白名单零泄露**：宿主敏感变量对子进程不可见；宿主全局配置目录与 `WorkDir` 零未授权写入。
5. **Loopback MCP 宿主工具闭环与取消传播**：CLI 成功回调 `HostTool`；Turn 取消立即传播到正在执行的 `Invoke(ctx)`；工具 panic 不崩宿主。
6. **三档 HITL 与可暂停主动超时**：等待人类裁决期间主动超时严格暂停；挂起 `Respond` 超 TTL 自动拒绝释放进程。
7. **软/硬中断与 `TurnStarted` 门控**：启动期取消标 `PromptDropped=true` 与 `broken`；运行期软中断收敛可 `reusable`；硬取消强杀整进程组、标 `broken` 且 `Checkpoint==nil`。
8. **运行中插话（Steer）**：支持项验证入流与结清；不支持的优先级验证 Fail-Closed 返回 `*CapabilityError`。
9. **异常崩溃与悬空节点闭合**：工具/审批进行中子进程异常退出 → 强制先补发闭合事件再出 `TurnTerminal(broken)`，零孤儿孙进程。
10. **上游故障精确归因**：鉴权失效（401/403）、限流（429 + `ResetAt`）、协议破坏均映射到封闭 `FailureKind` 并脱敏细节。
11. **后台工作驱逐保护**：存在 `BackgroundWork` 时空闲扫描不驱逐常驻进程，归零后正常回收。
12. **`Inspect` 探针契约**：正确返回版本、对照 `compat/manifest` 的兼容状态及诊断信息。

---

## 三、外飞轮：面向最新 CLI 的持续迭代进化闭环（L4 → L2 → 演进）

Coding Agent CLI 生态几乎每月都有能力跃迁。外飞轮把“被动修 bug”变成**“主动吸收最新 CLI 能力”**的标准流程：

### 四步进化 SOP

1. **探测（Discover）**：
   - 使用 build tag 隔离的 L4 探针与 Live Smoke（如 `-tags=live_claude` / `live_codex` / `live_acp`，默认 `go test ./...` 不触网），针对 **pinned（已验证基线）** 与 **latest（上游最新版）** 双版本执行探测；
   - 自动抓取最新版 CLI 的 `--help`、原生 JSON Schema（如 Codex `generate-json-schema`）、以及握手阶段返回的最新 `initialize` 能力声明。
2. **对比（Diff）**：
   - **Schema / 握手 Diff**：立刻发现新增字段、废弃参数、新原生能力（例如新增原生热切、原生结构化输出、原生 MCP/权限模式或原生 ACP 支持）与破坏性改动。
3. **固化（Crystallize）**：
   - 每发现一条真实新行为或线上/Live 故障：
     1. 自动经 `internal/redact` 脱敏并做路径占位归一化；
     2. 沉淀为对应驱动 `testdata/golden/` 下的新 Golden Transcript Fixture；
     3. 先写一条**会红**的 L2 回归用例，再修复或实现新特性使其变绿；
     4. 更新 `engine/compat/manifest.json`（标记新验证版本，或将已知坏版本段标为 `warn` / `blocked`）。
4. **演进与减负（Evolve & Prune）**：
   - 当最新 CLI 提供更干净的**原生能力**时，优先通过 `Capabilities` 与 `NegotiatedCapabilities()` 吸收原生能力；
   - 当旧版本 Workaround 随着 `min_supported` 推进不再需要时，**主动删除旧兼容分支并清理对应过期代码**，防止驱动层无限膨胀。

---

## 四、闭环防腐准则（防止测试体系腐烂）

任何人在任何 PR（包括 Coding Agent）都必须守住以下 5 条闭环健康准则：

1. **单命令可运行**：在 `engine/` 根目录下通过 `./scripts/verify.sh` 一键跑完全量离线门禁（L0 + L1 + L2 + `-race`），无需手工拼凑复杂环境变量。
2. **零 `time.Sleep` 与零盲目轮询**：离线测试必须完全由 `Clock` 与通道事件驱动；任何靠 `Sleep` 蒙混过关的测试视同不通过。
3. **禁止无理由 `t.Skip`**：离线测试严禁静默跳过；L4 Live 测试通过 build tag 显式隔离而非运行时随机 skip。
4. **零 Flaky 容忍**：离线测试支持 `./scripts/verify.sh --strict`（`-count=5 -race`）连续重复运行 100% 绿灯；偶发失败必须根治竞态而非加大超时。
5. **文档随闭环轻同步**：只有架构红线、公共 SPI 或验证 SOP 变化时才改 `docs/`；具体 CLI 兼容版本记录只维护在 `compat/manifest.json`（代码即真相，不手抄进 Markdown）。

---

## 五、Coding Agent 执行与自纠错契约

- **TDD / 闭环优先顺序**：实现每个模块时，**先写满足不变量的 L1/L2 测试，再写实现，最后跑 `./scripts/verify.sh`（里程碑结束跑 `--strict`）**。
- **单步自愈**：遇到编译、竞态、goroutine 泄漏、L0 AST 门禁或 Conformance 失败，读取失败断言与日志自主定位修复，直到全绿。
- **停止并上报人类**：若发现某个测试无法在不违背本文件第 4 节（如引入 `time.Sleep` 或跳过检查）的前提下通过，或 L4 实测最新 CLI 语义与既有 SPI 冲突，**立即停止并向人类报告具体冲突与备选方案**。
