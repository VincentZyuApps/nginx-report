# 🔒 Nginx 与 Cloudflare HTTPS 入口示例

本指南使用占位域名 `report.example.com`、公网 IP `203.0.113.10` 和本机端口 `60419`，请替换为自己的值。统计页面可能展示访客 IP，请按需配置访问控制。

## 🐳 启动服务

```bash
docker run -d --name nginx-report --restart unless-stopped \
  -p 127.0.0.1:60419:60419 \
  -v /var/log/nginx:/var/log/nginx:ro \
  -v /opt/nginx-report-data:/app/data \
  vincentzyu233/nginx-report:latest
```

## ☁️ 配置 DNS

在 Cloudflare 仪表盘创建 `report.example.com` 的 A 记录，指向服务器公网 IP。使用 HTTP-01 申请 Let's Encrypt 证书时，可先设为 DNS only；启用代理前应确保源站证书有效，并使用 Full (strict)。Cloudflare 的 DNS 代理与 Cloudflare Tunnel 是不同功能。

也可在安装并登录 Wrangler 后，通过 Cloudflare API 管理 DNS。下面使用 curl 调用 API；令牌从环境变量读取，不要放进脚本或仓库。令牌至少需要对应区域的 DNS 编辑权限。

```bash
read -rs -p 'Cloudflare API token: ' CF_API_TOKEN; echo
export CF_API_TOKEN
curl --fail-with-body -X POST "https://api.cloudflare.com/client/v4/zones/<ZONE_ID>/dns_records" \
  -H "Authorization: Bearer $CF_API_TOKEN" -H 'Content-Type: application/json' \
  --data '{"type":"A","name":"report.example.com","content":"203.0.113.10","ttl":300,"proxied":false}'
unset CF_API_TOKEN
```

## 🌐 配置反向代理与证书

创建独立站点配置，替换域名并确认没有重名站点：

```nginx
server {
    listen 80;
    server_name report.example.com;
    location / {
        proxy_pass http://127.0.0.1:60419;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

启用站点后执行 `sudo nginx -t && sudo systemctl reload nginx`，再执行 `sudo certbot --nginx -d report.example.com`。验证 HTTPS 和证书自动续期；如启用 Cloudflare 代理，真实访客 IP 需要单独配置可信代理网段和 real IP，不要信任任意客户端传入的头部。
