# parataro

シモキタカレッジ試験版プロアクティブエージェント。設計は `docs/proactive-agent-design-review.md`、タスクは `docs/proactive-agent-tasks.md`。

## 構成

| 置き場 | 中身 | 設計のどれ |
|---|---|---|
| `slack/manifest.json` | Slack アプリ | コード1 |
| `hermes/home/config.yaml` | Hermes 設定(道具の制限、標準記憶と会話検索の停止、スレッドは人ごと) | コード2 |
| `bin/parataro`, `bin/status.py` | セットアップ、起動、全体停止・再開、稼働確認、許可リスト | コード3 |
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
bin/parataro start     # 前景で起動(Ctrl+C で止まる)
bin/parataro status    # 稼働確認
bin/parataro stop      # 全体停止(投稿・起床を止める)。resume で戻す
bin/parataro test      # 単体テスト
```

- `run/home` は普段の `~/.hermes` とは別の Hermes ホーム。文書とプラグインはリポジトリへのリンクなので、直せば次のセッションから効く(プラグインのコードは再起動で効く)。
- 応答する場は `run/home/.env` の `SLACK_ALLOWED_CHANNELS`(既定は #bot_test)。DM は許可リストの人なら誰でも。
- モデルは `PARATARO_MODEL_BASE_URL`(既定は手元のプロキシ `127.0.0.1:10100`)。`config.yaml` の `model.default` で変える。
- 管理コマンドを使える人は `PARATARO_ADMINS`(カンマ区切りの Slack ID)。それ以外の人は `/new` と `/stop` だけ。

## 未実装・後回し

- コード9(検索基盤): Mac では `bin/parataro tunnel` で NAS の lake-mcp につなぐ(NAS の sshd が TCP 転送を禁じているため、ssh の標準入出力で中継)。トークンは ask bot の lake-mcp と同じものを `run/home/.env` の `LAKE_MCP_TOKEN` に置いた。返る範囲: Slack(番号付きチャンネルだけ。ask bot の strict モード)、Google Drive、Google Docs。Forms と Gmail は入っていない。試験版で Slack の範囲を広げるには、試験版用の lake-mcp を `ASK_BOT_SLACK_SOURCE_MODE=cite-only` か別設定で立てる必要がある(ask bot 自身は変えない)。
- コード10(Google カレンダー): Bot 用 Google アカウント待ち。
- NAS へのデプロイ(compose)と負荷試験: Mac で動きを確かめてから。
