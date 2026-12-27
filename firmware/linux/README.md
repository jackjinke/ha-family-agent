# HA Family Agent — Linux Satellite

Native Linux `nodelink` voice satellite for `ha-family-agent`, designed for rooted smart speakers (such as **Sonos Beam Gen2 / S31** running stock dm-verity OS alongside `anacapad`) and generic Linux audio hosts.

## Capabilities

- **Full `nodelink` mTLS protocol parity** (`wss://.../ws/node` with TLS 1.2+ / ECDSA P-384 mTLS): `hello`, `wake_claim` with acoustic-group SNR arbitration, `wake_probe` (1.6 s pre-wake PCM16 buffer for Stage-2 SenseVoice wake verification and ONNX voiceprint speaker identification), `CommandVad` (`200 Hz–3 kHz` bandpass), lease heartbeats, generation fencing, follow-up conversations, `local_cues`, proactive `announce_*` with relative `volume_pct` scaling, and full-duplex `fresh_wake` barge-in.
- **Bit-compatible `microWakeWord` + `PersonalWake` detection**: compiles Google's `esp-micro-speech-features` and `tensorflow/tflite-micro` natively into a single static library (`libwake_tflm_<arch>.a`) with zero runtime `.tflite` shared library dependency.
- **Sonos Beam Gen2 (`S31`) stock-coexistence backend**:
  - Leaves stock signed kernel, dm-verity SquashFS rootfs, `anacapad`, HDMI eARC/Atmos, AirPlay/music playback, amp crossover/DSP, and physical buttons intact.
  - Dynamically loads `/usr/lib/libasound.so.2` and `/lib/libsveafe.so` at runtime (`dlopen`), writing an ephemeral `ALSA_CONFIG_PATH` that disables the shared `CM0_Bypass_Switch` lock so 4-mic `sonos_mic_rx` (48 kHz → 16 kHz linear-phase 31-tap FIR decimation) and 8-channel UL2 5-driver playback reference (`hw:0,5`, channels `0,2,3,4,5` @ 16 kHz) capture concurrently.
  - Runs Sonos's factory-calibrated 4-mic + 5-driver AFE (`/opt/conf/afe-35-1.nnef.tgz`, 256-sample / 16 ms frames):
    - Outputs `0..2` (3 selected MCWF beams) feed parallel wake detectors and lock the winning beam for command capture.
    - Outputs `3..4` (AEC-only channels) feed the acoustic-group SNR estimator so aggressive noise suppression / AGC never skews multi-node elections.
  - Streams local cues, clause-by-clause TTS, and `announce_*` over a loopback HTTP/1.1 chunked WAV server into Sonos's native local `HTTPS :1443` `AudioClip` API (automatic ~20 dB music/TV ducking, ~120–178 ms onset, ~121 ms `DELETE` barge-in cancel).
  - Observes `/proc/driver/micctl` for hardware microphone mute state and drives the front RGBW status LED (`IS31FL3195`) via runtime-loaded `/lib/libsonos_dsmf_sonos-led-manager_c.so.1` (`sonosledmgrd` DSMF RPC, never contesting `/dev/ledctl0` directly): off while idle (configurable `idle_mode: "off" | "stock"`), cyan-blue listening, purple thinking, emerald-green responding, flashing red error, slow amber offline, and restores stock dim-white cleanly on shutdown. Note: the right-side microphone white LED is hard-wired to the hardware mute GPIO.

## Building

### Native host build & tests (`amd64`)

```bash
# 1. Run pure-Go E2E tests (nodelink + AudioClip chunked WAV + barge-in + volume scaling)
go test -v ./...

# 2. Build TFLite Micro + micro_speech static library and verify -tags tflm
bash build/build-tflm.sh amd64
go test -tags tflm -v ./...
```

### Cross-compiling for Sonos Beam Gen2 (`aarch64`, glibc 2.35)

```bash
bash build/build-arm64.sh
# Output: build/out/family-agent-satellite
# Verified ELF interpreter: /lib/ld-linux-aarch64.so.1, GLIBC <= 2.35, GLIBCXX <= 3.4.29
```

## Deploying on Sonos Beam Gen2 (`S31`, JFFS-only / fully reversible)

1. Place `family-agent-satellite`, your `satellite.yaml` (from [`examples/sonos-beam-gen2.example.yaml`](./examples/sonos-beam-gen2.example.yaml)), `.tflite` wake model, local WAV cues, mTLS certificates, and [`examples/sonos-beam-ensure-running.sh`](./examples/sonos-beam-ensure-running.sh) under `/jffs/family-agent/`.
2. Because `/jffs` and `/dev/shm` are mounted `noexec` while `/dev` is writable `devtmpfs` without `noexec`, `ensure_running.sh` copies the binary into `/dev/family-agent-satellite` and launches it with `GLIBC_TUNABLES=glibc.rtld.optional_static_tls=65536`.
3. Add a dedicated restricted trigger key to `/jffs/sys/debug/ssh/authorized_keys`:
   ```text
   no-port-forwarding,no-agent-forwarding,no-pty,command="/bin/sh /jffs/family-agent/ensure_running.sh" <pubkey>
   ```
4. Configure the optional `bootstrap:` block on the node entry in `family_agent`'s `nodes.yaml` (with a pinned `ssh_host_key_sha256` fingerprint) so the Go hub automatically re-launches the satellite after speaker reboots.
5. **Reverting to 100% stock OS**: delete `/jffs/family-agent/` and remove the trigger key line from `authorized_keys`. The signed kernel, bootloader, and dm-verity rootfs are never modified.

## Live Diagnostic Modes

```bash
# Validate configuration
/dev/family-agent-satellite -config /jffs/family-agent/satellite.yaml -check-config

# Run 5-second non-destructive dual-capture + libsveafe + wake-model diagnostic
GLIBC_TUNABLES=glibc.rtld.optional_static_tls=65536 \
  /dev/family-agent-satellite -config /jffs/family-agent/satellite.yaml -probe-afe 5s

# Test loopback chunked WAV AudioClip playback
/dev/family-agent-satellite -config /jffs/family-agent/satellite.yaml -probe-audioclip /jffs/family-agent/cues/wake_ack.wav
```
