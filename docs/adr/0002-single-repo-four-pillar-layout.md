# 0002: Single Repository for Four Pillars (HAOS Add-on + HACS + Node Firmware + Wake-Word Kit)

We host the Go Add-on (`family_agent/`), HACS custom integration (`custom_components/ha_family_agent/`), generic voice-node firmware for ESP32-S3 (ESPHome packages, `firmware/esp32/`) and Linux (`firmware/linux/`), and wake-word training/HIL toolkit (`wakeword/`) in one public repository, while private household deployments consume pinned releases from separate private configuration repos.

## Considered Options

- **Four separate GitHub repositories** (add-on, HACS integration, ESPHome components, wake-word kit): mirrors strict per-ecosystem packaging, but multiplies release coordination for contracts that evolve together (for example, `Wake Claim` fields, collector artifact schemas, and bridge SSE events).
- **Splitting private household configs into a branch of this repo**: risks accidental leakage of personal audio, private entity catalogs, and credentials into public history.

## Consequences

- One repository URL serves HAOS Supervisor (`repository.yaml`), HACS (`hacs.json`), ESPHome remote package imports (`firmware/esp32/`), and standalone `uv` wake-word workflows (`wakeword/`).
- Two structural invariants must hold continuously and are enforced by `scripts/check-public-hygiene.sh`: `family_agent/config.yaml` is the sole `config.yaml`, `config.yml`, or `config.json` anywhere outside hidden directories and `rootfs/` (mirroring HAOS Supervisor's recursive scanner), and `custom_components/ha_family_agent/` is the sole directory under `custom_components/`.
- Household-specific safety rules, room layouts, wake-word recipes, secrets, and recordings live exclusively in external private repositories or local runtime `/data/` directories.
