# parataro の Docker 移行手順

設計は `docs/box-design.md`。ここは「どう流すか」だけ。Mac(Colima)を主、NAS を従で書く。

## 何が入るか

| サービス | イメージ | 中身 |
|---|---|---|
| gateway | `docker/gateway/Dockerfile` | Hermes v0.23.5(digest 固定)+ parataro-box + 同梱ドキュメント + 固定版 google-meet + Noto CJK + モデル中継(socat) |
| boxd | `docker/boxd/Dockerfile` | 会話ごとの roomette ゲスト。TCP 待受なし |
| google-token | `docker/google-token/Dockerfile` | `GET /token` だけ。SA 鍵は secrets から RO |
| monitor | `docker/monitor/Dockerfile` | home を RO で見て ops へ |
| guard | `docker/guard/Dockerfile` | `br-parataro-box` の出口制限を 60 秒ごとに掛け直す |
| opencodex | 上流 v2.100.22(NAS のみ) | モデルプロキシ。`http://opencodex:10100/v1` |

gateway のイメージは、起動時に `/opt/parataro/home` の中身を `$HERMES_HOME` へ配る(`/etc/cont-init.d/00-parataro-content`)。
**コード系(SKILL.md・プラグイン・フック・locales・parataro の文書・SOUL.md)は毎回イメージのものへ入れ替わり、
状態(config.yaml・.env・sessions・plugin-data など)は触らない。** config.yaml は無いときだけ置く。

## 前提

- Mac: Colima が動いている。`$PARATARO_DATA`(既定 `/var/lib/parataro`)は **Colima VM の中**にある。
- NAS: `/volume1/docker/parataro` をホストに作り、`askbot-net` が既にある。
- リポジトリの `.env`(gitignore 済み)に compose 用の値を置く。**Slack のトークンはここに置かない。**

```
# .env(例: Mac)
PARATARO_DATA=/var/lib/parataro
PARATARO_TAG=dev
PARATARO_OPS_CHANNEL=C0XXXXXXX      # monitor が ops に投稿する先(空なら投稿しない)
BOXD_MAX_GUESTS=4
# NAS だけ
# OPENCODEX_API_AUTH_TOKEN=...      # gateway 側 .env の PARATARO_MODEL_API_KEY と同じ値
```

`docker compose` は compose v2 プラグインが要る(`docker compose version`)。

## 手順(Mac)

```sh
# 0. 空きを確認(焼き直しに 8 GiB 以上要る)
df -h /System/Volumes/Data && colima ssh -- df -h /var/lib

# 1. イメージを組む(sandbox-rootfs → 各サービス。compose は組まない)
deploy/build.sh

# 2. 初回だけ: run/home → VM の $PARATARO_DATA/home へ必要なものだけ写す
deploy/migrate-mac.sh --dry-run     # 何を写すか確認
#   動いている gateway(PID 17987 を含む)があれば拒否する。止めてから:
deploy/migrate-mac.sh

# 3. 切り替え(旧 gateway 停止 → WAL ごと tar → up → healthy 待ち。失敗したら旧を起動し直す)
deploy/deploy.sh --dry-run
deploy/deploy.sh
```

`deploy/deploy.sh` は次を順に行う。

1. 事前確認: 動いている会話(`gateway_state.json` の `active_work`)・Meet(`workspace/meetings/.active.json`)・
   イメージの有無・`$PARATARO_DATA/home/.env` の有無。
2. 旧 gateway(`run/home/gateway.pid`、無ければ `pgrep -f 'gateway run --accept-hooks'`)を SIGTERM → 30 秒待ち → KILL。
3. `$PARATARO_DATA/backups/home-<UTC>.tgz` に home を WAL ごと tar。
4. `docker compose up -d --no-build`。
5. gateway が healthy になるまで最大 240 秒待つ。失敗したら compose を止め、`deploy/rollback-mac.sh` で
   ホスト gateway を `bin/parataro start` で起動し直す(ERR trap)。

戻すとき:

```sh
deploy/rollback-mac.sh     # compose を止め、$PARATARO_PROD で bin/parataro start(nohup, run/gateway.log)
```

## 検証コマンド

```sh
docker compose -f compose.yaml -f compose.mac.yaml ps
docker compose -f compose.yaml -f compose.mac.yaml logs --tail 50 gateway
# 中に入って確認(meet の下ごしらえ・boxd の口・home の中身)
docker compose exec gateway hermes meet setup
docker compose exec gateway ls -l /var/lib/parataro/home /run/parataro-box
docker compose exec gateway /opt/hermes/.venv/bin/python -c \
  "import socket; socket.create_connection(('127.0.0.1',20100),3); print('relay ok')"
# 出口制限(Mac は VM の中の iptables)
colima ssh -- sudo iptables -S DOCKER-USER
colima ssh -- sudo iptables -S INPUT | grep br-parataro-box
# monitor の見立て(healthy なら 0)
docker compose exec monitor /monitor once
```

`monitor` の healthcheck は `monitor once`。つまり **monitor の healthy は「parataro 本体が健全」** を意味する。
Slack がつながっていない間は monitor が unhealthy になるのが正しい(それが知らせる仕事)。

## NAS

```sh
PARATARO_PLATFORM=nas deploy/build.sh
PARATARO_PLATFORM=nas deploy/deploy.sh
```

- gatewy は `askbot-net` にも入り、lake は `http://lake-mcp:8130/mcp`。
- モデルは `opencodex` サービス(上流 v2.100.22 をソースからビルド)。ビルドには Git の index が要るので
  `deploy/build.sh` が `BUILDKIT_CONTEXT_KEEP_GIT_DIR=1` を付けている。
- `OPENCODEX_API_AUTH_TOKEN` と、gateway の `$PARATARO_DATA/home/.env` の `PARATARO_MODEL_API_KEY` を同じ値にする。
- guard はホストの iptables を触る(NAS でも `network_mode: host` + `NET_ADMIN`)。

## 運用メモ

- **イメージを更新したら**: コード系は次の起動で自動的に入れ替わる。`config.yaml` は状態なので置き換わらない。
  設定をイメージ側に合わせたいときは、控えを取ってから手で消して再起動する。
- **秘密の置き場**: Slack・モデル・lake は `$PARATARO_DATA/home/.env`(0600, uid 10000)。Google の SA 鍵は
  `$PARATARO_DATA/secrets/google-sa.json`(0600, uid 65532)。**home には鍵を置かない。**
- **モデル中継(Mac)**: gateway の `127.0.0.1:20100` → `host.docker.internal:10100`。生の TCP 中継なので
  Host ヘッダは `127.0.0.1:20100` のまま届く。`PARATARO_MODEL_RELAY=1`(compose.mac.yaml)のときだけ動く。
- **出口制限**: guard は 60 秒ごとに掛け直す。ルールは `docs/box-design.md` の「ネットワーク」のとおりで、
  同じ網の中(ゲスト→google-token)だけを先に ACCEPT する。172.31.250.0/24 は 172.16.0.0/12 の内側なので
  順序が命。
- **`$HERMES_HOME` のパスは boxd と完全に同じ**。Hermes が `-v <home>/cache/...` で渡す元を boxd が開くため。
- `boxd` の作業領域(ゲストの差分)はコンテナの中。再起動で消える(会話ごとの使い捨てなので消えてよい)。

## このリポジトリの config.yaml について(報告)

移行スクリプトは**写した先の** `config.yaml` の `terminal.docker_extra_args` を
`["--network", "parataro-net"]` → `["--network", "parataro-box"]` に直す。リポジトリ側は Mac のホスト実行用の
ままにしている(boxd が受け付ける網名は `parataro-box`)。ホスト実行をやめるなら、リポジトリ側も
`parataro-box` に寄せてよい(そのときは bin/parataro guard の `parataro-net` も一緒に直す)。

## 既知の未解決

1. `monitor` の healthcheck は watchdog の判定そのもの。Slack 断の間は unhealthy になる(意図どおり)。
2. NAS の `opencodex` はプロバイダ設定をダッシュボードで一度作る必要がある(コンテナ内ブラウザ OAuth は不可)。
   設定は volume `opencodex-data` に載る。`ocx export` で Mac から移すのが早い。
3. `compose.mac.yaml` の `PARATARO_MODEL_BASE_URL` / `LAKE_MCP_URL` は控え。実際に効くのは
   `$HERMES_HOME/.env`(Hermes が override=True で読む)。両方を直すこと。
4. Mac の Colima ディスクは 20 GiB 固定で作られている。イメージを何世代も残すと足りなくなる。
   古いタグは消す(`docker image prune` ではなく、使っていない `parataro-dev/*:<tag>` を名指しで)。
