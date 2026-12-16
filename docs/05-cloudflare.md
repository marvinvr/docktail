<!--
description: Publish Docker containers on public hostnames through a Cloudflare Tunnel with DockTail: one API token, three labels, a cloudflared container next to DockTail.
nav: Cloudflare Tunnel
title: Cloudflare Tunnel: Public Hostnames for Docker Containers | DockTail
-->

## Cloudflare Tunnel

DockTail can publish a container on a public hostname through a [Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/), next to or instead of Tailscale. Three labels give a container a hostname such as `app.example.com`. DockTail creates and owns one tunnel per host, writes its routes and DNS records, and hands the tunnel token to a `cloudflared` container that carries the traffic. You supply one Cloudflare API token; there is no tunnel ID and no tunnel token to configure. If you already run a tunnel, DockTail can [use that one](#use-an-existing-tunnel) instead and leaves your own routes in it alone.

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

- **Host networking.** The connector reaches backends the way a host `tailscaled` does, so DockTail uses the backend addresses it already computes: the container IP by default, the published port with `docktail.service.direct=false`. A port published on one address (`192.168.1.20:8080:80`) is reached at that address, any other at `127.0.0.1`. An app that itself uses `network_mode: host` must name its listen address in [`docktail.cloudflare.address`](04-labels.md#cloudflare-labels). DockTail's own network setup does not change.
- **Metrics on loopback.** The `cloudflared` image binds its metrics server to `0.0.0.0:20241` by default. With host networking that would put `/metrics` and debug endpoints on the host's LAN address, so the command binds it to `127.0.0.1`. Port `0` picks a free port, so it never collides with a `cloudflared` the host already runs. DockTail does not use it.
- **tmpfs volume.** The token never touches disk, and it is gone after a host reboot, so the connector cannot start before DockTail has reconciled the routes against the new container addresses and written the token again. Only these two containers mount the volume, and the connector mounts it read-only. DockTail writes the token world-readable (`0444`) inside it, so it needs no `chown` and keeps working with `cap_drop: ALL` while the connector (uid `65532`) can read it. See [Hardening](02-security.md#isolating-the-cloudflare-connector).

### API Token

Create a custom token under **My Profile → API Tokens** in the Cloudflare dashboard. These three permissions are all DockTail needs; its live end-to-end test runs with exactly this set and no `CLOUDFLARE_ACCOUNT_ID`:

| Permission | Level | Used for |
| --- | --- | --- |
| Cloudflare Tunnel Edit | Account | Find and create the tunnel, read its token, write its routes. |
| DNS Edit | Zone | Create, repoint and delete the CNAMEs. |
| Zone Read | Zone | Find the zone for a hostname, and the account. |

Limit **Zone Resources** to the zones DockTail may publish under. That zone list is the hostname allowlist: a label asking for a hostname outside it is an error for that route. Cloudflare Tunnel Edit covers every tunnel in the account; Cloudflare offers no narrower permission. DockTail only ever touches the tunnel it identifies as its own, or the one you name in `CLOUDFLARE_TUNNEL`, and never deletes a tunnel.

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
| Tunnel secret rotated | Same tunnel, new token. DockTail notices within 10 minutes, rewrites the token file and logs that `cloudflared` needs one restart. |
| Tunnel deleted in the dashboard | DockTail creates a new one, repoints its DNS records and writes the new token. The running connector keeps retrying the deleted tunnel instead of picking up the new token, so restart `cloudflared` once; DockTail logs this with the restart command (`docker restart cloudflared`). |

### Use An Existing Tunnel

Set `CLOUDFLARE_TUNNEL` to the name or ID of a tunnel you already have, and DockTail adds its routes to that tunnel instead of creating one:

```yaml
environment:
  - CLOUDFLARE_API_TOKEN=${CLOUDFLARE_API_TOKEN}
  - CLOUDFLARE_TUNNEL=home        # name or tunnel ID
```

DockTail never creates, renames or deletes this tunnel. Use the ID if you may rename it.

- **It must be remotely managed** (its routes are edited in the dashboard, not in a `config.yml`). For a locally managed tunnel, or a name or ID the account does not have, the provider reports an error and changes nothing. Migrate a locally managed tunnel to remote management under **Zero Trust → Networks → Tunnels**; DockTail picks it up on the next reconcile.
- **Your routes stay as they are.** DockTail marks its own rules: their path ends in `(docktail-<key>)?`, with the host key from the startup log. The mark is an optional part of the path expression, so it changes nothing about which requests match. DockTail adds, changes and removes only rules with its mark. Every other rule, its order, your catch-all and the tunnel's other settings are written back unchanged. DockTail puts its rules before yours, and adds a `404` catch-all only if the tunnel has none. Leave the mark in place: a rule without it counts as yours.
- **A hostname is served by one side.** If the tunnel already has a rule of yours for a hostname, or the hostname has an A, AAAA or CNAME record of yours, the container's route is a conflict and is not published. To hand the hostname to DockTail, delete both in the dashboard. If you add a rule for a hostname DockTail already serves, DockTail keeps serving it, leaves your rule behind its own, where it has little or no effect, and reports it (`degraded`).
- **A DockTail hostname never reaches your catch-all.** Requests no route matches (a path outside a path-only route, or a container that stopped while its DNS record is still in the [grace period](#routes-and-dns)) get a `404` from a rule DockTail adds for that hostname. DockTail removes it once Cloudflare no longer lists a DNS record that leads the hostname to this tunnel, usually one reconcile after it deleted its own. If the API token can no longer see the zone, the `404` stays; delete it in the dashboard.
- **Wildcard records.** If a wildcard CNAME such as `*.example.com` may already lead to this tunnel, DockTail first answers a new hostname with the `404`, creates its CNAME, and only then adds the route. After the container is gone, the `404` stays for as long as the wildcard exists, because the name would otherwise reach your catch-all. Any covering wildcard CNAME counts, except one to another tunnel. To serve such a hostname yourself, add your own rule for it: DockTail then removes its `404`.
- **One writer per tunnel.** Only one program should change this tunnel's configuration: one DockTail host, and no Terraform or script next to it. Cloudflare replaces the whole configuration on every write and has no conditional write, so when two write in the same moment, one change is lost, possibly a route of yours. DockTail reads right before it writes and checks the result, which makes this rare but cannot prevent it. When it notices such an edit, it logs an error and the state is `degraded` with a `warning` for an hour: check your routes then. Editing your own routes in the dashboard is fine; avoid doing it while containers start or stop. To publish from several hosts, leave `CLOUDFLARE_TUNNEL` unset so that each gets its own tunnel.
- **Keep the host key.** DockTail recognizes its rules by it. If you reinstall Docker, set `CLOUDFLARE_INSTANCE` to the old key, or the old routes become conflicts.

The `cloudflared` container from the [setup](#setup) joins the tunnel as one more connector. Cloudflare sends each request to any connector of a tunnel, so every connector must be able to reach every backend. A connector you already run **on the same host with host networking** can stay, or be removed once DockTail's is connected. One on **another machine** usually cannot reach this host's containers, and requests that land on it fail. DockTail warns when connectors from more than one public IP address share the tunnel for 3 minutes: the state becomes `degraded`, with a `warning` in the [health check](07-reference.md#health-check), and [DockTail Cloud](06-cloud.md#cloudflare-routes) shows it on the tunnel. Machines behind the same public address are not told apart. Your own connectors count as connected too, so `0 connections` no longer tells you that DockTail's `cloudflared` is down.

**Switching.** After setting, changing or removing `CLOUDFLARE_TUNNEL`, DockTail repoints its DNS records and writes the other tunnel's token. Restart `cloudflared` once so it connects there; until then the hostnames do not answer. Even after the restart it can take a few minutes (about two in DockTail's live test). A DNS record is repointed only once the new tunnel holds the rules for it. A hostname the new tunnel already has a rule of yours for is a conflict, and its DNS record stays as it is. DockTail does not clean up the tunnel it leaves: delete its old `docktail-…` tunnel, or its rules in the tunnel it no longer uses, in the dashboard. If you switch back to a tunnel that still has DockTail's old rules, it recognises them by the mark and updates them.

### Routes And DNS

- DockTail owns its tunnel's whole ingress list (in [an existing tunnel](#use-an-existing-tunnel), only its own rules): one rule per hostname and path, path rules first (longest first), then a catch-all that answers `404`. A rule added by hand in the dashboard is removed with a warning.
- Each hostname gets a proxied CNAME to `<tunnel-id>.cfargotunnel.com`, in the zone with the longest matching suffix.
- Every record DockTail creates carries the comment `managed by docktail (<key>)`. DockTail only updates or deletes records with its own key.
- A hostname that already has an A, AAAA or CNAME record without that comment, or with another host's key, is a **conflict**: DockTail leaves the record alone, logs an error for that route and serves the host's other routes. The same hostname and path on two containers is also a conflict, and neither is served. Other record types (MX, TXT, CAA, SRV, …) coexist with the proxied CNAME, so an apex domain that receives mail can be served.
- Adding a route: rule first, then the CNAME (with a [wildcard record](#use-an-existing-tunnel) to an existing tunnel, a `404` first). Removing: rule first, then the CNAME once no route uses the hostname. The CNAME of a removed route is deleted only after a 5-minute grace period, so a container restart or recreation does not take its DNS name away in between.
- Edge TLS and the HTTP-to-HTTPS redirect are zone settings in Cloudflare (SSL/TLS, **Always Use HTTPS**). DockTail does not manage them.
- Backends are HTTP and HTTPS. `https+insecure` skips certificate verification for backends with a self-signed certificate. Raw TCP is not offered: Cloudflare cannot serve it publicly through a tunnel.

To move a hostname to DockTail that you created by hand, delete its DNS record in the dashboard; DockTail creates its own on the next reconcile.

### Cloudflare Access

DockTail does not manage [Cloudflare Access](https://developers.cloudflare.com/cloudflare-one/access-controls/policies/). A hostname DockTail publishes is open to the internet unless an Access application covers it. If your apps are not meant for everyone, create **one wildcard Access application** (`*.example.com`) in Zero Trust **before** you label the first container, so a new route is never open by accident. Add an application for a single hostname (or a bypass policy) for the apps you want public.

### Behaviour Over Time

| Event | What happens |
| --- | --- |
| First start | DockTail creates the tunnel, writes the routes, then the token and the CNAMEs. `cloudflared` restarts until the token exists, then connects: about a minute, mostly Docker's restart backoff. |
| Container starts, stops or changes labels | The route is added or removed on the next reconcile, a couple of seconds after the Docker events (a burst such as `docker compose up` is one reconcile). DockTail writes the change through the API; the running connector applies it without a restart. A removed route's CNAME goes after a 5-minute grace period. |
| DockTail restart or update | Public traffic is not interrupted. DockTail finds its tunnel and reconciles. |
| DockTail shutdown | Routes and CNAMEs stay. A container that stops while DockTail is down keeps its route until DockTail is back. |
| `cloudflared` restart or update | Hostnames drop for the seconds it takes to reconnect. Update it by pulling its image. While DockTail is stopped, the tmpfs volume loses the token as soon as no container uses it, so a restarted connector then waits for DockTail to be back. |
| Docker daemon restart | The connector stops with the daemon. If the tmpfs volume is emptied with it, the connector waits for the token as after a reboot. |
| Host reboot | The token is gone with the tmpfs volume. DockTail reconciles, writes it, and the connector connects. |
| API token loses a zone | Routes already published in it keep serving and follow their containers; the state is `degraded`. DockTail cannot change their DNS records, and new hostnames in that zone are refused. |
| Cloudflare API unreachable or refusing (a missing permission, a rate limit) | Existing routes keep serving; nothing is removed because of an API error. Changes are retried every reconcile, and the [health check](07-reference.md#health-check) reports `healthy, with errors`. |
| `cloudflared` not running | DockTail sees a tunnel without connections and logs a warning. |
| Host decommissioned, or an app moved while its old host is off | The old host's routes and CNAMEs stay, and the hostname is a conflict on any other host. Delete the old tunnel and its records in the Cloudflare dashboard. |

### Leaked Tunnel Token

Anyone with the tunnel token can run a connector for your tunnel. Delete the tunnel in the Cloudflare dashboard (**Zero Trust → Networks → Tunnels**); DockTail creates a new one, repoints the DNS records, and writes the new token. Then restart `cloudflared` once (DockTail logs the command): the running connector keeps retrying the deleted tunnel and does not pick up the new token on its own. Rotating the tunnel secret is not enough: DockTail picks up the new token within 10 minutes, but connectors that are already connected stay connected after a rotation.

This is for the tunnel DockTail created. With [`CLOUDFLARE_TUNNEL`](#use-an-existing-tunnel) DockTail does not create a replacement: create a new tunnel yourself, set up your own routes in it and point `CLOUDFLARE_TUNNEL` at it.

### DockTail Cloud

With [DockTail Cloud](06-cloud.md#cloudflare-routes) connected, containers published through Cloudflare are monitored as services, also when they have no Tailscale labels. DockTail reports their hostnames, why a route is not served, and the tunnel's state. It never sends the tunnel token or the API token.

### Without Tailscale

`TAILSCALE_ENABLED=false` runs DockTail for Cloudflare alone: no `tailscaled` socket mount, no socket wait at startup, no socket watchdog, no Tailscale part in the health check, and no Tailscale cleanup on shutdown. Containers with `docktail.service.*` and `docktail.funnel.*` labels are then not published on the tailnet. With both Tailscale and the Cloudflare token off, DockTail starts and logs a warning that it publishes nothing.

### Limits

- **amd64 and arm64 only.** `cloudflare/cloudflared` is not published for 32-bit ARM. DockTail still ships arm/v7, but with `CLOUDFLARE_API_TOKEN` set there it logs a warning and leaves the Cloudflare provider off.
- **HTTP and HTTPS only**, no TCP or UDP.
- **One tunnel per host**, its own or [an existing one](#use-an-existing-tunnel). In [Docker Swarm](02-platforms.md#docker-swarm), run DockTail and `cloudflared` as `global` services.
- **Routes stay while DockTail is down**, see [Behaviour Over Time](#behaviour-over-time).
- **No wildcard hostnames**, and no Cloudflare Access, WAF or zone settings: those stay in the dashboard.

Known limits, mostly of [an existing tunnel](#use-an-existing-tunnel):

- **Mark in a rule of yours.** A hand-written rule whose path ends in exactly DockTail's mark, `(docktail-<key>)?`, counts as DockTail's and can be changed or removed.
- **Dashboard edits during a write.** Cloudflare has no conditional write, so an edit saved in the moment DockTail writes can be lost: keep to one writer.
- **DNS record taken over mid-reconcile.** If you take over a DockTail record (new comment and target) between DockTail's listing and its write a moment later, DockTail can still overwrite or delete it.
- **Connectors on other machines behind the same public IP.** DockTail cannot tell them apart and does not warn; requests that land there fail or reach whatever listens on that address and port.

### Troubleshooting

- `docktail health` (see [Health Check](07-reference.md#health-check)) shows the provider's state, tunnel name, connector connections and route count. The full status is in the health file's `cloudflare` section.
- `0 connections` means `cloudflared` is not connected: check its logs, and that it mounts the same volume.
- A route missing from the dashboard is logged at warning or error level with the container and the reason: an invalid label, a hostname outside the token's zones, or a conflicting DNS record.
- `CLOUDFLARE_API_TOKEN is not set` next to a container name: the container has `docktail.cloudflare.enable=true` but the provider is off.
- `did you mean docktail.cloudflare.*`: the container uses `docktail.cloud.hostname` or `docktail.cloud.enable`, which belong to [DockTail Cloud](06-cloud.md#docktail-cloud) and do nothing.
