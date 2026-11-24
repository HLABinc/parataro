"""Slack Web API の薄い呼び出し(標準ライブラリのみ)。トークンはログにも結果にも出さない。"""

from __future__ import annotations

import json
import os
import time
import urllib.parse
import urllib.request


class SlackError(RuntimeError):
    def __init__(self, method: str, error: str):
        super().__init__(f"{method}: {error}")
        self.method, self.error = method, error


def call(method: str, *, form: bool = False, **params) -> dict:
    token = os.environ.get("SLACK_BOT_TOKEN", "")
    if not token:
        raise SlackError(method, "no_token")
    params = {k: v for k, v in params.items() if v is not None}
    if form:  # GET 系の一部は form でしか受けない
        data = urllib.parse.urlencode(params).encode()
        ctype = "application/x-www-form-urlencoded"
    else:
        data = json.dumps(params).encode()
        ctype = "application/json; charset=utf-8"
    for attempt in range(3):
        req = urllib.request.Request(f"https://slack.com/api/{method}", data=data, method="POST",
                                     headers={"Authorization": f"Bearer {token}", "Content-Type": ctype})
        try:
            with urllib.request.urlopen(req, timeout=20) as resp:
                body = json.loads(resp.read())
        except urllib.error.HTTPError as e:
            if e.code == 429 and attempt < 2:
                time.sleep(int(e.headers.get("Retry-After", "2")))
                continue
            raise SlackError(method, f"http_{e.code}") from None
        if body.get("ok"):
            return body
        if body.get("error") == "ratelimited" and attempt < 2:
            time.sleep(2)
            continue
        raise SlackError(method, str(body.get("error")))
    raise SlackError(method, "ratelimited")


_info_cache: dict[str, tuple[float, dict]] = {}


def channel_info(channel: str) -> dict:
    hit = _info_cache.get(channel)
    if hit and time.time() - hit[0] < 300:
        return hit[1]
    info = call("conversations.info", form=True, channel=channel)["channel"]
    _info_cache[channel] = (time.time(), info)
    return info


def user_email(user: str) -> str | None:
    """依頼者のメール(カレンダー招待用)。users:read.email がなければ None。"""
    hit = _info_cache.get("u:" + user)
    if hit and time.time() - hit[0] < 300:
        return hit[1].get("email")
    try:
        profile = call("users.info", form=True, user=user)["user"].get("profile") or {}
    except SlackError:
        profile = {}
    _info_cache["u:" + user] = (time.time(), profile)
    return profile.get("email")


def is_member(channel: str, user: str) -> bool:
    cursor = None
    while True:
        r = call("conversations.members", form=True, channel=channel, limit=500, cursor=cursor)
        if user in r.get("members", []):
            return True
        cursor = (r.get("response_metadata") or {}).get("next_cursor")
        if not cursor:
            return False


def members(channel: str) -> list[str]:
    out, cursor = [], None
    while True:
        r = call("conversations.members", form=True, channel=channel, limit=500, cursor=cursor)
        out += r.get("members", [])
        cursor = (r.get("response_metadata") or {}).get("next_cursor")
        if not cursor:
            return out


def workspace_humans() -> list[str]:
    out, cursor = [], None
    while True:
        r = call("users.list", form=True, limit=200, cursor=cursor)
        out += [u["id"] for u in r.get("members", [])
                if not u.get("deleted") and not u.get("is_bot") and u["id"] != "USLACKBOT"]
        cursor = (r.get("response_metadata") or {}).get("next_cursor")
        if not cursor:
            return out


def history_since(channel: str, oldest: str, limit: int = 100) -> list[dict]:
    return call("conversations.history", form=True, channel=channel, oldest=oldest, limit=limit).get("messages", [])


def replies(channel: str, ts: str, limit: int = 100) -> list[dict]:
    return call("conversations.replies", form=True, channel=channel, ts=ts, limit=limit).get("messages", [])


def canvas_content(canvas_id: str) -> str:
    return call("canvases.getContent", canvas_id=canvas_id, content_type="markdown").get("content", "")


def file_meta(file_id: str) -> dict:
    return call("files.info", form=True, file=file_id).get("file", {})
