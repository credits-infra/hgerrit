# `hgerrit`（Headless Gerrit）

`hgerrit` 是运行在本地 Git 仓库 `.git/hgerrit/` 目录下的无头代码审校引擎，把 Patchset 快照、Interdiff、本地校验门禁（`Verified`）与异构模型交叉审校（`Code-Review`）收敛在本地完成，并在陷入僵局时通过交互式终端或本地 Web 界面交由开发者做终极仲裁（`Human-Override`）。

## 构建与测试

```bash
go build -o hgerrit ./cmd/hgerrit
go test -race ./...
```

## 快速上手

1. 在仓库根目录创建 `.hgerrit.yaml`（或在 `.git/hgerrit/config.yaml` 放置仓库私有配置）：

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

2. 以 `orchestrator` 或 `human` 创建 Change 并上传快照：

```bash
hgerrit --role orchestrator create-change --title "Add feature X" --json
hgerrit --role executor upload-patchset --change-id chg-xxxx --json
```

3. 启动 MCP STDIO 服务供 Agent 接入（身份由启动参数锁定）：

```bash
hgerrit mcp --role reviewer --actor qwen4-max
```

4. 查看日志或拉起本地仲裁界面：

```bash
hgerrit logs chg-xxxx verified
hgerrit ui --change chg-xxxx --watch
```

## 文档目录

- [系统架构设计](docs/architecture.md)
- [配置说明与子进程日志](docs/configuration.md)
- [CLI 与 MCP 双通道规范](docs/cli-and-mcp.md)
- [本地 Web 界面与鉴权规范](docs/web-ui.md)

## 边界与限制

- 所有审校状态、日志与自定义引用均绑定在当前仓库本地 `.git/hgerrit/` 目录，不包含跨机器同步或远端 Gerrit 协议适配。
- 运行环境需要宿主机安装 `git >= 2.20`。
