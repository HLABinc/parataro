"""Resolve Slack permalinks for the current turn; Lake is the fallback, not a scope bypass."""

from __future__ import annotations

import html
import json
import logging
import os
import re
import threading
import time
import urllib.parse
import urllib.request
from concurrent.futures import Future, wait
from datetime import datetime, timezone

from . import slack

log = logging.getLogger("parataro")
_TS = r"[0-9]{10}\.[0-9]{6}"
_PERMALINK = re.compile(
    r"(?:^|(?<=[\s<(\[]))(?:https?://(?:[a-z0-9-]+\.)*slack\.com/)?"
    r"archives/([CGD][A-Z0-9]{1,20})/p([0-9]{16})(?:\?([^\s<>|)\]]*))?"
    r"(?=$|[\s<>|)\]]|[.,!?](?=$|[\s<>]))",
    re.IGNORECASE | re.ASCII,
)
_TAIL = r"\n[A-Z0-9]+\n[0-9a-f]{64}(?:$|\n)"
_RECORD_TAIL = re.compile(rf"\n(?:({_TS})\n)?({_TS})\n([A-Z0-9]+)\n[0-9a-f]{{64}}(?=$|\n)")
_MARKER = "\nslack-live-message\n"
_TIMEOUT = 12
_MAX_MESSAGES = 40
UNREAD = "リンク先を読めませんでした。Lake への反映が数分遅れているか、検索対象外の可能性があります（Slack は番号付きチャンネルのみ）。"
_SLOTS = threading.BoundedSemaphore(6)
_OPENER = urllib.request.build_opener(slack._NoRedirect)


def permalinks(text: str) -> dict[tuple[str, str], str | None]:
    links = {}
    for m in _PERMALINK.finditer(html.unescape(text)):
        channel, digits, query = m.groups()
        key = channel.upper(), f"{digits[:10]}.{digits[10:]}"
        if len(links) == 3 and key not in links:
            continue
        root = urllib.parse.parse_qs(query or "").get("thread_ts", [""])[0]
        if not links.get(key):
            links[key] = root if re.fullmatch(_TS, root) and root <= key[1] else None
    return links


def _remaining(deadline):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError("permalink lookup deadline")
    return remaining


def _slack_thread(channel, linked, root, deadline):
    def page(ts, cursor=None):
        return slack.replies_page(channel, ts, limit=100, cursor=cursor,
                                  timeout=min(3, _remaining(deadline)), retries=0)

    response = page(root or linked)
    messages = response.get("messages", [])
    if not root and messages:
        root = messages[0].get("thread_ts")
        if root and root != linked:
            response = page(root)
            messages = response.get("messages", [])
    # shortcut: four Slack pages; increase only if real threads regularly exceed the bound.
    for _ in range(3):
        cursor = (response.get("response_metadata") or {}).get("next_cursor")
        if not cursor:
            break
        try:
            response = page(root or linked, cursor)
        except Exception as e:
            log.info("parataro: Slack pagination stopped for %s/%s (%s)", channel, linked, type(e).__name__)
            break
        messages.extend(response.get("messages", []))
    incomplete = bool(response.get("has_more") or (response.get("response_metadata") or {}).get("next_cursor"))
    return (messages, incomplete) if any(m.get("ts") == linked for m in messages) else ([], False)


class _Lake:
    def __init__(self, deadline):
        self.deadline = deadline
        self.url = os.environ["LAKE_MCP_URL"]
        self.headers = {"Authorization": "Bearer " + os.environ["LAKE_MCP_TOKEN"],
                        "Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
        result = self.rpc("initialize", {"protocolVersion": "2025-03-26", "capabilities": {},
                                         "clientInfo": {"name": "parataro", "version": "1"}})
        self.headers["MCP-Protocol-Version"] = result["protocolVersion"]
        self.rpc("notifications/initialized", {}, notification=True)

    def rpc(self, method, params, *, notification=False):
        payload = {"jsonrpc": "2.0", "method": method, "params": params}
        if not notification:
            payload["id"] = 1
        request = urllib.request.Request(self.url, json.dumps(payload).encode(), self.headers)
        with _OPENER.open(request, timeout=_remaining(self.deadline)) as response:
            if notification:
                return None
            if response.headers.get_content_type() == "text/event-stream":
                for line in response:
                    _remaining(self.deadline)
                    if line.startswith(b"data:"):
                        packet = json.loads(line[5:])
                        if packet.get("id") == 1:
                            break
                else:
                    raise ValueError("Lake MCP response missing")
            else:
                packet = json.load(response)
        return packet["result"]

    def search(self, pattern, start, cursor):
        args = {"pattern": pattern, "limit": 100, "types": ["slack"],
                "from": datetime.fromtimestamp(float(start) - 1, timezone.utc).isoformat()}
        if cursor:
            args["cursor"] = cursor
        result = self.rpc("tools/call", {"name": "regex_search", "arguments": args})
        if result.get("isError"):
            raise RuntimeError("Lake regex_search failed")
        return json.loads(result["content"][0]["text"])


def _collect(records, channel, out):
    prefix = f"slack-message:{channel}:"
    for record in records:
        if not isinstance(record, dict) or record.get("source_type") != "slack":
            continue
        metadata = record.get("metadata")
        source = metadata.get("source_object_id") if isinstance(metadata, dict) else None
        if not isinstance(source, str) or not source.startswith(prefix) or not re.fullmatch(_TS, ts := source[len(prefix):]):
            continue
        snippet = record.get("snippet")
        if not isinstance(snippet, str):
            continue
        try:
            timestamp = datetime.fromisoformat(record["timestamp"])
        except (KeyError, TypeError, ValueError):
            continue
        if timestamp.tzinfo is None or (ts in out and out[ts][0] >= timestamp):
            continue
        for match in reversed(list(_RECORD_TAIL.finditer(snippet))):
            thread, msg_ts, user = match.groups()
            if msg_ts != ts:
                continue
            before = snippet[:match.start()]
            if _MARKER in before:
                text = before.split(_MARKER, 1)[1]
            elif before.startswith("..."):
                # shortcut: Lake exports hit-centered snippets; use full bodies if MCP adds them.
                text = "[Lake 抜粋] " + before
            else:
                continue
            out[ts] = timestamp, {"ts": ts, "thread_ts": thread or ts, "user": user, "text": text}
            break


def _lake_thread(channel, linked, root, deadline):
    lake = _Lake(deadline)
    records = {}

    def search(ts, *, thread=False, pages=1):
        # Target the timestamp in the message payload, not its earlier envelope metadata.
        pattern = rf"(?m)^{re.escape(ts)}" + (rf"(?:\n{_TS})?" if thread else "") + _TAIL
        cursor = None
        for _ in range(pages):
            result = lake.search(pattern, ts, cursor)
            _collect(result["matches"], channel, records)
            cursor = result["header"].get("next_cursor")
            if not cursor:
                break
        return bool(cursor)

    # shortcut: two newest pages plus direct lookups for the linked message and parent.
    def thread_search(ts):
        try:
            return search(ts, thread=True, pages=2)
        except Exception as e:
            log.info("parataro: Lake thread search stopped for %s/%s (%s)", channel, ts, type(e).__name__)
            return True

    incomplete = thread_search(root) if root else False
    try:
        if linked not in records:
            search(linked)
        if linked not in records:
            return [], False
        actual = records[linked][1]["thread_ts"]
        if root != actual:
            root = actual
            incomplete = thread_search(root)
        if root not in records:
            search(root)
    except Exception as e:
        log.warning("parataro: Lake lookup incomplete for %s/%s (%s)", channel, linked, type(e).__name__)
        incomplete = True
    if linked not in records:
        return [], False
    if records[linked][1]["thread_ts"] != root:
        return [records[linked][1]], True
    return [m for _, m in records.values() if m["thread_ts"] == root or m["ts"] == root], incomplete or root not in records


def _lake_allowed(channel, requester, member, deadline):
    # Lake's numbered-channel policy checks names, not visibility or the requester.
    if not channel.startswith("C"):
        return False
    info = slack.call("conversations.info", form=True, channel=channel,
                      timeout=min(2, _remaining(deadline)), retries=0)["channel"]
    if not (info.get("is_channel") is True and info.get("is_private") is False
            and info.get("is_ext_shared") is False and not info.get("is_pending_ext_shared")
            and re.match(r"^[0-9]{3}_", info.get("name") or "")):
        return False
    if member:
        return True
    # Full workspace members can read local public channels without joining them. Guests cannot.
    user = slack.call("users.info", form=True, user=requester,
                      timeout=min(2, _remaining(deadline)), retries=0)["user"]
    return bool(not info.get("is_org_shared") and info.get("context_team_id")
                and info["context_team_id"] == user.get("team_id")
                and user.get("is_restricted") is False and user.get("is_ultra_restricted") is False
                and not (user.get("deleted") or user.get("is_stranger") or user.get("is_bot")))


def _linked_body(channel, linked, root, deadline, requester):
    member = False
    slack_deadline = min(deadline, time.monotonic() + 4)
    for source in ("Slack", "Lake"):
        try:
            if source == "Slack":
                member = slack.is_member(channel, requester, deadline=slack_deadline)
                if not member:
                    continue
                messages, incomplete = _slack_thread(channel, linked, root, slack_deadline)
            else:
                if not _lake_allowed(channel, requester, member, deadline):
                    continue
                messages, incomplete = _lake_thread(channel, linked, root, deadline)
            if messages:
                return _render(messages, linked, source, incomplete)
        except Exception as e:
            reason = e.error if isinstance(e, slack.SlackError) else type(e).__name__
            log.info("parataro: %s permalink lookup failed for %s/%s (%s)", source, channel, linked, reason)
    log.info("parataro: permalink unreadable %s/%s", channel, linked)
    return UNREAD


def _render(messages, linked, source, incomplete):
    def escape(value):
        return value.replace("</parataro>", "&lt;/parataro&gt;").replace("<parataro:", "&lt;parataro:")

    rows = []
    remaining = 3600
    # Reserve space for the linked message and root; fill with the newest replies.
    root = min(messages, key=lambda m: m["ts"])
    root_ts = root["ts"] if root.get("thread_ts", root["ts"]) == root["ts"] else None
    ordered = sorted(messages, key=lambda m: m["ts"], reverse=True)
    ordered.sort(key=lambda m: 0 if m["ts"] == linked else 1 if m["ts"] == root_ts else 2)
    partial = incomplete
    for m in ordered[:_MAX_MESSAGES]:
        ts = m["ts"]
        prefix = escape(f"{'[リンク先] ' if ts == linked else ''}{ts} {m.get('user') or m.get('bot_id') or '?'}: ")
        text = escape(m.get("text") or "")
        if remaining <= len(prefix) + 2:
            break
        length = min(900, remaining - len(prefix) - 2)
        clipped = len(text) > length
        partial = partial or clipped or text.startswith("[Lake 抜粋]")
        row = prefix + text[:length] + ("…" if clipped else "")
        rows.append((ts, row))
        remaining -= len(row) + 1
    partial = partial or len(rows) < len(messages)
    return "\n".join([f"取得元: {source}" + ("（一部のみ）" if partial else ""),
                      *(row for _, row in sorted(rows))])


def linked_context(text, requester=None):
    links = permalinks(text) if isinstance(text, str) else {}
    if not links:
        return []
    deadline = time.monotonic() + _TIMEOUT
    jobs = {}

    def resolve(job, channel, ts, root):
        try:
            job.set_result(_linked_body(channel, ts, root, deadline, requester))
        except Exception:
            log.exception("parataro: permalink context failed for %s/%s", channel, ts)
            job.set_result(UNREAD)
        finally:
            _SLOTS.release()

    for key, root in links.items():
        # No backlog. A slow socket can outlive the turn deadline; do not wait for it on shutdown.
        if not requester or not _SLOTS.acquire(blocking=False):
            continue
        job = Future()
        try:
            threading.Thread(target=resolve, args=(job, *key, root), daemon=True).start()
            jobs[key] = job
        except Exception:
            _SLOTS.release()
            log.exception("parataro: could not start permalink lookup")
    done, _ = wait(jobs.values(), timeout=max(0, deadline - time.monotonic()))
    blocks = []
    for channel, ts in links:
        job = jobs.get((channel, ts))
        blocks.append((f"linked Slack thread {channel} {ts}", job.result() if job in done else UNREAD))
    return blocks
