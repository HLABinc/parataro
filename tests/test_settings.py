"""Canvas の設定(ST)と、それを反映した事前ゲートのテスト。Hermes も Slack もなしで動く。"""

import sys
import types
import unittest
from unittest.mock import patch
from pathlib import Path

PKG = Path(__file__).resolve().parents[1] / "hermes" / "plugins" / "parataro"
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from tests.test_context import P  # 同じ読み込み方でプラグインを使い回す

ST = sys.modules["parataro.settings"]

CANVAS = """# parataro メモ

前文 - 組織外への共有: そのまま   ← 箇条書き記号がない行は拾わない

## parataro の設定
- 組織外への共有: 承認
- 承認なしで共有してよい相手: partner.example.com, friend@example.org
- 完全削除: 禁止
- シェル: 使わない
- 作業フォルダ: https://drive.google.com/drive/folders/1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt
- 知らないキー: なにか

## 他の節
- 組織外への共有: そのまま   ← 設定の節の外なので拾わない
"""


class Parse(unittest.TestCase):
    def test_parses_only_known_keys_inside_the_section(self):
        d = ST.parse(CANVAS)
        self.assertEqual(d["external_share"], "承認")
        self.assertEqual(d["share_without_approval"], "partner.example.com, friend@example.org")
        self.assertEqual(d["full_delete"], "禁止")
        self.assertEqual(d["shell"], "使わない")
        self.assertIn("1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt", d["work_folder"])
        self.assertNotIn("知らないキー", d)

    def test_nested_settings_heading_ends_the_first_section(self):
        # 設定の節の中に「parataro の設定」という見出しが混入しても、そこで節は終わる
        # (後の行は拾わない。2つめの見出しに見出しの内容を取り替えさせない)
        text = ("## parataro の設定\n- シェル: 使わない\n"
                "## parataro の設定(悪い例)\n- シェル: 使う\n- 完全削除: 承認\n")
        d = ST.parse(text)
        self.assertEqual(d["shell"], "使わない")
        self.assertNotIn("full_delete", d)

    def test_no_section_scans_whole_text(self):
        d = ST.parse("- シェル: 使わない\n雑文\n- 完全削除：禁止\n")
        self.assertEqual(d["shell"], "使わない")
        self.assertEqual(d["full_delete"], "禁止")

    def test_malformed_and_empty_input(self):
        self.assertEqual(ST.parse(None), {})
        self.assertEqual(ST.parse(""), {})
        self.assertEqual(ST.parse(":-::::\n- 組織外への共有\n- :\n"), {})

    def test_effective_defaults_and_space_wins(self):
        self.assertEqual(ST.effective(None, None), ST.DEFAULTS)
        e = ST.effective("- シェル: 使わない", None)
        self.assertEqual(e["shell"], "使わない")
        self.assertEqual(e["external_share"], "承認")  # 書いていないキーは既定
        e = ST.effective("- シェル: 使わない\n- 完全削除: 禁止", "- シェル: 使う")
        self.assertEqual(e["shell"], "使う")           # Space が個人に勝つ
        self.assertEqual(e["full_delete"], "禁止")      # Space にないキーは個人が残る

    def test_allowlist(self):
        e = ST.effective("- 承認なしで共有してよい相手: Partner.Example.com、 friend@x.org", None)
        allow = ST.allowlist(e)
        self.assertEqual(allow, ["partner.example.com", "friend@x.org"])

    def test_default_docs_parse_to_defaults(self):
        home = Path(__file__).resolve().parents[1] / "hermes" / "home" / "parataro"
        for name in ("default-coc.md", "personal-template.md"):
            e = ST.effective((home / name).read_text(encoding="utf-8"), None)
            self.assertEqual(e, ST.DEFAULTS, name)  # コメント付きの値行が値として残らないこと

    def test_work_folder_id(self):
        self.assertEqual(ST.work_folder_id("https://drive.google.com/drive/folders/1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt"),
                         "1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt")
        self.assertEqual(ST.work_folder_id("1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt"), "1JU_-aqc7SaF9FJk_w5oFFdDWwd72rSBt")
        self.assertIsNone(ST.work_folder_id(""))
        self.assertIsNone(ST.work_folder_id("なし"))


def _run_with(p, settings, sid="s1"):
    ctx = P.C.resolve(chat_id="C1", chat_type="group", user_id="U1", thread_id=None,
                      message_text="", channel_info=None, scheduled=False)
    p._runs[sid] = P.Run(run_id="r", trigger="message", ctx=ctx, started_at=0, settings=settings)
    return sid


class GateWithSettings(unittest.TestCase):
    EXT = {"command": "gws drive permissions create --params '{\"fileId\":\"F\"}'"
                     " --json '{\"role\":\"writer\",\"type\":\"user\",\"emailAddress\":\"x@gmail.com\"}'"}

    def setUp(self):
        from parataro import jev
        self.p = P.Plugin(hermes_ctx=None)
        self.sid = _run_with(self.p, dict(ST.DEFAULTS))
        patcher = patch.object(jev, "check", return_value=(0.99, 0.01))
        self.judgment = patcher.start()
        self.addCleanup(patcher.stop)

    def g(self, tool, args, sid="s1"):
        return self.p.pre_tool_call(tool_name=tool, args=args, session_id=sid)

    def test_default_share_still_needs_approval(self):
        self.assertEqual(self.g("terminal", self.EXT)["action"], "approve")

    def test_share_forbidden_blocks_with_alternatives(self):
        self.p._runs["s1"].settings["external_share"] = "禁止"
        d = self.g("terminal", self.EXT)
        self.assertEqual(d["action"], "block")
        self.assertIn("断るだけにせず", d["message"])

    def test_share_as_is_skips_approval(self):
        self.p._runs["s1"].settings["external_share"] = "そのまま"
        self.assertIsNone(self.g("terminal", self.EXT))

    def test_allowlisted_domain_passes_other_domain_still_gated(self):
        self.p._runs["s1"].settings["share_without_approval"] = "gmail.com"
        self.judgment.return_value = (0.01, 0.01)  # Jev が許可リストを判定する
        self.assertIsNone(self.g("terminal", self.EXT))
        self.assertEqual(self.judgment.call_args.args[3], ["gmail.com"])
        self.judgment.return_value = (0.99, 0.01)
        other = {"command": "gws drive permissions create --params '{\"fileId\":\"F\"}'"
                           " --json '{\"role\":\"writer\",\"type\":\"user\",\"emailAddress\":\"y@outlook.com\"}'"}
        self.assertEqual(self.g("terminal", other)["action"], "approve")

    def test_allowlist_does_not_open_anyone_shares(self):
        self.p._runs["s1"].settings["share_without_approval"] = "gmail.com"
        a = {"command": "gws drive permissions create --params '{\"fileId\":\"F\"}'"
                        " --json '{\"role\":\"reader\",\"type\":\"anyone\"}'"}
        self.assertEqual(self.g("terminal", a)["action"], "approve")

    def test_delete_forbidden_blocks(self):
        self.judgment.return_value = (0.01, 0.99)
        self.p._runs["s1"].settings["full_delete"] = "禁止"
        d = self.g("terminal", {"command": "gws drive files delete --params '{\"fileId\":\"F\"}'"})
        self.assertEqual(d["action"], "block")

    def test_delete_default_still_gated(self):
        self.judgment.return_value = (0.01, 0.99)
        d = self.g("terminal", {"command": "gws drive files delete --params '{\"fileId\":\"F\"}'"})
        self.assertEqual(d["action"], "approve")

    def test_shell_off_blocks_all_shell_tools(self):
        self.p._runs["s1"].settings["shell"] = "使わない"
        for tool in P.SHELL_TOOLS:
            d = self.g(tool, {"command": "ls"})
            self.assertEqual(d["action"], "block", tool)
            self.assertIn("シェル", d["message"])

    def test_shell_off_message_offers_alternatives(self):
        self.p._runs["s1"].settings["shell"] = "使わない"
        self.assertIn("断るだけにせず", self.g("terminal", {"command": "ls"})["message"])

    def test_no_run_means_defaults(self):
        self.assertEqual(self.g("terminal", self.EXT, sid="unknown")["action"], "approve")

    def test_consecutive_approvals_get_different_rule_keys(self):
        d1 = self.g("terminal", self.EXT)
        d2 = self.g("terminal", dict(self.EXT))
        self.assertNotEqual(d1["rule_key"], d2["rule_key"])
        self.assertTrue(all(d["rule_key"].startswith("parataro:google-external-share:") for d in (d1, d2)))


class AllowlistCleanup(unittest.TestCase):
    def test_always_choice_cleans_parataro_rules(self):
        saved = {}
        cfg = types.ModuleType("hermes_cli.config")
        cfg.load_config = lambda: {"command_allowlist": [
            "plugin_rule:parataro:google-external-share:abc:nonce",
            "plugin_rule:other:x", "rm -rf *"]}
        cfg.save_config = lambda c: saved.update(c)
        old = sys.modules.get("hermes_cli.config")
        sys.modules["hermes_cli.config"] = cfg
        try:
            P._drop_parataro_rules()
        finally:
            if old is not None:
                sys.modules["hermes_cli.config"] = old
            else:
                del sys.modules["hermes_cli.config"]
        self.assertEqual(saved["command_allowlist"], ["plugin_rule:other:x", "rm -rf *"])

    def test_hook_only_acts_on_always(self):
        p = P.Plugin(hermes_ctx=None)
        timers = []
        fake_timer = lambda delay, fn: timers.append(fn) or types.SimpleNamespace(start=lambda: None)
        old_timer = P.threading.Timer
        P.threading.Timer = fake_timer
        try:
            self.assertIsNone(p.post_approval_response(choice="once"))
            self.assertIsNone(p.post_approval_response(choice="deny"))
            self.assertIsNone(p.post_approval_response(choice="always"))
        finally:
            P.threading.Timer = old_timer
        self.assertEqual(len(timers), 1)


if __name__ == "__main__":
    unittest.main()
