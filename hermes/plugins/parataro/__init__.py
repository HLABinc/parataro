"""parataro: シモキタカレッジ試験版エージェントの Hermes プラグイン。

ここに置くのは「文書ではモデルにできないこと」だけ(設計 3.4 の a〜g)。
振る舞いの値(頻度、時間帯、待ち時間、絵文字の意味、文面)はコードに書かない。
"""

from __future__ import annotations

import contextlib
import hashlib
import json
import logging
import os
import re
import secrets
import threading
import time
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path

from . import context as C
from . import core_client
from . import files as F
from . import settings as ST
from . import lake, slack
from .store import Store, iso

log = logging.getLogger("parataro")

# 道具がなければ手が出ない(e)。Slack 面ではこれらを呼ばせない。config の platform_toolsets でも外しているが二重に止める。
DENIED_TOOLS = {
    "memory", "session_search", "skill_manage", "cronjob_manage", "delegate_task", "computer_use",
    "browser_cdp", "browser_dialog", "browser_exec", "browser_vault", "image_generate", "text_to_speech",
}
# 「シェル: 使わない」で止める道具。コンテナを経由してファイルや実行系に触れるもの。
SHELL_TOOLS = {
    "terminal", "process_manage", "execute_code", "read_file", "write_file", "patch", "search_files",
}
# 「常に許可」が command_allowlist に書くキーの頭。parataro の承認は毎回1回限りにするため掃除する。
_RULE_PREFIX = "plugin_rule:parataro:"
PATROL_PROMPT = "[parataro:patrol]"
TIMER_PROMPT = "[parataro:timer]"
LOCK_LEASE_SECONDS = 20 * 60  # 落ちた実行がロックを握り続けないための上限(g の安全弁)
LOCK_WAIT_SECONDS = 40  # pre_llm_call は Hermes のフック時間制限内で返す必要がある(config の hook_callback_timeout より短く)
_PREP_FAILED = "(parataro: 準備に失敗したため応答を止めました。もう一度送ってみてください。直らなければ管理者に伝えてください)"


def _home() -> Path:
    from hermes_constants import get_hermes_home
    return get_hermes_home()


def _stopped() -> bool:
    return (_home() / "parataro.stopped").exists()


@dataclass
class Run:
    run_id: str
    trigger: str  # message | patrol | timer
    ctx: C.RunContext
    started_at: float
    lock_key: str | None = None
    thread_seen_ts: str = "0"  # この実行が読んだ時点の最新の投稿
    canvas_ids: dict = field(default_factory=dict)  # role -> canvas_id
    settings: dict = field(default_factory=dict)  # Canvas から読んだ有効な振る舞い設定
    fetched: list = field(default_factory=list)  # このターンで Slack から取り直したファイル(終わったら消す)


class _RunShapeError(Exception):
    """run RPC の応答が契約と違う(中身はログに出さない)。"""


def _optional_str(raw: dict, key: str) -> str | None:
    value = raw.get(key)
    if value is None:
        return None
    if not isinstance(value, str):
        raise _RunShapeError
    return value or None


def _canvas_roles(canvases) -> dict:
    roles: dict[str, str] = {}
    if isinstance(canvases, dict):
        for role, item in canvases.items():
            if not isinstance(role, str):
                continue
            if isinstance(item, str):
                if item:
                    roles[role] = item
            elif isinstance(item, dict):
                cid = item.get("canvas_id", item.get("id"))
                if isinstance(cid, str) and cid:
                    roles[role] = cid
    elif isinstance(canvases, list):
        for item in canvases:
            if not isinstance(item, dict):
                continue
            role = item.get("role")
            cid = item.get("canvas_id", item.get("id"))
            if isinstance(role, str) and isinstance(cid, str) and cid:
                roles[role] = cid
    return roles


def _parse_run_state(state):
    """resolve_run の state から Run と RunContext を作る材料を取り出す。"""
    if not isinstance(state, dict):
        raise _RunShapeError
    run_id = state.get("run_id")
    trigger = state.get("trigger")
    started_at = state.get("started_at")
    lock_key = state.get("lock_key")
    raw_ctx = state.get("context")
    canvases = state.get("canvases")
    if not isinstance(run_id, str) or not run_id:
        raise _RunShapeError
    if not isinstance(trigger, str) or not trigger:
        raise _RunShapeError
    if isinstance(started_at, bool) or not isinstance(started_at, (int, float)):
        raise _RunShapeError
    if lock_key is not None and not isinstance(lock_key, str):
        raise _RunShapeError
    if not isinstance(raw_ctx, dict):
        raise _RunShapeError
    if canvases is not None and not isinstance(canvases, (dict, list)):
        raise _RunShapeError
    kind = raw_ctx.get("kind")
    if not isinstance(kind, str) or not kind:
        raise _RunShapeError
    can_post = raw_ctx.get("can_post_to_space", False)
    if not isinstance(can_post, bool):
        raise _RunShapeError
    requester = _optional_str(raw_ctx, "requester")
    space = _optional_str(raw_ctx, "space")
    chat_id = _optional_str(raw_ctx, "chat_id")
    thread_ts = _optional_str(raw_ctx, "thread_ts")
    viewing = _optional_str(raw_ctx, "viewing")
    personal_canvas_owner = _optional_str(raw_ctx, "personal_canvas_owner")
    space_canvas_of = _optional_str(raw_ctx, "space_canvas_of")
    roles = _canvas_roles(canvases)
    raw_ids = raw_ctx.get("readable_canvas_ids")
    if raw_ids is None:
        readable = frozenset(i for i in (
            roles.get("personal") if personal_canvas_owner else None,
            roles.get("space") if space_canvas_of else None,
        ) if i)
    elif isinstance(raw_ids, list) and all(isinstance(i, str) for i in raw_ids):
        readable = frozenset(raw_ids)
    else:
        raise _RunShapeError
    ctx = C.RunContext(
        kind=kind, requester=requester, space=space, chat_id=chat_id,
        thread_ts=thread_ts, viewing=viewing, personal_canvas_owner=personal_canvas_owner,
        space_canvas_of=space_canvas_of, can_post_to_space=can_post,
        readable_canvas_ids=readable,
    )
    return run_id, trigger, started_at, lock_key or None, ctx, roles


class Plugin:
    def __init__(self, hermes_ctx):
        self.hctx = hermes_ctx
        self._store: Store | None = None
        self._runs: dict[str, Run] = {}
        self._bot_user: str | None = None
        self._canvas_cache: dict[str, tuple[float, str]] = {}  # canvas_id -> (updated, content)。本文はメモリだけ
        self._canvas_locks: dict[str, threading.Lock] = {}
        self._thread_locks: dict[str, tuple[str, float]] = {}
        self._cv = threading.Condition()
        self._mu = threading.Lock()
        self._attachments: dict[tuple, list[tuple[float, str]]] = {}  # (発言者, 会話, スレッド) -> [(受け取った時刻, キャッシュのパス)]

    # ------------------------------------------------------------------ 基盤
    @property
    def store(self) -> Store:
        if self._store is None:
            from plugins.plugin_storage import plugin_data_dir
            self._store = Store(plugin_data_dir("parataro") / "data.db")
        return self._store

    @property
    def bot_user(self) -> str:
        if self._bot_user is None:
            self._bot_user = slack.call("auth.test")["user_id"]
        return self._bot_user

    def _run_for(self, session_id: str | None) -> Run:
        run = self._runs.get(session_id or "")
        if run is None:
            raise PermissionError("この実行のコンテキストが確定していません")
        return run

    def _doc(self, name: str) -> str:
        p = _home() / "parataro" / name
        return p.read_text(encoding="utf-8") if p.exists() else ""

    # ------------------------------------------------------------------ コード4: 確定
    def _resolve(self, user_message) -> tuple[C.RunContext, str]:
        from gateway.session_context import get_session_env
        cron = self.hctx.current_cron_execution()
        if cron is not None:
            job = cron.job_id
            p = self.store.one("SELECT * FROM patrols WHERE job_id=?", (job,))
            if p is not None:
                info = slack.channel_info(p["space"])
                return C.resolve(chat_id=p["space"], chat_type="group", user_id=None, thread_id=None,
                                 message_text=None, channel_info=info, scheduled=True), "patrol"
            t = self.store.one("SELECT * FROM timers WHERE job_id=?", (job,))
            if t is None:
                raise PermissionError(f"未登録の定期実行 {job}")
            if t["space"]:  # 後日実行は依頼の続き。実行時点の CoC を読み直す(C7)
                info = slack.channel_info(t["space"])
                ctx = C.resolve(chat_id=t["space"], chat_type="group", user_id=t["requester"],
                                thread_id=t["thread_ts"], message_text=None, channel_info=info, scheduled=False)
            else:
                ctx = C.RunContext(kind=C.DM, requester=t["requester"], space=None, thread_ts=t["thread_ts"],
                                   personal_canvas_owner=t["requester"])
            return ctx, "timer"
        chat_id = get_session_env("HERMES_SESSION_CHAT_ID")
        chat_type = get_session_env("HERMES_SESSION_CHAT_TYPE")
        user = get_session_env("HERMES_SESSION_ACTOR_ID") or get_session_env("HERMES_SESSION_USER_ID")
        thread = get_session_env("HERMES_SESSION_THREAD_ID") or None
        if get_session_env("HERMES_SESSION_PLATFORM") != "slack" or not chat_id:
            raise PermissionError("Slack 以外からの実行")
        info = None if chat_id.startswith("D") else slack.channel_info(chat_id)
        text = user_message if isinstance(user_message, str) else ""
        viewing = C.viewing_channel(text)
        member = False
        if viewing and chat_id.startswith("D"):  # 開いているチャンネルを使うのは DM の split view だけ
            try:
                member = slack.is_member(viewing, user)
            except slack.SlackError as e:
                if e.error != "channel_not_found":  # parataro から見えない場は CoC なしで続ける
                    raise
        return C.resolve(chat_id=chat_id, chat_type=chat_type, user_id=user, thread_id=thread,
                         message_text=text, channel_info=info, scheduled=False,
                         viewing_is_member=member), "message"

    def _canvas_of(self, owner: str | None) -> str | None:
        if not owner:
            return None
        r = self.store.one("SELECT canvas_id FROM canvases WHERE owner=?", (owner,))
        return r["canvas_id"] if r else None

    def _read_canvas(self, canvas_id: str) -> tuple[str, dict]:
        """変わっていなければ読み直さない(E4)。本文はメモリにだけ置く。"""
        meta = slack.file_meta(canvas_id)
        updated = float(meta.get("updated") or meta.get("timestamp") or 0)
        hit = self._canvas_cache.get(canvas_id)
        if hit and hit[0] == updated:
            content = hit[1]
        else:
            content = slack.canvas_content(canvas_id)
            self._canvas_cache[canvas_id] = (updated, content)
        return content, {"id": canvas_id, "updated": iso(updated) if updated else None, "chars": len(content),
                         "permalink": meta.get("permalink")}

    # ------------------------------------------------------------------ hooks
    def pre_gateway_dispatch(self, event=None, **_):
        if _stopped():
            return {"action": "skip", "reason": "parataro stopped"}
        from . import approval_ui  # Slack プラグインが parataro より後に読まれた場合もここでラップする
        approval_ui.install(warn=False)
        src = getattr(event, "source", None)
        raw = getattr(event, "raw_message", None) or {}
        # グループ DM は Hermes の既定だと参加者全員で1セッションを共有する(A3)。
        # 個人 Canvas を読んだ履歴を他の参加者に見せないため、チャンネルと同じ「人ごと」のセッションにする。
        if src is not None and raw.get("channel_type") == "mpim":
            src.chat_type = "group"
            src.shared_session = False
        # 添付はキャッシュに置かれ全サンドボックスから見えるので、そのターンが終わったら消す。
        # 会話とスレッドごとに分けて持つ: 同じ人が別の場で同時に動いている実行の添付を消さないため。
        paths = F.attachment_paths(event)
        user = getattr(src, "user_id", None)
        if paths and user:
            key = (user, getattr(src, "chat_id", None), getattr(src, "thread_id", None))
            with self._mu:
                self._attachments.setdefault(key, []).extend((time.time(), p) for p in paths)
        return None

    def pre_llm_call(self, session_id=None, user_message=None, conversation_history=None, **_):
        if core_client.rpc_enabled("resolve_run") and core_client.rpc_enabled("begin_run"):
            return self._pre_llm_call_rpc(session_id, user_message)
        try:
            return self._pre_llm_call(session_id, user_message)
        except Exception as e:  # 確定に失敗したら Canvas を1枚も読ませずに止める(コード4)
            log.exception("parataro: context resolution failed")
            run = self._runs.pop(session_id or "", None)
            if run is not None and run.lock_key:  # 掴んだままの場ロックを放す
                self._release(run.lock_key, session_id or "")
            # 原因は上の log.exception に残し、利用者には再送と尋ね先だけを返す
            return {"action": "block", "message": _PREP_FAILED}

    def _resolve_run_args(self, sid: str, user_message) -> dict:
        from gateway.session_context import get_session_env
        cron = self.hctx.current_cron_execution() if self.hctx is not None else None
        if cron is not None:
            job_id = getattr(cron, "job_id", None)
            if not isinstance(job_id, str) or not job_id:
                raise RuntimeError("missing cron job_id")
        else:
            job_id = None

        def env(name: str) -> str:
            return get_session_env(name) or ""
        return {
            "session_id": sid,
            "message_text": user_message if isinstance(user_message, str) else "",
            "cron_job_id": job_id,
            "env": {
                "platform": env("HERMES_SESSION_PLATFORM"),
                "chat_id": env("HERMES_SESSION_CHAT_ID"),
                "chat_type": env("HERMES_SESSION_CHAT_TYPE"),
                "actor_id": env("HERMES_SESSION_ACTOR_ID"),
                "user_id": env("HERMES_SESSION_USER_ID"),
                "thread_id": env("HERMES_SESSION_THREAD_ID"),
            },
        }

    def _run_prep_failed(self, sid: str, op: str, reason: str, lock_key: str | None = None):
        log.warning("parataro: pre_llm_call rpc %s failed (%s)", op, reason)
        if lock_key:
            self._release(lock_key, sid)
        run = self._runs.pop(sid, None)
        if run is not None and run.lock_key:
            self._release(run.lock_key, sid)
        return {"action": "block", "message": _PREP_FAILED}

    def _pre_llm_call_rpc(self, session_id, user_message):
        sid = session_id or ""
        t0 = time.monotonic()
        acquired: str | None = None
        op = "resolve_run"
        try:
            res = core_client.call_rpc("resolve_run", self._resolve_run_args(sid, user_message), None,
                                       timeout=30.0)
            if not isinstance(res, dict) or res.get("ok") is not True:
                reason = "ok=false" if isinstance(res, dict) and "ok" in res else "invalid shape"
                return self._run_prep_failed(sid, op, reason)
            action = res.get("action")
            if action == "block":
                message = res.get("message", "")
                return {"action": "block", "message": message if isinstance(message, str) else ""}
            if action != "ready":
                return self._run_prep_failed(sid, op, "invalid shape")
            try:
                run_id, trigger, started_at, lock_key, ctx, canvas_ids = _parse_run_state(res.get("state"))
            except _RunShapeError:
                return self._run_prep_failed(sid, op, "invalid shape")
            if lock_key:
                waited = self._acquire(lock_key, sid, LOCK_WAIT_SECONDS)
                if waited is None:
                    if trigger != "message":
                        return {"action": "block", "message": "[SILENT] busy"}
                    busy, waited_seconds = True, 0.0
                else:
                    acquired, busy, waited_seconds = lock_key, False, waited
            else:
                busy, waited_seconds = False, 0.0
            op = "begin_run"
            remaining = max(1.0, 55.0 - (time.monotonic() - t0))
            bres = core_client.call_rpc(
                "begin_run", {"state": res["state"], "waited_seconds": waited_seconds, "busy": busy},
                None, timeout=remaining)
            if not isinstance(bres, dict) or bres.get("ok") is not True:
                reason = "ok=false" if isinstance(bres, dict) and "ok" in bres else "invalid shape"
                return self._run_prep_failed(sid, op, reason, acquired)
            if bres.get("action") != "continue":
                return self._run_prep_failed(sid, op, "invalid shape", acquired)
            settings = bres.get("settings")
            context_text = bres.get("context")
            if not isinstance(settings, dict) or not isinstance(context_text, str):
                return self._run_prep_failed(sid, op, "invalid shape", acquired)
            old = self._runs.get(sid)
            run = Run(run_id=run_id, trigger=trigger, ctx=ctx, started_at=started_at,
                      lock_key=acquired, canvas_ids=canvas_ids, settings=settings)
            if old is not None:  # 1ターンに pre_llm_call が複数回来ても取り直したファイルは消し忘れない
                run.fetched = old.fetched
            self._runs[sid] = run
            return {"context": context_text}
        except core_client.CoreError as e:
            return self._run_prep_failed(sid, op, str(e), acquired)
        except Exception as e:
            return self._run_prep_failed(sid, op, e.__class__.__name__, acquired)

    def _pre_llm_call(self, session_id, user_message):
        ctx, trigger = self._resolve(user_message)
        run = Run(run_id=f"{session_id}:{int(time.time() * 1000)}", trigger="", ctx=ctx,
                  started_at=time.time())
        old = self._runs.get(session_id)
        if old is not None:  # 1ターンに pre_llm_call が複数回来ても取り直したファイルは消し忘れない
            run.fetched = old.fetched
        # ここで登録する: この先の失敗や block でも on_session_end がロックと添付を始末できる
        self._runs[session_id] = run
        now = run.started_at
        if trigger != "message":
            if _stopped():
                return {"action": "block", "message": "[SILENT] stopped"}
            cap = int(os.environ.get("PARATARO_MONTHLY_TOKEN_CAP") or 0)
            if cap and self.store.month_tokens() >= cap:
                self._notify_ops_once("cap", f"parataro: 今月の使用量が上限 {cap} tokens に達したため、見回りとタイマーによる自発的な動きを止めています。")
                return {"action": "block", "message": "[SILENT] monthly cap"}

        facts: dict = {"now": time.strftime("%Y-%m-%d %H:%M (%a) %Z"), "trigger": trigger, **ctx.to_dict()}
        if trigger == "patrol":
            activity = self._patrol_activity(ctx.space)
            if activity is None:  # 新着がなければモデルを起こさない(E2)
                return {"action": "block", "message": "[SILENT] no new activity"}
            facts["new_activity"] = activity
        if trigger == "message" and ctx.requester:  # 初めての人には導入を添える(parataro-onboarding)
            facts["first_contact"] = self.store.one("SELECT 1 FROM runs WHERE requester=? LIMIT 1",
                                                    (ctx.requester,)) is None
        if ctx.requester:  # 「私を招待して」に使う。Slack の users:read.email が要る
            facts["requester_email"] = slack.user_email(ctx.requester)

        personal = self._canvas_of(ctx.personal_canvas_owner)
        space = self._canvas_of(ctx.space_canvas_of)
        ctx = C.with_canvases(ctx, personal, space)
        run.trigger = trigger
        run.ctx = ctx

        # 同じスレッドへの実行は1つずつ(g)。前の実行が終わるまで待ち、終わってから読む。
        if ctx.space or ctx.requester:
            key = f"{ctx.space or ctx.requester}:{ctx.thread_ts or '-'}"
            waited = self._acquire(key, session_id, LOCK_WAIT_SECONDS)
            if waited is None:
                if trigger != "message":  # 見回りは次の回に回す
                    return {"action": "block", "message": "[SILENT] busy"}
                facts["another_run_in_progress_on_this_thread"] = True
            else:
                run.lock_key = key
            if waited and ctx.space and ctx.thread_ts:
                newer = [m for m in slack.replies(ctx.space, ctx.thread_ts)
                         if float(m.get("ts", 0)) >= now - waited]
                facts["posted_while_waiting"] = [_brief(m) for m in newer]

        blocks = []
        records = []
        personal_text = space_text = None
        if personal and ctx.personal_canvas_owner:
            personal_text, meta = self._read_canvas(personal)
            run.canvas_ids["personal"] = personal
            records.append({**meta, "role": "personal"})
            blocks.append(_fence(f"personal canvas of <@{ctx.personal_canvas_owner}> {json.dumps(meta)}", personal_text))
        elif ctx.personal_canvas_owner:
            blocks.append(_fence("personal canvas", "(まだない)"))
        if space and ctx.space_canvas_of:
            space_text, meta = self._read_canvas(space)
            run.canvas_ids["space"] = space
            records.append({**meta, "role": "space"})
            blocks.append(_fence(f"space canvas (CoC) of <#{ctx.space_canvas_of}> {json.dumps(meta)}", space_text))
        elif ctx.space_canvas_of:
            space_text = self._doc("default-coc.md")  # CoC がまだない場は既定 CoC の設定で動く
            blocks.append(_fence("space canvas (CoC)", "(まだない。下の既定 CoC で動く)"))
            blocks.append(_fence("default CoC", space_text))
            if ctx.space:  # モデルは前回を覚えていないので、導入を何度も持ちかけないための数を渡す
                facts["earlier_requests_here_without_coc"] = self.store.one(
                    "SELECT COUNT(*) n FROM runs WHERE space=? AND trigger='message'", (ctx.space,))["n"]
        if ctx.space:
            facts["proactive_posts"] = self.store.proactive_stats(ctx.space, None)
            facts["space_tokens_this_month"] = self.store.month_tokens(ctx.space)
        # DM は個人 Canvas だけ、Space は個人+CoC(同じキーは CoC が勝つ)、自発実行は CoC だけ。
        run.settings = ST.effective(personal_text, space_text)
        facts["settings"] = run.settings
        blocks.insert(0, _fence("facts", json.dumps(facts, ensure_ascii=False, indent=1)))
        if trigger == "message":
            try:
                blocks.extend(_fence(title, body) for title, body in lake.linked_context(user_message, ctx.requester))
            except Exception:
                log.exception("parataro: could not prepare linked Slack context")
                blocks.append(_fence("linked Slack thread", lake.UNREAD))

        self.store.start_run(run.run_id, trigger, ctx.to_dict(),
                             [{"id": r["id"], "role": r["role"], "updated": r["updated"]} for r in records])
        return {"context": "\n\n".join(blocks)}

    def pre_tool_call(self, tool_name=None, args=None, session_id=None, **_):
        if tool_name in DENIED_TOOLS:
            return {"action": "block",
                    "message": f"{tool_name} はこの Bot では使えません。断るだけにせず、"
                               "相手がコピーして使える文面・手順・下書きを返してください"}
        run = self._runs.get(session_id or "")
        st = run.settings if run else {}
        if tool_name in SHELL_TOOLS and st.get("shell") == "使わない":
            return {"action": "block",
                    "message": f"{tool_name} は Canvas の設定(シェル: 使わない)で止められています。"
                               "断るだけにせず、相手がコピーして使える文面・手順・下書きを返してください"}
        if tool_name in _GOOGLE_GATE_TOOLS:
            return _needs_google_gate(tool_name, args, st)
        return None

    def post_approval_response(self, choice=None, **_):
        # 承認カードの「常に許可」は plugin_rule:<rule_key> を command_allowlist に書く。
        # rule_key は呼び出しごとの nonce 入りで二度と合致しないが、書き残しも消す。
        # 永続化はこの hook の後に走るので、少し遅らせてから消す。
        if choice == "always":
            threading.Timer(2, _drop_parataro_rules).start()
        return None

    def post_tool_call(self, tool_name=None, session_id=None, **_):
        run = self._runs.get(session_id or "")
        if not run:
            return
        if core_client.rpc_enabled("add_tool"):
            _core_rpc("post_tool_call", "add_tool",
                      {"run_id": run.run_id, "tool": tool_name or "?"}, None)
            return
        self.store.add_tool(run.run_id, tool_name or "?")

    def post_api_request(self, session_id=None, usage=None, **_):
        run = self._runs.get(session_id or "")
        if not usage:
            return
        tin = int(usage.get("prompt_tokens") or usage.get("input_tokens") or 0)
        tout = int(usage.get("output_tokens") or usage.get("completion_tokens") or 0)
        ctx = run.ctx if run else None
        space = (ctx.space if ctx else None) or "-"
        requester = (ctx.requester if ctx else None) or "-"
        if core_client.rpc_enabled("add_usage"):
            _core_rpc("post_api_request", "add_usage",
                      {"run_id": run.run_id if run else "", "space": space, "requester": requester,
                       "in_tokens": tin, "out_tokens": tout}, None)
            return
        self.store.add_usage(run.run_id if run else None, space, requester, tin, tout)

    def on_session_end(self, session_id=None, **_):
        run = self._runs.pop(session_id or "", None)
        if run is None:
            return
        if run.lock_key:
            self._release(run.lock_key, session_id)
        # このターンより前に届いた添付と、取り直したファイルを消す。
        # 別の場の実行の添付は触らず、まだ動いている同じ場の実行に届いていたものも残す
        # (ロックの timeout 越えで同じ場に実行が重なったときの保険)。
        done = list(run.fetched)
        if run.ctx.requester:
            key = (run.ctx.requester, run.ctx.chat_id, run.ctx.thread_ts)
            with self._mu:
                live = [r.started_at for r in list(self._runs.values())
                        if (r.ctx.requester, r.ctx.chat_id, r.ctx.thread_ts) == key]
                mine = self._attachments.get(key, [])
                done += [p for t, p in mine if t <= run.started_at and not any(t <= s for s in live)]
                rest = [(t, p) for t, p in mine if t > run.started_at or any(t <= s for s in live)]
                if rest:
                    self._attachments[key] = rest
                else:
                    self._attachments.pop(key, None)
        F.cleanup(done)
        if run.trigger == "message":  # Hermes が返した応答の投稿 ID を記録に残す(コード6)
            threading.Thread(target=self._record_replies, args=(run,), daemon=True).start()

    # ------------------------------------------------------------------ コード11: 直列化
    def _acquire(self, key: str, owner: str, timeout: float | None = None) -> float | None:
        """取れたら待った秒数、timeout までに取れなければ None。"""
        start = time.time()
        with self._cv:
            while True:
                held = self._thread_locks.get(key)
                if held is None or held[0] == owner or time.time() - held[1] > LOCK_LEASE_SECONDS:
                    self._thread_locks[key] = (owner, time.time())
                    return time.time() - start
                if timeout is not None and time.time() - start >= timeout:
                    return None
                self._cv.wait(timeout=1)

    def _release(self, key: str, owner: str) -> None:
        with self._cv:
            if self._thread_locks.get(key, (None,))[0] == owner:
                del self._thread_locks[key]
            self._cv.notify_all()

    def _canvas_lock(self, canvas_id: str) -> threading.Lock:
        with self._mu:
            return self._canvas_locks.setdefault(canvas_id, threading.Lock())

    # ------------------------------------------------------------------ コード6: 記録
    def _record_replies(self, run: Run) -> None:
        time.sleep(8)  # 応答の配信が終わるのを待つ
        if core_client.rpc_enabled("record_replies"):
            try:
                res = core_client.call_rpc("record_replies", {"run_id": run.run_id}, None, timeout=30.0)
                if not isinstance(res, dict) or res.get("ok") is not True:
                    log.warning("parataro: record_replies rpc failed (ok=false)")
            except core_client.CoreError as e:
                log.warning("parataro: record_replies rpc failed (%s)", e)
            except Exception as e:
                log.warning("parataro: record_replies rpc failed (%s)", e.__class__.__name__)
            return
        try:
            chat = run.ctx.space
            if chat is None:
                return self._record_dm_replies(run)
            msgs = slack.replies(chat, run.ctx.thread_ts) if run.ctx.thread_ts else slack.history_since(chat, str(run.started_at))
            for m in msgs:
                if m.get("user") == self.bot_user and float(m["ts"]) >= run.started_at:
                    self.store.record_post(chat, m["ts"], run.run_id, run.ctx.thread_ts, run.ctx.requester, False)
        except Exception:
            log.warning("parataro: could not record reply ids", exc_info=True)

    def _record_dm_replies(self, run: Run) -> None:
        dm = slack.call("conversations.open", users=run.ctx.requester)["channel"]["id"]
        msgs = slack.replies(dm, run.ctx.thread_ts) if run.ctx.thread_ts else slack.history_since(dm, str(run.started_at))
        for m in msgs:
            if m.get("user") == self.bot_user and float(m["ts"]) >= run.started_at:
                self.store.record_post(dm, m["ts"], run.run_id, run.ctx.thread_ts, run.ctx.requester, False)

    def _notify_ops_once(self, key: str, text: str) -> None:
        month_key = f"notified:{key}:{time.strftime('%Y-%m')}"
        if self.store.get(month_key):
            return
        self.store.put(month_key, True)
        target = os.environ.get("PARATARO_OPS_CHANNEL")
        log.warning(text)
        if target:
            try:
                slack.call("chat.postMessage", channel=target, text=text)
            except Exception:
                log.warning("parataro: ops notify failed", exc_info=True)

    # ------------------------------------------------------------------ コード7: 見回りの新着判定
    def _patrol_activity(self, space: str) -> dict | None:
        p = self.store.one("SELECT watermark, reaction_watermark FROM patrols WHERE space=?", (space,))
        wm, rwm = (p["watermark"], p["reaction_watermark"]) if p else ("0", 0.0)
        msgs = slack.history_since(space, str(float(wm) - 7 * 86400) if float(wm) else "0", limit=100)
        bot = self.bot_user
        new, threads = [], []
        latest = float(wm)
        for m in msgs:
            ts = float(m.get("ts", 0))
            lr = float(m.get("latest_reply") or 0)
            human = m.get("user") != bot and not m.get("bot_id")
            if ts > float(wm) and human:
                new.append(_brief(m))
            if lr > float(wm):
                threads.append(_brief(m))
            latest = max(latest, ts, lr)
        reactions = [dict(r) for r in self.store.x(
            "SELECT ts, user, reaction, added, at FROM reactions WHERE channel=? AND at>? AND user!=?",
            (space, rwm, bot))]
        if not new and not threads and not reactions:
            return None
        self.store.x("UPDATE patrols SET watermark=?, reaction_watermark=? WHERE space=?",
                     (f"{latest:.6f}", time.time(), space))
        for r in reactions:
            r["at"] = iso(r["at"])
        return {"since": iso(float(wm)) if float(wm) else None, "new_messages": new,
                "threads_with_new_replies": threads, "reactions": reactions}

    # ------------------------------------------------------------------ 道具
    def _core_proxy(self, name: str, fallback):
        """読み取りは失敗時に Python 実装へ戻す。書き込みは二重実行を避けるため戻さない。"""
        write = core_client.is_write_tool(name)

        def wrapper(args, **kw):
            if core_client.enabled(name):
                session_id = kw.get("session_id")
                run = self._runs.get(session_id or "")
                try:
                    ctx = core_client.context_dict(run.ctx, session_id, run.run_id, run.trigger) if run else None
                    result = core_client.call_tool(name, args or {}, ctx)
                except core_client.CoreError as e:
                    if write:
                        log.warning("parataro: core %s failed (%s); not falling back", name, e)
                        return _err("parataro-core との通信に失敗しました")
                    log.warning("parataro: core %s failed (%s); falling back", name, e)
                except Exception as e:  # 引数や秘密は記録しない
                    if write:
                        log.warning("parataro: core %s failed (%s); not falling back", name, e.__class__.__name__)
                        return _err("parataro-core との通信に失敗しました")
                    log.warning("parataro: core %s failed (%s); falling back", name, e.__class__.__name__)
                else:
                    if write:
                        try:
                            self._sync_write_state(name, args or {}, result, run)
                        except Exception as e:
                            log.warning("parataro: core %s post-sync failed (%s)", name, e.__class__.__name__)
                    return json.dumps(result, ensure_ascii=False)
            return fallback(args, **kw)
        wrapper.__name__ = fallback.__name__
        return wrapper

    def _sync_write_state(self, name: str, args: dict, result: dict, run: Run | None) -> None:
        """core が成功した書き込みを Python 側の実行状態に反映する。"""
        if name == "parataro_file_fetch":
            host_path = result.pop("host_path", None)
            if result.get("ok") is True and isinstance(host_path, str) and host_path and run is not None:
                run.fetched.append(host_path)
            return
        if result.get("ok") is not True:
            return
        if name == "parataro_canvas_create" and run is not None and result.get("canvas_id"):
            cid = result["canvas_id"]
            if args.get("target") == "personal":
                run.ctx = C.with_canvases(run.ctx, cid, self._canvas_of(run.ctx.space_canvas_of))
            else:
                run.ctx = C.with_canvases(run.ctx, self._canvas_of(run.ctx.personal_canvas_owner), cid)
        elif name == "parataro_canvas_write" and run is not None:
            cid = result.get("canvas_id")
            if not isinstance(cid, str) or not cid:
                try:
                    cid, _owner = self._writable(run, args.get("target"))
                except Exception:
                    cid = None
            if cid:
                self._canvas_cache.pop(cid, None)

    def tool_canvas_read(self, args, session_id=None, **_):
        run = self._run_for(session_id)
        cid = args.get("canvas_id") or ""
        if cid not in run.ctx.readable_canvas_ids and cid not in _shared_canvases():
            return _ok({"found": False})  # この実行で読ませると決めていない Canvas は返さない(c)
        body, meta = self._read_canvas(cid)
        return _ok({"found": True, **meta, "content": body})

    def tool_delivery_prefs(self, args, session_id=None, **_):
        self._run_for(session_id)
        user = args.get("user_id") or ""
        cid = self._canvas_of(user) if re.fullmatch(r"[UW][A-Z0-9]+", user) else None
        if not cid:
            return _ok({"found": False})
        body, _meta = self._read_canvas(cid)
        heading = os.environ.get("PARATARO_DELIVERY_HEADING", "届け方")
        return _ok({"found": True, "section": C.section(body, heading)})  # 他人の Canvas は届け方の節だけ

    def _writable(self, run: Run, target: str) -> tuple[str | None, str | None]:
        """(canvas_id, owner) 個人は依頼者本人のものだけ、Space は今いる Space のものだけ。"""
        if target == "personal":
            if not run.ctx.requester or run.ctx.personal_canvas_owner != run.ctx.requester:
                raise PermissionError("この実行では個人 Canvas に書けません")
            return self._canvas_of(run.ctx.requester), run.ctx.requester
        if target == "space":
            if not run.ctx.space or not run.ctx.can_post_to_space:
                raise PermissionError("この実行では Space Canvas に書けません")
            return self._canvas_of(run.ctx.space), run.ctx.space
        raise ValueError("target は personal か space")

    def tool_canvas_create(self, args, session_id=None, **_):
        run = self._run_for(session_id)
        target = args.get("target")
        existing, owner = self._writable(run, target)
        if existing:
            return _ok({"created": False, "canvas_id": existing})
        if target == "personal":
            md = args.get("markdown") or self._doc("personal-template.md")
            cid = self._create_personal(owner, md)
        else:
            md = args.get("markdown") or self._doc("default-coc.md")  # 既定 CoC を複製して育てる
            cid = self._create_space(owner, run.ctx.kind, md, args.get("title"))
        self.store.x("INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)",
                     (owner, cid, target, time.time()))
        run.ctx = C.with_canvases(run.ctx, *(
            (cid, self._canvas_of(run.ctx.space_canvas_of)) if target == "personal"
            else (self._canvas_of(run.ctx.personal_canvas_owner), cid)))
        meta = slack.file_meta(cid)
        return _ok({"created": True, "canvas_id": cid, "permalink": meta.get("permalink")})

    def _create_personal(self, user: str, md: str) -> str:
        dm = slack.call("conversations.open", users=user)["channel"]["id"]
        try:  # DM のタブとして作ると本人が編集できる
            return slack.call("canvases.create", title="parataro メモ", channel_id=dm,
                              document_content={"type": "markdown", "markdown": md})["canvas_id"]
        except slack.SlackError:
            cid = slack.call("canvases.create", title="parataro メモ",
                             document_content={"type": "markdown", "markdown": md})["canvas_id"]
            link = slack.file_meta(cid).get("permalink")
            # access.set の前に本人へ共有が要る。裸の URL だけだと何の投稿か分からないので1行添える
            slack.call("chat.postMessage", channel=dm, text=f"parataro メモを作りました: {link}")
            slack.call("canvases.access.set", canvas_id=cid, access_level="write", user_ids=[user])
            return cid

    def _create_space(self, space: str, kind: str, md: str, title: str | None) -> str:
        title = title or "parataro CoC"
        doc = {"type": "markdown", "markdown": md}
        if kind != C.GROUP_DM:
            try:
                return slack.call("conversations.canvases.create", channel_id=space, title=title,
                                  document_content=doc)["canvas_id"]
            except slack.SlackError as e:
                if e.error != "channel_canvas_already_exists":
                    raise
        # グループ DM(や既にチャンネル Canvas がある場)は単独 Canvas を作り、参加者を1人ずつ共有先にする(C9)
        cid = slack.call("canvases.create", title=title, document_content=doc)["canvas_id"]
        link = slack.file_meta(cid).get("permalink")
        slack.call("chat.postMessage", channel=space, text=f"{title} を作りました: {link}")
        humans = [u for u in slack.members(space) if u != self.bot_user]
        for i in range(0, len(humans), 20):
            slack.call("canvases.access.set", canvas_id=cid, access_level="write", user_ids=humans[i:i + 20])
        return cid

    def tool_canvas_write(self, args, session_id=None, **_):
        run = self._run_for(session_id)
        cid, _owner = self._writable(run, args.get("target"))
        if not cid:
            return _err("Canvas がまだありません。先に parataro_canvas_create を呼んでください")
        op = args.get("operation")
        md = args.get("markdown") or ""
        heading = args.get("section_heading")
        with self._canvas_lock(cid):  # 同じ Canvas への書き込みは1つずつ(g)
            change: dict = {"operation": op}
            if op in ("replace", "insert_after", "insert_before", "delete") and heading:
                secs = slack.call("canvases.sections.lookup", canvas_id=cid,
                                  criteria={"contains_text": heading}).get("sections", [])
                if not secs:
                    return _err(f"見出し「{heading}」が見つかりません")
                change["section_id"] = secs[0]["id"]
            elif op in ("insert_after", "insert_before", "delete"):
                return _err("この操作には section_heading が要ります")
            if op != "delete":
                change["document_content"] = {"type": "markdown", "markdown": md}
            slack.call("canvases.edit", canvas_id=cid, changes=[change])
            self._canvas_cache.pop(cid, None)
        return _ok({"written": True, "canvas_id": cid})

    def _resolve_target(self, run: Run, target: str | None, thread_ts: str | None) -> tuple[str, str | None, str | None]:
        """(channel, thread_ts, recipient)"""
        if not target or target == "here":
            if run.ctx.space and run.ctx.can_post_to_space:
                return run.ctx.space, thread_ts or run.ctx.thread_ts, None
            if run.ctx.requester:
                dm = slack.call("conversations.open", users=run.ctx.requester)["channel"]["id"]
                return dm, thread_ts or run.ctx.thread_ts, run.ctx.requester
            raise PermissionError("投稿先がありません")
        if re.fullmatch(r"[UW][A-Z0-9]+", target):
            dm = slack.call("conversations.open", users=target)["channel"]["id"]
            return dm, thread_ts, target
        if re.fullmatch(r"[CG][A-Z0-9]+", target):
            if run.ctx.kind == C.SPLIT_VIEW and target == run.ctx.viewing:
                raise PermissionError("split view からは開いているチャンネルに投稿しません")
            return target, thread_ts, None
        raise ValueError("target は here / チャンネル ID / ユーザー ID")

    def tool_post(self, args, session_id=None, **_):
        run = self._run_for(session_id)
        if _stopped():
            return _err("全体停止中のため送りません")
        channel, thread_ts, recipient = self._resolve_target(run, args.get("target"), args.get("thread_ts"))
        text = args.get("text") or ""
        att = args.get("attachment")
        if att:
            ts = self._upload(channel, thread_ts, text, att)
        else:
            ts = slack.call("chat.postMessage", channel=channel, thread_ts=thread_ts, text=text)["ts"]
        self.store.record_post(channel, ts, run.run_id, thread_ts, recipient, run.trigger != "message")
        return _ok({"posted": True, "channel": channel, "ts": ts, "thread_ts": thread_ts})

    def _upload(self, channel, thread_ts, text, att) -> str | None:
        data = (att.get("content") or "").encode("utf-8")
        name = att.get("filename") or "file.txt"
        up = slack.call("files.getUploadURLExternal", form=True, filename=name, length=len(data))
        urllib.request.urlopen(urllib.request.Request(up["upload_url"], data=data, method="POST"), timeout=30).read()
        slack.call("files.completeUploadExternal", files=[{"id": up["file_id"], "title": name}],
                   channel_id=channel, thread_ts=thread_ts, initial_comment=text or None)
        for _ in range(5):  # 共有メッセージの ts は非同期に決まる
            shares = slack.file_meta(up["file_id"]).get("shares") or {}
            for kind in shares.values():
                for item in (kind.get(channel) or []):
                    return item.get("ts")
            time.sleep(1)
        return None

    def _own_post(self, args) -> tuple[str, str]:
        ch, ts = args.get("channel") or "", args.get("ts") or ""
        if not self.store.is_bot_post(ch, ts):
            raise PermissionError("自分の投稿ではありません")
        return ch, ts

    def tool_post_edit(self, args, session_id=None, **_):
        self._run_for(session_id)
        ch, ts = self._own_post(args)
        slack.call("chat.update", channel=ch, ts=ts, text=args.get("text") or "")
        return _ok({"edited": True})

    def tool_post_delete(self, args, session_id=None, **_):
        self._run_for(session_id)
        ch, ts = self._own_post(args)
        slack.call("chat.delete", channel=ch, ts=ts)
        self.store.x("UPDATE posts SET deleted=1 WHERE channel=? AND ts=?", (ch, ts))
        return _ok({"deleted": True})

    def tool_react(self, args, session_id=None, **_):
        run = self._run_for(session_id)
        if _stopped():
            return _err("全体停止中のため付けません")
        ch = args.get("channel") or run.ctx.chat_id
        if ch not in {c for c in (run.ctx.chat_id, run.ctx.space) if c}:
            raise PermissionError("今いる場の投稿にだけ付けられます")
        ts = args.get("ts") or ""
        name = (args.get("name") or "").strip(":")
        if not ts or not name:
            return _err("ts と name が要ります")
        try:
            slack.call("reactions.add", channel=ch, timestamp=ts, name=name)
        except slack.SlackError as e:
            if e.error != "already_reacted":
                raise
        return _ok({"reacted": True, "channel": ch, "name": name})

    def tool_thread_read(self, args, session_id=None, **_):
        run = self._run_for(session_id)
        ch = run.ctx.space or run.ctx.space_canvas_of  # split view では開いているチャンネルも読める(本人がメンバーの場合だけ)
        if not ch and run.ctx.kind == C.DM:
            ch = self._dm_channel(run)  # 本人との DM(前に貼ったファイルを探すため)
        if not ch:
            return _err("この実行で読める Space がありません")
        ts = args.get("thread_ts")
        msgs = slack.replies(ch, ts) if ts else slack.history_since(ch, str(time.time() - 86400 * int(args.get("days") or 1)))
        return _ok({"channel": ch, "messages": [_brief(m) for m in msgs]})

    def _dm_channel(self, run: Run) -> str | None:
        if not run.ctx.requester:
            return None
        return slack.call("conversations.open", users=run.ctx.requester)["channel"]["id"]

    def tool_file_fetch(self, args, session_id=None, **_):
        """前に貼られたファイルを Slack から取り直す。今いる Space か本人との DM に貼られたものだけ。"""
        run = self._run_for(session_id)
        allowed = {c for c in (run.ctx.space, run.ctx.space_canvas_of) if c}
        if run.ctx.kind == C.DM:
            allowed.add(self._dm_channel(run))
        r = F.fetch(str(args.get("file_id") or ""), allowed)
        if not r.get("ok"):
            return _err(f"取り直せませんでした: {r.get('error')}")
        run.fetched.append(r["path"])
        return _ok({k: r[k] for k in ("sandbox_path", "name", "mimetype", "size")})

    def tool_patrol_set(self, args, session_id=None, **_):
        from cron import jobs
        run = self._run_for(session_id)
        space = run.ctx.space
        if not space or not run.ctx.can_post_to_space:
            return _err("見回りは Space の中でだけ設定できます")
        minutes = args.get("every_minutes")
        if all(core_client.rpc_enabled(op) for op in ("patrol_get", "patrol_delete", "patrol_upsert")):
            ctx = core_client.context_dict(run.ctx, session_id, run.run_id, run.trigger)
            got, err = _core_rpc("parataro_patrol_set", "patrol_get", {}, ctx)
            if err:
                return _err(err)
            old = got.get("job_id")
            if old:
                jobs.remove_job(old)
                _, err = _core_rpc("parataro_patrol_set", "patrol_delete", {}, ctx)
                if err:
                    return _err(err)
            if not minutes:
                return _ok({"patrol": "off"})
            minutes = max(1, int(minutes))
            job = jobs.create_job(PATROL_PROMPT, f"every {minutes}m", name=f"parataro patrol {space}",
                                  deliver="local", skills=["parataro-patrol"],
                                  enabled_toolsets=_toolsets(), **_scheduled_model())
            _, err = _core_rpc("parataro_patrol_set", "patrol_upsert",
                               {"job_id": job["id"], "every_minutes": minutes}, ctx)
            if err:
                return _err(err)
            return _ok({"patrol": f"every {minutes}m", "next_run_at": job.get("next_run_at")})
        old = self.store.one("SELECT job_id FROM patrols WHERE space=?", (space,))
        if old:
            jobs.remove_job(old["job_id"])
            self.store.x("DELETE FROM patrols WHERE space=?", (space,))
        if not minutes:
            return _ok({"patrol": "off"})
        minutes = max(1, int(minutes))  # Hermes の起床は1分刻み
        job = jobs.create_job(PATROL_PROMPT, f"every {minutes}m", name=f"parataro patrol {space}",
                              deliver="local", skills=["parataro-patrol"],
                              enabled_toolsets=_toolsets(), **_scheduled_model())
        self.store.x("INSERT INTO patrols(space,job_id,every_minutes,watermark,created_by,created_at)"
                     " VALUES(?,?,?,?,?,?)", (space, job["id"], minutes, f"{time.time():.6f}",
                                             run.ctx.requester, time.time()))
        return _ok({"patrol": f"every {minutes}m", "next_run_at": job.get("next_run_at")})

    def tool_timer_set(self, args, session_id=None, **_):
        from cron import jobs
        run = self._run_for(session_id)
        when, task = args.get("when") or "", (args.get("task") or "").strip()
        if not task:
            return _err("task が空です")
        space = run.ctx.space if run.ctx.can_post_to_space else None
        if not space and not run.ctx.requester:
            return _err("宛先がありません")
        job = jobs.create_job(f"{TIMER_PROMPT} {task}", when, name=f"parataro timer {space or run.ctx.requester}",
                              deliver="local", enabled_toolsets=_toolsets(), **_scheduled_model())
        if core_client.rpc_enabled("timer_insert"):
            ctx = core_client.context_dict(run.ctx, session_id, run.run_id, run.trigger)
            _, err = _core_rpc("parataro_timer_set", "timer_insert", {
                "job_id": job["id"], "task": task,
                "thread_ts": args.get("thread_ts") or run.ctx.thread_ts or "",
            }, ctx)
            if err:
                return _err(err)
            return _ok({"timer_id": job["id"], "next_run_at": job.get("next_run_at")})
        self.store.x("INSERT INTO timers(job_id,space,thread_ts,requester,task,due_at,created_at) VALUES(?,?,?,?,?,?,?)",
                     (job["id"], space, args.get("thread_ts") or run.ctx.thread_ts, run.ctx.requester, task,
                      time.time(), time.time()))
        return _ok({"timer_id": job["id"], "next_run_at": job.get("next_run_at")})

    def tool_timer_cancel(self, args, session_id=None, **_):
        from cron import jobs
        run = self._run_for(session_id)
        jid = args.get("timer_id") or ""
        if all(core_client.rpc_enabled(op) for op in ("timer_check_cancel", "timer_delete")):
            ctx = core_client.context_dict(run.ctx, session_id, run.run_id, run.trigger)
            res, err = _core_rpc("parataro_timer_cancel", "timer_check_cancel", {"job_id": jid}, ctx)
            if err:
                return _err(err)
            if not res.get("allowed"):
                return _ok({"cancelled": False})
            jobs.remove_job(jid)
            _, err = _core_rpc("parataro_timer_cancel", "timer_delete", {"job_id": jid}, ctx)
            if err:
                return _err(err)
            return _ok({"cancelled": True})
        t = self.store.one("SELECT * FROM timers WHERE job_id=?", (jid,))
        here = run.ctx.space if run.ctx.can_post_to_space else None
        mine = t is not None and (t["requester"] == run.ctx.requester or (here and t["space"] == here))
        if not mine:
            return _ok({"cancelled": False})
        jobs.remove_job(jid)
        self.store.x("DELETE FROM timers WHERE job_id=?", (jid,))
        return _ok({"cancelled": True})

    def tool_timer_list(self, args, session_id=None, **_):
        run = self._run_for(session_id)
        rows = self.store.x("SELECT job_id, space, thread_ts, task FROM timers WHERE requester=? OR (space IS NOT NULL AND space=?)",
                            (run.ctx.requester or "-", run.ctx.space or "-"))
        return _ok({"timers": [dict(r) for r in rows]})

    def tool_note(self, args, session_id=None, **_):
        run = self._run_for(session_id)
        return _ok({"noted": self.store.note(run.run_id, (args.get("text") or "")[:2000])})

    def tool_user_email(self, args, session_id=None, **_):
        email = slack.user_email(str(args.get("user_id") or ""))
        return _ok({"email": email}) if email else _err("メールアドレスを取得できませんでした")

    def tool_my_records(self, args, session_id=None, **_):
        """本人の分(依頼者か宛先だった実行)だけを返す(原則6)。"""
        run = self._run_for(session_id)
        me = run.ctx.requester
        if not me:
            return _err("依頼者のいない実行では使えません")
        limit = min(int(args.get("limit") or 20), 100)
        runs = self.store.x(
            "SELECT DISTINCT r.* FROM runs r LEFT JOIN posts p ON p.run_id=r.id"
            " WHERE r.requester=? OR p.recipient=? ORDER BY r.started_at DESC LIMIT ?", (me, me, limit))
        out = []
        for r in runs:
            posts = [dict(p) for p in self.store.x("SELECT channel, ts, thread_ts, recipient, proactive, deleted FROM posts WHERE run_id=?", (r["id"],))]
            for p in posts:
                p["reactions"] = [dict(x) for x in self.store.x(
                    "SELECT user, reaction, added FROM reactions WHERE channel=? AND ts=?", (p["channel"], p["ts"]))]
                p["replies"] = self._replies_after(p)
            d = dict(r)
            d["started_at"] = iso(d["started_at"])
            d["posts"] = posts
            out.append(d)
        canvas = self._canvas_of(me)
        return _ok({"personal_canvas": canvas, "runs": out})


    def _replies_after(self, post: dict) -> list[dict]:
        root = post.get("thread_ts") or post["ts"]
        try:
            msgs = slack.replies(post["channel"], root, limit=50)
        except slack.SlackError:
            return []
        return [{"ts": m["ts"], "user": m.get("user")} for m in msgs
                if float(m["ts"]) > float(post["ts"]) and m.get("user") != self.bot_user]


# ---------------------------------------------------------------------- 補助
def _brief(m: dict) -> dict:
    out = {"ts": m.get("ts"), "user": m.get("user") or m.get("bot_id"), "text": (m.get("text") or "")[:1500]}
    if m.get("thread_ts") and m.get("thread_ts") != m.get("ts"):
        out["thread_ts"] = m["thread_ts"]
    if m.get("reply_count"):
        out["reply_count"] = m["reply_count"]
    if m.get("reactions"):
        out["reactions"] = [{"name": r["name"], "count": r.get("count"), "users": r.get("users")} for r in m["reactions"]]
    if m.get("files"):  # id は parataro_file_fetch で取り直すのに使う
        out["files"] = [{k: f.get(k) for k in ("id", "name", "mimetype", "size")} for f in m["files"]]
    return out


# 実行系の道具は会話ごとの Docker サンド箱(gws/google-token 入り)で動く。
# 組織外への共有・招待と完全削除は人の承認を通す。見るのは実行系だけ。
_GOOGLE_GATE_TOOLS = {"terminal", "process_manage", "execute_code", "write_file", "patch"}
# 誤って共有を通すより承認を増やす方が安全なので、曖昧な判断も承認に回す。
_GOOGLE_SHARE_THRESHOLD = 0.3
# 完全削除は復元できないので、低い確率から人に確認する。
_GOOGLE_DELETE_THRESHOLD = 0.3


def _shared_canvases() -> set[str]:
    """誰の実行からでも読んでよい手順書の Canvas(経費フォームの構成など)。読むだけ。"""
    return {c.strip() for c in os.environ.get("PARATARO_SHARED_CANVASES", "").split(",") if c.strip()}


_ROOM_ADDRESS = re.compile(r"[A-Za-z0-9_.+-]+@resource\.calendar\.google\.com")


def _internal_domains() -> set[str]:
    raw = os.environ.get("PARATARO_INTERNAL_DOMAINS", "hlab.college")
    return {d.strip().lower() for d in raw.split(",") if d.strip()}


def _jev_fail_safe(digest: str, nonce: str) -> dict:
    return {"action": "approve",
            "message": "Google の共有・完全削除の安全確認ができませんでした。実行してよいですか",
            "rule_key": f"parataro:google-check-failed:{digest}:{nonce}"}


def _core_rpc(tool: str, op: str, args: dict, ctx: dict | None) -> tuple[dict | None, str | None]:
    """(result, error). CoreError/例外/ok:false はログを出して理由だけ返す(秘密はログに書かない)。"""
    try:
        result = core_client.call_rpc(op, args, ctx)
    except core_client.CoreError as e:
        log.warning("parataro: %s rpc %s failed (%s)", tool, op, e)
        return None, "parataro-core との通信に失敗しました"
    except Exception as e:
        log.warning("parataro: %s rpc %s failed (%s)", tool, op, e.__class__.__name__)
        return None, "parataro-core との通信に失敗しました"
    if result.get("ok") is not True:
        msg = result.get("error")
        msg = msg if isinstance(msg, str) and msg else "ok=false"
        log.warning("parataro: %s rpc %s failed (%s)", tool, op, msg)
        return None, msg if msg != "ok=false" else "parataro-core との通信に失敗しました"
    return result, None


def _needs_google_gate(tool_name, args, settings: dict | None = None) -> dict | None:
    from . import jev

    # shortcut: instructions planted in args can sway Jev; file-loaded or encoded calls can evade it, upgrade to Google API egress inspection if needed.
    st = settings or {}
    digest = "unserializable"
    # 「常に許可」が残っても二度と合致しないよう、承認は毎回1回限り。
    nonce = secrets.token_hex(16)
    try:
        digest = hashlib.sha256(json.dumps(args, ensure_ascii=False, sort_keys=True,
                                           allow_nan=False).encode()).hexdigest()[:12]
    except Exception:
        pass
    if core_client.rpc_enabled("jev_check"):
        try:
            result = core_client.call_rpc("jev_check", {
                "tool": tool_name, "tool_args": args, "settings": st,
            }, None)
        except Exception:
            # エラー本文には送信した引数や認証情報が含まれ得るので記録しない。
            log.warning("parataro: Jev Google approval check failed")
            return _jev_fail_safe(digest, nonce)
        action = result.get("action") if isinstance(result, dict) else None
        if not isinstance(result, dict) or result.get("ok") is not True or action not in ("allow", "approve", "block"):
            log.warning("parataro: Jev Google approval check failed")
            return _jev_fail_safe(digest, nonce)
        if action == "allow":
            return None
        return {k: result[k] for k in ("action", "message", "rule_key") if k in result}
    try:
        args_text = json.dumps(args, ensure_ascii=False, sort_keys=True, allow_nan=False)
        digest = hashlib.sha256(args_text.encode()).hexdigest()[:12]
        # 館内の部屋(会議室リソース)は Google 側のアドレスなので Jev が組織外と誤判定する。内部扱いに置き換えて聞く。
        masked = json.loads(_ROOM_ADDRESS.sub(f"room@{min(_internal_domains())}", args_text))
        share, delete = jev.check(tool_name, masked, _internal_domains(), ST.allowlist(st))
    except Exception:
        # エラー本文には送信した引数や認証情報が含まれ得るので記録しない。
        log.warning("parataro: Jev Google approval check failed")
        return _jev_fail_safe(digest, nonce)
    sharing = share >= _GOOGLE_SHARE_THRESHOLD and st.get("external_share") != "そのまま"
    deleting = delete >= _GOOGLE_DELETE_THRESHOLD
    if deleting and st.get("full_delete") == "禁止":
        return {"action": "block",
                "message": "完全削除は Canvas の設定(完全削除: 禁止)で止められています。断るだけにせず、"
                           "ゴミ箱に移す方法(trashed: true)や人に頼む文面を渡してください"}
    if sharing and st.get("external_share") == "禁止":
        return {"action": "block",
                "message": "組織外への共有・招待は Canvas の設定(組織外への共有: 禁止)で止められています。"
                           "断るだけにせず、相手が自分で共有・招待できるようリンクや手順を渡してください"}
    if deleting:
        return {"action": "approve",
                "message": "Google Drive のファイルを完全に削除しようとしています。元に戻せません。実行してよいですか",
                "rule_key": f"parataro:google-delete:{digest}:{nonce}"}
    if sharing:
        return {"action": "approve",
                "message": "組織外への共有・招待を含みます。実行してよいですか",
                "rule_key": f"parataro:google-external-share:{digest}:{nonce}"}
    return None


def _drop_parataro_rules() -> None:
    """「常に許可」で command_allowlist に残った parataro のキーを消す。失敗しても nonce で合致しない。

    Hermes の save_permanent_allowlist は approval._lock を持って config を書く。
    こちらも同じロックの中で読み直して書く。ロックなしの読み書きだと、同時に走った
    別の承認の「常に許可」が入れた行を巻き戻してしまう。"""
    try:
        from tools import approval as _approval
        lock = _approval._lock
    except Exception:
        _approval = None
        lock = contextlib.nullcontext()
    try:
        from hermes_cli.config import load_config, save_config
        with lock:
            config = load_config()
            entries = config.get("command_allowlist") or []
            kept = [e for e in entries if not (isinstance(e, str) and e.startswith(_RULE_PREFIX))]
            if len(kept) != len(entries):
                config["command_allowlist"] = kept
                save_config(config)
    except Exception:
        log.warning("parataro: could not clean command_allowlist", exc_info=True)
    if _approval is not None:
        try:  # プロセス内の許可リストと同期基準からも外す(書き戻しで蘇らせない)
            with _approval._lock:
                _approval._permanent_set().difference_update(
                    k for k in list(_approval._permanent_set()) if k.startswith(_RULE_PREFIX))
                for base in _approval._permanent_baseline_by_home.values():
                    base.difference_update(k for k in list(base) if k.startswith(_RULE_PREFIX))
        except Exception:
            pass


def _fence(title: str, body: str) -> str:
    return f"<parataro:{title}>\n{body}\n</parataro>"


def _ok(d: dict) -> str:
    return json.dumps({"ok": True, **d}, ensure_ascii=False)


def _err(msg: str) -> str:
    return json.dumps({"ok": False, "error": msg}, ensure_ascii=False)


def _toolsets() -> list[str]:
    raw = os.environ.get("PARATARO_TOOLSETS", "parataro,web,vision,clarify,skills,todo")
    return [t.strip() for t in raw.split(",") if t.strip()]


def _scheduled_model() -> dict:
    """見回りの最初の判断に使うモデルを本体と別に設定できる(コード12)。値は設定で渡す。"""
    model = os.environ.get("PARATARO_SCHEDULED_MODEL")
    return {"model": model, "provider": os.environ.get("PARATARO_SCHEDULED_PROVIDER") or None} if model else {}


def _sweep_loop():
    """取りこぼした添付と大きな道具の結果(spillover)を1時間で消す。"""
    while True:
        try:
            F.sweep(3600)
        except Exception:
            log.exception("parataro: cache sweep failed")
        time.sleep(600)


def _safe(fn):
    def wrapper(args, **kw):
        try:
            return fn(args, **kw)
        except PermissionError as e:
            return _err(str(e))
        except slack.SlackError as e:
            return _err(f"Slack: {e.error}")
    wrapper.__name__ = fn.__name__
    return wrapper


def _schema(name, desc, props, required=()):
    return {"name": name, "description": desc,
            "parameters": {"type": "object", "properties": props, "required": list(required)}}


def register(ctx):
    p = Plugin(ctx)
    ctx._parataro = p  # テストと運用スクリプト用
    from . import approval_ui  # 承認カードを依頼者だけに見せる(ephemeral)。入らなくても既定のまま
    approval_ui.install()
    for hook in ("pre_gateway_dispatch", "pre_llm_call", "pre_tool_call", "post_tool_call",
                 "post_api_request", "post_approval_response", "on_session_end"):
        ctx.register_hook(hook, getattr(p, hook))
    threading.Thread(target=_sweep_loop, daemon=True, name="parataro-sweep").start()

    S = {"type": "string"}
    tools = [
        ("parataro_canvas_read", p.tool_canvas_read, "この実行で読むと決まった Canvas か、共有の手順書 Canvas(経費フォームなど)を読む。それ以外の ID は何も返らない。",
         {"canvas_id": S}, ["canvas_id"]),
        ("parataro_delivery_prefs", p.tool_delivery_prefs, "依頼者でない人に連絡する前に、その人の個人 Canvas の「届け方」の節だけを読む。",
         {"user_id": S}, ["user_id"]),
        ("parataro_canvas_create", p.tool_canvas_create,
         "依頼者本人の個人 Canvas(personal)か、今いる Space の Canvas(space)を作る。markdown を省くと雛形で作る。",
         {"target": {"type": "string", "enum": ["personal", "space"]}, "markdown": S, "title": S}, ["target"]),
        ("parataro_canvas_write", p.tool_canvas_write,
         "依頼者本人の個人 Canvas か今いる Space の Canvas を編集する。section_heading で節を指定できる。",
         {"target": {"type": "string", "enum": ["personal", "space"]},
          "operation": {"type": "string", "enum": ["insert_at_end", "insert_at_start", "replace", "insert_after", "insert_before", "delete"]},
          "markdown": S, "section_heading": S}, ["target", "operation"]),
        ("parataro_post", p.tool_post,
         "Slack に投稿する。target: here(今いる場。DM なら本人)/チャンネル ID/ユーザー ID。attachment で文字のファイルを添付できる。",
         {"text": S, "target": S, "thread_ts": S,
          "attachment": {"type": "object", "properties": {"filename": S, "content": S}}}, ["text"]),
        ("parataro_post_edit", p.tool_post_edit, "自分の投稿を編集する。", {"channel": S, "ts": S, "text": S}, ["channel", "ts", "text"]),
        ("parataro_post_delete", p.tool_post_delete, "自分の投稿を取り消す。", {"channel": S, "ts": S}, ["channel", "ts"]),
        ("parataro_react", p.tool_react,
         "今いる場の投稿にリアクション(スタンプ)を付ける。name は絵文字名(例: thumbsup, one, keycap_ten)。ts は付ける投稿の ts。channel を省くと今いる場。",
         {"channel": S, "ts": S, "name": S}, ["ts", "name"]),
        ("parataro_thread_read", p.tool_thread_read, "今いる Space の投稿(thread_ts を渡せばそのスレッド)を読む。",
         {"thread_ts": S, "days": {"type": "integer"}}),
        ("parataro_file_fetch", p.tool_file_fetch,
         "前に Slack に貼られたファイルを取り直す(file_id は parataro_thread_read の files[].id)。"
         "返る sandbox_path をシェルで開く。今いる Space か本人との DM のファイルだけ。",
         {"file_id": S}, ["file_id"]),
        ("parataro_patrol_set", p.tool_patrol_set, "今いる Space の見回り間隔を設定する。every_minutes を省くか 0 で解除。",
         {"every_minutes": {"type": "integer"}}),
        ("parataro_timer_set", p.tool_timer_set,
         "後で自分を起こす。when は 'in 30m' / 'in 2h' / ISO 時刻。task に起きたときの用件を書く。",
         {"when": S, "task": S, "thread_ts": S}, ["when", "task"]),
        ("parataro_timer_cancel", p.tool_timer_cancel, "予約したタイマーを取り消す。", {"timer_id": S}, ["timer_id"]),
        ("parataro_timer_list", p.tool_timer_list, "この場と依頼者の予約中のタイマーを見る。", {}),
        ("parataro_note", p.tool_note, "この実行の記録に読み取り(リアクションの意味など)を書き足す。", {"text": S}, ["text"]),
        ("parataro_user_email", p.tool_user_email,
         "Slack ユーザー ID(U…)からその人のメールアドレスを引く(カレンダー招待用)。", {"user_id": S}, ["user_id"]),
        ("parataro_my_records", p.tool_my_records, "依頼者本人が関わった実行の記録と、Bot の投稿に付いた反応を返す。",
         {"limit": {"type": "integer"}}),
    ]
    for item in tools:
        name, fn, desc, props = item[:4]
        req = item[4] if len(item) > 4 else ()
        handler = _safe(fn)
        if name in core_client.READ_TOOLS or core_client.is_write_tool(name):
            handler = p._core_proxy(name, handler)
        ctx.register_tool(name=name, toolset="parataro", schema=_schema(name, desc, props, req), handler=handler)
