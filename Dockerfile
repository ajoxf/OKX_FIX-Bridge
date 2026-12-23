# Nexus FIX Bridge image: the bridge plus the test tools (okx-fake, hub-sim),
# static binaries on a distroless base, running as a non-root user.
#
#   docker build -t nexus-fix-bridge:$(git rev-parse --short HEAD) .
#
# Base images are pinned by tag; pin them by digest in your registry for
# production builds.

FROM golang:1.24-bookworm AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
COPY third_party/ third_party/
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/bin/ ./cmd/nexus-fix-bridge ./cmd/okx-fake ./cmd/hub-sim ./cmd/live-check \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/bin/ /usr/local/bin/
# The data directory must belong to the non-root user (uid 65532).
COPY --from=build --chown=65532:65532 /out/data /var/lib/nexus
COPY spec/ /opt/nexus/spec/
WORKDIR /opt/nexus
# FIX message store and logs (mount a volume here).
VOLUME ["/var/lib/nexus"]
USER nonroot:nonroot
EXPOSE 8080 10528 10529 10530 10538 10539
HEALTHCHECK --interval=10s --timeout=4s --retries=3 CMD ["/usr/local/bin/nexus-fix-bridge", "-check", "http://127.0.0.1:8080/healthz"]
ENTRYPOINT ["/usr/local/bin/nexus-fix-bridge"]
CMD ["-config", "/etc/nexus/bridge.json"]
