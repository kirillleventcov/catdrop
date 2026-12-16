# catnode: a catdrop relay, hop and invitation broker in one container.
#
# Build from the repository root:
#
#   docker build -f deploy/node/Dockerfile -t catnode .
#
# Only go.mod, go.sum and the packages catnode is built from are copied in,
# so nothing else in the checkout (an .env file, say) reaches any layer.

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/catnode/ cmd/catnode/
COPY internal/broker/ internal/broker/
COPY internal/hop/ internal/hop/
COPY internal/node/ internal/node/
COPY internal/registry/ internal/registry/
# Static, so the runtime image needs no libc; -trimpath keeps the build
# machine's paths out of the binary.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/catnode ./cmd/catnode
# The state directory, owned by the runtime user, so a named volume mounted
# there starts out writable by it.
RUN mkdir -p /out/data && chown 65532:65532 /out/data && chmod 0700 /out/data

# distroless/static: no shell, no package manager, but the CA roots that
# talking to Let's Encrypt needs, and a "nonroot" user (65532).
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/catnode /catnode
COPY --from=build --chown=65532:65532 /out/data /data

# Non-root. Ports 443 and 80 are below 1024, which an unprivileged process
# may bind here only because Docker sets net.ipv4.ip_unprivileged_port_start
# to 0 inside a container's own network namespace (docker-compose.yml sets it
# explicitly). That does not hold with --network=host, where the host's
# setting applies: there, run as root (--user=0) or give catnode other ports.
USER 65532:65532

# 443/tcp: the relay (DERP and its WebSockets), the broker and the web app.
# 80/tcp: ACME HTTP challenges, the captive-portal check, redirects.
# 3478/udp: STUN. 8443/tcp: the hop.
EXPOSE 443/tcp 80/tcp 3478/udp 8443/tcp
VOLUME ["/data"]
ENTRYPOINT ["/catnode", "--data-dir=/data"]
