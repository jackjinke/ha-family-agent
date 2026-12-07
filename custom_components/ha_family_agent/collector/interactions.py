"""Record selected Assist events and post-wake PCM from satellite runs only."""

from __future__ import annotations

import asyncio
from collections.abc import Callable
from dataclasses import dataclass, field
from datetime import UTC, datetime
from functools import wraps
from hashlib import sha256
from io import BytesIO
import json
import logging
from math import isfinite
import re
from typing import Any
import wave

from .collector import DEVICE_ID_RE, CollectorStats
from .const import CHANNELS, MAX_AUDIO_BYTES, SAMPLE_RATE, SAMPLE_WIDTH, artifact_prefix
from .storage import StorageBackend, StorageError

_LOGGER = logging.getLogger(__name__)
_SATELLITE_ID = re.compile(r"assist_satellite\.[a-z0-9_]+")
_STAGES = ("stt", "intent", "tts")
_SPEAKER_KINDS = {"identified", "ambiguous", "unenrolled"}


def _utc(value: Any) -> datetime:
    if isinstance(value, str):
        try:
            value = datetime.fromisoformat(value)
        except ValueError:
            return datetime.now(UTC)
    if isinstance(value, datetime) and value.tzinfo is not None:
        return value.astimezone(UTC)
    return datetime.now(UTC)


def _dt_ms(start: datetime, end: datetime) -> int:
    return max(0, round((end - start).total_seconds() * 1000))


def _mapping(value: Any) -> dict:
    return value if isinstance(value, dict) else {}


def _text(value: Any) -> str | None:
    return value if isinstance(value, str) else None


def _wav(pcm: bytearray) -> bytes:
    output = BytesIO()
    with wave.open(output, "wb") as sound:
        sound.setparams((CHANNELS, SAMPLE_WIDTH, SAMPLE_RATE, 0, "NONE", "not compressed"))
        sound.writeframes(pcm)
    return output.getvalue()


def _satellite_location(hass: Any, satellite_id: str) -> tuple[str, str | None]:
    from homeassistant.helpers import device_registry, entity_registry

    # An ESPHome node advertises the same name in its upload and HA device info.
    node_id = satellite_id.split(".", 1)[-1].removesuffix("_assist_satellite") or "satellite"
    entry = entity_registry.async_get(hass).async_get(satellite_id)
    if entry is None:
        return node_id[:64], None
    device = device_registry.async_get(hass).async_get(entry.device_id) if entry.device_id else None
    room_id = entry.area_id or (device.area_id if device is not None else None)
    config_entry = hass.config_entries.async_get_entry(entry.config_entry_id) if entry.config_entry_id else None
    if config_entry is not None and config_entry.domain == "esphome":
        runtime_data = getattr(config_entry, "runtime_data", None)
        name = getattr(getattr(runtime_data, "device_info", None), "name", None)
        if isinstance(name, str) and DEVICE_ID_RE.fullmatch(name):
            node_id = name
    return node_id[:64], room_id


@dataclass
class _RunTrace:
    node_id: str
    room_id: str | None
    satellite_id: str
    context_id: str | None
    started: datetime
    pipeline_id: str | None
    conversation_id: str | None
    speaker_kind: str | None = None
    hub_turn_id: str | None = None
    hub_conversation_id: str | None = None
    hub_status: str | None = None
    stt_text: str | None = None
    reply: str | None = None
    error: dict | None = None
    tools: list[dict] = field(default_factory=list)
    timestamps: dict[str, datetime] = field(default_factory=dict)
    timings_ms: dict[str, int] = field(default_factory=dict)
    vad_start_ms: float | None = None
    capturing: bool = False
    capture_skipped: str | None = None
    pcm: bytearray = field(default_factory=bytearray)

    def accept(self, stage: str, timestamp: datetime, data: dict) -> None:
        if stage.endswith("-start") and stage[:-6] in _STAGES:
            self.timestamps[stage[:-6]] = timestamp
        elif stage.endswith("-end") and (start := self.timestamps.get(stage[:-4])) is not None:
            self.timings_ms[f"{stage[:-4]}_ms"] = _dt_ms(start, timestamp)

        if (kind := _text(data.get("speaker_kind"))) in _SPEAKER_KINDS:
            self.speaker_kind = kind
        if stage == "stt-start":
            metadata = _mapping(data.get("metadata"))
            if metadata and (metadata.get("sample_rate"), metadata.get("bit_rate"), metadata.get("channel")) != (
                SAMPLE_RATE, SAMPLE_WIDTH * 8, CHANNELS,
            ):
                self.skip_capture("unsupported_format")
            else:
                self.capturing = True
        elif stage in ("stt-vad-start", "stt-vad-end"):
            offset = data.get("timestamp")
            if isinstance(offset, (int, float)) and isfinite(offset):
                if stage == "stt-vad-start":
                    self.vad_start_ms = offset
                elif self.vad_start_ms is not None:
                    self.timings_ms["vad_speech_ms"] = max(0, round(offset - self.vad_start_ms))
        elif stage == "stt-end":
            self.capturing = False
            self.stt_text = _text(_mapping(data.get("stt_output")).get("text"))
        elif stage == "intent-start":
            self.conversation_id = _text(data.get("conversation_id")) or self.conversation_id
        elif stage == "intent-progress":
            delta = _mapping(data.get("chat_log_delta"))
            calls = delta.get("tool_calls")
            if isinstance(calls, list):
                for call in calls:
                    if isinstance(call, dict) and (name := _text(call.get("tool_name") or call.get("name"))):
                        self.tools.append({"kind": "call", "tool_name": name})
            if delta.get("role") == "tool_result" and (name := _text(delta.get("tool_name"))):
                self.tools.append({"kind": "result", "tool_name": name})
        elif stage == "intent-end":
            result = _mapping(data.get("intent_output"))
            self.conversation_id = _text(result.get("conversation_id")) or self.conversation_id
            response = _mapping(result.get("response"))
            speech = _mapping(response.get("speech"))
            self.reply = _text(_mapping(speech.get("plain")).get("speech"))
            if response.get("response_type") == "error":
                self.error = {"code": "intent_error"}
        elif stage == "tts-start" and self.reply is None:
            self.reply = _text(data.get("tts_input"))
        elif stage == "error":
            self.capturing = False
            self.error = {"code": _text(data.get("code")) or "unknown"}

    def accept_bridge_event(self, event: str, data: dict) -> None:
        if event == "tool_started" and (name := _text(data.get("tool_name"))):
            self.tools.append({"kind": "started", "tool_name": name})
        elif event == "generation_done":
            self.hub_turn_id = _text(data.get("turn_id"))
            self.hub_conversation_id = _text(data.get("hub_conversation_id"))
            self.hub_status = _text(data.get("status"))
            if (node_id := _text(data.get("node_id"))) and DEVICE_ID_RE.fullmatch(node_id):
                self.node_id = node_id
            self.room_id = _text(data.get("room_id")) or self.room_id
            if (kind := _text(data.get("speaker_kind"))) in _SPEAKER_KINDS:
                self.speaker_kind = kind

    def skip_capture(self, reason: str) -> None:
        self.capture_skipped = reason
        self.pcm.clear()


class SatelliteInteractionRecorder:
    """Observe individual satellite runs, never the device-wide audio feed."""

    def __init__(self, hass: Any, backend: StorageBackend, stats: CollectorStats) -> None:
        self._hass = hass
        self._backend = backend
        self._stats = stats
        self._runs: dict[str, _RunTrace] = {}
        self._exports: set[asyncio.Task] = set()
        self._detach: Callable[[], None] | None = None

    def start(self) -> None:
        """Tap Assist's run-level hooks without replacing a debug audio queue."""
        # DeviceAudioQueue is keyed only by device_id (also accepted from browser clients).
        # The run-level callbacks carry authoritative satellite identity and identify the STT stage.
        from homeassistant.components.assist_pipeline.pipeline import KEY_ASSIST_PIPELINE, PipelineRun

        original_event = PipelineRun.process_event

        @wraps(original_event)
        def process_event(run: Any, event: Any) -> None:
            original_event(run, event)
            if self._detach is not None and run.hass is self._hass:
                self._event(run, event)

        PipelineRun.process_event = process_event
        # HA 2026.1 uses _capture_chunk with a private device ID. Tap only one
        # method in case a version exposes both and one dispatches to the other.
        legacy_audio = hasattr(PipelineRun, "_capture_chunk")
        audio_hook = "_capture_chunk" if legacy_audio else "capture_audio"
        original_audio = getattr(PipelineRun, audio_hook, None)
        if original_audio is not None:
            @wraps(original_audio)
            def capture_audio(run: Any, audio_bytes: bytes | None) -> None:
                original_audio(run, audio_bytes)
                if self._detach is not None and audio_bytes and run.hass is self._hass and run.id in self._runs:
                    queues = run.hass.data[KEY_ASSIST_PIPELINE].device_audio_queues
                    device_id = run._device_id if legacy_audio else run.device_id
                    self._audio(run.id, audio_bytes, device_id in queues)

            setattr(PipelineRun, audio_hook, capture_audio)
        else:
            _LOGGER.warning("This Home Assistant version does not support run-scoped command audio capture")

        def detach() -> None:
            if PipelineRun.process_event is process_event:
                PipelineRun.process_event = original_event
            if original_audio is not None and getattr(PipelineRun, audio_hook) is capture_audio:
                setattr(PipelineRun, audio_hook, original_audio)

        self._detach = detach

    async def async_stop(self) -> None:
        """Detach callbacks, discard active runs, and stop pending exports."""
        if self._detach is not None:
            self._detach()
            self._detach = None
        self._runs.clear()
        if self._exports:
            tasks = tuple(self._exports)
            for task in tasks:
                task.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)

    def bridge_observer(self, user_input: Any) -> Callable[[str, dict], None] | None:
        """Associate hub events only with a single active run of this satellite."""
        satellite_id = getattr(user_input, "satellite_id", None)
        context_id = getattr(user_input.context, "id", None)
        if not satellite_id or not context_id:
            return None
        matches = [
            trace for trace in self._runs.values()
            if trace.satellite_id == satellite_id and trace.context_id == context_id
        ]
        return matches[0].accept_bridge_event if len(matches) == 1 else None

    def _event(self, run: Any, event: Any) -> None:
        stage = event.type
        data = _mapping(event.data)
        if stage == "run-start":
            satellite_id = data.get("satellite_id")
            if not isinstance(satellite_id, str) or not _SATELLITE_ID.fullmatch(satellite_id):
                return
            if not DEVICE_ID_RE.fullmatch(run.id):
                return
            node_id, room_id = _satellite_location(self._hass, satellite_id)
            self._runs[run.id] = _RunTrace(
                node_id, _text(data.get("room_id")) or room_id, satellite_id,
                getattr(run.context, "id", None), _utc(event.timestamp), _text(data.get("pipeline")),
                _text(data.get("conversation_id")),
            )
        elif (trace := self._runs.get(run.id)) is not None:
            timestamp = _utc(event.timestamp)
            if stage == "run-end":
                self._runs.pop(run.id)
                task = self._hass.async_create_background_task(
                    self._export(run.id, trace, timestamp), "ha_family_agent collector interaction"
                )
                self._exports.add(task)
                task.add_done_callback(self._exports.discard)
            else:
                trace.accept(stage, timestamp, data)

    def _audio(self, run_id: str, chunk: bytes, ui_capture_active: bool) -> None:
        if (trace := self._runs.get(run_id)) is None or not trace.capturing or trace.capture_skipped:
            return
        if ui_capture_active:
            trace.skip_capture("ha_debug_capture")
        elif len(trace.pcm) + len(chunk) > MAX_AUDIO_BYTES - 44:
            trace.skip_capture("size_limit")
        else:
            trace.pcm.extend(chunk)

    async def _export(self, run_id: str, trace: _RunTrace, ended: datetime) -> None:
        prefix = artifact_prefix(trace.node_id, trace.started, run_id)
        trace.timings_ms["total_ms"] = _dt_ms(trace.started, ended)
        command = None
        try:
            if trace.pcm and len(trace.pcm) % (CHANNELS * SAMPLE_WIDTH) == 0:
                wav_path = f"{prefix}_command.wav"
                audio = _wav(trace.pcm)
                frames = len(trace.pcm) // (CHANNELS * SAMPLE_WIDTH)
                command = {
                    "wav_file": wav_path.rsplit("/", 1)[-1],
                    "num_frames": frames,
                    "duration_ms": round(frames * 1000 / SAMPLE_RATE),
                    "wav_sha256": sha256(audio).hexdigest(),
                }
                trace.pcm.clear()
                await self._backend.async_write_file(wav_path, audio, "audio/wav")
            record = {
                "schema_version": 1,
                "node_id": trace.node_id,
                "room_id": trace.room_id,
                "satellite_id": trace.satellite_id,
                "pipeline_id": trace.pipeline_id,
                "run_id": run_id,
                "conversation_id": trace.conversation_id,
                "hub_conversation_id": trace.hub_conversation_id,
                "hub_turn_id": trace.hub_turn_id,
                "started_utc": trace.started.isoformat(),
                "ended_utc": ended.isoformat(),
                "stt_text": trace.stt_text,
                "speaker_kind": trace.speaker_kind,
                "tools": trace.tools,
                "reply": trace.reply,
                "timings_ms": trace.timings_ms,
                "status": "error" if trace.error or trace.hub_status == "failed" else trace.hub_status or "ok",
                "error": trace.error,
                "command_audio": command,
                "command_capture_skipped": trace.capture_skipped,
            }
            await self._backend.async_write_file(
                f"{prefix}_interaction.json", (json.dumps(record) + "\n").encode(), "application/json"
            )
        except StorageError as err:
            self._stats.storage_failed(err)
        else:
            self._stats.interactions += 1
            self._stats.command_recordings += int(command is not None)
            self._stats.notify()
