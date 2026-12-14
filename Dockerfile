# ormo-agent container image: a static binary on distroless, running as non-root.
#
# It reads the host through read-only mounts (/proc, /sys, os-release) rather than
# privileges. See README "Docker" for the compose file, or Ormo → Add machine → Docker.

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

# Where the compose file mounts the host's /proc, /sys and /etc/os-release.
ENV ORMO_STATE_DIR=/data \
    HOST_PROC=/host/proc \
    HOST_SYS=/host/sys \
    HOST_ETC=/host/etc \
    ORMO_NET_DEV_PATH=/host/proc/1/net/dev

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/ormo-agent"]
