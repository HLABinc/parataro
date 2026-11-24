"""files.py の単体テスト。ネットワーク・Slack はモック、Hermes なしで動く。"""

import importlib.util
import io
import os
import sys
import tempfile
import types
import unittest
import urllib.error
import urllib.request
from pathlib import Path

PKG = Path(__file__).resolve().parents[1] / "hermes" / "plugins" / "parataro"

# parataro/__init__.py は別ワーカーの作業中なので files.py を単体で読む
_pkg = types.ModuleType("parataro")
_pkg.__path__ = [str(PKG)]
sys.modules["parataro"] = _pkg


def _load(name):
    spec = importlib.util.spec_from_file_location(name, PKG / (name.rpartition(".")[2] + ".py"))
    mod = importlib.util.module_from_spec(spec)
    sys.modules[name] = mod
    spec.loader.exec_module(mod)
    return mod


slack = _load("parataro.slack")
files = _load("parataro.files")


class FakeResp(io.BytesIO):
    def __init__(self, data: bytes, content_type: str = "application/octet-stream"):
        super().__init__(data)
        self.headers = {"Content-Type": content_type}

    def __enter__(self):
        return self

    def __exit__(self, *a):
        return False


class FakeOpener:
    def __init__(self, behavior):
        self.behavior = behavior  # req -> FakeResp or raises
        self.requests = []

    def open(self, req, timeout=0):
        self.requests.append(req)
        return self.behavior(req)


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.home = Path(self.tmp.name)
        for d in ("cache/documents", "cache/images", "cache/audio", "cache/videos",
                  "cache/spillover", "attachments/images"):
            (self.home / d).mkdir(parents=True)
        self._old_home = os.environ.get("HERMES_HOME")
        self._old_token = os.environ.get("SLACK_BOT_TOKEN")
        os.environ["HERMES_HOME"] = str(self.home)
        os.environ["SLACK_BOT_TOKEN"] = "xoxb-test"
        self._save = (slack.file_info, slack._opener)

    def tearDown(self):
        slack.file_info, slack._opener = self._save
        if self._old_home is None:
            os.environ.pop("HERMES_HOME", None)
        else:
            os.environ["HERMES_HOME"] = self._old_home
        if self._old_token is None:
            os.environ.pop("SLACK_BOT_TOKEN", None)
        else:
            os.environ["SLACK_BOT_TOKEN"] = self._old_token
        self.tmp.cleanup()


class AttachmentPaths(unittest.TestCase):
    def test_media_urls_local_paths(self):
        ev = types.SimpleNamespace(
            media_urls=["/h/cache/documents/doc_a_x.pdf", "https://files.slack.com/x", ""])
        self.assertEqual(files.attachment_paths(ev), ["/h/cache/documents/doc_a_x.pdf"])

    def test_no_event_shape(self):
        self.assertEqual(files.attachment_paths(types.SimpleNamespace()), [])
        self.assertEqual(files.attachment_paths({"media_urls": ["/x"]}), ["/x"])
        self.assertEqual(files.attachment_paths(None), [])


class Cleanup(Base):
    def test_deletes_only_inside_cache_and_attachment_images(self):
        inside = self.home / "cache" / "documents" / "doc_1_a.pdf"
        inside.write_bytes(b"x")
        att = self.home / "attachments" / "images" / "i.png"
        att.write_bytes(b"x")
        outside = self.home / "SOUL.md"
        outside.write_bytes(b"x")
        sibling = Path(self.tmp.name).parent / "never_touch_parataro_test"
        sibling.write_bytes(b"x")
        n = files.cleanup([str(inside), str(att), str(outside), str(sibling),
                           str(self.home / "cache" / "images" / "missing.png"),
                           str(self.home / "cache" / "documents" / ".." / ".." / "SOUL.md"),
                           "not a path at all ///"])
        self.assertEqual(n, 2)
        self.assertFalse(inside.exists())
        self.assertFalse(att.exists())
        self.assertTrue(outside.exists())
        self.assertTrue(sibling.exists())
        sibling.unlink()

    def test_missing_is_ignored(self):
        self.assertEqual(files.cleanup([str(self.home / "cache" / "images" / "none")]), 0)


class Sweep(Base):
    def test_deletes_only_old_files(self):
        old = self.home / "cache" / "images" / "img_old.jpg"
        old.write_bytes(b"x")
        new = self.home / "cache" / "images" / "img_new.jpg"
        new.write_bytes(b"x")
        old_spill = self.home / "cache" / "spillover" / "s.txt"
        old_spill.write_bytes(b"x")
        for f in (old, old_spill):
            os.utime(f, (0, 0))
        out = files.sweep(max_age_seconds=3600)
        self.assertFalse(old.exists())
        self.assertFalse(old_spill.exists())
        self.assertTrue(new.exists())
        self.assertEqual(out["deleted"]["images"], 1)
        self.assertEqual(out["deleted"]["spillover"], 1)
        # spillover 保持を短くする専用キーは無い(sessions.retention_days が効くだけ)
        self.assertIsNone(out["spillover_retention"]["dedicated_key"])
        self.assertEqual(out["spillover_retention"]["config_key"], "sessions.retention_days")


class Fetch(Base):
    def info(self, **kw):
        base = {"id": "F1", "name": "report.pdf", "mimetype": "application/pdf",
                "size": 3, "channels": ["C1"],
                "url_private_download": "https://files.slack.com/files-pri/T-F/x.pdf"}
        base.update(kw)
        return base

    def test_refuses_file_not_shared_in_allowed_channels(self):
        slack.file_info = lambda fid: self.info(channels=["COTHER"], shares=None)
        out = files.fetch("F1", {"C1", "D1"})
        self.assertFalse(out["ok"])
        self.assertEqual(out["error"], "not_shared_in_allowed_channels")

    def test_refuses_by_shares_check_too(self):
        slack.file_info = lambda fid: self.info(
            channels=[], groups=[], ims=[], shares={"private": {"COTHER": [{}]}})
        self.assertFalse(files.fetch("F1", {"C1"})["ok"])

    def test_allows_im_share(self):
        slack.file_info = lambda fid: self.info(channels=[], ims=["D1"], groups=[])
        slack._opener = FakeOpener(lambda req: FakeResp(b"pdf"))
        out = files.fetch("F1", {"D1"})
        self.assertTrue(out["ok"])

    def test_declared_size_cap(self):
        slack.file_info = lambda fid: self.info(size=21 * 1024 * 1024)
        opener = FakeOpener(lambda req: FakeResp(b"x"))
        slack._opener = opener
        out = files.fetch("F1", {"C1"})
        self.assertFalse(out["ok"])
        self.assertEqual(out["error"], "too_large")
        self.assertEqual(opener.requests, [])  # ダウンロードすらしない

    def test_download_size_cap(self):
        slack.file_info = lambda fid: self.info(size=None)
        slack._opener = FakeOpener(lambda req: FakeResp(b"x" * (files.MAX_BYTES + 1)))
        out = files.fetch("F1", {"C1"})
        self.assertFalse(out["ok"])
        self.assertEqual(out["error"], "too_large")

    def test_sanitizes_name_and_saves_document(self):
        slack.file_info = lambda fid: self.info(name="../../etc/passwd\x00 .pdf")
        slack._opener = FakeOpener(lambda req: FakeResp(b"pdf"))
        out = files.fetch("F1", {"C1"})
        self.assertTrue(out["ok"], out)
        p = Path(out["path"])
        self.assertTrue(p.name.startswith("doc_"), p.name)
        self.assertTrue(p.name.endswith("_passwd .pdf"), p.name)
        self.assertEqual(p.resolve().parent, (self.home / "cache" / "documents").resolve())
        self.assertTrue(out["sandbox_path"].startswith("/root/.hermes/cache/documents/"))
        self.assertEqual(out["size"], 3)

    def test_image_goes_to_image_cache(self):
        slack.file_info = lambda fid: self.info(name="p.png", mimetype="image/png")
        slack._opener = FakeOpener(lambda req: FakeResp(b"png"))
        out = files.fetch("F1", {"C1"})
        p = Path(out["path"])
        self.assertTrue(p.name.startswith("img_"))
        self.assertTrue(p.name.endswith(".png"))
        self.assertEqual(p.resolve().parent, (self.home / "cache" / "images").resolve())

    def test_slack_error_surfaces_as_error(self):
        def boom(fid):
            raise slack.SlackError("files.info", "missing_scope")
        slack.file_info = boom
        self.assertEqual(files.fetch("F1", {"C1"}), {"ok": False, "error": "missing_scope"})


class Download(Base):
    def test_sends_token_only_to_slack_hosts(self):
        seen = []

        def ok(req):
            seen.append(req)
            return FakeResp(b"data")
        slack._opener = FakeOpener(ok)
        self.assertEqual(slack.download("https://files.slack.com/x", 1024), b"data")
        self.assertIn("xoxb-test", seen[0].get_header("Authorization"))

    def test_refuses_non_slack_host(self):
        with self.assertRaises(slack.SlackError) as cm:
            slack.download("https://evil.example.com/x", 1024)
        self.assertEqual(cm.exception.error, "blocked_host")

    def test_refuses_evil_redirect(self):
        def redir(req):
            raise urllib.error.HTTPError(req.full_url, 302, "Found",
                                         {"Location": "https://evil.example.com/steal"}, None)
        slack._opener = FakeOpener(redir)
        with self.assertRaises(slack.SlackError) as cm:
            slack.download("https://files.slack.com/x", 1024)
        self.assertEqual(cm.exception.error, "blocked_redirect")

    def test_follows_slack_redirect(self):
        calls = []

        def behavior(req):
            calls.append(req.full_url)
            if len(calls) == 1:
                raise urllib.error.HTTPError(req.full_url, 302, "Found",
                                             {"Location": "https://cdn.slack.com/real"}, None)
            return FakeResp(b"data")
        slack._opener = FakeOpener(behavior)
        self.assertEqual(slack.download("https://files.slack.com/x", 1024), b"data")
        self.assertEqual(calls[1], "https://cdn.slack.com/real")

    def test_html_response_rejected(self):
        slack._opener = FakeOpener(lambda req: FakeResp(b"<html>login</html>", "text/html"))
        with self.assertRaises(slack.SlackError) as cm:
            slack.download("https://files.slack.com/x", 1024)
        self.assertEqual(cm.exception.error, "html_response")


if __name__ == "__main__":
    unittest.main()
