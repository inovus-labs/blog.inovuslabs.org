#!/usr/bin/env bash
# Create the extras database and its user, next to Ghost's, if they are missing. Safe to repeat. MySQL must be running.
set -euo pipefail
cd "$(dirname "$0")/.."

envval() { sed -n "s/^$1=//p" .env | tail -n1 | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/"; }

password="${MYSQL_EXTRAS_PASSWORD:-$(envval MYSQL_EXTRAS_PASSWORD)}"
[ -n "$password" ] || { echo "MYSQL_EXTRAS_PASSWORD is not set, so push notifications stay off"; exit 0; }
[[ "$password" =~ ^[A-Za-z0-9]+$ ]] || { echo "MYSQL_EXTRAS_PASSWORD may only hold letters and digits" >&2; exit 1; }

docker compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot' <<SQL
CREATE DATABASE IF NOT EXISTS extras CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;
CREATE USER IF NOT EXISTS 'extras'@'%' IDENTIFIED BY '$password';
ALTER USER 'extras'@'%' IDENTIFIED BY '$password';
GRANT ALL PRIVILEGES ON extras.* TO 'extras'@'%';
SQL
