# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie AS agent
WORKDIR /src
ENV GOFLAGS=-mod=mod GOTOOLCHAIN=local
COPY go.mod go.sum ./
COPY internal ./internal
COPY cmd/box-agent ./cmd/box-agent
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o /box-agent ./cmd/box-agent

# Mirror docker/sandbox/Dockerfile; run the distro and wheel setup on ARM64.
FROM --platform=linux/arm64 python:3.12-slim AS rootfs
RUN apt-get update && apt-get install -y --no-install-recommends \
    curl ca-certificates git jq bash tini procps mount tzdata \
 && rm -rf /var/lib/apt/lists/*
RUN curl -fsSL -o /tmp/gws.tgz https://github.com/googleworkspace/cli/releases/download/v0.22.5/google-workspace-cli-aarch64-unknown-linux-gnu.tar.gz \
 && echo '94490295d9580e1e88574e715a0a162991747d12d62f8c7b8dcc8268b6c1cea0  /tmp/gws.tgz' | sha256sum -c - \
 && mkdir -p /opt/gws && tar -xzf /tmp/gws.tgz -C /opt/gws ./gws && rm /tmp/gws.tgz
RUN curl -fsSL -o /usr/local/bin/walica https://raw.githubusercontent.com/yujimtb/walica-cli/1954d4e35b185dbe4e202eca301dfe8971c4cdcb/walica.py \
 && echo 'a79abb8ea1c23bd0e4ae5db0d4a518ba7eda51af75b40f407ad98a8b5ccd485a  /usr/local/bin/walica' | sha256sum -c - \
 && chmod 755 /usr/local/bin/walica
RUN pip install --no-cache-dir pandas matplotlib openpyxl
ENV PARATARO_TOKEN_URL=http://google-token:8080/token
COPY --chmod=0755 docker/sandbox/gws docker/sandbox/google-token /usr/local/bin/
COPY --from=agent /box-agent /usr/local/bin/

FROM --platform=$BUILDPLATFORM debian:trixie-slim AS disk
RUN apt-get update && apt-get install -y --no-install-recommends e2fsprogs \
 && rm -rf /var/lib/apt/lists/*
COPY --from=rootfs / /rootfs/
RUN mkdir -p /rootfs/dev /rootfs/proc /rootfs/sys /rootfs/run \
 && size_kib=$(du -sk /rootfs | cut -f1) \
 && mke2fs -q -t ext4 -L kwroot -m 0 -d /rootfs /parataro-sandbox_1.ext4 "$((size_kib + 512 * 1024))K"

FROM scratch
COPY --from=disk /parataro-sandbox_1.ext4 /
COPY --chmod=0755 docker/sandbox-rootfs/init /parataro-box-init
