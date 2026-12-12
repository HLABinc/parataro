#!/bin/sh
# lake-tunnel を組み立てて launchd agent を置く。読み込み(load)はしない — 手順は docs/lake-tunnel.md。
set -eu
LABEL=com.hlab.parataro.lake-tunnel
REPO=$(cd "$(dirname "$0")/../.." && pwd)
GO=${GO:-go}
BIN=$REPO/out/bin/lake-tunnel
PLIST=$HOME/Library/LaunchAgents/$LABEL.plist

mkdir -p "$REPO/out/bin" "$HOME/Library/LaunchAgents" "$HOME/Library/Logs"
cd "$REPO"
"$GO" build -o "$BIN" ./cmd/lake-tunnel
sed -e "s|@REPO@|$REPO|g" -e "s|@HOME@|$HOME|g" "$REPO/deploy/launchd/$LABEL.plist" >"$PLIST"
plutil -lint "$PLIST" >/dev/null

grep -q '^Host[[:space:]][[:space:]]*nas' "$HOME/.ssh/config" 2>/dev/null ||
    echo "warn: ~/.ssh/config に Host nas がありません(ssh nas が通るか確認してください)"

echo "built:  $BIN"
echo "plist:  $PLIST"
if launchctl print "gui/$(id -u)/$LABEL" >/dev/null 2>&1; then
    echo "既に読み込まれています。入れ替えるなら:"
    echo "  launchctl bootout gui/$(id -u)/$LABEL && launchctl bootstrap gui/$(id -u) $PLIST"
else
    echo "読み込むには:"
    echo "  launchctl bootstrap gui/$(id -u) $PLIST"
fi
