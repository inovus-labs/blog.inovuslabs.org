#!/usr/bin/env bash
# DB dump + content (themes, routes, redirects) + push subscriptions -> private R2 bucket. Local copies in ./dumps.
# Copies older than BACKUP_KEEP_DAYS are pruned only after a successful upload, so if backups stop
# the last good ones are kept.
# Runs nightly at 20:30 UTC (02:00 IST) from systemd/inovus-blogs-backup.timer.
set -euo pipefail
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
db_file="dumps/ghost-db-$ts.sql.gz"
content_file="dumps/ghost-content-$ts.tar.gz"

log "dumping database"
docker compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysqldump -uroot \
    --single-transaction --quick --no-tablespaces --routines --triggers --events \
    --set-gtid-purged=OFF --default-character-set=utf8mb4 ghost' \
  | gzip -6 > "$db_file.part"
gzip -t "$db_file.part"
gzip -dc "$db_file.part" | tail -c 200 | grep -q "Dump completed" || fail "dump is incomplete"
mv "$db_file.part" "$db_file"

log "archiving content"
docker compose exec -T ghost tar -C /var/lib/ghost/content -czf - themes settings data > "$content_file.part"
gzip -t "$content_file.part"
mv "$content_file.part" "$content_file"
uploads=("$db_file" "$content_file")

# Often missing (push off, nobody subscribed, extras not deployed yet), which must not fail the backup.
push_file="dumps/extras-push-$ts.json"
if docker compose cp extras:/data/push.json "$push_file" >/dev/null 2>&1; then
  gzip -6 -f "$push_file"
  uploads+=("$push_file.gz")
else
  rm -f "$push_file"
  log "no push subscriptions to copy"
fi

log "uploading to r2:$BUCKET/ghost/"
for f in "${uploads[@]}"; do
  docker compose --progress quiet run --rm --no-deps -T rclone -q copy "/$f" "r2:$BUCKET/ghost/" --retries 5 --low-level-retries 10
done

log "pruning backups older than ${KEEP_DAYS}d"
docker compose --progress quiet run --rm --no-deps -T rclone -q delete "r2:$BUCKET/ghost/" --min-age "${KEEP_DAYS}d" --retries 5
find dumps -maxdepth 1 -type f \( -name 'ghost-*.gz' -o -name 'extras-*.gz' \) -mtime +"$KEEP_DAYS" -delete
find dumps -maxdepth 1 -type f -name '*.part' -mmin +60 -delete

[ -z "$HC_URL" ] || curl -fsS -m 10 --retry 3 "$HC_URL" >/dev/null || true
log "ok: db $(du -h "$db_file" | cut -f1), content $(du -h "$content_file" | cut -f1)"
