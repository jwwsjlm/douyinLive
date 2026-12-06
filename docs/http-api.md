# DouyinLive HTTP API

DouyinLive 在 WebSocket 端口上提供直播间只读查询和多账号抖音 CLI 网关。查询未连接的直播间时，服务会执行一次 HTTP 状态探测。

单房间和批量状态探测优先通过带本地 `a_bogus` 签名的 `web/enter` 接口查询，响应缺少可验证的状态或房间身份时仍回退直播页。匿名 `ttwid` 优先通过轻量注册接口获取，失败时回退首页。接口返回空响应不代表已确认未开播，也不代表房间不存在；返回字段与状态码保持一致。

状态、房间详情、主播资料和批量状态共享同一房间最近 5 秒内的已确认探测结果。`checked_at` 返回探测完成时的 UTC 时间。上游探测失败或无法确认直播状态时，下次请求会重新探测。

## 认证

默认不强制认证，适合本机兼容调用。配置 `api.key` 或环境变量 `APP_API_KEY` 后，所有 `/api/v1/*` 请求必须携带：

```text
Authorization: Bearer <API_KEY>
```

API Key 不支持通过 URL 参数传递，也不会写入日志。

> **共享账号权限**　默认允许匿名调用。能访问端口的人可以获取二维码、登记账号、查询已授权账号及退出账号。配置 DouyinLive 的 Key 后，这些操作及图片下载均校验同一把 Key。

服务本身不实现按 IP、QPS 或客户端身份的访问限速。公网部署如需限速、黑白名单或连接数策略，请在 Nginx、Caddy、Traefik、网关或防火墙层配置，避免把部署策略固化在程序内。

## 接口

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/v1/health` | 服务和构建信息 |
| GET | `/api/v1/capabilities` | 能力和消息类型 |
| GET | `/api/v1/rooms` | 当前已建立/监控中的房间，不触发上游请求 |
| GET | `/api/v1/rooms/{live_id}` | 查询直播间状态、标题和房间标识 |
| GET | `/api/v1/rooms/{live_id}/status` | 只返回状态的快捷查询 |
| GET | `/api/v1/rooms/{live_id}/anchor` | 查询主播公开资料，不要求房间已建立 WebSocket |
| POST | `/api/v1/rooms/status:batch` | 批量查询多个直播间状态，最多 50 个 |
| GET | `/api/v1/rooms/resolve?url=...` | 解析 douyin.com 直播间 URL，不访问传入 URL |
| POST | `/api/v1/cli/run` | 抖音开放 CLI 统一入口，支持命令帮助、多账号登录、作品和收藏查询、检查与安装更新 |
| POST | `/api/v1/cli/logins` | 发起扫码，返回 PNG 和登录会话 |
| GET | `/api/v1/cli/logins/{login_id}/qr.png` | 获取这次扫码的 PNG 图片 |
| POST | `/api/v1/cli/logins/{login_id}/complete` | 检查一次手机确认结果 |
| GET | `/api/v1/cli/accounts?offset=0&limit=50` | 分页读取本地账号索引，按账号 ID 排序，limit 最大 100 |
| GET | `/api/v1/cli/accounts/{account_id}/status` | 实时读取指定账号的 CLI 授权状态 |
| DELETE | `/api/v1/cli/accounts/{account_id}` | 执行官方退出命令并清理指定账号 |

运维接口：

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/health` | 基础存活检查 |
| GET | `/metrics` | Prometheus 运行指标（配置 `api.key` 后同样需要 Bearer Token） |

状态值：`online`、`offline`、`account_no_room`、`unknown`、`not_found`。

批量接口的汇总字段包含 `online`、`offline`、`account_no_room`、`not_found` 和 `unknown` 五类计数。

`online`、`offline`、`account_no_room` 返回 HTTP 200；明确不存在返回 404；超时、风控页或无法验证返回 503；参数错误返回 400。

所有 JSON envelope 都包含 `request_id`；全部端点（包括 `/metrics` 和 `304`）都会写入响应头 `X-Request-ID`。错误响应不会包含 Cookie、`msToken`、`a_bogus`、WebSocket `signature` 或完整上游 URL。

认证失败返回 `401` 和 `WWW-Authenticate`；方法不支持时返回 `405` 并带 `Allow`。批量请求严格要求单个 JSON 对象，最多 50 个直播间标识，请求体上限为 1 MiB，超过时返回 `413 request_too_large`。

`GET /api/v1/rooms` 的活动房间条目始终包含 `client_count`、`upstream_ready` 和 `status_unknown`，即使对应值为 `0` 或 `false`；一次性查询接口不会返回这些仅属于活动连接的字段。同一 `live_id` 因不同 Cookie 建立多个内部上游会话时，此接口仍按逻辑直播间聚合为一个条目，并汇总客户端数量，不暴露 Cookie 或 Cookie 摘要。

/health 与 /api/v1/health 使用相同的 JSON envelope；前者不要求 API Key，适合 Docker healthcheck。成功的 GET JSON 查询响应带有弱 ETag（`W/"..."`）和 `Cache-Control: private, max-age=...`，可使用 `If-None-Match` 获取 `304 Not Modified`。弱 ETag 校验稳定业务数据，不把每次请求都会变化的 `request_id` 视为字节完全相同。批量 POST 始终使用 `Cache-Control: no-store`，不返回 ETag 或 304。错误响应统一使用 `Cache-Control: no-store`；上游超时/不可验证的 503 响应包含 `Retry-After: 5`。

/metrics 返回 Prometheus 文本格式（不是 JSON envelope）并使用 `Cache-Control: no-store`，其中 douyinlive_http_requests_total 统计 HTTP API 请求数，douyinlive_http_request_duration_seconds_sum 和 douyinlive_http_request_duration_seconds_count 用于统计 HTTP 请求耗时。

`/api/v1/rooms/resolve` 通过是否存在 `url` 查询参数区分 URL 解析与普通房间查询：携带 `url` 时解析 URL；不携带时，合法直播间标识 `resolve` 仍可按 `/api/v1/rooms/{live_id}` 查询。

配置 `api.key` 后，`/metrics` 也需要 `Authorization: Bearer <API_KEY>`；只有 `/health` 始终公开，便于 Docker healthcheck。

## 示例

```bash
curl http://127.0.0.1:1088/api/v1/health
curl http://127.0.0.1:1088/api/v1/rooms/516466932480
curl http://127.0.0.1:1088/api/v1/rooms/516466932480/status
curl http://127.0.0.1:1088/api/v1/rooms/516466932480/anchor
curl -X POST -H 'Content-Type: application/json' \
  -d '{"live_ids":["516466932480","123456"]}' \
  http://127.0.0.1:1088/api/v1/rooms/status:batch
curl 'http://127.0.0.1:1088/api/v1/rooms/resolve?url=https%3A%2F%2Flive.douyin.com%2F516466932480'
curl -H 'Authorization: Bearer YOUR_API_KEY' http://127.0.0.1:1088/api/v1/rooms
```

URL 解析默认只允许 `douyin.com` 及其子域名。`api.allowed_domains` 只能填写 `douyin.com` 或其子域名，不能扩展到其他主域名；该字段用于收紧允许的抖音 Host 范围。仅接受 http/https、无 userinfo、无 query/fragment、无显式端口的 URL；解析接口只检查 URL 结构和域名，不会请求用户提交的 URL，避免形成 SSRF。

完整房间查询会在上游可验证时返回 `anchor.user_unique_id`、`anchor.nickname` 和 `anchor.avatar_thumb`。主播资料子资源复用同一次性房间探测。

若房间状态已确认但主播资料暂时缺失，`/anchor` 返回 `503 anchor_unverified` 和 `Retry-After: 5`。缓存有效期内立即重试可能收到相同结果。按响应头提示等待 5 秒再试。

HTTP API 不提供发弹幕、点赞、礼物、配置修改或远程房间控制。批量接口中的 `live_ids` 必须唯一，重复标识返回 `400 duplicate_live_id`。

## 扫码与账号管理

以下 PowerShell 示例可用于 Windows 发行包或 Docker。开始登录后，请将二维码展示给本次操作的账号持有人。设置了 Key 时，图片下载也需使用下面的请求头。前端可将返回的 `qr_data_url` 直接赋给图片的 `src`。

```powershell
$base = 'http://127.0.0.1:1088'
$headers = @{}
if ($env:APP_API_KEY) { $headers.Authorization = "Bearer $env:APP_API_KEY" }
$login = (Invoke-RestMethod -Method Post -Uri "$base/api/v1/cli/logins" -Headers $headers -ContentType 'application/json' -Body '{}').data
if ($login.status -eq 'pending') {
    $png = Join-Path ([IO.Path]::GetTempPath()) ("douyin-" + $login.login_id + ".png")
    Invoke-WebRequest -Uri ($base + $login.qr_url) -Headers $headers -OutFile $png
    Invoke-Item -LiteralPath $png
    Read-Host '用抖音扫码并确认后按回车'
    try {
        do {
            Start-Sleep -Seconds $login.retry_after_seconds
            $login = (Invoke-RestMethod -Method Post -Headers $headers -Uri "$base/api/v1/cli/logins/$($login.login_id)/complete").data
        } while ($login.status -eq 'pending')
    } finally { Remove-Item -LiteralPath $png }
}
$account = $login.account_id
$body = @{command='video list'; account_id=$account} | ConvertTo-Json
Invoke-RestMethod -Method Post -Headers $headers -Uri "$base/api/v1/cli/run" -ContentType 'application/json' -Body $body
```

发码及确认接口在等待扫码时返回 `202`、`expires_at` 和 `retry_after_seconds`。成功返回 `200` 和 `account_id`，等于官方票据里的 `open_id`。成功后可在会话有效期内重复确认。失效二维码返回 `410`。账号列表中的 `status` 和 `checked_at` 来自最近一次授权或状态检查。每个账号单独扫码。为已有账号换授权时，发码请求传 `{"account_id":"<open_id>"}`，扫错会返回 `409 cli_identity_mismatch` 并保留原账号。退出时将账号 ID 作为单个 URL 路径段编码。

网关收到 CLI 的扫码成功结果后立即收回二维码，留出 5 分钟完成身份核验、登记或重试。每次扫码固定使用发码时的 CLI 版本。重启期间未完成的扫码需要重新发起。已登记账号和最近一次成功检查的 `checked_at` 会保存在账号库中。

若退出过程中断，账号列表会显示 `logout_pending`。重新发送该账号的 `DELETE` 即可继续清理。在清理完成前，查询该账号会返回 `409 cli_logout_pending`。

换绑后若旧文件被占用，接口返回 `503 cli_cleanup_pending`，列表显示 `cleanup_pending`。释放文件后，可重试本次扫码确认，或查询该账号状态以完成清理。若仅某个账号的目录丢失，列表显示 `storage_unavailable`。可恢复其目录、为该账号重新扫码，或删除该条登记。其他账号可继续调用。

若库中已有凭据目录却缺少 `accounts.json`，接口返回 `503 cli_store_recovery_required` 并保留现有文件。从同一份备份恢复索引后重试即可。

若 CLI 返回 `502 cli_device_unavailable`，请检查设备注册和上游网络。Linux amd64 容器需要有效的 `machine-id`，随包镜像在首次启动时将它写入数据卷。CLI 1.0.12 的 Linux arm64 设备 SDK 不支持扫码和续期。

## 抖音开放 CLI 查询

`POST /api/v1/cli/run` 接受单个 JSON 对象。`GET /api/v1/capabilities` 的 `data.cli.commands` 返回当前支持的命令。实际业务查询、`auth status` 和 `auth logout` 需要 `account_id`，业务预览可省略账号。帮助、版本和更新均可在扫码前调用。直播间查询与 WebSocket 使用直播 Cookie。[Docker 数据卷](docker.md#抖音开放-cli)

| `command` | 用途 | 请求字段 |
| --- | --- | --- |
| `version` | 查询当前生效的 CLI 版本，包括后台更新安装的版本 | 省略 |
| `help` | 返回官方帮助文本 `data.help` | 可选 `topic`，如 `auth` 或 `video list` |
| `auth login`、`auth login --force` | 发起扫码或强制新授权，返回二维码及会话 | 重新授权时可传预期的 `account_id` |
| `auth login --complete` | 检查扫码结果，等待中返回 202，成功返回 200 | 必填 `login_id` |
| `auth status`、`auth logout` | 查询授权状态或退出指定账号 | 必填 `account_id` |
| `video list` | 查询自己的作品 | 省略时使用 CLI 默认分页。自定义分页传 `Count` 和毫秒单位的 `MaxTime` |
| `user favorites` | 查询自己的收藏 | 省略时使用 CLI 默认分页。自定义分页传 `Count` 和微秒单位的 `MaxTime` |
| `video text`、`video parse` | 查询作品文本 | 传 `{"item_id":"作品ID"}` |
| `self update --check` | 向官方查询本机版本及可用新版 | 省略 |
| `self update` | 有新版时，校验官方压缩包和候选程序版本后安装 | 省略 |

`auth login --begin` 和 `auth login --no-wait` 都可发码。统一入口和独立扫码接口共享同一 `login_id`、账号库和二维码。账号持有人扫码后发送 `{"command":"auth login --complete","login_id":"<发码返回值>"}` 即可确认。

帮助可写成 `{"command":"help","topic":"auth login"}` 或 `{"command":"help auth login"}`。省略主题会返回根帮助。`--help` 和 `--version` 分别是 `help` 和 `version` 的别名。HTTP 接口接收下表中的业务选项。本机调试、PEM 路径、文件参数由终端管理。无 Key 的浏览器页面请从同源调用扫码、退出和安装操作，普通后端 HTTP 客户端可直接调用。

| 命令 | `options` 快捷参数 |
| --- | --- |
| `video list` | `count`、`min_time`、`max_time`、`extra`、`type`。1.0.12 的 CLI 会拒绝非空的 `type` 媒体过滤值 |
| `user favorites` | `count`、`min_time`、`max_time`、`extra` |
| `video text`、`video parse` | `video_id`，可用字符串精确保留 64 位作品 ID |

例如 `{"command":"video list","account_id":"<open_id>","options":{"count":1}}` 会按 CLI 默认时间范围查询一条作品。`options` 和原始业务对象 `data` 只能选一个。显式传 `data` 时遵循下面的原始字段约定。

第一页可以直接省略 `data`。如需限制为一条，作品列表传 `{"Count":1,"MaxTime":<当前 Unix 毫秒>}`，收藏列表传 `{"Count":1,"MaxTime":<当前 Unix 微秒>}`。显式传入 `data` 时必须同时提供这两个大小写精确的字段。可选的 `MinTime` 使用相同单位。

业务命令传 `"dry_run":true` 时只预览参数。省略该字段或传 `false` 会执行查询，传 `null` 或其他类型返回 HTTP 400。服务把 `data` 对象通过标准输入交给 CLI，保留原始字段名和整数精度。列表的 `Count` 范围是 1 到 30。登录使用独立的 CLI 授权，直播间 Cookie 只用于房间查询。自行编译服务时，将对应平台的 CLI 放到服务可执行文件旁。[官方 CLI 安装指南](https://lf-aihub.douyinpic.com/obj/developer/douyin-open-cli/douyin-open-cli-installation-guide.md)

```bash
curl -sS http://127.0.0.1:1088/api/v1/cli/run \
  -H 'Content-Type: application/json' \
  -d '{"command":"version"}'

# 已配置 Key 的服务
curl -sS http://127.0.0.1:1088/api/v1/cli/run \
  -H "Authorization: Bearer $APP_API_KEY" -H 'Content-Type: application/json' \
  -d '{"command":"video list","account_id":"<open_id>"}'
```

成功时，HTTP 响应的 `data` 是 CLI 的业务数据，例如版本查询返回 `{"ok":true,"data":{"version":"1.0.12"},"error":null,"request_id":"..."}`。更新命令返回 `current_version`、`latest_version`、`update_available` 和 `updated`。安装成功时 `current_version` 为已生效的新版本，`updated` 为 `true`。后台自动更新和显式安装会共享正在进行的安装任务。关闭后台任务后，显式检查和安装仍可用。

CLI 响应使用 `Cache-Control: no-store`。普通任务执行上限为 30 秒，版本检查及安装的整个流程最长 3 分钟。默认可同时运行 8 个 CLI 任务，同一账号串行。相同账号、授权批次、命令、参数和预览标志的在途查询共享一次执行。最多 32 个任务排队，等待上限为 2 秒，更新切换程序期间到达的查询也使用这个队列。

`/metrics` 提供 `douyinlive_cli_running`、排队和执行耗时的 `_sum` 和 `_count`、`douyinlive_cli_merged_total` 以及 `douyinlive_cli_busy_total`。这些指标按实例汇总。

| HTTP 状态 | 含义 |
| --- | --- |
| 400 / 413 | 命令、业务参数或 JSON 无效，或请求体超过 1 MiB |
| 401 | 服务已配置 API Key，请求的 Bearer Key 缺失或无效 |
| 403 | 无 Key 的浏览器跨站请求尝试修改账号状态或安装更新 |
| 404 | 账号未登记 |
| 409 | CLI 需要账号授权。随包的 1.0.12 在 Linux ARM64 上需改用 Linux amd64 环境完成扫码和续期 |
| 410 | 扫码会话已过期、已失效，或二维码已使用 |
| 502 | CLI 执行失败或输出无效 |
| 503 | CLI 无法启动、账号目录不可用，或队列拥塞。按 `Retry-After` 重试 |
| 504 | CLI 调用超时或请求被取消 |

### CLI 新命令发现

服务启动和自动或手动升级完成后，网关从本机 CLI 读取版本并递归读取公开帮助。即使关闭后台更新，命令发现仍会运行。手工替换程序后，下一次查询能力或新命令帮助会触发刷新。多个请求共用同一次扫描。

`GET /api/v1/capabilities` 返回以下字段。

| 字段 | 含义 |
| --- | --- |
| `data.cli.commands` | 网关允许通过 `POST /api/v1/cli/run` 执行的命令，包含扫码和更新等网关支持的快捷形式。 |
| `data.cli.discovery.status` | `ready` 表示已取得完整清单。`scanning` 表示仍在后台读取，可稍后再次查询。`unavailable` 表示程序缺失或帮助读取失败。 |
| `data.cli.discovery.version` | 生成这份清单的本机 CLI 版本，在 `ready` 时返回。 |
| `data.cli.discovery.commands` | 当前 CLI 帮助中列出的全部叶子命令，按名称排序。 |
| `data.cli.discovery.new_commands` | 在上面清单中发现、当前网关尚未映射为业务调用的命令。`ready` 时空数组表示没有待适配命令。 |

例如，若新版的 `new_commands` 出现 `comment reply`，可以发送下面的请求查看该版本的完整帮助。实际执行评论、投稿等业务仍取决于 `data.cli.commands` 和账号授权。

```json
{"command":"help","topic":"comment reply"}
```

扫描只调用 `--version` 和 `help`，使用独立临时目录。扫描失败时原有 HTTP 功能仍可用，一分钟后的下次查询会重试。

## WebSocket 路由与认证

WebSocket 路由默认是 `/ws/{live_id}`，可通过 `websocket.path` 自定义，例如 `/live-stream/{live_id}`。如果配置了 `api.key` 或 `APP_API_KEY`，WebSocket 握手必须携带 `Authorization: Bearer <API_KEY>`；不支持通过 URL 查询参数传递 API Key。原生浏览器 WebSocket 无法自定义该请求头，浏览器场景应通过反向代理或使用支持自定义握手头的客户端。

可通过 `websocket.allowed_origins` 配置浏览器 Origin 白名单。留空时保持兼容，允许所有 Origin；公网部署时建议配置明确的来源。白名单中存在非法 Origin 时服务会拒绝启动，不会静默降级为允许所有来源。

房间查询默认复用服务配置中的 Cookie：如果 `cookie.use_stored: true`（默认值）且 `cookie.rooms` 存在对应直播间 ID，优先使用该房间 Cookie；否则使用 `cookie.douyin` 全局 Cookie；两者都为空时才使用匿名会话并按程序逻辑自动获取基础 Cookie。设置 `cookie.use_stored: false` 后，HTTP 查询会忽略配置文件中的预存 Cookie。HTTP 查询不会接受 URL 参数中的 Cookie，也不会把 Cookie 写入响应或日志。
