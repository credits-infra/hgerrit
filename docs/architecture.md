# `hgerrit` 系统架构设计

`hgerrit` 是运行在本地 Git 仓库 `.git/hgerrit/` 目录下的无头代码审校引擎，采用单一事实来源 `internal/core` 配合声明式 Action 注册表 `internal/actions`，在本地实现 Patchset 快照、Interdiff 对比、双轴投票与人工仲裁闭环。简单来说，它把传统代码评审流水线搬进本地 `.git/` 目录，平时静默执行，仅在模型陷入僵局或达到熔断条件时拉起本地 Web 界面交由开发者裁决。

## 模块分层与依赖关系

```text
cmd/hgerrit
  └── internal/cli          # 人类终端通道（自动挂载 Action、--json、isatty 护栏）
        ├── internal/web    # 按需本地 HTTP + SSE 服务与离线单文件前端
        └── internal/actions# 声明式注册表（Struct Tag -> MCP Schema / CLI Flags + RBAC）
  └── internal/mcp          # Agent STDIO JSON-RPC 通道（角色锁定、wait_for_triage）
        └── internal/actions
              └── internal/core   # 状态机、双轴投票、收敛护栏与视图隔离
                    ├── internal/config # YAML 配置加载与命令模板渲染
                    ├── internal/gitx   # Git Plumbing、无损快照与只读 Worktree
                    ├── internal/store  # SQLite WAL 持久化与 BEGIN IMMEDIATE 事务
                    └── internal/runner # 子进程双路日志与 100ms 批量 SSE 广播
```

## 技术栈与依赖边界

| 层次 | 选型 | 说明 |
| --- | --- | --- |
| 运行时 | Go（`github.com/endcredits/hgerrit`） | 单二进制交付，标准库承载 CLI、JSON-RPC、HTTP 与 SSE |
| 持久化 | `modernc.org/sqlite` | 纯 Go SQLite 实现，免 CGO，便于跨平台编译 |
| 配置与终端 | `gopkg.in/yaml.v3`、`golang.org/x/term` | 解析 `.hgerrit.yaml` 并校验人工操作的交互式终端 |
| 版本控制 | 宿主机原生 `git >= 2.20` | 通过 Plumbing 命令操作独立引用与工作树 |
| 前端资源 | `//go:embed` 单文件 HTML + 离线 `diff2html` | 遵循 Ant Design Design Tokens 与原生 Web 平台能力，零外部请求 |

## 运行时存储布局

所有运行期数据收口在 `git rev-parse --git-common-dir` 解析出的公共 `.git/hgerrit/` 目录下：

```text
.git/hgerrit/
├── config.yaml                  # 可选仓库私有配置（优先于项目根目录 .hgerrit.yaml）
├── state.db                     # SQLite 状态库（WAL 模式）
├── debug.log                    # MCP STDIO 模式下的内部调试日志
├── worktrees/<change-id>/ps<N>/ # 只读 detached worktree（文件权限 0444）
└── logs/<change-id>/ps<N>/      # verified 与各外部 Reviewer 的纯文本执行日志
```

在多 Worktree 协作场景下，上述路径通过 `--git-common-dir` 统一收口到主仓库公共目录，确保跨目录调用指向同一份状态库。

## Git 底层封装与无损快照

`internal/gitx` 通过 `os/exec` 调用宿主机 `git`（启动时校验版本 `>= 2.20`），所有命令统一注入 `LC_ALL=C`、`GIT_PAGER=cat`、`GIT_TERMINAL_PROMPT=0` 并携带 `-c core.quotepath=false -c diff.external=`，消除本地别名或自定义分页器对机读输出的干扰。

每次采集 Patchset 快照时，引擎执行以下无损流程：

1. 将基线提交写入 `refs/hgerrit/<change-id>/base`，避免在 `refs/heads/*` 下产生额外分支。
2. 复制宿主真实 `.git/index` 到临时索引文件，通过 `GIT_INDEX_FILE` 环境变量运行 `git add -A` 与 `git write-tree`，完整保留 `.gitignore` 规则。
3. 使用 `git commit-tree` 生成指向基线的快照提交，并更新 `refs/hgerrit/<change-id>/ps<N>`。

这一机制把工作区与暂存区拍照放进临时索引文件里完成，宿主的 `.git/index` 与 `git status` 输出保持原封不动。

### 只读 Worktree 与差异过滤

- **并发隔离**：`EnsureWorktree` 在 `.git/hgerrit/worktrees/<change-id>/ps<N>` 检出 detached worktree，并将普通文件权限收紧为只读（清除写位），防止并发审校时意外修改文件。清理时 `RemoveWorktree` 先递归恢复写权限，再执行 `git worktree remove --force`。
- **噪音过滤与 Interdiff**：`DiffStat`、`FileDiff` 与 `FullDiff` 均附带 `--no-ext-diff` 及配置项 `diff_exclude` 对应的 `:(exclude)` 路径匹配规则。增量复审时对比 `ps(N-1)` 与 `psN` 得到 Interdiff。
- **生命周期清理**：`CloseChange` 删除对应 Change 的全部 Worktree 与 `refs/hgerrit/<change-id>/*` 引用；`GC` 扫描并清理已关闭或失去关联的孤儿 Worktree。

## SQLite 状态持久化

`internal/store` 使用 `modernc.org/sqlite` 将全部状态保存在 `<git-common-dir>/hgerrit/state.db`，连接初始化强制开启并校验以下参数：

- `PRAGMA journal_mode = WAL`
- `PRAGMA busy_timeout = 5000`
- `PRAGMA foreign_keys = ON`

所有写操作通过 `WithImmediateTx` 持有独立 `*sql.Conn` 显式执行 `BEGIN IMMEDIATE`，使写锁在事务起始阶段立即排队获取，防止多个审校进程并发写入时出现升级死锁。

核心数据表分为 8 张：`changes`、`patchsets`、`threads`、`thread_replies`、`votes`、`todo_fixes`、`reviewer_runs`、`audit_logs`，通过外键与唯一约束保证状态一致性。

## 核心状态机与视图隔离

`internal/core` 围绕 Patchset 快照维护 8 个主状态，确保校验未通过的改动在本地立即回流，不向审校模型派发任务：

```text
INIT ──► VERIFYING ──(失败: Verified -1)──► EXECUTOR_FIXING
             │                                     ▲
       (通过: Verified +1)                         │ (有 ACCEPT / 人工 -1)
             ▼                                     │
         IN_REVIEW ──(达到 Quorum)──► CODE_ORCHESTRATOR_TRIAGE
                                            │
                             ┌──────────────┴──────────────┐
                             ▼                             ▼
                           LGTM                       NEEDS_HUMAN
```

- **幂等重传**：在 `VERIFYING` 或 `IN_REVIEW` 状态下再次调用 `upload_patchset`，若工作区 Tree SHA 未变，直接返回既有结果，避免重复拉起审校子进程。
- **Executor 视野隔离**：`GetTodoFix` 仅返回经 Orchestrator 裁决或 `Verified` 生成的 `todo_fixes` 清单，屏蔽 Reviewer 原始行级评论。
- **漏投票保护**：`driver: "exec"` 子进程即使以退出码 `0` 结束，若未落库对应的 `Code-Review` 投票，运行状态依然标记为 `FAILED`。
- **Reviewer 视野与举证**：`GetInbox` 根据 `reviewer_mutual_visibility` 决定同轮评论是否互看；Reviewer 回复 `DISPUTED` 状态线程时必须附带可复现失败输入反例（`counterexample`）。
- **Quorum 与防掉队**：有效投票数达到 `quorum` 或全部未跳过审校者均已投票时，状态自动流转至 `CODE_ORCHESTRATOR_TRIAGE`；`SkipReviewer` 可踢出卡死节点重新触发判定。
- **Triage 防死循环护栏**：Orchestrator 裁决 `DISPUTE` 时必须附带 `evidence`；存在 2 名及以上审校者打出 `-2` 时系统禁止标记 `WONTFIX`；超过 `max_rounds` 仍未收敛自动切入 `NEEDS_HUMAN`。
- **Human-Override 终极仲裁**：人工 `+1` 强制放行并写入审计日志推进至 `LGTM`，`-1` 强制打回并将 `description` 作为 `P0` 任务写入 `todo_fixes`。`ExportMarkdown`、`CloseChange` 与 `GC` 负责汇总导出和资源回收。

## V1 边界与已知局限

1. **单仓库本地生命周期**：审校历史、日志与自定义 Git Refs 全部绑定在本地 `.git/hgerrit/` 目录内，V1 不提供跨机器同步或远端 Gerrit 服务端协议兼容。
2. **宿主机依赖前提**：运行机器需要安装 `git >= 2.20`；若配置了 `driver: "exec"` 外部审校器，对应的 CLI 工具需已在 `PATH` 中就绪。
3. **视图范围限制**：Web 界面聚焦于 Patchset 差异审校、实时日志折叠与 `Human-Override` 仲裁，不包含全仓库文件树浏览或全局代码搜索。

## V1.2 增量架构：单二进制双模式与用户级 Daemon

V1.2 在保持各仓库 `.git/hgerrit/state.db` 隔离与 `internal/core` 状态机逻辑不变的前提下，引入用户级常驻 Daemon 接管子进程调度、事件广播与多仓库聚合界面：

```text
CLI / MCP Thin Client ──(UDS: $XDG_RUNTIME_DIR/hgerrit.sock)──► hgerrit daemon
                                                                  ├── Pool (map[gitCommonDir]*RepoEngine)
                                                                  ├── Global Hub (跨仓库内存 Pub/Sub)
                                                                  └── Persistent Web UI (127.0.0.1:18080)
```

- **仓库路由归一化**：客户端每次请求携带 `cwd`（或 `--repo`），Daemon 通过 `git rev-parse --git-common-dir` 结合 `EvalSymlinks` 规范化定位主仓库公共目录，生成短哈希 `repo_id`，确保主仓库、子目录与只读 Worktree 命中同一份 `RepoEngine`。
- **`RepoEngine` 懒加载池与单写者**：首次访问仓库时挂载配置与 SQLite 连接；变更类 Action 通过仓库级互斥锁 `writeMu` 串行落盘，只读查询与 `wait_for_triage` 并发执行；当仓库无 `RUNNING` 子进程且无活跃订阅超过 10 分钟，自动关闭数据库连接并回收句柄。
- **近期仓库清单与重名消歧**：已访问仓库路径记录在 `~/.config/hgerrit/repos.json`（权限 `0600`），Daemon 启动或聚合查询时自动剔除磁盘上已删除的仓库路径；若多个仓库目录末段重名，自动补齐一级父目录区分展示。
- **UDS 流式协议**：客户端与 Daemon 通过换行分隔 JSON 帧通信（`progress`、`result`、`error`），Socket 权限收紧为 `0600`；`wait_for_triage` 挂起期间直接监听 `RepoEngine` 内存事件并流式推送进度帧，达标时毫秒级唤醒返回。
