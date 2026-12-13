# CLI 与 MCP 使用规范

[English](../cli-and-mcp.md) | 简体中文

`internal/actions` 是整个工具的单一接口定义层：它根据 Go 结构体上的 Tag，同时生成 MCP 工具的 JSON Schema 与 CLI 子命令参数定义，并在入口处统一检查调用者角色与 `HumanOnly` 限制。无论是通过命令行还是通过 MCP 协议操作 `hgerrit`，底层执行的是同一套逻辑，返回数据结构和状态变化也保持一致。

## 角色权限矩阵

| Action（MCP 工具名） | CLI 子命令 | 允许角色 | `HumanOnly` | 说明 |
| --- | --- | --- | --- | --- |
| `create_change` | `create-change` | `orchestrator`、`human` | 否 | 以当前 `HEAD` 为基线创建 Change |
| `list_changes` | `list-changes` | 全部角色 | 否 | 列出当前仓库中的所有 Change |
| `get_change` | `get-change` | `orchestrator`、`human` | 否 | 查询 Change 完整状态、投票与审计日志 |
| `upload_patchset` | `upload-patchset` | `orchestrator`、`executor`、`human` | 否 | 采集工作区快照，运行 `Verified` 检查并启动评审 |
| `get_todo_fix` | `get-todo-fix` | `orchestrator`、`executor`、`human` | 否 | 获取待修复任务清单（仅包含通过整理或校验生成的任务） |
| `get_inbox` | `get-inbox` | `reviewer`、`human` | 否 | 获取 Worktree 路径、差异摘要及允许查看的 Thread |
| `get_file_diff` | `get-file-diff` | `orchestrator`、`reviewer`、`human` | 否 | 获取单个文件的 Diff 或相邻 Patchset 间的 Interdiff |
| `get_triage_inbox` | `get-triage-inbox` | `orchestrator`、`human` | 否 | 获取待整理的全部 Thread、投票矩阵与 `-2` 锁定状态 |
| `add_thread` | `add-thread` | `reviewer`、`human` | 否 | 在当前 Patchset 上发表行级评审评论 |
| `reply_thread` | `reply-thread` | `orchestrator`、`reviewer`、`human` | 否 | 回复已有 Thread（续评 `DISPUTED` 状态时必须提供反例） |
| `vote` | `vote` | `reviewer` | 否 | 投出 `Code-Review` 分数（`-2`、`-1`、`+1` 或 `+2`） |
| `triage_thread` | `triage-thread` | `orchestrator`、`human` | 否 | 对单条 Thread 给出裁决（`ACCEPT`、`DISPUTE` 或 `WONTFIX`） |
| `finalize_triage` | `finalize-triage` | `orchestrator`、`human` | 否 | 汇总本轮裁决结果并推进 Change 状态 |
| `wait_for_triage` | `wait-for-triage` | `orchestrator`、`human` | 否 | 等待评审达到 `Quorum` 或进入人工处理状态并即时返回 |
| `export_md` | `export-md` | `orchestrator`、`human` | 否 | 导出适合粘贴到 Pull Request 说明中的 Markdown 摘要 |
| `human_override` | `human-override` | `human` | 是 | 执行人工决定（`+1` 批准通过，`-1` 退回修复） |
| `reviewer_skip` | `reviewer-skip` | `human` | 是 | 跳过无响应的 Reviewer 并重新计算 `Quorum` |
| `close_change` | `close-change` | `human` | 是 | 删除对应引用与 Worktree，将 Change 标为 `CLOSED` |
| `gc` | `gc` | `human` | 是 | 清理已关闭或失去关联的残留 Worktree 目录 |

## Streamable HTTP MCP 通道

`hgerrit daemon` 在启动 HTTP 服务时直接挂载 Streamable HTTP MCP 端点 `http://127.0.0.1:18080/mcp/{role}/{actor}`，不需要单独启动 STDIO 代理子进程：

- **路径锁定身份与权限**：URL 路径中的 `{role}` 仅支持 `orchestrator`、`executor` 和 `reviewer`（传入 `human` 返回 `403 Forbidden`），`{actor}` 会经过文件名和 URL 安全字符校验（禁止包含 `/`、`\`、`..` 或空白）。调用 `tools/list` 时，系统只返回该角色有权使用且非 `HumanOnly` 的工具。
- **通过 `cwd` 参数动态路由仓库**：在 HTTP MCP 下，所有工具的 `inputSchema` 都会自动注入必填字符串参数 `cwd`，工具描述提示模型传入当前 Git 仓库或 Worktree 的绝对路径（不确定时可执行 `pwd` 或 `git status` 确认）。Daemon 收到请求后自动路由并挂载对应仓库的数据库，因此一个全局 MCP 配置即可在多个本地仓库间切换使用。
- **无状态协议处理**：支持 `POST /mcp/{role}/{actor}` 处理 `initialize`（返回随机生成的 `Mcp-Session-Id` 响应头以兼容 Streamable HTTP 客户端，服务端不校验或持久化会话状态）、`ping`、`tools/list`、`tools/call`；收到无 `id` 的 JSON-RPC 通知（例如 `notifications/initialized`）时返回 HTTP `202 Accepted` 空响应；收到 `DELETE /mcp/{role}/{actor}` 时直接返回 `204 No Content`。
- **`wait_for_triage` 等待时间与进度推送**：当请求头包含 `Accept: text/event-stream` 且调用参数带有 `_meta.progressToken` 时，`wait_for_triage` 会通过 SSE 推送投票进度并在达标时即时唤醒返回结果。由于 `wait_for_triage` 会在条件满足时立刻结束调用，如果当前 Agent Harness 支持根据工具返回提前唤醒模型，建议把 `timeout_sec` 设为当前 Harness 允许的最大工具等待时间以减少无谓轮询；如果不支持提前唤醒或不确定，保持默认或至少设为 `90` 秒即可。

## CLI 命令与人工操作保护

CLI 会把注册表中的每个 Action 自动映射为短横线分隔的子命令。所有 CLI 命令都通过 Unix Domain Socket 与用户级常驻 Daemon 通信；如果你传入相对路径作为 `--repo`，客户端会在发送前基于调用方的当前工作目录自动转换为绝对路径。

- **自动启动 Daemon**：当你直接运行 `hgerrit` 操作仓库而 Daemon 尚未启动时，CLI 会自动在后台静默启动 `hgerrit daemon` 再执行请求（可通过环境变量 `HGERRIT_NO_AUTOSTART=1` 禁用自动启动）。
- **常用全局参数**：`--json`、`--role`、`--actor`、`--repo <path>`、`--socket <path>`。

内置控制命令如下：

- `hgerrit daemon [--foreground] [--listen 127.0.0.1:18080] [--socket <path>] [--idle-timeout 10m]`：启动用户级常驻 Daemon。默认在后台运行并等待就绪；传入 `--foreground` 可在前台输出日志。
- `hgerrit daemon status`：查询运行中 Daemon 的进程号（PID）、HTTP 监听地址、`ui.token` 路径与已挂载仓库列表（该检查命令不会自动启动 Daemon）。
- `hgerrit logs <change-id> <actor> [--patchset N]`：读取 `.git/hgerrit/logs/` 下的纯文本执行日志。服务端会对 `change_id` 与 `actor` 做路径安全校验，并将单次返回内容限制在 `12 MB` 以内。
- `hgerrit reviewer skip --change-id <id> --actor <name>`：`reviewer-skip` 命令的便捷写法。
- `hgerrit export --md --change-id <id>`：`export-md` 命令的便捷写法。
- `hgerrit ui [--change <id>]`：读取 Daemon 的 `ui.token` 并打开本地多仓库聚合 Web 界面；指定 `--change` 时自动定位到当前仓库对应的 Change 详情页。

当执行 `human-override`、`reviewer-skip`、`close-change` 或 `gc` 等 `HumanOnly` 命令时，本地 CLI 中的 `HumanGuard` 会先在本地执行两项检查，全部通过后才与 Daemon 通信：

1. 检查当前环境变量中是否存在 `HGERRIT_AGENT`，如果存在则直接拦截报错，防止外部 Agent 子进程借用 CLI 触发人工权限操作。
2. 调用 `golang.org/x/term` 检验标准输入是否为真实交互式终端（`isatty`），并要求你在终端中输入确认后继续。

## CLI 与 MCP 一致性测试

`internal/parity` 包通过两层自动化测试保障 CLI（UDS）与 Streamable HTTP MCP 行为一致：

- **静态契约检查**：对比注册表、`--help` 帮助列表、参数 JSON Schema 与各角色下 HTTP MCP `tools/list`（含注入的 `cwd` 属性）的输出，确认所有 `HumanOnly` 操作在 MCP 通道中均处于隐藏状态，且 `human` 角色被 HTTP 入口拒绝。
- **并行状态校验**：在 Daemon 中同时挂载两个独立临时 Git 仓库，分别通过 CLI（UDS）与 HTTP MCP（`/mcp/{role}/{actor}`）执行相同的完整评审流程及越权拦截用例，并比对两边的返回内容、SQLite 全表快照以及 `refs/hgerrit/*` 的 Tree SHA 是否完全相同。

你可以在仓库根目录运行以下命令执行上述检查：

```bash
go test -race -v ./internal/parity/...
```

## 边界与限制

- 标记为 `HumanOnly` 的操作只允许在人类交互式终端或带有效鉴权凭证的本地 Web 界面中触发，MCP 通道会在 HTTP 入口与注册表入口两处拒绝。
- 拥有 `executor` 身份的调用方只能访问 `list_changes`、`upload_patchset` 与 `get_todo_fix` 三个操作，无法读取 Reviewer 的原始行级评论或投票内容。
- Streamable HTTP MCP 端点 `/mcp/{role}/{actor}` 为了简化本地静态配置，不校验 `ui.token`；但服务端会拒绝携带 `Origin` 请求头、非回环 `Host` 请求头，以及非 `application/json` 媒体类型的 `POST` 请求，以阻止浏览器跨站请求伪造与 DNS 重绑定。
