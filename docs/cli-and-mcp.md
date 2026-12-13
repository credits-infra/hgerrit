# CLI 与 MCP 使用规范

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
| `wait_for_triage` | `wait-for-triage` | `orchestrator`、`human` | 否 | 有时间上限地等待评审达到 `Quorum` 或进入人工处理状态 |
| `export_md` | `export-md` | `orchestrator`、`human` | 否 | 导出适合粘贴到 Pull Request 说明中的 Markdown 摘要 |
| `human_override` | `human-override` | `human` | 是 | 执行人工决定（`+1` 批准通过，`-1` 退回修复） |
| `reviewer_skip` | `reviewer-skip` | `human` | 是 | 跳过无响应的 Reviewer 并重新计算 `Quorum` |
| `close_change` | `close-change` | `human` | 是 | 删除对应引用与 Worktree，将 Change 标为 `CLOSED` |
| `gc` | `gc` | `human` | 是 | 清理已关闭或失去关联的残留 Worktree 目录 |

## MCP 通道说明

运行 `hgerrit mcp serve --role <role> --actor <actor>`（也兼容简写 `hgerrit mcp`）即可启动 STDIO JSON-RPC 2.0 服务。所有内部调试信息都会写入 `stderr` 或 `.git/hgerrit/debug.log`，确保 `stdout` 仅输出标准的 JSON-RPC 消息。参数 `--role`、`--actor`、`--repo`、`--socket` 和 `--standalone` 既可以写在 `mcp serve` 之前，也可以写在 `mcp serve` 之后。

- **默认 UDS 转发模式**：`internal/mcp/proxy.go` 会携带调用方工作目录（或 `--repo` 指定的路径），把 `tools/list` 与 `tools/call` 请求经由 UDS 转发给用户级常驻 Daemon 处理，并在收到流式 `progress` 帧时即时转为 MCP `notifications/progress` 通知输出。如果 Daemon 尚未运行，接口会明确提示启动 `hgerrit daemon` 或改用 `--standalone`。
- **离线单次模式（`--standalone`）**：传入该参数时，MCP 服务直接打开本地 `.git/hgerrit/state.db` 运行，适合无 Daemon 场景下的单仓库临时调用。
- **按角色裁剪工具清单**：调用 `tools/list` 时，系统只返回当前 `--role` 有权访问、且 `HumanOnly` 为“否”的工具。
- **有界长等待（`wait_for_triage`）**：每次调用默认最多等待 `90` 秒；如果请求参数带有 `_meta.progressToken`，期间每当投票数发生变化，服务端都会推送进度通知。状态一旦进入可裁决或需要人工处理阶段，接口会立刻返回完整 `TriageInbox`；若超时仍未就绪，则安全返回 `ready: false` 及 `next_poll_hint` 提示再次轮询。

## CLI 命令与人工操作保护

CLI 会把注册表中的每个 Action 自动映射为短横线分隔的子命令。默认情况下，所有命令通过 UDS 将请求发送至用户级常驻 Daemon；如果你传入相对路径作为 `--repo`，客户端会在发送前基于调用方的当前工作目录自动转换为绝对路径。

全局参数包括 `--json`、`--role`、`--actor`、`--repo <path>`、`--socket <path>` 与 `--standalone`。系统同时提供以下内置控制命令：

- `hgerrit daemon [--foreground] [--listen 127.0.0.1:18080] [--socket <path>] [--idle-timeout 10m]`：启动用户级常驻 Daemon。默认在后台运行并等待服务就绪；传入 `--foreground` 可在前台持续运行。
- `hgerrit daemon status`：查询运行中 Daemon 的进程号（PID）、HTTP 监听地址、`ui.token` 路径与已挂载仓库列表。
- `hgerrit mcp serve`：启动 MCP STDIO 服务（也支持简写 `hgerrit mcp`）。
- `hgerrit logs <change-id> <actor> [--patchset N]`：通过 Daemon 或本地直接读取 `.git/hgerrit/logs/` 下的纯文本执行日志。UDS 查询会对 `change_id` 与 `actor` 名称做安全校验，并将单次返回内容限制在 `12 MB` 以内。
- `hgerrit reviewer skip --change-id <id> --actor <name>`：`reviewer-skip` 命令的便捷写法。
- `hgerrit export --md --change-id <id>`：`export-md` 命令的便捷写法。
- `hgerrit ui [--change <id>] [--watch] [--port N]`：默认读取 Daemon 的 `ui.token` 并生成带授权参数的本地网页地址；如果同时传入 `--standalone`，则在本地临时启动单仓库 Web 服务。

当执行 `human-override`、`reviewer-skip`、`close-change` 或 `gc` 等 `HumanOnly` 命令时，本地 CLI 中的 `HumanGuard` 会先进行两项检查，通过后才向 Daemon 或本地引擎发起请求：

1. 检查当前环境变量中是否存在 `HGERRIT_AGENT`，如果存在则直接拦截报错，防止外部 Agent 子进程借用 CLI 触发人工权限操作。
2. 调用 `golang.org/x/term` 检验标准输入是否为真实交互式终端（`isatty`），并要求你在终端中输入确认后继续。

## CLI 与 MCP 一致性测试

`internal/parity` 包通过两层自动化测试保障 CLI 与 MCP 通道行为一致：

- **静态契约检查**：对比注册表、`--help` 帮助列表、参数 JSON Schema 与各角色下 MCP `tools/list` 的输出，确认所有 `HumanOnly` 操作在 MCP 通道中均处于隐藏状态。
- **并行状态校验**：在两个相互独立的临时 Git 仓库中，分别使用 `hgerrit --json` 命令行与内存直连的 MCP 通道执行相同的完整评审流程及越权拦截用例，并比对两边的返回内容、SQLite 全表快照以及 `refs/hgerrit/*` 的 Tree SHA 是否完全相同。

你可以在仓库根目录运行以下命令执行上述检查：

```bash
go test -race -v ./internal/parity/...
```

## 边界与限制

- 标记为 `HumanOnly` 的操作只允许在人类交互式终端或带有效鉴权凭证的本地 Web 界面中触发，MCP 通道会在入口处直接拒绝。
- 拥有 `executor` 身份的调用方只能访问 `list_changes`、`upload_patchset` 与 `get_todo_fix` 三个操作，无法读取 Reviewer 的原始行级评论或投票内容。
