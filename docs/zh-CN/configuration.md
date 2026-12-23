# 配置说明与子进程日志

[English](../configuration.md) | 简体中文

执行 `hgerrit` 时，配置加载器会按照固定顺序查找配置文件：先检查仓库私有的 `.git/hgerrit/config.yaml`，再检查项目根目录的 `.hgerrit.yaml`，最后回退到内置默认值。你可以把团队通用的规则提交到根目录的 `.hgerrit.yaml`，把个人偏好的 Reviewer 模型写进不会被 Git 追踪的 `.git/hgerrit/config.yaml`。

## 加载优先级

配置查找按以下顺序命中即止，命中高优先级文件后，系统直接使用该文件的配置，不会与低优先级文件做字段合并：

1. `<git-common-dir>/hgerrit/config.yaml`（仓库私有配置，适合个人调整模型或在不同 Worktree 间共享）。
2. `<repo-root>/.hgerrit.yaml`（可提交至版本库的团队共享基线配置）。
3. 内置默认值（`quorum: 2`、`max_rounds: 3`、`reviewer_mutual_visibility: false`）。

## 完整配置示例

```yaml
quorum: 2
max_rounds: 3
reviewer_mutual_visibility: false
diff_exclude:
  - "go.sum"
  - "package-lock.json"
  - "*.pb.go"

verified:
  - "go test ./..."
  - "golangci-lint run"

reviewers:
  # 外部进程方式：使用全局或模板注入的 Daemon HTTP MCP 地址提交意见与投票
  - actor: "pi"
    driver: "exec"
    timeout_sec: 600
    max_timeout_sec: 1800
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
      - "Review change {{.ChangeID}} patchset {{.Patchset}}. Working directory is {{.Worktree}}; pass cwd='{{.Worktree}}' to hgerrit MCP tools (get_inbox, get_file_diff, add_thread, vote)."

  # 当前 Harness 协同方式：upload_patchset 返回待派发列表，由当前调度器启动 Sub-agent
  - actor: "neon"
    driver: "subagent"

hooks:
  on_triage_ready: []
  on_needs_human: ["hgerrit", "ui", "--change", "{{.ChangeID}}"]
```

使用上述 `pi` 命令行配置时，你可以把 Daemon 提供的 Streamable HTTP MCP 地址预先添加到 `pi` 的全局配置（`~/.pi/agent/mcp.json`）中，配置中的 `actor` 需要与 URL 末尾的 `<actor>` 保持一致：

```bash
pi mcp add hgerrit --url http://127.0.0.1:18080/mcp/reviewer/pi --exposure direct
```

## 字段说明与校验规则

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `quorum` | `int` | `2` | 推进至 `CODE_ORCHESTRATOR_TRIAGE` 所需的最小有效投票数，必须 `>= 1` |
| `max_rounds` | `int` | `3` | 单次 Change 允许评审的最大轮次，必须 `>= 1` |
| `reviewer_mutual_visibility` | `bool` | `false` | 控制同轮评审期间，Reviewer 能否看到其他 Reviewer 已提交的评论 |
| `diff_exclude` | `[]string` | `[]` | 传给 Git Diff 的 `:(exclude)` 路径过滤规则列表 |
| `verified` | `[]string` | `[]` | 每次上传 Patchset 时按顺序执行的本地校验命令 |
| `reviewers[].actor` | `string` | 必填 | Reviewer 的唯一名称，同一配置内不允许重复；仅允许 `A-Z`、`a-z`、`0-9`、`.`、`_`、`-` 且禁止 `..`，以便与 `/mcp/reviewer/<actor>` 和日志文件名对应 |
| `reviewers[].driver` | `string` | 必填 | 支持 `exec`（启动外部 CLI 进程）和 `subagent`（由当前 Harness 调度） |
| `reviewers[].cmd` | `[]string` | `[]` | 当 `driver` 为 `exec` 时必填，支持 Go 模板占位符 |
| `reviewers[].timeout_sec` | `int` | `300` | 外部 `exec` 进程静默超时时间（秒），子进程持续产生输出时会重置倒计时；填写 `0` 时自动使用默认值 `300` |
| `reviewers[].max_timeout_sec` | `int` | `1800` | 外部 `exec` 进程总时长硬上限（秒），填写 `0` 时取 `1800` 与 `timeout_sec` 中的较大值 |
| `hooks.on_triage_ready` | `[]string` | `[]` | 状态进入 `CODE_ORCHESTRATOR_TRIAGE` 后异步触发的外部命令 |
| `hooks.on_needs_human` | `[]string` | `[]` | 状态进入 `NEEDS_HUMAN` 后异步触发的外部命令 |

## 模板变量

`reviewers[].cmd` 与 `hooks.*` 命令数组支持以下五个 Go `text/template` 占位符变量：

- `{{.Worktree}}`：当前 Patchset 只读 Worktree 的绝对路径。
- `{{.ChangeID}}`：当前 Change ID。
- `{{.Patchset}}`：当前 Patchset 编号（整数）。
- `{{.Actor}}`：当前 Reviewer 的 `actor` 名称。
- `{{.MCPURL}}`：由 Daemon 自动渲染的当前 Reviewer 专属 Streamable HTTP MCP 地址（例如 `http://127.0.0.1:18080/mcp/reviewer/<actor>`）。

## 子进程环境变量与日志保存

当 `internal/runner` 运行 `verified` 命令或 `driver: "exec"` 外部 Reviewer 进程时，会统一做以下运行环境准备：

- **环境变量注入**：自动附加 `NO_COLOR=1`、`TERM=dumb` 与 `HGERRIT_AGENT=1`，抑制彩色控制符和交互式进度条干扰日志，同时确保子进程触发 `HumanOnly` 命令时能被本地终端检查拦截。
- **双路日志采集与 JSONL 流式识别**：命令的标准输出与标准错误会被合并，原样实时写入 `<git-common-dir>/hgerrit/logs/<change-id>/ps<N>/<actor>.log`，同时以 `100 ms` 为窗口批量推送到内存 SSE 频道。解析器会自动识别主流 Harness 的 JSONL 流式输出（包括 Pi `--mode json`、Claude Code `--output-format stream-json`、Codex CLI `exec --json` 与 Gemini CLI `--output-format stream-json`），提取实时活动摘要 `current_activity` 与结构化步骤列表供前端展示；普通文本日志则自动保持纯文本模式（`driver: "subagent"` 类型的运行过程不在外部进程中执行，页面默认隐藏该类型的空白执行日志卡片）。

## 边界与限制

- 当配置文件完全不存在时，程序不会报错，会自动回退至内置默认值；一旦配置文件存在但 YAML 语法错误或字段校验失败，命令会立即中止并提示详细错误位置。
- 命令数组中的模板开启了 `missingkey=error` 检查，使用未定义的占位符（例如 `{{.Unknown}}`）会直接报错退出，防止拼装出错误的外部命令。
