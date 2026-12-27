"""Local web-based waveform audio labeler for wake-word dataset curation."""

from __future__ import annotations

import argparse
import io
import json
import os
import urllib.parse
import wave
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

DEFAULT_SPEAKERS: list[dict[str, str]] = [
    {"id": "adult_1", "label": "Adult 1", "key": "q"},
    {"id": "adult_2", "label": "Adult 2", "key": "w"},
    {"id": "child_1", "label": "Child", "key": "e"},
    {"id": "senior_1", "label": "Senior 1", "key": "a"},
    {"id": "senior_2", "label": "Senior 2", "key": "s"},
    {"id": "regular", "label": "Regular", "key": "d"},
    {"id": "guest_tv", "label": "Guest / TV", "key": "f"},
]

DEFAULT_TAGS: list[dict[str, str]] = [
    {"id": "connected_cmd", "label": "Connected cmd", "key": "c"},
    {"id": "multi_wake", "label": "Multi-wake", "key": "m"},
    {"id": "embedded", "label": "Embedded in speech", "key": "b"},
    {"id": "bg_speech", "label": "Background speech", "key": "g"},
    {"id": "truncated", "label": "Truncated edge", "key": "t"},
    {"id": "single_half", "label": "Half phrase only", "key": "h"},
    {"id": "far_quiet", "label": "Far / quiet", "key": "v"},
]


def _wav_duration(path: Path) -> float:
    try:
        with wave.open(str(path), "rb") as wf:
            rate = wf.getframerate()
            return round(wf.getnframes() / float(rate), 2) if rate else 0.0
    except (OSError, wave.Error):
        return 0.0


def _resolve_contained(root: Path, rel_or_path: str) -> Path | None:
    root_resolved = root.resolve()
    cand = (root_resolved / rel_or_path).resolve()
    try:
        cand.relative_to(root_resolved)
    except ValueError:
        return None
    return cand


def _slice_wav_bytes(src: Path, start_s: float, end_s: float) -> tuple[bytes, float, float]:
    with wave.open(str(src), "rb") as wf:
        sr = wf.getframerate()
        sw = wf.getsampwidth()
        ch = wf.getnchannels()
        nframes = wf.getnframes()
        total_s = nframes / float(sr) if sr else 0.0
        s0 = max(0.0, min(start_s, total_s))
        e0 = max(s0, min(end_s, total_s))
        f0 = round(s0 * sr)
        f1 = round(e0 * sr)
        wf.setpos(f0)
        pcm = wf.readframes(max(0, f1 - f0))
    buf = io.BytesIO()
    with wave.open(buf, "wb") as out:
        out.setnchannels(ch)
        out.setsampwidth(sw)
        out.setframerate(sr)
        out.writeframes(pcm)
    return buf.getvalue(), round(s0, 3), round(e0, 3)


def parse_speakers_arg(raw: str | None) -> list[dict[str, str]]:
    if not raw:
        return list(DEFAULT_SPEAKERS)
    keys = ["q", "w", "e", "a", "s", "d", "f", "z", "x"]
    result: list[dict[str, str]] = []
    for i, part in enumerate(raw.split(",")):
        part = part.strip()
        if not part:
            continue
        if ":" in part:
            sid, label = part.split(":", 1)
        else:
            sid, label = part, part
        result.append({
            "id": sid.strip(),
            "label": label.strip(),
            "key": keys[i] if i < len(keys) else "",
        })
    return result or list(DEFAULT_SPEAKERS)


def load_pack(
    pack_dir: Path,
    manifest_path: Path | None = None,
    speakers: list[dict[str, str]] | None = None,
) -> dict[str, Any]:
    """Load either a manifest-backed review pack or auto-discover WAVs under pack_dir."""
    root = pack_dir.resolve()
    mpath = manifest_path or (root / "meta.json")
    groups: dict[str, list[dict[str, Any]]] = {}
    group_labels: dict[str, str] = {}
    resolved_speakers = list(speakers) if speakers else list(DEFAULT_SPEAKERS)

    if mpath.exists():
        raw = json.loads(mpath.read_text(encoding="utf-8"))
        if isinstance(raw, dict) and "groups" in raw:
            groups = raw["groups"]
            group_labels = raw.get("group_labels", {})
            if not speakers and isinstance(raw.get("speakers"), list) and raw["speakers"]:
                resolved_speakers = raw["speakers"]
        elif isinstance(raw, dict):
            for key, items in raw.items():
                if isinstance(items, list):
                    groups[str(key)] = items
        elif isinstance(raw, list):
            groups["all"] = raw
    else:
        for idx, wav in enumerate(sorted(root.rglob("*.wav")), start=1):
            rel = wav.relative_to(root).as_posix()
            group = wav.parent.relative_to(root).as_posix() if wav.parent != root else "clips"
            groups.setdefault(group, []).append({
                "id": f"W{idx:04d}",
                "file": rel,
                "dur": _wav_duration(wav),
                "asr": "",
            })

    items_by_id: dict[str, dict[str, Any]] = {}
    for gname, arr in groups.items():
        group_labels.setdefault(gname, gname)
        for item in arr:
            cid = str(item["id"])
            item_copy = dict(item)
            item_copy["folder"] = gname
            if "dur" not in item_copy and "file" in item_copy:
                fp = _resolve_contained(root, item_copy["file"])
                if fp and fp.exists():
                    item_copy["dur"] = _wav_duration(fp)
            items_by_id[cid] = item_copy

    return {
        "root": root,
        "groups": groups,
        "group_labels": group_labels,
        "items_by_id": items_by_id,
        "speakers": resolved_speakers,
        "tags": list(DEFAULT_TAGS),
    }


def make_labeler_server(
    pack_dir: Path,
    *,
    host: str = "127.0.0.1",
    port: int = 8765,
    manifest_path: Path | None = None,
    labels_path: Path | None = None,
    audio_root: Path | None = None,
    speakers: list[dict[str, str]] | None = None,
) -> ThreadingHTTPServer:
    pack = load_pack(pack_dir, manifest_path=manifest_path, speakers=speakers)
    root = pack["root"]
    source_root = (audio_root or root).resolve()
    lpath = (labels_path or (root / "labels.json")).resolve()
    ui_html = (Path(__file__).resolve().parent / "labeler_ui.html").read_bytes()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:
            del format, args

        def _send_bytes(self, body: bytes, content_type: str, status: int = HTTPStatus.OK, extra: dict[str, str] | None = None) -> None:
            self.send_response(status)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            if extra:
                for k, v in extra.items():
                    self.send_header(k, v)
            self.end_headers()
            self.wfile.write(body)

        def _send_json(self, obj: Any, status: int = HTTPStatus.OK) -> None:
            raw = json.dumps(obj, ensure_ascii=False, indent=2).encode("utf-8")
            self._send_bytes(raw, "application/json; charset=utf-8", status)

        def do_GET(self) -> None:
            parsed = urllib.parse.urlparse(self.path)
            path = parsed.path
            qs = urllib.parse.parse_qs(parsed.query)

            if path in ("/", "/index.html"):
                return self._send_bytes(ui_html, "text/html; charset=utf-8")

            if path == "/api/state":
                saved: dict[str, Any] = {}
                if lpath.exists():
                    try:
                        saved = json.loads(lpath.read_text(encoding="utf-8"))
                    except (OSError, ValueError):
                        saved = {}
                items = []
                for arr in pack["groups"].values():
                    for it in arr:
                        entry = dict(pack["items_by_id"][str(it["id"])])
                        entry["has_parent"] = bool(entry.get("source_file") and entry.get("start_s") is not None and entry.get("end_s") is not None)
                        items.append(entry)
                return self._send_json({
                    "groups": list(pack["groups"].keys()),
                    "group_labels": pack["group_labels"],
                    "items": items,
                    "speakers": pack["speakers"],
                    "tags": pack["tags"],
                    "labels": saved,
                    "labels_file": lpath.name,
                })

            if path.startswith("/api/audio/"):
                cid = urllib.parse.unquote(path.removeprefix("/api/audio/"))
                item = pack["items_by_id"].get(cid)
                if not item:
                    return self.send_error(HTTPStatus.NOT_FOUND)
                pad_l = max(0.0, min(10.0, float(qs.get("pad_left", ["0"])[0])))
                pad_r = max(0.0, min(10.0, float(qs.get("pad_right", ["0"])[0])))
                if (pad_l > 0.0 or pad_r > 0.0) and item.get("source_file") and item.get("start_s") is not None and item.get("end_s") is not None:
                    src = _resolve_contained(source_root, str(item["source_file"]))
                    if not src or not src.exists():
                        return self.send_error(HTTPStatus.NOT_FOUND)
                    data, s0, e0 = _slice_wav_bytes(src, float(item["start_s"]) - pad_l, float(item["end_s"]) + pad_r)
                    return self._send_bytes(
                        data,
                        "audio/wav",
                        extra={"X-Slice-Start": str(s0), "X-Slice-End": str(e0)},
                    )
                fp = _resolve_contained(root, str(item["file"]))
                if not fp or not fp.exists():
                    return self.send_error(HTTPStatus.NOT_FOUND)
                return self._send_bytes(fp.read_bytes(), "audio/wav")

            self.send_error(HTTPStatus.NOT_FOUND)

        def do_POST(self) -> None:
            if self.path != "/api/save":
                return self.send_error(HTTPStatus.NOT_FOUND)
            length = int(self.headers.get("Content-Length", "0"))
            if length > 20 * 1024 * 1024:
                return self.send_error(HTTPStatus.REQUEST_ENTITY_TOO_LARGE)
            try:
                data = json.loads(self.rfile.read(length).decode("utf-8"))
                if not isinstance(data, dict):
                    raise TypeError("labels payload must be a JSON object")
            except (UnicodeDecodeError, ValueError, TypeError) as exc:
                return self._send_json({"error": str(exc)}, status=HTTPStatus.BAD_REQUEST)
            lpath.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            tmp = lpath.with_name(lpath.name + ".tmp")
            tmp.write_text(json.dumps(data, ensure_ascii=False, indent=2), encoding="utf-8")
            os.chmod(tmp, 0o600)
            os.replace(tmp, lpath)
            return self._send_json({"ok": True, "count": len(data)})

    return ThreadingHTTPServer((host, port), Handler)


def run_labeler(args: argparse.Namespace) -> int:
    os.umask(0o077)
    speakers = parse_speakers_arg(args.speakers) if args.speakers else None
    srv = make_labeler_server(
        args.pack_dir,
        host=args.host,
        port=args.port,
        manifest_path=args.manifest,
        labels_path=args.labels,
        audio_root=args.audio_root,
        speakers=speakers,
    )
    actual_port = srv.server_address[1]
    print(f"wakeword-toolkit labeler listening on http://{args.host}:{actual_port}", flush=True)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        srv.server_close()
    return 0


def add_labeler_command(commands: Any) -> None:
    sub = commands.add_parser(
        "label",
        help="launch local waveform audio labeler with span selection, condition tags, and auto-save",
    )
    sub.add_argument("pack_dir", type=Path, help="directory containing meta.json or WAV files")
    sub.add_argument("--manifest", type=Path, help="optional path to manifest JSON (default: <pack_dir>/meta.json)")
    sub.add_argument("--labels", type=Path, help="output labels JSON path (default: <pack_dir>/labels.json)")
    sub.add_argument("--audio-root", type=Path, help="root directory for parent source_file context expansion")
    sub.add_argument("--speakers", help="comma-separated speaker roster, e.g. 'adult_1:Adult 1,child_1:Child'")
    sub.add_argument("--host", default="127.0.0.1", help="bind address (default: 127.0.0.1)")
    sub.add_argument("--port", type=int, default=8765, help="listen port (default: 8765)")
    sub.set_defaults(action=run_labeler)
