# syntax=docker/dockerfile:1
ARG SANDBOX_ROOTFS_IMAGE=parataro-dev/sandbox-rootfs:1
FROM ${SANDBOX_ROOTFS_IMAGE} AS sandbox-rootfs

FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY internal/boxproto/ ./internal/boxproto/
COPY internal/boxd/ ./internal/boxd/
COPY cmd/boxd/ ./cmd/boxd/
RUN CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=mod go build -trimpath -ldflags='-s -w' -o /out/boxd ./cmd/boxd

FROM debian:trixie-slim
RUN groupadd -g 10000 boxd && useradd -u 10000 -g 10000 -M boxd \
    && install -d -m 0750 -o boxd -g boxd /run/parataro-box \
    && install -d -m 0700 -o boxd -g boxd /var/lib/boxd
COPY --from=build /out/boxd /usr/local/bin/boxd
COPY --from=sandbox-rootfs /parataro-sandbox_1.ext4 /parataro-box-init /opt/box/images/
USER 10000:10000
HEALTHCHECK --interval=10s --timeout=3s CMD ["/usr/local/bin/boxd", "health"]
ENTRYPOINT ["/usr/local/bin/boxd"]
