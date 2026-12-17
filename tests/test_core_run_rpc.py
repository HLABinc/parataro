"""Phase 5 run-lifecycle RPC 配線の単体テスト。Hermes も Slack も実デーモンもなしで動く。"""

import http.server
import json
import os
import shutil
import socketserver
import sys
import tempfile
import threading
import time
import types
import unittest
from contextlib import contextmanager
from pathlib import Path
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from tests.test_context import P  # noqa: E402

cc = P.core_client
C = P.C
EXPECTED_BLOCK = ("(parataro: 準備に失敗したため応答を止めました。"
                   "もう一度送ってみてください。直らなければ管理者に伝えてください)")
ENV = {
    "HERMES_SESSION_PLATFORM": "slack",
    "HERMES_SESSION_CHAT_ID": "C1",
    "HERMES_SESSION_CHAT_TYPE": "group",
    "HERMES_SESSION_ACTOR_ID": "U1",
    "HERMES_SESSION_USER_ID": "U1",
    "HERMES_SESSION_THREAD_ID": "1700.0001",
}


@contextmanager
def rpc_flags(raw):
    values = {"PARATARO_CORE_RPCS": raw} if raw is not None else {}
    with patch.dict(os.environ, values):
        if raw is None:
            os.environ.pop("PARATARO_CORE_RPCS", None)
        yield


@contextmanager
def session_env(values=None):
    env = dict(ENV if values is None else values)
    session = types.ModuleType("gateway.session_context")
    session.get_session_env = lambda name: env.get(name, "")
    gateway = types.ModuleType("gateway")
    gateway.session_context = session
    with patch.dict(sys.modules, {"gateway": gateway, "gateway.session_context": session}):
        yield env


class _InlineThread:
    def __init__(self, target=None, args=(), kwargs=None, **kw):
        self._target = target
        self._args = args
        self._kwargs = kwargs or {}

    def start(self):
        self._target(*self._args, **self._kwargs)


def _ctx(**kw):
    base = dict(chat_id="C1", chat_type="group", user_id="U1", thread_id="1700.0001",
                message_text="", channel_info={"is_channel": True, "is_private": False},
                scheduled=False)
    base.update(kw)
    return C.resolve(**base)


def _ready_state(trigger="message", lock_key="C1:1700.0001", context=None, canvases=None):
    return {
        "run_id": "r1",
        "started_at": 1234.5,
        "trigger": trigger,
        "lock_key": lock_key,
        "context": {
            "kind": C.PUBLIC,
            "requester": "U1",
            "space": "C1",
            "chat_id": "C1",
            "thread_ts": "1700.0001",
            "viewing": None,
            "personal_canvas_owner": "U1",
            "space_canvas_of": "C1",
            "can_post_to_space": True,
        } if context is None else context,
        "canvases": {"personal": "Fp", "space": "Fs"} if canvases is None else canvases,
    }


def _begin_ok(context="<parataro:facts>\nok", settings=None):
    return {"ok": True, "action": "continue", "context": context,
            "settings": {"shell": "使わない"} if settings is None else settings}


class _UnixHTTPServer(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True
    block_on_close = False


class _Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length)
        try:
            body = json.loads(raw.decode("utf-8"))
        except (UnicodeDecodeError, ValueError):
            body = raw
        self.server.requests.append((self.path, body))
        status, payload = self.server.responder(body)
        data = payload if isinstance(payload, bytes) else json.dumps(payload).encode("utf-8")
        try:
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def log_message(self, *args):
        pass


class _RunCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="run-", dir="/tmp")
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)
        self._servers = 0

    def serve(self, responder):
        self._servers += 1
        path = os.path.join(self.tmp, f"s{self._servers}.sock")
        srv = _UnixHTTPServer(path, _Handler)
        srv.requests = []
        srv.responder = responder
        thread = threading.Thread(target=srv.serve_forever, kwargs={"poll_interval": 0.02}, daemon=True)
        thread.start()

        def stop():
            srv.shutdown()
            srv.server_close()
            thread.join(timeout=2)
        self.addCleanup(stop)
        return srv, path

    def plugin(self, cron=None):
        hctx = types.SimpleNamespace(current_cron_execution=lambda: cron)
        plugin = P.Plugin(hermes_ctx=hctx)
        store = Mock()
        store.one.return_value = None
        store.x.return_value = []
        store.month_tokens.return_value = 0
        store.proactive_stats.return_value = {}
        plugin._store = store
        return plugin, store

    def env(self, path, raw=None):
        values = {"PARATARO_CORE_SOCKET": path}
        if raw is not None:
            values["PARATARO_CORE_RPCS"] = raw
        return patch.dict(os.environ, values)


class FlagParsing(unittest.TestCase):
    def enabled(self, raw, target):
        with patch.dict(os.environ, {}):
            if raw is None:
                os.environ.pop("PARATARO_CORE_RPCS", None)
            else:
                os.environ["PARATARO_CORE_RPCS"] = raw
            return cc.rpc_enabled(target)

    def test_run_group_exact_and_default_off(self):
        self.assertEqual(cc.RPC_GROUPS["run"],
                         frozenset({"resolve_run", "begin_run", "record_replies"}))
        for raw in (None, "", "   "):
            for op in cc.RPC_GROUPS["run"]:
                self.assertFalse(self.enabled(raw, op), op)
                self.assertFalse(self.enabled(raw, "run"), op)

    def test_run_group_and_individual_ops(self):
        for op in ("resolve_run", "begin_run", "record_replies"):
            self.assertTrue(self.enabled("run", op))
            self.assertTrue(self.enabled(op, op))
            self.assertFalse(self.enabled(op, "run"))
            for other in set(cc.RPC_GROUPS["run"]) - {op}:
                self.assertFalse(self.enabled(op, other), (op, other))
        self.assertFalse(self.enabled("resolve_run,begin_run", "run"))
        self.assertTrue(self.enabled("resolve_run,begin_run", "resolve_run"))
        self.assertTrue(self.enabled("resolve_run,begin_run", "begin_run"))
        self.assertFalse(self.enabled("resolve_run,begin_run", "record_replies"))


class FlagOff(_RunCase):
    def test_flag_off_makes_zero_uds_calls_in_pre_llm_call_and_on_session_end(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "action": "block", "message": "rpc"}))
        for raw in (None, "", "   "):
            with self.subTest(raw=raw):
                plugin, store = self.plugin()
                store.one.side_effect = lambda sql, *a: (
                    {"n": 0} if "COUNT(*) n FROM runs WHERE space" in sql else None)
                ctx = _ctx()
                with self.env(path, raw), rpc_flags(raw), \
                        patch.object(plugin, "_resolve", return_value=(ctx, "message")) as resolve, \
                        patch.object(P.slack, "user_email", return_value=None), \
                        patch.object(P.slack, "replies", return_value=[]), \
                        patch.object(P.lake, "linked_context", return_value=[]), \
                        patch.object(plugin, "_doc", return_value=""), \
                        patch.object(P.time, "sleep", return_value=None), \
                        patch.object(P.F, "cleanup") as cleanup, \
                        patch.object(P.threading, "Thread", _InlineThread):
                    out = plugin.pre_llm_call(session_id="s1", user_message="hi")
                    self.assertIn("context", out)
                    resolve.assert_called_once()
                    plugin._runs["s1"].fetched = ["/tmp/keep.pdf"]
                    plugin.on_session_end(session_id="s1")
                cleanup.assert_called_once_with(["/tmp/keep.pdf"])
                self.assertNotIn("s1", plugin._runs)
        self.assertEqual(srv.requests, [])


class Gating(_RunCase):
    def test_partial_flag_does_not_switch_pre_llm_call_to_rpc(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "action": "block", "message": "rpc"}))
        plugin, _ = self.plugin()
        with self.env(path, "resolve_run"), rpc_flags("resolve_run"), \
                patch.object(plugin, "_pre_llm_call", return_value={"context": "python"}) as python_path, \
                patch.object(plugin, "_pre_llm_call_rpc") as rpc_path:
            out = plugin.pre_llm_call(session_id="s1", user_message="hi")
        self.assertEqual(out, {"context": "python"})
        python_path.assert_called_once_with("s1", "hi")
        rpc_path.assert_not_called()
        self.assertEqual(srv.requests, [])

    def test_run_group_or_both_ops_enable_pre_llm_call(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "action": "block",
                                                   "message": "[SILENT] stopped"}))
        for raw in ("run", "resolve_run,begin_run"):
            with self.subTest(raw=raw):
                srv.requests.clear()
                plugin, _ = self.plugin()
                with self.env(path, raw), rpc_flags(raw), session_env():
                    out = plugin.pre_llm_call(session_id="s1", user_message="hi")
                self.assertEqual(out, {"action": "block", "message": "[SILENT] stopped"})
                self.assertEqual([b["op"] for _, b in srv.requests], ["resolve_run"])


class ResolveRun(_RunCase):
    def test_resolve_request_shape_and_cron_job_id(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "action": "block",
                                                   "message": "[SILENT] stopped"}))
        plugin, _ = self.plugin(cron=types.SimpleNamespace(job_id="job-7"))
        with self.env(path, "run"), rpc_flags("run"), session_env():
            out = plugin.pre_llm_call(session_id="s1", user_message="hello")
        self.assertEqual(out, {"action": "block", "message": "[SILENT] stopped"})
        self.assertEqual(srv.requests, [("/rpc", {
            "op": "resolve_run",
            "args": {
                "session_id": "s1",
                "message_text": "hello",
                "cron_job_id": "job-7",
                "env": {
                    "platform": "slack",
                    "chat_id": "C1",
                    "chat_type": "group",
                    "actor_id": "U1",
                    "user_id": "U1",
                    "thread_id": "1700.0001",
                },
            },
            "context": None,
        })])

    def test_block_actions_return_immediately_without_lock_or_begin_run(self):
        for message in ("[SILENT] no new activity", "[SILENT] stopped", "[SILENT] monthly cap"):
            with self.subTest(message=message):
                srv, path = self.serve(lambda body, m=message: (
                    200, {"ok": True, "action": "block", "message": m}))
                plugin, _ = self.plugin()
                with self.env(path, "run"), rpc_flags("run"), session_env(), \
                        patch.object(plugin, "_acquire", side_effect=AssertionError("lock taken")):
                    out = plugin.pre_llm_call(session_id="s1", user_message="hello")
                self.assertEqual(out, {"action": "block", "message": message})
                self.assertEqual([b["op"] for _, b in srv.requests], ["resolve_run"])
                self.assertEqual(plugin._thread_locks, {})
                self.assertNotIn("s1", plugin._runs)


class ReadyAndBeginRun(_RunCase):
    def test_ready_acquires_lock_calls_begin_run_and_stores_run(self):
        state = _ready_state()
        settings = {"shell": "使わない", "external_share": "承認"}
        srv, path = self.serve(lambda body: (
            (200, {"ok": True, "action": "ready", "state": state})
            if body["op"] == "resolve_run"
            else (200, _begin_ok(context="<parataro:facts> built", settings=settings))))
        plugin, _ = self.plugin()
        orig = cc.call_rpc
        timeouts = []

        def spy(op, args=None, ctx=None, timeout=30.0):
            timeouts.append((op, timeout))
            return orig(op, args, ctx, timeout)

        with self.env(path, "run"), rpc_flags("run"), session_env(), \
                patch.object(cc, "call_rpc", side_effect=spy), \
                patch.object(plugin, "_acquire", wraps=plugin._acquire) as acquire:
            out = plugin.pre_llm_call(session_id="s1", user_message="hello")
        self.assertEqual(out, {"context": "<parataro:facts> built"})
        self.assertEqual(len(timeouts), 2)
        self.assertEqual(timeouts[0], ("resolve_run", 30.0))
        self.assertEqual(timeouts[1][0], "begin_run")
        self.assertGreaterEqual(timeouts[1][1], 1.0)
        self.assertLessEqual(timeouts[1][1], 55.0)
        acquire.assert_called_once_with("C1:1700.0001", "s1", 40)
        self.assertEqual([b["op"] for _, b in srv.requests], ["resolve_run", "begin_run"])
        begin_args = srv.requests[1][1]["args"]
        self.assertEqual(begin_args["state"], state)
        self.assertIs(begin_args["busy"], False)
        self.assertIsInstance(begin_args["waited_seconds"], (int, float))
        self.assertGreaterEqual(begin_args["waited_seconds"], 0)
        self.assertIsNone(srv.requests[1][1]["context"])
        run = plugin._runs["s1"]
        self.assertEqual(run.run_id, "r1")
        self.assertEqual(run.trigger, "message")
        self.assertEqual(run.started_at, 1234.5)
        self.assertEqual(run.lock_key, "C1:1700.0001")
        self.assertEqual(run.settings, settings)
        self.assertEqual(run.canvas_ids, {"personal": "Fp", "space": "Fs"})
        self.assertEqual(run.ctx, C.RunContext(
            kind=C.PUBLIC, requester="U1", space="C1", chat_id="C1",
            thread_ts="1700.0001", viewing=None, personal_canvas_owner="U1",
            space_canvas_of="C1", can_post_to_space=True,
            readable_canvas_ids=frozenset({"Fp", "Fs"})))
        self.assertEqual(plugin._thread_locks["C1:1700.0001"][0], "s1")
        blocked = plugin.pre_tool_call(tool_name="terminal", args={"command": "ls"}, session_id="s1")
        self.assertEqual(blocked["action"], "block")
        self.assertIn("シェル", blocked["message"])

    def test_ready_accepts_explicit_readable_canvas_ids_and_canvas_records(self):
        state = _ready_state(
            context={
                "kind": C.PUBLIC, "requester": "U1", "space": "C1", "chat_id": "C1",
                "thread_ts": "1700.0001", "viewing": None,
                "personal_canvas_owner": "U1", "space_canvas_of": "C1",
                "can_post_to_space": True, "readable_canvas_ids": ["F2", "F1"],
            },
            canvases=[{"role": "personal", "id": "F1", "updated": "2026-01-01T00:00:00"}],
        )
        _, path = self.serve(lambda body: (
            (200, {"ok": True, "action": "ready", "state": state})
            if body["op"] == "resolve_run" else (200, _begin_ok())))
        plugin, _ = self.plugin()
        with self.env(path, "run"), rpc_flags("run"), session_env():
            out = plugin.pre_llm_call(session_id="s1", user_message="hello")
        self.assertEqual(out, {"context": "<parataro:facts>\nok"})
        run = plugin._runs["s1"]
        self.assertEqual(run.ctx.readable_canvas_ids, frozenset({"F1", "F2"}))
        self.assertEqual(run.canvas_ids, {"personal": "F1"})


class LockContention(_RunCase):
    def test_patrol_and_timer_busy_skip_begin_run(self):
        key = "C1:1700.0001"
        for trigger in ("patrol", "timer"):
            with self.subTest(trigger=trigger):
                state = _ready_state(trigger=trigger)
                srv, path = self.serve(lambda body, st=state: (
                    (200, {"ok": True, "action": "ready", "state": st})
                    if body["op"] == "resolve_run" else (200, _begin_ok())))
                plugin, _ = self.plugin()
                plugin._acquire(key, "other")
                with self.env(path, "run"), rpc_flags("run"), session_env(), \
                        patch.object(P, "LOCK_WAIT_SECONDS", 0):
                    out = plugin.pre_llm_call(session_id="s1", user_message="hello")
                self.assertEqual(out, {"action": "block", "message": "[SILENT] busy"})
                self.assertEqual([b["op"] for _, b in srv.requests], ["resolve_run"])
                self.assertNotIn("s1", plugin._runs)
                self.assertEqual(plugin._thread_locks[key][0], "other")

    def test_message_busy_calls_begin_run_and_stores_no_lock(self):
        key = "C1:1700.0001"
        state = _ready_state(trigger="message")
        srv, path = self.serve(lambda body: (
            (200, {"ok": True, "action": "ready", "state": state})
            if body["op"] == "resolve_run"
            else (200, _begin_ok(context="busy context"))))
        plugin, _ = self.plugin()
        plugin._acquire(key, "other")
        with self.env(path, "run"), rpc_flags("run"), session_env(), \
                patch.object(P, "LOCK_WAIT_SECONDS", 0):
            out = plugin.pre_llm_call(session_id="s1", user_message="hello")
        self.assertEqual(out, {"context": "busy context"})
        self.assertEqual([b["op"] for _, b in srv.requests], ["resolve_run", "begin_run"])
        args = srv.requests[1][1]["args"]
        self.assertEqual(args["state"], state)
        self.assertIs(args["busy"], True)
        self.assertEqual(args["waited_seconds"], 0.0)
        run = plugin._runs["s1"]
        self.assertIsNone(run.lock_key)
        self.assertEqual(plugin._thread_locks[key][0], "other")


class FailClosed(_RunCase):
    def _stale(self):
        return P.Run(run_id="old", trigger="message", ctx=_ctx(), started_at=1)

    def test_resolve_failures_fail_closed_without_leaks(self):
        variants = (
            ("500", lambda body: (500, {"error": "server-secret-body"}), "500"),
            ("ok_false", lambda body: (200, {"ok": False, "error": "domain-secret"}), "ok=false"),
            ("invalid", lambda body: (200, {"ok": True, "action": "ready",
                                            "state": {"run_id": "r1"}}), "invalid shape"),
            ("bad_action", lambda body: (200, {"ok": True, "action": "maybe"}), "invalid shape"),
        )
        for label, responder, reason in variants:
            with self.subTest(label=label):
                srv, path = self.serve(responder)
                plugin, _ = self.plugin()
                plugin._runs["s1"] = self._stale()
                with self.env(path, "run"), rpc_flags("run"), session_env(), \
                        self.assertLogs("parataro", level="WARNING") as logs:
                    out = plugin.pre_llm_call(session_id="s1", user_message="private-message-sentinel")
                self.assertEqual(out, {"action": "block", "message": EXPECTED_BLOCK})
                self.assertEqual([b["op"] for _, b in srv.requests], ["resolve_run"])
                self.assertNotIn("s1", plugin._runs)
                self.assertEqual(plugin._thread_locks, {})
                text = "\n".join(logs.output)
                self.assertIn("pre_llm_call", text)
                self.assertIn("resolve_run", text)
                self.assertIn(reason, text)
                for secret in ("server-secret-body", "domain-secret", "private-message-sentinel"):
                    self.assertNotIn(secret, text)

    def test_resolve_unexpected_exception_logs_class_only(self):
        plugin, _ = self.plugin()
        with patch.dict(os.environ, {"PARATARO_CORE_RPCS": "run"}), \
                patch.object(cc, "call_rpc", side_effect=RuntimeError("private-exception-payload")), \
                session_env(), self.assertLogs("parataro", level="WARNING") as logs:
            out = plugin.pre_llm_call(session_id="s1", user_message="private-message-sentinel")
        self.assertEqual(out, {"action": "block", "message": EXPECTED_BLOCK})
        text = "\n".join(logs.output)
        self.assertIn("RuntimeError", text)
        self.assertIn("resolve_run", text)
        for secret in ("private-exception-payload", "private-message-sentinel"):
            self.assertNotIn(secret, text)

    def test_begin_failures_release_lock_pop_run_and_log_no_secrets(self):
        key = "C1:1700.0001"
        state = _ready_state()
        variants = (
            ("500", lambda body: (500, {"error": "server-secret-body"}), "500"),
            ("ok_false", lambda body: (200, {"ok": False, "error": "domain-secret"}), "ok=false"),
            ("bad_action", lambda body: (200, {"ok": True, "action": "stop"}), "invalid shape"),
            ("missing_settings", lambda body: (200, {"ok": True, "action": "continue",
                                                     "context": "c"}), "invalid shape"),
        )
        for label, begin_responder, reason in variants:
            with self.subTest(label=label):
                srv, path = self.serve(lambda body, br=begin_responder: (
                    (200, {"ok": True, "action": "ready", "state": state})
                    if body["op"] == "resolve_run" else br(body)))
                plugin, _ = self.plugin()
                plugin._runs["s1"] = self._stale()
                with self.env(path, "run"), rpc_flags("run"), session_env(), \
                        self.assertLogs("parataro", level="WARNING") as logs:
                    out = plugin.pre_llm_call(session_id="s1", user_message="private-message-sentinel")
                self.assertEqual(out, {"action": "block", "message": EXPECTED_BLOCK})
                self.assertEqual([b["op"] for _, b in srv.requests], ["resolve_run", "begin_run"])
                self.assertNotIn("s1", plugin._runs)
                self.assertNotIn(key, plugin._thread_locks)
                text = "\n".join(logs.output)
                self.assertIn("pre_llm_call", text)
                self.assertIn("begin_run", text)
                self.assertIn(reason, text)
                for secret in ("server-secret-body", "domain-secret", "private-message-sentinel"):
                    self.assertNotIn(secret, text)

    def test_begin_unexpected_exception_releases_lock(self):
        key = "C1:1700.0001"
        state = _ready_state()
        _, path = self.serve(lambda body: (200, {"ok": True, "action": "ready", "state": state}))
        plugin, _ = self.plugin()
        orig = cc.call_rpc

        def boom(op, args=None, ctx=None, timeout=30.0):
            if op == "begin_run":
                raise RuntimeError("private-exception-payload")
            return orig(op, args, ctx, timeout)

        with self.env(path, "run"), rpc_flags("run"), session_env(), \
                patch.object(cc, "call_rpc", side_effect=boom), \
                self.assertLogs("parataro", level="WARNING") as logs:
            out = plugin.pre_llm_call(session_id="s1", user_message="hello")
        self.assertEqual(out, {"action": "block", "message": EXPECTED_BLOCK})
        self.assertNotIn("s1", plugin._runs)
        self.assertNotIn(key, plugin._thread_locks)
        text = "\n".join(logs.output)
        self.assertIn("begin_run", text)
        self.assertIn("RuntimeError", text)
        self.assertNotIn("private-exception-payload", text)


class RecordReplies(_RunCase):
    def test_record_replies_rpc_enabled_sends_run_id_only(self):
        srv, path = self.serve(lambda body: (200, {"ok": True}))
        plugin, store = self.plugin()
        run = P.Run(run_id="r1", trigger="message", ctx=_ctx(), started_at=100.0)
        orig = cc.call_rpc
        calls = []

        def spy(op, args=None, ctx=None, timeout=30.0):
            calls.append((op, args, ctx, timeout))
            return orig(op, args, ctx, timeout)

        for raw in ("record_replies", "run"):
            with self.subTest(raw=raw):
                with self.env(path, raw), rpc_flags(raw), \
                        patch.object(P.time, "sleep", return_value=None), \
                        patch.object(cc, "call_rpc", side_effect=spy), \
                        patch.object(P.slack, "replies",
                                     side_effect=AssertionError("python slack path called")):
                    plugin._record_replies(run)
        self.assertEqual(len(srv.requests), 2)
        for req_path, body in srv.requests:
            self.assertEqual(req_path, "/rpc")
            self.assertEqual(body, {
                "op": "record_replies", "args": {"run_id": "r1"}, "context": None,
            })
        self.assertEqual(calls, [
            ("record_replies", {"run_id": "r1"}, None, 30.0),
            ("record_replies", {"run_id": "r1"}, None, 30.0),
        ])
        self.assertEqual(store.mock_calls, [])

    def test_record_replies_rpc_failures_log_warning_and_never_raise(self):
        plugin, _ = self.plugin()
        run = P.Run(run_id="r1", trigger="message", ctx=_ctx(), started_at=100.0)
        cases = (
            ("500", lambda body: (500, {"error": "server-secret-body"}), "500"),
            ("ok_false", lambda body: (200, {"ok": False, "error": "domain-secret"}), "ok=false"),
        )
        for label, responder, reason in cases:
            with self.subTest(label=label):
                srv, path = self.serve(responder)
                with self.env(path, "record_replies"), rpc_flags("record_replies"), \
                        patch.object(P.time, "sleep", return_value=None), \
                        patch.object(P.slack, "replies",
                                     side_effect=AssertionError("python slack path called")), \
                        self.assertLogs("parataro", level="WARNING") as logs:
                    plugin._record_replies(run)
                self.assertEqual(len(srv.requests), 1)
                text = "\n".join(logs.output)
                self.assertIn("record_replies", text)
                self.assertIn(reason, text)
                for secret in ("server-secret-body", "domain-secret"):
                    self.assertNotIn(secret, text)
        with patch.dict(os.environ, {"PARATARO_CORE_RPCS": "record_replies"}), \
                patch.object(P.time, "sleep", return_value=None), \
                patch.object(cc, "call_rpc", side_effect=RuntimeError("private-exception-payload")), \
                self.assertLogs("parataro", level="WARNING") as logs:
            plugin._record_replies(run)
        text = "\n".join(logs.output)
        self.assertIn("RuntimeError", text)
        self.assertNotIn("private-exception-payload", text)

    def test_flag_off_uses_python_slack_path_with_zero_rpc(self):
        srv, path = self.serve(lambda body: (200, {"ok": True}))
        for raw in (None, "", "   "):
            with self.subTest(raw=raw):
                plugin, store = self.plugin()
                plugin._bot_user = "UBOT"
                run = P.Run(run_id="r1", trigger="message", ctx=_ctx(), started_at=100.0)
                with self.env(path, raw), rpc_flags(raw), \
                        patch.object(P.time, "sleep", return_value=None), \
                        patch.object(P.slack, "replies", return_value=[
                            {"user": "UBOT", "ts": "200.0"},
                            {"user": "U1", "ts": "300.0"},
                        ]):
                    plugin._record_replies(run)
                store.record_post.assert_called_once_with(
                    "C1", "200.0", "r1", "1700.0001", "U1", False)
        self.assertEqual(srv.requests, [])

    def test_on_session_end_releases_lock_and_cleans_fetched_even_if_rpc_fails(self):
        srv, path = self.serve(lambda body: (500, {"error": "server-secret-body"}))
        plugin, store = self.plugin()
        ctx = _ctx()
        run = P.Run(run_id="r1", trigger="message", ctx=ctx, started_at=100.0,
                    lock_key="C1:1700.0001", fetched=["/tmp/fetched.pdf"])
        plugin._runs["s1"] = run
        plugin._acquire(run.lock_key, "s1")
        self.assertIn(run.lock_key, plugin._thread_locks)
        with self.env(path, "run"), rpc_flags("run"), \
                patch.object(P.threading, "Thread", _InlineThread), \
                patch.object(P.time, "sleep", return_value=None), \
                patch.object(P.F, "cleanup") as cleanup, \
                patch.object(P.slack, "replies",
                             side_effect=AssertionError("python slack path called")), \
                self.assertLogs("parataro", level="WARNING") as logs:
            plugin.on_session_end(session_id="s1")
        self.assertNotIn("s1", plugin._runs)
        self.assertNotIn("C1:1700.0001", plugin._thread_locks)
        cleanup.assert_called_once_with(["/tmp/fetched.pdf"])
        self.assertEqual(len(srv.requests), 1)
        self.assertEqual(srv.requests[0][1], {
            "op": "record_replies", "args": {"run_id": "r1"}, "context": None,
        })
        text = "\n".join(logs.output)
        self.assertIn("record_replies", text)
        self.assertNotIn("server-secret-body", text)
        self.assertEqual(store.mock_calls, [])

    def test_cron_missing_job_id_fails_closed_without_calling_rpc(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "action": "ready"}))
        plugin, _store = self.plugin()
        plugin.hctx = types.SimpleNamespace(
            current_cron_execution=lambda: types.SimpleNamespace(job_id=""))
        with self.env(path, "run"), rpc_flags("run"), \
                self.assertLogs("parataro", level="WARNING"):
            res = plugin.pre_llm_call(session_id="s1", user_message="hi")
        self.assertEqual(res, {"action": "block", "message": P._PREP_FAILED})
        self.assertEqual(srv.requests, [])


if __name__ == "__main__":
    unittest.main()
