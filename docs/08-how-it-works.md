<!--
description: How DockTail reconciles Docker containers with Tailscale Services and Cloudflare Tunnel routes: the event-driven loop, direct container IP proxying and host networking.
title: How DockTail Works: Docker to Tailscale Reconciliation
-->

## How It Works

DockTail is a reconciliation loop between Docker and Tailscale.

```text
Docker container labels
        |
        v
DockTail watches Docker events
        |
        v
DockTail parses service and Funnel config
        |
        v
DockTail resolves the backend IP and port
        |
        v
Tailscale CLI advertises services and Funnels
        |
        v
Tailnet clients access container services
```

### Reconciliation Flow

1. DockTail monitors Docker events for container starts and stops.
2. It extracts service configuration from container labels. If several containers claim the same service name and port, that endpoint is frozen in its current state and an error is logged; see [Service Name Conflicts Between Containers](04-labels.md#service-name-conflicts-between-containers).
3. It resolves the backend destination from Docker network settings or published ports.
4. It generates Tailscale service configuration pointing to that backend.
5. If OAuth or API key credentials are configured, it creates service definitions through the Tailscale API and keeps their tags and descriptions in sync with the labels; manual edits to either are overwritten. This runs before any new service is advertised, matching Tailscale's documented order: define the Service first, then advertise a host for it.
6. It executes the Tailscale CLI to advertise services and Funnels. The port 80 listener of the [HTTP-to-HTTPS redirect](04-labels.md#http-to-https-redirect), which every HTTPS service gets by default, is an exception: the CLI cannot configure redirects, so DockTail writes it to `tailscaled`'s Serve configuration through the local Tailscale socket (the LocalAPI the CLI itself uses), changing nothing else in that configuration. It uses the same way to remove Funnels and to [record which ones are its own](07-reference.md#cleanup-behavior).
7. If `DELETE_UNUSED_SERVICES` is enabled, it deletes tailnet service definitions that no host is registered for anymore.
8. With `CLOUDFLARE_API_TOKEN` set, it reconciles the host's [Cloudflare Tunnel](05-cloudflare.md#cloudflare-tunnel) in the same cycle: DNS records first, then the tunnel's routes, then the removal of records no route uses. Tailscale and Cloudflare run independently, so a failure in one never holds back the other, and a failed Docker listing never reaches Cloudflare as an empty route list. `TAILSCALE_ENABLED=false` skips the Tailscale steps.
9. It periodically reconciles state so container IP changes are handled automatically. It also compares matching desired services with the local `AdvertiseServices` preferences and restores missing advertisements, including services left drained after interrupted cleanup; see [Cleanup Behavior](07-reference.md#cleanup-behavior).

### Networking Model

Direct mode is the default. DockTail reaches containers through their Docker network IPs, so application containers do not need published host ports.

When `docktail.service.direct=false`, DockTail uses Docker published port bindings instead. In that mode, the target port must be published to the host. This is also the reliable path when host `tailscaled` cannot reach container IPs, which is common with [rootless Docker](02-installation.md#rootless-docker).

The backend address comes from the active port binding, for services and Funnel alike:

| Published as | Backend |
| --- | --- |
| `8080:80` (all interfaces) | `127.0.0.1:8080` |
| `127.0.0.1:8080:80` | `127.0.0.1:8080` |
| `192.168.1.20:8080:80` | `192.168.1.20:8080` |
| IPv6 only, such as `[::1]:8080:80`, or not published | None. DockTail logs a warning and does not expose the port. |

If a port has several bindings, DockTail prefers all interfaces, then loopback, then a specific address. Before 1.9.1 it always used `127.0.0.1`, which could reach another program listening on the same port number.

TCP forwards hide the tailnet client address by default: the backend sees tailscaled. Set `docktail.service.proxy-protocol` to `1` or `2` so Tailscale prepends a PROXY protocol header. The backend must accept that header; HTTP/HTTPS services cannot use it.

Containers using `network_mode: host` are served on `127.0.0.1` (IPv4, to avoid dual-stack `localhost`→`::1` refusals). The local health check probes them from wherever the agent runs: directly via `127.0.0.1` when the agent shares the host's network namespace, or via the agent's docker-network gateway (the host's bridge address) when the agent runs in its own container. Containers using `network_mode: none` cannot use direct mode.

The `cloudflared` connector runs with host networking like a host `tailscaled`, so Cloudflare routes use the same backend addresses: the container IP in direct mode, the published port otherwise (at `127.0.0.1`, or at the one address it is published on). Unlike Tailscale services, they can also use a port published on IPv6 only. For a container with `network_mode: host`, the [`docktail.cloudflare.address`](04-labels.md#cloudflare-labels) label says where the app listens.
