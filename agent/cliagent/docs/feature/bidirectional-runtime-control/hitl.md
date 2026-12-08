# HITL（Human-in-the-Loop）

CLI 在当前 Turn 执行到敏感动作或需要人工输入时暂停，向宿主发出 `DecisionRequest` 并阻塞等待 `allow` / `deny` 或回答；进程不退出，裁决完成后同一轮继续。

等待裁决期间 `ActiveTimeout` 精确暂停，不消耗本轮执行预算。Tier 3 挂起强制带 TTL（默认 5 分钟），超时自动 `deny`，防止常驻进程池被占满。

## 三档裁决

按顺序命中即止：

| 档位 | 裁决方 | 行为 |
| --- | --- | --- |
| Tier 1 | CLI 原生权限模式 | 优先。映射给 CLI 后由 CLI 自行放行/拒绝，不发请求；客户端代答仅在 `full_access` 且显式开启 `AllowClientEnforcement` 时生效 |
| Tier 2 | 同步 `DecisionHandler` | 返回 `(resp, true)` 立即裁决；返回 `(_, false)` 下放到 Tier 3 |
| Tier 3 | `Responder.Respond` | 发出 `decision.requested` 并挂起等待外部异步回复（受 `DecisionTTL` 约束） |

## 子能力（`Capabilities.Approval`）

不支持的子能力默认 Fail-Closed，不降级为静默放行。

| 子能力 | 含义 | 协议映射 |
| --- | --- | --- |
| `permission` | 命令执行、文件修改、工具调用审批 | Claude `can_use_tool`；Codex `requestApproval`；ACP `session/request_permission` |
| `plan_review` | 计划审阅 | Claude `ExitPlanMode` |
| `question` | CLI 向用户提问 | Claude `AskUserQuestion`；Codex `item/tool/requestUserInput` |
| `live_only` | 仅在活跃 Turn 内生效，断线不补问 | 三家均为 `true` |
| `enforcement` | `native`（CLI 原生设门）或 `client-boundary`（宿主边界拦截） | Claude / Codex 为 `native`；ACP 为 `client-boundary` |

答复统一为 `DecisionResponse`：`outcome`（`allow` / `deny`），按需附带 `option_id`（ACP 选项）、`answers`（提问）、`updated_input`（改写工具入参）、`message`、`interrupt`。

## 驱动支持矩阵

| 驱动 | `permission` | `plan_review` | `question` | `enforcement` |
| --- | :---: | :---: | :---: | :---: |
| Claude Code (`stream-json`) | 支持 | 支持 | 支持 | `native` |
| Codex (`app-server`) | 支持 | 不支持 | 支持 | `native` |
| ACP | 支持 | 不支持 | 不支持 | `client-boundary` |
