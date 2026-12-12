# shellcheck shell=sh
# deploy/* が共有する小さな関数(deploy スクリプトから . で読む)。POSIX sh だけ。
# 前提: Mac は Colima の VM が $PARATARO_DATA を持ち、NAS はホストがそのまま持つ。
set -eu

DEPLOY_ROOT=${DEPLOY_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}
PLATFORM=${PARATARO_PLATFORM:-mac}
PROD=${PARATARO_PROD:-/Users/itteam/Projects/parataro}
TAG=${PARATARO_TAG:-dev}
if [ -f "$DEPLOY_ROOT/.env" ]; then ENV_FILE=$DEPLOY_ROOT/.env; else ENV_FILE=/dev/null; fi

die() { echo "error: $*" >&2; exit 1; }

envval() { sed -n "s/^$1=//p" "$ENV_FILE" | tail -1 | tr -d '"'; }

data_dir() {
    v=${PARATARO_DATA:-$(envval PARATARO_DATA)}
    if [ -z "$v" ]; then
        case "$PLATFORM" in
            nas) v=/volume1/docker/parataro ;;
            *) v=/var/lib/parataro ;;
        esac
    fi
    echo "$v"
}

compose() {  # プラットフォームの compose ファイルを重ねて docker compose を呼ぶ
    case "$PLATFORM" in
        mac) set -- -f "$DEPLOY_ROOT/compose.yaml" -f "$DEPLOY_ROOT/compose.mac.yaml" "$@" ;;
        nas) set -- -f "$DEPLOY_ROOT/compose.yaml" -f "$DEPLOY_ROOT/compose.nas.yaml" "$@" ;;
        *) die "PARATARO_PLATFORM は mac か nas" ;;
    esac
    ( cd "$DEPLOY_ROOT" && docker compose --project-directory "$DEPLOY_ROOT" --env-file "$ENV_FILE" "$@" )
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
