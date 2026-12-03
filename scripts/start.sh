#!/bin/bash
# Starts the full host-based ACS stack: Postgres/monitoring containers plus
# cmd/acs, cmd/api, cmd/bssadapter, cmd/uspc and the frontend. Application
# processes are backgrounded with PID files so one SSH session is enough.
# Rerun freely: the previous application processes are stopped first.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
LOG_DIR="$HOME/acs-logs"
mkdir -p "$LOG_DIR"

if [ "${ACS_ENV_ALREADY_LOADED:-0}" = "1" ]; then
  echo "=== Using preloaded production environment ==="
else
  echo "=== Loading/generating credentials ==="
  # shellcheck disable=SC1091
  source "$ROOT/scripts/gen-env.sh"
fi

PROFILE="${ACS_DEPLOYMENT_PROFILE:-lab}"
case "$PROFILE" in
  lab|production) ;;
  *)
    echo "ERROR: ACS_DEPLOYMENT_PROFILE must be 'lab' or 'production' (got '$PROFILE')." >&2
    exit 1
    ;;
esac

# Production never publishes the operator console or bearer-token API from
# their plain-HTTP development listeners. The externally visible origin is an
# HTTPS endpoint owned by a real reverse proxy/load balancer; the processes
# started below are loopback-only upstreams. Keeping this logic here (rather
# than only in start-production.sh) means `ACS_DEPLOYMENT_PROFILE=production
# ./scripts/start.sh` is fail-closed too.
validate_https_origin() {
  local name="$1" value="${!1:-}"
  if ! python3 - "$value" <<'PY'
import sys
from urllib.parse import urlsplit

u = urlsplit(sys.argv[1])
try:
    _ = u.port
    valid_port = True
except ValueError:
    valid_port = False
valid = (
    u.scheme == "https"
    and bool(u.hostname)
    and valid_port
    and u.path in ("", "/")
    and not u.query
    and not u.fragment
    and not u.username
    and not u.password
)
raise SystemExit(0 if valid else 1)
PY
  then
    echo "ERROR: $name must be a valid HTTPS origin with no path/query/fragment, e.g. https://acs.example.com (got '${value:-<unset>}')." >&2
    exit 1
  fi
}

if [ "$PROFILE" = "production" ]; then
  validate_https_origin ACS_FRONTEND_BASE_URL
  validate_https_origin ACS_API_PUBLIC_URL
  FRONTEND_PUBLIC_URL="${ACS_FRONTEND_BASE_URL%/}"
  API_PUBLIC_URL="${ACS_API_PUBLIC_URL%/}"

  # The TLS ingress is the only public operator surface. Every deliberately
  # plain-HTTP host control listener stays loopback-only even if persisted lab
  # defaults were manually changed. Keep internal service URLs aligned with
  # those forced listeners before running the fail-closed preflight.
  export ACS_API_ADDR="127.0.0.1:8080"
  export ACS_BSS_ADDR="127.0.0.1:8090"
  export ACS_USP_HTTP_ADDR="127.0.0.1:8092"
  export ACS_FRONTEND_BIND="127.0.0.1"
  export ACS_INTERNAL_API_URL="http://127.0.0.1:8080"
  export ACS_BSS_ADAPTER_URL="http://127.0.0.1:8090"

  # One shared fail-closed production gate covers device transports, operator
  # ingress, host control listeners, monitoring exposure, TLS floors and
  # plaintext compatibility flags. Running it here means direct production use
  # of start.sh cannot bypass the checks that start-production.sh relies on.
  bash "$ROOT/scripts/security-preflight.sh"
else
  FRONTEND_PUBLIC_URL=""
  API_PUBLIC_URL=""
  export ACS_FRONTEND_BIND="${ACS_FRONTEND_BIND:-0.0.0.0}"
fi

echo "=== Detecting public IP ==="
detect_public_ip() {
  if [ -n "${ACS_PUBLIC_IP:-}" ]; then
    echo "$ACS_PUBLIC_IP"
    return
  fi
  local token
  token="$(curl -s -m 2 -X PUT "http://169.254.169.254/latest/api/token" -H "X-aws-ec2-metadata-token-ttl-seconds: 21600" 2>/dev/null)" || true
  if [ -n "$token" ]; then
    curl -s -m 2 -H "X-aws-ec2-metadata-token: $token" http://169.254.169.254/latest/meta-data/public-ipv4 2>/dev/null || true
    return
  fi
  curl -s -m 2 http://169.254.169.254/latest/meta-data/public-ipv4 2>/dev/null || true
}

PUBLIC_IP="$(detect_public_ip)"
if [ -z "$PUBLIC_IP" ]; then
  echo "Could not auto-detect a public IP (not on EC2, IMDS blocked, or metadata endpoint unreachable)."
  echo "Set ACS_PUBLIC_IP=<your-ip-or-hostname> and rerun, e.g.:"
  echo "  ACS_PUBLIC_IP=13.245.18.190 ./scripts/start.sh"
  exit 1
fi
echo "Public IP: $PUBLIC_IP"

# The lab TLS front door (docs/LAB-TLS.md) is on when all four ACS_LAB_*
# settings are present: start.sh then runs Caddy.
lab_front_door_on() {
  [ "$PROFILE" = "lab" ] && [ -n "${ACS_LAB_PUBLIC_FRONTEND_URL:-}" ] && [ -n "${ACS_LAB_PUBLIC_API_URL:-}" ] \
    && [ -n "${ACS_LAB_PUBLIC_BSS_URL:-}" ] && [ -n "${ACS_LAB_TLS_EMAIL:-}" ]
}
# The host's IPv4 addresses other than loopback (on EC2: the private
# address public traffic arrives on, and the Docker bridges Prometheus
# scrapes through), space-separated.
lab_cpe_bind_addrs() {
  hostname -I 2>/dev/null | tr ' ' '\n' | grep -E '^[0-9]+(\.[0-9]+){3}$' | grep -v '^127\.' | tr '\n' ' ' | sed 's/ *$//' || true
}

if [ "$PROFILE" = "lab" ]; then
  if [ -n "${ACS_LAB_PUBLIC_FRONTEND_URL:-}" ] || [ -n "${ACS_LAB_PUBLIC_API_URL:-}" ]; then
    # The lab sits behind a TLS front door (docs/LAB-TLS-CLOUDFLARE.md): the
    # console and API are reached by these https names, not by IP and port.
    validate_https_origin ACS_LAB_PUBLIC_FRONTEND_URL
    validate_https_origin ACS_LAB_PUBLIC_API_URL
    if [ -n "${ACS_LAB_PUBLIC_BSS_URL:-}" ]; then
      validate_https_origin ACS_LAB_PUBLIC_BSS_URL
    fi
    FRONTEND_PUBLIC_URL="${ACS_LAB_PUBLIC_FRONTEND_URL%/}"
    API_PUBLIC_URL="${ACS_LAB_PUBLIC_API_URL%/}"
    if lab_front_door_on; then
      # Caddy (started below) is the operators' only way in: keep the
      # plain-HTTP API and console on loopback. This overrides the
      # ACS_API_ADDR=":8080" that older secrets files persist. CPE file
      # transfers keep their http://<ip>:8080 URLs through Caddy's
      # CPE-only listener on the host's own addresses (Caddyfile.lab).
      export ACS_API_ADDR="127.0.0.1:8080"
      export ACS_FRONTEND_BIND="127.0.0.1"
      if [ -z "${ACS_LAB_CPE_BIND:-}" ]; then
        ACS_LAB_CPE_BIND="$(lab_cpe_bind_addrs)"
      fi
      if [ -z "$ACS_LAB_CPE_BIND" ]; then
        echo "ERROR: could not list this host's IPv4 addresses (hostname -I) for the CPE file-transfer listener." >&2
        echo "       Set ACS_LAB_CPE_BIND to the private IPv4 address(es), space-separated, and rerun." >&2
        exit 1
      fi
      export ACS_LAB_CPE_BIND
    fi
  else
    FRONTEND_PUBLIC_URL="http://$PUBLIC_IP:5173"
    API_PUBLIC_URL="http://$PUBLIC_IP:8080"
  fi
  export ACS_FRONTEND_BASE_URL="$FRONTEND_PUBLIC_URL"
fi

set_compose_env() {
  local key="$1" value="$2" file="$ROOT/infra/.env"
  if grep -q "^${key}=" "$file"; then
    sed -i "s|^${key}=.*|${key}=${value}|" "$file"
  else
    echo "${key}=${value}" >> "$file"
  fi
}

if [ "${ACS_GRAFANA_PUBLIC:-}" = "1" ]; then
  GRAFANA_BIND="0.0.0.0"
  GRAFANA_URL="http://$PUBLIC_IP:3000"
else
  GRAFANA_BIND="127.0.0.1"
  GRAFANA_URL="http://localhost:3000"
fi
# ACS_GRAFANA_URL: Grafana's address behind your own TLS proxy, e.g.
# https://grafana.example.net. It becomes Grafana's root URL and the
# console's "Grafana" link (which otherwise opens the public port, or
# localhost:3000 through an SSH tunnel).
GRAFANA_URL="${ACS_GRAFANA_URL:-$GRAFANA_URL}"
# ACS_GRAFANA_GATE=1: operators reach Grafana only through the console's
# sign-in gate (cmd/api/grafana_gate.go, infra/ingress/). Grafana must then
# stay on loopback behind the proxy, at its own origin.
if [ "${ACS_GRAFANA_GATE:-}" = "1" ]; then
  if [ -z "${ACS_GRAFANA_URL:-}" ] || [ "${ACS_GRAFANA_PUBLIC:-}" = "1" ]; then
    echo "ERROR: ACS_GRAFANA_GATE=1 needs ACS_GRAFANA_URL (Grafana's own origin behind the proxy) and no ACS_GRAFANA_PUBLIC=1." >&2
    exit 1
  fi
  case "$ACS_GRAFANA_URL" in
    https://*) ;;
    *) echo "WARNING: ACS_GRAFANA_URL is not https; the gate cookie and Grafana's login travel unencrypted." >&2 ;;
  esac
  GRAFANA_BIND="127.0.0.1"
fi
set_compose_env GRAFANA_ROOT_URL "$GRAFANA_URL"
set_compose_env GRAFANA_BIND "$GRAFANA_BIND"

if [ "${ACS_PROMETHEUS_PUBLIC:-}" = "1" ]; then
  PROMETHEUS_BIND="0.0.0.0"
else
  PROMETHEUS_BIND="127.0.0.1"
fi
set_compose_env PROMETHEUS_BIND "$PROMETHEUS_BIND"

# /metrics may need a bearer token (ACS_METRICS_TOKEN; required in the
# production profile). Prometheus cannot read it from its environment, so
# when one is set the scrape configuration is rendered with it: every ACS
# job gets an authorization block. The rendered file is not in git and is
# readable only through this host's own file permissions.
PROMETHEUS_SOURCE="${ACS_PROMETHEUS_CONFIG:-prometheus.yml}"
if [ "$PROMETHEUS_SOURCE" = ".prometheus.generated.yml" ]; then
  PROMETHEUS_SOURCE="prometheus.yml" # never render from a previous rendering
fi
if [ -n "${ACS_METRICS_TOKEN:-}" ]; then
  PROMETHEUS_RENDERED="$ROOT/infra/.prometheus.generated.yml"
  ( umask 022
    awk -v token="$ACS_METRICS_TOKEN" '
      { print }
      /^  - job_name: / {
        print "    authorization:"
        print "      credentials: \"" token "\""
      }' "$ROOT/infra/$PROMETHEUS_SOURCE" > "$PROMETHEUS_RENDERED" )
  ACS_PROMETHEUS_CONFIG=".prometheus.generated.yml"
else
  ACS_PROMETHEUS_CONFIG="$PROMETHEUS_SOURCE"
fi
# In the environment too: a value exported in the shell would otherwise
# win over infra/.env when compose starts Prometheus below.
export ACS_PROMETHEUS_CONFIG
set_compose_env ACS_PROMETHEUS_CONFIG "$ACS_PROMETHEUS_CONFIG"

echo "=== Stopping any previous ACS application processes ==="
"$ROOT/scripts/stop.sh" || true
sleep 1

# A Caddy left running from a front-door start holds :8080 on the host's
# addresses (its CPE file-transfer listener); with the front door now off
# the API binds :8080 on all of them and would fail to start.
if ! lab_front_door_on && command -v docker >/dev/null 2>&1; then
  CADDY_ID="$(cd "$ROOT/infra" && docker compose --profile tls ps -q caddy 2>/dev/null || true)"
  if [ -n "$CADDY_ID" ] && docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$CADDY_ID" 2>/dev/null | grep -q '^ACS_LAB_CPE_BIND=.'; then
    echo "=== The TLS front door is off: stopping Caddy so the API can bind :8080 ==="
    (cd "$ROOT/infra" && docker compose --profile tls stop caddy)
  fi
fi

echo "=== Starting Postgres ==="
(cd "$ROOT/infra" && docker compose up -d postgres)
echo "Waiting for Postgres to accept connections..."
until docker exec infra-postgres-1 pg_isready -U acs >/dev/null 2>&1; do sleep 1; done
echo "Postgres is up."

# --- Monitoring stack -------------------------------------------------
echo "=== Grafana's read-only database role ==="
if command -v psql >/dev/null; then
  bash "$ROOT/scripts/grafana-db-role.sh" || echo "WARNING: grafana-db-role.sh failed — Postgres-backed dashboards will show auth errors."
else
  echo "WARNING: psql not found, skipping the grafana_ro role."
fi

echo "=== Starting monitoring stack (Prometheus, Alertmanager, Grafana) ==="
(cd "$ROOT/infra" && docker compose up -d prometheus alertmanager grafana)

wait_url() {
  local name="$1" url="$2" pid_file="${3:-}"
  for _ in $(seq 1 60); do
    if curl -fsS -m 2 "$url" >/dev/null 2>&1; then
      echo "$name is ready."
      return 0
    fi
    if [ -n "$pid_file" ] && [ -f "$pid_file" ]; then
      local pid
      pid="$(cat "$pid_file")"
      if ! kill -0 "$pid" 2>/dev/null; then
        echo "$name exited before becoming ready — check $LOG_DIR/${pid_file##*/}" >&2
        return 1
      fi
    fi
    sleep 2
  done
  echo "$name did not become ready within 120s ($url)." >&2
  return 1
}

wait_url "Prometheus" "http://127.0.0.1:9090/-/ready"

# --- XMPP Connection Request server (TR-069 Annex K) -------------------
# Opt-in (ACS_XMPP_ENABLED=1 in ~/.acs-secrets.env): CGNAT'd CPEs keep an
# outbound XMPP session here so Connection Requests reach them in seconds.
# docs/XMPP-CONNECTION-REQUEST.md. TCP 5222 must be open to the CPEs'
# public egress in the security group. Exported before cmd/api starts so
# provisioning tells CPEs to dial this host's public address.
if [ "${ACS_XMPP_ENABLED:-0}" = "1" ]; then
  echo "=== Starting XMPP server (Prosody) ==="
  export ACS_XMPP_CPE_SERVER_ADDRESS="${ACS_XMPP_CPE_SERVER_ADDRESS:-$PUBLIC_IP}"
  if [ -z "${ACS_XMPP_CERT_DIR:-}" ]; then
    "$ROOT/scripts/xmpp-cert.sh" "$PUBLIC_IP"
  fi
  (cd "$ROOT/infra" && docker compose --profile xmpp up -d prosody)
  XMPP_READY=0
  for _ in $(seq 1 30); do
    if (exec 3<>/dev/tcp/127.0.0.1/5222) 2>/dev/null; then
      XMPP_READY=1
      break
    fi
    sleep 2
  done
  if [ "$XMPP_READY" = "1" ]; then
    echo "XMPP server is accepting connections."
  else
    echo "WARNING: XMPP server did not open 5222 within 60s — check 'docker compose --profile xmpp logs prosody'. cmd/api keeps retrying."
  fi
else
  echo "XMPP Connection Request disabled (ACS_XMPP_ENABLED is not 1); not starting Prosody."
fi
# Grafana's health endpoint can return 200 before the DB field is useful;
# the final whole-stack healthcheck validates the response body as well.
wait_url "Grafana" "http://127.0.0.1:3000/api/health"

echo "=== Building backend binaries ==="
cd "$ROOT/backend"
mkdir -p bin
go build -o bin/acs ./cmd/acs
go build -o bin/api ./cmd/api
go build -o bin/bssadapter ./cmd/bssadapter
go build -o bin/uspc ./cmd/uspc
go build -o bin/migrate ./cmd/migrate

# A fresh EC2 Postgres volume has no ACS schema. Apply and verify all
# embedded migrations before any service accepts CPE traffic. Running this
# again is idempotent, and any migration/checksum mismatch fails the launch
# rather than leaving a partially initialized control plane.
# Per-service, non-superuser database logins (scripts/service-db-logins.sh).
# The roles must exist before cmd/migrate below grants their privileges.
# shellcheck source=scripts/service-db-logins.sh
source "$ROOT/scripts/service-db-logins.sh"
if [ "${ACS_ENV_ALREADY_LOADED:-0}" = "1" ]; then
  # Preloaded (production) environment: its secrets are not in the file
  # gen-env.sh manages, so only report.
  service_db_logins_configured || warn_shared_db_login
else
  ensure_service_db_logins "$ROOT" "${SECRETS_FILE:-$HOME/.acs-secrets.env}"
fi

echo "=== Applying and checking ACS database migrations ==="
./bin/migrate
./bin/migrate -check > "$LOG_DIR/migration-check.json"
echo "ACS database schema verified (evidence: $LOG_DIR/migration-check.json)."

start_process() {
  local name="$1"
  shift
  echo "=== Starting $name ==="
  nohup "$@" > "$LOG_DIR/$name.log" 2>&1 &
  echo $! > "$LOG_DIR/$name.pid"
  sleep 1
  if ! kill -0 "$(cat "$LOG_DIR/$name.pid")" 2>/dev/null; then
    echo "$name failed to start — check $LOG_DIR/$name.log" >&2
    tail -40 "$LOG_DIR/$name.log" || true
    exit 1
  fi
}

# Per-service database logins (scripts/db-service-roles.sh): a service
# that has its own login is started without the schema owner's, and
# without the other services', so none of them is in its environment.
service_env() {
  local own="$1" var
  local -a args=(env)
  if [ -n "${!own:-}" ]; then
    args+=(-u ACS_POSTGRES_DSN -u ACS_POSTGRES_PASSWORD)
    for var in ACS_CWMP_POSTGRES_DSN ACS_API_POSTGRES_DSN ACS_BSS_POSTGRES_DSN ACS_USP_POSTGRES_DSN; do
      [ "$var" = "$own" ] || args+=(-u "$var")
    done
  fi
  printf '%s\n' "${args[@]}"
}
start_service() {
  local name="$1" own="$2" bin="$3"
  local -a prefix
  mapfile -t prefix < <(service_env "$own")
  start_process "$name" "${prefix[@]}" "$bin"
}

start_service acs ACS_CWMP_POSTGRES_DSN "$ROOT/backend/bin/acs"
wait_url "cmd/acs" "${ACS_HEALTH_ACS_URL:-http://127.0.0.1:7547/readyz}" "$LOG_DIR/acs.pid"

start_service api ACS_API_POSTGRES_DSN "$ROOT/backend/bin/api"
wait_url "cmd/api" "${ACS_HEALTH_API_URL:-http://127.0.0.1:8080/readyz}" "$LOG_DIR/api.pid"

start_service bssadapter ACS_BSS_POSTGRES_DSN "$ROOT/backend/bin/bssadapter"
wait_url "cmd/bssadapter" "${ACS_HEALTH_BSS_URL:-http://127.0.0.1:8090/readyz}" "$LOG_DIR/bssadapter.pid"

if [ "${ACS_USP_ALLOW_PLAINTEXT:-false}" = "true" ] && { [ -z "${ACS_USP_TLS_CERT:-}" ] || [ -z "${ACS_USP_TLS_KEY:-}" ]; }; then
  echo "WARNING: USP WebSocket/MQTT is explicitly running plaintext for this quickstart/field-test deployment."
  echo "         Configure ACS_USP_TLS_CERT/ACS_USP_TLS_KEY and set ACS_USP_ALLOW_PLAINTEXT=false before production exposure."
fi
if [ "${ACS_USP_POSTGRES_DSN:-}" != "${ACS_POSTGRES_DSN:-}" ]; then
  start_service uspc ACS_USP_POSTGRES_DSN "$ROOT/backend/bin/uspc"
else
  start_process uspc "$ROOT/backend/bin/uspc"
fi
wait_url "cmd/uspc" "${ACS_HEALTH_USPC_URL:-http://127.0.0.1:8092/readyz}" "$LOG_DIR/uspc.pid"

echo "=== Building frontend ==="
cd "$ROOT/frontend"
echo "VITE_API_BASE_URL=$API_PUBLIC_URL" > .env.local
echo "VITE_GRAFANA_URL=$GRAFANA_URL" >> .env.local
if [ "${ACS_GRAFANA_GATE:-}" = "1" ]; then
  echo "VITE_GRAFANA_GATE=1" >> .env.local
fi
npm install --silent
npm run build

echo "=== Starting frontend static server (:5173) ==="
cd "$ROOT/frontend/dist"
nohup python3 "$ROOT/scripts/spa-server.py" 5173 "$ROOT/frontend/dist" "$API_PUBLIC_URL" > "$LOG_DIR/frontend.log" 2>&1 &
echo $! > "$LOG_DIR/frontend.pid"
wait_url "frontend" "${ACS_HEALTH_FRONTEND_URL:-http://127.0.0.1:5173/}" "$LOG_DIR/frontend.pid"

if lab_front_door_on; then
  echo "=== Starting the TLS front door (Caddy, docs/LAB-TLS.md) ==="
  host_of() { python3 -c 'import sys; from urllib.parse import urlsplit; print(urlsplit(sys.argv[1]).hostname)' "$1"; }
  export ACS_LAB_FRONTEND_HOST="$(host_of "$ACS_LAB_PUBLIC_FRONTEND_URL")"
  export ACS_LAB_API_HOST="$(host_of "$ACS_LAB_PUBLIC_API_URL")"
  export ACS_LAB_BSS_HOST="$(host_of "$ACS_LAB_PUBLIC_BSS_URL")"
  (cd "$ROOT/infra" && docker compose --profile tls up -d caddy)
  echo "API and console listen on 127.0.0.1 only; CPE file transfers reach the API through Caddy on $ACS_LAB_CPE_BIND:8080."
  echo "Caddy asks Let's Encrypt for $ACS_LAB_FRONTEND_HOST, $ACS_LAB_API_HOST and $ACS_LAB_BSS_HOST on first start;"
  echo "check 'docker compose --profile tls logs caddy' if https does not answer within a minute."
fi

echo "=== Whole-stack readiness ==="
bash "$ROOT/scripts/healthcheck.sh"

echo ""
echo "=================================================="
echo "  ACS is running"
echo "=================================================="
CWMP_SCHEME="http"
if [ -n "${ACS_TLS_CERT:-}" ] && [ -n "${ACS_TLS_KEY:-}" ]; then
  CWMP_SCHEME="https"
fi
USP_SCHEME="ws"
if [ -n "${ACS_USP_TLS_CERT:-}" ] && [ -n "${ACS_USP_TLS_KEY:-}" ]; then
  USP_SCHEME="wss"
fi
if [ "$PROFILE" = "production" ]; then
  echo "Console/API: $FRONTEND_PUBLIC_URL (same-origin HTTPS ingress)"
  echo "  SPA upstream: http://127.0.0.1:5173"
  echo "  API upstream: http://127.0.0.1:8080"
else
  echo "Console:     $FRONTEND_PUBLIC_URL"
  echo "API:         $API_PUBLIC_URL"
fi
if [ -n "${ACS_TLS_ADDR:-}" ] && [ "$CWMP_SCHEME" = "https" ]; then
  echo "CWMP URL:    http://$PUBLIC_IP:7547/cwmp (plain, recovery path)"
  echo "CWMP TLS:    https://$PUBLIC_IP:${ACS_TLS_ADDR##*:}/cwmp (second listener)"
else
  echo "CWMP URL:    $CWMP_SCHEME://$PUBLIC_IP:7547/cwmp"
fi
echo "STUN:        $PUBLIC_IP:3478 (UDP)"
if [ "${ACS_XMPP_ENABLED:-0}" = "1" ]; then
  echo "XMPP:        $ACS_XMPP_CPE_SERVER_ADDRESS:5222 (TCP, domain $ACS_XMPP_DOMAIN, ACS JID $ACS_XMPP_JID)"
fi
echo "USP WS:      $USP_SCHEME://$PUBLIC_IP:9877/usp"
echo "USP MQTT:    $PUBLIC_IP:1883"
echo "BSS adapter: http://127.0.0.1:8090 (host-local; use TLS reverse proxy for northbound access)"
echo "USP health:  http://127.0.0.1:8092/readyz"

if [ "${ACS_GRAFANA_GATE:-}" = "1" ]; then
  echo "Grafana:     $ACS_GRAFANA_URL (through the console's sign-in gate)"
elif [ -n "${ACS_GRAFANA_URL:-}" ]; then
  echo "Grafana:     $ACS_GRAFANA_URL"
elif [ "${ACS_GRAFANA_PUBLIC:-}" = "1" ]; then
  echo "Grafana:     http://$PUBLIC_IP:3000"
else
  echo "Grafana:     http://127.0.0.1:3000 on the instance (SSH tunnel required)"
fi
if [ "${ACS_PROMETHEUS_PUBLIC:-}" = "1" ]; then
  echo "Prometheus:  http://$PUBLIC_IP:9090"
else
  echo "Prometheus:  http://127.0.0.1:9090 on the instance (SSH tunnel required)"
fi

echo ""
echo "Console login username: $ACS_BOOTSTRAP_ADMIN_USERNAME"
echo "Grafana login username: admin"
echo "Passwords are redacted. Retrieve them from ~/.acs-secrets.env using a private shell."
echo "USP controller ID: $ACS_USP_CONTROLLER_ID"
echo "(credentials/settings are saved in ~/.acs-secrets.env; keep file permissions at 600)"
if [ "${ACS_PROMETHEUS_PUBLIC:-}" = "1" ]; then
  echo ""
echo "WARNING: Prometheus has no login in this dev mode. Restrict 9090/tcp"
echo "         in the security group to your test IP/CIDR; do not expose it"
echo "         broadly for a production deployment."
fi
echo ""
echo "Logs:   $LOG_DIR/{acs,api,bssadapter,uspc,frontend}.log"
echo "Health: scripts/healthcheck.sh"
echo "Watch:  scripts/logs.sh"
echo "Stop:   scripts/stop.sh"
echo "CPE setup (redacted): scripts/show-cpe-setup.sh"
echo "CPE setup (show secrets interactively): scripts/show-cpe-setup.sh --show-secrets"
echo "=================================================="
