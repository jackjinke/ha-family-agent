"""Check Assist configuration for paths that bypass the hub."""

from collections.abc import Iterable, Mapping
from dataclasses import dataclass
import logging
from typing import Any

from .const import DEFAULT_DENIED_DOMAINS, DOMAIN
from .hub_client import HubClient, HubError

_LOGGER = logging.getLogger(__name__)
_ISSUE_ID = "pipeline_safety"


@dataclass(frozen=True)
class PipelineSafetyCheck:
    """Assist configuration findings for display in Home Assistant."""

    healthy: bool
    warnings: tuple[str, ...]
    exposed_denied_entities: tuple[str, ...]


def inspect_pipeline_safety(
    pipelines: Iterable[Any],
    exposed_entities: Iterable[str],
    denied_domains: Iterable[str] = DEFAULT_DENIED_DOMAINS,
    *,
    conversation_engine_ids: Iterable[str] = (),
) -> PipelineSafetyCheck:
    """Check serialized or live Assist pipelines and exposed entity IDs."""
    engines = {DOMAIN, f"conversation.{DOMAIN}", *conversation_engine_ids}
    warnings = []
    for pipeline in pipelines:
        if isinstance(pipeline, Mapping):
            get = pipeline.get
        else:
            def get(key: str, default: Any = None) -> Any:
                return getattr(pipeline, key, default)

        if get("conversation_engine") in engines and get("prefer_local_intents"):
            name = get("name") or get("id") or get("conversation_engine")
            warnings.append(
                f"Assist pipeline '{name}' has prefer_local_intents enabled. "
                "Turn off 'Prefer handling commands locally' to prevent bypassing the hub."
            )

    denied = set(denied_domains)
    exposed_denied = tuple(sorted({
        entity_id for entity_id in exposed_entities if entity_id.partition(".")[0] in denied
    }))
    warnings.extend(
        f"Denied entity '{entity_id}' is exposed to Assist. Remove its Assist exposure."
        for entity_id in exposed_denied
    )
    return PipelineSafetyCheck(not warnings, tuple(warnings), exposed_denied)


def _async_inspect_home_assistant(hass: Any) -> PipelineSafetyCheck:
    from homeassistant.components.homeassistant import exposed_entities
    from homeassistant.helpers import entity_registry

    pipelines = ()
    if "assist_pipeline" in hass.config.components:
        from homeassistant.components.assist_pipeline import async_get_pipelines

        pipelines = async_get_pipelines(hass)

    entity_entries = entity_registry.async_get(hass).entities
    engine_ids = (
        entry.entity_id for entry in entity_entries.values()
        if entry.domain == "conversation" and entry.platform == DOMAIN
    )
    try:
        settings = exposed_entities.async_get_assistant_settings(hass, "conversation")
    except KeyError:
        settings = None
    exposed = set()
    if settings is not None:
        exposed.update(
            entity_id for entity_id, options in settings.items() if options.get("should_expose")
        )
        # An entity can be exposed by default before it has an explicit registry option.
        denied = set(DEFAULT_DENIED_DOMAINS)
        for entity_id in hass.states.async_entity_ids():
            if (
                entity_id.partition(".")[0] in denied
                and "should_expose" not in settings.get(entity_id, {})
                and exposed_entities.async_should_expose(hass, "conversation", entity_id)
            ):
                exposed.add(entity_id)

    return inspect_pipeline_safety(pipelines, exposed, conversation_engine_ids=engine_ids)


async def async_check_and_warn(hass: Any, hub_client: HubClient) -> PipelineSafetyCheck:
    """Combine Home Assistant and hub checks, then update the Repair issue."""
    from homeassistant.helpers import issue_registry

    local = _async_inspect_home_assistant(hass)
    warnings = list(local.warnings)
    exposed_denied = set(local.exposed_denied_entities)
    try:
        hub = await hub_client.health()
    except HubError as err:
        warnings.append(f"Could not check the hub's Assist safety status: {err}")
    else:
        safety = hub.get("pipeline_safety")
        if not isinstance(safety, dict) or not isinstance(safety.get("healthy"), bool):
            warnings.append("Hub health response did not include Assist pipeline safety status.")
        else:
            raw_warnings = safety.get("warnings")
            hub_warnings = (
                [warning for warning in raw_warnings if isinstance(warning, str) and warning]
                if isinstance(raw_warnings, list) else []
            )
            warnings.extend(hub_warnings)
            if not safety["healthy"] and not hub_warnings:
                warnings.append("The hub reports unsafe Assist configuration. Check the hub's health panel.")
            hub_exposed = safety.get("exposed_denied_entities")
            if isinstance(hub_exposed, list):
                exposed_denied.update(entity_id for entity_id in hub_exposed if isinstance(entity_id, str))

    check = PipelineSafetyCheck(not warnings, tuple(dict.fromkeys(warnings)), tuple(sorted(exposed_denied)))
    if check.healthy:
        issue_registry.async_delete_issue(hass, DOMAIN, _ISSUE_ID)
    else:
        for warning in check.warnings:
            _LOGGER.warning("%s", warning)
        issue_registry.async_create_issue(
            hass,
            DOMAIN,
            _ISSUE_ID,
            is_fixable=False,
            severity=issue_registry.IssueSeverity.WARNING,
            translation_key=_ISSUE_ID,
            translation_placeholders={"warnings": "\n".join(f"- {warning}" for warning in check.warnings)},
        )
    return check


def async_clear_safety_issue(hass: Any) -> None:
    """Remove the Repair issue when the integration unloads."""
    from homeassistant.helpers import issue_registry

    issue_registry.async_delete_issue(hass, DOMAIN, _ISSUE_ID)
