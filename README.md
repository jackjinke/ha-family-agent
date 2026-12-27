<p align="center"><img src="./custom_components/ha_family_agent/brand/icon@2x.png" width="144" alt="HA Family Agent icon"></p>

# HA Family Agent

[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](./LICENSE)

English | [简体中文](./README.zh-CN.md)

**HA Family Agent** is an open-source, end-to-end **household voice AI assistant** for **Home Assistant**: a lightweight Go hub, a thin HA integration, ESP32-S3 node firmware, a Linux satellite, and a wake-word training toolkit. It turns multiple voice nodes across a home into a coordinated **Household** AI assistant—combining Home Assistant's deterministic device control and safety guards with multi-room proximity wake, multi-member privacy isolation, scoped memory, proactive schedules/announcements, and low-latency streaming dialogue.

> **Project Status**: Implemented and verified with offline end-to-end tests across all four pillars: Go Hub (`go test -race ./...` and dual-arch `CGO_ENABLED=0` builds), thin HACS Integration (`pytest`), generic Waveshare ESP32-S3 ESPHome Firmware with encrypted OTA & `nodelink` (`esphome config`), and recipe-driven `wakeword/` Toolkit (`pytest`).

---

## Why HA Family Agent?

- **Built for constrained 24/7 HAOS VMs**: Runs as a single precompiled Go binary (~20–45 MB RAM) backed by one SQLite WAL file—zero local GPU, zero Redis/Postgres/vector-DB containers, zero compilation on Home Assistant OS.
- **Multi-node rooms & proximity wake**: Supports multiple **Nodes** inside large open spaces (such as a living/dining room) grouped into an **Acoustic Group**, electing the single **Node** with the strongest speech SNR above local noise floor (typically nearest the speaker).
- **Multi-member & open-wake friendly**: Supports extensible **Member** rosters (`adult`, `senior`, `child`) with tailored pacing, tool permissions, and isolated personal memory—while ensuring **Unenrolled** voices can always wake and interact safely under shared **Household** scope.
- **Fail-closed Home Assistant safety & exposure**: `ha-policy.yaml` is the single source of truth for both entity visibility (`exposed_domains`, `exposed_entities`, `denied_entities`) and device actuation—denying sensitive domains (`lock`, `cover`, `camera`, `alarm_control_panel`, `hassio`, `update`) by default, enforcing service parameter invariants, and mapping approved safe interlock scripts without relying on Home Assistant Assist.
- **Natural low-latency voice UX**: Uses OpenAI's **Responses API** (`/v1/responses`) streaming loop with static KV-cacheable instructions, Go `text/template` household context + Turn-2+ state deltas, streaming TTS, latency-class tool feedback (`fast` mutations stay silent, `slow` MCP tools pulse `thinking_pulse`) with trailing placeholder suppression, and zero-network ESP32 Flash earcons (`thinking`, `thinking_pulse`, `turn_error`, `wake_ack`) plus a 1 s `CLAIMING` pre-buffer.
- **Closed-loop wake-word & encrypted firmware workflow**: Ships generic Waveshare ESP32-S3 ESPHome firmware using built-in Noise-encrypted OTA (plus optional zero-eFuse RSA-3072 signature verification and dual-slot `safe_mode` rollback), an opt-in diagnostic audio/interaction collector, and a recipe-driven `microWakeWord` training and physical hardware-in-the-loop (HIL) evaluation toolkit.

---

**Wake and identity are separate.** An optional multi-head detector can recognize varied pronunciations without deciding who is speaking. The hub can verify the wake phrase and command locally; a verified Member gets their own context and personal reminders on their bound phone. A change of speaker cannot finish a pending personal instruction. See [setup and verification](docs/DEPLOYMENT.md#member-profiles-and-private-reminders) and the [design decision](docs/adr/0004-wake-evidence-and-personal-delivery.md). The optional speaker helper and model are not included in the default runtime.

A `nodelink` satellite can also [match up to 12 approved pronunciations](firmware/README.md#personal-wake-matching-optional) alongside a single scalar model without a second neural network, and optionally pair with the persistent `--daemon` ONNX helper for low-latency voiceprints and Stage 2 offline ASR wake verification (`wake_verify`) during candidate wakes or ambient media playback. Keep models, banks, and compiled images private.

## Architecture at a Glance

```mermaid
flowchart LR
    Nodes["ESP32-S3 Nodes\n(Multi-Room / Acoustic Groups)"] <-->|"nodelink TLS/mTLS (:8443)\n(Turns, Announcements, Wake Uploads)"| Hub["Go HA Add-on\n(node / identity / memory /\nscheduler / brain / tools / collector)"]
    Bridge["HACS Integration\n(Auth WS API + MCP Options)"] <-->|"hubapi HTTP (:8099)"| Hub
    Hub <-->|"Supervisor API (<2ms)"| HA["Home Assistant Core\n(Devices, Areas, Sensors, Notify)"]
    Hub <--> AI["Responses API LLM\n+ MiMo / Streaming Speech\n+ Optional MCP Tools"]
    Hub --- DB[("Single SQLite WAL\n/data/family_agent.db")]
```

---

## Repository Structure (Four Pillars, One Repo)

One repository simultaneously serves **HAOS Supervisor** (`repository.yaml`), **HACS** (`hacs.json`), **ESPHome remote packages**, and the standalone **wake-word toolkit**:

| Pillar | Path | Purpose | Runtime |
|---|---|---|---|
| **Family Agent Hub** | `family_agent/` | Go Home Assistant Local Add-on: 6 deep core modules, declarative `haguard`, SQLite L0–L3 memory, scheduler, Responses API loop, and embedded HA Ingress UI | Prebuilt multi-arch Go container on HAOS (~25–45 MB RAM) |
| **HA Integration** | `custom_components/ha_family_agent/` | Zero-dependency, non-Assist companion: authenticated HA WebSocket commands (`ws_api.py`) and runtime MCP options flow | Home Assistant Core (Python) |
| **Satellite Firmware** | `firmware/` | Parameterized ESPHome board packages (Waveshare ESP32-S3-AUDIO-Board, Home Assistant Voice PE, and Seeed ReSpeaker XVF3800 + XIAO ESP32-S3) and C++ external components (`wake_audio_upload`, `proximity_wake`, `wake_heads`) | ESP32-S3 (`ESPHome`) |
| **Linux Satellite** | `linux_satellite/` | Native Go + TFLite Micro `nodelink` voice satellite for Linux hosts and rooted smart speakers (Sonos Beam Gen2 S31 stock-OS coexistence with 5-driver `libsveafe` AEC/MCWF, chunked WAV `AudioClip` streaming/ducking/barge-in, and hub SSH recovery) | Linux (`aarch64` / `amd64`) |
| **Wake-Word Toolkit** | `wakeword/` | Recipe-driven multi-persona TTS synthesis, streaming INT8 `microWakeWord` training, validation-only calibration, and fail-closed physical HIL evaluation/soak bench | Dev workstation (`uv` Python) |

## Deployment Model (Public Engine + Private Config)

The HAOS Add-on (`family_agent/config.yaml`, `Dockerfile`) and thin HACS integration (`custom_components/ha_family_agent/`) are ready for deployment and local testing.
Keep this repository completely generic and household-agnostic. Deploy your own home by providing declarative configuration (via HAOS Add-on `/data/options.json` + the dedicated `addon_config:ro` mount, or from a separate private homelab repository referencing a pinned release tag):

1. **Install the Add-on**: Add `https://github.com/jackjinke/ha-family-agent` as a custom Add-on repository in Home Assistant Settings → Add-ons, install **HA Family Agent** (pulls the version-matched prebuilt `ghcr.io` image via `image:`; no compilation on HAOS), and supply your `hub.yaml`, `nodes.yaml`, `members.yaml`, `ha-policy.yaml`, and optional `prompt.tmpl` / `state.tmpl` (see [`family_agent/examples/`](./family_agent/examples/)).
2. **Install the HACS Integration**: Add the same repository URL in HACS, install **HA Family Agent**, and configure the local Add-on connection (for authenticated WS profile/enrollment commands and optional runtime MCP servers).

3. **Configure Entity Exposure & Node Areas**: Declare `exposed_domains` / `exposed_entities` (and optional `denied_entities`) in `ha-policy.yaml` (no Assist pipeline setup is required), and assign each ESPHome node device to its Home Assistant **Area** (tracked dynamically by the Hub via ESPHome's native `api:`).
4. **Flash `nodelink` Satellites & Optional Custom Wake Word**: Use `wakeword/` on a Linux workstation with your own private `recipe.yaml` to train, calibrate, and physically HIL-verify a custom wake word (keeping all recordings and `.tflite` weights private), and flash `firmware/` (`hub_*` substitutions) for multi-node proximity wake, proactive announcements with relative volume attenuation, built-in Flash audio cues, and Noise-encrypted OTA.


See [`docs/DEPLOYMENT.md`](./docs/DEPLOYMENT.md) for the complete end-to-end deployment guide and neutral placeholder replacement table.
---

## Documentation Map

- [`docs/DEPLOYMENT.md`](./docs/DEPLOYMENT.md) — End-to-end deployment walkthrough (PKI, Add-on, HACS + MCP UI, HA Areas, ESPHome Flash cues/OTA) and neutral placeholder replacement table.
- [`DESIGN.md`](./DESIGN.md) — Complete engineering architecture: 6 deep modules, Go interfaces, 4 real seams, SQLite WAL+FTS5 DDL, multi-node proximity Wake Arbitration, Responses API + Placeholder loop, declarative `haguard` policy engine, collector schema, and phased roadmap.
- [`GLOSSARY.md`](./GLOSSARY.md) — Canonical domain terminology used across code, schemas, and documentation.
- [`AGENTS.md`](./AGENTS.md) — Concise, always-loaded engineering invariants, documentation sync rules, and verification gates for coding agents.
- [`docs/adr/`](./docs/adr/) — Architectural Decision Records explaining settled trade-offs (Go Add-on split, single-repo layout, stateless Responses API).
- [`family_agent/examples/`](./family_agent/examples/) — Ready-to-copy neutral configuration examples for a multi-room, multi-generation household.

---

## Verification

Run all verification gates from the repository root:

```sh
uv run --with pyyaml ./scripts/check-public-hygiene.sh
(cd family_agent && go vet ./... && go test -race ./...)
(cd linux_satellite && go vet ./... && go test -race ./...)
uv run --with pytest --with aiohttp --with pyyaml pytest -v custom_components/ha_family_agent/tests/
(cd wakeword && PYTHONPATH=src uv run --with pytest --with pyyaml pytest -v tests/)
```

---

## License

Licensed under the [Apache License, Version 2.0](./LICENSE).
