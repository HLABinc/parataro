"""parataro-core への Unix ソケットクライアント。読み取り6道具と書き込み8道具を委譲する。"""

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

WRITE_TOOLS = frozenset({
    "parataro_canvas_create",
    "parataro_canvas_write",
    "parataro_post",
    "parataro_post_edit",
    "parataro_post_delete",
    "parataro_react",
    "parataro_note",
    "parataro_file_fetch",
})

RPC_GROUPS = {
    "cron": frozenset({"patrol_get", "patrol_delete", "patrol_upsert",
                       "timer_insert", "timer_check_cancel", "timer_delete"}),
    "audit": frozenset({"add_tool", "add_usage"}),
    "reaction": frozenset({"record_reaction"}),
    "jev": frozenset({"jev_check"}),
    "run": frozenset({"resolve_run", "begin_run", "record_replies"}),
}


class CoreError(Exception):
    """parataro-core へ届かない・失敗した(読み取りは Python へ戻し、書き込みは再実行せずエラー)。"""


def socket_path() -> str:
    return os.environ.get("PARATARO_CORE_SOCKET") or DEFAULT_SOCKET


def is_write_tool(name: str) -> bool:
    return name in WRITE_TOOLS


def enabled(tool_name: str) -> bool:
    """PARATARO_CORE_TOOLS が空なら常に False。'read'/'write'/'all' か道具名の列挙。"""
    raw = os.environ.get("PARATARO_CORE_TOOLS", "")
    if not raw.strip() or (tool_name not in READ_TOOLS and tool_name not in WRITE_TOOLS):
        return False
    names = {name.strip() for name in raw.split(",") if name.strip()}
    if "all" in names:
        return True
    if "read" in names and tool_name in READ_TOOLS:
        return True
    if "write" in names and tool_name in WRITE_TOOLS:
        return True
    return tool_name in names


def rpc_enabled(target: str) -> bool:
    """PARATARO_CORE_RPCS が空なら常に False。op は op 名・所属グループ名・all で有効。
    グループ名はグループ指定・all・所属 op 全列挙のときだけ有効。"""
    raw = os.environ.get("PARATARO_CORE_RPCS", "")
    if not raw.strip():
        return False
    names = {name.strip() for name in raw.split(",") if name.strip()}
    if "all" in names:
        return target in RPC_GROUPS or any(target in ops for ops in RPC_GROUPS.values())
    if target in RPC_GROUPS:
        return target in names or RPC_GROUPS[target] <= names
    for group, ops in RPC_GROUPS.items():
        if target in ops:
            return group in names or target in names
    return False


def context_dict(ctx, session_id: str | None, run_id: str = "", trigger: str = "") -> dict | None:
    """RunContext と実行メタを Go の CallContext の JSON キーに合わせて直列化する。"""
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
        "run_id": run_id or "",
        "trigger": trigger or "",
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


def _post(path: str, body: dict, timeout: float) -> dict:
    try:
        payload = json.dumps(body).encode("utf-8")
    except (TypeError, ValueError):
        raise CoreError("invalid request JSON") from None
    conn = _UnixConnection(socket_path(), timeout)
    try:
        conn.request("POST", path, body=payload,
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


def call_tool(tool: str, args: dict, ctx_dict: dict | None, timeout: float = 95.0) -> dict:
    return _post("/tool", {"tool": tool, "args": args or {}, "context": ctx_dict}, timeout)


def call_rpc(op: str, args: dict | None = None, ctx: dict | None = None, timeout: float = 30.0) -> dict:
    return _post("/rpc", {"op": op, "args": args or {}, "context": ctx}, timeout)
