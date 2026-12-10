# HA Family Agent

The add-on runs the Family Agent hub. The companion HACS integration connects the hub to Home Assistant Assist.

## Configuration

Put the four required YAML files in `/addon_configs/<slug>/` on your Home Assistant host, where `<slug>` is the full add-on slug assigned by Supervisor. The add-on sees only this directory, mounted read-only at `/config`; it does not mount Home Assistant's global configuration directory.

| File | What to configure |
| --- | --- |
| `hub.yaml` | Household language/timezone, optional Go prompt/state templates, LLM & speech/placeholder settings, LAN TLS, and voiceprint |
| `nodes.yaml` | Voice satellites, acoustic groups, fallback room/area IDs, quiet hours, and default VAD silence |
| `members.yaml` | Household members and the policy for unenrolled voices |
| `ha-policy.yaml` | Which Home Assistant domains, entities (`entity_rules`), room/node-scoped allowlists (`scope`, `allowed_rooms`, `allowed_nodes`), parameter invariants, and approved scripts the hub may use |
| `prompt.tmpl` / `state.tmpl` | Optional Go `text/template` files for custom household instructions and extra state lines |

Start from the [example files](https://github.com/jackjinke/ha-family-agent/tree/main/family_agent/examples), removing `.example` from each filename. Every example uses neutral placeholders (`Example Home`, `living_room`, `192.0.2.x`, `example.invalid`)—replace them with your own settings and keep your overlays private. See [`docs/DEPLOYMENT.md`](https://github.com/jackjinke/ha-family-agent/blob/main/docs/DEPLOYMENT.md) for the complete end-to-end guide.

In the add-on's **Configuration** tab, leave `config_dir` at `/config` and `log_level` at `info` unless you need to change them. Enter `api_token`, optional `node_token` (for `direct_ws` satellites), `llm_api_key`, and `speech_api_key` there. Keep keys out of the overlay files and version control. Save and start the add-on; restart it after changing the overlays.
## Connect Home Assistant Assist

1. In HACS, add `https://github.com/jackjinke/ha-family-agent` as a custom repository of type **Integration**, install **HA Family Agent**, and restart Home Assistant.
2. In **Settings → Devices & services**, add the **HA Family Agent** integration. Use the add-on's internal URL, `http://<add-on-hostname>:8099`, substituting the hostname shown on the add-on's info page. The add-on's **Network** port mapping is not required for this connection. Do not expose the bridge port to the internet.
3. Optional: click **Configure** on the integration entry to add or remove runtime HTTP **MCP servers** (stored in Hub SQLite and reloaded live) or configure the opt-in wake audio collector.
4. Under **Settings → Voice assistants**, select **HA Family Agent** for the conversation agent, speech-to-text, and text-to-speech in each Assist pipeline that should use it.
5. For every pipeline using Family Agent, turn off **Prefer handling commands locally** (`prefer_local_intents: false`). Avoid sentence-trigger automations that match commands for guarded entities, and keep denied entities unexposed to Assist. Local handlers and matching sentence triggers can bypass the hub's safety policy.
6. Assign each voice satellite device to its Home Assistant **Area**; the hub dynamically resolves live satellite areas for prompt location, room memory scopes, `/api/v1/nodes`, and turn audit records.

Open **Family Agent** in the Home Assistant sidebar to review pipeline safety warnings before using voice control.
## Direct Satellite WebSocket TLS (`:8443`)

Enable `lan_server.enabled: true` in `hub.yaml` with a CA-signed TLS server certificate (`cert_file` / `key_file`, generated via `scripts/gen-node-pki.sh`) to serve `wss://<hub-lan-ip>:8443/ws/node` for `direct_ws` satellites (`proximity_wake` SNR arbitration, deterministic `FollowUpStart` continuation, zero-network Flash `local_cue` playback, and generation-fenced audio streaming). Set `client_ca_file` and `require_mtls: true` to authenticate satellites by per-node mTLS client certificates.

ESP32-S3 satellites use ESPHome's built-in Noise-encrypted OTA (`ota: platform: esphome`, `encryption:`) with optional zero-eFuse RSA-3072 `signed_ota_verification` and `safe_mode` rollback.
