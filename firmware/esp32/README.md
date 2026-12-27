# ESP32-S3 voice nodes

Three shared board packages are provided (all share 8 MB octal PSRAM, the same
node-manifest substitution contract, and a single shared project name + version
in [`boards/common.yaml`](boards/common.yaml) tracking the Add-on version in
`family_agent/config.yaml` with a `-fw.N` revision suffix):

- **[`boards/waveshare-esp32-s3-audio.yaml`](boards/waveshare-esp32-s3-audio.yaml)**
  (Waveshare ESP32-S3-AUDIO-Board-EN, 16 MB flash, ESPHome `>= 2026.10.1`):
  single shared I²S bus (half-duplex), so follow-up capture waits 120 ms after
  playback stops and discards the leading 80 ms (2560 bytes of 16 kHz mono
  PCM16) to drop I²S/codec startup transients (wake re-arming waits 450 ms for
  reverberation to decay). Captures stereo ES7210 (`MIC1`/`MIC2`), feeding
  mono `MIC1` to wake/STT/uploads while comparing inter-mic level difference
  (ILD) to highlight the woken side on the 7-LED ring (`led_direction_flip`
  reverses sides if mounted rotated). Key1 starts or cancels a turn (hold to
  toggle mute); Key2/Key3 adjust speaker volume.
- **[`boards/home-assistant-voice-pe.yaml`](boards/home-assistant-voice-pe.yaml)**
  (16 MB flash, ESPHome `>= 2026.10.1`)
  (Home Assistant Voice Preview Edition): XMOS XU316 DSP (pinned `voice_kit`
  component, I²C `0x42`, firmware `1.3.1`) clocking separate TX (48 kHz stereo
  32-bit → TI AIC3204 DAC + internal amp + 3.5 mm jack) and RX (16 kHz stereo
  32-bit) I²S buses with on-board hardware AEC. Uses the fixed-gain
  noise-suppressed channel (`NS`, `AEC→IC→NS`, no AGC so the room noise floor
  stays stable for `proximity_wake` VAD and wake gating), scaling 32-bit XMOS
  samples in `int64_t` by `speech_channel_gain` (default `12`, +21.6 dB) for
  `proximity_wake` STT/VAD/probe and `wake_channel_gain` (default `4`, +12 dB)
  for wake detection and `wake_audio_upload`. Exposes `volume_max` (default `0.85`, +10.5 dB AIC3204
  DAC cap; raise toward `0.95`–`1.0` for louder output with possible clipping on
  peaks). Both board packages accept optional `wake_probability_cutoff` to
  override the model JSON's direct-pass threshold (routing lower scores through
  Stage-2 verification when enabled), and `proximity_wake` runs a 1st-order
  200 Hz–3 kHz bandpass filter with 2-frame (40 ms) hold for VAD/gate energy
  only (leaving STT PCM unaltered). Enables `proximity_wake.full_duplex: true` for instant
  wake-word barge-in during playback/announcements (short 30 ms follow-up /
  80 ms idle re-arm; `turn_cancel` with `reason: "fresh_wake"` bypasses the
  hub's acoustic-group cooldown while preserving the pre-wake probe). Adds a
  48 kHz stereo `mixer` + `resampler` pipeline exposing a Home Assistant
  `media_player` that ducks 20 dB during active turns/announcements, 3.5 mm
  jack-plug detection, hardware mute slide-switch override, rotary volume dial,
  center button (`double_press`/`triple_press`/`long_press` events), optional
  `XMOS VNR` diagnostic sensor, and a power-gated 12-LED RGB ring (`GPIO45`).
- **[`boards/respeaker-xvf3800.yaml`](boards/respeaker-xvf3800.yaml)**
  (Seeed Studio ReSpeaker XVF3800 4-Mic Array with XIAO ESP32-S3, 8 MB flash,
  ESPHome `>= 2026.12.0`): XMOS XVF3800 4-mic DSP (`respeaker_xvf3800`, I²C
  `0x2C`, auto-flashing `i2s_master_v1.1.0_48k` plus a `Reflash DSP firmware`
  button to replace factory `1.0.9` I²S-slave images) driving a single
  full-duplex 48 kHz 32-bit stereo I²S bus shared with the TI TLV320AIC3104
  DAC (`aic3104`) and a 1-of-3 `decimator` microphone (`48 kHz → 16 kHz`,
  avoiding stock resampler 4–7.5 kHz rolloff). Defaults `DSP route` to
  fixed-gain ASR beam output on both channels (`ASR to STT and wake word`) for
  a flat noise floor in `proximity_wake` SNR arbitration and VAD, with live HA
  controls for `DSP route` (switchable to `Comms to STT, ASR to wake word`),
  `ASR output gain`, `AGC max gain (comms)`, and `Output gain` (`0–6 dB`).
  Enables `proximity_wake.full_duplex: true` for hardware-AEC wake-word
  barge-in, 360° hardware DoA (`Voice direction` sensor + smooth directional
  12-LED spotlight aligned by `doa_led_offset`, falling back to a comet when
  unavailable), `Beam lock` (pins the fixed beam onto the wake speaker during
  command capture and releases on capture end for 360° barge-in), a 48 kHz
  stereo `media_player` with 20 dB ducking, bi-directional hardware Mute
  button sync (hold 10 s for safe-mode reboot), and automatic LED-ring power
  gating (`X0D33`) when idle. Flash over the **XIAO ESP32-S3** USB-C port on
  first provision (the baseboard USB-C port runs I²S firmware and does not
  enumerate as USB).

## Private node overlay

1. Copy [`examples/node.example.yaml`](examples/node.example.yaml) into your
   private ESPHome directory. Point its `!include` at a pinned local checkout
   of [`boards/waveshare-esp32-s3-audio.yaml`](boards/waveshare-esp32-s3-audio.yaml).
   ESPHome resolves local component paths against **the node manifest**, not
   the included package. If `../components` does not point to this firmware's
   component directory from your manifest, set `firmware_components_path` to
   the correct relative or absolute path.
2. Set the node names, add your private ESPHome secrets, and provide a local
   microWakeWord manifest and model. `wake_phrase_label` is the phrase label
   sent to the hub and collector, not a speaker identity. There is no
   downloaded or built-in fallback model. Validate with
   `uv run --with 'esphome==2026.10.1' esphome config node.yaml` (or
   `esphome>=2026.12.0` for `boards/respeaker-xvf3800.yaml`).
3. Set `hub_url` (required) and register the node on the hub.
   Authenticate with `hub_token` or with both
   `hub_client_cert_path` and `hub_client_key_path`. For mutual
   TLS the hub must trust the client certificate's issuing CA, and its common
   name must match `node_id`. Keep the client key in your private overlay.
   Set `hub_ca_cert_path` to the CA that issued the hub certificate.
   The WSS URL must use a host or IP listed on that certificate. A `nodelink`
   node does not bypass arbitration if another node wins or the hub is unreachable.
   Trying to start a turn without the hub pulses the error light. (ESPHome's
   native `api:` and Noise-encrypted `ota:` stay enabled for OTA updates and
   live Home Assistant Area assignment, with no `voice_assistant` or Assist
   entity.)
4. **Built-in Flash audio cues (`local_cue`)**: `proximity_wake` compiles four
   soft non-verbal PCM16 earcons directly into Flash `.rodata` (0 bytes extra
   RAM): a matching velvet Rhodes family comprising `thinking` (420 ms single
   `C4` nod played immediately on spoken `audio_end`), `thinking_pulse` (1.9 s
   four-note add9 sway reserved for long waits — emitted at 4 s and repeated
   every 6 s across slow LLM or tool runs until the first reply clause is
   ready), and `turn_error` (780 ms descending three-note sigh played locally if
   a turn fails during `PROCESSING` before any real reply audio plays), plus a
   default `wake_ack` chime (220 ms). To override them or
   bake spoken tool bridges locally with zero network audio transfer, add a
   `proximity_wake: cues:` map pointing to local 16-bit PCM WAV files
   (`wake_ack`, `checking_device`, `checking_info`, `thinking`,
   `thinking_pulse`, or `turn_error`). ESPHome trims leading/trailing silence at
   compile time and advertises all packed keys in `local_cues` on `hello`. When
   real TTS `audio_frame`s arrive, any already-started cue finishes playing
   before speaking, while unstarted queued placeholder chunks are dropped.
5. **Wake pause, `CLAIMING` pre-buffer, and local `wake_ack`**:
   - During `CLAIMING` (while awaiting multi-node arbitration or Stage 2
     verification), the node records into a 1.0 s (32 KB) PSRAM ring
     pre-buffer. On `wake_grant`, buffered audio feeds WebSocket capture and
     command VAD so first syllables are never clipped; on `wake_yield` or
     cancel, it is discarded.
   - After a wake word (`command_vad.h`), normal wake waits `700 ms`
     (extending up to `960 ms` near the voice threshold) and gentle VAD waits
     `1000 ms` (extending up to `1300 ms`; `min_end_silence` remains
     `1600 ms`) before declaring `WAKE_ONLY`.
   - On `WAKE_ONLY`, a `confident` wake—or a `candidate` wake whose
     `wake_grant` carries `verified: true` (Stage 2 accepted)—queues its local
     Flash `wake_ack` cue immediately and sends `local_ack_played: true` in
     `audio_end`, so the hub omits a duplicate `local_cue("wake_ack")` and
     returns `turn_done` (`continue_conversation: true`). An unverified
     `candidate` `WAKE_ONLY` sends `silent_ack: true` and closes silently
     without `wake_ack` audio.
   - When a spoken command ends (`Vad::END`), the node immediately queues its
     local Flash `thinking` earcon as an end-of-recording indicator and sends
     `local_thinking_played: true` in `audio_end` so the hub skips emitting a
     duplicate `thinking` cue. If the hub responds with `turn_done` carrying
     `silent: true` (e.g., dismissal / false wake), the node finishes draining
     any active earcon and returns to idle without sending `playback_ack`.
6. Wake recording is opt-in: set `wake_upload_enabled: true` in the node
   manifest and enable `collector.enabled: true` (with `collector.dir`) in the
   hub's `hub.yaml`. Uploads automatically target `POST /upload/wake` on the
   `hub_url` host (`:8443`) using the existing `hub_ca_cert_path` and mTLS
   client credentials (or `hub_token`)—no separate upload token or HA Core HTTP
   route is needed. For passive near misses, also set `nearmiss_model_path` to
   a local model manifest with `wake_word: "__near_miss__"`. Microphone mute
   and OTA suspend wake capture and discard pending uploads.
   To also save submitted `nodelink` commands and follow-ups, set
   `collect_turns: true` for that node in the hub's `nodes.yaml`.


## Personal wake matching (optional)

Keep `wake_v8_mode: scalar`. Set `personal_wake_path: models/personal.local.json` in a **private** node manifest. Leave it empty for stock ESPHome behavior. This option is independent of wake probes and recording uploads. It cannot be combined with multi-head active or shadow mode.

One scalar detector and the matcher consume the same 40 quantized frontend bins every 10 ms. The matcher scores a complete 30 ms stride against four phrase lengths (0.90–1.44 s). A matching pronunciation can request a wake and a longer command pause, never a member identity, role or reminder destination. The same microphone mute, recent-voice check and hub arbitration apply. A simultaneous hit issues just one wake. When uploads are enabled, near misses use the scalar sliding average above the candidate cutoff (default 115), not another interpreter. No separate near-miss model is loaded in this mode.

The descriptor contains three fields: `format` = `frame-cosine-v1`, `model_sha256` = SHA-256 of the local scalar `.tflite` bytes and `bank_sha256` = SHA-256 of `personal.local.bin` alongside the descriptor. Use lowercase hex. The build rejects missing or inconsistent artifacts. The bank contains 1–12 consecutive 16×20 signed INT8 templates (`MAX_TEMPLATES = 12`), then one little-endian float32 cutoff in `(0,1)` per template, in the same order. For each reviewed interval:

1. Run the same continuous 16 kHz mono microWakeWord frontend and group every three frames. Average the six values for each adjacent pair of bands, then subtract that stride's mean.
2. Sample 16 evenly spaced frames including both endpoints (round to nearest). Subtract the temporal mean per band. Scale the template by `127 / max(abs(value))` and round. Reject silent examples. The score is the mean of 16 frame cosine similarities, with each norm floored at one.
3. Calibrate each cutoff against negative audio at several stride offsets. Use different recordings for enrollment and evaluation, check unseen speakers and noise separately, and retest the **entire** bank after changes. Never enroll automatically or use a wake match to authorize a command.

Keep both files, recordings, logs, generated C++ and firmware images out of **all** Git repositories. Signing does not conceal their contents. To revoke, remove the entry and recalibrate, or clear `personal_wake_path` to disable matching. Rebuild and replace device and rollback images; deleting a local file does not remove an embedded template.

Offline checks with synthetic inputs (no household data):

```bash
c++ -std=c++17 -O2 firmware/esp32/tests/personal_wake_trace.cpp -o /tmp/personal-wake-trace && /tmp/personal-wake-trace
```

## Optional V8 wake model

The default `wake_v8_mode: scalar` runs the stock ESPHome scalar detector.
For V8, set `wake_v8_model_path` to a private local `.tflite` and select a mode:

- `shadow`: keep `wake_model_path` pointing to the current scalar manifest.
  The two models consume the same 40-bin, 10 ms microWakeWord frontend.
  Only the scalar model can wake the node. Set `logger.level: DEBUG` to see
  the V8 decisions and their three smoothed scores. If V8 inference fails or
  cannot keep pace, scalar wake continues. Start evaluation here.
- `active`: run one V8 interpreter and omit the scalar model, using the
  `nodelink` local command VAD. Both general and child
  pronunciation can wake the node. When the child head passes, the command
  VAD uses a gentler energy threshold, allows 1.00 s for command onset
  (up to 1.30 s near the voice threshold), and requires at least 1.60 s
  of end-of-speech silence. Follow-ups
  and manual button starts use normal VAD. Pronunciation is not identity.

The model input is `INT8 [1,3,40]` with quantization `26/255, -128`, with
one inference per three feature steps. Its single `UINT8 [1,3]` output
has scale `1/256`, zero point `0`, and order **general, child, confusable**.
Each head uses the mean of the latest four outputs. A wake head must
strictly exceed its cutoff; a confusable score strictly above its cutoff
vetoes both wake heads. V8 replaces `nearmiss_model_path`: the existing
opt-in collector treats below-wake and vetoed candidates as near misses.
In shadow, V8 detections are near-miss candidates too; a scalar wake in
the collector's holdoff window supersedes them.

`wake_v8_general_cutoff`, `wake_v8_child_cutoff`, `wake_v8_confusable_cutoff`,
and `wake_v8_candidate_cutoff` are integer thresholds from 0 to 255.
The defaults (220, 220, 180, 115) are starting values, not calibration.
Set the candidate cutoff lower than both wake cutoffs. The default
`wake_v8_tensor_arena_size` is 98,304 bytes; adjust it only if the model
needs a different arena. Compiling an image does not validate on-board
latency, detection accuracy, or arena size.

## Optional NodeLink wake probe and candidate verification

`hub_wake_probe: true` enables a separate, temporary 1.6 s pre-wake
buffer of 16 kHz mono PCM16 in PSRAM. It does not enable the recording
collector. When claiming an acoustic wake (`wake_claim`), the node freezes
the buffer alongside `confidence` (`"confident"` or `"candidate"`). Candidate
claims embed the raw little-endian PCM16 inline as `pcm16_b64`, whereas
`confident` claims are sent lightweight without an inline probe; only if
Stage 2 verification is needed (such as active ambient media) does the hub
reply `wake_need_probe`, and the node answers with the frozen `pcm16_b64` or
`probe_unavailable: true` (fail-open). When `verify_wake_speaker: true`, the
hub reuses any probe already sent during claiming, or requests
`wake_probe: true` in `wake_grant` for one post-grant `wake_probe` text
message carrying `turn_id`, `lease_id`, `generation`, and `pcm16_b64` before
command audio. The node discards the buffer on mute, cancellation, or lost
arbitration. Manual starts and follow-ups do not send a probe. No score or
probe result changes the node's wake authority; the hub handles identity
verification separately.

Set `wake_candidate_verify: true` (board default `false`, requires
`hub_wake_probe: true` and hub `wake_verify.enabled: true`) to forward
candidate wake detections with `confidence: "candidate"` for Stage 2
verification. Candidate detections wait through a 180 ms holdoff before
claiming and are promoted or superseded if a `confident` detection arrives.
The ring stays completely off (`Color::BLACK`) while idle. During candidate
verification (`node_phase=5`), the node gives no audio feedback and shows a
soft breathing ice-cyan LED ring, silently turning off if unverified. When the hub confirms a candidate wake via Stage 2 (`wake_grant` includes
`verified: true`), a wake-only pause (`WAKE_ONLY`) speaks `wake_ack` and arms
follow-up just like a `confident` wake; unverified candidate wakes still skip
`wake_ack` audio and send `silent_ack: true` to close silently. Once listening (`node_phase=2`), the ring shows a
bright sky-blue ring with a 2-LED white-cyan comet.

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
