"""Canvas に書く振る舞い設定の読み取り。純粋関数だけ(標準ライブラリのみ)。

書き方(例):
    ## parataro の設定
    - 組織外への共有: 承認
    - 承認なしで共有してよい相手: partner.example.com, friend@example.org
    - 完全削除: 禁止
    - シェル: 使わない
    - 作業フォルダ: https://drive.google.com/drive/folders/XXXX

人が直すものなので解釈は寛容にする: 節名に「parataro」と「設定」を含む見出しがあれば
その節だけ、なければ全文を走査し、「- キー: 値」(箇条書き記号とコロンは任意)の行から
既知のキーだけを拾う。知らないキー・知らない値・壊れた行は黙って既定に戻す。
"""

from __future__ import annotations

import re

# facts["settings"] に入るキー -> Canvas に書くラベル -> 既定値
KEYS = {
    "external_share": ("組織外への共有", "承認"),      # 承認 / そのまま / 禁止
    "share_without_approval": ("承認なしで共有してよい相手", ""),  # カンマ区切りのメール/ドメイン
    "full_delete": ("完全削除", "承認"),               # 承認 / 禁止
    "shell": ("シェル", "使う"),                        # 使う / 使わない
    "work_folder": ("作業フォルダ", ""),                # Drive フォルダの URL か ID
}
DEFAULTS = {k: v for k, (_, v) in KEYS.items()}
_LABEL_TO_KEY = {label: key for key, (label, _d) in KEYS.items()}
_ENUM_KEYS = {"external_share", "full_delete", "shell"}  # 値が選び択いのキーは、後書きのコメントを切り落とす

_HEADING_RE = re.compile(r"^#{1,6}\s+")
_LINE_RE = re.compile(r"^[\s>*-]*\s*([^:：\s][^:：]*?)\s*[:：]\s*(.*?)\s*$")
_LIST_SPLIT_RE = re.compile(r"[,、，\n]")
_DRIVE_ID_RE = re.compile(r"/folders/([-\w]+)|[-\w]{20,}")


def _settings_lines(text: str) -> list[str]:
    """「parataro…設定」の見出しがあればその節、なければ全文の行を返す。"""
    lines = text.splitlines()
    start = None
    for i, line in enumerate(lines):
        if _HEADING_RE.match(line):
            if start is not None:
                return lines[start:i]  # 設定の節は次の見出しで終わり(中に見出しがあっても打ち切る)
            if "parataro" in line and "設定" in line:
                start = i + 1
    return lines[start:] if start is not None else lines


def parse(canvas_text: str | None) -> dict:
    """Canvas 本文から設定を取り出す。見つかったキーだけを持つ dict(既定値は入れない)。"""
    out: dict = {}
    for line in _settings_lines(canvas_text or ""):
        m = _LINE_RE.match(line)
        if not m:
            continue
        key = _LABEL_TO_KEY.get(m.group(1).strip())
        value = m.group(2).strip()
        value = re.split(r"\s+#", value, maxsplit=1)[0].strip()  # 「値   # コメント」の後書きを落とす
        if key is None or not value or value.startswith("#"):
            continue
        if key in _ENUM_KEYS:  # 「禁止 (推奨)」のような書き方でも「禁止」として読む
            value = re.split(r"[\s(（]", value, maxsplit=1)[0]
        out[key] = value
    return out


def effective(personal_text: str | None, space_text: str | None) -> dict:
    """個人と Space の Canvas 本文から有効な設定を作る。キーごとに Space が勝つ。"""
    merged = dict(DEFAULTS)
    merged.update(parse(personal_text))
    merged.update(parse(space_text))
    return merged


def allowlist(settings: dict) -> list[str]:
    """承認なしで共有してよい相手の一覧(小文字化済み)。"""
    raw = settings.get("share_without_approval") or ""
    return [x.strip().lower() for x in _LIST_SPLIT_RE.split(raw) if x.strip()]


def is_allowlisted(target: str, entries: list[str]) -> bool:
    """「x@example.com」「example.com」「ドメイン example.com」「パブリック」の表示名を照合する。"""
    t = target.strip().lower()
    if not t or t == "パブリック":
        return False  # 公開共有に寛容リストは効かない
    t = t.removeprefix("ドメイン").strip()
    candidate = t.partition("@")[2] if "@" in t else t  # メールならドメイン部、そのままなら全体
    for e in entries:
        e = e.removeprefix("ドメイン").strip()
        if "@" in e:
            if t == e:
                return True
        elif candidate and (candidate == e or candidate.endswith("." + e)):
            return True
    return False


def work_folder_id(value: str | None) -> str | None:
    """作業フォルダの値(URL か ID)からフォルダ ID を取り出す。取れなければ None。"""
    if not value:
        return None
    m = _DRIVE_ID_RE.search(value)
    return m.group(1) or m.group(0) if m else None
