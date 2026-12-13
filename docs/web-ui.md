# 本地 Web 界面与鉴权规范

Web 服务在本地回环地址 `127.0.0.1` 提供代码差异审校、执行日志观测与人工仲裁入口，覆盖 V1.2 常驻 Daemon 多仓库模式与独立单仓库模式。

## 运行模式

- **常驻 Daemon 多仓库模式（V1.2 默认）**：`hgerrit daemon` 启动后在 `127.0.0.1:18080`（可通过 `DaemonOptions.ListenAddr` 配置）常驻监听，聚合本地多个仓库的 Change 列表并通过单一全局 SSE 通道推送跨仓事件。在 Daemon 模式下提交 `Human-Override` 后服务保持常驻运行（`auto_close: false`）。
- **独立按需仲裁模式（`--standalone`）**：执行独立命令后随机绑定本地端口生成访问地址；人工提交 `Human-Override` 并唤醒状态机后，Web 服务自动退出。
- **独立实时围观模式（`--standalone --watch`）**：通过单仓 SSE 通道持续推送模型投票、行级讨论、子进程日志与 Patchset 更新；提交覆写后服务保持运行。

## `ui.token` 与 `HttpOnly` Cookie 鉴权

每次启动 Web 服务时，服务端在内存中调用 `crypto/rand` 生成 32 字节（64 位十六进制字符）随机 Token：

- **Token 落盘（Daemon 模式）**：常驻服务创建 `0700` 权限的配置目录，并将 Token 以原子重命名方式写入 `0600` 权限的 `~/.config/hgerrit/ui.token`（可通过 `DaemonOptions.TokenPath` 指定路径），仅当前操作系统用户可读。
- **Cookie 换取与重定向**：当浏览器访问 `GET /` 且 `?token=` 查询参数与服务端 Token 常量时间比对一致时，服务端下发 `hgerrit_session` Cookie（`HttpOnly: true`、`Path: /`、`SameSite: Lax`），随后剥离查询参数中的 `token` 并返回 `302` 重定向至清理后的地址，避免密钥残留在浏览器历史记录中。
- **写接口校验**：所有写接口（`override` 与 `reviewer-skip`）使用 `subtle.ConstantTimeCompare` 依次检查 `hgerrit_session` Cookie、`X-HGerrit-Token` 请求头与 `token` 查询参数，命中任意一项即放行，缺失或错误一律返回 `401`。

## HTTP 与 SSE 接口清单

### 通用与前端静态资源

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/` | `GET` | 返回内嵌单文件页面；携带有效 `?token=` 时下发 `hgerrit_session` Cookie 并 `302` 重定向 |
| `/assets/*` | `GET` | 返回内嵌离线静态资源（`diff2html` 样式与脚本） |

### V1.2 常驻 Daemon 多仓库接口

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/api/changes` | `GET` | 聚合已知仓库 Change 列表（返回 `mode: "daemon"`，`NEEDS_HUMAN` 置顶，其余按 `updated_at` 降序） |
| `/api/events` | `GET` | 建立全局 SSE 长连接，以 `GlobalEvent`（含 `repo_id`、`repo_name`、`event`）推送跨仓实时事件 |
| `/api/repos/{repo_id}/changes/{id}` | `GET` | 返回指定仓库的 Change 明细、`repo_id`、`repo_name`、`watch: true` 与 `mode: "daemon"` |
| `/api/repos/{repo_id}/changes/{id}/diff` | `GET` | 按 `from` / `to` 参数返回过滤后的 Unified Diff 与文件统计 |
| `/api/repos/{repo_id}/changes/{id}/logs/{ps}/{actor}` | `GET` | 读取指定 Patchset 与 Actor 的纯文本执行日志 |
| `/api/repos/{repo_id}/changes/{id}/override` | `POST` | 校验鉴权后执行 `Human-Override`（`+1` / `-1`），保持 Daemon 常驻运行 |
| `/api/repos/{repo_id}/changes/{id}/reviewer-skip` | `POST` | 校验鉴权后跳过指定审校节点 |

### 独立单仓库接口（`--standalone`）

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/api/changes/{id}` | `GET` | 获取单仓 Change 状态、投票矩阵、Thread 与任务运行记录 |
| `/api/changes/{id}/diff` | `GET` | 按 `from` / `to` 参数返回过滤后的 Unified Diff 与文件统计 |
| `/api/changes/{id}/logs/{ps}/{actor}` | `GET` | 读取指定 Patchset 与 Actor 的纯文本执行日志 |
| `/api/changes/{id}/events` | `GET` | 建立单仓 SSE 长连接，接收实时状态与批量日志事件 |
| `/api/changes/{id}/override` | `POST` | 校验 Token 后执行 `Human-Override`（非 `--watch` 模式下提交后自动退出） |
| `/api/changes/{id}/reviewer-skip` | `POST` | 校验 Token 后跳过指定审校节点 |

## 界面视图与状态折叠

前端单文件页面与离线 `diff2html` 资源通过 `//go:embed` 打入二进制，无外部 CDN 请求：

- **Changes 聚合首页（Daemon 模式 `#/`）**：复刻 Gerrit 扁平表格（`Subject / ID`、`Repo`、`Status`、`PS`、`V`、`CR`、`Updated`），将 `NEEDS_HUMAN` 置顶高亮；窄屏容器下自动转为带字段标签的卡片堆叠布局。
- **右上角 Search Filter 与快捷芯片**：前端内存支持 `status:`、`repo:`、`is:open`、`is:closed`、`actor:` 与自由关键词模糊匹配；搜索框下方提供 `Needs Human`、`Active`、`All` 三个快捷筛选按钮。
- **全局跨仓 SSE 告警**：前端建立单条 `/api/events` 连接，当其他仓库进入 `NEEDS_HUMAN` 时顶部展示非阻断告警横幅与一键跳转入口。
- **顶部栏与投票矩阵**：详情页支持任意 Patchset 切换（`Base` / `PS1` / `PS2`），展示 `Verified`、`Code-Review` 与 `Human-Override` 分数矩阵及卡死节点跳过按钮；Daemon 模式下保留返回首页按钮。
- **执行日志折叠**：`RUNNING` 状态默认展开实时 SSE 日志流；`DONE` 状态自动折叠为紧凑卡片并在右侧保留 `Raw Log` 原生 `<details>` 开关（`verified` 折叠为单行摘要）；`FAILED` 状态保持红框展开并自动聚焦末尾 30 行。
- **行级讨论与人工仲裁栏**：`Unresolved`（`OPEN`、`DISPUTED`）默认展开，`Resolved`（`RESOLVED`、`WONTFIX`）默认收起；底部仲裁栏校验必填 `description` 并通过原生 `<dialog>` 二次确认后携带 `credentials: 'same-origin'` Cookie 提交。

## 边界与限制

- Web 服务仅监听本地回环地址 `127.0.0.1`，不向局域网或公网暴露访问端口。
- `ui.token` 依赖操作系统文件权限（`0600`）实现单机单用户隔离，不提供多用户登录体系。
- 当环境变量 `HGERRIT_NO_BROWSER=1` 生效时，命令仅打印本地访问地址，不触发宿主机浏览器拉起动作。
