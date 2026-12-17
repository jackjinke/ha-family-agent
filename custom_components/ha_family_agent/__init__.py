"""HA Family Agent: a thin Home Assistant companion to the Go hub."""

from typing import TYPE_CHECKING

from .const import (
    CONF_API_TOKEN,
    CONF_HUB_URL,
    CONF_REQUEST_TIMEOUT,
    DEFAULT_HUB_URL,
    DEFAULT_REQUEST_TIMEOUT,
)
from .hub_client import HubClient
from .ws_api import async_register_ws

if TYPE_CHECKING:
    from homeassistant.config_entries import ConfigEntry
    from homeassistant.core import HomeAssistant


async def async_setup_entry(hass: "HomeAssistant", entry: "ConfigEntry") -> bool:
    """Register the authenticated hub WebSocket API."""
    from homeassistant.helpers.aiohttp_client import async_get_clientsession

    session = async_get_clientsession(hass)
    entry.runtime_data = HubClient(
        session,
        entry.data.get(CONF_HUB_URL, DEFAULT_HUB_URL),
        entry.data.get(CONF_API_TOKEN, ""),
        entry.data.get(CONF_REQUEST_TIMEOUT, DEFAULT_REQUEST_TIMEOUT),
    )
    async_register_ws(hass)
    return True


async def async_unload_entry(hass: "HomeAssistant", entry: "ConfigEntry") -> bool:
    """Unload the integration entry."""
    return True

