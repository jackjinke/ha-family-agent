# HA Family Agent

The add-on runs the Family Agent hub (including optional direct-to-disk audio/turn collection). Voice nodes connect directly over LAN TLS (`nodelink`), while the thin companion HACS integration provides authenticated HA WebSocket commands and runtime MCP configuration.

## Configuration

Put the four required YAML files in `/addon_configs/<slug>/` on your Home Assistant host, where `<slug>` is the full add-on slug assigned by Supervisor. The add-on sees only this directory, mounted read-only at `/config`; it does not mount Home Assistant's global configuration directory.

| File | What to configure |
| --- | --- |
| `hub.yaml` | Household language/timezone, optional Go prompt/state templates, LLM & speech/placeholder settings, LAN TLS, voiceprint, `wake_verify`, and optional `collector` (`enabled`, `dir`) |
| `nodes.yaml` | Voice satellites, acoustic groups, fallback room/area IDs, quiet hours, default VAD silence, and optional ambient media entities (`ambient_media_entities`, `ambient_media_inactive_switches`) |
| `members.yaml` | Household members and the policy for unenrolled voices |
| `ha-policy.yaml` | Fail-closed entity exposure (`exposed_domains`, `exposed_entities`, `denied_entities`), `domain_rules`, `entity_rules`, room/node-scoped allowlists (`scope`, `allowed_rooms`, `allowed_nodes`), parameter invariants, and approved scripts |
| `prompt.tmpl` / `state.tmpl` | Optional Go `text/template` files for custom household instructions (supports `.Speaker` / `.WakeSpeaker` personality branching; see `examples/prompt.example.tmpl`) and extra state lines |

Start from the [example files](https://github.com/jackjinke/ha-family-agent/tree/main/family_agent/examples), removing `.example` from each filename. Every example uses neutral placeholders (`Example Home`, `living_room`, `192.0.2.x`, `example.invalid`)—replace them with your own settings and keep your overlays private. See [`docs/DEPLOYMENT.md`](https://github.com/jackjinke/ha-family-agent/blob/main/docs/DEPLOYMENT.md) for the complete end-to-end guide.

In the add-on's **Configuration** tab, leave `config_dir` at `/config` and `log_level` at `info` unless you need to change them. Enter `api_token`, optional `node_token` (for `nodelink` satellites without mTLS), `llm_api_key`, and `speech_api_key` there. Keep keys out of the overlay files and version control. Save and start the add-on; restart it after changing the overlays.

## Member profiles and reminders

Seed profiles in `members.yaml`. Existing records are not overwritten: use **Household Members → Edit** to confirm each HA user ID, personal phone (`notify.mobile_app_…`) and arrival tracker (`person.…`). No HA login is required for a child. A personal reminder uses the verified member's phone, not a nearby speaker or another family member. A local timer is a separate request.

Use **Member voiceprints** to preview, enroll or remove approved single-speaker WAV samples. Enrollment is separate from wake training and NAS collection. For paired wake and command verification, use mTLS, enable the satellite's probe option and set `verify_wake_speaker: true` in `nodes.yaml`; when `wake_claim` already supplies a wake probe (`pcm16_b64`), the hub reuses it without a second post-grant upload. Paired verification distinguishes a different identified member (`voice_conflict`, rejected and requiring a fresh request) from weak or unverified command audio (`unverified_command`, which degrades to `unenrolled` so non-personal home controls still run without member memory, write authority, or personal follow-up inheritance). The default image does not ship a speaker model. Read [provider setup](https://github.com/jackjinke/ha-family-agent/blob/main/docs/voiceprint.md) before configuring `--daemon` voiceprint or optional Stage 2 `wake_verify` offline ASR. Protect the SQLite database and backups like other biometric data.

## Companion HACS Integration & Node Areas

1. In HACS, add `https://github.com/jackjinke/ha-family-agent` as a custom repository of type **Integration**, install **HA Family Agent**, and restart Home Assistant.
2. In **Settings → Devices & services**, add the **HA Family Agent** integration. Use the add-on's internal URL, `http://<add-on-hostname>:8099`, substituting the hostname shown on the add-on's info page. The add-on's **Network** port mapping is not required for this connection. Do not expose `hubapi` to the internet.
3. Optional: click **Configure** on the integration entry to add or remove runtime HTTP **MCP servers** (stored in Hub SQLite and reloaded live).
4. Declare `exposed_domains`, `exposed_entities`, and optional `denied_entities` in `ha-policy.yaml` (entity visibility is fail-closed and owned by policy, not Home Assistant Assist).
5. Assign each ESPHome voice node device to its Home Assistant **Area**; the hub dynamically resolves live node areas for prompt location, room memory scopes, `/api/v1/nodes`, and turn audit records.

Open **Family Agent** in the Home Assistant sidebar to confirm hub health and view online nodes.

For `nodelink` diagnostics, mount a **Share** network storage volume in HAOS (mapped at `/share`), set `collector.enabled: true` and `collector.dir` in `hub.yaml`, and set `collect_turns: true` on each participating node in `nodes.yaml` (default `false`). Restart the add-on. The hub writes each submitted command and follow-up WAV + trace directly to disk, and accepts pre-wake uploads on `POST /upload/wake` (`:8443`, mTLS/token) when `wake_upload_enabled: true` is set on the node. View counters on the Ingress **Hub Health** card (`GET /api/v1/collector/stats`). See the [deployment guide](https://github.com/jackjinke/ha-family-agent/blob/main/docs/DEPLOYMENT.md) for details.


## NodeLink WebSocket TLS (`:8443`)

Enable `lan_server.enabled: true` in `hub.yaml` with a CA-signed TLS server certificate (`cert_file` / `key_file`, generated via `scripts/gen-node-pki.sh`) to serve `wss://<hub-lan-ip>:8443/ws/node` for `nodelink` satellites (`proximity_wake` SNR arbitration, optional Stage 2 `wake_verify`, deterministic `FollowUpStart` continuation, proactive `announce_*` playback with relative `volume_pct` attenuation, latency-aware Flash `local_cue` playback including `thinking`, `thinking_pulse`, `turn_error`, and `wake_ack`, and generation-fenced audio streaming). Set `client_ca_file` and `require_mtls: true` to authenticate satellites by per-node mTLS client certificates.

For Stage 2 `wake_verify`, `confident` wake claims are sent lightweight without an inline probe; the hub replies `wake_need_probe` only when verification is needed (for example, while ambient media is playing), and the node responds with its frozen probe or `probe_unavailable: true` (fail-open). Candidate detections wait through a 180 ms holdoff before claiming (promoted or superseded by a confident detection) while displaying a soft breathing ice-cyan ring (`node_phase=5`). The ring stays off when idle, and a `candidate` wake with no command sends `silent_ack: true` on `audio_end` so the hub closes the turn silently without `wake_ack` audio or follow-up (`confident` wakes still speak `wake_ack`). Active listening (`node_phase=2`) uses a brighter sky-blue ring with a 2-LED white-cyan comet. Follow-up captures discard the leading 80 ms (2560 bytes) of PCM16 to drop I²S/codec startup transients. When a spoken command ends, the node immediately plays its local Flash `thinking` earcon and sends `local_thinking_played: true` so the hub does not emit a duplicate cue. When the LLM returns `[[SILENT]]` (for false wakes or dismissals), the hub closes the turn silently with `turn_done` (`silent: true`, `continue_conversation: false`), empty `response_text`, and no TTS audio.

ESP32-S3 satellites use ESPHome's built-in Noise-encrypted OTA (`ota: platform: esphome`, `encryption:`) with optional zero-eFuse RSA-3072 `signed_ota_verification` and `safe_mode` rollback.

For Linux `nodelink` satellites (such as rooted Sonos Beam Gen2 devices running `linux_satellite/` from `/jffs` → `/dev` without an ungated boot hook), an optional `bootstrap:` block on the node in `nodes.yaml` lets the hub trigger a pinned-host-key, restricted `authorized_keys` `command=` SSH launcher automatically whenever the satellite disconnects or reboots.
