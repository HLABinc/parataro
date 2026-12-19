"""parataro-core クライアントと読み取り6道具・書き込み8道具プロキシの単体テスト。Hermes も Slack もなしで動く。"""

import http.server
import importlib
import json
import os
import shutil
import socket
import socketserver
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from tests.test_context import P

cc = P.core_client
C = P.C


class Flag(unittest.TestCase):
    def test_default_is_off(self):
        cron = ("parataro_patrol_set", "parataro_timer_set", "parataro_timer_cancel")
        with patch.dict(os.environ, {}):
            for flag in (None, "", "   "):
                if flag is None:
                    os.environ.pop("PARATARO_CORE_TOOLS", None)
                else:
                    os.environ["PARATARO_CORE_TOOLS"] = flag
                for tool in cc.READ_TOOLS | cc.WRITE_TOOLS | set(cron):
                    self.assertFalse(cc.enabled(tool), tool)

    def test_write_tools_are_the_eight(self):
        self.assertEqual(cc.WRITE_TOOLS, frozenset({
            "parataro_canvas_create", "parataro_canvas_write", "parataro_post",
            "parataro_post_edit", "parataro_post_delete", "parataro_react",
            "parataro_note", "parataro_file_fetch",
        }))

    def test_is_write_tool(self):
        for tool in cc.WRITE_TOOLS:
            self.assertTrue(cc.is_write_tool(tool), tool)
        for tool in cc.READ_TOOLS | {"parataro_patrol_set", "parataro_timer_set",
                                     "parataro_timer_cancel", "unknown"}:
            self.assertFalse(cc.is_write_tool(tool), tool)

    def test_read_tools_are_the_six(self):
        self.assertEqual(cc.READ_TOOLS, frozenset({
            "parataro_canvas_read", "parataro_delivery_prefs", "parataro_thread_read",
            "parataro_timer_list", "parataro_user_email", "parataro_my_records",
        }))

    def test_read_enables_only_the_six_read_tools(self):
        with patch.dict(os.environ, {"PARATARO_CORE_TOOLS": "read"}):
            for tool in cc.READ_TOOLS:
                self.assertTrue(cc.enabled(tool), tool)
            for tool in cc.WRITE_TOOLS | {"parataro_patrol_set", "parataro_timer_set", "parataro_timer_cancel"}:
                self.assertFalse(cc.enabled(tool), tool)

    def test_write_enables_only_the_eight_write_tools(self):
        with patch.dict(os.environ, {"PARATARO_CORE_TOOLS": "write"}):
            for tool in cc.WRITE_TOOLS:
                self.assertTrue(cc.enabled(tool), tool)
            for tool in cc.READ_TOOLS | {"parataro_patrol_set", "parataro_timer_set", "parataro_timer_cancel"}:
                self.assertFalse(cc.enabled(tool), tool)

    def test_all_enables_all_fourteen_but_not_cron_or_unknown(self):
        with patch.dict(os.environ, {"PARATARO_CORE_TOOLS": "all"}):
            for tool in cc.READ_TOOLS | cc.WRITE_TOOLS:
                self.assertTrue(cc.enabled(tool), tool)
            for tool in ("parataro_patrol_set", "parataro_timer_set", "parataro_timer_cancel", "unknown"):
                self.assertFalse(cc.enabled(tool), tool)

    def test_single_write_canary_enables_only_that_tool(self):
        with patch.dict(os.environ, {"PARATARO_CORE_TOOLS": "parataro_note"}):
            self.assertTrue(cc.enabled("parataro_note"))
            for tool in (cc.READ_TOOLS | cc.WRITE_TOOLS) - {"parataro_note"}:
                self.assertFalse(cc.enabled(tool), tool)
            for tool in ("parataro_patrol_set", "parataro_timer_set", "parataro_timer_cancel"):
                self.assertFalse(cc.enabled(tool), tool)

    def test_cron_tools_stay_disabled_even_when_named(self):
        for flag in ("write", "all", "parataro_patrol_set", "parataro_timer_set", "parataro_timer_cancel"):
            with self.subTest(flag=flag), patch.dict(os.environ, {"PARATARO_CORE_TOOLS": flag}):
                for tool in ("parataro_patrol_set", "parataro_timer_set", "parataro_timer_cancel"):
                    self.assertFalse(cc.enabled(tool), tool)

    def test_comma_separated_single_tool(self):
        with patch.dict(os.environ, {"PARATARO_CORE_TOOLS": "parataro_timer_list"}):
            self.assertTrue(cc.enabled("parataro_timer_list"))
            for tool in cc.READ_TOOLS - {"parataro_timer_list"}:
                self.assertFalse(cc.enabled(tool), tool)

    def test_comma_separated_multiple_tools_with_spaces(self):
        with patch.dict(os.environ, {"PARATARO_CORE_TOOLS": " parataro_timer_list , parataro_canvas_read "}):
            self.assertTrue(cc.enabled("parataro_timer_list"))
            self.assertTrue(cc.enabled("parataro_canvas_read"))
            self.assertFalse(cc.enabled("parataro_user_email"))

    def test_default_socket_path_and_override(self):
        with patch.dict(os.environ, {}):
            os.environ.pop("PARATARO_CORE_SOCKET", None)
            self.assertEqual(cc.socket_path(), "/run/parataro-core/core.sock")
            os.environ["PARATARO_CORE_SOCKET"] = "/tmp/other.sock"
            self.assertEqual(cc.socket_path(), "/tmp/other.sock")


class ContextJson(unittest.TestCase):
    def test_all_call_context_fields(self):
        ctx = C.RunContext(kind=C.SPLIT_VIEW, requester="U1", space="C1", chat_id="D1",
                           thread_ts="1700000000.123", viewing="C9", personal_canvas_owner="U1",
                           space_canvas_of="C9", can_post_to_space=False,
                           readable_canvas_ids=frozenset({"F2", "F1"}))
        got = cc.context_dict(ctx, "sess-1", "run-7", "patrol")
        self.assertEqual(got, {
            "session_id": "sess-1",
            "kind": "split_view",
            "requester": "U1",
            "chat_id": "D1",
            "space": "C1",
            "thread_ts": "1700000000.123",
            "viewing": "C9",
            "personal_canvas_owner": "U1",
            "space_canvas_of": "C9",
            "can_post_to_space": False,
            "readable_canvas_ids": ["F1", "F2"],
            "run_id": "run-7",
            "trigger": "patrol",
        })
        json.dumps(got)

    def test_run_id_and_trigger_default_empty(self):
        ctx = C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None,
                        message_text="hi", channel_info={"is_channel": True, "is_private": False},
                        scheduled=False)
        got = cc.context_dict(ctx, "sess-1")
        self.assertEqual((got["run_id"], got["trigger"]), ("", ""))

    def test_non_member_and_none_context(self):
        ctx = C.RunContext(kind=C.SPLIT_VIEW, requester="U1", space=None, chat_id="D1",
                           viewing="C9", personal_canvas_owner="U1", space_canvas_of=None)
        got = cc.context_dict(ctx, "s2")
        self.assertEqual(got["readable_canvas_ids"], [])
        self.assertIsNone(cc.context_dict(None, "s2"))

    def test_resolved_group_context(self):
        ctx = C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id="1.2",
                        message_text="hi", channel_info={"is_channel": True, "is_private": False},
                        scheduled=False)
        got = cc.context_dict(C.with_canvases(ctx, "F1", "F2"), "s3")
        self.assertEqual(got["kind"], C.PUBLIC)
        self.assertIsNone(got["viewing"])
        self.assertTrue(got["can_post_to_space"])
        self.assertEqual(got["readable_canvas_ids"], ["F1", "F2"])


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


class _FakeCtx:
    def __init__(self):
        self.tools = {}

    def register_hook(self, *args, **kwargs):
        pass

    def register_tool(self, **kwargs):
        self.tools[kwargs["name"]] = kwargs["handler"]


def _registered():
    ctx = _FakeCtx()
    approval_ui = importlib.import_module("parataro.approval_ui")
    with patch.object(P.threading, "Thread"), patch.object(approval_ui, "install", return_value=False):
        P.register(ctx)
    return ctx.tools, ctx._parataro


class _CoreCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="pc-", dir="/tmp")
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


class Wire(_CoreCase):
    def test_request_shape_and_ok_true(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "found": True, "content": "本文"}))
        ctx = {"session_id": "s1", "kind": "public_channel"}
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            out = cc.call_tool("parataro_canvas_read", {"canvas_id": "F1"}, ctx)
        self.assertEqual(out, {"ok": True, "found": True, "content": "本文"})
        self.assertEqual(srv.requests, [("/tool", {
            "tool": "parataro_canvas_read", "args": {"canvas_id": "F1"}, "context": ctx,
        })])

    def test_ok_false_passes_through(self):
        srv, path = self.serve(lambda body: (200, {"ok": False, "error": "だめ"}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            out = cc.call_tool("parataro_canvas_read", {}, None)
        self.assertEqual(out, {"ok": False, "error": "だめ"})

    def test_non_200_and_bad_json_raise_core_error(self):
        for status in (500, 503, 504):
            with self.subTest(status=status):
                srv, path = self.serve(lambda body, s=status: (s, {"error": "secret-body"}))
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
                    with self.assertRaises(cc.CoreError) as cm:
                        cc.call_tool("parataro_timer_list", {}, None)
                self.assertEqual(str(cm.exception), f"HTTP {status}")
                self.assertNotIn("secret-body", str(cm.exception))
        srv, path = self.serve(lambda body: (200, b"not json"))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            with self.assertRaises(cc.CoreError) as cm:
                cc.call_tool("parataro_timer_list", {}, None)
        self.assertEqual(str(cm.exception), "invalid JSON")

    def test_200_without_bool_ok_raises_core_error(self):
        for body in ({}, [], "str", {"ok": "true"}, {"ok": None}):
            with self.subTest(body=body):
                srv, path = self.serve(lambda req, b=body: (200, b))
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
                    with self.assertRaises(cc.CoreError) as cm:
                        cc.call_tool("parataro_timer_list", {}, None)
                self.assertEqual(str(cm.exception), "invalid JSON response")

    def test_connection_refused_and_timeout(self):
        path = os.path.join(self.tmp, "refused.sock")
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        sock.bind(path)
        sock.close()
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            with self.assertRaises(cc.CoreError) as cm:
                cc.call_tool("parataro_timer_list", {}, None)
        self.assertIn("socket error", str(cm.exception))

        def slow(body):
            time.sleep(0.5)
            return 200, {"ok": True}

        srv, path = self.serve(slow)
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
            with self.assertRaises(cc.CoreError) as cm:
                cc.call_tool("parataro_timer_list", {}, None, timeout=0.1)
        self.assertEqual(str(cm.exception), "timeout")


class Proxy(_CoreCase):
    def setUp(self):
        super().setUp()
        self.tools, self.plugin = _registered()
        self.ctx = C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None,
                             message_text="", channel_info=None, scheduled=False)
        self.args = {"canvas_id": "private-canvas-id-xyz", "extra": "private-arg-sentinel"}

    def _run(self, sid="s1"):
        self.plugin._runs[sid] = P.Run(run_id="r", trigger="message", ctx=self.ctx, started_at=0)

    def test_flag_off_never_touches_socket(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "email": "core@example.com"}))
        self._run()
        for flag in ("", None):
            with self.subTest(flag=flag), patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
                if flag is None:
                    os.environ.pop("PARATARO_CORE_TOOLS", None)
                else:
                    os.environ["PARATARO_CORE_TOOLS"] = flag
                with patch.object(P.slack, "user_email", return_value="python@example.com"):
                    out = self.tools["parataro_user_email"]({"user_id": "U1"}, session_id="s1")
                self.assertEqual(json.loads(out), {"ok": True, "email": "python@example.com"})
        self.assertEqual(srv.requests, [])

    def test_write_tools_are_not_proxied(self):
        srv, path = self.serve(lambda body: (200, {"ok": True}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "read"}):
            out = self.tools["parataro_note"]({"text": "x"}, session_id="missing")
        self.assertEqual(json.loads(out), {"ok": False, "error": "この実行のコンテキストが確定していません"})
        self.assertEqual(srv.requests, [])

    def test_cron_tool_name_in_flag_is_never_proxied(self):
        srv, path = self.serve(lambda body: (200, {"ok": True}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "parataro_patrol_set"}):
            out = self.tools["parataro_post"]({"text": "x"}, session_id="missing")
        self.assertEqual(json.loads(out), {"ok": False, "error": "この実行のコンテキストが確定していません"})
        self.assertEqual(srv.requests, [])

    def test_200_ok_true_and_ok_false_pass_through_without_fallback(self):
        for body in ({"ok": True, "found": True, "content": "x"},
                     {"ok": False, "error": "core-denied"}):
            with self.subTest(body=body):
                srv, path = self.serve(lambda req, b=body: (200, b))
                self._run()
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "read"}):
                    out = self.tools["parataro_canvas_read"](self.args, session_id="s1")
                self.assertEqual(json.loads(out), body)
                self.assertEqual(srv.requests, [("/tool", {
                    "tool": "parataro_canvas_read", "args": self.args,
                    "context": cc.context_dict(self.ctx, "s1", "r", "message"),
                })])

    def test_missing_context_sent_as_null_for_core_to_reject(self):
        srv, path = self.serve(lambda body: (200, {"ok": False, "error": "この実行のコンテキストが確定していません"}))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "read"}):
            out = self.tools["parataro_canvas_read"]({"canvas_id": "F"}, session_id="missing")
        self.assertEqual(json.loads(out), {"ok": False, "error": "この実行のコンテキストが確定していません"})
        self.assertIsNone(srv.requests[0][1]["context"])

    def test_http_errors_fall_back_without_leaking_args(self):
        for status in (500, 503, 504):
            with self.subTest(status=status):
                srv, path = self.serve(lambda body, s=status: (s, {"error": "server-secret-body"}))
                self._run()
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "read"}):
                    with self.assertLogs("parataro", level="WARNING") as logs:
                        out = self.tools["parataro_canvas_read"](self.args, session_id="s1")
                self.assertEqual(json.loads(out), {"ok": True, "found": False})
                text = "\n".join(logs.output)
                self.assertIn("parataro_canvas_read", text)
                self.assertIn(str(status), text)
                for secret in ("private-arg-sentinel", "private-canvas-id-xyz", "server-secret-body"):
                    self.assertNotIn(secret, text)
                self.assertEqual(len(srv.requests), 1)

    def test_connection_refused_falls_back_without_leaking_args(self):
        path = os.path.join(self.tmp, "refused.sock")
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        sock.bind(path)
        sock.close()
        self._run()
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "read"}):
            with self.assertLogs("parataro", level="WARNING") as logs:
                out = self.tools["parataro_canvas_read"](self.args, session_id="s1")
        self.assertEqual(json.loads(out), {"ok": True, "found": False})
        text = "\n".join(logs.output)
        self.assertIn("parataro_canvas_read", text)
        self.assertIn("socket error", text)
        self.assertNotIn("private-arg-sentinel", text)
        self.assertNotIn("private-canvas-id-xyz", text)

    def test_context_serialization_error_falls_back_without_leaking_args(self):
        self._run()
        with patch.dict(os.environ, {"PARATARO_CORE_TOOLS": "read"}), \
                patch.object(cc, "context_dict", side_effect=TypeError("private-arg-sentinel")):
            with self.assertLogs("parataro", level="WARNING") as logs:
                out = self.tools["parataro_canvas_read"](self.args, session_id="s1")
        self.assertEqual(json.loads(out), {"ok": True, "found": False})
        text = "\n".join(logs.output)
        self.assertIn("parataro_canvas_read", text)
        self.assertIn("TypeError", text)
        self.assertNotIn("private-arg-sentinel", text)
        self.assertNotIn("private-canvas-id-xyz", text)

    def test_timeout_falls_back_without_leaking_args(self):
        self._run()
        with patch.dict(os.environ, {"PARATARO_CORE_TOOLS": "read"}), \
                patch.object(cc, "call_tool", side_effect=cc.CoreError("timeout")):
            with self.assertLogs("parataro", level="WARNING") as logs:
                out = self.tools["parataro_canvas_read"](self.args, session_id="s1")
        self.assertEqual(json.loads(out), {"ok": True, "found": False})
        text = "\n".join(logs.output)
        self.assertIn("parataro_canvas_read", text)
        self.assertIn("timeout", text)
        self.assertNotIn("private-arg-sentinel", text)

    def test_user_email_with_and_without_run_context(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "email": "core@example.com"}))
        self._run()
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "read"}), \
                patch.object(P.slack, "user_email", side_effect=AssertionError("python handler called")):
            out = self.tools["parataro_user_email"]({"user_id": "U9"}, session_id="s1")
            self.assertEqual(json.loads(out), {"ok": True, "email": "core@example.com"})
            self.assertEqual(srv.requests[-1][1]["context"], cc.context_dict(self.ctx, "s1", "r", "message"))

            out = self.tools["parataro_user_email"]({"user_id": "U9"}, session_id="not-registered")
            self.assertEqual(json.loads(out), {"ok": True, "email": "core@example.com"})
            self.assertIsNone(srv.requests[-1][1]["context"])

            out = self.tools["parataro_user_email"]({"user_id": "U9"})
            self.assertEqual(json.loads(out), {"ok": True, "email": "core@example.com"})
            self.assertIsNone(srv.requests[-1][1]["context"])


class WriteProxy(_CoreCase):
    def setUp(self):
        super().setUp()
        self.tools, self.plugin = _registered()
        self.ctx = C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None,
                             message_text="", channel_info=None, scheduled=False)

    def _run(self, sid="s1", ctx=None):
        run = P.Run(run_id="r1", trigger="patrol", ctx=ctx or self.ctx, started_at=0)
        self.plugin._runs[sid] = run
        return run

    def _refused_path(self):
        path = os.path.join(self.tmp, f"refused-{time.time_ns()}.sock")
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        sock.bind(path)
        sock.close()
        return path

    def test_write_ok_true_and_ok_false_pass_through_without_fallback(self):
        for body in ({"ok": True, "noted": 1}, {"ok": False, "error": "core-denied"}):
            with self.subTest(body=body):
                srv, path = self.serve(lambda req, b=body: (200, b))
                self._run()
                spy = Mock(side_effect=AssertionError("python fallback called"))
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "write"}), \
                        patch.object(self.plugin, "_run_for", spy):
                    out = self.tools["parataro_note"]({"text": "x"}, session_id="s1")
                self.assertEqual(json.loads(out), body)
                self.assertEqual(spy.call_count, 0)
                self.assertEqual(srv.requests, [("/tool", {
                    "tool": "parataro_note", "args": {"text": "x"},
                    "context": cc.context_dict(self.ctx, "s1", "r1", "patrol"),
                })])

    def test_write_core_errors_never_fall_back_and_log_no_secrets(self):
        args = {"text": "private-arg-sentinel"}
        refused = self._refused_path()
        _, path500 = self.serve(lambda body: (500, {"error": "server-secret-body"}))
        _, path504 = self.serve(lambda body: (504, {"error": "server-secret-body"}))
        _, path_bad = self.serve(lambda body: (200, b"not json"))
        for label, path, reason in (("refused", refused, "socket error"), ("500", path500, "500"),
                                    ("504", path504, "504"), ("bad-json", path_bad, "invalid JSON")):
            with self.subTest(label=label):
                self._run()
                spy = Mock(side_effect=AssertionError("python fallback called"))
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "write"}), \
                        patch.object(self.plugin, "_run_for", spy):
                    with self.assertLogs("parataro", level="WARNING") as logs:
                        out = self.tools["parataro_post"](args, session_id="s1")
                self.assertEqual(json.loads(out),
                                 {"ok": False, "error": "parataro-core との通信に失敗しました"})
                self.assertEqual(spy.call_count, 0)
                text = "\n".join(logs.output)
                self.assertIn("parataro_post", text)
                self.assertIn(reason, text)
                for secret in ("private-arg-sentinel", "server-secret-body"):
                    self.assertNotIn(secret, text)

    def test_write_unexpected_error_never_falls_back_and_logs_class_only(self):
        self._run()
        spy = Mock(side_effect=AssertionError("python fallback called"))
        with patch.dict(os.environ, {"PARATARO_CORE_TOOLS": "write"}), \
                patch.object(cc, "context_dict", side_effect=RuntimeError("private-arg-sentinel")), \
                patch.object(self.plugin, "_run_for", spy):
            with self.assertLogs("parataro", level="WARNING") as logs:
                out = self.tools["parataro_post"]({"text": "private-arg-sentinel"}, session_id="s1")
        self.assertEqual(json.loads(out), {"ok": False, "error": "parataro-core との通信に失敗しました"})
        self.assertEqual(spy.call_count, 0)
        text = "\n".join(logs.output)
        self.assertIn("parataro_post", text)
        self.assertIn("RuntimeError", text)
        self.assertNotIn("private-arg-sentinel", text)

    def test_canvas_create_updates_readable_canvas_ids(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "created": True, "canvas_id": "Fnew"}))
        dm = C.resolve(chat_id="D1", chat_type="dm", user_id="U1", thread_id=None,
                       message_text="", channel_info=None, scheduled=False)
        run = self._run(ctx=dm)
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "write"}), \
                patch.object(self.plugin, "_run_for", Mock(side_effect=AssertionError("fallback"))):
            out = self.tools["parataro_canvas_create"]({"target": "personal"}, session_id="s1")
        self.assertEqual(json.loads(out), {"ok": True, "created": True, "canvas_id": "Fnew"})
        self.assertEqual(run.ctx.readable_canvas_ids, {"Fnew"})
        self.assertEqual(srv.requests[0][1]["context"]["run_id"], "r1")

        _, path2 = self.serve(lambda body: (200, {"ok": True, "created": True, "canvas_id": "Fspace"}))
        run2 = self._run(sid="s2")
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path2, "PARATARO_CORE_TOOLS": "write"}), \
                patch.object(self.plugin, "_run_for", Mock(side_effect=AssertionError("fallback"))), \
                patch.object(self.plugin, "_canvas_of", side_effect=lambda owner: {"U1": "Fp"}.get(owner)):
            out = self.tools["parataro_canvas_create"]({"target": "space"}, session_id="s2")
        self.assertEqual(json.loads(out)["canvas_id"], "Fspace")
        self.assertEqual(run2.ctx.readable_canvas_ids, {"Fp", "Fspace"})

    def test_canvas_write_invalidates_canvas_cache_after_success(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "written": True, "canvas_id": "Ftarget"}))
        self._run()
        self.plugin._canvas_cache["Ftarget"] = (123.0, "old")
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "write"}), \
                patch.object(self.plugin, "_run_for", Mock(side_effect=AssertionError("fallback"))):
            out = self.tools["parataro_canvas_write"](
                {"target": "space", "operation": "insert_at_end", "markdown": "x"}, session_id="s1")
        self.assertEqual(json.loads(out), {"ok": True, "written": True, "canvas_id": "Ftarget"})
        self.assertNotIn("Ftarget", self.plugin._canvas_cache)

    def test_file_fetch_strips_host_path_and_tracks_fetched(self):
        srv, path = self.serve(lambda body: (200, {
            "ok": True, "sandbox_path": "/root/.hermes/x", "name": "n", "mimetype": "text/plain",
            "size": 3, "host_path": "/home/hermes/cache/documents/x",
        }))
        run = self._run()
        spy = Mock(side_effect=AssertionError("python fallback called"))
        with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "write"}), \
                patch.object(self.plugin, "_run_for", spy):
            out = self.tools["parataro_file_fetch"]({"file_id": "F1"}, session_id="s1")
        self.assertEqual(json.loads(out), {
            "ok": True, "sandbox_path": "/root/.hermes/x", "name": "n",
            "mimetype": "text/plain", "size": 3,
        })
        self.assertEqual(run.fetched, ["/home/hermes/cache/documents/x"])
        self.assertEqual(spy.call_count, 0)

    def test_file_fetch_always_strips_host_path_even_failed_or_missing_run(self):
        for body, session_id in (({"ok": True, "host_path": "/secret/path"}, "missing"),
                                 ({"ok": False, "error": "no", "host_path": "/secret/path"}, "s1")):
            with self.subTest(body=body, session_id=session_id):
                srv, path = self.serve(lambda req, b=body: (200, b))
                if session_id == "s1":
                    self._run()
                with patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path, "PARATARO_CORE_TOOLS": "write"}):
                    out = self.tools["parataro_file_fetch"]({"file_id": "F1"}, session_id=session_id)
                got = json.loads(out)
                self.assertNotIn("host_path", got)
                self.assertEqual(got.get("ok"), body["ok"])
                if session_id == "s1":
                    self.assertEqual(self.plugin._runs["s1"].fetched, [])

    def test_flag_off_write_tool_runs_python_handler_with_zero_socket_calls(self):
        srv, path = self.serve(lambda body: (200, {"ok": True, "noted": 99}))
        self._run()
        store = Mock()
        store.note.return_value = 1
        self.plugin._store = store
        for flag in ("", None, "   "):
            with self.subTest(flag=flag), patch.dict(os.environ, {"PARATARO_CORE_SOCKET": path}):
                if flag is None:
                    os.environ.pop("PARATARO_CORE_TOOLS", None)
                else:
                    os.environ["PARATARO_CORE_TOOLS"] = flag
                out = self.tools["parataro_note"]({"text": "x"}, session_id="s1")
                self.assertEqual(json.loads(out), {"ok": True, "noted": 1})
        self.assertEqual(store.note.call_count, 3)
        self.assertEqual(srv.requests, [])


if __name__ == "__main__":
    unittest.main()
