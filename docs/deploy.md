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
- NAS: Synology DS920+ (DSM 7.3、amd64)。`askbot-net` が既にある。Docker は `sudo -n /usr/local/bin/docker`、データ作成・移行・デプロイは管理者権限で行う。
- リポジトリの `.env`(gitignore 済み)に compose 用の値を置く。**Slack のトークンはここに置かない。**

```
# .env(例: Mac)
PARATARO_DATA=/var/lib/parataro
PARATARO_TAG=dev
PARATARO_OPS_CHANNEL=C0XXXXXXX      # monitor が ops に投稿する先(空なら投稿しない)
BOXD_MAX_GUESTS=4
# NAS の .env は下の手順でリリースごとに作る。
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

## NAS: SHA ごとのステージ → ビルド → 切り替え

**同じ Slack app で Mac と NAS の parataro を同時に稼働させない。** 止めるのは parataro だけ。
既存の ask bot、lake、Slack ingress は止めない・変更しない。gateway は既存の `askbot-net` に入り、
`http://lake-mcp:8130/mcp` を使う。guard は NAS ホストの iptables を触る。

### 1. Mac でリリースを送る

修正を含むコミットを checkout して実行する。`git archive` に未コミットの変更や秘密は入れない。
NAS に Buildx CLI、arm64 binfmt、BuildKit 用の Git がないため、sandbox-rootfs は Mac で組んで搬入し、
OpenCodex は Mac で clone したローカル文脈を NAS に置いて NAS 側で組む。rootfs の搬入用イメージは
amd64、中の ext4 は arm64 ゲスト用。OpenCodex v2.100.22 のビルドには `.git/index` と `.git/HEAD` が
要るので、Mac で一時ディレクトリに clone した作業ツリーをそのまま文脈にする(`git archive` では落ちる)。

```sh
# Mac / parataro の checkout。パイプの途中の失敗も検出する(bash/zsh)。
set -o pipefail
sha=$(git rev-parse HEAD)
stage=/volume1/docker/parataro-stage/$sha
ssh -o BatchMode=yes nas "umask 077; mkdir -p /volume1/docker/parataro-stage && mkdir '$stage'"
git archive "$sha" | ssh -o BatchMode=yes nas "tar -xf - -C '$stage'"
deploy/nas-ship-images.sh
```

`deploy/nas-ship-images.sh` は sandbox-rootfs を **`docker save | ssh ... docker load` で搬入し**、
OpenCodex は Mac で clone した文脈を `/volume1/docker/parataro-stage/opencodex-v2.100.22/` に置いて
NAS の BuildKit で組む。コンテナは起動しない。
Colima には amd64 を組める Buildx が要る。Mac のローカルタグ `sandbox-rootfs:1` は amd64 版になる。
Mac 版を組み直すときはいつも通り `deploy/build.sh` で arm64 版から組む(起動済みコンテナには影響しない)。

OpenCodex を NAS で組むのは、Mac では `--platform linux/amd64` の bun が QEMU 上で SIGSEGV するため。
NAS には buildx CLI が無く、BuildKit は buildx からしか使えない(docker CLI の環境変数は `sudo` を通らない)。
そこでスクリプトが buildx v0.12.1 を `/volume1/docker/parataro-stage/docker-config/cli-plugins/` に置き、
`sudo -n /usr/local/bin/docker --config <そのdir> buildx build` で組む。数分かかる。

### 2. NAS で残りを組む(まだ起動しない)

NAS の SSH セッションで `<sha>` を上で使った SHA に置き換える。`sudo` は呼び出し元の環境変数を
引き継がないので、設定は stage の `.env` が正本(Slack のトークンはここに置かない)。
各リリースで `.env` と SHA タグのイメージを残す。以下の生成は新しい stage で一度だけ行う。
`deploy/build.sh` は sandbox-rootfs と OpenCodex の image が既にあるかを見て、無ければ名前を出して止まる。

```sh
cd /volume1/docker/parataro-stage/<sha>
umask 077
(
  set -C
  printf 'PARATARO_DATA=/volume1/docker/parataro\nPARATARO_TAG=%s\nBOXD_MAX_GUESTS=2\n' "${PWD##*/}"
  printf 'OPENCODEX_API_AUTH_TOKEN='
  openssl rand -hex 32
) > .env
# 必要なら .env に PARATARO_OPS_CHANNEL も設定(値は表示しない)。
PARATARO_PLATFORM=nas deploy/build.sh
PARATARO_PLATFORM=nas deploy/deploy.sh --dry-run
```

ビルドは Docker の実データ領域(`docker info` の `DockerRootDir`、実機は `/volume1/@docker`)と
`PARATARO_DATA` のファイルシステムがそれぞれ 8 GiB 以上空いているかを見る。`/var/lib` は見ない。
dry-run はコマンドの表示だけで事前確認は実行しない。ファイルを変える場合は NAS のみ
`PARATARO_ENV_FILE=/absolute/path/to/env` で指定できる。

### 3. Mac の停止とデータ移行(初回のみ)

会話・Meet・定期実行が終わったことを確認し、Mac の Docker 版 parataro を止める。他に同じ Slack app を
使うホスト gateway や自動再起動がないことも確認する。Mac 側の home はロールバック用に残す。
DB と `-wal` を別々にコピーせず、全書き込みが止まってから VM の `home` と `secrets` をまとめて tar に取る。

```sh
# Mac / Mac 版を起動した checkout と Docker context。$stage は手順 1 と同じ。
( set -eu
  umask 077
  snapshot=$(mktemp -d)
  trap 'rm -rf "$snapshot"' EXIT
  docker compose --env-file .env -f compose.yaml -f compose.mac.yaml stop
  colima ssh -- sudo tar -cpf - -C /var/lib/parataro home secrets > "$snapshot/mac-data.tar"
  # NAS は sftp を受け付けないので scp は使えない。ssh の標準入力で送る。
  cat "$snapshot/mac-data.tar" | ssh -o BatchMode=yes nas "cat > '$stage/mac-data.tar'"
)
```

NAS の SSH セッションで stage に `cd` し、**`sudo /bin/sh` で開いた管理者シェル**で進める。
実機は Docker のみパスワードなしの `sudo -n` が許可される。データ移行・バックアップ用の管理者認証は別途必要。
下の処理は新規データディレクトリにだけ行う。失敗したら切り替えを中止し、部分コピーのまま起動しない。

```sh
( set -eu
  data=/volume1/docker/parataro
  [ ! -e "$data" ] || { echo "$data already exists" >&2; exit 1; }
  tar -tf mac-data.tar >/dev/null
  install -d -m 0700 "$data"
  install -d -m 0700 -o 10000 -g 10000 "$data/home"
  install -d -m 0755 "$data/secrets"
  tar --numeric-owner -xpf mac-data.tar -C "$data"
  test -s "$data/home/.env"
  test -s "$data/home/config.yaml"
  test -s "$data/secrets/google-sa.json"
  rm mac-data.tar
)
```

`/volume1/docker/parataro/home/.env` (0600, uid 10000) を管理者用エディタで開き、
`PARATARO_MODEL_BASE_URL=http://opencodex:10100/v1` と `LAKE_MCP_URL=http://lake-mcp:8130/mcp` に変更する。
`config.yaml` の `terminal.docker_extra_args` は `["--network", "parataro-box"]`。必要ならワークスペースの
Mac 固有の絶対パスも直す。Google SA 鍵は `secrets/google-sa.json` (0600, uid 65532) のまま、home に移さない。

### 4. OpenCodex の初期設定(初回のみ)

NAS 管理者シェルの stage で次の関数を定義する。OpenCodex の CLI はコンテナ内では
`bun run src/cli/index.ts`。設定は `opencodex-data` volume に残り、ポートはホストに公開しない。

```sh
c() { sudo -n /usr/local/bin/docker compose --env-file .env -f compose.yaml -f compose.nas.yaml "$@"; }
ocx_nas() { c exec -T opencodex bun run src/cli/index.ts "$@"; }
```

Mac の設定を引き継ぐ場合だけ `ocx config export <file>` → `ocx config import <file> --yes` を使う。
Mac の私有ディレクトリでファイルを作って NAS stage に転送する。ファイルには秘密が入るので表示しない。
NAS の初回だけ実行する(既存設定を上書きするので通常の更新では不要)。コンテナには stdin で渡せる。

```sh
# Mac / 私有ディレクトリ ($stage は手順 1 の値)
( umask 077; ocx config export ocx-config.json )
cat ocx-config.json | ssh -o BatchMode=yes nas "cat > '$stage/ocx-config.json'"

# NAS / stage
ocx_local() { c run --rm --no-deps -T opencodex bun run src/cli/index.ts "$@"; }
ocx_local config import - --yes < ocx-config.json && rm ocx-config.json
ocx_local config set hostname 0.0.0.0
ocx_local config set runtimeRole hub
ocx_local config set codexAutoStart false
```

Mac 側の控えも安全に保管または削除する。次に、まず **OpenCodex だけ**を起動する。

```sh
c up -d --no-build --pull never opencodex
# c ps opencodex で healthy を確認。未登録の場合だけ add する。
ocx_nas provider add opencode-go --set-default --live
# NAS 上の nas-pi/opencode-go-api-key の実パスを指定。CLI へ stdin で渡す。
ocx_nas account add-key opencode-go --label nas --json < /path/to/nas-pi/opencode-go-api-key
```

この上流キーは parataro のクライアントキーとは別物。NAS の管理者が `parataro` クライアントキーを一度だけ作る。
キーは端末に出さず、次のように gateway 用 `.env` に渡す。stage の `OPENCODEX_API_AUTH_TOKEN` は
起動用の共通トークン、gateway は個別キーを `PARATARO_MODEL_API_KEY` に使う。

```sh
( set -eu
  umask 077
  env=/volume1/docker/parataro/home/.env
  tmp=$(mktemp "${env}.XXXXXX")
  key=$(mktemp)
  trap 'rm -f "$tmp" "$key"' EXIT
  ocx_nas access key create parataro --json > "$key"
  ocx_nas access key set parataro --allow-provider opencode-go
  sed '/^PARATARO_MODEL_API_KEY=/d' "$env" > "$tmp"
  jq -er '.key | select(type == "string" and length > 0) | "PARATARO_MODEL_API_KEY=\(.)"' "$key" >> "$tmp"
  chown 10000:10000 "$tmp"
  mv "$tmp" "$env"
)
```

### 5. NAS で切り替え、確認

```sh
# NAS / stage / 管理者シェル。Mac 停止を再確認してから。
PARATARO_PLATFORM=nas deploy/deploy.sh
c ps
c logs --tail 50 gateway
```

`deploy.sh` は既存 NAS gateway を停止して home の WAL ごとバックアップを取り、ローカルイメージだけで
起動する。gateway が healthy にならなければ NAS スタックを停止する。Slack で重複応答がないこと、
モデル・lake の疎通と監視状態も確認してから完了とする。

### ロールバック

**NAS を止め、停止を確認してから**、Mac の元の Docker Compose スタックを起動する。Mac の VM の home はそのまま。
NAS が稼働してから増えたセッション等は Mac に自動では戻らない。NAS の home と WAL を保存し、
両側の SQLite ファイルを混ぜない。

```sh
# NAS / 切り替えに使った stage
c stop
c ps --status running     # 何も稼働していないことを確認
# Mac / 元の checkout と Docker context (既存コンテナの再開だけ)
docker compose --env-file .env -f compose.yaml -f compose.mac.yaml start
```

NAS 内で前のリリースに戻すだけなら、Mac は起動せず、NAS を停止した状態で旧 SHA の stage に入り
`PARATARO_PLATFORM=nas deploy/deploy.sh`。状態まで戻す必要があれば、停止中に現在の home を退避した上で
`/volume1/docker/parataro/backups/home-<UTC>.tgz` を選んで WAL ごと復元する。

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
2. `compose.mac.yaml` の `PARATARO_MODEL_BASE_URL` / `LAKE_MCP_URL` は控え。実際に効くのは
   `$HERMES_HOME/.env`(Hermes が override=True で読む)。両方を直すこと。
3. Mac の Colima ディスクは 20 GiB 固定で作られている。イメージを何世代も残すと足りなくなる。
   古いタグは消す(`docker image prune` ではなく、使っていない `parataro-dev/*:<tag>` を名指しで)。
