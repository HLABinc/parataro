"""Meet のセットアップと停止。Hermes も Slack もなしで動く。"""

import os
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


class MeetOps(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)
        self.source = self.home / "plugins/google-meet/__init__.py"
        (self.home / "upstream.py").write_text(UNPATCHED)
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
        self.source.write_text(UNPATCHED)
        docker = self.home / "docker"
        docker.write_text("#!/bin/sh\nexit 1\n")
        docker.chmod(0o755)
        env = {**self.env, "PATH": f"{self.home}:{os.environ['PATH']}"}
        for _ in range(2):
            subprocess.run([str(SCRIPT), "start"], env=env, check=True, capture_output=True)
        self.assertEqual((self.home / "calls").read_text().splitlines(), ["gateway run --accept-hooks"] * 2)
        self.source.write_text("# changed upstream\n")
        result = subprocess.run([str(SCRIPT), "start"], env=env, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("unexpected google-meet v0.4.0 source", result.stderr)
        self.assertEqual(self.source.read_text(), "# changed upstream\n")

    def test_stop_leaves_a_meeting_and_is_idempotent(self):
        active = self.home / "workspace/meetings/.active.json"
        active.parent.mkdir(parents=True)
        active.touch()
        for _ in range(2):
            subprocess.run([str(SCRIPT), "stop"], env=self.env, check=True, capture_output=True)
        self.assertTrue((self.home / "parataro.stopped").exists())
        self.assertFalse(active.exists())
        self.assertEqual((self.home / "calls").read_text().splitlines(), ["meet stop"])
