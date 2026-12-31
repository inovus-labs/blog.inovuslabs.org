#!/usr/bin/env bash
# Replace the ghost or extras DB with a dump (.sql or .sql.gz), whichever the dump is of.
# The dump file is only read. Ghost or extras is left stopped.
#   scripts/restore.sh backup/inovus-ghost-2026-12-21.sql [--yes]
set -euo pipefail
cd "$(dirname "$0")/.."

dump="${1:?usage: scripts/restore.sh <dump.sql|dump.sql.gz> [--yes]}"
[ -f "$dump" ] || { echo "no such file: $dump" >&2; exit 1; }
case "$dump" in
  *.tar) echo "unpack it first: tar -xf $dump -C dumps, then restore one of its -db.sql.gz files" >&2; exit 1 ;;
  *.gz) reader=(gzip -dc) ;;
  *) reader=(cat) ;;
esac

"${reader[@]}" "$dump" | tail -c 300 | grep -q "Dump completed" \
  || { echo "refusing: $dump is incomplete (no 'Dump completed' trailer)" >&2; exit 1; }
db="$("${reader[@]}" "$dump" 2>/dev/null | head -n 10 | sed -n 's/^-- Host: .* Database: //p' || true)"
case "$db" in
  ghost | extras) ;;
  *) echo "refusing: $dump is of database '${db:-unknown}', not ghost or extras" >&2; exit 1 ;;
esac
echo "dump:   $dump ($(du -h "$dump" | cut -f1)), database $db"
command -v sha256sum >/dev/null && echo "sha256: $(sha256sum "$dump" | cut -d' ' -f1)"

if [ "${2:-}" != "--yes" ]; then
  read -r -p "This REPLACES the '$db' database. Type 'yes': " ans
  [ "$ans" = "yes" ] || { echo "aborted"; exit 1; }
fi

mysql_root() {
  docker compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot --default-character-set=utf8mb4 "$@"' sh "$@"
}

docker compose stop "$db"   # the service has the same name
docker compose up -d --wait mysql

mysql_root -e "DROP DATABASE IF EXISTS $db;
  CREATE DATABASE $db CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;"
if [ "$db" = ghost ]; then
  mysql_root -e "GRANT ALL PRIVILEGES ON ghost.* TO 'ghost'@'%';"
else
  ./scripts/extras-db.sh
fi

# Strip DEFINERs (Aiven's avnadmin@% on the members_resolved_subscription view).
# Only mysqldump's /*!50xxx */ lines are touched, never row data.
start=$(date +%s)
"${reader[@]}" "$dump" \
  | sed -E '/^\/\*!50[0-9]{3} /s/DEFINER=`[^`]+`@`[^`]+`//g' \
  | mysql_root "$db"
echo "imported in $(( $(date +%s) - start ))s"

if [ "$db" = extras ]; then
  mysql_root -t extras -e "SELECT (SELECT COUNT(*) FROM push_subscriptions) AS push_subscriptions, (SELECT COUNT(*) FROM push_sent) AS push_sent;" || true
  echo "extras is stopped. Start it with: docker compose up -d extras"
  exit
fi

mysql_root -t ghost -e "
  SELECT (SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA='ghost' AND TABLE_TYPE='BASE TABLE') AS tables_,
         (SELECT COUNT(*) FROM information_schema.VIEWS  WHERE TABLE_SCHEMA='ghost') AS views_,
         (SELECT COUNT(*) FROM posts)   AS posts,
         (SELECT COUNT(*) FROM members) AS members,
         (SELECT COUNT(*) FROM users)   AS users,
         (SELECT COUNT(*) FROM members_resolved_subscription) AS view_rows;
  SELECT currentVersion AS ghost_db_version FROM migrations ORDER BY id DESC LIMIT 1;
  SELECT locked AS migrations_locked FROM migrations_lock;"

echo "Ghost is stopped. Check GHOST_URL and R2_PATH_PREFIX in .env, and that ghost/Dockerfile is not older than ghost_db_version above, then: docker compose up -d"
