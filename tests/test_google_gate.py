"""Google gating uses only Jev judgments; transport never uses live credentials."""

import hashlib
import io
import json
import os
import sys
import types
import unittest
import urllib.error
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from tests.test_context import P
from parataro import jev


class GoogleGate(unittest.TestCase):
    def setUp(self):
        self.plugin = P.Plugin(None)
        self.settings = {}
        self.plugin._runs["s"] = types.SimpleNamespace(settings=self.settings)
        self.args = {"command": "arbitrary input (no keyword prefilter)"}
        patcher = patch.object(jev, "check", return_value=(0.01, 0.01))
        self.check = patcher.start()
        self.addCleanup(patcher.stop)

    def gate(self, tool="terminal"):
        return self.plugin.pre_tool_call(tool_name=tool, args=self.args, session_id="s")

    def test_high_share_approves_and_low_returns_none(self):
        self.check.return_value = (0.99, 0.01)
        result = self.gate()
        self.assertEqual(result["action"], "approve")
        self.assertIn("組織外への共有・招待", result["message"])
        self.check.return_value = (0.01, 0.01)
        self.assertIsNone(self.gate())

    def test_high_delete_approves_or_blocks_when_forbidden(self):
        self.check.return_value = (0.01, 0.99)
        self.assertEqual(self.gate()["action"], "approve")
        self.settings["full_delete"] = "禁止"
        self.assertEqual(self.gate()["action"], "block")

    def test_share_settings_and_delete_independence(self):
        self.check.return_value = (0.99, 0.01)
        self.settings["external_share"] = "禁止"
        self.assertEqual(self.gate()["action"], "block")
        self.settings["external_share"] = "そのまま"
        self.assertIsNone(self.gate())
        self.check.return_value = (0.99, 0.99)
        self.assertEqual(self.gate()["action"], "approve")
        self.settings["full_delete"] = "禁止"
        self.assertEqual(self.gate()["action"], "block")

    def test_room_addresses_are_masked_as_internal_before_jev(self):
        room = "c_18876869uvj1mj2uhlb6ni039r8084g8d0mmoob25phmu@resource.calendar.google.com"
        self.args = {"command": f'attendees: [{{"email": "{room}"}}, {{"email": "a@gmail.com"}}]'}
        self.gate()
        sent = json.dumps(self.check.call_args.args[1])
        self.assertNotIn("resource.calendar.google.com", sent)
        self.assertIn("room@hlab.college", sent)
        self.assertIn("a@gmail.com", sent)

    def test_forbidden_share_cannot_hide_behind_delete_approval(self):
        self.check.return_value = (0.99, 0.99)
        self.settings["external_share"] = "禁止"
        self.assertEqual(self.gate()["action"], "block")

    def test_all_gate_tools_are_checked_even_with_share_gate_disabled(self):
        self.settings["external_share"] = "そのまま"
        self.settings["share_without_approval"] = "Friend@Example.org, partner.example.com"
        with patch.dict(os.environ, {"PARATARO_INTERNAL_DOMAINS": "hlab.college, example.edu"}):
            for tool in P._GOOGLE_GATE_TOOLS:
                self.assertIsNone(self.gate(tool))
                self.check.assert_called_with(
                    tool, self.args, {"hlab.college", "example.edu"},
                    ["friend@example.org", "partner.example.com"],
                )
        self.assertEqual(self.check.call_count, len(P._GOOGLE_GATE_TOOLS))

    def test_non_gate_tool_never_calls_jev(self):
        self.assertIsNone(self.gate("read_file"))
        self.check.assert_not_called()

    def test_failures_require_approval_even_when_sharing_is_unrestricted(self):
        self.settings["external_share"] = "そのまま"
        for error in (TimeoutError(), urllib.error.URLError("offline"),
                      ValueError("malformed"), KeyError("answers")):
            with self.subTest(error=type(error).__name__):
                self.check.side_effect = error
                result = self.gate()
                self.assertEqual(result["action"], "approve")
                self.assertIn("確認ができませんでした", result["message"])

    def test_unserializable_arguments_require_approval(self):
        for args in ({"content": object()}, {"value": float("nan")}, {1: "a", "b": "b"}):
            with self.subTest(args=args):
                self.args = args
                with self.assertLogs("parataro", level="WARNING"):
                    self.assertEqual(self.gate()["action"], "approve")
        self.check.assert_not_called()

    def test_failure_logs_never_include_arguments_or_error_text(self):
        self.args = {"command": "private-argument-placeholder"}
        self.check.side_effect = ValueError("private-error-placeholder")
        with self.assertLogs("parataro", level="WARNING") as logs:
            self.assertEqual(self.gate()["action"], "approve")
        self.assertEqual(logs.output, ["WARNING:parataro:parataro: Jev Google approval check failed"])

    def test_thresholds_include_uncertainty_and_boundary(self):
        for probability, action in ((0.299, None), (0.3, "approve"), (0.5, "approve")):
            for index in (0, 1):
                probabilities = [0.01, 0.01]
                probabilities[index] = probability
                self.check.return_value = probabilities
                result = self.gate()
                self.assertEqual(result["action"] if result else None, action)

    def test_rule_key_uses_args_digest_and_per_call_nonce(self):
        self.check.return_value = (0.99, 0.01)
        digest = hashlib.sha256(json.dumps(self.args, ensure_ascii=False, sort_keys=True).encode()).hexdigest()[:12]
        first = self.gate()["rule_key"]
        second = self.gate()["rule_key"]
        self.assertTrue(first.startswith(f"parataro:google-external-share:{digest}:"))
        self.assertNotEqual(first, second)
        self.args["command"] += "changed"
        self.assertNotEqual(first.split(":")[-2], self.gate()["rule_key"].split(":")[-2])


class JevClient(unittest.TestCase):
    def setUp(self):
        env = patch.dict(os.environ, {"PARATARO_JEV_API_KEY": "test-only-placeholder"})
        env.start()
        self.addCleanup(env.stop)
        transport = patch.object(jev.urllib.request, "urlopen")
        self.urlopen = transport.start()
        self.addCleanup(transport.stop)

    def response(self, answers):
        self.urlopen.return_value = io.BytesIO(json.dumps({"answers": answers}).encode())

    def check(self):
        return jev.check("terminal", {"command": "日本語"}, {"hlab.college"}, ["friend@example.org"])

    def test_documented_request_and_noul_response(self):
        self.response({"external_share": {"type": "noul", "noul": 0.9},
                       "permanent_delete": {"type": "noul", "noul": 0.1}})
        self.assertEqual(self.check(), (0.9, 0.1))
        req = self.urlopen.call_args.args[0]
        self.assertEqual(req.full_url, "https://opencode.ai/inference/go/systemone/v1/systemone")
        self.assertEqual(req.method, "POST")
        self.assertEqual(self.urlopen.call_args.kwargs, {"timeout": 3})
        self.assertEqual(req.get_header("Authorization"), "Bearer test-only-placeholder")
        payload = json.loads(req.data)
        self.assertEqual(payload["model"], "jev-1.14")
        self.assertEqual(payload["state"], {
            "tool_name": "terminal", "arguments": {"command": "日本語"},
            "internal_domains": ["hlab.college"], "share_without_approval": ["friend@example.org"],
        })
        self.assertEqual(set(payload["questions"]), {"external_share", "permanent_delete"})
        self.assertTrue(all(q["type"] == "noul" for q in payload["questions"].values()))

    def test_missing_key_fails_closed_without_http(self):
        with patch.dict(os.environ, {"PARATARO_JEV_API_KEY": ""}):
            result = P.Plugin(None).pre_tool_call(tool_name="terminal", args={})
        self.assertEqual(result["action"], "approve")
        self.assertIn("確認ができませんでした", result["message"])
        self.urlopen.assert_not_called()

    def test_oversized_calls_require_approval_without_sending_truncated_content(self):
        for tool in ("write_file", "patch"):
            with self.subTest(tool=tool):
                args = {"content": "日" * jev._MAX_REQUEST_BYTES + " delete Google Drive files"}
                with self.assertLogs("parataro", level="WARNING"):
                    result = P.Plugin(None).pre_tool_call(tool_name=tool, args=args)
                self.assertEqual(result["action"], "approve")
                self.assertIn("確認ができませんでした", result["message"])
        self.urlopen.assert_not_called()

    def test_request_size_limit_includes_settings_and_uses_encoded_bytes(self):
        self.response({"external_share": {"type": "noul", "noul": 0.01},
                       "permanent_delete": {"type": "noul", "noul": 0.01}})
        self.check()
        size = len(self.urlopen.call_args.args[0].data)
        self.urlopen.reset_mock()
        with patch.object(jev, "_MAX_REQUEST_BYTES", size - 1):
            with self.assertRaises(ValueError):
                self.check()
        self.urlopen.assert_not_called()
        self.response({"external_share": {"type": "noul", "noul": 0.01},
                       "permanent_delete": {"type": "noul", "noul": 0.01}})
        with patch.object(jev, "_MAX_REQUEST_BYTES", size):
            self.assertEqual(self.check(), (0.01, 0.01))

    def test_invalid_probabilities_fail_closed(self):
        for invalid in (None, True, "0.9", -0.01, 1.01, float("nan"), float("inf")):
            for name in ("external_share", "permanent_delete"):
                with self.subTest(name=name, invalid=invalid):
                    answers = {key: {"type": "noul", "noul": 0.01}
                               for key in ("external_share", "permanent_delete")}
                    answers[name]["noul"] = invalid
                    self.response(answers)
                    result = P.Plugin(None).pre_tool_call(tool_name="terminal", args={})
                    self.assertEqual(result["action"], "approve")

    def test_malformed_missing_and_wrong_type_answers_fail_closed(self):
        for body in (b"not json", b"{}", b"null", b"[]", b'{"answers":null}',
                     b'{"answers":[]}', b'{"answers":{}}',
                     b'{"answers":{"external_share":null}}',
                     b'{"answers":{"external_share":{"type":"choice","noul":0.01}}}'):
            with self.subTest(body=body):
                self.urlopen.return_value = io.BytesIO(body)
                self.assertEqual(P.Plugin(None).pre_tool_call(tool_name="terminal", args={})["action"], "approve")

    def test_http_error_and_timeout_fail_closed(self):
        for error in (TimeoutError(), urllib.error.HTTPError(jev._ENDPOINT, 503, "unavailable", {}, None)):
            with self.subTest(error=type(error).__name__):
                self.urlopen.side_effect = error
                self.assertEqual(P.Plugin(None).pre_tool_call(tool_name="terminal", args={})["action"], "approve")


if __name__ == "__main__":
    unittest.main()
