# `hgerrit`（Headless Gerrit）

`hgerrit` 是运行在本地 Git 仓库 `.git/hgerrit/` 目录下的无头代码审校引擎，在 V1.2 采用“单二进制、双模式”形态交付：保留各仓库独立的 `.git/hgerrit/state.db` 与 Git Refs 隔离，并通过用户级常驻 Daemon 统一接管调度、UDS 请求路由、内存事件广播与多仓库聚合界面。

## 构建与测试

```bash
go build -o hgerrit ./cmd/hgerrit
go test -race ./...
```

## 快速上手（V1.2 Daemon 模式）

1. 启动用户级常驻 Daemon（默认后台托管并监听 `127.0.0.1:18080`，传入 `--foreground` 可在前台输出日志）：

```bash
hgerrit daemon
hgerrit daemon status
```

2. 在仓库根目录创建 `.hgerrit.yaml`（或在 `.git/hgerrit/config.yaml` 放置仓库私有配置）：

```yaml
quorum: 2
max_rounds: 3
diff_exclude:
  - "go.sum"
  - "*.pb.go"
verified:
  - "go test ./..."
reviewers:
  - actor: "qwen4-max"
    driver: "subagent"
```

3. 以 CLI 薄客户端发起审校与上传快照（自动经由 UDS 转发至 Daemon）：

```bash
hgerrit --role orchestrator create-change --title "Add feature X" --json
hgerrit --role executor upload-patchset --change-id chg-xxxx --json
```

4. 启动 MCP STDIO 代理供 Agent 接入（身份由启动参数锁定）：

```bash
hgerrit mcp serve --role reviewer --actor qwen4-max
```

5. 查看日志或打开多仓库 Gerrit 聚合界面：

```bash
hgerrit logs chg-xxxx verified
hgerrit ui
```

若处于无 Daemon 的离线单次场景，可追加 `--standalone` 参数直接操作当前仓库：

```bash
hgerrit --standalone list-changes --json
hgerrit --standalone ui --change chg-xxxx --watch
```

## 文档目录

- [系统架构设计](docs/architecture.md)
- [配置说明与子进程日志](docs/configuration.md)
- [CLI 与 MCP 双通道规范](docs/cli-and-mcp.md)
- [本地 Web 界面与鉴权规范](docs/web-ui.md)

## 边界与限制

- 所有审校状态、日志与自定义引用均绑定在当前仓库本地 `.git/hgerrit/` 目录，不包含跨机器同步或远端 Gerrit 协议适配。
- 常驻 Web 服务仅监听本地回环地址 `127.0.0.1`，UDS Socket 与 `ui.token` 依赖操作系统当前用户文件权限（`0600`）隔离。
- 运行环境需要宿主机安装 `git >= 2.20`。
