# `agent/cliagent`

`agent/cliagent` 是面向 `trpc-agent-go` 生态及通用 Go 后端的 **Coding Agent CLI 运行时组件**，由两层独立 Go Module 组成：

- **`engine/`**（`trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine`）：**零编排框架依赖**的纯 Go 内核，运行在目标执行环境内部，统一驱动与治理多种外部 Coding Agent CLI（Claude Code、Codex 及所有原生 ACP CLI）。
- **`cliagent/`**（后续 Step 3 落地）：面向 `trpc-agent-go` 的薄适配层，将 `engine` 包装为标准 `agent.Agent`，无缝复用 `Runner`、`session.Service`、`tool.CallableTool`、`server/agui` 与 `server/a2a`。

## 目录结构

```text
agent/cliagent/
├── README.md                           # 本文件（模块说明与快速开始）
├── AGENTS.md                           # Coding Agent 协作准则、红线与验证入口
├── docs/                               # v2 架构与工程设计活文档（人机共读）
│   ├── 00-overview-and-playbook.md     # 总览、核心红线、实体关系、阶段路线与协作边界
│   ├── 01-architecture-and-spi.md      # 稳定骨架：Caller API、正交 Driver SPI 与 5 条内核不变量
│   ├── 02-verification-and-evolution-loop.md # 双飞轮验证闭环（离线自检 + 随最新 CLI 迭代进化）
│   └── 03-cli-capability-discovery-and-drivers.md # 面向最新 CLI 的探路式驱动接入与 Inspect 指南
└── engine/                             # 独立 go.mod，零 trpc-agent-go 依赖
    ├── go.mod
    ├── doc.go
    ├── clock.go / clock_test.go        # 可注入 Clock / FakeClock（确定性零 Sleep 测试底座）
    ├── arch_lint_test.go               # L0 静态与 AST 架构门禁测试
    └── scripts/verify.sh               # 单入口离线验证脚本（L0 + L1 + L2）
```

## 快速验证

运行单入口离线验证闭环（包含依赖边界检查、`gofmt`、`go vet`、L0 AST 门禁与 `-race` 测试）：

```bash
cd agent/cliagent/engine
./scripts/verify.sh
```

里程碑防抖动严格验证（连续 5 次 `-race`）：

```bash
cd agent/cliagent/engine
./scripts/verify.sh --strict
```

## 设计文档阅读顺序

1. **先读 [docs/00-overview-and-playbook.md](./docs/00-overview-and-playbook.md)**：1 分钟了解项目定位、4 条架构红线、实体模型与分期路线。
2. **再读 [docs/01-architecture-and-spi.md](./docs/01-architecture-and-spi.md)**：查看 Caller API、正交 Driver SPI 与 5 条不可违背的内核不变量。
3. **编码与提测必读 [docs/02-verification-and-evolution-loop.md](./docs/02-verification-and-evolution-loop.md)**：遵循内飞轮秒级自检与外飞轮协议演进闭环。
4. **开发真实驱动必读 [docs/03-cli-capability-discovery-and-drivers.md](./docs/03-cli-capability-discovery-and-drivers.md)**：按“先探路最新 CLI、再对齐实现”的 SOP 接入 `claude` / `codex` / `acp` 与 `inspect`。
