#!/bin/sh
# Piko entrypoint script for Fly.io
# Resolves cluster members and formats IPv6 addresses correctly

set -e

# Get all IPv6 addresses for the app from internal DNS
# Fly.io returns AAAA records that need brackets when used with ports
CLUSTER_MEMBERS=""

if [ -n "$FLY_APP_NAME" ]; then
    echo "Resolving cluster members from ${FLY_APP_NAME}.internal..."

    # Use getent to resolve all addresses (works with IPv6)
    # Format each IPv6 address with brackets
    for addr in $(getent ahostsv6 "${FLY_APP_NAME}.internal" 2>/dev/null | awk '{print $1}' | sort -u); do
        if [ -n "$addr" ]; then
            formatted="[${addr}]:8003"
            if [ -z "$CLUSTER_MEMBERS" ]; then
                CLUSTER_MEMBERS="$formatted"
            else
                CLUSTER_MEMBERS="${CLUSTER_MEMBERS},${formatted}"
            fi
            echo "  Found node: $formatted"
        fi
    done
fi

if [ -z "$CLUSTER_MEMBERS" ]; then
    echo "No cluster members found, starting as standalone node"
    CLUSTER_ARGS=""
else
    echo "Cluster members: $CLUSTER_MEMBERS"
    CLUSTER_ARGS="--cluster.join=${CLUSTER_MEMBERS}"
fi

# Format local advertise addresses with brackets for IPv6
ADVERTISE_IP="${FLY_PRIVATE_IP}"
if [ -n "$ADVERTISE_IP" ]; then
    # Check if it's an IPv6 address (contains colons)
    case "$ADVERTISE_IP" in
        *:*)
            ADVERTISE_IP="[${ADVERTISE_IP}]"
            ;;
    esac
fi

# JWT auth on the upstream port (8001) so only clients holding a valid license
# token can register/claim endpoints (prevents endpoint hijacking on the
# tunnel). keytana signs licenses with RS256, so verify with keytana's RSA
# PUBLIC key — an HMAC secret cannot verify an asymmetric (RSA) license and
# would reject every token. The desktop sends its license JWT as the upstream
# token; the token's piko.endpoints claim bounds which endpoints it may
# register. Set via: fly secrets set KEYTANA_PUBLIC_KEY="$(cat public.pem)"
# When unset, auth stays disabled so the server still boots.

# --grace-period must stay BELOW fly.toml's kill_timeout. Piko drains upstream
# and proxy connections first and only then announces its leave to the cluster,
# so if Fly SIGKILLs the process before the drain finishes, the leave is never
# sent and the node lingers as a flapping ghost in every peer's gossip state.
# Upstream tunnels are long-lived, so the drain always runs the full period.
#
# Proxy timeouts and stream window. The defaults (10s read/write, 30s proxy
# timeout, 256KiB window) broke large responses: Go's http.Server WriteTimeout
# and the proxy timeout both bound the WHOLE response, so the POS panel's 9MB
# JS bundle was cut off at 10s. With a 256KiB yamux window, throughput per
# stream is ~window/RTT (~600KB/s Belgrade<->Fly), so that download could
# never finish in time. read-header-timeout stays short to guard against
# slowloris; proxy.timeout still bounds a hung upstream.
#
# Build the argument list with `set --` so the multi-line PEM survives as a
# single argument; the old unquoted "$AUTH_ARGS" word-splitting would mangle it.
set -- server \
    --proxy.timeout "${PROXY_TIMEOUT:-5m}" \
    --proxy.http.read-timeout "${PROXY_READ_TIMEOUT:-0}" \
    --proxy.http.read-header-timeout "${PROXY_READ_HEADER_TIMEOUT:-10s}" \
    --proxy.http.write-timeout "${PROXY_WRITE_TIMEOUT:-0}" \
    --stream.max-window-size "${STREAM_MAX_WINDOW_SIZE:-4194304}" \
    --cluster.node-id-prefix "${FLY_MACHINE_ID:-local}-" \
    --proxy.bind-addr ":8000" \
    --proxy.advertise-addr "${ADVERTISE_IP}:8000" \
    --upstream.bind-addr ":8001" \
    --upstream.advertise-addr "${ADVERTISE_IP}:8001" \
    --admin.bind-addr ":8002" \
    --admin.advertise-addr "${ADVERTISE_IP}:8002" \
    --cluster.gossip.bind-addr ":8003" \
    --cluster.gossip.advertise-addr "${ADVERTISE_IP}:8003" \
    --cluster.abort-if-join-fails=false \
    --grace-period "${GRACE_PERIOD:-20s}" \
    --log.level "${LOG_LEVEL:-info}"

if [ -n "$CLUSTER_ARGS" ]; then
    set -- "$@" "$CLUSTER_ARGS"
fi

if [ -n "$KEYTANA_PUBLIC_KEY" ]; then
    echo "Upstream JWT auth: ENABLED (RSA)"
    set -- "$@" --upstream.auth.rsa-public-key="${KEYTANA_PUBLIC_KEY}"

    # Where the license carries the permitted endpoints; the endpoints of every
    # listed claim are combined. 'licensee' covers licences from before
    # endpoints, which register their licensee. Harmony puts the till's own
    # endpoint at the root 'endpoint_id', and every endpoint it may register in
    # 'piko.endpoints': its own, plus the ones it was moved off (a till moved to
    # its customer's shared endpoint keeps its old URL). Without
    # 'piko.endpoints', a moved till is refused on its old endpoint. Production
    # sets UPSTREAM_ENDPOINTS_CLAIM as a Fly secret, which overrides this.
    UPSTREAM_ENDPOINTS_CLAIM="${UPSTREAM_ENDPOINTS_CLAIM:-licensee,endpoint_id,piko.endpoints}"
    echo "Upstream endpoints claim: ${UPSTREAM_ENDPOINTS_CLAIM}"
    set -- "$@" --upstream.auth.endpoints-claim="${UPSTREAM_ENDPOINTS_CLAIM}"

    # Require every license to scope itself to specific endpoints via that
    # claim. Without this, a validly-signed token that omits the claim is
    # permitted on EVERY endpoint. Opt out by setting
    # UPSTREAM_REQUIRE_ENDPOINTS=false (e.g. if any license needs full access).
    if [ "${UPSTREAM_REQUIRE_ENDPOINTS:-true}" = "true" ]; then
        echo "Upstream endpoint scoping: REQUIRED"
        set -- "$@" --upstream.auth.require-endpoints
    fi
else
    echo "Upstream JWT auth: DISABLED (KEYTANA_PUBLIC_KEY not set)"
fi

# Auth on the admin port (8002). That port serves the web panel, /metrics,
# /status and /debug/pprof, and is published publicly for the panel, so without
# it anyone can read cluster state or pull heap and goroutine dumps
# (/debug/pprof/profile also pins a CPU for 30s per request).
#
# Two options, below: ADMIN_PASSWORD for opening the panel in a browser, and
# ADMIN_HMAC_SECRET for token access from scripts and monitoring.
#
# Deliberately NOT the keytana key: signing admin access with the licence key
# would make every customer's licence an admin credential. Use a separate
# operator secret:
#   fly secrets set ADMIN_HMAC_SECRET="$(openssl rand -hex 32)"
# then call the admin API with a JWT signed by it (HS256):
#   curl -H "Authorization: Bearer <jwt>" https://<app>:8002/status/cluster/nodes
#
# /health and /ready stay unauthenticated so Fly's http_check keeps passing.
# When unset, auth stays disabled so the panel is reachable in a browser.
if [ -n "$ADMIN_HMAC_SECRET" ]; then
    echo "Admin JWT auth: ENABLED (HMAC)"
    set -- "$@" --admin.auth.hmac-secret-key="${ADMIN_HMAC_SECRET}"
else
    echo "Admin JWT auth: DISABLED (ADMIN_HMAC_SECRET not set)"
fi

# Password login for the web panel. The panel prompts for this password and
# exchanges it for a signed session cookie, so the panel can be opened in a
# browser without minting a token (a browser can't send an Authorization
# header on a navigation). Set via:
#   fly secrets set ADMIN_PASSWORD='...'
#
# Independent of ADMIN_HMAC_SECRET: set either, or both, in which case tokens
# keep working for scripts and monitoring while people use the password.
if [ -n "$ADMIN_PASSWORD" ]; then
    echo "Admin password login: ENABLED"
    set -- "$@" --admin.auth.password="${ADMIN_PASSWORD}"
else
    echo "Admin password login: DISABLED (ADMIN_PASSWORD not set)"
fi

echo "Starting Piko server..."
echo "  Node ID prefix: ${FLY_MACHINE_ID:-local}-"
echo "  Advertise IP: $ADVERTISE_IP"

exec app "$@"