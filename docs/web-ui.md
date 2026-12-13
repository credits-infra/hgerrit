# 本地 Web 界面与鉴权规范

`hgerrit` 提供仅在本地回环网络访问的 Web 界面，用于查看 Patchset 代码差异、实时追踪子进程执行日志，并在需要时由人类完成 `Human-Override` 决定或跳过无响应的 Reviewer。页面支持多仓库常驻聚合模式和单仓库临时模式。

## 运行模式

- **常驻 Daemon 多仓库模式（默认）**：执行 `hgerrit daemon` 后，服务默认在 `127.0.0.1:18080` 启动（可通过 `--listen` 指定其他本地回环地址）。该模式在首页展示所有已访问仓库的 Change 列表，并通过全局 SSE 连接实时推送跨仓库状态更新。在此模式下提交 `Human-Override` 后，Web 服务会继续保持运行。
- **独立单仓库仲裁模式（`--standalone`）**：在未启动或不使用常驻 Daemon 时，使用 `--standalone ui --change <id>` 会随机绑定一个本地回环端口并打开对应 Change 页面；当你提交 `Human-Override` 推进状态后，该临时服务会自动退出。
- **独立单仓库实时查看模式（`--standalone --watch`）**：通过单仓库 SSE 连接实时刷新投票、Thread 讨论、子进程输出日志与新 Patchset；提交 `Human-Override` 后服务保持运行，方便继续观察后续流程。

## 访问限制与鉴权机制

1. **强制回环地址监听**：Daemon 构造 Web 服务时，`NewDaemonServer` 会校验 `--listen` 参数，仅允许绑定 `127.0.0.1`、`::1` 或 `localhost`，拒绝绑定 `0.0.0.0`、局域网 IP 或外部域名，避免把本地代码差异和执行日志暴露到局域网或公网。
2. **随机 Token 与 `ui.token` 文件管理**：每次启动 Web 服务时，服务端会在内存中使用 `crypto/rand` 生成一个 32 字节（64 位十六进制字符）的随机 Token。在 Daemon 模式下，只有当 HTTP 监听端口成功绑定后，服务端才会把 Token 以原子替换方式写入 `0600` 权限的 `ui.token` 文件（所在配置目录权限为 `0700`，默认路径为 `~/.config/hgerrit/ui.token`）。这样做可以防止重复启动失败的 Daemon 覆盖运行中服务的密钥。
3. **`HttpOnly` Cookie 换取与跳转**：当浏览器带着有效的 `?token=` 参数访问 `GET /` 时，服务端使用常量时间比对验证 Token，随后下发名为 `hgerrit_session` 的 Cookie（设置 `HttpOnly: true`、`Path: /`、`SameSite: Lax`），同时移除 URL 中的 `token` 参数并返回 `302` 重定向，避免密钥残留在浏览器历史记录中。
4. **写操作校验**：所有变更状态的操作（`override` 与 `reviewer-skip`）都会通过 `subtle.ConstantTimeCompare` 依次校验 `hgerrit_session` Cookie、`X-HGerrit-Token` 请求头与 `token` 查询参数。校验未通过时，接口统一返回 HTTP `401`。

## HTTP 与 SSE 接口清单

### 页面与静态资源

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/` | `GET` | 返回内嵌的单文件 Web 页面；携带有效 `?token=` 时下发 `hgerrit_session` Cookie 并返回 `302` 重定向 |
| `/assets/*` | `GET` | 返回内嵌在二进制内的离线静态资源（`diff2html` 样式表与脚本） |

### 常驻 Daemon 多仓库接口

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/api/changes` | `GET` | 返回所有已知仓库的 Change 汇总列表（将 `NEEDS_HUMAN` 置顶排序，其余按更新时间倒序排列） |
| `/api/events` | `GET` | 建立全局 SSE 长连接，使用包含 `repo_id`、`repo_name` 与 `event` 的 `GlobalEvent` 推送跨仓库动态 |
| `/api/repos/{repo_id}/changes/{id}` | `GET` | 返回指定仓库的 Change 详情、仓库标识与实时监听状态 |
| `/api/repos/{repo_id}/changes/{id}/diff` | `GET` | 按 `from` 与 `to` 参数返回经过 `diff_exclude` 过滤的 Unified Diff 与文件统计信息 |
| `/api/repos/{repo_id}/changes/{id}/logs/{ps}/{actor}` | `GET` | 读取指定 Patchset 与 Actor 的纯文本执行日志 |
| `/api/repos/{repo_id}/changes/{id}/override` | `POST` | 校验身份后执行 `Human-Override`（`+1` 或 `-1`），服务保持运行 |
| `/api/repos/{repo_id}/changes/{id}/reviewer-skip` | `POST` | 校验身份后跳过指定 Reviewer 节点并重新计算投票状态 |

### 独立单仓库接口（`--standalone`）

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/api/changes/{id}` | `GET` | 获取当前仓库 Change 的状态、投票矩阵、Thread 列表与子进程执行记录 |
| `/api/changes/{id}/diff` | `GET` | 按 `from` 与 `to` 参数返回过滤后的 Unified Diff 与文件变更统计 |
| `/api/changes/{id}/logs/{ps}/{actor}` | `GET` | 读取指定 Patchset 与 Actor 的纯文本执行日志 |
| `/api/changes/{id}/events` | `GET` | 建立单仓库 SSE 长连接，推送状态更新与实时日志片段 |
| `/api/changes/{id}/override` | `POST` | 校验鉴权信息后执行 `Human-Override`（非 `--watch` 模式下提交后服务自动退出） |
| `/api/changes/{id}/reviewer-skip` | `POST` | 校验鉴权信息后跳过指定 Reviewer 节点 |

## 页面结构与交互行为

前端页面与离线 `diff2html` 资源通过 Go `//go:embed` 直接打包进 `hgerrit` 二进制文件中，运行时完全离线工作，不加载外部 CDN：

- **多仓库汇总首页（Daemon 模式 `#/`）**：以类似 Gerrit 的扁平表格展示 `Subject / ID`、`Repo`、`Status`、`PS`、`V`、`CR` 和 `Updated` 字段，并把等待人工处理的 `NEEDS_HUMAN` 条目置顶高亮；在窄屏设备下自动切换为带字段标签的垂直卡片布局。
- **搜索过滤与快捷筛选**：右上角搜索框在浏览器内存中支持 `status:`、`repo:`、`is:open`、`is:closed`、`actor:` 语法以及自由关键词模糊匹配；下方配有 `Needs Human`、`Active` 和 `All` 三个快捷筛选按钮。
- **跨仓库状态告警横幅**：浏览某个仓库详情时，界面仍然通过 `/api/events` 保持全局事件连接；如果其他仓库进入了 `NEEDS_HUMAN` 状态，页面顶部会弹出不打断当前阅读的提示横幅与快速跳转链接。
- **详情页 Patchset 切换与投票矩阵**：支持在 `Base` 与任意 `PS<N>` 之间切换对比 Diff；顶部展示 `Verified`、`Code-Review` 与 `Human-Override` 三类投票结果，并提供跳过卡住 Reviewer 的操作按钮；Daemon 模式下显示返回多仓库首页入口。
- **执行日志折叠规则**：处于 `RUNNING` 状态的子进程会默认展开实时 SSE 日志输出；`DONE` 状态的日志卡片会自动收起，仅保留右侧原生 `<details>` 开关查看原始输出（`verified` 还会额外折叠为单行摘要）；`FAILED` 状态则保持红框展开并自动聚焦到末尾 30 行。
- **行级讨论与人工确认栏**：未解决的 Thread（`OPEN`、`DISPUTED`）默认展开，已处理的 Thread（`RESOLVED`、`WONTFIX`）默认折叠；页面底部的人工操作栏要求填写 `description` 说明，并通过浏览器原生 `<dialog>` 弹窗二次确认后携带 Cookie 提交。

## 边界与限制

- Web 服务仅在本地回环网络接口提供访问，不支持作为多人共享的局域网或公网服务端直接部署。
- 页面鉴权依靠宿主机本地文件权限（`ui.token` 的 `0600` 权限）实现单用户隔离，不提供多账号登录体系。
- 当环境变量 `HGERRIT_NO_BROWSER=1` 生效时，`hgerrit ui` 只在终端输出带 Token 的访问地址，不会自动调用宿主机浏览器打开页面。
