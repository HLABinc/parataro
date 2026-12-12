"""Meet のセットアップと停止。Hermes も Slack もなしで動く。

パッチ処理そのものは cmd/meet-patch(Go)のテストが持ち、ここでは bin/parataro が
補助の道具をどの順でどう呼ぶかだけを見る(道具は偽物に差し替える)。
"""

import os
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "bin/parataro"
DEFINITIONS = SCRIPT.read_text().split('case "${1:-}" in', 1)[0]
SHA = "f814c83d070944b376f16b20379867d64cef3d4b"

HERMES = '''#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$HERMES_HOME/calls"
case "$1 $2" in
  'plugins install')
    mkdir -p "$HERMES_HOME/plugins/google-meet"
    touch "$HERMES_HOME/plugins/google-meet/plugin.yaml"
    ;;
  'meet install') touch "$HERMES_HOME/chromium" ;;
  'meet setup') [ -f "$HERMES_HOME/chromium" ] ;;
  'meet stop') rm "$HERMES_HOME/workspace/meetings/.active.json" ;;
  'gateway run') ;;
  *) exit 2 ;;
esac
'''
PARATAROCTL = '''#!/bin/sh
set -eu
printf 'parataroctl %s\\n' "$*" >> "$HERMES_HOME/calls"
case "$1" in
  meet-pinned) [ -f "$2/google-meet/plugin.yaml" ] ;;
  *) exit 2 ;;
esac
'''
MEET_PATCH = '''#!/bin/sh
set -eu
printf 'meet-patch %s\\n' "$*" >> "$HERMES_HOME/calls"
'''


class MeetOps(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name) / "home"
        self.home.mkdir()
        self.tools = Path(tmp.name) / "tools"
        self.tools.mkdir()
        for name, body in (("hermes", HERMES), ("parataroctl", PARATAROCTL), ("meet-patch", MEET_PATCH)):
            (self.tools / name).write_text(body)
            (self.tools / name).chmod(0o755)
        self.plugins = self.home / "plugins"
        self.plugin = self.plugins / "google-meet"
        self.env = {**os.environ, "PARATARO_HOME": str(self.home),
                    "HERMES_BIN": str(self.tools / "hermes"), "PARATARO_TOOLS": str(self.tools)}

    def calls(self):
        path = self.home / "calls"
        return path.read_text().splitlines() if path.exists() else []

    def install_plugin(self):
        self.plugin.mkdir(parents=True)
        (self.plugin / "plugin.yaml").touch()

    def test_setup_meet_pins_installs_once_and_patches(self):
        subprocess.run(["sh", "-c", DEFINITIONS + "\nsetup_meet\nsetup_meet", str(SCRIPT)],
                       env=self.env, check=True)
        pinned = f"parataroctl meet-pinned {self.plugins} {SHA}"
        self.assertEqual(self.calls(), [
            pinned,
            f"plugins install NousResearch/hermes-official-plugins#google-meet --ref {SHA} --yes-deps --no-enable --force",
            pinned,
            f"meet-patch {self.plugin}",
            "meet setup",
            "meet install",
            "meet setup",
            pinned,
            f"meet-patch {self.plugin}",
            "meet setup",
        ])

    def test_start_patches_the_plugin_without_installing(self):
        self.install_plugin()
        docker = self.tools / "docker"
        docker.write_text("#!/bin/sh\nexit 1\n")
        docker.chmod(0o755)
        env = {**self.env, "PATH": f"{self.tools}:{os.environ['PATH']}"}
        for _ in range(2):
            subprocess.run([str(SCRIPT), "start"], env=env, check=True, capture_output=True)
        self.assertEqual(self.calls(), [f"meet-patch {self.plugin}", "gateway run --accept-hooks"] * 2)

    def test_stop_leaves_a_meeting_and_is_idempotent(self):
        active = self.home / "workspace/meetings/.active.json"
        active.parent.mkdir(parents=True)
        active.touch()
        for _ in range(2):
            subprocess.run([str(SCRIPT), "stop"], env=self.env, check=True, capture_output=True)
        self.assertTrue((self.home / "parataro.stopped").exists())
        self.assertFalse(active.exists())
        self.assertEqual(self.calls(), ["meet stop"])

    def test_missing_tool_says_how_to_build(self):
        for command, tool in ((["status"], "parataroctl"), (["tunnel"], "lake-tunnel")):
            with self.subTest(command=command):
                result = subprocess.run([str(SCRIPT), *command],
                                        env={**self.env, "PARATARO_TOOLS": str(self.tools / "absent")},
                                        capture_output=True, text=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"{tool} がありません", result.stderr)
                self.assertIn("deploy/build-tools.sh", result.stderr)
