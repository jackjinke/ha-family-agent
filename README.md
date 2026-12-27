<p align="center"><img src="./custom_components/ha_family_agent/brand/icon@2x.png" width="144" alt="HA Family Agent icon"></p>

# HA Family Agent

[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](./LICENSE)

English | [简体中文](./README.zh-CN.md)

**HA Family Agent** is an open-source, end-to-end **household voice AI assistant** for **Home Assistant**. It includes everything from the voice nodes in each room to the hub that runs the conversation, plus the tools to train your own wake word.

## Features

- **The right node answers**: place several nodes in one open space, and only the one that hears you best responds.
- **Knows the family**: with optional voice recognition, each member gets private memory and reminders. Guests can still use shared features.
- **Safe by default**: locks, covers, cameras, and alarms are blocked. The assistant sees and controls only what you allow.
- **Lightweight**: one Go binary (~20–45 MB RAM) and one SQLite file. No local GPU, no extra database, nothing compiled on Home Assistant OS.
- **Responsive**: conversation and speech are streamed, and quick actions finish without filler talk.
- **Your own wake word**: train it, calibrate it, and test it on real hardware.

## How It Works

```mermaid
flowchart LR
    Nodes["Voice nodes\n(ESP32-S3 / Linux)"] <--> Hub["Family Agent Hub\n(HA add-on)"]
    Hub <--> HA["Home Assistant"]
    Integration["HA integration"] <--> Hub
    Hub <--> AI["LLM + speech\n+ optional MCP tools"]
```

## What's Included

| Component | What it does | Runs on |
|---|---|---|
| [**Hub**](./family_agent/) | Conversations, memory, schedules, device control, and the admin UI | Home Assistant OS add-on |
| [**HA integration**](./custom_components/ha_family_agent/) | Connects signed-in HA users to the hub and manages MCP tools | Home Assistant Core |
| **Node firmware**<br>[ESP32-S3](./firmware/esp32/) · [Linux](./firmware/linux/) | Turns a device into a voice node.<br>ESP32-S3: Waveshare ESP32-S3-AUDIO-Board, Home Assistant Voice PE, Seeed ReSpeaker XVF3800<br>Linux: standard hosts and rooted speakers such as Sonos Beam Gen2 | ESP32-S3 or Linux |
| [**Wake-word toolkit**](./wakeword/) | Trains, calibrates, and evaluates custom wake words | Linux workstation |

## Getting Started

1. **Install the add-on**: add `https://github.com/jackjinke/ha-family-agent` as an add-on repository in Home Assistant, install **HA Family Agent**, and add your configuration ([examples](./family_agent/examples/)).
2. **Install the integration**: add the same URL to HACS, install **HA Family Agent**, and connect it to the add-on.
3. **Choose what it can control**: list the allowed devices in `ha-policy.yaml`, and assign each voice node to an Area.
4. **Set up the voice nodes**: install the node firmware on your ESP32-S3 or Linux devices. Training a custom wake word is optional.

The [deployment guide](./docs/DEPLOYMENT.md) covers each step in detail. Keep your household configuration, recordings, and trained models in a private repository or folder.

## Documentation

- [Deployment guide](./docs/DEPLOYMENT.md): full setup, from certificates to final checks
- [Hub configuration](./family_agent/DOCS.md): add-on options and member profiles
- Node firmware: [ESP32-S3](./firmware/esp32/README.md), [Linux](./firmware/linux/README.md)
- [Wake-word toolkit](./wakeword/README.md): training and evaluation
- [Design](./DESIGN.md), [decision records](./docs/adr/), [glossary](./GLOSSARY.md): architecture and terminology
- [Contributor guide](./AGENTS.md): project rules and test commands

## License

[Apache License 2.0](./LICENSE)
