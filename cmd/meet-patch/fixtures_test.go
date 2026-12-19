// google-meet v0.4.0 fixture files: the parts of the upstream sources the
// patcher touches, with the untouched lines between them.

package main

const upstreamInit = `def register(ctx):
    if _core_ships_google_meet():
        logger.info("google-meet: this Hermes core still ships Google Meet built in; "
                    "the plugin stays inactive until core drops it")
        return
    for name, schema, handler, emoji in _TOOLS:
        ctx.register_tool(name=name, toolset="google_meet", schema=schema, handler=handler,
                          check_fn=check_meet_requirements, emoji=emoji)
`

const upstreamTools = `    def _local():
        return pm.start(**common, session_id=_kw.get("session_id") or None)
`

const upstreamBot = `import os
import re
import sys
from pathlib import Path
from types import SimpleNamespace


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
        self.__dict__.update(out_dir=out_dir, meeting_id=meeting_id, url=url, _seen=set(),  # seen "speaker|text"
                             transcript_path=out_dir / "transcript.txt", status_path=out_dir / "status.json")
        out_dir.mkdir(parents=True, exist_ok=True)
        self._flush()

    def record_caption(self, speaker: str, text: str) -> None:
        """Append a caption line unless this exact (speaker, text) was already seen."""
        speaker, text = (speaker or "").strip() or "Unknown", (text or "").strip()
        key = f"{speaker}|{text}"
        if not text or key in self._seen:
            return
        self._seen.add(key)
        self.transcript_lines += 1
        self.last_caption_at = time.time()
        ts = time.strftime("%H:%M:%S", time.localtime(self.last_caption_at))
        with self.transcript_path.open("a", encoding="utf-8") as f:
            f.write(f"[{ts}] {speaker}: {text}\n")
        self._flush()

    def _flush(self):
        self.status_path.write_text(json.dumps({key: getattr(self, attr) for key, attr, _ in _STATUS_FIELDS}))

    def set(self, **kwargs):
        self.__dict__.update(kwargs)
        self._flush()


_CAPTION_OBSERVER_JS = r"""
(() => {
  if (window.__hermesMeetInstalled) return;
  window.__hermesMeetInstalled = true;
  window.__hermesMeetQueue = [];

  const captionSelector = '[role="region"][aria-label*="aption" i], ' +
                          'div[jsname="YSxPC"], ' +  // legacy
                          'div[jsname="tgaKEf"]';    // current (Apr 2026)

  function pushEntry(speaker, text) {
    if (!text || !text.trim()) return;
    window.__hermesMeetQueue.push({
      ts: Date.now(),
      speaker: (speaker || '').trim(),
      text: text.trim(),
    });
  }

  function scan(root) {
    // Meet captions render as rows of speaker label + text block. Selectors
    // vary across Meet rewrites; try a few shapes and fall back to raw text.
    const rows = root.querySelectorAll('div[jsname="dsyhDe"], div.CNusmb, div.TBMuR');
    if (rows.length) {
      rows.forEach((row) => {
        const spkEl = row.querySelector('div.KcIKyf, div.zs7s8d, span[jsname="YSxPC"]');
        const txtEl = row.querySelector('div.bh44bd, span[jsname="tgaKEf"], div.iTTPOb');
        pushEntry(spkEl ? spkEl.innerText : '', txtEl ? txtEl.innerText : row.innerText);
      });
      return;
    }
    // Fallback: treat the whole region's innerText as one anonymous line.
    pushEntry('', (root.innerText || '').split('\n').filter(Boolean).pop());
  }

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

  window.__hermesMeetDrain = () => {
    const out = window.__hermesMeetQueue.slice();
    window.__hermesMeetQueue = [];
    return out;
  };
})();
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
            _join(page, cfg, state, keep_mic=rt["enabled"])
            try:
                page.evaluate(_CAPTION_OBSERVER_JS)
            except Exception:
                raise
            _drain_loop(page, cfg, state, rt, stop_flag)
            _quiet(page.evaluate, _LEAVE_CALL_JS)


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
            for entry in (e for e in (queued if isinstance(queued, list) else ()) if isinstance(e, dict)):
                speaker = str(entry.get("speaker", ""))
                state.record_caption(speaker=speaker, text=str(entry.get("text", "")))
                pass  # upstream continues with realtime barge-in here
        except Exception:
            return
`
