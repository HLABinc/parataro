"""リアクションの事実を記録する。分類はしない(Bot が文脈から読む)。"""

import sqlite3
import time

from hermes_constants import get_hermes_home


def handle(event_type: str, context: dict):
    db = get_hermes_home() / "plugin-data" / "parataro" / "data.db"
    if not db.exists():
        return
    channel, ts = context.get("channel_id"), context.get("message_ts")
    if not channel or not ts:
        return
    con = sqlite3.connect(str(db), timeout=5)
    try:
        watched = con.execute(
            "SELECT 1 FROM posts WHERE channel=? AND ts=? UNION SELECT 1 FROM patrols WHERE space=?",
            (channel, ts, channel)).fetchone()
        if watched:
            con.execute("INSERT INTO reactions(channel,ts,user,reaction,added,at) VALUES(?,?,?,?,?,?)",
                        (channel, ts, context.get("user_id"), context.get("reaction"),
                         int(event_type == "reaction:added"), time.time()))
            con.commit()
    finally:
        con.close()
