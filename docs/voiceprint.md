# Optional local speaker verification

The hub can run a CPU speaker model without sending audio to an inference service. This is separate from wake detection: a missing, inconclusive, or failing speaker model never blocks wake and grants no member authority. Voiceprint enrollment is available only when a provider is enabled. Keep models, enrollment samples, embeddings, and the SQLite database private.

## Build the helper off-device

The default add-on image does not contain the helper or a model. Export the optional bundle from the repository root on a development machine. Use `linux/amd64` for Supervisor's `amd64` or `linux/arm64` for `aarch64`:

```sh
BUNDLE_DIR=/path/to/private/build/voiceprint-bundle
docker buildx build --platform linux/amd64 --target voiceprint-bundle \
  --output "type=local,dest=$BUNDLE_DIR" family_agent
```

With Podman, replace `docker buildx build` with `podman build`. The bundle contains `embed`, `speaker-embed`, `ld.so`, `lib/`, and `licenses/`. Copy the complete bundle into your privately built add-on image at `/opt/family-agent/voiceprint/`, preserving executable modes and the `ld.so` symlink. For example, after staging the bundle as `voiceprint-bundle/` inside the private, prebuilt add-on image's build context, add:

```dockerfile
COPY voiceprint-bundle/ /opt/family-agent/voiceprint/
```

The bundle runs on Alpine using its own loader and libraries; no build, Python installation, or model download is needed on Home Assistant OS. It requires Linux `/proc` and a readable, read-only model file. The hub starts the local helper directly, without a shell or inherited credentials.

## Provision the model privately

The example uses the bilingual 3D-Speaker [CAM++ model card](https://www.modelscope.cn/models/iic/speech_campplus_sv_zh_en_16k-common_advanced), which lists Apache-2.0. Download the [Sherpa-ONNX ONNX export](https://github.com/k2-fsa/sherpa-onnx/releases/download/speaker-recongition-models/3dspeaker_speech_campplus_sv_zh_en_16k-common_advanced.onnx) on a trusted workstation. Confirm it matches the pinned SHA-256 before moving it into the add-on's private configuration mount as `voiceprint/model.onnx` (seen inside the add-on as `/config/voiceprint/model.onnx`):

```sh
printf '%s  %s\n' 53cab20ba8f2eb2f6e2d89ecc18e88ef3222169b61b4419cbc13666744a4574b model.onnx | sha256sum -c -
```

In your private `hub.yaml`:

```yaml
voiceprint:
  enabled: true
  adapter: onnx_cmd
  command: /opt/family-agent/voiceprint/embed
  args:
    - --daemon
    - /config/voiceprint/model.onnx
    - 53cab20ba8f2eb2f6e2d89ecc18e88ef3222169b61b4419cbc13666744a4574b
  model_version: sherpa-onnx-1.12.27:sha256:53cab20ba8f2eb2f6e2d89ecc18e88ef3222169b61b4419cbc13666744a4574b
  threshold: 0.80
  margin: 0.08
```

The helper checks the file hash and reports the runtime version and model digest with every embedding. Without `--daemon`, it runs one-shot: consuming one JSON request of 16 kHz mono PCM16 over stdin and writing one JSON result to stdout. With `--daemon`, the hub keeps a single helper process alive using newline-delimited JSON (`op`: `ping`, `embed`, and optional `transcribe`), eliminating ONNX runtime cold-start latency on each call.

For embeddings, the helper accepts 1–60 seconds of 16 kHz mono PCM16 and checks speech energy on 20 ms frames using an adaptive far-field threshold: a frame counts as active when its standard deviation reaches `0.005` (`strongFrameStd`) or `max(0.0015, 2.5 × clip 20th-percentile floor)` (`quietFrameStdFloor`, `quietSpeechOverNoise`), requiring at least `15` active frames (`minActiveFrames`). The hub abandons failed or over-five-second computations and continues without member authority.

Changing the model or Sherpa-ONNX version changes the enrollment namespace; re-enroll each member for the new configuration. A valid match must meet the threshold and separate the best member from the next distinct member by the margin. Exact ties are always unverified, even with a margin of zero. Treat the values above as conservative starting settings, not a calibrated result for your home. Use consensual enrollment clips and [offline verification](DEPLOYMENT.md#offline-speaker-checks) before enabling it. Do not tune on held-out test data.

For paired verification, include short examples of the actual wake phrase as well as distinct, longer commands from each consenting speaker. A recognizer may match long speech reliably yet reject the same person's short wake. Lowering the threshold to compensate can admit a stranger. Repeat the offline checks against untouched probes before enabling a new model, threshold or enrollment set.

By default (`voiceprint.pair_mode: "strict"`), when wake and command audio identify two different enrolled members, the hub rejects the turn (`voice_conflict`) with a neutral restart instruction; when the wake identifies a member but command audio is weak or unverified, the turn degrades to `unenrolled` (`unverified_command`) so non-personal home controls still run without member memory, write authority, or personal follow-up inheritance. Households whose enrolled members trust each other may opt into `voiceprint.pair_mode: "trust_enrolled"`, which accepts the positively identified command speaker (using their own role) or falls back to the positively identified wake/prior speaker (`voiceprint_prior`) when the command is too short or quiet to re-verify, keeping only completely unidentified speakers `unenrolled`.

## Optional daemon offline ASR and two-stage wake verification (`wake_verify`)

In `--daemon` mode, the same helper process can load a local SenseVoice ONNX model to verify short wake probes (`0.3–15` seconds of 16 kHz mono PCM16) via the `transcribe` op before wake arbitration.

Provide these optional flags together in `voiceprint.args` (all require `--daemon`):

| Flag | Purpose | Default |
| --- | --- | --- |
| `--asr-model` | Path to the read-only SenseVoice `.onnx` model | — |
| `--asr-tokens` | Path to the matching `tokens.txt` file | — |
| `--asr-sha256` | Lowercase hex SHA-256 of the ASR model (checked via `/proc/self/fd`) | — |
| `--asr-lang` | SenseVoice language code | `zh` |
| `--asr-threads` | CPU inference threads (`1`–`8`) | `2` |

Enable Stage 2 verification in your private `hub.yaml` (requires `voiceprint.enabled: true`, `voiceprint.adapter: onnx_cmd`, and `--daemon`):

```yaml
voiceprint:
  enabled: true
  adapter: onnx_cmd
  command: /opt/family-agent/voiceprint/embed
  args:
    - --daemon
    - /config/voiceprint/model.onnx
    - 53cab20ba8f2eb2f6e2d89ecc18e88ef3222169b61b4419cbc13666744a4574b
    - --asr-model
    - /config/voiceprint/sensevoice.onnx
    - --asr-tokens
    - /config/voiceprint/tokens.txt
    - --asr-sha256
    - <verified-asr-model-sha256>
    - --asr-lang
    - zh
    - --asr-threads
    - "2"
  model_version: sherpa-onnx-1.12.27:sha256:53cab20ba8f2eb2f6e2d89ecc18e88ef3222169b61b4419cbc13666744a4574b
  threshold: 0.80
  margin: 0.08

wake_verify:
  enabled: true
  model_version: sherpa-onnx-1.12.27:sha256:<verified-asr-model-sha256>
  accepted_patterns:
    - "heyagent"
  timeout_ms: 800
  require_when_media_playing: false
```

`accepted_patterns` are Go regular expressions matched against the lowercased transcript with punctuation and whitespace stripped. `timeout_ms` defaults to `800`.

- **Candidate wakes (`confidence: "candidate"`)**: always run Stage 2 and fail closed (`wake_yield` with `stage2_rejected`, `stage2_error`, `missing_probe`, or `invalid_probe`).
- **Confident wakes (`confidence: "confident"`)**: sent lightweight without an inline probe and bypass Stage 2 unless `require_when_media_playing: true` and an entity in the node's `ambient_media_entities` is active (`playing`, `buffering`, or `on`, not muted, and `volume_level != 0`) while none of `ambient_media_inactive_switches` is `on`. When Stage 2 is needed, the hub replies `wake_need_probe` and the node answers with its frozen probe (`pcm16_b64`) or `probe_unavailable: true`. A missing or unavailable probe or a transcriber timeout/error fails open (`stage2_fail_open`); a transcribed mismatch fails closed (`stage2_rejected`).

## Synthetic packaging check

With `espeak-ng` and Python 3.10+ installed on the workstation, generate synthetic speech and exercise the real local model without playing audio:

```sh
python3 family_agent/speaker_helper/smoke.py "$BUNDLE_DIR" /path/to/private/model.onnx \
  53cab20ba8f2eb2f6e2d89ecc18e88ef3222169b61b4419cbc13666744a4574b
```

Optionally add `docker.io/library/alpine:3.21` as the last argument to run inference in Podman with networking disabled. The script prints a temporary evidence directory with inputs, rerun command, and results. This checks bundle operation, not speaker recognition accuracy on real recordings.

## Dependency provenance

The separately built bundle uses [Sherpa-ONNX 1.12.27](https://github.com/k2-fsa/sherpa-onnx/tree/v1.12.27) (Apache-2.0), [ONNX Runtime 1.23.2](https://github.com/microsoft/onnxruntime/tree/v1.23.2) (MIT and third-party notices), and Debian Bookworm runtime libraries ([glibc source](https://packages.debian.org/source/bookworm/glibc), [GCC 12 source](https://packages.debian.org/source/bookworm/gcc-12)). Build inputs are pinned in the Dockerfile and bundle script. Bundled dependency licenses and notices are under `licenses/`; preserve them and honor their source and redistribution terms if sharing an image or bundle.
