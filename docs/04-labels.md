<!--
description: Every DockTail Docker label: service name, ports, protocols, paths, PROXY protocol, HTTP-to-HTTPS redirects, multiple services per container, Funnel, Cloudflare Tunnel and Cloud labels.
title: DockTail Docker Labels: Tailscale Services and Funnel
-->

## Labels

DockTail watches containers with `docktail.*` labels. Each labeled container can become a private Tailscale service, a public Funnel, a public hostname on a [Cloudflare Tunnel](05-cloudflare.md#cloudflare-tunnel), or any combination. DockTail does not run your application containers; it only observes them and configures Tailscale and Cloudflare.

### Direct Container IP Proxying

By default, DockTail proxies directly to container IPs on the Docker network. No Docker port publishing is required.

```yaml
services:
  myapp:
    image: nginx:latest
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=myapp"
      - "docktail.service.port=80"
```

Set `docktail.service.direct=false` to use published host ports instead. Use this for legacy setups, or when host `tailscaled` cannot reach container IPs (common with [rootless Docker](02-installation.md#rootless-docker)).

### Service Labels

| Label | Required | Default | Description |
| --- | --- | --- | --- |
| `docktail.service.enable` | Yes | - | Enable a private Tailscale service for the container. |
| `docktail.service.name` | Yes | - | Service name, such as `web` or `api`. |
| `docktail.service.port` | Yes | - | Backend container port to proxy to. |
| `docktail.service.description` | No | Image `title:version` or `title`, else image tag | Human-readable description shown for the service in the Tailscale admin panel. Requires API credentials (synced to the Service definition's `comment`). When set, it overwrites the comment on every reconcile. If unset, DockTail falls back to the image's `org.opencontainers.image.title` and `org.opencontainers.image.version` labels, else the image reference (for example `nginx:1.27`), but only to fill an empty comment or to update one that names another version of the same image (`nginx:1.27` → `nginx:1.31`); a comment you wrote in the admin panel is kept. Set it empty to turn the fallback off and always leave the comment alone. |
| `docktail.service.direct` | No | `true` | Proxy directly to container IP instead of requiring a published host port. Set `false` when host `tailscaled` cannot reach container IPs (rootless Docker); DockTail then uses the address the port is [published on](08-how-it-works.md#networking-model). |
| `docktail.service.network` | No | `bridge` or first available | Docker network used for direct container IP detection. |
| `docktail.service.protocol` | No | Smart | Backend protocol. |
| `docktail.service.service-port` | No | Smart | Port Tailscale listens on. |
| `docktail.service.service-protocol` | No | Smart | Tailscale-facing protocol. |
| `docktail.service.path` | No | `/` | URL path for HTTP(S) Serve traffic. Must start with `/`; not valid for TCP services. |
| `docktail.service.proxy-protocol` | No | off | PROXY protocol version (`1` or `2`) prepended on TCP forwards so the backend sees the tailnet client address. Only valid with `service-protocol` `tcp` or `tls-terminated-tcp`. |
| `docktail.service.accept-app-caps` | No | - | Comma-separated app capabilities to forward to the backend in the `Tailscale-App-Capabilities` header. HTTP(S) services only; see [App Capabilities](#app-capabilities). |
| `docktail.service.http-redirect` | No | `true` for `service-protocol` `https`, else `false` | Answer `http://` on port 80 of the service with a redirect to its HTTPS endpoint. Set `false` to turn it off; see [HTTP To HTTPS Redirect](#http-to-https-redirect). |
| `docktail.tags` | No | `tag:container` | Comma-separated service tags. Labels are the source of truth; see the note below. |

Tags are synced to the tailnet Service definition through the Tailscale API and require API credentials. Labels are authoritative: DockTail reconciles tags on every cycle, so tags edited by hand in the Tailscale admin console are reverted to the label-declared set on the next reconcile. Containers without a `docktail.tags` label use `DEFAULT_SERVICE_TAGS`.

Smart defaults:

- `docktail.service.protocol` defaults to `https` when the backend port is `443`; otherwise it defaults to `http`.
- `docktail.service.service-port` defaults to `443` when `service-protocol` is `https`; otherwise it defaults to `80`.
- `docktail.service.service-protocol` defaults to `https` when the service port is `443`, to `tcp` when the backend protocol is TCP, and otherwise to `http`.
- `docktail.service.path` defaults to `/` and is passed to `tailscale serve --set-path`. Changing or removing the label reconciles the old handler before advertising the new path.
- `docktail.service.proxy-protocol` is opt-in and off by default. The backend must understand PROXY protocol; sending the header to something that does not (Postgres, Redis, raw TCP apps) will break the connection. Set it to `2` unless you specifically need version `1`. The label is rejected on HTTP/HTTPS services because Tailscale only supports PROXY protocol for TCP forwarding.

To expose an HTTP(S) service below a custom path:

```yaml
labels:
  - "docktail.service.enable=true"
  - "docktail.service.name=api"
  - "docktail.service.port=8000"
  - "docktail.service.path=/api"
```

### HTTP To HTTPS Redirect

Every HTTPS service also answers plain `http://` on port 80 with a redirect to its HTTPS address, so a browser sent to `http://myapp` does not hang. Nothing needs to be configured:

```yaml
labels:
  - "docktail.service.enable=true"
  - "docktail.service.name=myapp"
  - "docktail.service.port=3000"
  - "docktail.service.service-port=443"
```

`http://myapp/settings?tab=2`, `http://myapp.your-tailnet.ts.net/settings?tab=2` and the service's tailnet IP all redirect with `308 Permanent Redirect` to `https://myapp.your-tailnet.ts.net/settings?tab=2`. The path and query are kept. The target always uses the full MagicDNS name, because the certificate only covers that name (a short name like `https://myapp/` would fail the TLS check). A `service-port` other than `443` stays in the target, for example `https://myapp.your-tailnet.ts.net:8443/`.

To turn it off, set `docktail.service.http-redirect=false` (or `docktail.service.N.http-redirect=false` for an indexed service). Turning it off removes only the port 80 listener; HTTPS keeps serving.

How it behaves:

- **Port 80 already in use.** If any container declares port `80` for the same service name, that endpoint is kept and the redirect is skipped, with one info log. This never causes a [conflict](#service-name-conflicts-between-containers). When several HTTPS ports or containers share a service name, they share one redirect. It points to port `443` if one of them uses it, otherwise to the lowest port.
- **Service definition.** The Service definition must allow `tcp:80`. With [API credentials](03-tailscale-admin.md#oauth-credentials), DockTail adds `tcp:80` to new definitions and to existing ones that lack it. It never removes ports. Without credentials, DockTail logs one warning per service: add `tcp:80` to the Service's ports in the [Tailscale admin console](https://login.tailscale.com/admin/services), or plain HTTP gets no answer.
- **Requirements.** The host's `tailscaled` must be 1.92 or newer (the first release that can serve redirects), and MagicDNS must be on. Otherwise DockTail logs one warning and HTTPS works as before, without the redirect.
- **Invalid labels.** `http-redirect=true` is rejected on a service that is not `https`, or that uses `service-port` `80`.

The Tailscale CLI cannot configure redirects yet, so DockTail writes this one listener straight to `tailscaled`'s Serve configuration over the mounted Tailscale socket. This needs no permissions beyond what DockTail already uses.

### App Capabilities

`docktail.service.accept-app-caps` lets an HTTP(S) backend read the [app capabilities](https://tailscale.com/kb/1537/grants-app-capabilities) your tailnet policy grants to the caller. It is passed to `tailscale serve --accept-app-caps`:

```yaml
labels:
  - "docktail.service.enable=true"
  - "docktail.service.name=myapp"
  - "docktail.service.port=8080"
  - "docktail.service.accept-app-caps=example.com/cap/myapp"
```

Tailscale then sends the matching grants as JSON in the `Tailscale-App-Capabilities` request header. Separate several capabilities with commas.

- **Grant destination.** Tailscale (as of 1.106) looks up the caller's grants for the host running `tailscaled`, not for the service. The grant's `dst` must include that host, for example `tag:server`; a grant only to `svc:myapp` is not forwarded.
- **Missing header.** Without any app capability grant from the caller to the host, there is no header. Treat that as no permissions.
- **Funnel.** The header is never sent for Funnel traffic.
- **Requirements.** The host's `tailscaled` must be 1.92 or newer. On older versions DockTail logs an error and does not add or update the labelled service; other services are unaffected.
- **Invalid labels.** Names must have the form `{domain}/{name}`. Invalid names, and the label on a TCP service, are rejected and the service is not served.

### Multiple Services From One Container

A single container can expose multiple separate Tailscale services using numbered labels:

```yaml
services:
  gluetun:
    image: qmcgaw/gluetun:latest
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=qbittorrent"
      - "docktail.service.port=8000"
      - "docktail.service.1.name=bitmagnet"
      - "docktail.service.1.port=8001"
```

Each indexed service requires its own `name` and `port`. Per-index overridable labels are `name`, `port`, `service-port`, `protocol`, `service-protocol`, `path`, `proxy-protocol`, `accept-app-caps`, `http-redirect`, and `description`; an indexed service without its own `description` gets the same image default, not the primary's description. Tags and network settings are inherited from the primary service config.

### Service Name Conflicts Between Containers

Several containers may share a service name as long as each uses a different `service-port`. A given service name and `service-port` pair can only be backed by one container per DockTail host. If two containers declare the same pair, for example after copy-pasting labels:

```yaml
services:
  app:
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=web"
      - "docktail.service.port=3000"
  app-copy:
    labels:
      - "docktail.service.enable=true"
      - "docktail.service.name=web" # conflicts with app on svc:web:80
      - "docktail.service.port=3000"
```

DockTail does not pick a winner. It logs `Service endpoint conflict` with both container names, leaves that endpoint exactly as it is currently served (a container that already serves it keeps it; if nobody does, it stays unserved), pauses tag and description syncing and the removal of stale ports for that service name, and reports the reconciliation as failed until only one container claims the pair. All other services keep reconciling normally.

This is a guard against misconfiguration, not a tenant isolation boundary: DockTail trusts every container that can carry `docktail.*` labels, and once the original container stops, the remaining one becomes the sole claimant and is served.

### Funnel Labels

Funnel exposes a service to the public internet. It can be used together with a private DockTail service or on its own for funnel-only containers.

| Label | Required | Default | Description |
| --- | --- | --- | --- |
| `docktail.funnel.enable` | Yes | `false` | Enable Tailscale Funnel. |
| `docktail.funnel.port` | Yes | - | Backend container port for Funnel traffic. |
| `docktail.funnel.funnel-port` | No | `443` | Public Funnel port. HTTPS/HTTP Funnel supports `443`, `8443`, or `10000`. |
| `docktail.funnel.protocol` | No | `https` | Funnel protocol: `http`, `https`, `tcp`, or `tls-terminated-tcp`. |
| `docktail.funnel.path` | No | `/` | HTTP(S) Funnel path. Must start with `/`. |

Funnel notes:

- HTTP(S) Funnels can share a public port when each Funnel uses a different `docktail.funnel.path`.
- TCP and TLS-terminated TCP Funnels support only one active Funnel per public port on a node.
- `docktail.funnel.path` is only valid for HTTP(S) Funnels.
- Funnel URLs use the machine hostname, not the Tailscale service name.
- Funnel-only containers can omit `docktail.service.enable` and other `docktail.service.*` labels.
- `docktail.service.direct` and `docktail.service.network` still control how DockTail reaches the backend for Funnel traffic.

### Cloudflare Labels

With `CLOUDFLARE_API_TOKEN` set, `docktail.cloudflare.*` labels publish a container on a public hostname through the host's [Cloudflare Tunnel](05-cloudflare.md#cloudflare-tunnel). They are a sibling of `docktail.funnel.*` and change nothing about the container's Tailscale service.

| Label | Required | Default | Description |
| --- | --- | --- | --- |
| `docktail.cloudflare.enable` | Yes | - | `true` publishes this container through the host's tunnel. Gates the numbered labels too. |
| `docktail.cloudflare.hostname` | Yes | - | Full public hostname, e.g. `app.example.com`. Its zone must be visible to the API token. No scheme, wildcard or trailing dot; case does not matter. |
| `docktail.cloudflare.port` | Yes | - | Backend container port. There is no fallback to `docktail.service.port`. |
| `docktail.cloudflare.protocol` | No | `https` for port `443`, else `http` | Backend protocol: `http`, `https`, or `https+insecure` (HTTPS without certificate verification, for self-signed backends). |
| `docktail.cloudflare.path` | No | all paths | Only route requests under this path prefix. Must start with `/`. |
| `docktail.cloudflare.address` | With `network_mode: host` | - | IP address the app listens on, on the host. Only for containers with `network_mode: host`, and required there. |

```yaml
labels:
  - "docktail.cloudflare.enable=true"
  - "docktail.cloudflare.hostname=app.example.com"
  - "docktail.cloudflare.port=80"
```

**More hostnames on one container** use the numbered form `docktail.cloudflare.N.hostname`, `.port`, `.protocol`, `.path` and `.address`. Each index is an independent route with the same rules and defaults; indices are plain numbers (`1`, not `01`) and need not be contiguous, and the unnumbered route is optional when numbered ones exist. `docktail.cloudflare.enable` exists only unnumbered.

```yaml
labels:
  - "docktail.cloudflare.enable=true"
  - "docktail.cloudflare.hostname=app.example.com"
  - "docktail.cloudflare.port=80"
  - "docktail.cloudflare.1.hostname=admin.example.com"
  - "docktail.cloudflare.1.port=8080"
```

**Paths** are literal prefixes. `docktail.cloudflare.path=/api` serves `/api` and everything under `/api/`, but not `/apiv2`; characters such as `.` match only themselves. A trailing `/` is ignored, and `/` means all paths. The path is passed to the backend unchanged. Several containers can share one hostname with different paths; the longest matching path wins, and a container without a path on that hostname takes the rest.

**Containers with `network_mode: host`** need `docktail.cloudflare.address`, because Docker does not know which address such an app listens on. If DockTail assumed `127.0.0.1` for an app that listens on the LAN address only, another program on the same loopback port would become public. Set the app's own listen address: `127.0.0.1`, a LAN address such as `192.168.1.20`, or `0.0.0.0` if it listens on all (DockTail then connects to `127.0.0.1`). Without the label the route is not published, with a warning. Each numbered route needs its own.

```yaml
network_mode: host
labels:
  - "docktail.cloudflare.enable=true"
  - "docktail.cloudflare.hostname=home.example.com"
  - "docktail.cloudflare.port=8123"
  - "docktail.cloudflare.address=0.0.0.0"
```

Cloudflare label notes:

- `docktail.service.direct` and `docktail.service.network` decide how the backend is reached, as they do for Funnel. With `direct=false` the port must be published; a port published on one host address is reached at that address.
- A bad Cloudflare label skips only that route, with a warning that names the label. The container's other routes and its Tailscale service are unaffected.
- `docktail.cloudflare.enable=true` without a complete route (hostname and port) logs one warning.
- Without `CLOUDFLARE_API_TOKEN`, a container with `docktail.cloudflare.enable=true` logs one warning and is not published.
- `docktail.cloud.hostname` and `docktail.cloud.enable` do nothing ([Cloud labels](#docktail-cloud-labels) are a different namespace); DockTail warns once per container that `docktail.cloudflare.*` was probably meant.

### DockTail Cloud Labels

With [DockTail Cloud](06-cloud.md#docktail-cloud) enabled, `docktail.cloud.*` labels declare how Cloud monitors a container, next to the rest of its configuration. They change nothing about what DockTail serves on your tailnet or through Cloudflare, and are ignored when Cloud is not enabled.

| Label | Values | Description |
| --- | --- | --- |
| `docktail.cloud.ignore` | `true` / `false` | `true` keeps the container out of Cloud monitoring: it is not reported as a service, is never checked, captures no logs, and cannot be watched. It still appears in the host's container inventory, marked as ignored by label, and its Docker events (start, stop, exit) still show in the activity log like any other container's. |
| `docktail.cloud.logs` | `off` | Never capture incident log excerpts for this container. Capture can only be switched *on* in the Cloud dashboard. |
| `docktail.cloud.check.kind` | `tcp` / `http` | Kind of local check. Without the label, the dashboard's setting applies, else `tcp`. |
| `docktail.cloud.check.path` | `/path` | Path the HTTP check requests. Must start with `/`. Implies `check.kind=http`. |
| `docktail.cloud.check.expect-status` | `100`–`599` | The only HTTP status that counts as up. Without it, any status below 500 is up. Implies `check.kind=http`. |

```yaml
labels:
  - "docktail.service.enable=true"
  - "docktail.service.name=api"
  - "docktail.service.port=8000"
  - "docktail.cloud.check.path=/healthz"
  - "docktail.cloud.logs=off"
```

A label wins over the dashboard for the setting it names: while `docktail.cloud.logs=off` is set, the dashboard shows that service's log capture as set by label and dashboard changes to it do not apply. Settings without a label keep their dashboard value.

The check always targets the port DockTail already probes for the service; labels choose only how it is checked, never where. Cloud labels apply to every service a container publishes, including [numbered services](#multiple-services-from-one-container) — except that a service whose backend protocol is `tcp` or `tls-terminated-tcp` keeps its TCP check whatever the HTTP check labels say. An invalid value (for example `docktail.cloud.check.kind=udp`) or an unknown `docktail.cloud.*` label is logged as a warning and ignored. `check.path` and `check.expect-status` are ignored when `check.kind=tcp`.

Adding `docktail.cloud.ignore=true` to a container Cloud already monitors reads as that service being removed from the catalog; removing the label brings it back.
