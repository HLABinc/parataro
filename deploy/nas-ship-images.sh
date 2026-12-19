#!/bin/bash
# NAS 用の2イメージを用意する。コンテナは起動しない。
#   deploy/nas-ship-images.sh
# sandbox-rootfs は Mac で組んで docker save | docker load で搬入する(NAS には arm64 binfmt が無い)。
# OpenCodex は Mac で clone したローカル文脈を NAS に置き、NAS の BuildKit で組む
# (--platform linux/amd64 の bun は Mac の QEMU 上で SIGSEGV する)。
set -euo pipefail
[ "$(uname -s)" = Darwin ] || { echo 'Mac で実行してください' >&2; exit 1; }
cd "$(dirname "$0")/.."

version=2.100.22
image=parataro-dev/opencodex:$version
stage=/volume1/docker/parataro-stage/opencodex-v$version
# NAS には buildx が無く、BuildKit は buildx からしか使えない(docker CLI の env は sudo を通らない)。
# なので buildx を自分の config ディレクトリに置き、docker の --config で読ませる。
buildx_version=v0.12.1
buildx_sha256=716321df8ca9c82ffe96f37e9f4aa1199d4969795836dbd57ef72d12e3ac5085
cfg=/volume1/docker/parataro-stage/docker-config

grep -q "^    image: $image\$" compose.nas.yaml \
    || { echo "compose.nas.yaml の OpenCodex イメージ($image)と一致しません" >&2; exit 1; }

nas_docker() { ssh -o BatchMode=yes nas sudo -n /usr/local/bin/docker "$@"; }
nas_docker info >/dev/null

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# --- sandbox-rootfs ---------------------------------------------------------
# 中身は arm64 ゲスト用の ext4。コンテナだけ amd64 として Mac で組む。
# Mac のローカルタグ sandbox-rootfs:1 は amd64 版になる(Mac 用に戻すときは deploy/build.sh)。
BUILDX_PLATFORM=linux/amd64 docker/sandbox-rootfs/build.sh
arch=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' parataro-dev/sandbox-rootfs:1)
[ "$arch" = linux/amd64 ] || { echo "sandbox-rootfs:1 が $arch です(linux/amd64 で組めていません)" >&2; exit 1; }
docker save parataro-dev/sandbox-rootfs:1 | nas_docker load

# --- OpenCodex --------------------------------------------------------------
# 上流の Dockerfile は互換性 manifest を .git/index と .git/HEAD から作る。git archive では
# 落ちるので、clone した作業ツリーをそのまま文脈にする。NAS 側は数分かかる。
curl -fsSL -o "$work/buildx" \
    "https://github.com/docker/buildx/releases/download/$buildx_version/buildx-$buildx_version.linux-amd64"
printf '%s  %s\n' "$buildx_sha256" "$work/buildx" | shasum -a 256 -c - >/dev/null \
    || { echo "buildx の checksum が違います" >&2; exit 1; }
cat "$work/buildx" | ssh -o BatchMode=yes nas \
    "umask 077 && mkdir -p '$cfg/cli-plugins' && cat > '$cfg/cli-plugins/docker-buildx' && chmod 0755 '$cfg/cli-plugins/docker-buildx'"

git clone --depth 1 --branch "v$version" https://github.com/lidge-jun/opencodex.git "$work/opencodex"
COPYFILE_DISABLE=1 tar --no-xattrs -C "$work/opencodex" -cf - . \
    | ssh -o BatchMode=yes nas "umask 077 && rm -rf '$stage' && mkdir -p '$stage' && tar -xf - -C '$stage'"

nas_docker --config "$cfg" buildx build --tag "$image" "$stage"
