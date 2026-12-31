# `hgerrit`（Headless Gerrit）

[English](README.md) | 简体中文

`hgerrit` 是一个直接在本地 Git 仓库 `.git/hgerrit/` 目录内运行的代码评审引擎。它以单一二进制文件交付，由用户级常驻 Daemon 统一负责本地多个仓库的任务调度、Streamable HTTP MCP 接口以及多仓库聚合 Web 界面。日常使用时，CLI 命令会自动连接并按需启动后台 Daemon；如果 Reviewers 在给定轮次内无法达成一致，或者出现多个 `-2` 否决意见，你可以打开本地 Web 界面查看代码差异并做出最终决定。

## 构建与测试

在项目根目录执行以下命令编译二进制文件并运行竞态检测测试：

```bash
go build -o hgerrit ./cmd/hgerrit
go test -race ./...
```

## 快速上手

1. 启动用户级常驻 Daemon（直接运行任意 CLI 命令时也会自动启动；传入 `--foreground` 可在前台持续输出日志）：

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
      - "Review change {{.ChangeID}} patchset {{.Patchset}}. Pass cwd='{{.Worktree}}' to hgerrit MCP tools."
  - actor: "neon"
    driver: "subagent"
```

3. 使用 CLI 创建 Change 并上传 Patchset（通过 Unix Domain Socket 由 Daemon 执行）：

```bash
hgerrit --role orchestrator create-change --title "Add feature X" --json
hgerrit --role executor upload-patchset --change-id chg-xxxx --json
```

4. 把 Daemon 内置的 Streamable HTTP MCP 接入 Agent（在 URL 路径中指定身份 `/mcp/{role}/{actor}`，调用工具时传入 `cwd` 即可定位仓库）：

```bash
pi mcp add hgerrit --url http://127.0.0.1:18080/mcp/reviewer/pi --exposure direct
```

5. 查看子进程执行日志或打开本地 Web 界面：

```bash
hgerrit logs chg-xxxx verified
hgerrit ui
```

## 截图

![首页视图（浅色主题）](./docs/assets/screenshot_1.png)

![首页视图（深色主题）](./docs/assets/screenshot_dark.png)

![详情页标题区与投票矩阵](./docs/assets/screenshot_detail.png)

![执行日志与结构化 Markdown 评审线程](./docs/assets/screenshot_threads.png)

## 文档目录

- [系统架构设计](docs/zh-CN/architecture.md)
- [配置说明与子进程日志](docs/zh-CN/configuration.md)
- [CLI 与 MCP 使用规范](docs/zh-CN/cli-and-mcp.md)
- [本地 Web 界面与鉴权规范](docs/zh-CN/web-ui.md)
- [Agent Skill 使用指南](skills/hgerrit/SKILL.zh-CN.md)

## 边界与限制

- 全部评审状态、日志与自定义引用都保存在本地仓库 `.git/hgerrit/` 目录内，不提供跨机器同步或远端 Gerrit 服务端协议适配。
- Daemon 提供的 HTTP 服务仅允许绑定本地回环地址（`127.0.0.1`、`::1` 或 `localhost`）。其中 UDS Socket（`0600`）保护本地 CLI 通道，`ui.token`（`0600`）保护 Web 界面中的写入操作（`override` 与 `reviewer-skip`）；`/api/*` 只读接口不校验 `ui.token`，并通过检验回环 `Host`（仅接受 `127.0.0.1`、`localhost` 或 `[::1]`）以及 `Origin` 与当前访问地址同源（协议与主机端口一致）来拦截跨站与 DNS 重绑定读取；`/mcp/{role}/{actor}` 同样不校验 `ui.token`，但严格拒绝携带 `Origin`、非回环 `Host` 以及非 `application/json` 媒体类型的 `POST` 请求。因此本工具仅适合在单人可信开发机上运行，不提供多本地 UNIX 用户之间的隔离。
- 宿主机需要预先安装 `git >= 2.20`。
