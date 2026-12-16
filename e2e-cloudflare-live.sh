#!/usr/bin/env bash
#
# Live end-to-end test of the Cloudflare Tunnel provider: DockTail and the
# real cloudflared against the real Cloudflare API, publishing throwaway
# hostnames under a test zone.
#
# Needs:
#   CF_E2E_API_TOKEN  API token with Cloudflare Tunnel Edit (account), DNS Edit
#                     and Zone Read (the test zone only): the documented set.
#   CF_E2E_ZONE       the zone the tests publish under, e.g. example.com.
# Without either it prints SKIP and exits 0 (forks, repos without secrets).
# Also needs Docker, curl and jq; dig and passwordless sudo are used when
# present.
#
# Everything it creates is named after the run ID: hostnames
# dt-e2e<run>-a|b|c|d|e.<zone>, tunnels docktail-<host>-e2e<run> and
# adopt[-local]-e2e<run>, records with the comment "managed by docktail
# (e2e<run>)". The exit trap deletes this run's
# records and tunnel; the start sweeps leftovers of crashed runs older than
# two hours.
#
# Steps:
#   1. The connector starts before DockTail and exits while the token file is
#      missing; time from DockTail start to the first 200.
#   2. https://dt-e2e<run>-a.<zone>/ returns the fixture.
#   3. A path route added while the connector runs is served without a
#      connector restart; the path is a literal prefix. Then, with a path
#      route and an https+insecure route present, three idle reconciles
#      leave the configuration version unchanged (no needless PUT).
#   4. The path route's container stops: rule gone at once, CNAME kept for
#      the grace period, not served. (Its CNAME's removal is checked last.)
#   5. The tunnel renamed through the API: same ID, name restored.
#   6. A record without DockTail's comment is a conflict and left alone.
#   7. The connector's metrics listener is on loopback only.
#   8. The tunnel deleted through the API: recreated, token rewritten; whether
#      cloudflared exits on its own (finding); after a restart, served again.
#   9. What Cloudflare's edge answers while the backend is stopped, with its
#      rule still there (DockTail paused) and after the rule is gone.
#  10. What it answers while the connector is stopped, cleanly and killed, and
#      that a cached file hides it; and what Access answers, when the token may
#      create an application. Every observed answer is printed as EDGE
#      and in the job summary: DockTail Cloud's public probe relies on them.
#  11. The CNAME of step 4 is deleted once its 5 minute grace period passed.
#  12. CLOUDFLARE_TUNNEL: a locally managed tunnel is refused; a tunnel with
#      foreign rules and a foreign catch-all is adopted, routes are added and
#      removed, and the foreign part of its configuration stays byte-identical.
#      A removed route answers 404, never the foreign catch-all, until its
#      CNAME is gone. The mark in the path of DockTail's rules is kept by the
#      API and ignored by cloudflared. Under a wildcard CNAME to that tunnel a
#      route is held at a 404 until its own CNAME exists, and the 404 stays
#      after the CNAME is gone, until the wildcard is.
#
# Exit codes: 0 pass or skip, 1 failures, 2 harness failure.

# Helpers are passed to check/wait_until by name.
# shellcheck disable=SC2329

if [ -z "${CF_E2E_API_TOKEN:-}" ] || [ -z "${CF_E2E_ZONE:-}" ]; then
    msg="Live Cloudflare e2e SKIPPED: CF_E2E_API_TOKEN and CF_E2E_ZONE are not both set, nothing was tested against the real API"
    echo "SKIP: $msg"
    # Visible in the Actions UI, not only in the log.
    if [ -n "${GITHUB_ACTIONS:-}" ]; then
        echo "::warning title=Live Cloudflare e2e skipped::$msg"
    fi
    if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
        echo "⚠️ $msg" >>"$GITHUB_STEP_SUMMARY"
    fi
    exit 0
fi

COMPOSE_FILE="docker-compose.e2e-cloudflare-live.yaml"
PROJECT="docktail-e2e-cf-live"
DOCKTAIL="e2e-cfl-docktail"
CONNECTOR="e2e-cfl-cloudflared"
API="https://api.cloudflare.com/client/v4"
SCRIPT_TIMEOUT=2100
SWEEP_AGE=7200

if [ -n "${GITHUB_RUN_ID:-}" ]; then
    RUN_ID="${GITHUB_RUN_ID}${GITHUB_RUN_ATTEMPT:-1}"
else
    RUN_ID="$(date +%s)"
fi
RUN_ID="${RUN_ID//[^0-9]/}"
ZONE="${CF_E2E_ZONE%.}"
export CF_E2E_API_TOKEN
export CF_E2E_INSTANCE="e2e${RUN_ID}"
export CF_E2E_HOST_A="dt-e2e${RUN_ID}-a.${ZONE}"
export CF_E2E_HOST_B="dt-e2e${RUN_ID}-b.${ZONE}"
export CF_E2E_HOST_C="dt-e2e${RUN_ID}-c.${ZONE}"
export CF_E2E_HOST_D="dt-e2e${RUN_ID}-d.${ZONE}"
# Served by a foreign rule of the adopted tunnel; no container asks for it.
HOST_E="dt-e2e${RUN_ID}-e.${ZONE}"
# Under a wildcard CNAME of this run's own, never one of the whole zone.
export CF_E2E_HOST_F="f.dt-e2e${RUN_ID}-w.${ZONE}"
WILDCARD="*.dt-e2e${RUN_ID}-w.${ZONE}"
# Their names must not match DockTail's own tunnel name (docktail-*-<key>).
ADOPT_NAME="adopt-${CF_E2E_INSTANCE}"
ADOPT_LOCAL_NAME="adopt-local-${CF_E2E_INSTANCE}"
COMMENT="managed by docktail (${CF_E2E_INSTANCE})"
ACCESS_APP="docktail-${CF_E2E_INSTANCE}"

( sleep "$SCRIPT_TIMEOUT" && echo "ERROR: e2e-cloudflare-live timed out after ${SCRIPT_TIMEOUT}s" && kill $$ ) 2>/dev/null &
TIMEOUT_PID=$!

passed=0
failed=0
errors=""
ZONE_ID=""
ACCOUNT_ID=""
WORK="$(mktemp -d)"

log()     { echo ""; echo "=== $1"; }
pass()    { echo "  PASS: $1"; passed=$((passed + 1)); }
fail()    { echo "  FAIL: $1"; failed=$((failed + 1)); errors="${errors}\n  - $1"; }
finding() { echo "FINDING: $1"; }
harness_fail() { echo "HARNESS FAILURE: $1" >&2; exit 2; }

compose() { docker compose -p "$PROJECT" -f "$COMPOSE_FILE" "$@"; }

# cf <method> <path> [json body]: one API call, the envelope on stdout.
cf() {
    if [ $# -ge 3 ]; then
        curl -sS -m 30 -X "$1" -H "Authorization: Bearer $CF_E2E_API_TOKEN" -H 'Content-Type: application/json' -d "$3" "$API$2"
    else
        curl -sS -m 30 -X "$1" -H "Authorization: Bearer $CF_E2E_API_TOKEN" "$API$2"
    fi
}

urlencode() { jq -rn --arg v "$1" '$v | @uri'; }

# list_tunnels: every live (not deleted) tunnel of the account as one JSON
# array, all pages. The tunnel list has no total_pages: a short page is the
# last. Fails (and prints the API's errors) instead of returning a partial or
# empty list.
list_tunnels() {
    local page=1 out="[]" chunk n
    while [ "$page" -le 50 ]; do
        chunk=$(cf GET "/accounts/$ACCOUNT_ID/cfd_tunnel?is_deleted=false&per_page=100&page=$page") || return 1
        if ! jq -e '.success == true' >/dev/null 2>&1 <<<"$chunk"; then
            echo "  tunnel list failed: $(jq -c '.errors' <<<"$chunk" 2>/dev/null || echo "$chunk")" >&2
            return 1
        fi
        n=$(jq '.result | length' <<<"$chunk")
        out=$(jq -c --argjson acc "$out" '$acc + .result' <<<"$chunk")
        [ "$n" -lt 100 ] && break
        page=$((page + 1))
    done
    echo "$out"
}

# This run's own tunnels (not the ones to adopt).
run_tunnels() {
    list_tunnels | jq -c --arg k "-$CF_E2E_INSTANCE" '[.[] | select((.name | startswith("docktail-")) and (.name | endswith($k)))]'
}

# tunnel_live <id>: the tunnel is not deleted. A failed listing counts as
# live, so nothing is ever reported as cleaned up by mistake.
tunnel_live() {
    local all
    all=$(list_tunnels) || return 0
    jq -e --arg id "$1" 'any(.[]; .id == $id)' >/dev/null <<<"$all"
}

# Every tunnel ID this run saw, so the exit cleanup also finds one whose name
# changed or that a listing missed.
RUN_TUNNEL_IDS=""
remember_tunnel() { [ -n "$1" ] && RUN_TUNNEL_IDS="$RUN_TUNNEL_IDS $1"; }
tunnel_id()   { run_tunnels | jq -r '.[0].id // empty'; }
tunnel_name() { run_tunnels | jq -r '.[0].name // empty'; }

records_named() { cf GET "/zones/$ZONE_ID/dns_records?name.exact=$(urlencode "$1")" | jq -c '[.result[]?]'; }
ingress_hosts() { cf GET "/accounts/$ACCOUNT_ID/cfd_tunnel/$1/configurations" | jq -r '.result.config.ingress[]? | .hostname // empty'; }

# access_apps <jq regex>: IDs of the Access applications with a matching name.
# Nothing when the token may not read them: then no run created one either.
access_apps() {
    cf GET "/accounts/$ACCOUNT_ID/access/apps?per_page=1000" |
        jq -r --arg re "$1" '.result[]? | select((.name // "") | test($re)) | .id' 2>/dev/null
}

# delete_tunnel <id>: a tunnel with active connections cannot be deleted, and
# a running connector reconnects quickly, so clear its connections and delete
# it, a few times if needed, until the tunnel list no longer has it.
delete_tunnel() {
    local id="$1" i resp
    for i in 1 2 3 4 5 6; do
        cf DELETE "/accounts/$ACCOUNT_ID/cfd_tunnel/$id/connections" >/dev/null 2>&1 || true
        resp=$(cf DELETE "/accounts/$ACCOUNT_ID/cfd_tunnel/$id" 2>&1)
        if ! tunnel_live "$id"; then
            return 0
        fi
        echo "  tunnel $id still live after DELETE (try $i): $(jq -c '.errors' <<<"$resp" 2>/dev/null || echo "$resp")"
        sleep $((i * 2))
    done
    return 1
}

# has_record <hostname>: the API has a record there. Checked before the first
# DNS query for a new name, so no resolver caches its NXDOMAIN.
has_record() { [ "$(records_named "$1" | jq 'length')" -ge 1 ]; }

# cleanup runs on every exit. It removes everything of this run (every
# tunnel it saw, live or renamed, and every record it or DockTail created),
# checks that nothing is left, and fails the job when something is.
cleanup() {
    local rc=$? leftover=0 ids id left h
    set +e
    log "Cleaning up"
    kill "$TIMEOUT_PID" 2>/dev/null || true
    echo "  stopping the connector and DockTail"
    docker stop -t 10 "$CONNECTOR" "$DOCKTAIL" >/dev/null 2>&1
    compose --profile b --profile c --profile f down -v --remove-orphans >/dev/null 2>&1
    echo "  stack removed"

    if [ -n "$ACCOUNT_ID" ]; then
        ids=$( { for id in $RUN_TUNNEL_IDS; do echo "$id"; done
            list_tunnels | jq -r --arg k "-$CF_E2E_INSTANCE" '.[] | select(.name | endswith($k)) | .id'; } | sort -u)
        echo "  tunnels of this run: ${ids//$'\n'/ }"
        for id in $ids; do
            if ! tunnel_live "$id"; then
                echo "  tunnel $id already deleted"
            elif delete_tunnel "$id"; then
                echo "  deleted tunnel $id"
            else
                echo "  could not delete tunnel $id"
            fi
        done
        if left=$(list_tunnels); then
            left=$(jq -r --arg k "-$CF_E2E_INSTANCE" --arg ids " ${ids//$'\n'/ } " \
                '.[] | .id as $i | select((.name | endswith($k)) or ($ids | contains(" " + $i + " "))) | "\(.id) \(.name)"' <<<"$left")
            if [ -n "$left" ]; then
                echo "  tunnels left: $left"
                leftover=1
            fi
        else
            echo "  cannot list tunnels to verify the cleanup"
            leftover=1
        fi
    fi

    if [ -n "$ACCOUNT_ID" ]; then
        for id in $(access_apps "^$ACCESS_APP\$"); do
            cf DELETE "/accounts/$ACCOUNT_ID/access/apps/$id" >/dev/null
            echo "  deleted Access application $id"
        done
        if [ -n "$(access_apps "^$ACCESS_APP\$")" ]; then
            echo "  Access application left"
            leftover=1
        fi
    fi

    if [ -n "$ZONE_ID" ]; then
        ids=$( {
            cf GET "/zones/$ZONE_ID/dns_records?comment.startswith=$(urlencode "$COMMENT")&per_page=100" | jq -r '.result[]?.id'
            for h in "$CF_E2E_HOST_A" "$CF_E2E_HOST_B" "$CF_E2E_HOST_C" "$CF_E2E_HOST_D" "$HOST_E" "$CF_E2E_HOST_F" "$WILDCARD"; do
                records_named "$h" | jq -r '.[].id'
            done
        } | sort -u)
        for id in $ids; do
            if cf DELETE "/zones/$ZONE_ID/dns_records/$id" | jq -e '.success' >/dev/null; then
                echo "  deleted DNS record $id"
            else
                echo "  could not delete DNS record $id"
            fi
        done
        left=0
        for h in "$CF_E2E_HOST_A" "$CF_E2E_HOST_B" "$CF_E2E_HOST_C" "$CF_E2E_HOST_D" "$HOST_E" "$CF_E2E_HOST_F" "$WILDCARD"; do
            left=$((left + $(records_named "$h" | jq 'length')))
        done
        left=$((left + $(cf GET "/zones/$ZONE_ID/dns_records?comment.startswith=$(urlencode "$COMMENT")&per_page=100" | jq '.result | length')))
        if [ "$left" != "0" ]; then
            echo "  DNS records left: $left"
            leftover=1
        fi
    fi
    rm -rf "$WORK"

    if [ "$leftover" != "0" ]; then
        echo "CLEANUP FAILED: tunnels or DNS records of run $RUN_ID are left in the Cloudflare account"
        if [ -n "${GITHUB_ACTIONS:-}" ]; then
            echo "::error title=Live Cloudflare e2e cleanup failed::tunnels or DNS records of run $RUN_ID are left; the next run's sweep retries"
        fi
        exit 1
    fi
    echo "CLEANUP: nothing of run $RUN_ID is left"
    exit "$rc"
}
trap cleanup EXIT
# The script timeout and a cancelled job end with a signal: turn it into an
# exit so the cleanup above still runs.
trap 'exit 143' TERM
trap 'exit 130' INT

wait_until() {
    local what="$1" secs="$2"; shift 2
    local end=$((SECONDS + secs))
    while [ "$SECONDS" -lt "$end" ]; do
        if "$@" >/dev/null 2>&1; then return 0; fi
        sleep 3
    done
    echo "  (timed out after ${secs}s waiting for: $what)"
    return 1
}

check() {
    local what="$1"; shift
    if "$@" >/dev/null 2>&1; then pass "$what"; else fail "$what"; fi
}

not() { ! "$@"; }

# fetch <host> <path>: the status code on stdout, the body in $WORK/body.
# Resolves through 1.1.1.1 when dig is available, so the runner's resolver
# cannot hold on to a stale answer.
fetch() {
    local host="$1" path="$2" ip=""
    if command -v dig >/dev/null 2>&1; then
        ip=$(dig +short @1.1.1.1 "$host" A 2>/dev/null | grep -E '^[0-9.]+$' | head -1)
    fi
    if [ -n "$ip" ]; then
        curl -s -m 10 --resolve "$host:443:$ip" -o "$WORK/body" -w '%{http_code}' "https://$host$path" 2>/dev/null
    else
        curl -s -m 10 -o "$WORK/body" -w '%{http_code}' "https://$host$path" 2>/dev/null
    fi
}

serves() { [ "$(fetch "$1" "$2")" = "200" ] && grep -q -- "$3" "$WORK/body"; }
status_is() { [ "$(fetch "$1" "$2")" = "$3" ]; }

# edge <host> <path>: one GET as DockTail Cloud's public probe sends it. Sets
# EDGE_STATUS and EDGE (status plus the parts of the answer that tell Cloudflare's
# own answers from the origin's). No hostname in it, so it can be published.
EDGE_STATUS=""
EDGE=""
edge() {
    local host="$1" path="$2" ip="" name value
    local -a resolve=()
    if command -v dig >/dev/null 2>&1; then
        ip=$(dig +short @1.1.1.1 "$host" A 2>/dev/null | grep -E '^[0-9.]+$' | head -1)
    fi
    [ -n "$ip" ] && resolve=(--resolve "$host:443:$ip")
    : >"$WORK/edge-headers"
    : >"$WORK/edge-body"
    EDGE_STATUS=$(curl -s -m 30 ${resolve[@]+"${resolve[@]}"} -A 'DockTail-Cloud-Probe/1 (+https://docktail.org)' \
        -D "$WORK/edge-headers" -o "$WORK/edge-body" -w '%{http_code}' "https://$host$path" 2>/dev/null)
    EDGE="$EDGE_STATUS"
    for name in server cf-cache-status cf-mitigated location; do
        value=$(tr -d '\r' <"$WORK/edge-headers" | sed -n "s/^$name: //Ip" | tail -1)
        [ -n "$value" ] && EDGE="$EDGE, $name: $value"
    done
    value=$(head -c 2000 "$WORK/edge-body" | tr -s '\r\n\t ' ' ' | sed 's/<[^>]*>//g' | cut -c1-80)
    EDGE="$EDGE, body: ${value:-(empty)}"
    EDGE="${EDGE//"$host"/<host>}"
}

# watch_edge <what> <host> <path> <seconds> [status]: poll, reporting every
# change, until the time is up or the status is reached. EDGE_STATUS holds the
# last status; 000 is no answer within 30 seconds.
watch_edge() {
    local what="$1" host="$2" path="$3" t0=$SECONDS last="" at
    while :; do
        at=$((SECONDS - t0))
        edge "$host" "$path"
        if [ "$EDGE_STATUS" != "$last" ]; then
            echo "EDGE: $what, after ${at}s: $EDGE"
            [ -n "${GITHUB_STEP_SUMMARY:-}" ] && echo "- $what, after ${at}s: \`${EDGE//\`/}\`" >>"$GITHUB_STEP_SUMMARY"
            last="$EDGE_STATUS"
        fi
        [ -n "${5:-}" ] && [ "$EDGE_STATUS" = "$5" ] && break
        [ $((SECONDS - t0)) -ge "$4" ] && break
        sleep 3
    done
    return 0
}

# edge_ends_with <status> <what>: the status the last watch_edge settled on.
edge_ends_with() {
    if [ "$EDGE_STATUS" = "$1" ]; then pass "$2: $1"; else fail "$2: $EDGE_STATUS, want $1"; fi
}

started_at()    { docker inspect -f '{{.State.StartedAt}}' "$1" 2>/dev/null; }
restart_count() { docker inspect -f '{{.RestartCount}}' "$1" 2>/dev/null; }

# ---------------------------------------------------------------------------
# Preflight
# ---------------------------------------------------------------------------
set -uo pipefail
for bin in docker curl jq; do
    command -v "$bin" >/dev/null || harness_fail "$bin is required"
done
echo "Run ID $RUN_ID, instance $CF_E2E_INSTANCE, hostnames $CF_E2E_HOST_A, $CF_E2E_HOST_B, $CF_E2E_HOST_C, $CF_E2E_HOST_D"

zone_json=$(cf GET "/zones?name=$(urlencode "$ZONE")")
ZONE_ID=$(jq -r '.result[0].id // empty' <<<"$zone_json")
ACCOUNT_ID=$(jq -r '.result[0].account.id // empty' <<<"$zone_json")
[ -n "$ZONE_ID" ] && [ -n "$ACCOUNT_ID" ] || harness_fail "zone $ZONE is not visible to CF_E2E_API_TOKEN: $(jq -c '.errors' <<<"$zone_json")"

# DockTail refuses a list without a result, so an empty one must be [], not null.
for path in "/accounts/$ACCOUNT_ID/cfd_tunnel?is_deleted=false&name=none-$CF_E2E_INSTANCE" \
    "/zones/$ZONE_ID/dns_records?name.exact=none-$CF_E2E_INSTANCE.$ZONE"; do
    check "an empty API list is []" jq -e '.success and .result == []' <<<"$(cf GET "$path")"
done

log "Sweeping leftovers of earlier runs"
# Tunnels of earlier runs: without active connections regardless of age (a
# run whose cleanup failed), with connections once older than two hours (a
# crashed run whose connector is gone too). Runs are serialised in CI.
# Every listing must succeed: a failed one stops the run (exit 2), so an
# empty sweep always means nothing was there.
all_tunnels=$(list_tunnels) || harness_fail "sweep: cannot list the account's tunnels"
e2e_tunnels=$(jq -c '[.[] | select(.name | test("^(docktail-.*|adopt|adopt-local)-e2e[0-9]+$"))
    | {id, name, created_at, active: ([.connections[]? | select(.is_pending_reconnect != true)] | length)}]' <<<"$all_tunnels") ||
    harness_fail "sweep: cannot read the tunnel list"

records_json=$(cf GET "/zones/$ZONE_ID/dns_records?comment.startswith=$(urlencode "managed by docktail (e2e")&per_page=100") ||
    harness_fail "sweep: cannot list DNS records"
jq -e '.success == true' >/dev/null 2>&1 <<<"$records_json" ||
    harness_fail "sweep: DNS record list failed: $(jq -c '.errors' <<<"$records_json" 2>/dev/null || echo "$records_json")"
e2e_records=$(jq -c '[.result[] | select((.comment // "") | test("^managed by docktail \\(e2e[0-9]+\\)( pending [0-9a-f]+)?$"))
    | {id, name, content, comment, created_on}]' <<<"$records_json") ||
    harness_fail "sweep: cannot read the DNS record list"

echo "sweep: $(jq length <<<"$e2e_tunnels") e2e tunnel(s), $(jq length <<<"$e2e_records") e2e record(s) found"
jq -r '.[] | "  tunnel \(.id) \(.name) created \(.created_at), \(.active) active connection(s)"' <<<"$e2e_tunnels"
jq -r '.[] | "  record \(.id) \(.name) -> \(.content) (\(.comment)) created \(.created_on)"' <<<"$e2e_records"

stale_tunnels=$(jq -r --argjson age "$SWEEP_AGE" '.[]
    | select(.active == 0 or ((.created_at | sub("\\.[0-9]+"; "") | fromdateiso8601) < (now - $age)))
    | .id' <<<"$e2e_tunnels")
for id in $stale_tunnels; do
    if delete_tunnel "$id"; then
        echo "  sweep: deleted tunnel $id"
    else
        echo "  sweep: could not delete tunnel $id"
    fi
done
[ -z "$stale_tunnels" ] && echo "  sweep: no tunnel to delete"

# Records of earlier runs: once older than two hours, or at once when the
# tunnel they point at is gone.
live_ids=$(list_tunnels | jq -c '[.[].id]') || harness_fail "sweep: cannot list the account's tunnels"
stale_records=$(jq -r --argjson age "$SWEEP_AGE" --argjson live "$live_ids" '.[]
    | select(
        ((.created_on | sub("\\.[0-9]+"; "") | fromdateiso8601) < (now - $age))
        or (((.content // "") | sub("\\.cfargotunnel\\.com$"; "")) as $t | ($live | index($t)) == null))
    | .id' <<<"$e2e_records")
for id in $stale_records; do
    if cf DELETE "/zones/$ZONE_ID/dns_records/$id" | jq -e '.success' >/dev/null 2>&1; then
        echo "  sweep: deleted record $id"
    else
        echo "  sweep: could not delete record $id"
    fi
done
[ -z "$stale_records" ] && echo "  sweep: no record to delete"

for id in $(access_apps '^docktail-e2e[0-9]+$'); do
    cf DELETE "/accounts/$ACCOUNT_ID/access/apps/$id" >/dev/null
    echo "  sweep: deleted Access application $id"
done

log "Building DockTail"
compose build docktail || harness_fail "build failed"
compose pull cloudflared cfl-a >/dev/null 2>&1 || true

# ---------------------------------------------------------------------------
# 1. Connector first
# ---------------------------------------------------------------------------
log "1. Connector started before DockTail"
compose up -d cloudflared cfl-a || harness_fail "cannot start the connector"
sleep 15
if [ "$(restart_count "$CONNECTOR")" -ge 1 ] || [ "$(docker inspect -f '{{.State.Restarting}}' "$CONNECTOR")" = "true" ]; then
    pass "cloudflared exits while the token file is missing and Docker restarts it"
else
    fail "cloudflared did not exit without a token file (restarts: $(restart_count "$CONNECTOR"))"
fi

compose up -d docktail || harness_fail "cannot start DockTail"
t0=$SECONDS

# ---------------------------------------------------------------------------
# 2. First route served
# ---------------------------------------------------------------------------
log "2. $CF_E2E_HOST_A served"
wait_until "CNAME for $CF_E2E_HOST_A" 120 has_record "$CF_E2E_HOST_A" || fail "no CNAME for $CF_E2E_HOST_A"
if wait_until "first 200 from $CF_E2E_HOST_A" 240 serves "$CF_E2E_HOST_A" / fixture-a; then
    pass "https://$CF_E2E_HOST_A/ returns the fixture"
    finding "first 200 $((SECONDS - t0))s after DockTail started (connector restart backoff included)"
else
    fail "https://$CF_E2E_HOST_A/ not served (last status $(fetch "$CF_E2E_HOST_A" /))"
    docker logs "$DOCKTAIL" 2>&1 | tail -40
    docker logs "$CONNECTOR" 2>&1 | tail -20
fi
TID=$(tunnel_id)
remember_tunnel "$TID"
check "one tunnel for this run" test "$(run_tunnels | jq 'length')" = "1"
check "tunnel is remotely managed" test "$(run_tunnels | jq -r '.[0].remote_config')" = "true"
# record_points_to <hostname> <tunnel id>: one proxied CNAME to the tunnel,
# carrying this run's comment.
record_points_to() {
    records_named "$1" | jq -e --arg t "$2.cfargotunnel.com" --arg c "$COMMENT" \
        'length == 1 and .[0].type == "CNAME" and .[0].content == $t and .[0].proxied and .[0].comment == $c'
}
check "CNAME proxied, to the tunnel, with the comment" record_points_to "$CF_E2E_HOST_A" "$TID"

# ---------------------------------------------------------------------------
# 3. Path route added while the connector runs
# ---------------------------------------------------------------------------
log "3. Path route added while the connector runs"
connector_started=$(started_at "$CONNECTOR")
compose --profile b up -d cfl-b
wait_until "CNAME for $CF_E2E_HOST_B" 120 has_record "$CF_E2E_HOST_B" || fail "no CNAME for $CF_E2E_HOST_B"
if wait_until "$CF_E2E_HOST_B/b/" 180 serves "$CF_E2E_HOST_B" /b/ fixture-b; then
    pass "path route served"
else
    fail "path route not served (last status $(fetch "$CF_E2E_HOST_B" /b/))"
fi
check "served without a connector restart" test "$(started_at "$CONNECTOR")" = "$connector_started"
# not_routed <host> <path>: the catch-all's 404. Requests to a hostname created
# seconds ago can hang or fail at the edge, so anything but a 200 (which would
# mean the backend answered) is retried, and every status is printed.
not_routed() {
    local end=$((SECONDS + 90)) seen="" code
    while [ "$SECONDS" -lt "$end" ]; do
        code=$(fetch "$1" "$2")
        seen="$seen $code"
        [ "$code" = 404 ] && break
        [ "$code" = 200 ] && break
        sleep 3
    done
    echo "  (statuses from path $2:$seen)" >&3
    [ "$code" = 404 ]
}
exec 3>&1
check "path is a literal prefix: /bx is not routed" not_routed "$CF_E2E_HOST_B" /bx
check "path route only: / is not routed" not_routed "$CF_E2E_HOST_B" /

config_version() { cf GET "/accounts/$ACCOUNT_ID/cfd_tunnel/$TID/configurations" | jq -r '.result.version // empty'; }
insecure_rule() {
    cf GET "/accounts/$ACCOUNT_ID/cfd_tunnel/$TID/configurations" |
        jq -e --arg h "$CF_E2E_HOST_D" '.result.config.ingress[] | select(.hostname == $h) | .originRequest.noTLSVerify == true'
}
path_rule() {
    cf GET "/accounts/$ACCOUNT_ID/cfd_tunnel/$TID/configurations" |
        jq -e --arg h "$CF_E2E_HOST_B" '.result.config.ingress[] | select(.hostname == $h and (.path // "") != "")'
}
check "https+insecure route present with noTLSVerify" wait_until "https+insecure rule" 60 insecure_rule
check "path route present" path_rule
v1=$(config_version)
sleep 20
v2=$(config_version)
echo "  configuration version $v1 -> $v2 over three idle reconciles"
check "idle reconciles leave the configuration version unchanged" test -n "$v1" -a "$v1" = "$v2"

# ---------------------------------------------------------------------------
# 4. Route removed
# ---------------------------------------------------------------------------
log "4. Path route's container stopped"
compose --profile b stop cfl-b
no_b_record() { [ "$(records_named "$CF_E2E_HOST_B" | jq 'length')" = "0" ]; }
no_b_rule()   { ! grep -qx -- "$CF_E2E_HOST_B" <<<"$(ingress_hosts "$TID")"; }
check "rule removed" wait_until "rule for $CF_E2E_HOST_B gone" 60 no_b_rule
b_stopped_at=$SECONDS
check "CNAME kept during the grace period" not no_b_record
check "no longer served" wait_until "$CF_E2E_HOST_B stops serving" 120 not serves "$CF_E2E_HOST_B" /b/ fixture-b

# ---------------------------------------------------------------------------
# 5. Rename
# ---------------------------------------------------------------------------
log "5. Tunnel renamed through the API"
NAME=$(tunnel_name)
cf PATCH "/accounts/$ACCOUNT_ID/cfd_tunnel/$TID" "{\"name\":\"docktail-renamed-$CF_E2E_INSTANCE\"}" | jq -e '.success' >/dev/null ||
    fail "rename through the API was refused"
docker restart "$DOCKTAIL" >/dev/null
name_restored() { [ "$(tunnel_name)" = "$NAME" ]; }
check "name restored by DockTail" wait_until "name restored" 60 name_restored
check "same tunnel ID" test "$(tunnel_id)" = "$TID"

# ---------------------------------------------------------------------------
# 6. Ownership
# ---------------------------------------------------------------------------
log "6. Record without DockTail's comment"
foreign=$(cf POST "/zones/$ZONE_ID/dns_records" "{\"type\":\"A\",\"name\":\"$CF_E2E_HOST_C\",\"content\":\"192.0.2.1\",\"proxied\":false,\"ttl\":60}")
jq -e '.success' >/dev/null <<<"$foreign" || fail "could not create the foreign record: $(jq -c '.errors' <<<"$foreign")"
foreign_before=$(records_named "$CF_E2E_HOST_C" | jq -S -c '[.[] | {id, type, content, proxied, comment}]')
compose --profile c up -d cfl-c
conflict_logged() { grep -q -- "$CF_E2E_HOST_C" <<<"$(grep -i 'not served' <<<"$(docker logs "$DOCKTAIL" 2>&1)")"; }
check "conflict reported" wait_until "conflict log" 60 conflict_logged
check "foreign record untouched" test "$(records_named "$CF_E2E_HOST_C" | jq -S -c '[.[] | {id, type, content, proxied, comment}]')" = "$foreign_before"
has_rule() { grep -qx -- "$2" <<<"$(ingress_hosts "$1")"; }
check "foreign hostname has no rule" not has_rule "$TID" "$CF_E2E_HOST_C"
compose --profile c stop cfl-c

# ---------------------------------------------------------------------------
# 7. Metrics on loopback
# ---------------------------------------------------------------------------
log "7. Connector metrics listener"
pid=$(docker inspect -f '{{.State.Pid}}' "$CONNECTOR")
if command -v ss >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
    listeners=$(sudo -n ss -ltnpH 2>/dev/null | grep "pid=$pid," || true)
    echo "  $listeners"
    if [ -z "$listeners" ]; then
        fail "no listener found for cloudflared (pid $pid)"
    elif grep -Eq '(0\.0\.0\.0|\*|\[::\]):[0-9]+' <<<"$listeners"; then
        fail "cloudflared listens on a wildcard address"
    else
        pass "cloudflared listens on loopback only"
    fi
else
    finding "ss with sudo is not available here; metrics listener not checked"
fi

# ---------------------------------------------------------------------------
# 8. Tunnel deleted
# ---------------------------------------------------------------------------
log "8. Tunnel deleted through the API"
connector_started=$(started_at "$CONNECTOR")
restarts_before=$(restart_count "$CONNECTOR")
delete_tunnel "$TID" || fail "could not delete the tunnel through the API"
recreated() { local id; id=$(tunnel_id); [ -n "$id" ] && [ "$id" != "$TID" ]; }
check "tunnel recreated" wait_until "new tunnel" 60 recreated
NEW_TID=$(tunnel_id)
remember_tunnel "$NEW_TID"
token_rewritten() {
    local want got
    want=$(cf GET "/accounts/$ACCOUNT_ID/cfd_tunnel/$NEW_TID/token" | jq -r '.result // empty')
    got=$(docker exec "$DOCKTAIL" cat /run/docktail-cloudflare/token 2>/dev/null)
    [ -n "$want" ] && [ "$want" = "$got" ]
}
check "token file rewritten" wait_until "new token" 60 token_rewritten
check "CNAME repointed" wait_until "repointed" 60 record_points_to "$CF_E2E_HOST_A" "$NEW_TID"
check "restart hint logged" grep -q 'docker restart' <<<"$(docker logs "$DOCKTAIL" 2>&1)"
sleep 30
if [ "$(started_at "$CONNECTOR")" != "$connector_started" ] || [ "$(restart_count "$CONNECTOR")" != "$restarts_before" ]; then
    finding "cloudflared EXITED on its own after its tunnel was deleted (the manual restart hint can go)"
else
    finding "cloudflared kept running after its tunnel was deleted (the manual restart is needed)"
fi
docker restart "$CONNECTOR" >/dev/null
if wait_until "served again" 240 serves "$CF_E2E_HOST_A" / fixture-a; then
    pass "served again through the recreated tunnel"
else
    fail "not served through the recreated tunnel (last status $(fetch "$CF_E2E_HOST_A" /))"
fi

# ---------------------------------------------------------------------------
# 9. Edge answer: backend stopped
# ---------------------------------------------------------------------------
[ -n "${GITHUB_STEP_SUMMARY:-}" ] && printf '### Cloudflare edge answers\n\n' >>"$GITHUB_STEP_SUMMARY"
log "9. Edge answer while the backend is stopped"
watch_edge "healthy route" "$CF_E2E_HOST_A" / 0
edge_ends_with 200 "healthy route"
watch_edge "backend port closed (container running)" "$CF_E2E_HOST_D" / 60 502
edge_ends_with 502 "backend port closed"
# Paused, DockTail cannot remove the rule: the state a probe sees between a
# backend stopping and the next reconcile, or while DockTail is down.
docker pause "$DOCKTAIL" >/dev/null
docker stop -t 2 e2e-cfl-a >/dev/null
watch_edge "backend container stopped, rule still there" "$CF_E2E_HOST_A" / 150 502
edge_ends_with 502 "backend container stopped, rule still there"
docker unpause "$DOCKTAIL" >/dev/null
no_a_rule() { not has_rule "$(tunnel_id)" "$CF_E2E_HOST_A"; }
check "rule of the stopped backend removed" wait_until "rule for $CF_E2E_HOST_A gone" 60 no_a_rule
watch_edge "backend container stopped, rule removed" "$CF_E2E_HOST_A" / 60 404
edge_ends_with 404 "backend container stopped, rule removed"
docker start e2e-cfl-a >/dev/null
check "served again once the backend is back" wait_until "served again" 120 serves "$CF_E2E_HOST_A" / fixture-a

# ---------------------------------------------------------------------------
# 10. Edge answer: connector stopped
# ---------------------------------------------------------------------------
log "10. Edge answer while the connector is stopped"
watch_edge "static file, first request" "$CF_E2E_HOST_A" /cached.css 0
watch_edge "static file, second request" "$CF_E2E_HOST_A" /cached.css 0
docker stop -t 30 "$CONNECTOR" >/dev/null
watch_edge "connector stopped" "$CF_E2E_HOST_A" / 120 530
edge_ends_with 530 "connector stopped"
watch_edge "connector stopped, static file the edge has cached" "$CF_E2E_HOST_A" /cached.css 0
watch_edge "connector stopped, hostname without a rule" "$CF_E2E_HOST_B" / 0
docker start "$CONNECTOR" >/dev/null
check "served again once the connector is back" wait_until "served again" 120 serves "$CF_E2E_HOST_A" / fixture-a
docker kill "$CONNECTOR" >/dev/null
watch_edge "connector killed" "$CF_E2E_HOST_A" / 180 530
edge_ends_with 530 "connector killed"
docker start "$CONNECTOR" >/dev/null
check "served again after the kill" wait_until "served again" 120 serves "$CF_E2E_HOST_A" / fixture-a

# An Access application without a policy lets nobody in: the edge redirects to
# the login page. It covers one path of this run's hostname and is deleted at
# once (and again by the exit cleanup). The documented token permissions do not
# include Access, so a refusal is a finding, not a failure.
access=$(cf POST "/accounts/$ACCOUNT_ID/access/apps" "$(jq -nc --arg n "$ACCESS_APP" --arg d "$CF_E2E_HOST_A/access-test" \
    '{name: $n, domain: $d, type: "self_hosted", session_duration: "30m", app_launcher_visible: false}')")
ACCESS_ID=$(jq -r '.result.id // empty' 2>/dev/null <<<"$access")
if [ -n "$ACCESS_ID" ]; then
    access_redirects() { edge "$CF_E2E_HOST_A" /access-test; [ "$EDGE_STATUS" = 302 ]; }
    wait_until "Access redirect" 60 access_redirects
    watch_edge "behind Cloudflare Access" "$CF_E2E_HOST_A" /access-test 0
    access_host=$(tr -d '\r' <"$WORK/edge-headers" | sed -nE 's#^location: https://([^/?]+).*#\1#Ip')
    case "$EDGE_STATUS $access_host" in
        "302 "*.cloudflareaccess.com) pass "Access answers with a 302 to *.cloudflareaccess.com" ;;
        *) fail "Access answers $EDGE_STATUS to ${access_host:-(no location)}, want 302 to *.cloudflareaccess.com" ;;
    esac
    cf DELETE "/accounts/$ACCOUNT_ID/access/apps/$ACCESS_ID" | jq -e '.success' >/dev/null || fail "could not delete the Access application"
else
    finding "Access redirect not tested: the API refused the application: $(jq -c '.errors' <<<"$access" 2>/dev/null)"
fi

# ---------------------------------------------------------------------------
# 11. Grace period over
# ---------------------------------------------------------------------------
log "11. CNAME of the stopped container after the grace period"
remaining=$((300 + 90 - (SECONDS - b_stopped_at)))
[ "$remaining" -lt 60 ] && remaining=60
check "CNAME deleted after the grace period" wait_until "CNAME for $CF_E2E_HOST_B gone" "$remaining" no_b_record

# ---------------------------------------------------------------------------
# 12. An existing tunnel adopted
# ---------------------------------------------------------------------------
log "12. Adopting an existing tunnel (CLOUDFLARE_TUNNEL)"
# create_tunnel <name> <config_src>: its ID on stdout.
create_tunnel() {
    cf POST "/accounts/$ACCOUNT_ID/cfd_tunnel" "$(jq -nc --arg n "$1" --arg s "$2" --arg p "$(head -c 32 /dev/urandom | base64 | tr -d '\n')" \
        '{name: $n, config_src: $s, tunnel_secret: $p}')" | jq -r '.result.id // empty'
}
docktail_log() { grep -q -- "$1" <<<"$(docker logs "$DOCKTAIL" 2>&1)"; }

LOCAL_TID=$(create_tunnel "$ADOPT_LOCAL_NAME" local)
remember_tunnel "$LOCAL_TID"
[ -n "$LOCAL_TID" ] || fail "could not create a locally managed tunnel"
CF_E2E_TUNNEL="$ADOPT_LOCAL_NAME" compose up -d --no-deps docktail >/dev/null 2>&1
check "locally managed tunnel refused, with the migration hint" wait_until "refusal" 60 docktail_log "remote management"
check "nothing repointed by the refused tunnel" record_points_to "$CF_E2E_HOST_A" "$NEW_TID"

ADOPT_TID=$(create_tunnel "$ADOPT_NAME" cloudflare)
remember_tunnel "$ADOPT_TID"
[ -n "$ADOPT_TID" ] || fail "could not create the tunnel to adopt"
# adopted_config: the configuration as the API stores it.
adopted_config() { cf GET "/accounts/$ACCOUNT_ID/cfd_tunnel/$ADOPT_TID/configurations" | jq -c '.result.config'; }
# foreign_part: adopted_config without the rules of DockTail's hostnames. No
# key sorting: rules, their fields and the order must come back as they were.
foreign_part() {
    adopted_config | jq -c --arg a "$CF_E2E_HOST_A" --arg b "$CF_E2E_HOST_B" --arg d "$CF_E2E_HOST_D" --arg f "$CF_E2E_HOST_F" \
        '[.ingress[] | select(.hostname as $h | [$a, $b, $d, $f] | index([$h]) | not)], (del(.ingress) | to_entries | sort_by(.key))'
}
own_rules() {
    adopted_config | jq -c --arg a "$CF_E2E_HOST_A" --arg b "$CF_E2E_HOST_B" --arg d "$CF_E2E_HOST_D" --arg f "$CF_E2E_HOST_F" \
        '[.ingress | to_entries[] | select(.value.hostname as $h | [$a, $b, $d, $f] | index([$h])) | .key]'
}
# The conflict case: a foreign rule for the hostname cfl-c asks for, without a
# DNS record (step 6's is deleted first).
cf DELETE "/zones/$ZONE_ID/dns_records/$(jq -r '.result.id' <<<"$foreign")" >/dev/null
cf PUT "/accounts/$ACCOUNT_ID/cfd_tunnel/$ADOPT_TID/configurations" "$(jq -nc --arg e "$HOST_E" --arg c "$CF_E2E_HOST_C" '{config: {
    ingress: [
        {hostname: $e, path: "^/teapot/.*$", service: "http_status:418"},
        {hostname: $e, service: "http_status:410", originRequest: {connectTimeout: 17, httpHostHeader: "foreign.internal", noTLSVerify: false}},
        {hostname: $c, service: "http://192.0.2.10:8080", originRequest: {noTLSVerify: true}},
        {service: "http_status:451"}],
    originRequest: {keepAliveConnections: 42},
    "warp-routing": {enabled: false}}}')" | jq -e '.success' >/dev/null || fail "could not write the foreign configuration"
cf POST "/zones/$ZONE_ID/dns_records" "{\"type\":\"CNAME\",\"name\":\"$HOST_E\",\"content\":\"$ADOPT_TID.cfargotunnel.com\",\"proxied\":true,\"ttl\":1}" |
    jq -e '.success' >/dev/null || fail "could not create the foreign CNAME"
foreign_e=$(records_named "$HOST_E" | jq -S -c '[.[] | {id, type, content, proxied, comment}]')
full_before=$(adopted_config | jq -c '.ingress, (del(.ingress) | to_entries | sort_by(.key))')
foreign_before=$(foreign_part)
echo "  foreign configuration: ${foreign_before//"$ZONE"/<zone>}"
check "foreign configuration has its four rules" test "$(adopted_config | jq '.ingress | length')" = "4"
foreign_same() {
    local now
    now=$(foreign_part)
    [ -n "$foreign_before" ] && [ "$now" = "$foreign_before" ] && return 0
    echo "  (now: ${now//"$ZONE"/<zone>})" >&3
    return 1
}

CF_E2E_TUNNEL="$ADOPT_NAME" compose up -d --no-deps docktail >/dev/null 2>&1 || fail "cannot restart DockTail with CLOUDFLARE_TUNNEL"
# marked: every rule of DockTail's, and no other, carries its mark.
marked() {
    adopted_config | jq -e --arg m "(docktail-$CF_E2E_INSTANCE)?" --arg a "$CF_E2E_HOST_A" --arg b "$CF_E2E_HOST_B" --arg d "$CF_E2E_HOST_D" --arg f "$CF_E2E_HOST_F" \
        'all(.ingress[]; (.hostname as $h | [$a, $b, $d, $f] | index([$h]) != null) == ((.path // "") | endswith($m)))'
}
own_first() { [ "$(own_rules)" = "$1" ]; }
check "own rules added before the foreign ones" wait_until "own rules" 90 own_first '[0,1]'
check "foreign rules byte-identical after the adoption" foreign_same
check "only DockTail's rules carry its mark" marked
check "CNAME repointed to the adopted tunnel" wait_until "repointed" 60 record_points_to "$CF_E2E_HOST_A" "$ADOPT_TID"
NEW_TID="$ADOPT_TID"
check "token of the adopted tunnel written" wait_until "token" 60 token_rewritten
check "restart hint logged" wait_until "hint" 30 docktail_log "restart cloudflared once"
docker restart "$CONNECTOR" >/dev/null
check "served through the adopted tunnel" wait_until "served" 360 serves "$CF_E2E_HOST_A" / fixture-a
check "foreign rule still answers" wait_until "410" 60 status_is "$HOST_E" / 410
check "foreign path rule still answers first" wait_until "418" 30 status_is "$HOST_E" /teapot/x 418

compose --profile b up -d --no-deps cfl-b >/dev/null 2>&1
wait_until "CNAME for $CF_E2E_HOST_B" 120 has_record "$CF_E2E_HOST_B" || fail "no CNAME for $CF_E2E_HOST_B"
check "route added to the adopted tunnel is served" wait_until "served" 180 serves "$CF_E2E_HOST_B" /b/ fixture-b
check "own rules and the path route's 404, first in the list" own_first '[0,1,2,3]'
# The foreign catch-all answers 451: a 404 can only be DockTail's fallback.
check "unmatched path of the path route does not reach the foreign catch-all" wait_until "404" 90 status_is "$CF_E2E_HOST_B" / 404
check "foreign rules byte-identical after adding a route" foreign_same

compose --profile c up -d --no-deps cfl-c >/dev/null 2>&1
check "hostname with a foreign rule reported as a conflict" wait_until "conflict log" 60 docktail_log "$CF_E2E_HOST_C .*adopted tunnel has a rule"
check "no record created for it" not has_record "$CF_E2E_HOST_C"
check "its foreign rule is untouched" foreign_same

TID="$ADOPT_TID"
v1=$(config_version)
sleep 20
v2=$(config_version)
echo "  configuration version $v1 -> $v2 over three idle reconciles"
check "idle reconciles leave the adopted configuration alone" test -n "$v1" -a "$v1" = "$v2"
connector_origin() {
    cf GET "/accounts/$ACCOUNT_ID/cfd_tunnel/$ADOPT_TID" | jq -e '[.result.connections[]? | .origin_ip // empty | select(. != "")] | length > 0'
}
check "the API names each connector's origin address" wait_until "origin_ip" 60 connector_origin
check "no edit by someone else suspected" not docktail_log "that edit may be lost"

cf POST "/zones/$ZONE_ID/dns_records" "{\"type\":\"CNAME\",\"name\":\"$WILDCARD\",\"content\":\"$ADOPT_TID.cfargotunnel.com\",\"proxied\":true,\"ttl\":1}" |
    jq -e '.success' >/dev/null || fail "could not create the wildcard CNAME"
wildcard_id=$(records_named "$WILDCARD" | jq -r '.[0].id // empty')
check "the API finds a wildcard record by its name" test -n "$wildcard_id"
# f_service <regex>: hostname f has one rule, with that service.
f_service() { adopted_config | jq -e --arg f "$CF_E2E_HOST_F" --arg s "$1" '[.ingress[] | select(.hostname == $f) | .service] | length == 1 and (.[0] | test($s))'; }
# http_status <host>: over plain HTTP, the edge has no certificate this deep.
http_status() {
    local ip
    ip=$(dig +short @1.1.1.1 "$1" A 2>/dev/null | grep -E '^[0-9.]+$' | head -1)
    [ -n "$ip" ] && curl -s -m 10 --resolve "$1:80:$ip" -o /dev/null -w '%{http_code}' "http://$1/" 2>/dev/null
}
compose --profile f up -d --no-deps cfl-f >/dev/null 2>&1
check "route under the wildcard gets its own CNAME" wait_until "CNAME" 60 record_points_to "$CF_E2E_HOST_F" "$ADOPT_TID"
check "then its rule" wait_until "rule" 30 f_service '^http://'
check "held at a 404 before that (two writes)" test "$(config_version)" = "$((v2 + 2))"
check "foreign rules byte-identical with the wildcard" foreign_same
sleep 10
finding "under the wildcard over HTTP: the route answers $(http_status "$CF_E2E_HOST_F"), a name without one $(http_status "x${CF_E2E_HOST_F#f}") (the foreign catch-all is 451)"

docker stop -t 2 e2e-cfl-a e2e-cfl-b e2e-cfl-c e2e-cfl-f >/dev/null
a_is_404() { adopted_config | jq -e --arg a "$CF_E2E_HOST_A" '[.ingress[] | select(.hostname == $a) | .service] == ["http_status:404"]'; }
check "a 404 replaces the route while its CNAME stays" wait_until "fallback rule" 60 a_is_404
check "stopped hostname does not reach the foreign catch-all" wait_until "404" 90 status_is "$CF_E2E_HOST_A" / 404
check "foreign rules byte-identical during the grace period" foreign_same
no_a_record() { [ "$(records_named "$CF_E2E_HOST_A" | jq 'length')" = "0" ]; }
check "own CNAME deleted after the grace period" wait_until "CNAME for $CF_E2E_HOST_A gone" 420 no_a_record
no_f_record() { [ "$(records_named "$CF_E2E_HOST_F" | jq 'length')" = "0" ]; }
check "CNAME under the wildcard deleted, too" wait_until "CNAME gone" 60 no_f_record
# The zone may have a wildcard CNAME of its own (only read here): it covers every
# hostname of the run, so all their 404s stay, also without this run's wildcard.
zone_wildcard=$(records_named "*.$ZONE" | jq -r --arg t "$ADOPT_TID.cfargotunnel.com" \
    '[.[] | select(.type == "CNAME") | .content | select(. == $t or (endswith(".cfargotunnel.com") | not))][0] // empty')
left_with='[0]' left_without='[]'
case "$zone_wildcard" in
    "") finding "the zone has no wildcard CNAME that counts: the 404s go with this run's wildcard" ;;
    "$ZONE" | *".$ZONE") finding "the zone has a wildcard CNAME to a name of its own: every 404 stays" ;;
    *) finding "the zone has a wildcard CNAME to a name elsewhere: every 404 stays" ;;
esac
[ -n "$zone_wildcard" ] && left_with='[0,1,2,3]' left_without='[0,1,2,3]'
only_404s() { adopted_config | jq -e --arg m "(docktail-$CF_E2E_INSTANCE)?" 'all(.ingress[] | select((.path // "") | endswith($m)); .path == $m and .service == "http_status:404")'; }
check "only the 404s a wildcard covers are left" wait_until "other rules gone" 60 own_first "$left_with"
check "and nothing but 404s" only_404s
sleep 20
check "it stays while the wildcard exists" f_service '^http_status:404$'
finding "after its CNAME was deleted, the hostname under the wildcard answers $(http_status "$CF_E2E_HOST_F")"
cf DELETE "/zones/$ZONE_ID/dns_records/$wildcard_id" | jq -e '.success' >/dev/null || fail "could not delete the wildcard CNAME"
check "404s left without this run's wildcard" wait_until "rules" 60 own_first "$left_without"
full_same() { [ "$(adopted_config | jq -c '.ingress, (del(.ingress) | to_entries | sort_by(.key))')" = "$full_before" ]; }
if [ -z "$zone_wildcard" ]; then
    check "configuration byte-identical to before the adoption" full_same
else
    sleep 20
    check "404s stay under the zone's wildcard" only_404s
    check "all four of them" own_first '[0,1,2,3]'
    check "foreign rules byte-identical to before the adoption" foreign_same
fi
check "foreign rule still answers" wait_until "410" 30 status_is "$HOST_E" / 410
check "foreign record untouched" test "$(records_named "$HOST_E" | jq -S -c '[.[] | {id, type, content, proxied, comment}]')" = "$foreign_e"
check "adopted tunnel keeps its name" test "$(list_tunnels | jq -r --arg id "$ADOPT_TID" '.[] | select(.id == $id) | .name')" = "$ADOPT_NAME"
check "no further tunnel created" test "$(run_tunnels | jq 'length')" = "1"

# ---------------------------------------------------------------------------
echo ""
echo "=== Results: $passed passed, $failed failed"
if [ "$failed" -gt 0 ]; then
    echo -e "Failures:$errors"
    echo "--- DockTail logs (last 60 lines)"
    docker logs "$DOCKTAIL" 2>&1 | tail -60
    exit 1
fi
exit 0
