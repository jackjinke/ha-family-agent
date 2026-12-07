"""Stream hub conversation turns to Home Assistant."""

from collections.abc import AsyncIterator, Callable
from contextlib import aclosing
from dataclasses import dataclass
import logging
from typing import Any
from uuid import uuid4

from .const import DOMAIN, NAME
from .hub_client import HubClient, HubError

_LOGGER = logging.getLogger(__name__)


@dataclass(frozen=True)
class BridgeTurnResult:
    """Speech and continuation to return to Home Assistant."""

    text: str
    conversation_id: str | None
    continue_conversation: bool


async def async_run_bridge_turn(
    hub_client: HubClient, user_input: Any, chat_log: Any = None, *, agent_id: str = DOMAIN,
    on_event: Callable[[str, dict], None] | None = None,
) -> BridgeTurnResult:
    """Dispatch an HA input, streaming speakable deltas when a chat log is present."""
    satellite_id = getattr(user_input, "satellite_id", None) or ""
    # Stock satellites can inherit a previous caller's HA user context.
    ha_user_id = "" if satellite_id else (user_input.context.user_id or "")
    continuation_verified = bool(ha_user_id)
    conversation_id = getattr(chat_log, "conversation_id", None) or user_input.conversation_id
    payload = {
        "turn_id": uuid4().hex,
        "ha_conversation_id": conversation_id or "",
        "ha_user_id": ha_user_id,
        "satellite_id": satellite_id,
        "node_id": getattr(user_input, "node_id", None) or "",
        "device_id": getattr(user_input, "device_id", None) or "",
        "continuation_verified": continuation_verified,
        "transcript": user_input.text,
    }
    parts: list[str] = []
    continue_conversation = False
    generation_done = False

    async def deltas() -> AsyncIterator[dict[str, str]]:
        nonlocal continue_conversation, generation_done
        started = False
        async with aclosing(hub_client.stream_turn(payload)) as events:
            async for event, data in events:
                if on_event is not None:
                    on_event(event, data)
                if event in ("placeholder", "text_clause"):
                    text = data.get("text")
                    if not isinstance(text, str) or not (text := text.strip()):
                        continue
                    parts.append(text)
                    if not started:
                        yield {"role": "assistant"}
                        started = True
                    # HA can merge initial deltas at stream start. Keep clause boundaries for TTS.
                    yield {"content": text + "\n"}
                elif event == "continue_conversation" and continuation_verified:
                    continue_conversation = data.get("continue") is True
                elif event == "generation_done":
                    generation_done = True
                elif event == "error":
                    raise HubError("The hub reported a conversation turn error")
        if not generation_done:
            raise HubError("The hub event stream ended before the turn completed")

    async with aclosing(deltas()) as stream:
        if add_deltas := getattr(chat_log, "async_add_delta_content_stream", None):
            async for _ in add_deltas(agent_id, stream):
                pass
        else:
            async for _ in stream:
                pass
    return BridgeTurnResult("\n".join(parts), conversation_id, continue_conversation)


try:
    from homeassistant.components.conversation import ConversationEntity, ConversationResult
    from homeassistant.helpers import intent
except ImportError:
    # The transport helper above is usable without HA Core.
    pass
else:

    class FamilyAgentConversationEntity(ConversationEntity):
        """An Assist conversation agent whose execution lives in the hub."""

        _attr_name = NAME
        _attr_supports_streaming = True
        _attr_suggested_object_id = DOMAIN
        supported_languages = "*"

        def __init__(self, entry_id: str, hub_client: HubClient, recorder=None) -> None:
            self._attr_unique_id = entry_id
            self._recorder = recorder
            self._hub_client = hub_client

        async def _async_handle_message(self, user_input, chat_log):
            response = intent.IntentResponse(language=user_input.language)
            try:
                result = await async_run_bridge_turn(
                    self._hub_client, user_input, chat_log, agent_id=self.entity_id,
                    on_event=self._recorder.bridge_observer(user_input) if self._recorder else None,
                )
            except HubError as err:
                _LOGGER.warning("Conversation bridge failed: %s", err)
                response.async_set_error(intent.IntentResponseErrorCode.UNKNOWN, "The HA Family Agent hub could not complete the turn.")
                return ConversationResult(response=response, conversation_id=chat_log.conversation_id)

            response.async_set_speech(result.text)
            return ConversationResult(
                response=response,
                conversation_id=result.conversation_id,
                continue_conversation=result.continue_conversation,
            )

    async def async_setup_entry(hass, entry, async_add_entities) -> None:
        """Register the hub-backed conversation entity."""
        from .collector import get_collector

        runtime = get_collector(hass)
        async_add_entities([FamilyAgentConversationEntity(
            entry.entry_id, entry.runtime_data, runtime.recorder if runtime else None,
        )])
