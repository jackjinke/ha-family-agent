"""ESPHome nodelink node with LAN CA verification and half-duplex audio."""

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
CONF_BOARD_MODEL = "board_model"
CONF_FIRMWARE_VERSION = "firmware_version"
CONF_LANGUAGE = "language"
CONF_CUES = "cues"
CONF_WAKE_PROBE = "wake_probe"
CONF_FULL_DUPLEX = "full_duplex"


SAMPLE_RATE = 16000
EVENTS = (
    "on_wake_grant",
    "on_ready",
    "on_wake_yield",
    "on_capture_end",
    "on_announce_start",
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
        raise cv.Invalid("A wss:// hub URL is required for nodelink", [CONF_URL])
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
        raise cv.Invalid("A LAN CA certificate is required for nodelink", [CONF_CA_CERTIFICATE_PATH])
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
            cv.Required(CONF_URL): cv.string_strict,
            cv.Optional(CONF_TOKEN, default=""): cv.string_strict,
            cv.Optional(CONF_NODE_ID, default=""): cv.string_strict,
            cv.Optional(CONF_BOARD_MODEL, default=""): cv.string_strict,
            cv.Optional(CONF_CA_CERTIFICATE_PATH, default=""): cv.Any(cv.one_of(""), cv.file_),
            cv.Optional(CONF_CLIENT_CERT_PATH, default=""): cv.Any(cv.one_of(""), cv.file_),
            cv.Optional(CONF_CLIENT_KEY_PATH, default=""): cv.Any(cv.one_of(""), cv.file_),
            cv.Optional(CONF_FIRMWARE_VERSION, default=""): cv.string_strict,
            cv.Optional(CONF_LANGUAGE, default="en"): cv.string_strict,
            cv.Optional(CONF_CUES, default={}): cv.Schema({cv.string_strict: cv.file_}),
            cv.Optional(CONF_WAKE_PROBE, default=False): cv.boolean,
            cv.Optional(CONF_FULL_DUPLEX, default=False): cv.boolean,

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
    cg.add(var.set_board_model(config[CONF_BOARD_MODEL]))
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
    if config[CONF_FULL_DUPLEX]:
        cg.add(var.set_full_duplex(True))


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


def _biquad(samples: list[float], fc: float, highpass: bool = False, q: float = 0.65) -> list[float]:
    w0 = 2.0 * math.pi * fc / SAMPLE_RATE
    cw, sw = math.cos(w0), math.sin(w0)
    alpha = sw / (2.0 * q)
    if highpass:
        b0, b1, b2 = (1.0 + cw) * 0.5, -(1.0 + cw), (1.0 + cw) * 0.5
    else:
        b0, b1, b2 = (1.0 - cw) * 0.5, 1.0 - cw, (1.0 - cw) * 0.5
    inv_a0 = 1.0 / (1.0 + alpha)
    b0 *= inv_a0
    b1 *= inv_a0
    b2 *= inv_a0
    a1 = (-2.0 * cw) * inv_a0
    a2 = (1.0 - alpha) * inv_a0
    out = [0.0] * len(samples)
    x1 = x2 = y1 = y2 = 0.0
    for i, xi in enumerate(samples):
        yi = b0 * xi + b1 * x1 + b2 * x2 - a1 * y1 - a2 * y2
        x2, x1 = x1, xi
        y2, y1 = y1, yi
        out[i] = yi
    return out


def _synth_velvet_sway(
    notes,
    duration_ms: int,
    peak: float,
    *,
    att_ms: float = 36.0,
    tau: float = 0.32,
    lp_hz: float = 980.0,
    wet_mix: float = 0.34,
    floor_gain: float = 0.0,
    fade_in_ms: float = 30.0,
    fade_out_ms: float = 220.0,
    detune_cents: float = 3.5,
    vib_cents: float = 4.0,
) -> bytes:
    """Warm, feathered-attack velvet Rhodes earcon family compiled into Flash .rodata."""
    total = int(SAMPLE_RATE * duration_ms / 1000)
    buf = [0.0] * total
    att_n = max(1, int(SAMPLE_RATE * att_ms / 1000.0))
    r_det = 2.0 ** (detune_cents / 1200.0)
    vib_w = 2.0 * math.pi * 3.2 / SAMPLE_RATE
    vib_scale = vib_cents / 1200.0
    vib_tau = 0.18 * SAMPLE_RATE
    two_pi_sr = 2.0 * math.pi / SAMPLE_RATE
    for start_s, freq, gain in notes:
        i0 = int(SAMPLE_RATE * start_s)
        n = min(int(SAMPLE_RATE * 1.40), total - i0)
        if n <= 0:
            continue
        phase = 0.0
        for k in range(n):
            vib = vib_scale * (1.0 - math.exp(-k / vib_tau)) * math.sin(vib_w * k) if vib_cents else 0.0
            phase += two_pi_sr * freq * (2.0 ** vib)
            att = 0.5 * (1.0 - math.cos(math.pi * k / att_n)) if k < att_n else 1.0
            t = k / float(SAMPLE_RATE)
            e1 = math.exp(-t / tau)
            sig = e1 * (math.sin(phase) + (0.38 * math.sin(phase * r_det + 0.7) if detune_cents else 0.0))
            sig += 0.24 * math.exp(-t / (tau * 0.52)) * math.sin(2.0 * phase)
            sig += 0.04 * math.exp(-t / (tau * 0.22)) * math.sin(3.0 * phase)
            buf[i0 + k] += gain * att * sig
    if floor_gain > 0.0:
        # Faint warm low swell anchoring long phrases on small speakers via its octave overtone.
        w_swell = 2.0 * math.pi / max(1, total)
        w_c3 = two_pi_sr * 130.81
        w_c4 = two_pi_sr * 261.63
        for i in range(total):
            swell = 0.5 - 0.5 * math.cos(w_swell * i)
            buf[i] += floor_gain * (0.20 + 0.80 * swell) * (math.sin(w_c3 * i) + 0.45 * math.sin(w_c4 * i))
    buf = _biquad(buf, lp_hz, highpass=False, q=0.62)
    # Damped short-room diffusion tail.
    wet = [0.0] * total
    for delay_s, g in (
        (0.031, 0.44), (0.053, 0.36), (0.079, 0.29), (0.113, 0.22),
        (0.163, 0.16), (0.227, 0.11), (0.311, 0.07), (0.409, 0.04),
    ):
        d = int(SAMPLE_RATE * delay_s)
        for i in range(d, total):
            wet[i] += g * buf[i - d]
    wet = _biquad(wet, lp_hz + 120.0, highpass=False, q=0.65)
    buf = [b + wet_mix * w for b, w in zip(buf, wet)]
    buf = _biquad(buf, 95.0, highpass=True, q=0.707)
    mean = sum(buf) / max(1, total)
    buf = [x - mean for x in buf]
    fi = min(int(SAMPLE_RATE * fade_in_ms / 1000.0), total // 4)
    fo = min(int(SAMPLE_RATE * fade_out_ms / 1000.0), total // 4)
    for k in range(fi):
        buf[k] *= 0.5 * (1.0 - math.cos(math.pi * k / fi))
    for k in range(fo):
        buf[total - 1 - k] *= 0.5 * (1.0 - math.cos(math.pi * k / fo))
    max_abs = max((abs(x) for x in buf), default=1.0) or 1.0
    inv_norm = 1.0 / math.tanh(1.10)
    scale = peak * 32767.0 * inv_norm
    return struct.pack(
        f"<{total}h",
        *(max(-32767, min(32767, int(round(math.tanh(1.10 * x / max_abs) * scale)))) for x in buf),
    )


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
        "thinking": _synth_velvet_sway(
            [(0.015, 261.63, 0.95), (0.015, 196.00, 0.28)],
            duration_ms=420,
            peak=0.23,
            att_ms=18.0,
            tau=0.130,
            lp_hz=1000.0,
            wet_mix=0.26,
            fade_in_ms=10.0,
            fade_out_ms=120.0,
            vib_cents=0.0,
        ),
        "thinking_pulse": _synth_velvet_sway(
            [(0.06, 220.00, 0.58), (0.27, 261.63, 0.76), (0.49, 329.63, 0.86), (0.73, 293.66, 0.64)],
            duration_ms=1900,
            peak=0.26,
            floor_gain=0.08,
        ),
        "turn_error": _synth_velvet_sway(
            [(0.020, 261.63, 0.78), (0.160, 233.08, 0.86), (0.310, 196.00, 0.92)],
            duration_ms=780,
            peak=0.25,
            att_ms=22.0,
            tau=0.185,
            lp_hz=860.0,
            wet_mix=0.28,
            fade_in_ms=10.0,
            fade_out_ms=170.0,
            vib_cents=2.0,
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
