#!/bin/sh
# Mac の初回移行。production の run/home から、必要なものだけを Colima VM の
# $PARATARO_DATA(既定 /var/lib/parataro)へ写す。元は残す(rollback-mac.sh がそのまま使う)。
#
#   deploy/migrate-mac.sh --dry-run   何をどこへ写すかだけ出す
#   deploy/migrate-mac.sh             実行(gateway が動いていたら拒否)
#   deploy/migrate-mac.sh --force     写し先を空にしてやり直す
#
# 写すもの: state.db*(WAL ごと), sessions, plugin-data, cron, workspace(Meet の認証),
#           cache/documents, pending_messages, runtime, kanban.db*, channel_directory.json,
#           install_id, log_hash_salt, .env, config.yaml(リポジトリの実ファイル)
# 写さないもの: installs/, cache/uv, *.lock, pid/sock
set -eu
. "$(dirname "$0")/lib.sh"

SRC=${PARATARO_SRC_HOME:-$PROD/run/home}
SA_KEY=${PARATARO_SA_KEY:-$SRC/secrets/google-sa.json}
DRY=0
FORCE=0
for arg in "$@"; do
    case "$arg" in
        --dry-run|-n) DRY=1 ;;
        --force) FORCE=1 ;;
        -h|--help) sed -n '2,14p' "$0"; exit 0 ;;
        *) die "unknown option: $arg" ;;
    esac
done
[ "$PLATFORM" = mac ] || die "Mac 専用です。NAS は $PARATARO_DATA を用意して deploy/deploy.sh だけ"

DATA=$(data_dir)
HOME_DIR=$DATA/home
SECRETS=$DATA/secrets

[ -d "$SRC" ] || die "$SRC がありません"
[ -f "$PROD/hermes/home/config.yaml" ] || die "$PROD/hermes/home/config.yaml がありません"
[ -f "$SA_KEY" ] || die "$SA_KEY(サービスアカウント鍵)がありません"

# 写す対象。無いものは飛ばす(古い home でも動く)。
items=".env install_id log_hash_salt channel_directory.json sessions plugin-data cron workspace pending_messages runtime"
for pattern in 'state.db*' 'kanban.db*'; do
    for f in "$SRC"/$pattern; do
        case "$f" in *.lock) continue ;; esac  # 錠前は写さない
        if [ -e "$f" ]; then items="$items $(basename "$f")"; fi
    done
done
if [ -d "$SRC/cache/documents" ]; then items="$items cache/documents"; fi

present=
for item in $items; do
    if [ -e "$SRC/$item" ]; then present="$present $item"; fi
done
size=$(cd "$SRC" && du -sk $present 2>/dev/null | awk '{s+=$1} END{print s+0}')

echo "from : $SRC"
echo "to   : $HOME_DIR (uid 10000:10000, 0700/0600)"
echo "sa   : $SECRETS/google-sa.json (uid 65532:65532, 0600)"
echo "copy :$present"
echo "size : $((size / 1024)) MiB"

# 走っている gateway があれば写さない(コピー中に state.db と WAL がずれる)。
busy=
for pid in $(pgrep -f 'gateway run --accept-hooks' 2>/dev/null || true) 17987; do
    if ps -p "$pid" >/dev/null 2>&1; then
        case " $busy " in *" $pid "*) ;; *) busy="$busy $pid" ;; esac
    fi
done
if [ -n "$busy" ]; then
    echo "動いている gateway:$busy" >&2
    [ "$DRY" = 1 ] || die "先に止めてください(rollback 用にそのまま bin/parataro start で戻せます)"
fi

if [ "$DRY" = 1 ]; then
    echo
    echo "dry-run: 何も写していません。実行すると:"
    echo "  1. $HOME_DIR と $SECRETS を作る(既に中身があれば --force が要る)"
    echo "  2. tar で上のファイルを VM へ流す"
    echo "  3. chown 10000:10000 / ディレクトリ 0700 / ファイル 0600"
    echo "  4. $HOME_DIR/.env の PARATARO_MODEL_BASE_URL と LAKE_MCP_URL をコンテナ用に直す"
    echo "  5. $HOME_DIR/config.yaml の docker_extra_args を --network parataro-box に直す"
    echo "  6. 鍵を $SECRETS へ 65532:65532 0600 で置く"
    exit 0
fi

docker info >/dev/null 2>&1 || die "docker に届きません(Colima は起きていますか)"

if [ "$FORCE" = 1 ]; then
    in_data_host "rm -rf '$HOME_DIR'"
elif [ -n "$(read_data_file "$HOME_DIR/.env")" ]; then
    die "$HOME_DIR は既に埋まっています。やり直すなら --force"
fi
in_data_host "install -d -m 0700 -o 10000 -g 10000 '$HOME_DIR' && install -d -m 0755 -o root -g root '$SECRETS'"
in_data_host "mkdir -p '$HOME_DIR/cache'"

echo "copying..."
( cd "$SRC" && COPYFILE_DISABLE=1 tar --no-mac-metadata -cf - $present ) | in_data_host_stream "$HOME_DIR"
( cd "$PROD/hermes/home" && COPYFILE_DISABLE=1 tar --no-mac-metadata -cf - config.yaml ) | in_data_host_stream "$HOME_DIR"
( cd "$(dirname "$SA_KEY")" && COPYFILE_DISABLE=1 tar --no-mac-metadata -cf - "$(basename "$SA_KEY")" ) | in_data_host_stream "$SECRETS"

echo "finishing (owner, modes, container paths)..."
finish=$(mktemp)
cat > "$finish" <<'SCRIPT'
set -eu
home=$1
secrets=$2
set_kv() {  # $1 file, $2 key, $3 value
    f=$1
    { grep -v "^$2=" "$f" || true; } > "$f.tmp"
    printf '%s=%s\n' "$2" "$3" >> "$f.tmp"
    mv "$f.tmp" "$f"
}
chown -R 10000:10000 "$home"
find "$home" -type d -exec chmod 0700 {} +
find "$home" -type f -exec chmod 0600 {} +

set_kv "$home/.env" PARATARO_MODEL_BASE_URL http://127.0.0.1:20100/v1
set_kv "$home/.env" LAKE_MCP_URL http://host.docker.internal:18130/mcp

old='docker_extra_args: ["--network", "parataro-net"]'
new='docker_extra_args: ["--network", "parataro-box"]'
if grep -qF "$old" "$home/config.yaml"; then
    sed -i "s|--network\", \"parataro-net\"|--network\", \"parataro-box\"|" "$home/config.yaml"
fi
grep -qF "$new" "$home/config.yaml" || echo "migrate: config.yaml が parataro-box になっていません" >&2

chown root:root "$secrets"
chmod 0755 "$secrets"
chown 65532:65532 "$secrets/google-sa.json"
chmod 0600 "$secrets/google-sa.json"
chown -R 10000:10000 "$home"
chmod 0700 "$home"
# set_kv の mv と sed -i が作り直した2つを秘密の権限へ戻す
chmod 0600 "$home/.env" "$home/config.yaml"
SCRIPT
run_data_script "$finish" "$HOME_DIR" "$SECRETS"
rm -f "$finish"

echo
echo "done. $HOME_DIR($(in_data_host "du -sh '$HOME_DIR' | cut -f1"))"
echo "次: deploy/build.sh を流してから deploy/deploy.sh"
