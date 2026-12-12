# lake-tunnel (Go)

Mac から NAS の lake-mcp に届く口。`bin/lake-tunnel.py` の置き換えで、動きは同じ。

NAS の sshd は TCP 転送を禁じているので、接続ごとに `ssh nas python3 -c <中継>` を1本張り、
標準入出力を lake-mcp(askbot-net 上)へ中継する。NAS には何も置かず、設定も変えない。

```
gateway (Colima コンテナ) → host.docker.internal:18130 → Mac の lake-tunnel
  → ssh nas → python3 中継 → 172.18.0.3:8130 (lake-mcp)
```

- 待ち受けは **127.0.0.1 だけ**。gateway は Colima(Lima)がホストの loopback を転送するので
  `host.docker.internal` で届く。0.0.0.0 に広げない。
- 1接続につき ssh を1本。試験の負荷なら足りる。NAS に移したら不要(同じネットワークから直接つなぐ)。
- 片側が閉じたら ssh は残さない。クライアントの送信終了(半閉じ)では下りの返事を待ってから閉じる。
- ログは接続元アドレスと待ち受け・中継先だけ。トークンなどの秘密は出さない。

## 設定

既定値は Python 版と同じ。フラグが優先、次に環境変数。

| フラグ | 環境変数 | 既定値 |
|---|---|---|
| `-listen` | `LAKE_TUNNEL_LISTEN` | `127.0.0.1:18130` |
| `-target` | `LAKE_TUNNEL_TARGET` | `172.18.0.3:8130`（NAS 側 lake-mcp のコンテナ IP） |
| `-ssh-host` | `LAKE_TUNNEL_SSH_HOST` | `nas`（`~/.ssh/config` の Host） |
| `-ssh` | `LAKE_TUNNEL_SSH` | `ssh` |

`-target` は `host:port` だけ。コンテナ IP は NAS 再起動で変わる（2026-11-29 に .2 → .3）。
NAS に移したらコンテナ名で引く。

## ビルドとテスト

```sh
go build -trimpath -o out/bin/lake-tunnel ./cmd/lake-tunnel   # 標準ライブラリだけ
go vet ./cmd/lake-tunnel/...
go test -race ./cmd/lake-tunnel/...
```

テストは `cmd/lake-tunnel/testdata/fakessh` を組み立てて `ssh` の代わりに使い、
ローカルの echo サーバへ中継する。往復・半閉じ・同時接続・切断時の ssh の後始末・
リモート側から閉じた場合・引数を見ている。

## launchd agent

`deploy/launchd/com.hlab.parataro.lake-tunnel.plist`（`@REPO@` / `@HOME@` を埋めて使う）と
`deploy/launchd/install.sh`。

- 実行ファイル: `<repo>/out/bin/lake-tunnel`
- ログ: `~/Library/Logs/parataro-lake-tunnel.log`（標準出力と標準エラーを同じファイルへ）
- `RunAtLoad` + `KeepAlive`（落ちたら launchd が起こす。連続失敗は 10 秒空ける）

`install.sh` は組んで plist を `~/Library/LaunchAgents/` に置くだけで、**load はしない**。

ssh の鍵は agent 不要。`~/.ssh/config` の `Host nas` が `IdentityFile ~/.ssh/id_ed25519_nas` /
`IdentitiesOnly yes` / `IdentityAgent none` なので、plist で `HOME` を渡してあれば ssh が自分で鍵を読む。

## 入れ替え（Python → Go）

```sh
# 1. 置く(ビルド + plist 配置のみ)
deploy/launchd/install.sh

# 2. 古い Python のトンネルを止める(本番が使っている PID を確認してから)
lsof -nP -iTCP:18130 -sTCP:LISTEN        # PID 3673 が Python 版
kill 3673

# 3. 読み込む
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.hlab.parataro.lake-tunnel.plist
launchctl print gui/$(id -u)/com.hlab.parataro.lake-tunnel | head -20

# 4. 確認: トークン無しなら 401(lake-mcp がトークンを要求 = ssh 経路が通っている)
curl -s -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:18130/mcp
tail -f ~/Library/Logs/parataro-lake-tunnel.log

# 5. gateway 側からも確認(401 か 405 ならトンネルは通っている)
docker run --rm alpine:latest wget -S -qO- http://host.docker.internal:18130/mcp
```

## 戻す

```sh
launchctl bootout gui/$(id -u)/com.hlab.parataro.lake-tunnel
rm ~/Library/LaunchAgents/com.hlab.parataro.lake-tunnel.plist

# Python 版に戻す場合(削除済みなので git から戻す)
git checkout <この変更より前のコミット> -- bin/lake-tunnel.py
nohup python3 bin/lake-tunnel.py >/tmp/lake-tunnel.log 2>&1 &
```

新しいトンネルを止めるだけなら `launchctl bootout` まで。`out/bin/lake-tunnel` は残る。

## 制限

- NAS 側 lake-mcp のコンテナ IP 直書き。NAS 再起動で変わったら `-target` / `LAKE_TUNNEL_TARGET` を直す。
- トンネル自体は認証しない。守りは lake-mcp のトークンと 127.0.0.1 バインドだけ。
