# `hgerrit`（Headless Gerrit）

`hgerrit` 是一个直接在本地 Git 仓库 `.git/hgerrit/` 目录内运行的代码评审引擎。它以单一二进制文件提供两种运行模式：默认的用户级常驻 Daemon 模式统一管理本地多个仓库的评审任务、请求转发与聚合界面，也可以通过 `--standalone` 参数直接操作单个本地仓库。自动化评审会在后台完成；如果 Reviewers 在给定轮次内无法达成一致，或者出现多个 `-2` 否决意见，你可以打开本地 Web 界面查看代码差异并做出最终决定。

## 构建与测试

在项目根目录执行以下命令编译二进制文件并运行竞态检测测试：

```bash
go build -o hgerrit ./cmd/hgerrit
go test -race ./...
```

## 快速上手

1. 启动用户级常驻 Daemon（默认在后台运行并监听 `127.0.0.1:18080`，传入 `--foreground` 可在前台持续输出日志）：

```bash
hgerrit daemon
hgerrit daemon status
```

2. 在仓库根目录创建 `.hgerrit.yaml`（如果只希望当前仓库生效且不提交到 Git，可以把配置放在 `.git/hgerrit/config.yaml`）：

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

3. 使用 CLI 创建 Change 并上传 Patchset（默认通过 Unix Domain Socket 将请求转发给 Daemon 处理）：

```bash
hgerrit --role orchestrator create-change --title "Add feature X" --json
hgerrit --role executor upload-patchset --change-id chg-xxxx --json
```

4. 启动 MCP STDIO 服务供 Agent 接入（身份权限由命令行参数绑定，支持把 `--role`、`--actor`、`--repo`、`--socket` 等参数放在 `mcp serve` 之后）：

```bash
hgerrit mcp serve --role reviewer --actor qwen4-max
```

5. 查看子进程执行日志或打开本地 Web 界面：

```bash
hgerrit logs chg-xxxx verified
hgerrit ui
```

如果你尚未启动 Daemon，只需要在离线状态下临时操作单个仓库，可以加上 `--standalone` 参数：

```bash
hgerrit --standalone list-changes --json
hgerrit --standalone ui --change chg-xxxx --watch
```

## 文档目录

- [系统架构设计](docs/architecture.md)
- [配置说明与子进程日志](docs/configuration.md)
- [CLI 与 MCP 使用规范](docs/cli-and-mcp.md)
- [本地 Web 界面与鉴权规范](docs/web-ui.md)

## 边界与限制

- 全部评审状态、日志与自定义引用都保存在本地仓库 `.git/hgerrit/` 目录内，不提供跨机器同步或远端 Gerrit 服务端协议适配。
- Daemon 提供的 Web 服务仅允许绑定本地回环地址（`127.0.0.1`、`::1` 或 `localhost`），UDS Socket 与 `ui.token` 依靠当前操作系统用户的文件权限（`0600`）隔离访问。
- 宿主机需要预先安装 `git >= 2.20`。
