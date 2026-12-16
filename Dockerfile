# ormo-agent container image: a static binary on distroless, running as non-root.
#
# Two ways to run it. The compose file (Ormo → Add machine → Docker) gives it no view of
# host files: network counters and disk sizes come from small files that sidecars keep
# fresh, and Docker stats from a socket proxy. The single container (the Unraid template
# in templates/) runs on the host network with the Docker socket and the disks to report
# mounted read-only. CPU, memory, load, uptime and disk I/O come from the kernel's
# host-wide counters in its own /proc either way. See README "Docker".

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

# ping, for ping checks: Debian's iputils-ping and the libraries it needs beyond glibc
# (distroless has no package manager). It runs unprivileged over ICMP datagram
# sockets, which Docker allows by default (net.ipv4.ping_group_range); where the host
# doesn't, ping checks report "unavailable" rather than down.
FROM debian:12-slim AS ping
RUN apt-get update \
 && apt-get install -y --no-install-recommends iputils-ping \
 && mkdir -p /out/usr/bin \
 && cp /usr/bin/ping /out/usr/bin/ping \
 && for lib in $(ldd /usr/bin/ping | awk '/=>/ { print $3 }'); do \
      case "$(basename "$lib")" in libc.so.*|libm.so.*|ld-linux*) continue ;; esac; \
      dir="/out$(dirname "$(readlink -f "$lib")")"; \
      mkdir -p "$dir" && cp -L "$lib" "$dir/$(basename "$lib")"; \
    done \
 && rm -rf /var/lib/apt/lists/*

# base rather than static: ping needs glibc.
FROM gcr.io/distroless/base-debian12:nonroot
COPY --from=ping /out/ /
COPY --from=build /out/ormo-agent /usr/local/bin/ormo-agent
# Token and device ID live here; mount a volume so they survive upgrades.
COPY --from=build --chown=65532:65532 /out/data /data

# Where os-release is mounted, and where to look for disks: a host path mounted at
# /disks<host path> is reported as <host path>. No process list: the container only
# sees its own processes, so it would only ever report itself. Network counters come
# from the container's own network: on the host network they are the host's; the
# compose file instead points ORMO_NET_DEV_PATH at a sidecar's copy.
ENV ORMO_STATE_DIR=/data \
    HOST_ETC=/host/etc \
    ORMO_DISKS_DIR=/disks \
    ORMO_TOP_PROCS=0

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/ormo-agent"]
