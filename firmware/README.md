# Waveshare ESP32-S3 voice node

The shared board package targets the Waveshare ESP32-S3-AUDIO-Board-EN with
16 MB flash and 8 MB octal PSRAM. It uses one I²S bus for microphone and
speaker, so wake detection and follow-up capture wait for playback to stop
and for 500 ms of reverberation to decay. Key1 starts or cancels a turn; hold
it to toggle microphone mute. Key2 and Key3 adjust speaker volume.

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
4. Wake recording is opt-in: set both `wake_upload_url` and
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
the example includes an optional `signed_ota_verification` block. Supply an
**RSA-3072 public key** file in `verification_keys`, not an X.509 certificate.
Keep the private signing key off the node and the hub. On a trusted release
machine, sign the built OTA app image with ESP-IDF
`espsecure.py sign_data --version 2`, then upload the signed image with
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
