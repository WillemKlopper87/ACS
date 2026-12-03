#!/bin/bash
# Restore a scripts/backup.sh tarball. This is destructive on the target
# database and file stores: public schema and restored storage roots are
# replaced with the backup contents.
#
# Usage: ACS_POSTGRES_DSN=postgres://... scripts/restore.sh <backup.tar.gz[.age]>
# Optional:
#   ACS_FIRMWARE_STORAGE_ROOT / ACS_UPLOAD_STORAGE_ROOT
#   ACS_DB_CLIENT_MODE=auto|compose|local (default auto)
#   ACS_BACKUP_AGE_IDENTITY  path to the age private key file (from
#                            age-keygen) -- required for a .age backup.
#                            Copy it to the host only for the restore and
#                            remove it afterwards.
set -euo pipefail
umask 077

: "${ACS_POSTGRES_DSN:?ACS_POSTGRES_DSN is required}"
FILE="${1:?usage: restore.sh <backup.tar.gz[.age]>}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
FW="${ACS_FIRMWARE_STORAGE_ROOT:-$ROOT/backend/firmware-storage}"
UP="${ACS_UPLOAD_STORAGE_ROOT:-$ROOT/backend/upload-storage}"
MODE="${ACS_DB_CLIENT_MODE:-auto}"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

case "$MODE" in auto|compose|local) ;; *) echo "ACS_DB_CLIENT_MODE must be auto, compose or local" >&2; exit 2 ;; esac

compose_postgres_container() {
  command -v docker >/dev/null 2>&1 || return 1
  docker ps --filter 'label=com.docker.compose.service=postgres' --format '{{.ID}}' 2>/dev/null | head -n1
}

is_default_local_dsn() {
  case "$ACS_POSTGRES_DSN" in
    postgres://*@localhost:5432/acs*|postgresql://*@localhost:5432/acs*|postgres://*@127.0.0.1:5432/acs*|postgresql://*@127.0.0.1:5432/acs*) return 0 ;;
    *) return 1 ;;
  esac
}

if [ -f "$FILE.sha256" ]; then
  # Compare the hash only: sidecars from older backup.sh versions record
  # the path as it was given to backup.sh, not the bare file name.
  want="$(awk '{print $1; exit}' "$FILE.sha256")"
  got="$(sha256sum "$FILE" | awk '{print $1}')"
  [ "$want" = "$got" ] || { echo "checksum mismatch for $FILE" >&2; exit 1; }
  echo "$FILE: checksum OK"
fi
case "$FILE" in
  *.age)
    : "${ACS_BACKUP_AGE_IDENTITY:?$FILE is age-encrypted: set ACS_BACKUP_AGE_IDENTITY to the age private key file}"
    command -v age >/dev/null 2>&1 || { echo "age not installed (apt-get install age)" >&2; exit 1; }
    # Decrypt into the private (0700) work dir only; removed on exit.
    age -d -i "$ACS_BACKUP_AGE_IDENTITY" "$FILE" | tar -C "$WORK" -xzf -
    ;;
  *)
    tar -C "$WORK" -xzf "$FILE"
    ;;
esac
[ -s "$WORK/acs.pgdump" ] || { echo "backup does not contain acs.pgdump" >&2; exit 1; }

echo "restoring database (drops the current public schema)"
PG_CONTAINER="$(compose_postgres_container || true)"
if [ "$MODE" = "compose" ] || { [ "$MODE" = "auto" ] && is_default_local_dsn && [ -n "$PG_CONTAINER" ]; }; then
  if [ -z "$PG_CONTAINER" ]; then
    echo "compose DB client requested but no running Compose postgres service was found" >&2
    exit 1
  fi
  echo "using psql/pg_restore from running Postgres container $PG_CONTAINER"
  docker exec "$PG_CONTAINER" psql -U acs -d acs -v ON_ERROR_STOP=1 -c 'DROP SCHEMA public CASCADE; CREATE SCHEMA public;'
  docker exec -i "$PG_CONTAINER" pg_restore --no-owner --no-privileges -U acs -d acs < "$WORK/acs.pgdump"
else
  command -v psql >/dev/null 2>&1 || { echo "psql not found" >&2; exit 1; }
  command -v pg_restore >/dev/null 2>&1 || { echo "pg_restore not found" >&2; exit 1; }
  psql -v ON_ERROR_STOP=1 "$ACS_POSTGRES_DSN" -c 'DROP SCHEMA public CASCADE; CREATE SCHEMA public;'
  pg_restore --no-owner --no-privileges --dbname="$ACS_POSTGRES_DSN" "$WORK/acs.pgdump"
fi

restore_store() {
  local archive_name="$1" target="$2"
  if [ -f "$WORK/$archive_name.tar" ]; then
    echo "restoring $archive_name into $target"
    rm -rf "$target"
    mkdir -p "$target"
    # The script's umask 077 protects the database dump and temp files;
    # the stores get back the modes they were archived with.
    ( umask 022; tar -C "$target" -xf "$WORK/$archive_name.tar" )
  fi
}
restore_store firmware-storage "$FW"
restore_store upload-storage "$UP"

echo "restore complete — start the services; store.Migrate applies any migrations newer than the backup"
echo "With per-service database logins (scripts/db-service-roles.sh), run cmd/migrate as the owner before"
echo "starting the services: the restore recreated the schema without their privileges. scripts/start.sh does."
