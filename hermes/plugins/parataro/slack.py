"""Slack Web API の薄い呼び出し(標準ライブラリのみ)。トークンはログにも結果にも出さない。"""

from __future__ import annotations

import json
import os
import time
import urllib.error
import urllib.parse
import urllib.request


class SlackError(RuntimeError):
    def __init__(self, method: str, error: str):
        super().__init__(f"{method}: {error}")
        self.method, self.error = method, error


def call(method: str, *, form: bool = False, timeout: float = 20, retries: int = 2, **params) -> dict:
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
    for attempt in range(retries + 1):
        req = urllib.request.Request(f"https://slack.com/api/{method}", data=data, method="POST",
                                     headers={"Authorization": f"Bearer {token}", "Content-Type": ctype})
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                body = json.loads(resp.read())
        except urllib.error.HTTPError as e:
            if e.code == 429 and attempt < retries:
                time.sleep(int(e.headers.get("Retry-After", "2")))
                continue
            raise SlackError(method, f"http_{e.code}") from None
        if body.get("ok"):
            return body
        if body.get("error") == "ratelimited" and attempt < retries:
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


def is_member(channel: str, user: str, *, deadline: float | None = None) -> bool:
    cursor = None
    while True:
        options = {}
        if deadline is not None:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError("Slack membership lookup deadline")
            options = {"timeout": min(2, remaining), "retries": 0}
        r = call("conversations.members", form=True, channel=channel, limit=200, cursor=cursor, **options)
        if user in r.get("members", []):
            return True
        next_cursor = (r.get("response_metadata") or {}).get("next_cursor")
        if not next_cursor or next_cursor == cursor:
            return False
        cursor = next_cursor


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
    return replies_page(channel, ts, limit).get("messages", [])


def replies_page(channel: str, ts: str, limit: int = 100, *, cursor=None,
                 timeout: float = 20, retries: int = 2) -> dict:
    return call("conversations.replies", form=True, channel=channel, ts=ts, limit=limit, cursor=cursor,
                timeout=timeout, retries=retries)


def canvas_content(canvas_id: str) -> str:
    return call("canvases.getContent", canvas_id=canvas_id, content_type="markdown").get("content", "")


def file_info(file_id: str) -> dict:
    """files.info(files:read が要る)。共有先は channels/groups/ims と shares。"""
    return call("files.info", form=True, file=file_id).get("file") or {}


def file_meta(file_id: str) -> dict:
    return file_info(file_id)


# ダウンロードにトークンを送ってよいホスト(files.slack.com、Enterprise Grid の *.slack.com、
# 旧式の *.slack-files.com)。これ以外への送信はトークン流出になる。
_CDN_EXACT = {"slack.com", "slack-files.com"}
_CDN_SUFFIX = (".slack.com", ".slack-files.com")


def _slack_host(url: str) -> bool:
    try:
        p = urllib.parse.urlparse(url)
    except ValueError:
        return False
    host = (p.hostname or "").lower().rstrip(".")
    return p.scheme == "https" and (
        host in _CDN_EXACT or host.endswith(_CDN_SUFFIX))


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *a, **kw):
        return None


_opener = urllib.request.build_opener(_NoRedirect)  # テストで差し替える


def download(url: str, max_bytes: int) -> bytes:
    """Slack CDN から Bot トークン付きで落とす。トークンは _CDN_* 以外のホストへ
    絶対に送らず、ログにも返り値にも出さない。"""
    token = os.environ.get("SLACK_BOT_TOKEN", "")
    if not token:
        raise SlackError("download", "no_token")
    if not _slack_host(url):
        raise SlackError("download", "blocked_host")
    for _ in range(4):  # 3 リダイレクトまで(Enterprise Grid は CDN へ飛ぶ)
        req = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}",
                                                   "User-Agent": "parataro/1.0"})
        try:
            with _opener.open(req, timeout=30) as resp:
                if "text/html" in resp.headers.get("Content-Type", ""):
                    raise SlackError("download", "html_response")  # ログイン画面等をファイルにしない
                out = bytearray()
                while True:
                    chunk = resp.read(65536)
                    if not chunk:
                        break
                    out += chunk
                    if len(out) > max_bytes:
                        raise SlackError("download", "too_large")
                return bytes(out)
        except urllib.error.HTTPError as e:
            if e.code in (301, 302, 303, 307, 308):
                target = urllib.parse.urljoin(url, e.headers.get("Location", ""))
                if not _slack_host(target):
                    raise SlackError("download", "blocked_redirect") from None
                url = target
                continue
            raise SlackError("download", f"http_{e.code}") from None
    raise SlackError("download", "redirects")
