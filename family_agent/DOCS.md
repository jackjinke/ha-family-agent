# HA Family Agent

The add-on runs the Family Agent hub. The companion HACS integration connects the hub to Home Assistant Assist.

## Configuration

Put the four required YAML files in `/addon_configs/<slug>/` on your Home Assistant host, where `<slug>` is the full add-on slug assigned by Supervisor. The add-on sees only this directory, mounted read-only at `/config`; it does not mount Home Assistant's global configuration directory.

| File | What to configure |
| --- | --- |
| `hub.yaml` | Household language and time zone, and model and speech provider settings |
| `nodes.yaml` | Voice satellites and their room assignments |
| `members.yaml` | Household members and the policy for unenrolled voices |
| `ha-policy.yaml` | Which Home Assistant actions and targets the hub may use |

Start from the [example files](https://github.com/jackjinke/ha-family-agent/tree/main/family_agent/examples), removing `.example` from each filename. Replace the example values with your own settings, and keep your overlays private.

In the add-on's **Configuration** tab, leave `config_dir` at `/config` and `log_level` at `info` unless you need to change them. Enter `api_token`, optional `node_token` (for `direct_ws` satellites), `llm_api_key`, and `speech_api_key` there. Keep keys out of the overlay files and version control. Save and start the add-on; restart it after changing the overlays.

## Connect Home Assistant Assist

1. In HACS, add `https://github.com/jackjinke/ha-family-agent` as a custom repository of type **Integration**, install **HA Family Agent**, and restart Home Assistant.
2. In **Settings → Devices & services**, add the **HA Family Agent** integration. Use the add-on's internal URL, `http://<add-on-hostname>:8099`, substituting the hostname shown on the add-on's info page. The add-on's **Network** port mapping is not required for this connection. Do not expose the bridge port to the internet.
3. Under **Settings → Voice assistants**, select **HA Family Agent** for the conversation agent, speech-to-text, and text-to-speech in each Assist pipeline that should use it.
4. For every pipeline using Family Agent, turn off **Prefer handling commands locally** (`prefer_local_intents: false`). Avoid sentence-trigger automations that match commands for guarded entities, and keep denied entities unexposed to Assist. Local handlers and matching sentence triggers can bypass the hub's safety policy.

Open **Family Agent** in the Home Assistant sidebar to review pipeline safety warnings before using voice control.

## Direct Satellite WebSocket TLS (`:8443`)

Enable `lan_server.enabled: true` in `hub.yaml` with a CA-signed TLS server certificate (`cert_file` / `key_file`, generated via `scripts/gen-node-pki.sh`) to serve `wss://<hub-lan-ip>:8443/ws/node` for `direct_ws` satellites (`proximity_wake` SNR arbitration, deterministic `FollowUpStart` continuation, and generation-fenced audio playback). Set `client_ca_file` and `require_mtls: true` to authenticate satellites by per-node mTLS client certificates.

ESP32-S3 satellites use ESPHome's built-in Noise-encrypted OTA (`ota: platform: esphome`, `encryption:`) with optional zero-eFuse RSA-3072 `signed_ota_verification` and `safe_mode` rollback.
