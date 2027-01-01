# catnode: a catdrop relay, hop and invitation broker, and the browser app,
# in one container.
#
# Build from the repository root:
#
#   docker build -f deploy/node/Dockerfile -t catnode .
#
# Only go.mod, go.sum and the packages each stage is built from are copied
# in, so nothing else in the checkout (an .env file, say) reaches any layer.
#
# The build stages run on the building machine's own architecture and
# cross-compile, so an image for another one needs no emulation.

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS go
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

FROM go AS catnode
COPY cmd/catnode/ cmd/catnode/
COPY internal/broker/ internal/broker/
COPY internal/hop/ internal/hop/
COPY internal/node/ internal/node/
COPY internal/registry/ internal/registry/
ARG TARGETOS TARGETARCH
# Static, so the runtime image needs no libc; -trimpath keeps the build
# machine's paths out of the binary.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/catnode ./cmd/catnode
# The state directory, owned by the runtime user, so a named volume mounted
# there starts out writable by it.
RUN mkdir -p /out/data && chown 65532:65532 /out/data && chmod 0700 /out/data

FROM go AS wasm
COPY cmd/catdropwasmbuild/ cmd/catdropwasmbuild/
COPY internal/transport/ internal/transport/
COPY wasm/ wasm/
RUN go run ./cmd/catdropwasmbuild -out /out

FROM --platform=$BUILDPLATFORM oven/bun:1-alpine AS web
WORKDIR /web
COPY web/package.json web/bun.lock ./
RUN bun install --frozen-lockfile
COPY web/build.ts web/tsconfig.json ./
COPY web/src/ src/
COPY web/public/ public/
# After public/, so that a build left in the checkout is not what is served.
COPY --from=wasm /out/ public/
RUN bun run bundle && rm -f public/.assetsignore public/main.js.map

# distroless/static: no shell, no package manager, but the CA roots that
# talking to Let's Encrypt needs, and a "nonroot" user (65532).
FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source=https://github.com/kirillleventcov/catdrop
COPY --from=catnode /out/catnode /catnode
COPY --from=catnode --chown=65532:65532 /out/data /data
COPY --from=web /web/public /web

# Every flag can be set this way; see README.md.
ENV CATNODE_DATA_DIR=/data CATNODE_WEB_DIR=/web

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
ENTRYPOINT ["/catnode"]
