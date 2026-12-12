# parataro

シモキタカレッジ試験版プロアクティブエージェント。設計は `docs/proactive-agent-design-review.md`、タスクは `docs/proactive-agent-tasks.md`。

## 構成

| 置き場 | 中身 | 設計のどれ |
|---|---|---|
| `slack/manifest.json` | Slack アプリ | コード1 |
| `hermes/home/config.yaml` | Hermes 設定(道具の制限、標準記憶と会話検索の停止、スレッドは人ごと) | コード2 |
| `bin/parataro`, `cmd/parataroctl` | セットアップ、起動、全体停止・再開、稼働確認(Go)、許可リスト(Go) | コード3 |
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
bin/parataro setup     # run/home を作る。プロジェクトの .env(slack_bot_token, slack_app_level_token)から秘密情報を移す
bin/parataro sandbox   # シェル用サンドボックスを整える(下の節)
bin/parataro start     # 前景で起動(Ctrl+C で止まる)
bin/parataro status    # 稼働確認
bin/parataro stop      # 全体停止(投稿・起床を止め、Meet から退出する)。resume で戻す
bin/parataro test      # 単体テスト
```

- `run/home` は普段の `~/.hermes` とは別の Hermes ホーム。文書とプラグインはリポジトリへのリンクなので、直せば次のセッションから効く(プラグインのコードは再起動で効く)。
- 応答する場は `run/home/.env` の `SLACK_ALLOWED_CHANNELS`(既定は空 = どこでもメンションされれば応答)。DM は許可リストの人なら誰でも。
- モデルは `PARATARO_MODEL_BASE_URL`(既定は手元のプロキシ `127.0.0.1:10100`)。`config.yaml` の `model.default` で変える。
- Google の共有・完全削除の承認判定は OpenCode Go の Jev (`jev-1.14`) にツール名・引数と内部ドメイン・共有許可リストを送る。`PARATARO_JEV_API_KEY` に Go キーが必要(ローカルプロキシは System One 非対応)。未設定・確認失敗・送信 JSON が 32 KiB 超の場合は、切り詰めず安全側で承認を求める。
- 誰の実行からでも読んでよい手順書の Canvas は `PARATARO_SHARED_CANVASES`(カンマ区切りの Canvas ID。経費フォームは `F0CMGSYGYEN`)。Bot に Canvas の閲覧権限も要る。
- 管理コマンドを使える人は `PARATARO_ADMINS`(カンマ区切りの Slack ID)。それ以外の人は `/new` と `/stop` だけ。

## Google Meet の議事録

- Hermes 安定版 v0.23.5 以降。`bin/parataro setup` が公式 `google-meet` v0.4.0 (`f814c83`) と Chromium を準備する。`setup` と `start` は `run/home` 内のプラグインだけを補正する。無効な同梱版との誤衝突を避け、エージェントの Meet ツールをローカル・字幕専用にする。`start` ではダウンロードも再インストールもしない。
- Slack で Meet URL を明示して依頼する。Bot は `hermes meet auth` で保存した Bot 用ユーザー(`smkt.concierge@hlab.college`)のログインで参加する(未保存ならゲスト。hlab.college の会議はゲストを弾く)。カメラとマイクを切ってライブ字幕を記録するだけで、発話はしない。Slack の返答後も残り、会議終了・指定時間・セッション終了などで退出する。`bin/parataro status` の `meet` は Bot プロセスの稼働を示す(ロビー待ちを含む)。
- Meet の画面は `hl=en` で開く。Bot は字幕をオンにした後、発話言語を日本語に設定する（変更する場合は起動時の環境変数 `HERMES_MEET_CAPTION_LANGUAGE` に英語の言語名を指定）。`status.json` の `captionLanguage` は `set`（選択を確認）、`failed`（設定失敗）、`unknown`（未確定）。失敗時は `captionLanguageError` に理由が残り、字幕の記録は続く。字幕は話者の区切りごとに最終版を1行にまとめ、Meet の表示名を付ける。日本語字幕は話者1人・約2分の実会議で確認済み(長時間・複数話者は未確認)。ログイン情報は `run/home/workspace/meetings/auth.json`(権限 600)。

## シェルのサンドボックス

Slack でエージェントが使うシェル・ファイル・コード実行は、全部 Docker コンテナ(`parataro-sandbox:1`)の中で動く。`config.yaml` の `terminal:` が決めていて、会話ごとに新しいコンテナが立ち、会話が終わるか 30 分放置で消える。ホストのパスは何もマウントしない(※Hermes がキャッシュや添付を読み取り専用でマウントする点は注意。config.yaml 参照)。

```
Slack からの依頼
  → Hermes (Mac 上のゲートウェイ)
    → parataro-sandbox コンテナ(シェル実行、pandas や gws が入っている)
      → parataro-google-token コンテナ(1時間の Google トークンを返すだけ)
```

- Google サービスアカウント鍵(`run/home/secrets/google-sa.json`)は `parataro-google-token` コンテナだけに読み取り専用で入る。サンドボックスには渡さず、サンドボックスは `google-token` コマンド経由で 1時間のトークンだけを受け取る。
- `bin/parataro sandbox` がイメージのビルド、ネットワーク(`parataro-net`)の作成、トークン係コンテナの置き直し、出口制限の適用をまとめてやる(何度走らせても同じ状態になる)。
- 出口制限は Colima VM の iptables で、`parataro-net` から 10.0.0.0/8 と 192.168.0.0/16(Mac や NAS など内側のサービス、モデルプロキシを含む)を落とす。VM を再起動すると消えるので `bin/parataro start` が毎回掛け直す。Docker に届かないときは警告だけ出して起動する(シェル無しでも Slack は動く)。

## 未実装・後回し

- コード9(検索基盤): Mac では `bin/parataro tunnel` で NAS の lake-mcp につなぐ(NAS の sshd が TCP 転送を禁じているため、ssh の標準入出力で中継)。トークンは ask bot の lake-mcp と同じものを `run/home/.env` の `LAKE_MCP_TOKEN` に置いた。返る範囲: Slack(番号付きチャンネルだけ。ask bot の strict モード)、Google Drive、Google Docs。Forms と Gmail は入っていない。試験版で Slack の範囲を広げるには、試験版用の lake-mcp を `ASK_BOT_SLACK_SOURCE_MODE=cite-only` か別設定で立てる必要がある(ask bot 自身は変えない)。
- コード10(Google カレンダー): Bot 用 Google アカウント待ち。
- NAS へのデプロイ(compose)と負荷試験: Mac で動きを確かめてから。
