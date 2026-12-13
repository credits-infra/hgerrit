# Implementation Plan: Headless Gerrit (`hgerrit`) V1.1

Source spec: [PRD.md](../PRD.md)

## Overview

`hgerrit` 是运行在本地 Git 仓库 `.git/hgerrit/` 目录下的无头代码审校引擎，服务于多 Agent 协作开发工作流。项目采用单一事实来源（`internal/core`）配合声明式 Action 注册表（`internal/actions`），以纯 Go 二进制提供 CLI、MCP STDIO 与按需本地 Web UI 三种交互界面。

## Architecture Decisions

1. **Go Module & 最小依赖边界**：Module 路径定为 `github.com/endcredits/hgerrit`。外部直接依赖严格收敛为 3 个：`modernc.org/sqlite`（免 CGO SQLite）、`gopkg.in/yaml.v3`（YAML 配置解析）与 `golang.org/x/term`（交互式终端校验）。CLI 参数绑定、MCP JSON-RPC 2.0、HTTP + SSE 与随机 Token 生成全部使用 Go 标准库实现。
2. **Git 存储隔离与跨 Worktree 兼容**：所有运行时状态收口在 `git rev-parse --git-common-dir` 下的 `hgerrit/` 目录，并通过自定义引用 `refs/hgerrit/<change-id>/ps<N>` 与只读 detached worktree 实现并发审校隔离，保留宿主暂存区与工作区原貌。
3. **SQLite 并发写保护**：使用 `WAL` 模式、`busy_timeout = 5000` 与 `foreign_keys = ON`。所有写入事务通过独立 `*sql.Conn` 显式执行 `BEGIN IMMEDIATE`，避免 Go `database/sql` 默认 `BEGIN DEFERRED` 在并发升级写锁时触发忙等待竞争。
4. **单文件离线 Web UI**：前端采用单文件 HTML 配合离线 `diff2html` 静态资源，通过 `//go:embed` 嵌入二进制，遵循 Ant Design Design Tokens 与 Modern Web 原生 HTML/CSS/DOM 能力，零前端构建工具链与零外部网络请求。
5. **实时文档同步**：代码演进与 `docs/`（`architecture.md`、`configuration.md`、`cli-and-mcp.md`、`web-ui.md`）在同一个原子提交内同步更新，所有中文文档均遵循 `document-style-guard` 写作约束。

## Package Dependency Graph

```text
cmd/hgerrit
  └── internal/cli ──┬── internal/web (embed assets + HTTP/SSE)
                     └── internal/actions ── internal/core ──┬── internal/config
  └── internal/mcp ──────┘                                   ├── internal/gitx
                                                             ├── internal/store
                                                             └── internal/runner
```

## Task List

### Phase 0: Environment Setup, Plan Persistence & Scaffold
- [x] Task 0.1: 落盘 `tasks/plan.md`、`tasks/todo.md` 与初始 `docs/architecture.md`
- [x] Task 0.2: 安装 `linux-arm64` Go 工具链并初始化 Go Module 与项目脚手架

### Phase 1: Foundation Layer (`config`, `gitx`, `store`)
- [x] Task 1.1: 实现配置加载器 `internal/config` 与 `docs/configuration.md`（可与 1.2/1.4 并行）
- [x] Task 1.2: 实现 Git Plumbing 封装与无损快照 `internal/gitx`，同步 `docs/architecture.md`
- [x] Task 1.3: 实现只读 Worktree、Diff/Interdiff 与清理逻辑 `internal/gitx`，同步 `docs/architecture.md`
- [x] Task 1.4: 实现 SQLite WAL 持久化与 `BEGIN IMMEDIATE` 事务 `internal/store`，同步 `docs/architecture.md`
- [x] Checkpoint 1: `go test -race ./... && go vet ./...` 全通过

### Phase 2: Process Scheduler & Core State Machine (`runner`, `core`)
- [x] Task 2.1: 实现子进程双路日志与 100ms 批量 SSE Broker `internal/runner`，同步 `docs/configuration.md`
- [x] Task 2.2: 实现 Change 生命周期、幂等 `upload_patchset`、`Verified` 门禁与 Executor 视图隔离 `internal/core`，同步 `docs/architecture.md`
- [x] Task 2.3: 实现 Reviewer 收件箱、Thread 举证护栏、投票与 Quorum/Skip `internal/core`，同步 `docs/architecture.md`
- [x] Task 2.4: 实现 Orchestrator Triage 护栏、`-2` 否决锁、`Human-Override` 与 Markdown 导出 `internal/core`，同步 `docs/architecture.md`
- [x] Checkpoint 2: `go test -race ./... && go vet ./...` 全通过

### Phase 3: Declarative Action Registry, Dual Channels & Parity Tests
- [x] Task 3.1: 实现声明式 Action 注册表与 RBAC `internal/actions`，创建 `docs/cli-and-mcp.md`
- [x] Task 3.2: 实现 MCP STDIO Server 与有界长轮询 `wait_for_triage` `internal/mcp`，同步 `docs/cli-and-mcp.md`
- [x] Task 3.3: 实现自动挂载 CLI 与 `HumanOnly` 终端护栏 `internal/cli`，同步 `docs/cli-and-mcp.md`
- [x] Task 3.4: 实现静态契约扫描与动态双通道对拍测试 `internal/parity`，同步 `docs/cli-and-mcp.md`
- [x] Checkpoint 3: `go test -race ./... && go vet ./...` 全通过

### Phase 4: Lightweight On-Demand Web UI & Final E2E
- [x] Task 4.1: 实现本地 HTTP/SSE 服务与 32 字节随机 Token 鉴权 `internal/web`，创建 `docs/web-ui.md`
- [x] Task 4.2: 实现 `//go:embed` 单文件离线前端（Ant Design Tokens + Modern Web + 离线 `diff2html`）并对接 `hgerrit ui`，同步 `docs/web-ui.md`
- [x] Task 4.3: 编写端到端集成测试 `internal/e2e_test.go` 与精简 `README.md`
- [x] Checkpoint 4: 全量 `-race` 测试、`go vet`、二进制构建与 `document-style-guard` 检查通过

## Risks and Mitigations

| Risk | Impact | Mitigation |
| --- | --- | --- |
| 沙箱内缺少 Go 工具链且宿主机为 `aarch64` | High | 下载 `linux-arm64` Go 官方包至 `~/.local/go` 并配置沙箱可见缓存目录 |
| `database/sql` 默认 `DEFERRED` 事务引发写锁竞争 | High | `WithImmediateTx` 显式持有 `*sql.Conn` 执行 `BEGIN IMMEDIATE` |
| Git `< 2.31` 不支持 `--path-format=absolute` | Med | 统一通过 `filepath.Abs` 解析 `git rev-parse --git-common-dir` 相对路径 |
| 只读 Worktree 导致 `git worktree remove` 权限失败 | Med | 删除前递归恢复写权限，再执行 `git worktree remove --force` |

---

## V1.2 增量升级规划（单二进制双模式、用户级 Daemon 与多仓库聚合面板）

### 新增架构决策
1. **核心层零改动**：`internal/core`、`internal/gitx`、`internal/store` 与 `internal/actions` 保持现有契约不变；仅在 `internal/runner.Broker` 增加 `SetOnPublish` 与 `SubscriberCount` 供 Daemon 转发事件及判断闲置状态。
2. **用户级 UDS Daemon 与仓库路由**：`internal/daemon` 通过 `$XDG_RUNTIME_DIR/hgerrit.sock`（支持 `$HGERRIT_SOCKET` 覆盖）提供流式 JSON 帧 RPC，使用 `git rev-parse --git-common-dir`（经 `EvalSymlinks` 归一化）作为仓库唯一主键，确保主仓库、子目录与只读 Worktree 命中同一 `RepoEngine`。
3. **单写者串行与闲置回收**：每个 `RepoEngine` 通过 `writeMu` 串行执行写入 Action 与覆写操作，读操作与 `wait_for_triage` 并发执行；当无 `RUNNING` 子进程且无活跃订阅超过 `idleTimeout`（默认 10 分钟）时自动关闭句柄并回收；已访问仓库路径持久化在 `~/.config/hgerrit/repos.json`（启动时自动清理已删除目录）。
4. **并行分派策略（Wave 2）**：完成 `internal/daemon`（Wave 1）并固定跨包接口签名后，使用 `define_subagent` + `invoke_subagent` 并行推进 MCP 代理（`internal/mcp`）、CLI 双模式（`internal/cli`、`cmd/hgerrit`）与 Web Daemon API（`internal/web`）三个互斥文件集合。

### V1.2 任务清单

#### Wave 0: 规划与架构基线
- [x] Task 5.0: 更新 `tasks/plan.md`、`tasks/todo.md` 与 `docs/architecture.md`（V1.2 Daemon 与多仓库架构）

#### Wave 1: Daemon 核心池与 UDS IPC（串行）
- [ ] Task 5.1: 扩展 `runner.Broker` 并实现 `internal/daemon` 路径路由、`repos.json`、全局 `Hub` 与 `RepoEngine` 懒加载池，同步 `docs/architecture.md`
- [ ] Task 5.2: 实现 `internal/daemon` UDS RPC 服务端与流式 Thin Client（`uds.go`、`client.go`），同步 `docs/architecture.md`（Checkpoint 5A）

#### Wave 2: 消费者通道并行改造（Subagent Fan-Out）
- [ ] Task 5.3 (Subagent A): 实现 `internal/mcp/proxy.go` UDS 代理模式与进度转发，同步 `docs/cli-and-mcp.md`
- [ ] Task 5.4 (Subagent B): 实现 `hgerrit daemon`、`mcp serve` 与 CLI 默认 UDS / `--standalone` 双模式，同步 `docs/cli-and-mcp.md`
- [ ] Task 5.5 (Subagent C): 实现 `internal/web` 常驻 Daemon 多仓库接口、全局 `/api/events` SSE 与 `ui.token`/`HttpOnly` Cookie 鉴权，同步 `docs/web-ui.md`
- [ ] Checkpoint 5B: Wave 2 汇总验证 `go test -race ./... && go vet ./...`

#### Wave 3: 多仓库 Gerrit Web UI 与端到端验收（串行）
- [ ] Task 5.6: 升级离线单文件 `index.html`（Changes 聚合首页、Search Filter、快捷筛选芯片、全局 SSE 告警），同步 `docs/web-ui.md`
- [ ] Task 5.7: 升级 `internal/parity`（基于 UDS Daemon 对拍）、新增 `internal/e2e_test.go` V1.2 多仓库端到端测试并更新 `README.md`（Checkpoint 5C）

### V1.2 风险与缓解

| Risk | Impact | Mitigation |
| --- | --- | --- |
| 测试中 `t.TempDir()` 生成的 UDS 路径超过 108 字节限制 | Med | UDS 测试可使用 `/tmp/hg-<id>.sock` 短路径 |
| 并行 Subagent 之间跨包接口签名不一致 | High | Wave 2 启动前锁定 `web.NewDaemonServer` 与 `daemon.StatusInfo` 签名 |
| 异步回收关闭 SQLite 时仍有正在排队的写入 | High | `EvictIdle` 检查 `activeOps == 0` 且在 Pool 锁保护下摘除后等待关闭 |
