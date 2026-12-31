# `hgerrit` 系统架构设计

[English](../architecture.md) | 简体中文

`hgerrit` 是一个直接在本地 Git 仓库 `.git/hgerrit/` 目录内运行的代码评审引擎。它围绕核心状态引擎 `internal/core` 和统一注册表 `internal/actions` 构建，在用户级常驻 Daemon 中提供 Patchset 无损快照、Interdiff 对比、双轴投票、Streamable HTTP MCP 服务与多仓库 Web 界面。自动化评审会在后台运行；如果 Reviewers 在给定轮次内无法达成一致，或者出现多个 `-2` 否决意见，系统会切入等待人工处理状态，由你打开本地 Web 界面查看差异并做出决定。

## 模块分层与通信路径

整个系统编译为单一二进制文件 `hgerrit`，CLI 通过 UDS 与常驻 Daemon 通信，Agent 通过 Daemon 暴露的 Streamable HTTP MCP 接口接入，二者共用同一套底层引擎：

```text
cmd/hgerrit
  └── internal/cli            # CLI 客户端（通过 UDS 连接 Daemon，未启动时自动后台启动）
        └── internal/daemon   # 用户级常驻服务（RepoEngine 池、单写者锁、UDS RPC、全局事件中心）
              ├── internal/mcp      # Streamable HTTP MCP 服务（/mcp/{role}/{actor}，按 cwd 路由仓库）
              ├── internal/web      # 本地 HTTP + SSE 服务与内嵌前端页面（HTML 壳 + CSS + ES 模块）
              └── internal/actions  # 统一注册表（由 Struct Tag 生成 MCP Schema、CLI 参数与角色权限）
                    └── internal/core     # 状态机、双轴投票、防循环规则与信息隔离
                          ├── internal/config # YAML 配置加载、Actor 校验与模板替换
                          ├── internal/gitx   # Git 底层命令封装、临时索引快照与只读 Worktree
                          ├── internal/store  # SQLite WAL 持久化与 BEGIN IMMEDIATE 事务
                          └── internal/runner # 子进程日志双路写入与 100 ms 批量 SSE 广播
  └── internal/parity         # CLI（UDS）与 MCP（Streamable HTTP）一致性测试
```

## 技术选型

| 层次 | 选型 | 说明 |
| --- | --- | --- |
| 运行时 | Go（`github.com/endcredits/hgerrit`） | 单二进制交付，使用标准库实现 CLI、HTTP/SSE、JSON-RPC 与 UDS 通信 |
| 持久化 | `modernc.org/sqlite` | 纯 Go SQLite 实现，无需 CGO，便于跨平台编译 |
| 配置与终端 | `gopkg.in/yaml.v3`、`golang.org/x/term` | 解析配置文件，并在执行人工操作时校验真实交互式终端 |
| 版本控制 | 宿主机 `git >= 2.20` | 通过底层 Plumbing 命令维护自定义引用与只读 Worktree |
| 前端界面 | `//go:embed` HTML 壳、CSS、原生 ES 模块 + 离线 `diff2html` | 基于 Material Design 3 Expressive 语义令牌与原生 Web API 构建；异步加载 Google Fonts（`no-referrer`）并保留系统字体回退 |

## 运行时存储布局

每个仓库的评审数据与用户级 Daemon 的元信息分开保存，各自负责不同的职责：

### 仓库级评审目录

每个仓库的所有评审数据都集中保存在 `git rev-parse --git-common-dir` 解析出的公共 `.git/hgerrit/` 目录下：

```text
.git/hgerrit/
├── config.yaml                    # 可选仓库私有配置（优先级高于根目录 .hgerrit.yaml）
├── state.db                       # SQLite 状态库（WAL 模式）
├── worktrees/<change-id>/ps<N>/   # 只读 detached worktree（清除写权限位，文件权限 0444）
└── logs/<change-id>/ps<N>/        # Verified 与外部 exec Reviewer 子进程的纯文本执行日志
```

当你从主仓库目录、子目录或任意 `git worktree` 中调用 `hgerrit` 时，工具会通过 `--git-common-dir` 结合 `filepath.EvalSymlinks` 定位到同一份 `.git/hgerrit/` 目录，确保所有目录操作的是同一个状态库。

### 用户级常驻配置与 Socket 路径

用户级 Daemon 的连接文件与配置保存在以下路径：

- **配置目录**：依次读取 `HGERRIT_CONFIG_DIR`、`$XDG_CONFIG_HOME/hgerrit`，未设置时默认使用 `~/.config/hgerrit/`，目录权限为 `0700`。内部保存已访问仓库清单 `repos.json`（权限 `0600`）、后台日志 `daemon.log`（权限 `0600`）与 Web 鉴权密钥 `ui.token`（权限 `0600`）。
- **UDS Socket 路径**：依次读取命令行 `--socket`、环境变量 `HGERRIT_SOCKET`；在 macOS 上默认使用 `~/Library/Caches/hgerrit/daemon.sock`；在 Linux 上优先使用 `$XDG_RUNTIME_DIR/hgerrit.sock`，若未设置则使用 `/tmp/hgerrit-<uid>/daemon.sock`（所在目录权限为 `0700`，Socket 文件权限为 `0600`）。

## 用户级 Daemon 与多仓库调度

```text
CLI 客户端 ──(UDS 换行分隔 JSON 帧)──────┐
                                         ▼
                                    hgerrit daemon
                                         ├── Pool（按 gitCommonDir 索引的 RepoEngine 池）
                                         ├── GlobalHub（跨仓库内存事件订阅中心）
                                         └── HTTP Server（127.0.0.1:18080）
                                               ├── Web UI + SSE（/、/api/...）
                                               └── Streamable HTTP MCP（/mcp/{role}/{actor}）
```

1. **自动启动与仓库路由**：CLI 连接默认 UDS 失败时，会自动在后台启动一次 `hgerrit daemon`（测试环境可通过 `HGERRIT_NO_AUTOSTART=1` 关闭）。Daemon 收到 UDS 的 `cwd`/`--repo` 或 HTTP MCP Tool 参数里的 `cwd` 后，通过 `git rev-parse --git-common-dir` 与符号链接解析生成短哈希 `repo_id`。首次访问某仓库时，`Pool` 才打开对应的 SQLite 数据库与配置并注入当前 HTTP 基础地址；后续调用直接复用内存中的 `RepoEngine`。
2. **并发引用计数与单写者串行**：每次请求或 Web 查询访问 `RepoEngine` 前，先通过 `Acquire` 递增活跃操作计数并更新最后使用时间，操作结束后通过 `Release` 释放。针对同一仓库的状态变更操作由 `writeMu` 互斥锁串行执行，只读查询与 `wait_for_triage` 长等待则可以并发处理。
3. **空闲回收与重名区分**：后台定期扫描已挂载仓库，仅当仓库同时满足“当前没有活跃操作”、“没有 `RUNNING` 状态子进程”以及“没有活跃 SSE 订阅者”且空闲超过 `--idle-timeout`（默认 `10m`）时，才关闭数据库连接并从内存中卸载。Daemon 还会自动剔除磁盘上已删除的仓库记录；多个仓库目录末段重名时，自动补上一级父目录名称区分显示。
4. **有序启动与安全边界**：Daemon 严格按照“绑定 UDS Socket -> 启动 HTTP 服务、写入 `ui.token` 并挂载 `/mcp/` -> 开始接受 UDS 连接”的顺序初始化，避免重复启动覆盖运行中服务的 `ui.token`，也确保客户端拿到状态时 HTTP 端口和密钥已经就绪。UDS 单条请求上限为 `16 MB`；`logs` 查询校验 `change_id` 与 `log_actor` 路径安全并限制单次返回最多 `12 MB`；关闭服务时等待 UDS 接收循环退出后再等待所有活跃连接完成，避免并发回收问题。

## Git 无损快照与只读 Worktree

`internal/gitx` 通过调用宿主机 `git` 命令完成版本管理（启动时校验版本 `>= 2.20`）。为避免本地 Git 配置干扰机读输出，所有子进程都会注入 `LC_ALL=C`、`GIT_PAGER=cat` 与 `GIT_TERMINAL_PROMPT=0`，并附带 `-c core.quotepath=false -c diff.external=`。

每次通过 `upload_patchset` 采集 Patchset 快照时，引擎按以下步骤执行，不会修改你工作区或暂存区的状态：

1. 将基线提交记录到自定义引用 `refs/hgerrit/<change-id>/base`，不在 `refs/heads/*` 下创建额外分支。
2. 复制当前真实的 `.git/index` 到临时索引文件，并在 `GIT_INDEX_FILE` 环境变量指向该临时文件的情况下运行 `git add -A` 与 `git write-tree`，完整遵守 `.gitignore` 规则。
3. 使用 `git commit-tree` 生成指向基线的快照提交，并更新 `refs/hgerrit/<change-id>/ps<N>`。整个过程保持宿主机真实 `.git/index` 与 `git status` 原封不动。

此外，工作树和差异计算具备以下保障：

- **只读工作树隔离**：`EnsureWorktree` 在 `.git/hgerrit/worktrees/<change-id>/ps<N>` 检出对应版本的 detached worktree，并移除文件写权限（`0444`），避免多个 Reviewer 并发查看代码时意外修改工作区。删除时 `RemoveWorktree` 会先恢复目录与文件写权限，再执行 `git worktree remove --force`。
- **噪音过滤与 Interdiff**：计算统计信息与差异时统一附带 `--no-ext-diff`，并将配置中的 `diff_exclude` 转换为 `:(exclude)` 路径过滤规则。新一轮复审时，引擎直接对比 `ps(N-1)` 与 `psN` 生成增量 Interdiff。
- **引用与目录清理**：`close_change` 会删除对应 Change 的全部 Worktree 与 `refs/hgerrit/<change-id>/*` 引用；`gc` 命令会扫描并清理已经关闭或失去关联的残留 Worktree 目录。

## SQLite 状态持久化

`internal/store` 使用纯 Go 的 `modernc.org/sqlite` 驱动将状态保存在 `<git-common-dir>/hgerrit/state.db`，并在初始化连接时开启并校验三项参数：

- `PRAGMA journal_mode = WAL`
- `PRAGMA busy_timeout = 5000`
- `PRAGMA foreign_keys = ON`

所有写操作都通过 `WithImmediateTx` 显式开启 `BEGIN IMMEDIATE` 事务，让写锁在事务开头排队获取，从而防止多个进程并发写入时出现锁升级冲突。数据库共包含 8 张核心数据表：`changes`、`patchsets`、`threads`、`thread_replies`、`votes`、`todo_fixes`、`reviewer_runs` 与 `audit_logs`。

## 核心状态机与评审机制

`internal/core` 围绕 Patchset 维护 8 个状态（`INIT`、`VERIFYING`、`EXECUTOR_FIXING`、`IN_REVIEW`、`CODE_ORCHESTRATOR_TRIAGE`、`LGTM`、`NEEDS_HUMAN` 与 `CLOSED`）。当构建或测试脚本未通过时，改动会直接退回给 Executor 修复，不会浪费 Reviewer 的评审调用：

```text
INIT ──► VERIFYING ──(失败: Verified -1)──► EXECUTOR_FIXING
             │                                     ▲
       (通过: Verified +1)                         │ (存在 ACCEPT 项或人工 -1)
             ▼                                     │
         IN_REVIEW ──(达到 Quorum)──► CODE_ORCHESTRATOR_TRIAGE
                                            │
                             ┌──────────────┴──────────────┐
                             ▼                             ▼
                           LGTM                       NEEDS_HUMAN
```

核心规则如下：

- **幂等重传**：当 Change 处于 `VERIFYING` 或 `IN_REVIEW` 状态时再次调用 `upload_patchset`，如果工作区的 Tree SHA 与最新 Patchset 一致，引擎会直接返回已有记录，不重复运行检查或触发新一轮评审。
- **Executor 信息隔离**：`get_todo_fix` 只会返回经过 Orchestrator 梳理后的待修复清单或 `Verified` 失败摘要，不向 Executor 暴露 Reviewer 的原始行级评论与投票细节，确保修复聚焦在确认要改的问题上。
- **投票完整性校验**：对于 `driver: "exec"` 启动的外部 Reviewer 进程，即使进程以退出码 `0` 结束，如果没有向当前 Patchset 提交 `Code-Review` 投票，运行状态仍然记录为 `FAILED`。
- **Reviewer 可见性与反驳举证**：`get_inbox` 会根据配置项 `reviewer_mutual_visibility` 决定同轮 Reviewer 能否互相看到历史评审内容；当 Orchestrator 把某条 Thread 标为 `DISPUTED` 后，Reviewer 如果想坚持意见，回复时必须提供可复现失败场景的反例参数 `counterexample`。
- **Quorum 与跳过机制**：当有效 `Code-Review` 投票数达到配置的 `quorum`，或所有未被跳过的 Reviewer 都已完成投票时，Change 自动推进到 `CODE_ORCHESTRATOR_TRIAGE`。如果某个节点长时间卡住，人工可以通过 `reviewer-skip` 跳过该节点并重新触发推进判断。
- **裁决保护与人工接管**：Orchestrator 将某条 Thread 裁决为 `DISPUTE` 时必须提供具体证据 `evidence`；当同一 Patchset 中有至少 2 位 Reviewer 给出 `-2` 投票时，系统禁止把任何 Open Thread 直接标为 `WONTFIX`；如果总轮次超过 `max_rounds` 仍存在需要修改的问题，状态自动转为 `NEEDS_HUMAN` 等待人类介入。
- **人类最终决定**：在 Web 界面或授权交互终端执行 `human-override` 时，人工 `+1` 会立即写入审计日志并将 Change 推进为 `LGTM`，人工 `-1` 会把必填说明 `description` 作为 `P0` 任务写入 `todo_fixes`，并将状态退回至 `EXECUTOR_FIXING`。

## 边界与限制

- 所有状态记录、执行日志与自定义 Git 引用都保存在本地 `.git/hgerrit/` 目录下，不包含跨主机同步或远端 Gerrit 协议对接功能。
- 运行机器必须已安装 `git >= 2.20`；如果你在配置中启用了 `driver: "exec"` 外部命令，需要确保对应的可执行程序已在当前 `PATH` 中就绪。
- 本地 Web 界面专注于展示 Patchset 差异、外部进程日志、Thread 讨论与 `Human-Override` 决定操作，不提供完整仓库文件树浏览或全局代码搜索功能。
