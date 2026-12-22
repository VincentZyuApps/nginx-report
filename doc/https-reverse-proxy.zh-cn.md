# 🔒 Nginx 与 Cloudflare HTTPS 入口示例

[English](./https-reverse-proxy.md) | [中文](./https-reverse-proxy.zh-cn.md)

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

### 🔑 创建 API Token

1. 登录 Cloudflare，打开 [API Tokens 页面](https://dash.cloudflare.com/profile/api-tokens)，选择 **Create Token**。
2. 选择 **Edit zone DNS** 模板，或创建自定义令牌：区域权限设置为 **Zone → DNS → Edit**，区域资源限定为目标域名所在的 zone。
3. 按需设置过期时间并创建；令牌仅在创建时完整显示，请保存在安全的凭据管理器中。用下方命令前通过安全方式载入环境变量，不要提交、粘贴或公开令牌。
4. 可到 [Cloudflare 创建 API Token 文档](https://developers.cloudflare.com/fundamentals/api/get-started/create-token/)核对最新界面和权限说明。开启橙云仅需 DNS 编辑权限；管理 Tunnel 或边缘证书需要额外的对应权限。

下面使用 curl 调用 API；令牌从环境变量读取。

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

Cloudflare 默认 Universal SSL 通常只覆盖根域名和一级子域名。多级子域名（例如 `report.host.example.com`）启用橙云时，还需要 Cloudflare 边缘证书覆盖该完整域名；源站证书不能替代边缘证书。详见 [Universal SSL 限制](https://developers.cloudflare.com/ssl/edge-certificates/universal-ssl/limitations/)。
