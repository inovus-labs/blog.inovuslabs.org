#!/usr/bin/env bash
# One .tar a night: dumps of both databases + content (themes, routes, redirects) -> private R2 bucket. Local copies in ./dumps.
# Copies older than BACKUP_KEEP_DAYS are pruned only after a successful upload, so if backups stop
# the last good ones are kept.
# Runs nightly at 20:30 UTC (02:00 IST) from systemd/inovus-blogs-backup.timer.
# -E: a failure inside a function must raise the alert too.
set -Eeuo pipefail
# The dumps hold members' addresses.
umask 077
cd "$(dirname "$0")/.."

envval() { sed -n "s/^$1=//p" .env | tail -n1 | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/"; }

BUCKET="$(envval BACKUP_R2_BUCKET)"
KEEP_DAYS="$(envval BACKUP_KEEP_DAYS)"; KEEP_DAYS="${KEEP_DAYS:-30}"
HC_URL="$(envval BACKUP_HEALTHCHECK_URL)"
[ -n "$BUCKET" ] || { echo "BACKUP_R2_BUCKET is not set" >&2; exit 1; }
[ "$BUCKET" != "$(envval R2_BUCKET)" ] || { echo "refusing: BACKUP_R2_BUCKET is the public uploads bucket" >&2; exit 1; }
# 0 would prune the backup that was just uploaded.
[[ "$KEEP_DAYS" =~ ^[0-9]+$ ]] && [ "$KEEP_DAYS" -ge 1 ] || { echo "BACKUP_KEEP_DAYS must be a whole number >= 1" >&2; exit 1; }

log() { echo "[$(date -u +%FT%TZ)] $*"; }
fail() {
  log "BACKUP FAILED: $*" >&2
  [ -z "$HC_URL" ] || curl -fsS -m 10 --retry 3 "$HC_URL/fail" >/dev/null || true
  exit 1
}
trap 'fail "line $LINENO"' ERR

exec 9>/tmp/inovus-blogs-backup.lock
flock -n 9 || { log "another backup is running"; exit 0; }

ts="$(date -u +%Y%m%dT%H%MZ)"
mkdir -p dumps
# Docker creates dumps/ as root if an rclone run mounts it before this script ever has.
[ -w dumps ] || fail "dumps/ is not writable: sudo chown $(id -un): dumps"
name="inovus-blogs-$ts"
backup="dumps/$name.tar"
work=dumps/.work
rm -rf "$work"
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/$name"

dump() {
  local file="$work/$name/$1-db.sql.gz"
  log "dumping database $1"
  docker compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysqldump -uroot \
      --single-transaction --quick --no-tablespaces --routines --triggers --events \
      --hex-blob --set-gtid-purged=OFF --default-character-set=utf8mb4 "$1"' sh "$1" \
    | gzip -6 > "$file"
  gzip -t "$file"
  gzip -dc "$file" | tail -c 200 | grep -q "Dump completed" || fail "the $1 dump is incomplete"
}
# One dump each, so that restoring Ghost doesn't also roll back the extras.
dump ghost
# Missing until the first deploy that sets MYSQL_EXTRAS_PASSWORD.
has_extras="$(docker compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot -N -e "
  SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = \"extras\""')"
if [ "$has_extras" = 1 ]; then dump extras; else log "no extras database yet"; fi

log "archiving content"
docker compose exec -T ghost tar -C /var/lib/ghost/content -czf - themes settings data > "$work/$name/ghost-content.tar.gz"
gzip -t "$work/$name/ghost-content.tar.gz"

tar -C "$work" -cf "$backup.part" "$name"
tar -tf "$backup.part" >/dev/null
mv "$backup.part" "$backup"

log "uploading to r2:$BUCKET/ghost/"
docker compose --progress quiet run --rm --no-deps -T rclone -q copy "/$backup" "r2:$BUCKET/ghost/" --retries 5 --low-level-retries 10

log "pruning backups older than ${KEEP_DAYS}d"
docker compose --progress quiet run --rm --no-deps -T rclone -q delete "r2:$BUCKET/ghost/" --min-age "${KEEP_DAYS}d" --retries 5
# The .gz names are from before a backup was one file.
find dumps -maxdepth 1 -type f \( -name 'inovus-blogs-*.tar' -o -name 'ghost-*.gz' -o -name 'extras-*.gz' \) -mtime +"$KEEP_DAYS" -delete
find dumps -maxdepth 1 -type f -name '*.part' -mmin +60 -delete

[ -z "$HC_URL" ] || curl -fsS -m 10 --retry 3 "$HC_URL" >/dev/null || true
log "ok: $backup, $(du -h "$backup" | cut -f1)"
