"""HA Family Agent: a thin Home Assistant bridge to the Go hub."""

from typing import TYPE_CHECKING

from .const import (
    CONF_API_TOKEN,
    CONF_HUB_URL,
    CONF_REQUEST_TIMEOUT,
    DEFAULT_HUB_URL,
    DEFAULT_REQUEST_TIMEOUT,
    PLATFORMS,
)
from .health import async_check_and_warn, async_clear_safety_issue
from .hub_client import HubClient

if TYPE_CHECKING:
    from homeassistant.config_entries import ConfigEntry
    from homeassistant.core import HomeAssistant


async def async_setup_entry(hass: "HomeAssistant", entry: "ConfigEntry") -> bool:
    """Register the bridge platforms and check Assist after startup."""
    from homeassistant.core import CoreState, callback
    from homeassistant.helpers.aiohttp_client import async_get_clientsession
    from homeassistant.helpers.start import async_at_started

    client = entry.runtime_data = HubClient(
        async_get_clientsession(hass),
        entry.data.get(CONF_HUB_URL, DEFAULT_HUB_URL),
        entry.data.get(CONF_API_TOKEN, ""),
        entry.data.get(CONF_REQUEST_TIMEOUT, DEFAULT_REQUEST_TIMEOUT),
    )
    await hass.config_entries.async_forward_entry_setups(entry, PLATFORMS)

    if hass.state is CoreState.running:
        await async_check_and_warn(hass, client)
    else:
        @callback
        def check_when_started(hass):
            entry.async_create_background_task(
                hass, async_check_and_warn(hass, client), "ha_family_agent pipeline safety"
            )

        entry.async_on_unload(async_at_started(hass, check_when_started))
    return True


async def async_unload_entry(hass: "HomeAssistant", entry: "ConfigEntry") -> bool:
    """Unload the platforms and clear this integration's Repair issue."""
    if not await hass.config_entries.async_unload_platforms(entry, PLATFORMS):
        return False
    async_clear_safety_issue(hass)
    return True
