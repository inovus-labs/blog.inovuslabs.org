# syntax=docker/dockerfile:1
# A newer Ghost migrates the database on first boot, with no way back: deploy.sh backs up first.
FROM ghost:6.77.0-alpine

ARG GHOS3_VERSION=3.1.0
ARG RUBY_THEME_COMMIT=f2d799a83065c1aa28a69c7fe87ffe286644844f

# Installed outside the content volume and copied in on every start;
# a copy baked into content/ would be shadowed by the volume and never update.
RUN set -eux; \
    dir=/opt/ghost-adapters/storage/s3; \
    mkdir -p "$dir"; cd "$dir"; \
    npm pack "ghos3@${GHOS3_VERSION}" --silent; \
    tar -xzf "ghos3-${GHOS3_VERSION}.tgz" --strip-components=1; \
    rm "ghos3-${GHOS3_VERSION}.tgz"; \
    npm install --omit=dev --ignore-scripts --no-audit --no-fund --no-package-lock; \
    npm cache clean --force; \
    node -e "require('$dir')"

ADD https://github.com/TryGhost/Ruby/archive/${RUBY_THEME_COMMIT}.tar.gz /tmp/ruby.tar.gz
RUN set -eux; \
    mkdir -p "$GHOST_INSTALL/content.orig/themes/ruby"; \
    tar -xzf /tmp/ruby.tar.gz -C "$GHOST_INSTALL/content.orig/themes/ruby" --strip-components=1; \
    rm /tmp/ruby.tar.gz; \
    test -f "$GHOST_INSTALL/content.orig/themes/ruby/package.json"; \
    chown -R node:node "$GHOST_INSTALL/content.orig/themes/ruby"

RUN cat > /usr/local/bin/inovus-entrypoint.sh <<'EOF'
#!/bin/sh
set -e
target="$GHOST_CONTENT/adapters/storage/s3"
mkdir -p "$(dirname "$target")"
rm -rf "$target"
cp -a /opt/ghost-adapters/storage/s3 "$target"
exec docker-entrypoint.sh "$@"
EOF
RUN chmod +x /usr/local/bin/inovus-entrypoint.sh

ENTRYPOINT ["inovus-entrypoint.sh"]
# Overriding ENTRYPOINT clears the base CMD.
CMD ["node", "current/index.js"]
