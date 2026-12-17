"""Constants for the HA Family Agent bridge."""

DOMAIN = "ha_family_agent"
NAME = "HA Family Agent"
PLATFORMS: tuple[str, ...] = ()
DEFAULT_HUB_URL = "http://local-ha-family-agent:8099"
DEFAULT_REQUEST_TIMEOUT = 120


CONF_HUB_URL = "hub_url"
CONF_API_TOKEN = "api_token"
CONF_REQUEST_TIMEOUT = "request_timeout"
