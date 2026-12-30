# Test Containers

This directory contains test nginx containers for demonstrating DockTail functionality.

## Contents

- **nginx-web1/** - Test nginx instance 1 (exposed as `svc:web1` on port 443)
- **nginx-web2/** - Test nginx instance 2 (exposed as `svc:web2` on port 8443)

## Configuration

Both containers:
- Accept ANY hostname (configured with `server_name _`)
- Display instance information and container details
- Generate hostname files on startup
- Serve on container port 80

## Usage

These are referenced in the root `docker-compose.dev.yaml` and serve as examples for:
- Port publishing requirements
- Label configuration
- Multi-instance service setup

## Cloudflare Tunnel

- **fakecloudflare/** - The fake Cloudflare API used by `e2e-cloudflare.sh`. It serves
  `cloudflare/cftest` (the same fake the unit tests use) on port 8080: the API
  under `/client/v4` and test hooks under `/_fake`:

  | Hook | Effect |
  | --- | --- |
  | `GET /_fake/state` | Zones, tunnels (with config, token, connections) and DNS records. |
  | `GET /_fake/requests`, `DELETE /_fake/requests` | The API request log; clear it. |
  | `POST /_fake/reset` | Back to the start zones; `{"requests_only":true}` clears only the log. |
  | `POST /_fake/fail` | `{"mode":"down"}` drops connections, `{"mode":"hang"}` never answers, `{"status":503,"count":2,"method":"GET","path":"/dns_records","query":"name.exact"}` fails matching requests; `{"mode":"up"}` clears. |
  | `POST /_fake/seed` | Adds `zones`, `tunnels` and `records`. |
  | `DELETE /_fake/tunnels/{id}` | Deletes a tunnel as the dashboard would (not logged as an API request). |
  | `POST /_fake/connections` | `{"tunnel_id":"…","client_ids":["a","b"]}` sets connector connections. |

  Configured with `FAKE_CF_TOKEN` and `FAKE_CF_ZONES` (`name:account,…`).

Two scripts at the repository root drive it:

- `./e2e-cloudflare.sh` (`make e2e-cloudflare`): DockTail against the fake, with a
  `busybox` stand-in for `cloudflared`. Needs Docker, `curl` and `jq`; no credentials.
- `./e2e-cloudflare-live.sh` (`make e2e-cloudflare-live`): DockTail and the real
  `cloudflared` against the real API. Needs `CF_E2E_API_TOKEN` (Cloudflare Tunnel
  Edit on the account, DNS Edit and Zone Read on the zone) and `CF_E2E_ZONE`; prints
  `SKIP` and exits 0 without them. It only creates `dt-e2e<run>-*` hostnames and
  `docktail-*-e2e<run>` and `adopt*-e2e<run>` tunnels, and deletes them on exit.

Lines starting with `FINDING:` record platform behaviour the design asked to confirm;
they never fail a run. `EDGE:` lines (also in the job summary) are what Cloudflare's edge
answered while the backend or the connector was stopped; the final status of each is
asserted. The Cloudflare Access redirect is tested only when the token also has Access Edit
on the account.
