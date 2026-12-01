"""Offline, exact-source patches for the pinned Hermes google-meet plugin."""

import sys
from pathlib import Path
from tempfile import NamedTemporaryFile


REGISTER = '''    if _core_ships_google_meet():
        logger.info("google-meet: this Hermes core still ships Google Meet built in; "
                    "the plugin stays inactive until core drops it")
        return
'''
ALLOW_EXTERNAL = '''    if _core_ships_google_meet():
        from hermes_cli.plugins_discovery import _get_enabled_plugins, _get_disabled_plugins
        if "google_meet" in (_get_enabled_plugins() or ()) and "google_meet" not in _get_disabled_plugins():
            logger.warning("google-meet: disable the bundled google_meet plugin to use this copy")
            return
'''
TOOLS = '''    for name, schema, handler, emoji in _TOOLS:
        ctx.register_tool(name=name, toolset="google_meet", schema=schema, handler=handler,
                          check_fn=check_meet_requirements, emoji=emoji)
'''
NOTES_ONLY = '''    from functools import partial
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
'''
STATUS = '''    ("captionsOn", "captions_on", False),
    ("lobbyWaiting", "lobby_waiting", False), ("joinAttemptedAt", "join_attempted_at", None),
'''
LANGUAGE_STATUS = '''    ("captionsOn", "captions_on", False),
    ("captionLanguage", "caption_language", "unknown"),
    ("captionLanguageError", "caption_language_error", None),
    ("lobbyWaiting", "lobby_waiting", False), ("joinAttemptedAt", "join_attempted_at", None),
'''
OBSERVE = '''  function attach() {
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
'''
REATTACH = '''  let current = null;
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
'''
CAPTIONS = '''    if toggle is not None and _quiet(lambda: (toggle.click(timeout=3_000), True)):
        return False
    return None


def _join('''
SELECT_LANGUAGE = r'''    if toggle is not None and _quiet(lambda: (toggle.click(timeout=3_000), True)):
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


def _join('''
LOOP_START = '''    last_admission_check = last_captions_check = last_presence_check = 0.0
    others_seen, alone_since = False, None
'''
LANGUAGE_CONFIG = '''    last_admission_check = last_captions_check = last_presence_check = 0.0
    language = os.environ.get("HERMES_MEET_CAPTION_LANGUAGE", "").strip() or "Japanese"
    language_attempts = next_language_check = 0
    others_seen, alone_since = False, None
'''
LOOP_CAPTIONS = '''                state.set(captions_on=captions, captions_enabled_attempted=True)
        try:
            queued = page.evaluate("window.__hermesMeetDrain && window.__hermesMeetDrain()")
'''
LANGUAGE_ATTEMPTS = '''                state.set(captions_on=captions, captions_enabled_attempted=True)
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
            queued = page.evaluate("window.__hermesMeetDrain && window.__hermesMeetDrain()")
'''

JOIN = '''    deadline = time.time() + timeout
    while True:
        name_box = _visible(page.locator('input[aria-label*="name" i]'))
'''
GUEST_JOIN = '''    deadline = time.time() + timeout
    while True:
        # Newer Meet asks guests to pick "Continue as guest" before the name field appears.
        guest = _visible(page.get_by_role("button", name="Continue as guest", exact=True))
        if guest is not None:
            _quiet(lambda: guest.click(timeout=3_000))
        name_box = _visible(page.locator('input[aria-label*="name" i]'))
'''
CONTEXT = '''            )
            context = browser.new_context(**context_args)
'''
CURRENT_UA = '''            )
            # Meet rejects the stale Chrome/124 UA (and HeadlessChrome) with "You can't join this video call".
            os_part = "Macintosh; Intel Mac OS X 10_15_7" if sys.platform == "darwin" else "X11; Linux x86_64"
            context_args["user_agent"] = (f"Mozilla/5.0 ({os_part}) AppleWebKit/537.36 (KHTML, like Gecko) "
                                          f"Chrome/{browser.version.split('.')[0]}.0.0.0 Safari/537.36")
            context = browser.new_context(**context_args)
'''

LOCAL_JOIN = '''        return pm.start(**common, session_id=_kw.get("session_id") or None)
'''
SIGNED_IN_JOIN = '''        # parataro: Slack joins also use the bot user's saved sign-in (hermes meet auth); hlab.college rejects guests.
        from hermes_constants import get_hermes_home
        auth = get_hermes_home() / "workspace" / "meetings" / "auth.json"
        return pm.start(**common, session_id=_kw.get("session_id") or None,
                        auth_state=str(auth) if auth.is_file() else None)
'''


def patch(path, replacements):
    source = text = path.read_text(encoding="utf-8")
    for before, after in replacements:
        if text.count(after) == 1 and text.count(before) == 0:
            continue
        if text.count(before) != 1 or after in text:
            raise SystemExit(f"{path}: unexpected google-meet v0.4.0 source; review the patch")
        text = text.replace(before, after)
    return source, text


def main(plugin):
    changes = {
        plugin / "__init__.py": ((REGISTER, ALLOW_EXTERNAL), (TOOLS, NOTES_ONLY)),
        plugin / "meet_bot.py": ((STATUS, LANGUAGE_STATUS), (OBSERVE, REATTACH), (CAPTIONS, SELECT_LANGUAGE),
                                 (LOOP_START, LANGUAGE_CONFIG), (LOOP_CAPTIONS, LANGUAGE_ATTEMPTS),
                                 (JOIN, GUEST_JOIN), (CONTEXT, CURRENT_UA)),
        plugin / "tools.py": ((LOCAL_JOIN, SIGNED_IN_JOIN),),
    }
    checked = {path: patch(path, replacements) for path, replacements in changes.items()}
    for path, (source, text) in checked.items():
        if source != text:
            with NamedTemporaryFile(mode="w", dir=path.parent, encoding="utf-8", delete=False) as tmp:
                tmp.write(text)
            Path(tmp.name).replace(path)


if __name__ == "__main__":
    main(Path(sys.argv[1]))
