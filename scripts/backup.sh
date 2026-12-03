#!/bin/bash
# Full backup of everything the ACS needs to recover: a custom-format
# PostgreSQL dump plus the firmware and CPE-upload stores. Produces one
# timestamped tarball and SHA-256 sidecar; pair with scripts/restore.sh.
#
# Usage: ACS_POSTGRES_DSN=postgres://... scripts/backup.sh [dest-dir]
# Optional:
#   ACS_FIRMWARE_STORAGE_ROOT / ACS_UPLOAD_STORAGE_ROOT
#   ACS_DB_CLIENT_MODE=auto|compose|local (default auto)
#   ACS_BACKUP_AGE_RECIPIENT  age public key(s) ("age1...", from
#                             age-keygen; several separated by spaces). When set, the
#                             tarball is encrypted with age and written as
#                             acs-backup-<stamp>.tar.gz.age; the private key
#                             stays off this host and is only needed by
#                             scripts/restore.sh. Install: apt-get install age
#
# The backup holds the whole database (two-step sign-in secrets, reset
# tokens, subscriber identifiers), so it is always written owner-only:
# umask 077, the file 0600 and the destination directory 0700. Without
# ACS_BACKUP_AGE_RECIPIENT the file is still produced (unencrypted, 0600)
# and a warning is printed, so an existing cron job keeps working.
#
# In the standard quickstart, PostgreSQL runs in Docker. auto mode uses
# that container's pg_dump when the DSN targets localhost:5432/acs, which
# guarantees the client major version matches the server. External DBs use
# the host pg_dump instead.
set -euo pipefail
umask 077

: "${ACS_POSTGRES_DSN:?ACS_POSTGRES_DSN is required}"
DEST="${1:-./backups}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
FW="${ACS_FIRMWARE_STORAGE_ROOT:-$ROOT/backend/firmware-storage}"
UP="${ACS_UPLOAD_STORAGE_ROOT:-$ROOT/backend/upload-storage}"
MODE="${ACS_DB_CLIENT_MODE:-auto}"
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
WORK="$(mktemp -d)"
OUT=""
trap 'rm -rf "$WORK"; rm -f "${OUT:-/nonexistent}.partial"' EXIT

case "$MODE" in auto|compose|local) ;; *) echo "ACS_DB_CLIENT_MODE must be auto, compose or local" >&2; exit 2 ;; esac

AGE_RECIPIENTS="${ACS_BACKUP_AGE_RECIPIENT:-}"
if [ -n "$AGE_RECIPIENTS" ] && [ -z "${AGE_RECIPIENTS//[[:space:]]/}" ]; then
  # Set but blank: a typo, not a choice. Refuse rather than guess.
  echo "ACS_BACKUP_AGE_RECIPIENT is set but blank: give an age public key (age1...) or unset it" >&2
  exit 2
fi
if [ -n "$AGE_RECIPIENTS" ]; then
  # Asked for encryption: never fall back to plaintext.
  command -v age >/dev/null 2>&1 || { echo "ACS_BACKUP_AGE_RECIPIENT is set but age is not installed (apt-get install age)" >&2; exit 1; }
  AGE_ARGS=()
  for r in $AGE_RECIPIENTS; do
    case "$r" in age1*) ;; *) echo "ACS_BACKUP_AGE_RECIPIENT: '$r' is not an age public key (age1...)" >&2; exit 2 ;; esac
    AGE_ARGS+=(-r "$r")
  done
else
  cat >&2 <<'WARN'
WARNING: ACS_BACKUP_AGE_RECIPIENT is not set; this backup is NOT encrypted.
WARNING: It contains the full database (two-step sign-in secrets, reset tokens,
WARNING: subscriber identifiers). It is written owner-only (0600), but set
WARNING: ACS_BACKUP_AGE_RECIPIENT to an age public key to encrypt it.
WARN
fi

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

mkdir -p "$DEST"
chmod 700 "$DEST" 2>/dev/null || echo "WARNING: could not chmod 700 $DEST; check who else can list it" >&2
# Tighten tarballs written by earlier versions of this script (0644).
find "$DEST" -maxdepth 1 -type f -name 'acs-backup-*' ! -perm 600 -exec chmod 600 {} + 2>/dev/null || true
echo "[$STAMP] dumping database"
PG_CONTAINER="$(compose_postgres_container || true)"
if [ "$MODE" = "compose" ] || { [ "$MODE" = "auto" ] && is_default_local_dsn && [ -n "$PG_CONTAINER" ]; }; then
  if [ -z "$PG_CONTAINER" ]; then
    echo "compose DB client requested but no running Compose postgres service was found" >&2
    exit 1
  fi
  echo "[$STAMP] using pg_dump from running Postgres container $PG_CONTAINER"
  docker exec "$PG_CONTAINER" pg_dump --format=custom --no-owner --no-privileges -U acs -d acs > "$WORK/acs.pgdump"
else
  command -v pg_dump >/dev/null 2>&1 || { echo "pg_dump not found; install a client matching your external PostgreSQL server" >&2; exit 1; }
  echo "[$STAMP] using host pg_dump for external/local database"
  pg_dump --format=custom --no-owner --no-privileges --file="$WORK/acs.pgdump" "$ACS_POSTGRES_DSN"
fi

archive_store() {
  local archive_name="$1" dir="$2"
  if [ -d "$dir" ]; then
    echo "[$STAMP] archiving $archive_name from $dir"
    # Archive the directory contents, not its basename. That makes a
    # backup portable across custom storage-root paths at restore time.
    tar -C "$dir" -cf "$WORK/$archive_name.tar" .
  else
    echo "[$STAMP] $archive_name not present at $dir — skipping"
  fi
}
archive_store firmware-storage "$FW"
archive_store upload-storage "$UP"

NAME="acs-backup-$STAMP.tar.gz"
if [ -n "$AGE_RECIPIENTS" ]; then
  NAME="$NAME.age"
  OUT="$DEST/$NAME"
  # Stream into age: no plaintext archive is written outside the private work dir.
  tar -C "$WORK" -czf - . | age "${AGE_ARGS[@]}" -o "$OUT.partial"
else
  OUT="$DEST/$NAME"
  tar -C "$WORK" -czf "$OUT.partial" .
fi
chmod 600 "$OUT.partial"
mv "$OUT.partial" "$OUT"
# Sidecar names the file relative to its own directory, so
# `cd "$DEST" && sha256sum -c <name>.sha256` works wherever DEST is.
(cd "$DEST" && sha256sum "$NAME" > "$NAME.sha256" && chmod 600 "$NAME.sha256")
echo "[$STAMP] wrote $OUT ($(du -h "$OUT" | cut -f1)) — checksum in $OUT.sha256"
