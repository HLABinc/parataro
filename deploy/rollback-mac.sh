#!/bin/sh
# 切り替えを戻す。新しい compose を止め、Mac のホスト gateway を bin/parataro start で起動し直す。
# ホスト側の run/home は移行で消していないので、そのまま使える。
# ログ: $PROD/run/gateway.log(既定)
set -eu
. "$(dirname "$0")/lib.sh"

[ "$PLATFORM" = mac ] || die "Mac 専用です(NAS は compose を直して deploy/deploy.sh)"

compose stop >/dev/null 2>&1 || true

[ -x "$PROD/bin/parataro" ] || die "$PROD/bin/parataro がありません(PARATARO_PROD を確認)"
LOG=${PARATARO_GATEWAY_LOG:-$PROD/run/gateway.log}
mkdir -p "$(dirname "$LOG")"

cd "$PROD"
nohup bin/parataro start >> "$LOG" 2>&1 &
pid=$!
sleep 5
kill -0 "$pid" 2>/dev/null || die "gateway がすぐ落ちました。$LOG を見てください"
echo "rollback: ホスト gateway を起動しました(pid $pid, log $LOG)"
