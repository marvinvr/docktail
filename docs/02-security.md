<!--
description: Harden DockTail: what Docker socket access means, running it behind a read-only socket proxy, dropping container privileges, and isolating the Cloudflare Tunnel connector.
title: Hardening DockTail: Docker Socket Proxy and Privileges
-->

## Hardening

DockTail needs two sockets (one with `TAILSCALE_ENABLED=false`), and both are powerful. This section says what they grant and how to narrow it. None of it is required, and none of it is covered by DockTail's automated tests; what DockTail needs is taken from its source.

### The Docker Socket

Every example mounts `/var/run/docker.sock:ro`. The `:ro` flag makes the bind mount read-only, which does not matter for a socket: it does not stop anyone from connecting to it, and a connection gets the full Docker API — start, exec, create privileged containers. Treat access to the Docker socket as root on the host.

DockTail itself only reads from it: it lists and inspects containers and follows container events, and with [DockTail Cloud](06-cloud.md#docktail-cloud) on it also reads engine info and version, one-shot container stats, and log tails. It never creates, starts, stops or execs anything. To make that a guarantee rather than a property of the code, put a read-only proxy in front of the socket.

### Read-Only Socket Proxy

[`tecnativa/docker-socket-proxy`](https://github.com/Tecnativa/docker-socket-proxy) allows only the API sections you enable and, with `POST=0` (its default), only `GET` and `HEAD` requests. DockTail needs `CONTAINERS` on top of the sections the proxy allows by default (`EVENTS`, `PING`, `VERSION`), and `INFO` as well when DockTail Cloud or [Cloudflare Tunnel](05-cloudflare.md#tunnel-identity) is on (or set `CLOUDFLARE_INSTANCE` instead):

```yaml
services:
  docker-socket-proxy:
    image: tecnativa/docker-socket-proxy:latest
    restart: unless-stopped
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
    environment:
      - CONTAINERS=1 # list, inspect, stats, logs
      - INFO=1       # DockTail Cloud and Cloudflare Tunnel: engine ID, host name and specs
      - EVENTS=1     # default; container start/stop/die/restart/oom/health events
      - PING=1       # default; API version negotiation
      - VERSION=1    # default
      - POST=0       # default; read-only
    networks:
      - docker-api

  docktail:
    image: ghcr.io/marvinvr/docktail:latest
    restart: unless-stopped
    depends_on:
      - docker-socket-proxy
    volumes:
      - /var/run/tailscale:/var/run/tailscale
    environment:
      - DOCKER_HOST=tcp://docker-socket-proxy:2375
      - TAILSCALE_OAUTH_CLIENT_ID=${TAILSCALE_OAUTH_CLIENT_ID}
      - TAILSCALE_OAUTH_CLIENT_SECRET=${TAILSCALE_OAUTH_CLIENT_SECRET}
    networks:
      - default    # outbound: the Tailscale API and DockTail Cloud
      - docker-api

networks:
  docker-api:
    internal: true
```

- Keep the proxy on an `internal` network that only DockTail joins, and never publish port 2375: anyone who can reach it can read what DockTail reads. DockTail itself also stays on a normal network, since it calls the Tailscale API (and DockTail Cloud) over the internet.
- Read-only is not the same as harmless. `CONTAINERS=1` allows every `GET` under `/containers`: inspecting any container (including environment variables that may hold other apps' secrets), reading its logs, and downloading files from it through the archive and export endpoints.
- If the proxy closes the event stream, DockTail logs `Docker event stream error` and reconnects after five seconds; the periodic reconcile covers anything that changed in between.

### Container Privileges

The image runs DockTail as root. It needs no Linux capabilities for its own work — it talks to Unix sockets (or the proxy above), reads files, and runs the `tailscale` CLI against `tailscaled`'s socket — so you can drop them all and block privilege escalation:

```yaml
services:
  docktail:
    image: ghcr.io/marvinvr/docktail:latest
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
```

Dropping `CAP_DAC_OVERRIDE` also makes root subject to ordinary file permission bits. Credential files loaded through `*_FILE` or `FILE__*` must then be owned by root or readable by everyone inside the container; Docker Swarm secrets are, by default. A `0600` file owned by your own user, bind-mounted from the host, is not, and DockTail exits at startup when it cannot read it.

### Isolating The Cloudflare Connector

The [Cloudflare Tunnel](05-cloudflare.md#cloudflare-tunnel) setup splits the work so the process that faces the internet holds as little as possible:

- **Connector isolation.** `cloudflared` gets no Docker socket, no API token and no DockTail environment, only read access to the tunnel token. DockTail never sees a request, and keeps its read-only Docker access.
- **Token volume.** The tunnel token lives on a `tmpfs` volume that only DockTail and `cloudflared` mount, the connector read-only. The token never touches disk and is gone after a reboot. DockTail writes the file world-readable (`0444`) because the volume is the boundary: it needs no `chown`, so DockTail keeps `cap_drop: ALL` and the connector (uid `65532`) can still read it. Do not mount the volume into any other container. If the token leaks, delete the tunnel ([Leaked Tunnel Token](05-cloudflare.md#leaked-tunnel-token)).
- **Socket proxy on a Unix socket.** The connector runs with host networking, so it can reach a socket proxy's address on a Docker bridge network (DockTail's end-to-end tests confirm this on Linux), and through a TCP proxy read every container's environment. Cloudflare users should therefore run a socket proxy that serves a **Unix socket on a volume shared only with DockTail** (a proxy that can listen on a Unix socket instead of a TCP port), and set `DOCKER_HOST=unix:///path/on/that/volume.sock`, rather than the TCP proxy above.
- **API token scope.** Give the API token only [the three permissions DockTail needs](05-cloudflare.md#api-token), and limit its zones to the ones DockTail may publish under: that zone list is the hostname allowlist. Cloudflare Tunnel Edit covers every tunnel in the account, and Cloudflare offers nothing narrower, so a dedicated account for DockTail's zones limits what a leaked API token can reach.
- **Metrics.** The documented `cloudflared` command binds the connector's metrics and debug server to `127.0.0.1`. Without `--metrics 127.0.0.1:0`, host networking puts it on the host's LAN address.

