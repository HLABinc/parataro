#!/bin/sh
# parataro のイメージを全部組む。deploy.sh は組まない(--no-build)ので、これは切り替え前に一度だけ。
#   deploy/build.sh [docker compose build に渡す引数...]
# NAS は OpenCodex をソースから組む(Git の index が要るので KEEP_GIT_DIR を付ける)。
set -eu
. "$(dirname "$0")/lib.sh"

DATA=$(data_dir)
case "$PLATFORM" in
    nas) platform=linux/amd64 ;;
    *) platform=linux/arm64 ;;
esac

docker info >/dev/null 2>&1 || die "docker に届きません(Colima は起きていますか)"

# ディスクの床。焼き直しで埋まると中途半端なイメージが残る。
free_kib=$(in_data_host "df -Pk /var/lib | awk 'NR==2{print \$4}'")
[ "${free_kib:-0}" -ge 8388608 ] || die "空きが $((free_kib / 1024)) MiB しかありません(8 GiB 必要)"

echo "0/2 host tools (out/bin: bin/parataro と rollback-mac.sh が使う)"
"$DEPLOY_ROOT/deploy/build-tools.sh"

echo "1/2 sandbox-rootfs($platform)"
BUILDX_PLATFORM=$platform "$DEPLOY_ROOT/docker/sandbox-rootfs/build.sh"

echo "2/2 compose build"
BUILDKIT_CONTEXT_KEEP_GIT_DIR=1 compose build "$@"

echo "built:"
compose config --images | sed 's/^/  /'
echo "data: $DATA (platform $PLATFORM, tag $TAG)"
