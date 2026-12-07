"""Validate and persist opt-in wake audio uploads from satellites."""

from __future__ import annotations

import asyncio
from collections.abc import Callable
from dataclasses import dataclass, field
from datetime import UTC, datetime
from hashlib import sha256
from hmac import compare_digest
import json
import logging
from math import isfinite
import re
from struct import unpack_from
from urllib.parse import unquote
from uuid import uuid4

from aiohttp import web

from .const import CHANNELS, MAX_AUDIO_BYTES, SAMPLE_RATE, SAMPLE_WIDTH, artifact_prefix
from .storage import StorageBackend, StorageError

_LOGGER = logging.getLogger(__name__)
DEVICE_ID_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,63}")
_PCM_SUBFORMAT = bytes.fromhex("0100000000001000800000aa00389b71")
_NUMERIC_HEADERS = {
    "cutoff_u8": ("X-Cutoff-U8", int),
    "pre_roll_ms": ("X-Pre-Roll-Ms", int),
    "tail_ms": ("X-Tail-Ms", int),
    "reported_duration_ms": ("X-Duration-Ms", int),
    "trigger_seq": ("X-Trigger-Seq", int),
    "uptime_ms": ("X-Uptime-Ms", int),
    "mic_gain_db": ("X-Mic-Gain-Db", float),
}


@dataclass(frozen=True)
class ValidatedWav:
    """Verified 16 kHz mono PCM16 recording metadata."""

    num_frames: int
    duration_ms: int
    sha256: str


def validate_wav(body: bytes) -> ValidatedWav:
    """Validate RIFF boundaries, PCM format, and the complete nonempty data chunk."""
    if len(body) < 44 or body[:4] != b"RIFF" or body[8:12] != b"WAVE":
        raise ValueError("Expected a RIFF/WAVE file")
    if unpack_from("<I", body, 4)[0] + 8 != len(body):
        raise ValueError("RIFF length does not match the upload")

    offset = 12
    format_seen = False
    frames = 0
    while offset + 8 <= len(body):
        kind, size = unpack_from("<4sI", body, offset)
        start = offset + 8
        offset = start + size + (size & 1)
        if offset > len(body):
            raise ValueError("Incomplete WAV chunk")
        if kind == b"fmt ":
            if format_seen or size < 16:
                raise ValueError("Malformed WAV format chunk")
            codec, channels, rate, byte_rate, frame_size, bits = unpack_from("<HHIIHH", body, start)
            is_pcm = codec == 1 or (
                codec == 0xFFFE and size >= 40 and unpack_from("<HH", body, start + 16) == (22, 16)
                and body[start + 24:start + 40] == _PCM_SUBFORMAT
            )
            if not is_pcm or (channels, rate, byte_rate, frame_size, bits) != (
                CHANNELS, SAMPLE_RATE, SAMPLE_RATE * CHANNELS * SAMPLE_WIDTH, CHANNELS * SAMPLE_WIDTH, 16,
            ):
                raise ValueError("Expected 16 kHz mono PCM16 WAV")
            format_seen = True
        elif kind == b"data":
            if not format_seen or frames or not size or size % (CHANNELS * SAMPLE_WIDTH):
                raise ValueError("Invalid PCM data chunk")
            frames = size // (CHANNELS * SAMPLE_WIDTH)
    if offset != len(body) or not frames:
        raise ValueError("WAV is missing complete PCM data")
    return ValidatedWav(frames, round(frames * 1000 / SAMPLE_RATE), sha256(body).hexdigest())


def _upload_metadata(request: web.Request) -> dict:
    headers = request.headers
    result = {}
    for field_name, (header, convert) in _NUMERIC_HEADERS.items():
        raw = headers.get(header, "")
        if not raw or len(raw) > 32:
            continue
        try:
            value = convert(raw)
        except ValueError:
            continue
        if convert is int or isfinite(value):
            result[field_name] = value
    for field_name, header, limit in (
        ("wake_word", "X-Wake-Word", 128),
        ("firmware_version", "X-Firmware-Version", 128),
        ("boot_session", "X-Boot-Session", 32),
    ):
        if raw := headers.get(header):
            result[field_name] = (unquote(raw) if field_name == "wake_word" else raw)[:limit]
    return result


@dataclass
class CollectorStats:
    """In-memory diagnostics, with no audio, transcript, or credentials."""

    wake_uploads: int = 0
    near_miss_uploads: int = 0
    interactions: int = 0
    command_recordings: int = 0
    last_storage_error: datetime | None = None
    notify: Callable[[], None] = field(default=lambda: None, repr=False)

    def storage_failed(self, error: StorageError) -> None:
        _LOGGER.warning("Collector storage error: %s", error)
        self.last_storage_error = datetime.now(UTC)
        self.notify()


@dataclass
class WakeAudioCollector:
    """Receive an authenticated WAV and publish its sidecar after the sound file."""

    backend: StorageBackend
    ingest_token: str = field(repr=False)
    max_bytes: int = MAX_AUDIO_BYTES
    stats: CollectorStats = field(default_factory=CollectorStats)

    def _authorized(self, request: web.Request) -> bool:
        headers = request.headers.getall("Authorization", ())
        if not self.ingest_token or len(headers) != 1:
            return False
        scheme, _, token = headers[0].partition(" ")
        return scheme.lower() == "bearer" and compare_digest(
            token.strip().encode("utf-8", "surrogateescape"), self.ingest_token.encode("utf-8")
        )

    async def handle_upload(self, request: web.Request) -> web.Response:
        """Receive a raw upload with credentials separate from HA authentication."""
        if not self._authorized(request):
            return web.json_response({"error": "unauthorized"}, status=401, headers={"WWW-Authenticate": "Bearer"})

        device_ids = request.headers.getall("X-Device-Id", ())
        if len(device_ids) != 1 or not DEVICE_ID_RE.fullmatch(device_ids[0]):
            return web.json_response({"error": "invalid_device_id"}, status=400)
        node_id = device_ids[0]
        triggers = request.headers.getall("X-Trigger-Kind", ("wake",))
        trigger = triggers[0].strip().lower()
        if len(triggers) != 1 or trigger not in {"wake", "near_miss"}:
            return web.json_response({"error": "invalid_trigger_kind"}, status=400)
        if request.headers.get("Content-Encoding", "identity").lower() != "identity":
            return web.json_response({"error": "unsupported_content_encoding"}, status=415)
        if request.content_length is not None and request.content_length > self.max_bytes:
            return self._too_large()

        chunks = []
        size = 0
        try:
            async with asyncio.timeout(15):
                async for chunk in request.content.iter_chunked(16 * 1024):
                    size += len(chunk)
                    if size > self.max_bytes:
                        return self._too_large()
                    chunks.append(chunk)
        except TimeoutError:
            return web.json_response({"error": "upload_timeout"}, status=408)
        audio = b"".join(chunks)
        del chunks
        try:
            wav = validate_wav(audio)
        except ValueError as err:
            return web.json_response({"error": "invalid_wav", "detail": str(err)}, status=400)

        now = datetime.now(UTC)
        clip_id = uuid4().hex
        near_miss = trigger == "near_miss"
        prefix = artifact_prefix(node_id, now, clip_id, near_miss=near_miss)
        wav_path = f"{prefix}_prewake.wav"
        json_path = f"{prefix}_prewake.json"
        metadata = {
            **_upload_metadata(request),
            "schema_version": 1,
            "node_id": node_id,
            "trigger_kind": trigger,
            "clip_id": clip_id,
            "received_utc": now.isoformat(),
            "sample_rate": SAMPLE_RATE,
            "channels": CHANNELS,
            "bits_per_sample": SAMPLE_WIDTH * 8,
            "num_frames": wav.num_frames,
            "duration_ms": wav.duration_ms,
            "wav_bytes": len(audio),
            "wav_sha256": wav.sha256,
            "wav_file": wav_path.rsplit("/", 1)[-1],
        }
        try:
            await self.backend.async_write_file(wav_path, audio, "audio/wav")
            await self.backend.async_write_file(
                json_path, (json.dumps(metadata) + "\n").encode(), "application/json"
            )
        except StorageError as err:
            self.stats.storage_failed(err)
            return web.json_response({"error": "storage_failed"}, status=502)

        if near_miss:
            self.stats.near_miss_uploads += 1
        else:
            self.stats.wake_uploads += 1
        self.stats.notify()
        return web.json_response({
            "status": "ok", "trigger_kind": trigger, "clip_id": clip_id, "wav_path": wav_path,
            "json_path": json_path, "duration_ms": wav.duration_ms, "bytes": len(audio), "wav_sha256": wav.sha256,
        }, status=201)

    def _too_large(self) -> web.Response:
        return web.json_response({"error": "payload_too_large", "max_bytes": self.max_bytes}, status=413)
