#!/bin/sh
# 直前のデプロイを戻す(Mac)。deploy.sh が :prev に控えたイメージで compose を上げ直す。
#
#   deploy/rollback-mac.sh                    イメージだけ戻す(会話データは今のまま)
#   deploy/rollback-mac.sh home-<UTC>.tgz     $PARATARO_DATA/backups の控えから home も戻す。
#                                             今の home は home.failed-<UTC> に残す
#
# Hermes の版を戻すときは home も戻す(新しい版が state.db を変換していることがある)。
set -eu
. "$(dirname "$0")/lib.sh"

[ "$PLATFORM" = mac ] || die "Mac 専用です(NAS は docs/deploy.md のロールバック手順)"

BACKUP=${1:-}
DATA=$(data_dir)
TS=$(date -u +%Y%m%dT%H%M%SZ)
FROM=${ROLLBACK_TAG:-prev}  # deploy.sh だけが渡す(同じ版の入れ直しで失敗したときは今のタグ)
docker_check

case "$BACKUP" in
    '') ;;
    *[!a-zA-Z0-9.-]*) die "控えはファイル名だけで指定してください: $BACKUP" ;;
    home-*.tgz) in_data_host "tar -tzf '$DATA/backups/$BACKUP' >/dev/null" || die "$BACKUP が読めません" ;;
    *) die "控えは home-<UTC>.tgz です: $BACKUP" ;;
esac
for svc in $SERVICES; do
    docker_cmd image inspect "parataro-dev/$svc:$FROM" >/dev/null 2>&1 || die "parataro-dev/$svc:$FROM がありません"
done

compose stop
for svc in $SERVICES; do docker_cmd tag "parataro-dev/$svc:$FROM" "parataro-dev/$svc:$TAG"; done

if [ -n "$BACKUP" ]; then
    new=$DATA/.restore-$TS
    in_data_host "install -d -m 0700 '$new' && tar -xzpf '$DATA/backups/$BACKUP' -C '$new' && mv '$DATA/home' '$DATA/home.failed-$TS' && mv '$new/home' '$DATA/home' && rmdir '$new'" \
        || die "home を戻せませんでした。$DATA/home.failed-$TS と $new を確認してください"
    echo "rollback: home を $BACKUP に戻しました(直前の home は $DATA/home.failed-$TS)"
fi

compose up -d --no-build --wait --wait-timeout 240 || die "healthy になりません。docker compose logs gateway を見てください"
echo "rollback: done"
compose ps
