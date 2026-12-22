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

### 🖥️ WebUI

| 浅色 | 深色 |
| --- | --- |
| ![浅色](doc/preview-images/nginx-report-0.3.0-light.png) | ![深色](doc/preview-images/nginx-report-0.3.0-dark.png) |

![表格](doc/preview-images/nginx-report-0.3.0-table.png)

### ✨ 0.3.0 新增

- **按时间范围筛选，不再一次只看一个日志文件** —— 今天 / 昨天 / 近 3 / 7 / 14 / 30 天 / 全部，也可自定义起止日期。区间统一为半开区间 `[from, to)`，边界按日志行 `$time_local` 自带的时区计算，"一天"指日志里的一天而不是 UTC 一天。
- **流量趋势图** —— 区间 ≤72 小时按小时分桶，否则按天分桶；点击柱体即可只看该时段。
- **状态码分布** —— 2xx/3xx 与 4xx/5xx 指标卡，柱状图底部同时叠画错误段。
- **服务归属** —— 优先读取日志行尾追加的 `host=` 字段；没有该字段时退回按独立访问日志文件名归类。
- **属地分布与筛选** —— 点击地区条或下拉框筛选；中国按省聚合，其余按国家聚合。
- **搜索** —— 一个输入框同时匹配 IP / 属地 / 国家 / 省份 / 运营商 / 服务，输入防抖，按 `/` 聚焦。
- **表头排序 + 分页** —— 点击表头切换升/降序，每页 25–1000 条，页码窗口 + 跳页输入框。
- **不再黑屏闪烁** —— 翻页和筛选只通过 `/partial` 替换卡片内容（支持时走 View Transition），页面骨架、滚动位置和未完成的属地查询都保留。
- **浅色 / 深色 / 跟随系统** —— 默认跟随系统，选择记入 `localStorage` 并写回 URL，首屏绘制前就定色。
- **右上角字体开关** —— 24MB 的霞鹜文楷改为 `font-display: swap` 且仅在启用时下载，按钮直接显示当前字体名称。
- **内联 SVG 图标 sprite** —— 不依赖图标字体和 CDN，关闭 JavaScript 也能正常浏览。
- **右上角 GitHub 入口**；API 徽标链接到 [ip-info-api](https://github.com/VincentZyuApps/ip-info-api)。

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

修改 `main.py` 中的路径：

```python
LOG_DIR = "/var/log/nginx"  # Nginx 日志目录（支持 access.log 及轮转日志）
DB_FILE = "data/data.db"    # SQLite 数据库路径
```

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
