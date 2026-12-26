#!/usr/bin/env bash

COMPOSE_FILE="docker-compose.e2e.yaml"
E2E_SECRETS_DIR=".e2e-secrets"
TS_CONTAINER="e2e-tailscale"
DOCKTAIL_CONTAINER="e2e-docktail"
MAX_WAIT=120
RECONCILE_WAIT=10
SCRIPT_TIMEOUT=600
MANUAL_PROTECTED_SERVICE_NAME="svc:e2e-manual-protected"
MANUAL_PROTECTED_SERVICE_PORT="80"
# Control-plane cleanup test fixtures (created directly via the Tailscale API)
ORPHAN_SERVICE_NAME="svc:e2e-orphan"           # never advertised -> DockTail should delete it
ORPHAN_SERVICE_PORT="80"
# Started with docker run by the endpoint conflict test, so compose cannot remove it
CONFLICT_CONTAINER="e2e-conflict-intruder"
API_TAILNET="${TS_TAILNET:--}"
API_BASE="https://api.tailscale.com/api/v2"

# Kill the script if it runs longer than SCRIPT_TIMEOUT seconds
( sleep "$SCRIPT_TIMEOUT" && echo "ERROR: E2E script timed out after ${SCRIPT_TIMEOUT}s" && kill $$ ) 2>/dev/null &
TIMEOUT_PID=$!

passed=0
failed=0
errors=""

# --- Logging ---
log()  { echo ""; echo "=== $1"; }
pass() { echo "  PASS: $1"; passed=$((passed + 1)); }
fail() { echo "  FAIL: $1"; failed=$((failed + 1)); errors="${errors}\n  - $1"; }

# --- Cleanup ---
cleanup() {
    log "Cleaning up"
    kill "$TIMEOUT_PID" 2>/dev/null || true
    docker rm -f "$CONFLICT_CONTAINER" e2e-redirect e2e-caps e2e-funnel-tls e2e-funnel-restart >/dev/null 2>&1 || true
    docker compose -f "$COMPOSE_FILE" down -v --remove-orphans 2>/dev/null || true
    sweep_e2e_services
    rm -rf "$E2E_SECRETS_DIR"
}
trap cleanup EXIT

# --- Preflight (strict mode for setup) ---
set -euo pipefail

if [ -n "${TS_AUTHKEY:-}" ]; then
    echo "  Using provided TS_AUTHKEY"
elif [ -n "${TS_OAUTH_CLIENT_ID:-}" ] && [ -n "${TS_OAUTH_CLIENT_SECRET:-}" ]; then
    echo "  Generating ephemeral auth key from OAuth credentials..."
    TS_TAILNET="${TS_TAILNET:--}"

    # Get OAuth token
    TOKEN_RESPONSE=$(curl -s -X POST "https://api.tailscale.com/api/v2/oauth/token" \
        -u "${TS_OAUTH_CLIENT_ID}:${TS_OAUTH_CLIENT_SECRET}" \
        -d "grant_type=client_credentials")
    TS_TOKEN=$(echo "$TOKEN_RESPONSE" | jq -r '.access_token // empty')
    if [ -z "$TS_TOKEN" ]; then
        echo "ERROR: Failed to get OAuth token"
        echo "$TOKEN_RESPONSE"
        exit 1
    fi

    # Generate ephemeral auth key
    KEY_RESPONSE=$(curl -s -X POST "https://api.tailscale.com/api/v2/tailnet/${TS_TAILNET}/keys" \
        -H "Authorization: Bearer ${TS_TOKEN}" \
        -H "Content-Type: application/json" \
        -d '{
            "capabilities": {
                "devices": {
                    "create": {
                        "reusable": false,
                        "ephemeral": true,
                        "tags": ["tag:ci-test"]
                    }
                }
            },
            "expirySeconds": 600
        }')
    TS_AUTHKEY=$(echo "$KEY_RESPONSE" | jq -r '.key // empty')
    if [ -z "$TS_AUTHKEY" ]; then
        echo "ERROR: Failed to generate auth key"
        echo "$KEY_RESPONSE"
        exit 1
    fi
    export TS_AUTHKEY
    echo "  Auth key generated (ephemeral, expires in 10 min)"
else
    echo "ERROR: Either TS_AUTHKEY or TS_OAUTH_CLIENT_ID + TS_OAUTH_CLIENT_SECRET is required"
    exit 1
fi

mkdir -p "$E2E_SECRETS_DIR"
chmod 700 "$E2E_SECRETS_DIR"
printf '%s\n' "${TS_OAUTH_CLIENT_ID:-}" > "$E2E_SECRETS_DIR/tailscale_oauth_client_id"
printf '%s\n' "${TS_OAUTH_CLIENT_SECRET:-}" > "$E2E_SECRETS_DIR/tailscale_oauth_client_secret"
chmod 600 "$E2E_SECRETS_DIR/tailscale_oauth_client_id" "$E2E_SECRETS_DIR/tailscale_oauth_client_secret"
echo "  DockTail OAuth credentials prepared as file-backed secrets"

# ==============================================================================
# Helpers
# ==============================================================================

# Cache serve status to avoid repeated exec calls within a test group
SERVE_STATUS_CACHE=""

refresh_serve_status() {
    SERVE_STATUS_CACHE=$(docker exec "$TS_CONTAINER" tailscale serve status --json 2>/dev/null || echo "{}")
}

# Poll until a service reaches an exact port/protocol state. Container
# replacement legitimately produces a brief remove-then-add window while the
# stop/die/start events are reconciled, so update checks must wait for the final
# state instead of sampling that transition at a fixed instant.
wait_for_service_state() {
    local name="svc:$1"
    local expected_port="$2"
    local expected_proto="$3"
    local timeout="${4:-30}"
    local elapsed=0
    local actual_port terminate_tls is_https is_http actual_proto

    while [ "$elapsed" -lt "$timeout" ]; do
        refresh_serve_status
        actual_port=$(first_served_port "$name")
        if [ "$actual_port" = "$expected_port" ]; then
            terminate_tls=$(echo "$SERVE_STATUS_CACHE" | jq -r ".Services[\"$name\"].TCP[\"$actual_port\"].TerminateTLS // empty" 2>/dev/null || true)
            is_https=$(echo "$SERVE_STATUS_CACHE" | jq -r ".Services[\"$name\"].TCP[\"$actual_port\"].HTTPS // false" 2>/dev/null || true)
            is_http=$(echo "$SERVE_STATUS_CACHE" | jq -r ".Services[\"$name\"].TCP[\"$actual_port\"].HTTP // false" 2>/dev/null || true)
            if [ -n "$terminate_tls" ]; then
                actual_proto="tls-terminated-tcp"
            elif [ "$is_https" = "true" ]; then
                actual_proto="https"
            elif [ "$is_http" = "true" ]; then
                actual_proto="http"
            else
                actual_proto="tcp"
            fi
            if [ "$actual_proto" = "$expected_proto" ]; then
                return 0
            fi
        fi
        sleep 1
        elapsed=$((elapsed + 1))
    done

    fail "$name did not converge to $expected_proto/$expected_port within ${timeout}s"
    return 1
}

# Poll until a TCP handler reports the expected PROXY protocol version.
# 0 / omitted means the header is not being sent. Used after label changes
# because container replacement briefly drains the old serve config.
wait_for_proxy_protocol() {
    local name="svc:$1"
    local expected="$2"
    local timeout="${3:-30}"
    local elapsed=0
    local port actual

    while [ "$elapsed" -lt "$timeout" ]; do
        refresh_serve_status
        port=$(first_served_port "$name")
        if [ -n "$port" ]; then
            actual=$(echo "$SERVE_STATUS_CACHE" | jq -r ".Services[\"$name\"].TCP[\"$port\"].ProxyProtocol // 0" 2>/dev/null || echo "0")
            if [ "$actual" = "$expected" ]; then
                return 0
            fi
        fi
        sleep 1
        elapsed=$((elapsed + 1))
    done

    fail "$name did not converge to PROXY protocol $expected within ${timeout}s"
    return 1
}

# Ports a service serves itself, sorted, as a JSON array. A port-80 HTTP
# redirect (docktail.service.http-redirect, on by default for https) is left
# out, so "the port" of an HTTPS service is still its HTTPS port.
served_ports() {
    echo "$SERVE_STATUS_CACHE" | jq -c --arg n "$1" '
        (.Services[$n] // {}) as $s
        | [($s.TCP // {}) | keys[] | . as $p
           | select(([($s.Web // {}) | to_entries[] | select(.key | endswith(":" + $p))
                      | .value.Handlers[]?.Redirect // empty] | length) == 0)]' 2>/dev/null || echo "[]"
}

first_served_port() {
    served_ports "$1" | jq -r '.[0] // empty' 2>/dev/null || true
}

# Check if a service exists in the serve status
assert_service_exists() {
    local name="svc:$1"
    if echo "$SERVE_STATUS_CACHE" | jq -e ".Services[\"$name\"]" >/dev/null 2>&1; then
        pass "$name exists"
    else
        fail "$name not found"
    fi
}

assert_service_not_exists() {
    local name="svc:$1"
    if echo "$SERVE_STATUS_CACHE" | jq -e ".Services[\"$name\"]" >/dev/null 2>&1; then
        fail "$name still exists (expected removal)"
    else
        pass "$name removed"
    fi
}

# Check that a service has a specific port in its TCP config
assert_service_port() {
    local name="svc:$1"
    local expected_port="$2"
    local actual
    actual=$(first_served_port "$name")
    if [ "$actual" = "$expected_port" ]; then
        pass "$name has port $expected_port"
    else
        fail "$name expected port $expected_port, got '${actual:-<none>}'"
    fi
}

# Check that a service has a specific port anywhere in its TCP config (multi-port aware)
assert_service_has_port() {
    local name="svc:$1"
    local expected_port="$2"
    if ! echo "$SERVE_STATUS_CACHE" | jq -e ".Services[\"$name\"]" >/dev/null 2>&1; then
        fail "$name not found (checking for port $expected_port)"
        return
    fi
    if echo "$SERVE_STATUS_CACHE" | jq -e ".Services[\"$name\"].TCP[\"$expected_port\"]" >/dev/null 2>&1; then
        pass "$name has port $expected_port"
    else
        local actual_ports
        actual_ports=$(echo "$SERVE_STATUS_CACHE" | jq -r ".Services[\"$name\"].TCP | keys | join(\", \")" 2>/dev/null || echo "<none>")
        fail "$name expected port $expected_port, available ports: $actual_ports"
    fi
}

# Check the number of TCP ports a service serves (a port-80 redirect excluded)
assert_service_port_count() {
    local name="svc:$1"
    local expected_count="$2"
    local actual_count
    actual_count=$(served_ports "$name" | jq -r 'length' 2>/dev/null || echo "0")
    if [ "$actual_count" = "$expected_count" ]; then
        pass "$name has $expected_count port(s)"
    else
        fail "$name expected $expected_count port(s), got $actual_count"
    fi
}

# Check service protocol via TCP config flags
# "tls-terminated-tcp" = TerminateTLS set, "http" = HTTP:true,
# "https" = HTTPS:true, "tcp" = none of those fields set.
assert_service_protocol() {
    local name="svc:$1"
    local expected_proto="$2"
    local port
    port=$(first_served_port "$name")
    if [ -z "$port" ]; then
        fail "$name protocol check: no TCP config found"
        return
    fi

    local terminate_tls is_https is_http actual
    terminate_tls=$(echo "$SERVE_STATUS_CACHE" | jq -r ".Services[\"$name\"].TCP[\"$port\"].TerminateTLS // empty" 2>/dev/null || true)
    is_https=$(echo "$SERVE_STATUS_CACHE" | jq -r ".Services[\"$name\"].TCP[\"$port\"].HTTPS // false" 2>/dev/null || true)
    is_http=$(echo "$SERVE_STATUS_CACHE" | jq -r ".Services[\"$name\"].TCP[\"$port\"].HTTP // false" 2>/dev/null || true)

    if [ -n "$terminate_tls" ]; then
        actual="tls-terminated-tcp"
    elif [ "$is_https" = "true" ]; then
        actual="https"
    elif [ "$is_http" = "true" ]; then
        actual="http"
    else
        actual="tcp"
    fi

    if [ "$actual" = "$expected_proto" ]; then
        pass "$name protocol is $expected_proto"
    else
        fail "$name expected protocol $expected_proto, got $actual"
    fi
}

# Check PROXY protocol version on the TCP handler (0 / omitted means unset).
assert_service_proxy_protocol() {
    local name="svc:$1"
    local expected="$2"
    local port
    port=$(first_served_port "$name")
    if [ -z "$port" ]; then
        fail "$name proxy-protocol check: no TCP config found"
        return
    fi

    local actual
    actual=$(echo "$SERVE_STATUS_CACHE" | jq -r ".Services[\"$name\"].TCP[\"$port\"].ProxyProtocol // 0" 2>/dev/null || echo "0")
    if [ "$actual" = "$expected" ]; then
        pass "$name PROXY protocol is $expected"
    else
        fail "$name expected PROXY protocol $expected, got $actual"
    fi
}

# App capabilities on port $2 of svc:$1, sorted, comma-separated.
service_app_caps() {
    echo "$SERVE_STATUS_CACHE" | jq -r --arg n "svc:$1" --arg p ":$2" \
        '[(.Services[$n].Web // {}) | to_entries[] | select(.key | endswith($p))
          | .value.Handlers[]?.AcceptAppCaps // [] | .[]] | sort | join(",")' 2>/dev/null || true
}

assert_service_app_caps() {
    local actual
    actual=$(service_app_caps "$1" "$2")
    if [ "$actual" = "$3" ]; then
        pass "svc:$1 port $2 accepts app capabilities [$3]"
    else
        fail "svc:$1 port $2 expected app capabilities [$3], got [$actual]"
    fi
}

# Check that the destination proxy URL contains a substring
assert_service_destination_contains() {
    local name="svc:$1"
    local expected_substr="$2"
    local dest
    dest=$(echo "$SERVE_STATUS_CACHE" | jq -r "[.Services[\"$name\"].Web[].Handlers[].Proxy // empty] | first // empty" 2>/dev/null || true)
    if [ -z "$dest" ]; then
        # For TCP services, Web section may be empty - skip destination check
        pass "$name destination check skipped (TCP/no Web config)"
        return
    fi
    if echo "$dest" | grep -q "$expected_substr"; then
        pass "$name destination contains '$expected_substr'"
    else
        fail "$name destination '$dest' does not contain '$expected_substr'"
    fi
}

# Check the configured HTTP(S) handler path.
assert_service_path() {
    local name="svc:$1"
    local expected_path="$2"
    if echo "$SERVE_STATUS_CACHE" | jq -e --arg name "$name" --arg path "$expected_path" '.Services[$name].Web[].Handlers[$path].Proxy? | strings | select(length > 0)' >/dev/null 2>&1; then
        pass "$name serves path $expected_path"
    else
        fail "$name path $expected_path not found"
    fi
}

# Check funnel status
get_funnel_status() {
    docker exec "$TS_CONTAINER" tailscale funnel status --json 2>/dev/null || echo "{}"
}

create_manual_protected_service() {
    docker exec "$TS_CONTAINER" tailscale serve \
        --service="$MANUAL_PROTECTED_SERVICE_NAME" \
        --http="$MANUAL_PROTECTED_SERVICE_PORT" \
        http://127.0.0.1:19080 >/dev/null 2>&1
}

clear_manual_protected_service() {
    docker exec "$TS_CONTAINER" tailscale serve clear "$MANUAL_PROTECTED_SERVICE_NAME" >/dev/null 2>&1 || true
}

assert_funnel_active() {
    local port="$1"
    local funnel_status
    funnel_status=$(get_funnel_status)
    if echo "$funnel_status" | jq -e ".AllowFunnel | to_entries[] | select(.key | endswith(\":$port\"))" >/dev/null 2>&1; then
        pass "funnel active on port $port"
    else
        fail "funnel not found on port $port"
    fi
}

assert_funnel_path() {
    local port="$1"
    local path="$2"
    local funnel_status
    funnel_status=$(get_funnel_status)
    if echo "$funnel_status" | jq -e --arg port "$port" --arg path "$path" '.Web | to_entries[] | select(.key | endswith(":" + $port)) | .value.Handlers[$path].Proxy? | strings | select(length > 0)' >/dev/null 2>&1; then
        pass "funnel path $path active on port $port"
    else
        fail "funnel path $path not found on port $port"
    fi
}

# Poll until public port $1 is served as a funnel with TCP forwarding
# ($2 = tcp or tls-terminated-tcp).
wait_for_tcp_funnel() {
    local port="$1" proto="$2" timeout="${3:-$((RECONCILE_WAIT * 3))}" elapsed=0 status
    while [ "$elapsed" -lt "$timeout" ]; do
        status=$(get_funnel_status)
        if jq -e --arg p "$port" --arg proto "$proto" '
            (.TCP[$p].TCPForward // "") != ""
            and (((.TCP[$p].TerminateTLS // "") != "") == ($proto == "tls-terminated-tcp"))
            and any((.AllowFunnel // {}) | to_entries[]; .value and (.key | endswith(":" + $p)))' \
            >/dev/null 2>&1 <<<"$status"; then
            pass "$proto funnel active on port $port"
            return 0
        fi
        sleep 1
        elapsed=$((elapsed + 1))
    done
    fail "$proto funnel not active on port $port after ${timeout}s: $(jq -c '{TCP, AllowFunnel}' <<<"$status" 2>/dev/null)"
    return 1
}

# Poll until public port $1 is completely gone. The funnel on 443 has to be in
# the same status, so a failed or empty read never counts as "gone".
wait_for_funnel_gone() {
    local port="$1" timeout="${2:-$((RECONCILE_WAIT * 3))}" elapsed=0 status
    while [ "$elapsed" -lt "$timeout" ]; do
        status=$(get_funnel_status)
        if jq -e --arg p "$port" '
            ((.AllowFunnel // {}) | keys) as $public
            | any($public[]; endswith(":443"))
            and (any($public[]; endswith(":" + $p)) | not)
            and ((.TCP // {}) | has($p) | not)' >/dev/null 2>&1 <<<"$status"; then
            pass "funnel on port $port is gone"
            return 0
        fi
        sleep 1
        elapsed=$((elapsed + 1))
    done
    fail "funnel on port $port is STILL PUBLIC after ${timeout}s: $(jq -c '{TCP, AllowFunnel}' <<<"$status" 2>/dev/null)"
    return 1
}

wait_for_docktail_log() {
    local pattern="$1"
    local timeout="${2:-$RECONCILE_WAIT}"
    local elapsed=0
    local logs

    while [ "$elapsed" -lt "$timeout" ]; do
        logs=$(docker logs "$DOCKTAIL_CONTAINER" 2>&1 || true)
        if grep -q -- "$pattern" <<<"$logs"; then
            pass "docktail log contains '$pattern'"
            return 0
        fi
        sleep 1
        elapsed=$((elapsed + 1))
    done

    fail "docktail log missing '$pattern'"
    return 1
}

# --- Tailscale Control Plane API helpers (for unused-service cleanup tests) ---

# Mint a fresh OAuth access token. Echoes the token, or empty if no creds.
mint_api_token() {
    if [ -z "${TS_OAUTH_CLIENT_ID:-}" ] || [ -z "${TS_OAUTH_CLIENT_SECRET:-}" ]; then
        echo ""
        return
    fi
    curl -s -X POST "${API_BASE}/oauth/token" \
        -u "${TS_OAUTH_CLIENT_ID}:${TS_OAUTH_CLIENT_SECRET}" \
        -d "grant_type=client_credentials" 2>/dev/null \
        | jq -r '.access_token // empty' 2>/dev/null || echo ""
}

# Print the HTTP status code of GET on a service definition (200 exists, 404 gone).
api_service_status() {
    local token="$1" name="$2"
    curl -s -o /dev/null -w "%{http_code}" \
        -H "Authorization: Bearer ${token}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/${name}" 2>/dev/null || echo "000"
}

# Create/update a service definition via PUT. Echoes HTTP status code.
api_create_service() {
    local token="$1" name="$2"
    curl -s -o /dev/null -w "%{http_code}" -X PUT \
        -H "Authorization: Bearer ${token}" \
        -H "Content-Type: application/json" \
        -d "{\"name\":\"${name}\",\"tags\":[\"tag:ci-test-container\"],\"ports\":[\"tcp:${ORPHAN_SERVICE_PORT}\"]}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/${name}" 2>/dev/null || echo "000"
}

# Print the "comment" (description) of a service definition, empty if unset/gone.
api_service_comment() {
    local token="$1" name="$2"
    curl -s -H "Authorization: Bearer ${token}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/${name}" 2>/dev/null \
        | jq -r '.comment // empty' 2>/dev/null || echo ""
}

# Assert that a Control Plane service definition carries exactly the expected
# tags (order-independent). The tags a service carries are NOT visible in
# `tailscale serve status`; they only live in the service definition on the
# control plane, so this is the only way to actually verify tag parsing.
# Polls until the tags converge on the expected set (the definition is created
# asynchronously during reconciliation), so the check reflects the reconciled
# result rather than the first partial/empty response. Usage:
# assert_service_tags <token> <service-name> <tag>...
assert_service_tags() {
    local token="$1" name="svc:$2"
    shift 2
    local expected actual=""
    expected=$(jq -rn --args '$ARGS.positional | sort | join(",")' "$@")

    local attempt
    for attempt in $(seq 1 20); do
        actual=$(curl -s -H "Authorization: Bearer ${token}" \
            "${API_BASE}/tailnet/${API_TAILNET}/services/${name}" 2>/dev/null \
            | jq -r '(.tags // []) | sort | join(",")' 2>/dev/null || true)
        if [ "$actual" = "$expected" ]; then
            break
        fi
        sleep 2
    done

    if [ "$actual" = "$expected" ]; then
        pass "$name has tags [$expected]"
    else
        fail "$name expected tags [$expected], got [${actual:-<none>}]"
    fi
}

# Simulate a manual admin-console edit on an existing service definition:
# fetch the current definition, overwrite its tags and comment, and PUT it
# back with name/addrs/ports preserved. Echoes the PUT HTTP status code.
# Usage: api_tamper_service_tags <token> <svc:name> <comment> <tag>...
api_tamper_service_tags() {
    local token="$1" name="$2" comment="$3"
    shift 3
    local current payload
    current=$(curl -s -H "Authorization: Bearer ${token}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/${name}" 2>/dev/null)
    payload=$(echo "$current" | jq -c --arg comment "$comment" --args \
        '.tags = $ARGS.positional | .comment = $comment' "$@" 2>/dev/null)
    if [ -z "$payload" ]; then
        echo "000"
        return
    fi
    curl -s -o /dev/null -w "%{http_code}" -X PUT \
        -H "Authorization: Bearer ${token}" \
        -H "Content-Type: application/json" \
        -d "$payload" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/${name}" 2>/dev/null || echo "000"
}

# Delete a service definition (best effort).
api_delete_service() {
    local token="$1" name="$2"
    curl -s -o /dev/null -X DELETE \
        -H "Authorization: Bearer ${token}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/${name}" 2>/dev/null || true
}

# Best-effort removal of any leftover e2e-* service definitions so repeated CI
# runs against the shared tailnet don't accumulate orphaned services.
sweep_e2e_services() {
    local token leftovers name
    token=$(mint_api_token)
    [ -z "$token" ] && return 0
    leftovers=$(curl -s -H "Authorization: Bearer ${token}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services" 2>/dev/null \
        | jq -r '.vipServices[]?.name // empty' 2>/dev/null | grep '^svc:e2e-' || true)
    for name in $leftovers; do
        api_delete_service "$token" "$name"
        echo "  Swept leftover service $name"
    done
}

# ==============================================================================
# Start the stack
# ==============================================================================

log "Building and starting E2E stack"
docker compose -f "$COMPOSE_FILE" up -d --build

log "Waiting for Tailscale to connect"
elapsed=0
while [ $elapsed -lt $MAX_WAIT ]; do
    if docker exec "$TS_CONTAINER" tailscale status --json 2>/dev/null | jq -e '.BackendState == "Running"' >/dev/null 2>&1; then
        break
    fi
    sleep 2
    elapsed=$((elapsed + 2))
done
if [ $elapsed -ge $MAX_WAIT ]; then
    echo "ERROR: Tailscale did not connect within ${MAX_WAIT}s"
    docker logs "$TS_CONTAINER" 2>&1 | tail -30
    exit 1
fi
echo "  Tailscale connected after ${elapsed}s"

# Give Tailscale a moment to fully register with the control plane
# BackendState=Running means authenticated, but service registration needs
# the control plane handshake to complete
log "Waiting for Tailscale to be fully ready for service registration"
sleep 10
echo "  Ready"

log "Waiting for DockTail to reconcile"
sleep "$RECONCILE_WAIT"

# Switch to non-strict mode for test assertions
set +e

# Get the initial serve status once
refresh_serve_status
echo "  Services found: $(echo "$SERVE_STATUS_CACHE" | jq -r '.Services | keys | join(", ")' 2>/dev/null || echo 'none')"

# ==============================================================================
# 1. Protocol Variations
# ==============================================================================

log "1. Protocol Variations"

echo "  --- HTTP ---"
assert_service_exists       "e2e-proto-http"
assert_service_port         "e2e-proto-http" "80"
assert_service_protocol     "e2e-proto-http" "http"
assert_service_destination_contains "e2e-proto-http" "http://"
assert_service_path         "e2e-proto-http" "/api"

echo "  --- HTTPS ---"
assert_service_exists       "e2e-proto-https"
assert_service_port         "e2e-proto-https" "443"
assert_service_protocol     "e2e-proto-https" "https"
assert_service_destination_contains "e2e-proto-https" "http://"  # backend is http, service is https

echo "  --- TCP ---"
assert_service_exists       "e2e-proto-tcp"
assert_service_port         "e2e-proto-tcp" "5432"
assert_service_protocol     "e2e-proto-tcp" "tcp"

echo "  --- TLS-terminated TCP ---"
assert_service_exists       "e2e-proto-tls-terminated-tcp"
assert_service_port         "e2e-proto-tls-terminated-tcp" "6697"
assert_service_protocol     "e2e-proto-tls-terminated-tcp" "tls-terminated-tcp"

echo "  --- TCP with PROXY protocol v2 ---"
assert_service_exists       "e2e-proxy-protocol"
assert_service_port         "e2e-proxy-protocol" "8443"
assert_service_protocol     "e2e-proxy-protocol" "tcp"
assert_service_proxy_protocol "e2e-proxy-protocol" "2"
assert_service_proxy_protocol "e2e-proto-tcp" "0"

echo "  --- App capabilities (issue #137) ---"
assert_service_exists       "e2e-caps"
assert_service_app_caps     "e2e-caps" "80" "example.com/cap/one"
assert_service_app_caps     "e2e-caps-https" "443" "example.com/cap/one,example.com/cap/two"
if echo "$SERVE_STATUS_CACHE" | jq -e '[.Services["svc:e2e-caps-https"].Web | to_entries[] | select(.key | endswith(":80")) | .value.Handlers["/"].Redirect // empty] | length == 1' >/dev/null 2>&1; then
    pass "svc:e2e-caps-https also has the HTTP redirect"
else
    fail "svc:e2e-caps-https has no HTTP redirect"
fi
assert_service_app_caps     "e2e-caps-idx" "8080" "example.com/cap/three"
assert_service_app_caps     "e2e-proto-http" "80" ""
assert_service_not_exists   "e2e-caps-tcp"
wait_for_docktail_log "docktail.service.accept-app-caps is only supported for HTTP/HTTPS services"

echo "  --- HTTP + proxy-protocol is rejected ---"
assert_service_not_exists   "e2e-proxy-protocol-http"
wait_for_docktail_log "docktail.service.proxy-protocol is only supported for TCP forwarding"

echo "  --- Indexed TCP service has its own proxy-protocol ---"
assert_service_exists       "e2e-proxy-protocol-web"
assert_service_protocol     "e2e-proxy-protocol-web" "http"
assert_service_proxy_protocol "e2e-proxy-protocol-web" "0"
assert_service_exists       "e2e-proxy-protocol-idx"
assert_service_port         "e2e-proxy-protocol-idx" "9000"
assert_service_protocol     "e2e-proxy-protocol-idx" "tcp"
assert_service_proxy_protocol "e2e-proxy-protocol-idx" "2"

echo "  --- Change fixture starts without PROXY protocol ---"
assert_service_exists       "e2e-proxy-protocol-change"
assert_service_port         "e2e-proxy-protocol-change" "9001"
assert_service_protocol     "e2e-proxy-protocol-change" "tcp"
assert_service_proxy_protocol "e2e-proxy-protocol-change" "0"

# ==============================================================================
# 2. Smart Defaults
# ==============================================================================

log "2. Smart Defaults"

echo "  --- Minimal (→ http/80) ---"
assert_service_exists       "e2e-default-minimal"
assert_service_port         "e2e-default-minimal" "80"
assert_service_protocol     "e2e-default-minimal" "http"

echo "  --- service-port=443 only (→ https/443) ---"
assert_service_exists       "e2e-default-port443"
assert_service_port         "e2e-default-port443" "443"
assert_service_protocol     "e2e-default-port443" "https"

echo "  --- service-protocol=https only (→ https/443) ---"
assert_service_exists       "e2e-default-proto-https"
assert_service_port         "e2e-default-proto-https" "443"
assert_service_protocol     "e2e-default-proto-https" "https"

echo "  --- backend tcp, no service config (→ tcp/80) ---"
assert_service_exists       "e2e-default-tcp-backend"
assert_service_port         "e2e-default-tcp-backend" "80"
assert_service_protocol     "e2e-default-tcp-backend" "tcp"

# ==============================================================================
# 3. Network Modes
# ==============================================================================

log "3. Network Modes"

echo "  --- Custom Docker network ---"
assert_service_exists       "e2e-net-custom"
assert_service_destination_contains "e2e-net-custom" "http://"

echo "  --- Published ports (direct=false) ---"
assert_service_exists       "e2e-net-published"
assert_service_destination_contains "e2e-net-published" "127.0.0.1:19080"

echo "  --- Host networking ---"
assert_service_exists       "e2e-net-host"
assert_service_destination_contains "e2e-net-host" "127.0.0.1:80"

echo "  --- target port 443 (→ http/80) ---"
assert_service_exists       "e2e-default-target443"
assert_service_port         "e2e-default-target443" "80"
assert_service_protocol     "e2e-default-target443" "http"

# ==============================================================================
# 4. Funnel
# ==============================================================================

log "4. Funnel"
echo "  --- service + funnel ---"
assert_service_exists       "e2e-funnel"
assert_funnel_active        "443"
assert_funnel_path          "443" "/"
assert_funnel_path          "443" "/e2e-path"

echo "  --- funnel only ---"
assert_service_not_exists   "e2e-funnel-only"
assert_funnel_active        "8443"

# ==============================================================================
# 5. Custom Tags
# ==============================================================================

log "5. Custom Tags"
assert_service_exists       "e2e-custom-tags"

# The container sets `docktail.tags=tag:web,tag:production` (comma-separated).
# Verify BOTH tags actually landed on the service definition in the control
# plane. This guards the comma-splitting tag parser: a regression that dropped
# the second tag, mis-split the value, or ignored the label would be caught
# here (an exact, order-independent match), whereas the existence check above
# would still pass. The tags are only visible via the Control Plane API, not
# `tailscale serve status`, so this needs an OAuth token — without one we fail
# loudly rather than silently skip the verification.
CUSTOM_TAGS_TOKEN=$(mint_api_token)
if [ -z "$CUSTOM_TAGS_TOKEN" ]; then
    fail "no OAuth credentials available to verify custom tags via Control Plane API"
else
    assert_service_tags "$CUSTOM_TAGS_TOKEN" "e2e-custom-tags" "tag:web" "tag:production"
fi

# ==============================================================================
# 6. Multiple Ports
# ==============================================================================

log "6. Multiple Services from One Container"

echo "  --- Primary service + one indexed service ---"
assert_service_exists       "e2e-multiport"
assert_service_has_port     "e2e-multiport" "443"
assert_service_exists       "e2e-multiport-secondary"
assert_service_has_port     "e2e-multiport-secondary" "8080"

echo "  --- Primary service + two indexed services (non-contiguous) ---"
assert_service_exists       "e2e-multiport-three"
assert_service_has_port     "e2e-multiport-three" "443"
assert_service_exists       "e2e-multiport-three-b"
assert_service_has_port     "e2e-multiport-three-b" "3000"
assert_service_exists       "e2e-multiport-three-c"
assert_service_has_port     "e2e-multiport-three-c" "5000"

# ==============================================================================
# 7. Ignored Container (no docktail labels)
# ==============================================================================

log "7. Ignored Container"
assert_service_not_exists   "e2e-ignored"

# ==============================================================================
# 8. Ignore Service Names: keep manual svc:* entries
# ==============================================================================

log "8. Ignore Service Names"

echo "  --- Creating manual protected service ---"
clear_manual_protected_service
create_manual_protected_service
refresh_serve_status
assert_service_exists       "e2e-manual-protected"
assert_service_port         "e2e-manual-protected" "$MANUAL_PROTECTED_SERVICE_PORT"
assert_service_protocol     "e2e-manual-protected" "http"
assert_service_destination_contains "e2e-manual-protected" "127.0.0.1:19080"

echo "  Waiting for reconciliation while protected service exists..."
sleep "$RECONCILE_WAIT"
refresh_serve_status

echo "  --- Post-reconcile: manual protected service should still exist ---"
assert_service_exists       "e2e-manual-protected"
assert_service_port         "e2e-manual-protected" "$MANUAL_PROTECTED_SERVICE_PORT"
wait_for_docktail_log "Skipping removal for ignored service"

echo "  --- Cleaning up manual protected service ---"
clear_manual_protected_service
refresh_serve_status
assert_service_not_exists   "e2e-manual-protected"

# ==============================================================================
# 9. Lifecycle: service removal on container stop
# ==============================================================================

log "9. Lifecycle"

echo "  --- Pre-check: lifecycle service exists ---"
assert_service_exists       "e2e-lifecycle"

echo "  --- Stopping container ---"
docker stop e2e-lifecycle >/dev/null 2>&1 || true
echo "  Waiting for reconciliation after stop..."
sleep "$RECONCILE_WAIT"
refresh_serve_status

echo "  --- Post-stop: service should be removed ---"
assert_service_not_exists   "e2e-lifecycle"

echo "  --- Other services unaffected ---"
assert_service_exists       "e2e-proto-http"
assert_service_exists       "e2e-proto-https"

# ==============================================================================
# 9a. Stale TCP Funnels
# ==============================================================================
#
# DockTail could not parse a funnel status that contained a TCP funnel and took
# it for "no funnels", so the funnel stayed public after its container was gone.

log "9a. Stale TCP Funnels"

echo "  --- TCP funnel is up ---"
wait_for_tcp_funnel         "10000" "tcp"
echo "  Status: $(get_funnel_status | jq -c '{TCP, AllowFunnel}')"

echo "  --- TCP funnel is not set up again every cycle ---"
count_funnel_enables() {
    docker logs "$DOCKTAIL_CONTAINER" 2>&1 | grep "Enabling funnel" | grep -c "e2e-funnel-tcp"
}
enables_before=$(count_funnel_enables)
sleep "$RECONCILE_WAIT"
enables_after=$(count_funnel_enables)
if [ "$enables_before" -ge 1 ] && [ "$enables_before" = "$enables_after" ]; then
    pass "TCP funnel is stable ($enables_after setup(s))"
else
    fail "TCP funnel was set up again while unchanged ($enables_before -> $enables_after)"
fi

echo "  --- Stopping the container takes the funnel offline ---"
docker stop e2e-funnel-tcp >/dev/null 2>&1 || true
wait_for_funnel_gone        "10000"

echo "  --- Removing the container takes a TLS-terminated funnel offline ---"
docker run -d \
    --name e2e-funnel-tls \
    --restart no \
    --label "docktail.funnel.enable=true" \
    --label "docktail.funnel.port=80" \
    --label "docktail.funnel.funnel-port=10000" \
    --label "docktail.funnel.protocol=tls-terminated-tcp" \
    nginx:alpine >/dev/null 2>&1
wait_for_tcp_funnel         "10000" "tls-terminated-tcp"
docker rm -f e2e-funnel-tls >/dev/null 2>&1 || true
wait_for_funnel_gone        "10000"

echo "  --- Other funnels and services unaffected ---"
refresh_serve_status
assert_funnel_path          "443" "/"
assert_funnel_path          "443" "/e2e-path"
assert_funnel_active        "8443"
assert_service_exists       "e2e-funnel"
assert_service_exists       "e2e-proto-tcp"

echo "  --- HTTPS funnel on its own port is removed ---"
docker stop e2e-funnel-only >/dev/null 2>&1 || true
wait_for_funnel_gone        "8443"

echo "  --- HTTPS funnel path on a shared port is removed, the root path stays ---"
docker stop e2e-funnel-path >/dev/null 2>&1 || true
path_gone=false
for _ in $(seq 1 $((RECONCILE_WAIT * 3))); do
    if get_funnel_status | jq -e '[.Web | to_entries[] | select(.key | endswith(":443")) | .value.Handlers]
        | any(has("/")) and (any(has("/e2e-path")) | not)' >/dev/null 2>&1; then
        path_gone=true
        break
    fi
    sleep 1
done
if [ "$path_gone" = true ]; then
    pass "funnel path /e2e-path removed, / still served"
else
    fail "funnel path /e2e-path not removed cleanly: $(get_funnel_status | jq -c '{Web, AllowFunnel}')"
fi
assert_funnel_active        "443"

# ==============================================================================
# 10. Service Update: change protocol from HTTP to HTTPS
# ==============================================================================

log "10. Service Update"

echo "  --- Pre-check: update service is HTTP/80 ---"
assert_service_exists       "e2e-update"
assert_service_port         "e2e-update" "80"
assert_service_protocol     "e2e-update" "http"

echo "  --- Recreating container with HTTPS labels ---"
docker stop e2e-update >/dev/null 2>&1 || true
docker rm e2e-update >/dev/null 2>&1 || true
docker run -d \
    --name e2e-update \
    --restart no \
    --label "docktail.service.enable=true" \
    --label "docktail.service.name=e2e-update" \
    --label "docktail.service.port=80" \
    --label "docktail.service.service-port=443" \
    --label "docktail.service.service-protocol=https" \
    nginx:alpine >/dev/null 2>&1

echo "  Waiting for reconciliation after update..."
wait_for_service_state "e2e-update" "443" "https" "$((RECONCILE_WAIT * 3))"

echo "  --- Post-update: service should be HTTPS/443 ---"
assert_service_exists       "e2e-update"
assert_service_port         "e2e-update" "443"
assert_service_protocol     "e2e-update" "https"

# ==============================================================================
# 11. Idempotency: reconciling again changes nothing
# ==============================================================================

log "11. Idempotency"
echo "  Waiting for another reconciliation cycle..."
sleep "$RECONCILE_WAIT"
refresh_serve_status

# All non-stopped services should still be there
assert_service_exists       "e2e-proto-http"
assert_service_exists       "e2e-proto-https"
assert_service_exists       "e2e-proto-tcp"
assert_service_exists       "e2e-proto-tls-terminated-tcp"
assert_service_exists       "e2e-proxy-protocol"
assert_service_exists       "e2e-proxy-protocol-web"
assert_service_exists       "e2e-proxy-protocol-idx"
assert_service_exists       "e2e-proxy-protocol-change"
assert_service_not_exists   "e2e-proxy-protocol-http"
assert_service_exists       "e2e-default-minimal"
assert_service_exists       "e2e-net-custom"
assert_service_exists       "e2e-multiport"
assert_service_exists       "e2e-multiport-three"
assert_service_not_exists   "e2e-lifecycle"  # still removed
assert_service_not_exists   "e2e-ignored"    # still ignored
assert_service_not_exists   "e2e-manual-protected"  # cleaned up explicitly

# ==============================================================================
# 12. TCP Reconciliation Stability (issue #56)
# ==============================================================================
#
# Regression test for https://github.com/marvinvr/docktail/issues/56:
# TCP services were detected as "changed" on every reconciliation cycle when
# DockTail could not parse their full Tailscale serve status. Plain TCP stores
# its destination on the TCP handler (issue #56), while TLS-terminated TCP also
# uses the TerminateTLS field to distinguish it from plain TCP (issue #71).
#
# A correctly reconciling TCP service is flagged as "changed" zero times once it
# has been established. We measure the number of "Service configuration changed"
# log lines for the TCP service over several reconciliation cycles; with the bug
# present the count grows by one per cycle, with the fix it stays flat. The
# PROXY-protocol service is included so a missing ProxyProtocol field in serve
# status cannot flap the endpoint every cycle (issue #77).

log "12. TCP Reconciliation Stability (issue #56)"

count_service_changed() {
    local changed_key="$1"
    docker logs "$DOCKTAIL_CONTAINER" 2>&1 \
        | grep "Service configuration changed, will update" \
        | grep -c -- "$changed_key" || true
}

echo "  --- Pre-check: TCP service exists ---"
refresh_serve_status
assert_service_exists       "e2e-proto-tcp"
assert_service_protocol     "e2e-proto-tcp" "tcp"
assert_service_exists       "e2e-proto-tls-terminated-tcp"
assert_service_protocol     "e2e-proto-tls-terminated-tcp" "tls-terminated-tcp"
assert_service_exists       "e2e-proxy-protocol"
assert_service_protocol     "e2e-proxy-protocol" "tcp"
assert_service_proxy_protocol "e2e-proxy-protocol" "2"
assert_service_exists       "e2e-proxy-protocol-idx"
assert_service_protocol     "e2e-proxy-protocol-idx" "tcp"
assert_service_proxy_protocol "e2e-proxy-protocol-idx" "2"

echo "  Measuring TCP reconciliation stability across multiple cycles..."
before_tcp_changed=$(count_service_changed "key=svc:e2e-proto-tcp:5432")
before_tls_tcp_changed=$(count_service_changed "key=svc:e2e-proto-tls-terminated-tcp:6697")
before_proxy_changed=$(count_service_changed "key=svc:e2e-proxy-protocol:8443")
before_idx_proxy_changed=$(count_service_changed "key=svc:e2e-proxy-protocol-idx:9000")
before_caps_changed=$(count_service_changed "key=svc:e2e-caps-https:443")
sleep 16   # >= 3 reconcile cycles at RECONCILE_INTERVAL=5s
after_tcp_changed=$(count_service_changed "key=svc:e2e-proto-tcp:5432")
after_tls_tcp_changed=$(count_service_changed "key=svc:e2e-proto-tls-terminated-tcp:6697")
after_proxy_changed=$(count_service_changed "key=svc:e2e-proxy-protocol:8443")
after_idx_proxy_changed=$(count_service_changed "key=svc:e2e-proxy-protocol-idx:9000")
caps_changed_delta=$(($(count_service_changed "key=svc:e2e-caps-https:443") - before_caps_changed))
tcp_changed_delta=$((after_tcp_changed - before_tcp_changed))
tls_tcp_changed_delta=$((after_tls_tcp_changed - before_tls_tcp_changed))
proxy_changed_delta=$((after_proxy_changed - before_proxy_changed))
idx_proxy_changed_delta=$((after_idx_proxy_changed - before_idx_proxy_changed))

if [ "$tcp_changed_delta" -le 0 ]; then
    pass "TCP service stable: not re-detected as changed across cycles (delta=$tcp_changed_delta)"
else
    fail "TCP service re-detected as changed $tcp_changed_delta time(s) across reconcile cycles (issue #56: TCP services re-added every reconciliation)"
fi

if [ "$tls_tcp_changed_delta" -le 0 ]; then
    pass "TLS-terminated TCP service stable: not re-detected as changed across cycles (delta=$tls_tcp_changed_delta)"
else
    fail "TLS-terminated TCP service re-detected as changed $tls_tcp_changed_delta time(s) across reconcile cycles (issue #71)"
fi

if [ "$proxy_changed_delta" -le 0 ]; then
    pass "PROXY-protocol TCP service stable: not re-detected as changed across cycles (delta=$proxy_changed_delta)"
else
    fail "PROXY-protocol TCP service re-detected as changed $proxy_changed_delta time(s) across reconcile cycles (issue #77: ProxyProtocol not parsed from serve status)"
fi

if [ "$idx_proxy_changed_delta" -le 0 ]; then
    pass "Indexed PROXY-protocol TCP service stable: not re-detected as changed across cycles (delta=$idx_proxy_changed_delta)"
else
    fail "Indexed PROXY-protocol TCP service re-detected as changed $idx_proxy_changed_delta time(s) across reconcile cycles (issue #77)"
fi

if [ "$caps_changed_delta" -le 0 ]; then
    pass "Unsorted app capabilities with a duplicate are stable across cycles (delta=$caps_changed_delta)"
else
    fail "App capabilities re-detected as changed $caps_changed_delta time(s) across reconcile cycles (issue #137)"
fi

# ==============================================================================
# 12a. Advertisement Drift Recovery (issue #104)
# ==============================================================================
#
# Reproduce interrupted drain-before-clear cleanup without depending on SIGKILL
# timing: freeze DockTail, drain a running service, and verify its configuration
# survives while its advertisement is absent. Resume DockTail without changing
# Docker labels or the backend, so only periodic reconciliation can repair it.

test_advertisement_drift_recovery() {
    local name="svc:e2e-proto-tcp"
    local config_before config_after prefs cycles_before cycles_after
    local elapsed=0 timeout="$((RECONCILE_WAIT * 3))"
    local recovered=0
    local drift_since
    drift_since=$(date -u +"%Y-%m-%dT%H:%M:%SZ")

    refresh_serve_status
    config_before=$(echo "$SERVE_STATUS_CACHE" | jq -cS --arg name "$name" '.Services[$name] // empty')
    if [ -z "$config_before" ]; then
        fail "issue #104 precondition: $name must be configured"
        return
    fi
    if ! docker exec "$TS_CONTAINER" tailscale debug prefs 2>/dev/null \
        | jq -e --arg name "$name" '(.AdvertiseServices // []) | index($name) != null' >/dev/null; then
        fail "issue #104 precondition: $name must initially be advertised"
        return
    fi
    if ! docker pause "$DOCKTAIL_CONTAINER" >/dev/null; then
        fail "issue #104 setup: could not pause DockTail"
        return
    fi
    cycles_before=$(docker logs "$DOCKTAIL_CONTAINER" 2>&1 | grep -c 'Service reconciliation completed' || true)
    if ! docker exec "$TS_CONTAINER" tailscale serve drain "$name"; then
        docker unpause "$DOCKTAIL_CONTAINER" >/dev/null
        fail "issue #104 setup: could not drain $name"
        return
    fi
    if ! prefs=$(docker exec "$TS_CONTAINER" tailscale debug prefs 2>/dev/null); then
        docker unpause "$DOCKTAIL_CONTAINER" >/dev/null
        fail "issue #104 setup: could not read advertisement state after drain"
        return
    fi
    refresh_serve_status
    config_after=$(echo "$SERVE_STATUS_CACHE" | jq -cS --arg name "$name" '.Services[$name] // empty')
    if [ "$config_before" != "$config_after" ] || ! echo "$prefs" \
        | jq -e --arg name "$name" '(.AdvertiseServices | type == "array") and (.AdvertiseServices | index($name) == null)' >/dev/null; then
        docker unpause "$DOCKTAIL_CONTAINER" >/dev/null
        fail "issue #104 setup: drain must leave $name configured but unadvertised"
        return
    fi
    pass "issue #104 reproduced: $name is configured but unadvertised"
    if ! docker unpause "$DOCKTAIL_CONTAINER" >/dev/null; then
        fail "issue #104 setup: could not resume DockTail"
        return
    fi

    while [ "$elapsed" -lt "$timeout" ]; do
        if docker exec "$TS_CONTAINER" tailscale debug prefs 2>/dev/null \
            | jq -e --arg name "$name" '(.AdvertiseServices // []) | index($name) != null' >/dev/null; then
            recovered=1
            break
        fi
        sleep 1
        elapsed=$((elapsed + 1))
    done
    cycles_after=$(docker logs "$DOCKTAIL_CONTAINER" 2>&1 | grep -c 'Service reconciliation completed' || true)
    echo "  DockTail reconciliation evidence during drift recovery:"
    docker logs --since "$drift_since" "$DOCKTAIL_CONTAINER" 2>&1 \
        | grep -E "Calculated reconciliation actions|Service reconciliation completed|service=$name([[:space:]]|$)" || true
    refresh_serve_status
    config_after=$(echo "$SERVE_STATUS_CACHE" | jq -cS --arg name "$name" '.Services[$name] // empty')
    if [ "$config_before" != "$config_after" ]; then
        fail "issue #104: $name serve configuration changed during advertisement recovery"
    elif [ "$recovered" = "1" ]; then
        pass "issue #104: $name re-advertised within ${elapsed}s with unchanged serve configuration"
    elif [ "$cycles_after" -gt "$cycles_before" ]; then
        fail "issue #104: $name still configured but unadvertised after $((cycles_after - cycles_before)) completed reconcile cycle(s) (${timeout}s)"
    else
        fail "issue #104: no reconcile completed within ${timeout}s; recovery could not be assessed"
    fi
}

log "12a. Advertisement Drift Recovery (issue #104)"
test_advertisement_drift_recovery

# ==============================================================================
# 13. Control Plane Cleanup of Unused Services (DELETE_UNUSED_SERVICES=true)
# ==============================================================================
#
# DockTail runs with DELETE_UNUSED_SERVICES=true in this stack. The live test
# verifies that it deletes a zero-host definition while preserving a Service in
# its desired set. Preservation of a Service advertised by another host is
# covered deterministically in tailscale/client_test.go; creating that topology
# here would make CI depend on the shared tailnet's host-approval policy.

log "13. Control Plane Cleanup of Unused Services"

API_TOKEN=$(mint_api_token)

if [ -z "$API_TOKEN" ]; then
    echo "  SKIP: no OAuth credentials available for Control Plane API assertions"
else
    # Capture whether DockTail created a definition for a running service, so the
    # "preserved" assertion is decoupled from Control Plane creation timing.
    proto_http_before=$(api_service_status "$API_TOKEN" "svc:e2e-proto-http")

    echo "  --- Creating an unused (zero-host) service via API ---"
    create_status=$(api_create_service "$API_TOKEN" "$ORPHAN_SERVICE_NAME")
    if [ "$create_status" = "200" ]; then
        pass "created $ORPHAN_SERVICE_NAME via API"
    else
        fail "failed to create $ORPHAN_SERVICE_NAME via API (status $create_status)"
    fi

    echo "  --- DockTail should delete the unused service ---"
    orphan_deleted=0
    for _ in $(seq 1 20); do
        if [ "$(api_service_status "$API_TOKEN" "$ORPHAN_SERVICE_NAME")" = "404" ]; then
            orphan_deleted=1
            break
        fi
        sleep 2
    done
    if [ "$orphan_deleted" = "1" ]; then
        pass "$ORPHAN_SERVICE_NAME deleted by DockTail (no advertising hosts)"
    else
        fail "$ORPHAN_SERVICE_NAME still exists; DockTail did not delete the unused service"
    fi

    echo "  --- DockTail must keep the running container's service ---"
    if [ "$proto_http_before" = "200" ]; then
        if [ "$(api_service_status "$API_TOKEN" "svc:e2e-proto-http")" = "200" ]; then
            pass "svc:e2e-proto-http preserved (DockTail is advertising it)"
        else
            fail "svc:e2e-proto-http was deleted despite being advertised by DockTail"
        fi
    else
        echo "  SKIP: svc:e2e-proto-http has no Control Plane definition to check"
    fi

    wait_for_docktail_log "Deleting unused service definition"

    echo "  --- Cleaning up cleanup-test fixture ---"
    api_delete_service "$API_TOKEN" "$ORPHAN_SERVICE_NAME"
fi

# ==============================================================================
# 14. Service Description (synced to Control Plane "comment", issue #60)
# ==============================================================================
#
# https://github.com/marvinvr/docktail/issues/60
# docktail.service.description sets the human-readable description shown per
# service in the Tailscale admin panel. DockTail syncs it to the Service
# definition's "comment" field via the Control Plane API, so it is only
# verifiable when API credentials are configured. Indexed services carry their
# own description independently of the primary service. Covers both the initial
# sync and a later description change being reflected in the comment.

log "14. Service Description (issue #60)"

echo "  --- Pre-check: described services exist locally ---"
refresh_serve_status
assert_service_exists       "e2e-description"
assert_service_exists       "e2e-description-secondary"

if [ -z "${API_TOKEN:-}" ]; then
    echo "  SKIP: no OAuth credentials available for Control Plane API assertions"
else
    echo "  --- Primary service description synced to Control Plane comment ---"
    desc_synced=0
    for _ in $(seq 1 20); do
        if [ "$(api_service_comment "$API_TOKEN" "svc:e2e-description")" = "E2E Bookmark Manager" ]; then
            desc_synced=1
            break
        fi
        sleep 2
    done
    if [ "$desc_synced" = "1" ]; then
        pass "svc:e2e-description comment set to 'E2E Bookmark Manager'"
    else
        fail "svc:e2e-description comment not synced (got '$(api_service_comment "$API_TOKEN" "svc:e2e-description")')"
    fi

    echo "  --- Indexed service description synced independently ---"
    idx_desc_synced=0
    for _ in $(seq 1 20); do
        if [ "$(api_service_comment "$API_TOKEN" "svc:e2e-description-secondary")" = "E2E Secondary Service" ]; then
            idx_desc_synced=1
            break
        fi
        sleep 2
    done
    if [ "$idx_desc_synced" = "1" ]; then
        pass "svc:e2e-description-secondary comment set to 'E2E Secondary Service'"
    else
        fail "svc:e2e-description-secondary comment not synced (got '$(api_service_comment "$API_TOKEN" "svc:e2e-description-secondary")')"
    fi

    echo "  --- Changing the description is reflected in the Control Plane comment ---"
    docker stop e2e-description >/dev/null 2>&1 || true
    docker rm e2e-description >/dev/null 2>&1 || true
    docker run -d \
        --name e2e-description \
        --restart no \
        --label "docktail.service.enable=true" \
        --label "docktail.service.name=e2e-description" \
        --label "docktail.service.port=80" \
        --label "docktail.service.description=E2E Updated Description" \
        nginx:alpine >/dev/null 2>&1

    desc_updated=0
    for _ in $(seq 1 20); do
        if [ "$(api_service_comment "$API_TOKEN" "svc:e2e-description")" = "E2E Updated Description" ]; then
            desc_updated=1
            break
        fi
        sleep 2
    done
    if [ "$desc_updated" = "1" ]; then
        pass "svc:e2e-description comment changed to 'E2E Updated Description'"
    else
        fail "svc:e2e-description comment not updated (got '$(api_service_comment "$API_TOKEN" "svc:e2e-description")')"
    fi
fi

# ==============================================================================
# 15. Authoritative Tag Reconciliation (issue #63)
# ==============================================================================
#
# https://github.com/marvinvr/docktail/issues/63
# Labels are the source of truth for service tags: manual edits to a service
# definition's tags in the admin console must be overwritten on the next
# reconcile. Previously tags were only applied at creation time, so a tag label
# added after the service already existed never took effect.
#
# Simulate a manual console edit by rewriting svc:e2e-custom-tags with a stale
# tag set plus a manual comment, then assert DockTail converges the tags back
# to the label-declared set. The container declares no description label, so
# the manual comment must survive the tag update: the image-derived default
# (nginx:1.31-alpine) only fills an empty comment, never a hand-written one.

log "15. Authoritative Tag Reconciliation (issue #63)"

TAG_SYNC_TOKEN=$(mint_api_token)
if [ -z "$TAG_SYNC_TOKEN" ]; then
    fail "no OAuth credentials available to verify tag reconciliation via Control Plane API"
else
    echo "  --- Simulating a manual tag edit in the admin console ---"
    tamper_status=$(api_tamper_service_tags "$TAG_SYNC_TOKEN" "svc:e2e-custom-tags" "e2e manual comment" "tag:ci-test-container")
    if [ "$tamper_status" = "200" ]; then
        pass "rewrote svc:e2e-custom-tags with stale tags via API"
    else
        fail "failed to rewrite svc:e2e-custom-tags via API (status $tamper_status)"
    fi

    echo "  --- DockTail must revert the tags to the label-declared set ---"
    assert_service_tags "$TAG_SYNC_TOKEN" "e2e-custom-tags" "tag:web" "tag:production"
    wait_for_docktail_log "Updating service tags in Control Plane"

    echo "  --- Manual comment survives (no description label declared) ---"
    tampered_comment=$(api_service_comment "$TAG_SYNC_TOKEN" "svc:e2e-custom-tags")
    if [ "$tampered_comment" = "e2e manual comment" ]; then
        pass "manual comment preserved on svc:e2e-custom-tags"
    else
        fail "manual comment lost on svc:e2e-custom-tags (got '${tampered_comment:-<none>}')"
    fi
fi

# ==============================================================================
# 16. PROXY Protocol Label Changes (issue #77)
# ==============================================================================
#
# https://github.com/marvinvr/docktail/issues/77
# Enabling, changing, or removing docktail.service.proxy-protocol must update
# the advertised Tailscale serve config. This is the live counterpart of the
# unit tests that compare ProxyProtocol from `serve status --json`.

log "16. PROXY Protocol Label Changes (issue #77)"

echo "  --- Pre-check: change fixture is TCP without PROXY protocol ---"
refresh_serve_status
assert_service_exists       "e2e-proxy-protocol-change"
assert_service_protocol     "e2e-proxy-protocol-change" "tcp"
assert_service_proxy_protocol "e2e-proxy-protocol-change" "0"

echo "  --- Recreating container with proxy-protocol=2 ---"
docker stop e2e-proxy-protocol-change >/dev/null 2>&1 || true
docker rm e2e-proxy-protocol-change >/dev/null 2>&1 || true
docker run -d \
    --name e2e-proxy-protocol-change \
    --restart no \
    --label "docktail.service.enable=true" \
    --label "docktail.service.name=e2e-proxy-protocol-change" \
    --label "docktail.service.port=80" \
    --label "docktail.service.protocol=tcp" \
    --label "docktail.service.service-port=9001" \
    --label "docktail.service.service-protocol=tcp" \
    --label "docktail.service.proxy-protocol=2" \
    nginx:alpine >/dev/null 2>&1

wait_for_proxy_protocol "e2e-proxy-protocol-change" "2" "$((RECONCILE_WAIT * 3))"
assert_service_exists       "e2e-proxy-protocol-change"
assert_service_protocol     "e2e-proxy-protocol-change" "tcp"
assert_service_proxy_protocol "e2e-proxy-protocol-change" "2"

echo "  --- Changing proxy-protocol from 2 to 1 ---"
docker stop e2e-proxy-protocol-change >/dev/null 2>&1 || true
docker rm e2e-proxy-protocol-change >/dev/null 2>&1 || true
docker run -d \
    --name e2e-proxy-protocol-change \
    --restart no \
    --label "docktail.service.enable=true" \
    --label "docktail.service.name=e2e-proxy-protocol-change" \
    --label "docktail.service.port=80" \
    --label "docktail.service.protocol=tcp" \
    --label "docktail.service.service-port=9001" \
    --label "docktail.service.service-protocol=tcp" \
    --label "docktail.service.proxy-protocol=1" \
    nginx:alpine >/dev/null 2>&1

wait_for_proxy_protocol "e2e-proxy-protocol-change" "1" "$((RECONCILE_WAIT * 3))"
assert_service_proxy_protocol "e2e-proxy-protocol-change" "1"

echo "  --- Removing proxy-protocol restores a plain TCP forward ---"
docker stop e2e-proxy-protocol-change >/dev/null 2>&1 || true
docker rm e2e-proxy-protocol-change >/dev/null 2>&1 || true
docker run -d \
    --name e2e-proxy-protocol-change \
    --restart no \
    --label "docktail.service.enable=true" \
    --label "docktail.service.name=e2e-proxy-protocol-change" \
    --label "docktail.service.port=80" \
    --label "docktail.service.protocol=tcp" \
    --label "docktail.service.service-port=9001" \
    --label "docktail.service.service-protocol=tcp" \
    nginx:alpine >/dev/null 2>&1

wait_for_proxy_protocol "e2e-proxy-protocol-change" "0" "$((RECONCILE_WAIT * 3))"
assert_service_exists       "e2e-proxy-protocol-change"
assert_service_protocol     "e2e-proxy-protocol-change" "tcp"
assert_service_proxy_protocol "e2e-proxy-protocol-change" "0"

echo "  --- Other PROXY-protocol services unaffected ---"
assert_service_proxy_protocol "e2e-proxy-protocol" "2"
assert_service_proxy_protocol "e2e-proxy-protocol-idx" "2"
assert_service_not_exists   "e2e-proxy-protocol-http"

# ==============================================================================
# 17. Service Endpoint Conflict Between Containers
# ==============================================================================
#
# A second container declaring an already-served service name + port must not
# take the endpoint over. DockTail freezes the conflicted endpoint (the
# incumbent keeps serving), logs the conflict, and keeps reconciling everything
# else, including the intruder's own non-conflicting services.

log "17. Service Endpoint Conflict Between Containers"

service_destination() {
    echo "$SERVE_STATUS_CACHE" | jq -r "[.Services[\"svc:$1\"].Web[].Handlers[].Proxy // empty] | first // empty" 2>/dev/null || true
}

assert_service_destination_is() {
    local actual
    actual=$(service_destination "$1")
    if [ "$actual" = "$2" ]; then
        pass "svc:$1 destination is still '$2'"
    else
        fail "svc:$1 destination is '$actual', expected '$2'"
    fi
}

refresh_serve_status
owner_destination=$(service_destination "e2e-proto-http")
if [ -n "$owner_destination" ]; then
    pass "svc:e2e-proto-http is served by its owner at '$owner_destination'"
else
    fail "svc:e2e-proto-http has no destination before the conflict test"
fi

echo "  --- Starting a second container claiming svc:e2e-proto-http:80 ---"
docker rm -f "$CONFLICT_CONTAINER" >/dev/null 2>&1 || true
docker run -d \
    --name "$CONFLICT_CONTAINER" \
    --restart no \
    --label "docktail.service.enable=true" \
    --label "docktail.service.name=e2e-proto-http" \
    --label "docktail.service.port=80" \
    --label "docktail.service.service-port=80" \
    --label "docktail.service.service-protocol=http" \
    --label "docktail.service.1.name=e2e-conflict-bystander" \
    --label "docktail.service.1.port=80" \
    --label "docktail.service.1.service-port=80" \
    --label "docktail.service.1.service-protocol=http" \
    nginx:alpine >/dev/null 2>&1

wait_for_docktail_log "Service endpoint conflict" "$((RECONCILE_WAIT * 3))"
wait_for_service_state "e2e-conflict-bystander" "80" "http" "$((RECONCILE_WAIT * 3))"
# Let at least one more full cycle run with the conflict in place.
sleep "$RECONCILE_WAIT"
refresh_serve_status

echo "  --- Incumbent keeps the endpoint, the rest still reconciles ---"
assert_service_destination_is "e2e-proto-http" "$owner_destination"
assert_service_path         "e2e-proto-http" "/api"
assert_service_exists       "e2e-conflict-bystander"

echo "  --- Removing the second container resolves the conflict ---"
docker rm -f "$CONFLICT_CONTAINER" >/dev/null 2>&1 || true
elapsed=0
while [ "$elapsed" -lt "$((RECONCILE_WAIT * 3))" ]; do
    refresh_serve_status
    if ! echo "$SERVE_STATUS_CACHE" | jq -e '.Services["svc:e2e-conflict-bystander"]' >/dev/null 2>&1; then
        break
    fi
    sleep 1
    elapsed=$((elapsed + 1))
done
assert_service_not_exists   "e2e-conflict-bystander"
assert_service_destination_is "e2e-proto-http" "$owner_destination"
assert_service_path         "e2e-proto-http" "/api"

# ==============================================================================
# 18. HTTP-to-HTTPS Redirect (on by default for service-protocol https)
# ==============================================================================
#
# Every HTTPS service gets a plain-HTTP listener on port 80 that answers 308
# to its HTTPS URL, unless docktail.service.http-redirect=false or port 80 of
# the service is already taken. DockTail adds tcp:80 to the Service
# definition itself. The live request goes to the Service VIP from this host,
# so the CI node is approved as a host of svc:e2e-redirect first.

log "18. HTTP-to-HTTPS Redirect"

REDIRECT_CONTAINER="e2e-redirect"
MAGICDNS_SUFFIX=$(docker exec "$TS_CONTAINER" tailscale status --json 2>/dev/null \
    | jq -r '(.CurrentTailnet.MagicDNSSuffix // .MagicDNSSuffix // "") | rtrimstr(".")' 2>/dev/null || true)
REDIRECT_FQDN="e2e-redirect.${MAGICDNS_SUFFIX}"

# Redirect target of a service's port-80 handler, empty if it has none.
redirect_target() {
    echo "$SERVE_STATUS_CACHE" | jq -r --arg n "svc:$1" \
        '[(.Services[$n].Web // {}) | to_entries[] | select(.key | endswith(":80"))
          | .value.Handlers[]?.Redirect // empty] | first // empty' 2>/dev/null || true
}

# Poll until svc:$1's port-80 redirect target equals $2 ("" = no redirect).
wait_for_redirect() {
    local name="$1" expected="$2" timeout="${3:-$((RECONCILE_WAIT * 3))}" elapsed=0 actual=""
    while [ "$elapsed" -lt "$timeout" ]; do
        refresh_serve_status
        actual=$(redirect_target "$name")
        if [ "$actual" = "$expected" ]; then
            return 0
        fi
        sleep 1
        elapsed=$((elapsed + 1))
    done
    fail "svc:$name redirect did not become '${expected:-<none>}' within ${timeout}s (got '${actual:-<none>}')"
    return 1
}

api_service_ports() {
    local token="$1" name="$2"
    curl -s -H "Authorization: Bearer ${token}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/${name}" 2>/dev/null \
        | jq -c '.ports // []' 2>/dev/null || echo "[]"
}

# Poll until the Service definition allows tcp:80.
wait_for_definition_port80() {
    local token="$1" name="$2" timeout="${3:-$((RECONCILE_WAIT * 4))}" elapsed=0 ports="[]"
    while [ "$elapsed" -lt "$timeout" ]; do
        ports=$(api_service_ports "$token" "$name")
        if echo "$ports" | jq -e 'index("tcp:80") != null' >/dev/null 2>&1; then
            pass "$name definition allows tcp:80 ($ports)"
            return 0
        fi
        sleep 2
        elapsed=$((elapsed + 2))
    done
    fail "$name definition does not allow tcp:80 after ${timeout}s (ports $ports)"
    return 1
}

if [ -z "$MAGICDNS_SUFFIX" ]; then
    fail "tailnet reports no MagicDNS suffix; HTTP redirects need MagicDNS"
fi

echo "  --- HTTPS service gets the redirect by default ---"
wait_for_redirect "e2e-redirect" "308:https://${REDIRECT_FQDN}\${REQUEST_URI}" && \
    pass "svc:e2e-redirect redirects port 80 to https://${REDIRECT_FQDN}"
assert_service_port         "e2e-redirect" "443"
assert_service_protocol     "e2e-redirect" "https"
if echo "$SERVE_STATUS_CACHE" | jq -e '.Services["svc:e2e-redirect"].TCP["80"].HTTP == true' >/dev/null 2>&1; then
    pass "svc:e2e-redirect listens for plain HTTP on port 80"
else
    fail "svc:e2e-redirect has no plain-HTTP port 80"
fi

echo "  --- Opt-out keeps HTTPS only ---"
refresh_serve_status
assert_service_exists       "e2e-redirect-optout"
assert_service_port_count   "e2e-redirect-optout" "1"
if echo "$SERVE_STATUS_CACHE" | jq -e '.Services["svc:e2e-redirect-optout"].TCP["80"]' >/dev/null 2>&1; then
    fail "svc:e2e-redirect-optout serves port 80 despite http-redirect=false"
else
    pass "svc:e2e-redirect-optout has no port 80"
fi

echo "  --- A port 80 declared by another container wins, without a conflict ---"
assert_service_has_port     "e2e-redirect-taken" "443"
assert_service_has_port     "e2e-redirect-taken" "80"
if [ -z "$(redirect_target "e2e-redirect-taken")" ] && \
   echo "$SERVE_STATUS_CACHE" | jq -e '[.Services["svc:e2e-redirect-taken"].Web[] | .Handlers[]?.Proxy // empty] | length == 2' >/dev/null 2>&1; then
    pass "svc:e2e-redirect-taken port 80 proxies to its own container"
else
    fail "svc:e2e-redirect-taken port 80 is not the declared HTTP endpoint"
fi
wait_for_docktail_log "HTTP redirect skipped"
if docker logs "$DOCKTAIL_CONTAINER" 2>&1 | grep "Service endpoint conflict" | grep -q "e2e-redirect"; then
    fail "a redirect caused a service endpoint conflict"
else
    pass "no endpoint conflict for redirect services"
fi

REDIRECT_TOKEN=$(mint_api_token)
if [ -z "$REDIRECT_TOKEN" ]; then
    fail "no OAuth credentials available to verify the redirect's Service definition and live traffic"
else
    echo "  --- DockTail adds tcp:80 to the Service definition ---"
    wait_for_definition_port80 "$REDIRECT_TOKEN" "svc:e2e-redirect"

    echo "  --- ... also to a definition that existed without it ---"
    current_def=$(curl -s -H "Authorization: Bearer ${REDIRECT_TOKEN}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/svc:e2e-redirect" 2>/dev/null)
    stripped_def=$(echo "$current_def" | jq -c '.ports = [.ports[] | select(. != "tcp:80")]' 2>/dev/null || true)
    strip_status=$(curl -s -o /dev/null -w "%{http_code}" -X PUT \
        -H "Authorization: Bearer ${REDIRECT_TOKEN}" -H "Content-Type: application/json" \
        -d "$stripped_def" "${API_BASE}/tailnet/${API_TAILNET}/services/svc:e2e-redirect" 2>/dev/null || echo "000")
    if [ "$strip_status" = "200" ]; then
        pass "removed tcp:80 from svc:e2e-redirect via API ($(api_service_ports "$REDIRECT_TOKEN" "svc:e2e-redirect"))"
    else
        fail "failed to remove tcp:80 from svc:e2e-redirect via API (status $strip_status)"
    fi
    wait_for_definition_port80 "$REDIRECT_TOKEN" "svc:e2e-redirect"
    wait_for_docktail_log "Adding the HTTP redirect port to the Service definition"

    echo "  --- A real http:// request gets 308 to HTTPS, path and query kept ---"
    self_node=$(docker exec "$TS_CONTAINER" tailscale status --json 2>/dev/null | jq -r '.Self.ID // empty' 2>/dev/null || true)
    approval=$(curl -s -X POST -H "Authorization: Bearer ${REDIRECT_TOKEN}" -H "Content-Type: application/json" \
        -d '{"approved":true}' \
        "${API_BASE}/tailnet/${API_TAILNET}/services/svc:e2e-redirect/device/${self_node}/approved" 2>/dev/null || true)
    if echo "$approval" | jq -e '.approved == true' >/dev/null 2>&1; then
        pass "CI node approved as a host of svc:e2e-redirect"
    else
        fail "could not approve the CI node for svc:e2e-redirect (node '${self_node}'): ${approval}"
    fi
    vip=$(curl -s -H "Authorization: Bearer ${REDIRECT_TOKEN}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/svc:e2e-redirect" 2>/dev/null \
        | jq -r '[.addrs[]? | select(test("^[0-9.]+$"))] | first // empty' 2>/dev/null || true)
    want="308 https://${REDIRECT_FQDN}/e2e/some/path?x=1&y=two"
    got=""
    if [ -n "$vip" ]; then
        elapsed=0
        while [ "$elapsed" -lt 90 ]; do
            got=$(curl -s -o /dev/null --max-time 5 -H "Host: ${REDIRECT_FQDN}" \
                -w '%{http_code} %header{location}' "http://${vip}/e2e/some/path?x=1&y=two" 2>/dev/null || true)
            [ "$got" = "$want" ] && break
            sleep 2
            elapsed=$((elapsed + 2))
        done
    fi
    if [ "$got" = "$want" ]; then
        pass "http://${REDIRECT_FQDN}/e2e/some/path?x=1&y=two -> $got"
    else
        fail "http:// request to svc:e2e-redirect (VIP '${vip:-<none>}') got '${got:-<no response>}', want '$want'"
    fi
fi

echo "  --- Opting out on a running service removes port 80 and keeps HTTPS ---"
docker rm -f "$REDIRECT_CONTAINER" >/dev/null 2>&1 || true
docker run -d \
    --name "$REDIRECT_CONTAINER" \
    --restart no \
    --label "docktail.service.enable=true" \
    --label "docktail.service.name=e2e-redirect" \
    --label "docktail.service.port=80" \
    --label "docktail.service.protocol=http" \
    --label "docktail.service.service-port=443" \
    --label "docktail.service.service-protocol=https" \
    --label "docktail.service.http-redirect=false" \
    nginx:alpine >/dev/null 2>&1
wait_for_redirect "e2e-redirect" "" && pass "svc:e2e-redirect redirect removed after opting out"
refresh_serve_status
if echo "$SERVE_STATUS_CACHE" | jq -e '.Services["svc:e2e-redirect"].TCP["80"]' >/dev/null 2>&1; then
    fail "svc:e2e-redirect still serves port 80 after opting out"
else
    pass "svc:e2e-redirect no longer serves port 80"
fi
wait_for_service_state "e2e-redirect" "443" "https" "$((RECONCILE_WAIT * 3))" && \
    pass "svc:e2e-redirect keeps serving HTTPS on 443"

echo "  --- Removing the container cleans up the whole service ---"
docker rm -f "$REDIRECT_CONTAINER" >/dev/null 2>&1 || true
elapsed=0
while [ "$elapsed" -lt "$((RECONCILE_WAIT * 3))" ]; do
    refresh_serve_status
    if ! echo "$SERVE_STATUS_CACHE" | jq -e '.Services["svc:e2e-redirect"]' >/dev/null 2>&1; then
        break
    fi
    sleep 1
    elapsed=$((elapsed + 1))
done
assert_service_not_exists   "e2e-redirect"

# ==============================================================================
# 18a. App Capabilities (issue #137)
# ==============================================================================
#
# A real request through the Service VIP, then label changes. DockTail is paused
# while the container is replaced, and the published port keeps the destination
# the same, so only comparing the capabilities can reveal the change.

log "18a. App Capabilities (issue #137)"

echo "  --- A real request passes through the handler with app capabilities ---"
if [ -z "$REDIRECT_TOKEN" ]; then
    fail "no OAuth credentials available to send a request to svc:e2e-caps"
else
    curl -s -o /dev/null -X POST -H "Authorization: Bearer ${REDIRECT_TOKEN}" -H "Content-Type: application/json" \
        -d '{"approved":true}' \
        "${API_BASE}/tailnet/${API_TAILNET}/services/svc:e2e-caps/device/${self_node}/approved" 2>/dev/null || true
    vip=$(curl -s -H "Authorization: Bearer ${REDIRECT_TOKEN}" \
        "${API_BASE}/tailnet/${API_TAILNET}/services/svc:e2e-caps" 2>/dev/null \
        | jq -r '[.addrs[]? | select(test("^[0-9.]+$"))] | first // empty' 2>/dev/null || true)
    got=""
    elapsed=0
    while [ -n "$vip" ] && [ "$elapsed" -lt 60 ]; do
        got=$(curl -s --max-time 5 -H "Host: e2e-caps.${MAGICDNS_SUFFIX}" \
            -H "Tailscale-App-Capabilities: spoofed" "http://${vip}/" 2>/dev/null || true)
        [[ "$got" == caps=* ]] && break
        sleep 2
        elapsed=$((elapsed + 2))
    done
    # The e2e tailnet policy grants no example.com capability, so this only shows
    # that proxying works and that a value sent by the client does not arrive.
    case "$got" in
        "caps=[]"|"caps=[{}]") pass "backend answered through the Service, client-sent header stripped ($got)" ;;
        *) fail "request to svc:e2e-caps (VIP '${vip:-<none>}') got '${got:-<no response>}'" ;;
    esac
fi

# Replace the e2e-caps container ($1 = accept-app-caps value, empty for no
# label) and wait until the served capabilities equal $2.
replace_caps_container() {
    local label=() before elapsed=0
    [ -n "$1" ] && label=(--label "docktail.service.accept-app-caps=$1")
    before=$(count_service_changed "key=svc:e2e-caps:80")
    docker pause "$DOCKTAIL_CONTAINER" >/dev/null
    docker rm -f e2e-caps >/dev/null 2>&1 || true
    docker run -d --name e2e-caps --restart no -p 19082:80 \
        --label "docktail.service.enable=true" \
        --label "docktail.service.name=e2e-caps" \
        --label "docktail.service.port=80" \
        --label "docktail.service.direct=false" \
        "${label[@]}" nginx:alpine >/dev/null 2>&1
    docker unpause "$DOCKTAIL_CONTAINER" >/dev/null
    while [ "$elapsed" -lt "$((RECONCILE_WAIT * 3))" ]; do
        refresh_serve_status
        if echo "$SERVE_STATUS_CACHE" | jq -e '.Services["svc:e2e-caps"].TCP["80"]' >/dev/null 2>&1 \
            && [ "$(service_app_caps "e2e-caps" "80")" = "$2" ] \
            && [ "$(count_service_changed "key=svc:e2e-caps:80")" -gt "$before" ]; then
            break
        fi
        sleep 1
        elapsed=$((elapsed + 1))
    done
    assert_service_exists   "e2e-caps"
    assert_service_app_caps "e2e-caps" "80" "$2"
    if [ "$(count_service_changed "key=svc:e2e-caps:80")" -gt "$before" ]; then
        pass "svc:e2e-caps label change detected on the running endpoint"
    else
        fail "svc:e2e-caps was not detected as changed"
    fi
}

echo "  --- Changing the label ---"
replace_caps_container "example.com/cap/two,example.com/cap/four" "example.com/cap/four,example.com/cap/two"
echo "  --- Removing the label ---"
replace_caps_container "" ""
echo "  --- Adding the label ---"
replace_caps_container "example.com/cap/one" "example.com/cap/one"

# ==============================================================================
# 19. Log Health
# ==============================================================================

log "19. DockTail Log Health"
docktail_logs=$(docker logs "$DOCKTAIL_CONTAINER" 2>&1)

if grep -qE "FATAL|panic" <<<"$docktail_logs"; then
    fail "FATAL or panic in logs"
else
    pass "no FATAL or panic in logs"
fi

# The image's HEALTHCHECK runs `docktail health`, which reads the status file
# the running process keeps current.
if health_out=$(docker exec "$DOCKTAIL_CONTAINER" /app/docktail health 2>&1); then
    pass "docktail health reports healthy ($health_out)"
else
    fail "docktail health reports unhealthy: $health_out"
fi

if version_out=$(docker exec "$DOCKTAIL_CONTAINER" /app/docktail --version 2>&1) && [[ "$version_out" == docktail\ * ]]; then
    pass "docktail --version prints the version ($version_out)"
else
    fail "docktail --version failed: $version_out"
fi

# ==============================================================================
# 20. Funnel of a container removed while DockTail is down
# ==============================================================================
#
# DockTail is killed, since a graceful stop removes its Funnels itself, and then
# recreated, so nothing kept inside its container can help. Runs last because
# recreating the container drops its logs.

log "20. Funnel of a container removed while DockTail is down"

# Succeeds while the hand-made funnel is public and proxies to its own backend.
manual_funnel_up() {
    get_funnel_status | jq -e '
        any(.AllowFunnel | to_entries[]; .value and (.key | endswith(":8443")))
        and any(.Web | to_entries[]; (.key | endswith(":8443"))
            and .value.Handlers["/"].Proxy == "http://127.0.0.1:19080")' >/dev/null 2>&1
}
# Ownership records DockTail keeps next to its funnels.
funnel_record_count() {
    get_funnel_status | jq '[(.AllowFunnel // {}) | to_entries[]
        | select(.key | startswith("docktail-funnel-")) | select(.value == false)] | length'
}

echo "  --- One funnel by DockTail, one by hand ---"
docker exec "$TS_CONTAINER" tailscale funnel --bg --https=8443 http://127.0.0.1:19080 >/dev/null 2>&1 || true
if manual_funnel_up; then pass "hand-made funnel active on port 8443"; else fail "could not create the hand-made funnel"; fi
records_before=$(funnel_record_count)
docker run -d \
    --name e2e-funnel-restart \
    --restart no \
    --label "docktail.funnel.enable=true" \
    --label "docktail.funnel.port=80" \
    --label "docktail.funnel.funnel-port=10000" \
    --label "docktail.funnel.protocol=tcp" \
    nginx:alpine >/dev/null 2>&1
wait_for_tcp_funnel         "10000" "tcp"
if [ "$(funnel_record_count)" = "$((records_before + 1))" ]; then
    pass "tailscaled keeps the ownership record"
else
    fail "ownership record missing: $(get_funnel_status | jq -c .AllowFunnel)"
fi
funnel_text=$(docker exec "$TS_CONTAINER" tailscale funnel status 2>&1)
if [ $? -eq 0 ] && ! grep -q "docktail-funnel-" <<<"$funnel_text"; then
    pass "the record does not show up as a funnel in 'tailscale funnel status'"
else
    fail "'tailscale funnel status' is confused by the record: $funnel_text"
fi

echo "  --- DockTail is killed, then the container is removed ---"
docker kill "$DOCKTAIL_CONTAINER" >/dev/null 2>&1 || true
docker rm -f e2e-funnel-restart >/dev/null 2>&1 || true
docker rm -f "$DOCKTAIL_CONTAINER" >/dev/null 2>&1 || true
wait_for_tcp_funnel         "10000" "tcp"

echo "  --- A new DockTail takes the funnel offline and keeps the others ---"
docker compose -f "$COMPOSE_FILE" up -d --no-deps docktail >/dev/null 2>&1 || true
wait_for_funnel_gone        "10000"
wait_for_docktail_log       "Reconciliation completed successfully" "$((RECONCILE_WAIT * 3))"
if manual_funnel_up; then pass "hand-made funnel survived"; else fail "DockTail removed the hand-made funnel: $(get_funnel_status | jq -c '{Web, AllowFunnel}')"; fi
assert_funnel_path          "443" "/"
if [ "$(funnel_record_count)" = "$records_before" ]; then
    pass "ownership record removed with its funnel"
else
    fail "ownership record left behind: $(get_funnel_status | jq -c .AllowFunnel)"
fi
docker exec "$TS_CONTAINER" tailscale funnel --https=8443 off >/dev/null 2>&1 || true

# ==============================================================================
# Summary
# ==============================================================================

echo ""
echo "=============================================="
echo "  Results: $passed passed, $failed failed"
echo "=============================================="
if [ $failed -gt 0 ]; then
    echo ""
    echo "Failures:"
    echo -e "$errors"
    echo ""
    echo "Full serve status:"
    refresh_serve_status
    echo "$SERVE_STATUS_CACHE" | jq . 2>/dev/null || echo "$SERVE_STATUS_CACHE"
    echo ""
    echo "DockTail logs (last 50 lines):"
    docker logs "$DOCKTAIL_CONTAINER" 2>&1 | tail -50
    exit 1
fi
