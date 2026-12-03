#!/bin/bash
# Tests scripts/backup.sh and scripts/restore.sh in a temp dir with stub
# pg_dump/psql/pg_restore/age: owner-only permissions, the unencrypted
# warning, age encryption and decryption, checksum verification. Touches
# no database. Needs GNU stat (Linux): bash scripts/tests/backup-restore-test.sh
set -euo pipefail
REPO="$(cd "$(dirname "$0")/../.." && pwd)"
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT; cd "$T"
mkdir -p bin stub-age-bin fw up
cat > bin/pg_dump <<'S'
#!/bin/bash
for a in "$@"; do case "$a" in --file=*) printf 'FAKE-DUMP\n' > "${a#--file=}";; esac; done
S
cat > bin/psql <<'S'
#!/bin/bash
echo "psql $*" >> "$LOG"
S
cat > bin/pg_restore <<'S'
#!/bin/bash
for a in "$@"; do f="$a"; done; cp "$f" "$RESTORED"
S
cat > stub-age-bin/age <<'S'
#!/bin/bash
# stub: "encrypt" = header + payload; "decrypt" = strip header
out=""; dec=0; in=""
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift 2;; -r|-i) shift 2;; -d) dec=1; shift;; *) in="$1"; shift;; esac; done
if [ $dec = 1 ]; then tail -c +10 "$in"; else { printf 'AGESTUB1\n'; cat; } > "$out"; fi
S
chmod +x bin/* stub-age-bin/*
printf 'fw\n' > fw/a.bin; printf 'up\n' > up/b.txt
export PATH="$T/bin:$PATH" ACS_POSTGRES_DSN=postgres://x@db.example:5432/acs ACS_DB_CLIENT_MODE=local
export ACS_FIRMWARE_STORAGE_ROOT="$T/fw" ACS_UPLOAD_STORAGE_ROOT="$T/up" LOG="$T/log" RESTORED="$T/restored.pgdump"
umask 022
mkdir -p backups; touch backups/acs-backup-old.tar.gz; chmod 644 backups/acs-backup-old.tar.gz; chmod 755 backups
fail(){ echo "FAIL: $*"; exit 1; }

echo "== 1: no recipient"
bash $REPO/scripts/backup.sh ./backups 2> err1 >/dev/null
grep -q "NOT encrypted" err1 || fail "no warning"
f=$(ls backups/acs-backup-2*.tar.gz); [ "$(stat -c %a "$f")" = 600 ] || fail "perm $(stat -c %a "$f")"
[ "$(stat -c %a "$f.sha256")" = 600 ] || fail "sidecar perm"
[ "$(stat -c %a backups)" = 700 ] || fail "dir perm"
[ "$(stat -c %a backups/acs-backup-old.tar.gz)" = 600 ] || fail "old not tightened"
(cd backups && sha256sum -c "$(basename "$f").sha256" >/dev/null) || fail "sidecar check"
ls backups/*.partial 2>/dev/null && fail "partial left"
rm -rf fw up; bash $REPO/scripts/restore.sh "$f" >/dev/null 2>&1 || fail "restore plain"
grep -q FAKE-DUMP "$RESTORED" && grep -qx fw fw/a.bin && grep -qx up up/b.txt || fail "restore content"
echo ok

echo "== 2: recipient set, age missing"
before=$(ls backups | wc -l)
if ACS_BACKUP_AGE_RECIPIENT=age1abc bash $REPO/scripts/backup.sh ./backups >/dev/null 2>err2; then fail "should fail"; fi
grep -q "not installed" err2 || fail "msg"; [ "$(ls backups | wc -l)" = "$before" ] || fail "wrote file"
echo ok

echo "== 3: bad recipient"
set +e; PATH="$T/stub-age-bin:$PATH" ACS_BACKUP_AGE_RECIPIENT=notakey bash $REPO/scripts/backup.sh ./backups >/dev/null 2>&1; rc=$?; set -e
[ $rc = 2 ] || fail "rc=$rc"
echo ok

echo "== 4: encrypted"
sleep 1
PATH="$T/stub-age-bin:$PATH" ACS_BACKUP_AGE_RECIPIENT="age1abc age1def" bash $REPO/scripts/backup.sh ./backups 2>err4 >/dev/null
grep -q "NOT encrypted" err4 && fail "warned while encrypting"
e=$(ls backups/*.tar.gz.age); [ "$(stat -c %a "$e")" = 600 ] || fail "age perm"
head -c 9 "$e" | grep -q AGESTUB1 || fail "not via age"
(cd backups && sha256sum -c "$(basename "$e").sha256" >/dev/null) || fail "age sidecar"
if bash $REPO/scripts/restore.sh "$e" >/dev/null 2>err5; then fail "restore w/o identity"; fi
grep -q ACS_BACKUP_AGE_IDENTITY err5 || fail "identity msg"
rm -f "$RESTORED"; echo key > id.txt
PATH="$T/stub-age-bin:$PATH" ACS_BACKUP_AGE_IDENTITY=id.txt bash $REPO/scripts/restore.sh "$e" >/dev/null 2>&1 || fail "restore age"
grep -q FAKE-DUMP "$RESTORED" || fail "age restore content"
echo ok

echo "== 5: tampered checksum"
echo "0000  x" > "$e.sha256"
if PATH="$T/stub-age-bin:$PATH" ACS_BACKUP_AGE_IDENTITY=id.txt bash $REPO/scripts/restore.sh "$e" >/dev/null 2>&1; then fail "accepted bad checksum"; fi
echo ok
echo ALL PASS
