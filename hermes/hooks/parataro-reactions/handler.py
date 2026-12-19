"""リアクションの事実を記録する。分類はしない(Bot が文脈から読む)。"""

import http.client
import json
import logging
import os
import socket
import sqlite3
import time

from hermes_constants import get_hermes_home

log = logging.getLogger("parataro")
DEFAULT_SOCKET = "/run/parataro-core/core.sock"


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


def _rpc_enabled() -> bool:
    raw = os.environ.get("PARATARO_CORE_RPCS", "")
    if not raw.strip():
        return False
    names = {name.strip() for name in raw.split(",") if name.strip()}
    return bool(names & {"all", "reaction", "record_reaction"})


def _record_reaction_rpc(event_type: str, context: dict) -> None:
    try:
        body = json.dumps({
            "op": "record_reaction",
            "args": {
                "channel": context.get("channel_id"),
                "ts": context.get("message_ts"),
                "user_id": context.get("user_id") or "",
                "reaction": context.get("reaction") or "",
                "added": event_type == "reaction:added",
            },
            "context": None,
        }).encode("utf-8")
        path = os.environ.get("PARATARO_CORE_SOCKET") or DEFAULT_SOCKET
        conn = _UnixConnection(path, 10.0)
        try:
            conn.request("POST", "/rpc", body=body,
                         headers={"Content-Type": "application/json", "Connection": "close"})
            resp = conn.getresponse()
            status = resp.status
            raw = resp.read()
        finally:
            conn.close()
    except Exception as e:
        log.warning("parataro: rpc record_reaction failed (%s)", e.__class__.__name__)
        return
    if status != 200:
        log.warning("parataro: rpc record_reaction failed (HTTP %s)", status)
        return
    try:
        result = json.loads(raw.decode("utf-8"))
    except Exception:
        log.warning("parataro: rpc record_reaction failed (invalid JSON)")
        return
    if not isinstance(result, dict) or result.get("ok") is not True:
        log.warning("parataro: rpc record_reaction failed (ok=false)")


def handle(event_type: str, context: dict):
    if _rpc_enabled():
        channel, ts = context.get("channel_id"), context.get("message_ts")
        if not channel or not ts:
            return
        _record_reaction_rpc(event_type, context)
        return
    db = get_hermes_home() / "plugin-data" / "parataro" / "data.db"
    if not db.exists():
        return
    channel, ts = context.get("channel_id"), context.get("message_ts")
    if not channel or not ts:
        return
    con = sqlite3.connect(str(db), timeout=10)
    try:
        watched = con.execute(
            "SELECT 1 FROM posts WHERE channel=? AND ts=? UNION SELECT 1 FROM patrols WHERE space=?",
            (channel, ts, channel)).fetchone()
        if watched:
            con.execute("INSERT INTO reactions(channel,ts,user,reaction,added,at) VALUES(?,?,?,?,?,?)",
                        (channel, ts, context.get("user_id"), context.get("reaction"),
                         int(event_type == "reaction:added"), time.time()))
            con.commit()
    finally:
        con.close()
