# `agent/cliagent` Coding Agent 协作手册（v2）

本目录包含框架无关的 Go Coding Agent CLI 运行时内核（`engine/`，独立 `go.mod`）及其 `trpc-agent-go` 薄适配层（后续 Step 3 落地）。

## 文档阅读顺序（渐进式加载）

执行任何编码或重构任务前，请按需读取 `./docs/` 下的设计活文档：

1. **所有任务首读**：[docs/00-overview-and-playbook.md](./docs/00-overview-and-playbook.md)（定位、4 条红线、实体边界、自主权与升级触发器）
2. **实现内核 / SPI / 并发 / Profile / 网关 / HITL**：[docs/01-architecture-and-spi.md](./docs/01-architecture-and-spi.md)
3. **所有编码与测试任务必读**：[docs/02-verification-and-evolution-loop.md](./docs/02-verification-and-evolution-loop.md)（双飞轮验证闭环、自举 Fake CLI、12 项 Conformance）
4. **实现 `inspect/` 与 `driver/{claude,codex,acp}`**：[docs/03-cli-capability-discovery-and-drivers.md](./docs/03-cli-capability-discovery-and-drivers.md)（先探测最新 CLI 实况，再写驱动）

## 单入口离线验证命令

`agent/cliagent/engine` 下任何改动在提交前**必须**通过单入口门禁：

```bash
cd agent/cliagent/engine && ./scripts/verify.sh
```

里程碑验收与防抖动检查（5 次 `-race`）：

```bash
cd agent/cliagent/engine && ./scripts/verify.sh --strict
```

## 四条不可违背的架构红线

1. **执行永远贴环境**：`engine` 只做同环境本地 CLI 子进程驱动（本地 `stdio` + 本地文件系统 + 本地 Loopback MCP）。**严禁**引入跨网远程 `exec` Transport、远端文件同步或反向隧道；远端分离由二期环境内轻量 Sidecar（`cliagentd`）+ 高层网络协议解决。
2. **环境即外层沙箱**：CLI 命令默认直接在当前环境内执行（`SandboxNone`），避免容器内套娃沙箱权限冲突；仅在非隔离宿主机上按需显式透传 CLI 原生沙箱策略。
3. **单信任域 + 分层隔离**：`engine` 负责进程组隔离（`Setpgid`）、白名单环境变量、Dedicated Profile 隔离、单写者会话互斥与可选 `LeaseManager`；上层编排器负责 `WorkDir` / `git worktree` 代码目录隔离与业务持久化（`engine` 自身无状态，外置 `Checkpoint`）。
4. **纯显式凭证 + 干净 Dedicated Profile**：一律从干净独立 Profile 启动并显式注入 `AuthSpec` 凭证。**严禁**引入本机 OAuth 共享软链（`Clone+AuthLink`），**严禁**在子进程中盲目继承 `os.Environ()`。

## 五条内核不变量

1. **流与终态同源**：单 Turn 内只有一条 `Seq` 从 1 严格单调递增的规范事件流，`Result` 由 `Reducer` 归约产出，有且仅有一条 `TurnTerminal` 后关闭 `Events()`。
2. **终态强制闭合**：任意终止路径（正常、软/硬取消、崩溃）在 `TurnTerminal` 前必须自动收尾所有未关闭的 `ToolCall`、`Subagent` 与 `DecisionRequested`。
3. **Checkpoint 严格门禁**：仅当 `Terminal.Disposition == reusable` 且 `ProviderSessionID != ""` 时产出非空 `Checkpoint`；未消费输入时标 `PromptDropped = true`。
4. **双层指纹与无泄漏隔离**：`CompatFingerprint` 不匹配拒绝 `Resume`；`BootFingerprint` 变化触发优雅重启接力；存在 `BackgroundWork` 时阻止空闲回收；日志、stderr 与 `Failure.Detail` 必须脱敏。
5. **可控并发与确定性时间**：三档 HITL（原生 Policy → 同步 Handler → 挂起 `Respond` + 强制 TTL）；等待人工裁决期间 `ActiveTimeout` 精确暂停；离线测试严禁 `time.Sleep`（统一注入 `Clock` / `FakeClock`）。

## 自主权与升级熔断线

- **可自主推进**：内部私有结构设计、合理默认参数、编写确定性单测/Conformance、自动定位并修复 L0/L1/L2/`-race` 失败。
- **必须暂停并向人类确认**：需要改动 4 条红线或 5 条不变量、修改公共 Caller API / Driver SPI 顶层签名、向 `engine/go.mod` 引入重型外部依赖、或实测最新 CLI 能力出现产品语义分歧。
- **编写任何真实驱动前**：必须先对最新安装的 CLI 执行隔离探路（`--version`、`--help`、Schema 导出、隔离 `initialize` 握手）并沉淀脱敏 Golden Fixture，以最新 CLI 能力为准。
