<!--
description: Docker Compose examples for DockTail: HTTP and HTTPS services, SSH and databases over TCP, PROXY protocol, custom networks, public Funnel and Cloudflare Tunnel hostnames.
title: DockTail Examples: Docker Compose Labels for Tailscale
-->

## Examples

These examples show the labels you add to application containers. They assume DockTail itself is already running on the same Docker host.

### Web Application

```yaml
services:
  nginx:
    image: nginx:latest
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=web"
      - "docktail.service.port=80"
```

Access it at `http://web.your-tailnet.ts.net`.

### Service With A Description

Add a description to label the service in the Tailscale admin panel. Requires API credentials (OAuth or API key), which DockTail syncs to the Service definition's `comment`.

Without this label, DockTail uses the image's OCI `title:version` (for example `Jellyfin:10.10.3`) or just its `title`, or else its image reference (for example `sissbruecker/linkding:latest`). That fallback only fills an empty comment (or refreshes an older version of the same image), so a comment you wrote in the admin panel is kept; set `docktail.service.description=` (empty) to turn the fallback off entirely.

```yaml
services:
  linkding:
    image: sissbruecker/linkding:latest
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=linkding"
      - "docktail.service.port=9090"
      - "docktail.service.description=Bookmark Manager"
```

### HTTPS With Auto TLS

```yaml
services:
  api:
    image: myapi:latest
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=api"
      - "docktail.service.port=3000"
      - "docktail.service.service-port=443"
```

Access it at `https://api.your-tailnet.ts.net`.

`http://api` and `http://api.your-tailnet.ts.net` redirect to that HTTPS address by default. Add `"docktail.service.http-redirect=false"` to turn this off; see [HTTP To HTTPS Redirect](04-labels.md#http-to-https-redirect).

### HTTPS with TCP (SSH)

```yaml
services:
  forgejo:
    image: codeberg.org/forgejo/forgejo:latest
    labels:
        - "docktail.service.enable=true"
        - "docktail.service.name=forgejo"
        - "docktail.service.port=3000"
        - "docktail.service.service-port=443"
        - "docktail.service.1.enable=true"
        - "docktail.service.1.name=forgejo"
        - "docktail.service.1.port=2222"
        - "docktail.service.1.protocol=tcp"
        - "docktail.service.1.service-port=22"
```

Access 
- https at `https://forgejo.your-tailnet.ts.net` 
- ssh at `ssh -T -l git forgejo.your-tailnet.ts.net`

### Database Over TCP

```yaml
services:
  postgres:
    image: postgres:16
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=db"
      - "docktail.service.port=5432"
      - "docktail.service.protocol=tcp"
      - "docktail.service.service-port=5432"
```

### Reverse Proxy With Client IPs (PROXY Protocol)

TCP services normally hide the tailnet client address: the backend sees tailscaled's own IP. Set `docktail.service.proxy-protocol` so Tailscale prepends a [PROXY protocol](https://www.haproxy.com/blog/use-the-proxy-protocol-to-preserve-a-clients-ip-address) header. The backend (Traefik, Caddy, HAProxy, nginx, and similar) must be configured to accept it.

```yaml
services:
  traefik:
    image: traefik:latest
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=traefik"
      - "docktail.service.port=443"
      - "docktail.service.protocol=tcp"
      - "docktail.service.service-protocol=tcp"
      - "docktail.service.service-port=443"
      - "docktail.service.proxy-protocol=2"
      - "docktail.service.direct=false"
```

Without this label, access logs, rate limits, and IP allowlists on the reverse proxy only see tailscaled. HTTP/HTTPS DockTail services cannot use this label; Tailscale rejects PROXY protocol for those modes.

### Custom Docker Network

```yaml
services:
  app:
    image: myapp:latest
    networks:
      - backend
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=app"
      - "docktail.service.port=3000"
      - "docktail.service.network=backend"

networks:
  backend:
```

### Legacy Published-Port Mode

Use published host ports when you cannot proxy to the container IP. That includes older setups and [rootless Docker](02-installation.md#rootless-docker) with host Tailscale, where `tailscaled` often cannot reach container IPs.

```yaml
services:
  app:
    image: myapp:latest
    ports:
      - "8080:3000"
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=app"
      - "docktail.service.port=3000"
      - "docktail.service.direct=false"
```

### Private Service Plus Public Funnel

```yaml
services:
  website:
    image: nginx:latest
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=website"
      - "docktail.service.port=80"
      - "docktail.service.service-port=443"
      - "docktail.funnel.enable=true"
      - "docktail.funnel.port=80"
```

Tailnet URL: `https://website.your-tailnet.ts.net`

Public Funnel URL: `https://your-machine.your-tailnet.ts.net`

### Funnel-Only Public Proxy

```yaml
services:
  immich-public-proxy:
    image: ghcr.io/immich-app/immich-public-proxy:latest
    labels:
      - "docktail.funnel.enable=true"
      - "docktail.funnel.port=3000"
      - "docktail.funnel.funnel-port=8443"
```

Access it publicly at `https://your-machine.your-tailnet.ts.net:8443`.

### Public Funnel Mounted At A Path

```yaml
services:
  webhook:
    image: my-webhook:latest
    labels:
      - "docktail.funnel.enable=true"
      - "docktail.funnel.port=3000"
      - "docktail.funnel.funnel-port=443"
      - "docktail.funnel.path=/webhook"
```

Access it publicly at `https://your-machine.your-tailnet.ts.net/webhook`.

### Cloudflare Tunnel Alone

Needs `CLOUDFLARE_API_TOKEN` and the `cloudflared` container from [Cloudflare Tunnel setup](05-cloudflare.md#setup).

```yaml
services:
  blog:
    image: ghost:5
    labels:
      - "docktail.cloudflare.enable=true"
      - "docktail.cloudflare.hostname=blog.example.com"
      - "docktail.cloudflare.port=2368"
```

Access it publicly at `https://blog.example.com`.

### Private On Tailscale, Public On Cloudflare

```yaml
services:
  app:
    image: nginx:latest
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=app"
      - "docktail.service.port=80"
      - "docktail.cloudflare.enable=true"
      - "docktail.cloudflare.hostname=app.example.com"
      - "docktail.cloudflare.port=80"
```

Tailnet URL: `http://app.your-tailnet.ts.net`

Public URL: `https://app.example.com`

### Two Public Hostnames On One Container

```yaml
services:
  gitea:
    image: gitea/gitea:latest
    labels:
      - "docktail.cloudflare.enable=true"
      - "docktail.cloudflare.hostname=git.example.com"
      - "docktail.cloudflare.port=3000"
      - "docktail.cloudflare.1.hostname=git.example.org"
      - "docktail.cloudflare.1.port=3000"
```

### Public API Under A Path

The API container serves `/api` and everything below it on the same hostname as the frontend, which takes every other path.

```yaml
services:
  frontend:
    image: my-frontend:latest
    labels:
      - "docktail.cloudflare.enable=true"
      - "docktail.cloudflare.hostname=shop.example.com"
      - "docktail.cloudflare.port=80"

  api:
    image: my-api:latest
    labels:
      - "docktail.cloudflare.enable=true"
      - "docktail.cloudflare.hostname=shop.example.com"
      - "docktail.cloudflare.port=8080"
      - "docktail.cloudflare.path=/api"
```

### HTTPS Backend With A Self-Signed Certificate

```yaml
services:
  proxmox-backup:
    image: my-backup-ui:latest
    labels:
      - "docktail.cloudflare.enable=true"
      - "docktail.cloudflare.hostname=backup.example.com"
      - "docktail.cloudflare.port=8007"
      - "docktail.cloudflare.protocol=https+insecure"
```
