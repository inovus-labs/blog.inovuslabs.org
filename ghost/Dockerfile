# syntax=docker/dockerfile:1
# A newer Ghost migrates the database on first boot, with no way back: deploy.sh backs up first.
FROM ghost:6.85.0-alpine

ARG GHOS3_VERSION=3.1.0

# Installed outside the content volume and copied in on every start;
# a copy baked into content/ would be shadowed by the volume and never update.
RUN set -eux; \
    dir=/opt/ghost-adapters/storage/ghos3; \
    mkdir -p "$dir"; cd "$dir"; \
    npm pack "ghos3@${GHOS3_VERSION}" --silent; \
    tar -xzf "ghos3-${GHOS3_VERSION}.tgz" --strip-components=1; \
    rm "ghos3-${GHOS3_VERSION}.tgz"; \
    npm install --omit=dev --ignore-scripts --no-audit --no-fund --no-package-lock; \
    npm cache clean --force

# The adapter compose selects as "s3"; it loads ghos3 from ../ghos3.
COPY s3-adapter.js /opt/ghost-adapters/storage/s3/index.js
RUN node -e "require('/opt/ghost-adapters/storage/s3')"

RUN cat > /usr/local/bin/inovus-entrypoint.sh <<'EOF'
#!/bin/sh
set -e
target="$GHOST_CONTENT/adapters/storage"
mkdir -p "$(dirname "$target")"
rm -rf "$target"
cp -a /opt/ghost-adapters/storage "$target"
exec docker-entrypoint.sh "$@"
EOF
RUN chmod +x /usr/local/bin/inovus-entrypoint.sh

ENTRYPOINT ["inovus-entrypoint.sh"]
# Overriding ENTRYPOINT clears the base CMD.
CMD ["node", "current/index.js"]
