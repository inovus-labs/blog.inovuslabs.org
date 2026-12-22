# deploy.sh compiles the binary and ships it next to this file, so the host never needs Go.
FROM scratch
COPY extras /extras
USER 65534:65534
ENTRYPOINT ["/extras"]
