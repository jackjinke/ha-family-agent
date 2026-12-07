"""Home Assistant lifecycle for the opt-in audio collector."""

from __future__ import annotations

from dataclasses import dataclass
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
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


def get_collector(hass: Any) -> CollectorRuntime | None:
    """Return the enabled runtime, not the HTTP route's registration state."""
    return hass.data.get(_RUNTIME)


def start_collector(hass: Any, config: dict, session: Any) -> None:
    """Register the opt-in recorder and upload endpoint."""
    from homeassistant.helpers.dispatcher import async_dispatcher_send

    from .collector import CollectorStats, WakeAudioCollector
    from .const import CONF_INGEST_TOKEN, SIGNAL_COLLECTOR_UPDATED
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
    hass.data[_RUNTIME] = CollectorRuntime(backend, uploads, recorder)


async def async_stop_collector(hass: Any) -> None:
    """Disable the registered endpoint and release collector-owned resources."""
    from .storage import SmbStorageBackend

    if (runtime := hass.data.pop(_RUNTIME, None)) is None:
        return
    await runtime.recorder.async_stop()
    if isinstance(runtime.backend, SmbStorageBackend):
        await runtime.backend.async_close()
