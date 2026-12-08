# 03. 面向最新 CLI 能力的驱动接入指南与演进原则（v2）

> **阅读前提**：先读 [00-overview-and-playbook.md](./00-overview-and-playbook.md)、[01-architecture-and-spi.md](./01-architecture-and-spi.md) 与 [02-verification-and-evolution-loop.md](./02-verification-and-evolution-loop.md)。  
> **核心原则**：**不要对着过时的文档背诵 CLI 参数写驱动！** Coding Agent CLI 演进极快，本指南规定的是**“先探测最新 CLI 实况、优先拥抱原生能力、用 Schema 与 Conformance 兜底”**的动态接入方法，而不是写死某一天的历史版本快照。

---

## 一、1 分钟人类审阅视图

### 1. 为什么采用“头部原生 + 长尾通用 ACP”双轨，同时保持可演进？
- **当下最优解**：头部闭源原厂（Claude Code、Codex）把最深的运行时控制能力（插话优先级、原生热切、精细用量、完整审批与线程模型）保留在自家原生双向协议里；而绝大多数其他大厂与开源 CLI（Gemini、CodeBuddy、Cursor、Qwen、Kimi、Copilot、OpenCode 等）已原生支持开放标准 **ACP**。因此一期采用 **Claude 原生 + Codex `app-server` 单轨 + 通用标准 ACP**。
- **不把双轨写死成教条**：所有上层代码只依赖 `Capabilities` 协商而不依赖驱动名。未来如果某主力 CLI 推出了能力无损的原生 ACP，或新增了更好的原生协议特性（如原生 `set_mcp_servers`、原生进程内工具回调），只需在驱动内部切换或新增驱动并更新 `Capabilities`，上层业务无感升级。

### 2. `Inspect` 探针为什么是 Phase 1 一等公民？
编排器在派发任务或启动 Watchdog 前，必须先回答四个问题：**CLI 装了没？版本是否兼容已知矩阵？选定的沙箱模式在当前环境能跑吗？鉴权与可用模型/额度正常吗？** 把这些做成统一 `engine.Inspect` + 嵌入式 `compat/manifest.json`，既保护线上免踩已知坏版本，也为后续自动化升级演进提供数据底座。

---

## 二、Coding Agent 编写/升级任何驱动前的“强制探路 SOP”

在为某个 CLI 编写驱动代码或升级协议适配前，Coding Agent **必须先执行以下 4 步实测探路**，以最新 CLI 的真实输出而非历史文档为准：

1. **查版本与命令面**：在隔离临时目录运行最新 CLI 的 `--version`、`--help`（及子命令 `--help`），核对当前最新版已原生支持的标志与子命令。
2. **导出官方最新 Schema / 核对官方最新 SDK**：
   - 若 CLI 内置 Schema 生成器（如 Codex `app-server generate-json-schema` 或 ACP 官方 Schema），**直接生成最新协议类型并做 diff**，绝不手工猜字段；
   - 若无官方 Schema（如 Claude `stream-json`），核对最新官方 Agent SDK / 文档中的控制帧类型与握手能力，优先接入最新原生控制指令。
3. **跑一次最小隔离 Live 握手与单轮探针**：
   - 在临时 `Dedicated Profile` 目录 + 显式凭证下跑通一次真实握手（`initialize`）、单轮流式对话与一次工具/审批交互，**录下脱敏原始线缆帧作为第一批 Golden Fixture**；
   - 核实 CLI 最新版在 `initialize` 响应中动态通告了哪些新能力（如原生热切模型/权限、原生结构化输出、MCP 热管理、后台任务通知等），直接映射到 `Conn.NegotiatedCapabilities()`。
4. **先立 Conformance，再写实现**：将录制的真实帧接入 [02-verification-and-evolution-loop.md](./02-verification-and-evolution-loop.md) 的 L2 回放套件，再按 SPI 实现驱动并通过全部 12 项一致性用例。

---

## 三、三类驱动的核心定位与稳定约束（只定边界，不锁死旧版本）

### 3.1 `driver/claude`（原生双向协议）
- **定位**：纯 Go 直连最新 Claude Code 双向 `stream-json` 控制协议，同时通过可配置命令路径与认证预设兼容自定义代理网关或企业定制变体。
- **稳定原则**：
  - `EnvLayout` 重定向至 `CLAUDE_CONFIG_DIR` 隔离目录；显式区分 Bearer Token（`ANTHROPIC_AUTH_TOKEN`）与 API Key（`ANTHROPIC_API_KEY`）两种鉴权模式，以同时兼容标准端点与 Bearer 代理网关；
  - 遵循官方最新 SDK 握手约定（发标准 `initialize` 握手并上报分阶段 `StartupPhase`）；
  - 优先使用最新 CLI 原生控制指令（软中断、热切模型、热切权限、运行中插话、原生审批门禁），避免不必要的进程重启；
  - **严格分离 `stdout` 与 `stderr`**（防止非 JSON 告警污染流解析）；失败判定必须同时检查 `is_error` / HTTP 状态码而非仅看 `subtype`。

### 3.2 `driver/codex`（`codex app-server` 单轨）
- **定位**：**彻底废弃 `codex exec` 双轨**，连 `RunOnce` 也统一走最新 `codex app-server` JSON-RPC 协议。
- **稳定原则**：
  - 协议类型坚持 **Schema Codegen 驱动**（CI 自动校验 diff），手工封装只保留最小 union 解码与路由；
  - JSON-RPC 读取层必须保证**单循环同步 FIFO 分发**（防 token delta 乱序），且按请求 ID 异步路由响应（容忍服务端主动推送通知及缺省 `"jsonrpc":"2.0"` 等现实线缆特性）；
  - `EnvLayout` 重定向至 `CODEX_HOME` 隔离目录；发送输入前做安全 Unicode 清洗（防孤立 UTF-16 surrogate 触发卡死）；`thread/resume` 时确保重传必要的 thread 级指令；
  - 完整接入 ServerRequest 双向 HITL、软中断、`turn/steer`、`thread/fork`、`thread/compact` 与配额查询；握手或启动超时即标 `ConnRetired` 销毁实例。

### 3.3 `driver/acp`（通用标准 ACP）
- **定位**：严格遵守最新 ACP 开放标准，一份实现一次性覆盖所有原生 ACP CLI（CodeBuddy、Cursor、Gemini、Qwen、Kimi、OpenCode、Copilot 等）。
- **稳定原则**：
  - **严禁在通用驱动内按 Agent ID 写厂商特判**；一切差异通过 ACP 握手能力协商（`NegotiatedCapabilities()`）与 Fail-Closed 处理；确有极强私有扩展需求时，在二期以独立轻量 Flavor 扩展；
  - 在 L4 交叉验证阶段，使用**至少两家独立厂商的真实 ACP CLI** 同步验证，确保驱动无隐性厂商绑定；
  - 准确捕获握手、`session/new`、`session/prompt` 各阶段的认证/能力报错并映射到封闭 `FailureKind`。

---

## 四、`Inspect` 与 `compat/manifest.json` 的活数据治理

- **`compat/manifest.json` 是活配置，不是写死的设计规范**：
  - 通过 `//go:embed` 提供默认版本兼容矩阵（`min_supported`、`verified_pinned`、按 SemVer 范围标 `supported` / `warn` / `blocked`），并支持外部热覆盖；
  - 每次外飞轮 L4 跑通新版 CLI 后，只需更新 `manifest.json` 即可滚动演进兼容基线，无需修改架构文档。
- **`Inspect` 四步按需探测**：
  1. **二进制与版本**：白名单最小环境查 `<bin> --version` → 对照 `manifest.json` 输出兼容状态；
  2. **沙箱可行性**：`SandboxNone` 默认就绪；仅当调用方在非隔离宿主机显式请求原生沙箱时才探测 OS 沙箱原语，提前拦截容器套娃失败；
  3. **鉴权与模型探测**：在临时 Dedicated Profile 内执行轻量握手/探测（严禁用只查 OAuth 登录态的子命令误判 API Key 有效性）；
  4. **配额探测**：按 `Capabilities.Inspect.Quota` 可选查询，不支持时显式提示而不阻断。

---

## 五、从既有外部 CLI 封装迁移的取舍原则（防止引入历史债务）

若参考既有一次性 `exec` 封装或旧版适配层实现，必须遵循以下“取肌肉、弃旧骨”原则：

| 资产类别 | 策略 | 理由 |
| --- | :---: | --- |
| 真实协议线缆解析经验与边界错误归因 | **对照最新 CLI 核验后按模块重构吸收** | 复用已踩过的坑点，但必须以最新 CLI 实测为准，清理历史混写残留 |
| 进程池、Profile 物化、Loopback MCP、主动超时 | **按 v2 稳定骨架统一收归 `engine` 内核** | 彻底消除驱动间重复实现与隐式依赖 |
| 多通道句柄、大量 `*AwareDriver` 类型断言、`cfg any` | **彻底丢弃** | 被单一事件流 + 正交 Driver SPI + 强类型 Config 取代 |
| 本机 OAuth 软链共享、`codex exec` 双轨 | **彻底丢弃** | 与 v2 纯显式凭证 + `app-server` 单轨冲突 |
| 内置 `SessionStore`、AG-UI/A2A Bridge、业务字段 | **彻底丢弃** | `engine` 保持无状态与业务中立，由上层框架/宿主承接 |
