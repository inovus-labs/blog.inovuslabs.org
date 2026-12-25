# deploy.sh compiles the binary and ships it next to this file, so the host never needs Go.
FROM scratch
COPY extras /extras
# Owned by the service's user, so the volume mounted here starts out writable.
COPY --chown=65534:65534 data /data
USER 65534:65534
ENTRYPOINT ["/extras"]
