# syntax=docker/dockerfile:1
# parataro の gateway。Hermes 本体は固定 digest の公式イメージをそのまま使い、上に
# parataro-box・同梱ドキュメント・固定版 google-meet・日本語フォント・モデル中継を足す。
ARG HERMES_IMAGE=nousresearch/hermes-agent:v1.0.5@sha256:26b503759c276c8cfee55026e47d3153226f9c82ee6d5eec9c6be4ec4e79588a

FROM golang:1.27.5-trixie AS box
WORKDIR /src
COPY go.mod go.sum ./
COPY internal ./internal
COPY cmd/parataro-box ./cmd/parataro-box
COPY cmd/parataro-core ./cmd/parataro-core
COPY cmd/meet-patch ./cmd/meet-patch
COPY cmd/parataroctl ./cmd/parataroctl
RUN CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=mod go build -trimpath -ldflags='-s -w' -o /out/parataro-box ./cmd/parataro-box \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=mod go build -trimpath -ldflags='-s -w' -o /out/parataro-core ./cmd/parataro-core \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=mod go build -trimpath -ldflags='-s -w' -o /out/meet-patch ./cmd/meet-patch \
 && CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=mod go build -trimpath -ldflags='-s -w' -o /out/parataroctl ./cmd/parataroctl

FROM ${HERMES_IMAGE}

# fonts-noto-cjk: Meet の画面を日本語で描くため。socat: Mac のモデル中継(127.0.0.1:20100)。
RUN apt-get update \
 && apt-get install -y --no-install-recommends fonts-noto-cjk socat sqlite3 \
 && rm -rf /var/lib/apt/lists/*
# 本体イメージの /usr/local/lib に新しい libsqlite3 があり、Debian の sqlite3 CLI と版が食い違って起動しない。
# CLI だけ Debian の libsqlite3 で動かす(PATH では /usr/local/bin が /usr/bin より先)。
RUN d=$(dirname "$(ls /usr/lib/*-linux-gnu/libsqlite3.so.0)") \
 && printf '#!/bin/sh\nexec env LD_LIBRARY_PATH=%s /usr/bin/sqlite3 "$@"\n' "$d" > /usr/local/bin/sqlite3 \
 && chmod 0755 /usr/local/bin/sqlite3 \
 && /usr/local/bin/sqlite3 -version

# parataroctl status はコンテナの中で動かす(gateway.pid の確認と sqlite3 が要る)
COPY --from=box /out/parataro-box /out/parataro-core /out/meet-patch /out/parataroctl /usr/local/bin/

# 起動時に $HERMES_HOME へ配る内容の正本。差分の入れ替えは 00-parataro-content が行う。
COPY hermes/home/config.yaml /opt/parataro/home/config.yaml
COPY hermes/home/SOUL.md /opt/parataro/home/SOUL.md
COPY hermes/home/locales /opt/parataro/home/locales
COPY hermes/home/parataro /opt/parataro/home/parataro
COPY hermes/home/skills /opt/parataro/home/skills
COPY hermes/plugins/parataro /opt/parataro/home/plugins/parataro
COPY hermes/hooks/parataro-reactions /opt/parataro/home/hooks/parataro-reactions

# google-meet は固定版を入れ、meet-patch を当てる。
# パッチを当てないと register() が「Hermes 本体に同梱の google_meet がある」で早期 return し、
# hermes meet も道具も生えない。パッチ後のファイルは hermes 所有のままにする(読めなくなるため)。
RUN chown -R 10000:10000 /opt/parataro/home \
 && HERMES_HOME=/opt/parataro/home hermes plugins install \
      NousResearch/hermes-official-plugins#google-meet \
      --ref f814c83d070944b376f16b20379867d64cef3d4b --yes-deps --no-enable --force \
 && /command/s6-setuidgid hermes /usr/local/bin/meet-patch /opt/parataro/home/plugins/google-meet \
 && chown -R 10000:10000 /opt/parataro/home/plugins/google-meet \
 && HERMES_HOME=/opt/parataro/home hermes meet setup

# plugins install はビルド時の HERMES_HOME(/opt/parataro/home/installs)に依存を入れるので、
# 実行時の home からは見えない。google-meet の固定依存は本体の venv に入れる(pyproject.toml と同じ版)。
RUN /opt/hermes/.venv/bin/python -m ensurepip \
 && /opt/hermes/.venv/bin/python -m pip install --no-cache-dir playwright==1.64.0 websockets==15.0.1 \
 && /opt/hermes/.venv/bin/python -c 'import playwright.sync_api, websockets' \
 && rm -rf /opt/parataro/home/installs

# 画像の中身を $HERMES_HOME へ配る(s6 の cont-init。stage2 より先に走らせて SOUL.md/config.yaml を先に置く)。
COPY docker/gateway/init/00-parataro-content /etc/cont-init.d/00-parataro-content
RUN chmod 0755 /etc/cont-init.d/00-parataro-content

# Mac のモデルプロキシへの中継(127.0.0.1:20100 -> host.docker.internal:10100)。
# 生の TCP 中継なので Host ヘッダは 127.0.0.1:20100 のまま届く。
# PARATARO_MODEL_RELAY=1 のときだけ動く(compose.mac.yaml)。NAS では枠だけ作られて即終了する。
COPY docker/gateway/relay/run /etc/s6-overlay/s6-rc.d/parataro-relay/run
COPY docker/gateway/relay/finish /etc/s6-overlay/s6-rc.d/parataro-relay/finish
RUN mkdir -p /etc/s6-overlay/s6-rc.d/parataro-relay/dependencies.d \
 && printf 'longrun\n' > /etc/s6-overlay/s6-rc.d/parataro-relay/type \
 && : > /etc/s6-overlay/s6-rc.d/parataro-relay/dependencies.d/base \
 && : > /etc/s6-overlay/s6-rc.d/user/contents.d/parataro-relay \
 && chmod 0755 /etc/s6-overlay/s6-rc.d/parataro-relay/run /etc/s6-overlay/s6-rc.d/parataro-relay/finish

# 読み取り6道具の常駐プロセスと、ソケットができるまで待つ起動確認。
# s6-overlay v3 の oneshot `up` は s6-rc-oneshot-run (execlineb) が実行するので、
# シェルスクリプトは `check` に置き、`up` にはそのパスだけを1行書く。
COPY docker/gateway/core/run /etc/s6-overlay/s6-rc.d/parataro-core/run
COPY docker/gateway/core/finish /etc/s6-overlay/s6-rc.d/parataro-core/finish
COPY docker/gateway/core/ready /etc/s6-overlay/s6-rc.d/parataro-core-ready/check
RUN mkdir -p /etc/s6-overlay/s6-rc.d/parataro-core/dependencies.d \
      /etc/s6-overlay/s6-rc.d/parataro-core-ready/dependencies.d \
 && printf 'longrun\n' > /etc/s6-overlay/s6-rc.d/parataro-core/type \
 && : > /etc/s6-overlay/s6-rc.d/parataro-core/dependencies.d/base \
 && printf 'oneshot\n' > /etc/s6-overlay/s6-rc.d/parataro-core-ready/type \
 && : > /etc/s6-overlay/s6-rc.d/parataro-core-ready/dependencies.d/parataro-core \
 && printf '/etc/s6-overlay/s6-rc.d/parataro-core-ready/check\n' > /etc/s6-overlay/s6-rc.d/parataro-core-ready/up \
 && : > /etc/s6-overlay/s6-rc.d/user/contents.d/parataro-core \
 && : > /etc/s6-overlay/s6-rc.d/user/contents.d/parataro-core-ready \
 && chmod 0755 /etc/s6-overlay/s6-rc.d/parataro-core/run \
      /etc/s6-overlay/s6-rc.d/parataro-core/finish \
      /etc/s6-overlay/s6-rc.d/parataro-core-ready/check

ENV HERMES_DOCKER_BINARY=/usr/local/bin/parataro-box \
    PARATARO_CONTENT_DIR=/opt/parataro/home \
    TZ=Asia/Tokyo

# 起動の既定は gateway 実行。--no-supervise で
# コンテナの寿命 = gateway の寿命にする(再起動は compose の restart が持つ)。
CMD ["gateway", "run", "--accept-hooks", "--no-supervise"]
