# shellcheck shell=bash
# Sourced by scripts/start.sh: per-service database logins.
#
# The "acs" role in the Compose Postgres is the schema owner and, in the
# official image, a superuser. Services that connect as it can read and
# write every table and run arbitrary SQL as superuser.
# scripts/db-service-roles.sh gives each service a non-superuser login with
# only the tables its code uses.
#
# ACS_DB_SERVICE_ROLES=1 (written by gen-env.sh into new secrets files)
# makes start.sh run db-service-roles.sh once, before cmd/migrate grants
# the privileges. Secrets files from before this setting have no such
# line: those deployments keep the shared login, with a warning, until the
# owner switches over (docs/OPERATIONS-RUNBOOK.md, "Separate database
# logins per service").

service_db_logins_configured() {
  [ -n "${ACS_CWMP_POSTGRES_DSN:-}" ] && [ -n "${ACS_API_POSTGRES_DSN:-}" ] \
    && [ -n "${ACS_BSS_POSTGRES_DSN:-}" ] && [ -n "${ACS_USP_POSTGRES_DSN:-}" ] \
    && [ "${ACS_USP_POSTGRES_DSN}" != "${ACS_POSTGRES_DSN:-}" ]
}

warn_shared_db_login() {
  cat >&2 <<'WARN'
WARNING: the ACS services connect to Postgres as the schema owner "acs",
WARNING: which is a superuser in the Compose Postgres. Any compromised
WARNING: service can then read and change every table and run SQL as
WARNING: superuser. Switch to per-service logins (takes effect on restart):
WARNING:   scripts/db-service-roles.sh && scripts/stop.sh && scripts/start.sh
WARNING: (back out with: scripts/db-service-roles.sh --disable, then restart)
WARN
}

# ensure_service_db_logins <repo-root> <secrets-file>
# Runs before cmd/migrate: the roles must exist for migrate to grant them.
# On success the per-service DSN lines are loaded from the secrets file
# into this shell. Never fatal: on any problem the services keep the shared
# login and the warning says how to switch.
ensure_service_db_logins() {
  local root="$1" secrets="$2"
  if service_db_logins_configured; then
    echo "Per-service database logins: on (scripts/db-service-roles.sh)."
    return 0
  fi
  if [ "${ACS_DB_SERVICE_ROLES:-0}" = "1" ]; then
    if ! command -v psql >/dev/null 2>&1; then
      echo "WARNING: ACS_DB_SERVICE_ROLES=1 but psql is not installed (apt-get install postgresql-client); keeping the shared login." >&2
    else
      echo "=== Creating per-service database logins (scripts/db-service-roles.sh) ==="
      # cmd/migrate runs right after this in start.sh and grants the
      # privileges, so the script's own migrate run is skipped.
      if ACS_SECRETS_FILE="$secrets" ACS_ROLES_SKIP_MIGRATE=1 bash "$root/scripts/db-service-roles.sh"; then
        # Load only the four DSN lines: start.sh has already overridden
        # some settings from the secrets file (loopback binds behind the
        # lab front door and in production), and re-reading the whole file
        # would undo that.
        # shellcheck disable=SC1090
        source <(grep -E '^export ACS_(CWMP|API|BSS|USP)_POSTGRES_DSN=' "$secrets")
        if service_db_logins_configured; then
          return 0
        fi
      fi
      echo "WARNING: scripts/db-service-roles.sh did not complete; keeping the shared login for services without their own." >&2
    fi
  fi
  warn_shared_db_login
}
