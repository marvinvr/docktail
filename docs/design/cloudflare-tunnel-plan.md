# Cloudflare Tunnel: implementation and test plan

Implements [cloudflare-tunnel.md](cloudflare-tunnel.md) (approved, not reopened here). Two work packages, built in parallel in this worktree on `feat/cloudflare-tunnel`.

## 1. Implementation

### Rules for both agents

- Each file has exactly one owner (lists below). Never edit a file you do not own; ask for the change instead.
- Commit by explicit path only: `git add <paths>` then `git commit -- <paths>` (the index is shared, so a plain `git commit` would take the other agent's staged files). Never `-A` / `.`. No pushes to `main`.
- `go build ./...` can fail on the other agent's half-written file. Check your own packages with `go build ./<pkg>/...` and `go vet ./<pkg>/...`.
- No new Go modules: the Cloudflare client is `net/http` + `encoding/json`. Nobody touches `go.mod` / `go.sum`.
- `cloud/proto` and the Tailscale packages (`tailscale/`) are not touched by either package. (Reporting to DockTail Cloud came later; see [DockTail Cloud](cloudflare-tunnel.md#docktail-cloud) in the design.)
- Do not run e2e scripts, Compose or the binary unless Marvin asks. Unit tests are written, not run on your own initiative.

### Shared contract

Package A creates `cloudflare/api.go` with exactly this content as its first action, together with stubs of `New` and `HostKey` in `cloudflare/provider.go` that return `errors.New("not implemented")`, so Package B compiles from minute one. B never edits either file.

```go
// Package cloudflare publishes containers through one Cloudflare Tunnel per
// host. It imports nothing from this module: the caller hands it finished
// routes and the host's identity.
package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/rs/zerolog"
)

const (
	DefaultAPIBaseURL = "https://api.cloudflare.com/client/v4"
	DefaultTokenPath  = "/run/docktail-cloudflare/token"
)

// ErrNoInstance: no host key can be derived (no CLOUDFLARE_INSTANCE and no
// Docker engine ID).
var ErrNoInstance = errors.New("cloudflare: the Docker engine ID is unreadable; set CLOUDFLARE_INSTANCE")

// Route is one public hostname (and optional path prefix) served by one
// container. The caller has validated the labels and resolved the backend.
type Route struct {
	ContainerID   string // short ID, logs only
	ContainerName string // logs and conflict messages
	Hostname      string // lowercase FQDN, no trailing dot, no wildcard
	Path          string // "" = all paths; else a literal prefix: leading "/", no trailing "/"
	Service       string // origin URL as cloudflared takes it: "http://172.18.0.5:80", "https://127.0.0.1:8443"
	NoTLSVerify   bool   // protocol https+insecure
	CloudIgnored  bool   // docktail.cloud.ignore: its problems stay out of Status.PublicError
}

// Config is everything the provider needs. Only APIToken is required, plus
// one of Instance and EngineID.
type Config struct {
	APIToken   string
	AccountID  string // CLOUDFLARE_ACCOUNT_ID; "" = derive from the visible zones
	Instance   string // CLOUDFLARE_INSTANCE; "" = derive the key from EngineID
	EngineID   string // Docker engine ID; "" when unreadable
	Hostname   string // Docker host name, for the tunnel name only; may be ""
	TokenPath  string // "" = DefaultTokenPath
	APIBaseURL string // "" = DefaultAPIBaseURL
	HTTPClient *http.Client // nil = a client with a 30s timeout
	Logger     zerolog.Logger
}

// Provider states, as reported by Status.
const (
	StateStarting = "starting" // no reconcile finished yet
	StateOK       = "ok"       // last reconcile applied every route
	StateDegraded = "degraded" // tunnel fine, at least one route in error (conflict, zone not visible)
	StateError    = "error"    // tunnel, account or API problem: nothing could be applied
)

// Status is a snapshot for the health file. Safe to call concurrently with
// Reconcile.
type Status struct {
	State         string
	Key           string // host key
	TunnelID      string
	TunnelName    string
	Connections   int // connector connections Cloudflare reports; 0 = cloudflared not running
	Routes        int // routes currently in the ingress list
	LastError     string
	LastSuccessAt time.Time
}

// Provider reconciles the host's tunnel against the desired routes.
type Provider interface {
	// Reconcile makes Cloudflare match routes: tunnel lookup/create (first
	// call, and again after the tunnel disappeared), CNAMEs, ingress, token
	// file, connection check. routes may be empty: every rule and every owned
	// CNAME is then removed, the tunnel and the token file stay.
	//
	// It detects conflicts itself (foreign DNS record, another host's key,
	// the same hostname+path twice in routes) and skips only the routes
	// involved. It returns nil when everything was applied, else the joined
	// errors. Only a conflict or a missing zone drops a route; any other API
	// failure aborts the call before anything is removed, so a route that is
	// serving keeps serving. All API work happens here, never in New, so an
	// unreachable API is retried on the next call. One call is bounded: it
	// stops at the first transport error and after 60 seconds at most.
	Reconcile(ctx context.Context, routes []Route) error
	Status() Status
}

// New validates the config locally and makes no API call. It returns
// ErrNoInstance when neither Instance nor EngineID is set.
//
//	func New(cfg Config) (Provider, error)
//
// HostKey returns instance when set, else the first 8 hex characters of
// SHA-256(engineID). instance must match ^[a-z0-9]{1,32}$ (no hyphen: the key is the
// part of the tunnel name after the last hyphen).
//
//	func HostKey(engineID, instance string) (string, error)
```

Both functions live in `cloudflare/provider.go` with exactly those signatures.

Fixed strings both sides rely on:

| What | Value |
| --- | --- |
| Tunnel name | `docktail-<hostname>-<key>`; `docktail-<key>` when the hostname is empty. A tunnel matches when its name starts with `docktail-` and the part after the last `-` equals the key. Keys never contain a hyphen. |
| DNS comment | `managed by docktail (<key>)` |
| CNAME target | `<tunnel-id>.cfargotunnel.com`, proxied |
| Path rule | `^` + `regexp.QuoteMeta(path)` + `(/|$)` |
| Catch-all | `{"service": "http_status:404"}` |
| Token file | mode `0444`, written via temp file + rename in the same directory |
| Test-only env | `CLOUDFLARE_API_URL` overrides the API base URL. Listed in the reference as "for testing", nowhere else. |

### Package A: `cloudflare` provider, fake API, e2e, CI

**Owns:** `cloudflare/**` (including `cloudflare/cftest/**`), `test/fakecloudflare/**`, `e2e-cloudflare.sh`, `docker-compose.e2e-cloudflare.yaml`, `e2e-cloudflare-live.sh`, `docker-compose.e2e-cloudflare-live.yaml`, `.github/workflows/ci.yaml`, `Makefile`, `test/README.md`.

Files:

| File | Content |
| --- | --- |
| `cloudflare/api.go` | The contract above. |
| `cloudflare/client.go` | HTTP client: bearer token, JSON envelope (`success`, `errors`, `result`, `result_info`), pagination, typed `apiError` with status code, request counting hook for tests. |
| `cloudflare/tunnel.go` | Account resolution, lookup, create, rename, token, connections. |
| `cloudflare/ingress.go` | Pure functions: desired rules from routes, ordering, diff against the current config. |
| `cloudflare/dns.go` | Zone matching, CNAME create/repoint/delete, ownership. |
| `cloudflare/tokenfile.go` | Token file write and "is it still there" check. |
| `cloudflare/provider.go` | `New`, `HostKey`, `Reconcile`, `Status`. |
| `cloudflare/cftest/` | The fake Cloudflare API as an `http.Handler` (non-test package, stdlib only). |
| `test/fakecloudflare/main.go`, `Dockerfile` | Serves `cftest` on `:8080` plus the `/_fake/*` admin routes. |

API calls (check each against Cloudflare's API reference while building; the fake implements the same shapes):

| Step | Call |
| --- | --- |
| Zones and account | `GET /zones?per_page=50&page=N`; each zone carries `account.id`. |
| Lookup | `GET /accounts/{acct}/cfd_tunnel?is_deleted=false&per_page=100&page=N`, matched client-side by key. |
| Create | `POST /accounts/{acct}/cfd_tunnel` with `{"name": ..., "config_src": "cloudflare"}`. |
| Rename | `PATCH /accounts/{acct}/cfd_tunnel/{id}` with `{"name": ...}`. |
| Token | `GET /accounts/{acct}/cfd_tunnel/{id}/token`. |
| Tunnel state | `GET /accounts/{acct}/cfd_tunnel/{id}` (`connections`, `deleted_at`). |
| Ingress | `GET` / `PUT /accounts/{acct}/cfd_tunnel/{id}/configurations` with `{"config": {"ingress": [...]}}`. `https+insecure` is `"originRequest": {"noTLSVerify": true}` on the rule. |
| DNS | `GET /zones/{zone}/dns_records?comment.exact=...`, `GET ...?name=<hostname>`, `POST`, `PATCH`, `DELETE /zones/{zone}/dns_records/{id}`. |

`Reconcile`, in this order:

1. **Account** (cached after success). List zones. `AccountID` set: use it and keep only its zones. Unset: one distinct account in the zone list is used; none or several is a provider error naming the accounts and `CLOUDFLARE_ACCOUNT_ID`.
2. **Tunnel** (cached after success; cache dropped when a tunnel call returns 404 or the tunnel reports `deleted_at`). No match: create, log the key and name. One match: use it, and rename when the name differs from the desired one. Several: provider error listing them, nothing else runs. After a recreation, log at error level that `cloudflared` must be restarted once, with `docker restart <container>` in the message.
3. **Token.** Fetched once per process and after every tunnel (re)creation.
4. **Desired set.** Drop both sides of every duplicate hostname+path (error naming both containers). Pick each hostname's zone by longest suffix on a label boundary; no zone is a route error.
5. **DNS, adds first.** Per zone in use, list the records with our comment; per desired hostname, look up existing records by name. No record: create the CNAME. Our comment, other target: repoint. Any record without our comment or with another key: conflict, the route is dropped, the record untouched. Any other failure in this step (5xx, 429, timeout) ends the reconcile here with an error: steps 6 to 8 do not run, so no rule and no record is removed because of a transient error.
6. **Ingress.** Rules for the surviving routes: path rules first, longest path first (ties by hostname, then path), then hostname-only rules by hostname, then the catch-all. `GET` the current config; `PUT` only when it differs. A current rule that is not ours to keep is removed and logged as a warning.
7. **DNS, removals.** Delete every record carrying our comment whose hostname has no rule in the list just applied. Runs over every zone visible in step 1, so a record orphaned by a crash between steps 6 and 7 is still found. Skipped when step 6 failed.
8. **Token file.** Written only once step 6 has succeeded in this process (first start: routes before token). Every later call checks that the file exists with the cached content and rewrites it when not; no API call for that.
9. **Connections.** From the tunnel state: zero connections logs a warning once per state change. More than one distinct `client_id` on three reconciles in a row logs an error naming `CLOUDFLARE_INSTANCE`, once until it clears.

The whole call runs under a 60 second deadline (within the caller's context) and returns on the first transport error, so a hung API cannot stall the reconcile loop past the health budget.

State: `error` when steps 1 to 3, 6, or a non-conflict failure in step 5 occur, `degraded` when only routes failed, `ok` otherwise. The provider never deletes a tunnel and makes no call outside `Reconcile`.

### Package B: labels, config, wiring, docs

**Owns:** `types/types.go`, `docker/**`, `reconciler/**`, `health/**`, `main.go`, `main_test.go`, `startup_test.go`, new root files `cloudflare_setup.go` and `cloudflare_setup_test.go` (package `main`), `docker-compose.cloudflare.yaml`, `.env.example`, `README.md`, `docs/*.md`, `docs/guides/**`, `.github/dockerhub/README.md`. Not `docs/design/**`.

**Labels** (`types/types.go` constants, `docker/cloudflare.go` parser, `docker/cloudflare_test.go`):

- `func (c *Client) GetCloudflareRoutes(ctx context.Context) ([]cloudflare.Route, error)`: lists running containers, takes those with `docktail.cloudflare.enable=true`, inspects each, and returns one route per complete definition. It is separate from `GetEnabledContainers` on purpose: `isManagedContainer`, `parseContainer` and `ContainerService` stay as they are, so a Cloudflare label error cannot drop a Tailscale service and a Cloudflare-only container stays plain inventory for Cloud.
- Unnumbered form: `hostname`, `port`, `protocol`, `path`. Numbered form: `docktail.cloudflare.N.hostname|port|protocol|path`, each index independent. `enable` exists only unnumbered and gates both forms.
- Validation per route; a failure logs a warning and skips that route only: hostname (lowercased, valid DNS name, no scheme, no wildcard, no trailing dot), port (1 to 65535, no fallback to `docktail.service.port`), protocol (`http`, `https`, `https+insecure`; default `https` for port 443, else `http`), path (must start with `/`; trailing `/` trimmed; `/` and empty mean all paths).
- Backend: `resolveDestPort` with the container's `docktail.service.direct` / `docktail.service.network`, giving `Service = <scheme>://<ip>:<port>`.
- `enable=true` with no complete route: one warning.
- Typo hint, on every container regardless of provider state, once per container ID: `docktail.cloud.hostname` or `docktail.cloud.enable` present logs "did you mean docktail.cloudflare.*".
- `func (c *Client) WarnCloudflareLabels(ctx context.Context)`: used when the provider is off; logs one warning per container that has `docktail.cloudflare.enable=true` ("CLOUDFLARE_API_TOKEN is not set"), deduplicated by container ID. Called from `GetEnabledContainers`' existing list loop through a `SetCloudflareEnabled(bool)` switch, so it costs no extra Docker call.

**Config** (`cloudflare_setup.go`): `func setupCloudflare(ctx context.Context, dc *docker.Client, goarch string) cloudflare.Provider` reads `CLOUDFLARE_API_TOKEN` (through `getSecretEnv`, so `_FILE` and `FILE__` work), `CLOUDFLARE_ACCOUNT_ID`, `CLOUDFLARE_INSTANCE`, `CLOUDFLARE_TUNNEL_TOKEN_PATH`, `CLOUDFLARE_API_URL`; returns nil when the token is unset (no Docker or API call made for Cloudflare). `goarch == "arm"`: warning, nil. `EngineID` unreadable and no instance: error log naming `CLOUDFLARE_INSTANCE`, nil. Otherwise logs the key at startup and returns the provider.

**Reconciler:**

- `SetCloudflare(p cloudflare.Provider, routes func(context.Context) ([]cloudflare.Route, error))` and `SetTailscaleEnabled(bool)` (default true).
- `reconcile` runs both providers independently and joins their errors: container list (failure is `ErrListContainers`, as today), then Tailscale when enabled, then Cloudflare when set. A Tailscale error no longer returns before Cloudflare runs, and the reverse. Only a failed Docker list is wrapped as `ErrListContainers`; a Cloudflare error never is, so it yields "healthy, with errors" and never "unhealthy".
- When the routes function fails (Docker list error), the provider is not called for that cycle: a failed listing must never look like an empty route list, which would remove every route. The error is wrapped as `ErrListContainers`.
- `Observer.OnReconcile` is called as today: when the Tailscale step succeeded, or Tailscale is disabled.

**`main.go`, `TAILSCALE_ENABLED=false`** gates all of these: `logCredentialWarnings` and the `DELETE_UNUSED_SERVICES` warning, `healthTracker.SetTailscaleProbe`, `WaitForSocket`, `DetectVersionMismatch`, `WarnIfSocketMissing`, the socket watchdog, `rec.SetTailscaleEnabled(false)`, the shutdown `CleanupAllServices`, and the client given to `cloud.NewCollector` (pass an untyped `nil` `tailnetSource`, not a nil `*tailscale.Client`). With Tailscale off and no Cloudflare token, DockTail starts and logs one warning that nothing is published. Shutdown makes no Cloudflare call: routes stay.

**Health:** `Status.Cloudflare *Cloudflare` (`state`, `key`, `tunnel_id`, `tunnel_name`, `connections`, `routes`, `last_error`), filled from `Provider.Status()` through `SetCloudflareSource`. The summary gains `; cloudflare <state> (<tunnel name>, N connections, N routes)` only when the provider is on; existing summaries are byte-identical without it. Cloudflare never decides the verdict.

**Examples and docs:**

| File | Change |
| --- | --- |
| `docker-compose.cloudflare.yaml` | The design's Compose file with an example app; Tailscale lines marked optional. |
| `.env.example` | `CLOUDFLARE_*` and `TAILSCALE_ENABLED`. |
| `docs/05-cloudflare.md` (new, `/docs/cloudflare/`) | Setup, API token permissions, tunnel identity table, routes and DNS, behaviour over time, leaked token, the Access wildcard advice, limits (HTTP/HTTPS only, routes stay while DockTail is down). |
| `docs/04-labels.md` | `docktail.cloudflare.*` table, numbered form, path semantics. |
| `docs/05-examples.md` | Cloudflare alone, both on one container, two hostnames, path route. |
| `docs/07-reference.md` | Environment variables, file-backed token, health output, `CLOUDFLARE_API_URL` (testing). |
| `docs/02-security.md` | Connector isolation, tmpfs token volume and `0444`, socket proxy on a Unix socket shared only with DockTail, API token scope. |
| `docs/02-platforms.md` | The design's platform table, arm/v7 not supported. |
| `docs/00-overview.md`, `01-quick-start.md`, `02-installation.md`, `08-how-it-works.md`, `README.md`, `.github/dockerhub/README.md` | Short mention and link; README keeps one example. |

Every page keeps its `description:` header; cross-links use the `NN-name.md#anchor` form so `docsgen` passes.

## 2. Test plan

### Fake Cloudflare API (`cloudflare/cftest`, Package A)

One implementation, two uses: wrapped in `httptest.NewServer` by unit tests, and served by `test/fakecloudflare` in the Docker e2e. It keeps zones, tunnels (with `deleted_at`, `config_src`, connections), configurations, DNS records (with comments) and a request log in memory. It honours `is_deleted`, `comment.exact`, `name`, pagination and bearer tokens, and rejects what the real API rejects (duplicate tunnel name, CNAME on a name that has a record).

Test hooks: `Seed*` and `State()` in Go; over HTTP `GET /_fake/state`, `GET /_fake/requests`, `POST /_fake/reset`, `POST /_fake/fail` (status code and count, or `"down"`), `POST /_fake/seed`, `DELETE /_fake/tunnels/{id}`, `POST /_fake/connections`.

### Unit tests

Package A tests live in `cloudflare/*_test.go` and run against the fake. Package B tests use a fake `cloudflare.Provider` (records calls) and never the network.

| Case | Test | Pkg |
| --- | --- | --- |
| Lookup sends `is_deleted=false`; a deleted tunnel with the same key is not reused | `TestLookupSkipsDeletedTunnels` | A |
| No match: tunnel created | `TestLookupNoMatchCreates` | A |
| One match: reused, no create | `TestLookupOneMatchReuses` | A |
| Several matches: provider error listing them, no write of any kind | `TestLookupSeveralMatchesStops` | A |
| Create body has `config_src: "cloudflare"` | `TestCreateUsesRemoteConfig` | A |
| Token read from the token endpoint, file written `0444`, atomically | `TestTokenFileWritten0444` | A |
| Token file rewritten when its content changed or the file vanished; untouched when equal | `TestTokenFileRewrittenOnlyWhenChanged` | A |
| Token not written before the first successful ingress write | `TestTokenWrittenAfterRoutes` | A |
| Hostname changed: tunnel renamed, same ID | `TestRenameOnHostnameChange` | A |
| Ingress order: path rules longest first, hostname rules, catch-all last | `TestIngressOrdering` | A |
| Path regex: `/api.v1` becomes `^/api\.v1(/|$)`; matches `/api.v1` and `/api.v1/x`, not `/apixv1` or `/api.v10` | `TestPathRegexEscaped` | A |
| `https+insecure` sets `noTLSVerify` | `TestIngressNoTLSVerify` | A |
| Unchanged config: no `PUT` | `TestIngressNoWriteWhenEqual` | A |
| Hand-added rule removed with a warning | `TestIngressRemovesForeignRule` | A |
| CNAME created, proxied, target and comment correct, in the longest-suffix zone | `TestDNSCreate`, `TestZoneLongestSuffix` | A |
| CNAME with our comment and an old target is repointed | `TestDNSRepoint` | A |
| CNAME deleted when its last rule goes; kept while another path rule uses the hostname | `TestDNSDeleteWhenUnused` | A |
| Record without our comment: untouched, route in error, other routes applied | `TestConflictForeignRecord` | A |
| Record with another host key: same | `TestConflictOtherHostKey` | A |
| Same hostname+path on two containers: neither served, both named | `TestConflictDuplicateRoute` | A |
| Hostname outside every visible zone: route error only | `TestHostnameWithoutZone` | A |
| Add order: CNAME request before the config `PUT` | `TestAddOrderDNSThenRule` | A |
| Remove order: config `PUT` before the CNAME `DELETE` | `TestRemoveOrderRuleThenDNS` | A |
| Orphaned owned record (crash between rule and CNAME removal) cleaned up | `TestOrphanRecordRemoved` | A |
| API unreachable (connection refused, 5xx, timeout): error returned, state `error`, next call retries and succeeds; token file untouched; a hanging API returns within the deadline | `TestAPIUnreachableRetries` | A |
| 5xx on one DNS lookup while routes are live: no ingress `PUT`, no `DELETE`, every existing rule and record intact | `TestTransientErrorKeepsRoutes` | A |
| API unreachable at the very first call: `New` succeeds, `Reconcile` errors | `TestAPIUnreachableAtStartup` | A |
| Tunnel deleted while running: recreated, CNAMEs repointed, new token written, restart hint logged | `TestTunnelRecreated` | A |
| `CLOUDFLARE_INSTANCE` replaces the derived key in tunnel name and DNS comment | `TestInstanceOverride` | A |
| Host key: 8 hex of SHA-256(engine ID), stable; invalid instance rejected | `TestHostKey` | A |
| Engine ID missing: `New` returns `ErrNoInstance`; fine with an instance | `TestEngineIDMissing` | A |
| Zones of two accounts, no account ID: provider error naming both; with the ID: only that account's zones | `TestMultiAccount` | A |
| No zones visible: provider error | `TestNoZones` | A |
| Zero connections warned once; two connectors for three reconciles is an error | `TestConnectionChecks` | A |
| Empty route list: rules and CNAMEs removed, tunnel and token kept | `TestEmptyRoutes` | A |
| No tunnel `DELETE` is ever sent (asserted on the request log of the whole suite) | `TestNeverDeletesTunnel` | A |
| Label parsing: required labels, defaults, protocol, port 443, path normalisation, hostname validation | `TestParseCloudflareLabels` | B |
| Numbered form, non-contiguous indices, one bad index skips only itself | `TestParseCloudflareNumbered` | B |
| Typo warning for `docktail.cloud.hostname` / `docktail.cloud.enable`, once per container | `TestCloudNamespaceTypoWarning` | B |
| Cloudflare labels without a token: one warning per container, not per reconcile | `TestCloudflareLabelsWithoutToken` | B |
| A bad Cloudflare label leaves the container's Tailscale service in `GetEnabledContainers` | `TestCloudflareLabelErrorKeepsTailscaleService` | B |
| Tailscale reconcile fails: Cloudflare still runs; and the reverse; errors joined. Route listing fails: provider not called | `TestProvidersIndependent` | B |
| Cloudflare error is not `ErrListContainers`; health says "healthy, with errors" | `TestCloudflareErrorStaysHealthy` | B |
| No `CLOUDFLARE_API_TOKEN`: `setupCloudflare` returns nil and a listening fake sees zero requests | `TestNoTokenNoAPICalls` | B |
| Token from `CLOUDFLARE_API_TOKEN_FILE` | `TestCloudflareTokenFromFile` | B |
| `goarch` `arm`: warning, provider off | `TestArmV7DisablesCloudflare` | B |
| Engine ID unreadable, no instance: provider off with the `CLOUDFLARE_INSTANCE` error; with instance: on | `TestSetupEngineIDMissing` | B |
| `TAILSCALE_ENABLED=false`: no socket wait, no watchdog, no probe, no Tailscale reconcile, no shutdown cleanup; Cloudflare reconciles | `TestCloudflareOnlyMode` (in `startup_test.go`) | B |
| Shutdown makes no Cloudflare call | `TestShutdownLeavesCloudflareRoutes` | B |
| Health file and summary with and without the provider; verdict unaffected | `TestHealthCloudflareSection` | B |

### Docker e2e against the fake: `e2e-cloudflare.sh` (Package A)

Needs no credentials. `docker-compose.e2e-cloudflare.yaml`: the fake API, DockTail built from source (`TAILSCALE_ENABLED=false`, `CLOUDFLARE_API_URL=http://fake:8080/client/v4`, `RECONCILE_INTERVAL=5s`, `cap_drop: ALL`, read-only Docker socket), the tmpfs token volume, a `token-reader` stub (`busybox`, `user: "65532"`, volume read-only) standing in for the connector, and nginx fixtures. A real `cloudflared` cannot connect with a fake token, so it only appears in the live e2e. Same structure as `e2e.sh`: `pass` / `fail` counters, cleanup trap, script timeout.

1. First start: one tunnel with `config_src: cloudflare`, ingress in the right order with the catch-all, proxied CNAMEs with the comment.
2. Token file: content equals the fake's token, mode `0444`, readable by uid 65532 through the read-only mount.
3. Fixtures: plain route, numbered second hostname, path route, `https+insecure`, published-port backend (`direct=false`), container with Tailscale and Cloudflare labels, bad label (skipped, others served), `docktail.cloud.hostname` typo (warning in the log).
4. Container stop: rule gone, then CNAME gone. Start: both back. Label change by recreation: route updated.
5. Conflicts: seeded foreign record and seeded other-key record stay untouched and unserved; two containers with one hostname are both unserved.
6. DockTail restart: no second tunnel, no create request. DockTail stopped: fake state unchanged, token file still there.
7. API down (`/_fake/fail`): `docktail health` exits 0 with "healthy, with errors"; state converges after recovery.
8. Tunnel deleted in the fake: new tunnel, CNAMEs repointed, new token in the file, restart hint in the log.
9. Stop the first DockTail, reset the fake's request log, start a second DockTail without `CLOUDFLARE_API_TOKEN` next to the labelled containers: `/_fake/requests` stays at zero over three reconciles, one warning per container.
10. Findings, printed as `FINDING:` lines and never failing the run: whether the tmpfs volume keeps the file while only the reader runs and loses it once both containers are gone; whether a host-networked container reaches a bridge-attached `docker-socket-proxy`.

### Live e2e: `e2e-cloudflare-live.sh` (Package A)

Skips with exit 0 and a `SKIP` line when `CF_E2E_API_TOKEN` or `CF_E2E_ZONE` is unset. `docker-compose.e2e-cloudflare-live.yaml`: DockTail from source (`TAILSCALE_ENABLED=false`, `cap_drop: ALL`), the real `cloudflare/cloudflared` with the documented command, host networking and the tmpfs volume, and two nginx fixtures. `CLOUDFLARE_ACCOUNT_ID` is deliberately not set.

- Run ID: `$GITHUB_RUN_ID$GITHUB_RUN_ATTEMPT` (digits only), or the epoch seconds locally. `CLOUDFLARE_INSTANCE=e2e<run id>`; hostnames `dt-e2e<run id>-a.<zone>` and `-b`.
- Start: sweep leftovers of crashed runs older than two hours (tunnels named `docktail-*-e2e<digits>`, records whose comment starts with `managed by docktail (e2e`).
- Exit trap: stop the stack, delete this run's records by comment, clean the tunnel's connections, delete the tunnel. The token's permissions cover all of it.

1. Start the connector before DockTail: it exits while the token file is missing and Docker restarts it. Record the time from DockTail start to the first 200.
2. `https://dt-e2e<run id>-a.<zone>/` returns the fixture's page (retry up to 120s for DNS and certificate).
3. Add fixture b with a path route while the connector runs: served without a connector restart; the path matches as a literal prefix.
4. Stop fixture b: its rule and CNAME are gone, the hostname stops resolving to the tunnel.
5. Rename the tunnel through the API to `docktail-renamed-e2e<run id>` (same key suffix, so lookup still finds it), restart DockTail: same tunnel ID, name restored.
6. Ownership: a record created by the script without the comment on a third hostname is left alone and reported as a conflict.
7. The connector's metrics listener is on loopback only (`ss` in the host namespace shows no `0.0.0.0` listener for it).
8. Delete the tunnel through the API: DockTail recreates it and rewrites the token. Record as a `FINDING:` whether `cloudflared` exited on its own; then restart it and require a 200 again.

### CI (`.github/workflows/ci.yaml`, Package A)

- `build` job: unchanged. `go test -race ./...` already runs every unit test above; the fake needs nothing external.
- New job `e2e-cloudflare`: every PR and push, `permissions: contents: read`, `persist-credentials: false`, 15 minute timeout, runs `./e2e-cloudflare.sh`. No secrets.
- New job `e2e-cloudflare-live`: passes `CF_E2E_API_TOKEN` and `CF_E2E_ZONE` from repository secrets and runs `./e2e-cloudflare-live.sh`. No job-level `if` on secrets: the script's own skip covers forks and repositories without the secrets. `concurrency: docktail-e2e-cloudflare`, `cancel-in-progress: false`, 20 minute timeout.
- `Makefile`: targets `e2e-cloudflare` and `e2e-cloudflare-live`.

## 3. Credentials for the live tests

| Name | Where | Value |
| --- | --- | --- |
| `CF_E2E_API_TOKEN` | GitHub Actions secret; env var locally | Cloudflare API token, see below. |
| `CF_E2E_ZONE` | GitHub Actions secret; env var locally | Zone name the tests publish under, e.g. `example.com`. |

Token permissions, identical to what the docs ask of users, so the live run also proves the documented set is enough:

| Permission | Level | Scope |
| --- | --- | --- |
| Cloudflare Tunnel Edit | Account | The account that owns the zone. |
| DNS Edit | Zone | Only the test zone. |
| Zone Read | Zone | Only the test zone. |

The zone must be active on Cloudflare with Universal SSL, and must have no Access application or WAF rule that blocks `dt-e2e*`. The tests only create first-level names `dt-e2e<run id>-a|b|c.<zone>` (covered by the Universal certificate) and tunnels named `docktail-<host>-e2e<run id>`; they touch nothing else in the zone or account. A dedicated cheap zone is the cleanest choice; a real zone works because of the prefix and the comment ownership.

## 4. To confirm

Results of the first live run (CI run 48796154698, job 150036916973, 2026-12-11: 27 passed, 0 failed) and the fake e2e.

| Design item | Settled by | Result |
| --- | --- | --- |
| A running connector applies a new configuration without a restart | Live step 3. | Confirmed. |
| The token endpoint's token works with `--token-file` | Live step 2. | Confirmed. |
| tmpfs volume kept while one container runs, gone when both stop | Fake e2e step 10 (finding). | Confirmed. |
| tmpfs volume emptied by reboot and daemon restart | Manual, once, on a Linux host before release. | **Open.** |
| Whether `cloudflared` exits when its tunnel is deleted | Live step 8 (finding). | It keeps running: the manual-restart log line and doc sentence stay. |
| Ingress `path` matching is an unanchored regex | `TestPathRegexEscaped`; live step 3. | Confirmed: `/bx` is not routed by a `/b` route. |
| A tunnel can be renamed through the API | Live step 5. | Confirmed. |
| Account ID readable from the zone list with only Zone Read | Live run as a whole (no `CLOUDFLARE_ACCOUNT_ID`). | Confirmed; the three documented permissions are enough. |
| `cloudflared` exits when the token file is missing | Live step 1. | Confirmed. |
| uid 65532 reads the `0444` file through the read-only volume, DockTail on `cap_drop: ALL` | Fake e2e step 2, live step 2. | Confirmed. |
| Host-networked connector reaching a socket proxy's bridge address | Fake e2e step 10 (finding). | It does (Linux); the hardening page states it. |
| `--metrics 127.0.0.1:0` starts on a free port | Live step 7. | Confirmed, loopback only. |
| DNS records can be filtered by comment | Live steps 2 and 4; the exit-trap sweep. | Confirmed. |
| A fresh account without Zero Trust can create tunnels through the API | Manual, once: the live e2e with a token from a new account. | **Open.** |
| First-start delay from Docker's restart backoff | Live step 1. | 73 s; the docs say "about a minute". |
| Idle reconciles send no configuration `PUT` | Live step 3. | Confirmed: version unchanged over three reconciles. |
