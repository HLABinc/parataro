"""Meet のセットアップと停止。Hermes も Slack もなしで動く。"""

import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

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
UNPATCHED_BOT = '''_STATUS_FIELDS = (
    ("captionsOn", "captions_on", False),
    ("lobbyWaiting", "lobby_waiting", False), ("joinAttemptedAt", "join_attempted_at", None),
)
_CAPTION_OBSERVER_JS = r"""
  function attach() {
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
"""


def _enable_captions(page):
    toggle = None
    if toggle is not None and _quiet(lambda: (toggle.click(timeout=3_000), True)):
        return False
    return None


def _join(page, timeout):
    deadline = time.time() + timeout
    while True:
        name_box = _visible(page.locator('input[aria-label*="name" i]'))
        return


def run_bot(pw, context_args):
    if True:
        if True:
            browser = pw.chromium.launch(
            )
            context = browser.new_context(**context_args)


def _drain_loop(page, state):
    last_admission_check = last_captions_check = last_presence_check = 0.0
    others_seen, alone_since = False, None
    while True:
        if state.in_call:
            captions = _enable_captions(page)
            if captions is not None:
                state.set(captions_on=captions, captions_enabled_attempted=True)
        try:
            queued = page.evaluate("window.__hermesMeetDrain && window.__hermesMeetDrain()")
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
        installed = SCRIPT.parents[1] / "run/home/plugins/google-meet/meet_bot.py"
        if installed.is_file():
            shutil.copyfile(installed, self.bot)
        else:
            self.bot.write_text(UNPATCHED_BOT, encoding="utf-8")
        cmd = ["sh", "-c", DEFINITIONS + "\npatch_meet", str(SCRIPT)]
        subprocess.run(cmd, env=self.env, check=True)
        patched = self.bot.read_bytes()
        compile(patched, str(self.bot), "exec")
        self.assertEqual(patched.count(b"def _set_caption_language"), 1)
        self.assertIn(b'("captionLanguage", "caption_language", "unknown")', patched)
        snapshot = [(p.read_bytes(), p.stat().st_ino, p.stat().st_mtime_ns) for p in (self.source, self.bot)]
        subprocess.run(cmd, env=self.env, check=True)
        self.assertEqual(snapshot, [(p.read_bytes(), p.stat().st_ino, p.stat().st_mtime_ns)
                                    for p in (self.source, self.bot)])
        self.assertFalse((self.home / "calls").exists())

    def test_stop_leaves_a_meeting_and_is_idempotent(self):
        active = self.home / "workspace/meetings/.active.json"
        active.parent.mkdir(parents=True)
        active.touch()
        for _ in range(2):
            subprocess.run([str(SCRIPT), "stop"], env=self.env, check=True, capture_output=True)
        self.assertTrue((self.home / "parataro.stopped").exists())
        self.assertFalse(active.exists())
        self.assertEqual((self.home / "calls").read_text().splitlines(), ["meet stop"])
