# 0005: Drop the Home Assistant Assist pipeline in favor of native NodeLink

Voice nodes now connect directly to the Go hub over authenticated LAN WebSocket (`nodelink`), so the Home Assistant Assist pipeline (`ConversationEntity`, `SpeechToTextEntity`, `TextToSpeechEntity`, `assist_satellite.announce`, and Assist's entity-exposure registry) has been removed. All voice turns, deterministic `FollowUpStart` continuations, and proactive announcements (with relative `volume_pct` attenuation) cross `nodelink`, while `ha-policy.yaml` owns fail-closed entity exposure directly (`exposed_domains`, `exposed_entities`, `denied_entities`, and `domain_rules[*].allowed_entities`).

## Why

- **Single source of truth for safety and visibility**: Running voice through Assist required guarding against `prefer_local_intents`, sentence-trigger automations, and an external HA Assist exposure toggle that lived outside `ha-policy.yaml`. With no Assist voice path, every voice turn enters `brain` and `tools/haguard` directly, and `HAGuard.IsExposed` evaluates policy in memory with zero HA RPCs.
- **Deterministic playback and attenuation**: `assist_satellite.announce` offered no uniform relative volume scaling across satellites and split proactive output from the active voice connection. Distinct `announce_start` / `announce_audio` / `announce_end` / `announce_ack` frames on `nodelink` keep announcements separate from acoustic-group wake leases and `brain.AcknowledgePlayback`, scale the node's current speaker volume when `volume_pct < 100` (restoring it on stop), reject busy nodes explicitly, and yield immediately to `wake_claim`.
- **Smaller attack and maintenance surface**: Deleting the Assist platforms and `hubapi` proxy endpoints (`/api/v1/stt`, `/api/v1/tts`, `/api/v1/wake/*`) removes duplicated audio plumbing, pipeline-safety checks, and stock-satellite anonymous turn code.

## Considered Options

- **Keep dual-track Assist + `nodelink`**: Rejected because maintaining two transport semantics (unobserved vs. confirmed playback, anonymous stock satellites vs. explicit `FollowUpStart`, and `prefer_local_intents` startup guards) complicated every feature without benefiting dedicated nodes.
- **Remove `custom_components/ha_family_agent/` entirely**: Rejected because Home Assistant Ingress does not forward an individual non-admin user ID to add-on backends, whereas HA's authenticated WebSocket API (`ws_api.py`) supplies verified `connection.user.id` for member profile queries and voiceprint enrollment. Keeping a thin non-Assist integration also preserves the runtime MCP config flow. (The opt-in audio collector now lives directly in the Go hub over mTLS `:8443` and HAOS `share:rw`, leaving the integration dependency-free.)

- **Adopt an emerging standardized satellite protocol immediately**: Deferred. The hub's `Transport` seam (`internal/transport`) remains protocol-agnostic so a future standardized community satellite protocol can be added as a separate adapter alongside `nodelink` without rewriting core modules (`node`, `identity`, `memory`, `scheduler`, `brain`, `tools`).

## Consequences

- `internal/transport/direct_ws` is renamed to `nodelink`, `internal/transport/habridge` to `hubapi`, firmware substitutions `direct_ws_*` to `hub_*`, and `nodes.yaml` `collect_direct_turns` to `collect_turns`.
- `POST /api/v1/turn/stream` accepts only authenticated `ha_user_id` requests (no node or lease fields).
- `nodes.assist_entity_id` is removed; opening an existing SQLite database upgrades `PRAGMA user_version` from `1` to `2` and drops the legacy column via `ALTER TABLE nodes DROP COLUMN assist_entity_id`.
- ESPHome firmware retains `api:` and `ota: platform: esphome (encryption:)` so Noise-encrypted OTA and live Home Assistant Area assignment continue working without `assist_satellite.*` or `voice_assistant`.
- Existing dashboards that call `conversation/process` targeting `conversation.ha_family_agent` stop working until migrated to a dedicated `ha_family_agent/*` WebSocket command.
- Dynamic `.tflite` wake-word model push on connect and a Home Assistant Voice Preview Edition (`home-assistant-voice-pe.yaml`) board package remain tracked roadmap items rather than part of this change.
