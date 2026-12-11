![nginx-report](https://socialify.git.ci/VincentZyuApps/nginx-report/image?custom_language=Go&description=1&font=Raleway&forks=1&issues=1&language=1&logo=https%3A%2F%2Fupload.wikimedia.org%2Fwikipedia%2Fcommons%2Fthumb%2Fc%2Fc3%2FPython-logo-notext.svg%2F120px-Python-logo-notext.svg.png%3F_%3D20250701090410&name=1&owner=1&pattern=Circuit+Board&pulls=1&stargazers=1&theme=Light)

[English](./readme.md) | [中文](./readme.zh-cn.md)

# 📊 Nginx Access Statistics

Nginx access log statistics tool that queries visitor IP locations and displays a leaderboard.

HTTPS reverse proxy setup: [Nginx and Cloudflare guide](doc/https-reverse-proxy.zh-cn.md) (Chinese).

[![GitHub](https://img.shields.io/badge/GitHub-181717?style=for-the-badge&logo=github&logoColor=white)](https://github.com/VincentZyuApps/nginx-report)
[![Gitee](https://img.shields.io/badge/Gitee-C71D23?style=for-the-badge&logo=gitee&logoColor=white)](https://gitee.com/vincent-zyu/nginx-report)
[![Docker Hub](https://img.shields.io/badge/Docker%20Hub-2496ED?style=for-the-badge&logo=docker&logoColor=white)](https://hub.docker.com/r/vincentzyu233/nginx-report)

[![Docker Image Pulls](https://img.shields.io/docker/pulls/vincentzyu233/nginx-report?style=for-the-badge)](https://hub.docker.com/r/vincentzyu233/nginx-report)
[![Docker Image Build and Publish](https://github.com/VincentZyuApps/nginx-report/actions/workflows/build.yml/badge.svg)](https://github.com/VincentZyuApps/nginx-report/actions/workflows/build.yml)

--- 

## 👀 Preview

### 🖥️ WebUI

| Light | Dark |
| --- | --- |
| ![Light](doc/preview-images/nginx-report-0.3.0-light.png) | ![Dark](doc/preview-images/nginx-report-0.3.0-dark.png) |

![Table](doc/preview-images/nginx-report-0.3.0-table.png)

### ✨ What 0.3.0 adds

- **Time range instead of one file at a time** — today / yesterday / 3d / 7d / 14d / 30d / all, plus a custom `from`→`to` picker. Ranges are half-open `[from, to)` and computed in the timezone written in the log itself (`$time_local` offset), so a "day" means a log day, not a UTC day.
- **Traffic trend chart** — hourly buckets when the window is ≤72 h, daily otherwise. Click a bar to drill into that hour or day.
- **Status-code split** — 2xx/3xx and 4xx/5xx cards, plus the error segment drawn inside each bar.
- **Service attribution** — group requests by the `host=` field appended to the log line (falls back to the log file name for dedicated per-service access logs).
- **Region distribution + filters** — click a region bar or use the dropdown to filter; China groups by province, everything else by country.
- **Search** — one box for IP / location / country / province / ISP / service, debounced, `/` focuses it.
- **Sortable headers, pagination** — click any column header to toggle asc/desc, page sizes 25–1000, page window + jump box.
- **No more blank flash** — navigation swaps only the card through `/partial` (with View Transitions where supported), so the shell, scroll position and pending lookups survive.
- **Light / dark / system theme** — remembered in `localStorage`, carried in the URL, applied before first paint. Default is system.
- **Font toggle in the corner** — the 24 MB LXGW WenKai webfont is now `font-display: swap` and only downloaded when enabled; the button shows which font is active.
- **Inline SVG icon sprite** — no icon font, no CDN, still works with JavaScript disabled.
- **GitHub link** in the corner; API badge links to [ip-info-api](https://github.com/VincentZyuApps/ip-info-api).

### 🧾 Optional: per-service attribution

The parser reads the standard combined format. To also label which vhost a request hit, append `host=$host`:

```nginx
log_format report '$remote_addr - $remote_user [$time_local] "$request" '
                  '$status $body_bytes_sent "$http_referer" "$http_user_agent" '
                  'host=$host';

access_log /var/log/nginx/access.log report;
```

Without it, service labels come from dedicated access log file names (e.g. `mc_resource_access.log` → `mc_resource`), and everything else is grouped as `未标注`.

---

## 🐍 Python Version

### 🚀 Quick Start

```bash
# clone repo
git clone https://github.com/VincentZyuApps/nginx-report
# or from Gitee mirror
git clone https://gitee.com/vincent-zyu/nginx-report.git
cd py

# install dependencies with uv
uv sync
# run
uv run --locked python main.py
```

Access the service at `http://{your_ip}:60418`

### ⚙️ Configuration

Edit paths in `main.py`:

```python
LOG_DIR = "/var/log/nginx"  # Nginx log directory (supports access.log and rotated logs)
DB_FILE = "data/data.db"    # SQLite database path
```

---

## 🐹 Go Version

### 🐳 Docker

```bash
# basic run (data will be lost when container is removed)
docker run -d --name nginx-report -p 60419:60419 -v /var/log/nginx:/var/log/nginx:ro vincentzyu233/nginx-report:latest
# 大陆用户可以使用 DaoCloud 镜像:
docker run -d --name nginx-report -p 60419:60419 -v /var/log/nginx:/var/log/nginx:ro m.daocloud.io/docker.io/vincentzyu233/nginx-report:latest 
# with data persistence
docker run -d --name nginx-report -p 60419:60419 -v /var/log/nginx:/var/log/nginx:ro -v ./data:/app/data vincentzyu233/nginx-report:latest
```

then open `http://{your_ip}:60419` to access webui~

> **Update to latest image:**
> ```bash
> docker pull vincentzyu233/nginx-report:latest
> docker stop nginx-report && docker rm nginx-report
> # docker rmi vincentzyu233/nginx-report:latest # optional: delete old image
> # rerun, use same arg as above
> docker run -d --name nginx-report -p 60419:60419 -v /var/log/nginx:/var/log/nginx:ro vincentzyu233/nginx-report:latest
> docker image prune -f
> ```

> **manually configure docker image registry mirror:**
> ```bash
> nano /etc/docker/daemon.json
> ```
> ```json
> { "registry-mirrors": ["https://docker.1ms.run"] }
> ```
> ```bash
> systemctl restart docker
> ```

### 🔧 Environment Variables

> For Docker, use `-v` to persist data instead of environment variables.

| Variable | Default | Description |
|----------|---------|-------------|
| `LOG_DIR` | `/var/log/nginx` | Directory holding `access.log*` (plain and `.gz` rotations, plus `*_access.log`) |
| `DB_PATH` | `data/data.db` | SQLite database path (container internal path) |
| `PORT` | `60419` | Listen port |
| `LOOKUP` | `1` | `0` renders cached locations only and never calls the upstream APIs |
| `TZ_OFFSET` | inferred | Hours offset used for day boundaries; empty means read it from `$time_local` |

### 🛠️ Build from Source

```bash
cd go

# download dependencies
go mod download

# build
CGO_ENABLED=1 go build -o server .

# run
./server
# with data persistence, pass env variable:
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
      # - ./data:/app/data  # uncomment to persist database
    restart: unless-stopped
```

```bash
# start
docker compose up -d
# view logs
docker compose logs -f
```

> **Update to latest image:**
> ```bash
> # update to latest image: pull latest, then recreate & start container with new config/image (if updated)
> docker compose pull && docker compose up -d
> docker image prune -f
> ```

---
