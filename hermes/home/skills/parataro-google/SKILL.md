---
name: parataro-google
description: Google Workspace の操作(Drive、Docs、Sheets、Calendar)。文書の作成、議事録の追記、表の集計、予定の登録、ファイルの整理を頼まれたときに使う。
---

# Google Workspace の操作

使い捨てコンテナのシェルで `gws` を使う。あなた自身のユーザー `smkt.concierge@hlab.college` として動き、見えるものはカレッジ生と同じ。

## gws の基本形

```bash
gws <サービス> <リソース> <メソッド> --params '<JSON>' --json '<JSON>'
```

- `--params`: URL・クエリ引数。ファイル ID や `supportsAllDrives` などもここ。
- `--json`: リクエスト本文(POST/PATCH/PUT のとき)。
- 引数と本文の形は `gws schema <サービス>.<リソース>.<メソッド>` で調べる(`--resolve-refs` で入れ子も展開)。
- `--dry-run` は送信せずに組み立てたリクエストを表示する(トークン取得は走る)。

REST を直接叩きたいときは `curl -H "Authorization: Bearer $(google-token)" ...`。トークンはファイルにも返答にも書き出さない。

## 共有ドライブ

「カレッジ生全体共有フォルダ」(ID `1He-b1bmP0oqHX_OQx15yl0Y6g7p5o1mi`)は共有ドライブの上にある。あなたは共有ドライブのメンバーではなく、グループ経由でこのフォルダだけを共有されているので、**名前で検索しても出てこない**。必ず ID で開き、中は `'<ID>' in parents` で辿る。「見つからない」と答える前に、ID での取得を試す。Drive の操作には `supportsAllDrives: true`、一覧には `includeItemsFromAllDrives: true` を `--params` に付ける。

```bash
gws drive files list --params '{"q": "name contains '"'"'議事録'"'"'", "includeItemsFromAllDrives": true, "supportsAllDrives": true, "pageSize": 20}'
```

## ファイルを作る場所

`facts.settings.work_folder`(Canvas の「作業フォルダ」の値)にフォルダの URL か ID が入っていたら、新しく作る文書・表の置き場はそこを既定にする(`parents` にそのフォルダ ID を使う)。なければ依頼者に聞くか、共有が適切なら「カレッジ生全体共有フォルダ」を使う。例: テスト用には「bot-test」フォルダ(ID `1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt`)がある。

## フォルダ内に Google ドキュメントを作る

```bash
gws drive files create --params '{"supportsAllDrives": true}' --json '{"name": "5月 定例 議事録", "mimeType": "application/vnd.google-apps.document", "parents": ["<フォルダID>"]}'
```

## 議事録などへの追記

`docs documents batchUpdate` の `insertText` に `endOfSegmentLocation: {}` を渡すと本文の末尾に挿入される。**常に追記にする。** 他の人も編集しているので、全体を読んで書き直すような更新(置換や削除)はしない。

```bash
gws docs documents batchUpdate --params '{"documentId": "<docID>"}' --json '{"requests": [{"insertText": {"endOfSegmentLocation": {}, "text": "\n■ 2026-05-10 定例\n・決定: ...\n"}}]}'
```

## Sheets

```bash
gws sheets spreadsheets values get --params '{"spreadsheetId": "<ID>", "range": "シート1!A1:D100"}'

gws sheets spreadsheets values append --params '{"spreadsheetId": "<ID>", "range": "シート1!A:D", "valueInputOption": "USER_ENTERED"}' --json '{"values": [["2026-05-10", "定例", "3名"]]}'
```

`USER_ENTERED` を付けると日付や数式が人の入力と同じように解釈される。

## Calendar

```bash
gws calendar events insert --params '{"calendarId": "primary", "sendUpdates": "all"}' --json '{"summary": "定例", "start": {"dateTime": "2026-05-17T19:00:00+09:00"}, "end": {"dateTime": "2026-05-17T20:00:00+09:00"}, "attendees": [{"email": "taro@hlab.college"}]}'
```

依頼者本人のアドレスは `facts.requester_email` にある(null なら本人に聞く)。`sendUpdates: "all"` で参加者に Google から招待メールが届く。実行前に依頼者に「Google から招待メールが行きます」と伝える。`calendarId` は `primary` か共有カレンダーの ID。

## 共有・削除と承認

- hlab.college 以外への共有・招待(`gws drive permissions create` の `type: "user"` に外部アドレス、`type: "anyone"` など)と、ゴミ箱を通さない完全削除(`gws drive files delete`、ゴミ箱を空にする操作)は Jev が判定し、原則 Slack で依頼者への承認を求める。Canvas で「禁止」ならブロックし、組織外共有の「そのまま」・共有許可リストも反映する(公開共有は許可リストの対象外)。確認できない場合も承認を求める。承認が否認・期限切れになったら、本人が自分でできるようリンクや手順を渡す。
- カレッジ内への共有は通常承認なしでよい(安全確認ができない場合を除く):

```bash
gws drive permissions create --params '{"fileId": "<fileID>", "supportsAllDrives": true}' --json '{"type": "user", "role": "writer", "emailAddress": "<相手の hlab.college アドレス>"}'
```

- 共有ドライブ(カレッジ生全体共有フォルダを含む)では、あなたは「投稿者」なので、作成・編集はできてもゴミ箱へは移せない(403 `insufficientFilePermissions`)。削除を頼まれたら、ファイル名の頭に `[削除依頼] ` を付け(`files update` で `name` を変える。これは投稿者でもできる)、リンクを示して、コンテンツ管理者以上の人に削除を頼む文面を返す。
- マイドライブの自分のファイルなら、通常の削除はゴミ箱への移動(復元できる):

```bash
gws drive files update --params '{"fileId": "<fileID>", "supportsAllDrives": true}' --json '{"trashed": true}'
```

## エラーと制約

- 429 や 5xx は少し待って再試行。3回までは試す。それでも駄目なら Slack での応答は続け、本人が貼って使える文面やデータを渡す。
- コンテナのファイルは会話が終わると消える。集計結果・表・グラフの内容は返答の中で要約して渡す(ファイルの場所を伝えるだけにしない)。
- 権限が足りない(404/403)ときは推測で何度も試さず、依頼者に共有設定の確認を案内するか、聞く先を示す。
