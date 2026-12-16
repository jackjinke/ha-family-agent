"""ESPHome direct_ws node with LAN CA verification and half-duplex audio."""

import math
from pathlib import Path
import re
import struct
from urllib.parse import parse_qsl, quote, urlsplit
import wave

from esphome import automation
import esphome.codegen as cg
import esphome.config_validation as cv
from esphome.components import esp32, microphone, speaker
from esphome.const import CONF_ID, CONF_MICROPHONE, CONF_SPEAKER, CONF_URL
from esphome.core import CORE
from esphome.helpers import write_file_if_changed
DEPENDENCIES = ["esp32", "network", "microphone", "speaker", "psram"]
AUTO_LOAD = ["json"]

CONF_CA_CERTIFICATE_PATH = "ca_certificate_path"
CONF_CLIENT_CERT_PATH = "client_cert_path"
CONF_CLIENT_KEY_PATH = "client_key_path"
CONF_TOKEN = "token"
CONF_NODE_ID = "node_id"
CONF_FIRMWARE_VERSION = "firmware_version"
CONF_LANGUAGE = "language"
CONF_CUES = "cues"
CONF_WAKE_PROBE = "wake_probe"

SAMPLE_RATE = 16000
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
        if config[CONF_WAKE_PROBE]:
            raise cv.Invalid("Wake probes require direct_ws", [CONF_WAKE_PROBE])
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
            cv.Optional(CONF_CUES, default={}): cv.Schema({cv.string_strict: cv.file_}),
            cv.Optional(CONF_WAKE_PROBE, default=False): cv.boolean,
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
    if config[CONF_WAKE_PROBE]:
        cg.add_define("USE_PROXIMITY_WAKE_PROBE")

    cues = _build_local_cues(config.get(CONF_CUES) or {})
    _emit_cues_header(cues)
    cg.add_global(cg.RawStatement('#include "proximity_cues_data.h"'))
    for name, sym, pcm in cues:
        cg.add(var.add_local_cue(name, cg.RawExpression(sym), len(pcm)))


def _synth_two_note_chime(notes, duration_ms, peak=0.22):
    """Synthesize a soft, zero-click 16 kHz mono PCM16 marimba/drop earcon."""
    total = int(SAMPLE_RATE * duration_ms / 1000)
    buf = [0.0] * total
    for start_ms, freq, tau_ms, gain in notes:
        start = int(SAMPLE_RATE * start_ms / 1000)
        attack = int(SAMPLE_RATE * 0.014)
        tau = SAMPLE_RATE * (tau_ms / 1000.0)
        for i in range(start, total):
            t = i - start
            env = math.exp(-t / tau)
            if t < attack:
                env *= 0.5 * (1.0 - math.cos(math.pi * t / attack))
            phase = 2.0 * math.pi * freq * (t / SAMPLE_RATE)
            sample = math.sin(phase) + 0.08 * math.sin(2.0 * phase)
            buf[i] += gain * env * sample
    fade_out = min(int(SAMPLE_RATE * 0.020), total)
    for k in range(fade_out):
        buf[total - 1 - k] *= 0.5 * (1.0 - math.cos(math.pi * k / fade_out))
    max_abs = max((abs(x) for x in buf), default=1.0) or 1.0
    scale = (peak * 32767.0) / max_abs
    return struct.pack(f"<{total}h", *(max(-32767, min(32767, int(round(x * scale)))) for x in buf))


def _load_wav_pcm16(path: Path) -> bytes:
    with wave.open(str(path), "rb") as wf:
        ch = wf.getnchannels()
        sw = wf.getsampwidth()
        sr = wf.getframerate()
        frames = wf.readframes(wf.getnframes())
    if sw != 2:
        raise cv.Invalid(f"Cue WAV {path} must be 16-bit PCM (got {sw * 8}-bit)")
    samples = struct.unpack(f"<{len(frames) // 2}h", frames)
    if ch > 1:
        samples = [sum(samples[i : i + ch]) // ch for i in range(0, len(samples) - ch + 1, ch)]
    else:
        samples = list(samples)
    if sr != SAMPLE_RATE and len(samples) > 1:
        out_len = max(1, int(round(len(samples) * SAMPLE_RATE / sr)))
        resampled = []
        ratio = (len(samples) - 1) / max(1, out_len - 1)
        for i in range(out_len):
            pos = i * ratio
            idx = int(pos)
            frac = pos - idx
            s0 = samples[idx]
            s1 = samples[min(idx + 1, len(samples) - 1)]
            resampled.append(int(round(s0 + (s1 - s0) * frac)))
        samples = resampled
    # Trim dead leading/trailing silence (< -48 dBFS) while preserving a 20 ms cushion.
    win = 160  # 10 ms
    thresh = 32768.0 * (10.0 ** (-48.0 / 20.0))
    active = []
    for i in range(0, len(samples), win):
        chunk = samples[i : i + win]
        if chunk and math.sqrt(sum(s * s for s in chunk) / len(chunk)) >= thresh:
            active.append(i)
    if active:
        pad = 320  # 20 ms
        lo = max(0, active[0] - pad)
        hi = min(len(samples), active[-1] + win + pad)
        samples = samples[lo:hi]
    fade = min(80, len(samples) // 4)  # 5 ms de-click edge ramp
    for k in range(fade):
        w = k / float(fade)
        samples[k] = int(round(samples[k] * w))
        samples[len(samples) - 1 - k] = int(round(samples[len(samples) - 1 - k] * w))
    return struct.pack(f"<{len(samples)}h", *(max(-32767, min(32767, s)) for s in samples))


def _build_local_cues(user_cues: dict):
    # Built-in open-source non-verbal earcons: warm pentatonic drops in Flash .rodata.
    pcm_map = {
        "thinking": _synth_two_note_chime(
            [(0, 440.00, 75.0, 0.85), (105, 523.25, 95.0, 0.95)],
            duration_ms=300,
            peak=0.15,
        ),
        "thinking_pulse": _synth_two_note_chime(
            [(0, 440.00, 60.0, 1.00)],
            duration_ms=160,
            peak=0.10,
        ),
        "turn_error": _synth_two_note_chime(
            [(0, 392.00, 75.0, 0.90), (110, 311.13, 100.0, 0.95)],
            duration_ms=300,
            peak=0.16,
        ),
        "wake_ack": _synth_two_note_chime(
            [(0, 440.00, 55.0, 0.85), (75, 659.25, 75.0, 0.95)],
            duration_ms=220,
            peak=0.18,
        ),
    }
    for name, wav_path in user_cues.items():
        pcm_map[name] = _load_wav_pcm16(Path(wav_path))
    out = []
    for name in sorted(pcm_map):
        safe = re.sub(r"[^a-zA-Z0-9_]", "_", name)
        out.append((name, f"PROXIMITY_CUE_{safe.upper()}_PCM", pcm_map[name]))
    return out


def _emit_cues_header(cues):
    lines = ["#pragma once", "#include <cstddef>", "#include <cstdint>", ""]
    for _name, sym, pcm in cues:
        lines.append(f"static const uint8_t {sym}[] = {{")
        for i in range(0, len(pcm), 16):
            chunk = ", ".join(f"0x{b:02x}" for b in pcm[i : i + 16])
            lines.append(f"  {chunk},")
        lines.append("};")
        lines.append("")
    header_path = Path(CORE.relative_build_path("src/proximity_cues_data.h"))
    write_file_if_changed(header_path, "\n".join(lines))
