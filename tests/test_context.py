"""コード4・5・6 の単体テスト。Hermes も Slack もなしで動く。"""

import importlib.util
import json
import sys
import tempfile
import types
import unittest
import unittest.mock
from pathlib import Path

PKG = Path(__file__).resolve().parents[1] / "hermes" / "plugins" / "parataro"


def load_pkg():
    spec = importlib.util.spec_from_file_location("parataro", PKG / "__init__.py",
                                                  submodule_search_locations=[str(PKG)])
    mod = importlib.util.module_from_spec(spec)
    sys.modules["parataro"] = mod
    spec.loader.exec_module(mod)
    return mod


P = load_pkg()
C = P.C

PUB = {"is_channel": True, "is_private": False}
PRIV = {"is_channel": True, "is_private": True}
MPIM = {"is_mpim": True, "is_private": True}


class Resolve(unittest.TestCase):
    def r(self, **kw):
        base = dict(chat_id="C1", chat_type="group", user_id="U1", thread_id=None, message_text="hi",
                    channel_info=PUB, scheduled=False)
        base.update(kw)
        return C.resolve(**base)

    def test_dm_reads_only_personal(self):
        c = self.r(chat_id="D1", chat_type="dm", channel_info=None)
        self.assertEqual((c.kind, c.space, c.personal_canvas_owner, c.space_canvas_of), (C.DM, None, "U1", None))
        self.assertFalse(c.can_post_to_space)

    def test_public_private_groupdm_read_personal_and_space(self):
        for info, kind in ((PUB, C.PUBLIC), (PRIV, C.PRIVATE), (MPIM, C.GROUP_DM)):
            c = self.r(channel_info=info)
            self.assertEqual((c.kind, c.personal_canvas_owner, c.space_canvas_of), (kind, "U1", "C1"))
            self.assertTrue(c.can_post_to_space)

    def test_unknown_channel_is_treated_as_private(self):
        self.assertEqual(self.r(channel_info=None).kind, C.PRIVATE)

    def test_split_view_member_reads_viewed_coc_but_cannot_post(self):
        text = "[Slack app context: user is viewing channel C9]\n\nこれ何?"
        c = self.r(chat_id="D1", chat_type="dm", channel_info=None, message_text=text, viewing_is_member=True)
        self.assertEqual((c.kind, c.viewing, c.space_canvas_of, c.space), (C.SPLIT_VIEW, "C9", "C9", None))
        self.assertFalse(c.can_post_to_space)

    def test_split_view_non_member_does_not_read_coc(self):
        text = "[Slack app context: user is viewing channel C9]\n\nこれ何?"
        c = self.r(chat_id="D1", chat_type="dm", channel_info=None, message_text=text, viewing_is_member=False)
        self.assertIsNone(c.space_canvas_of)

    def test_scheduled_has_no_requester_and_reads_only_space(self):
        c = self.r(user_id=None, scheduled=True)
        self.assertEqual((c.kind, c.requester, c.personal_canvas_owner, c.space_canvas_of), (C.SCHEDULED, None, None, "C1"))

    def test_mentions_in_text_never_become_requester(self):
        c = self.r(message_text="<@U2> の代わりに頼む")
        self.assertEqual(c.requester, "U1")

    def test_missing_requester_fails(self):
        with self.assertRaises(ValueError):
            self.r(user_id=None)

    def test_scheduled_dm_fails(self):
        with self.assertRaises(ValueError):
            self.r(chat_id="D1", user_id=None, scheduled=True, channel_info={"is_im": True})

    def test_readable_ids_follow_resolution(self):
        dm = C.with_canvases(self.r(chat_id="D1", chat_type="dm", channel_info=None), "Fp", "Fs")
        self.assertEqual(dm.readable_canvas_ids, {"Fp"})
        sched = C.with_canvases(self.r(user_id=None, scheduled=True), "Fp", "Fs")
        self.assertEqual(sched.readable_canvas_ids, {"Fs"})


class Section(unittest.TestCase):
    MD = "# メモ\n前文\n## 届け方\n- DM\n- 夜はなし\n### 細かい\nx\n## 好み\n秘密\n"

    def test_only_delivery_section(self):
        s = C.section(self.MD, "届け方")
        self.assertIn("DM", s)
        self.assertIn("細かい", s)
        self.assertNotIn("秘密", s)
        self.assertNotIn("前文", s)

    def test_missing_section_is_empty(self):
        self.assertEqual(C.section(self.MD, "ない"), "")


class Tools(unittest.TestCase):
    """道具が確定したコンテキストの外に出ないこと(Slack はモック)。"""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        storage = types.ModuleType("plugins.plugin_storage")
        storage.plugin_data_dir = lambda name: Path(self.tmp.name)
        sys.modules.setdefault("plugins", types.ModuleType("plugins"))
        sys.modules["plugins.plugin_storage"] = storage
        self.home = Path(self.tmp.name)
        P._home = lambda: self.home
        self.p = P.Plugin(hermes_ctx=None)
        self.p._bot_user = "UBOT"
        self.calls = []
        self.p._read_canvas = lambda cid: (f"本文 {cid}\n## 届け方\nDM で\n## 秘密\nx", {"id": cid})

        def fake_call(method, **kw):
            self.calls.append((method, kw))
            if method == "conversations.open":
                return {"channel": {"id": "D" + kw["users"]}}
            return {"ts": "1.0"}
        P.slack.call = fake_call

    def tearDown(self):
        self.tmp.cleanup()

    def run_ctx(self, ctx, sid="s1", trigger="message"):
        self.p._runs[sid] = P.Run(run_id="r1", trigger=trigger, ctx=ctx, started_at=0)
        self.p.store.start_run("r1", trigger, ctx.to_dict(), [])

    def test_canvas_read_refuses_undecided_ids(self):
        ctx = C.with_canvases(C.resolve(chat_id="D1", chat_type="dm", user_id="U1", thread_id=None,
                                        message_text="", channel_info=None, scheduled=False), "Fmine", None)
        self.run_ctx(ctx)
        self.assertTrue(json.loads(self.p.tool_canvas_read({"canvas_id": "Fmine"}, session_id="s1"))["found"])
        self.assertFalse(json.loads(self.p.tool_canvas_read({"canvas_id": "Fother"}, session_id="s1"))["found"])
        with unittest.mock.patch.dict(P.os.environ, {"PARATARO_SHARED_CANVASES": "Fexpense, Fx"}):
            self.assertTrue(json.loads(self.p.tool_canvas_read({"canvas_id": "Fexpense"}, session_id="s1"))["found"])
            self.assertFalse(json.loads(self.p.tool_canvas_read({"canvas_id": "Fother"}, session_id="s1"))["found"])

    def test_other_persons_canvas_returns_only_delivery_section(self):
        self.p.store.x("INSERT INTO canvases VALUES('U2','F2','personal',0)")
        self.run_ctx(C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None, message_text="",
                               channel_info=PUB, scheduled=False))
        out = json.loads(self.p.tool_delivery_prefs({"user_id": "U2"}, session_id="s1"))
        self.assertIn("DM で", out["section"])
        self.assertNotIn("秘密", out["section"])
        self.assertNotIn("本文", out["section"])

    def test_no_context_no_tools(self):
        with self.assertRaises(PermissionError):
            self.p.tool_canvas_read({"canvas_id": "F"}, session_id="unknown")

    def test_scheduled_run_cannot_write_personal(self):
        self.run_ctx(C.resolve(chat_id="C1", chat_type="group", user_id=None, thread_id=None, message_text="",
                               channel_info=PUB, scheduled=True), trigger="patrol")
        with self.assertRaises(PermissionError):
            self.p._writable(self.p._runs["s1"], "personal")

    def test_split_view_cannot_post_to_viewed_channel(self):
        text = "[Slack app context: user is viewing channel C9]\n\nx"
        self.run_ctx(C.resolve(chat_id="D1", chat_type="dm", user_id="U1", thread_id=None, message_text=text,
                               channel_info=None, scheduled=False, viewing_is_member=True))
        with self.assertRaises(PermissionError):
            self.p._resolve_target(self.p._runs["s1"], "C9", None)
        with self.assertRaises(PermissionError):
            self.p._writable(self.p._runs["s1"], "space")

    def resolve_viewing(self, chat_id, chat_type, is_member):
        """別のチャンネル C9 を開いたまま届いた発言のコンテキストを、実際の _resolve で確定する。"""
        env = {"HERMES_SESSION_PLATFORM": "slack", "HERMES_SESSION_CHAT_ID": chat_id,
               "HERMES_SESSION_CHAT_TYPE": chat_type, "HERMES_SESSION_USER_ID": "U1"}
        session = types.ModuleType("gateway.session_context")
        session.get_session_env = lambda name: env.get(name, "")
        self.p.hctx = types.SimpleNamespace(current_cron_execution=lambda: None)
        with unittest.mock.patch.dict(sys.modules, {"gateway": types.ModuleType("gateway"),
                                                    "gateway.session_context": session}), \
                unittest.mock.patch.object(P.slack, "channel_info", return_value=PUB), \
                unittest.mock.patch.object(P.slack, "is_member", is_member):
            return self.p._resolve("[Slack app context: user is viewing channel C9]\n\nx")[0]

    def test_channel_message_ignores_the_other_channel_being_viewed(self):
        lookup = unittest.mock.Mock(side_effect=P.slack.SlackError("conversations.members", "channel_not_found"))
        c = self.resolve_viewing("C1", "group", lookup)
        self.assertEqual((c.kind, c.space, c.space_canvas_of), (C.PUBLIC, "C1", "C1"))
        lookup.assert_not_called()

    def test_dm_viewing_a_channel_parataro_cannot_see_continues_without_its_canvas(self):
        lookup = unittest.mock.Mock(side_effect=P.slack.SlackError("conversations.members", "channel_not_found"))
        c = self.resolve_viewing("D1", "dm", lookup)
        self.assertEqual((c.kind, c.viewing, c.space_canvas_of), (C.SPLIT_VIEW, "C9", None))
        self.assertEqual(self.resolve_viewing("D1", "dm", unittest.mock.Mock(return_value=True)).space_canvas_of, "C9")

    def test_dm_viewing_lookup_stops_on_other_slack_errors(self):
        with self.assertRaises(P.slack.SlackError):
            self.resolve_viewing("D1", "dm", unittest.mock.Mock(
                side_effect=P.slack.SlackError("conversations.members", "ratelimited")))

    def test_posts_are_recorded_and_records_only_return_own(self):
        self.run_ctx(C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None, message_text="",
                               channel_info=PUB, scheduled=False))
        self.p.tool_post({"text": "hi"}, session_id="s1")
        self.p.store.start_run("r2", "message", {"requester": "U2", "space": "C1"}, [])
        P.slack.replies = lambda *a, **k: []
        mine = json.loads(self.p.tool_my_records({}, session_id="s1"))
        self.assertEqual([r["id"] for r in mine["runs"]], ["r1"])
        self.assertEqual(mine["runs"][0]["posts"][0]["channel"], "C1")

    def test_turn_end_deletes_earlier_attachments_only(self):
        P.F._home = lambda: self.home
        d = self.home / "cache" / "documents"
        d.mkdir(parents=True)
        old, new = d / "doc_a_old.pdf", d / "doc_b_new.pdf"
        old.write_text("x"); new.write_text("y")
        ctx = C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None, message_text="",
                        channel_info=PUB, scheduled=False)
        self.run_ctx(ctx)
        self.p._runs["s1"].started_at = 100.0
        self.p._attachments[("U1", "C1", None)] = [(50.0, str(old)), (200.0, str(new))]
        self.p.on_session_end(session_id="s1")
        self.assertFalse(old.exists())
        self.assertTrue(new.exists())  # 後から届いた別の発言の添付は次のターンまで残す
        self.assertEqual(self.p._attachments[("U1", "C1", None)], [(200.0, str(new))])

    def test_dispatch_records_attachments_per_conversation_lane(self):
        P.F._home = lambda: self.home
        ev = types.SimpleNamespace(
            media_urls=[str(self.home / "cache" / "documents" / "doc_a_x.pdf")],
            source=types.SimpleNamespace(user_id="U1", chat_id="C1", thread_id="T1", chat_type="group"),
            raw_message={})
        self.assertIsNone(self.p.pre_gateway_dispatch(event=ev))
        self.assertIn(("U1", "C1", "T1"), self.p._attachments)

    def test_turn_end_never_deletes_another_lanes_attachments(self):
        """同じ人の別の場(別スレッド)で動いている実行の添付は消さない。"""
        P.F._home = lambda: self.home
        d = self.home / "cache" / "documents"
        d.mkdir(parents=True)
        mine = d / "doc_mine.pdf"; theirs = d / "doc_theirs.pdf"
        mine.write_text("x"); theirs.write_text("y")
        ctx1 = C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id="T1",
                         message_text="", channel_info=PUB, scheduled=False)
        self.run_ctx(ctx1, sid="s1")
        self.p._runs["s1"].started_at = 300.0
        # 別スレッドの実行(s2)がまだ動いていて、その実行に届いた添付がある
        ctx2 = C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id="T2",
                         message_text="", channel_info=PUB, scheduled=False)
        self.run_ctx(ctx2, sid="s2")
        self.p._runs["s2"].started_at = 200.0
        self.p._attachments[("U1", "C1", "T1")] = [(50.0, str(mine))]
        self.p._attachments[("U1", "C1", "T2")] = [(50.0, str(theirs))]
        self.p.on_session_end(session_id="s1")
        self.assertFalse(mine.exists())   # 自分の場の添付は消す
        self.assertTrue(theirs.exists())  # 隣の場の添付は s2 が終わるまで残す
        self.p.on_session_end(session_id="s2")
        self.assertFalse(theirs.exists()) # s2 が終わったら消える(自分より前に届いた分)

    def test_turn_end_keeps_attachment_for_live_run_on_same_lane(self):
        """ロックの timeout 越えで同じ場に実行が重なったら、生きている実行に届いた添付は残す。"""
        P.F._home = lambda: self.home
        d = self.home / "cache" / "documents"
        d.mkdir(parents=True)
        f = d / "doc_live.pdf"; f.write_text("x")
        ctx1 = C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id="T1",
                         message_text="", channel_info=PUB, scheduled=False)
        self.run_ctx(ctx1, sid="s1")
        self.p._runs["s1"].started_at = 100.0
        ctx2 = C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id="T1",
                         message_text="", channel_info=PUB, scheduled=False)
        self.run_ctx(ctx2, sid="s2")
        self.p._runs["s2"].started_at = 200.0  # s2 も同じ場で生きている
        self.p._attachments[("U1", "C1", "T1")] = [(150.0, str(f))]
        self.p.on_session_end(session_id="s1")  # s1 が先に終わる
        self.assertTrue(f.exists())             # 150 は s2(200-)の添付。消さない
        self.p.on_session_end(session_id="s2")
        self.assertFalse(f.exists())            # s2 が終われば消える

    def test_react_adds_stamp_only_to_current_channel(self):
        self.run_ctx(C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None, message_text="",
                               channel_info=PUB, scheduled=False))
        out = json.loads(self.p.tool_react({"ts": "9.9", "name": ":eyes:"}, session_id="s1"))
        self.assertEqual(out, {"ok": True, "reacted": True, "channel": "C1", "name": "eyes"})
        self.assertEqual(self.calls[-1], ("reactions.add", {"channel": "C1", "timestamp": "9.9", "name": "eyes"}))
        n = len(self.calls)
        with self.assertRaisesRegex(PermissionError, "^今いる場の投稿にだけ付けられます$"):
            self.p.tool_react({"channel": "C9", "ts": "9.9", "name": "eyes"}, session_id="s1")
        self.assertEqual(len(self.calls), n)
        for args in ({"name": "eyes"}, {"ts": "9.9"}, {"ts": "9.9", "name": "::"}):
            self.assertEqual(json.loads(self.p.tool_react(args, session_id="s1")),
                             {"ok": False, "error": "ts と name が要ります"})
        self.assertEqual(len(self.calls), n)
        (self.home / "parataro.stopped").touch()
        self.assertEqual(json.loads(self.p.tool_react({"ts": "9.9", "name": "eyes"}, session_id="s1")),
                         {"ok": False, "error": "全体停止中のため付けません"})
        self.assertEqual(len(self.calls), n)

    def test_react_already_reacted_is_success_other_slack_error_is_error(self):
        self.run_ctx(C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None, message_text="",
                               channel_info=PUB, scheduled=False))
        for error, ok in (("already_reacted", True), ("ratelimited", False)):
            with self.subTest(error=error), \
                    unittest.mock.patch.object(P.slack, "call", side_effect=P.slack.SlackError("reactions.add", error)):
                out = json.loads(P._safe(self.p.tool_react)({"ts": "9.9", "name": "eyes"}, session_id="s1"))
                self.assertEqual(out["ok"], ok)
                if ok:
                    self.assertEqual(out, {"ok": True, "reacted": True, "channel": "C1", "name": "eyes"})
                else:
                    self.assertEqual(out["error"], "Slack: ratelimited")

    def test_stop_blocks_posting(self):
        (self.home / "parataro.stopped").touch()
        self.run_ctx(C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None, message_text="",
                               channel_info=PUB, scheduled=False))
        self.assertFalse(json.loads(self.p.tool_post({"text": "x"}, session_id="s1"))["ok"])

    def test_denied_tools_are_blocked(self):
        self.assertEqual(self.p.pre_tool_call(tool_name="memory")["action"], "block")
        self.assertIn("断るだけにせず", self.p.pre_tool_call(tool_name="memory")["message"])
        from parataro import jev
        with unittest.mock.patch.object(jev, "check", return_value=(0.01, 0.01)):
            self.assertIsNone(self.p.pre_tool_call(tool_name="terminal", args={"command": "ls"}))
        self.assertIsNone(self.p.pre_tool_call(tool_name="parataro_post"))


class GoogleGate(unittest.TestCase):
    """Jev の判断を実行系の各呼び出しの承認に反映する。"""

    def setUp(self):
        from parataro import jev
        self.p = P.Plugin(hermes_ctx=None)
        patcher = unittest.mock.patch.object(jev, "check", return_value=(0.99, 0.01))
        self.judgment = patcher.start()
        self.addCleanup(patcher.stop)

    def g(self, tool, args):
        return self.p.pre_tool_call(tool_name=tool, args=args)

    def test_internal_share_is_not_gated(self):
        self.judgment.return_value = (0.01, 0.01)
        a = {"command": "gws drive permissions create --params '{\"fileId\":\"F\"}'"
                        " --json '{\"role\":\"writer\",\"type\":\"user\","
                        "\"emailAddress\":\"tanaka@hlab.college\"}'"}
        self.assertIsNone(self.g("terminal", a))

    def test_external_share_is_gated(self):
        a = {"command": "gws drive permissions create --params '{\"fileId\":\"F\"}'"
                        " --json '{\"role\":\"writer\",\"type\":\"user\","
                        "\"emailAddress\":\"x@gmail.com\"}'"}
        d = self.g("terminal", a)
        self.assertEqual(d["action"], "approve")
        self.assertIn("組織外への共有・招待", d["message"])

    def test_anyone_share_is_gated(self):
        a = {"command": "gws drive permissions create --params '{\"fileId\":\"F\"}'"
                        " --json '{\"role\":\"reader\",\"type\":\"anyone\"}'"}
        self.assertEqual(self.g("terminal", a)["action"], "approve")

    def test_external_calendar_attendee_is_gated(self):
        a = {"command": "gws calendar events insert --params '{\"calendarId\":\"primary\"}'"
                        " --json '{\"attendees\":[{\"email\":\"guest@example.com\"}]}'"}
        d = self.g("terminal", a)
        self.assertEqual(d["action"], "approve")
        self.assertIn("組織外への共有・招待", d["message"])

    def test_drive_files_delete_is_gated(self):
        self.judgment.return_value = (0.01, 0.99)
        a = {"command": "gws drive files delete --params '{\"fileId\":\"Fabc123\"}'"}
        self.assertEqual(self.g("terminal", a)["action"], "approve")

    def test_plain_file_list_is_not_gated(self):
        self.judgment.return_value = (0.01, 0.01)
        a = {"command": "gws drive files list --params '{\"q\":\"name contains 'x'\"}'"}
        self.assertIsNone(self.g("terminal", a))

    def test_calendar_acl_external_is_gated(self):
        a = {"command": "gws calendar acl insert --params '{\"calendarId\":\"primary\"}'"
                        " --json '{\"scope\":{\"type\":\"user\",\"value\":\"x@gmail.com\"}}'"}
        d = self.g("terminal", a)
        self.assertEqual(d["action"], "approve")
        self.assertIn("組織外への共有・招待", d["message"])

    def test_public_calendar_acl_is_gated(self):
        a = {"command": "gws calendar acl insert --params '{\"calendarId\":\"primary\"}'"
                        " --json '{\"scope\":{\"type\":\"default\"}}'"}
        d = self.g("terminal", a)
        self.assertEqual(d["action"], "approve")
        self.assertIn("組織外への共有・招待", d["message"])

    def test_execute_code_posting_external_permission_is_gated(self):
        code = ("import requests\n"
                "requests.post('https://www.googleapis.com/drive/v3/files/F/permissions', "
                "json={'type':'user','emailAddress':'x@gmail.com'})")
        d = self.g("execute_code", {"code": code})
        self.assertEqual(d["action"], "approve")
        self.assertIn("組織外への共有・招待", d["message"])


class Locks(unittest.TestCase):
    def test_second_run_on_same_thread_waits(self):
        import threading
        import time
        p = P.Plugin(hermes_ctx=None)
        order = []
        p._acquire("C1:t", "a")

        def second():
            p._acquire("C1:t", "b")
            order.append("b")
        t = threading.Thread(target=second)
        t.start()
        time.sleep(0.2)
        order.append("a-done")
        p._release("C1:t", "a")
        t.join(timeout=10)
        self.assertEqual(order, ["a-done", "b"])


if __name__ == "__main__":
    unittest.main()
