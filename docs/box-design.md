# parataro の Docker 構成とシェル用サンドボックス(box)

gateway をコンテナで動かし、シェル用サンドボックスを docker.sock なしの unkernel ゲスト(roomette v0.2.4)にする。Mac(Colima, arm64)と NAS(DS920+, amd64)で同じ compose を使い、違いは `.env` と override だけ。

## サービス(compose プロジェクト `parataro`)

| サービス | イメージ | ネットワーク | 役割 |
|---|---|---|---|
| gateway | `docker/gateway/Dockerfile`(`nousresearch/hermes-agent:v1.0.5@sha256:26b50375…` 派生) | `parataro-gw` | Hermes gateway。`HERMES_DOCKER_BINARY=/usr/local/bin/parataro-box`。モデル中継 `127.0.0.1:20100` |
| boxd | `docker/boxd/Dockerfile` | `parataro-box`(唯一) | 会話ごとの unkernel ゲスト。非 root、特権なし、TCP 待受なし |
| google-token | `docker/google-token/Dockerfile`(Go) | `parataro-box`(alias `google-token`) | `GET /token` だけ。SA 鍵は RO |
| monitor | `docker/monitor/Dockerfile`(Go) | `parataro-gw` | home を RO で見て異常を ops チャンネルへ |
| guard | boxd と同じイメージでも別でもよい(iptables 入り) | `network_mode: host`, `NET_ADMIN` | 出口制限を掛け続ける |

gateway は `parataro-box` 網に入らない。ゲストの通信は boxd コンテナから出るので、guard の規則がそのまま効く。

**注意:** roomette の `NewNetwork` は `Loopback:false` でもゲストから boxd コンテナ自身の loopback に届く(特別なホスト名経由)。guard はブリッジを通る通信しか止めないので、boxd コンテナには TCP の待受を一切置かない(制御はすべて unix ソケット)。

## パスの約束(同じ絶対パス)

- `PARATARO_DATA`: Mac は Colima VM 内 `/var/lib/parataro`、NAS は `/volume1/docker/parataro`。
- `HERMES_HOME=$PARATARO_DATA/home`。gateway は RW、boxd は RO で**同じパス**にマウントする。Hermes が `-v <home>/cache/...:/root/.hermes/...:ro` と渡すソースを boxd はそのまま開ける。
- `TMPDIR=$PARATARO_DATA/home/tmp`(skills の一時コピーも共有パスに作られる)。
- 秘密: `$PARATARO_DATA/secrets/google-sa.json`(google-token だけが RO で読む)。home には置かない。
- 制御ソケット: named volume `boxsock` を両方の `/run/parataro-box` に。`/run/parataro-box/boxd.sock`(0660, 同じ GID)。
- ゲストのディスク: boxd イメージ内 `/opt/box/images/<image を : と / を _ に>.ext4`(例 `parataro-sandbox_1.ext4`、ラベル `kwroot`、読み取り専用ベース)。会話ごとの差分は boxd の作業ディレクトリ(tmpfs か volume)に作り、ゲスト破棄で消す。

## ネットワーク

- `parataro-box`: bridge、`name: parataro-box`、subnet `172.31.250.0/24`、bridge 名 `br-parataro-box`。
- guard(冪等に毎分再適用):
  - `DOCKER-USER`: 送信元 172.31.250.0/24 → 同 subnet は ACCEPT、→ 10/8, 172.16/12, 192.168/16, 100.64/10, 169.254/16 は DROP。他網から 172.31.250.0/24 への NEW は DROP。
  - `INPUT`: `-i br-parataro-box` の NEW を DROP(Linux ホストでブリッジのゲートウェイ宛ては INPUT を通る)。
  - IPv6 は網で無効(`enable_ipv6: false`)。
- Hermes の `docker_extra_args: ["--network", "parataro-box"]`。boxd はこの名前と `none` 以外を拒否する。

## Mac / NAS の違い(`.env` と override)

| | Mac | NAS |
|---|---|---|
| `PARATARO_DATA` | `/var/lib/parataro` | `/volume1/docker/parataro` |
| モデル | gateway 内中継 `127.0.0.1:20100` → `host.docker.internal:10100`(Host が loopback のまま届く) | compose override で専用 OpenCodex、`http://opencodex:10100/v1` |
| lake | `http://host.docker.internal:18130/mcp`(既存トンネル) | override で gateway を external `askbot-net` に、`http://lake-mcp:8130/mcp` |

## プロトコル(`internal/boxproto`)

1接続1要求。要求 1行 JSON → 応答 1行 JSON。`exec` だけ応答 OK のあとフレーム(5バイトヘッダ: 型1 + 長さ4 BE)。

- parataro-box → boxd: `/run/parataro-box/boxd.sock`。
- boxd → box-agent: ゲストの vsock ポート 1024(ゲストの agent が listen)。同じ `Request{Op:"exec"}` と同じフレーム。
- 接続が切れたら agent はそのプロセスグループを SIGKILL。Hermes がタイムアウトで parataro-box を kill すると連鎖して止まる。
- `exec` の終了は `FrameExit`(int32)。agent/ゲストが消えたら boxd が `FrameError` → parataro-box は 126 で終わる。存在しないコンテナは `Response.NotFound` → `Error: No such container: X` を stderr、終了 1(Hermes の再作成判定が拾う)。

## parataro-box が受ける docker CLI(Hermes v1.0.5)

`version`、`info --format`、`image inspect IMG --format`、`run`(`-d`/`--rm`/`-i`、`--init`、`--name`、`--label`、`-w`、`-e KEY`(値は自分の環境から)、`--cap-add/--cap-drop`、`--security-opt`、`--tmpfs`、`--user`、`--cpus`、`--memory`、`--pids-limit`、`--shm-size`、`--network`、`-v SRC:DST[:ro]`、`--mount type=bind,...`、`--add-host`、`--pull never`、`--entrypoint`)、`exec`(`-w`、`-i`、`-u`、`-e KEY`)、`ps`(`-a`、`-q`、`--filter`、`--format`)、`inspect`(`--format` と JSON)、`start`、`stop -t`、`rm`(`-f`、`-v` は無視)、`pull`(イメージがあれば成功)。`--format` は Go の text/template をそのまま使う。知らないフラグ・マウント種別・`--privileged`・`--device`・`--pid/--ipc/--network host` はエラー(終了 125)。シェルの本文は見ない。

## 資源と寿命

- ゲスト 1つ = boxd の子プロセス 1つ(`boxd guest` サブコマンド)。停止は SIGKILL。`oom_score_adj=1000`。
- 既定 `--memory` 1024 MiB、CPU 1、同時ゲスト上限 `BOXD_MAX_GUESTS`(Mac 4、NAS 2)。上限超過は run を失敗させる。
- `exec` が無い状態が `BOXD_IDLE_SECONDS`(1800)続いたゲストは破棄。boxd 再起動時は全ゲスト破棄(会話ごとの使い捨てなので状態は持たない)。

## 移行

`deploy/deploy.sh`(ask_bot の `releases/<sha>/deploy.sh` の流儀): 進行中の会話・Meet・cron 実行が無いことを確認 → 旧を止める → 状態を WAL ごと tar → 新を `compose up -d --no-build` → healthy 待ち → 失敗なら ERR trap で戻す。Mac の初回だけ `deploy/migrate-mac.sh` が `run/home` から `$PARATARO_DATA/home` へ必要なものだけをコピーする(元は残す)。

- 起動に失敗したゲストの調査: boxd に `BOXD_DEBUG_CONSOLE=1` を渡すと、ゲストのコンソールが boxd の stderr に出る。
