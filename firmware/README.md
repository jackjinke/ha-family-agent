# Waveshare ESP32-S3 voice node

The shared board package targets the Waveshare ESP32-S3-AUDIO-Board-EN with
16 MB flash and 8 MB octal PSRAM. It uses one I²S bus for microphone and
speaker, so follow-up capture waits 120 ms after playback stops (and wake
re-arming waits 450 ms for reverberation to decay). Key1 starts or cancels a
turn; hold it to toggle microphone mute. Key2 and Key3 adjust speaker volume.
## Private node overlay

1. Copy [`examples/node.example.yaml`](examples/node.example.yaml) into your
   private ESPHome directory. Point its `!include` at a pinned local checkout
   of [`boards/waveshare-esp32-s3-audio.yaml`](boards/waveshare-esp32-s3-audio.yaml).
   ESPHome resolves local component paths against **the node manifest**, not
   the included package. If `../components` does not point to this firmware's
   component directory from your manifest, set `firmware_components_path` to
   the correct relative or absolute path.
2. Set the node names, add your private ESPHome secrets, and provide a local
   microWakeWord manifest and model. `wake_phrase_label` is the identity sent
   to the hub and collector. There is no downloaded or built-in fallback
   model. Validate with `uv run --with 'esphome==2026.10.1' esphome config node.yaml`.
3. For `direct_ws`, set `direct_ws_url` and register the node on the hub.
   Authenticate with `direct_ws_token` or with both
   `direct_ws_client_cert_path` and `direct_ws_client_key_path`. For mutual
   TLS the hub must trust the client certificate's issuing CA, and its common
   name must match `node_id`. Keep the client key in your private overlay.
   Set `direct_ws_ca_cert_path` to the CA that issued the hub certificate.
   The WSS URL must use a host or IP listed on that certificate. Leave
   `direct_ws_url` blank to use native Home Assistant Assist. A direct node
   does not bypass arbitration if another node wins or the hub is unreachable.
   Trying to start a turn without the hub pulses the error light.
4. **Built-in Flash audio cues (`local_cue`)**: `proximity_wake` compiles two
   soft non-verbal PCM16 earcons directly into Flash `.rodata` (0 bytes extra
   RAM): `thinking` (280 ms two-note drop for 1 s LLM wait) and a default
   `wake_ack` chime. To override them or bake spoken tool bridges locally with
   zero network audio transfer, add a `proximity_wake: cues:` map pointing to
   local 16-bit PCM WAV files (`wake_ack`, `checking_device`, `checking_info`,
   or `thinking`). ESPHome trims leading/trailing silence at compile time and
   advertises all packed keys in `local_cues` on `hello`.
5. **Anti-interrupt wake pause**: after a wake word, the firmware waits up to
   1.30 s (extending up to 1.70 s if voice energy hovers near the boundary)
   before sending `wake_only` for `wake_ack`, so continuous commands with a
   brief natural pause are never cut off mid-syllable.
6. Wake recording is opt-in: set both `wake_upload_url` and
   `wake_upload_token` to enable uploads. Use an HTTPS collector and set
   `wake_upload_ca_cert_path` if it uses your LAN CA. For passive near misses,
   also set `nearmiss_model_path` to a local model manifest with
   `wake_word: "__near_miss__"`. Without this second manifest, only full wake
   events are collected. Microphone mute and OTA suspend wake capture and
   discard pending uploads.
## Encrypted ESPHome OTA

The board accepts updates through ESPHome's native OTA listener:

```yaml
ota:
  - platform: esphome
    encryption:
```

The empty `encryption:` block requires Noise `NNpsk0` and reuses the node's
`api.encryption.key`. It does not allow plaintext uploads or use a separate
OTA password. Use ESPHome 2026.10.1 or later to upload on your LAN. Keep the
per-node key and generated firmware private, and do not expose the OTA port
to the internet. Provision over USB if the installed firmware does not yet
support encrypted native OTA.

Without signed OTA verification, build and upload with
`esphome run node.yaml --device OTA`. For additional image authentication,
enable `signed_ota_verification` under `esp32.framework.advanced`:
- **Local signing** (ESPHome signs automatically at compile time): set
  `signing_key: certs/ota-signing-key.pem` (RSA-3072 private key kept strictly
  in your private overlay).
- **Offline signing machine**: set `verification_keys:` to the corresponding
  RSA-3072 public key file, sign the built app image with
  `espsecure.py sign_data --version 2`, and upload with
  `esphome upload node.yaml --device OTA --file firmware.signed.bin`.

The signature is checked independently of Noise. This software verification
does not enable hardware Secure Boot, burn any eFuses, or protect against
physical reflashing.

The board stops the active voice turn during OTA and resumes wake detection
if the install fails. ESP-IDF's dual application slots and ESPHome `safe_mode`
provide rollback: a boot is considered good after one minute, and five
failed boots trigger recovery to the previous bootable slot when available.
If there is no usable slot, recover over USB. Test update and rollback on a
spare unit before field deployment.
