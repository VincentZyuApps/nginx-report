![nginx-report](https://socialify.git.ci/VincentZyuApps/nginx-report/image?custom_language=Go&description=1&font=Raleway&forks=1&issues=1&language=1&logo=https%3A%2F%2Fupload.wikimedia.org%2Fwikipedia%2Fcommons%2Fthumb%2Fc%2Fc3%2FPython-logo-notext.svg%2F120px-Python-logo-notext.svg.png%3F_%3D20250701090410&name=1&owner=1&pattern=Circuit+Board&pulls=1&stargazers=1&theme=Light)

[English](./readme.md) | [中文](./readme.zh-cn.md)

# 📊 Nginx 访问统计

HTTPS 反代配置请参考 [Nginx 与 Cloudflare 指南](doc/https-reverse-proxy.zh-cn.md)。

Nginx access log 统计工具，查询访客 IP 属地并展示排行榜。

[![GitHub](https://img.shields.io/badge/GitHub-181717?style=for-the-badge&logo=github&logoColor=white)](https://github.com/VincentZyuApps/nginx-report)
[![Gitee](https://img.shields.io/badge/Gitee-C71D23?style=for-the-badge&logo=gitee&logoColor=white)](https://gitee.com/vincent-zyu/nginx-report)
[![Docker Hub](https://img.shields.io/badge/Docker%20Hub-2496ED?style=for-the-badge&logo=docker&logoColor=white)](https://hub.docker.com/r/vincentzyu233/nginx-report)

[![Docker Image Pulls](https://img.shields.io/docker/pulls/vincentzyu233/nginx-report?style=for-the-badge)](https://hub.docker.com/r/vincentzyu233/nginx-report)
[![Docker Image Build and Publish](https://github.com/VincentZyuApps/nginx-report/actions/workflows/build.yml/badge.svg)](https://github.com/VincentZyuApps/nginx-report/actions/workflows/build.yml)

---

## 👀 效果预览

| 浅色 | 深色 |
| --- | --- |
| ![WebUI 浅色主题](doc/preview-images/webui-light.png) | ![WebUI 深色主题](doc/preview-images/webui-dark.png) |

[查看更新日志](./changelog.md)

### 🧾 可选：让服务归属更准确

解析器兼容标准 combined 格式。若希望同时区分被哪个 `server_name` 接走，在日志格式末尾追加 `host=$host`：

```nginx
log_format report '$remote_addr - $remote_user [$time_local] "$request" '
                  '$status $body_bytes_sent "$http_referer" "$http_user_agent" '
                  'host=$host';

access_log /var/log/nginx/access.log report;
```

没有该字段时，服务名取自独立访问日志文件名（例如 `mc_resource_access.log` → `mc_resource`），其余归入 `未标注`。

---

## 🐍 Python 版本

### 🚀 快速开始

```bash
# clone repo
git clone https://github.com/VincentZyuApps/nginx-report
# 或者从gitee
git clone https://gitee.com/vincent-zyu/nginx-report.git
cd python

# 使用 uv 安装依赖
uv sync
# 运行
uv run --locked python main.py
```

服务启动后访问 `http://{你的ip}:60418`

### ⚙️ 配置

启动前设置环境变量（Go 和 Python 通用）：

```bash
export LOG_DIR=/var/log/nginx DB_PATH=data/data.db
```

### 0.4.1 报表资源限制

`SNAPSHOT_LIMIT_MB=192` 限制单次报表输入快照的估算总大小。超过限制时返回 503，请减少日志文件或在内存允许时提高上限。

默认 `REPORT_WORKERS=2`、`PARSE_WORKERS=1`、`REPORT_QUEUE_SIZE=8`。排队超时 `QUEUE_TIMEOUT=3s`，报表计算时限 `REPORT_TIMEOUT=15s`，解析时限 `PARSE_TIMEOUT=120s`（受请求剩余时间约束）。繁忙、超时或日志读取失败返回 503 并提示重试。普通日志以换行符为提交边界；单行上限为 1 MiB。

`FILE_CACHE_MB=96`、`REPORT_CACHE_MB=32`、`SORT_CACHE_MB=8`、`LOCATION_CACHE_MB=16` 是各进程的估算缓存预算，并非进程内存硬上限。另有 `REPORT_CACHE_TTL=10s` 和 `LOOKUP_QUEUE_SIZE=1024`。小内存服务器请同时设置容器内存限制，先用真实规模的日志验证冷启动。

---

## 🐹 Go 版本

### 🐳 Docker 运行

```bash
# 基础运行（容器删除后数据丢失）
docker run -d --name nginx-report -p 60419:60419 -v /var/log/nginx:/var/log/nginx:ro vincentzyu233/nginx-report:latest
# china mainlan user can use DaoCloud image:
docker run -d --name nginx-report -p 60419:60419 -v /var/log/nginx:/var/log/nginx:ro m.daocloud.io/docker.io/vincentzyu233/nginx-report:latest 
# 如果你想做数据持久化
docker run -d --name nginx-report -p 60419:60419 -v /var/log/nginx:/var/log/nginx:ro -v ./data:/app/data vincentzyu233/nginx-report:latest
```

然后访问 `http://{你的ip}:60419` 打开webui~

> **更新到最新镜像：**
> ```bash
> docker pull vincentzyu233/nginx-report:latest
> docker stop nginx-report && docker rm nginx-report
> # docker rmi vincentzyu233/nginx-report:latest # 可选：删除旧image
> # 重新运行，使用上面的相同参数
> docker run -d --name nginx-report -p 60419:60419 -v /var/log/nginx:/var/log/nginx:ro vincentzyu233/nginx-report:latest
> docker image prune -f
> ```

> **手动配置docker镜像源:**
> ```bash
> nano /etc/docker/daemon.json
> ```
> ```json
> { "registry-mirrors": ["https://docker.1ms.run"] }
> ```
> ```bash
> systemctl restart docker
> ```

### 🔧 环境变量

> Docker 建议使用 `-v` 持久化数据，而非环境变量。

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `LOG_DIR` | `/var/log/nginx` | 日志目录，自动识别 `access.log*`（含 `.gz` 轮转）与 `*_access.log` |
| `DB_PATH` | `data/data.db` | SQLite 数据库路径（容器内路径） |
| `PORT` | `60419` | 监听端口 |
| `LOOKUP` | `1` | 设为 `0` 只展示缓存属地，完全不调用上游接口 |
| `TZ_OFFSET` | 自动推断 | 天边界使用的时区小时数，留空则从日志 `$time_local` 推断 |

### 🛠️ 本地编译

```bash
cd go

# 下载依赖
go mod download

# 编译
CGO_ENABLED=1 go build -o server .

# 运行
./server
# 如果你想做数据持久化 可以传入环境变量:
DB_PATH=/custom/path/data.db ./server
```

### 📦 Docker Compose

```bash
nano ./docker-compose.yml
```

```yaml
version: '3'
services:
  nginx-report:
    container_name: nginx-report
    image: vincentzyu233/nginx-report:latest
    ports:
      - "60419:60419"
    volumes:
      - /var/log/nginx:/var/log/nginx:ro
      # - ./data:/app/data  # 取消注释以持久化数据库
    restart: unless-stopped
```

```bash
# 启动
docker compose up -d
# 查看日志
docker compose logs -f
```

> **更新到最新镜像：**
> ```bash
> # 更新到最新镜像：拉取最新镜像，然后重新创建并启动容器（使用新配置/新镜像，如果有更新的话）
> docker compose pull && docker compose up -d
> docker image prune -f
> ```

---
