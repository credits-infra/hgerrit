# 本地 Web 界面与鉴权规范

[English](../web-ui.md) | 简体中文

`hgerrit` Daemon 内置仅在本地回环地址访问的多仓库 Web 界面，用于汇总查看多个本地仓库的 Change 列表、按需加载代码差异、查看外部子进程执行日志，以及在需要时由人类执行 `Human-Override` 或跳过无响应的 Reviewer。

## 运行与地址限制

- **多仓库聚合与常驻运行**：执行 `hgerrit daemon`（或任意 CLI 命令触发自动启动）后，Web 服务默认在 `127.0.0.1:18080` 启动，并在首页展示所有已访问仓库的 Change 列表，通过全局 `/api/events` SSE 连接推送跨仓库动态。提交 `Human-Override` 后，服务继续保持运行。
- **强制回环地址监听**：`NewDaemonServer` 会校验 `--listen` 参数，仅允许绑定 `127.0.0.1`、`::1` 或 `localhost`，拒绝绑定 `0.0.0.0`、局域网 IP 或外部域名，避免把本地代码差异和执行日志暴露到局域网或公网。

## 访问鉴权机制

1. **随机 Token 与 `ui.token` 原子写入**：每次启动服务时，服务端会在内存中使用 `crypto/rand` 生成一个 32 字节（64 位十六进制字符）的随机 Token。只有当 HTTP 监听端口成功绑定后，服务端才会把 Token 以原子替换方式写入 `0600` 权限的 `ui.token` 文件（所在配置目录权限为 `0700`，默认路径为 `~/.config/hgerrit/ui.token`），防止重复启动失败的进程覆盖运行中服务的密钥。
2. **`HttpOnly` Cookie 换取与跳转**：当浏览器带着有效的 `?token=` 参数访问 `GET /` 时，服务端使用常量时间比对验证 Token，随后下发名为 `hgerrit_session` 的 Cookie（设置 `HttpOnly: true`、`Path: /`、`SameSite: Lax`），同时移除 URL 中的 `token` 参数并返回 `302` 重定向，避免密钥残留在浏览器历史记录中。
3. **写操作校验**：所有变更状态的操作（`override` 与 `reviewer-skip`）都会通过 `subtle.ConstantTimeCompare` 依次校验 `hgerrit_session` Cookie、`X-HGerrit-Token` 请求头与 `token` 查询参数。校验未通过时，接口统一返回 HTTP `401`。

## HTTP 与 SSE 接口清单

### 页面、静态资源与 MCP

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/` | `GET` | 返回内嵌的 Web UI 页面壳；携带有效 `?token=` 时下发 `hgerrit_session` Cookie 并返回 `302` 重定向 |
| `/assets/*` | `GET` | 返回内嵌在二进制内的离线静态资源（`app.css`、`js/` 目录下的 ES 模块，以及 `diff2html` 样式表与脚本） |
| `/mcp/{role}/{actor}` | `POST`、`DELETE` | Streamable HTTP MCP 服务端点，供 Agent 按角色与工作目录访问（详见 [CLI 与 MCP 使用规范](cli-and-mcp.md)） |

### 多仓库数据与操作接口

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/api/changes` | `GET` | 返回所有已知仓库的 Change 汇总列表（将 `NEEDS_HUMAN` 置顶排序，其余按更新时间倒序排列） |
| `/api/events` | `GET` | 建立全局 SSE 长连接，使用包含 `repo_id`、`repo_name` 与 `event` 的 `GlobalEvent` 推送跨仓库动态 |
| `/api/repos/{repo_id}/changes/{id}` | `GET` | 返回指定仓库的 Change 详情、仓库标识、实时监听状态以及 `can_write`（当前请求是否持有有效会话 Token） |
| `/api/repos/{repo_id}/changes/{id}/diff` | `GET` | 支持 `from` 与 `to` 参数；传 `stats_only=1` 时只返回文件列表与行数统计，传 `file=<path>` 时按需返回单个文件的 Diff |
| `/api/repos/{repo_id}/changes/{id}/logs/{ps}/{actor}` | `GET` | 返回指定 Patchset 与 Actor 的执行日志（`log` 为最多最后 256 KiB 的净化 UTF-8 尾部区间 `[log_offset, size)`，`log_offset` 为起始字节偏移，`size` 为完整净化 UTF-8 字节长度并与 SSE `LogChunk` 偏移一致，`truncated` 标示是否已裁剪早期输出，另含 `exists`）及结构化解析结果（`format`、`current_activity`、`step_count`、`steps`）。实时 SSE `LogChunk` 每个 100 ms 窗口最多推送 1 条且仅保留末尾 256 KiB，客户端检测到偏移间隙（`offset > 已收字节`）时通过本接口补齐 |
| `/api/repos/{repo_id}/changes/{id}/override` | `POST` | 校验身份后执行 `Human-Override`（`+1` 或 `-1`） |
| `/api/repos/{repo_id}/changes/{id}/reviewer-skip` | `POST` | 校验身份后跳过指定 Reviewer 节点并重新计算投票状态 |

## 页面结构与交互行为

前端页面、ES 模块与 `diff2html` 资源通过 Go `//go:embed` 直接打包进 `hgerrit` 二进制文件中。为避免在受限或离线网络下阻塞首屏渲染，`Google Sans Flex` 与 `Noto Sans SC` 通过 JS 在页面 `load` 后异步注入 Google Fonts（测试通过集中白名单放行 `fonts.googleapis.com` 与 `fonts.gstatic.com`），并设置 `referrerPolicy="no-referrer"` 且保留系统字体回退（注意：联网环境下字体请求仍会向 Google 暴露客户端 IP）。界面采用 Material Design 3 Expressive 语义令牌，自动跟随 `prefers-color-scheme: dark` 切换浅/深色主题：

- **多仓库汇总首页（`#/`）**：以类似 Gerrit 的扁平表格展示 `Subject / ID`、`Repo`、`Status`、`PS`、`V`、`CR` 和 `Updated` 字段，并把等待人工处理的 `NEEDS_HUMAN` 条目置顶高亮；在窄屏设备下自动切换为带字段标签的垂直卡片布局。
- **搜索过滤与快捷筛选**：右上角搜索框在浏览器内存中支持 `status:`、`repo:`、`is:open`、`is:closed`、`actor:` 语法以及自由关键词模糊匹配；下方配有 `Needs Human`、`Active` 和 `All` 三个快捷筛选按钮。
- **跨仓库状态告警横幅**：浏览某个仓库详情时，界面仍然通过 `/api/events` 保持全局事件连接；如果其他仓库进入了 `NEEDS_HUMAN` 状态，页面顶部会弹出不打断当前阅读的提示横幅与快速跳转链接。
- **详情页应用栏、标题区与全宽排布**：顶部 `sticky` 应用栏仅保留导航、`From`/`To` Patchset 对比与 `Refresh` 操作，避免长标题撑高顶栏；正文顶部设有独立的 Change Header 展示元数据徽章与全宽标题，下方按全宽上下排布 `Votes Matrix`（`Verified`、`Code-Review`、`Human-Override`，长说明默认折叠为 3 行并提供 `Show more` 展开按钮，`Skip` 按钮仅在 `can_write` 为 `true` 时显示）与 `Execution & Logs`。
- **按需加载与响应式 Diff**：打开详情页或切换 Patchset 时，前端先请求 `stats_only=1` 仅加载文件变更列表与加减行数统计，避免超大 Diff 在页面初始化时阻塞渲染。你可以在文件列表中点击“View Diff”按需拉取并用 `diff2html` 渲染单个文件，或手动点击“Load All Diffs”查看全量差异；桌面端支持在 `Unified` 与 `Side-by-Side` 视图间切换，宽度不超过 `960 px` 的移动端与窄屏容器自动切换为 `Unified` 模式，并在各文件容器内保留横向滚动与长路径换行。
- **执行日志显示规则**：日志区默认只展示 `verified` 与 `driver: "exec"` 外部子进程，隐藏不产生进程日志的 `driver: "subagent"` 卡片（其投票状态仍保留在上方 Votes Matrix 中）。每张运行卡片默认折叠，仅展示一行 GitHub Actions 风格的实时摘要栏（运行中显示 `Current running: ...`，结束后显示 `Last activity: ...` 与步骤计数）；点击右上角 **Expand** 按钮后可展开流式更新且限高内部滚动的 `Steps` 折叠列表，或切换为 `Raw Log` 原始日志视图（`verified` 成功运行会折叠为单行摘要）。为控制浏览器内存，`Raw Log` 仅保留最后 256 KiB 内容（超过 320 KiB 时按 UTF-8 字符边界裁剪），丢弃早期输出时顶部显示截断提示。
- **行级讨论与按权限显示的人工操作栏**：未解决的 Thread（`OPEN`、`DISPUTED`）默认展开，已处理的 Thread（`RESOLVED`、`WONTFIX`）默认折叠；Thread 正文、回复与 Triage 理由使用纯 DOM 节点构建的安全轻量 Markdown 渲染（仅用 `createElement`/`textContent`，不使用 `innerHTML`），并将 `Fix:` 指令拆分为独立区块。底部 `Human-Override` 固定栏（需填写 `description` 并经原生 `<dialog>` 确认）与 `Skip` 按钮仅在持有有效会话（`can_write: true`，例如通过 `hgerrit ui` 打开）时显示；默认无 Token 只读访问时自动隐藏。

## 边界与限制

- Web 服务仅在本地回环网络接口提供访问，不支持作为多人共享的局域网或公网服务端直接部署。
- 页面写操作鉴权依靠宿主机本地文件权限（`ui.token` 的 `0600` 权限）保护 `override` 与 `reviewer-skip`；展示所需的 `/api/*` 只读接口不校验 `ui.token`，但会校验回环 `Host`（请仅通过 `127.0.0.1`、`localhost` 或 `[::1]` 访问，不支持自定义本地域名别名），且当请求携带 `Origin` 时要求其协议与主机端口与当前访问地址完全同源，以防御 DNS 重绑定与跨源读取；`/mcp/{role}/{actor}` 也不校验 `ui.token`，但会拒绝携带任意 `Origin`、非回环 `Host` 与非 `application/json` 媒体类型的 `POST` 请求。因此本工具不提供同一宿主机上多个 UNIX 用户之间的权限隔离，请在单人可信环境中使用。
- 当环境变量 `HGERRIT_NO_BROWSER=1` 生效时，`hgerrit ui` 只在终端输出带 Token 的访问地址，不会自动调用宿主机浏览器打开页面。
