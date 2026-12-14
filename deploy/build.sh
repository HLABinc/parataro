#!/bin/sh
# parataro のイメージを全部組む。deploy.sh は組まない(--no-build)ので、これは切り替え前に一度だけ。
#   deploy/build.sh [docker compose build に渡す引数...]
# NAS の sandbox-rootfs と OpenCodex は先に Mac から搬入する(deploy/nas-ship-images.sh)。
set -eu
. "$(dirname "$0")/lib.sh"

DATA=$(data_dir)
docker_check

if [ "$PLATFORM" = nas ]; then
    nas_env_check
    nas_check_space "$DATA"
    rootfs=parataro-dev/sandbox-rootfs:1
    arch=$(docker_cmd image inspect --format '{{.Os}}/{{.Architecture}}' "$rootfs" 2>/dev/null || true)
    [ "$arch" = linux/amd64 ] || die "$rootfs (linux/amd64) がありません。Mac で deploy/nas-ship-images.sh を実行してください"
    opencodex=$(compose config --images opencodex) || die 'OpenCodex のイメージを compose 設定から取得できません'
    docker_cmd image inspect "$opencodex" >/dev/null 2>&1 || die "$opencodex がありません。Mac で deploy/nas-ship-images.sh を実行してください"
    echo "compose build (sandbox-rootfs / OpenCodex は搬入済み)"
    compose build "$@"
else
    # Colima VM のディスクの床。焼き直しで埋まると中途半端なイメージが残る。
    free_kib=$(in_data_host "df -Pk /var/lib | awk 'NR==2{print \$4}'")
    [ "${free_kib:-0}" -ge 8388608 ] || die "空きが $((free_kib / 1024)) MiB しかありません(8 GiB 必要)"

    echo "0/2 host tools (out/bin: bin/parataro と rollback-mac.sh が使う)"
    "$DEPLOY_ROOT/deploy/build-tools.sh"

    echo "1/2 sandbox-rootfs(linux/arm64)"
    BUILDX_PLATFORM=linux/arm64 "$DEPLOY_ROOT/docker/sandbox-rootfs/build.sh"

    echo "2/2 compose build"
    BUILDKIT_CONTEXT_KEEP_GIT_DIR=1 compose build "$@"
fi

echo "built:"
compose config --images | sed 's/^/  /'
echo "data: $DATA (platform $PLATFORM, tag $TAG)"
