"""Set up the HA Family Agent bridge and verify its hub credentials."""

from typing import Any

from aiohttp import ClientSession
from yarl import URL

from .const import (
    CONF_API_TOKEN,
    CONF_HUB_URL,
    CONF_REQUEST_TIMEOUT,
    DEFAULT_HUB_URL,
    DEFAULT_REQUEST_TIMEOUT,
    DOMAIN,
    NAME,
)
from .hub_client import HubAuthError, HubClient, HubClientError


async def async_validate_hub_connection(
    session: ClientSession, hub_url: str, api_token: str, request_timeout: float
) -> str | None:
    """Return the config flow error for the hub connection, if any."""
    if not api_token.strip():
        return "invalid_auth"

    client = HubClient(session, hub_url, api_token, request_timeout)
    try:
        await client.health()
        await client.verify_auth()
    except HubAuthError:
        return "invalid_auth"
    except HubClientError:
        return "cannot_connect"
    return None


def _normalize_hub_url(value: str) -> str:
    url = URL(value.strip())
    if url.scheme not in ("http", "https") or not url.host or url.user is not None or url.query or url.fragment:
        raise ValueError("Expected an HTTP(S) URL without credentials, query, or fragment")
    return str(url).rstrip("/")


try:
    import voluptuous as vol

    from homeassistant.config_entries import ConfigFlow, ConfigFlowResult
    from homeassistant.helpers.aiohttp_client import async_get_clientsession
    from homeassistant.helpers.selector import TextSelector, TextSelectorConfig, TextSelectorType
except ModuleNotFoundError as err:
    # The connection check is usable without Home Assistant.
    if err.name not in {"homeassistant", "voluptuous"}:
        raise
else:
    _USER_SCHEMA = vol.Schema({
        vol.Required(CONF_HUB_URL, default=DEFAULT_HUB_URL): str,
        vol.Required(CONF_API_TOKEN): TextSelector(TextSelectorConfig(type=TextSelectorType.PASSWORD)),
        vol.Optional(CONF_REQUEST_TIMEOUT, default=DEFAULT_REQUEST_TIMEOUT): vol.All(int, vol.Range(min=1)),
    })

    class FamilyAgentConfigFlow(ConfigFlow, domain=DOMAIN):
        """Connect Home Assistant to its Family Agent hub."""

        VERSION = 1

        async def async_step_user(self, user_input: dict[str, Any] | None = None) -> ConfigFlowResult:
            """Validate the hub address and credentials before registering the entry."""
            errors = {}
            if user_input is not None:
                await self.async_set_unique_id(DOMAIN)
                self._abort_if_unique_id_configured()
                try:
                    hub_url = _normalize_hub_url(user_input[CONF_HUB_URL])
                except ValueError:
                    errors[CONF_HUB_URL] = "invalid_url"
                else:
                    error = await async_validate_hub_connection(
                        async_get_clientsession(self.hass),
                        hub_url,
                        user_input.get(CONF_API_TOKEN, ""),
                        user_input.get(CONF_REQUEST_TIMEOUT, DEFAULT_REQUEST_TIMEOUT),
                    )
                    if error is None:
                        return self.async_create_entry(title=NAME, data={**user_input, CONF_HUB_URL: hub_url})
                    errors["base"] = error

            return self.async_show_form(
                step_id="user",
                data_schema=self.add_suggested_values_to_schema(_USER_SCHEMA, user_input or {}),
                errors=errors,
            )
