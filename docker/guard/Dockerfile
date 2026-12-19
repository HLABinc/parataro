# syntax=docker/dockerfile:1
# box(roomette ゲスト)からの出口を塞ぎ続ける係。host ネットワークで VM/ホストの iptables を触る。
FROM alpine:3.20
RUN apk add --no-cache iptables
COPY docker/guard/guard.sh /usr/local/bin/guard.sh
RUN chmod 0755 /usr/local/bin/guard.sh
ENTRYPOINT ["/usr/local/bin/guard.sh"]
