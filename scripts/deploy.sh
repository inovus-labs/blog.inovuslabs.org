#!/usr/bin/env bash
# Deploys origin/master: backup first, then files, images and containers.
# GitHub Actions runs it on every merge to master; you can also run it from your laptop, with Go installed.
#   scripts/deploy.sh admin@<host>        (SSH_KEY=~/.ssh/<key> to pick a key)
# Only committed files are shipped, plus the extras binary built from them here,
# so .env, dumps/ and backup/ on the host are never touched.
set -euo pipefail
cd "$(dirname "$0")/.."

target="${1:?usage: scripts/deploy.sh user@host}"
site=https://blog.inovuslabs.org
ssh_opts=(-o BatchMode=yes -o ConnectTimeout=20)
[ -n "${SSH_KEY:-}" ] && ssh_opts+=(-i "$SSH_KEY" -o IdentitiesOnly=yes)
fail() { echo "deploy: $*" >&2; exit 1; }
on_host() { ssh "${ssh_opts[@]}" "$target" "$@"; }

git fetch --quiet origin master
[ -z "$(git status --porcelain --untracked-files=no)" ] || fail "uncommitted changes: commit or stash them first"
[ "$(git rev-parse HEAD)" = "$(git rev-parse origin/master)" ] || fail "HEAD is not origin/master: push or pull first"
rev="$(git rev-parse --short HEAD)"

echo "deploying $rev to $target"
on_host 'systemctl is-active --quiet inovus-blogs-deploy' </dev/null && fail "a deploy is still running on the host"

# Built here, so the host gets only the binary, never a Go toolchain.
command -v go >/dev/null || fail "Go is needed to build extras"
arch="$(on_host uname -m </dev/null)"
case "$arch" in
  x86_64) goarch=amd64 ;;
  aarch64) goarch=arm64 ;;
  *) fail "unknown host architecture: $arch" ;;
esac
build="$(mktemp -d)"
trap 'rm -rf "$build"' EXIT
# Without VCS stamping, unchanged source gives an identical binary, so the container isn't restarted.
(cd extras && CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" go build -trimpath -buildvcs=false -ldflags='-s -w' -o "$build/extras" .)

git archive --format=tar --prefix=extras/ --add-file="$build/extras" --prefix= HEAD | on_host 'cat > /tmp/inovus-blogs-deploy.tar'
on_host 'cat > /tmp/inovus-blogs-deploy.sh' <<'REMOTE'
set -euo pipefail
exec > /tmp/inovus-blogs-deploy.log 2>&1
trap 'echo $? > /tmp/inovus-blogs-deploy.status' EXIT
rev="$1"; tarball=/tmp/inovus-blogs-deploy.tar
cd /opt/inovus-blogs
log() { printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*"; }
cnf_hash() { grep -v '^[[:space:]]*#' mysql/low-ram.cnf 2>/dev/null | sha256sum; }
[ -f .env ] || { log "no .env here: set up the host first"; exit 1; }
# Without it, push would go off and no one would notice.
if grep -q '^VAPID_PRIVATE_KEY=.' .env && ! grep -qE "^MYSQL_EXTRAS_PASSWORD=[\"']?[A-Za-z0-9]+[\"']?\$" .env; then
  log "nothing changed: .env needs a line MYSQL_EXTRAS_PASSWORD=<letters and digits>, from openssl rand -hex 24"
  exit 1
fi
# Placing the new compose file first would break the nightly backups too.
tar -xOf "$tarball" docker-compose.yml | docker compose -f - config --quiet || { log "nothing changed: .env lacks a required setting"; exit 1; }

log "backing up"
sudo systemctl start inovus-blogs-backup || { log "backup failed, nothing changed"; exit 1; }

log "updating files"
cnf_before="$(cnf_hash)"
tar -tf "$tarball" | grep -v '/$' | sort > .deploy-files.new
# Remove files an earlier deploy shipped that this revision no longer has.
[ -f .deploy-files ] && comm -23 .deploy-files .deploy-files.new | while IFS= read -r f; do rm -f -- "$f"; done
tar -xf "$tarball"
mv .deploy-files.new .deploy-files
rm -f "$tarball"

units=0
for u in systemd/*.service systemd/*.timer; do
  cmp -s "$u" "/etc/systemd/system/${u##*/}" || { sudo install -m 644 "$u" /etc/systemd/system/; units=1; }
done
[ "$units" = 0 ] || { sudo systemctl daemon-reload; log "systemd units updated"; }

log "pulling and building images"
docker compose config --quiet
docker compose --progress quiet pull mysql cloudflared
docker compose --progress quiet --profile tools pull rclone
# A replaced Ghost image stays as :previous, for a rollback. It is tagged before the build,
# because the image store drops an image as soon as it loses its last tag.
image_id() { docker image inspect -f '{{.Id}}' "inovus-blogs/ghost:$1" 2>/dev/null; }
[ -z "$(image_id local)" ] || docker image tag inovus-blogs/ghost:local inovus-blogs/ghost:before-deploy
docker compose --progress quiet build ghost extras
if [ -n "$(image_id before-deploy)" ]; then
  [ "$(image_id before-deploy)" = "$(image_id local)" ] || docker image tag inovus-blogs/ghost:before-deploy inovus-blogs/ghost:previous
  docker image rm inovus-blogs/ghost:before-deploy >/dev/null
fi

log "starting containers"
# Compose doesn't notice a changed bind-mounted file, so a MySQL config change needs a recreate.
[ "$(cnf_hash)" = "$cnf_before" ] || docker compose --progress quiet up -d --no-deps --force-recreate mysql
docker compose --progress quiet up -d --wait --wait-timeout 300 mysql
./scripts/extras-db.sh
docker compose --progress quiet up -d --wait --wait-timeout 300
docker image prune -f >/dev/null
echo "$rev" > .deploy-rev
docker compose ps --format '{{.Service}}: {{.Status}}'
# The Actions log is public, so the number of subscribers stays out of it.
docker compose logs --no-log-prefix --tail 5 extras | sed 's/, subscriptions: .*//'
REMOTE
# The host half runs as its own systemd unit, so a dropped SSH connection can't stop it halfway.
# A GitHub Actions deploy reaches SSH through the tunnel, which restarts when cloudflared updates.
on_host "rm -f /tmp/inovus-blogs-deploy.status && sudo systemd-run --quiet --collect --unit=inovus-blogs-deploy \
  --uid=\"\$(id -un)\" --gid=\"\$(id -gn)\" bash /tmp/inovus-blogs-deploy.sh $rev" </dev/null
result=
for _ in $(seq 180); do
  sleep 5
  result="$(on_host 'cat /tmp/inovus-blogs-deploy.status 2>/dev/null || systemctl is-active inovus-blogs-deploy' </dev/null 2>/dev/null || true)"
  case "$result" in activ* | '') ;; *) break ;; esac
done
on_host 'cat /tmp/inovus-blogs-deploy.log' </dev/null || true
[ "$result" = 0 ] || fail "the host side failed (${result:-no answer after 15 minutes})"

echo "checking $site"
code="$(curl -sS -o /dev/null -w '%{http_code}' "$site/")"
[ "$code" = 200 ] || fail "$site answered $code"
img="$(curl -sS "$site/" | grep -o 'https://blog-assets\.inovuslabs\.org/[^"? ]*' | head -n1 || true)"
[ -z "$img" ] || [ "$(curl -sS -o /dev/null -w '%{http_code}' -I "$img")" = 200 ] || fail "image does not load: $img"
version="$(curl -sS "$site/ghost/api/admin/site/" | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')"
echo "ok: $rev is live, Ghost ${version:-unknown}"
