---
name: parataro-walica
description: 割り勘の精算(誰が誰にいくら払うか)を Walica で計算し、共有 URL を渡す。割り勘、立替、精算、「誰が誰にいくら」、Walica を頼まれたときに使う。
---

# 割り勘(Walica)

シェルの `walica` コマンドで Walica(walica.jp)のグループを作り、立替を記録して精算結果を出す。暗算や自前の計算で済ませず、Walica に記録して URL を残す(あとから本人たちが見直し・修正できるように)。

## 流れ

1. スレッドの投稿から、立替を1件ずつ拾う: 払った人・品目・金額・対象外の人(「〇〇は飲んでない」など)。前の投稿は `parataro_thread_read` で読む。
2. メンバーの名前をそろえる。表記ゆれ(ひらがな/カタカナ/ローマ字、「くん」「さん」の有無)は同じ人にまとめる。本人たちに綴りをそろえさせない。人数や誰がいるか分からないときだけ聞く。
3. グループを作る: `walica create --name "<何の割り勘か>" --members A,B,C` → `group_id` と `url` が返る。
4. 立替を記録する。
   - 全員で均等: `walica pay <group> --payer A --item "お酒" --price 2500`
   - 一部の人だけで均等: `--among A,C`(対象外の人を除く)
   - 金額を一人ずつ: `--debtor A:300 --debtor C:500`(`--among` より優先)
5. `walica settle <group>` で「誰 -> 誰: 金額」を出す。必要なら `walica balance` / `walica expence` も。
6. 返事は短く: 精算結果の行、読み取った立替の一覧(払った人・品目・金額・対象)、Walica の URL。読み違いがあれば言ってもらう。

## 直すとき

- 既存のグループは URL か group_id で操作できる(`walica show` / `walica payments`)。
- 間違った立替は `walica payments` で payment_id を見て `walica delete-payment <group> <payment_id>`、記録し直してから `settle` を出し直す。
- メンバーを足す: `walica add-member <group> --name D`。

## 注意

- Walica の URL を知っている人は誰でも読み書きできる。URL はその割り勘の場(スレッド)にだけ貼り、ほかの場に出さない。
- 自分たちのグループの操作にだけ使う。他人のグループを探したり集めたりしない(Walica の利用規約)。
- API は起動が遅いことがある(最大60秒待つ)。エラーなら1回だけやり直し、だめなら手で計算した結果に「Walica に記録できませんでした」と添えて返す。
- 金額は円の整数で記録する。端数は Walica が1円単位で配る。
