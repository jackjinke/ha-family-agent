# Wake-word toolkit / 唤醒词工具包

This standalone `uv` project trains a three-head streaming microWakeWord model, selects thresholds, scores a sealed test split, and checks physical playback evidence for scalar models. Run it from `wakeword/`. Keep recordings, trained models, recipes with real device identifiers, and run artifacts in a **private** workspace; none are needed to run the tests.

## Recipe and offline evaluation / 配方与离线评估

1. Copy `recipe.example.yaml` to your private workspace and adjust it for the target language, speaker personas, confusable phrases, and hardware. `positive_ratio` and `negative_ratio` describe the desired training mix; persona weights describe the positive mix and break calibration ties. The hardware settings must match both the streaming inference runner and ESPHome.
2. Train the scalar model separately. Group clips by original recording source or speaker **before** splitting so augmentations and repeats cannot leak across training, `validation`, and `testing`. Export the validation and testing model traces described below, using the same model for both. For a 10 ms, stride-3 ESPHome model, `trace-stream` can generate scalar traces from local WAVs.
3. Have the custodian of the test split record its SHA-256 **before** calibration and withhold the test traces. Calibrate on validation only. Once q and w are frozen, release the exact sealed test file. If testing fails and you make changes, prepare a **new** held-out split before trying again. A SHA-256 seal detects byte changes, not who viewed or created a file.

```sh
cd wakeword
uv run wakeword-toolkit validate-recipe "$WORK/recipe.yaml"
uv run wakeword-toolkit calibrate "$WORK/recipe.yaml" "$WORK/validation.json" \
  --testing-sha256 "$TESTING_SHA256" --output "$WORK/calibration.json"
uv run wakeword-toolkit evaluate "$WORK/recipe.yaml" "$WORK/validation.json" \
  "$WORK/calibration.json" "$WORK/testing.json" --output "$WORK/evaluation.json"
uv run wakeword-toolkit export-manifest "$WORK/recipe.yaml" "$WORK/calibration.json" \
  "$WORK/evaluation.json" "$WORK/candidate.tflite" --output "$WORK/deployment"
```

`q` is the uint8 cutoff and `w` is the number of inference outputs in the moving average. Calibration first rejects candidates exceeding either validation false-accept limit, then maximizes worst-persona recall and weighted recall. Evaluation verifies the validation decision and tests the exact frozen pair: **every** persona must meet the recall floor, ambient detections must meet the false-alarms/hour limit, and the fraction of confusable clips that trigger must meet the confusable limit. Missing coverage fails a gate. CLI status: `0` success/pass, `1` completed scoring with a failed gate, `2` invalid input or an artifact could not be written. Existing output files are never overwritten.

### Inference trace JSON

Each split has `split` (`validation` or `testing`), `model_sha256` (the model file digest), and `clips`. Each clip has `id`, `source_group`, `audio_sha256` (the input audio digest), `kind`, and `scores` (one byte value per *fresh* inference output, no repeated feature ticks). Use `persona` for `positive`, `phrase` for `confusable`, and neither for `ambient`. Supply every configured persona and confusable and at least one ambient trace in each split. Use a continuous clip for each uninterrupted ambient stream; the detector starts fresh per clip. Include actual startup audio in the traces rather than inserting score padding. Duration is inferred from the emitted outputs, `feature_step_size_ms`, and `inference_stride`. Reuse neither audio bytes nor source groups between validation and testing.

The export directory contains `manifest.json`, `model.tflite`, and `provenance.json`. ESPHome resolves the model next to the manifest. Compare the hashes in the ledger against the exact input and deployed files with `sha256sum`; the ledger is not a signature. Confirm the tensor arena size on the target Node. An offline pass allows export to a test bench; it is not a substitute for a physical pass before deployment.

## Three-head model training and evaluation / 三输出模型训练与评估

The model produces independent probabilities for `general`, `child` (child pronunciation of the wake phrase), and `confusable` (speech that resembles the phrase but should not wake). These scores are not identity or age predictions. Train on locally prepared microWakeWord feature arrays with 40 bins and a 10 ms step. The trainer warm-starts a shared MixedNet trunk and its general score from a compatible scalar checkpoint, then trains all three scores and distills the scalar score on non-child examples. Include adult rehearsal, labeled pronunciation variations, recorded negatives, confusable phrases, and ambient audio. Group raw recording sources before augmentation; do not train or quantize on validation or testing data.

Use a local checkout of OHF microWakeWord (tested with revision `4665173cd35f1cff9a61e06fc427f124766c488e`) and matching scalar Keras weights. `architecture.json` is a JSON array of the original MixedNet architecture flags, including `"--stride", "3"`. Set `--frames` to the donor training window. `sources.json` is a JSON array with one object per training source:

```json
[
  {"path":"features/adults_mmap","class":"wake","share":0.25,"ranges":[[0,96],[144,200]]},
  {"path":"features/child_pronunciation_mmap","class":"child_wake","share":0.15},
  {"path":"features/lookalikes_mmap","class":"confusable","share":0.20},
  {"path":"features/room_audio_mmap","class":"ambient","share":0.40}
]
```

Use `wake`, `child_wake`, `confusable`, `nonwake`, or `ambient`. `wake` does not provide a negative label for the child pronunciation score. `nonwake` supplies negatives without asserting a confusable label; use `confusable` only for labeled lookalike phrases. The trainer samples sources proportionally to `share`; omitted `ranges` selects the complete RaggedMmap. Paths are relative to the source manifest unless absolute. Provide right-aligned phrase features for the three phrase classes.

```sh
PYTHONPATH="$MICRO_WAKE_WORD" uv run --python 3.11 --extra train wakeword-toolkit train-v8 \
  "$WORK/sources.json" "$WORK/architecture.json" "$WORK/donor.weights.h5" \
  --work "$WORK/train-run" --output "$WORK/candidate.tflite"
```

Training writes run settings, a checkpoint, the streaming SavedModel, and TFLite provenance. Keep the input features, architecture, donor, and execution environment to reproduce the run; identical model bytes are not guaranteed across devices. The converted model has one INT8 `[1,3,40]` input and one UINT8 `[1,3]` output in the order above. It is **not** an ordinary scalar ESPHome model; use the three-head firmware configuration for hardware evaluation.

`trace-stream` takes a JSON replay manifest with `split` (`training`, `validation`, or `testing`) and `clips`. Give each clip the inference trace metadata described above with `path` in place of `scores` (relative to the manifest or absolute). Inputs must be mono 16 kHz signed PCM16 WAV. A long continuous ambient recording should be a single clip. For V8, traces have `heads: ["general","child","confusable"]` and each fresh `scores` entry is an array of three bytes.

```sh
uv run --python 3.11 --extra trace wakeword-toolkit trace-stream "$WORK/validation-replay.json" \
  "$WORK/candidate.tflite" --output "$WORK/validation-v8.json"
uv run wakeword-toolkit calibrate-v8 "$WORK/validation-v8.json" "$WORK/v8-settings.json" \
  --testing-sha256 "$TESTING_SHA256" --output "$WORK/calibration-v8.json"
uv run wakeword-toolkit evaluate-v8 "$WORK/validation-v8.json" "$WORK/calibration-v8.json" \
  "$WORK/testing-v8.json" --output "$WORK/evaluation-v8.json"
```

V8 settings contain `grid` with arrays for `general`, `child`, `confusable`, and `candidate` (uint8 cutoffs), and `limits` with `ambient_fa_per_hour` and `confusable_fa_rate` (the latter as a fraction). For example: `{"grid":{"general":[208,220,232],"child":[220],"confusable":[168,180,192],"candidate":[115]},"limits":{"ambient_fa_per_hour":0.5,"confusable_fa_rate":0.02}}`. The candidate cutoff is fixed for collection and lower than either wake cutoff. If validation lacks positives labeled `child`, supply one fixed child cutoff; do not claim validated child recall. After all four fresh outputs, a wake requires one wake mean strictly above its cutoff and the confusable mean at or below the veto cutoff. General wins if both wake means pass. Below full wake, a separate candidate event can mark audio for collection; it can still escalate to a full wake. The gate rearms once both wake means are at or below the candidate cutoff.

Use `score-v8` with fixed `--general`, `--child`, `--confusable`, and `--candidate` to examine diagnostic traces. `evaluate-v8` scores the frozen decision; it does not certify a deployment pass. Compare held-out positive recall, negative false accepts, and ambient duration against your requirements and the baseline before a physical benchmark. In particular, zero alarms during a short replay is not a production false-alarms bound. Never replace missing holdout coverage with training-clip results.

## Physical benchmark and soak / 实机测试与长时验证

Play known positive and confusable clips through a real speaker for a `benchmark`. Run a separate `soak` using continuous audio with no target phrase. Use a bench driver appropriate to your equipment; it must timestamp complete serial lines and actual playback windows on the **same host monotonic clock**, record whether each playback succeeded, and preserve the raw capture. The toolkit scores this evidence; it does not control a player, provision ESPHome, or attest a driver-produced file. For driver scripts, `uv sync --extra hil` adds `pyserial` and `requests`; core scoring does not need them.

```sh
uv run wakeword-toolkit hil-score "$WORK/recipe.yaml" "$WORK/calibration.json" \
  "$WORK/bench-capture.json" --output "$WORK/bench-report.json"
uv run wakeword-toolkit hil-score "$WORK/recipe.yaml" "$WORK/calibration.json" \
  "$WORK/soak-capture.json" --output "$WORK/soak-report.json"
```

Capture JSON fields:

- `mode`: `benchmark` or `soak`; `model_sha256`, `hardware_profile`, and `w` (effective firmware sliding window); `driver` with the recipe's `serial_port`, `serial_baud`, `node_id`, `playback_host`, and `playback_device_id`; `capture_end_ms`, relative to run start.
- `windows`: time-ordered, non-overlapping objects with `id`, `kind`, `start_ms`, `end_ms` (exclusive), `audio_sha256`, and boolean `playback_ok`. Include `persona` or `phrase` as for offline clips. Soak windows are all `ambient` and must cover the complete run without breaks.
- `serial`: time-ordered objects with `t_ms` (host-monotonic milliseconds since run start) and `line` (complete ESPHome line without its newline). The bench firmware must log microphone sample counts, levels, gain, and cutoff on the configured cadence and report target wakes while rearming the detector locally. Ordinary ESPHome log prefixes and ANSI colors are accepted:

```text
[I][hil:284]: HIL_MIC rms_db=-35.0 peak_db=-25.0 peak=1843 clipped=0 n=8000 gain=37.5 cutoff=175
[I][hil:196]: HIL_WAKE phrase=Hey Agent gain=37.5 cutoff=175
```

Each window needs successful playback, at least **80%** valid microphone cadence slots (duplicate packets do not increase coverage), valid gain/cutoff and wake telemetry, and no oversized gap, including at the start and end. The benchmark enforces persona and confusable gates. The soak must also meet the minimum *covered* duration and the one-sided exact Poisson 95% false-alarms/hour upper bound. With zero alarms the bound is `−ln(0.05) / covered hours`, not zero. An invalid ambient window invalidates the run's rate estimate; keep the capture and report to diagnose the failure. The interval assumes an approximately stationary Poisson count process; correlated wakes can weaken that interpretation.

## Interactive waveform audio labeler / 交互式波形音频打标器

Use `wakeword-toolkit label` to audit and clean raw wake/near-miss clips before training or recalibration. It serves a zero-dependency local web UI with drag-to-mark multi-span wake boundaries, per-span speaker assignment, one-key condition tags (`connected_cmd`, `multi_wake`, `embedded`, `bg_speech`, `truncated`, `single_half`, `far_quiet`), optional parent-recording context expansion (`-1.5s / +1.5s`) for edge-truncated clips, and instant atomic auto-save to `labels.json`:

```sh
# Works on any folder of WAV files or a review pack containing meta.json:
uv run wakeword-toolkit label /path/to/review-pack --port 8765 \
  --speakers "adult_1:Adult 1,adult_2:Adult 2,child_1:Child,guest:Guest"
```

When `meta.json` items include `source_file`, `start_s`, and `end_s`, pass `--audio-root /path/to/raw-recordings` to enable on-the-fly context expansion directly in the browser without re-exporting audio files.

Run the offline suite with `uv run --with pytest --with pyyaml pytest -v`. No hardware or private recordings are used by the suite.
