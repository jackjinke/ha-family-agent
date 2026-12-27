# HA Family Agent — Agent Guide

`ha-family-agent` is a public, Apache-2.0 open-source monorepo housing four components: a Go Home Assistant Add-on (`family_agent/`), a thin HACS custom integration (`custom_components/ha_family_agent/`), generic voice-node firmware for ESP32-S3 (ESPHome, `firmware/esp32/`) and Linux (`firmware/linux/`), and a recipe-driven wake-word training/HIL toolkit (`wakeword/`).

## Context Pointers

- **Domain naming** (types, SQLite tables, config schemas, docs): read [`GLOSSARY.md`](./GLOSSARY.md) before naming new concepts or renaming existing ones.
- **Architecture & contracts** (Go module interfaces, seams, SQLite DDL, Responses API turn loop, `haguard` policy evaluation, collector format): read [`DESIGN.md`](./DESIGN.md) before modifying interfaces, storage, protocols, or security rules.
- **Settled trade-offs** (Go Add-on + Python bridge split, single-repo packaging layout, stateless Responses API): read [`docs/adr/`](./docs/adr/) before proposing structural alternatives.
- **Deployment & neutral examples** (HAOS Add-on setup, HACS integration, mTLS PKI, ESPHome firmware cues/OTA, placeholder conventions): read [`docs/DEPLOYMENT.md`](./docs/DEPLOYMENT.md), [`family_agent/DOCS.md`](./family_agent/DOCS.md), and [`firmware/esp32/README.md`](./firmware/esp32/README.md) before changing setup flows or configuration schemas.

## Documentation Sync

Update affected user-facing documentation and neutral examples **in the same commit** whenever behavior, schemas, or deployment steps change:
- Hub config, templates, MCP endpoints, or Add-on options → [`family_agent/examples/`](./family_agent/examples/), [`family_agent/DOCS.md`](./family_agent/DOCS.md), and [`docs/DEPLOYMENT.md`](./docs/DEPLOYMENT.md).
- Firmware options, `nodelink` protocol, VAD/follow-up timing, `local_cue` / `cues:`, or OTA flow → [`firmware/esp32/README.md`](./firmware/esp32/README.md), [`firmware/esp32/examples/node.example.yaml`](./firmware/esp32/examples/node.example.yaml), and [`docs/DEPLOYMENT.md`](./docs/DEPLOYMENT.md).
- Component capabilities or onboarding overview → both [`README.md`](./README.md) and [`README.zh-CN.md`](./README.zh-CN.md).
- Module seams, SQLite schema, security invariants, or new domain terms → [`DESIGN.md`](./DESIGN.md), [`GLOSSARY.md`](./GLOSSARY.md), or a new ADR in [`docs/adr/`](./docs/adr/).
## Architectural Invariants

1. **Deep modules, real seams**: keep the Go hub centered on the six deep modules (`node`, `identity`, `memory`, `scheduler`, `brain`, `tools`) and four real seams (`Transport`, `LLM`, `Speech`, `HomeBus`) defined in `DESIGN.md`. Introduce a new seam only when at least two concrete adapters (or a real runtime + test fake) exist across it. Collapse pass-through layers.
2. **Thin HA Core companion**: keep `custom_components/ha_family_agent/` limited to authenticated HA WebSocket commands (`ws_api.py`) and the config/MCP options flow (zero Assist entities, zero audio collection, zero external Python dependencies). Business logic, memory, scheduling, collector persistence, and guard evaluation live in `family_agent/`.

3. **Fail-closed exposure and actuation, fail-open wake**:
   - Every Home Assistant entity lookup and state mutation passes through `tools/haguard` against the declarative `Guard Policy` (`ha-policy.yaml`). Exposure is fail-closed (`exposed_domains`, `exposed_entities`, `domain_rules[*].allowed_entities`, minus `denied_domains` and `denied_entities`). Raw `cover`, `lock`, `camera`, `alarm_control_panel`, `hassio`, and `update` domains remain denied by default and may not be exposed.
   - `Unenrolled`, `Ambiguous`, and unverified self-claimed voices always remain able to wake and interact under the restrictive `unenrolled` policy intersected with room privacy (never substituted with another role) and `Household` + `Room` scope; `Member`-scoped memory and `private` rows load exclusively for verified `Identified` speakers in privacy-eligible rooms.
4. **Zero compilation on HAOS**: `family_agent/` builds as a precompiled Go binary/container image off-device (dev host or GitHub Actions). Keep runtime dependencies minimal (single SQLite WAL file; zero external DB, cache, or broker containers).
5. **Single-repo HAOS + HACS packaging**:
   - `family_agent/config.yaml` is the sole `config.yaml`, `config.yml`, or `config.json` anywhere in the repository outside hidden directories and `rootfs/` so HAOS Supervisor discovers exactly one Add-on.
   - `custom_components/ha_family_agent/` is the sole directory under `custom_components/` so HACS discovers exactly one integration.

## Public Repository Hygiene

This repository is public and Apache-2.0 licensed. Keep every tracked file household-agnostic:
- Use neutral placeholders in examples (`Example Home`, `Hey Agent` / `hey_agent`, `living_room`, `adult_1`, `senior_1`, `child_1`, `example.invalid`, RFC 5737 / `192.0.2.x` IPs).
- Keep personal entity catalogs, real home topologies, private network addresses, secrets, audio recordings (`*.wav`), trained wake-word weights (`*.tflite`), voiceprints, and SQLite runtime files out of Git.
- Optional local guard: maintainers can place private blocklist regexes (one ERE per line, `#` comments allowed) in a gitignored `.hygiene.local` file; `./scripts/check-public-hygiene.sh` loads it automatically and supports `--require-local` and `--git-range <rev-range>` for local `pre-push` hooks.
## Verification Gates

Run from the repository root before completing a change. The hygiene check always applies (packaging invariants, YAML/JSON validity, optional `.hygiene.local` blocklist, zero private leakage); run the others when their component changes.

```sh
uv run --with pyyaml ./scripts/check-public-hygiene.sh
(cd family_agent && go vet ./... && go test -race ./...)
(cd firmware/linux && go vet ./... && go test -race ./...)
uv run --with pytest --with aiohttp --with pyyaml pytest -v custom_components/ha_family_agent/tests/
(cd wakeword && PYTHONPATH=src uv run --with pytest --with pyyaml pytest -v tests/)
```
