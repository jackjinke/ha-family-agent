"""ESPHome local component: PSRAM wake pre-roll ring buffer and post-idle HTTP uploader."""

from __future__ import annotations

import esphome.codegen as cg
import esphome.config_validation as cv
from esphome.components import esp32
from esphome.const import CONF_ID, CONF_URL
from esphome.core import CORE

DEPENDENCIES = ["esp32", "network", "psram"]

CONF_TOKEN = "token"
CONF_CA_CERTIFICATE_PATH = "ca_certificate_path"
CONF_CLIENT_CERT_PATH = "client_cert_path"
CONF_CLIENT_KEY_PATH = "client_key_path"
CONF_DEVICE_ID = "device_id"
CONF_BOARD_MODEL = "board_model"
CONF_FIRMWARE_VERSION = "firmware_version"
CONF_PRE_ROLL_MS = "pre_roll_ms"
CONF_TAIL_MS = "tail_ms"
CONF_NEAR_MISS_PRE_ROLL_MS = "near_miss_pre_roll_ms"
CONF_NEAR_MISS_HOLDOFF_MS = "near_miss_holdoff_ms"
CONF_NEAR_MISS_COOLDOWN_MS = "near_miss_cooldown_ms"
CONF_NEAR_MISS_ENABLED = "near_miss_enabled"
CONF_SAMPLE_RATE = "sample_rate"
CONF_ENABLED = "enabled"

wake_audio_upload_ns = cg.esphome_ns.namespace("wake_audio_upload")
WakeAudioUpload = wake_audio_upload_ns.class_("WakeAudioUpload", cg.Component)

def _validate_credentials(config):
    if bool(config[CONF_CLIENT_CERT_PATH]) != bool(config[CONF_CLIENT_KEY_PATH]):
        raise cv.Invalid("Set client_cert_path and client_key_path together")
    return config


CONFIG_SCHEMA = cv.All(
    cv.Schema(
        {
            cv.GenerateID(): cv.declare_id(WakeAudioUpload),
            cv.Optional(CONF_URL, default=""): cv.string,
            cv.Optional(CONF_TOKEN, default=""): cv.string,
            cv.Optional(CONF_CA_CERTIFICATE_PATH, default=""): cv.Any(cv.one_of(""), cv.file_),
            cv.Optional(CONF_CLIENT_CERT_PATH, default=""): cv.Any(cv.one_of(""), cv.file_),
            cv.Optional(CONF_CLIENT_KEY_PATH, default=""): cv.Any(cv.one_of(""), cv.file_),
            cv.Optional(CONF_DEVICE_ID, default=""): cv.string,
            cv.Optional(CONF_BOARD_MODEL, default=""): cv.string,
            cv.Optional(CONF_FIRMWARE_VERSION, default=""): cv.string,
            cv.Optional(CONF_PRE_ROLL_MS, default=20000): cv.int_range(min=1000, max=30000),
            cv.Optional(CONF_TAIL_MS, default=200): cv.int_range(min=0, max=2000),
            cv.Optional(CONF_NEAR_MISS_PRE_ROLL_MS, default=8000): cv.int_range(min=1000, max=20000),
            cv.Optional(CONF_NEAR_MISS_HOLDOFF_MS, default=1500): cv.int_range(min=300, max=5000),
            cv.Optional(CONF_NEAR_MISS_COOLDOWN_MS, default=25000): cv.int_range(min=5000, max=300000),
            cv.Optional(CONF_NEAR_MISS_ENABLED, default=True): cv.boolean,
            cv.Optional(CONF_SAMPLE_RATE, default=16000): cv.int_range(min=8000, max=48000),
            cv.Optional(CONF_ENABLED, default=True): cv.boolean,
        }
    ).extend(cv.COMPONENT_SCHEMA),
    _validate_credentials,
)


async def to_code(config):
    var = cg.new_Pvariable(config[CONF_ID])
    await cg.register_component(var, config)

    device_id = config[CONF_DEVICE_ID] or CORE.name
    cg.add(var.set_url(config[CONF_URL]))
    cg.add(var.set_token(config[CONF_TOKEN]))
    if config[CONF_URL]:
        if path := config[CONF_CA_CERTIFICATE_PATH]:
            cg.add(var.set_ca_certificate(path.read_text(encoding="utf-8")))
            if config[CONF_URL].startswith("https://"):
                esp32.request_tls()
        elif config[CONF_URL].startswith("https://") and (config[CONF_TOKEN] or config[CONF_CLIENT_CERT_PATH]):
            esp32.require_certificate_bundle()
        if client_cert := config[CONF_CLIENT_CERT_PATH]:
            cg.add(var.set_client_credentials(
                client_cert.read_text(encoding="utf-8"),
                config[CONF_CLIENT_KEY_PATH].read_text(encoding="utf-8"),
            ))
            esp32.request_tls()

    esp32.request_http_client()

    cg.add(var.set_device_id(device_id))
    cg.add(var.set_board_model(config[CONF_BOARD_MODEL]))
    cg.add(var.set_firmware_version(config[CONF_FIRMWARE_VERSION]))
    cg.add(var.set_pre_roll_ms(config[CONF_PRE_ROLL_MS]))
    cg.add(var.set_tail_ms(config[CONF_TAIL_MS]))
    cg.add(var.set_near_miss_pre_roll_ms(config[CONF_NEAR_MISS_PRE_ROLL_MS]))
    cg.add(var.set_near_miss_holdoff_ms(config[CONF_NEAR_MISS_HOLDOFF_MS]))
    cg.add(var.set_near_miss_cooldown_ms(config[CONF_NEAR_MISS_COOLDOWN_MS]))
    cg.add(var.set_near_miss_enabled(config[CONF_NEAR_MISS_ENABLED]))
    cg.add(var.set_sample_rate(config[CONF_SAMPLE_RATE]))
    cg.add(var.set_enabled(config[CONF_ENABLED]))
