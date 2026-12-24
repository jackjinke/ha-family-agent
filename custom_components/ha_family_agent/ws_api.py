"""Authenticated Home Assistant WebSocket API for bound Family Agent members."""

import asyncio
import base64
from typing import Any
import uuid

from .const import DOMAIN
from .hub_client import HubClient, HubError


def _match_member(members: list[dict[str, Any]], ha_user_id: str) -> dict[str, Any] | None:
    uid = (ha_user_id or "").strip()
    if not uid:
        return None
    for member in members:
        if not member.get("Active", True):
            continue
        if str(member.get("HAUserID") or "").strip() == uid:
            return member
    return None


def _visible_schedules(schedules: list[dict[str, Any]], member_id: str) -> list[dict[str, Any]]:
    visible: list[dict[str, Any]] = []
    for item in schedules:
        status = str(item.get("Status") or item.get("status") or "").lower()
        if status not in ("active", ""):
            continue
        scope = str(item.get("TargetScope") or item.get("target_scope") or "")
        target_id = str(item.get("TargetID") or item.get("target_id") or "")
        created_by = str(item.get("CreatedBy") or item.get("created_by") or "")
        if scope == "member_presence" and target_id != member_id and created_by != member_id:
            continue
        visible.append({
            "id": item.get("ID") or item.get("id"),
            "kind": item.get("Kind") or item.get("kind") or "",
            "title": item.get("Title") or item.get("title") or "",
            "message": item.get("Message") or item.get("message") or "",
            "trigger_at": item.get("TriggerAt") or item.get("trigger_at") or "",
            "cron_expr": item.get("CronExpr") or item.get("cron_expr") or "",
            "next_run_at": item.get("NextRunAt") or item.get("next_run_at") or "",
            "target_scope": scope,
            "target_id": target_id,
            "priority": item.get("Priority") or item.get("priority") or "normal",
            "created_by": created_by,
        })
    return visible


def _normalize_memory(item: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": item.get("ID") or item.get("id"),
        "scope": item.get("Scope") or item.get("scope") or "",
        "sensitivity": item.get("Sensitivity") or item.get("sensitivity") or "normal",
        "content": item.get("Content") or item.get("content") or "",
        "updated_at": item.get("UpdatedAt") or item.get("updated_at") or "",
    }


async def async_build_user_profile(client: HubClient, ha_user_id: str) -> dict[str, Any]:
    """Resolve the caller's Family Agent member record, memories, reminders, and voiceprints."""
    members = await client.list_members()
    member = _match_member(members, ha_user_id)
    if member is None:
        return {"bound": False}

    member_id = str(member.get("MemberID") or "")
    voiceprints, personal_memories, household_memories, schedules, nodes = await asyncio.gather(
        client.list_voiceprints(),
        client.list_memories(scope="member", owner_id=member_id, include_private=True),
        client.list_memories(scope="household", owner_id="household", include_private=False),
        client.list_schedules(),
        client.list_nodes(),
    )
    own_vps = [
        {
            "id": vp.get("ID") or vp.get("id"),
            "model_version": vp.get("ModelVersion") or vp.get("model_version") or "",
            "created_at": vp.get("CreatedAt") or vp.get("created_at") or "",
        }
        for vp in voiceprints
        if str(vp.get("MemberID") or vp.get("member_id") or "") == member_id
    ]
    return {
        "bound": True,
        "member": {
            "member_id": member_id,
            "display_name": member.get("DisplayName") or member_id,
            "role": member.get("Role") or "adult",
            "room_presence_entity": member.get("RoomPresenceEntity") or "",
            "fallback_notify_service": member.get("FallbackNotifyService") or "",
        },
        "voiceprints": {
            "count": len(own_vps),
            "items": own_vps,
        },
        "memories": {
            "personal": [_normalize_memory(m) for m in personal_memories],
            "household": [_normalize_memory(m) for m in household_memories],
        },
        "schedules": _visible_schedules(schedules, member_id),
        "nodes": [
            {
                "node_id": n.get("NodeID") or n.get("node_id") or "",
                "room_id": n.get("RoomID") or n.get("room_id") or "",
                "ha_area_id": n.get("HAAreaID") or n.get("ha_area_id") or "",
            }

            for n in nodes
        ],
    }


def _join_clauses(clauses: list[str]) -> str:
    out: list[str] = []
    for clause in clauses:
        text = clause.strip()
        if not text:
            continue
        if out and ord(out[-1][-1]) < 128 and ord(text[0]) < 128:
            out.append(" ")
        out.append(text)
    return "".join(out)


async def async_chat_turn(
    client: HubClient,
    ha_user_id: str,
    text: str,
    conversation_id: str | None = None,
) -> dict[str, Any]:
    """Run an authenticated text chat turn via the hub's streaming turn endpoint."""
    uid = (ha_user_id or "").strip()
    if not uid:
        raise HubError("Authenticated Home Assistant user is required")
    transcript = (text or "").strip()
    if not transcript:
        raise HubError("Chat text must not be empty")

    supplied_conv_id = (conversation_id or "").strip()
    conv_id = supplied_conv_id or uuid.uuid4().hex
    payload = {
        "ha_conversation_id": conv_id,
        "ha_user_id": uid,
        "continuation_verified": bool(supplied_conv_id),
        "transcript": transcript,
    }

    clauses: list[str] = []
    turn_id = ""
    hub_conversation_id = ""
    continue_conversation = False
    status = ""
    async for event, data in client.stream_turn(payload):
        if event == "text_clause":
            chunk = data.get("text")
            if isinstance(chunk, str) and chunk:
                clauses.append(chunk)
        elif event == "continue_conversation":
            continue_conversation = bool(data.get("continue"))
        elif event == "generation_done":
            turn_id = str(data.get("turn_id") or "")
            hub_conversation_id = str(data.get("hub_conversation_id") or "")
            status = str(data.get("status") or "")
        elif event == "error":
            raise HubError(str(data.get("error") or "Hub turn failed"))

    if status and status != "success" and not clauses:
        raise HubError(f"Hub turn ended with status {status}")

    return {
        "conversation_id": conv_id,
        "hub_conversation_id": hub_conversation_id,
        "turn_id": turn_id,
        "speech": _join_clauses(clauses),
        "continue_conversation": continue_conversation,
    }


async def async_enroll_user_voiceprint(
    client: HubClient, ha_user_id: str, wav_bytes: bytes, source_artifact: str = "ha-dashboard"
) -> dict[str, Any]:
    """Enroll a 16 kHz WAV voiceprint sample strictly for the caller's bound member_id."""
    members = await client.list_members()
    member = _match_member(members, ha_user_id)
    if member is None:
        raise HubError("Current Home Assistant user is not bound to a Family Agent member")
    member_id = str(member.get("MemberID") or "")
    record = await client.enroll_voiceprint(member_id, wav_bytes, source_artifact=source_artifact)
    return {
        "member_id": member_id,
        "id": record.get("ID") or record.get("id"),
        "created_at": record.get("CreatedAt") or record.get("created_at") or "",
    }


def async_register_ws(hass: Any) -> None:
    """Register user-scoped Family Agent WebSocket handlers once per HA instance."""
    key = f"{DOMAIN}_ws_registered"
    if hass.data.get(key):
        return

    try:
        import voluptuous as vol
        from homeassistant.components import websocket_api
    except ModuleNotFoundError:
        return

    def _get_client(hass_obj: Any) -> HubClient:
        entries = hass_obj.config_entries.async_loaded_entries(DOMAIN)
        if not entries or getattr(entries[0], "runtime_data", None) is None:
            raise HubError("HA Family Agent integration is not loaded")
        return entries[0].runtime_data

    @websocket_api.websocket_command({vol.Required("type"): "ha_family_agent/profile"})
    @websocket_api.async_response
    async def ws_profile(hass_obj: Any, connection: Any, msg: dict[str, Any]) -> None:
        uid = getattr(connection.user, "id", "") if connection.user else ""
        try:
            result = await async_build_user_profile(_get_client(hass_obj), uid)
            connection.send_result(msg["id"], result)
        except HubError as err:
            connection.send_error(msg["id"], "hub_error", str(err))

    @websocket_api.websocket_command({
        vol.Required("type"): "ha_family_agent/enroll_voiceprint",
        vol.Required("wav_base64"): str,
    })
    @websocket_api.async_response
    async def ws_enroll(hass_obj: Any, connection: Any, msg: dict[str, Any]) -> None:
        uid = getattr(connection.user, "id", "") if connection.user else ""
        try:
            raw = base64.b64decode(msg["wav_base64"], validate=True)
            result = await async_enroll_user_voiceprint(_get_client(hass_obj), uid, raw)
            connection.send_result(msg["id"], result)
        except (ValueError, HubError) as err:
            connection.send_error(msg["id"], "enroll_failed", str(err))

    @websocket_api.websocket_command({
        vol.Required("type"): "ha_family_agent/chat",
        vol.Required("text"): str,
        vol.Optional("conversation_id"): vol.Any(str, None),
    })
    @websocket_api.async_response
    async def ws_chat(hass_obj: Any, connection: Any, msg: dict[str, Any]) -> None:
        uid = getattr(connection.user, "id", "") if connection.user else ""
        try:
            result = await async_chat_turn(
                _get_client(hass_obj),
                uid,
                msg["text"],
                msg.get("conversation_id"),
            )
            connection.send_result(msg["id"], result)
        except HubError as err:
            connection.send_error(msg["id"], "chat_failed", str(err))

    websocket_api.async_register_command(hass, ws_profile)
    websocket_api.async_register_command(hass, ws_enroll)
    websocket_api.async_register_command(hass, ws_chat)
    hass.data[key] = True
