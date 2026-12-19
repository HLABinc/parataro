"""Phase 4b RPC 配線の単体テスト。Hermes も Slack も実デーモンもなしで動く。"""

import hashlib
import http.server
import importlib
import importlib.util
import json
import os
import shutil
import socket
import socketserver
import sqlite3
import sys
import tempfile
import threading
import time
import types
import unittest
from contextlib import contextmanager
from pathlib import Path
from unittest.mock import Mock, patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
from tests.test_context import P  # noqa: E402

cc = P.core_client
C = P.C
HANDLER_PATH = ROOT / "hermes" / "hooks" / "parataro-reactions" / "handler.py"
PUB = {"is_channel": True, "is_private": False}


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


class _CoreCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="rpc-", dir="/tmp")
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

    def refused_path(self, name="refused.sock"):
        path = os.path.join(self.tmp, name)
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        sock.bind(path)
        sock.close()
        return path

    def start(self, responder, **env):
        srv, path = self.serve(responder)
        values = {"PARATARO_CORE_SOCKET": path}
        values.update(env)
        patcher = patch.dict(os.environ, values)
        patcher.start()
        self.addCleanup(patcher.stop)
        return srv, path

    def make_run(self, plugin, sid="s1", ctx=None, settings=None, run_id="r1", trigger="message"):
        ctx = ctx or C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id="1700.0001",
                               message_text="", channel_info=PUB, scheduled=False)
        run = P.Run(run_id=run_id, trigger=trigger, ctx=ctx, started_at=0, settings=settings or {})
        plugin._runs[sid] = run
        return run


class _FakeJobs:
    def __init__(self, events):
        self.events = events
        self.calls = []
        self._seq = 0

    def create_job(self, prompt, schedule, **kw):
        self._seq += 1
        jid = f"j{self._seq}"
        self.calls.append(("create", prompt, schedule, kw))
        self.events.append(("create", jid))
        return {"id": jid, "next_run_at": "2026-01-01T00:00:00"}

    def remove_job(self, jid):
        self.calls.append(("remove", jid))
        self.events.append(("remove", jid))


@contextmanager
def fake_cron(jobs):
    mod = types.ModuleType("cron")
    mod.jobs = jobs
    with patch.dict(sys.modules, {"cron": mod}):
        yield jobs


class FlagParsing(unittest.TestCase):
    def enabled(self, raw, target):
        with patch.dict(os.environ, {}):
            if raw is None:
                os.environ.pop("PARATARO_CORE_RPCS", None)
            else:
                os.environ["PARATARO_CORE_RPCS"] = raw
            return cc.rpc_enabled(target)

    def test_rpc_groups_exact(self):
        self.assertEqual({k: set(v) for k, v in cc.RPC_GROUPS.items()}, {
            "cron": {"patrol_get", "patrol_delete", "patrol_upsert",
                     "timer_insert", "timer_check_cancel", "timer_delete"},
            "audit": {"add_tool", "add_usage"},
            "reaction": {"record_reaction"},
            "jev": {"jev_check"},
            "run": {"resolve_run", "begin_run", "record_replies"},
        })

    def test_default_is_off_for_every_group_and_op(self):
        targets = list(cc.RPC_GROUPS) + [op for ops in cc.RPC_GROUPS.values() for op in ops]
        for raw in (None, "", "   "):
            for target in targets:
                with self.subTest(raw=raw, target=target):
                    self.assertFalse(self.enabled(raw, target))

    def test_groups(self):
        for raw, on, off in (
            ("cron", {"cron"}, {"audit", "reaction", "jev"}),
            ("audit", {"audit"}, {"cron", "reaction", "jev"}),
            ("reaction", {"reaction"}, {"cron", "audit", "jev"}),
            ("jev", {"jev"}, {"cron", "audit", "reaction"}),
        ):
            with self.subTest(raw=raw):
                for target in on:
                    self.assertTrue(self.enabled(raw, target))
                for target in off:
                    self.assertFalse(self.enabled(raw, target))
                for op in cc.RPC_GROUPS[next(iter(on))]:
                    self.assertTrue(self.enabled(raw, op), op)

    def test_all_enables_known_groups_and_ops_but_not_unknown(self):
        targets = list(cc.RPC_GROUPS) + [op for ops in cc.RPC_GROUPS.values() for op in ops]
        for target in targets:
            self.assertTrue(self.enabled("all", target), target)
        for target in ("unknown", "patrol", "jev_check_extra"):
            self.assertFalse(self.enabled("all", target), target)

    def test_individual_op_enables_only_itself_not_its_group(self):
        self.assertTrue(self.enabled("timer_insert", "timer_insert"))
        for target in ("timer_delete", "patrol_get", "cron", "audit", "add_tool", "jev",
                       "reaction", "jev_check"):
            self.assertFalse(self.enabled("timer_insert", target), target)
        self.assertTrue(self.enabled("add_tool", "add_tool"))
        for target in ("add_usage", "audit", "cron", "jev", "reaction"):
            self.assertFalse(self.enabled("add_tool", target), target)

    def test_group_enabled_only_when_group_or_all_ops_listed(self):
        for group, ops in cc.RPC_GROUPS.items():
            with self.subTest(group=group):
                listed = sorted(ops)
                raw = ",".join(listed)
                self.assertTrue(self.enabled(raw, group))
                for op in ops:
                    self.assertTrue(self.enabled(raw, op), op)
                for other in set(cc.RPC_GROUPS) - {group}:
                    self.assertFalse(self.enabled(raw, other), other)
                if len(listed) > 1:
                    partial = ",".join(listed[:-1])
                    self.assertFalse(self.enabled(partial, group))
                    self.assertFalse(self.enabled(partial, listed[-1]))

    def test_comma_separated_with_spaces_and_unknown_entries(self):
        for target in ("cron", "jev", "patrol_get", "jev_check"):
            self.assertTrue(self.enabled(" cron , jev , bogus ", target), target)
        for target in ("audit", "reaction", "add_tool", "record_reaction", "bogus"):
            self.assertFalse(self.enabled(" cron , jev , bogus ", target), target)
        self.assertFalse(self.enabled("unknown", "unknown"))
        self.assertFalse(self.enabled("unknown", "cron"))


class RpcWire(_CoreCase):
    def test_call_rpc_request_shape_and_response(self):
        srv, path = self.start(lambda body: (200, {"ok": True, "action": "allow"}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            out = cc.call_rpc("jev_check", {"tool": "terminal"}, {"session_id": "s1"})
        self.assertEqual(out, {"ok": True, "action": "allow"})
        self.assertEqual(srv.requests, [("/rpc", {
            "op": "jev_check", "args": {"tool": "terminal"},
            "context": {"session_id": "s1"},
        })])

    def test_call_rpc_defaults_and_validation(self):
        srv, path = self.start(lambda body: (200, {"ok": False, "error": "denied"}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            self.assertEqual(cc.call_rpc("patrol_get"), {"ok": False, "error": "denied"})
        self.assertEqual(srv.requests[0][1], {"op": "patrol_get", "args": {}, "context": None})

        for status, payload, reason in (
            (500, {"error": "secret-body"}, "HTTP 500"),
            (200, {"nodok": True}, "invalid JSON response"),
            (200, b"not json", "invalid JSON"),
        ):
            with self.subTest(status=status, payload=payload):
                _, p = self.start(lambda body, s=status, b=payload: (s, b))
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": p}):
                    with self.assertRaises(cc.CoreError) as cm:
                        cc.call_rpc("patrol_get")
                self.assertEqual(str(cm.exception), reason)


class FlagOff(_CoreCase):
    def test_all_four_groups_make_zero_socket_calls_when_flag_off(self):
        srv, path = self.start(lambda body: (200, {"ok": True, "action": "allow"}))
        plugin = P.Plugin(hermes_ctx=None)
        store = Mock()
        store.one.return_value = None
        store.x.return_value = None
        plugin._store = store
        self.make_run(plugin)
        events = []
        jobs = _FakeJobs(events)
        jev_mod = sys.modules.get("parataro.jev") or importlib.import_module("parataro.jev")

        for raw in (None, "", "   "):
            with self.subTest(raw=raw), patch.dict(os.environ, {}):
                if raw is None:
                    os.environ.pop("PARATARO_CORE_RPCS", None)
                else:
                    os.environ["PARATARO_CORE_RPCS"] = raw
                with fake_cron(jobs):
                    self.assertEqual(json.loads(plugin.tool_patrol_set(
                        {"every_minutes": 15}, session_id="s1"))["ok"], True)
                    self.assertEqual(json.loads(plugin.tool_timer_set(
                        {"when": "in 30m", "task": "t"}, session_id="s1"))["ok"], True)
                    self.assertEqual(json.loads(plugin.tool_timer_cancel(
                        {"timer_id": "missing"}, session_id="s1")), {"ok": True, "cancelled": False})
                plugin.post_tool_call(tool_name="terminal", session_id="s1")
                plugin.post_api_request(session_id="s1", usage={"prompt_tokens": 1, "completion_tokens": 2})
                with patch.object(jev_mod, "check", return_value=(0.01, 0.01)) as check:
                    self.assertIsNone(plugin.pre_tool_call(tool_name="terminal",
                                                           args={"command": "ls"}, session_id="s1"))
                check.assert_called_once()
        self.assertEqual(srv.requests, [])
        self.assertEqual(store.add_tool.call_count, 3)
        self.assertEqual(store.add_usage.call_count, 3)


class OpGranularity(_CoreCase):
    def setUp(self):
        super().setUp()
        self.plugin = P.Plugin(hermes_ctx=None)
        self.store = Mock()
        self.store.one.return_value = None
        self.store.x.return_value = None
        self.plugin._store = self.store
        self.make_run(self.plugin)

    def test_add_tool_only_switches_post_tool_call_to_rpc(self):
        srv, path = self.serve(lambda body: (200, {"ok": True}))
        with patch.dict(os.environ, {"PARATARO_CORE_RPCS": "add_tool",
                                     "PARATARO_CORE_SOCKET": path}):
            self.plugin.post_tool_call(tool_name="terminal", session_id="s1")
            self.plugin.post_api_request(session_id="s1",
                                         usage={"prompt_tokens": 2, "completion_tokens": 1})
        self.assertEqual(srv.requests, [("/rpc", {
            "op": "add_tool", "args": {"run_id": "r1", "tool": "terminal"}, "context": None,
        })])
        self.store.add_tool.assert_not_called()
        self.store.add_usage.assert_called_once_with("r1", "C1", "U1", 2, 1)

    def test_partial_cron_ops_never_partially_switch_tools_to_rpc(self):
        jobs = _FakeJobs([])
        with fake_cron(jobs):
            for raw in ("patrol_get", "patrol_upsert", "patrol_delete"):
                with self.subTest(raw=raw):
                    srv, path = self.serve(lambda body: (200, {"ok": True}))
                    self.store.reset_mock()
                    self.store.one.return_value = None
                    self.store.x.return_value = None
                    with patch.dict(os.environ, {"PARATARO_CORE_RPCS": raw,
                                                 "PARATARO_CORE_SOCKET": path}):
                        patrol = json.loads(self.plugin.tool_patrol_set(
                            {"every_minutes": 15}, session_id="s1"))
                        timer = json.loads(self.plugin.tool_timer_set(
                            {"when": "in 30m", "task": "t"}, session_id="s1"))
                        cancelled = json.loads(self.plugin.tool_timer_cancel(
                            {"timer_id": "missing"}, session_id="s1"))
                    self.assertTrue(patrol["ok"])
                    self.assertTrue(timer["ok"])
                    self.assertEqual(cancelled, {"ok": True, "cancelled": False})
                    self.assertEqual(srv.requests, [])
                    self.assertEqual(self.store.x.call_count, 2)

    def test_timer_insert_alone_switches_only_timer_set(self):
        jobs = _FakeJobs([])
        srv, path = self.serve(lambda body: (200, {"ok": True}))
        with fake_cron(jobs), patch.dict(os.environ, {
                "PARATARO_CORE_RPCS": "timer_insert", "PARATARO_CORE_SOCKET": path}):
            timer = json.loads(self.plugin.tool_timer_set(
                {"when": "in 30m", "task": "t"}, session_id="s1"))
            cancelled = json.loads(self.plugin.tool_timer_cancel(
                {"timer_id": "missing"}, session_id="s1"))
        self.assertTrue(timer["ok"])
        self.assertEqual(cancelled, {"ok": True, "cancelled": False})
        self.assertEqual([b["op"] for _, b in srv.requests], ["timer_insert"])
        self.assertEqual(self.store.x.call_count, 0)

    def test_patrol_set_rpc_when_cron_or_all_patrol_ops_listed(self):
        for raw in ("cron", "patrol_get,patrol_delete,patrol_upsert"):
            with self.subTest(raw=raw):
                def responder(body):
                    if body["op"] == "patrol_get":
                        return 200, {"ok": True, "job_id": None, "found": False}
                    return 200, {"ok": True, "job_id": "j1", "every_minutes": 15}
                srv, path = self.serve(responder)
                jobs = _FakeJobs([])
                with fake_cron(jobs), patch.dict(os.environ, {
                        "PARATARO_CORE_RPCS": raw, "PARATARO_CORE_SOCKET": path}):
                    out = json.loads(self.plugin.tool_patrol_set(
                        {"every_minutes": 15}, session_id="s1"))
                self.assertTrue(out["ok"])
                self.assertEqual([b["op"] for _, b in srv.requests],
                                 ["patrol_get", "patrol_upsert"])
                self.assertEqual(self.store.mock_calls, [])


class CronRpc(_CoreCase):
    def setUp(self):
        super().setUp()
        self.events = []
        self.jobs = _FakeJobs(self.events)
        self.cron = fake_cron(self.jobs)
        self.cron.__enter__()
        self.addCleanup(self.cron.__exit__, None, None, None)
        self.plugin = P.Plugin(hermes_ctx=None)
        self.store = Mock()
        self.plugin._store = self.store
        self.run = self.make_run(self.plugin)
        env = patch.dict(os.environ, {"PARATARO_CORE_RPCS": "cron"})
        env.start()
        self.addCleanup(env.stop)

    def start_rpc(self, responder):
        def wrapped(body):
            if isinstance(body, dict) and "op" in body:
                self.events.append(("rpc", body["op"]))
            return responder(body)
        srv, path = self.serve(wrapped)
        patcher = patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path})
        patcher.start()
        self.addCleanup(patcher.stop)
        return srv

    def test_patrol_set_create(self):
        srv = self.start_rpc(lambda body: (
            (200, {"ok": True, "job_id": None, "found": False})
            if body["op"] == "patrol_get"
            else (200, {"ok": True, "job_id": "j1", "every_minutes": 15})))
        out = json.loads(self.plugin.tool_patrol_set({"every_minutes": 15}, session_id="s1"))
        self.assertEqual(out, {"ok": True, "patrol": "every 15m",
                               "next_run_at": "2026-01-01T00:00:00"})
        self.assertEqual([p for p, _ in srv.requests], ["/rpc", "/rpc"])
        self.assertEqual([b["op"] for _, b in srv.requests], ["patrol_get", "patrol_upsert"])
        self.assertEqual(srv.requests[0][1]["args"], {})
        self.assertEqual(srv.requests[1][1]["args"], {"job_id": "j1", "every_minutes": 15})
        expected_ctx = cc.context_dict(self.run.ctx, "s1", "r1", "message")
        self.assertEqual(srv.requests[0][1]["context"], expected_ctx)
        self.assertEqual(srv.requests[1][1]["context"], expected_ctx)
        self.assertEqual(self.events, [("rpc", "patrol_get"), ("create", "j1"), ("rpc", "patrol_upsert")])
        self.assertEqual(self.jobs.calls[0][0], "create")
        self.assertEqual(self.jobs.calls[0][1], P.PATROL_PROMPT)
        self.assertEqual(self.jobs.calls[0][2], "every 15m")
        self.assertEqual(self.jobs.calls[0][3]["name"], "parataro patrol C1")
        self.assertEqual(self.store.mock_calls, [])

    def test_patrol_set_update_preserves_side_effect_order(self):
        def responder(body):
            if body["op"] == "patrol_get":
                return 200, {"ok": True, "job_id": "old", "found": True}
            if body["op"] == "patrol_delete":
                return 200, {"ok": True}
            return 200, {"ok": True}
        srv = self.start_rpc(responder)
        out = json.loads(self.plugin.tool_patrol_set({"every_minutes": 10}, session_id="s1"))
        self.assertEqual(out["ok"], True)
        self.assertEqual(out["patrol"], "every 10m")
        self.assertEqual(self.events, [
            ("rpc", "patrol_get"), ("remove", "old"), ("rpc", "patrol_delete"),
            ("create", "j1"), ("rpc", "patrol_upsert"),
        ])
        self.assertEqual([b["op"] for _, b in srv.requests],
                         ["patrol_get", "patrol_delete", "patrol_upsert"])
        self.assertEqual(srv.requests[2][1]["args"], {"job_id": "j1", "every_minutes": 10})
        self.assertEqual(self.store.mock_calls, [])

    def test_patrol_set_turn_off(self):
        for found, job_id in ((True, "old"), (False, None)):
            with self.subTest(found=found):
                self.events.clear()
                self.jobs.calls.clear()
                self.plugin._runs["s1"].run_id = "r1"

                def responder(body, j=job_id):
                    if body["op"] == "patrol_get":
                        return 200, {"ok": True, "job_id": j, "found": bool(j)}
                    return 200, {"ok": True}
                srv = self.start_rpc(responder)
                out = json.loads(self.plugin.tool_patrol_set({}, session_id="s1"))
                self.assertEqual(out, {"ok": True, "patrol": "off"})
                expected = [("rpc", "patrol_get")]
                if job_id:
                    expected += [("remove", "old"), ("rpc", "patrol_delete")]
                self.assertEqual(self.events, expected)
                self.assertEqual([b["op"] for _, b in srv.requests],
                                 ["patrol_get"] + (["patrol_delete"] if job_id else []))
                self.assertEqual(self.store.mock_calls, [])

    def test_patrol_set_core_error_has_no_python_fallback(self):
        _, path = self.serve(lambda body: (500, {"error": "server-secret-body"}))
        self.events.clear()
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}), \
                self.assertLogs("parataro", level="WARNING") as logs:
            out = json.loads(self.plugin.tool_patrol_set(
                {"every_minutes": 15, "secret": "private-arg-sentinel"}, session_id="s1"))
        self.assertEqual(out, {"ok": False, "error": "parataro-core との通信に失敗しました"})
        self.assertEqual(self.jobs.calls, [])
        self.assertEqual(self.store.mock_calls, [])
        text = "\n".join(logs.output)
        self.assertIn("parataro_patrol_set", text)
        self.assertIn("patrol_get", text)
        self.assertIn("500", text)
        for secret in ("server-secret-body", "private-arg-sentinel"):
            self.assertNotIn(secret, text)

    def test_patrol_set_upsert_core_error_has_no_python_db_fallback(self):
        def responder(body):
            if body["op"] == "patrol_get":
                return 200, {"ok": True, "job_id": None, "found": False}
            return 500, {"error": "server-secret-body"}
        self.start_rpc(responder)
        with self.assertLogs("parataro", level="WARNING") as logs:
            out = json.loads(self.plugin.tool_patrol_set({"every_minutes": 5}, session_id="s1"))
        self.assertEqual(out, {"ok": False, "error": "parataro-core との通信に失敗しました"})
        self.assertEqual(self.events, [("rpc", "patrol_get"), ("create", "j1"), ("rpc", "patrol_upsert")])
        self.assertEqual(self.store.mock_calls, [])
        self.assertIn("patrol_upsert", "\n".join(logs.output))

    def test_patrol_set_domain_failure_passes_error_without_fallback(self):
        self.start_rpc(lambda body: (200, {"ok": False, "error": "見回りは Space の中でだけ設定できます"}))
        out = json.loads(self.plugin.tool_patrol_set({}, session_id="s1"))
        self.assertEqual(out, {"ok": False, "error": "見回りは Space の中でだけ設定できます"})
        self.assertEqual(self.jobs.calls, [])
        self.assertEqual(self.store.mock_calls, [])

    def test_timer_set_success_and_validation(self):
        srv = self.start_rpc(lambda body: (200, {"ok": True}))
        empty = json.loads(self.plugin.tool_timer_set({"when": "in 1m", "task": "  "}, session_id="s1"))
        self.assertEqual(empty, {"ok": False, "error": "task が空です"})
        self.assertEqual(self.jobs.calls, [])
        self.assertEqual(srv.requests, [])

        out = json.loads(self.plugin.tool_timer_set(
            {"when": "in 30m", "task": "  water plants  ", "thread_ts": "123.4500"}, session_id="s1"))
        self.assertEqual(out, {"ok": True, "timer_id": "j1",
                               "next_run_at": "2026-01-01T00:00:00"})
        self.assertEqual(self.events, [("create", "j1"), ("rpc", "timer_insert")])
        self.assertEqual(len(srv.requests), 1)
        body = srv.requests[0][1]
        self.assertEqual(body["op"], "timer_insert")
        self.assertEqual(body["args"], {"job_id": "j1", "task": "water plants", "thread_ts": "123.4500"})
        self.assertEqual(body["context"], cc.context_dict(self.run.ctx, "s1", "r1", "message"))
        self.assertEqual(self.jobs.calls[0][1], f"{P.TIMER_PROMPT} water plants")
        self.assertEqual(self.jobs.calls[0][2], "in 30m")
        self.assertEqual(self.jobs.calls[0][3]["name"], "parataro timer C1")
        self.assertEqual(self.store.mock_calls, [])

    def test_timer_set_core_error_has_no_python_db_fallback(self):
        self.start_rpc(lambda body: (500, {"error": "server-secret-body"}))
        with self.assertLogs("parataro", level="WARNING") as logs:
            out = json.loads(self.plugin.tool_timer_set(
                {"when": "in 30m", "task": "private-arg-sentinel"}, session_id="s1"))
        self.assertEqual(out, {"ok": False, "error": "parataro-core との通信に失敗しました"})
        self.assertEqual(self.events, [("create", "j1"), ("rpc", "timer_insert")])
        self.assertEqual(self.jobs.calls[0][0], "create")
        self.assertEqual(self.store.mock_calls, [])
        text = "\n".join(logs.output)
        self.assertIn("parataro_timer_set", text)
        self.assertIn("timer_insert", text)
        self.assertIn("500", text)
        for secret in ("server-secret-body", "private-arg-sentinel"):
            self.assertNotIn(secret, text)

    def test_timer_cancel_allowed(self):
        def responder(body):
            if body["op"] == "timer_check_cancel":
                return 200, {"ok": True, "allowed": True, "found": True}
            return 200, {"ok": True, "deleted": True}
        srv = self.start_rpc(responder)
        out = json.loads(self.plugin.tool_timer_cancel({"timer_id": "t1"}, session_id="s1"))
        self.assertEqual(out, {"ok": True, "cancelled": True})
        self.assertEqual(self.events, [
            ("rpc", "timer_check_cancel"), ("remove", "t1"), ("rpc", "timer_delete"),
        ])
        self.assertEqual([b["op"] for _, b in srv.requests], ["timer_check_cancel", "timer_delete"])
        self.assertEqual(srv.requests[0][1]["args"], {"job_id": "t1"})
        self.assertEqual(srv.requests[1][1]["args"], {"job_id": "t1"})
        self.assertEqual(self.store.mock_calls, [])

    def test_timer_cancel_denied_never_exposes_found(self):
        for found in (True, False):
            with self.subTest(found=found):
                self.events.clear()
                self.jobs.calls.clear()
                srv = self.start_rpc(lambda body, f=found: (
                    200, {"ok": True, "allowed": False, "found": f}))
                raw = self.plugin.tool_timer_cancel({"timer_id": "t1"}, session_id="s1")
                out = json.loads(raw)
                self.assertEqual(out, {"ok": True, "cancelled": False})
                self.assertNotIn("found", raw)
                self.assertEqual(self.events, [("rpc", "timer_check_cancel")])
                self.assertEqual(self.jobs.calls, [])
                self.assertEqual(len(srv.requests), 1)
                self.assertEqual(self.store.mock_calls, [])

    def test_timer_cancel_core_errors_never_fall_back(self):
        for failing_op in ("timer_check_cancel", "timer_delete"):
            with self.subTest(failing_op=failing_op):
                self.events.clear()
                self.jobs.calls.clear()

                def responder(body, fail=failing_op):
                    if body["op"] == failing_op:
                        return 500, {"error": "server-secret-body"}
                    return 200, {"ok": True, "allowed": True, "found": True}
                self.start_rpc(responder)
                with self.assertLogs("parataro", level="WARNING") as logs:
                    out = json.loads(self.plugin.tool_timer_cancel(
                        {"timer_id": "t1", "secret": "private-arg-sentinel"}, session_id="s1"))
                self.assertEqual(out, {"ok": False, "error": "parataro-core との通信に失敗しました"})
                if failing_op == "timer_check_cancel":
                    self.assertEqual(self.jobs.calls, [])
                    self.assertEqual(self.events, [("rpc", "timer_check_cancel")])
                else:
                    self.assertEqual(self.events, [
                        ("rpc", "timer_check_cancel"), ("remove", "t1"), ("rpc", "timer_delete")])
                self.assertEqual(self.store.mock_calls, [])
                text = "\n".join(logs.output)
                self.assertIn(failing_op, text)
                self.assertIn("500", text)
                for secret in ("server-secret-body", "private-arg-sentinel"):
                    self.assertNotIn(secret, text)

    def test_timer_cancel_domain_failure_no_fallback(self):
        self.start_rpc(lambda body: (200, {"ok": False, "error": "invalid job_id: must be a non-empty string"}))
        out = json.loads(self.plugin.tool_timer_cancel({"timer_id": ""}, session_id="s1"))
        self.assertEqual(out, {"ok": False, "error": "invalid job_id: must be a non-empty string"})
        self.assertEqual(self.jobs.calls, [])
        self.assertEqual(self.store.mock_calls, [])


class AuditRpc(_CoreCase):
    def setUp(self):
        super().setUp()
        self.plugin = P.Plugin(hermes_ctx=None)
        self.store = Mock()
        self.plugin._store = self.store
        self.run = self.make_run(self.plugin)
        env = patch.dict(os.environ, {"PARATARO_CORE_RPCS": "audit"})
        env.start()
        self.addCleanup(env.stop)

    def test_post_tool_call_success(self):
        srv, path = self.start(lambda body: (200, {"ok": True}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            self.plugin.post_tool_call(tool_name="terminal", session_id="s1")
        self.assertEqual(srv.requests, [("/rpc", {
            "op": "add_tool", "args": {"run_id": "r1", "tool": "terminal"}, "context": None,
        })])
        self.assertEqual(self.store.mock_calls, [])

    def test_post_api_request_success(self):
        srv, path = self.start(lambda body: (200, {"ok": True}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            self.plugin.post_api_request(session_id="s1",
                                         usage={"prompt_tokens": 10, "completion_tokens": 5})
        self.assertEqual(srv.requests, [("/rpc", {
            "op": "add_usage",
            "args": {"run_id": "r1", "space": "C1", "requester": "U1",
                     "in_tokens": 10, "out_tokens": 5},
            "context": None,
        })])
        self.assertEqual(self.store.mock_calls, [])

    def test_post_api_request_fallback_fields_when_no_context(self):
        self.run.ctx = None
        srv, path = self.start(lambda body: (200, {"ok": True}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            self.plugin.post_api_request(session_id="s1",
                                         usage={"input_tokens": 3, "output_tokens": 4})
        self.assertEqual(srv.requests[0][1]["args"], {
            "run_id": "r1", "space": "-", "requester": "-", "in_tokens": 3, "out_tokens": 4,
        })
        self.assertEqual(self.store.mock_calls, [])

    def test_post_tool_call_failure_logs_without_secrets_no_retry_no_store(self):
        srv, path = self.start(lambda body: (500, {"error": "server-secret-body"}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}), \
                self.assertLogs("parataro", level="WARNING") as logs:
            self.plugin.post_tool_call(tool_name="private-tool-sentinel", session_id="s1")
        self.assertEqual(len(srv.requests), 1)
        self.assertEqual(self.store.mock_calls, [])
        text = "\n".join(logs.output)
        self.assertIn("post_tool_call", text)
        self.assertIn("add_tool", text)
        self.assertIn("500", text)
        for secret in ("private-tool-sentinel", "server-secret-body", "r1"):
            self.assertNotIn(secret, text)

    def test_post_api_request_failure_logs_without_secrets_no_retry_no_store(self):
        srv, path = self.start(lambda body: (500, {"error": "server-secret-body"}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}), \
                self.assertLogs("parataro", level="WARNING") as logs:
            self.plugin.post_api_request(session_id="s1",
                                         usage={"prompt_tokens": 98765, "completion_tokens": 54321})
        self.assertEqual(len(srv.requests), 1)
        self.assertEqual(self.store.mock_calls, [])
        text = "\n".join(logs.output)
        self.assertIn("post_api_request", text)
        self.assertIn("add_usage", text)
        self.assertIn("500", text)
        for secret in ("98765", "54321", "server-secret-body", "C1", "U1"):
            self.assertNotIn(secret, text)

    def test_unexpected_exception_logs_class_only_and_ignores_ok_false(self):
        with patch.object(cc, "call_rpc", side_effect=RuntimeError("private-arg-sentinel")), \
                self.assertLogs("parataro", level="WARNING") as logs:
            self.plugin.post_tool_call(tool_name="terminal", session_id="s1")
        text = "\n".join(logs.output)
        self.assertIn("RuntimeError", text)
        self.assertNotIn("private-arg-sentinel", text)
        self.assertEqual(self.store.mock_calls, [])

        srv, path = self.start(lambda body: (200, {"ok": False, "error": "invalid run_id"}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}), \
                self.assertLogs("parataro", level="WARNING") as logs:
            self.plugin.post_api_request(session_id="s1", usage={"prompt_tokens": 1})
        self.assertIn("invalid run_id", "\n".join(logs.output))
        self.assertEqual(len(srv.requests), 1)
        self.assertEqual(self.store.mock_calls, [])

    def test_connection_refused_warns_and_never_falls_back(self):
        path = self.refused_path()
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}), \
                self.assertLogs("parataro", level="WARNING") as logs:
            self.plugin.post_api_request(session_id="s1", usage={"prompt_tokens": 1})
        text = "\n".join(logs.output)
        self.assertIn("add_usage", text)
        self.assertIn("socket error", text)
        self.assertEqual(self.store.mock_calls, [])

    def test_no_run_usage_sends_rpc_with_empty_run_id(self):
        srv, path = self.start(lambda body: (200, {"ok": True}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            self.plugin.post_api_request(session_id="missing", usage={"prompt_tokens": 1})
            self.plugin.post_tool_call(tool_name="terminal", session_id="missing")
        self.assertEqual(srv.requests, [("/rpc", {
            "op": "add_usage",
            "args": {"run_id": "", "space": "-", "requester": "-",
                     "in_tokens": 1, "out_tokens": 0},
            "context": None,
        })])
        self.assertEqual(self.store.mock_calls, [])


class JevRpc(_CoreCase):
    def setUp(self):
        super().setUp()
        self.plugin = P.Plugin(hermes_ctx=None)
        self.run = self.make_run(self.plugin, settings={"external_share": "承認"})
        self.args = {"command": "gws drive files list"}
        self.jev = sys.modules.get("parataro.jev") or importlib.import_module("parataro.jev")
        env = patch.dict(os.environ, {"PARATARO_CORE_RPCS": "jev"})
        env.start()
        self.addCleanup(env.stop)
        jev_check = patch.object(self.jev, "check", side_effect=AssertionError("python jev called"))
        self.jev_check = jev_check.start()
        self.addCleanup(jev_check.stop)

    def gate(self, tool="terminal", args=None, settings=None):
        if settings is not None:
            self.run.settings = settings
        return self.plugin.pre_tool_call(tool_name=tool, args=self.args if args is None else args,
                                         session_id="s1")

    def fail_safe_key(self, args=None):
        args = self.args if args is None else args
        try:
            text = json.dumps(args, ensure_ascii=False, sort_keys=True, allow_nan=False)
            digest = hashlib.sha256(text.encode()).hexdigest()[:12]
        except Exception:
            digest = "unserializable"
        return f"parataro:google-check-failed:{digest}:"

    def test_allow_approve_block_pass_through(self):
        for response, expected in (
            ({"ok": True, "action": "allow"}, None),
            ({"ok": True, "action": "approve", "message": "m", "rule_key": "rk"},
             {"action": "approve", "message": "m", "rule_key": "rk"}),
            ({"ok": True, "action": "block", "message": "no"},
             {"action": "block", "message": "no"}),
        ):
            with self.subTest(response=response):
                srv, path = self.start(lambda body, r=response: (200, r))
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
                    result = self.gate(args={"command": "x"})
                self.assertEqual(result, expected)
                self.assertEqual(srv.requests, [("/rpc", {
                    "op": "jev_check",
                    "args": {"tool": "terminal", "tool_args": {"command": "x"},
                             "settings": {"external_share": "承認"}},
                    "context": None,
                })])
        self.jev_check.assert_not_called()

    def test_fail_safe_on_bad_results(self):
        for body in (
            {"ok": False, "error": "invalid tool"},
            {"ok": True},
            {"ok": True, "action": "maybe"},
            {"ok": True, "action": None},
            {"ok": True, "action": ["allow"]},
        ):
            with self.subTest(body=body):
                _, path = self.start(lambda req, b=body: (200, b))
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}), \
                        self.assertLogs("parataro", level="WARNING") as logs:
                    result = self.gate()
                self.assertEqual(result["action"], "approve")
                self.assertNotEqual(result["action"], "allow")
                self.assertEqual(result["message"],
                                 "Google の共有・完全削除の安全確認ができませんでした。実行してよいですか")
                self.assertTrue(result["rule_key"].startswith(self.fail_safe_key()))
                self.assertEqual(logs.output,
                                 ["WARNING:parataro:parataro: Jev Google approval check failed"])
                self.assertNotIn("private-arg", result["rule_key"])

    def test_fail_safe_on_http_500_with_fresh_nonce_and_no_secret_logs(self):
        srv, path = self.start(lambda body: (500, {"error": "server-secret-body"}))
        args = {"command": "private-arg-sentinel"}
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            with self.assertLogs("parataro", level="WARNING") as logs:
                first = self.gate(args=args)
                second = self.gate(args=args)
        self.assertEqual(first["action"], "approve")
        self.assertEqual(second["action"], "approve")
        self.assertTrue(first["rule_key"].startswith(self.fail_safe_key(args)))
        self.assertTrue(second["rule_key"].startswith(self.fail_safe_key(args)))
        self.assertNotEqual(first["rule_key"], second["rule_key"])
        nonce = first["rule_key"].rsplit(":", 1)[1]
        self.assertEqual(len(nonce), 32)
        int(nonce, 16)
        text = "\n".join(logs.output)
        self.assertEqual(logs.output.count("WARNING:parataro:parataro: Jev Google approval check failed"), 2)
        for secret in ("private-arg-sentinel", "server-secret-body"):
            self.assertNotIn(secret, text)
        self.assertEqual(len(srv.requests), 2)

    def test_fail_safe_on_timeout(self):
        _, path = self.start(lambda body: (time.sleep(0.5), (200, {"ok": True, "action": "allow"}))[1])
        original = cc.call_rpc

        def short_timeout(op, args=None, ctx=None, timeout=30.0):
            return original(op, args, ctx, 0.1)
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}), \
                patch.object(cc, "call_rpc", side_effect=short_timeout), \
                self.assertLogs("parataro", level="WARNING") as logs:
            result = self.gate()
        self.assertEqual(result["action"], "approve")
        self.assertTrue(result["rule_key"].startswith(self.fail_safe_key()))
        self.assertEqual(logs.output, ["WARNING:parataro:parataro: Jev Google approval check failed"])

    def test_fail_safe_on_connection_refused(self):
        path = self.refused_path()
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}), \
                self.assertLogs("parataro", level="WARNING") as logs:
            result = self.gate()
        self.assertEqual(result["action"], "approve")
        self.assertNotEqual(result["action"], "allow")
        self.assertTrue(result["rule_key"].startswith(self.fail_safe_key()))
        self.assertEqual(logs.output, ["WARNING:parataro:parataro: Jev Google approval check failed"])

    def test_fail_safe_on_unexpected_exception_and_unserializable_args(self):
        with patch.object(cc, "call_rpc", side_effect=RuntimeError("private-arg-sentinel")), \
                self.assertLogs("parataro", level="WARNING") as logs:
            result = self.gate()
        self.assertEqual(result["action"], "approve")
        self.assertTrue(result["rule_key"].startswith(self.fail_safe_key()))
        self.assertEqual(logs.output, ["WARNING:parataro:parataro: Jev Google approval check failed"])
        self.assertNotIn("private-arg-sentinel", "\n".join(logs.output))

        srv, path = self.start(lambda body: (200, {"ok": True, "action": "allow"}))
        bad_args = {"content": object()}
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}), \
                self.assertLogs("parataro", level="WARNING"):
            result = self.gate(args=bad_args)
        self.assertEqual(result["action"], "approve")
        self.assertTrue(result["rule_key"].startswith(
            "parataro:google-check-failed:unserializable:"))
        self.assertEqual(srv.requests, [])

    def test_non_gate_tool_never_calls_rpc(self):
        srv, path = self.start(lambda body: (200, {"ok": True, "action": "allow"}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            self.assertIsNone(self.gate(tool="read_file"))
        self.assertEqual(srv.requests, [])
        self.jev_check.assert_not_called()


class ReactionHook(_CoreCase):
    def load_handler(self, home):
        hc = types.ModuleType("hermes_constants")
        hc.get_hermes_home = lambda: home
        spec = importlib.util.spec_from_file_location("parataro_reactions_handler", HANDLER_PATH)
        mod = importlib.util.module_from_spec(spec)
        with patch.dict(sys.modules, {"hermes_constants": hc}):
            spec.loader.exec_module(mod)
        return mod

    def make_db(self, home, post_ts_list):
        db = home / "plugin-data" / "parataro" / "data.db"
        db.parent.mkdir(parents=True)
        con = sqlite3.connect(str(db))
        try:
            con.executescript("""
                CREATE TABLE posts(channel TEXT, ts TEXT);
                CREATE TABLE patrols(space TEXT);
                CREATE TABLE reactions(channel TEXT, ts TEXT, user TEXT, reaction TEXT,
                                       added INTEGER, at REAL);
            """)
            for ts in post_ts_list:
                con.execute("INSERT INTO posts VALUES(?,?)", ("C1", ts))
            con.commit()
        finally:
            con.close()
        return db

    def test_flag_off_writes_sqlite_with_timeout_10_and_zero_rpc(self):
        srv, path = self.start(lambda body: (200, {"ok": True}))
        home = Path(self.tmp)
        db = self.make_db(home, ["1.0", "1.1", "1.2"])
        handler = self.load_handler(home)
        real_connect = sqlite3.connect
        timeouts = []

        def spy(*a, **kw):
            timeouts.append(kw.get("timeout"))
            return real_connect(*a, **kw)
        for i, raw in enumerate((None, "", "   ")):
            with self.subTest(raw=raw), patch.dict(os.environ, {}), \
                    patch.object(sqlite3, "connect", side_effect=spy):
                if raw is None:
                    os.environ.pop("PARATARO_CORE_RPCS", None)
                else:
                    os.environ["PARATARO_CORE_RPCS"] = raw
                os.environ["PARATARO_CORE_SOCKET"] = path
                handler.handle("reaction:added", {
                    "channel_id": "C1", "message_ts": f"1.{i}", "user_id": "U1", "reaction": "eyes",
                })
        self.assertEqual(timeouts, [10, 10, 10])
        self.assertEqual(srv.requests, [])
        con = real_connect(str(db))
        try:
            rows = con.execute("SELECT channel, ts, user, reaction, added FROM reactions ORDER BY ts").fetchall()
        finally:
            con.close()
        self.assertEqual(rows, [
            ("C1", "1.0", "U1", "eyes", 1),
            ("C1", "1.1", "U1", "eyes", 1),
            ("C1", "1.2", "U1", "eyes", 1),
        ])

    def test_flag_off_no_db_is_noop(self):
        srv, path = self.start(lambda body: (200, {"ok": True}))
        home = Path(self.tmp)
        handler = self.load_handler(home)
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            os.environ.pop("PARATARO_CORE_RPCS", None)
            handler.handle("reaction:added", {"channel_id": "C1", "message_ts": "1.0"})
        self.assertEqual(srv.requests, [])

    def test_rpc_enabled_flags_send_record_reaction_without_sqlite(self):
        srv, path = self.start(lambda body: (200, {"ok": True}))
        home = Path(self.tmp)
        handler = self.load_handler(home)
        context = {"channel_id": "C1", "message_ts": "1.0", "user_id": "U1", "reaction": "eyes"}
        for flag in ("reaction", "all", "record_reaction"):
            with self.subTest(flag=flag), patch.dict(
                    os.environ, {"PARATARO_CORE_RPCS": flag, "PARATARO_CORE_SOCKET": path}), \
                    patch.object(sqlite3, "connect", side_effect=AssertionError("sqlite called")):
                handler.handle("reaction:added", context)
        self.assertEqual(len(srv.requests), 3)
        for req_path, body in srv.requests:
            self.assertEqual(req_path, "/rpc")
            self.assertEqual(body, {
                "op": "record_reaction",
                "args": {"channel": "C1", "ts": "1.0", "user_id": "U1",
                         "reaction": "eyes", "added": True},
                "context": None,
            })
        with patch.dict(os.environ, {"PARATARO_CORE_RPCS": "reaction",
                                     "PARATARO_CORE_SOCKET": path}):
            handler.handle("reaction:removed", context)
        self.assertEqual(srv.requests[-1][1]["args"]["added"], False)
        self.assertFalse((home / "plugin-data").exists())

    def test_other_flags_stay_on_sqlite_path(self):
        srv, path = self.start(lambda body: (200, {"ok": True}))
        home = Path(self.tmp)
        handler = self.load_handler(home)
        with patch.dict(os.environ, {"PARATARO_CORE_RPCS": "cron, audit, jev",
                                     "PARATARO_CORE_SOCKET": path}):
            handler.handle("reaction:added", {"channel_id": "C1", "message_ts": "1.0"})
        self.assertEqual(srv.requests, [])

    def test_rpc_failures_log_warning_and_never_raise(self):
        home = Path(self.tmp)
        handler = self.load_handler(home)
        context = {"channel_id": "C1", "message_ts": "1.0", "user_id": "U-secret",
                   "reaction": "eyes-secret"}
        refused = self.refused_path()
        with patch.dict(os.environ, {"PARATARO_CORE_RPCS": "reaction",
                                     "PARATARO_CORE_SOCKET": refused}), \
                self.assertLogs("parataro", level="WARNING") as logs:
            handler.handle("reaction:added", context)
        text = "\n".join(logs.output)
        self.assertIn("record_reaction", text)
        for secret in ("U-secret", "eyes-secret"):
            self.assertNotIn(secret, text)

        for status, payload in ((500, {"error": "server-secret-body"}),
                                (200, {"ok": False, "error": "domain-secret"}),
                                (200, b"not json")):
            with self.subTest(status=status, payload=payload):
                _, path = self.start(lambda body, s=status, p=payload: (s, p))
                with patch.dict(os.environ, {"PARATARO_CORE_RPCS": "reaction",
                                             "PARATARO_CORE_SOCKET": path}), \
                        self.assertLogs("parataro", level="WARNING") as logs:
                    handler.handle("reaction:added", context)
                text = "\n".join(logs.output)
                self.assertIn("record_reaction", text)
                for secret in ("U-secret", "eyes-secret", "server-secret-body", "domain-secret"):
                    self.assertNotIn(secret, text)


if __name__ == "__main__":
    unittest.main()
