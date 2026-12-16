"""Read final direct_ws turns from the hub's opt-in framed stream."""

from __future__ import annotations

import asyncio
from datetime import datetime
import json
import logging
import re
from typing import TYPE_CHECKING

from ..hub_client import HubClientError
from .artifacts import async_write_interaction, command_wav
from .collector import DEVICE_ID_RE
from .const import CHANNELS, MAX_AUDIO_BYTES, SAMPLE_WIDTH, WAV_HEADER_BYTES, artifact_prefix

if TYPE_CHECKING:
    from ..hub_client import HubClient
    from .collector import CollectorStats
    from .storage import StorageBackend

_LOGGER = logging.getLogger(__name__)
_MAX_METADATA_BYTES = 256 * 1024
_MIN_RECONNECT_SECONDS = 1
_MAX_RECONNECT_SECONDS = 30
_UTC_TIMESTAMP = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?Z")
_TEXT_FIELDS = ("room_id", "stt_text", "speaker_kind", "reply", "playback_status")


class _InvalidFrame(ValueError):
    """The size or metadata of a framed turn is invalid."""


def _reject_constant(_value: str) -> None:
    raise _InvalidFrame


def _safe_id(value: object, *, allow_empty: bool = False) -> bool:
    return isinstance(value, str) and ((allow_empty and not value) or DEVICE_ID_RE.fullmatch(value) is not None)


def _timestamp(value: object) -> datetime:
    if not isinstance(value, str) or not _UTC_TIMESTAMP.fullmatch(value):
        raise _InvalidFrame
    return datetime.fromisoformat(value)


def _tool_summary(value: object) -> bool:
    return (
        isinstance(value, dict)
        and all(isinstance(value.get(key), str) for key in ("kind", "tool_name", "call_id"))
        and isinstance(value.get("allowed"), bool)
        and isinstance(value.get("error", ""), str)
    )


def _decode_metadata(raw: bytes) -> tuple[dict, int, str]:
    try:
        record = json.loads(raw.decode("utf-8"), parse_constant=_reject_constant)
        if not isinstance(record, dict):
            raise _InvalidFrame
        pcm_size = record.pop("pcm_bytes", None)
        if (
            type(pcm_size) is not int
            or not 0 <= pcm_size <= MAX_AUDIO_BYTES - WAV_HEADER_BYTES
            or pcm_size % (CHANNELS * SAMPLE_WIDTH)
            or type(record.get("schema_version")) is not int
            or record["schema_version"] != 1
            or record.get("transport") != "direct_ws"
            or not _safe_id(record.get("node_id"))
            or not _safe_id(record.get("run_id"))
            or record.get("hub_turn_id") != record["run_id"]
            or not _safe_id(record.get("hub_conversation_id"), allow_empty=True)
            or not isinstance(record.get("is_follow_up"), bool)
            or not all(isinstance(record.get(key), str) for key in _TEXT_FIELDS)
            or not all(isinstance(record.get(key, ""), str) for key in ("error", "command_capture_skipped"))
            or record.get("status") not in ("succeeded", "failed", "cancelled")
        ):
            raise _InvalidFrame
        if not isinstance(tools := record.get("tools"), list) or not all(map(_tool_summary, tools)):
            raise _InvalidFrame
        if not isinstance(timings := record.get("timings_ms"), dict) or not all(
            type(ms) is int and ms >= 0 for ms in timings.values()
        ):
            raise _InvalidFrame
        started = _timestamp(record.get("started_utc"))
        _timestamp(record.get("ended_utc"))
    except (ValueError, RecursionError) as err:
        raise _InvalidFrame from err
    prefix = artifact_prefix(record["node_id"], started, record["run_id"])
    return record, pcm_size, prefix


async def async_collect_direct_turns(client: HubClient, backend: StorageBackend, stats: CollectorStats) -> None:
    """Reconnect after an invalid, interrupted, or unavailable collector stream."""
    delay = _MIN_RECONNECT_SECONDS
    while True:
        try:
            async with client.direct_collector_stream() as stream:
                while True:
                    size = int.from_bytes(await stream.readexactly(4), "big")
                    if size > _MAX_METADATA_BYTES:
                        raise _InvalidFrame
                    if size:
                        record, pcm_size, prefix = _decode_metadata(await stream.readexactly(size))
                        audio = command_wav(await stream.readexactly(pcm_size)) if pcm_size else None
                        await async_write_interaction(backend, stats, prefix, record, audio)
                    delay = _MIN_RECONNECT_SECONDS
        except (HubClientError, asyncio.IncompleteReadError, _InvalidFrame) as err:
            # Exception details from a failed read or decode can contain the recording.
            _LOGGER.debug("Direct collector stream ended (%s); retrying in %s seconds", type(err).__name__, delay)
        await asyncio.sleep(delay)
        delay = min(delay * 2, _MAX_RECONNECT_SECONDS)
