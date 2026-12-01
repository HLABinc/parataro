"""Meet のセットアップと停止。Hermes も Slack もなしで動く。"""

import json
import os
import runpy
import shutil
import subprocess
import tempfile
import time
import unittest
from contextlib import redirect_stderr
from io import StringIO
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

SCRIPT = Path(__file__).resolve().parents[1] / "bin/parataro"
DEFINITIONS = SCRIPT.read_text().split('case "${1:-}" in', 1)[0]
UNPATCHED = '''def register(ctx):
    if _core_ships_google_meet():
        logger.info("google-meet: this Hermes core still ships Google Meet built in; "
                    "the plugin stays inactive until core drops it")
        return
    for name, schema, handler, emoji in _TOOLS:
        ctx.register_tool(name=name, toolset="google_meet", schema=schema, handler=handler,
                          check_fn=check_meet_requirements, emoji=emoji)
'''
UNPATCHED_TOOLS = '''    def _local():
        return pm.start(**common, session_id=_kw.get("session_id") or None)
'''
PATCH = runpy.run_path(str(SCRIPT.with_name("meet-patch.py")))
UNPATCHED_BOT = '''import os
import re
import sys
''' + PATCH["BOT_IMPORTS"] + '''

def _quiet(fn, *args, **kwargs):
    try:
        return fn(*args, **kwargs)
    except Exception:
        return None


_STATUS_FIELDS = (
    ("transcriptLines", "transcript_lines", 0),
    ("captionsOn", "captions_on", False),
    ("lobbyWaiting", "lobby_waiting", False), ("joinAttemptedAt", "join_attempted_at", None),
    ("error", "error", None), ("exited", "exited", False),
)


class _BotState:
    def __init__(self, out_dir: Path, meeting_id: str, url: str):
        self.__dict__.update({attr: default for _, attr, default in _STATUS_FIELDS if attr})
''' + PATCH["RECORD"] + '''
    def _flush(self):
        self.status_path.write_text(json.dumps({key: getattr(self, attr) for key, attr, _ in _STATUS_FIELDS}))

    def set(self, **kwargs):
        self.__dict__.update(kwargs)
        self._flush()


_CAPTION_OBSERVER_JS = r"""
(() => {
  if (window.__hermesMeetInstalled) return;
  window.__hermesMeetInstalled = true;
''' + PATCH["OBSERVER_START"] + '''  function attach() {
    const el = document.querySelector(captionSelector);
    if (!el) return false;
    new MutationObserver(() => scan(el)).observe(el, { childList: true, subtree: true, characterData: true });
    scan(el);
    return true;
  }

  // Retry on interval — the caption region only appears after captions are
  // enabled and someone speaks.
  if (!attach()) {
    const iv = setInterval(() => { if (attach()) clearInterval(iv); }, 1500);
  }
''' + PATCH["OBSERVER_END"] + '''})();
"""


def _enable_captions(page):
    toggle = None
    if toggle is not None and _quiet(lambda: (toggle.click(timeout=3_000), True)):
        return False
    return None


def _join(page, cfg, state, timeout=30.0, *, keep_mic=False):
    deadline = time.time() + timeout
    while True:
        name_box = _visible(page.locator('input[aria-label*="name" i]'))
        if name_box is not None:
            _quiet(name_box.fill, cfg.guest_name, timeout=2_000)
        for label in ("Join now", "Ask to join"):
            raise AssertionError("unexpected ordinary join path")


def run_bot(pw, context_args, page, state, cfg=None, rt=None, stop_flag=None):
    if True:
        if True:
            browser = pw.chromium.launch(
            )
            context = browser.new_context(**context_args)
''' + PATCH["RUN_JOIN"] + '''            except Exception:
                raise
''' + PATCH["LEAVE"] + '''

def _drain_loop(page, state):
    last_admission_check = last_captions_check = last_presence_check = 0.0
    others_seen, alone_since = False, None
    while True:
        if state.in_call:
            captions = _enable_captions(page)
            if captions is not None:
                state.set(captions_on=captions, captions_enabled_attempted=True)
        try:
''' + PATCH["DRAIN_LOOP"] + '''                pass  # upstream continues with realtime barge-in here
        except Exception:
            return
'''


class MeetOps(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)
        self.source = self.home / "plugins/google-meet/__init__.py"
        self.bot = self.source.with_name("meet_bot.py")
        (self.home / "upstream.py").write_text(UNPATCHED, encoding="utf-8")
        (self.home / "upstream_bot.py").write_text(UNPATCHED_BOT, encoding="utf-8")
        (self.home / "upstream_tools.py").write_text(UNPATCHED_TOOLS, encoding="utf-8")
        fake = self.home / "hermes"
        fake.write_text('''#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$HERMES_HOME/calls"
case "$1 $2" in
  'plugins install')
    [ "$4" = --ref ]
    mkdir -p "$HERMES_HOME/plugins/google-meet"
    printf '{"google-meet":{"pinned":true,"revision":"%s"}}\n' "$5" > "$HERMES_HOME/plugins/.install-metadata.json"
    touch "$HERMES_HOME/plugins/google-meet/plugin.yaml"
    cp "$HERMES_HOME/upstream.py" "$HERMES_HOME/plugins/google-meet/__init__.py"
    cp "$HERMES_HOME/upstream_bot.py" "$HERMES_HOME/plugins/google-meet/meet_bot.py"
    cp "$HERMES_HOME/upstream_tools.py" "$HERMES_HOME/plugins/google-meet/tools.py"
    ;;
  'meet install') [ "$#" = 2 ]; touch "$HERMES_HOME/chromium" ;;
  'meet setup') [ -f "$HERMES_HOME/chromium" ] ;;
  'gateway run') grep -q 'local_notes_only' "$HERMES_HOME/plugins/google-meet/__init__.py" ;;
  'meet stop') rm "$HERMES_HOME/workspace/meetings/.active.json" ;;
  *) exit 2 ;;
esac
''')
        fake.chmod(0o755)
        self.env = {**os.environ, "PARATARO_HOME": str(self.home), "HERMES_BIN": str(fake)}

    def test_setup_pins_and_installs_transcribe_only_once(self):
        subprocess.run(["sh", "-c", DEFINITIONS + "\nsetup_meet\nsetup_meet", str(SCRIPT)],
                       env=self.env, check=True)
        calls = (self.home / "calls").read_text().splitlines()
        self.assertEqual(calls[0].split()[:5], ["plugins", "install", "NousResearch/hermes-official-plugins#google-meet",
                                               "--ref", "f814c83d070944b376f16b20379867d64cef3d4b"])
        self.assertEqual(calls[1:], ["meet setup", "meet install", "meet setup", "meet setup"])
        self.assertEqual(self.source.read_text().count("def local_notes_only"), 1)

    def test_start_repairs_only_the_expected_source_without_installing(self):
        self.source.parent.mkdir(parents=True)
        self.source.with_name("tools.py").write_text(UNPATCHED_TOOLS, encoding="utf-8")
        self.source.write_text(UNPATCHED, encoding="utf-8")
        self.bot.write_text(UNPATCHED_BOT, encoding="utf-8")
        docker = self.home / "docker"
        docker.write_text("#!/bin/sh\nexit 1\n")
        docker.chmod(0o755)
        env = {**self.env, "PATH": f"{self.home}:{os.environ['PATH']}"}
        for _ in range(2):
            subprocess.run([str(SCRIPT), "start"], env=env, check=True, capture_output=True)
        self.assertEqual((self.home / "calls").read_text().splitlines(), ["gateway run --accept-hooks"] * 2)
        self.source.write_text(UNPATCHED, encoding="utf-8")
        self.bot.write_text("# changed upstream\n")
        result = subprocess.run([str(SCRIPT), "start"], env=env, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("unexpected google-meet v0.4.0 source", result.stderr)
        self.assertEqual(self.source.read_text(encoding="utf-8"), UNPATCHED)
        self.assertEqual(self.bot.read_text(), "# changed upstream\n")

    def test_caption_patch_is_idempotent(self):
        self.source.parent.mkdir(parents=True)
        self.source.with_name("tools.py").write_text(UNPATCHED_TOOLS, encoding="utf-8")
        self.source.write_text(UNPATCHED, encoding="utf-8")
        # Exercise migration from the previous patch even on a clean checkout.
        self.bot.write_text(UNPATCHED_BOT.replace(PATCH["OBSERVE"], PATCH["REATTACH"]), encoding="utf-8")
        cmd = ["sh", "-c", DEFINITIONS + "\npatch_meet", str(SCRIPT)]
        subprocess.run(cmd, env=self.env, check=True)
        patched = self.bot.read_bytes()
        compile(patched, str(self.bot), "exec")
        self.assertEqual(patched.count(b"def _set_caption_language"), 1)
        self.assertIn(b'("captionLanguage", "caption_language", "unknown")', patched)
        # Simulate an installation of the exact preceding transcript patch.
        previous = (patched.decode().replace(PATCH["ROW_CAPTIONS"], PATCH["ROW_CAPTIONS_V1"])
                    .replace(PATCH["ATOMIC_CAPTION_WRITE"], PATCH["IN_PLACE_CAPTION_WRITE"])
                    .replace(PATCH["FLUSH_AND_LEAVE"], PATCH["FLUSH_AND_LEAVE_V1"])
                    .replace(PATCH["TRANSCRIPT_STATUS"], PATCH["LANGUAGE_STATUS"])
                    .replace(PATCH["TRANSCRIPT_IMPORTS"], PATCH["BOT_IMPORTS"])
                    .replace(PATCH["JOIN_HERE_TOO"], PATCH["JOIN_BUTTONS"])
                    .replace(PATCH["REPORT_JOIN_ERROR"], PATCH["RUN_JOIN"]))
        self.bot.write_text(previous, encoding="utf-8")
        subprocess.run(cmd, env=self.env, check=True)
        self.assertEqual(self.bot.read_bytes(), patched)
        snapshot = [(p.read_bytes(), p.stat().st_ino, p.stat().st_mtime_ns) for p in (self.source, self.bot)]
        subprocess.run(cmd, env=self.env, check=True)
        self.assertEqual(snapshot, [(p.read_bytes(), p.stat().st_ino, p.stat().st_mtime_ns)
                                    for p in (self.source, self.bot)])
        self.assertFalse((self.home / "calls").exists())

    @unittest.skipUnless(shutil.which("node"), "Node.js needed to exercise the caption observer")
    def test_observer_distinguishes_revisions_from_replaced_nodes(self):
        script = r'''
const assert = require('node:assert/strict');
let now = 0;
let root;
const box = (speaker, ...childNodes) => ({
  childNodes,
  closest: () => ({querySelector: () => speaker ? {textContent: speaker} : null}),
  matches: () => true,
});
const region = (...boxes) => ({querySelectorAll: () => boxes});
const window = {};
const document = {querySelector: () => root};
const performance = {now: () => now};
const setInterval = () => {};
class MutationObserver { observe() {} disconnect() {} }
const a = {textContent: '今日は哀'};
const b = {textContent: '田中'};
const c = {textContent: 'はい'};
const alice = box('Alice', a);
root = region(alice);
(() => {
''' + PATCH["ROW_CAPTIONS"] + r'''
})();
const drain = (t, final = false) => {
  now = t;
  return window.__hermesMeetDrain({final}).map(({id, speaker, text}) => [id, speaker, text]);
};
assert.deepEqual(drain(0), []);
alice.childNodes.push(b);
assert.deepEqual(drain(500), []);
alice.childNodes.pop();
a.textContent = '来週の会場は田中';
assert.deepEqual(drain(1000), []);
assert.deepEqual(drain(4000), [[1, 'Alice', '来週の会場は田中']]);
alice.childNodes.push(b); // Meet reuses even the text node of a temporary split.
a.textContent = '来週の会場は';
assert.deepEqual(drain(4200), []);
assert.deepEqual(drain(7200), [[1, 'Alice', '来週の会場は']]);
const bob = box('Bob', c);
root = region(alice, bob);
assert.deepEqual(drain(7300), [[2, 'Alice', '田中']]);
c.textContent = 'はい、確認します';
assert.deepEqual(drain(7400, true), [[3, 'Bob', 'はい、確認します']]);
assert.deepEqual(drain(7500, true), []);
bob.childNodes[0] = {textContent: 'では次へ'};
assert.deepEqual(drain(7600), []);
bob.childNodes[0] = {textContent: '続けます'};
assert.deepEqual(drain(7700, true), [[4, 'Bob', 'では次へ'], [5, 'Bob', '続けます']]);
const legacy = box('Carol', {textContent: '終わり'});
legacy.matches = () => false;
Object.defineProperty(legacy, 'textContent', {get: () => legacy.childNodes[0].textContent});
root = region(legacy);
assert.deepEqual(drain(7800, true), [[6, 'Carol', '終わり']]);
legacy.childNodes[0] = {textContent: 'ありがとう'};
assert.deepEqual(drain(7900, true), [[7, 'Carol', 'ありがとう']]);
'''
        subprocess.run(["node", "-"], input=script, text=True, check=True)

    def _load_patched_bot(self):
        self.source.parent.mkdir(parents=True)
        self.source.write_text(UNPATCHED, encoding="utf-8")
        self.source.with_name("tools.py").write_text(UNPATCHED_TOOLS, encoding="utf-8")
        self.bot.write_text(UNPATCHED_BOT, encoding="utf-8")
        PATCH["main"](self.bot.parent)
        bot = {"json": json, "time": time, "_LEAVE_CALL_JS": "leave"}
        exec(self.bot.read_text(encoding="utf-8"), bot)
        return bot

    def test_already_in_call_uses_join_here_too_or_exits_without_switching(self):
        bot = self._load_patched_bot()
        cfg = SimpleNamespace(guest_name="Bot")
        for scenario in ("callout", "late callout", "option missing"):
            with self.subTest(scenario=scenario):
                state = bot["_BotState"](self.home, "test", "")
                page, clicks = Mock(), []
                dialog, switch, got_it, menu, join = (Mock() for _ in range(5))
                controls = {("dialog", "Switch the call here"): dialog,
                            ("button", "Switch here"): switch,
                            ("button", "Other ways to join"): menu,
                            ("button", "Join here too"): join}
                page.get_by_role.side_effect = lambda role, name, exact: controls.get((role, name)) if exact else None
                dialog.get_by_role.return_value = got_it
                got_it.click.side_effect = lambda **_: clicks.append("Got it")
                menu.click.side_effect = lambda **_: clicks.append("Other ways to join")

                def visible(control):
                    if control is dialog and ("Got it" in clicks or (scenario == "late callout" and not clicks)):
                        return None
                    if control is join and ("Other ways to join" not in clicks or scenario == "option missing"):
                        return None
                    return control

                def join_click(**_):
                    if visible(dialog) or not visible(join):
                        raise TimeoutError("button blocked or missing")
                    clicks.append("Join here too")

                join.click.side_effect = join_click
                page.locator.return_value = None
                bot.update(_visible=visible, _mute_local_av=Mock(), _drain_loop=Mock(), _teardown_realtime=Mock())
                pw = Mock()
                pw.chromium.launch.return_value.version = "124.0.0.0"
                with redirect_stderr(StringIO()) as stderr:
                    result = bot["run_bot"](pw, {}, page, state, cfg, {"enabled": False})
                dialog.get_by_role.assert_called_once_with("button", name="Got it", exact=True)
                switch.click.assert_not_called()
                bot["_mute_local_av"].assert_called_with(page, keep_mic=False)
                if scenario == "option missing":
                    self.assertEqual(result, 1)
                    status = json.loads(state.status_path.read_text())
                    self.assertTrue(status["exited"])
                    self.assertIn("could not use 'Join here too'", status["error"])
                    self.assertIn(status["error"], stderr.getvalue())
                    bot["_drain_loop"].assert_not_called()
                else:
                    expected = ["Got it", "Other ways to join"]
                    if scenario == "late callout":
                        expected.reverse()
                    self.assertEqual(clicks, [*expected, "Join here too"])
                    bot["_drain_loop"].assert_called_once()

    def test_caption_block_revisions_and_final_drain(self):
        bot = self._load_patched_bot()
        state = bot["_BotState"](self.home, "test", "")
        page = Mock()
        page.evaluate.return_value = [{"speaker": "", "text": "今日は哀愁", "id": 1}]
        list(state.drain_captions(page))
        page.evaluate.return_value = [
            {"speaker": "Alice", "text": "来週", "id": 1},
            {"speaker": "Bob", "text": "はい", "id": 2},
            {"speaker": "Alice", "text": "来週", "id": 3},
        ]
        self.assertEqual(list(state.drain_captions(page, final=True)), ["Alice", "Bob", "Alice"])
        self.assertEqual(page.evaluate.call_args.args[1], {"final": True, "live": False})
        lines = state.transcript_path.read_text().splitlines()
        self.assertEqual([line.split("] ", 1)[1] for line in lines], ["Alice: 来週", "Bob: はい", "Alice: 来週"])
        self.assertEqual(state.transcript_lines, 3)

    def test_failed_final_revision_keeps_old_transcript_and_reports_error(self):
        bot = self._load_patched_bot()
        bot.update(_join=Mock(), _drain_loop=Mock())
        state = bot["_BotState"](self.home, "test", "")
        state.record_caption("Bob", "はい", 1)
        state.record_caption("Alice", "今日は哀愁", 2)
        original = state.transcript_path.read_bytes()
        page = Mock()
        page.evaluate.side_effect = [None, [{"speaker": "Alice", "text": "来週", "id": 2}], None]

        def fail_replace(src, dst):
            self.assertEqual(Path(src).parent, dst.parent)
            self.assertEqual(dst.read_bytes(), original)
            lines = Path(src).read_text(encoding="utf-8").splitlines()
            self.assertEqual([line.split("] ", 1)[1] for line in lines], ["Bob: はい", "Alice: 来週"])
            raise OSError("replace failed")

        pw = Mock()
        pw.chromium.launch.return_value.version = "124.0.0.0"
        stderr = StringIO()
        with patch("os.replace", side_effect=fail_replace) as replace, redirect_stderr(stderr):
            bot["run_bot"](pw, {}, page, state, rt={"enabled": False})
        replace.assert_called_once()
        page.evaluate.assert_called_with("leave")
        self.assertEqual(state.transcript_path.read_bytes(), original)
        self.assertFalse(Path(replace.call_args.args[0]).exists())
        error = json.loads(state.status_path.read_text())["transcriptError"]
        self.assertIn("OSError: replace failed", error)
        self.assertIn(error, stderr.getvalue())

    def test_stop_leaves_a_meeting_and_is_idempotent(self):
        active = self.home / "workspace/meetings/.active.json"
        active.parent.mkdir(parents=True)
        active.touch()
        for _ in range(2):
            subprocess.run([str(SCRIPT), "stop"], env=self.env, check=True, capture_output=True)
        self.assertTrue((self.home / "parataro.stopped").exists())
        self.assertFalse(active.exists())
        self.assertEqual((self.home / "calls").read_text().splitlines(), ["meet stop"])
