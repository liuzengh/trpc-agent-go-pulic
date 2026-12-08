# 双向运行时控制（Bidirectional Runtime Control）

单向 `exec` 只能把 prompt 交给 CLI、单向读取 stdout 事件流，中途无法对话。`cliagent/engine` 统一采用**本地 stdio 双向协议**，在同一常驻进程上同时支持宿主发控制指令、CLI 反向发起请求。

按职责分为三类能力：

```text
Bidirectional Runtime Control
├── Human Decision / HITL        # CLI 主动阻塞，等人类裁决后继续
│   ├── permission
│   ├── plan_review
│   └── question
├── Turn Control                 # 宿主主动干预正在运行的 Turn
│   ├── steer
│   └── soft_cancel
└── Process Lifecycle Control    # 强制终止失控或卡死的进程组
    └── hard_cancel
```

## 文档导航

| 文档 | 覆盖范围 |
| --- | --- |
| [hitl.md](./hitl.md) | 人工决策：三档裁决机制、Approval 子能力、各驱动线缆映射 |
| [turn-control.md](./turn-control.md) | 轮次控制：Steer（含优先级）、软中断（Soft Cancel）与各驱动差异 |
| [process-lifecycle-control.md](./process-lifecycle-control.md) | 进程控制：硬中断（Hard Cancel）、进程组清理、连接退役与终态闭合 |
