# Deployment Guide (Public Engine + Private Overlay)

`ha-family-agent` is a household-agnostic open-source engine. Deploy it for your own home by maintaining a **private configuration overlay** (either directly on HAOS under `/addon_configs/<slug>/` or in a private Git repository referencing this repo) while keeping all secrets, private network addresses, audio recordings, wake-word models, and certificates out of version control.

---

## Neutral Placeholders to Replace

Every example file in this repository uses **neutral placeholder values**—never real households, networks, or wake models. Replace each placeholder below in your private overlay before deploying:

| Placeholder in Repo | Where It Appears | Replace With |
|---|---|---|
| `Example Home` | `family_agent/examples/hub.example.yaml` | Your household display name |
| `Hey Agent` / `hey_agent` | `firmware/esp32/boards/{waveshare-esp32-s3-audio,home-assistant-voice-pe,respeaker-xvf3800}.yaml`, `firmware/esp32/examples/node.example.yaml`, `wakeword/recipe.example.yaml` | Your wake phrase label and local microWakeWord model path |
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
- **`household.prompt_template_file` / `state_template_file`** (optional): Go `text/template` files relative to `config_dir` with helper funcs `state`, `state_attr`, `is_state`, `join`, `has_prefix`. Templates receive `.Speaker` (`Kind`, `MemberID`, `DisplayName`, `Role`) and `.WakeSpeaker` (informational wake-probe speaker summary for persona branching without affecting policy authority); see [`family_agent/examples/prompt.example.tmpl`](../family_agent/examples/prompt.example.tmpl). When a custom prompt template is used, it owns persona and tone as the single source of truth while the hub appends only runtime protocol flags (`!CanFollowUp`, `[[SILENT]]` if absent) and memory facts. System `instructions` stay static for LLM KV-cache reuse; live device states are injected on Turn 1 and compact `[状态变化]` deltas on Turn 2+.
- **`speech.placeholder`**:
  - `thinking_grace_ms: 1000` triggers the `thinking` cue if ASR completes and 1 s passes without text or a tool call (cancelled immediately once text or a tool call arrives).
  - `grace_ms: 800` triggers spoken `checking_device` / `checking_info` only when a tool call itself runs slower than 800 ms.
  - Disk-cached WAVs under `/data/placeholders/` are content-addressed by `(tts_model, tts_voice, phrase)` so edits auto-invalidate stale audio.
- **`memory.same_node_window_seconds`**: Defaults to `0` (strict per-wake isolation). Set e.g. `120` to carry only the same verified Member's recent `normal` turns across fresh wakes on that satellite. Guests and ambiguous voices do not carry history between wakes.

Validate your overlay offline before deploying:

```sh
(cd family_agent && go run ./cmd/family-agent --check-config --config-dir /path/to/<private-config>)
```

---

### Member profiles and private reminders

1. Use `members.yaml` to seed one record per person. Bind each adult to their own HA user ID, a unique `fallback_notify_service` (`notify.mobile_app_…`), and a unique `room_presence_entity` (a `person.…` entity for arrival events). A child can have neither an HA login nor a phone. On restart the seed does **not** overwrite existing records. Check or edit the effective bindings under **Family Agent → Household Members**. Never share a phone between profiles.
2. A mapped HA chat uses its authenticated user, not a spoken name. To recognize voices on `nodelink`, configure a local provider. `spectral` is a lightweight baseline, not strong authentication. For an optional offline model see [speaker setup](voiceprint.md). Enroll only after permission and testing: **Member voiceprints → Enroll a voice sample**, select a member, listen to a clean single-speaker WAV, confirm, then submit. The hub stores model-specific embeddings in SQLite, not the enrollment audio. Remove samples there to revoke them. Secure the database, backups, admin access and any separate collector recordings.
3. For paired verification configure mTLS, set `hub_wake_probe: true` in the private satellite substitutions and `verify_wake_speaker: true` on the matching hub node. Enroll separate examples of normal commands **and** the short wake phrase. Neither pre-wake uploads nor NAS storage are required. The winner sends up to 1.6 seconds of recent audio only when requested. A missing or unverified probe (including a button start) cannot unlock a profile. A clear disagreement or loss of a verified speaker stops the request; wake again and give the complete instruction. With the option off, command-only recognition is still available. Recheck registration and rejection when changing model versions. Recordings and synthesized voices can spoof voice recognition; do not use this to remove guard restrictions.
4. “Remind me” targets the verified speaker's personal mobile device, **not** the current room. “Remind me when I get home” uses a transition on that member's bound tracker. Explicit timers, room announcements and authorized household announcements are separate. For another recipient give their exact display name; restrictions still apply. If the intended member or destination cannot be verified, do not work around the denial by sharing a phone or granting wider access.
5. Before enabling a new model verify each member, guests, two different people alternating at the same node, a missing phone and a revoked profile. Test a non-sensitive reminder and confirm only the intended device receives it. Keep test recordings, evaluation manifests and weights outside Git, including any private configuration repository.

Back up the hub's private data before upgrading. The schedule table is upgraded in place. The general schedules view excludes personal targets. Administrators with access to diagnostics, raw audits, collector storage or backups may still see transcripts and reminder content; protect those channels separately. Upgrading does not enroll recordings or change who receives existing reminders.

### Offline speaker checks

Run `go run ./cmd/voiceprint-eval -config-dir "$WORK/config" -manifest "$WORK/review.json"` from `family_agent/`. Use a workstation copy of the four files with a locally runnable provider path and the intended model, threshold and margin. The evaluator does not connect to HA or use the live SQLite database. It enrolls in memory only and prints aggregate results. Keep all inputs and outputs in a private workspace.

`review.json` has `enrollment` (a list of samples) and `trials` (a list of objects with `wake` and `command` samples). Each sample has these fields:

| Field | Meaning |
| --- | --- |
| `file` | Local WAV path relative to the manifest directory. Trim a wake sample to at most 2 seconds. |
| `sha256` | Lowercase digest of the exact reviewed WAV, for example `command_audio.wav_sha256` in a collector sidecar. |
| `source_group` | Original recording session. Keep all cuts and derivatives from one session in the same split. |
| `member_id` | Reviewed roster ID. Use `""` only for an unknown test speaker. |
| `approved` | Set to `true` only after listening and obtaining permission for speaker verification. |

Test each member across days with a fresh wake phrase **and** command, plus strangers and mixed-speaker pairs. Do not assign truth labels from the detector, ASR, a claimed name or the hub's decision. Repeated PCM and shared enrollment/test groups invalidate the run. A wrong-person acceptance or missing known/unknown/handoff class returns nonzero. A clean exit does **not** certify accuracy: review correct and rejected counts for each role, including children, and require independent evidence before use. Do not tune on the final test set.

## 2. Generate LAN PKI (for `nodelink` Satellites)

For `nodelink` (`wss://<haos-ip>:8443/ws/node`) with ECDSA P-384 mTLS (hybrid-PQ / P-384+ KEX, no P-256) and optional zero-eFuse RSA-3072 signed OTA:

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
3. Copy `<private-config>/` (and `certs/`) into `/addon_configs/<slug>/` on the HAOS host (mounted read-only at `/config`).
4. Open the Add-on **Configuration** tab, keep `config_dir: /config`, enter `api_token`, optional `node_token`, `llm_api_key`, and `speech_api_key`, then start the Add-on.
5. Check Add-on logs for `family agent listening`.

---

## 4. Install the HACS Integration & Configure Exposure / Areas

1. In **HACS**, add `https://github.com/jackjinke/ha-family-agent` as a custom **Integration** repository, install **HA Family Agent**, and restart Home Assistant Core.
2. In **Settings → Devices & services → Add integration**, select **HA Family Agent**:
   - Hub URL: `http://<addon-hostname>:8099` (from the Add-on Info page; no public port mapping needed).
   - Bearer token: the `api_token` set in the Add-on Configuration tab.
3. **Optional runtime MCP servers**: open **Configure** on the **HA Family Agent** integration entry to add/remove HTTP MCP servers (persisted in Hub SQLite and hot-reloaded without restarting the Add-on).
4. **Configure declarative entity exposure**: in `ha-policy.yaml`, list the domains and entities visible to the hub under `exposed_domains` and `exposed_entities` (plus optional `denied_entities`). Exposure is fail-closed—no Home Assistant Assist pipeline or Assist entity-exposure toggles are used.
5. **Assign satellite areas**: in **Settings → Devices & services → ESPHome**, assign each voice satellite device to its physical Home Assistant **Area**. The Hub resolves each satellite's live HA Area dynamically via `HomeSnapshot` and applies it automatically to prompt location, room memory scopes, `/api/v1/nodes`, and `turn_audit`.

---

### Collect pre-wake clips and `nodelink` turns (optional)

Collection runs directly inside the Go hub (not the HACS integration). On HAOS, mount your NAS share in **Settings → System → Storage → Add network storage** with usage **Share** (so recordings stay out of the HA Media Browser); the Add-on maps `/share` read-write via `map: ["addon_config:ro", "share:rw"]`. Outside HAOS, mount or point to any local absolute directory.

1. In `hub.yaml`, enable `collector.enabled: true` and set `collector.dir` to an absolute path (for example, `/share/example_nas/voice-collector`).

2. For command and follow-up capture, set `collect_turns: true` **only on consenting nodes** in `nodes.yaml` (default `false`) and restart the Add-on.
3. For pre-wake / near-miss uploads, set `wake_upload_enabled: true` in the node's ESPHome manifest; it automatically posts to `POST /upload/wake` on the `hub_url` host (`:8443`), reusing the existing mTLS client cert (or `hub_token`).

Each submitted command produces `_command.wav` (skipped if `> 2 MiB`, check `command_capture_skipped`) and `_interaction.json` under `<node_id>/<UTC date>/`; pre-wake uploads write `_prewake.wav` / `_prewake.json` (and under `nearmiss/` for near misses). Both JSON sidecars record `board` (reported via `hello.board` and `X-Board-Model`) alongside `node_id` so recordings stay attributable to hardware models even if a room's device changes. Counters and `last_storage_error` appear in the **Family Agent** Ingress UI (and `GET /api/v1/collector/stats`). Disabling `collector.enabled` stops new writes and returns HTTP 404 on `/upload/wake` without deleting existing files.


## 5. Flash ESP32-S3 Satellite Firmware (`nodelink`)

See [`firmware/esp32/README.md`](../firmware/esp32/README.md) for board wiring, encrypted OTA, and Flash cue details. Quick steps:

1. Copy `firmware/esp32/examples/node.example.yaml` into a private ESPHome folder and point `!include` / `firmware_components_path` to a pinned checkout of this repo.
2. Set `device_name`, `node_id`, `hub_url`, `wake_phrase_label`, `wake_model_path`, and `secrets.yaml` (`wifi_ssid`, `wifi_password`, `api_encryption_key`, optional `hub_token`).
3. **Built-in Flash audio cues (`local_cue`)**:
   - The `proximity_wake` component automatically compiles two soft, zero-RAM non-verbal earcons into ESP32 Flash `.rodata`: `thinking` (gentle two-note drop played at `thinking_grace_ms`) and a fallback `wake_ack` chime.
   - Optionally add a `proximity_wake: cues:` map pointing to local 16-bit PCM WAV files (`wake_ack`, `checking_device`, `checking_info`, or a custom `thinking` clip). ESPHome trims dead silence and bakes them into Flash at compile time; the satellite advertises `local_cues` on `hello`, and the Hub triggers them with a ~90-byte `local_cue` control frame instead of streaming WAV audio over Wi-Fi.
4. Validate and flash (USB on first provision, Noise-encrypted OTA thereafter):

```sh
# Use esphome>=2026.12.0 for boards/respeaker-xvf3800.yaml (full-duplex I2S)
uv run --with "esphome>=2026.12.0" esphome config /path/to/private/node.yaml
uv run --with "esphome>=2026.12.0" esphome run /path/to/private/node.yaml
```

---

## 5b. Deploy a Linux / Sonos Beam Gen2 Satellite (`firmware/linux/`, optional)

See [`firmware/linux/README.md`](../firmware/linux/README.md) for cross-compilation (`build/build-arm64.sh` targeting glibc 2.35) and JFFS-only deployment without modifying stock dm-verity rootfs or `anacapad`. Pair with the optional `bootstrap:` block in `nodes.yaml` (using a pinned `ssh_host_key_sha256` fingerprint and restricted `authorized_keys` `command=` key) so the Go hub automatically recovers the satellite after reboots.

---

## 6. Optional Custom Wake Word (`wakeword/`)

Follow [`wakeword/README.md`](../wakeword/README.md) starting from `wakeword/recipe.example.yaml` (replace `"Hey Agent"` and its confusables with your own wake phrase in a private workspace) to calibrate thresholds, evaluate a sealed held-out test split, export `manifest.json` + `model.tflite`, and score physical HIL bench/soak runs.

---

For a `nodelink` node with a local scalar model, you can set `personal_wake_path: models/personal.local.json` in the private overlay. Use the [calibrated bank format](../firmware/esp32/README.md#personal-wake-matching-optional). One scalar model remains active; this does not authenticate anyone or enable recording. Validate the configuration and compile locally. Before changing the running node, check signed-image rollback and test mute, wake, playback, rearm and latency on hardware. Clearing the option and rebuilding restores stock wake behavior. Protect every image and build directory as private voice-derived data.

For an experimental multi-head detector, start with `wake_v8_mode: shadow` and a private `wake_v8_model_path` alongside the scalar manifest. Only the scalar detector can initiate a conversation in this mode. Compare held-out speech by speaker group, continuous ambient incidents and near misses, and measure on-device latency, audio loss and heap headroom before moving to `active`. Do not reuse scalar thresholds, treat a child-head detection as enrollment or assume a successful build proves real-time performance. See [firmware options](../firmware/esp32/README.md#optional-v8-wake-model).

## 7. Post-Deployment Verification Checklist

- **Add-on logs**: `family agent listening` and `nodelink node connected node_id=<id> mtls=true`.
- **Ingress UI** (Home Assistant sidebar → **Family Agent**): healthy status (`Hub Health: ok`) and `/api/v1/nodes` showing each node's live HA Area.

- **Voice smoke test**:
  1. Say your wake word + command continuously (verify no mid-sentence `wake_ack` interruption and soft `thinking` chime if LLM exceeds 1 s).
  2. Say only your wake word and pause ~1.3 s (verify instant Flash `wake_ack` and immediate follow-up listening).
  3. Trigger a clarifying question and answer briefly right after playback finishes (verify follow-up capture latches immediately and stops cleanly after `default_vad_silence_ms`).

## 8. Local Pre-Push Checks (Maintainers / Fork Owners)

GitHub runs no CI. Enable the tracked hook once per clone with `git config core.hooksPath .githooks`; it runs `./scripts/check.sh` and blocks the push if any check fails. The hook requires the `.hygiene.local` file described below.

If you maintain a public fork alongside a private household overlay, keep personal terms out of tracked scripts by creating a gitignored `.hygiene.local` file in the repository root (one extended regex per line, `#` comments ignored). `./scripts/check-public-hygiene.sh` loads `.hygiene.local` automatically and accepts `--require-local` and `--git-range <rev-range>`, which the hook uses to scan both the working tree and every commit diff and message in the push.
