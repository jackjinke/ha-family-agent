# Deployment Guide (Public Engine + Private Overlay)

`ha-family-agent` is a household-agnostic open-source engine. Deploy it for your own home by maintaining a **private configuration overlay** (either directly on HAOS under `/addon_configs/<slug>/` or in a private Git repository referencing this repo) while keeping all secrets, private network addresses, audio recordings, wake-word models, and certificates out of version control.

---

## Neutral Placeholders to Replace

Every example file in this repository uses **neutral placeholder values**—never real households, networks, or wake models. Replace each placeholder below in your private overlay before deploying:

| Placeholder in Repo | Where It Appears | Replace With |
|---|---|---|
| `Example Home` | `family_agent/examples/hub.example.yaml` | Your household display name |
| `Hey Agent` / `hey_agent` | `firmware/boards/waveshare-esp32-s3-audio.yaml`, `firmware/examples/node.example.yaml`, `wakeword/recipe.example.yaml` | Your wake phrase label and local microWakeWord model path |
| `api.example.invalid`, `speech.example.invalid`, `example.invalid` | `hub.example.yaml`, `node.example.yaml` | Your Responses API LLM endpoint, speech endpoint, and optional collector URL |
| `192.0.2.10` / `192.0.2.20` (RFC 5737) | `hub.example.yaml`, `node.example.yaml`, `recipe.example.yaml` | Your HAOS LAN IP / optional MCP host IP |
| `living_room`, `primary_bedroom`, `study`, `kids_room` | `nodes.example.yaml`, `ha-policy.example.yaml` | Your Home Assistant area IDs (fallback when HA device area is unassigned) |
| `node_living_sofa`, `living_room_satellite` | `nodes.example.yaml`, `node.example.yaml` | Your unique satellite `node_id` values |
| `adult_1`, `senior_1`, `child_1` | `members.example.yaml` | Your household member IDs, display names, and HA user bindings |
| `operate_interlocked_cover` | `ha-policy.example.yaml` | Your approved Home Assistant safety scripts and JSON Schemas (or `{}`) |

Keep these runtime/private artifacts **outside Git** (`0700`/`0600`):
- API keys (`api_token`, `node_token`, `llm_api_key`, `speech_api_key`) — inject via HAOS Add-on Configuration UI (`/data/options.json`), never inside YAML overlays.
- LAN PKI private keys (`ca.key`, `server.key`, `clients/*.key`, `ota-signing-key.pem`) and ESPHome `secrets.yaml`.
- Wake-word weights (`*.tflite`), training clips / recordings (`*.wav`), custom Flash cue WAVs, voiceprints, and SQLite databases (`*.db`).

---

## 1. Prepare Private Hub Configuration

Copy the four example files from `family_agent/examples/` into your private overlay directory and strip `.example` from each filename:

```text
<private-config>/
├── hub.yaml          # Household, LLM, speech/placeholders, memory, LAN TLS, voiceprint
├── nodes.yaml        # Acoustic groups, fallback area IDs, quiet hours, VAD silence
├── members.yaml      # Member roles, pacing defaults, unenrolled policy
├── ha-policy.yaml    # Fail-closed HAGuard domain rules, parameter invariants, approved scripts
├── prompt.tmpl       # Optional Go text/template for custom household system instructions
└── state.tmpl        # Optional Go text/template for extra Turn-1 / Turn-2+ state lines
```

Key settings in `hub.yaml`:
- **`household.prompt_template_file` / `state_template_file`** (optional): Go `text/template` files relative to `config_dir` with helper funcs `state`, `state_attr`, `is_state`, `join`, `has_prefix`. System `instructions` stay static for LLM KV-cache reuse; live device states are injected on Turn 1 and compact `[状态变化]` deltas on Turn 2+.
- **`speech.placeholder`**:
  - `thinking_grace_ms: 1000` triggers the `thinking` cue if ASR completes and 1 s passes without text or a tool call (cancelled immediately once text or a tool call arrives).
  - `grace_ms: 800` triggers spoken `checking_device` / `checking_info` only when a tool call itself runs slower than 800 ms.
  - Disk-cached WAVs under `/data/placeholders/` are content-addressed by `(tts_model, tts_voice, phrase)` so edits auto-invalidate stale audio.
- **`memory.same_node_window_seconds`**: Defaults to `0` (strict per-wake isolation). Set e.g. `120` to carry recent `normal`-sensitivity turns from the same satellite fenced by speaker authority across back-to-back wakes.

Validate your overlay offline before deploying:

```sh
(cd family_agent && go run ./cmd/family-agent --check-config --config-dir /path/to/<private-config>)
```

---

## 2. Generate LAN PKI (for `direct_ws` Satellites)

Skip this step if you only use native Home Assistant Assist satellites over the HACS bridge.

For `direct_ws` (`wss://<haos-ip>:8443/ws/node`) with ECDSA P-384 mTLS (hybrid-PQ / P-384+ KEX, no P-256) and optional zero-eFuse RSA-3072 signed OTA:

```sh
./scripts/gen-node-pki.sh \
  --out /path/to/private/secrets/pki \
  --san "IP:<HAOS_LAN_IP>,DNS:family-agent.local" \
  --client <node_id> \
  --with-signing-key
```

Place `ca.crt`, `server.crt`, and `server.key` in `<private-config>/certs/` (mounted read-only at `/config/certs/` inside the Add-on), and set `lan_server.enabled: true` and `require_mtls: true` in `hub.yaml`. Keep `ca.key`, `clients/<node_id>.key`, and `ota-signing-key.pem` strictly on your trusted workstation / private secrets directory.

---

## 3. Install and Configure the HAOS Add-on

1. In Home Assistant **Settings → Apps (Add-ons) → Repositories**, add `https://github.com/jackjinke/ha-family-agent` (or sync `family_agent/` as a local add-on during private development).
2. Install **HA Family Agent**. Prebuilt multi-arch images are pulled directly—zero compilation runs on HAOS.
3. Copy `<private-config>/` (and `certs/` if using `direct_ws`) into `/addon_configs/<slug>/` on the HAOS host (mounted read-only at `/config`).
4. Open the Add-on **Configuration** tab, keep `config_dir: /config`, enter `api_token`, optional `node_token`, `llm_api_key`, and `speech_api_key`, then start the Add-on.
5. Check Add-on logs for `family agent listening` and `Assist pipeline safety check passed`.

---

## 4. Install the HACS Integration & Configure Assist

1. In **HACS**, add `https://github.com/jackjinke/ha-family-agent` as a custom **Integration** repository, install **HA Family Agent**, and restart Home Assistant Core.
2. In **Settings → Devices & services → Add integration**, select **HA Family Agent**:
   - Hub URL: `http://<addon-hostname>:8099` (from the Add-on Info page; no public port mapping needed).
   - Bearer token: the `api_token` set in the Add-on Configuration tab.
3. **Optional runtime MCP servers & collector**: open **Configure** on the **HA Family Agent** integration entry to add/remove HTTP MCP servers (persisted in Hub SQLite and hot-reloaded without restarting the Add-on) or enable the opt-in wake audio collector (Local, WebDAV, or SMB3 via `smbprotocol` declared in `manifest.json`).
4. In **Settings → Voice assistants**, create or edit an Assist pipeline:
   - Conversation agent, STT, and TTS: **HA Family Agent**.
   - Disable **Prefer handling commands locally** (`prefer_local_intents: false`).
   - Keep denied entities (`lock`, `cover`, `camera`, `alarm_control_panel`, `hassio`, `update`) unexposed to Assist and avoid conflicting sentence-trigger automations.
5. **Assign satellite areas**: in **Settings → Devices & services → ESPHome**, assign each voice satellite device to its physical Home Assistant **Area**. The Hub resolves each satellite's live HA Area dynamically via `HomeSnapshot` and applies it automatically to prompt location, room memory scopes, `/api/v1/nodes`, and `turn_audit`.

---

## 5. Flash ESP32-S3 Satellite Firmware (Optional `direct_ws`)

See [`firmware/README.md`](../firmware/README.md) for board wiring, encrypted OTA, and Flash cue details. Quick steps:

1. Copy `firmware/examples/node.example.yaml` into a private ESPHome folder and point `!include` / `firmware_components_path` to a pinned checkout of this repo.
2. Set `device_name`, `node_id`, `wake_phrase_label`, `wake_model_path`, and `secrets.yaml` (`wifi_ssid`, `wifi_password`, `api_encryption_key`, optional `direct_ws_token`).
3. **Built-in Flash audio cues (`local_cue`)**:
   - The `proximity_wake` component automatically compiles two soft, zero-RAM non-verbal earcons into ESP32 Flash `.rodata`: `thinking` (gentle two-note drop played at `thinking_grace_ms`) and a fallback `wake_ack` chime.
   - Optionally add a `proximity_wake: cues:` map pointing to local 16-bit PCM WAV files (`wake_ack`, `checking_device`, `checking_info`, or a custom `thinking` clip). ESPHome trims dead silence and bakes them into Flash at compile time; the satellite advertises `local_cues` on `hello`, and the Hub triggers them with a ~90-byte `local_cue` control frame instead of streaming WAV audio over Wi-Fi.
4. Validate and flash (USB on first provision, Noise-encrypted OTA thereafter):

```sh
uv run --with "esphome==2026.10.1" esphome config /path/to/private/node.yaml
uv run --with "esphome==2026.10.1" esphome run /path/to/private/node.yaml
```

---

## 6. Optional Custom Wake Word (`wakeword/`)

Follow [`wakeword/README.md`](../wakeword/README.md) starting from `wakeword/recipe.example.yaml` (replace `"Hey Agent"` and its confusables with your own wake phrase in a private workspace) to calibrate thresholds, evaluate a sealed held-out test split, export `manifest.json` + `model.tflite`, and score physical HIL bench/soak runs.

---

## 7. Post-Deployment Verification Checklist

- **Add-on logs**: `Assist pipeline safety check passed` and (for `direct_ws`) `direct_ws node connected node_id=<id> mtls=true`.
- **Ingress UI** (Home Assistant sidebar → **Family Agent**): healthy status, zero pipeline safety warnings, `/api/v1/nodes` showing each satellite's live HA Area.
- **Voice smoke test**:
  1. Say your wake word + command continuously (verify no mid-sentence `wake_ack` interruption and soft `thinking` chime if LLM exceeds 1 s).
  2. Say only your wake word and pause ~1.3 s (verify instant Flash `wake_ack` and immediate follow-up listening).
  3. Trigger a clarifying question and answer briefly right after playback finishes (verify follow-up capture latches immediately and stops cleanly after `default_vad_silence_ms`).

## 8. Optional Local Pre-Push Hygiene Guard (Maintainers / Fork Owners)

If you maintain a public fork alongside a private household overlay, keep personal terms out of tracked scripts by creating a gitignored `.hygiene.local` file in the repository root (one extended regex per line, `#` comments ignored). `./scripts/check-public-hygiene.sh` loads `.hygiene.local` automatically and accepts `--require-local` and `--git-range <rev-range>` so a local `.git/hooks/pre-push` hook can scan both the working tree and every commit diff/message before pushing.
