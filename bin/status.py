"""稼働確認(コード3)。Slack 接続、モデル到達、見回りの最終成功、全体停止の状態。異常なら終了コード1。

PARATARO_OPS_CHANNEL があれば異常をそこに知らせる(cron や launchd から定期的に呼ぶ想定)。
"""

import json
import os
import sqlite3
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

home = Path(sys.argv[1])
hermes = sys.argv[2] if len(sys.argv) > 2 else "hermes"
env = {}
for line in (home / ".env").read_text().splitlines():
    if "=" in line and not line.startswith("#"):
        k, v = line.split("=", 1)
        env[k] = v.strip().strip('"')


def get(url, headers):
    req = urllib.request.Request(url, headers=headers)
    with urllib.request.urlopen(req, timeout=15) as r:
        return json.loads(r.read())


checks = {}
checks["jev_key"] = "configured (reachability not checked)" if env.get("PARATARO_JEV_API_KEY", "").strip() else "missing (approval required)"
try:
    d = get("https://slack.com/api/auth.test", {"Authorization": "Bearer " + env["SLACK_BOT_TOKEN"]})
    checks["slack"] = "ok" if d.get("ok") else d.get("error")
except Exception as e:
    checks["slack"] = f"error: {type(e).__name__}"
try:
    get(env["PARATARO_MODEL_BASE_URL"].rstrip("/") + "/models",
        {"Authorization": "Bearer " + env.get("PARATARO_MODEL_API_KEY", "")})
    checks["model"] = "ok"
except Exception as e:
    checks["model"] = f"error: {type(e).__name__}"

pid = home / "gateway.pid"
alive = False
if pid.exists():
    try:
        os.kill(int(json.loads(pid.read_text()).get("pid") if pid.read_text().strip().startswith("{") else pid.read_text().strip()), 0)
        alive = True
    except Exception:
        pass
checks["gateway"] = "ok" if alive else "not running"
checks["stopped"] = (home / "parataro.stopped").exists()
checks["meet"] = "not running"
if (home / "workspace/meetings/.active.json").is_file():
    try:
        result = subprocess.run([hermes, "meet", "status"], capture_output=True, text=True, timeout=15,
                                env={**os.environ, "HERMES_HOME": str(home)})
        status = json.loads(result.stdout)
        if status.get("reason") != "no active meeting":
            result.check_returncode()
            if status.get("alive"):
                checks["meet"] = "active"
    except (OSError, ValueError, AttributeError, subprocess.SubprocessError) as e:
        checks["meet"] = f"error: {type(e).__name__}"

jobs_file = home / "cron" / "jobs.json"
if jobs_file.exists():
    jobs = json.loads(jobs_file.read_text())
    jobs = jobs.get("jobs", jobs) if isinstance(jobs, dict) else jobs
    patrol = [j for j in jobs if str(j.get("name", "")).startswith("parataro patrol")]
    last = max((j.get("last_run_at") or "" for j in patrol), default="")
    checks["patrols"] = len(patrol)
    checks["patrol_last_run"] = last or None
    checks["patrol_failures"] = [j["name"] for j in patrol if j.get("last_status") == "error"]

db = home / "plugin-data" / "parataro" / "data.db"
if db.exists():
    con = sqlite3.connect(str(db))
    month = time.strftime("%Y-%m")
    checks["tokens_this_month"] = con.execute(
        "SELECT COALESCE(SUM(tokens_in+tokens_out),0) FROM usage_month WHERE month=?", (month,)).fetchone()[0]
    checks["by_space"] = dict(con.execute(
        "SELECT space, SUM(tokens_in+tokens_out) FROM usage_month WHERE month=? GROUP BY space", (month,)).fetchall())

print(json.dumps(checks, ensure_ascii=False, indent=1))
bad = checks["slack"] != "ok" or checks["model"] != "ok" or not alive or checks.get("patrol_failures")
if bad and env.get("PARATARO_OPS_CHANNEL"):
    body = json.dumps({"channel": env["PARATARO_OPS_CHANNEL"],
                       "text": "parataro の稼働確認で異常: " + json.dumps(checks, ensure_ascii=False)}).encode()
    req = urllib.request.Request("https://slack.com/api/chat.postMessage", data=body, method="POST", headers={
        "Authorization": "Bearer " + env["SLACK_BOT_TOKEN"], "Content-Type": "application/json; charset=utf-8"})
    urllib.request.urlopen(req, timeout=15).read()
sys.exit(1 if bad else 0)
