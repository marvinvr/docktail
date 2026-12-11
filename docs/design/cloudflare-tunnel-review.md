# Cloudflare Tunnel: independent review

Review of `feat/cloudflare-tunnel` (PR #132, `git diff 03694f6...HEAD`, head `8f70b54`) against [cloudflare-tunnel.md](cloudflare-tunnel.md) and [cloudflare-tunnel-plan.md](cloudflare-tunnel-plan.md). The design's decisions are taken as given. No code was changed.

## Verdict

The provider is careful where it matters: I found no path that deletes or repoints a DNS record without DockTail's own comment, no tunnel `DELETE`, no way for a failed Docker listing or a transient API error to remove a live route, no token in a log line, and no behaviour change for an install without `CLOUDFLARE_API_TOKEN`. There is no P1 code bug.

The one thing that blocks the merge is evidence: nothing in the repository shows the code has ever met the real Cloudflare API or a real `cloudflared`. Every test runs against a fake written from the same assumptions as the code.

## What was run

| Command | Result |
| --- | --- |
| `timeout 1800 ./e2e-cloudflare.sh` (OrbStack, Docker 29.8.2, macOS) | exit 0, **62 passed, 0 failed** |
| `timeout 900 go test -race ./...` | exit 0, every package `ok` |
| `make docs-generate` | passes (no broken link or anchor) |
| `e2e-cloudflare-live.sh` | **not run**: no credentials here, and none in CI (see P1) |

`FINDING:` lines of the fake e2e, identical locally and in the PR's CI run on `ubuntu-latest`:

- tmpfs token volume KEEPS the token while only the connector container runs
- tmpfs token volume is EMPTIED once every container using it stopped
- a host-networked container REACHES a bridge-attached container (CI: `172.19.0.2`), so it could reach a TCP socket proxy on a bridge

Cloudflare API usage was checked against Cloudflare's published OpenAPI schema (`cloudflare/api-schemas`): `is_deleted` and `per_page` (max 1000) on the tunnel list, `config_src` on create, `name` on the tunnel `PATCH`, `config.ingress` with `originRequest.noTLSVerify` on the configurations `PUT`, the token result as a plain string, `client_id` and `is_pending_reconnect` on connections, `name.exact` and `comment.exact` on DNS records, `per_page` max 50 on zones. All match the code. (The plan's table still says `?name=<hostname>`; the code's `name.exact` is the current form.) A schema says what the API accepts, not how it behaves; that part is P1.

Test coverage: every test name in the plan's table exists. I read the bodies of the ones guarding live routes (`TestTransientErrorKeepsRoutes`, `TestNeverDeletesTunnel`, `TestCloudflareOnlyMode`); the others were matched by name only.

## P1: must fix before merge

### 1. The live suite has never run, and CI shows that as a green check

`.github/workflows/ci.yaml:148-168`, `e2e-cloudflare-live.sh:39-42`

`gh secret list` shows no `CF_E2E_API_TOKEN` / `CF_E2E_ZONE`. The `e2e-cloudflare-live` job on this PR "passes" in 4 seconds; its log is the single line `SKIP: CF_E2E_API_TOKEN and CF_E2E_ZONE are not both set`. Commit `8f70b54` mentions live-script fixes, which suggests local runs, but no result is recorded anywhere.

Failure scenario: everything below is modelled only by `cloudflare/cftest`, so a wrong assumption ships to 2.0 users with all checks green.

- `GET …/configurations` on a tunnel that never had a config returns `200` with `config: null` (`cftest.go:771-808`). If the real API answers `404`, `provider.go:324-328` drops the tunnel cache on every reconcile and the first `PUT` is never sent: no route is ever published.
- The shape the real API echoes for ingress rules, which decides whether `sameRules` is stable (see P2-2).
- A deleted tunnel answers `404` in the fake (`cftest.go:638-645`); the real API may answer `200` with `deleted_at`. The code handles both, only one is exercised.
- The plan's "To confirm" items assigned to live steps 1 to 8: live config reload, `--token-file` with the API's token, rename, account ID from Zone Read alone, `cloudflared` exiting without a token file, the real image reading the `0444` file as uid 65532, `--metrics 127.0.0.1:0`, and whether `cloudflared` exits when its tunnel is deleted.

The user docs state several of these as fact:

- `docs/05-cloudflare.md:66` and `:130`: "routes change without restarting the connector" (source reading only).
- `docs/05-cloudflare.md:107` and `:142`: "Restart `cloudflared` once" (the plan says live step 8 decides whether this sentence stays).
- `docs/05-cloudflare.md:66`: "up to about a minute" (the plan says the docs quote the measured time; nothing was measured).
- `docs/05-cloudflare.md:76-86`: the three permissions are sufficient (proven only by a live run without `CLOUDFLARE_ACCOUNT_ID`).

Fix:

1. Add the two secrets (or run `make e2e-cloudflare-live` once by hand) and paste the result and its `FINDING:` lines into the PR. Update the four doc passages from them.
2. Make a skip visible: emit `::warning::` and a job summary line on skip, and fail the job on `push` to `main` in `marvinvr/docktail` when the secrets are missing, so the suite cannot silently stop running.
3. Do the plan's two manual checks (host reboot and daemon restart with the tmpfs volume; a token from a fresh account without Zero Trust) before the 2.0 tag, or mark both as untested in `docs/05-cloudflare.md`.

## P2: should fix

### 1. API volume grows with every zone the token sees and every Docker event

`cloudflare/provider.go:286-296`, `reconciler/reconciler.go:172-176`

Each reconcile lists the owned records of every visible zone, used or not: `ceil(Z/50) + Z + 2` calls for `Z` zones, plus one lookup per conflicting hostname. Every `start`, `stop`, `die` and `restart` event (`reconciler.go:86-93`) triggers a full reconcile with no coalescing.

Failure scenario: a token with "All zones" in an account with 100 zones costs about 104 calls per reconcile. Recreating a 12-container stack (`docker compose up -d` after an image pull) fires `die`, `stop` and `start` per container, 36 reconciles: about 3700 calls, three times Cloudflare's 1200 requests per 5 minutes. That limit is counted per user, so the user's other automation (Terraform, DNS-01, DDNS) is rate-limited too. At around 300 zones one reconcile no longer fits the 60 second deadline (`provider.go:23`) and the provider never converges. Meanwhile the Tailscale step of every queued event waits behind the Cloudflare step.

Fix: list owned records only in zones that hold a desired hostname or held an owned record at the last full sweep; do the all-zones sweep (the crash-orphan cleanup of step 7) on the first reconcile and then at most every N minutes. Coalesce event-triggered reconciles (a short debounce). Document "limit the token's zones" as a requirement, not a recommendation, until then.

### 2. Nothing checks that an unchanged reconcile sends no `PUT` to the real API

`cloudflare/ingress.go:79-146`, `e2e-cloudflare-live.sh` (no such step)

`TestIngressNoWriteWhenEqual` proves idempotence against the fake's idea of what the API echoes (`{}` for `originRequest`, defaults dropped). If the real API normalises a rule differently (a rewritten `service`, an added default inside `originRequest` that is not zero-valued), `sameRules` is false on every cycle.

Failure scenario: DockTail `PUT`s the configuration every 60 seconds forever. Each `PUT` is a new config version that every connector reloads, the log says "Updated Cloudflare tunnel routes" once a minute, and the "hand-added rule removed" warning becomes noise.

Fix: in the live e2e, read `result.version` from `GET …/configurations`, wait three reconcile intervals with no container change, and require the same version. One route with `https+insecure` and one path route should be present while it waits.

### 3. A transient `docker info` failure at startup turns the provider off for the life of the process

`cloudflare_setup.go:39-66`

`HostIdentity` is called once with a 10 second timeout, and it is the first Docker call DockTail makes (`docker.NewClient` does not ping). On error the engine ID is empty, `cloudflare.New` returns `ErrNoInstance` and `setupCloudflare` returns nil. Nothing retries.

Failure scenario: host boot, `dockerd` or the socket proxy is slow for a few seconds, `CLOUDFLARE_INSTANCE` is not set. DockTail logs one error and runs on. Routes of containers that stop are never removed, new containers are never published, the health output has no `cloudflare` section at all, and each labelled container gets the warning "CLOUDFLARE_API_TOKEN is not set" (`docker/cloudflare.go:384`), which is false. With Tailscale on, nothing ever restarts DockTail.

Fix: distinguish "the call failed" from "the daemon reports no ID". On a failed call, retry (resolve the key lazily on the first reconcile, or retry `HostIdentity` with backoff) or exit non-zero so the restart policy retries. Keep "off with an error" only for an empty ID.

### 4. The pagination path production uses for tunnels is not covered by any test

`cloudflare/client.go:166-175`, `cloudflare/cftest/cftest.go:1144-1150`

Per the OpenAPI schema (`tunnel_result_info`), the tunnel list returns `result_info` with `count`, `page`, `per_page` and `total_count` only, no `total_pages`. The client then uses its "a short page is the last one" fallback. The fake sends `total_pages` on every listing, so that branch never runs in the suite.

Failure scenario: a regression in the fallback truncates the tunnel list at 100. Lookup misses the host's tunnel, DockTail creates a second one with the same key, repoints every CNAME to it and asks for a `cloudflared` restart; the next start finds two matches and stops with "several tunnels carry host key".

Fix: make the fake's tunnel listing omit `total_pages`, as the real one does, and add a test with more than 100 tunnels where the match is on page 2.

## P3: nits

1. **Connector-clone check counts reconciles, not time.** `cloudflare/provider.go:584-597`. Three reconciles can happen within a second during an event burst. A `cloudflared` restart (new `client_id`, old connections still listed) that coincides with `docker compose up` logs the "cloned VM … set CLOUDFLARE_INSTANCE" error. Fix: require the condition for a duration (e.g. three minutes) and ignore connections with `is_pending_reconnect` (`tunnel.go:35`, parsed but unused).
2. **Hardening page is out of date.** `docs/02-security.md:83` says the host-networked connector reaching a bridge address "has not been tested yet". The fake e2e tests it on every CI run and the answer on Linux is yes. State it as fact; the Unix-socket recommendation stays.
3. **"`cloudflared` restart: hostnames drop for seconds" is not true while DockTail is down.** `docs/05-cloudflare.md:133`. Per the e2e finding the volume is emptied when its last container stops, so a connector restart or image update while the DockTail container is stopped leaves it without a token until DockTail is back. One sentence in the table row is enough.
4. **Wrong reason in the label warning.** `docker/cloudflare.go:384` says "CLOUDFLARE_API_TOKEN is not set" whenever the provider is off, also on arm/v7, with an invalid `CLOUDFLARE_INSTANCE` and without an engine ID. Say "the Cloudflare provider is off" and point at the startup log.
5. **Stacked error prefix.** `reconciler/reconciler.go:282` wraps with `cloudflare:` what `cloudflare/provider.go:165-168` already prefixed, in front of the client's own `cloudflare API …`. The health line reads `cloudflare: cloudflare: list zones: cloudflare API GET /zones: …`. Drop one.
6. **`WarnCloudflareLabels` is unused outside tests.** `docker/cloudflare.go:352`. `GetEnabledContainers` calls `checkCloudflareLabels` directly. Remove the exported method or the plan line that names it as the entry point.
7. **Example pins an image without the feature.** `docker-compose.cloudflare.yaml:23` pins `docktail:latest@sha256:a9d68198…`, a digest published before this branch. Until the release bumps it, the example starts a DockTail that ignores `CLOUDFLARE_API_TOKEN` while `cloudflared` restarts forever. Make the bump part of the 2.0 release checklist.
8. **A failed record delete holds back the token file.** `cloudflare/provider.go:347-366`. The plan gates the token only on step 6 (ingress); the code returns from step 7 before writing it, and the `p.ingressApplied` test at `:361` is always true there. After a host reboot (empty tmpfs) one stale owned record whose `DELETE` keeps failing (5xx, or 403 after the token lost DNS Edit on that zone) leaves `cloudflared` without a token and every hostname down, although the ingress is fully applied. Fix: write or check the token file right after step 6, before the removals.
9. **A refused repoint is untested.** `cloudflare/provider.go:517-519`. `TestDNSLookupRejectionAborts` and the rejected-create case cover the other two; a 4xx on the `PATCH` of an owned record drops the route and then lets step 7 delete DockTail's own record. That is the one rejection that ends in a delete, so it deserves a test that pins the behaviour.
10. **Live sweep is looser for records than for tunnels.** `e2e-cloudflare-live.sh`, sweep block before "Building DockTail". Tunnels must match `^docktail-.*-e2e[0-9]+$`; records only need a comment starting with `managed by docktail (e2e`. The plan allows a real zone, so a real host with `CLOUDFLARE_INSTANCE=e2eprod` would lose its records after two hours. Fix: `test("^managed by docktail \\(e2e[0-9]+\\)$")`.

## Outside the ranking: a consequence of the approved design

Not a finding against the implementation, and not a request to reopen the design. Recorded because the docs do not warn about it.

A route missing from one reconcile loses its rule and, in the same call, its CNAME (design: "Removing: rule first, then the CNAME"). That happens on every container restart or recreation, on host boot when DockTail starts before the apps (the first reconcile sees no containers and deletes every record), and when a second container claims the same hostname during a blue-green or scaled rollout ("neither is served"). A resolver that asks during the gap caches the NXDOMAIN for the zone's negative TTL. The live script already works around exactly this (`e2e-cloudflare-live.sh:120-121`: "so no resolver caches its NXDOMAIN"). If it shows up in practice, a grace period before the record delete would address it; for 2.0, one sentence under "Behaviour Over Time" would do.
