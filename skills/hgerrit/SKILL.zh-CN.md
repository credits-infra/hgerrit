---
name: hgerrit
description: >-
  指导 AI Agent 与开发者在本地 Git 仓库中通过 Streamable HTTP MCP 或 CLI 使用 hgerrit（Headless Gerrit）。
  适用于配置 .hgerrit.yaml 与 MCP 服务、创建 Change、上传 Patchset、编排多 Reviewer 代码评审、整理 Thread，
  以及处理 NEEDS_HUMAN 人工决定流程。
---

# `hgerrit`（Headless Gerrit）使用指南

[English](./SKILL.md) | 简体中文

使用 `hgerrit` 在本地 Git 仓库的 `.git/hgerrit/` 目录内运行多 Reviewer 代码评审。用户级常驻守护进程 `hgerrit daemon` 统一管理本地多仓库状态、Patchset 无损快照、双轴投票（`Verified` 与 `Code-Review`）、Streamable HTTP MCP 接口（`/mcp/{role}/{actor}`）以及多仓库聚合 Web 界面。

## 前置准备与配置

确认宿主机已安装 `git >= 2.20`，并在项目根目录编译或确认 `hgerrit` 可执行文件就绪：

```bash
go build -o hgerrit ./cmd/hgerrit
hgerrit daemon
hgerrit daemon status
```

- 执行任意 CLI 命令时，客户端会通过 Unix Domain Socket 连接后台 Daemon；如果 Daemon 未运行，客户端会自动启动并连接 `127.0.0.1:18080`（设置环境变量 `HGERRIT_NO_AUTOSTART=1` 可关闭自动启动）。
- 配置查找按顺序命中即止，不会合并字段：
  1. `<git-common-dir>/hgerrit/config.yaml`（仓库私有配置，不被 Git 追踪）
  2. `<repo-root>/.hgerrit.yaml`（提交至代码库的团队共享配置）
  3. 内置默认值（`quorum: 2`、`max_rounds: 3`、`reviewer_mutual_visibility: false`）

如果修改根目录 `.hgerrit.yaml` 后未生效，请先检查仓库中是否还残留了 `.git/hgerrit/config.yaml`。

### 推荐仓库配置模板（`.hgerrit.yaml`）

```yaml
quorum: 3
max_rounds: 3
reviewer_mutual_visibility: false

diff_exclude:
  - "go.sum"
  - "package-lock.json"

verified:
  - "go vet ./..."
  - "go test ./..."

reviewers:
  - actor: "pi"
    driver: "exec"
    timeout_sec: 600
    cmd:
      - "pi"
      - "--no-session"
      - "--provider"
      - "commandcode"
      - "--model"
      - "deepseek/deepseek-v4.1-flash"
      - "--tools"
      - "read,grep,find,ls,mcp__*"
      - "-p"
      - "--mode"
      - "json"
      - >-
        Review change {{.ChangeID}} patchset {{.Patchset}} as reviewer {{.Actor}}.
        Working directory is {{.Worktree}}.
        Always pass cwd="{{.Worktree}}" when calling hgerrit MCP tools (get_inbox, get_file_diff, add_thread, reply_thread, vote).
        Do not modify files. File concise threads and submit your final vote (-2, -1, +1, or +2).

  - actor: "neon"
    driver: "subagent"

  - actor: "hydrogen"
    driver: "subagent"

hooks:
  on_triage_ready: []
  on_needs_human: []
```

- 调用 `pi` 时请务必在 `--tools` 中保留 `mcp__*`，否则 `pi` 会隐藏全部 MCP 工具。
- `reviewers[].cmd` 与 `hooks.*` 支持五个 Go 模板变量：`{{.Worktree}}`、`{{.ChangeID}}`、`{{.Patchset}}`、`{{.Actor}}` 与 `{{.MCPURL}}`。

### 注册 Streamable HTTP MCP

按角色把对应的 `/mcp/{role}/{actor}` 地址写入各自 Harness 的配置文件：

- **Antigravity（`~/.gemini/config/mcp_config.json`）**：
  ```json
  {
    "mcpServers": {
      "hgerrit": {
        "url": "http://127.0.0.1:18080/mcp/orchestrator/orchestrator-neon"
      },
      "hgerrit-neon": {
        "url": "http://127.0.0.1:18080/mcp/reviewer/neon"
      },
      "hgerrit-hydrogen": {
        "url": "http://127.0.0.1:18080/mcp/reviewer/hydrogen"
      }
    }
  }
  ```
- **`pi`（`~/.pi/agent/mcp.json`）**：
  ```bash
  pi mcp add hgerrit --url http://127.0.0.1:18080/mcp/reviewer/pi --exposure direct
  ```

修改 `mcp_config.json` 后需要重启对应 Agent Harness 以重新加载工具列表，并确保 `hgerrit daemon` 处于运行状态。

## 角色权限与调用规则

1. **每次调用 HTTP MCP 工具都必须传入绝对路径 `cwd`**：不确定目录时先运行 `pwd` 或 `git status` 确认；传入 `.` 等相对路径会被服务端直接拒绝。
2. **遵守 `actor` 命名约束**：配置与 URL 路径中的 `actor` 仅允许 `A-Z`、`a-z`、`0-9`、`.`、`_`、`-`，禁止包含 `..` 或空白字符。
3. **按角色使用允许的工具**：
   - `orchestrator`：`create_change`、`list_changes`、`get_change`、`upload_patchset`、`get_todo_fix`、`get_file_diff`、`get_triage_inbox`、`reply_thread`、`triage_thread`、`finalize_triage`、`wait_for_triage`、`export_md`。
   - `executor`：`list_changes`、`upload_patchset`、`get_todo_fix`（`get_todo_fix` 会屏蔽 Reviewer 的原始行级评论与投票细节）。
   - `reviewer`：`list_changes`、`get_inbox`、`get_file_diff`、`add_thread`、`reply_thread`、`vote`。
   - `human`：禁止通过 MCP 访问，HTTP 入口返回 `403 Forbidden`。
4. **严禁绕过 `HumanOnly` 限制**：`human-override`、`reviewer-skip`、`close-change` 与 `gc` 只能在人类交互式终端（未设置 `HGERRIT_AGENT` 且 `isatty` 为真）或通过 `ui.token` 鉴权的本地 Web 界面执行。Change 进入 `NEEDS_HUMAN` 时，Agent 必须暂停并交给人类处理。

## Orchestrator 编排工作流

按以下步骤推动一次完整的代码评审直到 `LGTM`：

1. **创建 Change**：
   - 传入目标仓库根目录的绝对路径 `cwd` 与清晰标题调用 `create_change`。
   - **审阅已有提交区间时的基线调整**：`create_change` 默认以当前 `HEAD` 作为 `refs/hgerrit/<change-id>/base`。如果需要审阅当前分支已经提交的历史变更，可在上传 PS1 前把基线指针移到目标基线提交：
     ```bash
     git update-ref refs/hgerrit/<change-id>/base <base-sha>
     ```
2. **上传 Patchset**：
   - 传入 `cwd` 与 `change_id` 调用 `upload_patchset`。
   - 检查返回的 `verified_score`：
     - 如果为 `-1`，状态为 `EXECUTOR_FIXING`。调用 `get_todo_fix` 或查看 `hgerrit logs <change-id> verified --patchset <N>`，修复编译或测试问题后重新提交并再次上传。
     - 如果为 `+1`，状态进入 `IN_REVIEW`。Daemon 会在后台自动启动所有 `driver: "exec"` 外部 Reviewer，并在返回结果中列出 `pending_subagents` 及其只读 `worktree` 路径。
3. **派发 `subagent` Reviewer 并等待汇总**：
   - 为 `pending_subagents` 中的每个成员启动只读 Sub-agent（开启 MCP 工具并关闭文件写入权限），指定其专属 Reviewer MCP 服务（例如 `hgerrit-neon` 或 `hgerrit-hydrogen`），并要求它把 `cwd` 设为返回的 `worktree` 路径。
   - 同时调用 `wait_for_triage`：
     - 如果当前 Harness 支持在工具返回时提前唤醒模型，可把 `timeout_sec` 设为 Harness 允许的上限（Antigravity 客户端单次调用上限为 `180` 秒，建议将 `timeout_sec` 设为 `150` 并在返回 `ready: false` 时再次调用）；否则保持默认或设置 `>= 90` 秒。
     - `wait_for_triage` 只负责轮询状态和事件，不会重新派发 Reviewer。
4. **核查与裁决（Triage）**：
   - `wait_for_triage` 返回 `ready: true` 后，调用 `get_triage_inbox` 与 `get_change` 读取全部反馈。
   - 对照源码核实每条处于 `OPEN` 状态的 Thread，随后逐一调用 `triage_thread`：
     - `ACCEPT`：确认存在真实缺陷、并发竞争、安全漏洞、行为回归或文档错误时使用，并填写清晰的 `rationale` 与 `fix_instruction`。
     - `DISPUTE`：Reviewer 的事实前提有误时使用，必须填写具体代码行号或逻辑反驳作为 `evidence`。
     - `WONTFIX`：重复意见、非阻塞格式建议或超出需求范围的设计扩展可使用 `WONTFIX` 并说明原因。当同一 Patchset 收到至少 2 个 `-2` 投票时，系统会禁止直接标为 `WONTFIX`。
   - 调用 `finalize_triage`：
     - 进入 `LGTM`：表示评审通过且无遗留修复项，随后调用 `export_md` 生成可用于 PR 描述的 Markdown 摘要。
     - 进入 `EXECUTOR_FIXING`：说明存在 `ACCEPT` 修复项且当前未达 `max_rounds` 上限。完成修复与测试、提交代码后（如果修改并重新编译了 `hgerrit` 二进制文件，需重启 `hgerrit daemon`），回到第 2 步上传新 Patchset 复审。
     - 进入 `NEEDS_HUMAN`：说明轮次达到 `max_rounds` 上限、存在 `-2` 否决锁定或有待处理的 `DISPUTE`。运行 `HGERRIT_NO_BROWSER=1 hgerrit ui --change <change-id>` 生成带 Token 的界面地址，交由人类查看差异并决定（`+1` 通过或 `-1` 退回修复）。

## Reviewer Sub-agent 执行规范

以 `reviewer` 身份运行 Sub-agent 时，严格遵守以下约定：

1. **只使用指派给自己的 MCP 服务**（`hgerrit-neon` 或 `hgerrit-hydrogen`），严禁调用 `hgerrit`（Orchestrator 服务端）或其他 Reviewer 的端点。
2. **保持只读**：每次调用 MCP 都传入任务提示词中的 `worktree` 绝对路径作为 `cwd`，不修改仓库中的任何文件。
3. 先调用 `get_inbox` 获取 `base_stats`、`interdiff`（PS2 及以后）、`worktree` 路径和可见 Thread。
4. 通过 `get_file_diff` 查看变更文件差异（PS1 传 `from_ps: 0, to_ps: 0`，PS2+ 传相邻 Patchset 编号获取增量 Interdiff），必要时结合 `read_file` 阅读周边完整上下文。
5. 只针对真实问题（逻辑缺陷、并发竞争、安全边界、协议边界异常、功能回归或与实现不符的文档错误）调用 `add_thread` 提交带精确 `file_path` 与从 `1` 开始行号的评论；如果针对 `DISPUTED` 状态续评坚持观点，调用 `reply_thread` 时必须附带可复现的反例参数 `counterexample`。
6. 评审结束前务必调用 `vote` 投出 `-2`、`-1`、`+1` 或 `+2` 并附上简要说明。

## 常见问题排查与边界与限制

### 常见问题排查

- **修改 `.hgerrit.yaml` 不生效**：检查 `.git/hgerrit/config.yaml` 是否存在，它的加载优先级高于项目根目录配置文件。
- **快照带入多余的未追踪文件**：`upload_patchset` 会在临时索引中执行遵循 `.gitignore` 的 `git add -A`，上传前请确保工作区没有未忽略的临时二进制文件或截图。
- **查询执行与后台日志**：使用 `hgerrit logs <change-id> <actor> [--patchset N]` 查看 `verified` 或外部 `exec` Reviewer 输出；Daemon 启动或端口绑定异常请查看 `~/.config/hgerrit/daemon.log`。

### 边界与限制

- **HTTP 安全校验范围**：`/api/*` 接口校验回环 `Host`（仅接受 `127.0.0.1`、`localhost` 或 `[::1]`）以及与当前访问地址完全同源的 `Origin`（含协议与端口），返回 `403` 时请核对访问地址是否使用了自定义本地域名别名；`/mcp/{role}/{actor}` 拒绝携带任意 `Origin`（`403`）、非回环或空 `Host`（`403`）以及非 `application/json` 媒体类型的 `POST` 请求（`415`）。
- **单机可信环境假设**：`/api/*` 只读接口与 `/mcp/{role}/{actor}` 不校验 `ui.token`，不提供同一宿主机上多个 UNIX 用户之间的隔离，请仅在单人可信开发机上使用。
