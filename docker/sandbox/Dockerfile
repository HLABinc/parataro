# parataro のシェル用サンドボックス。Hermes の terminal / execute_code / file ツールはここで動く。
# 鍵は入れない。Google のトークンは parataro-google-token コンテナから1時間ものだけを受け取る。
FROM python:3.12-slim
ARG TARGETARCH
RUN apt-get update && apt-get install -y --no-install-recommends curl ca-certificates git jq \
 && rm -rf /var/lib/apt/lists/*
# gws 0.22.5(Google 公式 CLI)。ハッシュは GitHub リリースの .sha256 と照合済みの値で固定
RUN set -e; case "$TARGETARCH" in \
      arm64) t=aarch64-unknown-linux-gnu; h=94490295d9580e1e88574e715a0a162991747d12d62f8c7b8dcc8268b6c1cea0;; \
      amd64) t=x86_64-unknown-linux-gnu; h=de78ecdbd2f1a84cca0063a7ecbc440240fc14b6ebccbb17f4646b792a8c5c1f;; \
      *) echo "unsupported arch $TARGETARCH"; exit 1;; esac; \
    curl -fsSL -o /tmp/gws.tgz "https://github.com/googleworkspace/cli/releases/download/v0.22.5/google-workspace-cli-$t.tar.gz"; \
    echo "$h  /tmp/gws.tgz" | sha256sum -c -; \
    mkdir -p /opt/gws && tar -xzf /tmp/gws.tgz -C /opt/gws ./gws && rm /tmp/gws.tgz
# walica-cli(割り勘サービス Walica の非公式 CLI、標準ライブラリだけ)。コミットとハッシュで固定
RUN curl -fsSL -o /usr/local/bin/walica https://raw.githubusercontent.com/yujimtb/walica-cli/1954d4e35b185dbe4e202eca301dfe8971c4cdcb/walica.py \
 && echo "a79abb8ea1c23bd0e4ae5db0d4a518ba7eda51af75b40f407ad98a8b5ccd485a  /usr/local/bin/walica" | sha256sum -c - \
 && chmod 755 /usr/local/bin/walica
# データ分析の定番。会話ごとの使い捨てコンテナなので、毎回入れ直さずに済むよう焼き込む
RUN pip install --no-cache-dir pandas matplotlib openpyxl
COPY gws google-token /usr/local/bin/
