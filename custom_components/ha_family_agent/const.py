"""Constants for the HA Family Agent bridge."""

DOMAIN = "ha_family_agent"
NAME = "HA Family Agent"
PLATFORMS = ("conversation", "stt", "tts")
DEFAULT_HUB_URL = "http://local-ha-family-agent:8099"
DEFAULT_REQUEST_TIMEOUT = 120
DEFAULT_DENIED_DOMAINS = ("lock", "cover", "camera", "alarm_control_panel", "hassio", "update")
SPEECH_LANGUAGES = ("en", "en-US", "zh-CN")
DEFAULT_PACE = "normal"

CONF_HUB_URL = "hub_url"
CONF_API_TOKEN = "api_token"
CONF_REQUEST_TIMEOUT = "request_timeout"
