"""承認カードの ephemeral 化(approval_ui)の単体テスト。Hermes も Slack もなしで動く。

カバーすること:
- チャンネルの承認カードが chat_postEphemeral(user=依頼者, thread_ts 付き)で出る
- 1 対 1 DM では Hermes 既定(postMessage)のまま
- postEphemeral が失敗したら postMessage に戻る
- ephemeral カードのボタンは response_url(replace_original)で書き換わり、chat.update を呼ばない
- install() はラップ先がなければ壊れず False を返す
"""

import asyncio
import importlib.util
import json
import sys
import types
import unittest
from pathlib import Path

PKG = Path(__file__).resolve().parents[1] / "hermes" / "plugins" / "parataro"

spec = importlib.util.spec_from_file_location("parataro", PKG / "__init__.py",
                                              submodule_search_locations=[str(PKG)])
P = importlib.util.module_from_spec(spec)
sys.modules["parataro"] = P
spec.loader.exec_module(P)
import importlib
au = importlib.import_module("parataro.approval_ui")


class _AioResp:
    status = 200

    async def __aenter__(self):
        return self

    async def __aexit__(self, *a):
        return False

    async def json(self, **kw):
        return {}  # response_url の応答に ts は付かない想定


class _AioSession:
    def __init__(self, **kw):
        pass

    async def __aenter__(self):
        return self

    async def __aexit__(self, *a):
        return False


class _FakeAiohttp:
    """aiohttp のうち response_url への POST だけを記録する。"""

    def __init__(self):
        self.posts = []

    def ClientSession(self, **kw):
        posts = self.posts

        class S(_AioSession):
            def post(self, url, **post_kw):
                posts.append((url, post_kw))
                return _AioResp()

        return S()

    def ClientTimeout(self, **kw):
        return kw


class _FakeApp:
    """app.action(id)(fn) の登録だけ記録する slack_bolt AsyncApp もどき。"""

    def __init__(self):
        self.actions = {}

    def action(self, constraint):
        def deco(fn):
            self.actions[constraint] = fn
            return fn
        return deco


class _FakeClient:
    def __init__(self, fail_ephemeral=False, fail_post=False):
        self.ephemeral_calls = []
        self.post_calls = []
        self.update_calls = []
        self.fail_ephemeral = fail_ephemeral
        self.fail_post = fail_post

    async def chat_postEphemeral(self, **kw):
        self.ephemeral_calls.append(kw)
        if self.fail_ephemeral:
            raise RuntimeError("SlackError: ephemeral failed")
        return {"ok": True, "message_ts": "1700.0001"}

    async def chat_postMessage(self, **kw):
        self.post_calls.append(kw)
        if self.fail_post:
            raise RuntimeError("SlackError: post failed")
        return {"ok": True, "ts": "1700.9999"}

    async def chat_update(self, **kw):
        self.update_calls.append(kw)
        return {"ok": True}


class _FakeAdapter:
    """ラップが触る属性だけを持つ SlackAdapter もどき。"""

    _APPROVAL_RESOLVED_MAX = 50
    _EA_ACTION_IDS = {"once": "hermes_approve_once", "session": "hermes_approve_session",
                      "always": "hermes_approve_always", "deny": "hermes_deny"}

    def __init__(self, fail_ephemeral=False, fail_post=False):
        self._app = _FakeApp()
        self.client = _FakeClient(fail_ephemeral, fail_post)
        self._approval_resolved = {}
        self._approval_request_ids = {}

    @staticmethod
    def _button(text, action_id, value, *, style="", emoji=False):
        return {"type": "button", "text": text, "action_id": action_id, "value": value}

    @staticmethod
    def _workspace_message_marker(team_id, message_id):
        return (team_id, message_id) if team_id else message_id

    @staticmethod
    def _metadata_team_id(metadata):
        return (metadata or {}).get("slack_team_id") or ""

    @staticmethod
    def _trim_oldest_dict_entries(d, m):
        while len(d) > m:
            d.pop(next(iter(d)))

    def _resolve_thread_ts(self, _reply_to, metadata):
        return (metadata or {}).get("thread_id")

    def _client_for(self, chat_id, metadata):
        return self.client

    def _get_client(self, chat_id, team_id=None):
        return self.client

    # ---- ラップされる元メソッド(「Hermes 既定」のスタブ) ----
    async def _send_exec_approval_prompt(self, prompt):
        kwargs = {"channel": prompt.chat_id, "text": f"card:{prompt.command}",
                  "blocks": [], "thread_ts": self._resolve_thread_ts(None, prompt.metadata)}
        result = await self.client.chat_postMessage(**kwargs)
        self.post_result = result
        return types.SimpleNamespace(success=True, message_id=result["ts"], raw_response=result)

    async def _begin_interaction(self, ack, body, action, kind, **kw):
        await ack()
        m = body.get("message", {})
        return ("T1", action.get("action_id", ""), action.get("value", ""), m,
                m.get("ts", ""), body["channel"]["id"], "taro", body["user"]["id"])

    async def edit_message(self, chat_id, message_id, content, **kw):
        await self.client.chat_update(channel=chat_id, ts=message_id, text=content)
        return types.SimpleNamespace(success=True, message_id=message_id)

    async def _finalize_interactive_message(self, channel_id, msg_ts, original_text,
                                            decision_text, placeholder, label,
                                            team_id=None, sanitize=True):
        await self.client.chat_update(channel=channel_id, ts=msg_ts, text=decision_text)


def _prompt(**kw):
    base = dict(chat_id="C123", session_key="slack:group:C123:U777",
                text="*exec 承認* `rm -rf /tmp/x`", command="rm -rf /tmp/x",
                actions=[("一度だけ", "once", "primary"), ("拒否", "deny", "danger")],
                metadata={"thread_id": "1699.5000", "slack_team_id": "T1"},
                request_id="req-1")
    base.update(kw)
    return types.SimpleNamespace(**base)


def _approval_body(msg_ts="1700.0001", ephemeral=True, url="https://slack.example/resp/abc"):
    return {"response_url": url, "container": {"type": "message", "message_ts": msg_ts,
                                               "is_ephemeral": ephemeral},
            "channel": {"id": "C123"}, "user": {"id": "U777", "name": "taro"},
            "team": {"id": "T1"}, "actions": [],
            "message": {"ts": msg_ts, "blocks": []}}


def _pending(entries):
    mod = types.ModuleType("tools.approval")
    mod.list_gateway_approval_authority = lambda session_key: list(entries)
    tools = types.ModuleType("tools")
    return {"tools": tools, "tools.approval": mod}


class _StubModules(unittest.TestCase):
    def setUp(self):
        self._saved = {}
        self._aiohttp_orig = au._http

    def tearDown(self):
        au._http = self._aiohttp_orig
        for name, mod in self._saved.items():
            if mod is None:
                sys.modules.pop(name, None)
            else:
                sys.modules[name] = mod

    def stub(self, mapping):
        for name, mod in mapping.items():
            self._saved[name] = sys.modules.get(name)
            sys.modules[name] = mod


def run(coro):
    return asyncio.run(coro)


class Send(_StubModules):
    def send_fn(self):
        return au._send_exec_approval_prompt_wrapped(_FakeAdapter._send_exec_approval_prompt)

    def test_channel_card_goes_ephemeral_to_requester_in_thread(self):
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777",
                             "requester_name": "taro", "chat_type": "group", "approvers": ["*"]}]))
        ad = _FakeAdapter()
        result = run(self.send_fn()(ad, _prompt()))
        self.assertTrue(result.success)
        self.assertEqual(result.message_id, "1700.0001")
        (call,) = ad.client.ephemeral_calls
        self.assertEqual(call["channel"], "C123")
        self.assertEqual(call["user"], "U777")          # 依頼者だけに届く
        self.assertEqual(call["thread_ts"], "1699.5000")  # 同じスレッド
        actions = [b for b in call["blocks"] if b["type"] == "actions"]
        self.assertEqual(len(actions[0]["elements"]), 2)  # ボタンが乗っている
        # クリック時の _handle_approval_action はこのキーで台帳と request_id を引く
        self.assertEqual(ad._approval_resolved, {("T1", "1700.0001"): False})
        self.assertEqual(ad._approval_request_ids, {("T1", "1700.0001"): "req-1"})

    def test_card_offers_only_once_and_deny(self):
        # 「セッション中」「常に」は押しても1回限りにしかならない(nonce + 掃除)ので出さない
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter()
        run(self.send_fn()(ad, _prompt(actions=[("一度だけ", "once", "primary"),
                                               ("セッション中", "session", ""),
                                               ("常に", "always", ""),
                                               ("拒否", "deny", "danger")])))
        (call,) = ad.client.ephemeral_calls
        ids = [e["action_id"] for b in call["blocks"] if b["type"] == "actions"
               for e in b["elements"]]
        self.assertEqual(ids, ["hermes_approve_once", "hermes_deny"])

    def test_deny_only_card_is_unchanged(self):
        # 切り詰められたコマンド用に Hermes が拒否だけで送るカードはそのまま
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter()
        run(self.send_fn()(ad, _prompt(actions=[("拒否", "deny", "danger")])))
        (call,) = ad.client.ephemeral_calls
        ids = [e["action_id"] for b in call["blocks"] if b["type"] == "actions"
               for e in b["elements"]]
        self.assertEqual(ids, ["hermes_deny"])

    def test_filter_reaches_fallback_path(self):
        # DM など orig に回る経路でも session/always は落ちる(prompt が書き換わってから渡る)
        ad = _FakeAdapter()
        prompt = _prompt(chat_id="D123",
                         actions=[("一度だけ", "once", "primary"), ("セッション中", "session", ""),
                                  ("常に", "always", ""), ("拒否", "deny", "danger")])
        run(self.send_fn()(ad, prompt))
        self.assertEqual([c for _, c, _ in prompt.actions], ["once", "deny"])
        (post,) = ad.client.post_calls
        self.assertEqual(post["channel"], "D123")

    def test_one_to_one_dm_is_untouched(self):
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter()
        result = run(self.send_fn()(ad, _prompt(chat_id="D123")))
        self.assertEqual(ad.client.ephemeral_calls, [])
        (post,) = ad.client.post_calls
        self.assertEqual(post["channel"], "D123")
        self.assertEqual(result.message_id, "1700.9999")

    def test_ephemeral_failure_falls_back_to_postMessage(self):
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter(fail_ephemeral=True)
        with self.assertLogs("parataro", level="WARNING"):
            run(self.send_fn()(ad, _prompt()))
        self.assertEqual(len(ad.client.ephemeral_calls), 1)
        (post,) = ad.client.post_calls
        self.assertEqual(post["channel"], "C123")  # カードは捨てない
        self.assertNotIn("確認を開く", post["text"])  # fallback のカード自体であって案内ではない

    def test_notice_posted_with_button_and_no_command_text(self):
        # ephemeral が届かない場合の逃げ道: スレッドに公開の案内(ボタン付き)を出す。
        # 公開なのでコマンドや理由は載せない。
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter()
        run(self.send_fn()(ad, _prompt()))
        (notice,) = ad.client.post_calls
        self.assertEqual(notice["channel"], "C123")
        self.assertEqual(notice["thread_ts"], "1699.5000")  # カードと同じスレッド
        self.assertIn("<@U777>", notice["text"])
        payload = json.dumps(notice["blocks"], ensure_ascii=False)
        self.assertNotIn("rm -rf", payload + notice["text"])
        btn = notice["blocks"][1]["elements"][0]
        self.assertEqual(btn["action_id"], "parataro_reopen_approval")
        self.assertEqual(btn["value"], "C123:1700.0001")  # カードへの不透明キー
        self.assertIn("parataro_reopen_approval", ad._app.actions)  # listener 登録済み
        cards = ad.__dict__["_parataro_ephemeral_cards"]
        self.assertEqual(cards["C123:1700.0001"]["notice_ts"], "1700.9999")

    def test_notice_failure_still_returns_card(self):
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter(fail_post=True)
        with self.assertLogs("parataro", level="WARNING"):
            result = run(self.send_fn()(ad, _prompt()))
        self.assertTrue(result.success)
        self.assertEqual(result.message_id, "1700.0001")

    def test_dm_card_posts_no_notice(self):
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter()
        run(self.send_fn()(ad, _prompt(chat_id="D123")))
        self.assertNotIn("確認を開く", ad.client.post_calls[0]["text"])

    def test_no_known_requester_falls_back_to_default(self):
        self.stub(_pending([]))
        ad = _FakeAdapter()
        run(self.send_fn()(ad, _prompt()))
        self.assertEqual(ad.client.ephemeral_calls, [])
        self.assertEqual(len(ad.client.post_calls), 1)

    def test_group_dm_id_is_ephemeral(self):
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter()
        run(self.send_fn()(ad, _prompt(chat_id="G123")))
        self.assertEqual(len(ad.client.ephemeral_calls), 1)


class PluginRuleCommand(_StubModules):
    def test_synthetic_command_is_removed_from_card(self):
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        cmd = "<terminal> (plugin approval rule)"
        p = _prompt(command=cmd, description="組織外への共有です",
                    text=f"*確認*\n```\n{cmd}\n```\n確認の理由: 組織外への共有です")
        ad = _FakeAdapter()
        run(au._send_exec_approval_prompt_wrapped(_FakeAdapter._send_exec_approval_prompt)(ad, p))
        self.assertNotIn("plugin approval rule", p.text)
        self.assertIn("確認の理由", p.text)
        self.assertEqual(p.command, "組織外への共有です")


class Click(_StubModules):
    def test_ephemeral_click_updates_via_response_url(self):
        fake_http = _FakeAiohttp()
        au._http = lambda: (fake_http, True)
        ad = _FakeAdapter()
        acked = []

        async def ack():
            acked.append(True)

        begin = au._begin_interaction_wrapped(_FakeAdapter._begin_interaction)
        body = _approval_body()
        started = run(begin(ad, ack, body, {"action_id": "hermes_approve_once", "value": "k"}, "approval"))
        self.assertIsNotNone(started)
        self.assertEqual(ad._parataro_card_response_urls, {"C123:1700.0001": "https://slack.example/resp/abc"})

        finalize = au._finalize_interactive_message_wrapped(_FakeAdapter._finalize_interactive_message)
        run(finalize(ad, "C123", "1700.0001", "*exec 承認* `rm`", "承認した @taro",
                     "Command approval request", "approval", team_id="T1"))
        self.assertEqual(ad.client.update_calls, [])  # chat.update は ephemeral に効かない
        (url, kw), = fake_http.posts
        self.assertEqual(url, "https://slack.example/resp/abc")
        self.assertTrue(kw["json"]["replace_original"])
        self.assertEqual(kw["json"]["text"], "承認した @taro")
        self.assertEqual(ad._parataro_card_response_urls, {})  # 使い切り

    def test_ephemeral_click_without_message_is_filled_from_container(self):
        # Slack は ephemeral へのクリックに message を付けない。ts が空だと Hermes は黙って捨てる。
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter()
        sent = run(au._send_exec_approval_prompt_wrapped(_FakeAdapter._send_exec_approval_prompt)(ad, _prompt()))
        body = _approval_body(msg_ts=sent.message_id)
        del body["message"]

        async def ack():
            pass

        begin = au._begin_interaction_wrapped(_FakeAdapter._begin_interaction)
        started = run(begin(ad, ack, body, {"action_id": "hermes_deny", "value": "k"}, "approval"))
        self.assertEqual(started[4], sent.message_id)  # msg_ts が container から入る
        self.assertEqual(started[3]["blocks"][0]["type"], "section")  # 送った本文が戻る

    def test_edit_message_skips_ephemeral_card(self):
        self.stub(_pending([{"request_id": "req-1", "requester_id": "U777"}]))
        ad = _FakeAdapter()
        sent = run(au._send_exec_approval_prompt_wrapped(_FakeAdapter._send_exec_approval_prompt)(ad, _prompt()))
        edit = au._edit_message_wrapped(_FakeAdapter.edit_message)
        r = run(edit(ad, "C123", sent.message_id, "timed out"))
        self.assertFalse(r.success)  # Hermes はスレッドへの通常通知に切り替える
        # 案内のボタンは外れる(「確認は終わりました」に chat.update される)
        (upd,) = ad.client.update_calls
        self.assertEqual(upd["ts"], "1700.9999")
        self.assertIn("終わりました", upd["text"])
        self.assertEqual([b["type"] for b in upd["blocks"]], ["section"])
        self.assertTrue(run(edit(ad, "C123", "1699.9999", "other")).success)  # 普通のメッセージはそのまま
        self.assertEqual(len(ad.client.update_calls), 2)

    def test_public_click_uses_chat_update(self):
        au._http = lambda: (_FakeAiohttp(), True)
        ad = _FakeAdapter()

        async def ack():
            pass

        begin = au._begin_interaction_wrapped(_FakeAdapter._begin_interaction)
        run(begin(ad, ack, _approval_body(ephemeral=False), {"action_id": "hermes_deny", "value": "k"}, "approval"))
        self.assertEqual(ad.__dict__.get("_parataro_card_response_urls"), None)

        finalize = au._finalize_interactive_message_wrapped(_FakeAdapter._finalize_interactive_message)
        run(finalize(ad, "C123", "1700.0001", "txt", "拒否した @taro", "x", "approval"))
        self.assertEqual(len(ad.client.update_calls), 1)


class Reopen(_StubModules):
    """［確認を開く］ボタン(parataro_reopen_approval)のふるまい。"""

    def _send_card(self, ad, entries=None):
        self.stub(_pending(entries if entries is not None else
                           [{"request_id": "req-1", "requester_id": "U777"}]))
        return run(au._send_exec_approval_prompt_wrapped(
            _FakeAdapter._send_exec_approval_prompt)(ad, _prompt()))

    def _notice_body(self, user="U777", url="https://slack.example/resp/notice"):
        return {"response_url": url, "channel": {"id": "C123"},
                "user": {"id": user, "name": "clicker"}, "team": {"id": "T1"}}

    def _notice_action(self):
        return {"action_id": "parataro_reopen_approval", "value": "C123:1700.0001"}

    async def _click_notice(self, ad, user="U777", url="https://slack.example/resp/notice"):
        acked = []

        async def ack():
            acked.append(True)

        handler = ad._app.actions["parataro_reopen_approval"]
        await handler(ack, self._notice_body(user=user, url=url), self._notice_action())
        return acked

    def test_non_requester_click_is_refused(self):
        fake_http = _FakeAiohttp()
        au._http = lambda: (fake_http, True)
        ad = _FakeAdapter()
        self._send_card(ad)
        acked = run(self._click_notice(ad, user="U999"))
        self.assertTrue(acked)
        (url, kw), = fake_http.posts
        self.assertEqual(url, "https://slack.example/resp/notice")
        payload = kw["json"]
        self.assertEqual(payload["response_type"], "ephemeral")
        self.assertFalse(payload["replace_original"])
        self.assertIn("<@U777>", payload["text"])  # 「依頼者だけです」
        self.assertNotIn("blocks", payload)          # カードは出さない

    def test_expired_click_says_done(self):
        entries = [{"request_id": "req-1", "requester_id": "U777"}]
        fake_http = _FakeAiohttp()
        au._http = lambda: (fake_http, True)
        ad = _FakeAdapter()
        self._send_card(ad, entries)
        entries.clear()  # タイムアウトで pending が空になった
        run(self._click_notice(ad))
        (url, kw), = fake_http.posts
        self.assertIn("終わっています", kw["json"]["text"])

    def test_evicted_click_says_done(self):
        fake_http = _FakeAiohttp()
        au._http = lambda: (fake_http, True)
        ad = _FakeAdapter()
        self._send_card(ad)
        ad.__dict__["_parataro_ephemeral_cards"].clear()
        run(self._click_notice(ad))
        (url, kw), = fake_http.posts
        self.assertIn("終わっています", kw["json"]["text"])

    def test_requester_click_reposts_card_via_response_url(self):
        fake_http = _FakeAiohttp()
        au._http = lambda: (fake_http, True)
        ad = _FakeAdapter()
        self._send_card(ad)
        run(self._click_notice(ad))
        (url, kw), = fake_http.posts
        self.assertEqual(url, "https://slack.example/resp/notice")
        payload = kw["json"]
        self.assertEqual(payload["response_type"], "ephemeral")
        self.assertFalse(payload["replace_original"])
        self.assertEqual(payload["thread_ts"], "1699.5000")
        card = ad.__dict__["_parataro_ephemeral_cards"]["C123:1700.0001"]
        # 同じカード(ボタン付き)を出し直す。ボタン行にだけ元カードのキーを block_id で載せる
        self.assertEqual([{k: v for k, v in b.items() if k != "block_id"} for b in payload["blocks"]],
                         card["blocks"])
        self.assertEqual(payload["blocks"][-1]["block_id"], "parataro_reopen:C123:1700.0001")

    def test_click_on_reshown_card_maps_back_to_original_ts(self):
        # 再表示カードの ephemeral ts は台帳が知らない。クリックを元 ts に写して Hermes に渡す。
        fake_http = _FakeAiohttp()
        au._http = lambda: (fake_http, True)
        ad = _FakeAdapter()
        self._send_card(ad)
        run(self._click_notice(ad))  # 再表示(response_url の応答に ts は無い)

        async def ack():
            pass

        (_, kw), = fake_http.posts
        block_id = next(b["block_id"] for b in kw["json"]["blocks"] if b["type"] == "actions")
        begin = au._begin_interaction_wrapped(_FakeAdapter._begin_interaction)
        body = _approval_body(msg_ts="1700.7777", url="https://slack.example/resp/reopened")
        del body["message"]  # ephemeral クリックには message が付かない
        started = run(begin(ad, ack, body,
                            {"action_id": "hermes_approve_once", "block_id": block_id,
                             "value": "slack:group:C123:U777"}, "approval"))
        self.assertEqual(started[4], "1700.0001")  # 元カードの ts に写った
        self.assertEqual(started[3]["blocks"][0]["type"], "section")  # 元の本文も戻る
        # finalize は「再表示カードのクリック」の response_url に書き換えを投げる
        self.assertEqual(ad._parataro_card_response_urls,
                         {"C123:1700.0001": "https://slack.example/resp/reopened"})

    def test_reshown_click_goes_to_the_card_that_was_reshown(self):
        # 同じ依頼者・同じ会話で2件待っていても、再表示した方(古い方)に答えが届く。
        fake_http = _FakeAiohttp()
        au._http = lambda: (fake_http, True)
        ad = _FakeAdapter()
        self._send_card(ad)  # C123:1700.0001
        cards = ad.__dict__["_parataro_ephemeral_cards"]
        cards["C123:1700.0002"] = dict(cards["C123:1700.0001"], request_id="req-2")  # 新しい方
        run(self._click_notice(ad))  # 古い方(1700.0001)を再表示
        (_, kw), = fake_http.posts
        block_id = next(b["block_id"] for b in kw["json"]["blocks"] if b["type"] == "actions")

        async def ack():
            pass

        begin = au._begin_interaction_wrapped(_FakeAdapter._begin_interaction)
        body = _approval_body(msg_ts="1700.7777")
        del body["message"]
        started = run(begin(ad, ack, body, {"action_id": "hermes_deny", "block_id": block_id,
                                            "value": "slack:group:C123:U777"}, "approval"))
        self.assertEqual(started[4], "1700.0001")
        # 他人のクリックは写さない(元 ts が分からないので Hermes 側で捨てられる)
        body = _approval_body(msg_ts="1700.7777")
        del body["message"]
        body["user"] = {"id": "U999", "name": "other"}
        started = run(begin(ad, ack, body, {"action_id": "hermes_deny", "block_id": block_id,
                                            "value": "slack:group:C123:U777"}, "approval"))
        self.assertEqual(started[4], "1700.7777")

    def test_notice_closed_on_finalize(self):
        fake_http = _FakeAiohttp()
        au._http = lambda: (fake_http, True)
        ad = _FakeAdapter()
        self._send_card(ad)

        async def ack():
            pass

        begin = au._begin_interaction_wrapped(_FakeAdapter._begin_interaction)
        run(begin(ad, ack, _approval_body(), {"action_id": "hermes_deny", "value": "k"}, "approval"))
        finalize = au._finalize_interactive_message_wrapped(_FakeAdapter._finalize_interactive_message)
        run(finalize(ad, "C123", "1700.0001", "*exec 承認* `rm`", "拒否した @taro",
                     "x", "approval", team_id="T1"))
        (upd,) = ad.client.update_calls  # 案内だけが chat.update される(カードは response_url)
        self.assertEqual(upd["ts"], "1700.9999")
        self.assertIn("終わりました", upd["text"])


class Install(_StubModules):
    _WRAPPED = ("_send_exec_approval_prompt", "_begin_interaction", "_finalize_interactive_message",
                "edit_message")

    def setUp(self):
        super().setUp()
        self._orig_methods = {n: getattr(_FakeAdapter, n) for n in self._WRAPPED}

    def tearDown(self):
        for n, m in self._orig_methods.items():  # install() はクラスを書き換えるので戻す
            setattr(_FakeAdapter, n, m)
        super().tearDown()

    def test_install_wraps_and_send_still_works(self):
        fake_adapter_mod = types.ModuleType("plugins.platforms.slack.adapter")
        fake_adapter_mod.SlackAdapter = _FakeAdapter
        slack_pkg = types.ModuleType("plugins.platforms.slack")
        slack_pkg.adapter = fake_adapter_mod
        self.stub({"plugins": types.ModuleType("plugins"),
                   "plugins.platforms": types.ModuleType("plugins.platforms"),
                   "plugins.platforms.slack": slack_pkg,
                   "plugins.platforms.slack.adapter": fake_adapter_mod,
                   **_pending([{"request_id": "req-1", "requester_id": "U777"}])})
        self.assertTrue(au.install())
        ad = _FakeAdapter()
        result = run(ad._send_exec_approval_prompt(_prompt()))
        self.assertTrue(result.success)
        self.assertEqual(len(ad.client.ephemeral_calls), 1)

    def test_install_wraps_hermes_plugins_copy_once(self):
        mod = types.ModuleType("hermes_plugins.platforms__slack.adapter")
        mod.SlackAdapter = _FakeAdapter
        self.stub({"hermes_plugins.platforms__slack.adapter": mod})
        self.assertTrue(au.install())
        wrapped = _FakeAdapter._send_exec_approval_prompt
        self.assertTrue(au.install())  # 2回目は何もしない(二重ラップしない)
        self.assertIs(_FakeAdapter._send_exec_approval_prompt, wrapped)
        self.assertIsNot(wrapped, self._orig_methods["_send_exec_approval_prompt"])

    def test_install_without_slack_is_safe(self):
        # Hermes のパッケージが無い(テスト環境)ので import 失敗 → 警告して False。既定動作が残る。
        for name in ("plugins", "plugins.platforms", "plugins.platforms.slack",
                     "plugins.platforms.slack.adapter"):
            self._saved[name] = sys.modules.get(name)
            sys.modules.pop(name, None)
        with self.assertLogs("parataro", level="WARNING"):
            self.assertFalse(au.install())


if __name__ == "__main__":
    unittest.main()
