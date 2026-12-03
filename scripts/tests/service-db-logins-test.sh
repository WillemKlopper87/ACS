#!/bin/bash
# Tests scripts/service-db-logins.sh (sourced by start.sh), the
# ACS_ROLES_SKIP_MIGRATE path of db-service-roles.sh, and that gen-env.sh
# turns per-service logins on only in newly generated secrets files. Runs
# in a temp dir with a stub psql; touches no database and no real
# secrets file. Needs openssl: bash scripts/tests/service-db-logins-test.sh
set -euo pipefail
SRC="$(cd "$(dirname "$0")/../.." && pwd)"
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
fail(){ echo "FAIL: $*"; exit 1; }
# Copy of the scripts: gen-env.sh writes infra/.env next to them.
mkdir -p "$T/repo/infra" "$T/repo/backend" "$T/bin" "$T/home"
cp -r "$SRC/scripts" "$T/repo/scripts"
R="$T/repo"
cat > "$T/bin/psql" <<'S'
#!/bin/bash
echo "psql $*" >> "$PSQL_LOG"; cat >/dev/null
S
cat > "$T/bin/go" <<'S'
#!/bin/bash
echo "go $*" >> "$PSQL_LOG"
S
chmod +x "$T/bin/"*
export PSQL_LOG="$T/psql.log" HOME="$T/home"

lab_file() { # a pre-existing lab secrets file: no ACS_DB_SERVICE_ROLES line
  cat > "$1" <<'F'
export ACS_POSTGRES_PASSWORD="ownerpw"
export ACS_POSTGRES_DSN="postgres://acs:ownerpw@localhost:5432/acs?sslmode=disable"
export ACS_USP_POSTGRES_DSN="$ACS_POSTGRES_DSN"
F
  chmod 600 "$1"
}
run_ensure() { # <secrets> [extra env...]; prints stderr to $T/err
  local s="$1"; shift
  env -i PATH="$T/bin:/usr/bin:/bin" HOME="$HOME" PSQL_LOG="$PSQL_LOG" "$@" bash -c '
    set -euo pipefail
    source "$1"; source "$2/scripts/service-db-logins.sh"
    ensure_service_db_logins "$2" "$1"
    service_db_logins_configured && echo CONFIGURED || echo SHARED
  ' _ "$s" "$R" 2>"$T/err" | tail -n1
}

echo "== existing lab file, no opt-in: warn, change nothing"
lab_file "$T/s1"; cp "$T/s1" "$T/s1.orig"; : > "$PSQL_LOG"
out=$(run_ensure "$T/s1")
[ "$out" = SHARED ] || fail "$out"
grep -q 'superuser' "$T/err" || fail "no warning"
[ ! -s "$PSQL_LOG" ] || fail "psql called"
cmp -s "$T/s1" "$T/s1.orig" || fail "secrets file changed"
echo ok

echo "== opted in: roles created, DSNs written and loaded, migrate skipped"
lab_file "$T/s2"; echo 'export ACS_DB_SERVICE_ROLES="1"' >> "$T/s2"; : > "$PSQL_LOG"
out=$(run_ensure "$T/s2")
[ "$out" = CONFIGURED ] || { cat "$T/err"; fail "$out"; }
[ "$(grep -c '^psql' "$PSQL_LOG")" = 4 ] || fail "psql calls: $(cat "$PSQL_LOG")"
grep -q '^go ' "$PSQL_LOG" && fail "migrate ran"
for v in CWMP API BSS USP; do grep -q "^export ACS_${v}_POSTGRES_DSN=\"postgres://acs_" "$T/s2" || fail "$v DSN"; done
[ "$(grep -c '^export ACS_USP_POSTGRES_DSN=' "$T/s2")" = 1 ] || fail "duplicate USP DSN"
grep -q '^export ACS_POSTGRES_PASSWORD="ownerpw"' "$T/s2" || fail "owner password lost"
[ "$(stat -c %a "$T/s2")" = 600 ] || fail "perm"
echo ok

echo "== loading the new DSNs keeps start.sh's forced loopback binds"
lab_file "$T/s5"; printf '%s
' 'export ACS_DB_SERVICE_ROLES="1"' 'export ACS_API_ADDR=":8080"' 'export ACS_FRONTEND_BIND="0.0.0.0"' >> "$T/s5"; : > "$PSQL_LOG"
out=$(env -i PATH="$T/bin:/usr/bin:/bin" HOME="$HOME" PSQL_LOG="$PSQL_LOG" bash -c '
  set -euo pipefail
  source "$1"; export ACS_API_ADDR="127.0.0.1:8080" ACS_FRONTEND_BIND="127.0.0.1"
  source "$2/scripts/service-db-logins.sh"; ensure_service_db_logins "$2" "$1"
  service_db_logins_configured || echo SHARED
  echo "$ACS_API_ADDR $ACS_FRONTEND_BIND"
' _ "$T/s5" "$R" 2>"$T/err" | tail -n1)
[ "$out" = "127.0.0.1:8080 127.0.0.1" ] || { cat "$T/err"; fail "binds reset to: $out"; }
echo ok

echo "== already configured: nothing rotated"
cp "$T/s2" "$T/s2.orig"; : > "$PSQL_LOG"
out=$(run_ensure "$T/s2")
[ "$out" = CONFIGURED ] || fail "$out"
[ ! -s "$PSQL_LOG" ] || fail "psql called again"
cmp -s "$T/s2" "$T/s2.orig" || fail "rotated"
echo ok

echo "== --disable turns the opt-in off so start.sh does not re-enable"
cp "$T/s2" "$T/s4"; : > "$PSQL_LOG"
env -i PATH="$T/bin:/usr/bin:/bin" HOME="$HOME" PSQL_LOG="$PSQL_LOG" ACS_SECRETS_FILE="$T/s4" bash "$R/scripts/db-service-roles.sh" --disable >/dev/null
grep -q '^export ACS_DB_SERVICE_ROLES="0"' "$T/s4" || fail "opt-in not cleared"
grep -q '^export ACS_CWMP_POSTGRES_DSN=' "$T/s4" && fail "DSN left"
: > "$PSQL_LOG"
out=$(run_ensure "$T/s4")
[ "$out" = SHARED ] || fail "$out"
[ ! -s "$PSQL_LOG" ] || fail "re-enabled"
echo ok

echo "== opted in without psql: warn, keep shared login"
lab_file "$T/s3"; echo 'export ACS_DB_SERVICE_ROLES="1"' >> "$T/s3"
mkdir -p "$T/nopsql"; cp "$T/bin/go" "$T/nopsql/"
out=$(env -i PATH="$T/nopsql:/usr/bin:/bin" HOME="$HOME" bash -c 'source "$1"; source "$2/scripts/service-db-logins.sh"; ensure_service_db_logins "$2" "$1"; service_db_logins_configured && echo CONFIGURED || echo SHARED' _ "$T/s3" "$R" 2>"$T/err")
[ "$out" = SHARED ] || fail "$out"
grep -q 'psql is not installed' "$T/err" || fail "no psql warning"
echo ok

echo "== gen-env: new file opts in; existing file is not backfilled"
( cd "$T" && PATH="$T/bin:$PATH" bash -c 'source "$1/scripts/gen-env.sh"' _ "$R" >/dev/null )
grep -q '^export ACS_DB_SERVICE_ROLES="1"' "$HOME/.acs-secrets.env" || fail "new file lacks opt-in"
lab_file "$HOME/.acs-secrets.env"
( cd "$T" && PATH="$T/bin:$PATH" bash -c 'source "$1/scripts/gen-env.sh"' _ "$R" >/dev/null )
grep -q 'ACS_DB_SERVICE_ROLES' "$HOME/.acs-secrets.env" && fail "existing file backfilled"
grep -q '^export ACS_POSTGRES_PASSWORD="ownerpw"' "$HOME/.acs-secrets.env" || fail "owner password changed"
echo ok
echo ALL PASS
