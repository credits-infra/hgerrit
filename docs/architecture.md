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

## V1 边界与已知局限

1. **单仓库本地生命周期**：审校历史、日志与自定义 Git Refs 全部绑定在本地 `.git/hgerrit/` 目录内，V1 不提供跨机器同步或远端 Gerrit 服务端协议兼容。
2. **宿主机依赖前提**：运行机器需要安装 `git >= 2.20`；若配置了 `driver: "exec"` 外部审校器，对应的 CLI 工具需已在 `PATH` 中就绪。
3. **视图范围限制**：Web 界面聚焦于 Patchset 差异审校、实时日志折叠与 `Human-Override` 仲裁，不包含全仓库文件树浏览或全局代码搜索。
