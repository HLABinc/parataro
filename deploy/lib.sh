# shellcheck shell=sh
# deploy/* が共有する小さな関数(deploy スクリプトから . で読む)。POSIX sh だけ。
# 前提: Mac は Colima の VM が $PARATARO_DATA を持ち、NAS はホストがそのまま持つ。
set -eu

DEPLOY_ROOT=${DEPLOY_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}
PLATFORM=${PARATARO_PLATFORM:-mac}
PROD=${PARATARO_PROD:-/Users/itteam/Projects/parataro}
TAG=${PARATARO_TAG:-dev}
if [ -f "$DEPLOY_ROOT/.env" ]; then ENV_FILE=$DEPLOY_ROOT/.env; else ENV_FILE=/dev/null; fi
DOCKER=docker
if [ "$PLATFORM" = nas ]; then
    DOCKER='sudo -n /usr/local/bin/docker'
    ENV_FILE=${PARATARO_ENV_FILE:-$DEPLOY_ROOT/.env}
    case "$ENV_FILE" in /*) ;; *) ENV_FILE=$PWD/$ENV_FILE ;; esac
fi

die() { echo "error: $*" >&2; exit 1; }

envval() { sed -n "s/^$1=//p" "$ENV_FILE" | tail -1 | tr -d '"'; }
if [ "$PLATFORM" = nas ]; then
    TAG=dev
    if [ -r "$ENV_FILE" ]; then TAG=$(envval PARATARO_TAG); TAG=${TAG:-dev}; fi
fi

data_dir() {
    if [ "$PLATFORM" = nas ]; then
        v=
        if [ -r "$ENV_FILE" ]; then v=$(envval PARATARO_DATA); fi  # compose と同じファイルを正とする
    else
        v=${PARATARO_DATA:-$(envval PARATARO_DATA)}
    fi
    if [ -z "$v" ]; then
        case "$PLATFORM" in
            nas) v=/volume1/docker/parataro ;;
            *) v=/var/lib/parataro ;;
        esac
    fi
    echo "$v"
}

docker_cmd() { $DOCKER "$@"; }

docker_check() {
    if ! docker_cmd info >/dev/null 2>&1; then
        [ "$PLATFORM" = nas ] && die "$DOCKER に届きません"
        die "docker に届きません(Colima は起きていますか)"
    fi
}

with_compose() {  # $1: docker コマンドを実行する(または dry-run で表示する)関数
    case "$PLATFORM" in
        mac|nas) ;;
        *) die "PARATARO_PLATFORM は mac か nas" ;;
    esac
    runner=$1
    shift
    ( cd "$DEPLOY_ROOT" && "$runner" compose --project-directory "$DEPLOY_ROOT" \
        --env-file "$ENV_FILE" -f "$DEPLOY_ROOT/compose.yaml" -f "$DEPLOY_ROOT/compose.$PLATFORM.yaml" "$@" )
}
compose() { with_compose docker_cmd "$@"; }

nas_env_check() {
    [ -r "$ENV_FILE" ] || die "$ENV_FILE が読めません"
    case $(envval PARATARO_DATA) in
        /|*[!a-zA-Z0-9_./-]*) die "$ENV_FILE の PARATARO_DATA を確認してください" ;;
        /*) ;;
        *) die "$ENV_FILE に PARATARO_DATA の絶対パスが必要です" ;;
    esac
}

free_kib_at() {  # データディレクトリ作成前なら、直近の既存の親のファイルシステムを見る
    path=$1
    while [ ! -e "$path" ]; do path=$(dirname "$path"); done
    free=$(df -Pk "$path" | awk 'NR==2{print $4}')
    case "$free" in ''|*[!0-9]*) die "$path の空きを取得できません" ;; esac
    printf '%s\n' "$free"
}

nas_check_space() {
    docker_root=$(docker_cmd info --format '{{.DockerRootDir}}') || die 'DockerRootDir を取得できません'
    case "$docker_root" in /*) ;; *) die 'DockerRootDir を取得できません' ;; esac
    for dir in "$docker_root" "$1"; do
        free=$(free_kib_at "$dir")
        [ "$free" -ge 8388608 ] || die "$dir の空きが $((free / 1024)) MiB しかありません(8 GiB 必要)"
    done
}

in_data_host() {  # $PARATARO_DATA を持つ機械の上で1コマンド実行する(Colima VM か、ホストそのもの)
    if [ "$PLATFORM" = nas ]; then
        sudo sh -c "$1"
    else
        colima ssh -- sudo sh -c "$1"
    fi
}

in_data_host_stream() {  # 標準入力の tar を $1 へ展開する
    if [ "$PLATFORM" = nas ]; then
        sudo tar -xf - -C "$1"
    else
        colima ssh -- sudo tar -xf - -C "$1"
    fi
}

run_data_script() {  # スクリプトを標準入力で渡して実行する。残りの引数は $1.. として渡る
    script=$1
    shift
    if [ "$PLATFORM" = nas ]; then
        sudo sh -s -- "$@" < "$script"
    else
        colima ssh -- sudo sh -s -- "$@" < "$script"
    fi
}

read_data_file() {  # $PARATARO_DATA 配下のファイルを読む
    in_data_host "cat '$1'" 2>/dev/null || true
}

active_work() {  # gateway_state.json を読み、稼働中の会話/定期実行があるかを 0/1 で返す
    state=$1
    [ -n "$state" ] || return 2
    if command -v jq >/dev/null 2>&1; then
        printf '%s' "$state" | jq -e '.active_work == null and ((.active_agents // 0) == 0)' >/dev/null 2>&1
        return $?
    fi
    # shortcut: jq が無い環境向けの目視用フォールバック。last は "active_work": null の形を前提にする
    case "$state" in
        *'"active_work": null'*|*'"active_work":null'*)
            case "$state" in
                *'"active_agents": 0'*|*'"active_agents":0'*) return 0 ;;
            esac ;;
    esac
    return 1
}
