#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
exec docker buildx build --load \
    --platform "${BUILDX_PLATFORM:-linux/arm64}" \
    --tag parataro-dev/sandbox-rootfs:1 \
    --file docker/sandbox-rootfs/Dockerfile .
