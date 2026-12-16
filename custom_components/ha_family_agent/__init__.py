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
from .ws_api import async_register_ws

if TYPE_CHECKING:
    from collections.abc import Sequence

    from homeassistant.config_entries import ConfigEntry
    from homeassistant.core import HomeAssistant


async def async_setup_entry(hass: "HomeAssistant", entry: "ConfigEntry") -> bool:
    """Register the bridge platforms and check Assist after startup."""
    from homeassistant.core import CoreState, callback
    from homeassistant.helpers.aiohttp_client import async_get_clientsession
    from homeassistant.helpers.start import async_at_started

    session = async_get_clientsession(hass)
    client = entry.runtime_data = HubClient(
        session,
        entry.data.get(CONF_HUB_URL, DEFAULT_HUB_URL),
        entry.data.get(CONF_API_TOKEN, ""),
        entry.data.get(CONF_REQUEST_TIMEOUT, DEFAULT_REQUEST_TIMEOUT),
    )
    async_register_ws(hass)
    platforms, collector_config = _entry_platforms(entry)
    if collector_config is not None:
        from .collector import async_stop_collector, start_collector

    setup_done = False
    try:
        if collector_config is not None:
            start_collector(hass, collector_config, session, client)
        await hass.config_entries.async_forward_entry_setups(entry, platforms)

        if hass.state is CoreState.running:
            await async_check_and_warn(hass, client)
        else:
            @callback
            def check_when_started(hass):
                entry.async_create_background_task(
                    hass, async_check_and_warn(hass, client), "ha_family_agent pipeline safety"
                )

            entry.async_on_unload(async_at_started(hass, check_when_started))
        setup_done = True
        return True
    finally:
        if not setup_done and collector_config is not None:
            await async_stop_collector(hass)


async def async_unload_entry(hass: "HomeAssistant", entry: "ConfigEntry") -> bool:
    """Unload the platforms and clear this integration's Repair issue."""
    # Options are already updated during reload; unload the previous platform set.
    from .collector import async_stop_collector, get_collector

    enabled = get_collector(hass) is not None
    if not await hass.config_entries.async_unload_platforms(entry, (*PLATFORMS, "sensor") if enabled else PLATFORMS):
        return False
    if enabled:
        await async_stop_collector(hass)
    async_clear_safety_issue(hass)
    return True


def _entry_platforms(entry: "ConfigEntry") -> tuple["Sequence[str]", dict | None]:
    from .collector.const import CONF_ENABLED, DEFAULT_ENABLED

    if not entry.options.get(CONF_ENABLED, DEFAULT_ENABLED):
        return PLATFORMS, None
    return (*PLATFORMS, "sensor"), dict(entry.options)
