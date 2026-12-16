#!/usr/bin/env bash
#
# End-to-end test of the Cloudflare Tunnel provider against the fake
# Cloudflare API (cloudflare/cftest, served by test/fakecloudflare). Needs
# Docker, curl and jq; no credentials. DockTail runs from source with
# TAILSCALE_ENABLED=false, cap_drop: ALL and a read-only Docker socket.
#
# Steps:
#   1. First start: one tunnel (config_src cloudflare), ordered ingress with
#      the catch-all, proxied CNAMEs carrying the ownership comment.
#   2. Token file: the fake's token, mode 0444, readable by uid 65532 through
#      the read-only volume.
#   3. Fixtures: plain, numbered, path, https+insecure, published port, both
#      providers' labels, a bad label, the docktail.cloud.* typo.
#   4. Container stop/start and a label change by recreation. A removed
#      route loses its rule at once; its CNAME stays for the 5 minute grace
#      period (its deletion is covered by the unit tests).
#   5. Conflicts: foreign record, another host's record, duplicate hostname.
#   6. DockTail restart (no second tunnel) and DockTail stopped (no change).
#   7. API down: "healthy, with errors"; converges after recovery.
#   8. Tunnel deleted: recreated, CNAMEs repointed, new token, restart hint.
#   9. No CLOUDFLARE_API_TOKEN: zero API requests, one warning per container.
#  10. Findings (never fail the run): tmpfs volume lifetime, host network to
#      a bridge address.
#
# Exit codes: 0 pass, 1 failures.

# Helpers are passed to check/wait_until by name.
# shellcheck disable=SC2329

COMPOSE_FILE="docker-compose.e2e-cloudflare.yaml"
PROJECT="docktail-e2e-cf"
DOCKTAIL="e2e-cf-docktail"
DOCKTAIL_NOTOKEN="e2e-cf-docktail-notoken"
READER="e2e-cf-token-reader"
export FAKE_CF_PORT="${FAKE_CF_PORT:-18787}"
FAKE="http://127.0.0.1:${FAKE_CF_PORT}"
TOKEN_FILE="/run/docktail-cloudflare/token"
WAIT=60
SCRIPT_TIMEOUT=840
PROBE_NET="e2e-cf-probe-net"
PROBE_CONTAINER="e2e-cf-probe"

( sleep "$SCRIPT_TIMEOUT" && echo "ERROR: e2e-cloudflare timed out after ${SCRIPT_TIMEOUT}s" && kill $$ ) 2>/dev/null &
TIMEOUT_PID=$!

passed=0
failed=0
errors=""

log()     { echo ""; echo "=== $1"; }
pass()    { echo "  PASS: $1"; passed=$((passed + 1)); }
fail()    { echo "  FAIL: $1"; failed=$((failed + 1)); errors="${errors}\n  - $1"; }
finding() { echo "FINDING: $1"; }

compose() { docker compose -p "$PROJECT" -f "$COMPOSE_FILE" "$@"; }

cleanup() {
    log "Cleaning up"
    kill "$TIMEOUT_PID" 2>/dev/null || true
    docker rm -f "$PROBE_CONTAINER" >/dev/null 2>&1 || true
    docker network rm "$PROBE_NET" >/dev/null 2>&1 || true
    compose --profile notoken down -v --remove-orphans >/dev/null 2>&1 || true
}
trap cleanup EXIT

dump_logs() {
    echo "--- DockTail logs (last 80 lines)"
    docker logs "$DOCKTAIL" 2>&1 | tail -80 || true
    echo "--- fake state"
    curl -fsS "$FAKE/_fake/state" | jq . 2>/dev/null | head -150 || true
}

# ---------------------------------------------------------------------------
# Fake API helpers
# ---------------------------------------------------------------------------

state()    { curl -fsS "$FAKE/_fake/state"; }
requests() { curl -fsS "$FAKE/_fake/requests"; }
admin() {
    if [ $# -ge 3 ]; then
        curl -fsS -X "$1" -H 'Content-Type: application/json' -d "$3" "$FAKE$2"
    else
        curl -fsS -X "$1" "$FAKE$2"
    fi
}

# The live tunnels.
live_tunnels() { state | jq -c '[.tunnels[] | select(.deleted_at == null)]'; }
live_count()   { live_tunnels | jq 'length'; }
tunnel_id()    { live_tunnels | jq -r '.[0].id // empty'; }
tunnel_token() { live_tunnels | jq -r '.[0].token // empty'; }

# The live tunnel's ingress rules as "hostname<TAB>path<TAB>service" lines.
rules() {
    live_tunnels | jq -r '.[0].config.ingress // [] | .[] | [(.hostname // ""), (.path // ""), .service] | @tsv'
}
# rule_service <hostname> [path regex]: the service of that exact rule.
# Compared inside jq: @tsv and awk -v would both mangle the backslashes.
rule_service() {
    live_tunnels | jq -r --arg h "$1" --arg p "${2:-}" \
        '.[0].config.ingress // [] | .[] | select((.hostname // "") == $h and (.path // "") == $p) | .service'
}
has_rule()     { [ -n "$(rule_service "$1" "${2:-}")" ]; }
record()       { state | jq -c --arg n "$1" '[.records[] | select(.name == $n)]'; }
record_count() { record "$1" | jq 'length'; }

# wait_until <description> <command...>: polls for up to WAIT seconds.
wait_until() {
    local what="$1"; shift
    local i
    for ((i = 0; i < WAIT; i++)); do
        if "$@" >/dev/null 2>&1; then return 0; fi
        sleep 1
    done
    echo "  (timed out waiting for: $what)"
    return 1
}

check() {
    local what="$1"; shift
    if "$@" >/dev/null 2>&1; then pass "$what"; else fail "$what"; fi
}

not()      { ! "$@"; }
matches()  { [[ "$1" =~ $2 ]]; }
contains() { grep -q -- "$2" <<<"$1"; }
logs_contain() { grep -q -- "$2" <<<"$(docker logs "$1" 2>&1)"; }
logs_match()   { grep -E -q -- "$2" <<<"$(docker logs "$1" 2>&1)"; }

no_record() { [ "$(record_count "$1")" = "0" ]; }

record_owned_to() {
    # record_owned_to <name> <tunnel id>: one proxied CNAME, our target, our comment.
    record "$1" | jq -e --arg t "$2.cfargotunnel.com" \
        'length == 1 and .[0].type == "CNAME" and .[0].content == $t and .[0].proxied == true and (.[0].comment | startswith("managed by docktail ("))' >/dev/null
}

# ---------------------------------------------------------------------------
# Preflight
# ---------------------------------------------------------------------------
set -euo pipefail
for bin in docker curl jq; do
    command -v "$bin" >/dev/null || { echo "ERROR: $bin is required"; exit 1; }
done

log "Building images"
compose --profile notoken build

log "Starting the fake API"
compose up -d --wait fake
wait_until "fake API" curl -fsS "$FAKE/_fake/state"

log "Seeding conflicting records"
admin POST /_fake/seed '{"records":[
  {"type":"A","name":"foreign.example.com","content":"192.0.2.10"},
  {"type":"CNAME","name":"otherkey.example.com","content":"00000000-0000-4000-8000-000000000000.cfargotunnel.com","proxied":true,"comment":"managed by docktail (otherkey1)"}
]}' >/dev/null
FOREIGN_BEFORE=$(record foreign.example.com)
OTHERKEY_BEFORE=$(record otherkey.example.com)

log "Starting fixtures, the token reader and DockTail"
compose up -d token-reader cf-plain cf-numbered cf-path cf-insecure cf-published cf-both cf-bad cf-typo \
    cf-foreign cf-otherkey cf-dup-a cf-dup-b cf-relabel
compose up -d docktail
set +e

# ---------------------------------------------------------------------------
# 1. First start
# ---------------------------------------------------------------------------
log "1. First start"
if wait_until "routes applied" has_rule plain.example.com; then
    pass "routes applied"
else
    fail "routes applied"
    dump_logs
fi
check "exactly one live tunnel" test "$(live_count)" = "1"
check "tunnel created with config_src cloudflare" test "$(live_tunnels | jq -r '.[0].config_src')" = "cloudflare"
check "tunnel named docktail-<host>-<key>" matches "$(live_tunnels | jq -r '.[0].name')" '^docktail-.+-[0-9a-f]{8}$'
TID=$(tunnel_id)
check "catch-all is the last rule" test "$(rules | tail -1)" = "$(printf '\t\thttp_status:404')"
first_hostname_rule=$(rules | awk -F'\t' '$2 == "" && $1 != "" { print NR; exit }')
last_path_rule=$(rules | awk -F'\t' '$2 != "" { n = NR } END { print n + 0 }')
check "path rules come before hostname rules" test "$last_path_rule" -lt "${first_hostname_rule:-0}"
check "plain CNAME proxied with the comment" record_owned_to plain.example.com "$TID"
check "every owned record carries the host key" test "$(state | jq --arg c "$(record plain.example.com | jq -r '.[0].comment')" '[.records[] | select(.comment == $c)] | length')" -ge 5

# ---------------------------------------------------------------------------
# 2. Token file
# ---------------------------------------------------------------------------
log "2. Token file"
wait_until "token file" docker exec "$READER" test -s "$TOKEN_FILE"
reader_token=$(docker exec "$READER" cat "$TOKEN_FILE" 2>/dev/null)
check "token file equals the fake's token (read as uid 65532, read-only mount)" test -n "$reader_token" -a "$reader_token" = "$(tunnel_token)"
check "token file mode is 0444" test "$(docker exec "$READER" stat -c %a "$TOKEN_FILE" 2>/dev/null)" = "444"
check "reader runs as uid 65532" test "$(docker exec "$READER" id -u)" = "65532"

# ---------------------------------------------------------------------------
# 3. Fixtures
# ---------------------------------------------------------------------------
log "3. Fixtures"
check "plain route served" has_rule plain.example.com
check "unnumbered route of the numbered container" has_rule multi-a.example.com
check "numbered route, second zone" has_rule multi-b.example.net
check "numbered route's CNAME in example.net" record_owned_to multi-b.example.net "$TID"
check "path route as an escaped prefix regex" has_rule paths.example.com '^/api\.v1(/|$)'
check "https+insecure route uses https" matches "$(rule_service secure.example.com)" '^https://[0-9.]+:443$'
check "https+insecure route sets noTLSVerify" test "$(live_tunnels | jq -r '.[0].config.ingress[] | select(.hostname == "secure.example.com") | .originRequest.noTLSVerify')" = "true"
check "published-port backend on 127.0.0.1:18088" test "$(rule_service published.example.com)" = "http://127.0.0.1:18088"
check "container IP backend for direct mode" matches "$(rule_service plain.example.com)" '^http://[0-9.]+:80$'
check "Tailscale+Cloudflare container served on Cloudflare" has_rule both.example.com
check "bad label: good neighbour served" has_rule goodneighbor.example.com
check "bad label: bad route skipped" not has_rule bad_host.example.com
check "bad label logged" logs_contain "$DOCKTAIL" 'Invalid Cloudflare route'
check "docktail.cloud.hostname typo warned" logs_contain "$DOCKTAIL" 'did you mean docktail.cloudflare'
check "typo container not served" not has_rule typo.example.com

# ---------------------------------------------------------------------------
# 4. Container lifecycle
# ---------------------------------------------------------------------------
log "4. Container stop, start and relabel"
docker stop e2e-cf-plain >/dev/null
check "stopped container: rule gone" wait_until "plain rule gone" not has_rule plain.example.com
PLAIN_RECORD=$(record plain.example.com)
check "stopped container: CNAME kept during the grace period" record_owned_to plain.example.com "$TID"
docker start e2e-cf-plain >/dev/null
check "started container: rule back" wait_until "plain rule back" has_rule plain.example.com
check "started container: same CNAME" test "$(record plain.example.com)" = "$PLAIN_RECORD"

check "relabel fixture served under its first hostname" has_rule relabel-a.example.com
RELABEL_HOST=relabel-b.example.com compose up -d cf-relabel >/dev/null 2>&1
check "relabelled: new hostname served" wait_until "relabel-b rule" has_rule relabel-b.example.com
check "relabelled: old rule gone" wait_until "relabel-a rule gone" not has_rule relabel-a.example.com
check "relabelled: new CNAME" wait_until "relabel-b CNAME" record_owned_to relabel-b.example.com "$TID"
check "relabelled: old CNAME kept during the grace period" record_owned_to relabel-a.example.com "$TID"

# ---------------------------------------------------------------------------
# 5. Conflicts
# ---------------------------------------------------------------------------
log "5. Conflicts"
check "foreign record untouched" test "$(record foreign.example.com)" = "$FOREIGN_BEFORE"
check "foreign hostname not served" not has_rule foreign.example.com
check "other host's record untouched" test "$(record otherkey.example.com)" = "$OTHERKEY_BEFORE"
check "other host's hostname not served" not has_rule otherkey.example.com
check "duplicate hostname: neither served" not has_rule dup.example.com
check "duplicate hostname: no CNAME" no_record dup.example.com
check "duplicate hostname: both containers named" logs_match "$DOCKTAIL" 'dup\.example\.com.*(e2e-cf-dup-a.*e2e-cf-dup-b|e2e-cf-dup-b.*e2e-cf-dup-a)'

# ---------------------------------------------------------------------------
# 6. DockTail restart and stop
# ---------------------------------------------------------------------------
log "6. DockTail restart and stop"
admin POST /_fake/reset '{"requests_only":true}' >/dev/null
docker restart "$DOCKTAIL" >/dev/null
wait_until "reconcile after restart" bash -c "curl -fsS $FAKE/_fake/requests | jq -e 'map(select(.method == \"GET\" and (.path | endswith(\"/configurations\")))) | length > 0'"
check "restart: still one live tunnel" test "$(live_count)" = "1"
check "restart: same tunnel" test "$(tunnel_id)" = "$TID"
check "restart: no tunnel create" test "$(requests | jq '[.[] | select(.method == "POST" and (.path | endswith("/cfd_tunnel")))] | length')" = "0"

snapshot() { state | jq -S '{tunnels: [.tunnels[] | del(.connections)], records}'; }
before=$(snapshot)
docker stop "$DOCKTAIL" >/dev/null
sleep 12
check "stopped DockTail: Cloudflare state unchanged" test "$(snapshot)" = "$before"
check "stopped DockTail: token file still there" docker exec "$READER" test -s "$TOKEN_FILE"
docker start "$DOCKTAIL" >/dev/null
wait_until "DockTail back" has_rule plain.example.com

# ---------------------------------------------------------------------------
# 7. API down
# ---------------------------------------------------------------------------
log "7. API down"
admin POST /_fake/fail '{"mode":"down"}' >/dev/null
docker stop e2e-cf-path >/dev/null
sleep 15
health_out=$(docker exec "$DOCKTAIL" /app/docktail health 2>&1)
health_rc=$?
echo "  health: $health_out"
check "API down: docktail health exits 0" test "$health_rc" = "0"
check "API down: healthy, with errors" contains "$health_out" 'healthy, with errors'
check "API down: cloudflare state error" contains "$health_out" 'cloudflare error'
check "API down: path rule kept" has_rule paths.example.com '^/api\.v1(/|$)'
check "API down: path CNAME kept" record_owned_to paths.example.com "$TID"
admin POST /_fake/fail '{"mode":"up"}' >/dev/null
check "API back: stopped container's rule removed" wait_until "path rule gone" not has_rule paths.example.com '^/api\.v1(/|$)'
check "API back: its CNAME kept during the grace period" record_owned_to paths.example.com "$TID"
docker start e2e-cf-path >/dev/null
wait_until "path rule back" has_rule paths.example.com '^/api\.v1(/|$)'

# ---------------------------------------------------------------------------
# 8. Tunnel deleted
# ---------------------------------------------------------------------------
log "8. Tunnel deleted"
OLD_TOKEN=$(tunnel_token)
admin DELETE "/_fake/tunnels/$TID" >/dev/null
new_tunnel() { [ "$(live_count)" = "1" ] && [ -n "$(tunnel_id)" ] && [ "$(tunnel_id)" != "$TID" ]; }
check "tunnel recreated" wait_until "new tunnel" new_tunnel
NEW_TID=$(tunnel_id)
check "CNAMEs repointed to the new tunnel" wait_until "repointed" record_owned_to plain.example.com "$NEW_TID"
check "new tunnel has the routes" wait_until "routes on new tunnel" has_rule plain.example.com
token_is_new() { local t; t=$(docker exec "$READER" cat "$TOKEN_FILE" 2>/dev/null); [ "$t" = "$(tunnel_token)" ] && [ "$t" != "$OLD_TOKEN" ]; }
check "new token written" wait_until "new token" token_is_new
check "restart hint logged" logs_contain "$DOCKTAIL" 'docker restart'
TID=$NEW_TID

# ---------------------------------------------------------------------------
# 9. No API token
# ---------------------------------------------------------------------------
log "9. DockTail without CLOUDFLARE_API_TOKEN"
compose stop docktail >/dev/null 2>&1
admin POST /_fake/reset '{"requests_only":true}' >/dev/null
compose --profile notoken up -d docktail-notoken >/dev/null 2>&1
sleep 20
reconciles=$(docker logs "$DOCKTAIL_NOTOKEN" 2>&1 | grep -c 'reconcil' || true)
echo "  reconcile log lines: $reconciles"
check "no token: zero Cloudflare API requests" test "$(requests | jq 'length')" = "0"
enabled=$(docker ps --filter label=docktail.cloudflare.enable=true --format '{{.Names}}' | wc -l | tr -d ' ')
warned=$(docker logs "$DOCKTAIL_NOTOKEN" 2>&1 | grep -cF 'Container has docktail.cloudflare.* labels but' || true)
echo "  enabled containers: $enabled, warnings: $warned"
check "no token: one warning per labelled container" test "$warned" = "$enabled"
sleep 10
warned_later=$(docker logs "$DOCKTAIL_NOTOKEN" 2>&1 | grep -cF 'Container has docktail.cloudflare.* labels but' || true)
check "no token: warnings not repeated per reconcile" test "$warned_later" = "$enabled"
check "no token: still zero requests" test "$(requests | jq 'length')" = "0"
compose --profile notoken stop docktail-notoken >/dev/null 2>&1

# ---------------------------------------------------------------------------
# 10. Findings
# ---------------------------------------------------------------------------
log "10. Findings"
# Both DockTails are stopped; only the reader still mounts the volume.
if docker exec "$READER" test -s "$TOKEN_FILE" 2>/dev/null; then
    finding "tmpfs token volume KEEPS the token while only the connector container runs"
else
    finding "tmpfs token volume LOSES the token although the connector container still runs"
fi
compose stop token-reader >/dev/null 2>&1
compose start token-reader >/dev/null 2>&1
sleep 1
if docker exec "$READER" test -e "$TOKEN_FILE" 2>/dev/null; then
    finding "tmpfs token volume KEEPS the token after every container using it stopped"
else
    finding "tmpfs token volume is EMPTIED once every container using it stopped"
fi

docker network create "$PROBE_NET" >/dev/null 2>&1
docker run -d --name "$PROBE_CONTAINER" --network "$PROBE_NET" nginx:alpine >/dev/null 2>&1
sleep 2
probe_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$PROBE_NET\").IPAddress}}" "$PROBE_CONTAINER" 2>/dev/null)
if [ -n "$probe_ip" ] && docker run --rm --network host busybox:1.37 wget -q -T 3 -O /dev/null "http://$probe_ip:80/" >/dev/null 2>&1; then
    finding "a host-networked container REACHES a bridge-attached container ($probe_ip), so it could reach a TCP socket proxy on a bridge"
else
    finding "a host-networked container does NOT reach a bridge-attached container (${probe_ip:-no IP})"
fi

# ---------------------------------------------------------------------------
echo ""
echo "=== Results: $passed passed, $failed failed"
if [ "$failed" -gt 0 ]; then
    echo -e "Failures:$errors"
    dump_logs
    exit 1
fi
exit 0
