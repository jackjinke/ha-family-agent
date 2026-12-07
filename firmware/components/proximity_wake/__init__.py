"""ESPHome direct_ws node with LAN CA verification and half-duplex audio."""

from urllib.parse import parse_qsl, quote, urlsplit

from esphome import automation
import esphome.codegen as cg
import esphome.config_validation as cv
from esphome.components import esp32, microphone, speaker
from esphome.const import CONF_ID, CONF_MICROPHONE, CONF_SPEAKER, CONF_URL
from esphome.core import CORE

DEPENDENCIES = ["esp32", "network", "microphone", "speaker", "psram"]
AUTO_LOAD = ["json"]

CONF_CA_CERTIFICATE_PATH = "ca_certificate_path"
CONF_CLIENT_CERT_PATH = "client_cert_path"
CONF_CLIENT_KEY_PATH = "client_key_path"
CONF_TOKEN = "token"
CONF_NODE_ID = "node_id"
CONF_FIRMWARE_VERSION = "firmware_version"
CONF_LANGUAGE = "language"

EVENTS = (
    "on_wake_grant",
    "on_ready",
    "on_wake_yield",
    "on_capture_end",
    "on_playback_start",
    "on_playback_stop",
    "on_turn_idle",
)

ns = cg.esphome_ns.namespace("proximity_wake")
ProximityWake = ns.class_("ProximityWake", cg.Component)


def _validate_transport(config):
    url, token = config[CONF_URL], config[CONF_TOKEN]
    has_client_cert = bool(config[CONF_CLIENT_CERT_PATH])
    if has_client_cert != bool(config[CONF_CLIENT_KEY_PATH]):
        raise cv.Invalid("Set client_cert_path and client_key_path together")
    if not url:
        return config
    if not token and not has_client_cert:
        raise cv.Invalid("Set a bearer token or mutual TLS client credentials", [CONF_TOKEN])
    try:
        endpoint = urlsplit(url)
        endpoint.port  # Validate explicit ports too.
    except ValueError as err:
        raise cv.Invalid(f"Invalid direct WebSocket URL: {err}", [CONF_URL]) from err
    if (
        endpoint.scheme != "wss"
        or not endpoint.hostname
        or endpoint.username is not None
        or endpoint.fragment
    ):
        raise cv.Invalid("Expected an authenticated wss:// endpoint", [CONF_URL])
    if any(ord(char) < 33 or ord(char) > 126 for char in token):
        raise cv.Invalid("Bearer token must contain only visible ASCII", [CONF_TOKEN])
    if not config[CONF_CA_CERTIFICATE_PATH]:
        raise cv.Invalid("A LAN CA certificate is required for direct_ws", [CONF_CA_CERTIFICATE_PATH])
    node_id = config[CONF_NODE_ID] or CORE.name
    query_nodes = [value for key, value in parse_qsl(endpoint.query, keep_blank_values=True) if key == "node_id"]
    if query_nodes and query_nodes != [node_id]:
        raise cv.Invalid("URL node_id must match the configured node_id", [CONF_URL])
    if not query_nodes:
        separator = "&" if endpoint.query else "?"
        config[CONF_URL] = endpoint.geturl() + separator + "node_id=" + quote(node_id, safe="")
    return config


CONFIG_SCHEMA = cv.All(
    cv.Schema(
        {
            cv.GenerateID(): cv.declare_id(ProximityWake),
            cv.Required(CONF_MICROPHONE): cv.use_id(microphone.Microphone),
            cv.Required(CONF_SPEAKER): cv.use_id(speaker.Speaker),
            cv.Optional(CONF_URL, default=""): cv.string_strict,
            cv.Optional(CONF_TOKEN, default=""): cv.string_strict,
            cv.Optional(CONF_NODE_ID, default=""): cv.string_strict,
            cv.Optional(CONF_CA_CERTIFICATE_PATH, default=""): cv.Any(cv.one_of(""), cv.file_),
            cv.Optional(CONF_CLIENT_CERT_PATH, default=""): cv.Any(cv.one_of(""), cv.file_),
            cv.Optional(CONF_CLIENT_KEY_PATH, default=""): cv.Any(cv.one_of(""), cv.file_),
            cv.Optional(CONF_FIRMWARE_VERSION, default=""): cv.string_strict,
            cv.Optional(CONF_LANGUAGE, default="en"): cv.string_strict,
            **{cv.Optional(event): automation.validate_automation(single=True) for event in EVENTS},
        }
    ).extend(cv.COMPONENT_SCHEMA),
    cv.only_with_framework("esp-idf"),
    _validate_transport,
)


async def to_code(config):
    var = cg.new_Pvariable(config[CONF_ID])
    await cg.register_component(var, config)
    for event in EVENTS:
        if event in config:
            await automation.build_automation(getattr(var, f"get_{event}_trigger")(), [], config[event])

    if not config[CONF_URL]:
        return
    cg.add_define("USE_PROXIMITY_WAKE_WS")
    esp32.add_idf_component(name="espressif/esp_websocket_client", ref="1.6.1")
    esp32.request_tls()
    esp32.include_builtin_idf_component("tcp_transport")
    esp32.add_idf_sdkconfig_option("CONFIG_WS_TRANSPORT", True)
    cg.add(var.set_microphone(await cg.get_variable(config[CONF_MICROPHONE])))
    cg.add(var.set_speaker(await cg.get_variable(config[CONF_SPEAKER])))
    cg.add(var.set_url(config[CONF_URL]))
    cg.add(var.set_token(config[CONF_TOKEN]))
    cg.add(var.set_node_id(config[CONF_NODE_ID] or CORE.name))
    cg.add(var.set_ca_certificate(config[CONF_CA_CERTIFICATE_PATH].read_text(encoding="utf-8")))
    if client_cert := config[CONF_CLIENT_CERT_PATH]:
        cg.add(var.set_client_credentials(
            client_cert.read_text(encoding="utf-8"),
            config[CONF_CLIENT_KEY_PATH].read_text(encoding="utf-8"),
        ))
    cg.add(var.set_firmware_version(config[CONF_FIRMWARE_VERSION]))
    cg.add(var.set_language(config[CONF_LANGUAGE]))
