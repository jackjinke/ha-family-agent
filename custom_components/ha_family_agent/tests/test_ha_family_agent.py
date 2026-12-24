"""Exercise the HA Family Agent integration without a Home Assistant installation."""

import asyncio
from contextlib import asynccontextmanager
from io import BytesIO
import json
from pathlib import Path
from string import Formatter
import wave

from aiohttp import ClientSession, web
from aiohttp.test_utils import TestServer
import pytest

INTEGRATION = Path(__file__).resolve().parents[1]
with pytest.MonkeyPatch.context() as import_path:
    import_path.syspath_prepend(str(INTEGRATION.parent.parent))
    from custom_components.ha_family_agent.config_flow import async_validate_hub_connection
    from custom_components.ha_family_agent.hub_client import HubClient, HubError, iter_sse_events
    from custom_components.ha_family_agent.ws_api import (
        async_build_user_profile,
        async_chat_turn,
        async_enroll_user_voiceprint,
    )

_PLACEHOLDER = "Let me check."
_ANSWER = "The weather is clear."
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
        return web.json_response({"status": "ok"})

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

    app.add_routes([
        web.get("/api/v1/health", health),
        web.post("/api/v1/turn/stream", stream),
    ])
    async with TestServer(app) as server, ClientSession() as session:
        yield HubClient(session, str(server.make_url("/")), "fixture-token", request_timeout=5), requests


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


def test_hub_client_health_and_events_over_http():
    async def exercise():
        async with _mock_hub() as (client, requests):
            assert (await client.health()) == {"status": "ok"}
            events = [event async for event in client.stream_turn({"turn_id": "test-turn", "ha_user_id": "ha-user-a"})]
            assert events == [
                ("placeholder", {"key": "checking_info", "text": _PLACEHOLDER}),
                ("tool_started", {"tool_name": "weather"}),
                ("text_clause", {"text": _ANSWER}),
                ("continue_conversation", {"continue": True}),
                ("generation_done", {"turn_id": "test-turn", "hub_conversation_id": "hub-turn-1", "status": "success"}),
            ]
            assert requests == [
                ("health", "Bearer fixture-token"),
                ("turn", {"turn_id": "test-turn", "ha_user_id": "ha-user-a"}),
            ]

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
        "requirements": [],
        "dependencies": ["websocket_api"],
    }
    assert manifest["config_flow"] is True


@pytest.mark.parametrize("language", ["en", "zh-Hans"])
def test_translations_cover_config_flow_schema(language):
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

    assert "issues" not in translations
    check_schema({"config": translations["config"]}, {
        "config": {
            "step": {"user": {
                "title": set(),
                "description": set(),
                "data": {"hub_url": set(), "api_token": set(), "request_timeout": set()},
            }},
            "error": {"cannot_connect": set(), "invalid_auth": set(), "invalid_url": set()},
            "abort": {"already_configured": set()},
        },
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
            return web.json_response([{"NodeID": "node-1", "RoomID": "bedroom", "HAAreaID": "bedroom"}])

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
            assert prof["nodes"] == [{"node_id": "node-1", "room_id": "bedroom", "ha_area_id": "bedroom"}]
            assert prof["voiceprints"]["count"] == 1
            assert [m["content"] for m in prof["memories"]["personal"]] == ["Alice pref"]
            assert [m["content"] for m in prof["memories"]["household"]] == ["Shared rule"]
            assert [s["title"] for s in prof["schedules"]] == ["Alice call", "Trash"]

            res = await async_enroll_user_voiceprint(client, "ha-user-a", _make_wav(_ANSWER_FRAMES))
            assert res["member_id"] == "member_a" and res["id"] == 12
            prof2 = await async_build_user_profile(client, "ha-user-a")
            assert prof2["voiceprints"]["count"] == 2

    asyncio.run(exercise())


def test_authenticated_chat_turn_streams_clauses_and_preserves_continuation():
    async def exercise():
        seen_payloads = []
        app = web.Application()

        async def stream(request):
            payload = await request.json()
            seen_payloads.append(payload)
            response = web.StreamResponse(headers={"Content-Type": "text/event-stream"})
            await response.prepare(request)
            if payload["transcript"] == "trigger-error":
                await response.write(b'event: error\ndata: {"error":"upstream unavailable"}\n\n')
                await response.write_eof()
                return response
            await response.write(b'event: placeholder\ndata: {"key":"checking","text":"Checking..."}\n\n')
            await response.write(b'event: tool_started\ndata: {"tool_name":"ha_state"}\n\n')
            if not payload["continuation_verified"]:
                await response.write(b'event: text_clause\ndata: {"text":"The living room is 24C."}\n\n')
                await response.write(b'event: text_clause\ndata: {"text":"Which other room?"}\n\n')
                await response.write(b'event: continue_conversation\ndata: {"continue":true}\n\n')
                done = {"turn_id": "turn-1", "hub_conversation_id": "conv-hub-1", "status": "success"}
            else:
                await response.write(b'event: text_clause\ndata: {"text":"\xe5\x8d\xa7\xe5\xae\xa4\x32\x33\xe5\xba\xa6\xe3\x80\x82"}\n\n')
                await response.write(b'event: text_clause\ndata: {"text":"\xe6\xb9\xbf\xe5\xba\xa6\x34\x35\x25\xe3\x80\x82"}\n\n')
                await response.write(b'event: continue_conversation\ndata: {"continue":false}\n\n')
                done = {"turn_id": "turn-2", "hub_conversation_id": "conv-hub-1", "status": "success"}
            await response.write(f"event: generation_done\ndata: {json.dumps(done)}\n\n".encode())
            await response.write_eof()
            return response

        app.add_routes([web.post("/api/v1/turn/stream", stream)])
        async with TestServer(app) as server, ClientSession() as session:
            client = HubClient(session, str(server.make_url("/")), "fixture-token", request_timeout=5)

            with pytest.raises(HubError, match="Authenticated Home Assistant user"):
                await async_chat_turn(client, "", "Hello")
            with pytest.raises(HubError, match="empty"):
                await async_chat_turn(client, "ha-user-a", "   ")
            assert seen_payloads == []

            first = await async_chat_turn(client, "ha-user-a", "How warm is it?")
            assert first["conversation_id"]
            assert first["hub_conversation_id"] == "conv-hub-1"
            assert first["turn_id"] == "turn-1"
            assert first["speech"] == "The living room is 24C. Which other room?"
            assert first["continue_conversation"] is True
            assert seen_payloads[0] == {
                "ha_conversation_id": first["conversation_id"],
                "ha_user_id": "ha-user-a",
                "continuation_verified": False,
                "transcript": "How warm is it?",
            }

            follow = await async_chat_turn(client, "ha-user-a", "Bedroom", conversation_id=first["conversation_id"])
            assert follow["conversation_id"] == first["conversation_id"]
            assert follow["speech"] == "卧室23度。湿度45%。"
            assert follow["continue_conversation"] is False
            assert seen_payloads[1] == {
                "ha_conversation_id": first["conversation_id"],
                "ha_user_id": "ha-user-a",
                "continuation_verified": True,
                "transcript": "Bedroom",
            }

            with pytest.raises(HubError, match="upstream unavailable"):
                await async_chat_turn(client, "ha-user-a", "trigger-error", conversation_id=first["conversation_id"])

    asyncio.run(exercise())
