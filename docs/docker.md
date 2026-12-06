# Docker 部署

[返回项目首页](../README.md)

本文介绍 Docker、Docker Compose、配置挂载、长期运行和健康检查。

## 1. 直接启动最新版镜像

```bash
docker run --rm -p 1088:1088 ghcr.io/jwwsjlm/douyinlive:latest
```

程序启动后，对外提供的 WebSocket 地址仍然是：

```text
ws://127.0.0.1:1088/ws/直播间标识
```

如果你需要固定版本，也可以直接拉指定 tag：

```bash
docker run --rm -p 1088:1088 ghcr.io/jwwsjlm/douyinlive:v2.2.1
```

测试版不会覆盖 `latest`。如果你要验证某个测试版，请把下面的 `<tag>` 替换为实际发布的 beta tag：

```bash
docker pull ghcr.io/jwwsjlm/douyinlive:<tag>
docker run --rm -p 1088:1088 ghcr.io/jwwsjlm/douyinlive:<tag>
```

Docker 镜像也支持查看构建信息：

```bash
docker run --rm ghcr.io/jwwsjlm/douyinlive:v2.2.1 --version
```

如果要使用 TikHub 在线签名，仍然使用同一个镜像，只需要在配置文件、环境变量或命令行里指定签名来源并提供 TikHub API Key：

```bash
docker run --rm -p 1088:1088 \
  -e APP_SIGN_PROVIDER=tikhub \
  -e APP_TIKHUB_KEY=YOUR_TIKHUB_KEY \
  ghcr.io/jwwsjlm/douyinlive:v2.2.1
```

## 2. 通过 Docker 挂载 `config.yaml`

如果你希望加载自定义配置，先在宿主机准备一个 `config.yaml`，再把它挂载到容器中的 `/app/config.yaml`，并通过 `--config` 显式传入：

```bash
docker run --rm -p 1088:1088 \
  -v $(pwd)/config.yaml:/app/config.yaml:ro \
  ghcr.io/jwwsjlm/douyinlive:latest --config /app/config.yaml
```

说明：

- `-v $(pwd)/config.yaml:/app/config.yaml:ro`：把宿主机当前目录下的 `config.yaml` 挂载到容器内
- `:ro`：只读挂载，避免容器误改宿主机配置
- `--config /app/config.yaml`：显式指定程序读取这个配置文件

## 3. 持久化运行（推荐长期使用）

如果你希望容器长期后台运行，不要使用 `--rm`，建议改成：

```bash
docker run -d \
  --name douyinlive \
  --restart unless-stopped \
  -p 1088:1088 \
  -v $(pwd)/config.yaml:/app/config.yaml:ro \
  ghcr.io/jwwsjlm/douyinlive:latest --config /app/config.yaml
```

这样即使容器被删除或重建，宿主机上的 `config.yaml` 仍然保留，达到配置持久化的效果。

镜像内置健康检查，也可以手动查看：

```bash
docker inspect --format '{{json .State.Health}}' douyinlive
```

镜像健康检查请求容器内的 `GET /health`。该接口只表示服务进程能够正常响应，不代表某个具体直播间一定处于开播状态。

## 4. 挂载整个目录（适合后续扩展）

如果你后续不只想挂一个配置文件，也可以直接挂整个目录：

```bash
mkdir -p ./data
cp config.example.yaml ./data/config.yaml

docker run -d \
  --name douyinlive \
  --restart unless-stopped \
  -p 1088:1088 \
  -v $(pwd)/data:/app/data \
  ghcr.io/jwwsjlm/douyinlive:latest --config /app/data/config.yaml
```

这种方式更适合统一管理容器运行时使用到的文件。

## 5. 使用 Docker Compose（推荐）

项目只维护一个 `compose.yaml`。先准备配置文件：

```bash
cp config.example.yaml config.yaml
```

然后直接启动：

```bash
docker compose up -d
docker compose logs -f
docker compose down
```

默认配置会把当前目录的 `config.yaml` 只读挂载到 `/app/config.yaml`。

如果要挂载整个 `data` 目录，先准备配置：

```bash
mkdir -p data
cp config.example.yaml data/config.yaml
```

再创建不提交到仓库的 `compose.override.yaml`：

```yaml
services:
  douyinlive:
    volumes:
      - ./data:/app/data
    command: ["--config", "/app/data/config.yaml"]
```

Docker Compose 会自动合并这个本地 override，启动命令仍然是 `docker compose up -d`。基础配置文件挂载会保留但不再被程序读取。

## 抖音开放 CLI

本版镜像在 `/app/douyin-open-cli` 提供对应 CPU 架构的官方程序。下面的命令将匿名接口映射到本机。需要鉴权时，可在宿主环境设置 `APP_API_KEY` 并给 `docker run` 加上 `-e APP_API_KEY`。

```bash
docker build -t douyinlive:open-cli-local .
docker run -d --name douyinlive-cli -p 127.0.0.1:1088:1088 \
  -v douyin-cli:/var/lib/douyin-open-cli douyinlive:open-cli-local
curl -sS http://127.0.0.1:1088/api/v1/cli/logins \
  -H 'Content-Type: application/json' -d '{}'
```

通过 HTTP 返回的二维码逐个登记账号。Compose 将账号索引和私有凭据目录保存在挂到 `/var/lib/douyin-open-cli` 的命名卷中，重建容器时复用该卷即可恢复账号。一个卷供一个网关实例使用。随包 CLI 1.0.12 的 Linux 设备 SDK 在 amd64 上支持扫码和续期。[HTTP 扫码流程](http-api.md#扫码与账号管理)

CLI 更新写入当前容器的 `/app/douyin-open-cli`，授权存放在独立的数据卷。重建容器后从镜像内置版本启动。`APP_CLI_AUTO_UPDATE=false` 可关闭后台检查，手动安装仍需要程序目录可写。[CLI 自动更新](../README.md#cli-自动更新)

镜像首次启动时用 `dbus-uuidgen` 初始化容器的 `machine-id`，供官方 Linux 设备 SDK 注册设备。默认情况下，此文件和账号库共用 `/var/lib/douyin-open-cli` 数据卷。若通过 YAML 的 `api.cli_accounts_dir` 或环境变量 `APP_CLI_ACCOUNTS_DIR` 改用其他目录，也请挂载并持久化新目录。重建容器时复用原有设备卷和账号卷。

账号卷支持 `noexec` 挂载。Linux amd64 镜像在构建时离线提取官方设备 SDK 的动态库，扫码从程序目录加载。每个账号的设备缓存和凭据保存在自己的目录中。程序目录只读时直接使用随包 CLI。只读根文件系统部署需要为设备和账号数据提供可写挂载。

## 6. 常用查看命令

```bash
docker logs -f douyinlive
docker ps
docker stop douyinlive
docker rm -f douyinlive
```

---
