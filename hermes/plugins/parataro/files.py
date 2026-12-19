"""Slack 添付の即時削除と、必要になったときの再取得(標準ライブラリのみ)。

Hermes は添付を $HERMES_HOME/cache/{documents,images,audio,videos}/ に保存し、cache 全体を
全会話の Docker サンドボックスへ read-only で bind-mount する
(tools/environments/docker.py _readonly_skill_mount_args → tools/credential_files.py _CACHE_DIRS)。
残っていると他人の添付が見えるので、ターン終了時に消し、あとで「さっきのファイル」と言われたら
files.info → url_private_download で自分で取り直す(相手に再送させない)。
"""

from __future__ import annotations

import logging
import mimetypes
import os
import re
import time
import uuid
from pathlib import Path

from . import slack

log = logging.getLogger("parataro")

MAX_BYTES = 20 * 1024 * 1024  # Slack の bot ファイル上限と同じ

# (掃除対象名, Hermes の新レイアウト, 旧レイアウト名)。tools.credential_files._CACHE_DIRS と同じ
# 組み合わせ。旧レイアウト(document_cache/ など)に中身があると Hermes はそっちを使い続けるので、
# 添付もそちらに置かれる。どちらの場所も掃除の対象に入れる。
_SWEEP_DIRS = (("documents", "cache/documents", "document_cache"),
             ("images", "cache/images", "image_cache"),
             ("audio", "cache/audio", "audio_cache"),
             ("videos", "cache/videos", "video_cache"),
             ("spillover", "cache/spillover", None))
_CACHE_WRITE_DIRS = {"documents": ("cache/documents", "document_cache"),
                     "images": ("cache/images", "image_cache")}


def _home() -> Path:
    try:
        from hermes_constants import get_hermes_home
        return Path(get_hermes_home())
    except Exception:
        return Path(os.environ.get("HERMES_HOME") or "~/.hermes").expanduser()


def _dir(new_subpath: str, old_name: str | None = None) -> Path:
    """Hermes のディレクトリ解決(get_hermes_dir)に合わせる。取れなければ新レイアウト名。"""
    if old_name:
        try:
            from hermes_constants import get_hermes_dir
            return Path(get_hermes_dir(new_subpath, old_name))
        except Exception:
            pass
    return _home() / new_subpath


def _inside(path: Path, roots) -> bool:
    try:
        real = path.resolve()
    except OSError:
        return False
    return any(real.is_relative_to(r) for r in roots)


# ---------------------------------------------------------------------- 削除
def attachment_paths(event) -> list[str]:
    """pre_gateway_dispatch が受け取る event(gateway/platforms/event.py MessageEvent) の
    添付のホスト側キャッシュ パス。Slack アダプタは media_urls に cache_*_from_bytes の
    戻り値を積む(plugins/platforms/slack/adapter.py _collect_inbound_media)。
    URL 形式のものは対象外。呼び出し側がセッションごとに記録してターン終了時に消す。"""
    urls = getattr(event, "media_urls", None)
    if urls is None and isinstance(event, dict):
        urls = event.get("media_urls")
    return [u for u in (urls or []) if isinstance(u, str) and u and "://" not in u]


def cleanup(paths) -> int:
    """このターンで拾った添付を消す。添付が置かれ得る Hermes のキャッシュ ディレクトリの
    中だけ(旧レイアウトの document_cache/ なども含む)。存在しないファイルは無視。
    戻り値は消した数。"""
    roots = [r.resolve() for r in
             {_dir(new, old) for _name, new, old in _SWEEP_DIRS if new.startswith("cache/")}
             | {_dir("attachments/images", "attachments/images"), _home() / "cache"}]
    n = 0
    for p in paths or []:
        try:
            target = Path(p)
            if not _inside(target, roots):
                log.warning("parataro files: refused to delete outside cache: %s", p)
                continue
            target.unlink()
            n += 1
        except FileNotFoundError:
            pass
        except OSError as e:
            log.warning("parataro files: delete failed %s: %s", p, e)
    return n


def sweep(max_age_seconds: int = 3600) -> dict:
    """cache/{documents,images,audio,videos,spillover} の古いファイルを消す。

    spillover の保持を短くする専用設定キーは Hermes に無い: 保持期間は
    sessions.retention_days(tools/tool_result_storage.py _spillover_retention_hours、
    この環境では30日)に従うだけなので、速く消すにはこの sweep が要る。ただし transcript が
    参照する spill ファイルを消すと <persisted-output> が読めなくなる点に注意。
    """
    cutoff = time.time() - max_age_seconds
    deleted: dict[str, int] = {}
    for name, new, old in _SWEEP_DIRS:
        d = _dir(new, old)
        n = deleted.get(name, 0)
        if d.is_dir():
            for f in d.iterdir():
                try:
                    if f.is_file() and not f.is_symlink() and f.stat().st_mtime < cutoff:
                        f.unlink()
                        n += 1
                except OSError:
                    pass
        deleted[name] = n
    return {"deleted": deleted,
            "spillover_retention": {"config_key": "sessions.retention_days", "dedicated_key": None}}


# ---------------------------------------------------------------------- 再取得
def fetch(file_id: str, allowed_channels) -> dict:
    """files.info で共有先を確かめ、url_private_download を Bot トークンで取って
    Hermes と同じ命名で cache に保存する。共有先が allowed_channels(今いる Space か DM)
    に無ければ拒否する。戻ったパスは呼び出し側がターンの cleanup 対象に足す。"""
    try:
        info = slack.file_info(file_id)
    except slack.SlackError as e:
        return {"ok": False, "error": e.error}
    shared = set(info.get("channels") or ()) | set(info.get("groups") or ()) | set(info.get("ims") or ())
    for bucket in (info.get("shares") or {}).values():
        shared.update(bucket)
    if not shared & set(allowed_channels or ()):
        return {"ok": False, "error": "not_shared_in_allowed_channels"}
    declared = info.get("size") or 0
    if declared and int(declared) > MAX_BYTES:
        return {"ok": False, "error": "too_large", "size": int(declared)}
    url = info.get("url_private_download") or info.get("url_private")
    if not url:
        return {"ok": False, "error": "no_download_url"}
    try:
        data = slack.download(url, MAX_BYTES)
    except slack.SlackError as e:
        return {"ok": False, "error": e.error}
    name = info.get("name") or "file"
    mime = info.get("mimetype") or ""
    path = _save(name, mime, data)
    return {"ok": True, "path": str(path), "sandbox_path": _agent_path(path),
            "name": name, "mimetype": mime, "size": len(data)}


def _save(name: str, mime: str, data: bytes) -> Path:
    """Hermes の命名に合わせる: 画像は cache/images/img_<uuid12><ext>、それ以外は
    cache/documents/doc_<uuid12>_<名前>(gateway/platforms/base.py _write_cache_file /
    cache_document_from_bytes)。"""
    if mime.startswith("image/"):
        d = _dir(*_CACHE_WRITE_DIRS["images"])
        ext = _safe_ext(Path(name).suffix) or mimetypes.guess_extension(mime) or ".jpg"
        fname = f"img_{uuid.uuid4().hex[:12]}{ext}"
    else:
        d = _dir(*_CACHE_WRITE_DIRS["documents"])
        fname = f"doc_{uuid.uuid4().hex[:12]}_{_safe_name(name)}"
    d.mkdir(parents=True, exist_ok=True)
    path = d / fname
    if not path.resolve().is_relative_to(d.resolve()):
        raise ValueError(f"path traversal rejected: {name!r}")
    path.write_bytes(data)
    return path


def _safe_name(name: str) -> str:
    """Hermes の cache_document_from_bytes と同じ消毒: basename + 制御文字除去。"""
    s = re.sub(r"[\x00-\x1f]", "", Path(name).name).strip()
    return "document" if not s or s in {".", ".."} else s


def _safe_ext(ext: str) -> str:
    return ext.lower() if re.fullmatch(r"\.[a-z0-9]{1,8}", ext or "", re.I) else ""


def _agent_path(host_path: Path) -> str:
    """サンドボックスから見えるパス。tools.credential_files.to_agent_visible_cache_path に任せる
    (backend を見て docker/modal は /root/.hermes へ、ssh 系は ~/.hermes へ、local はそのまま)。
    import できなければ docker 前提で /root/.hermes/<home 相対> を組み立てる。"""
    s = str(host_path)
    try:
        from tools.credential_files import to_agent_visible_cache_path
        return to_agent_visible_cache_path(s)
    except Exception:
        pass
    try:
        rel = Path(host_path).resolve().relative_to(_home().resolve())
        return "/root/.hermes/" + rel.as_posix()
    except ValueError:
        return s
