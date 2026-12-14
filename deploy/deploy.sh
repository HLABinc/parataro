#!/bin/sh
# 切り替え。ask bot の releases/<sha>/deploy.sh と同じ流儀。
#   1. 事前確認(動いている会話・Meet・定期実行が無い、イメージがある、ディスクがある)
#   2. 旧 gateway を止める
#   3. WAL ごと tar で控える
#   4. compose up -d --no-build
#   5. healthy を待つ。失敗したら終了時に停止する(Mac は旧ホスト gateway を起動し直す)
#
#   deploy/deploy.sh --dry-run   何をするかだけ出す
set -eu
. "$(dirname "$0")/lib.sh"

DRY=0
for arg in "$@"; do
    case "$arg" in
        --dry-run|-n) DRY=1 ;;
        -h|--help) sed -n '2,12p' "$0"; exit 0 ;;
        *) die "unknown option: $arg" ;;
    esac
done

DATA=$(data_dir)
HOME_DIR=$DATA/home
BACKUPS=$DATA/backups
TS=$(date -u +%Y%m%dT%H%M%SZ)
HEALTH_TIMEOUT=${HEALTH_TIMEOUT:-240}
stopped_old=0

say() { echo "deploy: $*"; }

rollback() {
    [ "$DRY" = 1 ] && return 0
    say "失敗したので戻します"
    compose stop >/dev/null 2>&1 || true
    if [ "$PLATFORM" = mac ] && [ -x "$DEPLOY_ROOT/deploy/rollback-mac.sh" ]; then
        "$DEPLOY_ROOT/deploy/rollback-mac.sh" || say "rollback も失敗しました。手で bin/parataro start を流してください"
    else
        say "NAS 側を停止しました。docs/deploy.md のロールバック手順を参照してください"
    fi
}

on_exit() {
    rc=$?
    if [ "$rc" -ne 0 ] && [ "$stopped_old" = 1 ]; then
        rollback
    fi
    exit "$rc"
}
trap on_exit EXIT

# NAS の dry-run は、データも Docker daemon も触らずコマンドの形だけを確認する。
up() {
    runner=$1
    if [ "$PLATFORM" = nas ]; then
        with_compose "$runner" up -d --no-build --pull never
    else
        with_compose "$runner" up -d --no-build
    fi
}
health_format='{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}'
if [ "$PLATFORM" = nas ] && [ "$DRY" = 1 ]; then
    show_docker() {
        printf '  %s' "$DOCKER"
        for arg in "$@"; do
            case "$arg" in
                ''|*[!a-zA-Z0-9_./:=@-]*) printf " '%s'" "$(printf '%s' "$arg" | sed "s/'/'\\\\''/g")" ;;
                *) printf ' %s' "$arg" ;;
            esac
        done
        printf '\n'
    }
    say "dry-run: platform=$PLATFORM data=$DATA tag=$TAG (事前確認は未実行)"
    show_docker info
    show_docker info --format '{{.DockerRootDir}}'
    with_compose show_docker config --images
    images=$(with_compose docker config --images 2>/dev/null || true)  # 表示用。daemon は触らない
    if [ -n "$images" ]; then
        for image in $images; do show_docker image inspect "$image"; done
    else
        show_docker image inspect '<config --images の各イメージ>'
    fi
    with_compose show_docker stop gateway
    say "dry-run: 控え -> $BACKUPS/home-$TS.tgz"
    up show_docker
    with_compose show_docker ps -q gateway
    show_docker inspect --format "$health_format" '<gateway container ID>'
    with_compose show_docker ps
    exit 0
fi

# --- 1. 事前確認 -------------------------------------------------------------
docker_check
if [ "$PLATFORM" = nas ]; then
    nas_env_check
    # home の確認・控えの tar は root で行う(sudo は呼び出し元の環境変数を引き継がないので、管理者シェルごと開く)
    [ "$(id -u)" = 0 ] || die 'NAS では管理者シェル(sudo -i)から実行してください'
    nas_check_space "$DATA"
    images=$(compose config --images) || die 'NAS の compose 設定を確認してください'
    [ -n "$images" ] || die 'NAS の compose 設定からイメージを取得できません'
    while IFS= read -r image; do
        docker_cmd image inspect "$image" >/dev/null 2>&1 || die "$image がありません。先に NAS のイメージを準備してください(docs/deploy.md)"
    done <<EOF
$images
EOF
    [ -s "$HOME_DIR/.env" ] && [ -s "$HOME_DIR/config.yaml" ] || die "$HOME_DIR に .env と config.yaml が必要です(docs/deploy.md)"
else
    for svc in gateway boxd google-token monitor guard; do
        image=$(compose config --images 2>/dev/null | grep -m1 "^parataro-dev/$svc:" || true)
        [ -n "$image" ] || continue
        docker_cmd image inspect "$image" >/dev/null 2>&1 || die "$image がありません。先に deploy/build.sh"
    done
    [ -n "$(read_data_file "$HOME_DIR/.env")" ] || die "$HOME_DIR/.env がありません。先に deploy/migrate-mac.sh"
    [ -f "$HOME_DIR/config.yaml" ] || [ -n "$(read_data_file "$HOME_DIR/config.yaml")" ] || die "$HOME_DIR/config.yaml がありません"
fi

# 動いている会話・Meet・定期実行があれば切り替えない。
assert_idle() {
    for home in "$@"; do
        if [ -f "$home/workspace/meetings/.active.json" ] \
            || [ -n "$(read_data_file "$home/workspace/meetings/.active.json")" ]; then
            die "Meet が進行中です($home/workspace/meetings/.active.json)"
        fi
        state=$(cat "$home/gateway_state.json" 2>/dev/null || read_data_file "$home/gateway_state.json")
        active_work "$state" && rc=0 || rc=$?
        case $rc in
            0) ;;
            2) say "$home/gateway_state.json が読めません(未起動なら問題ありません)" ;;
            *) die "稼働中の会話か定期実行があります($home/gateway_state.json の active_work)" ;;
        esac
    done
}
if [ "$PLATFORM" = nas ]; then assert_idle "$HOME_DIR"; else assert_idle "$PROD/run/home" "$HOME_DIR"; fi

# 控えの tar が入る空きがあるか(旧を止めてから tar で落ちるのを避ける)。home の2倍を要求する。
need_kib=$(in_data_host "du -sk '$HOME_DIR' | cut -f1")
free_kib=$(in_data_host "df -Pk '$DATA' | awk 'NR==2{print \$4}'")
[ "${free_kib:-0}" -ge $(( ${need_kib:-0} * 2 )) ] || die "$DATA の空きが足りません(${free_kib} KiB / 要 $(( ${need_kib:-0} * 2 )) KiB)"

say "platform=$PLATFORM data=$DATA tag=$TAG"

# --- 2. 旧 gateway を止める --------------------------------------------------
old_pid=
if [ "$PLATFORM" = mac ]; then
    if [ -f "$PROD/run/home/gateway.pid" ]; then
        old_pid=$(sed -n 's/.*"pid": *\([0-9]*\).*/\1/p' "$PROD/run/home/gateway.pid" | head -1)
        [ -n "$old_pid" ] || old_pid=$(tr -dc '0-9' < "$PROD/run/home/gateway.pid")
    fi
    if [ -z "$old_pid" ] || ! ps -p "$old_pid" >/dev/null 2>&1; then
        old_pid=$(pgrep -f 'gateway run --accept-hooks' 2>/dev/null | head -1 || true)
    fi
fi

if [ "$DRY" = 1 ]; then
    say "dry-run: 止める旧 gateway pid=${old_pid:-none}"
    say "dry-run: 控え -> $BACKUPS/home-$TS.tgz"
    say "dry-run: compose up -d --no-build(healthy 待ち ${HEALTH_TIMEOUT}s)"
    exit 0
fi

if [ -n "$old_pid" ] && ps -p "$old_pid" >/dev/null 2>&1; then
    say "旧 gateway(pid $old_pid)を止めます"
    kill -TERM "$old_pid" 2>/dev/null || true
    i=0
    while ps -p "$old_pid" >/dev/null 2>&1 && [ "$i" -lt 30 ]; do
        sleep 1
        i=$((i + 1))
    done
    if ps -p "$old_pid" >/dev/null 2>&1; then
        say "30秒で終わらないので KILL します"
        kill -KILL "$old_pid" 2>/dev/null || true
        sleep 2
    fi
    stopped_old=1
fi
if [ "$PLATFORM" = nas ]; then
    compose stop gateway
    stopped_old=1
else
    compose stop gateway >/dev/null 2>&1 || true
fi

# --- 3. 控える(WAL ごと) ----------------------------------------------------
say "控えます -> $BACKUPS/home-$TS.tgz"
in_data_host "install -d -m 0700 -o 10000 -g 10000 '$BACKUPS' && tar -czf '$BACKUPS/home-$TS.tgz' -C '$DATA' home && chown 10000:10000 '$BACKUPS/home-$TS.tgz' && chmod 0600 '$BACKUPS/home-$TS.tgz'"
# 新しい5つだけ残す。
in_data_host "ls -1t '$BACKUPS'/home-*.tgz | tail -n +6 | xargs -r rm -f"

# --- 4. 上げる --------------------------------------------------------------
say "compose up -d --no-build"
up docker_cmd

# --- 5. healthy を待つ -------------------------------------------------------
say "healthy を待ちます(最大 ${HEALTH_TIMEOUT}s)"
i=0
while [ "$i" -lt "$HEALTH_TIMEOUT" ]; do
    state=$(docker_cmd inspect --format "$health_format" \
        "$(compose ps -q gateway)" 2>/dev/null || echo missing)
    [ "$state" = healthy ] && break
    sleep 3
    i=$((i + 3))
done
[ "$state" = healthy ] || die "gateway が healthy になりません(state=$state)。docker compose logs gateway を見てください"

stopped_old=0
trap - EXIT
say "done"
compose ps
