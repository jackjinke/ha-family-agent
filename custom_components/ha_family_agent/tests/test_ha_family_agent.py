"""Exercise the HACS bridge without a Home Assistant installation."""

import asyncio
from contextlib import aclosing, asynccontextmanager
from io import BytesIO
import json
from pathlib import Path
from string import Formatter
from types import SimpleNamespace
import wave

from aiohttp import ClientSession, web
from aiohttp.test_utils import TestServer
import pytest

INTEGRATION = Path(__file__).resolve().parents[1]
with pytest.MonkeyPatch.context() as import_path:
    import_path.syspath_prepend(str(INTEGRATION.parent.parent))
    from custom_components.ha_family_agent.config_flow import async_validate_hub_connection
    from custom_components.ha_family_agent.conversation import async_run_bridge_turn
    from custom_components.ha_family_agent.health import inspect_pipeline_safety
    from custom_components.ha_family_agent.hub_client import HubClient, HubError, iter_sse_events
    from custom_components.ha_family_agent.stt import async_transcribe_stream
    from custom_components.ha_family_agent.tts import async_stream_wav, async_synthesize_text
    from custom_components.ha_family_agent.ws_api import (
        async_build_user_profile,
        async_enroll_user_voiceprint,
    )

_PLACEHOLDER = "Let me check."
_ANSWER = "The weather is clear."
_PLACEHOLDER_FRAMES = b"\x01\x00\x02\x00"
_ANSWER_FRAMES = b"\x03\x00\x04\x00"


def _make_wav(frames):
    buffer = BytesIO()
    with wave.open(buffer, "wb") as wav:
        wav.setparams((1, 2, 16000, 0, "NONE", "not compressed"))
        wav.writeframes(frames)
    return buffer.getvalue()


@asynccontextmanager
async def _mock_hub():
    requests = []
    app = web.Application()

    async def health(request):
        requests.append(("health", request.headers.get("Authorization")))
        return web.json_response({
            "status": "ok",
            "pipeline_safety": {
                "healthy": True,
                "warnings": [],
                "exposed_denied_entities": [],
                "pipelines": [],
            },
        })

    async def stream(request):
        payload = await request.json()
        requests.append(("turn", payload))
        response = web.StreamResponse(headers={"Content-Type": "text/event-stream"})
        await response.prepare(request)
        await response.write(b": keep-alive\n\nevent: placeholder\nda")
        await response.write(b'ta: {"key":"checking_info","text":"Let me check."}\n\n')
        await response.write(b'event: tool_started\ndata: {"tool_name":"weather"}\n\n')
        await response.write(b'event: text_clause\ndata: {"text":"The weather is clear."}\n\n')
        await response.write(b'event: continue_conversation\ndata: {"continue":true}\n\n')
        done = {"turn_id": payload.get("turn_id"), "hub_conversation_id": "hub-turn-1", "status": "success"}
        await response.write(f"event: generation_done\ndata: {json.dumps(done)}\n\n".encode())
        await response.write_eof()
        return response

    async def stt(request):
        requests.append(("stt", request.query["language"], await request.read()))
        return web.json_response({"text": "What is the weather?"})

    async def tts(request):
        payload = await request.json()
        requests.append(("tts", payload))
        cached = payload["text"] == _PLACEHOLDER
        frames = _PLACEHOLDER_FRAMES if cached else _ANSWER_FRAMES
        return web.Response(
            body=_make_wav(frames),
            content_type="audio/wav",
            headers={"X-Placeholder-Cache": "hit" if cached else "miss"},
        )

    app.add_routes([
        web.get("/api/v1/health", health),
        web.post("/api/v1/turn/stream", stream),
        web.post("/api/v1/stt", stt),
        web.post("/api/v1/tts", tts),
    ])
    async with TestServer(app) as server, ClientSession() as session:
        yield HubClient(session, str(server.make_url("/")), "fixture-token", request_timeout=5), requests


@pytest.mark.parametrize("engine", ["ha_family_agent", "conversation.ha_family_agent"])
def test_assist_warns_when_local_intents_can_bypass_hub(engine):
    pipeline = {"name": "Voice test", "conversation_engine": engine, "prefer_local_intents": True}
    check = inspect_pipeline_safety([pipeline], ["light.example"])
    assert not check.healthy
    assert any("Voice test" in warning and "prefer_local_intents" in warning for warning in check.warnings)


def test_assist_accepts_safe_pipeline_and_ignores_unrelated_engine():
    check = inspect_pipeline_safety(
        [
            SimpleNamespace(conversation_engine="conversation.ha_family_agent", prefer_local_intents=False),
            SimpleNamespace(conversation_engine="conversation.home_assistant", prefer_local_intents=True),
        ],
        ["light.example"],
    )
    assert check.healthy
    assert not check.warnings


def test_assist_warns_about_exposed_denied_domains():
    check = inspect_pipeline_safety([], ["light.example", "lock.front_door", "cover.living_curtain"])
    assert not check.healthy
    assert set(check.exposed_denied_entities) == {"lock.front_door", "cover.living_curtain"}
    assert any("lock.front_door" in warning and "exposed to Assist" in warning for warning in check.warnings)
    assert any("cover.living_curtain" in warning and "exposed to Assist" in warning for warning in check.warnings)


def test_sse_accepts_multiline_data_and_discards_incomplete_frames():
    lines = [
        b"\xef\xbb\xbf: keep-alive\r\n",
        b"event: text_clause\r\n",
        b"id: 123\r\n",
        b"data: {\r\n",
        'data: "text": "你好"}\r\n',
        b"\r\n",
        b'data: {"continue":false}\n',
        b"\n",
        b"event: error\n",
        b'data: {"error":"incomplete frame"}\n',
    ]
    assert list(iter_sse_events(lines)) == [
        ("text_clause", {"text": "你好"}),
        ("message", {"continue": False}),
    ]
    with pytest.raises(HubError, match="Invalid JSON"):
        list(iter_sse_events(["data: not-json\n", "\n"]))


@pytest.mark.parametrize(("api_token", "nodes_status", "expected_error"), [
    ("", 200, "invalid_auth"),
    (" \t", 200, "invalid_auth"),
    ("wrong-token", 401, "invalid_auth"),
    ("wrong-token", 403, "invalid_auth"),
    ("fixture-token", 503, "cannot_connect"),
    ("fixture-token", 200, None),
])
def test_validate_hub_connection(api_token, nodes_status, expected_error):
    async def exercise():
        requests = []

        async def health(request):
            requests.append(("health", request.headers.get("Authorization")))
            return web.json_response({"status": "ok"})

        async def nodes(request):
            requests.append(("nodes", request.headers.get("Authorization")))
            return web.json_response({"nodes": []}, status=nodes_status)

        app = web.Application()
        app.add_routes([
            web.get("/api/v1/health", health),
            web.get("/api/v1/nodes", nodes),
        ])
        async with TestServer(app) as server, ClientSession() as session:
            assert await async_validate_hub_connection(
                session, str(server.make_url("/")), api_token, request_timeout=5
            ) == expected_error

        if api_token in ("", " \t"):
            assert requests == []
        else:
            assert requests == [("health", f"Bearer {api_token}"), ("nodes", f"Bearer {api_token}")]

    asyncio.run(exercise())


def test_hub_client_speech_and_events_over_http():
    async def exercise():
        async with _mock_hub() as (client, requests):
            assert (await client.health())["pipeline_safety"]["healthy"] is True
            events = [event async for event in client.stream_turn({"turn_id": "test-turn"})]
            assert events == [
                ("placeholder", {"key": "checking_info", "text": _PLACEHOLDER}),
                ("tool_started", {"tool_name": "weather"}),
                ("text_clause", {"text": _ANSWER}),
                ("continue_conversation", {"continue": True}),
                ("generation_done", {"turn_id": "test-turn", "hub_conversation_id": "hub-turn-1", "status": "success"}),
            ]

            async def pcm_chunks():
                yield b"\x01\x00"
                yield b"\xff\xff"

            assert await async_transcribe_stream(client, pcm_chunks(), "en-US") == "What is the weather?"
            wav, cache_hit = await client.synthesize(_PLACEHOLDER)
            assert wav == _make_wav(_PLACEHOLDER_FRAMES)
            assert cache_hit is True
            wav, cache_hit = await client.synthesize(_ANSWER)
            assert wav == _make_wav(_ANSWER_FRAMES)
            assert cache_hit is False
            assert await async_synthesize_text(client, _PLACEHOLDER) == _make_wav(_PLACEHOLDER_FRAMES)
            assert requests == [
                ("health", "Bearer fixture-token"),
                ("turn", {"turn_id": "test-turn"}),
                ("stt", "en-US", b"\x01\x00\xff\xff"),
                ("tts", {"text": _PLACEHOLDER, "pace": "normal"}),
                ("tts", {"text": _ANSWER, "pace": "normal"}),
                ("tts", {"text": _PLACEHOLDER, "pace": "normal"}),
            ]

    asyncio.run(exercise())


@pytest.mark.parametrize(
    ("ha_user_id", "satellite_id", "device_id", "expected_user_id", "verified"),
    [
        (None, "assist_satellite.example", "device-fixture", "", False),
        ("ha-adult-user", "assist_satellite.example", "device-fixture", "", False),
        ("ha-ui-user", None, None, "ha-ui-user", True),
    ],
)
def test_continuation_requires_authenticated_ha_ui_user(
    ha_user_id, satellite_id, device_id, expected_user_id, verified
):
    class ChatLog:
        conversation_id = "ha-chat-session"

        def __init__(self):
            self.deltas = []

        async def async_add_delta_content_stream(self, agent_id, deltas):
            async for delta in deltas:
                self.deltas.append(delta)
                yield delta

    async def exercise():
        async with _mock_hub() as (client, requests):
            user_input = SimpleNamespace(
                context=SimpleNamespace(user_id=ha_user_id),
                conversation_id=None,
                satellite_id=satellite_id,
                device_id=device_id,
                text="What is the weather?",
            )
            chat_log = ChatLog()
            result = await async_run_bridge_turn(client, user_input, chat_log)

        [(kind, payload)] = requests
        assert kind == "turn"
        assert payload["ha_user_id"] == expected_user_id
        assert payload["ha_conversation_id"] == result.conversation_id == "ha-chat-session"
        assert payload["satellite_id"] == (satellite_id or "")
        assert payload["device_id"] == (device_id or "")
        assert payload["transcript"] == "What is the weather?"
        assert payload["continuation_verified"] is verified
        assert result.continue_conversation is verified
        assert result.text == "Let me check.\nThe weather is clear."
        assert chat_log.deltas[0]["role"] == "assistant"
        assert [delta["content"].strip() for delta in chat_log.deltas if "content" in delta] == [_PLACEHOLDER, _ANSWER]

    asyncio.run(exercise())


def test_streaming_tts_plays_first_clause_before_receiving_second():
    async def exercise():
        async with _mock_hub() as (client, requests):
            release_second_clause = asyncio.Event()

            async def message_stream():
                yield "Let me "
                yield "check.\nThe weather"
                await release_second_clause.wait()
                yield " is clear.\n"

            async with aclosing(async_stream_wav(client, message_stream())) as audio:
                async with asyncio.timeout(2):
                    header = await anext(audio)
                    first_frames = await anext(audio)
                assert requests == [("tts", {"text": _PLACEHOLDER, "pace": "normal"})]
                release_second_clause.set()
                rest = [chunk async for chunk in audio]
            assert requests[-1] == ("tts", {"text": _ANSWER, "pace": "normal"})
            with wave.open(BytesIO(b"".join([header, first_frames, *rest])), "rb") as wav:
                assert (wav.getnchannels(), wav.getsampwidth(), wav.getframerate()) == (1, 2, 16000)
                assert wav.readframes(4) == _PLACEHOLDER_FRAMES + _ANSWER_FRAMES

    asyncio.run(exercise())


def test_manifest_matches_ha_integration_contract():
    manifest = json.loads((INTEGRATION / "manifest.json").read_text(encoding="utf-8"))
    assert manifest == {
        "domain": "ha_family_agent",
        "name": "HA Family Agent",
        "version": "0.1.0",
        "config_flow": True,
        "documentation": "https://github.com/jackjinke/ha-family-agent",
        "issue_tracker": "https://github.com/jackjinke/ha-family-agent/issues",
        "codeowners": ["@jackjinke"],
        "iot_class": "local_push",
        "requirements": ["smbprotocol>=1.15.0"],
        "dependencies": ["conversation", "stt", "tts"],
    }
    assert manifest["config_flow"] is True


@pytest.mark.parametrize("language", ["en", "zh-Hans"])
def test_translations_cover_config_flow_and_repair_schema(language):
    translations = json.loads((INTEGRATION / "translations" / f"{language}.json").read_text(encoding="utf-8"))

    def check_schema(value, schema):
        if isinstance(schema, dict):
            assert isinstance(value, dict)
            assert value.keys() == schema.keys()
            for key, child_schema in schema.items():
                check_schema(value[key], child_schema)
        else:
            assert isinstance(value, str) and value.strip()
            assert {key for _, key, _, _ in Formatter().parse(value) if key is not None} == schema

    check_schema({key: translations[key] for key in ("config", "issues")}, {
        "config": {
            "step": {"user": {
                "title": set(),
                "description": set(),
                "data": {"hub_url": set(), "api_token": set(), "request_timeout": set()},
            }},
            "error": {"cannot_connect": set(), "invalid_auth": set(), "invalid_url": set()},
            "abort": {"already_configured": set()},
        },
        "issues": {"pipeline_safety": {"title": set(), "description": {"warnings"}}},
    })


def test_hub_client_mcp_servers_crud():
    async def exercise():
        seen = []
        app = web.Application()
        servers = []

        async def handle_list(request):
            seen.append(("GET", request.query.get("refresh")))
            return web.json_response({"servers": servers})

        async def handle_upsert(request):
            body = await request.json()
            seen.append(("POST", body["name"], body["url"]))
            item = {"name": body["name"], "url": body["url"], "source": "integration", "connected": True, "tools": ["weather_now"]}
            servers[:] = [s for s in servers if s["name"] != body["name"]] + [item]
            return web.json_response({"server": item})

        async def handle_delete(request):
            name = request.match_info["name"]
            seen.append(("DELETE", name))
            servers[:] = [s for s in servers if s["name"] != name]
            return web.json_response({"deleted": name})

        app.router.add_get("/api/v1/mcp/servers", handle_list)
        app.router.add_post("/api/v1/mcp/servers", handle_upsert)
        app.router.add_delete("/api/v1/mcp/servers/{name}", handle_delete)
        async with TestServer(app) as server, ClientSession() as session:
            client = HubClient(session, str(server.make_url("")), "tok")
            created = await client.upsert_mcp_server("weather", "http://127.0.0.1:9000/mcp", "sec", optional=False)
            assert created["tools"] == ["weather_now"]
            listed = await client.list_mcp_servers(refresh=True)
            assert len(listed) == 1 and listed[0]["name"] == "weather"
            await client.delete_mcp_server("weather")
            assert await client.list_mcp_servers() == []
        assert ("POST", "weather", "http://127.0.0.1:9000/mcp") in seen
        assert ("DELETE", "weather") in seen

    asyncio.run(exercise())


def test_user_scoped_profile_and_voiceprint_isolation():
    async def exercise():
        app = web.Application()
        enrolled = []

        async def members(_req):
            return web.json_response([
                {
                    "MemberID": "member_a",
                    "DisplayName": "Alice",
                    "Role": "adult",
                    "HAUserID": "ha-user-a",
                    "RoomPresenceEntity": "person.alice",
                    "FallbackNotifyService": "notify.mobile_app_alice_phone",
                    "Active": True,
                },
                {
                    "MemberID": "member_b",
                    "DisplayName": "Bob",
                    "Role": "adult",
                    "HAUserID": "ha-user-b",
                    "Active": True,
                },
            ])

        async def voiceprints(_req):
            return web.json_response([
                {"ID": 10, "MemberID": "member_a", "ModelVersion": "spectral-v1", "CreatedAt": "2026-12-09T00:00:00Z"},
                {"ID": 11, "MemberID": "member_b", "ModelVersion": "spectral-v1", "CreatedAt": "2026-12-09T00:00:00Z"},
            ] + enrolled)

        async def memories(req):
            scope = req.query.get("scope")
            owner = req.query.get("owner_id")
            if scope == "member" and owner == "member_a":
                return web.json_response([{"ID": 1, "Scope": "member", "Sensitivity": "private", "Content": "Alice pref"}])
            if scope == "household":
                return web.json_response([{"ID": 2, "Scope": "household", "Sensitivity": "normal", "Content": "Shared rule"}])
            return web.json_response([])

        async def schedules(_req):
            return web.json_response([
                {"ID": 1, "Kind": "one_shot", "Title": "Alice call", "Message": "Join meeting", "TargetScope": "member_presence", "TargetID": "member_a", "CreatedBy": "member_a", "Status": "active"},
                {"ID": 2, "Kind": "one_shot", "Title": "Bob private", "Message": "Secret", "TargetScope": "member_presence", "TargetID": "member_b", "CreatedBy": "member_b", "Status": "active"},
                {"ID": 3, "Kind": "cron", "Title": "Trash", "Message": "Take out trash", "TargetScope": "household", "TargetID": "household", "CreatedBy": "member_b", "Status": "active"},
            ])

        async def nodes(_req):
            return web.json_response([{"NodeID": "sat-1", "RoomID": "bedroom", "HAAreaID": "bedroom", "AssistEntityID": "assist_satellite.sat_1"}])

        async def enroll(req):
            mid = req.match_info["member_id"]
            body = await req.read()
            assert len(body) > 10
            rec = {"ID": 12, "MemberID": mid, "ModelVersion": "spectral-v1", "CreatedAt": "2026-12-09T01:00:00Z"}
            enrolled.append(rec)
            return web.json_response(rec, status=201)

        app.add_routes([
            web.get("/api/v1/members", members),
            web.get("/api/v1/voiceprints", voiceprints),
            web.get("/api/v1/memories", memories),
            web.get("/api/v1/schedules", schedules),
            web.get("/api/v1/nodes", nodes),
            web.post("/api/v1/members/{member_id}/voiceprints", enroll),
        ])
        async with TestServer(app) as server, ClientSession() as session:
            client = HubClient(session, str(server.make_url("")), "tok")
            unbound = await async_build_user_profile(client, "unknown-ha-user")
            assert unbound == {"bound": False}

            prof = await async_build_user_profile(client, "ha-user-a")
            assert prof["bound"] is True
            assert prof["member"]["member_id"] == "member_a"
            assert prof["member"]["fallback_notify_service"] == "notify.mobile_app_alice_phone"
            assert prof["voiceprints"]["count"] == 1
            assert [m["content"] for m in prof["memories"]["personal"]] == ["Alice pref"]
            assert [m["content"] for m in prof["memories"]["household"]] == ["Shared rule"]
            assert [s["title"] for s in prof["schedules"]] == ["Alice call", "Trash"]

            res = await async_enroll_user_voiceprint(client, "ha-user-a", _make_wav(_ANSWER_FRAMES))
            assert res["member_id"] == "member_a" and res["id"] == 12
            prof2 = await async_build_user_profile(client, "ha-user-a")
            assert prof2["voiceprints"]["count"] == 2

    asyncio.run(exercise())
