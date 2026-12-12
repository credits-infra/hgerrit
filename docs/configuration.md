# 配置说明

执行 `hgerrit` 时，配置加载器会依次读取仓库私有配置、项目根目录配置和内置默认值。团队可以把共享审校规则放进项目根目录的 `.hgerrit.yaml`，把个人模型配置放进 `.git/hgerrit/config.yaml`。

## 加载优先级

配置查找按以下顺序命中即止，不会做字段级深度合并：

1. `<git-common-dir>/hgerrit/config.yaml`（本地仓库私有，Git 自动忽略，适用于多 Worktree 共享）
2. `<repo-root>/.hgerrit.yaml`（可随仓库提交的团队基线配置）
3. 内置默认值（`quorum: 2`、`max_rounds: 3`、`reviewer_mutual_visibility: false`）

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
  # 跨 Harness：hgerrit 并发拉起外部 CLI 进程
  - actor: "kimi-k3.1"
    driver: "exec"
    timeout_sec: 300
    cmd: ["pi", "run", "--model", "kimi-k3.1-pro", "--cwd", "{{.Worktree}}", "--prompt", "Review change {{.ChangeID}} ps{{.Patchset}} via hgerrit MCP"]

  # 同 Harness：upload_patchset 返回待派发清单，由当前 Harness 启动 Sub-agent
  - actor: "qwen4-max"
    driver: "subagent"

hooks:
  on_triage_ready: []
  on_needs_human: ["hgerrit", "ui", "--change", "{{.ChangeID}}"]
```

## 字段字典与校验规则

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `quorum` | `int` | `2` | 触发 `CODE_ORCHESTRATOR_TRIAGE` 所需的最小有效投票数，必须 `>= 1` |
| `max_rounds` | `int` | `3` | 单次 Change 允许的审校轮次上限，必须 `>= 1` |
| `reviewer_mutual_visibility` | `bool` | `false` | 控制同轮审校期间 Reviewer 能否看到其他 Reviewer 的历史评论 |
| `diff_exclude` | `[]string` | `[]` | 传入 Git Diff 的 `:(exclude)` 过滤模式列表 |
| `verified` | `[]string` | `[]` | `upload_patchset` 时按序执行的本地确定性校验命令 |
| `reviewers[].actor` | `string` | 必填 | 审校者唯一标识，同一配置内禁止重复 |
| `reviewers[].driver` | `string` | 必填 | 仅支持 `exec`（拉起外部进程）与 `subagent`（交由当前 Harness 派发） |
| `reviewers[].cmd` | `[]string` | `[]` | `driver: "exec"` 时必填，支持 Go 模板占位符 |
| `reviewers[].timeout_sec` | `int` | `300` | 外部 `exec` 审校进程超时时间（秒），设为 `0` 时采用默认值 |
| `hooks.on_triage_ready` | `[]string` | `[]` | 进入 `CODE_ORCHESTRATOR_TRIAGE` 后触发的命令 |
| `hooks.on_needs_human` | `[]string` | `[]` | 进入 `NEEDS_HUMAN` 后触发的命令 |

## 模板变量

`reviewers[].cmd` 与 `hooks.*` 参数数组支持以下三个 Go `text/template` 变量：

- `{{.Worktree}}`：当前 Patchset 只读工作树绝对路径
- `{{.ChangeID}}`：当前 Change ID
- `{{.Patchset}}`：当前 Patchset 编号（整数）

## 子进程日志与环境变量

`internal/runner` 拉起 `verified` 命令或 `driver: "exec"` 外部审校进程时，统一执行以下运行时封装：

- **环境变量注入**：自动设置 `NO_COLOR=1`、`TERM=dumb` 与 `HGERRIT_AGENT=1`，关闭彩色控制符与动态进度条，同时阻止子进程调用人工专属指令。
- **双路输出落盘**：合并捕获 `stdout` 与 `stderr`，同步写入 `<git-common-dir>/hgerrit/logs/<change-id>/ps<N>/<actor>.log` 并按 100ms 窗口批量推送至内存 SSE 广播通道。

## 边界与限制

- 缺失配置文件时不报错，直接回退内置默认值；配置文件存在且 YAML 解析或字段校验失败时，命令直接中止并返回明确错误。
- 使用未定义的模板字段（如 `{{.Unknown}}`）会触发 `missingkey=error` 报错，防止静默拼出错误命令。
