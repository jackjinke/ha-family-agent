"""Collector diagnostics without exposing recorded household content."""

from homeassistant.components.sensor import SensorDeviceClass, SensorEntity
from homeassistant.const import EntityCategory
from homeassistant.core import callback
from homeassistant.helpers.dispatcher import async_dispatcher_connect

from . import get_collector
from .collector import CollectorStats
from .const import SIGNAL_COLLECTOR_UPDATED

_STATS = ("wake_uploads", "near_miss_uploads", "interactions", "command_recordings", "last_storage_error")


class CollectorDiagnostic(SensorEntity):
    """A count or timestamp scoped to the enabled collector runtime."""

    _attr_entity_category = EntityCategory.DIAGNOSTIC
    _attr_should_poll = False
    _attr_has_entity_name = True

    def __init__(self, entry_id: str, stats: CollectorStats, field: str) -> None:
        self._stats = stats
        self._field = field
        self._attr_unique_id = f"{entry_id}_collector_{field}"
        self._attr_translation_key = f"collector_{field}"
        if field == "last_storage_error":
            self._attr_device_class = SensorDeviceClass.TIMESTAMP

    @property
    def native_value(self):
        return getattr(self._stats, self._field)

    async def async_added_to_hass(self) -> None:
        await super().async_added_to_hass()

        @callback
        def updated() -> None:
            self.async_write_ha_state()

        self.async_on_remove(async_dispatcher_connect(self.hass, SIGNAL_COLLECTOR_UPDATED, updated))


async def async_setup_entry(hass, entry, async_add_entities) -> None:
    """Expose diagnostics only for the opted-in bridge entry."""
    if runtime := get_collector(hass):
        async_add_entities(CollectorDiagnostic(entry.entry_id, runtime.uploads.stats, field) for field in _STATS)
