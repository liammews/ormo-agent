# ormo-agent container image: a static binary on distroless, running as non-root.
#
# It sees no host files: CPU, memory, load, uptime and disk I/O come from the kernel's
# host-wide counters in its own /proc, network counters and disk sizes from small files
# that sidecars keep fresh, and os-release from a single read-only file. See README
# "Docker" and deploy/compose.yaml, or Ormo → Add machine → Docker.

FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/ormo-agent . \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ormo-agent /usr/local/bin/ormo-agent
# Token and device ID live here; mount a volume so they survive upgrades.
COPY --from=build --chown=65532:65532 /out/data /data

# Where the compose file puts os-release and the network counters. No process list:
# the container only sees its own processes, so it would only ever report itself.
ENV ORMO_STATE_DIR=/data \
    HOST_ETC=/host/etc \
    ORMO_NET_DEV_PATH=/host/net/dev \
    ORMO_TOP_PROCS=0

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/ormo-agent"]
