# 🔒 Nginx and Cloudflare HTTPS Entry Example

[English](./https-reverse-proxy.md) | [中文](./https-reverse-proxy.zh-cn.md)

This guide uses the placeholder domain `report.example.com`, public IP `203.0.113.10`, and local port `60419`. Replace them with your own values. The report page may display visitor IPs, so configure access control as needed.

## 🐳 Start the Service

```bash
docker run -d --name nginx-report --restart unless-stopped \
  -p 127.0.0.1:60419:60419 \
  -v /var/log/nginx:/var/log/nginx:ro \
  -v /opt/nginx-report-data:/app/data \
  vincentzyu233/nginx-report:latest
```

## ☁️ Configure DNS

Create an A record for `report.example.com` pointing to your server's public IP in the Cloudflare dashboard. When requesting a Let's Encrypt certificate via HTTP-01, keep the record DNS-only first; before enabling the proxy, make sure the origin certificate is valid and use Full (strict). Cloudflare's DNS proxy and Cloudflare Tunnel are different features.

### 🔑 Create an API Token

1. Log in to Cloudflare and open the [API Tokens page](https://dash.cloudflare.com/profile/api-tokens), then choose **Create Token**.
2. Pick the **Edit zone DNS** template, or create a custom token: set the zone permission to **Zone → DNS → Edit**, and scope the zone resource to the zone that contains your domain.
3. Set an expiry as needed and create the token. It is shown in full only once — store it in a secure credential manager. Load it into the environment via a secure channel before using the command below; never commit, paste, or publish the token.
4. Check the [Cloudflare create API token docs](https://developers.cloudflare.com/fundamentals/api/get-started/create-token/) for the latest UI and permission details. Enabling the orange cloud only requires DNS edit permission; managing Tunnels or edge certificates needs extra permissions.

The following uses curl; the token is read from the environment.

```bash
read -rs -p 'Cloudflare API token: ' CF_API_TOKEN; echo
export CF_API_TOKEN
curl --fail-with-body -X POST "https://api.cloudflare.com/client/v4/zones/<ZONE_ID>/dns_records" \
  -H "Authorization: Bearer $CF_API_TOKEN" -H 'Content-Type: application/json' \
  --data '{"type":"A","name":"report.example.com","content":"203.0.113.10","ttl":300,"proxied":false}'
unset CF_API_TOKEN
```

## 🌐 Configure Reverse Proxy and Certificate

Create a dedicated site config, replace the domain, and make sure the site name is unique:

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

Enable the site, then run `sudo nginx -t && sudo systemctl reload nginx`, followed by `sudo certbot --nginx -d report.example.com`. Verify HTTPS and automatic certificate renewal. If the Cloudflare proxy is enabled, real visitor IPs require trusted proxy ranges and real-IP configuration — never trust client-supplied headers blindly.

Cloudflare Universal SSL by default only covers the apex domain and first-level subdomains. Multi-level subdomains (e.g. `report.host.example.com`) additionally require a Cloudflare edge certificate covering the full hostname when proxied; the origin certificate cannot replace the edge certificate. See [Universal SSL limitations](https://developers.cloudflare.com/ssl/edge-certificates/universal-ssl/limitations/).
