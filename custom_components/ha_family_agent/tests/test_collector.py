"""Offline collector E2E tests against HTTP, storage, and Assist's run hooks."""

import asyncio
from base64 import b64encode
from contextlib import asynccontextmanager, contextmanager
from datetime import UTC, datetime, timedelta
from hashlib import sha256
from io import BytesIO
import json
import os
from pathlib import Path
import re
from struct import pack, pack_into
from string import Formatter
import sys
from types import ModuleType, SimpleNamespace
import wave

from aiohttp import ClientSession, web
from aiohttp.test_utils import TestServer
import pytest

INTEGRATION = Path(__file__).resolve().parents[1]
with pytest.MonkeyPatch.context() as import_path:
    import_path.syspath_prepend(str(INTEGRATION.parent.parent))
    from custom_components.ha_family_agent import async_setup_entry, async_unload_entry, hub_client
    from custom_components.ha_family_agent.collector import direct, get_collector
    from custom_components.ha_family_agent.collector.collector import WakeAudioCollector
    from custom_components.ha_family_agent.collector.const import MAX_AUDIO_BYTES, UPLOAD_API_PATH
    from custom_components.ha_family_agent.collector.storage import (
        LocalStorageBackend,
        SmbStorageBackend,
        StorageError,
        WebDavStorageBackend,
    )
    from custom_components.ha_family_agent.conversation import async_run_bridge_turn
    from custom_components.ha_family_agent.hub_client import HubClient

NODE = "living_room_satellite"
SATELLITE = f"assist_satellite.{NODE}_assist_satellite"
TOKEN = "fixture-upload-only"
HEADERS = {"Authorization": f"Bearer {TOKEN}", "X-Device-Id": NODE, "Content-Type": "audio/wav"}
START = datetime(2026, 12, 5, 17, tzinfo=UTC)
DIRECT_PATH = "/api/v1/collector/direct"
HUB_TOKEN = "fixture-hub-token"


def _wav(frames=480, *, channels=1, rate=16000, width=2):
    buffer = BytesIO()
    with wave.open(buffer, "wb") as sound:
        sound.setparams((channels, width, rate, 0, "NONE", "not compressed"))
        sound.writeframes((b"\x07" * (channels * width)) * frames)
    return buffer.getvalue()


@asynccontextmanager
async def _upload_server(collector):
    app = web.Application()
    app.router.add_post(UPLOAD_API_PATH, collector.handle_upload)
    async with TestServer(app) as server, ClientSession() as client:
        yield client, server.make_url(UPLOAD_API_PATH)


async def _post(client, url, headers, audio):
    async with client.post(url, headers=headers, data=audio) as response:
        return response.status, await response.json()


def test_upload_rejects_invalid_credentials_device_ids_and_trigger(tmp_path):
    async def exercise():
        backend = LocalStorageBackend(str(tmp_path))
        async with _upload_server(WakeAudioCollector(backend, TOKEN)) as (client, url):
            assert await _post(client, url, {"X-Device-Id": NODE}, _wav()) == (401, {"error": "unauthorized"})
            for authorization in ("Bearer wrong", "Bearer nönascii", f"Basic {TOKEN}"):
                assert await _post(client, url, {**HEADERS, "Authorization": authorization}, _wav()) == (
                    401, {"error": "unauthorized"},
                )
            for node in ("../escape", "node/escape", "node\\escape", "%2e%2e", ".", "n" * 65, ""):
                assert await _post(client, url, {**HEADERS, "X-Device-Id": node}, _wav()) == (
                    400, {"error": "invalid_device_id"},
                )
            assert await _post(client, url, {**HEADERS, "X-Trigger-Kind": "unknown"}, _wav()) == (
                400, {"error": "invalid_trigger_kind"},
            )
        assert not list(tmp_path.iterdir())

    asyncio.run(exercise())


def test_wav_format_and_both_http_body_limits(tmp_path):
    async def exercise():
        valid = _wav()
        backend = LocalStorageBackend(str(tmp_path))
        wrong_bits = bytearray(valid)
        pack_into("<H", wrong_bits, 34, 12)
        incomplete_data = bytearray(valid)
        pack_into("<I", incomplete_data, 40, len(valid))
        non_pcm = bytearray(valid)
        pack_into("<H", non_pcm, 20, 3)
        invalid = [
            b"not a sound", valid[:-1], _wav(0), _wav(120, channels=2), _wav(120, rate=8000),
            _wav(120, width=1), wrong_bits, incomplete_data, non_pcm,
        ]

        async with _upload_server(WakeAudioCollector(backend, TOKEN, max_bytes=len(valid))) as (client, url):
            for audio in invalid:
                status, result = await _post(client, url, HEADERS, audio)
                assert (status, result["error"]) == (400, "invalid_wav")
            for audio in (valid + b"x", chunked(valid + b"x")):
                assert await _post(client, url, HEADERS, audio) == (
                    413, {"error": "payload_too_large", "max_bytes": len(valid)},
                )
            assert not list(tmp_path.iterdir())
            status, result = await _post(client, url, HEADERS, chunked(valid))
            assert status == 201
            assert (tmp_path / result["wav_path"]).read_bytes() == valid

    async def chunked(audio):
        for start in range(0, len(audio), 73):
            yield audio[start:start + 73]

    asyncio.run(exercise())


def test_local_wake_and_near_miss_artifact_layout(tmp_path):
    async def exercise():
        collector = WakeAudioCollector(LocalStorageBackend(str(tmp_path)), TOKEN)
        await collector.backend.async_test_connection()
        audio = _wav()
        async with _upload_server(collector) as (client, url):
            for trigger in ("wake", "near_miss"):
                status, body = await _post(client, url, {
                    **HEADERS, "X-Trigger-Kind": trigger, "X-Wake-Word": "Hey%20Agent", "X-Cutoff-U8": "151",
                    "X-Mic-Gain-Db": "NaN", "X-Trigger-Seq": "17", "X-Boot-Session": "boot-a1",
                }, audio)
                assert status == 201
                wav_path = Path(body["wav_path"])
                sidecar_path = Path(body["json_path"])
                assert sidecar_path == wav_path.with_suffix(".json")
                assert wav_path.parts[0] == NODE
                assert wav_path.parts[2:-1] == (("nearmiss",) if trigger == "near_miss" else ())
                assert (tmp_path / wav_path).read_bytes() == audio
                metadata = json.loads((tmp_path / sidecar_path).read_bytes())
                received = datetime.fromisoformat(metadata["received_utc"])
                assert received.utcoffset() == timedelta(0)
                assert wav_path.parts[1] == received.date().isoformat()
                stamp = received.strftime("%Y%m%dT%H%M%S.%fZ")
                assert re.fullmatch(rf"{re.escape(stamp)}_[0-9a-f]{{32}}_prewake\.wav", wav_path.name)
                assert metadata == {
                    "schema_version": 1, "node_id": NODE, "trigger_kind": trigger, "clip_id": body["clip_id"],
                    "received_utc": received.isoformat(), "sample_rate": 16000, "channels": 1,
                    "bits_per_sample": 16, "num_frames": 480, "duration_ms": 30, "wav_bytes": len(audio),
                    "wav_sha256": sha256(audio).hexdigest(), "wav_file": wav_path.name, "wake_word": "Hey Agent",
                    "cutoff_u8": 151, "trigger_seq": 17, "boot_session": "boot-a1",
                }
            assert collector.stats.wake_uploads == collector.stats.near_miss_uploads == 1

    asyncio.run(exercise())


def test_local_backend_does_not_follow_a_satellite_path_outside_root(tmp_path):
    async def exercise():
        root = tmp_path / "collector"
        outside = tmp_path / "outside"
        outside.mkdir()
        backend = LocalStorageBackend(str(root))
        await backend.async_test_connection()
        (root / NODE).symlink_to(outside, target_is_directory=True)
        async with _upload_server(WakeAudioCollector(backend, TOKEN)) as (client, url):
            assert await _post(client, url, HEADERS, _wav()) == (502, {"error": "storage_failed"})
        assert not list(outside.iterdir())

    asyncio.run(exercise())


def test_local_backend_pins_directory_during_a_concurrent_symlink_swap(tmp_path, monkeypatch):
    async def exercise():
        root = tmp_path / "collector"
        node_dir = root / NODE
        moved = root / "moved"
        outside = tmp_path / "outside"
        day = "2026-12-05"
        node_dir.mkdir(parents=True)
        (outside / day).mkdir(parents=True)
        original_mkdir = os.mkdir

        def swap_after_creating_date(path, mode=0o777, *, dir_fd=None):
            original_mkdir(path, mode, dir_fd=dir_fd)
            if (dir_fd is None and Path(path) == node_dir / day) or (dir_fd is not None and path == day):
                node_dir.rename(moved)
                node_dir.symlink_to(outside, target_is_directory=True)

        monkeypatch.setattr(os, "mkdir", swap_after_creating_date)
        backend = LocalStorageBackend(str(root))
        filename = "fixture_prewake.wav"
        audio = _wav()
        await backend.async_write_file(f"{NODE}/{day}/{filename}", audio, "audio/wav")
        assert not list((outside / day).iterdir())
        assert (moved / day / filename).read_bytes() == audio

    asyncio.run(exercise())


def test_webdav_probe_and_upload_over_loopback():
    async def exercise():
        username, password = "fixture-writer", "fixture-password"
        authorization = "Basic " + b64encode(f"{username}:{password}".encode()).decode("ascii")
        folders = {"/dav"}
        files = {}
        writes = []
        allow_writes = True

        async def dav(request):
            if request.headers.get("Authorization") != authorization:
                return web.Response(status=401)
            path = request.path.rstrip("/")
            if str(Path(path).parent) not in folders:
                return web.Response(status=409)
            if request.method == "MKCOL":
                if path in folders:
                    return web.Response(status=405)
                folders.add(path)
                return web.Response(status=201)
            if request.method == "PUT":
                if not allow_writes:
                    return web.Response(status=403)
                files[path] = await request.read()
                writes.append((path, request.content_type))
                return web.Response(status=201)
            if request.method == "DELETE" and path in files:
                files.pop(path)
                return web.Response(status=204)
            return web.Response(status=405)

        app = web.Application()
        app.router.add_route("*", "/dav/{path:.*}", dav)
        async with TestServer(app) as dav_server, ClientSession() as session:
            backend = WebDavStorageBackend(
                session, url=str(dav_server.make_url("/dav")), username=username, password=password,
            )
            await backend.async_test_connection()
            assert not files
            allow_writes = False
            with pytest.raises(StorageError, match="HTTP 403"):
                await backend.async_test_connection()
            allow_writes = True
            wav = _wav()
            async with _upload_server(WakeAudioCollector(backend, TOKEN)) as (client, url):
                status, result = await _post(client, url, HEADERS, wav)
                assert status == 201
            wav_path, json_path = f"/dav/{result['wav_path']}", f"/dav/{result['json_path']}"
            assert writes[-2:] == [(wav_path, "audio/wav"), (json_path, "application/json")]
            assert files[wav_path] == wav
            assert json.loads(files[json_path])["wav_sha256"] == sha256(wav).hexdigest()

    asyncio.run(exercise())


def _module(monkeypatch, name, **attrs):
    if (parent := name.rpartition(".")[0]) and parent not in sys.modules:
        _module(monkeypatch, parent)
    module = ModuleType(name)
    module.__path__ = []
    module.__dict__.update(attrs)
    monkeypatch.setitem(sys.modules, name, module)
    if parent:
        monkeypatch.setattr(sys.modules[parent], name.rpartition(".")[2], module, raising=False)


def test_smb_forwarding_resets_only_its_connection_and_retries(monkeypatch):
    class SMBException(Exception):
        pass

    async def exercise():
        files = {}
        directories = set()
        operations = []
        resets = []
        failures = 0

        def connection(kwargs):
            assert (kwargs["port"], kwargs["encrypt"], kwargs["username"]) == (1445, True, "fixture-writer")
            kwargs["connection_cache"]["session"] = True

        def makedirs(path, *, exist_ok, **kwargs):
            connection(kwargs)
            directories.add(path)

        @contextmanager
        def open_file(path, *, mode, **kwargs):
            connection(kwargs)
            operations.append(path)
            nonlocal failures
            if failures:
                failures -= 1
                raise SMBException("connection lost")
            assert mode == "wb"
            assert path.rsplit("\\", 1)[0] in directories
            with BytesIO() as handle:
                yield handle
                files[path] = handle.getvalue()

        def remove(path, **kwargs):
            connection(kwargs)
            files.pop(path)

        def reset_connection_cache(*, connection_cache, fail_on_error):
            resets.append(dict(connection_cache))
            connection_cache.clear()

        _module(monkeypatch, "smbprotocol.exceptions", SMBException=SMBException)
        _module(
            monkeypatch, "smbclient", makedirs=makedirs, open_file=open_file,
            remove=remove, reset_connection_cache=reset_connection_cache,
        )
        backend = SmbStorageBackend(
            host="192.0.2.10", share="media", base_path="collect", port=1445,
            username="fixture-writer", password="fixture-password",
        )
        collector = WakeAudioCollector(backend, TOKEN)
        await backend.async_test_connection()
        assert not files
        try:
            async with _upload_server(collector) as (client, url):
                failures = 1
                status, result = await _post(client, url, HEADERS, _wav())
                assert status == 201
                prefix = "\\\\192.0.2.10\\media\\collect\\"
                wav_path = prefix + result["wav_path"].replace("/", "\\")
                json_path = prefix + result["json_path"].replace("/", "\\")
                assert operations[-3:] == [wav_path, wav_path, json_path]
                assert resets == [{"session": True}, {"session": True}]
                assert files[wav_path] == _wav()
                assert json.loads(files[json_path])["node_id"] == NODE
                failures = 2
                assert await _post(client, url, HEADERS, _wav()) == (502, {"error": "storage_failed"})
                assert collector.stats.last_storage_error is not None
        finally:
            await backend.async_close()

    asyncio.run(exercise())


class _PipelineRun:
    """Assist's per-run hook contract and its independent device debug queue."""

    def __init__(self, hass, run_id):
        self.hass = hass
        self.id = run_id
        self.context = SimpleNamespace(id="context-shared")
        self._device_id = "device-shared"
        self.events = []

    def process_event(self, event):
        self.events.append(event)

    def _forward_audio(self, audio):
        if queue := self.hass.data["assist_pipeline"].device_audio_queues.get(self._device_id):
            queue.put_nowait(audio)

    def emit(self, stage, ms=0, **data):
        self.process_event(SimpleNamespace(
            type=stage, timestamp=(START + timedelta(milliseconds=ms)).isoformat(), data=data,
        ))


@pytest.fixture(params=["current", "minimum"], ids=["capture_audio", "_capture_chunk"])
def offline_ha(monkeypatch, request):
    if request.param == "minimum":
        class PipelineRun(_PipelineRun):
            def _capture_chunk(self, audio_bytes):
                self._forward_audio(audio_bytes)

            def feed_audio(self, audio_bytes):
                self._capture_chunk(audio_bytes)
    else:
        class PipelineRun(_PipelineRun):
            @property
            def device_id(self):
                return self._device_id

            def capture_audio(self, audio_bytes):
                self._forward_audio(audio_bytes)

            def feed_audio(self, audio_bytes):
                self.capture_audio(audio_bytes)

    class State:
        running = object()

    async def forward(entry, platforms):
        loaded[:] = platforms

    async def unload(entry, platforms):
        assert list(platforms) == loaded
        loaded.clear()
        return True

    def background(coroutine, name):
        task = asyncio.create_task(coroutine, name=name)
        tasks.append(task)
        return task

    class Http:
        def register_view(self, view):
            app.router.add_post(view.url, view.post)

    app = web.Application()
    loaded = []
    tasks = []
    queues = {}
    satellite = SimpleNamespace(config_entry_id="esphome-entry", device_id="device-shared", area_id=None)
    esphome = SimpleNamespace(domain="esphome", runtime_data=SimpleNamespace(device_info=SimpleNamespace(name=NODE)))
    hass = SimpleNamespace(
        data={"assist_pipeline": SimpleNamespace(device_audio_queues=queues)},
        config_entries=SimpleNamespace(
            async_forward_entry_setups=forward, async_unload_platforms=unload, async_get_entry=lambda _id: esphome,
        ),
        async_create_background_task=background,
        http=Http(),
        state=object(),
    )
    entry = SimpleNamespace(data={}, options={}, async_on_unload=lambda _: None)
    _module(monkeypatch, "homeassistant.components.http", HomeAssistantView=object)
    _module(monkeypatch, "homeassistant.components.assist_pipeline.pipeline",
            KEY_ASSIST_PIPELINE="assist_pipeline", PipelineRun=PipelineRun)
    _module(monkeypatch, "homeassistant.core", CoreState=State, callback=lambda func: func)
    _module(monkeypatch, "homeassistant.helpers.aiohttp_client", async_get_clientsession=lambda h: h.session)
    _module(monkeypatch, "homeassistant.helpers.start", async_at_started=lambda hass, action: lambda: None)
    _module(monkeypatch, "homeassistant.helpers.issue_registry", async_delete_issue=lambda *args: None)
    _module(monkeypatch, "homeassistant.helpers.dispatcher", async_dispatcher_send=lambda *args: None)
    _module(monkeypatch, "homeassistant.helpers.device_registry",
            async_get=lambda _: SimpleNamespace(async_get=lambda _id: SimpleNamespace(area_id="living_room")))
    _module(monkeypatch, "homeassistant.helpers.entity_registry",
            async_get=lambda _: SimpleNamespace(async_get={SATELLITE: satellite}.get))
    return hass, entry, app, loaded, queues, tasks, PipelineRun


def _begin(run, **data):
    run.emit("run-start", pipeline="test-pipeline", conversation_id="ha-chat", **data)
    run.feed_audio(b"\x01\x02" * 16)  # Wake-stage samples must not enter the command artifact.
    run.emit("stt-start", 100, metadata={"sample_rate": 16000, "bit_rate": 16, "channel": 1})


def _finish(run, text):
    run.emit("stt-end", 650, stt_output={"text": text})
    run.emit("intent-start", 675)
    run.emit("intent-progress", 800, chat_log_delta={"tool_calls": [{"tool_name": "measure"}]})
    run.emit("intent-end", 950, intent_output={
        "response": {"speech": {"plain": {"speech": "It is clear."}}},
        "conversation_id": "ha-new-chat",
    })
    run.emit("run-end", 1250)


def test_satellite_run_artifacts_and_private_browser_audio_exclusion(tmp_path, offline_ha):
    async def exercise():
        hass, entry, _, _, queues, tasks, pipeline_run = offline_ha
        async with TestServer(web.Application()) as hub, ClientSession() as session:
            hass.session = session
            entry.data = {"hub_url": str(hub.make_url("/"))}
            entry.options = {
                "collector_enabled": True, "collector_storage_path": str(tmp_path), "collector_ingest_token": TOKEN,
            }
            assert await async_setup_entry(hass, entry)
            recorder = get_collector(hass).recorder
            satellite = pipeline_run(hass, "satellite-run")
            browser = pipeline_run(hass, "browser-run")
            impersonation = pipeline_run(hass, "other-domain-run")
            _begin(satellite, satellite_id=SATELLITE)
            _begin(browser)
            _begin(impersonation, satellite_id="mobile_app.example")
            command_pcm = b"\x20\x01\x30\x01" * 240
            satellite.feed_audio(command_pcm[:64])
            browser.feed_audio(b"\x02\x03" * 480)
            impersonation.feed_audio(b"\x04\x05" * 480)
            satellite.feed_audio(command_pcm[64:])
            satellite.emit("stt-vad-start", 150, timestamp=180)
            satellite.emit("stt-vad-end", 500, timestamp=470)

            async def hub_turn(request):
                return web.Response(content_type="text/event-stream", body=(
                    b'event: tool_started\ndata: {"tool_name":"weather"}\n\n'
                    b'event: text_clause\ndata: {"text":"It is clear."}\n\n'
                    b'event: generation_done\ndata: {"turn_id":"hub-turn","hub_conversation_id":"hub-chat",'
                    b'"status":"succeeded","node_id":"living_room_satellite","room_id":"living_room",'
                    b'"speaker_kind":"ambiguous"}\n\n'
                ))

            hub_app = web.Application()
            hub_app.router.add_post("/api/v1/turn/stream", hub_turn)
            async with TestServer(hub_app) as server:
                bridge = HubClient(session, str(server.make_url("/")), "fixture-hub-token")
                user_input = SimpleNamespace(
                    context=SimpleNamespace(id=satellite.context.id, user_id=None), text="What is the weather?",
                    satellite_id=SATELLITE, conversation_id="ha-chat",
                )
                await async_run_bridge_turn(bridge, user_input, on_event=recorder.bridge_observer(user_input))
                user_input.satellite_id = None
                assert recorder.bridge_observer(user_input) is None

            previous_tasks = len(tasks)
            _finish(browser, "Browser only")
            _finish(impersonation, "Other domain only")
            _finish(satellite, "What is the weather?")
            await asyncio.gather(*tasks[previous_tasks:])
            assert not queues
            root = tmp_path / NODE / "2026-12-05"
            wav_path = root / "20261205T170000.000000Z_satellite-run_command.wav"
            record_path = root / "20261205T170000.000000Z_satellite-run_interaction.json"
            assert sorted(path for path in tmp_path.rglob("*") if path.is_file()) == [wav_path, record_path]
            record = json.loads(record_path.read_bytes())
            assert record["schema_version"] == 1
            assert record["node_id"] == NODE
            assert record["room_id"] == "living_room"
            assert record["stt_text"] == "What is the weather?"
            assert record["conversation_id"] == "ha-new-chat"
            assert record["speaker_kind"] == "ambiguous"
            assert record["hub_conversation_id"] == "hub-chat"
            assert record["hub_turn_id"] == "hub-turn"
            assert record["status"] == "succeeded"
            assert record["reply"] == "It is clear."
            assert record["tools"] == [
                {"kind": "started", "tool_name": "weather"}, {"kind": "call", "tool_name": "measure"},
            ]
            assert record["timings_ms"] == {"stt_ms": 550, "intent_ms": 275, "vad_speech_ms": 290, "total_ms": 1250}
            with wave.open(str(wav_path), "rb") as saved:
                assert (saved.getframerate(), saved.getnchannels(), saved.getsampwidth()) == (16000, 1, 2)
                assert saved.readframes(saved.getnframes()) == command_pcm
            assert record["command_audio"] == {
                "wav_file": wav_path.name, "num_frames": 480, "duration_ms": 30,
                "sample_rate": 16000, "channels": 1, "bits_per_sample": 16, "wav_bytes": 1004,
                "wav_sha256": sha256(wav_path.read_bytes()).hexdigest(),
            }
            assert await async_unload_entry(hass, entry)

    asyncio.run(exercise())


def test_collector_opt_in_reload_and_debug_capture_yield(tmp_path, offline_ha):
    async def exercise():
        hass, entry, app, loaded, queues, tasks, pipeline_run = offline_ha
        async with TestServer(web.Application()) as hub, ClientSession() as session:
            hass.session = session
            entry.data = {"hub_url": str(hub.make_url("/"))}
            assert await async_setup_entry(hass, entry)
            assert "sensor" not in loaded
            assert not list(app.router.routes())
            assert await async_unload_entry(hass, entry)
            enabled = {
                "collector_enabled": True, "collector_storage_path": str(tmp_path), "collector_ingest_token": TOKEN,
            }
            entry.options = enabled
            assert await async_setup_entry(hass, entry)
            assert "sensor" in loaded
            async with TestServer(app) as server:
                url = server.make_url(UPLOAD_API_PATH)
                assert (await _post(session, url, HEADERS, _wav()))[0] == 201
                run = pipeline_run(hass, "ui-debug-run")
                _begin(run, satellite_id=SATELLITE)
                run.feed_audio(b"\x10\x00" * 16)
                debug_queue = asyncio.Queue()
                queues[run._device_id] = debug_queue
                debug_pcm = b"\x20\x00" * 16
                run.feed_audio(debug_pcm)
                run.feed_audio(None)
                assert debug_queue.get_nowait() == debug_pcm
                assert debug_queue.get_nowait() is None
                assert queues.pop(run._device_id) is debug_queue
                run.feed_audio(b"\x30\x00" * 16)
                run.emit("error", 700, code="stt-no-text-recognized")
                previous_tasks = len(tasks)
                run.emit("run-end", 750)
                await asyncio.gather(*tasks[previous_tasks:])
                record_path, = tmp_path.rglob("*_interaction.json")
                record = json.loads(record_path.read_bytes())
                assert record["status"] == "error"
                assert record["error"] == {"code": "stt-no-text-recognized"}
                assert record["command_audio"] is None
                assert record["command_capture_skipped"] == "ha_debug_capture"
                assert not list(tmp_path.rglob("*_command.wav"))

                entry.options = {**enabled, "collector_enabled": False}
                assert await async_unload_entry(hass, entry)
                assert await async_setup_entry(hass, entry)
                assert "sensor" not in loaded
                async with session.post(url, headers=HEADERS, data=_wav()) as response:
                    assert response.status == 404
                _begin(run, satellite_id=SATELLITE)
                _finish(run, "Recording is disabled")
                assert list(tmp_path.rglob("*_interaction.json")) == [record_path]

                new_upload_token = "fixture-new-upload-only"
                entry.options = {**enabled, "collector_ingest_token": new_upload_token}
                assert await async_unload_entry(hass, entry)
                assert await async_setup_entry(hass, entry)
                assert (await _post(session, url, HEADERS, _wav()))[0] == 401
                assert (await _post(session, url, {
                    **HEADERS, "Authorization": f"Bearer {new_upload_token}",
                }, _wav()))[0] == 201
                assert await async_unload_entry(hass, entry)

    asyncio.run(exercise())


def _direct_record(run_id, **fields):
    return {
        "schema_version": 1, "transport": "direct_ws", "node_id": NODE, "room_id": "living_room",
        "run_id": run_id, "hub_turn_id": run_id, "hub_conversation_id": "conv-fixture",
        "started_utc": "2026-12-05T17:00:00.123456789Z", "ended_utc": "2026-12-05T17:00:01Z",
        "is_follow_up": False, "stt_text": "Is it clear?", "speaker_kind": "unenrolled",
        "tools": [{"kind": "result", "tool_name": "weather", "call_id": "call-1", "allowed": True}],
        "reply": "It is clear.", "timings_ms": {"total_ms": 876}, "status": "succeeded",
        "playback_status": "confirmed_completed", **fields,
    }


def _frame(record, pcm=b"", **fields):
    body = json.dumps({"pcm_bytes": len(pcm), **record, **fields}, ensure_ascii=False).encode()
    return pack(">I", len(body)) + body + pcm


def _direct_settings(entry, server, **options):
    entry.data = {"hub_url": str(server.make_url("/")), "api_token": HUB_TOKEN}
    entry.options = {"collector_enabled": True, "collector_ingest_token": TOKEN, **options}


@pytest.mark.parametrize("offline_ha", ["current"], indirect=True)
def test_direct_collector_saves_two_turns_and_audio_free_trace(tmp_path, offline_ha):
    async def exercise():
        hass, entry, _, _, _, _, _ = offline_ha
        first = _direct_record("turn-first")
        follow_up = _direct_record(
            "turn-follow-up", is_follow_up=True, stt_text="明天呢？", parent_turn_id=first["run_id"],
        )
        wake_only = _direct_record(
            "turn-wake-only", wake_only=True, stt_text="", speaker_kind="", tools=[], reply="",
            command_capture_skipped="wake_only",
        )
        pcm_first, pcm_follow_up = b"\x00\x80" * 480, b"\xff\x7f" * 320
        wire = b"\0" * 4 + _frame(first, pcm_first) + b"\0" * 4 + _frame(follow_up, pcm_follow_up) + _frame(wake_only)
        send = asyncio.Event()
        headers = []

        async def turns(request):
            headers.append((request.headers.get("Authorization"), request.headers.get("Accept")))
            response = web.StreamResponse(headers={"Content-Type": "application/octet-stream"})
            await response.prepare(request)
            await send.wait()
            for start in range(0, len(wire), 19):
                await response.write(wire[start:start + 19])
            return response

        hub = web.Application()
        hub.router.add_get(DIRECT_PATH, turns)
        async with TestServer(hub) as server, ClientSession() as session, asyncio.timeout(2):
            hass.session = session
            _direct_settings(entry, server, collector_storage_path=str(tmp_path))
            assert await async_setup_entry(hass, entry)
            stats = get_collector(hass).uploads.stats
            written = asyncio.Event()
            stats.notify = lambda: written.set() if stats.interactions == 3 else None
            send.set()
            await written.wait()
            assert await async_unload_entry(hass, entry)
            assert headers == [(f"Bearer {HUB_TOKEN}", "application/octet-stream")]
            assert (stats.interactions, stats.command_recordings) == (3, 2)
            root = tmp_path / NODE / "2026-12-05"
            for record, pcm, frames, duration in (
                (first, pcm_first, 480, 30), (follow_up, pcm_follow_up, 320, 20), (wake_only, b"", 0, 0),
            ):
                prefix = f"20261205T170000.123456Z_{record['run_id']}"
                wav_path = root / f"{prefix}_command.wav"
                saved = json.loads((root / f"{prefix}_interaction.json").read_bytes())
                audio = saved.pop("command_audio")
                assert saved == record
                if pcm:
                    assert audio == {
                        "wav_file": wav_path.name, "sample_rate": 16000, "channels": 1, "bits_per_sample": 16,
                        "num_frames": frames, "duration_ms": duration, "wav_bytes": 44 + len(pcm),
                        "wav_sha256": sha256(wav_path.read_bytes()).hexdigest(),
                    }
                    with wave.open(str(wav_path), "rb") as sound:
                        assert (sound.getframerate(), sound.getnchannels(), sound.getsampwidth()) == (16000, 1, 2)
                        assert sound.readframes(sound.getnframes()) == pcm
                else:
                    assert audio is None
                    assert not wav_path.exists()

    asyncio.run(exercise())


@pytest.mark.parametrize("offline_ha", ["current"], indirect=True)
def test_direct_reconnects_after_invalid_http_and_frames(tmp_path, offline_ha, monkeypatch):
    async def exercise():
        hass, entry, _, _, _, _, _ = offline_ha
        monkeypatch.setattr(direct, "_MIN_RECONNECT_SECONDS", 0.01)
        monkeypatch.setattr(direct, "_MAX_RECONNECT_SECONDS", 0.02)
        invalid = _direct_record("turn-invalid", stt_text="never log this fixture text")
        final = _direct_record("turn-recovered", status="failed", error="stt_error")
        responses = [
            (401, "application/octet-stream", _frame(invalid), False),
            (302, "application/octet-stream", b"", False),
            (201, "application/octet-stream", _frame(invalid), False),
            (200, "text/plain", _frame(invalid), False),
            (200, "application/octet-stream", pack(">I", 256 * 1024 + 1), True),
            (200, "application/octet-stream", pack(">I", 1) + b"\xff", True),
            (200, "application/octet-stream", _frame(invalid, node_id="../escape", pcm_bytes=4), True),
            (200, "application/octet-stream", _frame(invalid, run_id="../escape", hub_turn_id="../escape", pcm_bytes=4), True),
            (200, "application/octet-stream", _frame(invalid, hub_turn_id="different-turn", pcm_bytes=4), True),
            (200, "application/octet-stream", _frame(invalid, pcm_bytes=True), True),
            (200, "application/octet-stream", _frame(invalid, pcm_bytes=3), True),
            (200, "application/octet-stream", _frame(invalid, pcm_bytes=MAX_AUDIO_BYTES), True),
            (200, "application/octet-stream", b"\0\0", False),
            (200, "application/octet-stream", pack(">I", 5) + b"{}", False),
            (200, "application/octet-stream", _frame(invalid, b"\x12\x34", pcm_bytes=4), False),
            (200, "application/octet-stream", _frame(final), False),
        ]
        requested = []
        redirected = []
        stop = asyncio.Event()

        async def turns(request):
            requested.append(request.headers.get("Authorization"))
            status, content_type, data, stay_open = responses[len(requested) - 1]
            headers = {"Content-Type": content_type}
            if status == 302:
                headers["Location"] = "/not-a-collector"
            response = web.StreamResponse(status=status, headers=headers)
            await response.prepare(request)
            if data:
                await response.write(data)
            if stay_open:
                # Prove invalid sizes and paths are rejected without waiting for PCM or idle timeout.
                await stop.wait()
            return response

        async def redirect_target(request):
            redirected.append(request.path)
            return web.Response()

        hub = web.Application()
        hub.router.add_get(DIRECT_PATH, turns)
        hub.router.add_get("/not-a-collector", redirect_target)
        async with TestServer(hub) as server, ClientSession() as session:
            try:
                async with asyncio.timeout(2):
                    hass.session = session
                    _direct_settings(entry, server, collector_storage_path=str(tmp_path))
                    assert await async_setup_entry(hass, entry)
                    stats = get_collector(hass).uploads.stats
                    written = asyncio.Event()
                    stats.notify = written.set
                    await written.wait()
                    assert await async_unload_entry(hass, entry)
                    assert not redirected
                    assert requested == [f"Bearer {HUB_TOKEN}"] * len(responses)
                    assert (stats.interactions, stats.command_recordings) == (1, 0)
                    sidecar, = tmp_path.rglob("*_interaction.json")
                    assert json.loads(sidecar.read_bytes()) == {**final, "command_audio": None}
                    assert not list(tmp_path.rglob("*.wav"))
            finally:
                stop.set()

    asyncio.run(exercise())


@pytest.mark.parametrize("offline_ha", ["current"], indirect=True)
def test_direct_collector_stops_after_failed_setup_unload_and_reload(tmp_path, offline_ha):
    async def exercise():
        hass, entry, _, _, _, tasks, pipeline = offline_ha
        normal_forward = hass.config_entries.async_forward_entry_setups
        handle = pipeline.process_event
        opened = asyncio.Queue()
        release = asyncio.Event()

        async def turns(request):
            response = web.StreamResponse(headers={"Content-Type": "application/octet-stream"})
            await response.prepare(request)
            await response.write(pack(">I", 128) + b"{")
            opened.put_nowait(request.headers.get("Authorization"))
            await release.wait()
            return response

        async def fail_forward(entry, platforms):
            assert await opened.get() == f"Bearer {HUB_TOKEN}"
            raise RuntimeError("fixture platform setup failure")

        hub = web.Application()
        hub.router.add_get(DIRECT_PATH, turns)
        async with TestServer(hub) as server, ClientSession() as session:
            try:
                async with asyncio.timeout(2):
                    hass.session = session
                    _direct_settings(entry, server, collector_storage_path=str(tmp_path))
                    enabled = entry.options
                    entry.options = {**enabled, "collector_enabled": False}
                    assert await async_setup_entry(hass, entry)
                    assert get_collector(hass) is None
                    assert not tasks
                    assert await async_unload_entry(hass, entry)

                    entry.options = enabled
                    hass.config_entries.async_forward_entry_setups = fail_forward
                    with pytest.raises(RuntimeError, match="fixture platform setup failure"):
                        await async_setup_entry(hass, entry)
                    assert get_collector(hass) is None
                    assert all(task.done() for task in tasks)
                    assert pipeline.process_event is handle

                    hass.config_entries.async_forward_entry_setups = normal_forward
                    for _ in range(2):
                        assert await async_setup_entry(hass, entry)
                        assert await opened.get() == f"Bearer {HUB_TOKEN}"
                        assert await async_unload_entry(hass, entry)
                        assert get_collector(hass) is None
                        assert all(task.done() for task in tasks)
                    assert opened.empty()
                    assert not list(tmp_path.iterdir())
            finally:
                release.set()

    asyncio.run(exercise())


@pytest.mark.parametrize("offline_ha", ["current"], indirect=True)
def test_direct_collector_nas_failure_does_not_block_next_turn(offline_ha):
    async def exercise():
        hass, entry, _, _, _, _, _ = offline_ha
        failed, saved = _direct_record("turn-nas-failure"), _direct_record("turn-nas-success")
        files = {}
        attempted = []

        async def dav(request):
            if request.method == "MKCOL":
                return web.Response(status=201)
            attempted.append(request.path)
            if "turn-nas-failure" in request.path:
                return web.Response(status=503)
            files[request.path] = (request.content_type, await request.read())
            return web.Response(status=201)

        async def turns(request):
            return web.Response(content_type="application/octet-stream", body=(
                _frame(failed, b"\x00\x00" * 16) + _frame(saved, b"\x07\x07" * 480)
            ))

        hub = web.Application()
        hub.router.add_get(DIRECT_PATH, turns)
        hub.router.add_route("*", "/dav/{path:.*}", dav)
        async with TestServer(hub) as server, ClientSession() as session, asyncio.timeout(2):
            hass.session = session
            _direct_settings(entry, server, collector_backend="webdav", collector_webdav_url=str(server.make_url("/dav")))
            assert await async_setup_entry(hass, entry)
            stats = get_collector(hass).uploads.stats
            written = asyncio.Event()
            stats.notify = lambda: written.set() if stats.interactions else None
            await written.wait()
            assert await async_unload_entry(hass, entry)
            assert stats.last_storage_error is not None
            assert (stats.interactions, stats.command_recordings) == (1, 1)
            prefix = f"/dav/{NODE}/2026-12-05/20261205T170000.123456Z_turn-nas-"
            assert attempted == [
                prefix + "failure_command.wav", prefix + "success_command.wav", prefix + "success_interaction.json",
            ]
            assert files[prefix + "success_command.wav"] == ("audio/wav", _wav())
            content_type, data = files[prefix + "success_interaction.json"]
            assert content_type == "application/json"
            assert json.loads(data)["run_id"] == saved["run_id"]

    asyncio.run(exercise())


@pytest.mark.parametrize("offline_ha", ["current"], indirect=True)
def test_direct_idle_reconnect_and_unload_cancels_pending_nas_write(offline_ha, monkeypatch):
    async def exercise():
        hass, entry, _, _, _, _, _ = offline_ha
        monkeypatch.setattr(hub_client, "_DIRECT_IDLE_SECONDS", 0.1)
        monkeypatch.setattr(direct, "_MIN_RECONNECT_SECONDS", 0.01)
        subscribed = []
        put_started = asyncio.Event()
        release = asyncio.Event()
        puts = []

        async def turns(request):
            subscribed.append(request.path)
            if len(subscribed) > 1:
                return web.Response(content_type="application/octet-stream", body=_frame(
                    _direct_record("turn-blocked"), b"\x07\x07" * 480,
                ))
            response = web.StreamResponse(headers={"Content-Type": "application/octet-stream"})
            await response.prepare(request)
            await release.wait()
            return response

        async def dav(request):
            if request.method == "MKCOL":
                return web.Response(status=201)
            await request.read()
            puts.append(request.path)
            put_started.set()
            await release.wait()
            return web.Response(status=201)

        hub = web.Application()
        hub.router.add_get(DIRECT_PATH, turns)
        hub.router.add_route("*", "/dav/{path:.*}", dav)
        async with TestServer(hub) as server, ClientSession() as session:
            try:
                async with asyncio.timeout(2):
                    hass.session = session
                    _direct_settings(entry, server, collector_backend="webdav",
                                     collector_webdav_url=str(server.make_url("/dav")))
                    assert await async_setup_entry(hass, entry)
                    stats = get_collector(hass).uploads.stats
                    await put_started.wait()
                    assert await async_unload_entry(hass, entry)
                    assert subscribed == [DIRECT_PATH, DIRECT_PATH]
                    assert puts == [f"/dav/{NODE}/2026-12-05/20261205T170000.123456Z_turn-blocked_command.wav"]
                    assert (stats.interactions, stats.command_recordings) == (0, 0)
            finally:
                release.set()

    asyncio.run(exercise())


@pytest.mark.parametrize("language", ["en", "zh-Hans"])
def test_collector_ui_translations(language):
    translations = json.loads((INTEGRATION / "translations" / f"{language}.json").read_bytes())
    steps = translations["options"]["step"]
    assert set(steps["init"]["menu_options"]) == {"mcp_servers", "collector"}
    assert set(steps["mcp_servers"]["data"]) == {
        "mcp_action", "mcp_name", "mcp_url", "mcp_bearer_token", "mcp_optional", "mcp_delete_name",
    }
    assert {key for _, key, _, _ in Formatter().parse(steps["mcp_servers"]["description"]) if key} == {
        "servers_summary",
    }
    assert set(steps["collector"]["data"]) == {"collector_enabled", "collector_backend"}
    assert set(steps["storage"]["data"]) == {
        "collector_storage_path", "collector_webdav_url", "collector_smb_host", "collector_smb_port",
        "collector_smb_share", "collector_smb_encrypt", "collector_storage_username", "collector_storage_password",
    }
    assert {key for _, key, _, _ in Formatter().parse(steps["storage"]["description"]) if key} == {
        "upload_path", "ingest_token",
    }
    assert {"cannot_write_storage", "missing_smb_dependency", "mcp_request_failed", "mcp_name_required"} <= set(
        translations["options"]["error"]
    )
    assert set(translations["selector"]["collector_backend"]["options"]) == {"local", "webdav", "smb"}
    assert set(translations["selector"]["mcp_action"]["options"]) == {"upsert", "delete"}
    assert set(translations["entity"]["sensor"]) == {
        "collector_wake_uploads", "collector_near_miss_uploads", "collector_interactions",
        "collector_command_recordings", "collector_last_storage_error",
    }
