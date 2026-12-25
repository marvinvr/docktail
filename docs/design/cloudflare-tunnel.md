# DockTail with Cloudflare Tunnel: connector container

For the OSS DockTail codebase. No code was changed.

A container gets a public Cloudflare hostname from three labels. DockTail creates and owns one tunnel per host, writes its routes and DNS records, and hands the tunnel token to a `cloudflared` container that carries the traffic. The user supplies one API token.

Claims marked **(S)** were read in the cloudflared source (2026.12.0), **(D)** are stated in Cloudflare's docs, **(R)** come from a registry query, **(U)** are unverified. **(L)** were confirmed by the live e2e against the real Cloudflare API and `cloudflared` (CI run 48796154698, 2026-12-11), **(E)** by the e2e against the fake API on Linux. Unmarked statements describe the design.

## Setup

1. Create a Cloudflare API token (permissions under [Auth](#auth)), limited to the zones DockTail may publish under.
2. Use this Compose file.
3. Add labels to the apps.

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

There is no tunnel ID and no tunnel token to configure, unless the user wants an [existing tunnel](#adopting-an-existing-tunnel).

## Labels

Cloudflare is a sibling namespace, `docktail.cloudflare.*`, shaped like `docktail.funnel.*`. No existing label changes.

| Label | Required | Default | Description |
| --- | --- | --- | --- |
| `docktail.cloudflare.enable` | Yes | - | Publish this container through the host's tunnel. |
| `docktail.cloudflare.hostname` | Yes | - | Full public hostname, e.g. `app.example.com`. Its zone must be visible to the API token. |
| `docktail.cloudflare.port` | Yes | - | Backend container port. No fallback to `docktail.service.port`. |
| `docktail.cloudflare.protocol` | No | `https` for port `443`, else `http` | `http`, `https` or `https+insecure`. |
| `docktail.cloudflare.path` | No | all paths | Only route requests under this path prefix. Ingress paths are regular expressions matched unanchored **(S)**; DockTail regex-escapes the prefix and writes it as `^/<escaped prefix>(/|$)`, so `/api.v1` matches only that literal path. |

`docktail.service.direct` and `docktail.service.network` decide how the backend is reached, as they already do for Funnel.

Cloudflare alone:

```yaml
labels:
  - "docktail.cloudflare.enable=true"
  - "docktail.cloudflare.hostname=app.example.com"
  - "docktail.cloudflare.port=80"
```

Tailscale alone: unchanged from today.

Both on one container (private on the tailnet, public on Cloudflare):

```yaml
labels:
  - "docktail.service.enable=true"
  - "docktail.service.name=app"
  - "docktail.service.port=80"
  - "docktail.cloudflare.enable=true"
  - "docktail.cloudflare.hostname=app.example.com"
  - "docktail.cloudflare.port=80"
```

More hostnames on one container use the numbered form: `docktail.cloudflare.1.hostname`, `docktail.cloudflare.1.port`.

A bad Cloudflare label skips only that route, never the container's Tailscale service. Cloudflare labels without `CLOUDFLARE_API_TOKEN` produce one warning per container. The parser warns on `docktail.cloud.hostname` and `docktail.cloud.enable`, the likely typo against the Cloud namespace.

## Where cloudflared runs

`cloudflared` runs as its own container, declared in the user's Compose file. DockTail creates the tunnel, fetches its token and writes it to the shared volume. DockTail never sees a request.

- **Restarts.** A DockTail update, crash or Tailscale socket-loss exit does not touch public traffic. The connector keeps serving the last written routes.
- **Socket isolation.** The process that faces the internet has no Docker socket, no API token and no DockTail environment. DockTail keeps its read-only Docker access and still works behind a read-only socket proxy. The host-networked connector can reach a socket proxy's bridge address **(E)**; a proxy that serves a Unix socket on a volume shared only with DockTail is out of its reach (see Platforms).
- **Updates.** `cloudflared` is updated by pulling its image.
- **Networking.** With `network_mode: host` the connector reaches backends exactly like host `tailscaled` does, so DockTail uses the addresses it already computes. DockTail's own network setup does not change.
- **Metrics.** The official image binds its metrics server to `0.0.0.0:20241` by default **(S)**. With host networking that would put `/metrics`, `/config` and pprof on the host's LAN address, so the command binds it to loopback. Port `0` picks a free port, so it never collides with a `cloudflared` the host already runs. DockTail does not use the metrics server; it reads the connector's state from the Cloudflare API.
- **Architectures.** `cloudflare/cloudflared` is published for amd64 and arm64 only **(R)**. DockTail still ships arm/v7, but Cloudflare support needs amd64 or arm64. On arm/v7 with `CLOUDFLARE_API_TOKEN` set, DockTail logs a warning at startup and leaves the Cloudflare provider off.

Setup: one more service and one volume.

The volume is tmpfs. The token never touches disk, and it is gone after a host reboot, so the connector cannot start before DockTail has reconciled the routes against the new container addresses and written the token again. Only these two containers mount the volume, and the connector mounts it read-only. The volume is the boundary, so DockTail writes the token world-readable (`0444`) and needs no `chown`. That keeps the documented hardening intact: DockTail runs with `cap_drop: ALL`, and the connector (uid `65532` **(S)**) can still read the file.

## Tunnel identity

- **Host key:** the first 8 hex characters of the SHA-256 of the Docker engine ID. `dockerd` persists that ID, so the key survives DockTail updates, restarts, container recreation and reboots, and does not depend on the hostname.
- **Tunnel name:** `docktail-<hostname>-<key>`, e.g. `docktail-nas-3f9a1c2e`. The hostname part is for reading the dashboard; only the key identifies the tunnel.
- **Lookup:** on every start DockTail lists the account's tunnels with `is_deleted=false` (the list includes deleted tunnels otherwise **(D)**) and matches the key. No match: create it. One match: use it. Several: the Cloudflare provider stops with an error listing them.
- **Creation:** DockTail creates the tunnel with `config_src: "cloudflare"`. The default, `local`, ignores routes pushed through the API **(D)**.
- **Token:** DockTail reads the tunnel token from the tunnel token endpoint **(D)**, on create, on every start and every 10 minutes (a rotated secret changes it), and rewrites the file when it changed.
- **No local state.** Cloudflare is the source of truth. DockTail stays stateless.
- **Override:** `CLOUDFLARE_INSTANCE` replaces the derived key.

| Situation | Result |
| --- | --- |
| Update, restart, recreation, reboot | Same tunnel. |
| Host renamed | Same tunnel. DockTail renames it to the new hostname. |
| Two hosts with the same hostname | Different keys, different tunnels. |
| API token rotated | Same tunnel; it belongs to the account. |
| Cloned VM, or two DockTail instances on one host | Same key, so both write the same tunnel. DockTail logs an error when a second connector stays connected. Fix: set `CLOUDFLARE_INSTANCE` on one. |
| Docker reinstalled (new engine ID) | New tunnel. Set `CLOUDFLARE_INSTANCE` to the old key (printed in every startup log) to keep the old one. |
| Engine ID unreadable (socket proxy without `INFO=1`) | The provider requires `CLOUDFLARE_INSTANCE`. |
| Tunnel deleted, or its token leaked and the tunnel deleted on purpose | DockTail recreates it, repoints its DNS records and writes the new token. The running connector keeps retrying the old tunnel instead of exiting **(L)**, so `cloudflared` must be restarted once. DockTail logs that, with the command. |

DockTail never deletes a tunnel.

**Leaked tunnel token.** Delete the tunnel in the Cloudflare dashboard; DockTail recreates it as above. Rotating the tunnel secret is not enough: connectors that are already connected stay connected after a rotation **(D)**.

## Adopting an existing tunnel

`CLOUDFLARE_TUNNEL=<name or ID>` makes DockTail serve its routes through a tunnel the user already has. Unset, nothing in this section applies.

- **Lookup.** By ID, else by exact name, among the account's live tunnels. Not found, or locally managed (`config_src: local`): the provider is in error with the hint to migrate, changes nothing and looks again on every reconcile. DockTail never creates, renames or deletes the tunnel.
- **Whose rule: the model.**
  1. The rule says so itself: the path expression of every rule DockTail writes ends in `(docktail-<key>)?`, an optional group that changes nothing about what matches. Rule and owner are one string in one write; a rule without the mark is foreign and never touched.
  2. The comment on a DNS record says who owns that record, and nothing about rules.
  3. Order: read DNS, write the rules and read them back, then create or repoint records. No record is touched for a route that turns out to be a conflict, so there is nothing to roll back.
  4. Every hostname with a marked rule or an own record that leads here ends in a 404 for all paths. That 404 goes only when the API, asked by name in a later reconcile, lists no record that leads here; the answer to a DELETE proves nothing.
  5. All of this is derived from what is read in each reconcile, nothing is remembered: after a crash at any point, the next reconcile sees the same facts and finishes.
- **Conflicts.** A hostname with a foreign rule and no marked one is blocked as `dns_conflict` (or `dns_other_host` when another DockTail's record is there). No new code on the wire. With a marked rule as well, someone added theirs later: DockTail's keeps serving, the other stays behind it and is reported (`degraded`).
- **Writing.** Foreign rules and all other settings are carried as raw JSON, so fields DockTail does not know survive. Own rules go first, then the foreign ones in their order; the 404 is added only without a catch-all. Read, write, read back; up to 3 writes when it changed in between. The API has no conditional write: a gap in the configuration version shows that another edit came between read and write, and is logged and a warning (`degraded`) for an hour.
- **When to write.** Only if the own rules are missing, wrong or out of order, or stand behind a foreign rule that would answer first (a wildcard, or a rule for every hostname). "Own rules are at the very top" is not the test: two DockTail hosts on one tunnel would then move each other's rules on every reconcile.
- **Connectors.** DockTail's `cloudflared` joins with the tunnel's token. Several connectors are normal here, so the duplicate-connector error is off. Instead, connectors at more than one `origin_ip` for 3 minutes are a warning: state `degraded`, `warning` in the health file, and `last_error` with the prefix `warning:` on the wire (no protocol change; the addresses are only logged locally). DockTail cannot tell which connector is its own, so machines behind one address are not noticed.
- **One writer per adopted tunnel.** Without a conditional write, two writers can lose each other's changes. DockTail documents and reports this and has no coordination.
- **Switching** tunnels repoints the records and rewrites the token; `cloudflared` needs one restart. Rules left in the tunnel DockTail no longer uses stay there.

## Routes and DNS

These rules are for the host's own tunnel; DNS and conflicts work the same in an adopted one.

- DockTail owns its tunnel's whole ingress list: one rule per hostname and path, path rules first (longest first), then the 404 catch-all. A rule added by hand in the dashboard is removed with a warning.
- Each hostname gets a proxied CNAME to `<tunnel-id>.cfargotunnel.com`, in the zone with the longest matching suffix.
- Every record DockTail creates carries the comment `managed by docktail (<key>)`. DockTail only updates or deletes records with its own key.
- A hostname that already has a record without that comment, or with another host's key, is a conflict: DockTail leaves the record alone and logs an error for that route. The same hostname and path on two containers is also a conflict, and neither is served.
- Adding a route: rule first, then the CNAME. Removing: rule first, then the CNAME once no other rule uses the hostname.
- A name the visible zone delegates through NS records belongs to a zone the token does not see (`zone_not_visible`), whatever the parent zone holds at it. A route installed earlier keeps serving.
- One tunnel per host. The same API token works on every host.
- Edge TLS and HTTP-to-HTTPS redirect are Cloudflare zone settings. DockTail does not manage them.
- Backends are HTTP and HTTPS. Raw TCP is not offered: Cloudflare cannot serve it publicly through a tunnel.

## Auth

| Variable | Default | Description |
| --- | --- | --- |
| `CLOUDFLARE_API_TOKEN` | - | Turns the Cloudflare provider on. Also `CLOUDFLARE_API_TOKEN_FILE`. |
| `CLOUDFLARE_ACCOUNT_ID` | derived from the zones | Only when the token sees zones of more than one account. |
| `CLOUDFLARE_INSTANCE` | derived from the engine ID | Host key override. |
| `CLOUDFLARE_TUNNEL` | - | Name or ID of an existing tunnel to adopt. |
| `CLOUDFLARE_TUNNEL_TOKEN_PATH` | `/run/docktail-cloudflare/token` | Where the tunnel token is written. |
| `TAILSCALE_ENABLED` | `true` | `false` runs DockTail without Tailscale: no socket wait, watchdog or socket health check. |

API token permissions:

| Permission | Level | Used for |
| --- | --- | --- |
| Cloudflare Tunnel Edit | Account | Find and create the tunnel, read its token, write its routes. |
| DNS Edit | Zone | Create, repoint and delete the CNAMEs. |
| Zone Read | Zone | Find the zone for a hostname, and the account. |

The token's zone list is the hostname allowlist: a label asking for a hostname outside it fails at the API. Cloudflare Tunnel Edit covers every tunnel in the account; Cloudflare's docs list no narrower permission.

Cloudflare Access is not managed by DockTail. The docs tell users to create one wildcard Access application (`*.example.com`) before publishing the first hostname, so a new route is never open by accident.

## Behaviour over time

| Event | What happens |
| --- | --- |
| First start | DockTail creates the tunnel, writes the routes, then the token and the CNAMEs. `cloudflared` restarts until the file exists, then connects. Docker's restart backoff delays that by about a minute (73 s measured) **(L)**. |
| Container starts, stops or changes labels | The route is added or removed on the next reconcile. The running connector picks it up without a restart **(L)**. |
| DockTail restart or update | Public traffic is not interrupted. DockTail finds its tunnel and reconciles. |
| DockTail shutdown | Routes and CNAMEs stay. A container that stops while DockTail is down keeps its route until DockTail is back. |
| `cloudflared` restart or update | Hostnames drop for the seconds it takes to reconnect. |
| Docker daemon restart or upgrade | The connector stops with the daemon. If the tmpfs volume is emptied with it (see Still to confirm), the connector waits for the token as after a reboot. |
| Host reboot | The token is gone with the tmpfs volume. DockTail reconciles, writes it, and the connector connects. |
| Cloudflare API unreachable | Existing routes keep serving. Changes are retried every reconcile. Health reports "healthy, with errors". |
| `cloudflared` not running | DockTail sees a tunnel without connections and logs it. |
| Host decommissioned, or an app moved while its old host is off | The old host's routes and CNAMEs stay, and the hostname is a conflict on any other host. The user deletes the old tunnel and its records in the Cloudflare dashboard. |

## Platforms

The connector is a plain container next to DockTail, so the setup is the same Compose snippet everywhere Docker runs on Linux. The exceptions:

| Platform | Notes |
| --- | --- |
| Linux with Compose (Debian, Ubuntu, Alpine, Synology, ...) | The Compose file above. |
| Unraid | Two containers from templates, no Compose by default. The DockTail template gets a Cloudflare section, the `cloudflared` container uses host networking and the same volume. |
| TrueNAS SCALE | The DockTail catalog app needs the connector built in as a second container (catalog PR). |
| macOS, Windows (Docker Desktop) | Host networking must be enabled in Docker Desktop, as for the Tailscale sidecar. |
| Swarm | One tunnel per node: DockTail and `cloudflared` as `global` services. |
| Rootless Docker | Host networking is the rootless network namespace, so backends must be reached by published ports **(U)**. |
| Raspberry Pi 32-bit (arm/v7) | Not supported, see Architectures. |

**Socket proxy.** A host-networked connector can reach a socket proxy's bridge address **(E)**, and through a TCP proxy read every container's environment. So the hardening page recommends a socket proxy that serves a Unix socket on a volume shared only with DockTail for Cloudflare users.

## Existing installs

Without `CLOUDFLARE_API_TOKEN` nothing changes: no Cloudflare code runs and no API call is made. No label, default or environment variable changes meaning. Tailscale stays on by default.

## DockTail Cloud

With DockTail Cloud connected, the agent reports the tunnel and its routes, so Cloud can probe the public hostnames and say which layer is broken.

- **Routes belong to a service.** A route whose container port already has a Tailscale service is reported on that service. Every other port becomes a **Cloudflare-only service** with the key `<container>:cloudflare:<port>` and no service name, so a container published through Cloudflare alone is a service, not plain inventory: it gets the normal local check, Docker events, incidents and alerts. The key uses the labelled port, so it survives recreation. A Funnel-only entry has no target port and no local check, so a route to the same port gets its own service.
- **Route state.** The provider keeps a result per route: served, or why not (`dns_conflict`, `dns_other_host`, `duplicate_route`, `zone_not_visible`, `dns_rejected`). Cloud never probes a blocked route, because its hostname may belong to someone else. A failed reconcile keeps the last result, since the tunnel keeps serving it. A route without a result yet is left out instead of being reported as served.
- **Tunnel state.** Every snapshot carries the tunnel's name, state, connection count, route count and last error. Tunnel ID, account ID, token and backend URL of a route stay on the host; IDs are cut out of the error text.
- **After a restart**, snapshots count as partial until the routes were applied once, for 10 minutes at most. A full one would tell Cloud that every route is gone.
- While the provider is off, or with `docktail.cloud.ignore=true`, a container with only Cloudflare labels stays in the container inventory.

## Confirmed

The design rested on these; Cloudflare's docs do not state them outright. Confirmed by the live e2e **(L)** (CI run 48796154698) or the fake e2e **(E)**:

- A running connector applies a new tunnel configuration without a restart **(L)**.
- The token from the tunnel token endpoint works with `--token-file` **(L)**.
- A tmpfs named volume is kept while one of the two containers still runs, and emptied once both are stopped **(E)**.
- `cloudflared` does not exit when its tunnel is deleted: it keeps retrying, so the manual restart in the identity table stays **(L)**.
- Ingress `path` matching: unanchored regular expressions **(S)**; the escaped prefix matches only the literal path on the real connector **(L)**.
- A tunnel can be renamed through the API **(L)**.
- The account ID can be read from the zone list with only Zone Read; the three documented permissions are enough **(L)**.
- `cloudflared` exits when the token file is missing, so the restart policy retries **(L)**.
- The `cloudflared` image (uid `65532`) reads the `0444` file through the read-only tmpfs volume, with DockTail on `cap_drop: ALL` **(L)**.
- The host-networked connector can reach a bridge-attached container's address, so a TCP socket proxy on a bridge is in its reach **(E)**.
- `--metrics 127.0.0.1:0` starts on a free port, bound to loopback only **(L)**.
- DNS records can be filtered by comment through the API **(L)**.
- The first-start delay from Docker's restart backoff: 73 seconds from DockTail's start to the first answer **(L)**.
- Idle reconciles leave the tunnel configuration version unchanged: no `PUT` per reconcile **(L)**.

What the edge answers while something is down, which DockTail Cloud's public probe classifies by (CI runs 49772175882, 49774245680 and 49776293472) **(L)**:

| Situation | Answer |
| --- | --- |
| Connector stopped cleanly | `530`, body `error code: 1033`, within 3 seconds; `502` before that |
| Connector killed | `502` for up to about a minute (51 to 60 seconds observed), then `530` / `1033` |
| Container running, port closed | `502` at once, body `error code: 502` |
| Container stopped, rule still there (DockTail down or between reconciles) | `502`, either at once or only after the first request hung for over 30 seconds (2 of 3 runs) |
| Container stopped, rule removed by DockTail | `404` from the tunnel's catch-all |
| Connector stopped, file in Cloudflare's cache | `200` with `cf-cache-status: HIT`: the cache hides the outage |

## Still to confirm

Manual, once, before the 2.0 release:

- A tmpfs named volume is emptied by a host reboot and by a Docker daemon restart (on a Linux host).
- A fresh account with no Zero Trust setup can create tunnels through the API (run the live e2e with a token from a new account).

## Decisions

1. **Routes while DockTail is down: stay live** (decided 2026-12-11). DockTail updates do not interrupt public traffic. Accepted trade-off: a container that stops while DockTail is down keeps a public route to an address Docker may reuse, until DockTail is back and reconciles.
2. **Version: ships as DockTail 2.0** (decided 2026-12-11). The old `2.0.0-cloud.*` prerelease tags were deleted, so 2.0 is free.

## Open

- DockTail is "featured by Tailscale": whether to check with Tailscale before that badge sits next to Cloudflare instructions.
