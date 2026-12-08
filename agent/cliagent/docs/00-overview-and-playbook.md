# 00. 项目总览与人机协作手册（v2）

> **一句话定位**：`cliagent` 是一个**运行在目标环境内部的、框架无关的 Go Coding Agent CLI 运行时内核（`engine`）**，另配 **编排框架薄适配层（如 `trpc-agent-go`）** 与 **二期可选环境内轻量 Sidecar（`cliagentd`）**。它把环境内已安装的多种 Coding Agent CLI 统一抽象为上层 Multi-Agent 编排系统可直接驱动的可编程计算节点。  
> **读者**：本套 `docs/` 文档同时写给**人类架构评审者**与**执行编码的 Coding Agent**，作为 `agent/cliagent` 的唯一设计真相源。

---

## 一、1 分钟人类审阅视图（Why & Key Trade-offs）

### 1. 我们到底在解决什么问题？
上层 Multi-Agent 编排系统（Team Mode / Graph / Workflow）需要复用各家最新 Coding Agent CLI 的原生能力（Harness + 工具链 + 上下文压缩），而不是从零重造 Coding Agent。但把面向人类终端的 CLI 嵌入服务端编排时，会撞上协议碎片化、配置串味、宿主工具回调、HITL 审批挂起、进程生命周期与故障归因等底层共性难题。

### 2. 四条不可动摇的架构红线（写死的部分）
| 红线 | 核心决定 | 背后的 Why |
| --- | --- | --- |
| **1. 执行永远贴环境** | `engine` 只做**同环境本地驱动**，不做跨网底层 `Transport`（远程 `exec`/文件同步/反向隧道）；远端分离在二期靠环境内 `cliagentd` Sidecar + 高层协议（ACP/A2A/RPC）解决 | 借鉴成熟容器执行平面与 T3 Code 实战：让驱动层贴着 CLI 跑，Loopback MCP 宿主工具零延迟、配置物化零同步烦恼，内核复杂度直接减半 |
| **2. 环境即外层沙箱** | 环境（容器/云沙箱）生命周期与硬隔离归外部基础设施；CLI 命令默认直接在当前环境执行；仅非隔离宿主机按需透传启用 CLI 原生沙箱 | 避免在容器内套娃 Linux namespace/`bwrap`/Landlock 导致权限报错，同时共享环境依赖与编译缓存 |
| **3. 单信任域 + 分层隔离** | 一个环境只服务**单用户或互信协作团队**（不可信多租户由外围拆环境）；`engine` 管进程/白名单环境变量/Dedicated Profile/单写者会话锁；**上层编排器管 `WorkDir` / `git worktree` 代码目录隔离与业务持久化** | Coding Agent 具备任意代码执行能力，应用层软隔离防不住不可信多租户；把代码目录与业务 DB 留给上层，避免双真相源 |
| **4. 显式凭证 + 干净 Profile** | 彻底放弃本机 OAuth 登录态共享（`Clone+AuthLink`）；一律从**干净 Dedicated Profile** 启动并**显式注入凭证**，结合“环境预置 + Session 动态 Overlay”分层物化 | 面向服务端编排场景，彻底消除 OAuth refresh token 轮换踩踏与宿主凭证隐式泄露 |

### 3. 明确不做什么（Non-Goals）
不做多 Agent 编排（Graph/Team） · 不自研 Agent Harness · 不管容器/沙箱调度 · 不做不可信多租户应用层安全隔离 · 不自带业务数据库（Checkpoint 外置） · 不内置 AG-UI / A2A 服务端协议桥接。

---

## 二、核心实体关系图

```mermaid
flowchart TB
    subgraph Control["上层编排与业务宿主（拥有业务状态、持久化与 WorkDir 规划）"]
        U["User / Team（单信任域主体）"]
        ORCH["Orchestrator / Backend（Team Mode / Graph / Workflow）"]
        STORE["External Store（Checkpoint / 对话历史 / 可选 Lease）"]
    end

    subgraph Env["Environment（外部基础设施提供的容器 / 云沙箱 = 外层安全沙箱）"]
        STATIC["环境静态层（最新 CLI 二进制 / 重型本地 MCP / 公共 Skills / 仓库规范）"]
        WS["Workspace（独立目录 / git worktree，由上层显式传 WorkDir）"]

        subgraph Runtime["CLI Runtime Engine（同环境嵌入式 Go 库；Phase 2 可包 cliagentd）"]
            ENG["Engine（Session/Turn 引擎 / 常驻进程池 / Loopback MCP / Inspect 探针）"]
            PROF["Dedicated Profile（干净独立目录 + 显式凭证 + 分层叠加 Overlay）"]
        end

        CLI["本地 CLI 进程（原生协议 / 通用 ACP）"]
    end

    U -->|"发起任务 / 人工裁决"| ORCH
    ORCH <-->|"读写 Checkpoint & 消费事件流"| STORE
    ORCH -->|"同环境直调（Phase 2 可经 Sidecar 跨网调用）"| ENG
    STATIC -.->|"只读底座"| PROF
    ENG -->|"启动期物化 + 显式凭证"| PROF
    ENG -->|"本地 stdio 双向协议 + 常驻复用"| CLI
    CLI -->|"直接执行命令与读写代码"| WS
```

---

## 三、“写死什么 vs 留活什么”的总准则

**Coding Agent 容易机械照搬文档里的过时细节，人类则容易被琐碎实现细节淹没。** 本套文档严格区分两层：

| 层次 | 包含内容 | 变更方式 |
| --- | --- | --- |
| **写死（Stable Invariants）** | 4 条架构红线、单向依赖（`engine` 零框架依赖）、Caller API 与正交 Driver SPI 边界、5 条 Turn/Reducer 状态机不变量、安全隔离与脱敏原则、验证闭环门禁 | **不可擅自破坏**；修改必须先经人类评审 |
| **留活（Evolving Surface）** | 各 CLI **最新版本**的协议字段/原生能力/参数开关（以实测探针和最新 Schema 为准）、内部私有结构体命名、缓冲大小与默认超时常数、非核心辅助库选型 | **由最新 CLI 实况、测试反馈与代码自然演进**；文档不硬编码过期快照 |

---

## 四、文档导航（单一真相源，零重复定义）

每份文档只负责一块独立边界，按需加载：

| 文档 | 核心主题 | 人类关注点 | Coding Agent 必读时机 |
| --- | --- | --- | --- |
| **[00-overview-and-playbook.md](./00-overview-and-playbook.md)**（本文） | 定位、红线、实体图、阶段路线、人机协作与升级规则 | 全局定位拍板与阶段验收 | **所有任务首读** |
| **[01-architecture-and-spi.md](./01-architecture-and-spi.md)** | 稳定骨架：Caller API、正交 Driver SPI、状态机与不变量、隔离与网关原则 | 审阅公共契约与扩展性 | 编写 `engine` 核心、并发池、Profile、ToolGateway、HITL 时 |
| **[02-verification-and-evolution-loop.md](./02-verification-and-evolution-loop.md)** | **核心生命线**：内飞轮（Agent 秒级自检 + Fake CLI + Conformance）与外飞轮（随最新 CLI 持续进化闭环） | 审阅质量门禁与防腐机制 | **所有编码任务必读**（驱动 TDD、自检与协议回归） |
| **[03-cli-capability-discovery-and-drivers.md](./03-cli-capability-discovery-and-drivers.md)** | 面向最新 CLI 的“先探路、再设计、后接入”驱动指南、`Inspect` 探针原则与历史实现迁移取舍 | 审阅多 CLI 策略与技术债清理 | 编写 `inspect/` 与 `driver/{claude,codex,acp}` 时 |

---

## 五、分期实施路线（骨架闭环先行，真驱动逐个反证）

```mermaid
flowchart LR
    P1["Step 2A：稳定内核与测试闭环<br/>Core SPI + Reducer + Pool + Profile + ToolGateway + HITL + Fake CLI Conformance"]
    P2["Step 2B：实测探路 + 第一主力驱动<br/>探测最新 Claude CLI → 跑通端到端与 L4 Smoke"]
    P3["Step 2C：多驱动反证 SPI<br/>探测最新 Codex(Schema生成) & 最新 ACP CLI → 同套 Conformance 验真"]
    P4["Step 3：框架薄适配与灰度<br/>trpc-agent-go agent/cliagent + 兼容转调 + 真实业务灰度"]
    P5["Phase 2：按需服务化<br/>同内核组装 cliagentd Sidecar + 多路复用"]

    P1 --> P2 --> P3 --> P4 --> P5
```

- **同仓双独立 `go.mod` 约束**：`agent/cliagent/engine/go.mod` 保持**零 `trpc-agent-go` / 零业务依赖**（兼容开源主仓 Go 版本）；上层薄适配层 `agent/cliagent/go.mod` 才依赖 `trpc-agent-go` 与 `./engine`。

---

## 六、Coding Agent 自主权边界与升级熔断线

交给 Coding Agent 执行时，必须明确**什么时候自己直接干，什么时候必须停下来找人类确认**：

### Agent 可自主决策并闭环推进（无需打断人类）
- 内部私有结构体、包内文件拆分、合理默认常数（缓冲大小、默认超时等）的设计与调优；
- 依据最新 CLI 探针结果与官方 Schema，补全或优化某个 Driver 内部的协议编解码；
- 跑单入口验证命令发现单测、`-race`、L0 门禁或 Conformance 失败时的定位、修复与回归；
- 新增脱敏 Golden Fixture 与确定性单测以覆盖新发现的边界条件。

### 必须暂停并升级给人类裁决（Escalation Triggers）
1. **触碰红线或公共契约**：需要修改 4 条架构红线、5 条核心不变量、或破坏已有公共 SPI 签名；
2. **引入重依赖或外部基础设施假设**：需要往 `engine/go.mod` 添加新第三方重依赖或持久化存储；
3. **最新 CLI 能力出现产品语义分歧**：例如某主力 CLI 最新版本推出了原生 ACP 或新的原生工具注入协议，导致“双轨策略”或能力边界值得重新权衡；
4. **验证闭环无法确定性收敛**：同一失败经 2 轮定位仍无法在不引入 `time.Sleep`/绕过门禁的前提下修绿。
