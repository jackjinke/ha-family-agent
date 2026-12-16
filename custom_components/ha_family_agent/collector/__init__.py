"""Home Assistant lifecycle for the opt-in audio collector."""

from __future__ import annotations

import asyncio
from contextlib import suppress
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from aiohttp import ClientSession

    from ..hub_client import HubClient
    from .collector import WakeAudioCollector
    from .interactions import SatelliteInteractionRecorder
    from .storage import StorageBackend

# HA keeps registered routes for the lifetime of its HTTP server (including across reloads).
_RUNTIME = "ha_family_agent.collector"
_REGISTERED = "ha_family_agent.collector_view_registered"


@dataclass
class CollectorRuntime:
    """The active, opted-in collector for the single bridge entry."""

    backend: StorageBackend
    uploads: WakeAudioCollector
    recorder: SatelliteInteractionRecorder
    direct_task: asyncio.Task[None]


def get_collector(hass: Any) -> CollectorRuntime | None:
    """Return the enabled runtime, not the HTTP route's registration state."""
    return hass.data.get(_RUNTIME)


def start_collector(hass: Any, config: dict, session: ClientSession, client: HubClient) -> None:
    """Register the opt-in recorders and upload endpoint."""
    from homeassistant.helpers.dispatcher import async_dispatcher_send

    from .collector import CollectorStats, WakeAudioCollector
    from .const import CONF_INGEST_TOKEN, SIGNAL_COLLECTOR_UPDATED
    from .direct import async_collect_direct_turns
    from .interactions import SatelliteInteractionRecorder
    from .storage import build_backend
    from .view import WakeAudioUploadView

    backend = build_backend(config, session)
    stats = CollectorStats(notify=lambda: async_dispatcher_send(hass, SIGNAL_COLLECTOR_UPDATED))
    uploads = WakeAudioCollector(backend, config[CONF_INGEST_TOKEN], stats=stats)
    recorder = SatelliteInteractionRecorder(hass, backend, stats)
    if not hass.data.get(_REGISTERED):
        hass.http.register_view(WakeAudioUploadView(hass))
        hass.data[_REGISTERED] = True
    recorder.start()
    direct_task = hass.async_create_background_task(
        async_collect_direct_turns(client, backend, stats), "ha_family_agent collector direct stream"
    )
    hass.data[_RUNTIME] = CollectorRuntime(backend, uploads, recorder, direct_task)


async def async_stop_collector(hass: Any) -> None:
    """Disable the registered endpoint and release collector-owned resources."""
    from .storage import SmbStorageBackend

    if (runtime := hass.data.pop(_RUNTIME, None)) is None:
        return
    runtime.direct_task.cancel()
    try:
        await runtime.recorder.async_stop()
        with suppress(asyncio.CancelledError):
            await runtime.direct_task
    finally:
        if isinstance(runtime.backend, SmbStorageBackend):
            await runtime.backend.async_close()
