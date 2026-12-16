"""承認カードを依頼者本人だけに見せるための Slack アダプタのラップ。

Hermes の exec 承認カードは chat.postMessage でスレッドに貼られるので、外部組織と共有した
チャンネルでは依頼者以外にも中身とボタンが見える。ボタンは依頼者しか押せない(gateway/
approval_actor.py)が、要求は「見せない」こと。そこでチャンネルとグループ DM では
chat.postEphemeral に変える。1 対 1 DM では Hermes の既定のままにする。

# shortcut: wraps private Slack adapter methods; if Hermes renames them, cards fall back to a normal thread post (still requester-only clickable).
# shortcut: Hermes posts a command too long for the card to the thread publicly (base_exec_approval.send_full_command). Unreachable while the Docker sandbox has no host mounts (shell approvals are skipped; ours use short fixed text); wrap SlackAdapter.send_exec_approval before adding docker_volumes or another backend.
"""

from __future__ import annotations

import logging
import re
import sys
import threading

log = logging.getLogger("parataro")

_install_lock = threading.Lock()  # register() と最初の dispatch が同時に来ても二重ラップしない
# テストは Hermes なしで動くので、依存は関数ごとに遅延で引く。


# Hermes はプラグインを hermes_plugins.platforms__slack.adapter として読む(相対 import)。
# plugins.platforms.slack.adapter は別のコピーで、gateway はそちらのクラスを使わない。
_ADAPTER_NAME = re.compile(r"platforms(?:\.|__)slack(?:__home_[0-9a-f]+)?\.adapter$")


def _adapter_modules() -> list:
    """読み込み済みの Slack アダプタ モジュール全部(名前違いのコピーも含む)。"""
    return [m for n, m in list(sys.modules.items())
            if m is not None and _ADAPTER_NAME.search(n) and getattr(m, "SlackAdapter", None) is not None]


def _adapter_module():
    """Hermes の Slack アダプタのモジュール。なければ None(Hermes 外のテストでは常に None)。"""
    mods = _adapter_modules()
    return mods[0] if mods else None


def _send_result():
    A = _adapter_module()
    if A is not None and getattr(A, "SendResult", None) is not None:
        return A.SendResult
    import types
    return types.SimpleNamespace  # 成功/失敗と同じ属性(success, message_id, error)で十分


def _sanitize_blocks(blocks):
    A = _adapter_module()
    fn = getattr(A, "sanitize_blocks", None) if A is not None else None
    return fn(blocks) if fn else blocks


def _t(key: str, **kw) -> str:
    A = _adapter_module()
    fn = getattr(A, "t", None) if A is not None else None
    return fn(key, **kw) if fn else key  # テストでは翻訳文面が要らない(通知用フォールバック)


def _http():
    """response_url への POST 用。Slack アダプタの aiohttp と同じ trust_env で送る。"""
    A = _adapter_module()
    try:
        import aiohttp as mod
    except ImportError:
        return None, None
    trust_env_fn = getattr(A, "gateway_trust_env", None) if A is not None else None
    return mod, (trust_env_fn() if trust_env_fn else True)


def _requester(session_key: str, request_id: str | None) -> str:
    """この承認に答えられる依頼者の Slack user id。

    ソースはボタンを押したときと同じ pending entry の authority
    (tools.approval.list_gateway_approval_authority)。request_id がない/一致しないときは
    キューが 1 件だけならその requester を採用する。分からなければ空文字を返し、
    呼び出し側は Hermes 既定(全員に見えるカード)に倒す。
    """
    try:
        from tools.approval import list_gateway_approval_authority
        pending = list_gateway_approval_authority(session_key)
    except Exception:
        return ""
    if request_id:
        for p in pending:
            if p.get("request_id") == request_id:
                return str(p.get("requester_id") or "")
    if len(pending) == 1:
        return str(pending[0].get("requester_id") or "")
    return ""


def _request_pending(session_key: str, request_id: str | None) -> bool:
    """その承認がまだ回答待ちか(［確認を開く］で「もう終わった」と返すかの判定)。"""
    try:
        from tools.approval import list_gateway_approval_authority
        pending = list_gateway_approval_authority(session_key)
    except Exception:
        return False
    if request_id:
        return any(p.get("request_id") == request_id for p in pending)
    return bool(pending)


async def _post_response_url(url: str, payload: dict) -> dict | None:
    """response_url へ POST する。応答 JSON(あれば)を返し、失敗は警告だけで例外にしない。"""
    mod, trust_env = _http()
    if mod is None or not url:
        return None
    try:
        async with mod.ClientSession(trust_env=trust_env) as session:
            async with session.post(url, json=payload, timeout=mod.ClientTimeout(total=10)) as resp:
                if resp.status != 200:
                    log.warning("parataro: response_url POST returned %s", resp.status)
                    return None
                try:
                    return await resp.json(content_type=None)
                except Exception:
                    return {}
    except Exception as e:
        log.warning("parataro: response_url POST failed: %s", e)
        return None


# 公開の案内メッセージに乗せる［確認を開く］ボタン。value はカードの台帳キー(channel:ts)で、
# コマンド・理由・共有先は入れない(公開メッセージなので)。
_REOPEN_ACTION_ID = "parataro_reopen_approval"


def _ensure_reopen_action(self) -> None:
    """［確認を開く］の action listener を AsyncApp ごとに一度だけ登録する。

    slack_bolt は起動後の listener 追加も dispatch する(_async_listeners への append を
    リクエストごとに走査するので)。登録に失敗してもカード自体は送る(ボタンが効かないだけ)。
    """
    app = self._app
    if app is None or getattr(app, "_parataro_reopen_wired", False):
        return
    try:
        async def _reopen(ack, body, action):
            await _handle_reopen_action(self, ack, body, action)
        app.action(_REOPEN_ACTION_ID)(_reopen)
        app._parataro_reopen_wired = True
    except Exception as e:
        log.warning("parataro: failed to register %s handler: %s", _REOPEN_ACTION_ID, e)


_REOPEN_BLOCK = "parataro_reopen:"  # 再表示カードのボタン行の block_id。後ろに元カードのキー


async def _handle_reopen_action(self, ack, body, action) -> None:
    """公開の案内にある［確認を開く］。依頼者にだけ response_url でカードを出し直す。

    案内ボタンのクリックは response_url を持ち、ephemeral 返信はクリックした本人にだけ届く
    (postEphemeral と違い配送保証があるので、これが fallback の本線)。
    """
    try:
        await ack()
    except Exception:
        pass
    try:
        url = str(body.get("response_url") or "")
        channel = str((body.get("channel") or {}).get("id") or "")
        clicker = str((body.get("user") or {}).get("id") or "")
        key = str(action.get("value") or "")
        meta = (self.__dict__.get("_parataro_ephemeral_cards") or {}).get(key)

        async def _reply(text):
            await _post_response_url(url, {"response_type": "ephemeral",
                                           "replace_original": False, "text": text})

        requester = str((meta or {}).get("requester") or "")
        if requester and clicker != requester:
            await _reply(f"この確認に答えられるのは <@{requester}> さんだけです。")
            return
        if meta is None or not _request_pending(str(meta.get("session_key") or ""),
                                                meta.get("request_id") or None):
            await _reply("⌛ この確認はもう終わっています。")
            return
        # 再表示カードの ts は response_url の応答に返らない。ボタンの block_id に元カードのキーを
        # 載せておくと、Slack がクリック時にそのまま返すので、どのカードへの答えかを取り違えない。
        blocks = [dict(b, block_id=f"{_REOPEN_BLOCK}{key}") if b.get("type") == "actions" else b
                  for b in (meta.get("blocks") or [])]
        payload = {"response_type": "ephemeral", "replace_original": False,
                   "text": meta.get("text") or "確認", "blocks": blocks}
        if meta.get("thread_ts"):
            payload["thread_ts"] = meta["thread_ts"]  # bolt の RespondArguments が thread_ts を通す
        await _post_response_url(url, payload)
    except Exception as e:
        log.warning("parataro: reopen approval failed: %s", e)


async def _close_notice(self, channel_id: str, card_ts: str) -> None:
    """依頼が終わったら公開の案内からボタンを外す(チャットを荒らさない)。失敗は警告だけ。"""
    meta = (self.__dict__.get("_parataro_ephemeral_cards") or {}).get(f"{channel_id}:{card_ts}")
    if not meta:
        return
    notice_ts = meta.pop("notice_ts", None)
    if not notice_ts:
        return
    done_text = f"🔒 <@{meta.get('requester') or ''}> さんへの確認は終わりました。"
    try:
        await self._get_client(channel_id, team_id=meta.get("team_id") or None).chat_update(
            channel=channel_id, ts=notice_ts, text=done_text,
            blocks=[{"type": "section", "text": {"type": "mrkdwn", "text": done_text}}])
    except Exception as e:
        log.warning("parataro: approval notice update failed: %s", e)


async def _post_ephemeral_card(self, prompt, user: str):
    """承認カードを依頼者(user)にだけ chat.postEphemeral で出す。

    Hermes の _send_interactive_prompt + _send_exec_approval_prompt と同じ台帳処理をする:
    postEphemeral の message_ts を resolved ガードと request-id 対応表のキーにするので、
    ボタンを押したときの _handle_approval_action の二重押し防止と request_id 引きがそのまま働く。
    """
    if not self._app:
        raise RuntimeError("Not connected")

    def _build():
        actions = [
            self._button(label, self._EA_ACTION_IDS[choice], prompt.session_key, style=style)
            for label, choice, style in prompt.actions]
        blocks = [
            {"type": "section", "text": {"type": "mrkdwn", "text": prompt.text}},
            {"type": "actions", "elements": actions}]
        return _t("platform.slack.approval.fallback_text", command=prompt.command[:100]), blocks

    text, blocks = _build()
    kwargs = {"channel": prompt.chat_id, "user": user, "text": text,
              "blocks": _sanitize_blocks(blocks)}
    thread_ts = self._resolve_thread_ts(None, prompt.metadata)
    if thread_ts:
        kwargs["thread_ts"] = thread_ts
    _ensure_reopen_action(self)
    result = await self._client_for(prompt.chat_id, prompt.metadata).chat_postEphemeral(**kwargs)
    # Slack は ok=false でも応答を返すことがある。message_ts がなければ失敗扱いして postMessage に倒す。
    msg_ts = result.get("message_ts") or result.get("ts") or ""
    if not msg_ts:
        raise RuntimeError("chat.postEphemeral returned no message_ts")
    # ephemeral へのクリックには message が付かない(container だけ)。押されたときに本文を戻せるよう、
    # 再表示・案内の後始末に要る分だけまとめて覚えておく。
    # このキーにある ts は ephemeral なので、edit_message(chat.update)も飛ばす。
    cards = self.__dict__.setdefault("_parataro_ephemeral_cards", {})
    card_key = f"{prompt.chat_id}:{msg_ts}"  # ts だけだと別 workspace と衝突しうる
    cards[card_key] = {
        "blocks": kwargs["blocks"], "text": text, "thread_ts": thread_ts or "",
        "requester": user, "session_key": prompt.session_key,
        "request_id": prompt.request_id or "",
        "team_id": self._metadata_team_id(prompt.metadata)}
    while len(cards) > self._APPROVAL_RESOLVED_MAX:
        cards.pop(next(iter(cards)))
    key = self._workspace_message_marker(self._metadata_team_id(prompt.metadata), msg_ts)
    self._approval_resolved[key] = False
    self._trim_oldest_dict_entries(self._approval_resolved, self._APPROVAL_RESOLVED_MAX)
    if prompt.request_id:
        self._approval_request_ids[key] = prompt.request_id
        self._trim_oldest_dict_entries(self._approval_request_ids, self._APPROVAL_RESOLVED_MAX)
    # chat.postEphemeral は配送保証がない(実測で ok でも届かないことがある)ので、
    # スレッドに公開の案内を添える。中身は依頼者へのメンションとボタンだけ(コマンド等は載せない)。
    notice_text = (f"🔒 <@{user}> さんに確認をお送りしました。"
                   "見えないときは［確認を開く］を押してください。")
    notice = {"channel": prompt.chat_id, "text": notice_text,
              "blocks": _sanitize_blocks([
                  {"type": "section", "text": {"type": "mrkdwn", "text": notice_text}},
                  {"type": "actions", "elements": [
                      self._button("確認を開く", _REOPEN_ACTION_ID, card_key)]}])}
    if thread_ts:
        notice["thread_ts"] = thread_ts
    try:
        nres = await self._client_for(prompt.chat_id, prompt.metadata).chat_postMessage(**notice)
        nts = nres.get("ts") or ""
        if nts:
            cards[card_key]["notice_ts"] = nts
    except Exception as e:
        log.warning("parataro: approval notice post failed: %s", e)
    return _send_result()(success=True, message_id=msg_ts, raw_response=result)


# parataro の承認は全部1回限り(rule_key の nonce + post_approval_response の掃除)。
# 「セッション中」「常に」は一度押せば allowlist に書くが二度と合致しないので、見せると嘘になる。
_ONCE_OR_DENY = {"once", "deny"}
# プラグインの承認規則では Hermes がコマンド欄に合成名 "<terminal> (plugin approval rule)" を入れる。
# 中身は理由欄にあるので、カードからは消す。
_PLUGIN_RULE = re.compile(r"<[\w.-]+> \(plugin approval rule\)")


def _send_exec_approval_prompt_wrapped(orig):
    async def _send(self, prompt):
        kept = [row for row in prompt.actions if row[1] in _ONCE_OR_DENY]
        if kept:  # Deny だけのカード(切り詰められたコマンド)はこのまま通る
            prompt.actions = kept
        if _PLUGIN_RULE.fullmatch(str(prompt.command or "")):
            prompt.text = prompt.text.replace(f"```\n{prompt.command}\n```\n", "", 1)
            prompt.command = getattr(prompt, "description", "") or ""  # 通知のプレビュー(fallback_text)用
        chat_id = str(prompt.chat_id or "")
        # 1 対 1 DM(D*、あるいは解決前の U*/W*)では Hermes 既定のまま。C*/G* だけ本人限定にする
        # (グループ DM の ID は G で始まりチャンネルと区別が付かないが、どちらでも本人限定でよい)。
        if chat_id.startswith(("C", "G")):
            user = _requester(prompt.session_key, prompt.request_id)
            if user:
                try:
                    return await _post_ephemeral_card(self, prompt, user)
                except Exception as e:
                    log.warning("parataro: ephemeral approval card failed, posting in thread instead: %s", e)
            else:
                log.warning("parataro: approval requester unknown (request_id=%s); posting card in thread",
                            prompt.request_id)
        return await orig(self, prompt)
    return _send


def _begin_interaction_wrapped(orig):
    async def _begin(self, ack, body, action, kind, **kw):
        container = body.get("container") or {}
        if kind == "approval" and container.get("is_ephemeral") and not (body.get("message") or {}).get("ts"):
            # Slack は ephemeral へのクリックに message を付けない。無いと Hermes は ts を空で読み、
            # 二重押し防止に引っかかって黙って捨てる。container の ts と送ったときの本文で補う。
            ts = str(container.get("message_ts") or "")
            channel = (body.get("channel") or {}).get("id", "")
            cards = self.__dict__.get("_parataro_ephemeral_cards") or {}
            entry = cards.get(f"{channel}:{ts}") if ts else None
            block_id = str(action.get("block_id") or "")
            if entry is None and block_id.startswith(_REOPEN_BLOCK):
                # 再表示カードは台帳が知らない別の ts を持つので、block_id にある元カードに写す
                # (写さないと _handle_approval_action が resolved.pop(key, True)→True で黙って捨てる)。
                ck = block_id[len(_REOPEN_BLOCK):]
                cand = cards.get(ck)
                if (cand is not None and ck.startswith(f"{channel}:")
                        and cand.get("requester") == (body.get("user") or {}).get("id", "")):
                    ts, entry = ck.split(":", 1)[-1], cand
            body["message"] = {"ts": ts,
                               "thread_ts": container.get("thread_ts") or (entry or {}).get("thread_ts"),
                               "blocks": (entry or {}).get("blocks") or []}
            log.info("parataro: ephemeral approval click received (ts=%s, known_card=%s)",
                     ts, entry is not None)
        started = await orig(self, ack, body, action, kind, **kw)
        # 本人限定カードへのクリックは ephemeral コンテナと response_url を持つ。
        # chat.update は ephemeral を書き換えられないので、finalize が使えるよう URL を覚えておく。
        if started is not None and kind == "approval":
            url = body.get("response_url") or ""
            eph = bool((body.get("container") or {}).get("is_ephemeral"))
            if url and eph:
                urls = self.__dict__.setdefault("_parataro_card_response_urls", {})
                urls[f"{started[5]}:{started[4]}"] = url  # started[5] は channel_id、[4] は msg_ts
                while len(urls) > self._APPROVAL_RESOLVED_MAX:
                    urls.pop(next(iter(urls)))
        return started
    return _begin


def _finalize_interactive_message_wrapped(orig):
    async def _finalize(self, channel_id, msg_ts, original_text, decision_text, placeholder, label,
                        team_id=None, sanitize=True):
        await _close_notice(self, channel_id, msg_ts)  # ボタン解決時は案内からボタンを外す
        urls = self.__dict__.get("_parataro_card_response_urls")
        url = urls.pop(f"{channel_id}:{msg_ts}", None) if urls else None
        if not url:
            return await orig(self, channel_id, msg_ts, original_text, decision_text,
                              placeholder, label, team_id=team_id, sanitize=sanitize)
        updated_blocks = [
            {"type": "section", "text": {"type": "mrkdwn", "text": original_text or placeholder}},
            {"type": "context", "elements": [{"type": "mrkdwn", "text": decision_text}]}]
        mod, trust_env = _http()
        if mod is None:
            return await orig(self, channel_id, msg_ts, original_text, decision_text,
                              placeholder, label, team_id=team_id, sanitize=sanitize)
        payload = {"replace_original": True, "text": decision_text,
                   "blocks": _sanitize_blocks(updated_blocks) if sanitize else updated_blocks}
        try:
            async with mod.ClientSession(trust_env=trust_env) as session:
                async with session.post(url, json=payload, timeout=mod.ClientTimeout(total=10)) as resp:
                    if resp.status != 200:
                        log.warning("parataro: ephemeral card update via response_url returned %s", resp.status)
        except Exception as e:
            log.warning("parataro: ephemeral card update via response_url failed: %s", e)
    return _finalize


def _edit_message_wrapped(orig):
    async def _edit(self, chat_id, message_id, content, **kw):
        # 期限切れの通知は chat.update でカードを書き換えに来るが、ephemeral は書き換えられない
        # (message_not_found)。失敗を返すと Hermes はスレッドへの通常の通知に切り替える。
        if f"{chat_id}:{message_id}" in (self.__dict__.get("_parataro_ephemeral_cards") or {}):
            await _close_notice(self, chat_id, message_id)  # タイムアウトでも案内からボタンを外す
            return _send_result()(success=False, message_id=message_id, error="ephemeral approval card")
        return await orig(self, chat_id, message_id, content, **kw)
    return _edit


def install(warn: bool = True) -> bool:
    """読み込み済みの全 SlackAdapter クラスをラップする。何度呼んでもよい(済んだメソッドは飛ばす)。

    register() と、Slack プラグインが後から読まれた場合に備えて pre_gateway_dispatch からも呼ぶ。
    名指しのメソッドが無ければ警告を残してそのラップだけ諦め、次の呼び出しで探し直す(既定動作が残る)。
    """
    mods = _adapter_modules()
    if not mods:
        if warn:
            log.warning("parataro: slack adapter not loaded yet; approval cards keep Hermes default until it is")
        return False
    with _install_lock:
        for A in mods:
            cls, wraps = A.SlackAdapter, 0
            for name, factory in (
                ("_send_exec_approval_prompt", _send_exec_approval_prompt_wrapped),
                ("_begin_interaction", _begin_interaction_wrapped),
                ("_finalize_interactive_message", _finalize_interactive_message_wrapped),
                ("edit_message", _edit_message_wrapped),
            ):
                orig = getattr(cls, name, None)
                if orig is None:
                    if warn:
                        log.warning("parataro: SlackAdapter.%s not found; approval cards keep Hermes default", name)
                    continue
                if getattr(orig, "_parataro_wrap", False):
                    continue
                fn = factory(orig)
                fn._parataro_wrap = True
                setattr(cls, name, fn)
                wraps += 1
            if wraps:
                log.info("parataro: ephemeral approval cards installed on %s (%d wraps)", A.__name__, wraps)
    return True
