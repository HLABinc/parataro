# parataro

シモキタカレッジ試験版プロアクティブエージェント。設計は `docs/proactive-agent-design-review.md`、タスクは `docs/proactive-agent-tasks.md`。

Docker(Mac は Colima)の compose で動かす。ホストで直接動かす旧構成(`run/home`)は廃止したので使わない。手順は `docs/deploy.md`。

## 構成

| 置き場 | 中身 | 設計のどれ |
|---|---|---|
| `slack/manifest.json` | Slack アプリ | コード1 |
| `hermes/home/config.yaml` | Hermes 設定(道具の制限、標準記憶と会話検索の停止、スレッドは人ごと) | コード2 |
| `cmd/parataroctl`, `deploy/` | 稼働確認、許可リスト、Meet 固定版の確認(Go)、ビルドと切り替え | コード3 |
| `hermes/plugins/parataro/context.py` | 実行コンテキストの確定(依頼者・Space・読ませる Canvas) | コード4 |
| `hermes/plugins/parataro/__init__.py` | Canvas の道具、記録と開示、見回りとタイマー、投稿、直列化、使用量 | コード5〜8, 11, 12 |
| `hermes/hooks/parataro-reactions/` | リアクションを付いたままの形で記録 | コード6 |
| `hermes/home/SOUL.md` | 基本文書 | 文書1 |
| `hermes/home/parataro/default-coc.md` | 既定 CoC とプリセット | 文書2 |
| `hermes/home/skills/parataro-*` | 手順書(導入、見回り、決め方、経費と告知、日程と会議、イベント) | 文書3〜7, 9 |
| `docs/notice.md` | 周知文 | 文書8 |
| `docs/scenarios.md` | 動作確認のシナリオ集 | 文書10 |

## Mac で動かす

```sh
deploy/build.sh             # イメージを組む
deploy/deploy.sh --dry-run  # 何をするかだけ出す
deploy/deploy.sh            # 切り替え(失敗したら直前のイメージと控えに戻る)
```

- 稼働確認: `docker compose -f compose.yaml -f compose.mac.yaml ps`。`monitor` が healthy なら本体も健全。ログは `docker compose -f compose.yaml -f compose.mac.yaml logs --tail 50 gateway`。
- 全体停止・再開・許可リストの更新は下の「止める・再開する」。
- 戻すとき: `deploy/rollback-mac.sh` で直前のイメージ(`:prev`)へ。home も控えに戻すなら `colima ssh -- sudo ls /var/lib/parataro/backups` で `home-<UTC>.tgz` を選び `deploy/rollback-mac.sh home-<UTC>.tgz`。
- データ: Mac では Colima VM の中の `$PARATARO_DATA`(既定 `/var/lib/parataro`)。`home/` が Hermes のホーム(`$HERMES_HOME`)で `home/.env` に秘密、`secrets/google-sa.json` が Google の SA 鍵、`backups/` が切り替え前の控え。リポジトリ直下の `.env` は compose 用の設定だけを置き、Slack のトークンは置かない。
- 詳しい手順・検証コマンド・NAS の準備は `docs/deploy.md`。NAS へのデプロイは準備済みで、まだ動かしていない。
- 単体テスト: `python3 -I -m unittest discover -s tests`。

- 応答する場は `$PARATARO_DATA/home/.env` の `SLACK_ALLOWED_CHANNELS`(既定は空 = どこでもメンションされれば応答)。DM は許可リストの人なら誰でも。
- モデルは `$PARATARO_DATA/home/.env` の `PARATARO_MODEL_BASE_URL`。Mac では gateway 内の中継 `http://127.0.0.1:20100/v1` からホストの `127.0.0.1:10100` に届く(`compose.mac.yaml`)。`config.yaml` の `model.default` で変える。
- Google の共有・完全削除の承認判定は OpenCode Go の Jev (`jev-1.14`) にツール名・引数と内部ドメイン・共有許可リストを送る。`PARATARO_JEV_API_KEY` に Go キーが必要(ローカルプロキシは System One 非対応)。未設定・確認失敗・送信 JSON が 32 KiB 超の場合は、切り詰めず安全側で承認を求める。
- 誰の実行からでも読んでよい手順書の Canvas は `PARATARO_SHARED_CANVASES`(カンマ区切りの Canvas ID。経費フォームは `F0CMGSYGYEN`)。Bot に Canvas の閲覧権限も要る。
- 管理コマンドを使える人は `PARATARO_ADMINS`(カンマ区切りの Slack ID)。それ以外の人は `/new` と `/stop` だけ。

## 止める・再開する

コンテナは動かしたまま、投稿・応答・見回りを止める。`monitor` の Slack 通知も止まる。

```sh
c() { docker compose -f compose.yaml -f compose.mac.yaml "$@"; }

# 全体停止(参加中の Meet からも退出する)
c exec -T -u hermes gateway sh -c 'touch "$HERMES_HOME/parataro.stopped"; [ ! -f "$HERMES_HOME/workspace/meetings/.active.json" ] || hermes meet stop'

# 再開
c exec -T -u hermes gateway sh -c 'rm -f "$HERMES_HOME/parataro.stopped"'

# 利用者の許可リストをワークスペースのメンバー一覧から作り直す(会話が動いていないときに再起動して反映)
c exec -T -u hermes gateway sh -c 'parataroctl allowlist "$HERMES_HOME"' && c restart gateway
```

## Google Meet の議事録

- Meet の道具は gateway イメージのビルド時に公式 `google-meet` の固定版(`f814c83`)を入れ、`meet-patch` を当てる。Hermes の版も含め、イメージの中身は `docker/gateway/Dockerfile` を見る。無効な同梱版との誤衝突を避け、エージェントの Meet ツールをローカル・字幕専用にする。
- Slack で Meet URL を明示して依頼する。Bot は `hermes meet auth` で保存した Bot 用ユーザー(`smkt.concierge@hlab.college`)のログインで参加する(未保存ならゲスト。hlab.college の会議はゲストを弾く)。カメラとマイクを切ってライブ字幕を記録するだけで、発話はしない。Slack の返答後も残り、会議終了・指定時間・セッション終了などで退出する。Meet の Bot が動いているかは gateway コンテナ内の `parataroctl status` の `meet` で見る(ロビー待ちを含む)。
- Meet の画面は `hl=en` で開く。Bot は字幕をオンにした後、発話言語を日本語に設定する（変更する場合は起動時の環境変数 `HERMES_MEET_CAPTION_LANGUAGE` に英語の言語名を指定）。`status.json` の `captionLanguage` は `set`（選択を確認）、`failed`（設定失敗）、`unknown`（未確定）。失敗時は `captionLanguageError` に理由が残り、字幕の記録は続く。字幕は話者の区切りごとに最終版を1行にまとめ、Meet の表示名を付ける。日本語字幕は話者1人・約2分の実会議で確認済み(長時間・複数話者は未確認)。ログイン情報は `$PARATARO_DATA/home/workspace/meetings/auth.json`(権限 600)。

## シェルのサンドボックス

Slack でエージェントが使うシェル・ファイル・コード実行は、会話ごとの Docker ゲスト(`boxd` サービス、`config.yaml` の `terminal:`)の中で動く。会話が終わるか 30 分放置で消える。設計は `docs/box-design.md`。

```
Slack からの依頼
  → gateway(コンテナ)
    → boxd のゲスト(シェル実行、pandas や gws が入っている)
      → google-token コンテナ(1時間の Google トークンを返すだけ)
```

- Google サービスアカウント鍵(`$PARATARO_DATA/secrets/google-sa.json`)は `google-token` コンテナだけに読み取り専用で入る。サンドボックスには渡さず、サンドボックスは `google-token` コマンド経由で 1時間のトークンだけを受け取る。
- 出口制限は `guard` コンテナが `parataro-box` 網(`br-parataro-box`)に 60 秒ごとに掛け直す。規則は `docs/box-design.md` の「ネットワーク」。

## 未実装・後回し

- コード9(検索基盤): Mac では launchd の `lake-tunnel`(`deploy/launchd/install.sh`、`docs/lake-tunnel.md`)が NAS の lake-mcp を `127.0.0.1:18130` に中継し、gateway は `host.docker.internal:18130` から使う。NAS の sshd が TCP 転送を禁じているため、ssh の標準入出力で中継する。トークンは ask bot の lake-mcp と同じものを `$PARATARO_DATA/home/.env` の `LAKE_MCP_TOKEN` に置く。返る範囲: Slack(番号付きチャンネルだけ。ask bot の strict モード)、Google Drive、Google Docs。Forms と Gmail は入っていない。試験版で Slack の範囲を広げるには、試験版用の lake-mcp を `ASK_BOT_SLACK_SOURCE_MODE=cite-only` か別設定で立てる必要がある(ask bot 自身は変えない)。
- コード10(Google カレンダー): Bot 用 Google アカウント待ち。
- NAS へのデプロイ(compose)と負荷試験: 準備済みで、まだ動かしていない。Mac で動きを確かめてから。
