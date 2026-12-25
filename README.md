# qbit-courier

监听 qBittorrent 中指定 category 的种子，下载完成后将文件递交到目标目录，并打上 `delivered` tag。

支持复制、reflink 和硬链接。

## 使用

```yaml
services:
  qbit-courier:
    image: ghcr.io/ryangowe/qbit-courier:latest
    container_name: qbit-courier
    restart: unless-stopped
    environment:
      - PUID=1000
      - PGID=1000
      - UMASK=022
      - TZ=Asia/Shanghai
    volumes:
      - ./config:/config
      - /path/to/data:/data # 包含下载目录和目标目录
```

首次启动会生成 `config/config.toml`，修改后自动生效。

| 环境变量 | 说明 |
|---|---|
| `PUID` / `PGID` | 运行程序的用户和组，与 qBittorrent 保持一致 |
| `UMASK` | 新建文件和目录的权限掩码，默认 `022` |
| `TZ` | 日志时区 |
| `QBIT_API_KEY` | 覆盖配置中的 `api_key` |
| `QBIT_USERNAME` / `QBIT_PASSWORD` | 覆盖配置中的用户名和密码 |

## 配置

```toml
# 保存后自动生效

# copy | reflink | hardlink
deliver_method = "copy"

# 递交完成后给种子打上的 tag
delivered_tag = "delivered"

# 只递交在此时间之后添加到 qBittorrent 的种子，程序首次运行时会自动设置为当前时间
# 要迁移历史数据，可设为更早的时间：
# deliver_since = 1970-01-01

poll_interval = "30s"
log_level = "info" # debug | info | warn | error

# 要监听的 category，以及文件递交到哪里
#
# 写法一：只写路径，文件夹名就是 category
deliver_targets = ["/data/games", "/data/courses"]
#
# 写法二：逐个指定 category 的路径
# [deliver_targets]
# games = "/data/游戏"
# courses = "/data/课程"

[qbittorrent]
url = "http://qbittorrent:8080"
# 使用 api_key（qBittorrent 5.2+），或用户名和密码
api_key = ""
username = "admin"
password = ""

# qBittorrent 中的路径 -> 本容器中的路径
[path_mapping]
# "/downloads" = "/data/downloads"
```

### 递交方式

| `deliver_method` | 说明 |
|---|---|
| `copy` | 普通复制，得到独立副本 |
| `reflink` | 写时复制，不额外占用空间，需要 btrfs、XFS 等文件系统 |
| `hardlink` | 硬链接，与原文件共享数据；在 btrfs 上需位于同一 subvolume |

`reflink` 和 `hardlink` 需要下载目录与目标目录位于同一文件系统，并通过同一个 volume 挂载。

## 说明

- 目标目录需事先创建。
- 带有 `delivered` tag 的种子不再处理；补选文件后，移除 tag 即可重新递交。
- 目标目录中已有的文件不会被覆盖。
- 子分类需单独配置，如 `"games/switch" = "/data/games-switch"`。
