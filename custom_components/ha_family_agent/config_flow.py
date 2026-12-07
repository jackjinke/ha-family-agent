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

    from homeassistant.config_entries import ConfigEntry, ConfigFlow, ConfigFlowResult, OptionsFlowWithReload
    from homeassistant.core import callback
    from homeassistant.helpers.aiohttp_client import async_get_clientsession
    from homeassistant.helpers.selector import (
        SelectSelector,
        SelectSelectorConfig,
        TextSelector,
        TextSelectorConfig,
        TextSelectorType,
    )
except ModuleNotFoundError as err:
    # The connection check is usable without Home Assistant.
    if err.name not in {"homeassistant", "voluptuous"}:
        raise
else:
    from secrets import token_urlsafe

    from .collector.const import (
        BACKENDS,
        CONF_BACKEND,
        CONF_ENABLED,
        CONF_ENCRYPT,
        CONF_HOST,
        CONF_INGEST_TOKEN,
        CONF_PASSWORD,
        CONF_PATH,
        CONF_PORT,
        CONF_SHARE,
        CONF_URL,
        CONF_USERNAME,
        DEFAULT_ENABLED,
        DEFAULT_LOCAL_PATH,
        DEFAULT_SMB_PORT,
        UPLOAD_API_PATH,
    )
    from .collector.storage import MissingSmbDependency, StorageError, build_backend

    _USER_SCHEMA = vol.Schema({
        vol.Required(CONF_HUB_URL, default=DEFAULT_HUB_URL): str,
        vol.Required(CONF_API_TOKEN): TextSelector(TextSelectorConfig(type=TextSelectorType.PASSWORD)),
        vol.Optional(CONF_REQUEST_TIMEOUT, default=DEFAULT_REQUEST_TIMEOUT): vol.All(int, vol.Range(min=1)),
    })

    class FamilyAgentConfigFlow(ConfigFlow, domain=DOMAIN):
        """Connect Home Assistant to its Family Agent hub."""

        VERSION = 1

        @staticmethod
        @callback
        def async_get_options_flow(config_entry: ConfigEntry) -> "CollectorOptionsFlow":
            """Configure the separately opted-in collector."""
            return CollectorOptionsFlow()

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

    class CollectorOptionsFlow(OptionsFlowWithReload):
        """Manage external MCP tool servers and the opt-in satellite audio collector."""

        def _hub_client(self) -> HubClient:
            data = self.config_entry.data
            return HubClient(
                async_get_clientsession(self.hass),
                data.get(CONF_HUB_URL, DEFAULT_HUB_URL),
                data.get(CONF_API_TOKEN, ""),
                data.get(CONF_REQUEST_TIMEOUT, DEFAULT_REQUEST_TIMEOUT),
            )

        async def async_step_init(self, user_input: dict[str, Any] | None = None) -> ConfigFlowResult:
            return self.async_show_menu(
                step_id="init",
                menu_options=["mcp_servers", "collector"],
            )

        async def async_step_mcp_servers(self, user_input: dict[str, Any] | None = None) -> ConfigFlowResult:
            errors: dict[str, str] = {}
            client = self._hub_client()
            if user_input is not None:
                action = user_input.get("mcp_action", "upsert")
                try:
                    if action == "delete":
                        target = (user_input.get("mcp_delete_name") or "").strip()
                        if not target:
                            errors["mcp_delete_name"] = "mcp_name_required"
                        else:
                            await client.delete_mcp_server(target)
                    else:
                        name = (user_input.get("mcp_name") or "").strip()
                        url = (user_input.get("mcp_url") or "").strip()
                        if not name:
                            errors["mcp_name"] = "mcp_name_required"
                        elif not url:
                            errors["mcp_url"] = "invalid_url"
                        else:
                            await client.upsert_mcp_server(
                                name=name,
                                url=url,
                                bearer_token=user_input.get("mcp_bearer_token") or "",
                                optional=bool(user_input.get("mcp_optional", True)),
                            )
                except HubAuthError:
                    errors["base"] = "invalid_auth"
                except HubClientError:
                    errors["base"] = "mcp_request_failed"
                else:
                    if not errors:
                        return self.async_create_entry(title="", data=dict(self.config_entry.options))

            servers: list[dict[str, Any]] = []
            try:
                servers = await client.list_mcp_servers(refresh=True)
            except HubClientError:
                errors.setdefault("base", "cannot_connect")

            summary_lines = []
            deletable: list[str] = []
            for srv in servers:
                status = "connected" if srv.get("connected") else f"offline ({srv.get('error', 'error')})"
                tools = ", ".join(srv.get("tools") or []) or "none"
                summary_lines.append(f"- {srv.get('name')} [{srv.get('source')}]: {srv.get('url')} ({status}; tools: {tools})")
                if srv.get("source") == "integration" and srv.get("name"):
                    deletable.append(str(srv["name"]))
            summary = "\n".join(summary_lines) if summary_lines else "(none)"

            action_options = ["upsert", "delete"] if deletable else ["upsert"]
            schema_fields: dict[Any, Any] = {
                vol.Required("mcp_action", default=(user_input or {}).get("mcp_action", "upsert")): SelectSelector(
                    SelectSelectorConfig(options=action_options, translation_key="mcp_action")
                ),
                vol.Optional("mcp_name"): str,
                vol.Optional("mcp_url"): str,
                vol.Optional("mcp_bearer_token"): TextSelector(TextSelectorConfig(type=TextSelectorType.PASSWORD)),
                vol.Optional("mcp_optional", default=True): bool,
            }
            if deletable:
                schema_fields[vol.Optional("mcp_delete_name")] = SelectSelector(
                    SelectSelectorConfig(options=deletable)
                )
            return self.async_show_form(
                step_id="mcp_servers",
                data_schema=self.add_suggested_values_to_schema(vol.Schema(schema_fields), user_input or {}),
                errors=errors,
                description_placeholders={"servers_summary": summary},
            )

        async def async_step_collector(self, user_input: dict[str, Any] | None = None) -> ConfigFlowResult:
            options = self.config_entry.options
            if user_input is not None:
                if not user_input[CONF_ENABLED]:
                    return self.async_create_entry(title="", data={**options, CONF_ENABLED: False})
                self._backend = user_input[CONF_BACKEND]
                self._token = options.get(CONF_INGEST_TOKEN) or token_urlsafe(32)
                return await self.async_step_storage()

            schema = vol.Schema({
                vol.Required(CONF_ENABLED, default=options.get(CONF_ENABLED, DEFAULT_ENABLED)): bool,
                vol.Required(CONF_BACKEND, default=options.get(CONF_BACKEND, "local")): SelectSelector(
                    SelectSelectorConfig(options=list(BACKENDS), translation_key=CONF_BACKEND)
                ),
            })
            return self.async_show_form(step_id="collector", data_schema=schema)

        async def async_step_storage(self, user_input: dict[str, Any] | None = None) -> ConfigFlowResult:
            options = self.config_entry.options
            errors = {}
            if user_input is not None:
                config = {
                    **user_input,
                    CONF_ENABLED: True,
                    CONF_BACKEND: self._backend,
                    CONF_INGEST_TOKEN: self._token,
                }
                try:
                    backend = build_backend(config, async_get_clientsession(self.hass))
                    await backend.async_test_connection()
                except MissingSmbDependency:
                    errors["base"] = "missing_smb_dependency"
                except StorageError:
                    errors["base"] = "cannot_write_storage"
                else:
                    return self.async_create_entry(title="", data=config)
            password = TextSelector(TextSelectorConfig(type=TextSelectorType.PASSWORD))
            if self._backend == "local":
                schema = vol.Schema({vol.Required(CONF_PATH, default=DEFAULT_LOCAL_PATH): str})
            elif self._backend == "webdav":
                schema = vol.Schema({
                    vol.Required(CONF_URL): str,
                    vol.Optional(CONF_USERNAME): str,
                    vol.Optional(CONF_PASSWORD): password,
                })
            else:
                schema = vol.Schema({
                    vol.Required(CONF_HOST): str,
                    vol.Required(CONF_SHARE): str,
                    vol.Optional(CONF_PATH): str,
                    vol.Required(CONF_PORT, default=DEFAULT_SMB_PORT): vol.All(int, vol.Range(min=1, max=65535)),
                    vol.Required(CONF_ENCRYPT, default=True): bool,
                    vol.Required(CONF_USERNAME): str,
                    vol.Required(CONF_PASSWORD): password,
                })
            previous = options if options.get(CONF_BACKEND) == self._backend else {}
            return self.async_show_form(
                step_id="storage",
                data_schema=self.add_suggested_values_to_schema(schema, user_input or previous),
                errors=errors,
                description_placeholders={"upload_path": UPLOAD_API_PATH, "ingest_token": self._token},
            )
