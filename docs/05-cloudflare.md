<!--
description: Publish Docker containers on public hostnames through a Cloudflare Tunnel with DockTail: one API token, three labels, a cloudflared container next to DockTail.
nav: Cloudflare Tunnel
title: Cloudflare Tunnel: Public Hostnames for Docker Containers | DockTail
-->

## Cloudflare Tunnel

DockTail can publish a container on a public hostname through a [Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/), next to or instead of Tailscale. Three labels give a container a hostname such as `app.example.com`. DockTail creates and owns one tunnel per host, writes its routes and DNS records, and hands the tunnel token to a `cloudflared` container that carries the traffic. You supply one Cloudflare API token; there is no tunnel ID and no tunnel token to configure.

Without `CLOUDFLARE_API_TOKEN` none of this runs: no Cloudflare code, no API call, and no existing label or variable changes meaning.

### What Runs Where

- **DockTail** reads `docktail.cloudflare.*` labels, finds or creates the host's tunnel through the Cloudflare API, writes one ingress rule per hostname, creates a proxied CNAME for each hostname, and writes the tunnel token to a shared volume. It never sees a request.
- **`cloudflared`** runs as its own container with host networking. It reads the token from the volume and serves the routes DockTail configured. It has no Docker socket, no API token and no DockTail environment.
- A DockTail update, restart or crash does not touch public traffic: the connector keeps serving the last routes.

### Setup

1. [Create an API token](#api-token), limited to the zones DockTail may publish under.
2. If the apps are not meant for everyone, [create a wildcard Cloudflare Access application](#cloudflare-access) for the zone first.
3. Add the `cloudflared` service and the token volume to your Compose file:

```yaml
services:
  docktail:
    image: ghcr.io/marvinvr/docktail:latest
    restart: unless-stopped
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
      - /var/run/tailscale:/var/run/tailscale        # omit without Tailscale
      - cloudflare-token:/run/docktail-cloudflare
    environment:
      - TAILSCALE_OAUTH_CLIENT_ID=${TAILSCALE_OAUTH_CLIENT_ID}          # omit without Tailscale
      - TAILSCALE_OAUTH_CLIENT_SECRET=${TAILSCALE_OAUTH_CLIENT_SECRET}  # omit without Tailscale
      # - TAILSCALE_ENABLED=false                                       # Cloudflare only
      - CLOUDFLARE_API_TOKEN=${CLOUDFLARE_API_TOKEN}

  cloudflared:
    image: cloudflare/cloudflared:latest
    command: tunnel --no-autoupdate --metrics 127.0.0.1:0 run --token-file /run/docktail-cloudflare/token
    restart: unless-stopped
    network_mode: host
    volumes:
      - cloudflare-token:/run/docktail-cloudflare:ro

volumes:
  cloudflare-token:
    driver_opts:
      type: tmpfs
      device: tmpfs
```

4. Label the apps:

```yaml
labels:
  - "docktail.cloudflare.enable=true"
  - "docktail.cloudflare.hostname=app.example.com"
  - "docktail.cloudflare.port=80"
```

A complete file with an example app is [`docker-compose.cloudflare.yaml`](https://github.com/marvinvr/docktail/blob/main/docker-compose.cloudflare.yaml). All labels, the numbered form for several hostnames and path routes are under [Cloudflare Labels](04-labels.md#cloudflare-labels); more Compose snippets are in [Examples](05-examples.md#cloudflare-tunnel-alone).

On first start, DockTail creates the tunnel, writes the routes and DNS records, and only then writes the token. Until the token exists, `cloudflared` exits and Docker restarts it, so the first connection waits for Docker's restart backoff: about a minute (73 seconds from DockTail's start to the first answer in DockTail's live test). After that, DockTail changes routes through the Cloudflare API while the connector keeps running, and the connector applies them without a restart.

Why the Compose file looks like this:

- **Host networking.** The connector reaches backends the way a host `tailscaled` does, so DockTail uses the backend addresses it already computes: the container IP by default, `127.0.0.1` and the published port with `docktail.service.direct=false`. DockTail's own network setup does not change.
- **Metrics on loopback.** The `cloudflared` image binds its metrics server to `0.0.0.0:20241` by default. With host networking that would put `/metrics` and debug endpoints on the host's LAN address, so the command binds it to `127.0.0.1`. Port `0` picks a free port, so it never collides with a `cloudflared` the host already runs. DockTail does not use it.
- **tmpfs volume.** The token never touches disk, and it is gone after a host reboot, so the connector cannot start before DockTail has reconciled the routes against the new container addresses and written the token again. Only these two containers mount the volume, and the connector mounts it read-only. DockTail writes the token world-readable (`0444`) inside it, so it needs no `chown` and keeps working with `cap_drop: ALL` while the connector (uid `65532`) can read it. See [Hardening](02-security.md#isolating-the-cloudflare-connector).

### API Token

Create a custom token under **My Profile → API Tokens** in the Cloudflare dashboard. These three permissions are all DockTail needs; its live end-to-end test runs with exactly this set and no `CLOUDFLARE_ACCOUNT_ID`:

| Permission | Level | Used for |
| --- | --- | --- |
| Cloudflare Tunnel Edit | Account | Find and create the tunnel, read its token, write its routes. |
| DNS Edit | Zone | Create, repoint and delete the CNAMEs. |
| Zone Read | Zone | Find the zone for a hostname, and the account. |

Limit **Zone Resources** to the zones DockTail may publish under. That zone list is the hostname allowlist: a label asking for a hostname outside it is an error for that route. Cloudflare Tunnel Edit covers every tunnel in the account; Cloudflare offers no narrower permission. DockTail only ever touches the tunnel it identifies as its own and never deletes a tunnel.

DockTail finds the account from the zones the token can see. Set `CLOUDFLARE_ACCOUNT_ID` only when they belong to more than one account. The same token works on every host; each host gets its own tunnel.

`CLOUDFLARE_API_TOKEN_FILE` (or `FILE__CLOUDFLARE_API_TOKEN`) reads the token from a file, as for the [Tailscale credentials](07-reference.md#environment-variables).

### Tunnel Identity

DockTail keeps no local state; Cloudflare is the source of truth. It recognizes its tunnel by a **host key**: the first 8 hex characters of the SHA-256 of the Docker engine ID. `dockerd` keeps that ID across updates, restarts, container recreation and reboots, so the key does too, and it does not depend on the host name. The key is printed in every startup log line `Cloudflare Tunnel enabled` (`host_key`).

The tunnel is named `docktail-<hostname>-<key>`, for example `docktail-nas-3f9a1c2e`. The host name part is only for reading the dashboard. On every start DockTail looks the key up among the account's tunnels that are not deleted: no match creates the tunnel, one match is used, and several stop the Cloudflare provider with an error listing them. DockTail creates the tunnel with its configuration managed remotely, so the routes it writes through the API are the ones the connector serves.

`CLOUDFLARE_INSTANCE` replaces the derived key (1 to 32 lowercase letters and digits).

| Situation | Result |
| --- | --- |
| Update, restart, recreation, reboot | Same tunnel. |
| Host renamed | Same tunnel. DockTail renames it to the new host name. |
| Two hosts with the same host name | Different keys, different tunnels. |
| API token rotated | Same tunnel; it belongs to the account. |
| Cloned VM, or two DockTail instances on one host | Same key, so both write the same tunnel. DockTail logs an error while a second connector stays connected. Set `CLOUDFLARE_INSTANCE` on one of them. |
| Docker reinstalled (new engine ID) | New tunnel. Set `CLOUDFLARE_INSTANCE` to the old key from an earlier startup log to keep the old one. |
| Engine ID unreadable: `docker info` refused (a [socket proxy](02-security.md#read-only-socket-proxy) without `INFO=1`), or the daemon reports no ID | The provider stays off with an error until `CLOUDFLARE_INSTANCE` is set. |
| `docker info` fails at startup (Docker or the socket proxy still starting) | The provider waits and retries on later reconciles, backing off up to every 5 minutes, and starts once the engine ID is readable. The health check shows it as `starting` meanwhile. |
| Tunnel deleted in the dashboard | DockTail creates a new one, repoints its DNS records and writes the new token. The running connector keeps retrying the deleted tunnel instead of picking up the new token, so restart `cloudflared` once; DockTail logs this with the restart command (`docker restart cloudflared`). |

### Routes And DNS

- DockTail owns its tunnel's whole ingress list: one rule per hostname and path, path rules first (longest first), then a catch-all that answers `404`. A rule added by hand in the dashboard is removed with a warning.
- Each hostname gets a proxied CNAME to `<tunnel-id>.cfargotunnel.com`, in the zone with the longest matching suffix.
- Every record DockTail creates carries the comment `managed by docktail (<key>)`. DockTail only updates or deletes records with its own key.
- A hostname that already has an A, AAAA or CNAME record without that comment, or with another host's key, is a **conflict**: DockTail leaves the record alone, logs an error for that route and serves the host's other routes. The same hostname and path on two containers is also a conflict, and neither is served. Other record types (MX, TXT, CAA, SRV, …) coexist with the proxied CNAME, so an apex domain that receives mail can be served.
- Adding a route: CNAME first, then the rule. Removing: rule first, then the CNAME once no rule uses the hostname. The CNAME of a removed route is deleted only after a 5-minute grace period, so a container restart or recreation does not take its DNS name away in between.
- Edge TLS and the HTTP-to-HTTPS redirect are zone settings in Cloudflare (SSL/TLS, **Always Use HTTPS**). DockTail does not manage them.
- Backends are HTTP and HTTPS. `https+insecure` skips certificate verification for backends with a self-signed certificate. Raw TCP is not offered: Cloudflare cannot serve it publicly through a tunnel.

To move a hostname to DockTail that you created by hand, delete its DNS record in the dashboard; DockTail creates its own on the next reconcile.

### Cloudflare Access

DockTail does not manage [Cloudflare Access](https://developers.cloudflare.com/cloudflare-one/access-controls/policies/). A hostname DockTail publishes is open to the internet unless an Access application covers it. If your apps are not meant for everyone, create **one wildcard Access application** (`*.example.com`) in Zero Trust **before** you label the first container, so a new route is never open by accident. Add an application for a single hostname (or a bypass policy) for the apps you want public.

### Behaviour Over Time

| Event | What happens |
| --- | --- |
| First start | DockTail creates the tunnel, writes routes and CNAMEs, then the token. `cloudflared` restarts until the token exists, then connects: about a minute, mostly Docker's restart backoff. |
| Container starts, stops or changes labels | The route is added or removed on the next reconcile, a couple of seconds after the Docker events (a burst such as `docker compose up` is one reconcile). DockTail writes the change through the API; the running connector applies it without a restart. A removed route's CNAME goes after a 5-minute grace period. |
| DockTail restart or update | Public traffic is not interrupted. DockTail finds its tunnel and reconciles. |
| DockTail shutdown | Routes and CNAMEs stay. A container that stops while DockTail is down keeps its route until DockTail is back. |
| `cloudflared` restart or update | Hostnames drop for the seconds it takes to reconnect. Update it by pulling its image. While DockTail is stopped, the tmpfs volume loses the token as soon as no container uses it, so a restarted connector then waits for DockTail to be back. |
| Docker daemon restart | The connector stops with the daemon. If the tmpfs volume is emptied with it, the connector waits for the token as after a reboot. |
| Host reboot | The token is gone with the tmpfs volume. DockTail reconciles, writes it, and the connector connects. |
| Cloudflare API unreachable | Existing routes keep serving; nothing is removed because of an API error. Changes are retried every reconcile, and the [health check](07-reference.md#health-check) reports `healthy, with errors`. |
| `cloudflared` not running | DockTail sees a tunnel without connections and logs a warning. |
| Host decommissioned, or an app moved while its old host is off | The old host's routes and CNAMEs stay, and the hostname is a conflict on any other host. Delete the old tunnel and its records in the Cloudflare dashboard. |

### Leaked Tunnel Token

Anyone with the tunnel token can run a connector for your tunnel. Delete the tunnel in the Cloudflare dashboard (**Zero Trust → Networks → Tunnels**); DockTail creates a new one, repoints the DNS records, and writes the new token. Then restart `cloudflared` once (DockTail logs the command): the running connector keeps retrying the deleted tunnel and does not pick up the new token on its own. Rotating the tunnel secret is not enough: connectors that are already connected stay connected after a rotation.

### DockTail Cloud

With [DockTail Cloud](06-cloud.md#cloudflare-routes) connected, containers published through Cloudflare are monitored as services, also when they have no Tailscale labels. DockTail reports their hostnames, why a route is not served, and the tunnel's state. It never sends the tunnel token or the API token.

### Without Tailscale

`TAILSCALE_ENABLED=false` runs DockTail for Cloudflare alone: no `tailscaled` socket mount, no socket wait at startup, no socket watchdog, no Tailscale part in the health check, and no Tailscale cleanup on shutdown. Containers with `docktail.service.*` and `docktail.funnel.*` labels are then not published on the tailnet. With both Tailscale and the Cloudflare token off, DockTail starts and logs a warning that it publishes nothing.

### Limits

- **amd64 and arm64 only.** `cloudflare/cloudflared` is not published for 32-bit ARM. DockTail still ships arm/v7, but with `CLOUDFLARE_API_TOKEN` set there it logs a warning and leaves the Cloudflare provider off.
- **HTTP and HTTPS only**, no TCP or UDP.
- **One tunnel per host.** In [Docker Swarm](02-platforms.md#docker-swarm), run DockTail and `cloudflared` as `global` services.
- **Routes stay while DockTail is down**, see [Behaviour Over Time](#behaviour-over-time).
- **No wildcard hostnames**, and no Cloudflare Access, WAF or zone settings: those stay in the dashboard.

### Troubleshooting

- `docktail health` (see [Health Check](07-reference.md#health-check)) shows the provider's state, tunnel name, connector connections and route count. The full status is in the health file's `cloudflare` section.
- `0 connections` means `cloudflared` is not connected: check its logs, and that it mounts the same volume.
- A route missing from the dashboard is logged at warning or error level with the container and the reason: an invalid label, a hostname outside the token's zones, or a conflicting DNS record.
- `CLOUDFLARE_API_TOKEN is not set` next to a container name: the container has `docktail.cloudflare.enable=true` but the provider is off.
- `did you mean docktail.cloudflare.*`: the container uses `docktail.cloud.hostname` or `docktail.cloud.enable`, which belong to [DockTail Cloud](06-cloud.md#docktail-cloud) and do nothing.
