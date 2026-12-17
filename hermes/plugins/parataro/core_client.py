"""parataro-core への Unix ソケットクライアント。読み取り専用の6道具だけを委譲する。"""

from __future__ import annotations

import http.client
import json
import os
import socket

DEFAULT_SOCKET = "/run/parataro-core/core.sock"

READ_TOOLS = frozenset({
    "parataro_canvas_read",
    "parataro_delivery_prefs",
    "parataro_thread_read",
    "parataro_timer_list",
    "parataro_user_email",
    "parataro_my_records",
})


class CoreError(Exception):
    """parataro-core へ届かない・失敗した(呼び出し側は Python 実装へ戻す)。"""


def socket_path() -> str:
    return os.environ.get("PARATARO_CORE_SOCKET") or DEFAULT_SOCKET


def enabled(tool_name: str) -> bool:
    """PARATARO_CORE_TOOLS が空なら常に False。'read' は読み取り6道具すべて。"""
    raw = os.environ.get("PARATARO_CORE_TOOLS", "")
    if not raw.strip() or tool_name not in READ_TOOLS:
        return False
    names = {name.strip() for name in raw.split(",") if name.strip()}
    return "read" in names or tool_name in names


def context_dict(ctx, session_id: str | None) -> dict | None:
    """RunContext を Go の CallContext の JSON キーに合わせて直列化する。"""
    if ctx is None:
        return None
    return {
        "session_id": session_id or "",
        "kind": ctx.kind,
        "requester": ctx.requester,
        "chat_id": ctx.chat_id,
        "space": ctx.space,
        "thread_ts": ctx.thread_ts,
        "viewing": ctx.viewing,
        "personal_canvas_owner": ctx.personal_canvas_owner,
        "space_canvas_of": ctx.space_canvas_of,
        "can_post_to_space": bool(ctx.can_post_to_space),
        "readable_canvas_ids": sorted(ctx.readable_canvas_ids or ()),
    }


class _UnixConnection(http.client.HTTPConnection):
    def __init__(self, path: str, timeout: float):
        super().__init__("localhost", timeout=timeout)
        self._path = path

    def connect(self) -> None:
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            sock.settimeout(self.timeout)
            sock.connect(self._path)
        except OSError:
            sock.close()
            raise
        self.sock = sock


def call_tool(tool: str, args: dict, ctx_dict: dict | None, timeout: float = 95.0) -> dict:
    try:
        payload = json.dumps({"tool": tool, "args": args or {}, "context": ctx_dict}).encode("utf-8")
    except (TypeError, ValueError):
        raise CoreError("invalid request JSON") from None
    conn = _UnixConnection(socket_path(), timeout)
    try:
        conn.request("POST", "/tool", body=payload,
                     headers={"Content-Type": "application/json", "Connection": "close"})
        resp = conn.getresponse()
        status = resp.status
        raw = resp.read()
    except (socket.timeout, TimeoutError):
        raise CoreError("timeout") from None
    except OSError as e:
        raise CoreError(f"socket error: {e.strerror or e.__class__.__name__}") from None
    except http.client.HTTPException as e:
        raise CoreError(f"http error: {e.__class__.__name__}") from None
    finally:
        conn.close()
    if status != 200:
        raise CoreError(f"HTTP {status}")
    try:
        result = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        raise CoreError("invalid JSON") from None
    if not isinstance(result, dict) or not isinstance(result.get("ok"), bool):
        raise CoreError("invalid JSON response")
    return result
