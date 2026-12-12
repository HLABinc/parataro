#!/bin/sh
# parataro-box 網(br-parataro-box)からの出口制限を掛け続ける。
# 冪等。Docker の再起動や VM の再起動でチェーンが作り直されるので、既定 60 秒ごとに掛け直す。
# 設計: docs/box-design.md の「ネットワーク」。bin/parataro の guard と同じ規則。
set -eu

SUBNET=${GUARD_SUBNET:-172.31.250.0/24}
BRIDGE=${GUARD_BRIDGE:-br-parataro-box}
INTERVAL=${GUARD_INTERVAL:-60}
# ゲストに出て行かせない先: 手元のモデルプロキシ、LAN/NAS、リンクローカル、Tailscale。
PRIVATE="10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 100.64.0.0/10 169.254.0.0/16"

ensure() {  # ensure CHAIN 規則... 先頭に挿す。既にあれば何もしない。
    chain=$1
    shift
    iptables -C "$chain" "$@" 2>/dev/null && return 0
    iptables -I "$chain" "$@" && echo "guard: $chain $*"
}

apply() {
    # docker がまだ居ない/チェーン未作成なら、次の周期でやり直す。
    iptables -S DOCKER-USER >/dev/null 2>&1 || return 1
    for dst in $PRIVATE; do
        ensure DOCKER-USER -s "$SUBNET" -d "$dst" -j DROP || return 1
    done
    # 他の網(parataro-gw など)からトークン係・boxd への新規接続も止める。
    ensure DOCKER-USER -d "$SUBNET" -m conntrack --ctstate NEW -j DROP || return 1
    # 最後に挿すと先頭に来るので、同じ網の中(ゲスト→google-token)は上の DROP より先に許可される。
    # 172.31.250.0/24 は 172.16.0.0/12 の内側なので、順序が逆だと内側の通信まで止まる。
    ensure DOCKER-USER -s "$SUBNET" -d "$SUBNET" -j ACCEPT || return 1
    # Linux ホストではブリッジのゲートウェイ宛ては DOCKER-USER ではなく INPUT を通る。
    if [ -e "/sys/class/net/$BRIDGE" ]; then
        ensure INPUT -i "$BRIDGE" -m conntrack --ctstate NEW -j DROP || return 1
    fi
}

# 止まるとき(compose down)は自分の規則を外す。残すと後で同じ範囲を使う別の網まで落ちる。
remove() {
    while iptables -D DOCKER-USER -s "$SUBNET" -d "$SUBNET" -j ACCEPT 2>/dev/null; do :; done
    while iptables -D DOCKER-USER -d "$SUBNET" -m conntrack --ctstate NEW -j DROP 2>/dev/null; do :; done
    for dst in $PRIVATE; do
        while iptables -D DOCKER-USER -s "$SUBNET" -d "$dst" -j DROP 2>/dev/null; do :; done
    done
    while iptables -D INPUT -i "$BRIDGE" -m conntrack --ctstate NEW -j DROP 2>/dev/null; do :; done
    echo "guard: 規則を外しました"
    exit 0
}
trap remove TERM INT

while :; do
    apply || echo "guard: まだ掛けられません(docker/ブリッジ待ち)。${INTERVAL}秒後にやり直します" >&2
    sleep "$INTERVAL" &
    wait $!
done
