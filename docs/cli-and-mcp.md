# CLI 与 MCP 双通道规范

`internal/actions` 通过结构体 Tag 统一生成 MCP JSON Schema 与 CLI 参数定义，并在调用入口硬性校验角色权限与 `HumanOnly` 边界。两个通道共用同一套核心逻辑，确保参数校验、返回值结构和状态流转保持一致。

## 角色权限矩阵

| Action（MCP） | CLI 子命令 | 允许角色 | `HumanOnly` | 说明 |
| --- | --- | --- | --- | --- |
| `create_change` | `create-change` | `orchestrator`, `human` | 否 | 基于当前 `HEAD` 初始化 Change |
| `list_changes` | `list-changes` | 全部角色 | 否 | 列出仓库内全部 Change |
| `get_change` | `get-change` | `orchestrator`, `human` | 否 | 获取 Change 完整明细与审计日志 |
| `upload_patchset` | `upload-patchset` | `orchestrator`, `executor`, `human` | 否 | 采集无损快照并触发 `Verified` 与审校 |
| `get_todo_fix` | `get-todo-fix` | `orchestrator`, `executor`, `human` | 否 | 获取隔离后的待修复清单 |
| `get_inbox` | `get-inbox` | `reviewer`, `human` | 否 | 获取工作树路径、Diff 摘要与可见线程 |
| `get_file_diff` | `get-file-diff` | `orchestrator`, `reviewer`, `human` | 否 | 按需拉取单文件 Diff / Interdiff |
| `get_triage_inbox` | `get-triage-inbox` | `orchestrator`, `human` | 否 | 获取 Triage 汇总视图与 `-2` 锁定状态 |
| `add_thread` | `add-thread` | `reviewer`, `human` | 否 | 提交行级审校线程 |
| `reply_thread` | `reply-thread` | `orchestrator`, `reviewer`, `human` | 否 | 回复审校线程（`DISPUTED` 续审须附反例） |
| `vote` | `vote` | `reviewer` | 否 | 投出 `Code-Review`（`-2`/`-1`/`+1`/`+2`） |
| `triage_thread` | `triage-thread` | `orchestrator`, `human` | 否 | 逐条裁决 `ACCEPT` / `DISPUTE` / `WONTFIX` |
| `finalize_triage` | `finalize-triage` | `orchestrator`, `human` | 否 | 汇总裁决并推进状态 |
| `wait_for_triage` | `wait-for-triage` | `orchestrator`, `human` | 否 | 有界长轮询等待进入 Triage 或仲裁 |
| `export_md` | `export-md` | `orchestrator`, `human` | 否 | 导出 Markdown 审校摘要 |
| `human_override` | `human-override` | `human` | 是 | 强制 `+1` 放行或 `-1` 打回 |
| `reviewer_skip` | `reviewer-skip` | `human` | 是 | 跳过卡死审校节点并重算 Quorum |
| `close_change` | `close-change` | `human` | 是 | 清理对应引用与 Worktree 并关闭 Change |
| `gc` | `gc` | `human` | 是 | 回收孤儿 Worktree 目录 |

## MCP 通道行为规范

通过 `hgerrit mcp serve --role <role> --actor <actor>`（兼容 `hgerrit mcp`）启动 STDIO JSON-RPC 2.0 服务端，内部日志全部写入 `stderr` 或 `.git/hgerrit/debug.log`，确保 `stdout` 仅输出合法 JSON-RPC 帧：

- **默认 UDS 代理模式**：`internal/mcp/proxy.go` 携带当前 `cwd`（或 `--repo`）将 `tools/list` 与 `tools/call` 请求转发至 Daemon UDS，不直接打开本地数据库；接收到流式 `progress` 帧后实时转换为 MCP `notifications/progress` 输出。
- **独立兜底模式（`--standalone`）**：本地直连 `.git/hgerrit/state.db` 运行，用于未启动 Daemon 时的单次离线调用。
- **动态工具裁剪**：`tools/list` 仅暴露当前 `--role` 获准调用且非 `HumanOnly` 的 Action。
- **有界长轮询**：`wait_for_triage` 默认等待 `90` 秒；若调用参数携带 `_meta.progressToken`，期间投票数变化时持续发送 `notifications/progress`；到达可裁决状态立即返回 `TriageInbox`，超时则安全返回 `ready: false` 与 `next_poll_hint`。

## CLI 通道与终端护栏

CLI 自动把注册表内的全部 Action 挂载为 kebab-case 子命令，默认作为薄客户端通过 UDS 连接用户级 Daemon 执行；若检测到 Daemon 未运行，命令行给出启动提示（可传 `--standalone` 回退至单次本地直连模式）。

全局参数支持 `--json`、`--role`、`--actor`、`--repo <path>`、`--socket <path>` 与 `--standalone`，并附带以下专用命令：

- `hgerrit daemon [--foreground] [--listen 127.0.0.1:18080] [--idle-timeout 10m]`：启动用户级常驻 Daemon（默认后台托管，传 `--foreground` 保持前台输出日志）。
- `hgerrit daemon status`：查询 Daemon PID、监听端口、Token 路径与已挂载仓库列表。
- `hgerrit mcp serve`：启动 MCP STDIO 代理服务端（保留 `hgerrit mcp` 兼容入口）。
- `hgerrit logs <change-id> <actor> [--patchset N]`：经 Daemon 或本地读取 `.git/hgerrit/logs/` 下的原始运行日志。
- `hgerrit reviewer skip --change-id <id> --actor <name>`：`reviewer-skip` 的快捷别名。
- `hgerrit export --md --change-id <id>`：`export-md` 的快捷别名。
- `hgerrit ui [--change <id>] [--watch] [--port N]`：默认从 Daemon 读取 `ui.token` 并打开常驻面板（传入 `--standalone` 时拉起单仓临时服务）。

执行任何 `HumanOnly` 命令时，`HumanGuard` 在本机端先行拦截带有 `HGERRIT_AGENT` 环境变量的调用，调用 `golang.org/x/term` 校验标准输入为真实交互式终端（`isatty`），并在二次确认后才转发至 Daemon。

## 双通道一致性校验

`internal/parity` 通过静态契约扫描与动态双通道对拍保障 CLI 与 MCP 对等：

- **静态契约扫描**：校验注册表、CLI 帮助清单、参数 Schema 与按角色裁剪的 MCP `tools/list` 1:1 对齐，确认 `HumanOnly` 操作在 MCP 中完全不可见。
- **动态双通道对拍**：在两个临时仓库内分别通过 `hgerrit --json` 与内存 Pipe MCP 执行同一组流转与越权拦截用例，断言返回载荷、SQLite 全表快照及 `refs/hgerrit/*` Tree SHA 完全一致。

执行 `go test -race -v ./internal/parity/...` 即可运行全部对拍校验。

## 边界与限制

- 所有标记 `HumanOnly` 的操作只允许在交互式 CLI 或带 Token 的 Web 界面触发，MCP 通道一律拦截。
- `executor` 仅可访问 `list_changes`、`upload_patchset` 与 `get_todo_fix`，无法读取原始评论或投票。
