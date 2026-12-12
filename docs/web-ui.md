# 本地 Web 界面与鉴权规范

当 Change 进入 `NEEDS_HUMAN` 或开发者执行 `hgerrit ui` 时，服务会在 `127.0.0.1` 临时监听本地端口，提供代码差异审校、执行日志观测与人工仲裁入口。

## 运行模式

- **按需仲裁模式（默认）**：执行 `hgerrit ui --change <id>` 后生成带随机 Token 的访问地址并打开浏览器；人工提交 `Human-Override` 并唤醒状态机后，Web 服务自动退出。
- **实时围观模式（`--watch`）**：通过 SSE 通道持续推送模型投票、行级讨论、子进程日志与 Patchset 更新；提交覆写后服务保持运行，方便持续观察后续轮次。

## 32 字节随机 Token 鉴权

每次启动 Web 服务时，服务端在内存中调用 `crypto/rand` 生成 32 字节随机 Hex Token，仅拼接在终端输出及自动打开的浏览器 URL（`?change=<id>&token=<token>`）中。

- 所有写接口（`POST /api/changes/{id}/override` 与 `POST /api/changes/{id}/reviewer-skip`）使用常量时间比对校验 `X-HGerrit-Token` 请求头或 `token` 查询参数，缺失或错误一律返回 `401`。
- 读接口（Change 明细、Diff、日志读取与 SSE 订阅）仅暴露本地仓库状态，绑定回环地址 `127.0.0.1`。

## HTTP 与 SSE 接口清单

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/` 与 `/assets/*` | `GET` | 返回内嵌单文件页面与离线静态资源 |
| `/api/changes/{id}` | `GET` | 获取 Change 状态、投票矩阵、Thread 与任务运行记录 |
| `/api/changes/{id}/diff` | `GET` | 按 `from` / `to` 参数返回过滤后的 Unified Diff 与文件统计 |
| `/api/changes/{id}/logs/{ps}/{actor}` | `GET` | 读取指定 Patchset 与 Actor 的纯文本执行日志 |
| `/api/changes/{id}/events` | `GET` | 建立 SSE 长连接，接收实时状态与 100ms 批量日志事件 |
| `/api/changes/{id}/override` | `POST` | 校验 Token 后执行 `Human-Override`（`+1` / `-1`） |
| `/api/changes/{id}/reviewer-skip` | `POST` | 校验 Token 后跳过指定审校节点 |

## 界面视图与状态折叠

前端单文件页面与离线 `diff2html` 资源通过 `//go:embed` 打入二进制，无外部 CDN 请求：

- **顶部栏与投票矩阵**：支持任意 Patchset 切换（`Base` / `PS1` / `PS2`），展示 `Verified`、`Code-Review` 与 `Human-Override` 分数矩阵及卡死节点跳过按钮。
- **执行日志折叠**：`RUNNING` 状态默认展开实时 SSE 日志流；`DONE` 状态自动折叠为紧凑卡片并在右侧保留 `Raw Log` 原生 `<details>` 开关（`verified` 折叠为单行摘要）；`FAILED` 状态保持红框展开并自动聚焦末尾 30 行。
- **行级讨论与人工仲裁栏**：`Unresolved`（`OPEN`、`DISPUTED`）默认展开，`Resolved`（`RESOLVED`、`WONTFIX`）默认收起；底部仲裁栏校验必填 `description` 并通过原生 `<dialog>` 二次确认后提交。

## 边界与限制

- Web 服务仅监听本地回环地址 `127.0.0.1`，不向局域网或公网暴露访问端口。
- 当环境变量 `HGERRIT_NO_BROWSER=1` 生效时，命令仅打印带 Token 的本地地址，不触发宿主机浏览器拉起动作。
