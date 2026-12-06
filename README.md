# douyinLive

douyinLive 通过 WebSocket 转发抖音直播消息，也提供调用官方抖音开放 CLI 的 HTTP 接口。直播采集功能可作为 Go 库集成。

> **项目边界说明，请先阅读**
>
> 直播采集功能用于研究和记录抖音直播 WebSocket 链接的逆向获取、连接方式及基础数据接收流程。
>
> 本项目不承诺、也不负责保证任何具体业务消息一定能够收到或完整解析。礼物消息缺失、字段无法解析、消息结构变化或个别直播间数据不完整等问题，不作为本项目后续适配目标。

[![GitHub Release](https://img.shields.io/github/v/release/jwwsjlm/douyinLive)](https://github.com/jwwsjlm/douyinLive/releases)
[![License](https://img.shields.io/github/license/jwwsjlm/douyinLive)](LICENSE)
[![Go Version](https://img.shields.io/badge/go-1.27.4-blue)](https://golang.org)

## 功能

- 实时接收弹幕、礼物、点赞、进场、关注等常见直播消息
- 单进程监听多个直播间
- 将消息转发到本地 WebSocket 客户端
- 支持本地签名以及可选 TikHub 在线签名
- 支持默认 Web 协议画像以及实验性的 PC 客户端协议画像
- 支持断线重连、未开播轮询和基础保活
- 可作为独立服务或 Go 库使用
- 提供只读 HTTP 查询、批量状态、URL 解析和 Prometheus 指标
- 通过 HTTP 调用随包的抖音开放 CLI，查询已授权账号的作品、收藏和作品文本

本项目不负责下载或录制 FLV、M3U8 和直播回放。

## 快速开始

### 下载可执行文件

从 [Releases](https://github.com/jwwsjlm/douyinLive/releases) 下载对应平台的压缩包并解压：

```bash
./douyinLive
```

Windows PowerShell：

```powershell
.\douyinLive.exe
```

程序默认监听本地 `1088` 端口。直播间标识通过 WebSocket 路径传入，而不是启动参数：

```text
ws://127.0.0.1:1088/ws/直播间标识
```

例如：

```text
ws://127.0.0.1:1088/ws/516466932480
```

### 源码编译

```bash
git clone https://github.com/jwwsjlm/douyinLive.git
cd douyinLive
go build -o douyinLive ./cmd/main
./douyinLive
```

查看版本、commit 和构建来源：

```bash
./douyinLive --version
```

### Docker

```bash
docker run --rm -p 1088:1088 ghcr.io/jwwsjlm/douyinlive:latest
```

长期运行、配置挂载和 Docker Compose 请阅读 [Docker 部署文档](docs/docker.md)。

> **访问权限**　默认允许匿名调用。能访问端口的人可以扫码登记、查询和退出共享账号，也可以触发官方 CLI 升级。配置 `api.key` 或 `APP_API_KEY` 后，HTTP 和 WebSocket 共用 DouyinLive 的 Bearer Key。

## HTTP API 与后端服务

很多项目会直接把 `douyinLive` 作为后端服务使用，因此 v2.2 系列在保留 Go 库用法和原有 WebSocket 行为的基础上，持续增强独立服务能力；v2.2.1 进一步补充了主播资料查询与服务稳定性修复：

- 不建立长期 WebSocket，也可以查询直播状态、直播间信息和主播公开资料
- 支持批量状态查询和 `douyin.com` 直播间 URL 解析
- 提供 `/health`、`/metrics` 和 OpenAPI 描述
- 支持自定义 WebSocket 路由，以及 HTTP/WebSocket 共用的可选 API Key
- 查询时可按配置使用房间 Cookie、全局 Cookie，或关闭预存 Cookie

直播间 HTTP 接口提供只读查询。CLI 网关还支持账号登录和退出。[HTTP API 文档](docs/http-api.md) · [OpenAPI 文件](docs/openapi.yaml)

## 抖音开放 CLI

Windows、macOS 和 Linux 的 amd64、arm64 发行压缩包，以及两个 Linux 架构的 Docker 镜像，均附带对应的 `douyin-open-cli`。Windows 文件名为 `douyin-open-cli.exe`。解压后将它与服务程序放在同一目录。

通过 `POST /api/v1/cli/run` 调用随包 CLI 1.0.12 的全部公开命令。`GET /api/v1/capabilities` 的 `data.cli.commands` 列出当前网关识别的命令名。默认可直接请求。服务端设置 Key 后，请携带 `Authorization: Bearer <key>`。

**新命令自动发现。** 网关启动或 CLI 升级成功后，会在后台扫描本机 CLI 的官方帮助。查询 `GET /api/v1/capabilities`，在 `data.cli.discovery.new_commands` 查看当前 CLI 已提供、仍待网关适配的命令。把名字作为 `help` 的 `topic` 即可通过 HTTP 查看用法。`data.cli.commands` 继续列出可直接执行的命令。[发现状态与调用示例](docs/http-api.md#cli-新命令发现)

| `command` | 用途 |
| --- | --- |
| `help` / `version` | 获取帮助或当前 CLI 版本。查看某条命令的参数可传 `{"command":"help","topic":"video list"}` |
| `auth login` / `auth login --force` | 发起扫码或强制重新授权，返回二维码 |
| `auth login --complete` | 传 `login_id` 确认扫码，成功后取得 `account_id` |
| `auth status` / `auth logout` | 查询或退出指定 `account_id` |
| `video list` / `user favorites` | 查询自己的作品 / 收藏 |
| `video text` / `video parse` | 按 `data.item_id` 查询作品文本 |
| `self update --check` / `self update` | 检查版本，或校验并安装官方新版 |

**通过 HTTP 扫码登录。** 向 `POST /api/v1/cli/logins` 发送 `{}`。收到 `202` 后展示 `data.qr_data_url`，也可以从 `data.qr_url` 取 PNG。用户在抖音确认后，按 `data.retry_after_seconds` 调用 `POST /api/v1/cli/logins/{login_id}/complete`。收到 `200` 后保存 `data.account_id`，它是官方 CLI 返回的 `open_id`。每个账号各扫一次。

实际查询显式选择账号，例如 `{"account_id":"<open_id>","command":"video list"}`。`GET /api/v1/cli/accounts` 分页列出已登记账号。网关使用独立的账号目录。CLI 1.0.12 在 Linux 上扫码和续期需要 amd64。[完整扫码与退出示例](docs/http-api.md#扫码与账号管理) · [官方安装与登录指南](https://lf-aihub.douyinpic.com/obj/developer/douyin-open-cli/douyin-open-cli-installation-guide.md)

迁移账号库时，请一起备份索引 `accounts.json` 和凭据目录 `slots/`。Docker 可通过 `api.cli_accounts_dir` 指向自定义持久卷，显式设置的 `APP_CLI_ACCOUNTS_DIR` 优先。账号卷支持 `noexec`。[存储配置](docs/configuration.md#apicli_accounts_dir)

下面的 PowerShell 示例可以在扫码前预览作品文本查询。若服务端配置了 Key，加上 `-Headers @{ Authorization = "Bearer $env:APP_API_KEY" }`。[HTTP 参数与 curl 示例](docs/http-api.md#抖音开放-cli-查询)

```powershell
Invoke-RestMethod -Method Post -Uri 'http://127.0.0.1:1088/api/v1/cli/run' `
  -ContentType 'application/json' `
  -Body '{"command":"video text","data":{"item_id":"123"},"dry_run":true}'
```

### CLI 自动更新

DouyinLive 默认在启动时、随后每 24 小时在后台检查官方版本。发现新版时，服务按系统和架构下载官方发行包，核对 SHA-256，再运行候选程序确认版本。校验通过后替换同目录的 CLI，后续请求直接使用新版。下载和校验期间，现有 CLI 仍可处理查询。

扫码从发码到确认使用同一版 CLI。查询默认允许 8 个并发任务，同一账号串行执行，同时到达的相同查询共享结果。可通过 `APP_CLI_CONCURRENCY` 调整并发数。

服务运行用户需要能写入程序目录。自动更新失败时旧版继续可用，服务记录原因并在一小时后重试。`APP_CLI_AUTO_UPDATE=false` 或 `api.cli_auto_update: false` 关闭后台任务，显式调用 `self update` 仍可升级。Docker 重建容器后从镜像内置版本启动。

## 作为 Go 库使用

安装：

```bash
go get github.com/jwwsjlm/douyinLive/v2
```

仅检查直播状态，不建立上游 WebSocket：

```go
ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
defer cancel()

live, err := douyinLive.NewDouyinLiveWithSlog("516466932480", slog.Default(), "")
if err != nil {
    return err
}
defer live.Dispose()

status, err := live.CheckLiveStatus(ctx)
```

监听消息：

```go
subscriptionID := live.SubscribeMessage(func(message *douyinLive.LiveMessage) {
    fmt.Println(message.GetMethod())
})
defer live.Unsubscribe(subscriptionID)

if err := live.Start(); err != nil {
    return err
}
```

完整的状态码、订阅接口、protobuf 解析和生命周期说明请阅读 [Go 库使用文档](docs/library.md)。

## 配置

复制示例配置：

```bash
cp config.example.yaml config.yaml
./douyinLive --config ./config.yaml
```

默认使用 `local` 本地签名。需要 TikHub 时，可通过配置文件、环境变量或命令行切换：

```bash
./douyinLive --sign-provider tikhub --tikhub-key YOUR_TIKHUB_KEY
```

上游协议画像默认使用稳定的 Web 模式。PC 客户端画像为测试功能，暂不保证稳定性：

```yaml
protocol:
  mode: web # pc（测试）| web（默认）
```

也可以通过 `APP_PROTOCOL` 或 `--protocol pc|web` 覆盖。

不要把 Cookie、TikHub Key、完整签名 URL 或日志中的敏感字段提交到仓库。详细配置见 [配置文件文档](docs/configuration.md)。

## 文档

| 文档 | 内容 |
| --- | --- |
| [文档导航](docs/README.md) | 全部详细文档入口 |
| [架构与维护入口](docs/architecture.md) | 服务、根库和签名组件的职责、调用流与代码入口 |
| [Docker 部署](docs/docker.md) | Docker、Compose、配置挂载和长期运行 |
| [CLI 使用指南](docs/cli.md) | 参数、日志、签名方式和故障排查 |
| [配置文件](docs/configuration.md) | YAML、环境变量、Cookie 和配置优先级 |
| [HTTP API](docs/http-api.md) | 直播间与主播资料查询、批量状态、URL 解析、认证和指标 |
| [OpenAPI](docs/openapi.yaml) | HTTP API 的机器可读接口定义 |
| [作为 Go 库使用](docs/library.md) | 状态检查、订阅、protobuf 和生命周期 |
| [WebSocket 客户端与消息格式](docs/websocket-client.md) | 客户端接入、系统状态和业务消息 |
| [`sign` 包说明](sign/README.md) | `a_bogus` 签名和 CookieManager 的直接调用 |

## 发布

普通提交、Pull Request 和推送标签均不自动运行 Actions。只有维护者明确需要发布正式版或测试版时，才在 Actions 的 `release` 工作流中选择 **Run workflow** 并填写已创建的版本标签；发布流程会完成一次验证、打包和可选 Docker 镜像发布。

Dependabot 自动更新已关闭，Go 模块和构建依赖由维护者手动更新。源码、Actions 和 Docker 构建统一使用 Go 1.27.4。

## 项目结构

```text
douyinLive/
├── cmd/main/                 # 进程入口与 main.* 构建信息注入
├── docs/                     # 详细使用文档
├── examples/                 # 脱敏示例与提交规则
├── internal/server/          # 独立服务实现：配置、HTTP、WebSocket、房间管理
├── internal/webcastsign/     # 内部签名实现
├── jsScript/                 # Goja 兼容回退脚本
├── sign/                     # HTTP 签名与 Cookie 逻辑
├── utils/                    # 工具函数
├── douyin.go                 # 核心库接口
├── protocol_profile.go       # 上游协议画像
├── reconnect.go              # 上游 WebSocket 重连
├── live_status_api.go        # 库级直播状态检查
├── message_types.go          # 公共消息类型常量
├── config.example.yaml       # 配置示例
└── README.md
```

## 致谢

- [ihmily/DouyinLiveRecorder](https://github.com/ihmily/DouyinLiveRecorder)
- [saermart/DouyinLiveWebFetcher](https://github.com/saermart/DouyinLiveWebFetcher)
- [douyin_proto](https://github.com/Remember-the-past/douyin_proto)

## 许可证

[MIT](LICENSE)
