"""コード6・7・11・12 の状態を1つの SQLite に置く。Canvas の本文とトークンは保存しない。"""

from __future__ import annotations

import json
import sqlite3
import threading
import time
from pathlib import Path

SCHEMA = """
CREATE TABLE IF NOT EXISTS runs (
  id TEXT PRIMARY KEY,           -- Hermes の session_id + turn 開始時刻
  started_at REAL NOT NULL,
  trigger TEXT NOT NULL,         -- message | patrol | timer
  kind TEXT, space TEXT, requester TEXT, thread_ts TEXT,
  canvases TEXT,                 -- [{"id":..,"role":"personal|space","updated":..}]
  tools TEXT DEFAULT '[]',       -- 呼ばれた道具の名前の列
  tokens_in INTEGER DEFAULT 0, tokens_out INTEGER DEFAULT 0,
  note TEXT DEFAULT ''           -- モデルが書き足す自由記述
);
CREATE INDEX IF NOT EXISTS runs_requester ON runs(requester);
CREATE INDEX IF NOT EXISTS runs_space ON runs(space, started_at);
CREATE TABLE IF NOT EXISTS posts (
  channel TEXT NOT NULL, ts TEXT NOT NULL,
  run_id TEXT, thread_ts TEXT, recipient TEXT, proactive INTEGER NOT NULL DEFAULT 0,
  posted_at REAL NOT NULL, deleted INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (channel, ts)
);
CREATE INDEX IF NOT EXISTS posts_channel ON posts(channel, posted_at);
CREATE TABLE IF NOT EXISTS reactions (
  channel TEXT NOT NULL, ts TEXT NOT NULL, user TEXT, reaction TEXT, added INTEGER NOT NULL, at REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS reactions_msg ON reactions(channel, ts);
CREATE TABLE IF NOT EXISTS canvases (
  owner TEXT PRIMARY KEY,        -- 個人は U..., Space は C.../G...
  canvas_id TEXT NOT NULL, role TEXT NOT NULL, created_at REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS canvas_cache (
  canvas_id TEXT PRIMARY KEY, content_hash TEXT, fetched_at REAL, size INTEGER, updated REAL
);
CREATE TABLE IF NOT EXISTS patrols (
  space TEXT PRIMARY KEY, job_id TEXT NOT NULL, every_minutes INTEGER NOT NULL,
  watermark TEXT NOT NULL DEFAULT '0', reaction_watermark REAL NOT NULL DEFAULT 0,
  created_by TEXT, created_at REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS timers (
  job_id TEXT PRIMARY KEY, space TEXT, thread_ts TEXT, requester TEXT, task TEXT NOT NULL,
  due_at REAL NOT NULL, created_at REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS usage_month (
  month TEXT NOT NULL, space TEXT NOT NULL, requester TEXT NOT NULL,
  tokens_in INTEGER NOT NULL DEFAULT 0, tokens_out INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (month, space, requester)
);
CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT);
"""


class Store:
    def __init__(self, path: Path):
        path.parent.mkdir(parents=True, exist_ok=True)
        self._db = sqlite3.connect(str(path), check_same_thread=False, isolation_level=None, timeout=10)
        self._db.row_factory = sqlite3.Row
        self._db.execute("PRAGMA journal_mode=WAL")
        self._db.executescript(SCHEMA)
        self._lock = threading.Lock()

    def x(self, sql: str, args: tuple = ()) -> list[sqlite3.Row]:
        with self._lock:
            return self._db.execute(sql, args).fetchall()

    def one(self, sql: str, args: tuple = ()) -> sqlite3.Row | None:
        rows = self.x(sql, args)
        return rows[0] if rows else None

    # --- kv ---
    def get(self, k: str, default=None):
        r = self.one("SELECT v FROM kv WHERE k=?", (k,))
        return json.loads(r["v"]) if r else default

    def put(self, k: str, v) -> None:
        self.x("INSERT INTO kv(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", (k, json.dumps(v)))

    # --- runs ---
    def start_run(self, run_id: str, trigger: str, ctx: dict, canvases: list[dict]) -> None:
        self.x("INSERT OR REPLACE INTO runs(id,started_at,trigger,kind,space,requester,thread_ts,canvases)"
               " VALUES(?,?,?,?,?,?,?,?)",
               (run_id, time.time(), trigger, ctx.get("kind"), ctx.get("space"), ctx.get("requester"),
                ctx.get("thread_ts"), json.dumps(canvases)))

    def add_tool(self, run_id: str, tool: str) -> None:
        r = self.one("SELECT tools FROM runs WHERE id=?", (run_id,))
        if r is None:
            return
        tools = json.loads(r["tools"] or "[]") + [tool]
        self.x("UPDATE runs SET tools=? WHERE id=?", (json.dumps(tools), run_id))

    def add_usage(self, run_id: str | None, space: str, requester: str, tin: int, tout: int) -> None:
        if run_id:
            self.x("UPDATE runs SET tokens_in=tokens_in+?, tokens_out=tokens_out+? WHERE id=?", (tin, tout, run_id))
        month = time.strftime("%Y-%m")
        self.x("INSERT INTO usage_month(month,space,requester,tokens_in,tokens_out) VALUES(?,?,?,?,?)"
               " ON CONFLICT(month,space,requester) DO UPDATE SET tokens_in=tokens_in+excluded.tokens_in,"
               " tokens_out=tokens_out+excluded.tokens_out", (month, space, requester, tin, tout))

    def month_tokens(self, space: str | None = None) -> int:
        month = time.strftime("%Y-%m")
        if space is None:
            r = self.one("SELECT COALESCE(SUM(tokens_in+tokens_out),0) t FROM usage_month WHERE month=?", (month,))
        else:
            r = self.one("SELECT COALESCE(SUM(tokens_in+tokens_out),0) t FROM usage_month WHERE month=? AND space=?",
                         (month, space))
        return int(r["t"])

    def note(self, run_id: str, text: str) -> bool:
        r = self.one("SELECT note FROM runs WHERE id=?", (run_id,))
        if r is None:
            return False
        joined = (r["note"] + "\n" if r["note"] else "") + text
        self.x("UPDATE runs SET note=? WHERE id=?", (joined[-8000:], run_id))
        return True

    # --- posts / reactions ---
    def record_post(self, channel: str, ts: str, run_id: str | None, thread_ts: str | None,
                    recipient: str | None, proactive: bool) -> None:
        self.x("INSERT OR IGNORE INTO posts(channel,ts,run_id,thread_ts,recipient,proactive,posted_at)"
               " VALUES(?,?,?,?,?,?,?)", (channel, ts, run_id, thread_ts, recipient, int(proactive), time.time()))

    def is_bot_post(self, channel: str, ts: str) -> bool:
        return self.one("SELECT 1 FROM posts WHERE channel=? AND ts=?", (channel, ts)) is not None

    def is_bot_thread(self, channel: str, thread_ts: str) -> bool:
        return self.one("SELECT 1 FROM posts WHERE channel=? AND (ts=? OR thread_ts=?)",
                        (channel, thread_ts, thread_ts)) is not None

    def record_reaction(self, channel: str, ts: str, user: str, reaction: str, added: bool) -> None:
        self.x("INSERT INTO reactions(channel,ts,user,reaction,added,at) VALUES(?,?,?,?,?,?)",
               (channel, ts, user, reaction, int(added), time.time()))

    def proactive_stats(self, space: str | None, recipient: str | None) -> dict:
        day = time.time() - 86400
        week = time.time() - 7 * 86400

        def stats(where: str, arg: str) -> dict:
            rows = self.x(f"SELECT posted_at FROM posts WHERE proactive=1 AND deleted=0 AND {where}=?"
                          " AND posted_at>=? ORDER BY posted_at DESC", (arg, week))
            return {"last_24h": sum(1 for r in rows if r["posted_at"] >= day), "last_7d": len(rows),
                    "latest": iso(rows[0]["posted_at"]) if rows else None}

        out = {}
        if space:
            out["space"] = stats("channel", space)
        if recipient:
            out["recipient"] = stats("recipient", recipient)
        return out


def iso(t: float | None) -> str | None:
    if t is None:
        return None
    return time.strftime("%Y-%m-%dT%H:%M:%S%z", time.localtime(t))
