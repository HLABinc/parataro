"""コード4: 実行コンテキストの確定。モデルが動き出す前に、依頼者・Space・場の種類・読ませる Canvas を決める。

純粋関数だけを置く(Slack や Hermes に依存しない)。読む Canvas の決定はここだけで行い、
Canvas の道具はこの結果にない ID を返さない(c)。
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field

# Slack の会話 ID の頭文字。C=チャンネル(公開/非公開とも)、G=古い非公開チャンネルやグループ DM、D=DM。
_VIEWING_RE = re.compile(r"^\[Slack app context: user is viewing channel ([A-Z0-9]+)\]")

DM = "dm"
PUBLIC = "public_channel"
PRIVATE = "private_channel"
GROUP_DM = "group_dm"
SPLIT_VIEW = "split_view"
SCHEDULED = "scheduled"  # 依頼者のいない自発実行(見回り)


@dataclass(frozen=True)
class RunContext:
    kind: str
    requester: str | None  # Slack が通知した発言者。自発実行なら None
    space: str | None  # 投稿・CoC の対象になる会話 ID。DM なら None
    chat_id: str | None = None  # 実際の会話 ID(DM でも入る。添付の掃除の場の区別に使う)
    thread_ts: str | None = None
    viewing: str | None = None  # split view で開いているチャンネル(ラベルのみ)
    personal_canvas_owner: str | None = None  # 個人 Canvas を読ませる本人
    space_canvas_of: str | None = None  # Space Canvas を読ませる会話 ID
    can_post_to_space: bool = False
    readable_canvas_ids: frozenset[str] = field(default_factory=frozenset)

    def to_dict(self) -> dict:
        return {
            "kind": self.kind, "requester": self.requester, "space": self.space,
            "chat_id": self.chat_id, "thread_ts": self.thread_ts, "viewing": self.viewing,
            "personal_canvas_owner": self.personal_canvas_owner,
            "space_canvas_of": self.space_canvas_of,
            "can_post_to_space": self.can_post_to_space,
        }


def viewing_channel(text: str | None) -> str | None:
    """Hermes の Slack アダプタが split view のときだけ先頭に付けるラベルから、開いているチャンネルを取り出す。"""
    m = _VIEWING_RE.match(text or "")
    return m.group(1) if m else None


def classify(chat_id: str, chat_type: str, channel_info: dict | None) -> str:
    """Slack の会話情報から場の種類を決める。情報が取れないときは最も狭い扱い(非公開)にする。"""
    if chat_type == "dm" and chat_id.startswith("D"):
        return DM
    info = channel_info or {}
    if info.get("is_im"):
        return DM
    if info.get("is_mpim"):
        return GROUP_DM
    if info.get("is_private") is False and info.get("is_channel", True):
        return PUBLIC
    return PRIVATE


def resolve(
    *, chat_id: str, chat_type: str, user_id: str | None, thread_id: str | None,
    message_text: str | None, channel_info: dict | None, scheduled: bool,
    viewing_is_member: bool = False,
) -> RunContext:
    """場の種類ごとに読ませるものを決める(Duplex)。

    - DM: 依頼者の個人 Canvas のみ。split view なら、開いているチャンネルのメンバーである限りその CoC も読む。
      ただし split view からの投稿と CoC の変更はさせない。
    - Space: 依頼者の個人 Canvas と、その Space の CoC。
    - 自発実行: Space の CoC のみ。
    本文中のメンションや宛先は依頼者にしない。依頼者は Slack が通知した発言者(user_id)だけ。
    """
    if scheduled:
        if not chat_id:
            raise ValueError("scheduled run without a space")
        kind = classify(chat_id, "group", channel_info)
        if kind == DM:
            raise ValueError("scheduled run cannot target a DM as a space")
        return RunContext(kind=SCHEDULED, requester=None, space=chat_id, chat_id=chat_id,
                          thread_ts=thread_id, space_canvas_of=chat_id, can_post_to_space=True)
    if not user_id:
        raise ValueError("message without a requester")
    kind = classify(chat_id, chat_type, channel_info)
    if kind == DM:
        viewing = viewing_channel(message_text)
        if viewing:
            return RunContext(kind=SPLIT_VIEW, requester=user_id, space=None, chat_id=chat_id,
                              thread_ts=thread_id, viewing=viewing, personal_canvas_owner=user_id,
                              space_canvas_of=viewing if viewing_is_member else None)
        return RunContext(kind=DM, requester=user_id, space=None, chat_id=chat_id,
                          thread_ts=thread_id, personal_canvas_owner=user_id)
    return RunContext(kind=kind, requester=user_id, space=chat_id, chat_id=chat_id,
                      thread_ts=thread_id, personal_canvas_owner=user_id,
                      space_canvas_of=chat_id, can_post_to_space=True)


def with_canvases(ctx: RunContext, personal: str | None, space: str | None) -> RunContext:
    ids = frozenset(i for i in (personal if ctx.personal_canvas_owner else None,
                                space if ctx.space_canvas_of else None) if i)
    return RunContext(**{**ctx.__dict__, "readable_canvas_ids": ids})


def section(markdown: str, heading: str) -> str:
    """Markdown から指定した見出しの節だけを切り出す。同じか上の階層の次の見出しまで。なければ空文字。"""
    lines = markdown.splitlines()
    start = level = None
    for i, line in enumerate(lines):
        m = re.match(r"^(#{1,6})\s+(.*?)\s*$", line)
        if not m:
            continue
        if start is None:
            if m.group(2).strip() == heading:
                start, level = i, len(m.group(1))
        elif len(m.group(1)) <= level:
            return "\n".join(lines[start:i]).strip()
    return "\n".join(lines[start:]).strip() if start is not None else ""
