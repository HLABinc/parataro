// Exact v0.4.0 upstream and patched texts; transcribed verbatim from the
// retired Python patcher so the patched plugin stays byte-identical.

package main

// REGISTER
const register = `    if _core_ships_google_meet():
        logger.info("google-meet: this Hermes core still ships Google Meet built in; "
                    "the plugin stays inactive until core drops it")
        return
`

// ALLOW_EXTERNAL
const allowExternal = `    if _core_ships_google_meet():
        from hermes_cli.plugins_discovery import _get_enabled_plugins, _get_disabled_plugins
        if "google_meet" in (_get_enabled_plugins() or ()) and "google_meet" not in _get_disabled_plugins():
            logger.warning("google-meet: disable the bundled google_meet plugin to use this copy")
            return
`

// TOOLS
const toolsRegistration = `    for name, schema, handler, emoji in _TOOLS:
        ctx.register_tool(name=name, toolset="google_meet", schema=schema, handler=handler,
                          check_fn=check_meet_requirements, emoji=emoji)
`

// NOTES_ONLY
const notesOnly = `    from functools import partial
    from hermes_constants import get_hermes_home
    from .tools import _err

    def local_notes_only(name, handler, args, **kwargs):
        if args.get("node") or name == "meet_say":
            return _err("parataro only takes notes with a local, silent Meet bot")
        if name == "meet_join":
            if (args.get("mode") or "transcribe") != "transcribe":
                return _err("parataro only supports mode=transcribe")
            if (get_hermes_home() / "parataro.stopped").exists():
                return _err("parataro is stopped")
        return handler(args, **kwargs)

    for name, schema, handler, emoji in _TOOLS:
        ctx.register_tool(name=name, toolset="google_meet", schema=schema,
                          handler=partial(local_notes_only, name, handler),
                          check_fn=check_meet_requirements, emoji=emoji)
`

// BOT_IMPORTS
const botImports = `from pathlib import Path
from types import SimpleNamespace
`

// TRANSCRIPT_IMPORTS
const transcriptImports = `from pathlib import Path
from tempfile import NamedTemporaryFile
from types import SimpleNamespace
`

// STATUS
const captionStatus = `    ("captionsOn", "captions_on", False),
    ("lobbyWaiting", "lobby_waiting", False), ("joinAttemptedAt", "join_attempted_at", None),
`

// LANGUAGE_STATUS
const languageStatus = `    ("captionsOn", "captions_on", False),
    ("captionLanguage", "caption_language", "unknown"),
    ("captionLanguageError", "caption_language_error", None),
    ("lobbyWaiting", "lobby_waiting", False), ("joinAttemptedAt", "join_attempted_at", None),
`

// TRANSCRIPT_STATUS
const transcriptStatus = `    ("captionsOn", "captions_on", False),
    ("captionLanguage", "caption_language", "unknown"),
    ("captionLanguageError", "caption_language_error", None),
    ("transcriptError", "transcript_error", None),
    ("lobbyWaiting", "lobby_waiting", False), ("joinAttemptedAt", "join_attempted_at", None),
`

// OBSERVER_START + OBSERVE + OBSERVER_END
const observerObserve = `  window.__hermesMeetQueue = [];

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
`

// OBSERVER_START + REATTACH + OBSERVER_END
const observerReattach = `  window.__hermesMeetQueue = [];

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

  let current = null;
  const observer = new MutationObserver(() => scan(current));
  function attach() {
    const el = document.querySelector(captionSelector);
    if (el === current) return;
    observer.disconnect();
    current = el;
    if (!el) return;
    observer.observe(el, { childList: true, subtree: true, characterData: true });
    scan(el);
  }

  // Meet can replace the caption region when the language changes (#118049).
  attach();
  setInterval(attach, 1500);

  window.__hermesMeetDrain = () => {
    const out = window.__hermesMeetQueue.slice();
    window.__hermesMeetQueue = [];
    return out;
  };
`

// ROW_CAPTIONS_V1
const rowCaptionsV1 = `  const captionSelector = '[role="region"][aria-label*="aption" i]';
  const textSelector = '.VbkSUe, div.bh44bd, span[jsname="tgaKEf"], div.iTTPOb';
  const rowSelector = '.nMcdL, div[jsname="dsyhDe"], div.CNusmb, div.TBMuR';
  const nameSelector = '.KcIKyf, .zs7s8d, span[jsname="YSxPC"]';
  const queue = [];
  const retired = new WeakSet();
  const written = new WeakSet();
  const settleMs = 3000;
  let active = null;
  let nextId = 0;

  function emit(text = active?.text) {
    if (!text || text === active.sentText && active.speaker === active.sentSpeaker) return;
    queue.push({id: active.id, speaker: active.speaker, text});
    active.sentText = text;
    active.sentSpeaker = active.speaker;
  }

  function scan(root) {
    const now = performance.now();
    let found = false;
    for (const box of root?.querySelectorAll(textSelector) || []) {
      if (retired.has(box)) continue;
      const row = box.closest(rowSelector) || box.parentElement;
      const speaker = row.querySelector(nameSelector)?.textContent.trim() || '';
      // Meet keeps history in one box and sometimes splits and rejoins its live tail.
      const blocks = Array.from(box.matches('.VbkSUe') ? box.childNodes : [box])
        .filter(node => !written.has(node) && node.textContent.trim());
      if (!blocks.length) continue;
      if (active?.box !== box || (speaker && active.speaker && speaker !== active.speaker)) {
        emit();
        if (active && active.box !== box) retired.add(active.box);
        active = {id: ++nextId, box, speaker: '', text: ''};
      }
      const name = speaker || active.speaker;
      if (name !== active.speaker) active.changedAt = now;
      active.speaker = name;
      const firstSeen = new Map(blocks.map(node => [node, active.firstSeen?.get(node) ?? now]));
      // A brief split is not a boundary. Wait for the successor to stick around.
      let i = 0;
      while (i + 1 < blocks.length && now - firstSeen.get(blocks[i + 1]) >= settleMs) {
        emit(blocks[i].textContent.trim());
        written.add(blocks[i++]);
        active = {id: ++nextId, box, speaker: name, text: ''};
      }
      active.firstSeen = firstSeen;
      const text = blocks.slice(i).map(node => node.textContent.trim()).join(' ');
      if (text !== active.text) Object.assign(active, {text, changedAt: now});
      found = true;
    }
    if (!found && active) {
      emit();
      active = null;
    }
  }

  let current = null;
  const observer = new MutationObserver(() => scan(current));
  function attach() {
    const el = document.querySelector(captionSelector) ||
               document.querySelector('div[jsname="YSxPC"], div[jsname="tgaKEf"]');
    if (el === current) return;
    observer.disconnect();
    current = el;
    if (el) observer.observe(el, {childList: true, subtree: true, characterData: true});
    scan(el);
  }

  // Meet can replace the caption region when the language changes (#118049).
  attach();
  setInterval(attach, 1500);

  window.__hermesMeetDrain = ({final, live}) => {
    attach();
    scan(current);
    if (active && (final || live || performance.now() - active.changedAt >= settleMs)) emit();
    return queue.splice(0);
  };
`

// ROW_CAPTIONS
const rowCaptions = `  const captionSelector = '[role="region"][aria-label*="aption" i]';
  const textSelector = '.VbkSUe, div.bh44bd, span[jsname="tgaKEf"], div.iTTPOb';
  const rowSelector = '.nMcdL, div[jsname="dsyhDe"], div.CNusmb, div.TBMuR';
  const nameSelector = '.KcIKyf, .zs7s8d, span[jsname="YSxPC"]';
  const queue = [];
  const retired = new WeakSet();
  const written = new WeakSet();
  const settleMs = 3000;
  let active = null;
  let nextId = 0;

  function emit(text = active?.text) {
    if (!text || text === active.sentText && active.speaker === active.sentSpeaker) return;
    queue.push({id: active.id, speaker: active.speaker, text});
    active.sentText = text;
    active.sentSpeaker = active.speaker;
  }

  function scan(root) {
    const now = performance.now();
    let found = false;
    for (const box of root?.querySelectorAll(textSelector) || []) {
      if (retired.has(box)) continue;
      const row = box.closest(rowSelector) || box.parentElement;
      const speaker = row.querySelector(nameSelector)?.textContent.trim() || '';
      // Meet keeps history in one box and sometimes splits and rejoins its live tail.
      const split = box.matches('.VbkSUe');
      const blocks = Array.from(box.childNodes).filter(node => !written.has(node) && node.textContent.trim());
      if (!blocks.length) continue;
      if (active?.box !== box || active.node !== blocks[0] ||
          (speaker && active.speaker && speaker !== active.speaker)) {
        emit();
        if (active && active.box !== box) retired.add(active.box);
        active = {id: ++nextId, box, speaker: '', text: ''};
      }
      const name = speaker || active.speaker;
      if (name !== active.speaker) active.changedAt = now;
      active.speaker = name;
      const firstSeen = new Map(blocks.map(node => [node, active.firstSeen?.get(node) ?? now]));
      // A brief split is not a boundary. Wait for the successor to stick around.
      let i = 0;
      while (split && i + 1 < blocks.length && now - firstSeen.get(blocks[i + 1]) >= settleMs) {
        emit(blocks[i].textContent.trim());
        written.add(blocks[i++]);
        active = {id: ++nextId, box, speaker: name, text: ''};
      }
      active.node = blocks[i];
      active.firstSeen = firstSeen;
      const text = split ? blocks.slice(i).map(node => node.textContent.trim()).join(' ') : box.textContent.trim();
      if (text !== active.text) Object.assign(active, {text, changedAt: now});
      found = true;
    }
    if (!found && active) {
      emit();
      active = null;
    }
  }

  let current = null;
  const observer = new MutationObserver(() => scan(current));
  function attach() {
    const el = document.querySelector(captionSelector) ||
               document.querySelector('div[jsname="YSxPC"], div[jsname="tgaKEf"]');
    if (el === current) return;
    observer.disconnect();
    current = el;
    if (el) observer.observe(el, {childList: true, subtree: true, characterData: true});
    scan(el);
  }

  // Meet can replace the caption region when the language changes (#118049).
  attach();
  setInterval(attach, 1500);

  window.__hermesMeetDrain = ({final, live}) => {
    attach();
    scan(current);
    if (active && (final || live || performance.now() - active.changedAt >= settleMs)) emit();
    return queue.splice(0);
  };
`

// RECORD
const record = `        self.__dict__.update(out_dir=out_dir, meeting_id=meeting_id, url=url, _seen=set(),  # seen "speaker|text"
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
`

// RECORD_BLOCK.replace(ATOMIC_CAPTION_WRITE, IN_PLACE_CAPTION_WRITE)
const recordInPlace = `        self.__dict__.update(out_dir=out_dir, meeting_id=meeting_id, url=url,
                             transcript_path=out_dir / "transcript.txt", status_path=out_dir / "status.json")
        self._last_caption = self._last_offset = None
        out_dir.mkdir(parents=True, exist_ok=True)
        self._flush()

    def record_caption(self, speaker: str, text: str, block_id: int | None = None) -> None:
        """Write one line per DOM block; Meet can revise the last one after a pause."""
        speaker = " ".join((speaker or "").split()) or "Unknown"
        text = " ".join((text or "").split())
        caption = (block_id, speaker, text)
        if not text or caption == self._last_caption:
            return
        revise = block_id is not None and self._last_caption is not None and block_id == self._last_caption[0]
        now = time.time()
        ts = time.strftime("%H:%M:%S", time.localtime(now))
        with self.transcript_path.open("r+b" if revise else "ab") as f:
            if revise:
                f.seek(self._last_offset)
            self._last_offset = f.tell()
            f.write(f"[{ts}] {speaker}: {text}\n".encode("utf-8"))
            if revise:
                f.truncate()
        self._last_caption = caption
        self.transcript_lines += not revise
        self.last_caption_at = now
        self._flush()

    def drain_captions(self, page, *, final=False, live=False):
        queued = page.evaluate("opts => window.__hermesMeetDrain?.(opts)", {"final": final, "live": live})
        for entry in (e for e in (queued if isinstance(queued, list) else ()) if isinstance(e, dict)):
            speaker = str(entry.get("speaker", ""))
            self.record_caption(speaker, str(entry.get("text", "")), entry.get("id"))
            yield speaker
`

// RECORD_BLOCK
const recordBlock = `        self.__dict__.update(out_dir=out_dir, meeting_id=meeting_id, url=url,
                             transcript_path=out_dir / "transcript.txt", status_path=out_dir / "status.json")
        self._last_caption = self._last_offset = None
        out_dir.mkdir(parents=True, exist_ok=True)
        self._flush()

    def record_caption(self, speaker: str, text: str, block_id: int | None = None) -> None:
        """Write one line per DOM block; Meet can revise the last one after a pause."""
        speaker = " ".join((speaker or "").split()) or "Unknown"
        text = " ".join((text or "").split())
        caption = (block_id, speaker, text)
        if not text or caption == self._last_caption:
            return
        revise = block_id is not None and self._last_caption is not None and block_id == self._last_caption[0]
        now = time.time()
        ts = time.strftime("%H:%M:%S", time.localtime(now))
        line = f"[{ts}] {speaker}: {text}\n".encode("utf-8")
        if revise:
            tmp = None
            try:
                with self.transcript_path.open("rb") as previous, NamedTemporaryFile(
                    dir=self.transcript_path.parent, delete=False,
                ) as f:
                    tmp = f.name
                    f.write(previous.read(self._last_offset))
                    f.write(line)
                    os.chmod(tmp, os.fstat(previous.fileno()).st_mode & 0o777)
                os.replace(tmp, self.transcript_path)
            except BaseException:
                if tmp is not None:
                    _quiet(os.unlink, tmp)
                raise
        else:
            with self.transcript_path.open("ab") as f:
                offset = f.tell()
                f.write(line)
            self._last_offset = offset
        self._last_caption = caption
        self.transcript_lines += not revise
        self.last_caption_at = now
        self._flush()

    def drain_captions(self, page, *, final=False, live=False):
        queued = page.evaluate("opts => window.__hermesMeetDrain?.(opts)", {"final": final, "live": live})
        for entry in (e for e in (queued if isinstance(queued, list) else ()) if isinstance(e, dict)):
            speaker = str(entry.get("speaker", ""))
            self.record_caption(speaker, str(entry.get("text", "")), entry.get("id"))
            yield speaker
`

// CAPTIONS
const enableCaptions = `    if toggle is not None and _quiet(lambda: (toggle.click(timeout=3_000), True)):
        return False
    return None


def _join(`

// SELECT_LANGUAGE
const selectLanguage = `    if toggle is not None and _quiet(lambda: (toggle.click(timeout=3_000), True)):
        return False
    # In the newer layout this button opens a popover, not a toggle.
    launcher = _visible(page.get_by_role("button", name="Captions and translation", exact=True))
    if launcher is None:
        return None
    try:
        pressed = launcher.get_attribute("aria-pressed", timeout=1_000)
        if pressed == "true":
            return True
        if pressed != "false" or launcher.get_attribute("aria-haspopup", timeout=1_000) != "dialog":
            return None
        if launcher.get_attribute("aria-expanded", timeout=1_000) != "true":
            launcher.click(timeout=1_000)
        dialog = page.get_by_role("dialog", name="Captions and translation", exact=True)
        dialog.get_by_role("button", name="Turn on captions", exact=True).click(timeout=1_000)
        return False
    except Exception:
        return None
    finally:
        if _quiet(launcher.get_attribute, "aria-expanded", timeout=1_000) == "true":
            _quiet(lambda: page.keyboard.press("Escape"))


_MEETING_LANGUAGE_RE = re.compile(r"\b(?:Meeting language|Language of the meeting)\b", re.IGNORECASE)


def _set_caption_language(page, language: str) -> None:
    """Choose the spoken language, then verify the selection before reporting success."""
    # Attendee uses More options → Settings → Captions and ul[aria-label="Meeting language"].
    languages = page.get_by_role("listbox", name=_MEETING_LANGUAGE_RE).or_(
        page.locator('ul[aria-label="Meeting language"]:visible'))
    dialog = page.get_by_role("dialog")
    picker = dialog.get_by_role("combobox", name=_MEETING_LANGUAGE_RE).first
    settings = _visible(page.get_by_role("button", name=re.compile(r"^Captions? settings$", re.IGNORECASE)))
    try:
        if settings is not None:
            settings.click(timeout=1_500)
        else:
            page.get_by_role("button", name="More options", exact=True).first.click(timeout=1_500)
            menu_item = page.get_by_role("menuitem", name="Settings", exact=True).or_(
                page.locator("li:visible").filter(has=page.get_by_text("Settings", exact=True)))
            menu_item.first.click(timeout=1_500)
        if not picker.is_visible():
            dialog.get_by_role("tab", name="Captions", exact=True).or_(  # current Meet: tab; older: button
                dialog.get_by_role("button", name="Captions", exact=True)).first.click(timeout=1_500)
        picker.click(timeout=1_500)
        option = languages.get_by_role("option", name=language, exact=True).or_(
            languages.locator("li").filter(has_text=re.compile(rf"^\s*{re.escape(language)}\s*$")))
        if language == "Japanese":
            option = option.or_(languages.locator('li[data-value="ja-JP"]'))
        option = option.first
        if option.get_attribute("aria-selected", timeout=1_500) != "true":
            option.click(timeout=1_500)
            languages.first.wait_for(state="hidden", timeout=1_500)
            if not picker.get_by_text(language, exact=True).is_visible():
                picker.click(timeout=1_500)
                option.and_(page.locator('[aria-selected="true"]')).wait_for(timeout=1_500)
    finally:
        if _visible(languages) is not None:
            _quiet(lambda: page.keyboard.press("Escape"))
        close = _visible(dialog.get_by_role("button", name=re.compile(r"^Close dialog(?:ue)?$", re.IGNORECASE)))
        if close is not None:
            _quiet(close.click, timeout=1_500)
        else:
            _quiet(lambda: page.keyboard.press("Escape"))


def _join(`

// LOOP_START
const loopStart = `    last_admission_check = last_captions_check = last_presence_check = 0.0
    others_seen, alone_since = False, None
`

// LANGUAGE_CONFIG
const languageConfig = `    last_admission_check = last_captions_check = last_presence_check = 0.0
    language = os.environ.get("HERMES_MEET_CAPTION_LANGUAGE", "").strip() or "Japanese"
    language_attempts = next_language_check = 0
    others_seen, alone_since = False, None
`

// LOOP_CAPTIONS
const loopCaptions = `                state.set(captions_on=captions, captions_enabled_attempted=True)
        try:
`

// LANGUAGE_ATTEMPTS
const languageAttempts = `                state.set(captions_on=captions, captions_enabled_attempted=True)
        if state.in_call and state.captions_on and state.caption_language == "unknown" and now >= next_language_check:
            language_attempts += 1
            try:
                _set_caption_language(page, language)
            except Exception as exc:
                if language_attempts == 3:
                    state.set(caption_language="failed",
                              caption_language_error=f"{language}: {type(exc).__name__}: {str(exc)[:500]}")
                else:
                    next_language_check = time.time() + 2 ** language_attempts
            else:
                state.set(caption_language="set", caption_language_error=None)
        try:
`

// DRAIN_LOOP
const drainLoop = `            queued = page.evaluate("window.__hermesMeetDrain && window.__hermesMeetDrain()")
            for entry in (e for e in (queued if isinstance(queued, list) else ()) if isinstance(e, dict)):
                speaker = str(entry.get("speaker", ""))
                state.record_caption(speaker=speaker, text=str(entry.get("text", "")))
`

// DRAIN_BLOCKS
const drainBlocks = `            for speaker in state.drain_captions(page, live=realtime):
`

// LEAVE
const leaveCall = `            _drain_loop(page, cfg, state, rt, stop_flag)
            _quiet(page.evaluate, _LEAVE_CALL_JS)
`

// FLUSH_AND_LEAVE_V1
const flushAndLeaveV1 = `            try:
                _drain_loop(page, cfg, state, rt, stop_flag)
            finally:
                _quiet(lambda: list(state.drain_captions(page, final=True)))
                _quiet(page.evaluate, _LEAVE_CALL_JS)
`

// FLUSH_AND_LEAVE
const flushAndLeave = `            try:
                _drain_loop(page, cfg, state, rt, stop_flag)
            finally:
                try:
                    list(state.drain_captions(page, final=True))
                except Exception as exc:
                    message = f"final caption drain failed: {type(exc).__name__}: {exc}"
                    _quiet(state.set, transcript_error=message)
                    _quiet(print, f"google_meet bot: {message}", file=sys.stderr)
                _quiet(page.evaluate, _LEAVE_CALL_JS)
`

// JOIN
const join = `    deadline = time.time() + timeout
    while True:
        name_box = _visible(page.locator('input[aria-label*="name" i]'))
`

// GUEST_JOIN
const guestJoin = `    deadline = time.time() + timeout
    while True:
        # Newer Meet asks guests to pick "Continue as guest" before the name field appears.
        guest = _visible(page.get_by_role("button", name="Continue as guest", exact=True))
        if guest is not None:
            _quiet(lambda: guest.click(timeout=3_000))
        name_box = _visible(page.locator('input[aria-label*="name" i]'))
`

// JOIN_BUTTONS
const joinButtons = `        if name_box is not None:
            _quiet(name_box.fill, cfg.guest_name, timeout=2_000)
        for label in ("Join now", "Ask to join"):
`

// JOIN_HERE_TOO
const joinHereToo = `        if name_box is not None:
            _quiet(name_box.fill, cfg.guest_name, timeout=2_000)
        switch_dialog = page.get_by_role("dialog", name="Switch the call here", exact=True)
        if (_visible(switch_dialog) is not None
                or _visible(page.get_by_role("button", name="Switch here", exact=True)) is not None):
            for attempt in range(2):
                try:
                    if _visible(switch_dialog) is not None:
                        switch_dialog.get_by_role("button", name="Got it", exact=True).click(timeout=3_000)
                    _mute_local_av(page, keep_mic=keep_mic)
                    join = page.get_by_role("button", name="Join here too", exact=True)
                    if _visible(join) is None:
                        page.get_by_role("button", name="Other ways to join", exact=True).click(timeout=3_000)
                    # Switching would disconnect the other client using this account.
                    join.click(timeout=3_000)
                except Exception as exc:
                    # The callout can appear after the menu opens and block the click.
                    if attempt == 0 and _visible(switch_dialog) is not None:
                        continue
                    raise RuntimeError("account already in call: could not use 'Join here too'") from exc
                print("google_meet bot: clicked 'Join here too'", file=sys.stderr)
                return
        for label in ("Join now", "Ask to join"):
`

// RUN_JOIN
const runJoin = `            _join(page, cfg, state, keep_mic=rt["enabled"])
            try:
                page.evaluate(_CAPTION_OBSERVER_JS)
`

// REPORT_JOIN_ERROR
const reportJoinError = `            try:
                _join(page, cfg, state, keep_mic=rt["enabled"])
            except RuntimeError as exc:
                state.set(error=str(exc), exited=True)
                print(f"google_meet bot: {exc}", file=sys.stderr)
                _teardown_realtime(rt)
                return 1
            try:
                page.evaluate(_CAPTION_OBSERVER_JS)
`

// CONTEXT
const contextArgs = `            )
            context = browser.new_context(**context_args)
`

// CURRENT_UA
const currentUserAgent = `            )
            # Meet rejects the stale Chrome/124 UA (and HeadlessChrome) with "You can't join this video call".
            os_part = "Macintosh; Intel Mac OS X 10_15_7" if sys.platform == "darwin" else "X11; Linux x86_64"
            context_args["user_agent"] = (f"Mozilla/5.0 ({os_part}) AppleWebKit/537.36 (KHTML, like Gecko) "
                                          f"Chrome/{browser.version.split('.')[0]}.0.0.0 Safari/537.36")
            context = browser.new_context(**context_args)
`

// LOCAL_JOIN
const localJoin = `        return pm.start(**common, session_id=_kw.get("session_id") or None)
`

// SIGNED_IN_JOIN
const signedInJoin = `        # parataro: Slack joins also use the bot user's saved sign-in (hermes meet auth); hlab.college rejects guests.
        from hermes_constants import get_hermes_home
        auth = get_hermes_home() / "workspace" / "meetings" / "auth.json"
        return pm.start(**common, session_id=_kw.get("session_id") or None,
                        auth_state=str(auth) if auth.is_file() else None)
`
